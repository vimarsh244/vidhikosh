package db

import (
	"context"
	"sync"
)

// turn lets one writer in at a time. A person waiting at a button goes before
// background work, however much of that is queued.
type turn struct {
	mu           sync.Mutex
	busy         bool
	people, rest []chan struct{}
}

// take waits for the turn, or until ctx ends.
func (t *turn) take(ctx context.Context, person bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	if !t.busy {
		t.busy = true
		t.mu.Unlock()
		return nil
	}
	c := make(chan struct{})
	q := &t.rest
	if person {
		q = &t.people
	}
	*q = append(*q, c)
	t.mu.Unlock()
	select {
	case <-c:
		return nil
	case <-ctx.Done():
	}
	t.mu.Lock()
	for i, x := range *q {
		if x == c {
			*q = append((*q)[:i], (*q)[i+1:]...)
			t.mu.Unlock()
			return ctx.Err()
		}
	}
	t.mu.Unlock()
	// The turn came at the same moment; pass it on.
	t.give()
	return ctx.Err()
}

// give passes the turn to whoever is next.
func (t *turn) give() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, q := range []*[]chan struct{}{&t.people, &t.rest} {
		if len(*q) > 0 {
			close((*q)[0])
			*q = (*q)[1:]
			return
		}
	}
	t.busy = false
}
