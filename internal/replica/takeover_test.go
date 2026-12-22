package replica

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/disk"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

func init() { tidyAfter = 2 * time.Second }

// The follower tidies old files some time after it opens a copy. If a restore
// is running just then, its half-written file must be left alone.
func TestTidyingLeavesARunningRestoreAlone(t *testing.T) {
	b := newBucket(t)
	old := b.must(t, time.Hour)
	for n := range 20 {
		old.put(fmt.Sprint("k", n))
	}
	nw := b.must(t, time.Hour)
	if err := old.m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitRole(t, nw, Writer, 10*time.Second)
	defer nw.m.Stop(context.Background())
	// Everything a restore may be writing right now, made after the follower's
	// tidying was planned.
	p := filepath.Join(nw.dir, "app-00000000.db.tmp")
	if err := os.WriteFile(p, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(tidyAfter + time.Second)
	if _, err := os.Stat(p); err != nil {
		t.Fatal("tidying removed a file that a restore was still writing: ", err)
	}
	var left []string
	ents, _ := os.ReadDir(nw.dir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".db") {
			left = append(left, e.Name())
		}
	}
	if len(left) != 1 {
		t.Fatalf("old copies were kept: %v", left)
	}
}

// slow is a bucket that takes in nothing until it is let go.
type slow struct {
	litestream.ReplicaClient
	hold    chan struct{}
	waiting *atomic.Int32
}

func (s slow) WriteLTXFile(ctx context.Context, level int, a, b ltx.TXID, r io.Reader) (*ltx.FileInfo, error) {
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	select {
	case <-s.hold:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.ReplicaClient.WriteLTXFile(ctx, level, a, b, r)
}

func (b bucket) slow() (bucket, *atomic.Int32, func()) {
	var n atomic.Int32
	hold, from := make(chan struct{}), b.client
	b.client = func(p string) litestream.ReplicaClient { return slow{from(p), hold, &n} }
	return b, &n, sync.OnceFunc(func() { close(hold) })
}

func (b bucket) marker(t *testing.T) (x Marker) {
	t.Helper()
	d, _, err := storage.ReadAll(context.Background(), b.store, markerKey, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(d, &x); err != nil {
		t.Fatal(err)
	}
	return x
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still waiting: ", what)
		}
	}
}

