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
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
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
}

func (h *handles) close() {
	if h == nil {
		return
	}
	h.read.Close()
	if h.write != nil {
		h.write.Close()
	}
}

// DB is the application database.
type DB struct {
	mu       sync.RWMutex
	h        *handles
	writable atomic.Bool

	schema fs.FS // migrations/*.sql

	writeMu sync.Mutex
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
	q.Add("_pragma", "mmap_size(268435456)")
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
// transaction never waits on SQLite's own lock.
func (d *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	return d.do(ctx, fn, false)
}

// WriteUrgent is Write for changes a person made and cannot redo.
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
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.RLock()
	h := d.h
	d.mu.RUnlock()
	if h == nil {
		return ErrNotOpen
	}
	if !d.writable.Load() || h.write == nil {
		return ErrReadOnly
	}
	tx, err := d.begin(ctx, h.write)
	if err != nil {
		return err
	}
	defer slow(time.Now())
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

const (
	lockMost = 2 * time.Minute
	slowHold = 5 * time.Second
)

// begin waits for SQLite's own lock. Only Litestream holds it against us, while
// it copies the log into the file. On a busy disk that takes longer than
// SQLite's ten seconds; nothing has been done yet, so asking again is safe.
func (d *DB) begin(ctx context.Context, w *sql.DB) (*sql.Tx, error) {
	for end := time.Now().Add(lockMost); ; {
		tx, err := w.BeginTx(ctx, nil)
		if err == nil && !d.writable.Load() {
			tx.Rollback()
			return nil, ErrReadOnly // the lease went while we waited
		}
		var e *sqlite.Error
		if !errors.As(err, &e) || e.Code()&0xff != 5 || time.Now().After(end) || ctx.Err() != nil { // 5 is SQLITE_BUSY
			return tx, err
		}
	}
}

// slow names a write that kept everyone else waiting.
func slow(start time.Time) {
	held := time.Since(start)
	if held < slowHold {
		return
	}
	pc := make([]uintptr, 12)
	fs := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := fs.Next()
		if !strings.Contains(f.Function, "/internal/db.") || !more {
			slog.Warn("a database write kept others waiting", "held", held.Round(time.Millisecond), "by", f.Function[strings.LastIndexByte(f.Function, '/')+1:], "line", f.Line)
			return
		}
	}
}

// Quiesce blocks new writes and waits for the current one, then returns.
func (d *DB) Quiesce() {
	d.writable.Store(false)
	d.writeMu.Lock()
	d.writeMu.Unlock() //nolint:staticcheck // waiting only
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
