package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Cache keeps immutable objects on local disk, oldest use dropped first.
// Nothing in it needs to survive.
type Cache struct {
	store Store
	dir   string
	max   int64

	mu    sync.Mutex
	size  int64
	init  bool
	locks map[string]*sync.Mutex
}

// NewCache wraps store. Only use it for keys that never change.
func NewCache(store Store, dir string, max int64) *Cache {
	return &Cache{store: store, dir: dir, max: max, locks: map[string]*sync.Mutex{}}
}

// Open returns a local file holding the object, downloading it if needed.
func (c *Cache) Open(ctx context.Context, key string) (*os.File, error) {
	if l, ok := c.store.(*Local); ok {
		p, err := l.path(key)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(p)
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return f, err
	}
	h := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(h[:])
	p := filepath.Join(c.dir, name[:2], name)
	c.mu.Lock()
	lk := c.locks[name]
	if lk == nil {
		lk = &sync.Mutex{}
		c.locks[name] = lk
	}
	c.mu.Unlock()
	lk.Lock()
	defer func() {
		lk.Unlock()
		c.mu.Lock()
		if len(c.locks) > 4096 {
			clear(c.locks)
		}
		c.mu.Unlock()
	}()
	if f, err := os.Open(p); err == nil {
		now := time.Now()
		os.Chtimes(p, now, now)
		return f, nil
	}
	r, _, err := c.store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var n int64
	if err := writeAtomic(p, func(f *os.File) error { var e error; n, e = io.Copy(f, r); return e }); err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	c.grow(n)
	return f, err
}

func (c *Cache) grow(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.init {
		c.init = true
		filepath.WalkDir(c.dir, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if st, e := d.Info(); e == nil {
					c.size += st.Size()
				}
			}
			return nil
		})
	} else {
		c.size += n
	}
	if c.size <= c.max {
		return
	}
	type ent struct {
		p  string
		n  int64
		at time.Time
	}
	var all []ent
	filepath.WalkDir(c.dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if st, e := d.Info(); e == nil {
				all = append(all, ent{p, st.Size(), st.ModTime()})
			}
		}
		return nil
	})
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, e := range all {
		if c.size <= c.max*8/10 {
			break
		}
		if os.Remove(e.p) == nil {
			c.size -= e.n
		}
	}
}
