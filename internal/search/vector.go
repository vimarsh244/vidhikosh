package search

import (
	"context"
	"sync"
)

// vectorCache holds embeddings in memory once they are enabled.
type vectorCache struct {
	mu   sync.Mutex
	load bool
}

func (v *vectorCache) reset() { v.mu.Lock(); v.load = false; v.mu.Unlock() }

// hybrid merges word search with meaning search. It is replaced in the
// embeddings milestone; until then it leaves the ranking alone.
func (x *Index) hybrid(context.Context, Query, []rankedDoc) ([]rankedDoc, bool) { return nil, false }
