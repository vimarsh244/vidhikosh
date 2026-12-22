package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"html/template"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/refs"
)

// Query is what a person asked for, parsed.
type Query struct {
	Raw     string
	Text    string // the words, without operators
	Phrases []string
	Words   []string
	Not     []string
	Prefix  bool // the last word is still being typed
	Filters Filters
	Sort    string // "" = relevance | newest | oldest
	Page    int
	PerPage int
	Strict  bool  // never correct spelling or loosen
	Since   int64 // only documents added after this time (unix), with Sort
	Brief   bool  // only the documents: no counts, pages or passages
}

// Filters narrow a search. Empty fields do not filter.
type Filters struct {
	Law, Kind, Court, Bench, Authority, Language, Source, Outcome, Year string
	Section                                                             string
	From, To                                                            string
}

// Empty reports whether nothing is set.
func (f Filters) Empty() bool { return f == Filters{} }

// Hit is one document found.
type Hit struct {
	Doc     library.Document
	Score   float64
	Page    int
	SHA     string
	Method  string
	Snippet template.HTML
	Exact   string // why it is an exact match
	Court   string
}

// Facet is one filter value and how many results have it.
type Facet struct {
	Value, Label string
	N            int
}

// Result is a page of results.
type Result struct {
	Query   Query
	Exact   []Hit
	Hits    []Hit
	Total   int
	Capped  bool // Total is a lower bound
	Facets  map[string][]Facet
	MS      float64
	Suggest string
	Hybrid  bool
}

var (
	reField = regexp.MustCompile(`(?i)(^|\s)(-?)(law|kind|type|court|bench|section|source|lang|language|authority|outcome|year|from|to|after|before):("[^"]*"|\S+)`)
	rePhr   = regexp.MustCompile(`(^|\s)(-?)"([^"]+)"`)
	reNot   = regexp.MustCompile(`(^|\s)-([\pL\pN][^\s]*)`)
	reDash  = strings.NewReplacer("“", `"`, "”", `"`, "‘", "'", "’", "'")
)

// Parse reads the search box.
func Parse(raw string) Query {
	q := Query{Raw: strings.TrimSpace(raw), Page: 1, PerPage: 20}
	s := reDash.Replace(q.Raw)
	s = reField.ReplaceAllStringFunc(s, func(m string) string {
		p := reField.FindStringSubmatch(m)
		v := strings.Trim(p[4], `"`)
		f := &q.Filters
		switch strings.ToLower(p[3]) {
		case "law":
			f.Law = lawKey(v)
		case "kind", "type":
			f.Kind = strings.ToLower(v)
		case "court":
			f.Court = strings.ToLower(v)
		case "bench":
			f.Bench = v
		case "section":
			f.Section = strings.ToLower(strings.ReplaceAll(v, " ", ""))
			q.Phrases = append(q.Phrases, f.Section)
		case "source":
			f.Source = v
		case "lang", "language":
			f.Language = strings.ToLower(v)
		case "authority":
			f.Authority = v
		case "outcome":
			f.Outcome = v
		case "year":
			f.Year = v
		case "from", "after":
			f.From = dateBound(v, false)
		case "to", "before":
			f.To = dateBound(v, true)
		}
		return " "
	})
	s = rePhr.ReplaceAllStringFunc(s, func(m string) string {
		p := rePhr.FindStringSubmatch(m)
		if p[2] == "-" {
			q.Not = append(q.Not, p[3])
		} else {
			q.Phrases = append(q.Phrases, p[3])
		}
		return " "
	})
	s = reNot.ReplaceAllStringFunc(s, func(m string) string {
		q.Not = append(q.Not, reNot.FindStringSubmatch(m)[2])
		return " "
	})
	s = strings.ReplaceAll(s, `"`, " ")
	q.Text = model.Clean(s)
	q.Words = strings.Fields(q.Text)
	if len(q.Words) > 32 {
		q.Words = q.Words[:32]
	}
	return q
}

