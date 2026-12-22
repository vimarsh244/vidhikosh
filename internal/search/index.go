// Package search is the full-text index. It lives in its own SQLite file that
// can always be rebuilt from the catalogue and page text.
package search

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite" // driver

	"github.com/vimarsh244/vidhikosh/internal/disk"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// schemaVersion changes when the layout does; older snapshots are ignored.
const schemaVersion = 1

const (
	pointerKey = "db/search/latest.json"
	snapPrefix = "db/search/"
)

// Two full-text tables: one small one over titles, so common words rank
// quickly, and one over every page. Neither stores text; page text for
// snippets is kept compressed beside them.
const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS docs(
  id INTEGER PRIMARY KEY, title TEXT, number TEXT, kind TEXT, law TEXT, authority TEXT, court TEXT, bench TEXT, outcome TEXT,
  date TEXT, year TEXT, language TEXT, source TEXT, sources TEXT, pages INTEGER, created INTEGER);
CREATE INDEX IF NOT EXISTS docs_date ON docs(date);
CREATE TABLE IF NOT EXISTS page_rows(id INTEGER PRIMARY KEY, sha TEXT NOT NULL, page INTEGER NOT NULL, method TEXT, hash INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS page_body(id INTEGER PRIMARY KEY, body BLOB NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS title_fts USING fts5(title, number, summary, tags, content='', contentless_delete=1, tokenize="porter unicode61 remove_diacritics 1 categories 'L* N* Co Mn Mc'");
CREATE VIRTUAL TABLE IF NOT EXISTS page_fts USING fts5(title, body, tags, content='', contentless_delete=1, tokenize="porter unicode61 remove_diacritics 1 categories 'L* N* Co Mn Mc'");
CREATE TABLE IF NOT EXISTS terms(term TEXT PRIMARY KEY, n INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS embeddings(id INTEGER PRIMARY KEY, hash INTEGER NOT NULL, model TEXT NOT NULL, vec BLOB NOT NULL);
`

// A page's row number carries its document: doc<<pageBits | position. Ranking
// and counting therefore never join another table.
const pageBits = 14

// Index is the search index of one instance.
type Index struct {
	Dir   string
	Lib   *library.Library
	Store storage.Store // nil when there is no bucket
	Log   *slog.Logger

	mu    sync.RWMutex
	r, w  *sql.DB
	path  string
	wmu   sync.Mutex
	wake  chan struct{}
	enc   *zstd.Encoder
	dec   *zstd.Decoder
	state struct {
		sync.Mutex
		Seq      int64
		Behind   int64
		Busy     string
		LastSnap time.Time
		LastErr  string
	}
	vec   vectorCache
	facts facts
	// changed is what the open transaction does to facts, guarded by wmu.
	changed map[int64]fact
	// gen counts committed changes, so what is kept is never out of date.
	gen   atomic.Int64
	pin   *disk.Pin
	kept  kept // answers
	scans kept // sized by their rows, at 16 bytes each
}

// New builds an index rooted at dir.
func New(dir string, lib *library.Library, store storage.Store, log *slog.Logger) *Index {
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(2), zstd.WithDecoderMaxMemory(256<<20))
	return &Index{Dir: dir, Lib: lib, Store: store, Log: log, wake: make(chan struct{}, 1), enc: enc, dec: dec, kept: kept{most: 128}, scans: kept{most: 2 << 20}}
}

func open(path string, ro bool) (*sql.DB, error) {
	q := "?_pragma=busy_timeout(10000)&_pragma=cache_size(-64000)&_pragma=mmap_size(2147418112)&_pragma=temp_store(MEMORY)"
	if ro {
		q += "&_pragma=query_only(1)"
	} else {
		// Losing the index costs only time, so it need not be synced to disk.
		q += "&_pragma=journal_mode(WAL)&_pragma=synchronous(OFF)&_txlock=immediate"
	}
	d, err := sql.Open("sqlite", "file:"+path+q)
	if err != nil {
		return nil, err
	}
	if ro {
		d.SetMaxOpenConns(12)
		d.SetMaxIdleConns(8)
	} else {
		d.SetMaxOpenConns(1)
	}
	return d, d.Ping()
}

// Open uses the local index, else the newest snapshot, else starts empty.
func (x *Index) Open(ctx context.Context) error {
	if err := os.MkdirAll(x.Dir, 0o750); err != nil {
		return err
	}
	p := filepath.Join(x.Dir, "search.db")
	if x.Store != nil {
		// Without a clean stop the index may be ahead of a database that came
		// from the bucket, and it is never flushed, so after a power cut it may
		// be damaged. The snapshot is neither.
		b, _ := os.ReadFile(x.note())
		if was := string(b); was == "" || was != disk.Boot() {
			removeIndex(p)
		}
		os.Remove(x.note())
	}
	if _, err := os.Stat(p); err != nil && x.Store != nil {
		if err := x.download(ctx, p); err != nil && !errors.Is(err, storage.ErrNotFound) {
			x.Log.Warn("cannot use the search snapshot; the index will be rebuilt", "err", err)
		}
	}
	return x.use(p)
}

func (x *Index) note() string { return filepath.Join(x.Dir, "kept") }

// Keep says that the closed index matches the database as it was last synced,
// so the next start may use it.
func (x *Index) Keep() {
	if err := os.WriteFile(x.note(), []byte(disk.Boot()), 0o640); err != nil {
		x.Log.Warn("the search index will be downloaded again at the next start", "err", err)
	}
}

func removeIndex(p string) {
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(p + s)
	}
}

// inMemory keeps the index in memory until ctx ends. A word nobody has looked
// for lately would otherwise wait for the disk, for seconds if it is busy.
func (x *Index) inMemory(ctx context.Context) {
	x.mu.RLock()
	p := x.path
	x.mu.RUnlock()
	pin, err := disk.NewPin(p)
	if err != nil {
		return
	}
	x.mu.Lock()
	x.pin = pin // closed with the index
	x.mu.Unlock()
	pin.Hold(ctx, x.Log, "search index")
}

func (x *Index) use(p string) error {
	w, err := open(p, false)
	if err == nil {
		_, err = w.Exec(schema)
	}
	var v string
	if err == nil {
		w.QueryRow(`SELECT v FROM meta WHERE k='schema'`).Scan(&v)
	}
	if err != nil || (v != "" && v != strconv.Itoa(schemaVersion)) {
		if w != nil {
			w.Close()
		}
		x.Log.Warn("search index is from another version or damaged; rebuilding", "err", err)
		removeIndex(p)
		if w, err = open(p, false); err != nil {
			return err
		}
		if _, err = w.Exec(schema); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`INSERT INTO page_fts(page_fts, rank) VALUES('rank','bm25(0.4, 1.0, 0.0)')`,
		`INSERT INTO title_fts(title_fts, rank) VALUES('rank','bm25(8.0, 10.0, 2.0, 0.0)')`,
		`INSERT OR REPLACE INTO meta VALUES('schema','` + strconv.Itoa(schemaVersion) + `')`,
	} {
		if _, err := w.Exec(q); err != nil {
			return err
		}
	}
	r, err := open(p, true)
	if err != nil {
		return err
	}
	all, err := loadFacts(r)
	if err != nil {
		return err
	}
	x.facts.replace(all)
	x.mu.Lock()
	or, ow := x.r, x.w
	x.r, x.w, x.path = r, w, p
	x.mu.Unlock()
	x.gen.Add(1)
	x.vec.reset()
	if or != nil {
		time.AfterFunc(20*time.Second, func() { or.Close(); ow.Close() })
	}
	return nil
}

// Close closes the index.
func (x *Index) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.r != nil {
		x.r.Close()
		x.w.Close()
		x.r, x.w = nil, nil
		if x.pin != nil {
			x.pin.Close()
			x.pin = nil
		}
	}
}

// rd returns the index to read. Before it is open every read fails.
func (x *Index) rd() *sql.DB {
	x.mu.RLock()
	defer x.mu.RUnlock()
	if x.r == nil {
		return notOpen
	}
	return x.r
}

var notOpen = func() *sql.DB {
	d, _ := sql.Open("sqlite", ":memory:")
	d.Close()
	return d
}()

func (x *Index) write(ctx context.Context, fn func(*sql.Tx) error) error {
	x.wmu.Lock()
	defer x.wmu.Unlock()
	x.mu.RLock()
	w := x.w
	x.mu.RUnlock()
	if w == nil {
		return errors.New("search index is closed")
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	x.changed = map[int64]fact{}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	x.facts.apply(x.changed)
	x.gen.Add(1)
	return nil
}

// Wake prompts the index to look for changes.
func (x *Index) Wake() {
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// Run follows the catalogue's change log until ctx ends.
func (x *Index) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); x.inMemory(ctx) }()
	defer func() { <-done }()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if err := x.CatchUp(ctx); err != nil && ctx.Err() == nil {
			x.state.Lock()
			x.state.LastErr = err.Error()
			x.state.Unlock()
			x.Log.Warn("indexing", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-x.wake:
			// Let a burst of changes settle.
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		case <-t.C:
		}
	}
}

func (x *Index) metaInt(k string) int64 {
	var v string
	x.rd().QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

func setMeta(ctx context.Context, tx *sql.Tx, k string, v int64) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta VALUES(?,?)`, k, strconv.FormatInt(v, 10))
	return err
}

// CatchUp applies catalogue changes made since the index's position. If that
// position is not in the log, as after restoring an older database, every
// document is checked again.
func (x *Index) CatchUp(ctx context.Context) error {
	rd := x.Lib.DB.Read()
	seq, at := x.metaInt("seq"), x.metaInt("seq_at")
	if seq > 0 {
		var got int64
		err := rd.QueryRowContext(ctx, `SELECT at FROM change_log WHERE seq=?`, seq).Scan(&got)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && got != at) {
			x.Log.Info("search index does not match this database; checking every document")
			if err := x.rebuild(ctx); err != nil {
				return err
			}
			seq = x.metaInt("seq")
		} else if err != nil {
			return err
		}
	} else if x.metaInt("built") == 0 {
		if err := x.rebuild(ctx); err != nil {
			return err
		}
		seq = x.metaInt("seq")
	}
	for ctx.Err() == nil {
		rows, err := rd.QueryContext(ctx, `SELECT seq, document_id, at FROM change_log WHERE seq>? ORDER BY seq LIMIT 200`, seq)
		if err != nil {
			return err
		}
		var ids []int64
		have := map[int64]bool{}
		var lastSeq, lastAt int64
		n := 0
		for rows.Next() {
			var s, id, a int64
			if err := rows.Scan(&s, &id, &a); err != nil {
				rows.Close()
				return err
			}
			n++
			lastSeq, lastAt = s, a
			if !have[id] {
				have[id] = true
				ids = append(ids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n == 0 {
			break
		}
		for _, id := range ids {
			if err := x.Put(ctx, id); err != nil {
				return fmt.Errorf("document %d: %w", id, err)
			}
		}
		if err := x.write(ctx, func(tx *sql.Tx) error {
			if err := setMeta(ctx, tx, "seq", lastSeq); err != nil {
				return err
			}
			return setMeta(ctx, tx, "seq_at", lastAt)
		}); err != nil {
			return err
		}
		seq = lastSeq
		var max sql.NullInt64
		rd.QueryRowContext(ctx, `SELECT max(seq) FROM change_log`).Scan(&max)
		x.state.Lock()
		x.state.Seq, x.state.Behind, x.state.LastErr = seq, max.Int64-seq, ""
		x.state.Unlock()
	}
	x.state.Lock()
	x.state.Seq, x.state.Behind, x.state.LastErr = seq, 0, ""
	x.state.Unlock()
	return ctx.Err()
}

// rebuild indexes every document and drops the ones that are gone.
func (x *Index) rebuild(ctx context.Context) error {
	rd := x.Lib.DB.Read()
	var seq, at sql.NullInt64
	err := rd.QueryRowContext(ctx, `SELECT seq, at FROM change_log ORDER BY seq DESC LIMIT 1`).Scan(&seq, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	live := map[int64]bool{}
	rows, err := rd.QueryContext(ctx, `SELECT id FROM documents WHERE hidden=0 ORDER BY id`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
		live[id] = true
	}
	rows.Close()
	var gone []int64
	old, err := x.rd().QueryContext(ctx, `SELECT id FROM docs`)
	if err != nil {
		return err
	}
	for old.Next() {
		var id int64
		old.Scan(&id)
		if !live[id] {
			gone = append(gone, id)
		}
	}
	old.Close()
	for i, id := range append(ids, gone...) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := x.Put(ctx, id); err != nil {
			return err
		}
		if i%100 == 0 {
			x.state.Lock()
			x.state.Busy = fmt.Sprintf("rebuilding: %d of %d", i, len(ids))
			x.state.Unlock()
		}
	}
	x.state.Lock()
	x.state.Busy = ""
	x.state.Unlock()
	return x.write(ctx, func(tx *sql.Tx) error {
		if err := setMeta(ctx, tx, "seq", seq.Int64); err != nil {
			return err
		}
		if err := setMeta(ctx, tx, "seq_at", at.Int64); err != nil {
			return err
		}
		return setMeta(ctx, tx, "built", time.Now().Unix())
	})
}

// Reindex starts again from nothing.
func (x *Index) Reindex(ctx context.Context) error {
	if err := x.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE k IN ('seq','seq_at','built')`)
		return err
	}); err != nil {
		return err
	}
	x.Wake()
	return nil
}

func tag(k, v string) string {
	v = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, strings.ToLower(v))
	if v == "" {
		return ""
	}
	return "xq" + k + v + "xq"
}

// Put indexes one document, replacing what was there.
func (x *Index) Put(ctx context.Context, id int64) error {
	d, err := x.Lib.Get(ctx, id)
	gone := errors.Is(err, library.ErrNotFound) || (err == nil && d.Hidden)
	if err != nil && !gone {
		return err
	}
	var pages []library.DocPage
	var j library.Judgment
	var srcs []string
	if !gone {
		if pages, err = x.Lib.DocText(ctx, id); err != nil {
			return err
		}
		if j, _, err = x.Lib.JudgmentOf(ctx, id); err != nil {
			return err
		}
		seen, err := x.Lib.Sources(ctx, id)
		if err != nil {
			return err
		}
		for _, s := range seen {
			srcs = append(srcs, s.Source)
		}
	}
	return x.write(ctx, func(tx *sql.Tx) error {
		if err := remove(ctx, tx, id); err != nil {
			return err
		}
		x.changed[id] = fact{}
		if gone {
			_, err := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE id BETWEEN ? AND ?`, id<<pageBits, id<<pageBits|(1<<pageBits-1))
			return err
		}
		return x.insert(ctx, tx, d, j, srcs, pages)
	})
}

