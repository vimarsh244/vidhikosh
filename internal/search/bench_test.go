package search

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/reader"
)

// TestBench measures search at a given size. It is run by hand:
//
//	BENCH_PAGES=500000 BENCH_TEXT=dir-of-txt BENCH_DIR=scratch go test ./internal/search -run TestBench -v -timeout 2h
func TestBench(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("BENCH_PAGES"))
	if n == 0 {
		t.Skip("BENCH_PAGES not set")
	}
	files, _ := filepath.Glob(os.Getenv("BENCH_TEXT") + "/*.txt")
	var sents []string
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, s := range strings.FieldsFunc(string(b), func(r rune) bool { return r == '.' || r == ';' || r == '\f' }) {
			if s = strings.Join(strings.Fields(s), " "); len(s) > 40 && len(s) < 600 {
				sents = append(sents, s)
			}
		}
	}
	t.Logf("%d real sentences from %d files", len(sents), len(files))
	rnd := rand.New(rand.NewSource(1))
	// Names and numbers give the long tail real text has.
	name := func() string {
		b := make([]byte, 5+rnd.Intn(6))
		for i := range b {
			b[i] = "aeioukrshtnmpbdgl"[rnd.Intn(17)]
		}
		return string(b)
	}
	x := New(os.Getenv("BENCH_DIR"), nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := x.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	laws := []string{"gst", "income-tax", "customs", "company", "securities", "banking"}
	kinds := []string{"notification", "circular", "judgment", "order"}
	have := 0
	x.rd().QueryRow(`SELECT count(*) FROM page_rows`).Scan(&have)
	start := time.Now()
	id := int64(have)
	for have < n {
		err := x.write(ctx, func(tx *sql.Tx) error {
			for k := 0; k < 200 && have < n; k++ {
				id++
				np := 1 + rnd.Intn(19)
				d := library.Document{ID: id, Title: name() + " v " + name() + " " + sents[rnd.Intn(len(sents))], Number: fmt.Sprintf("%d/%d", rnd.Intn(400)+1, 2015+rnd.Intn(12)),
					Kind: kinds[rnd.Intn(4)], Law: laws[rnd.Intn(6)], Date: fmt.Sprintf("%d-%02d-%02d", 2010+rnd.Intn(17), 1+rnd.Intn(12), 1+rnd.Intn(28)), Language: "en", Source: "x", Pages: np, Meta: map[string]string{}}
				var pages []library.DocPage
				for p := 0; p < np; p++ {
					var sb strings.Builder
					for w := 0; w < 320; {
						s := sents[rnd.Intn(len(sents))]
						w += strings.Count(s, " ") + 1
						sb.WriteString(s)
						fmt.Fprintf(&sb, " %s %d/%d. ", name(), rnd.Intn(99999), 2000+rnd.Intn(27))
					}
					pages = append(pages, library.DocPage{Page: reader.Page{N: p + 1, Text: sb.String(), Method: "text", Quality: 90}})
				}
				have += np
				if err := x.insert(ctx, tx, d, library.Judgment{}, []string{"x"}, pages); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("indexed to %d pages in %s", have, time.Since(start).Round(time.Second))
	if _, err := x.w.Exec(`INSERT INTO page_fts(page_fts) VALUES('optimize')`); err != nil {
		t.Fatal(err)
	}
	x.w.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	st, _ := os.Stat(x.path)
	t.Logf("index is %.2f GB for %d pages, %d documents", float64(st.Size())/1e9, have, id)
	for _, qs := range []string{"margin framework", `"143(2)" circular`, "company*", `"central government" notification`, "notification", "input tax credit reversal", "section 16 law:gst", "appeal dismissed kind:judgment from:2024-01-01", "the appellant", "tax -penalty", "zzqqxx nothing", "notification law:gst year:2025"} {
		q := Parse(qs)
		q.PerPage = 20
		var r, f []float64
		hits := 0
		for i := 0; i < 7; i++ {
			x.gen.Add(1) // nothing kept
			s := time.Now()
			m := q.match(nil, false)
			found, _, err := x.scan(ctx, m, q.Filters.tagExpr(), true, false)
			if err != nil {
				t.Fatal(qs, err)
			}
			out, err := x.leftOut(ctx, q.without())
			if err != nil {
				t.Fatal(qs, err)
			}
			ok := x.wanted(q.Filters, out)
			ranked, _ := x.rank(found, ok)
			r = append(r, ms(s))
			s = time.Now()
			ids := found.docs(ok)
			x.facetsOf(ids)
			total := len(ids)
			f = append(f, ms(s))
			hits = max(len(ranked), total)
		}
		sort.Float64s(r)
		sort.Float64s(f)
		t.Logf("%-46s rank %7.1f ms  counts %7.1f ms  (%d)", qs, r[3], f[3], hits)
	}
}