// FromValues reads a search from a web address's parameters.
func FromValues(v url.Values) Query {
	q := Parse(v.Get("q"))
	f := &q.Filters
	set := func(dst *string, k string) {
		if x := v.Get(k); x != "" {
			*dst = x
		}
	}
	set(&f.Law, "law")
	set(&f.Kind, "kind")
	set(&f.Court, "court")
	set(&f.Authority, "authority")
	set(&f.Language, "language")
	set(&f.Year, "year")
	set(&f.Source, "source")
	if d := model.ParseDate(v.Get("from")); d != "" {
		f.From = d
	}
	if d := model.ParseDate(v.Get("to")); d != "" {
		f.To = d
	}
	switch v.Get("sort") {
	case "newest", "oldest":
		q.Sort = v.Get("sort")
	}
	q.Page, _ = strconv.Atoi(v.Get("page"))
	q.Page = min(max(1, q.Page), 50)
	return q
}

func lawKey(v string) string {
	v = strings.ToLower(v)
	for _, l := range model.Laws {
		if v == l.Key || v == strings.ToLower(l.Short) || v == strings.ToLower(l.Name) {
			return l.Key
		}
	}
	return v
}

func dateBound(v string, end bool) string {
	if d := model.ParseDate(v); d != "" {
		return d
	}
	if t, err := time.Parse("2006-01", v); err == nil {
		if end {
			return t.AddDate(0, 1, -1).Format("2006-01-02")
		}
		return t.Format("2006-01-02")
	}
	if t, err := time.Parse("2006", v); err == nil {
		if end {
			return t.AddDate(1, 0, -1).Format("2006-01-02")
		}
		return t.Format("2006-01-02")
	}
	return ""
}

// hasToken reports whether FTS would find anything in s.
func hasToken(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, "") + `"` }

// Words so common that requiring them only slows the search down.
var stop = map[string]bool{"the": true, "of": true, "and": true, "to": true, "in": true, "a": true, "an": true, "on": true, "for": true, "is": true, "by": true, "under": true, "with": true, "at": true, "or": true, "as": true, "be": true, "are": true, "what": true, "which": true, "how": true, "when": true, "does": true, "do": true}