func remove(ctx context.Context, tx *sql.Tx, id int64) error {
	for _, q := range []string{
		`DELETE FROM page_fts WHERE rowid IN (SELECT id FROM page_rows WHERE id BETWEEN ?1 AND ?2)`,
		`DELETE FROM page_body WHERE id BETWEEN ?1 AND ?2`,
		`DELETE FROM page_rows WHERE id BETWEEN ?1 AND ?2`,
	} {
		if _, err := tx.ExecContext(ctx, q, id<<pageBits, id<<pageBits|(1<<pageBits-1)); err != nil {
			return err
		}
	}
	for _, q := range []string{`DELETE FROM title_fts WHERE rowid=?`, `DELETE FROM docs WHERE id=?`} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

func (x *Index) insert(ctx context.Context, tx *sql.Tx, d library.Document, j library.Judgment, srcs []string, pages []library.DocPage) error {
	year := ""
	if len(d.Date) >= 4 {
		year = d.Date[:4]
	}
	tags := []string{tag("law", d.Law), tag("kind", d.Kind), tag("year", year), tag("court", j.Court), tag("lang", d.Language), tag("bench", j.Bench), tag("outcome", j.Outcome), tag("auth", d.Authority)}
	for _, s := range srcs {
		tags = append(tags, tag("src", s))
	}
	tg := strings.Join(tags, " ")
	if _, err := tx.ExecContext(ctx, `INSERT INTO docs(id,title,number,kind,law,authority,court,bench,outcome,date,year,language,source,sources,pages,created) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Title, d.Number, d.Kind, d.Law, d.Authority, j.Court, j.Bench, j.Outcome, d.Date, year, d.Language, d.Source, strings.Join(srcs, " "), d.Pages, d.CreatedAt.Unix()); err != nil {
		return err
	}
	x.changed[d.ID] = fact{true, d.Law, d.Kind, j.Court, j.Bench, j.Outcome, year, d.Language, d.Authority, strings.Join(srcs, " "), d.Date, d.CreatedAt.Unix()}
	num := d.Number + " " + d.Meta["gazette_id"] + " " + j.CaseNumber
	if _, err := tx.ExecContext(ctx, `INSERT INTO title_fts(rowid,title,number,summary,tags) VALUES(?,?,?,?,?)`, d.ID, d.Title, num,
		d.Summary+" "+d.Authority+" "+d.Department+" "+j.Petitioner+" "+j.Respondent, tg); err != nil {
		return err
	}
	vocab := map[string]bool{}
	vocabWords(vocab, d.Title)
	for i, p := range pages {
		if i < 4 && p.Quality >= 50 {
			vocabWords(vocab, p.Text)
		}
	}
	st, err := tx.PrepareContext(ctx, `INSERT INTO terms VALUES(?,1) ON CONFLICT(term) DO UPDATE SET n=n+1`)
	if err != nil {
		return err
	}
	defer st.Close()
	for w := range vocab {
		if _, err := st.ExecContext(ctx, w); err != nil {
			return err
		}
	}
	n := int64(0)
	for _, p := range pages {
		if strings.TrimSpace(p.Text) == "" || n >= 1<<pageBits {
			continue
		}
		rid := d.ID<<pageBits | n
		n++
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_rows(id,sha,page,method,hash) VALUES(?,?,?,?,?)`, rid, p.File.SHA, p.N, p.Method, textHash(d.Title, p.Text)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_body(id,body) VALUES(?,?)`, rid, x.enc.EncodeAll([]byte(p.Text), nil)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_fts(rowid,title,body,tags) VALUES(?,?,?,?)`, rid, d.Title+" "+d.Number, p.Text, tg); err != nil {
			return err
		}
	}
	return nil
}

