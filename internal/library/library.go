// Package library is the catalogue: documents, their files, page text and how
// they relate. The pipeline that fills it lives here too.
package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/reader"
	"github.com/vimarsh244/vidhikosh/internal/refs"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// Library ties the catalogue to storage and jobs.
type Library struct {
	DB       *db.DB
	Store    storage.Store
	Cache    *storage.Cache
	Queue    *jobs.Queue
	Client   *httpx.Client
	Settings *settings.Settings
	Log      *slog.Logger
	OCRSlots int

	// OnChange is called after the catalogue changes.
	OnChange func()

	textMu sync.Mutex
	text   map[string]cachedText
}

type cachedText struct {
	at    time.Time
	pages []reader.Page
}

// Document is one catalogue entry.
type Document struct {
	ID          int64
	Slug        string
	Kind        string
	Title       string
	Number      string
	NumberNorm  string
	Authority   string
	Department  string
	Law         string
	IssuedOn    string
	PublishedOn string
	EffectiveOn string
	Date        string
	Status      string
	Language    string
	Summary     string
	Meta        map[string]string
	Source      string
	State       string
	Hidden      bool
	Edited      bool
	Pages       int
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// URL is the document's address inside the app.
func (d Document) URL() string { return fmt.Sprintf("/d/%d/%s", d.ID, d.Slug) }

// KindName is for display.
func (d Document) KindName() string { return model.KindName(d.Kind) }

// Cite is the kind and number as one phrase, without saying the kind twice.
func (d Document) Cite() string {
	k := d.KindName()
	switch {
	case d.Number == "":
		return k
	case strings.Contains(strings.ToLower(d.Number), strings.ToLower(k)):
		return d.Number
	}
	return k + " " + d.Number
}

// LawShort is for display.
func (d Document) LawShort() string { return model.LawShort(d.Law) }

const docCols = `d.id,d.slug,d.kind,d.title,d.number,d.number_norm,d.authority,d.department,d.law,d.issued_on,d.published_on,d.effective_on,d.date,d.status,d.language,d.summary,d.meta,d.primary_source,d.state,d.hidden,d.edited,d.page_count,d.created_at,d.updated_at`

type scanner interface{ Scan(...any) error }

func scanDoc(r scanner) (Document, error) {
	var d Document
	var meta string
	var c, u int64
	err := r.Scan(&d.ID, &d.Slug, &d.Kind, &d.Title, &d.Number, &d.NumberNorm, &d.Authority, &d.Department, &d.Law, &d.IssuedOn, &d.PublishedOn, &d.EffectiveOn, &d.Date, &d.Status, &d.Language, &d.Summary, &meta, &d.Source, &d.State, &d.Hidden, &d.Edited, &d.Pages, &c, &u)
	d.CreatedAt, d.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
	if err == nil {
		json.Unmarshal([]byte(meta), &d.Meta)
	}
	if d.Meta == nil {
		d.Meta = map[string]string{}
	}
	return d, err
}

// ErrNotFound means there is no such document.
var ErrNotFound = errors.New("document not found")

// Get returns one document.
func (l *Library) Get(ctx context.Context, id int64) (Document, error) {
	d, err := scanDoc(l.DB.Read().QueryRowContext(ctx, `SELECT `+docCols+` FROM documents d WHERE d.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// Query runs a document query. where may use the alias d.
func (l *Library) Query(ctx context.Context, where, order string, limit, offset int, args ...any) ([]Document, error) {
	q := `SELECT ` + docCols + ` FROM documents d WHERE ` + where + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	rows, err := l.DB.Read().QueryContext(ctx, q, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Document
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ByIDs returns documents in the order asked, skipping missing ones.
func (l *Library) ByIDs(ctx context.Context, ids []int64) ([]Document, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	got, err := l.Query(ctx, `d.id IN (`+db.Placeholders(len(ids))+`)`, `d.id`, len(ids), 0, args...)
	if err != nil {
		return nil, err
	}
	m := map[int64]Document{}
	for _, d := range got {
		m[d.ID] = d
	}
	out := make([]Document, 0, len(ids))
	for _, id := range ids {
		if d, ok := m[id]; ok {
			out = append(out, d)
		}
	}
	return out, nil
}

// File is one original file of a document.
type File struct {
	SHA       string
	Key       string
	Mime      string
	Size      int64
	Pages     int
	TextState string
	URL       string
	Label     string
	FetchedAt time.Time
}

// IsPDF reports whether the viewer can show it.
func (f File) IsPDF() bool { return f.Mime == "application/pdf" }

// Ext is the file name extension.
func (f File) Ext() string {
	switch f.Mime {
	case "application/pdf":
		return "pdf"
	case "text/html":
		return "html"
	case "application/msword":
		return "doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case "application/zip":
		return "zip"
	}
	return "bin"
}

// Files lists a document's originals.
func (l *Library) Files(ctx context.Context, id int64) ([]File, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT f.sha256,f.storage_key,f.mime,f.size,f.page_count,f.text_state,df.url,df.label,f.fetched_at
		FROM document_files df JOIN files f ON f.sha256=df.sha256 WHERE df.document_id=? ORDER BY df.position`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		var f File
		var at int64
		if err := rows.Scan(&f.SHA, &f.Key, &f.Mime, &f.Size, &f.Pages, &f.TextState, &f.URL, &f.Label, &at); err != nil {
			return nil, err
		}
		f.FetchedAt = time.Unix(at, 0)
		out = append(out, f)
	}
	return out, rows.Err()
}

// FileBySHA returns one original and whether any visible document has it.
func (l *Library) FileBySHA(ctx context.Context, sha string) (File, bool, error) {
	var f File
	var at int64
	var visible int
	err := l.DB.Read().QueryRowContext(ctx, `SELECT sha256,storage_key,mime,size,page_count,text_state,fetched_at,
		EXISTS(SELECT 1 FROM document_files df JOIN documents d ON d.id=df.document_id WHERE df.sha256=files.sha256 AND d.hidden=0) FROM files WHERE sha256=?`, sha).
		Scan(&f.SHA, &f.Key, &f.Mime, &f.Size, &f.Pages, &f.TextState, &at, &visible)
	if errors.Is(err, sql.ErrNoRows) {
		return f, false, ErrNotFound
	}
	f.FetchedAt = time.Unix(at, 0)
	return f, visible == 1, err
}

// Seen is one place a document was found.
type Seen struct {
	Source, SourceID, PageURL, FileURL string
	First, Last                        time.Time
}

// Sources lists where a document was seen.
func (l *Library) Sources(ctx context.Context, id int64) ([]Seen, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT source,source_id,page_url,file_url,first_seen,last_seen FROM document_sources WHERE document_id=? ORDER BY first_seen`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Seen
	for rows.Next() {
		var s Seen
		var a, b int64
		if err := rows.Scan(&s.Source, &s.SourceID, &s.PageURL, &s.FileURL, &a, &b); err != nil {
			return nil, err
		}
		s.First, s.Last = time.Unix(a, 0), time.Unix(b, 0)
		out = append(out, s)
	}
	return out, rows.Err()
}

// Related is a document linked to another.
type Related struct {
	Document
	Relation string
	Incoming bool
}

// RelationLabel names a relation for display.
func (r Related) RelationLabel() string {
	out := map[string]string{"amends": "Amends", "supersedes": "Replaces", "rescinds": "Rescinds", "corrigendum": "Corrects", "extends": "Extends", "issued-under": "Issued under", "appeal-from": "Appeal from", "cites": "Cites"}
	in := map[string]string{"amends": "Amended by", "supersedes": "Replaced by", "rescinds": "Rescinded by", "corrigendum": "Corrected by", "extends": "Extended by", "issued-under": "Issued under this", "appeal-from": "Appealed in", "cites": "Cited by"}
	if r.Incoming {
		return in[r.Relation]
	}
	return out[r.Relation]
}

// Related lists links in both directions, strongest first.
func (l *Library) Related(ctx context.Context, id int64, limit int) ([]Related, error) {
	rank := `CASE r.kind WHEN 'supersedes' THEN 0 WHEN 'rescinds' THEN 1 WHEN 'amends' THEN 2 WHEN 'extends' THEN 3 WHEN 'corrigendum' THEN 4 WHEN 'appeal-from' THEN 5 WHEN 'issued-under' THEN 6 ELSE 9 END`
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT `+docCols+`, r.kind, 0, `+rank+` AS rk FROM relations r JOIN documents d ON d.id=r.to_id WHERE r.from_id=? AND d.hidden=0
		UNION ALL SELECT `+docCols+`, r.kind, 1, `+rank+` FROM relations r JOIN documents d ON d.id=r.from_id WHERE r.to_id=? AND d.hidden=0 ORDER BY rk, 13 DESC LIMIT ?`, id, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Related
	for rows.Next() {
		var r Related
		var k string
		var in bool
		var rk int
		d, err := scanDoc(extra{rows, []any{&k, &in, &rk}})
		if err != nil {
			return nil, err
		}
		r.Document, r.Relation, r.Incoming = d, k, in
		out = append(out, r)
	}
	return out, rows.Err()
}

type extra struct {
	s    scanner
	more []any
}

func (e extra) Scan(dst ...any) error { return e.s.Scan(append(dst, e.more...)...) }

// Judgment is the court part of a document.
type Judgment struct {
	Court, Bench, CaseNumber, Petitioner, Respondent, Judges, Outcome, CNR string
}

// JudgmentOf returns court details, or ok=false.
func (l *Library) JudgmentOf(ctx context.Context, id int64) (j Judgment, ok bool, err error) {
	err = l.DB.Read().QueryRowContext(ctx, `SELECT court,bench,case_number,petitioner,respondent,judges,outcome,cnr FROM judgments WHERE document_id=?`, id).
		Scan(&j.Court, &j.Bench, &j.CaseNumber, &j.Petitioner, &j.Respondent, &j.Judges, &j.Outcome, &j.CNR)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	return j, err == nil, err
}

// PutOriginal stores bytes once, by hash.
func (l *Library) PutOriginal(ctx context.Context, body []byte, mime string) (File, error) {
	h := sha256.Sum256(body)
	f := File{SHA: hex.EncodeToString(h[:]), Mime: mime, Size: int64(len(body)), FetchedAt: time.Now()}
	f.Key = "originals/" + f.SHA + "." + f.Ext()
	if o, err := l.Store.Head(ctx, f.Key); err == nil && o.Size == f.Size {
		return f, nil
	} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return f, err
	}
	if _, err := l.Store.Put(ctx, f.Key, body, mime, storage.Cond{}); err != nil {
		return f, err
	}
	o, err := l.Store.Head(ctx, f.Key)
	if err != nil {
		return f, err
	}
	if o.Size != f.Size {
		return f, fmt.Errorf("stored size %d differs from %d", o.Size, f.Size)
	}
	return f, nil
}

// OpenOriginal returns a local copy of an original.
func (l *Library) OpenOriginal(ctx context.Context, f File) (*os.File, error) {
	return l.Cache.Open(ctx, f.Key)
}

// The plus sign keeps SQLite from going through every scanned page there is.
const scannedPages = `SELECT page FROM pages WHERE sha256=? AND +method='ocr'`

type textObject struct {
	Pages []reader.Page `json:"pages"`
}

func textKey(sha string) string        { return "text/" + sha + "/base.json.gz" }
func pageKey(sha string, n int) string { return fmt.Sprintf("text/%s/%05d.json.gz", sha, n) }
func gz(v any) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		return nil, err
	}
	err := w.Close()
	return b.Bytes(), err
}

