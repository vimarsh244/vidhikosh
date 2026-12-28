package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Another connection to the file, as Litestream has, may hold SQLite's lock for
// longer than SQLite waits. The write then waits too, instead of failing.
func TestWaitsForAnotherConnection(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "a.db")
	d := New()
	if err := d.Use(p, true, false); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Exec(ctx, `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	// SQLite's own patience is ten seconds; the test has less.
	d.h.write.Exec(`PRAGMA busy_timeout=20`)
	other, err := sql.Open("sqlite", "file:"+p+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	hold := func() *sql.Tx {
		tx, err := other.Begin()
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	tx := hold()
	time.AfterFunc(300*time.Millisecond, func() { tx.Rollback() })
	start := time.Now()
	if err := d.Exec(ctx, `INSERT INTO t VALUES(1)`); err != nil || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	// It gives up when its caller does.
	tx = hold()
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := d.Exec(short, `INSERT INTO t VALUES(2)`); err == nil {
		t.Error("wrote through another's lock")
	}
	// Losing the lease while waiting must not end in a write.
	time.AfterFunc(100*time.Millisecond, func() { d.SetWritable(false); tx.Rollback() })
	if err := d.Exec(ctx, `INSERT INTO t VALUES(3)`); !errors.Is(err, ErrReadOnly) {
		t.Error(err)
	}
	var n int
	if d.Read().QueryRow(`SELECT count(*) FROM t`).Scan(&n); n != 1 {
		t.Errorf("%d rows", n)
	}
}

func holdUp(start time.Time) { slow(start) }

func TestSlowWriteIsNamed(t *testing.T) {
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	defer slog.SetDefault(old)
	holdUp(time.Now())
	if b.Len() > 0 {
		t.Error("a quick write was reported")
	}
	holdUp(time.Now().Add(-time.Minute))
	if s := b.String(); !strings.Contains(s, "held=1m0") || !strings.Contains(s, "by=testing.tRunner") {
		t.Error(s)
	}
}