type pointer struct {
	Key    string    `json:"key"`
	Schema int       `json:"schema"`
	Seq    int64     `json:"seq"`
	Size   int64     `json:"size"`
	At     time.Time `json:"at"`
}

// Snapshot uploads a compact copy of the index.
func (x *Index) Snapshot(ctx context.Context) error {
	if x.Store == nil {
		return errors.New("there is no bucket")
	}
	tmp := filepath.Join(x.Dir, "snapshot.tmp")
	os.Remove(tmp)
	defer os.Remove(tmp)
	x.mu.RLock()
	r := x.r
	x.mu.RUnlock()
	if _, err := r.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		// query_only connections may not vacuum; use the writer.
		x.wmu.Lock()
		_, err = x.w.ExecContext(ctx, `VACUUM INTO ?`, tmp)
		x.wmu.Unlock()
		if err != nil {
			return err
		}
	}
	zp := tmp + ".zst"
	defer os.Remove(zp)
	if err := compress(tmp, zp); err != nil {
		return err
	}
	st, err := os.Stat(zp)
	if err != nil {
		return err
	}
	key := snapPrefix + time.Now().UTC().Format("20060102T150405") + ".zst"
	if err := x.Store.PutFile(ctx, key, zp, "application/zstd"); err != nil {
		return err
	}
	b, _ := json.Marshal(pointer{Key: key, Schema: schemaVersion, Seq: x.metaInt("seq"), Size: st.Size(), At: time.Now().UTC()})
	if _, err := x.Store.Put(ctx, pointerKey, b, "application/json", storage.Cond{}); err != nil {
		return err
	}
	x.state.Lock()
	x.state.LastSnap = time.Now()
	x.state.Unlock()
	// Keep the newest three.
	var keys []string
	x.Store.List(ctx, snapPrefix, func(o storage.Object) error {
		if strings.HasSuffix(o.Key, ".zst") {
			keys = append(keys, o.Key)
		}
		return nil
	})
	for i := 0; i < len(keys)-3; i++ {
		x.Store.Delete(ctx, keys[i])
	}
	return nil
}