func ungz(b []byte, v any) error {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(r, 512<<20)).Decode(v)
}

func (l *Library) putText(ctx context.Context, sha string, pages []reader.Page) error {
	// Word boxes are large and only needed page by page.
	slim := make([]reader.Page, len(pages))
	for i, p := range pages {
		p.Words = nil
		slim[i] = p
	}
	b, err := gz(textObject{slim})
	if err != nil {
		return err
	}
	_, err = l.Store.Put(ctx, textKey(sha), b, "application/gzip", storage.Cond{})
	l.forget(sha)
	return err
}

func (l *Library) putPage(ctx context.Context, sha string, p reader.Page) error {
	b, err := gz(p)
	if err != nil {
		return err
	}
	_, err = l.Store.Put(ctx, pageKey(sha, p.N), b, "application/gzip", storage.Cond{})
	l.forget(sha)
	return err
}

func (l *Library) forget(sha string) {
	l.textMu.Lock()
	delete(l.text, sha)
	l.textMu.Unlock()
}

// PageDetail returns one page with its word boxes, if it was read by OCR.
func (l *Library) PageDetail(ctx context.Context, sha string, n int) (reader.Page, error) {
	var p reader.Page
	b, _, err := storage.ReadAll(ctx, l.Store, pageKey(sha, n), 32<<20)
	if err != nil {
		return p, err
	}
	return p, ungz(b, &p)
}

