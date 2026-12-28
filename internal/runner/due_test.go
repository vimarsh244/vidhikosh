package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

const week = 7 * 24 * time.Hour

func TestWaitGrows(t *testing.T) {
	for _, c := range []struct {
		n       int
		refused bool
		every   time.Duration
		want    time.Duration
	}{
		{1, false, week, 10 * time.Minute},
		{2, false, week, 20 * time.Minute},
		{4, false, week, 80 * time.Minute},
		{9, false, week, retryMost},
		{5000, false, time.Hour, retryMost},
		{1, true, 4 * time.Hour, 4 * time.Hour},
		{3, true, 4 * time.Hour, 16 * time.Hour},
		{9, true, 4 * time.Hour, refuseMost},
		{9, true, week, week},
	} {
		if got := wait(c.n, c.refused, c.every); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestAfter(t *testing.T) {
	now := time.Now()
	row := Row{Every: 4 * time.Hour, Failures: 3}
	down := errors.New("connection reset by peer")
	for name, c := range map[string]struct {
		err      error
		moved    bool
		failures int
		min, max time.Duration
	}{
		"down again":            {down, false, 4, 80 * time.Minute, 89 * time.Minute},
		"got somewhere":         {down, true, 1, 10 * time.Minute, 12 * time.Minute},
		"refused":               {httpx.StatusError{Status: 403}, false, 4, 24 * time.Hour, 27 * time.Hour},
		"left alone for longer": {&httpx.Resting{Until: now.Add(5 * time.Hour)}, true, 1, 299 * time.Minute, 301 * time.Minute},
		"our own trouble":       {ours{}, false, 4, 9 * time.Minute, 11 * time.Minute},
	} {
		n, at := after(row, fmt.Errorf("get: %w", c.err), c.moved, now)
		if d := at.Sub(now); n != c.failures || d < c.min || d > c.max {
			t.Errorf("%s: %d failures, wait %s", name, n, d)
		}
	}
	if n, _ := after(row, nil, false, now); n != 0 {
		t.Error("a good run keeps the count")
	}
	if !(Row{Every: week, LastRun: now.Add(-week)}).due() || (Row{Every: week, LastRun: now}).due() ||
		(Row{Every: time.Hour, Failures: 1, RetryAt: now.Add(time.Minute)}).due() || !(Row{Every: week, LastRun: now, Failures: 1}).due() {
		t.Error("due")
	}
}

type ours struct{}

func (ours) Error() string          { return "no agent is connected" }
func (ours) RetryIn() time.Duration { return 10 * time.Minute }

// newRunner has one source, x-a, which reads what serve gives.
func newRunner(t *testing.T, serve http.HandlerFunc) (*Runner, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		serve(w, r)
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := db.New()
	if err := d.Use(filepath.Join(t.TempDir(), "a.db"), true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := httpx.New(httpx.Options{UserAgent: "x", AllowPrivate: true, Delay: time.Millisecond, Rest: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	q := jobs.New(d, log)
	st := settings.New(d, strings.Repeat("k", 40))
	lib := &library.Library{DB: d, Queue: q, Client: c, Settings: st, Log: log, OnChange: func() {}}
	r := &Runner{DB: d, Lib: lib, Queue: q, Client: c, Settings: st, Log: log}
	lib.RegisterJobs(func(ctx context.Context, key string) (sources.Source, *sources.Env, error) {
		return r.Resolve(ctx, key)
	})
	r.RegisterJobs()
	if _, err := r.SaveCustom(ctx, "x-a", "listing", "A", map[string]string{"url": srv.URL + "/list", "row": "li"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Update(ctx, "x-a", true, 4*time.Hour, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	return r, &n
}

func (r *Runner) row(t *testing.T) Row {
	t.Helper()
	x, err := r.Row(context.Background(), "x-a")
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func about(t *testing.T, what string, at time.Time, want time.Duration) {
	t.Helper()
	if d := time.Until(at); d < want-time.Minute || d > want+want/8 {
		t.Errorf("%s: waits %s, want about %s", what, d.Round(time.Second), want)
	}
}

// A site that is down is asked less and less often, by the timer; a person's
// request goes through at once; and one good run forgets it all.
func TestFailingSourceBacksOff(t *testing.T) {
	var up atomic.Bool
	r, n := newRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(502)
			return
		}
		io.WriteString(w, `<ul><li><a href="/1.pdf">Notification one</a></li></ul>`)
	})
	ctx := context.Background()
	timer, person := runJob{Key: "x-a", Timer: true}, runJob{Key: "x-a"}
	if err := r.discover(ctx, timer); err != nil {
		t.Fatal(err)
	}
	x := r.row(t)
	if x.Failures != 1 || x.LastError == "" || x.Alarm != "" || x.LastRun.IsZero() || n.Load() != 3 {
		t.Fatalf("%+v after %d requests", x, n.Load())
	}
	about(t, "first failure", x.RetryAt, retryFirst)
	// A run queued before that one ended finds nothing to do.
	if err := r.discover(ctx, timer); err != nil || n.Load() != 3 {
		t.Fatalf("%v, %d requests", err, n.Load())
	}
	if err := r.discover(ctx, person); err != nil || n.Load() <= 3 {
		t.Fatalf("%v, %d requests", err, n.Load())
	}
	x = r.row(t)
	if x.Failures != 2 {
		t.Fatalf("%+v", x)
	}
	about(t, "second failure", x.RetryAt, 2*retryFirst)
	up.Store(true)
	if err := r.discover(ctx, person); err != nil {
		t.Fatal(err)
	}
	if x = r.row(t); x.Failures != 0 || x.LastError != "" || x.LastCount != 1 || x.LastOK.IsZero() || x.due() {
		t.Fatalf("%+v", x)
	}
}

// A run that uses up its time is recorded. Before, it was not, so the source
// stayed due and the same run started again at once, for ever.
func TestRunOutOfTimeIsRecorded(t *testing.T) {
	old := runMost
	runMost = 300 * time.Millisecond
	defer func() { runMost = old }()
	r, _ := newRunner(t, func(_ http.ResponseWriter, q *http.Request) { <-q.Context().Done() })
	if err := r.discover(context.Background(), runJob{Key: "x-a", Timer: true}); err != nil {
		t.Fatal(err)
	}
	x := r.row(t)
	if x.LastRun.IsZero() || !strings.Contains(x.LastError, "stopped after") || x.Failures != 1 || x.due() {
		t.Fatalf("%+v", x)
	}
	// Being shut down is not a failure, and the queue runs it again.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := r.discover(ctx, runJob{Key: "x-a"}); !errors.Is(err, context.Canceled) || r.row(t).Failures != 1 {
		t.Fatal(err)
	}
}

func TestRefusedSourceWaitsItsTurn(t *testing.T) {
	r, n := newRunner(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
	if err := r.discover(context.Background(), runJob{Key: "x-a", Timer: true}); err != nil {
		t.Fatal(err)
	}
	x := r.row(t)
	if x.Alarm != "the site refused this server (HTTP 403)" || n.Load() != 1 {
		t.Fatalf("%+v after %d requests", x, n.Load())
	}
	about(t, "refused", x.RetryAt, 4*time.Hour)
}
