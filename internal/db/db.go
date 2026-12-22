// Package db wraps the SQLite file that holds everything except documents
// and the search index. The file can be swapped underneath a running server:
// a follower replaces its copy while it waits to become the writer.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // driver
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrReadOnly is returned for writes while this instance is not the writer.
var ErrReadOnly = errors.New("this instance is read-only while another one finishes; try again in a few seconds")

// ErrNotOpen means no database has been opened yet.
var ErrNotOpen = errors.New("database is not open yet")

type handles struct {
	path        string
	read, write *sql.DB
	unpin       func()
}

func (h *handles) close() {
	if h == nil {
		return
	}
	h.read.Close()
	if h.write != nil {
		h.write.Close()
	}
	if h.unpin != nil {
		h.unpin() // last: closing any copy of the file drops SQLite's locks
	}
}

// DB is the application database.
type DB struct {
	// Pin, if set before the first Use, keeps the file in memory and says so
	// here. A file in a memory file system can be swapped out to a slow disk.
	Pin *slog.Logger

	mu       sync.RWMutex
	h        *handles
	writable atomic.Bool

	schema fs.FS // migrations/*.sql

	turn    turn
	changes atomic.Int64 // committed write transactions since open
	urgent  atomic.Int64 // unix nanos of the oldest unsynced urgent write, or 0
}

// New returns a DB with no file open.
func New() *DB { return &DB{schema: migrations} }

// NewWith returns a DB with its own migrations, in a folder of that name.
func NewWith(schema fs.FS) *DB { return &DB{schema: schema} }

func dsn(path string, readonly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "cache_size(-32000)")
	q.Add("_pragma", "mmap_size(2147418112)") // the most SQLite takes
	if readonly {
		q.Add("_pragma", "query_only(1)")
	} else {
		// Litestream owns checkpoints when the file is replicated.
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_txlock", "immediate")
	}
	return "file:" + path + "?" + q.Encode()
}

// Use opens path and makes it current. The previous file, if any, stays open
// briefly so requests in flight can finish.
func (d *DB) Use(path string, writable, replicated bool) error {
	h := &handles{path: path}
	if writable {
		s := dsn(path, false)
		if replicated {
			s += "&_pragma=wal_autocheckpoint(0)"
		}
		w, err := sql.Open("sqlite", s)
		if err != nil {
			return err
		}
		w.SetMaxOpenConns(1)
		w.SetConnMaxIdleTime(0)
		if err := w.Ping(); err != nil {
			w.Close()
			return fmt.Errorf("open %s: %w", path, err)
		}
		h.write = w
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		h.close()
		return err
	}
	r.SetMaxOpenConns(16)
	r.SetMaxIdleConns(8)
	h.read = r
	if err := r.Ping(); err != nil {
		h.close()
		return fmt.Errorf("open %s: %w", path, err)
	}
	if d.Pin != nil {
		h.pin(d.Pin)
	}
	d.mu.Lock()
	old := d.h
	d.h = h
	d.mu.Unlock()
	d.writable.Store(writable)
	if old != nil {
		time.AfterFunc(20*time.Second, old.close)
	}
	return nil
}

// SetWritable turns writes on or off without touching the file.
func (d *DB) SetWritable(v bool) { d.writable.Store(v) }

// Writable reports whether this instance may write.
func (d *DB) Writable() bool { return d.writable.Load() }

// Path returns the current file.
func (d *DB) Path() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.h == nil {
		return ""
	}
	return d.h.path
}

// Read returns the read pool.
func (d *DB) Read() *sql.DB {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.h == nil {
		return closedDB
	}
	return d.h.read
}

var closedDB = func() *sql.DB {
	x, _ := sql.Open("sqlite", ":memory:")
	x.Close()
	return x
}()

// Write runs fn in a transaction. Writers are serialised in-process, so a
// transaction never waits on SQLite's own lock. Everyone else waits meanwhile,
// so fn must be quick: no network, and no query that reads a whole table.
func (d *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	return d.do(ctx, fn, false)
}

// WriteUrgent is Write for changes a person made and cannot redo. They go
// before background work, and are copied to the bucket within seconds.
func (d *DB) WriteUrgent(ctx context.Context, fn func(*sql.Tx) error) error {
	return d.do(ctx, fn, true)
}

// Exec is a one-statement Write.
func (d *DB) Exec(ctx context.Context, q string, args ...any) error {
	return d.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err })
}

// ExecUrgent is a one-statement WriteUrgent.
func (d *DB) ExecUrgent(ctx context.Context, q string, args ...any) error {
	return d.WriteUrgent(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err })
}

func (d *DB) do(ctx context.Context, fn func(*sql.Tx) error, urgent bool) error {
	if err := d.turn.take(ctx, urgent); err != nil {
		return err
	}
	defer d.turn.give()
	d.mu.RLock()
	h := d.h
	d.mu.RUnlock()
	if h == nil {
		return ErrNotOpen
	}
	if !d.writable.Load() || h.write == nil {
		return ErrReadOnly
	}
	tx, err := h.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.changes.Add(1)
	if urgent {
		d.urgent.CompareAndSwap(0, time.Now().UnixNano())
	}
	return nil
}

// Quiesce blocks new writes and waits for the current one, then returns.
func (d *DB) Quiesce() {
	d.writable.Store(false)
	d.turn.take(context.Background(), true)
	d.turn.give()
}

// Changes counts committed write transactions.
func (d *DB) Changes() int64 { return d.changes.Load() }

// UrgentSince returns when the oldest unsynced urgent write happened.
func (d *DB) UrgentSince() time.Time {
	n := d.urgent.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// ClearUrgent is called just before a sync starts.
func (d *DB) ClearUrgent() { d.urgent.Store(0) }

// Fold moves the write-ahead log into the file, so that the file alone is whole.
// Nothing else may have it open, and nothing may write it afterwards.
func (d *DB) Fold(ctx context.Context) error {
	d.mu.RLock()
	h := d.h
	d.mu.RUnlock()
	if h == nil || h.write == nil {
		return ErrNotOpen
	}
	var busy, a, b int
	if err := h.write.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &a, &b); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("the database is in use")
	}
	return nil
}

// Close closes the current file.
func (d *DB) Close() {
	d.writable.Store(false)
	d.mu.Lock()
	h := d.h
	d.h = nil
	d.mu.Unlock()
	h.close()
}

// Migrate applies pending migrations.
func (d *DB) Migrate(ctx context.Context) error {
	if err := d.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	names, err := fs.Glob(d.schema, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, n := range names {
		base := strings.TrimPrefix(n, "migrations/")
		var one int
		err := d.Read().QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name=?`, base).Scan(&one)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		body, err := fs.ReadFile(d.schema, n)
		if err != nil {
			return err
		}
		err = d.WriteUrgent(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?,?)`, base, time.Now().Unix())
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", base, err)
		}
	}
	return nil
}

// Placeholders returns "?,?,?" for n values.
func Placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
