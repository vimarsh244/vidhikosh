// Package sources knows how to find and fetch documents from each official
// site. A source is one file plus a recorded fixture; it stays off until
// enabled in admin.
package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
)

// Info describes a source.
type Info struct {
	Key, Name, Home string
	Covers          string // what it brings, for the public sources page
	Missing         string // what it does not, said honestly
	Schedule        time.Duration
	Delay           time.Duration
	Laws            []string
	Check           string // an address the source check page fetches
	CheckWant       string // text or magic bytes the reply must contain
	Priority        int    // download priority
	Options         []Option
}

// Option is a setting only one source has, edited on its admin page.
type Option struct{ Key, Label, Help string }

// FileRef is one official file.
type FileRef struct {
	URL   string `json:"url"`
	Label string `json:"label,omitempty"`
}

// Item is one document as listed by a source.
type Item struct {
	SourceID    string            `json:"id"`
	Kind        string            `json:"kind"`
	Title       string            `json:"title"`
	Number      string            `json:"number,omitempty"`
	Authority   string            `json:"authority,omitempty"`
	Department  string            `json:"department,omitempty"`
	Law         string            `json:"law,omitempty"`
	IssuedOn    string            `json:"issued_on,omitempty"`
	PublishedOn string            `json:"published_on,omitempty"`
	EffectiveOn string            `json:"effective_on,omitempty"`
	Summary     string            `json:"summary,omitempty"`
	PageURL     string            `json:"page_url,omitempty"`
	Files       []FileRef         `json:"files,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
	// ListOnly keeps the details without downloading.
	ListOnly bool `json:"list_only,omitempty"`
	// Human marks something we know exists but may not fetch automatically.
	Human bool `json:"human,omitempty"`
	// Judgment details, when Kind is judgment or advance-ruling.
	Judgment *Judgment `json:"judgment,omitempty"`
}

// Judgment is the court part of an Item.
type Judgment struct {
	Court      string `json:"court"`
	Bench      string `json:"bench,omitempty"`
	CaseNumber string `json:"case_number,omitempty"`
	Petitioner string `json:"petitioner,omitempty"`
	Respondent string `json:"respondent,omitempty"`
	Judges     string `json:"judges,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	CNR        string `json:"cnr,omitempty"`
}

// RawFile is fetched bytes.
type RawFile struct {
	Body  []byte
	URL   string
	Label string
	Mime  string
}

// Raw is everything fetched for an Item. Patch, if set, corrects details that
// only the document page shows.
type Raw struct {
	Files []RawFile
	Patch func(*Item)
}

// Env is what a source may use.
type Env struct {
	Client *httpx.Client
	Log    *slog.Logger
	Config map[string]string // per-source settings from admin
	Get    func(string) string
	Now    func() time.Time
}

// Emit receives items as they are found. Returning an error stops the run.
type Emit func(Item) error

// Source is one official site.
type Source interface {
	Info() Info
	// Discover emits new or changed items since cursor and returns the next
	// cursor. Emitting something already known is harmless.
	Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error)
	// Fetch downloads the originals of an item.
	Fetch(ctx context.Context, e *Env, it Item) (*Raw, error)
}

// Backfiller can walk history. Each call does one polite chunk and returns
// where to continue, so a restart loses nothing.
type Backfiller interface {
	Backfill(ctx context.Context, e *Env, from, to, cursor string, emit Emit) (next string, done bool, err error)
}

// Tables is implemented by sources that fill reference tables instead.
type Tables interface {
	LoadTables(ctx context.Context, e *Env) (*TableData, error)
}

// TableData is a full replacement of some reference tables.
type TableData struct {
	HSN   []HSN
	Rates []Rate
}

// HSN is one classification code.
type HSN struct{ Code, Type, Description string }

// Rate is one GST rate row.
type Rate struct {
	Kind, Heading, Description, Rate string
	Detail                           map[string]string
}

// ErrDrift means the site answered but not in the shape we expect.
type ErrDrift struct{ What string }

func (e ErrDrift) Error() string { return "the site's layout looks different: " + e.What }

// ErrGone means the official file is no longer there.
var ErrGone = errors.New("the official site no longer has this file")

// ErrNeedsPerson means the site asks for something only a person may do.
var ErrNeedsPerson = errors.New("the official site needs a person (CAPTCHA or refusal); upload the file instead")

