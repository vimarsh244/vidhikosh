package jobs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
)

func open(t *testing.T) (*db.DB, *Queue) {
	t.Helper()
	d := db.New()
	if err := d.Use(filepath.Join(t.TempDir(), "a.db"), true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d, New(d, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func run(t *testing.T, q *Queue) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

func count(t *testing.T, d *db.DB, where string) (n int) {
	t.Helper()
	if err := d.Read().QueryRow(`SELECT count(*) FROM jobs WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func workers(n int) func() int { return func() int { return n } }

type resting time.Duration

func (resting) Error() string            { return "left alone" }
func (r resting) RetryIn() time.Duration { return time.Duration(r) }

// When one site is down, its other jobs are not tried, none of them uses up an
// attempt, and other sites' jobs go on.
func TestSiteDownHoldsBackOnlyItsJobs(t *testing.T) {
	d, q := open(t)
	ctx := context.Background()
	var down, up atomic.Int32
	q.Register("fetch", workers(4), nil, func(_ context.Context, j Job) error {
		if strings.HasPrefix(j.Key, "down|") {
			down.Add(1)
			return fmt.Errorf("get: %w", resting(time.Hour))
		}
		up.Add(1)
		return nil
	})
	q.PerGroup("fetch", 2)
	for i := range 40 {
		q.Enqueue(ctx, "fetch", fmt.Sprint("down|", i), nil, Opt{Priority: 9})
		q.Enqueue(ctx, "fetch", fmt.Sprint("up|", i), nil, Opt{})
	}
	stop := run(t, q)
	until(t, "the other site's jobs are done", func() bool { return up.Load() == 40 })
	stop()
	if n := down.Load(); n < 1 || n > 2 {
		t.Errorf("the site that is down was tried %d times", n)
	}
	if n := count(t, d, `key LIKE 'down|%' AND state='queued' AND attempts=0`); n != 40 {
		t.Errorf("%d of 40 jobs still wait with every attempt left", n)
	}
}

func TestPauseEnds(t *testing.T) {
	_, q := open(t)
	q.Register("fetch", workers(1), nil, nil)
	k := q.kinds["fetch"]
	if !k.pause("a|", 50*time.Millisecond) || k.pause("a|", time.Millisecond) || len(k.resting()) != 1 {
		t.Error("not paused once")
	}
	time.Sleep(60 * time.Millisecond)
	if len(k.resting()) != 0 || len(k.paused) != 0 {
		t.Error("still paused")
	}
}

// Queueing on a timer must not cut short the wait after a failure; a person's
// request does.
func TestKeepLeavesTheWait(t *testing.T) {
	d, q := open(t)
	ctx := context.Background()
	q.Register("backfill", workers(1), nil, nil)
	q.Attempts("backfill", 1000)
	wait := `state='queued' AND max_attempts=1000 AND run_at>` + fmt.Sprint(time.Now().Add(30*time.Minute).Unix())
	for _, o := range []Opt{{Delay: time.Hour}, {Keep: true}, {Keep: true}} {
		if err := q.Enqueue(ctx, "backfill", "a", nil, o); err != nil {
			t.Fatal(err)
		}
	}
	if count(t, d, wait) != 1 || count(t, d, `1`) != 1 {
		t.Error("the timer changed a waiting job")
	}
	q.Enqueue(ctx, "backfill", "a", nil, Opt{})
	if count(t, d, wait) != 0 || count(t, d, `1`) != 1 {
		t.Error("a person's request did not bring it forward")
	}
}

// A job that ends while writes are paused is still recorded once they resume.
// Otherwise it stays "running", and its key and place are lost until a restart.
func TestEndIsRecordedAfterAPause(t *testing.T) {
	d, q := open(t)
	q.Register("x", workers(1), nil, func(context.Context, Job) error { d.SetWritable(false); return nil })
	q.Enqueue(context.Background(), "x", "k", nil, Opt{})
	run(t, q)
	until(t, "writes pause", func() bool { return !d.Writable() })
	time.Sleep(50 * time.Millisecond)
	if count(t, d, `state='running'`) != 1 {
		t.Fatal("the test did not catch the job at its end")
	}
	d.SetWritable(true)
	until(t, "the job is done", func() bool { return count(t, d, `state='done'`) == 1 })
}

func TestLimit(t *testing.T) {
	d, q := open(t)
	q.Register("x", workers(1), nil, func(ctx context.Context, _ Job) error { <-ctx.Done(); return ctx.Err() })
	q.Limit("x", 20*time.Millisecond)
	q.Enqueue(context.Background(), "x", "k", nil, Opt{})
	run(t, q)
	until(t, "the job is stopped and waits", func() bool { return count(t, d, `state='queued' AND attempts=1 AND error LIKE '%deadline%'`) == 1 })
}
