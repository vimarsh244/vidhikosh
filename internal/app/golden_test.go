package app

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/vimarsh244/vidhikosh/internal/search"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

type goldenDoc struct {
	ID                                                int
	Source, Kind, Law, Number, Authority, Title, Date string
	Pages                                             []string
	Judgment                                          []string
}

// Real queries over real documents: the document must be within the first
// "within" results, exact matches counted first.
var golden = []struct {
	q      string
	id     int
	within int
}{
	// numbers, as people type them
	{"01/2025-Central Tax", 1260, 1},
	{"notification 02/2022 central tax", 1266, 1},
	{"03/2020-central tax", 1272, 1},
	{"04/2026-Integrated Tax (Rate)", 2070, 1},
	{"07/2026-Union Territory Tax (Rate)", 2370, 1},
	{"257/03/2026-GST", 2820, 1},
	{"circular no 263/09/2026", 2826, 1},
	{"Notification No. 42/2026-27", 12, 1},
	{"20/2026-27", 36, 2},
	{"Notification No. 153/2026", 766, 2},
	{"circular 07/2026", 774, 3},
	{"C.A. No. 7365/2012", 895, 1},
	{"SLP(Crl) No. 22371/2026", 894, 1},
	{"Diary No. 46755/2026", 891, 1},
	{"[2026] 10 S.C.R. 318", 953, 1},
	{"NO.GST-ARA- 35/2022-23/B- 152", 522, 2},
	// parties
	{"Jyoti Sales Corporation", 890, 1},
	{"jarnail singh bajwa", 894, 1},
	{"dow chemical international", 891, 1},
	{"Tulip Suppliers Sabina Rungta", 783, 1},
	{"Sunstar Home Appliances", 792, 1},
	{"cadila health care", 952, 1},
	{"mepco industries madurai", 953, 1},
	{"rochem separation systems", 528, 3},
	{"orissa rural housing development corporation", 954, 1},
	// subjects
	{"demo vehicles input tax credit", 852, 1},
	{"delay condonation in appeal", 1038, 1},
	{"e-hearing of appeals maharashtra sales tax tribunal", 1026, 1},
	{"reimbursement of SGST movie tickets", 834, 2},
	{"section 16(4) RCM supplies time limit", 864, 2},
	{"warranty extended warranty ITC", 870, 1},
	{"principal place of business amendment rule 14A", 630, 2},
	{"metro rail mode of transport e-way bill", 635, 1},
	{"e-invoice scheduled maintenance", 634, 1},
	{"gross and net GST revenue November 2026", 632, 1},
	{"54th GST council meeting minutes", 48, 1},
	{"GST council 15th meeting", 276, 2},
	{"halal certification meat", 90, 1},
	{"red sanders export policy", 102, 2},
	{"import policy raw sugar", 24, 1},
	{"port restriction bangladesh", 126, 1},
	{"low ash metallurgical coke quantitative restriction", 174, 1},
	{"de-oiled rice bran", 162, 1},
	{"transfer pricing tolerance range wholesale", 766, 1},
	{"depository receipts InvITs", 924, 2},
	{"KYC review periodicity FPI", 927, 1},
	{"accredited investors framework", 919, 1},
	{"FATCA reporting", 918, 1},
	{"digital accessibility timeline sebi", 926, 1},
	{"tds kind:notification law:income-tax", 776, 3},
	// misspelt
	{"acredited investors", 919, 2},
}

func TestGolden(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	ctx := context.Background()
	fh, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	z, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	var docs []goldenDoc
	if err := json.NewDecoder(z).Decode(&docs); err != nil {
		t.Fatal(err)
	}
	f := fake{key: "golden", files: map[string]sources.RawFile{}}
	for _, d := range docs {
		id := strconv.Itoa(d.ID)
		it := sources.Item{SourceID: id, Kind: d.Kind, Law: d.Law, Number: d.Number, Authority: d.Authority, Title: d.Title, IssuedOn: d.Date, Files: []sources.FileRef{{URL: "x"}}}
		if j := d.Judgment; len(j) == 5 {
			it.Judgment = &sources.Judgment{Court: j[0], Bench: j[1], CaseNumber: j[2], Petitioner: j[3], Respondent: j[4]}
		}
		f.items = append(f.items, it)
		f.files[id] = html(strings.Join(d.Pages, "\n"))
	}
	a := newApp(t, t.TempDir(), f)
	defer a.Stop(ctx)
	if found, added := a.ingest(t, f); added != len(docs) {
		t.Fatalf("%d of %d documents added", added, found)
	}
	a.settle(t)
	syn := a.Lib.Synonyms(ctx)
	for _, g := range golden {
		q := search.Parse(g.q)
		r, err := a.Index.Search(ctx, q, syn)
		if err != nil {
			t.Fatal(g.q, err)
		}
		at, seen := 0, map[int64]bool{}
		var got []string
		for _, h := range append(append([]search.Hit{}, r.Exact...), r.Hits...) {
			if seen[h.Doc.ID] {
				continue
			}
			seen[h.Doc.ID] = true
			var sid string
			a.DB.Read().QueryRow(`SELECT source_id FROM document_sources WHERE document_id=? LIMIT 1`, h.Doc.ID).Scan(&sid)
			if len(got) < 4 {
				got = append(got, sid)
			}
			if sid == strconv.Itoa(g.id) && at == 0 {
				at = len(seen)
			}
		}
		if at == 0 || at > g.within {
			t.Errorf("%q: document %d is at %d, want within %d; first are %v", g.q, g.id, at, g.within, got)
		}
	}
}