// match builds the FTS5 expression. any relaxes AND to OR.
func (q Query) match(syn map[string][]string, any bool) string {
	var parts []string
	words := q.Words
	var kept []string
	for _, w := range words {
		if hasToken(w) && !(stop[strings.ToLower(w)] && len(words) > 1) {
			kept = append(kept, w)
		}
	}
	if len(kept) == 0 {
		kept = words
	}
	used := make([]bool, len(kept))
	// Synonyms may cover several words: "input tax credit" and ITC.
	for i := 0; i < len(kept); i++ {
		if used[i] {
			continue
		}
		done := false
		for n := min(4, len(kept)-i); n >= 1 && !done; n-- {
			key := strings.ToLower(strings.Join(kept[i:i+n], " "))
			if exp := syn[key]; len(exp) > 0 {
				alts := []string{quote(key)}
				for _, e := range exp {
					if hasToken(e) {
						alts = append(alts, quote(e))
					}
				}
				parts = append(parts, "("+strings.Join(alts, " OR ")+")")
				for k := i; k < i+n; k++ {
					used[k] = true
				}
				done = true
			}
		}
		if done {
			continue
		}
		w := kept[i]
		star := strings.HasSuffix(w, "*") || (q.Prefix && i == len(kept)-1)
		w = strings.Trim(w, "*")
		if !hasToken(w) {
			continue
		}
		t := quote(w)
		if star {
			t += " *"
		}
		parts = append(parts, t)
	}
	for _, p := range q.Phrases {
		if hasToken(p) {
			parts = append(parts, quote(p))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	op := " AND "
	if any {
		op = " OR "
	}
	return "(" + strings.Join(parts, op) + ")"
}

// without is the expression for documents to leave out.
func (q Query) without() string {
	var t []string
	for _, n := range q.Not {
		if hasToken(n) {
			t = append(t, quote(n))
		}
	}
	return strings.Join(t, " OR ")
}

func (f Filters) tagExpr() string {
	var t []string
	add := func(k, v string) {
		if x := tag(k, v); x != "" {
			t = append(t, `"`+x+`"`)
		}
	}
	add("law", f.Law)
	add("kind", f.Kind)
	add("court", f.Court)
	add("bench", f.Bench)
	add("lang", f.Language)
	add("src", f.Source)
	add("outcome", f.Outcome)
	add("auth", f.Authority)
	if f.Year != "" {
		add("year", f.Year)
	} else if f.From != "" || f.To != "" {
		// Narrow by year first; exact dates are checked afterwards.
		a, b := 0, time.Now().Year()+2
		fmt.Sscanf(f.From, "%d", &a)
		if f.To != "" {
			fmt.Sscanf(f.To, "%d", &b)
		}
		if a > 1900 && b-a <= 15 && b >= a {
			var ys []string
			for y := a; y <= b; y++ {
				ys = append(ys, `"`+tag("year", fmt.Sprint(y))+`"`)
			}
			t = append(t, "("+strings.Join(ys, " OR ")+")")
		}
	}
	return strings.Join(t, " AND ")
}

func combine(cols, m, tags string) string {
	var p []string
	if m != "" {
		p = append(p, "({"+cols+"} : "+m+")")
	}
	if tags != "" {
		p = append(p, "(tags : ("+tags+"))")
	}
	return strings.Join(p, " AND ")
}

const pageHits = 1200

// Search answers a query.
func (x *Index) Search(ctx context.Context, q Query, syn map[string][]string) (Result, error) {
	start := time.Now()
	res := Result{Query: q, Facets: map[string][]Facet{}}
	r := x.rd()
	if r == nil {
		return res, errors.New("the search index is not ready yet")
	}
	if q.PerPage == 0 {
		q.PerPage = 20
	}
	q.Page = max(1, q.Page)

	any := q.match(syn, false) != "" || !q.Filters.Empty()
	var a answer
	var err, exErr error
	var wg sync.WaitGroup
	if q.Page == 1 && (q.Text != "" || len(q.Phrases) > 0) {
		wg.Go(func() { res.Exact, exErr = x.exact(ctx, q) })
	}
	if any {
		a, err = x.answer(ctx, q, syn)
	}
	wg.Wait()
	if err = errors.Join(err, exErr); err != nil {
		return res, err
	}
	if !any {
		res.MS = ms(start)
		return res, nil
	}
	q.Words = a.words
	res.Suggest, res.Hybrid, res.Capped, res.Total = a.suggest, a.hybrid, a.capped, max(a.total, len(a.ranked))
	if a.facets != nil {
		res.Facets = a.facets
	}
	skip := map[int64]bool{}
	for _, h := range res.Exact {
		skip[h.Doc.ID] = true
	}
	var ids []int64
	for _, d := range a.ranked {
		if !skip[d.id] {
			ids = append(ids, d.id)
		}
	}
	lo := min(len(ids), (q.Page-1)*q.PerPage)
	ids = ids[lo:min(len(ids), lo+q.PerPage)]
	docs, err := x.Lib.ByIDs(ctx, ids)
	if err != nil {
		return res, err
	}
	res.Hits = make([]Hit, len(docs))
	terms := q.highlightTerms(syn)
	// Each passage is a read or two from disk, so several are fetched at once.
	slots := make(chan struct{}, 6)
	for i, d := range docs {
		h := &res.Hits[i]
		h.Doc = d
		if q.Brief {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			p, ok := a.pages[d.ID]
			if !ok && q.Sort != "" && a.match != "" {
				p, ok = x.bestPage(ctx, d.ID, a.match)
			}
			if ok {
				x.fill(ctx, h, p, terms)
			}
			if h.Snippet == "" && d.Summary != "" {
				h.Snippet = mark(model.Trunc(d.Summary, 260), terms)
			}
		})
	}
	wg.Wait()
	res.Query = q
	res.MS = ms(start)
	return res, nil
}

// answer is what a search found, before the documents of one page are read.
// It is shared between requests, so nothing may change it.
type answer struct {
	match   string // the expression that found something
	words   []string
	suggest string
	hybrid  bool
	ranked  []rankedDoc
	pages   map[int64]int64 // document -> its best page's row
	total   int
	capped  bool
	facets  map[string][]Facet
}

// kept holds recent answers until the index changes. The next page of results,
// a filter taken off again and the way back from a document then cost nothing.
type kept struct {
	mu  sync.Mutex
	gen int64
	m   map[string]any
}

const keepMost = 128

func (k *kept) get(gen int64, key string) (any, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gen != gen {
		return nil, false
	}
	v, ok := k.m[key]
	return v, ok
}

func (k *kept) put(gen int64, key string, v any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gen < k.gen {
		return
	}
	if gen > k.gen || k.m == nil {
		k.gen, k.m = gen, map[string]any{}
	}
	for old := range k.m {
		if len(k.m) < keepMost {
			break
		}
		delete(k.m, old)
	}
	k.m[key] = v
}

func (x *Index) answer(ctx context.Context, q Query, syn map[string][]string) (answer, error) {
	embed := q.Text != "" && q.Sort == "" && x.Lib != nil && x.Lib.Settings.Bool("embed.enabled")
	k := q
	k.Page, k.PerPage = 0, 0
	key := fmt.Sprintf("%#v %v %v", k, embed, syn)
	// Read first: a change made meanwhile then makes this answer an old one.
	gen := x.gen.Load()
	if v, ok := x.kept.get(gen, key); ok {
		return v.(answer), nil
	}
	a, err := x.find(ctx, q, syn, embed)
	// Alerts ask about a moving time, so theirs are never asked for again.
	if err == nil && ctx.Err() == nil && q.Since == 0 {
		x.kept.put(gen, key, a)
	}
	return a, err
}

func (x *Index) find(ctx context.Context, q Query, syn map[string][]string, embed bool) (answer, error) {
	m, tags := q.match(syn, false), q.Filters.tagExpr()
	a, err := x.look(ctx, q, m, tags)
	if err != nil {
		return a, err
	}
	if len(a.ranked) == 0 && m != "" && !q.Strict {
		// Correct spelling, then loosen to any word.
		alt := x.correct(ctx, q)
		if alt != "" {
			q2 := Parse(alt)
			q2.Filters, q2.Sort, q2.Page, q2.PerPage, q2.Brief = q.Filters, q.Sort, q.Page, q.PerPage, q.Brief
			if m2 := q2.match(syn, false); m2 != "" {
				b, err := x.look(ctx, q2, m2, tags)
				if err != nil {
					return a, err
				}
				if len(b.ranked) > 0 {
					a, q.Words = b, q2.Words
				}
			}
		}
		if len(a.ranked) == 0 && len(q.Words)+len(q.Phrases) > 1 {
			if a, err = x.look(ctx, q, q.match(syn, true), tags); err != nil {
				return a, err
			}
		}
		a.suggest = alt
	}
	a.words = q.Words
	if embed {
		if a.pages == nil {
			a.pages = map[int64]int64{}
		}
		if fused, ok := x.hybrid(ctx, q, a.ranked, a.pages); ok {
			a.ranked, a.hybrid = fused, true
		}
	}
	return a, nil
}

// look runs one expression: the ranking and the counts at the same time.
func (x *Index) look(ctx context.Context, q Query, m, tags string) (answer, error) {
	a := answer{match: m}
	if m == "" || q.Sort != "" {
		ids, capped, err := x.matched(ctx, q.Filters, m, tags, q.without())
		if err != nil {
			return a, err
		}
		a.ranked, a.capped = x.byDate(ids, q), capped
		if !q.Brief {
			a.total, a.facets = x.facetsOf(ids, q.Filters)
		}
		return a, nil
	}
	var wg sync.WaitGroup
	var err error
	if !q.Brief {
		wg.Go(func() {
			var ids []int64
			if ids, a.capped, err = x.matched(ctx, q.Filters, m, tags, q.without()); err == nil {
				a.total, a.facets = x.facetsOf(ids, q.Filters)
			}
		})
	}
	ranked, pages, rerr := x.rank(ctx, q, m, tags)
	wg.Wait()
	a.ranked, a.pages = ranked, pages
	return a, errors.Join(rerr, err)
}

func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

type rankedDoc struct {
	id    int64
	score float64
}

// rank scores documents by their title and their best pages.
func (x *Index) rank(ctx context.Context, q Query, m, tags string) ([]rankedDoc, map[int64]int64, error) {
	score := map[int64]float64{}
	best := map[int64]int64{}
	var titles, pages []scored
	var terr error
	var wg sync.WaitGroup
	wg.Go(func() {
		titles, terr = x.scores(ctx, `SELECT rowid, rank FROM title_fts WHERE title_fts MATCH ? ORDER BY rank LIMIT ?`, combine("title number summary", m, tags), 400)
	})
	pages, err := x.scores(ctx, `SELECT rowid, rank FROM page_fts WHERE page_fts MATCH ? ORDER BY rank LIMIT ?`, combine("title body", m, tags), pageHits)
	wg.Wait()
	if err = errors.Join(terr, err); err != nil {
		return nil, nil, err
	}
	for _, t := range titles {
		score[t.row] += -t.rank * 1.6
	}
	type agg struct {
		best float64
		n    int
	}
	ag := map[int64]*agg{}
	for _, p := range pages {
		id := p.row >> pageBits
		a := ag[id]
		if a == nil {
			a = &agg{best: -p.rank}
			ag[id] = a
			best[id] = p.row
		}
		a.n++
	}
	for id, a := range ag {
		score[id] += a.best + 0.25*math.Log(float64(a.n))
	}
	if len(score) == 0 {
		return nil, nil, nil
	}
	out := make([]rankedDoc, 0, len(score))
	left, err := x.leftOut(ctx, q.without())
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	x.facts.mu.RLock()
	defer x.facts.mu.RUnlock()
	for id, s := range score {
		d := x.facts.get(id).date
		if left[id] || !q.Filters.inRange(d) {
			continue
		}
		// A gentle lift for recent documents; never enough to bury a better match.
		if t, err := time.Parse("2006-01-02", d); err == nil {
			age := now.Sub(t).Hours() / 24 / 365
			s *= 1 + 0.12*math.Exp(-math.Max(0, age)/2)
		}
		out = append(out, rankedDoc{id, s})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].id > out[j].id
	})
	return out, best, nil
}