// Text returns every page of a file. Pages read by OCR since the base object
// was written replace their earlier text.
func (l *Library) Text(ctx context.Context, sha string) ([]reader.Page, error) {
	l.textMu.Lock()
	c, ok := l.text[sha]
	l.textMu.Unlock()
	if ok && time.Since(c.at) < time.Minute {
		return c.pages, nil
	}
	b, _, err := storage.ReadAll(ctx, l.Store, textKey(sha), 256<<20)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t textObject
	if err := ungz(b, &t); err != nil {
		return nil, err
	}
	rows, err := l.DB.Read().QueryContext(ctx, scannedPages, sha)
	if err != nil {
		return nil, err
	}
	var want []int
	for rows.Next() {
		var n int
		rows.Scan(&n)
		want = append(want, n)
	}
	rows.Close()
	for _, n := range want {
		if n < 1 || n > len(t.Pages) || t.Pages[n-1].Method == "ocr" {
			continue
		}
		p, err := l.PageDetail(ctx, sha, n)
		if err != nil {
			continue
		}
		p.Words = nil
		t.Pages[n-1] = p
	}
	l.textMu.Lock()
	if l.text == nil {
		l.text = map[string]cachedText{}
	}
	if len(l.text) > 48 {
		clear(l.text)
	}
	l.text[sha] = cachedText{time.Now(), t.Pages}
	l.textMu.Unlock()
	return t.Pages, nil
}

