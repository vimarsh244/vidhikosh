package replica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/storage"
)

const (
	leaseKey  = "db/lease.json"
	markerKey = "db/marker.json"
	probeKey  = "db/probe"
	appPrefix = "db/app/"
)

// Lease is the object that says which container may write.
type Lease struct {
	Owner      string    `json:"owner"`
	Generation int64     `json:"generation"`
	Renewed    time.Time `json:"renewed"`
	TTLSeconds float64   `json:"ttl_seconds"`
	Released   bool      `json:"released"`
}

// Marker identifies the bucket and names the replica to restore from.
type Marker struct {
	ID         string    `json:"id"`
	Generation int64     `json:"generation"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
}

// errHeld means another container holds a live lease.
var errHeld = errors.New("another instance holds the writer lease")

type leaser struct {
	store       storage.Store
	owner       string
	ttl         time.Duration
	conditional bool

	mu       sync.Mutex // one request at a time; the rest is guarded by it
	etag     string
	current  Lease
	seenETag string // the other holder's lease as last observed
	seenAt   time.Time
}

// held returns the lease as this instance last wrote it.
func (l *leaser) held() Lease {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.current
}

func (l *leaser) read(ctx context.Context) (Lease, string, error) {
	var x Lease
	b, o, err := storage.ReadAll(ctx, l.store, leaseKey, 1<<16)
	if err != nil {
		return x, "", err
	}
	if err := json.Unmarshal(b, &x); err != nil {
		return x, "", fmt.Errorf("lease object is not readable: %w", err)
	}
	if o.ETag == "" {
		o.ETag = fmt.Sprintf("%d", o.Modified.UnixNano())
	}
	return x, o.ETag, nil
}

func (l *leaser) write(ctx context.Context, x Lease, c storage.Cond) (string, error) {
	b, _ := json.Marshal(x)
	if !l.conditional {
		c = storage.Cond{}
	}
	return l.store.Put(ctx, leaseKey, b, "application/json", c)
}

// acquire takes the lease if it is free, released, or has gone stale. A live
// holder gives errHeld. Staleness is judged by this machine's own clock: the
// object must stay unchanged for a whole TTL. A lease many TTLs old by its own
// timestamp is taken at once so a cold start is not delayed; if that is ever
// wrong, generations keep the two writers apart.
func (l *leaser) acquire(ctx context.Context) (Lease, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur, etag, err := l.read(ctx)
	cond := storage.Cond{}
	switch {
	case errors.Is(err, storage.ErrNotFound):
		cond.IfAbsent = true
	case err != nil:
		return Lease{}, err
	default:
		ttl := time.Duration(cur.TTLSeconds * float64(time.Second))
		if ttl <= 0 {
			ttl = l.ttl
		}
		if !cur.Released {
			if etag != l.seenETag {
				l.seenETag, l.seenAt = etag, time.Now()
			}
			stale := time.Since(l.seenAt) > ttl+ttl/4
			ancient := time.Since(cur.Renewed) > 10*ttl
			if !stale && !ancient {
				return cur, errHeld
			}
		}
		cond.IfMatch = etag
	}
	next := Lease{Owner: l.owner, Generation: cur.Generation + 1, Renewed: time.Now().UTC(), TTLSeconds: l.ttl.Seconds()}
	newTag, err := l.write(ctx, next, cond)
	if errors.Is(err, storage.ErrPrecondition) {
		return cur, errHeld
	}
	if err != nil {
		return cur, err
	}
	if !l.conditional {
		// Without conditional writes, wait and confirm nobody overwrote us.
		select {
		case <-ctx.Done():
			return cur, ctx.Err()
		case <-time.After(l.ttl / 10):
		}
		now, tag, err := l.read(ctx)
		if err != nil {
			return cur, err
		}
		if now.Owner != l.owner || now.Generation != next.Generation {
			return now, errHeld
		}
		newTag = tag
	}
	l.etag, l.current = newTag, next
	return next, nil
}

// renew extends the lease. errHeld means it was lost for good.
func (l *leaser) renew(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.current
	next.Renewed = time.Now().UTC()
	if !l.conditional {
		now, _, err := l.read(ctx)
		if err != nil {
			return err
		}
		if now.Owner != l.owner || now.Generation != l.current.Generation {
			return errHeld
		}
	}
	tag, err := l.write(ctx, next, storage.Cond{IfMatch: l.etag})
	if errors.Is(err, storage.ErrPrecondition) {
		// A renewal whose reply was lost looks like this; check who holds it.
		now, t, rerr := l.read(ctx)
		if rerr == nil && now.Owner == l.owner && now.Generation == l.current.Generation {
			l.etag = t
			return nil
		}
		if rerr != nil {
			return rerr
		}
		return errHeld
	}
	if err != nil {
		return err
	}
	l.etag, l.current = tag, next
	return nil
}

func (l *leaser) release(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.current
	next.Released = true
	next.Renewed = time.Now().UTC()
	_, err := l.write(ctx, next, storage.Cond{IfMatch: l.etag})
	if errors.Is(err, storage.ErrPrecondition) {
		return nil
	}
	return err
}

// probe finds out whether the bucket enforces conditional writes. Some
// providers reject the header and some silently ignore it.
func probe(ctx context.Context, s storage.Store, owner string) (bool, error) {
	key := probeKey + "-" + owner
	defer s.Delete(context.WithoutCancel(ctx), key)
	_, err := s.Put(ctx, key, []byte("1"), "text/plain", storage.Cond{IfAbsent: true})
	if errors.Is(err, storage.ErrNoConditionalWrites) {
		_, err = s.Put(ctx, key, []byte("1"), "text/plain", storage.Cond{})
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("cannot write to the bucket: %w", err)
	}
	_, err = s.Put(ctx, key, []byte("2"), "text/plain", storage.Cond{IfAbsent: true})
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, storage.ErrPrecondition) {
		return false, err
	}
	_, err = s.Put(ctx, key, []byte("3"), "text/plain", storage.Cond{IfMatch: `"0000000000000000000000000000dead"`})
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, storage.ErrPrecondition) {
		return false, nil
	}
	return true, nil
}