type scored struct {
	row  int64
	rank float64
}

func (x *Index) scores(ctx context.Context, q, m string, most int) ([]scored, error) {
	rows, err := x.rd().QueryContext(ctx, q, m, most)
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

// bestPage is the page to show for a document that was not found by rank.
func (x *Index) bestPage(ctx context.Context, id int64, m string) (int64, bool) {
	var rid int64
	err := x.rd().QueryRowContext(ctx, `SELECT rowid FROM page_fts WHERE page_fts MATCH ? AND rowid BETWEEN ? AND ? ORDER BY rank LIMIT 1`, combine("title body", m, ""), id<<pageBits, id<<pageBits|(1<<pageBits-1)).Scan(&rid)
	return rid, err == nil
}

// facetsOf counts documents by each filter's values.
func (x *Index) facetsOf(ids []int64, f Filters) (total int, out map[string][]Facet) {
	acc := map[string]map[string]int{"law": {}, "kind": {}, "court": {}, "year": {}, "language": {}, "authority": {}}
	law, kind, court, year, language, authority := acc["law"], acc["kind"], acc["court"], acc["year"], acc["language"], acc["authority"]
	x.facts.mu.RLock()
	for _, id := range ids {
		d := x.facts.get(id)
		if !d.held || !f.inRange(d.date) {
			continue
		}
		total++
		law[d.law]++
		kind[d.kind]++
		court[d.court]++
		year[d.year]++
		language[d.language]++
		authority[d.authority]++
	}
	x.facts.mu.RUnlock()
	out = map[string][]Facet{}
	for k, vals := range acc {
		var fs []Facet
		for v, n := range vals {
			if v == "" {
				continue
			}
			l := v
			switch k {
			case "law":
				l = model.LawShort(v)
			case "kind":
				l = model.KindName(v)
			case "court":
				l = model.CourtName(v)
			case "language":
				l = map[string]string{"en": "English", "hi": "Hindi", "mixed": "English and Hindi"}[v]
			}
			fs = append(fs, Facet{v, l, n})
		}
		sort.Slice(fs, func(i, j int) bool {
			if k == "year" {
				return fs[i].Value > fs[j].Value
			}
			if fs[i].N != fs[j].N {
				return fs[i].N > fs[j].N
			}
			return fs[i].Label < fs[j].Label
		})
		if len(fs) > 14 {
			fs = fs[:14]
		}
		out[k] = fs
	}
	return total, out
}

// exact looks the query up as a legal reference.
func (x *Index) exact(ctx context.Context, q Query) ([]Hit, error) {
	text := q.Text
	if text == "" && len(q.Phrases) > 0 {
		text = q.Phrases[0]
	}
	var hits []Hit
	seen := map[int64]bool{}
	for _, r := range refs.Query(text) {
		// Documents that are this reference come first. A section is not a
		// document, so it lists the provision itself if we hold it.
		rows, err := x.Lib.DB.Read().QueryContext(ctx, `SELECT DISTINCT r.document_id FROM refs r JOIN documents d ON d.id=r.document_id
			WHERE r.norm=? AND r.kind=? AND r.own=1 AND d.hidden=0 AND (?='' OR d.law=?) ORDER BY d.date DESC LIMIT 8`, r.Norm, r.Kind, q.Filters.Law, q.Filters.Law)
		if err != nil {
			return nil, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		rows.Close()
		docs, err := x.Lib.ByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			hits = append(hits, Hit{Doc: d, Exact: r.Kind, Page: 1, Snippet: template.HTML(html.EscapeString(model.Trunc(d.Summary, 240)))})
		}
		if len(hits) >= 12 {
			break
		}
	}
	return hits, nil
}

// fill adds the best page and a snippet to a hit.
func (x *Index) fill(ctx context.Context, h *Hit, rid int64, terms []string) {
	var body []byte
	err := x.rd().QueryRowContext(ctx, `SELECT r.sha, r.page, r.method, b.body FROM page_rows r JOIN page_body b ON b.id=r.id WHERE r.id=?`, rid).Scan(&h.SHA, &h.Page, &h.Method, &body)
	if err != nil {
		return
	}
	t, err := x.dec.DecodeAll(body, nil)
	if err != nil {
		return
	}
	h.Snippet = Snippet(string(t), terms, 300)
}

// PageText returns indexed text, for embeddings.
func (x *Index) PageText(ctx context.Context, rid int64) (string, error) {
	var body []byte
	if err := x.rd().QueryRowContext(ctx, `SELECT body FROM page_body WHERE id=?`, rid).Scan(&body); err != nil {
		return "", err
	}
	t, err := x.dec.DecodeAll(body, nil)
	return string(t), err
}

func (q Query) highlightTerms(syn map[string][]string) []string {
	var t []string
	for _, w := range q.Words {
		if l := strings.ToLower(w); !stop[l] {
			t = append(t, strings.Trim(l, "*"))
		}
	}
	for _, p := range q.Phrases {
		t = append(t, strings.Fields(strings.ToLower(p))...)
	}
	for k, v := range syn {
		if strings.Contains(" "+strings.ToLower(q.Text)+" ", " "+k+" ") {
			for _, e := range v {
				t = append(t, strings.Fields(strings.ToLower(e))...)
			}
		}
	}
	var out []string
	for _, w := range t {
		for _, p := range strings.FieldsFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) }) {
			if len(p) > 0 && !stop[p] {
				out = append(out, stem(p))
			}
		}
	}
	return out
}

