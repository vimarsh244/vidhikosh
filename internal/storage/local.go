package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Local keeps objects as files under a directory. Conditional writes are safe
// inside one process; Lock makes them safe across processes on one machine.
type Local struct {
	dir string
	mu  sync.Mutex
}

// NewLocal opens (and creates) a directory store.
func NewLocal(dir string) (*Local, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &Local{dir: dir}, nil
}

// Name implements Store.
func (l *Local) Name() string { return "local disk: " + l.dir }

func (l *Local) path(key string) (string, error) {
	p := filepath.FromSlash(key)
	if key == "" || !filepath.IsLocal(p) {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	return filepath.Join(l.dir, p), nil
}

func etagOf(b []byte) string {
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:16]) + `"`
}

// Put implements Store.
func (l *Local) Put(_ context.Context, key string, body []byte, _ string, c Cond) (string, error) {
	p, err := l.path(key)
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.IfAbsent || c.IfMatch != "" {
		cur, err := os.ReadFile(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if c.IfMatch != "" {
				return "", ErrPrecondition
			}
		case err != nil:
			return "", err
		case c.IfAbsent || etagOf(cur) != c.IfMatch:
			return "", ErrPrecondition
		}
	}
	if err := writeAtomic(p, func(f *os.File) error { _, err := f.Write(body); return err }); err != nil {
		return "", err
	}
	return etagOf(body), nil
}

// PutFile implements Store.
func (l *Local) PutFile(_ context.Context, key, path, _ string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	return writeAtomic(p, func(f *os.File) error { _, err := io.Copy(f, src); return err })
}

func writeAtomic(p string, fill func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := fill(f); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// Get implements Store.
func (l *Local) Get(_ context.Context, key string) (io.ReadCloser, Object, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, Object{}, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Object{}, ErrNotFound
	}
	if err != nil {
		return nil, Object{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, Object{}, err
	}
	o := Object{Key: key, Size: st.Size(), Modified: st.ModTime()}
	// Only small control objects are used conditionally, so only they are hashed.
	if st.Size() <= 1<<20 {
		b, err := io.ReadAll(f)
		if err != nil {
			f.Close()
			return nil, Object{}, err
		}
		o.ETag = etagOf(b)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, Object{}, err
		}
	}
	return f, o, nil
}

// Head implements Store.
func (l *Local) Head(ctx context.Context, key string) (Object, error) {
	r, o, err := l.Get(ctx, key)
	if err != nil {
		return o, err
	}
	return o, r.Close()
}

// List implements Store.
func (l *Local) List(ctx context.Context, prefix string, fn func(Object) error) error {
	return filepath.WalkDir(l.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		rel, err := filepath.Rel(l.dir, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		st, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return fn(Object{Key: key, Size: st.Size(), Modified: st.ModTime()})
	})
}

// Delete implements Store.
func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
