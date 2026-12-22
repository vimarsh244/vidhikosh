package search

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// The local index is used again only after a clean stop on a machine that has
// not restarted since. Otherwise the snapshot in the bucket is.
func TestLocalIndexIsUsedOnlyAfterACleanStop(t *testing.T) {
	ctx := context.Background()
	s, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	open := func(store storage.Store) *Index {
		t.Helper()
		x := New(dir, nil, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := x.Open(ctx); err != nil {
			t.Fatal(err)
		}
		return x
	}
	set := func(x *Index, v int64) {
		t.Helper()
		if err := x.write(ctx, func(tx *sql.Tx) error { return setMeta(ctx, tx, "seq", v) }); err != nil {
			t.Fatal(err)
		}
	}
	want := func(x *Index, v int64, why string) {
		t.Helper()
		if n := x.metaInt("seq"); n != v {
			t.Errorf("%s: index is at %d, want %d", why, n, v)
		}
	}
	x := open(s)
	set(x, 1)
	if err := x.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	set(x, 2)
	x.Close()
	x.Keep()

	x = open(s)
	want(x, 2, "clean stop")
	x.Close()

	x = open(s)
	want(x, 1, "crash")
	set(x, 3)
	x.Close()
	x.Keep()
	if err := os.WriteFile(filepath.Join(dir, "kept"), []byte("another boot"), 0o600); err != nil {
		t.Fatal(err)
	}

	x = open(s)
	want(x, 1, "the machine restarted")
	set(x, 4)
	x.Close()

	x = open(nil)
	want(x, 4, "no bucket to download from")
	x.Close()
}

func TestNotOpenYet(t *testing.T) {
	x := New(t.TempDir(), nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := x.Search(context.Background(), Query{Text: "tax"}, nil); err == nil {
		t.Error("searched an index that is not open")
	}
	x.Suggest(context.Background(), "tax")
	x.Status(context.Background())
}