// stem is a light approximation of the index's stemming, for highlighting.
func stem(w string) string {
	for _, s := range []string{"ations", "ation", "ments", "ment", "ings", "ing", "ies", "ied", "ed", "es", "s", "e"} {
		if strings.HasSuffix(w, s) && len(w)-len(s) >= 4 {
			return w[:len(w)-len(s)]
		}
	}
	return w
}

type word struct{ a, b int }

func words(s string) []word {
	var out []word
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, word{start, i})
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, word{start, len(s)})
	}
	return out
}

func isTerm(w string, terms []string) int {
	l := strings.ToLower(w)
	for i, t := range terms {
		if l == t || (len(t) >= 4 && strings.HasPrefix(l, t) && len(l)-len(t) <= 7) {
			return i
		}
	}
	return -1
}

// Snippet cuts the passage with the most distinct terms and marks them.
func Snippet(s string, terms []string, size int) template.HTML {
	s = model.Clean(s)
	ws := words(s)
	if len(ws) == 0 {
		return ""
	}
	type hit struct{ w, t int }
	var hits []hit
	for i, w := range ws {
		if t := isTerm(s[w.a:w.b], terms); t >= 0 {
			hits = append(hits, hit{i, t})
		}
	}
	from := 0
	if len(hits) > 0 {
		bestScore := -1
		for i := range hits {
			seen := map[int]bool{}
			n := 0
			for j := i; j < len(hits) && ws[hits[j].w].b-ws[hits[i].w].a <= size-60; j++ {
				if !seen[hits[j].t] {
					seen[hits[j].t] = true
					n += 10
				} else {
					n++
				}
			}
			if n > bestScore {
				bestScore, from = n, hits[i].w
			}
		}
		// A little context before the first match.
		for from > 0 && ws[from].a > 0 && ws[hits[0].w].a >= 0 && from-8 >= 0 {
			from -= 8
			break
		}
	}
	a := ws[from].a
	b := a
	for i := from; i < len(ws) && ws[i].b-a <= size; i++ {
		b = ws[i].b
	}
	return mark(s[a:b], terms)
}