var registry = map[string]Source{}

func register(s Source) { registry[s.Info().Key] = s }

// All returns the built-in sources in name order.
func All() []Source {
	out := make([]Source, 0, len(registry))
	for _, s := range registry {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Info().Name < out[j].Info().Name })
	return out
}

// Get returns a built-in source.
func Get(key string) (Source, bool) { s, ok := registry[key]; return s, ok }

// Download fetches files as they are listed, refusing error pages posing as
// documents.
func Download(ctx context.Context, s *httpx.Session, files []FileRef) ([]RawFile, error) {
	var out []RawFile
	for _, f := range files {
		r, err := s.Do(ctx, "GET", f.URL, nil, nil)
		if err != nil {
			return nil, err
		}
		switch {
		case r.Status == 404 || r.Status == 410:
			return nil, fmt.Errorf("%w: %s", ErrGone, f.URL)
		case r.Status == 403 || r.Status == 401 || r.Status == 418:
			return nil, fmt.Errorf("%w: HTTP %d from %s", ErrNeedsPerson, r.Status, f.URL)
		case r.Status != 200:
			return nil, httpx.StatusError{Status: r.Status, URL: f.URL}
		}
		m, err := Sniff(r.Body, r.Header.Get("Content-Type"), f.URL)
		if err != nil {
			return nil, err
		}
		out = append(out, RawFile{Body: r.Body, URL: f.URL, Label: f.Label, Mime: m})
	}
	return out, nil
}

// Sniff decides what a downloaded body really is.
func Sniff(b []byte, ct, u string) (string, error) {
	if len(b) == 0 {
		return "", fmt.Errorf("empty reply from %s", u)
	}
	head := b
	if len(head) > 2048 {
		head = head[:2048]
	}
	trim := strings.TrimLeft(string(head), "\ufeff \t\r\n")
	switch {
	case strings.Contains(string(head[:min(len(head), 1024)]), "%PDF-"):
		return "application/pdf", nil
	case strings.HasPrefix(string(head), "PK\x03\x04"):
		p := u
		if x, err := url.Parse(u); err == nil {
			p = x.Path
		}
		switch l := strings.ToLower(p); {
		case strings.HasSuffix(l, ".xlsx"):
			return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", nil
		case strings.HasSuffix(l, ".docx"):
			return "application/vnd.openxmlformats-officedocument.wordprocessingml.document", nil
		}
		return "application/zip", nil
	case strings.HasPrefix(string(head), "\xd0\xcf\x11\xe0"):
		return "application/msword", nil
	}
	if httpx.LooksBlocked(b) {
		return "", fmt.Errorf("%w: %s", ErrNeedsPerson, u)
	}
	l := strings.ToLower(trim)
	if strings.HasPrefix(l, "<!doctype html") || strings.HasPrefix(l, "<html") || strings.Contains(strings.ToLower(ct), "text/html") {
		return "text/html", nil
	}
	return "", fmt.Errorf("unexpected content (%s) from %s", ct, u)
}

// PDFOnly rejects files that are not PDFs, for sources that only publish PDFs.
func PDFOnly(fs []RawFile, err error) (*Raw, error) {
	if err != nil {
		return nil, err
	}
	for _, f := range fs {
		if f.Mime != "application/pdf" {
			return nil, ErrDrift{fmt.Sprintf("%s is %s, not a PDF", f.URL, f.Mime)}
		}
	}
	return &Raw{Files: fs}, nil
}

// Abs resolves a link against a page, dropping anything that is not http(s).
func Abs(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "#") || strings.HasPrefix(strings.ToLower(ref), "javascript:") {
		return ""
	}
	u, err := base.Parse(strings.ReplaceAll(ref, " ", "%20"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// seen is a cursor that remembers the newest IDs, so a source whose list has
// no dates can tell when to stop paging.
type seen struct {
	IDs []string `json:"ids"`
}

func parseSeen(s string) map[string]bool {
	var x seen
	json.Unmarshal([]byte(s), &x)
	m := make(map[string]bool, len(x.IDs))
	for _, i := range x.IDs {
		m[i] = true
	}
	return m
}

func formatSeen(ids []string, max int) string {
	if len(ids) > max {
		ids = ids[:max]
	}
	return toJSON(seen{ids})
}
