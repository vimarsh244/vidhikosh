package search

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/reader"
)

func testIndex(t *testing.T, docs int) *Index {
	t.Helper()
	x := New(t.TempDir(), nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := x.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.Close)
	rnd := rand.New(rand.NewSource(1))
	words := strings.Fields("tax credit refund penalty interest notice appeal order duty export import goods service rule section amendment")
	say := func(n int) string {
		var s []string
		for range n {
			// Squared, so that some words are common and some are rare.
			f := rnd.Float64()
			s = append(s, words[int(f*f*float64(len(words)))])
		}
		return strings.Join(s, " ")
	}
	one := func(list ...string) string { return list[rnd.Intn(len(list))] }
	err := x.write(context.Background(), func(tx *sql.Tx) error {
		for id := int64(1); id <= int64(docs); id++ {
			d := library.Document{ID: id * 2, Title: say(3), Number: fmt.Sprint(id, "/2024"), Law: one("gst", "income-tax", "customs"), Kind: one("circular", "notification", "judgment"),
				Date: one("", fmt.Sprintf("%d-%02d-%02d", 2019+rnd.Intn(6), 1+rnd.Intn(12), 1+rnd.Intn(28))), Language: one("en", "hi"), Authority: one("CBIC", "CBDT"), CreatedAt: time.Unix(1e9+id, 0)}
			var pages []library.DocPage
			for n := range rnd.Intn(5) {
				pages = append(pages, library.DocPage{Page: reader.Page{N: n + 1, Text: say(4 + rnd.Intn(30)), Method: "text", Quality: 90}})
			}
			if err := x.insert(context.Background(), tx, d, library.Judgment{Court: one("", "sc", "hc-delhi")}, []string{one("a-b", "c"), "d"}, pages); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// An answer worked out in memory is the one the index itself gives, whether or
// not a wider scan was at hand.
func TestScanAgreesWithIndex(t *testing.T) {
	x := testIndex(t, 600)
	ctx := context.Background()
	for _, words := range []string{"tax", "tax credit", "amendment section", `"credit refund"`, "tax -penalty", "ref*", "nothinghere", ""} {
		for _, filter := range []string{"", " law:gst", " law:income-tax kind:circular", " court:hc-delhi", " source:a-b", " year:2021", " from:2020-03-10 to:2022-06-20", " lang:hi authority:cbic"} {
			q := Parse(words + filter)
			m, tags := q.match(nil, false), q.Filters.tagExpr()
			if m == "" && tags == "" {
				continue
			}
			want := fromIndex(t, x, q, m, tags)
			for _, state := range []string{"cold", "warm"} {
				x.gen.Add(1)
				if state == "warm" && m != "" {
					if _, _, err := x.scan(ctx, m, "", true, false); err != nil {
						t.Fatal(err)
					}
				}
				for _, order := range []string{"", "newest", "oldest"} {
					q.Sort = order
					a, err := x.look(ctx, q, m, tags)
					if err != nil {
						t.Fatal(err)
					}
					if a.total != len(want) {
						t.Errorf("%q %s %s: %d documents, want %d", words+filter, state, order, a.total, len(want))
					}
					n := 0
					for _, f := range a.facets["law"] {
						n += f.N
					}
					if n != len(want) {
						t.Errorf("%q %s: the laws add up to %d, want %d", words+filter, state, n, len(want))
					}
					var got, exp []int64
					for _, d := range a.ranked {
						got = append(got, d.id)
					}
					if order != "" || m == "" {
						exp = byHand(want, order == "oldest")
					} else {
						// The order by rank is checked below; here, that all are there.
						for id := range want {
							exp = append(exp, id)
						}
						slices.Sort(got)
						slices.Sort(exp)
					}
					if !slices.Equal(got, exp) {
						t.Errorf("%q %s %s: got %v\nwant %v", words+filter, state, order, got, exp)
					}
				}
			}
		}
	}
}

// fromIndex asks SQLite for the documents and their dates.
func fromIndex(t *testing.T, x *Index, q Query, m, tags string) map[int64]string {
	t.Helper()
	out := map[int64]string{}
	add := func(s string, args ...any) {
		rows, err := x.rd().Query(`SELECT id, date FROM docs WHERE id IN (`+s+`)`, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var d string
			if err := rows.Scan(&id, &d); err != nil {
				t.Fatal(err)
			}
			if (q.Filters.From == "" || d >= q.Filters.From) && (q.Filters.To == "" || (d != "" && d <= q.Filters.To)) {
				out[id] = d
			}
		}
	}
	add(`SELECT rowid FROM title_fts WHERE title_fts MATCH ?`, combine("title number summary", m, tags))
	if m != "" {
		add(`SELECT rowid>>14 FROM page_fts WHERE page_fts MATCH ?`, combine("title body", m, tags))
	}
	for _, w := range q.Not {
		rows, err := x.rd().Query(`SELECT rowid>>14 FROM page_fts WHERE page_fts MATCH ?1 UNION SELECT rowid FROM title_fts WHERE title_fts MATCH ?1`, quote(w))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			delete(out, id)
		}
		rows.Close()
	}
	return out
}

func byHand(docs map[int64]string, oldest bool) []int64 {
	var ids []int64
	for id, d := range docs {
		if d != "" {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b int64) int {
		c := cmp.Or(cmp.Compare(docs[b], docs[a]), cmp.Compare(b, a))
		if oldest {
			return -c
		}
		return c
	})
	return ids
}

// The best pages are those SQLite would put first, filtered or not.
func TestBestIsTheIndexOrder(t *testing.T) {
	x := testIndex(t, 600)
	ctx := context.Background()
	for _, qs := range []string{"tax", "tax credit", "tax law:gst", "refund year:2021"} {
		q := Parse(qs)
		m, tags := q.match(nil, false), q.Filters.tagExpr()
		want, err := x.rows(ctx, `SELECT rowid, rank FROM page_fts WHERE page_fts MATCH ? ORDER BY rank LIMIT 50`, combine("title body", m, tags))
		if err != nil {
			t.Fatal(err)
		}
		found, _, err := x.scan(ctx, m, "", true, false)
		if err != nil {
			t.Fatal(err)
		}
		ok := x.wanted(q.Filters, nil)
		if got := best(found.pages, 50, func(row int64) bool { return ok(row >> pageBits) }); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v\nwant %v", qs, got, want)
		}
	}
}

// In date order each document still shows its own best page.
func TestBestPages(t *testing.T) {
	x := testIndex(t, 200)
	for _, qs := range []string{"tax", "tax credit", "refund law:gst"} {
		q := Parse(qs)
		q.Sort = "newest"
		m := q.match(nil, false)
		a, err := x.look(context.Background(), q, m, q.Filters.tagExpr())
		if err != nil || len(a.ranked) == 0 {
			t.Fatal(err, len(a.ranked))
		}
		for _, d := range a.ranked {
			var want int64
			x.rd().QueryRow(`SELECT rowid FROM page_fts WHERE page_fts MATCH ? AND rowid BETWEEN ? AND ? ORDER BY rank LIMIT 1`, combine("title body", m, ""), d.id<<pageBits, d.id<<pageBits|(1<<pageBits-1)).Scan(&want)
			if a.pages[d.id] != want {
				t.Errorf("%q, document %d: page %d, want %d", qs, d.id, a.pages[d.id], want)
			}
		}
	}
}

// What is kept is not used once the index has changed.
func TestKeptUntilTheIndexChanges(t *testing.T) {
	x := testIndex(t, 20)
	ctx := context.Background()
	count := func(brief bool) int {
		t.Helper()
		q := Parse("zebra")
		q.Strict, q.Brief = true, brief
		a, err := x.answer(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(a.ranked)
	}
	if n := count(false) + count(true); n != 0 {
		t.Fatal("found", n)
	}
	gst := func() int {
		a, err := x.answer(ctx, Parse("law:gst"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return a.total
	}
	before := gst()
	d := library.Document{ID: 900, Title: "Zebra crossing", Law: "gst"}
	if err := x.write(ctx, func(tx *sql.Tx) error { return x.insert(ctx, tx, d, library.Judgment{}, nil, nil) }); err != nil {
		t.Fatal(err)
	}
	if count(false) != 1 || count(true) != 1 {
		t.Error("the new document is not found")
	}
	if gst() != before+1 {
		t.Error("the new document is not counted")
	}
	if err := x.write(ctx, func(tx *sql.Tx) error { x.changed[900] = fact{}; return remove(ctx, tx, 900) }); err != nil {
		t.Fatal(err)
	}
	if count(false) != 0 || gst() != before {
		t.Error("the removed document is still found")
	}
	// A change that is undone changes nothing.
	gen := x.gen.Load()
	x.write(ctx, func(tx *sql.Tx) error { x.changed[2] = fact{}; return fmt.Errorf("no") })
	if x.gen.Load() != gen || !x.facts.get(2).held {
		t.Error("a failed change was applied")
	}
}

func TestKeptStaysSmall(t *testing.T) {
	k := kept{most: 100}
	for i := range 50 {
		k.put(1, fmt.Sprint(i), i, 30, 0)
		if v, ok := k.get(1, fmt.Sprint(i)); !ok || v != i {
			t.Fatal("the newest is gone")
		}
		if k.used > 100 || k.used != 30*len(k.m) {
			t.Fatalf("holds %d in %d", k.used, len(k.m))
		}
	}
	k.put(1, "big", 0, 101, 0)
	k.put(1, "49", 7, 40, 0)
	if _, ok := k.get(1, "big"); ok || k.used != 30*(len(k.m)-1)+40 {
		t.Errorf("holds %d in %d", k.used, len(k.m))
	}
	k.put(2, "a", 1, 1, 0)
	k.put(1, "late", 1, 1, 0)
	if _, ok := k.get(1, "49"); ok || len(k.m) != 1 || k.used != 1 {
		t.Error("work from before a change was kept")
	}
}

func TestTop(t *testing.T) {
	rnd := rand.New(rand.NewSource(2))
	for range 200 {
		n, all := 1+rnd.Intn(20), make([]int, rnd.Intn(200))
		p := top[int]{n: n, order: cmp.Compare[int]}
		for i := range all {
			all[i] = rnd.Intn(100)
			if p.near(all[i]) {
				p.add(all[i])
			}
		}
		slices.Sort(all)
		if got := p.list(); !slices.Equal(got, all[:min(n, len(all))]) {
			t.Fatalf("top %d of %v: %v", n, all, got)
		}
	}
}

// While documents come in, what was found for common words is used again, but
// never to show what is hidden, for an alert, or for longer than it should be.
func TestCommonWordsAreKeptForAWhile(t *testing.T) {
	x := testIndex(t, 300)
	ctx := context.Background()
	defer func(n int, d time.Duration) { manyPages, manyFor = n, d }(manyPages, manyFor)
	manyPages, manyFor = 50, time.Hour
	add := func(id int64) {
		t.Helper()
		if err := x.write(ctx, func(tx *sql.Tx) error {
			return x.insert(ctx, tx, library.Document{ID: id, Title: "tax", Law: "gst", Date: "2024-05-01", CreatedAt: time.Unix(1e9+id, 0)}, library.Judgment{}, nil, []library.DocPage{{Page: reader.Page{N: 1, Text: "tax", Quality: 90}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	total := func(q Query) int {
		t.Helper()
		a, err := x.answer(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return a.total
	}
	tax := Parse("tax")
	n := total(tax)
	add(10001)
	if got := total(tax); got != n {
		t.Fatalf("looked everything up again: %d documents, had %d", got, n)
	}
	alert := tax
	alert.Since, alert.Sort = 1e9+10000, "newest"
	if a, err := x.answer(ctx, alert, nil); err != nil || len(a.ranked) != 1 {
		t.Fatalf("an alert missed the new document: %v %v", a.ranked, err)
	}
	// The alert looked everything up, and others now share that.
	if got := total(tax); got != n+1 {
		t.Fatalf("%d documents, want %d", got, n+1)
	}
	// Hidden documents go at once.
	if err := x.write(ctx, func(tx *sql.Tx) error { x.changed[10001] = fact{}; return remove(ctx, tx, 10001) }); err != nil {
		t.Fatal(err)
	}
	if got := total(tax); got != n {
		t.Fatalf("a hidden document is still found: %d, want %d", got, n)
	}
	// When the time is over the new one shows, though nothing changes any more.
	add(10003)
	total(tax)
	for k, i := range x.scans.m {
		i.until = time.Now()
		x.scans.m[k] = i
	}
	if got := total(tax); got != n+1 {
		t.Fatalf("the new document never shows: %d, want %d", got, n+1)
	}
	// Words that are quick to look up always see everything.
	manyPages = 1 << 30
	add(10005)
	x.scans.m = nil
	n = total(tax)
	add(10007)
	if got := total(tax); got != n+1 {
		t.Fatalf("%d documents, want %d", got, n+1)
	}
}
