package search

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// fact is what filters, counts and date order need to know about a document.
// Every search needs them for thousands of documents, so they are kept in
// memory: about 200 bytes each.
type fact struct {
	held                                                                       bool
	law, kind, court, bench, outcome, year, language, authority, sources, date string
	created                                                                    int64
}

// facts holds one fact per document, by document ID. IDs are handed out in
// order, so the list has few gaps.
type facts struct {
	mu  sync.RWMutex
	all []fact
}

const factCols = `id,law,kind,court,bench,outcome,year,language,authority,sources,date,created`

// loadFacts reads every document of an index.
func loadFacts(r *sql.DB) ([]fact, error) {
	rows, err := r.Query(`SELECT ` + factCols + ` FROM docs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// The same few courts and laws repeat, so each is stored once.
	known := map[string]string{}
	one := func(s *string) {
		if k, ok := known[*s]; ok {
			*s = k
		} else {
			known[*s] = *s
		}
	}
	var all []fact
	for rows.Next() {
		var id int64
		d := fact{held: true}
		if err := rows.Scan(&id, &d.law, &d.kind, &d.court, &d.bench, &d.outcome, &d.year, &d.language, &d.authority, &d.sources, &d.date, &d.created); err != nil {
			return nil, err
		}
		for _, s := range []*string{&d.law, &d.kind, &d.court, &d.bench, &d.outcome, &d.year, &d.language, &d.authority, &d.sources, &d.date} {
			one(s)
		}
		all = put(all, id, d)
	}
	return all, rows.Err()
}

func put(all []fact, id int64, d fact) []fact {
	if id < 0 {
		return all
	}
	if n := int(id) + 1 - len(all); n > 0 {
		all = append(all, make([]fact, n)...)
	}
	all[id] = d
	return all
}

func (f *facts) replace(all []fact) {
	f.mu.Lock()
	f.all = all
	f.mu.Unlock()
}

// apply records committed changes.
func (f *facts) apply(ch map[int64]fact) {
	if len(ch) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, d := range ch {
		if d.held || id < int64(len(f.all)) {
			f.all = put(f.all, id, d)
		}
	}
}

// get returns a document's fact; held is false if it is not in the index. The
// caller holds the lock.
func (f *facts) get(id int64) *fact {
	if id < 0 || id >= int64(len(f.all)) {
		return &fact{}
	}
	return &f.all[id]
}

// test is tagExpr for documents in memory. Values are compared the way the
// index writes them, without case or punctuation.
func (f Filters) test() func(*fact) bool {
	var all []func(*fact) bool
	add := func(k, want string, get func(*fact) string, many bool) {
		w := tag(k, want)
		if w == "" {
			return
		}
		known := map[string]bool{}
		all = append(all, func(d *fact) bool {
			v := get(d)
			ok, seen := known[v]
			if !seen {
				if many {
					ok = slices.ContainsFunc(strings.Fields(v), func(s string) bool { return tag(k, s) == w })
				} else {
					ok = tag(k, v) == w
				}
				known[v] = ok
			}
			return ok
		})
	}
	add("law", f.Law, func(d *fact) string { return d.law }, false)
	add("kind", f.Kind, func(d *fact) string { return d.kind }, false)
	add("court", f.Court, func(d *fact) string { return d.court }, false)
	add("bench", f.Bench, func(d *fact) string { return d.bench }, false)
	add("lang", f.Language, func(d *fact) string { return d.language }, false)
	add("src", f.Source, func(d *fact) string { return d.sources }, true)
	add("outcome", f.Outcome, func(d *fact) string { return d.outcome }, false)
	add("auth", f.Authority, func(d *fact) string { return d.authority }, false)
	add("year", f.Year, func(d *fact) string { return d.year }, false)
	return func(d *fact) bool {
		if (f.From != "" && d.date < f.From) || (f.To != "" && (d.date == "" || d.date > f.To)) {
			return false
		}
		for _, t := range all {
			if !t(d) {
				return false
			}
		}
		return true
	}
}

// wanted picks the documents that pass the filters and are not in out. The
// caller holds the facts' lock.
func (x *Index) wanted(f Filters, out map[int64]bool) func(id int64) bool {
	ok := f.test()
	return func(id int64) bool {
		d := x.facts.get(id)
		return d.held && !out[id] && ok(d)
	}
}

// scan is everything some words match, in row order. Filters, counts and either
// order are then worked out in memory, so one scan serves them all.
type scan struct {
	pages, titles []scored
}

type scored struct {
	row  int64
	rank float64 // lower is better
}

// Words on this many pages take a second or so to look up. While documents come
// in the index changes all the time, so what was found is used for a minute
// anyway. Filters, counts and hidden documents are still as they are now; only
// what was added within the minute can be missing.
var (
	manyPages = 20000
	manyFor   = time.Minute
)

// scan finds every page and title that m matches. tags narrow it when nothing
// wider is at hand; the caller still has to filter. With mayLate, what it finds
// can lack the last minute's changes, and late says whether it can.
func (x *Index) scan(ctx context.Context, m, tags string, ranks, mayLate bool) (found *scan, late bool, err error) {
	key := func(tags string, ranks bool) string { return fmt.Sprint(m, "\x00", tags, "\x00", ranks) }
	gen := x.gen.Load()
	keys := []string{key("", true), key(tags, true), key("", ranks), key(tags, ranks)}
	for _, k := range keys {
		if v, ok := x.scans.get(gen, k); ok {
			return v.(*scan), false, nil
		}
	}
	for _, k := range keys {
		if v, ok := x.scans.late(k); ok && mayLate {
			return v.(*scan), true, nil
		}
	}
	cols := `rowid, 0.0`
	if ranks {
		cols = `rowid, rank`
	}
	var s scan
	var terr error
	var wg sync.WaitGroup
	wg.Go(func() {
		s.titles, terr = x.rows(ctx, `SELECT `+cols+` FROM title_fts WHERE title_fts MATCH ?`, combine("title number summary", m, tags))
	})
	s.pages, err = x.rows(ctx, `SELECT `+cols+` FROM page_fts WHERE page_fts MATCH ?`, combine("title body", m, tags))
	wg.Wait()
	if err = errors.Join(err, terr); err != nil {
		return nil, false, err
	}
	if ctx.Err() == nil {
		var keep time.Duration
		if len(s.pages) >= manyPages {
			keep = manyFor
		}
		x.scans.put(gen, key(tags, ranks), &s, len(s.pages)+len(s.titles)+1000, keep)
	}
	return &s, false, nil
}

func (x *Index) rows(ctx context.Context, q string, args ...any) ([]scored, error) {
	rows, err := x.rd().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, ftsErr(err)
	}
	defer rows.Close()
	var out []scored
	for rows.Next() {
		var s scored
		if err := rows.Scan(&s.row, &s.rank); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, ftsErr(rows.Err())
}

// docs lists the documents that have a matching page or title.
func (s *scan) docs(ok func(id int64) bool) []int64 {
	var ids []int64
	last := int64(-1)
	add := func(id int64) {
		if id != last && ok(id) {
			ids = append(ids, id)
		}
		last = id
	}
	// Both lists are in order, so merging them finds the repeats.
	t := s.titles
	for _, p := range s.pages {
		id := p.row >> pageBits
		for len(t) > 0 && t[0].row <= id {
			add(t[0].row)
			t = t[1:]
		}
		add(id)
	}
	for _, r := range t {
		add(r.row)
	}
	return ids
}

// bestPages finds each document's best page, where one matched.
func (s *scan) bestPages(docs []rankedDoc) map[int64]int64 {
	out := make(map[int64]int64, len(docs))
	for _, d := range docs {
		i, _ := slices.BinarySearchFunc(s.pages, d.id<<pageBits, func(p scored, row int64) int { return cmp.Compare(p.row, row) })
		top := i
		for ; i < len(s.pages) && s.pages[i].row>>pageBits == d.id; i++ {
			if s.pages[i].rank < s.pages[top].rank {
				top = i
			}
			out[d.id] = s.pages[top].row
		}
	}
	return out
}

// best returns the n best of a list, best first. Equals stay in row order.
func best(all []scored, n int, ok func(row int64) bool) []scored {
	t := top[scored]{n: n, order: func(a, b scored) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		return cmp.Compare(a.row, b.row)
	}}
	for _, s := range all {
		if t.near(s) && ok(s.row) {
			t.add(s)
		}
	}
	return t.list()
}

// top keeps the first n of a long list in some order, without sorting it all.
type top[T any] struct {
	n     int
	order func(a, b T) int
	all   []T
	full  bool // all[n-1] is then the last that can still make it
}

func (t *top[T]) near(v T) bool { return !t.full || t.order(v, t.all[t.n-1]) < 0 }

func (t *top[T]) add(v T) {
	if t.all = append(t.all, v); len(t.all) >= 2*t.n {
		t.list()
	}
}

func (t *top[T]) list() []T {
	slices.SortFunc(t.all, t.order)
	if len(t.all) >= t.n {
		t.all, t.full = t.all[:t.n], true
	}
	return t.all
}

// leftOut lists the documents that have a word the query excludes.
func (x *Index) leftOut(ctx context.Context, not string) (map[int64]bool, error) {
	if not == "" {
		return nil, nil
	}
	rows, err := x.rows(ctx, `SELECT DISTINCT rowid>>14, 0.0 FROM page_fts WHERE page_fts MATCH ? UNION SELECT rowid, 0.0 FROM title_fts WHERE title_fts MATCH ?`,
		combine("title body", "("+not+")", ""), combine("title number summary", "("+not+")", ""))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(rows))
	for _, r := range rows {
		out[r.row] = true
	}
	return out, nil
}

const listMost = 1000

// byDate orders documents by date instead of relevance, and keeps the first
// thousand. The caller holds the facts' lock.
func (x *Index) byDate(ids []int64, q Query) []rankedDoc {
	type item struct {
		id   int64
		date string
	}
	t := top[item]{n: listMost, order: func(a, b item) int {
		c := strings.Compare(b.date, a.date)
		if c == 0 {
			c = cmp.Compare(b.id, a.id)
		}
		if q.Sort == "oldest" {
			return -c
		}
		return c
	}}
	for _, id := range ids {
		d := x.facts.get(id)
		if it := (item{id, d.date}); d.date != "" && (q.Since == 0 || d.created > q.Since) && t.near(it) {
			t.add(it)
		}
	}
	list := t.list()
	out := make([]rankedDoc, len(list))
	for i, it := range list {
		out[i].id = it.id
	}
	return out
}