func compress(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	z, err := zstd.NewWriter(out)
	if err != nil {
		return err
	}
	if _, err := io.Copy(z, in); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return out.Close()
}

// Pointer returns the newest snapshot's details.
func (x *Index) Pointer(ctx context.Context) (key string, size int64, at time.Time, err error) {
	if x.Store == nil {
		return "", 0, time.Time{}, storage.ErrNotFound
	}
	b, _, err := storage.ReadAll(ctx, x.Store, pointerKey, 1<<16)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	var p pointer
	err = json.Unmarshal(b, &p)
	return p.Key, p.Size, p.At, err
}

func (x *Index) download(ctx context.Context, dst string) error {
	b, _, err := storage.ReadAll(ctx, x.Store, pointerKey, 1<<16)
	if err != nil {
		return err
	}
	var p pointer
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&p); err != nil {
		return err
	}
	if p.Schema != schemaVersion {
		return fmt.Errorf("snapshot has schema %d, this version needs %d", p.Schema, schemaVersion)
	}
	r, _, err := x.Store.Get(ctx, p.Key)
	if err != nil {
		return err
	}
	defer r.Close()
	z, err := zstd.NewReader(r)
	if err != nil {
		return err
	}
	defer z.Close()
	tmp := dst + ".dl"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, z); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	x.Log.Info("search snapshot downloaded", "key", p.Key, "size", p.Size)
	return os.Rename(tmp, dst)
}

// Status is shown in admin.
type Status struct {
	Docs, Pages, Seq, Behind int64
	Bytes                    int64
	Busy, LastErr            string
	LastSnap                 time.Time
	Embedded                 int64
}

// Status reports the index's size and position.
func (x *Index) Status(ctx context.Context) Status {
	var s Status
	r := x.rd()
	if r == notOpen {
		return s
	}
	r.QueryRowContext(ctx, `SELECT count(*) FROM docs`).Scan(&s.Docs)
	r.QueryRowContext(ctx, `SELECT count(*) FROM page_rows`).Scan(&s.Pages)
	r.QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&s.Embedded)
	if st, err := os.Stat(x.path); err == nil {
		s.Bytes = st.Size()
	}
	x.state.Lock()
	defer x.state.Unlock()
	s.Seq, s.Behind, s.Busy, s.LastErr, s.LastSnap = x.state.Seq, x.state.Behind, x.state.Busy, x.state.LastErr, x.state.LastSnap
	return s
}
