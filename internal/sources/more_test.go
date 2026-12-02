package sources

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
)

func at(s string) *url.URL { return mustURL(s) }

func TestGSTCouncilParse(t *testing.T) {
	m := parseCouncil(fixtureDoc(t, "gstc/meeting.html"), at(gstcBase+"/gst-council-meeting"))
	if len(m) < 15 || m[0].SourceID != "56th-gst-council-meeting/agenda" || m[0].IssuedOn != "2025-09-03" || m[1].Title != "Minutes of the 56th GST Council Meeting" {
		t.Fatalf("%d %+v", len(m), m[:2])
	}
	a := parseRulings(fixtureDoc(t, "gstc/aar.html"), at(gstcBase+"/authority-for-advance-ruling"), "aar")
	if len(a) != 10 || a[0].Title != "In re Jivraj Tea International Private Limited" || a[0].Number != "GUJ/GAAR/ R/2026/42" || a[0].IssuedOn != "2026-10-29" || a[0].Judgment.Bench != "Gujarat" || a[0].Judgment.Court != "aar" || !a[7].Human || a[8].Human {
		t.Fatalf("%d %+v %+v", len(a), a[0], a[0].Judgment)
	}
	b := parseRulings(fixtureDoc(t, "gstc/aaar.html"), at(gstcBase+"/appellate-orders"), "aaar")
	if len(b) != 10 || b[0].IssuedOn != "2026-09-23" || b[0].Number != "AAAR.COM/03/2024" || !strings.Contains(b[0].Meta["against"], "TSAAR") {
		t.Fatalf("%d %+v", len(b), b[0])
	}
}

func TestGSTNParse(t *testing.T) {
	rows, err := parseGSTN(fixture(t, "gstn/list.json"))
	if err != nil || len(rows) != 3 {
		t.Fatal(len(rows), err)
	}
	it := rows[0].item()
	if it.SourceID != "694" || it.IssuedOn != "2026-12-01" || it.Kind != "advisory" || it.Meta["module"] != "Registration" {
		t.Fatalf("%+v", it)
	}
	if _, err := parseGSTN([]byte("<html>")); err == nil {
		t.Fatal("a page was accepted as JSON")
	}
}

func TestBudgetParse(t *testing.T) {
	items := parseBudget(fixtureDoc(t, "budget/home.html"), at(budgetHome))
	var fb, n bool
	for _, it := range items {
		fb = fb || strings.Contains(it.Title, "Finance Bill") && it.Kind == "budget"
		n = n || it.Kind == "notification" && it.Number == "01/2026-Customs" && it.Law == "customs"
		if strings.Contains(it.SourceID, "AFS") {
			t.Fatalf("spending documents: %+v", it)
		}
	}
	if !fb || !n || items[0].Meta["budget_year"] != "2026" {
		t.Fatalf("%v %v %+v", fb, n, items[0])
	}
}

func TestCourtLists(t *testing.T) {
	it, rows := parseITAT(fixtureDoc(t, "itat/notices.html"), at(itatNotices))
	if rows < 10 || len(it) == 0 || len(it) >= rows || it[0].IssuedOn != "2026-12-03" || it[0].Meta["bench"] != "Mumbai" {
		t.Fatalf("%d of %d %+v", len(it), rows, it[0])
	}
	n := parseNCLAT(fixtureDoc(t, "nclat/home.html"), at(nclatHome))
	if len(n) < 5 || n[0].Judgment.Bench != "Delhi" || n[0].IssuedOn != "2026-12-02" || n[1].Judgment.Respondent != "Sabina Rungta" {
		t.Fatalf("%d %+v", len(n), n[0])
	}
	c := parseNCLATCirculars(fixtureDoc(t, "nclat/circulars.html"), at(nclatHome))
	if len(c) < 10 || c[0].IssuedOn != "2026-09-10" {
		t.Fatalf("%d %+v", len(c), c[0])
	}
	s, rows := parseSCI(fixtureDoc(t, "sci/latest.html"))
	if rows < 50 || len(s) == 0 || len(s) > rows/3 {
		t.Fatalf("%d of %d", len(s), rows)
	}
	for _, x := range s {
		if x.Judgment.Petitioner == "" || x.Number == "" || !strings.HasPrefix(x.Files[0].URL, "https://www.sci.gov.in/sci-get-pdf/?diary_no=") {
			t.Fatalf("%+v", x)
		}
	}
}