func mark(s string, terms []string) template.HTML {
	var b strings.Builder
	pos := 0
	for _, w := range words(s) {
		if isTerm(s[w.a:w.b], terms) < 0 {
			continue
		}
		b.WriteString(html.EscapeString(s[pos:w.a]))
		b.WriteString("<mark>" + html.EscapeString(s[w.a:w.b]) + "</mark>")
		pos = w.b
	}
	b.WriteString(html.EscapeString(s[pos:]))
	return template.HTML(b.String())
}

func ftsErr(err error) error {
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("search: %w", err)
}

// vocabWords collects plain words, for spelling help.
func vocabWords(m map[string]bool, s string) {
	for _, w := range words(s) {
		if w.b-w.a < 5 || w.b-w.a > 24 {
			continue
		}
		l := strings.ToLower(s[w.a:w.b])
		if strings.IndexFunc(l, func(r rune) bool { return r < 'a' || r > 'z' }) < 0 {
			m[l] = true
		}
	}
}

// correct offers a spelling for words nothing contains.
func (x *Index) correct(ctx context.Context, q Query) string {
	changed := false
	out := make([]string, len(q.Words))
	for i, w := range q.Words {
		out[i] = w
		l := strings.ToLower(strings.Trim(w, `*.,`))
		if len(l) < 4 || stop[l] || strings.IndexFunc(l, func(r rune) bool { return !unicode.IsLetter(r) }) >= 0 {
			continue
		}
		var one int
		if x.rd().QueryRowContext(ctx, `SELECT 1 FROM page_fts WHERE page_fts MATCH ? LIMIT 1`, `body : `+quote(l)).Scan(&one) == nil {
			continue
		}
		rows, err := x.rd().QueryContext(ctx, `SELECT term, n FROM terms WHERE term>=? AND term<? AND length(term) BETWEEN ? AND ?`, l[:1], l[:1]+"\U0010FFFF", len(l)-2, len(l)+2)
		if err != nil {
			continue
		}
		best, bestD, bestN := "", 3, 0
		for rows.Next() {
			var t string
			var n int
			rows.Scan(&t, &n)
			d := distance(l, t, 2)
			if d < bestD || (d == bestD && n > bestN) {
				best, bestD, bestN = t, d, n
			}
		}
		rows.Close()
		if best != "" && bestD <= 1+len(l)/7 {
			out[i] = best
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return strings.Join(out, " ")
}

// distance is the edit distance with adjacent swaps, stopping above max.
func distance(a, b string, max int) int {
	if d := len(a) - len(b); d > max || -d > max {
		return max + 1
	}
	prev2, prev, cur := make([]int, len(b)+1), make([]int, len(b)+1), make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		low := cur[0]
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
			low = min(low, cur[j])
		}
		if low > max {
			return max + 1
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(b)]
}

// Suggestion is one line under the search box.
type Suggestion struct {
	Label, Sub, URL string
}

// under is the line beneath a suggestion: subject, number and date.
func under(d library.Document) string {
	out := []string{d.LawShort()}
	if d.Number != "" {
		out = append(out, d.Number)
	}
	if t, err := time.Parse("2006-01-02", d.Date); err == nil {
		out = append(out, t.Format("2 Jan 2006"))
	}
	return strings.Join(out, ", ")
}

// Suggest completes what is being typed.
func (x *Index) Suggest(ctx context.Context, text string) ([]Suggestion, error) {
	text = model.Clean(text)
	if len(text) < 2 || x.rd() == nil {
		return nil, nil
	}
	gen := x.gen.Load()
	if v, ok := x.kept.get(gen, "suggest "+text); ok {
		return v.([]Suggestion), nil
	}
	out, err := x.suggest(ctx, text)
	// Cut short, as when the person types on, it is not an answer to keep.
	if err == nil && ctx.Err() == nil {
		x.kept.put(gen, "suggest "+text, out)
	}
	return out, err
}

func (x *Index) suggest(ctx context.Context, text string) ([]Suggestion, error) {
	var out []Suggestion
	q := Parse(text)
	ex, err := x.exact(ctx, q)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	for _, h := range ex {
		if len(out) >= 4 {
			break
		}
		seen[h.Doc.ID] = true
		out = append(out, Suggestion{h.Doc.Title, under(h.Doc), h.Doc.URL()})
	}
	q.Prefix = true
	if m := q.match(nil, false); m != "" {
		rows, err := x.rd().QueryContext(ctx, `SELECT rowid FROM title_fts WHERE title_fts MATCH ? ORDER BY rank LIMIT 10`, combine("title number", m, q.Filters.tagExpr()))
		if err != nil {
			return out, nil
		}
		var ids []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			if !seen[id] {
				ids = append(ids, id)
			}
		}
		rows.Close()
		docs, err := x.Lib.ByIDs(ctx, ids)
		if err != nil {
			return out, err
		}
		for _, d := range docs {
			if len(out) >= 8 {
				break
			}
			out = append(out, Suggestion{d.Title, under(d), d.URL()})
		}
	}
	return out, nil
}

// Terms are the words to highlight for a query.
func (q Query) Terms(syn map[string][]string) []string { return q.highlightTerms(syn) }

// Mark escapes s and marks the terms in it.
func Mark(s string, terms []string) template.HTML { return mark(s, terms) }
