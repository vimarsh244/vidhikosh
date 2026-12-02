package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// bucket is a fake durable bucket: objects and replicas in one directory. With
// TEST_S3_ENDPOINT set the same tests run against a real S3 server.
type bucket struct {
	store  storage.Store
	client func(string) litestream.ReplicaClient
	dir    string
}

func newBucket(t *testing.T) bucket {
	t.Helper()
	if ep := os.Getenv("TEST_S3_ENDPOINT"); ep != "" {
		c := config.S3{Endpoint: ep, Region: "us-east-1", Bucket: os.Getenv("TEST_S3_BUCKET"),
			AccessKey: os.Getenv("TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("TEST_S3_SECRET_KEY"), PathStyle: true,
			Prefix: fmt.Sprintf("%s-%d", strings.ReplaceAll(t.Name(), "/", "-"), time.Now().UnixNano())}
		return bucket{store: storage.NewS3(c), client: S3Client(c)}
	}
	d := t.TempDir()
	s, err := storage.NewLocal(d)
	if err != nil {
		t.Fatal(err)
	}
	return bucket{store: s, client: FileClient(d), dir: d}
}

type inst struct {
	m   *Manager
	d   *db.DB
	dir string
}

func (b bucket) open(t *testing.T, dir string, interval time.Duration) (*inst, error) {
	t.Helper()
	d := db.New()
	m := New(Options{DB: d, Dir: dir, Store: b.store, Client: b.client, TTL: 2 * time.Second,
		Settings: func() SyncSettings { return SyncSettings{Interval: interval} },
		Fatal:    func(err error) { t.Log("fatal:", err) },
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil))})
	return &inst{m, d, dir}, m.Start(context.Background())
}

func (b bucket) must(t *testing.T, interval time.Duration) *inst {
	t.Helper()
	i, err := b.open(t, t.TempDir(), interval)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func (i *inst) put(k string) error {
	return i.d.Exec(context.Background(), `INSERT INTO settings(key,value,updated_at) VALUES (?,?,?)`, k, "v", time.Now().UnixNano())
}

func (i *inst) keys(t *testing.T) map[string]int64 {
	t.Helper()
	rows, err := i.d.Read().Query(`SELECT key, updated_at FROM settings`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var at int64
		if err := rows.Scan(&k, &at); err != nil {
			t.Fatal(err)
		}
		out[k] = at
	}
	return out
}

// kill abandons an instance the way a crash does: no flush, no release. The
// loop and Litestream are stopped without their final sync.
func (i *inst) kill() {
	i.m.stop()
	<-i.m.done
	i.d.Close()
	i.m.mu.Lock()
	ls := i.m.ls
	i.m.ls, i.m.lsdb = nil, nil
	i.m.mu.Unlock()
	_ = ls // never closed: closing would sync
}

func waitRole(t *testing.T, i *inst, r Role, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if i.m.Status().Role == r {
			return
		}
	}
	t.Fatalf("role is %s, wanted %s", i.m.Status().Role, r)
}

