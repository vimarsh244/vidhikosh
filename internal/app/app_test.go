package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/search"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

type fake struct {
	key   string
	items []sources.Item
	files map[string]sources.RawFile
}

func (f fake) Info() sources.Info {
	return sources.Info{Key: f.key, Name: f.key, Schedule: time.Hour, Delay: time.Second}
}
func (f fake) Discover(ctx context.Context, e *sources.Env, c string, emit sources.Emit) (string, error) {
	for _, i := range f.items {
		if err := emit(i); err != nil {
			return c, err
		}
	}
	return "1", nil
}
func (f fake) Fetch(ctx context.Context, e *sources.Env, it sources.Item) (*sources.Raw, error) {
	x, ok := f.files[it.SourceID]
	if !ok {
		return nil, sources.ErrGone
	}
	return &sources.Raw{Files: []sources.RawFile{x}}, nil
}

func html(s string) sources.RawFile {
	return sources.RawFile{Body: []byte("<!doctype html><html><body><p>" + strings.ReplaceAll(s, "\n", "</p><p>") + "</p></body></html>"), Mime: "text/html", URL: "https://example.gov.in/x"}
}

func newApp(t *testing.T, dir string, fs ...fake) *App {
	t.Helper()
	cfg := config.Config{BaseURL: "http://localhost", SecretKey: strings.Repeat("k", 40), CacheDir: dir, StorageDriver: "local", OCRWorkers: 2, FetchUserAgent: "test"}
	a, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(ctx context.Context, key string) (sources.Source, *sources.Env, error) {
		for _, f := range fs {
			if f.key == key {
				return f, &sources.Env{}, nil
			}
		}
		return nil, nil, fmt.Errorf("no %s", key)
	}
	a.Lib.RegisterJobs(resolve)
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *App) ingest(t *testing.T, f fake) (found, added int) {
	t.Helper()
	ctx := context.Background()
	g, err := a.Lib.NewIngester(ctx, f.Info(), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Discover(ctx, nil, "", func(i sources.Item) error { return g.Emit(ctx, i) }); err != nil {
		t.Fatal(err)
	}
	a.Queue.Wake("fetch")
	return g.Found, g.Added
}

func (a *App) settle(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		var n int
		a.DB.Read().QueryRow(`SELECT count(*) FROM jobs WHERE state IN ('queued','running')`).Scan(&n)
		if n == 0 {
			if err := a.Index.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("jobs did not finish")
}

func titles(hs []search.Hit) (out []string) {
	for _, h := range hs {
		out = append(out, h.Doc.Title)
	}
	return
}

func TestPipelineAndSearch(t *testing.T) {
	ctx := context.Background()
	gaz := "MINISTRY OF FINANCE (Department of Revenue)\nNOTIFICATION\nNew Delhi, the 25th November, 2026\nNo. 08/2026-Central Tax\nG.S.R. 1006(E).— In exercise of the powers conferred by section 164 of the Central Goods and Services Tax Act, 2017, the Central Government hereby makes the following further amendments in the notification No. 12/2017-Central Tax, dated the 28th June, 2017. They shall come into force on the 1st day of January, 2027."
	dept := "Notification No. 08/2026 – Central Tax. In exercise of the powers conferred by section 164 of the CGST Act, 2017, the Government makes the Central Goods and Services Tax (Second Amendment) Rules, 2026 on quarterly reconciliation."
	a1 := fake{key: "gaz", items: []sources.Item{
		{SourceID: "CG-DL-E-25112026-279001", Kind: "gazette", Title: "Amendment in rules made under the goods and services tax law", Authority: "Ministry of Finance", Department: "Department of Revenue", PublishedOn: "2026-11-25", IssuedOn: "2026-11-25", Files: []sources.FileRef{{URL: "x"}}, Meta: map[string]string{"gazette_id": "CG-DL-E-25112026-279001", "gazette_type": "Extraordinary"}},
		{SourceID: "rail", Kind: "gazette", Title: "Acquisition of land for railway", Authority: "Ministry of Railways", PublishedOn: "2026-11-25", ListOnly: true},
	}, files: map[string]sources.RawFile{"CG-DL-E-25112026-279001": html(gaz)}}
	b1 := fake{key: "cbic", items: []sources.Item{
		{SourceID: "1", Kind: "notification", Title: "Amendment in CGST Rules, 2017", Number: "08/2026- Central Tax", Law: "gst", Authority: "CBIC", IssuedOn: "2026-11-25", Files: []sources.FileRef{{URL: "y"}}},
		{SourceID: "2", Kind: "notification", Title: "Exempted supplies of services", Number: "12/2017-Central Tax", Law: "gst", Authority: "CBIC", IssuedOn: "2017-06-28", Files: []sources.FileRef{{URL: "z"}}},
		{SourceID: "3", Kind: "circular", Title: "Clarification on input tax credit", Number: "170/02/2022-GST", Law: "gst", Authority: "CBIC", IssuedOn: "2022-07-06", Files: []sources.FileRef{{URL: "w"}}},
		{SourceID: "4", Kind: "circular", Title: "Missing file", Number: "171/03/2022-GST", Law: "gst", IssuedOn: "2022-07-06", Files: []sources.FileRef{{URL: "v"}}},
	}, files: map[string]sources.RawFile{"1": html(dept), "2": html("Notification No. 12/2017-Central Tax. Exempts certain services under section 11."),
		"3": html("Circular No. 170/02/2022-GST. Mandatory furnishing of correct information of ineligible input tax credit under section 16(4) and section 17(5) of the CGST Act. See notification No. 12/2017-Central Tax.")}}
	dir := t.TempDir()
	a := newApp(t, dir, a1, b1)
	a.ingest(t, a1)
	a.settle(t)
	if f, n := a.ingest(t, b1); f != 4 || n != 4 {
		t.Fatal(f, n)
	}
	if f, n := a.ingest(t, b1); f != 4 || n != 0 {
		t.Fatal("second run added", f, n)
	}
	a.settle(t)

	docs, err := a.Lib.Query(ctx, `1=1`, `d.id`, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Two notifications, two circulars and the railway gazette: the gazette
	// and department copies of 08/2026 became one document.
	if len(docs) != 5 {
		for _, d := range docs {
			t.Logf("%d %s %q %q %s %s", d.ID, d.Kind, d.Number, d.Title, d.Date, d.State)
		}
		t.Fatalf("%d documents", len(docs))
	}
	var main library.Document
	for _, d := range docs {
		switch {
		case strings.Contains(d.Number, "08/2026"):
			main = d
		case d.Title == "Missing file" && d.State != "failed":
			t.Errorf("missing file is %s", d.State)
		case strings.HasPrefix(d.Title, "Acquisition") && d.State != "skipped":
			t.Errorf("unwanted gazette is %s", d.State)
		}
	}
	files, _ := a.Lib.Files(ctx, main.ID)
	seen, _ := a.Lib.Sources(ctx, main.ID)
	if len(files) != 2 || len(seen) != 2 || main.EffectiveOn != "2027-01-01" || main.Meta["gsr"] != "1006" || main.Kind != "notification" || main.Law != "gst" {
		t.Fatalf("merged document: files %d sources %d %+v", len(files), len(seen), main)
	}
	rel, err := a.Lib.Related(ctx, main.ID, 10)
	if err != nil || len(rel) != 1 || rel[0].Relation != "amends" || !strings.HasPrefix(rel[0].Number, "12/2017") {
		t.Fatalf("%v %+v", err, rel)
	}

	find := func(q string) search.Result {
		t.Helper()
		r, err := a.Index.Search(ctx, search.Parse(q), map[string][]string{"itc": {"input tax credit"}})
		if err != nil {
			t.Fatal(q, err)
		}
		return r
	}
	for q, want := range map[string]string{
		"08/2026": main.Title, "8/2026-Central Tax": main.Title, "G.S.R. 1006(E)": main.Title, "CG-DL-E-25112026-279001": main.Title, "170/02/2022-GST": "Clarification on input tax credit",
	} {
		if r := find(q); len(r.Exact) == 0 || r.Exact[0].Doc.Title != want {
			t.Errorf("exact %q: %v", q, titles(r.Exact))
		}
	}
	for q, want := range map[string]string{
		"quarterly reconciliation": main.Title, "ITC": "Clarification on input tax credit", `"ineligible input tax credit"`: "Clarification on input tax credit",
		"reconcilation": main.Title, "railway land": "Acquisition of land for railway", "ineligible law:gst kind:circular": "Clarification on input tax credit", "section:16(4)": "Clarification on input tax credit",
	} {
		if r := find(q); len(r.Hits) == 0 || r.Hits[0].Doc.Title != want {
			t.Errorf("%q: %v", q, titles(r.Hits))
		}
	}
	if r := find("credit -ineligible"); len(r.Hits) != 0 {
		t.Errorf("exclusion: %v", titles(r.Hits))
	}
	if r := find("credit from:2023"); len(r.Hits) != 0 {
		t.Errorf("date filter: %v", titles(r.Hits))
	}
	r := find("ineligible credit")
	if !strings.Contains(string(r.Hits[0].Snippet), "<mark>ineligible</mark>") || r.Total != 1 || r.Facets["law"][0].Value != "gst" {
		t.Errorf("%+v", r)
	}
	for _, q := range []string{`"`, `AND OR NOT`, `((`, `a:b:c`, `***`, `-`, `"unclosed phrase`, `'; DROP TABLE docs;--`, `NEAR(a b)`, `^x`, `{title}:x`} {
		find(q)
	}
	if s, err := a.Index.Suggest(ctx, "clarif"); err != nil || len(s) != 1 {
		t.Errorf("suggest: %v %v", s, err)
	}
	if err := a.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	// The index is disposable: delete it and the same answers come back.
	os.RemoveAll(dir + "/search")
	a = newApp(t, dir, a1, b1)
	defer a.Stop(ctx)
	if err := a.Index.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := a.Index.Search(ctx, search.Parse("quarterly reconciliation"), nil); err != nil || len(r.Hits) != 1 {
		t.Fatal("after rebuild", err, titles(r.Hits))
	}
}

func TestScanIsReadAndFound(t *testing.T) {
	for _, n := range []string{"pdftoppm", "tesseract"} {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip(n)
		}
	}
	ctx := context.Background()
	b, err := os.ReadFile("../reader/testdata/scan.pdf")
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(t, t.TempDir())
	defer a.Stop(ctx)
	id, err := a.Lib.AddUpload(ctx, library.Upload{Title: "Scanned notification", Kind: "notification", Body: b, By: "test"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.Lib.AddUpload(ctx, library.Upload{Title: "Same file", Kind: "notification", Body: b, By: "test"})
	if err != nil || again != id {
		t.Fatal("duplicate upload made a new document", again, err)
	}
	a.settle(t)
	r, err := a.Index.Search(ctx, search.Parse("raw import policy condition chapter 29"), nil)
	if err != nil || len(r.Hits) != 1 || r.Hits[0].Method != "ocr" {
		t.Fatalf("%v %+v", err, r.Hits)
	}
	d, _ := a.Lib.Get(ctx, id)
	if !strings.Contains(d.Number, "52") || d.IssuedOn != "2026-11-30" {
		t.Logf("parsed: %q %q", d.Number, d.IssuedOn)
	}
	fs, _ := a.Lib.Files(ctx, id)
	p, err := a.Lib.PageDetail(ctx, fs[0].SHA, 1)
	if err != nil || len(p.Words) < 100 {
		t.Fatal(err, len(p.Words))
	}
}

func TestSameTitleTwice(t *testing.T) {
	a := newApp(t, t.TempDir())
	defer a.Stop(context.Background())
	f := fake{key: "src", items: []sources.Item{
		{SourceID: "1", Kind: "circular", Title: "Corrigendum", IssuedOn: "2026-01-01", ListOnly: true},
		{SourceID: "2", Kind: "circular", Title: "Corrigendum", IssuedOn: "2026-02-01", ListOnly: true},
	}}
	if found, added := a.ingest(t, f); found != 2 || added != 2 {
		t.Fatalf("found %d, added %d", found, added)
	}
}
