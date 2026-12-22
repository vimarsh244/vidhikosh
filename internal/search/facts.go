package search

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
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

// inRange reports whether a date is within the filter.
func (f Filters) inRange(date string) bool {
	return (f.From == "" || date >= f.From) && (f.To == "" || (date != "" && date <= f.To))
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
		for _, t := range all {
			if !t(d) {
				return false
			}
		}
		return true
	}
}

// factCap bounds the pages counted, so a very common word cannot make it slow.
const factCap = 40000

// matched lists every matching document. capped means there may be more.
func (x *Index) matched(ctx context.Context, f Filters, m, tags, not string) (ids []int64, capped bool, err error) {
	if m == "" {
		ok := f.test()
		x.facts.mu.RLock()
		for id := range x.facts.all {
			if d := &x.facts.all[id]; d.held && ok(d) {
				ids = append(ids, int64(id))
			}
		}
		x.facts.mu.RUnlock()
	} else {
		seen := map[int64]bool{}
		rows, err := x.rd().QueryContext(ctx, `SELECT rowid>>14 AS doc, count(*) FROM (SELECT rowid FROM page_fts WHERE page_fts MATCH ? LIMIT ?) GROUP BY doc`, combine("title body", m, tags), factCap)
		if err != nil {
			return nil, false, ftsErr(err)
		}
		pages := 0
		for rows.Next() {
			var id int64
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, false, err
			}
			pages += n
			seen[id] = true
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, ftsErr(err)
		}
		capped = pages >= factCap
		more, err := x.idsOf(ctx, `SELECT rowid FROM title_fts WHERE title_fts MATCH ?`, combine("title number summary", m, tags))
		if err != nil {
			return nil, false, err
		}
		for _, id := range more {
			if !seen[id] {
				ids = append(ids, id)
			}
		}
	}
	out, err := x.leftOut(ctx, not)
	if err != nil {
		return nil, false, err
	}
	if len(out) > 0 {
		ids = slices.DeleteFunc(ids, func(id int64) bool { return out[id] })
	}
	return ids, capped, nil
}

// leftOut lists the documents that have a word the query excludes.
func (x *Index) leftOut(ctx context.Context, not string) (map[int64]bool, error) {
	if not == "" {
		return nil, nil
	}
	ids, err := x.idsOf(ctx, `SELECT DISTINCT rowid>>14 FROM page_fts WHERE page_fts MATCH ? UNION SELECT rowid FROM title_fts WHERE title_fts MATCH ?`,
		combine("title body", "("+not+")", ""), combine("title number summary", "("+not+")", ""))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (x *Index) idsOf(ctx context.Context, q string, args ...any) ([]int64, error) {
	rows, err := x.rd().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, ftsErr(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, ftsErr(rows.Err())
}

const listMost = 1000

// byDate orders documents by date instead of relevance, and keeps the first
// thousand.
func (x *Index) byDate(ids []int64, q Query) []rankedDoc {
	type item struct {
		id   int64
		date string
	}
	order := func(a, b item) int {
		c := strings.Compare(b.date, a.date)
		if c == 0 {
			c = int(b.id - a.id)
		}
		if q.Sort == "oldest" {
			return -c
		}
		return c
	}
	var top []item
	full := false // top[listMost-1] is then the last that can still be listed
	trim := func() {
		slices.SortFunc(top, order)
		if len(top) >= listMost {
			top, full = top[:listMost], true
		}
	}
	x.facts.mu.RLock()
	for _, id := range ids {
		d := x.facts.get(id)
		if !d.held || d.date == "" || !q.Filters.inRange(d.date) || (q.Since > 0 && d.created <= q.Since) {
			continue
		}
		it := item{id, d.date}
		if full && order(it, top[listMost-1]) > 0 {
			continue
		}
		if top = append(top, it); len(top) >= 2*listMost {
			trim()
		}
	}
	x.facts.mu.RUnlock()
	trim()
	out := make([]rankedDoc, len(top))
	for i, t := range top {
		out[i].id = t.id
	}
	return out
}