func TestTaxParty(t *testing.T) {
	for s, law := range map[string]string{
		"THE PRINCIPAL COMMISSIONER OF INCOME TAX - 1 AHMEDABAD Vs AIA ENGINEERING LIMITED": "income-tax",
		"WORLDLY ISPAT PRIVATE LIMITED Vs STATE TAX OFFICER 1":                              "gst",
		"HT MEDIA LIMITED versus PRINCIPAL COMMISSIONER DELHI SOUTH GOODS AND SERVICE TAX":  "gst",
		"X LTD VS DCIT CIRCLE 1":                "income-tax",
		"A VS COMMISSIONER OF CUSTOMS":          "customs",
		"SHIWANGI VS. VIJAY KUMAR ROHILLA":      "",
		"RAVI KUMAR BID VS. COAL INDIA LIMITED": "",
		"STATE OF GUJARAT VS CITY CORPORATION":  "",
	} {
		if got, _ := TaxParty(s); got != law {
			t.Errorf("%s: %q, want %q", s, got, law)
		}
	}
}

func TestLabourAndProfession(t *testing.T) {
	e := parseEPFO(fixtureDoc(t, "epfo/circulars.html"), at(epfoURL))
	if len(e) < 4 || e[1].IssuedOn != "2026-10-14" || e[1].Department != "HRD" || !e[1].ListOnly {
		t.Fatalf("%d %+v", len(e), e)
	}
	i, rows := parseICAI(fixtureDoc(t, "icai/announcements.html"), at(icaiURL))
	if rows < 10 || len(i) == 0 || len(i) == rows {
		t.Fatalf("%d of %d", len(i), rows)
	}
	for _, x := range i {
		if x.IssuedOn == "" || reICAISkip.MatchString(x.Title) {
			t.Fatalf("%+v", x)
		}
	}
}

func TestStateGST(t *testing.T) {
	m := parseMaharashtra(fixtureDoc(t, "mh/mgst.html"), at(mhBase), 0)
	if len(m) < 50 || m[0].IssuedOn != "2026-11-06" || !strings.Contains(m[0].Number, "13T/2026") || !strings.Contains(m[0].Files[0].URL, "%20") {
		t.Fatalf("%d %+v", len(m), m[0])
	}
	g := parseGujarat(fixtureDoc(t, "gj/home.html"), at(gjHome))
	if len(g) < 20 || g[0].IssuedOn != "2024-07-31" {
		t.Fatalf("%d %+v", len(g), g[0])
	}
}