func TestCleanStopLosesNothing(t *testing.T) {
	for _, iv := range []time.Duration{time.Second, 5 * time.Minute, 24 * time.Hour} {
		t.Run(iv.String(), func(t *testing.T) {
			b := newBucket(t)
			a := b.must(t, iv)
			for n := 0; n < 200; n++ {
				if err := a.put(fmt.Sprint("k", n)); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.m.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			c := b.must(t, iv)
			defer c.m.Stop(context.Background())
			if n := len(c.keys(t)); n != 200 {
				t.Fatalf("got %d rows, want 200", n)
			}
		})
	}
}

func TestKillLosesAtMostOneInterval(t *testing.T) {
	for _, iv := range []time.Duration{time.Second, 5 * time.Minute, 24 * time.Hour} {
		t.Run(iv.String(), func(t *testing.T) {
			b := newBucket(t)
			a := b.must(t, iv)
			wrote := map[string]int64{}
			end := time.Now().Add(4 * time.Second)
			for n := 0; time.Now().Before(end); n++ {
				k := fmt.Sprint("k", n)
				if err := a.put(k); err != nil {
					t.Fatal(err)
				}
				wrote[k] = time.Now().UnixNano()
				time.Sleep(2 * time.Millisecond)
			}
			killed := time.Now()
			last := a.m.Status().LastSync
			a.kill()
			c := b.must(t, iv)
			defer c.m.Stop(context.Background())
			got := c.keys(t)
			missing := 0
			for k, at := range wrote {
				if _, ok := got[k]; ok {
					continue
				}
				missing++
				// Anything written before the last sync started must be there.
				if at < last.Add(-time.Second).UnixNano() {
					t.Fatalf("%s was written %s before the last sync but is missing", k, last.Sub(time.Unix(0, at)))
				}
				if age := killed.Sub(time.Unix(0, at)); age > iv+1500*time.Millisecond {
					t.Fatalf("lost a row %s old at interval %s", age, iv)
				}
			}
			t.Logf("interval %s: wrote %d, lost %d", iv, len(wrote), missing)
			if iv == time.Second && missing == len(wrote) {
				t.Fatal("nothing was synced at a 1 second interval")
			}
		})
	}
}

func TestCrashThenRestartOnSameDiskKeepsLocalWrites(t *testing.T) {
	b := newBucket(t)
	a := b.must(t, time.Hour)
	for n := 0; n < 50; n++ {
		if err := a.put(fmt.Sprint("k", n)); err != nil {
			t.Fatal(err)
		}
	}
	a.kill()
	c, err := b.open(t, a.dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	waitRole(t, c, Writer, 10*time.Second)
	if n := len(c.keys(t)); n != 50 {
		t.Fatalf("got %d, want 50", n)
	}
	c.m.Stop(context.Background())
}

func TestRollingDeploy(t *testing.T) {
	b := newBucket(t)
	old := b.must(t, time.Hour)
	for n := 0; n < 20; n++ {
		old.put(fmt.Sprint("k", n))
	}
	nw := b.must(t, time.Hour)
	if r := nw.m.Status().Role; r != Follower {
		t.Fatalf("second container is %s", r)
	}
	if err := nw.put("x"); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("a follower accepted a write: %v", err)
	}
	// The follower serves reads from what the old one synced at start.
	if err := nw.d.Read().QueryRow(`SELECT count(*) FROM settings`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if err := old.put("late"); err != nil {
		t.Fatal(err)
	}
	if err := old.m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitRole(t, nw, Writer, 10*time.Second)
	if n := len(nw.keys(t)); n != 21 {
		t.Fatalf("got %d rows after the handover, want 21", n)
	}
	if err := nw.put("x"); err != nil {
		t.Fatal(err)
	}
	nw.m.Stop(context.Background())
}

func TestTwoStartAtOnce(t *testing.T) {
	b := newBucket(t)
	type res struct {
		i   *inst
		err error
	}
	ch := make(chan res, 2)
	dirs := []string{t.TempDir(), t.TempDir()}
	for _, d := range dirs {
		go func() { i, err := b.open(t, d, time.Hour); ch <- res{i, err} }()
	}
	var w, f int
	var all []*inst
	for range 2 {
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		all = append(all, r.i)
		switch r.i.m.Status().Role {
		case Writer:
			w++
		case Follower:
			f++
		}
	}
	if w != 1 || f != 1 {
		t.Fatalf("writers %d, followers %d", w, f)
	}
	for _, i := range all {
		i.m.Stop(context.Background())
	}
}

func TestLostLeaseStopsWriting(t *testing.T) {
	b := newBucket(t)
	a := b.must(t, time.Hour)
	a.put("before")
	a.m.Sync(context.Background())
	// Another container takes the lease by force, as after a long pause.
	thief := &leaser{store: b.store, owner: "thief", ttl: time.Hour, conditional: true}
	_, etag, err := thief.read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := thief.write(context.Background(), Lease{Owner: "thief", Generation: 99, Renewed: time.Now(), TTLSeconds: 3600}, storage.Cond{IfMatch: etag}); err != nil {
		t.Fatal(err)
	}
	waitRole(t, a, Follower, 10*time.Second)
	if err := a.put("after"); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("wrote without the lease: %v", err)
	}
	a.m.Stop(context.Background())
}

func TestRefusesToStartEmptyOverData(t *testing.T) {
	ctx := context.Background()
	t.Run("replica gone", func(t *testing.T) {
		b := newBucket(t)
		a := b.must(t, time.Second)
		a.put("k")
		a.m.Stop(ctx)
		var keys []string
		b.store.List(ctx, appPrefix, func(o storage.Object) error { keys = append(keys, o.Key); return nil })
		for _, k := range keys {
			b.store.Delete(ctx, k)
		}
		if _, err := b.open(t, t.TempDir(), time.Second); err == nil || !strings.Contains(err.Error(), "will not start empty") {
			t.Fatalf("started over missing data: %v", err)
		}
	})
	t.Run("marker gone", func(t *testing.T) {
		b := newBucket(t)
		a := b.must(t, time.Second)
		a.put("k")
		a.m.Stop(ctx)
		b.store.Delete(ctx, markerKey)
		if _, err := b.open(t, t.TempDir(), time.Second); err == nil || !strings.Contains(err.Error(), "refusing to start empty") {
			t.Fatalf("started over missing marker: %v", err)
		}
	})
	t.Run("replica corrupt", func(t *testing.T) {
		b := newBucket(t)
		a := b.must(t, time.Second)
		for n := 0; n < 100; n++ {
			a.put(fmt.Sprint(n))
		}
		a.m.Stop(ctx)
		var keys []string
		b.store.List(ctx, appPrefix, func(o storage.Object) error { keys = append(keys, o.Key); return nil })
		for _, k := range keys {
			x, _, err := storage.ReadAll(ctx, b.store, k, 1<<30)
			if err != nil {
				t.Fatal(err)
			}
			for j := len(x) / 2; j < len(x)/2+40 && j < len(x); j++ {
				x[j] ^= 0xff
			}
			b.store.Put(ctx, k, x, "", storage.Cond{})
		}
		if _, err := b.open(t, t.TempDir(), time.Second); err == nil {
			t.Fatal("started from a corrupt replica")
		}
	})
}

func TestUnreachableBucket(t *testing.T) {
	c := config.S3{Endpoint: "http://127.0.0.1:1", Region: "auto", Bucket: "x", AccessKey: "a", SecretKey: "b", PathStyle: true}
	m := New(Options{DB: db.New(), Dir: t.TempDir(), Store: storage.NewS3(c), Client: S3Client(c),
		Settings: func() SyncSettings { return SyncSettings{} }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.Start(ctx); err == nil {
		t.Fatal("started without its bucket")
	}
}

func TestLocalModeNeedsNoBucket(t *testing.T) {
	dir := t.TempDir()
	start := func() (*Manager, *db.DB) {
		d := db.New()
		m := New(Options{DB: d, Dir: dir, Settings: func() SyncSettings { return SyncSettings{} }})
		if err := m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		return m, d
	}
	m, d := start()
	if err := d.Exec(context.Background(), `INSERT INTO settings VALUES('a','b',0,0)`); err != nil {
		t.Fatal(err)
	}
	m.Stop(context.Background())
	m, d = start()
	defer m.Stop(context.Background())
	var v string
	if err := d.Read().QueryRow(`SELECT value FROM settings WHERE key='a'`).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) || v != "b" {
		t.Fatal(v, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "app.db")); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreTest(t *testing.T) {
	b := newBucket(t)
	a := b.must(t, time.Second)
	defer a.m.Stop(context.Background())
	a.put("k")
	a.m.Sync(context.Background())
	if n, err := a.m.RestoreTest(context.Background()); err != nil || n == 0 {
		t.Fatal(n, err)
	}
}
