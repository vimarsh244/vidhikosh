package db

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/vimarsh244/vidhikosh/internal/disk"
)

// pin keeps the file in memory while it is open.
func (h *handles) pin(log *slog.Logger) {
	p, err := disk.NewPin(h.path)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Hold(ctx, log, filepath.Base(h.path)) }()
	h.unpin = func() { cancel(); <-done; p.Close() }
}
