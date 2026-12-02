package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
)

func TestQueue(t *testing.T) {
	d := db.New()
	if err := d.Use(filepath.Join(t.TempDir(), "a.db"), true, false); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q := New(d, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var ok, perm atomic.Int32
	one := func() int { return 2 }
	q.Register("ok", one, nil, func(context.Context, Job) error { ok.Add(1); return nil })
	q.Register("perm", one, nil, func(context.Context, Job) error { perm.Add(1); return Permanent{errors.New("no")} })
	q.Register("panic", one, nil, func(context.Context, Job) error { panic("x") })
	for i := 0; i < 3; i++ {
		q.Enqueue(ctx, "ok", "same", nil, Opt{Delay: 10 * time.Second})
	}
	q.Enqueue(ctx, "ok", "same", nil, Opt{}) // brings it forward
	q.Enqueue(ctx, "ok", "", nil, Opt{})
	q.Enqueue(ctx, "perm", "p", nil, Opt{})
	q.Enqueue(ctx, "panic", "p", nil, Opt{})
	// A job left running by a crash.
	d.Exec(ctx, `INSERT INTO jobs(kind,state,run_at,created_at) VALUES('ok','running',0,0)`)
	done := make(chan struct{})
	go func() { q.Run(ctx); close(done) }()
	time.Sleep(700 * time.Millisecond)
	cancel()
	<-done
	if ok.Load() != 3 || perm.Load() != 1 {
		t.Fatalf("ok %d perm %d", ok.Load(), perm.Load())
	}
	var failed, queued int
	d.Read().QueryRow(`SELECT count(*) FROM jobs WHERE state='failed'`).Scan(&failed)
	d.Read().QueryRow(`SELECT count(*) FROM jobs WHERE state='queued' AND error LIKE 'panic%'`).Scan(&queued)
	if failed != 1 || queued != 1 {
		t.Fatalf("failed %d queued %d", failed, queued)
	}
	if n, err := q.Retry(context.Background(), ""); n != 1 || err != nil {
		t.Fatal(n, err)
	}
}
