package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waiting(t *turn) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.people) + len(t.rest)
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

func openTest(t *testing.T) *DB {
	t.Helper()
	d := New()
	if err := d.Use(filepath.Join(t.TempDir(), "app.db"), true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

// Someone signing in does not wait for the background work queued before them.
func TestPeopleGoFirst(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	hold, held := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	wg.Go(func() { d.Write(ctx, func(*sql.Tx) error { close(held); <-hold; return nil }) })
	<-held
	add := func(n int, name string, f func(context.Context, func(*sql.Tx) error) error) {
		wg.Go(func() {
			if err := f(ctx, func(*sql.Tx) error { mu.Lock(); order = append(order, name); mu.Unlock(); return nil }); err != nil {
				t.Error(err)
			}
		})
		until(t, name+" waits", func() bool { return waiting(&d.turn) == n })
	}
	add(1, "job 1", d.Write)
	add(2, "job 2", d.Write)
	add(3, "person 1", d.WriteUrgent)
	add(4, "person 2", d.WriteUrgent)
	close(hold)
	wg.Wait()
	if got := fmt.Sprint(order); got != "[person 1 person 2 job 1 job 2]" {
		t.Errorf("order was %s", got)
	}
}

// Someone who gives up leaves the queue, and those behind still get a turn.
func TestGiveUpWaiting(t *testing.T) {
	d := openTest(t)
	hold, held := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		d.Write(context.Background(), func(*sql.Tx) error { close(held); <-hold; return nil })
	})
	<-held
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { gone <- d.ExecUrgent(ctx, `DELETE FROM sessions`) }()
	until(t, "a person waits", func() bool { return waiting(&d.turn) == 1 })
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	close(hold)
	wg.Wait()
	if err := d.Exec(context.Background(), `DELETE FROM sessions`); err != nil {
		t.Error(err)
	}
}

// However turns are taken and given up, only one writer is in at a time and
// none is forgotten.
func TestTurnUnderLoad(t *testing.T) {
	var x turn
	var in, took atomic.Int64
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			for k := range 50 {
				ctx, cancel := context.Background(), context.CancelFunc(func() {})
				if (i+k)%3 == 0 {
					ctx, cancel = context.WithTimeout(ctx, time.Duration(k)*time.Microsecond)
				}
				if x.take(ctx, i%5 == 0) == nil {
					if in.Add(1) != 1 {
						t.Error("two writers at once")
					}
					took.Add(1)
					in.Add(-1)
					x.give()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if x.busy || waiting(&x) != 0 || took.Load() == 0 {
		t.Errorf("left busy=%v, waiting=%d, took=%d", x.busy, waiting(&x), took.Load())
	}
}