// PageInfo describes how a page was read.
type PageInfo struct {
	Page       int
	Method     string
	Confidence float64
	Quality    float64
	Language   string
	NeedsOCR   bool
}

// PageInfos lists the pages of a file.
func (l *Library) PageInfos(ctx context.Context, sha string) ([]PageInfo, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT page,method,confidence,quality,language,needs_ocr FROM pages WHERE sha256=? ORDER BY page`, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageInfo
	for rows.Next() {
		var p PageInfo
		if err := rows.Scan(&p.Page, &p.Method, &p.Confidence, &p.Quality, &p.Language, &p.NeedsOCR); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ByNumber lists the documents that have this official number.
func (l *Library) ByNumber(ctx context.Context, number string) ([]int64, error) {
	var out []int64
	add := func(q string, args ...any) error {
		rows, err := l.DB.Read().QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		return rows.Err()
	}
	if err := add(`SELECT id FROM documents WHERE hidden=0 AND number=? COLLATE NOCASE LIMIT 5`, number); err != nil || len(out) > 0 {
		return out, err
	}
	for _, r := range refs.Query(number) {
		if err := add(`SELECT DISTINCT r.document_id FROM refs r JOIN documents d ON d.id=r.document_id WHERE r.norm=? AND r.kind=? AND r.own=1 AND d.hidden=0 LIMIT 5`, r.Norm, r.Kind); err != nil || len(out) > 0 {
			return out, err
		}
	}
	return out, nil
}

// DocText joins the text of a document's files with page marks, preferring
// English originals over translations.
func (l *Library) DocText(ctx context.Context, id int64) ([]DocPage, error) {
	files, err := l.Files(ctx, id)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].Label != "Hindi" && files[j].Label == "Hindi" })
	var out []DocPage
	for _, f := range files {
		pages, err := l.Text(ctx, f.SHA)
		if err != nil {
			return nil, err
		}
		for _, p := range pages {
			out = append(out, DocPage{File: f, Page: p})
		}
	}
	return out, nil
}

// DocPage is a page of one of a document's files.
type DocPage struct {
	File File
	reader.Page
}

func (l *Library) touch(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO change_log(document_id, at) VALUES(?,?)`, id, time.Now().UnixNano())
	return err
}

func (l *Library) changed() {
	if l.OnChange != nil {
		l.OnChange()
	}
}

func sortDate(issued, published string) string {
	if issued != "" {
		return issued
	}
	return published
}

func makeSlug(d Document) string {
	s := d.Title
	if d.Number != "" && !strings.Contains(strings.ToLower(d.Title), strings.ToLower(d.Number)) {
		s = d.Number + " " + d.Title
	}
	if x := model.Slug(s, 70); x != "" {
		return x
	}
	return d.Kind
}