func TestProvisionText(t *testing.T) {
	b, err := provisionText(fixture(t, "cbic-acts/section16.html"))
	if err != nil || !strings.Contains(b, "input tax credit") || strings.Contains(b, "<") || strings.Count(b, "\n\n") < 10 {
		t.Fatalf("%v %.400s", err, b)
	}
	// The subject of an amendment made in 2024.
	if !strings.Contains(b, "(5)") || !strings.Contains(b, "thirtieth day of November") {
		t.Fatalf("missing text: %s", b)
	}
	if b, _ := provisionText([]byte("<html><body><app-root></app-root></body></html>")); b != "" {
		t.Fatal("the portal's empty page was taken for text")
	}
	for in, want := range map[string]string{"Section 16": "16", "Section 122A": "122A", "Rule 36": "36", "Rule 88D.": "88D", "Schedule I": "", "Section 10-A": "10-A"} {
		if got := sectionNumber(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestOpenCourts(t *testing.T) {
	var buf bytes.Buffer
	day := time.Date(2025, 4, 24, 0, 0, 0, 0, time.UTC).UnixNano()
	w := parquet.NewGenericWriter[hcRow](&buf)
	w.Write([]hcRow{
		{Title: "TAXAP/308/2025 of THE PRINCIPAL COMMISSIONER OF INCOME TAX - 1 Vs AIA ENGINEERING LIMITED", Link: "court/cnrorders/gujarathc/orders/GJHC1_1_2025-04-24.pdf", CNR: "GJHC1", Decided: day, Disposal: "37-DISMISSED FOR DEFAULT @ ADMISSION", Court: "High Court of Gujarat"},
		{Title: "CR.MA/22143/2021 of JETHABHAI Vs STATE OF GUJARAT", Link: "x/y.pdf", CNR: "GJHC2"},
		{Title: "OLR/67/2025 of OFFICIAL LIQUIDATOR Vs NA", Link: "x/z.pdf", CNR: "GJHC3"},
		{Title: "TAXAP/9/2025 of A LIMITED Vs B LIMITED", Link: "x/w.pdf", CNR: "GJHC4"},
	})
	w.Close()
	var got []Item
	h := openCourts{true}
	if err := h.parse(buf.Bytes(), "metadata/parquet/year=2025/court=24_17/bench=gujarathc/metadata.parquet", func(i Item) error { got = append(got, i); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].IssuedOn != "2025-04-24" || got[0].Number != "TAXAP/308/2025" || got[0].Judgment.Outcome != "dismissed" || got[0].Judgment.Petitioner != "THE PRINCIPAL COMMISSIONER OF INCOME TAX - 1" ||
		got[0].Files[0].URL != hcBucket+"/data/pdf/year=2025/court=24_17/bench=gujarathc/GJHC1_1_2025-04-24.pdf" || !strings.Contains(got[0].Meta["credit"], "CC-BY-4.0") {
		t.Fatalf("%d %+v", len(got), got)
	}
	if err := h.parse([]byte("not parquet at all"), "k", func(Item) error { return nil }); err == nil {
		t.Fatal("rubbish was read")
	}
	if !wantCourt("", "a/court=24_17/b") || !wantCourt("7_26, 24_17", "a/court=24_17/b") || wantCourt("7_26", "a/court=24_17/b") {
		t.Fatal("court filter")
	}
}

func TestHSNWorkbook(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	put := func(n, s string) { w, _ := z.Create(n); w.Write([]byte(s)) }
	var ss, r1 strings.Builder
	ss.WriteString(`<sst><si><t>HSN_CD</t></si><si><t>Description</t></si><si><r><t>LIVE </t></r><r><t>HORSES</t></r></si><si><t>SAC_CD</t></si>`)
	r1.WriteString(`<worksheet><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row><row r="2"><c r="A2"><v>101</v></c><c r="B2" t="s"><v>2</v></c></row>`)
	for i := range 11000 {
		fmt.Fprintf(&r1, `<row><c r="A%d"><v>%d</v></c><c r="B%d" t="inlineStr"><is><t>Thing %d</t></is></c></row>`, i+3, 10000000+i, i+3, i)
	}
	ss.WriteString(`</sst>`)
	r1.WriteString(`</sheetData></worksheet>`)
	put("xl/sharedStrings.xml", ss.String())
	put("xl/worksheets/sheet1.xml", r1.String())
	put("xl/worksheets/sheet2.xml", `<worksheet><sheetData><row><c r="A1" t="s"><v>3</v></c></row><row><c r="A2"><v>9954</v></c><c r="B2" t="inlineStr"><is><t>Construction</t></is></c></row></sheetData></worksheet>`)
	z.Close()
	d, err := parseHSN(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if d.HSN[0] != (HSN{"0101", "HSN", "LIVE HORSES"}) || d.HSN[len(d.HSN)-1] != (HSN{"9954", "SAC", "Construction"}) {
		t.Fatalf("%+v %+v", d.HSN[0], d.HSN[len(d.HSN)-1])
	}
}