func filled(t *testing.T, b bucket, n int) {
	t.Helper()
	a := b.must(t, time.Hour)
	for i := range n {
		if err := a.put(fmt.Sprint("k", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// People can write while the first full copy is on its way to the bucket, and
// what they wrote is there after a clean stop.
func TestWritesDoNotWaitForTheFirstCopy(t *testing.T) {
	b := newBucket(t)
	filled(t, b, 20)
	was := b.marker(t)
	sb, waiting, release := b.slow()
	defer release()
	a := sb.must(t, time.Hour)
	if r := a.m.Status().Role; r != Writer {
		t.Fatal(r)
	}
	if err := a.put("early"); err != nil {
		t.Fatal(err)
	}
	until(t, "the first copy to start", func() bool { return waiting.Load() > 0 })
	if err := a.put("during"); err != nil {
		t.Fatal(err)
	}
	if now := b.marker(t); now.Generation != was.Generation {
		t.Fatal("the marker names a copy that is not whole")
	}
	done := make(chan error, 1)
	go func() { done <- a.m.Stop(context.Background()) }()
	time.Sleep(300 * time.Millisecond)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if now := b.marker(t); now.Generation <= was.Generation || now.ID != was.ID {
		t.Fatalf("the marker still names %+v", now)
	}
	c := b.must(t, time.Hour)
	defer c.m.Stop(context.Background())
	if n := len(c.keys(t)); n != 22 {
		t.Fatalf("got %d rows, want 22", n)
	}
}

// If it dies before that copy is whole, everything from before is still there.
func TestCrashDuringTheFirstCopy(t *testing.T) {
	b := newBucket(t)
	filled(t, b, 20)
	sb, waiting, release := b.slow()
	a := sb.must(t, time.Hour)
	a.put("lost")
	until(t, "the first copy to start", func() bool { return waiting.Load() > 0 })
	a.kill()
	c := b.must(t, time.Hour)
	waitRole(t, c, Writer, 15*time.Second)
	defer c.m.Stop(context.Background())
	if n := len(c.keys(t)); n != 20 {
		t.Fatalf("got %d rows, want 20", n)
	}
	if err := c.put("after"); err != nil {
		t.Fatal(err)
	}
	until(t, "a full copy", func() bool { return !c.m.owes() })
	now := b.marker(t)
	// The old one's copy arrives late. It must not be taken for the current one.
	release()
	time.Sleep(500 * time.Millisecond)
	if x := b.marker(t); x != now {
		t.Fatalf("the marker went from %+v to %+v", now, x)
	}
}

func (b bucket) saving(t *testing.T, live, saved string) *inst {
	t.Helper()
	d := db.New()
	i := &inst{New(Options{DB: d, Dir: live, Saved: saved, Store: b.store, Client: b.client, TTL: 2 * time.Second,
		Settings: func() SyncSettings { return SyncSettings{Interval: time.Hour} }, Fatal: func(err error) { t.Log(err) },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}), d, live}
	if err := i.m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return i
}

// With the live database in memory, a clean stop leaves a copy to start from.
func TestStartsFromTheSavedCopy(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)
	saved := t.TempDir()
	// Which copy was used is told by a row that only the one on disk has.
	mark := func() {
		t.Helper()
		x := db.New()
		if err := x.Use(filepath.Join(saved, "app.db"), true, false); err != nil {
			t.Fatal(err)
		}
		if err := x.Exec(ctx, `INSERT OR REPLACE INTO settings(key,value,updated_at) VALUES('from-disk','v',1)`); err != nil {
			t.Fatal(err)
		}
		x.Close()
	}
	a := b.saving(t, t.TempDir(), saved)
	for n := range 30 {
		a.put(fmt.Sprint("k", n))
	}
	if err := a.m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	mark()
	c := b.saving(t, t.TempDir(), saved)
	got := c.keys(t)
	if got["from-disk"] != 1 || len(got) != 31 {
		t.Fatalf("did not start from the saved copy: %d rows", len(got))
	}
	if err := c.put("more"); err != nil {
		t.Fatal(err)
	}
	if err := c.m.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	t.Run("not after a restart of the machine", func(t *testing.T) {
		p := filepath.Join(saved, "state.json")
		was, _ := os.ReadFile(p)
		os.WriteFile(p, []byte(strings.Replace(string(was), disk.Boot(), "another", 1)), 0o600)
		x := b.saving(t, t.TempDir(), saved)
		defer x.m.Stop(ctx)
		if n := len(x.keys(t)); n != 32 {
			t.Fatalf("%d rows", n)
		}
	})
	t.Run("not after another copy of the app wrote", func(t *testing.T) {
		mark()
		y := b.saving(t, t.TempDir(), t.TempDir())
		y.put("elsewhere")
		if err := y.m.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		x := b.saving(t, t.TempDir(), saved)
		defer x.m.Stop(ctx)
		if x.keys(t)["elsewhere"] == 0 {
			t.Fatal("started from an old copy")
		}
	})
}

// A follower whose copy is still current writes to it, and otherwise does not.
func TestFollowerUsesItsCopyOnlyIfCurrent(t *testing.T) {
	ctx := context.Background()
	for _, late := range []bool{false, true} {
		b := newBucket(t)
		a := b.must(t, time.Hour)
		a.put("k")
		if err := a.m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		f := b.must(t, time.Hour)
		p := f.d.Path()
		if late {
			a.put("late")
			a.m.Sync(ctx)
		}
		a.kill()
		waitRole(t, f, Writer, 15*time.Second)
		if same := f.d.Path() == p; same == late {
			t.Errorf("written after the copy: %v, copy used: %v", late, same)
		}
		if n := len(f.keys(t)); (n == 2) != late {
			t.Errorf("%d rows", n)
		}
		if err := f.put("x"); err != nil {
			t.Error(err)
		}
		if err := f.m.Stop(ctx); err != nil {
			t.Error(err)
		}
	}
}
