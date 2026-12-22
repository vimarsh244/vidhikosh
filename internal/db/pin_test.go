package db

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A pinned database is read, written, swapped and closed like any other.
func TestPinned(t *testing.T) {
	ctx := context.Background()
	var log safeBuffer
	d := New()
	d.Pin = slog.New(slog.NewTextHandler(&log, nil))
	dir := t.TempDir()
	for _, name := range []string{"one.db", "two.db"} {
		if err := d.Use(filepath.Join(dir, name), true, false); err != nil {
			t.Fatal(err)
		}
		if err := d.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(20 * time.Second); !strings.Contains(log.String(), "what="+name); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("nothing said about %s: %s", name, log.String())
			}
		}
		if err := d.Exec(ctx, `INSERT INTO settings(key,value,updated_at) VALUES('a',zeroblob(3000000),0)`); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.Read().QueryRow(`SELECT length(value) FROM settings WHERE key='a'`).Scan(&n); err != nil || n != 3000000 {
			t.Fatal(n, err)
		}
	}
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("closing hangs")
	}
}
