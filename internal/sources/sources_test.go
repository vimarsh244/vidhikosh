package sources

import (
	"bytes"
	"os"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixtureDoc(t *testing.T, name string) *goquery.Document {
	t.Helper()
	d, err := goquery.NewDocumentFromReader(bytes.NewReader(fixture(t, name)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestEgazetteParse(t *testing.T) {
	items, total, err := parseEgazette(fixtureDoc(t, "egazette/day1.html"))
	if err != nil || total != 52 || len(items) != 15 {
		t.Fatal(len(items), total, err)
	}
	it := items[0]
	if it.Authority != "Ministry of Railways" || it.PublishedOn != "2026-11-04" || it.Files[0].URL == "" || it.Meta["gazette_type"] != "Extraordinary" {
		t.Fatalf("%+v", it)
	}
	if egWanted("Finance", it) || !egWanted("labour\nrailways", it) {
		t.Fatal("ministry filter")
	}
	week, _, err := parseEgazette(fixtureDoc(t, "egazette/week1.html"))
	if err != nil || len(week) != 20 || week[0].SourceID != "CG-DL-W-01122026-278337" || week[0].Files[0].URL != "https://egazette.gov.in/WriteReadData/2026/278337.pdf" || week[0].Authority != "" {
		t.Fatalf("%d %v %+v", len(week), err, week[0])
	}
	if _, _, err := parseEgazette(fixtureDoc(t, "egazette/home.html")); err == nil {
		t.Fatal("home page accepted as a list")
	}
	if hiddenFields(fixtureDoc(t, "egazette/search.html")).Get("__VIEWSTATE") == "" {
		t.Fatal("no view state")
	}
}

func TestCBICParse(t *testing.T) {
	gst := registry["cbic-gst"].(cbic)
	for _, c := range []struct{ file, kind, service string }{
		{"notifications", "notification", "cbic-notification-msts"}, {"circulars", "circular", "cbic-circular-msts"},
		{"rules", "rules", "cbic-rule-msts"}, {"forms", "form", "cbic-form-msts"},
	} {
		items, err := parseCBIC(fixture(t, "cbic/"+c.file+".json"), cbicList{service: c.service, kind: c.kind}, gst)
		if err != nil || len(items) == 0 {
			t.Fatal(c.file, len(items), err)
		}
		if it := items[0]; it.Title == "" || len(it.Files) == 0 || it.Law != "gst" {
			t.Fatalf("%s %+v", c.file, it)
		}
	}
	items, _ := parseCBIC(fixture(t, "cbic/notifications.json"), cbicList{service: "cbic-notification-msts", kind: "notification"}, gst)
	if it := items[0]; it.Number != "08/2026- Central Tax" || it.IssuedOn != "2026-11-25" || it.Files[0].URL != "https://taxinformation.cbic.gov.in/api/cbic-notification-msts/download/1010838/ENG" || len(it.Files) != 2 {
		t.Fatalf("%+v", it)
	}
	ins, err := parseCBIC(fixture(t, "cbic/instructions.json"), cbicList{service: "cbic-instruction-msts", kind: "instruction", filter: true}, registry["cbic-customs"].(cbic))
	if err != nil || len(ins) == 0 || ins[0].IssuedOn != "2026-11-12" {
		t.Fatal(ins, err)
	}
	if _, err := parseCBIC([]byte("<html>Request Rejected</html>"), cbicList{kind: "circular"}, gst); err != ErrNeedsPerson {
		t.Fatal(err)
	}
	if b, err := cbicPDF([]byte(`{"data":"JVBERi0="}`)); err != nil || string(b) != "%PDF-" {
		t.Fatal(b, err)
	}
}

func TestSEBIParse(t *testing.T) {
	items := parseSEBI(fixtureDoc(t, "sebi/circulars.html"), mustURL(sebiList(7)), "circular")
	if len(items) != 25 || items[0].SourceID != "99682" || items[0].IssuedOn != "2026-12-01" || items[0].Title == "" {
		t.Fatalf("%d %+v", len(items), items[0])
	}
	if f, ok := sebiFile(fixture(t, "sebi/detail.html")); !ok || f != "https://www.sebi.gov.in/sebi_data/attachdocs/dec-2026/1796127395961.pdf" {
		t.Fatal(f)
	}
}

func TestRBIParse(t *testing.T) {
	items, err := parseRBIFeed(fixture(t, "rbi/feed.xml"))
	if err != nil || len(items) != 3 || items[0].IssuedOn != "2026-11-30" {
		t.Fatalf("%v %+v", err, items)
	}
	md := parseRBIDirections(fixtureDoc(t, "rbi/directions.html"), mustURL(rbiBase))
	if len(md) < 20 || md[0].SourceID != "md11322" || md[0].IssuedOn != "2018-07-03" || md[0].Department == "" {
		t.Fatalf("%d %+v", len(md), md[0])
	}
	b, num := rbiBody(fixture(t, "rbi/notification.html"))
	if num != "RBI/DOR/2026-27/319" || len(b) < 1000 {
		t.Fatal(num, len(b))
	}
}

func TestIBBIParse(t *testing.T) {
	items := parseIBBI(fixtureDoc(t, "ibbi/circulars.html"), mustURL(ibbiHome+"/legal-framework/circulars"), "circular", "")
	if len(items) < 5 || items[0].IssuedOn != "2026-10-30" || items[0].Files[0].URL != "https://ibbi.gov.in/uploads/legalframwork/40e3889b945ee592774ba2eb955e8eb5.pdf" {
		t.Fatalf("%d %+v", len(items), items)
	}
	j := parseIBBI(fixtureDoc(t, "ibbi/nclat.html"), mustURL(ibbiHome+"/orders/nclat"), "judgment", "nclat")
	if len(j) < 5 || j[0].Judgment.CaseNumber != "CA (AT) (Ins) No. 1959 & 1978 of 2026" || j[0].Judgment.Respondent != "Rajan Deshraj Agarwal & Anr" {
		t.Fatalf("%d %+v", len(j), j[0].Judgment)
	}
}

func TestIncomeTaxParse(t *testing.T) {
	items := parseITNews(fixtureDoc(t, "incometax/news.html"), mustURL(itNews))
	if len(items) < 5 || items[0].Number != "Notification No. 155/2026" || items[0].IssuedOn != "2026-11-27" || items[0].PublishedOn != "2026-11-30" || len(items[0].Files) != 1 {
		t.Fatalf("%d %+v", len(items), items[0])
	}
}

func TestDGFTParse(t *testing.T) {
	items := parseDGFT(fixtureDoc(t, "dgft/notifications.html"), mustURL("https://www.dgft.gov.in/CP/?opt=notification"), "notification", "Notification No. ")
	if len(items) < 10 || items[0].Number != "Notification No. 52/2026-27" || items[0].IssuedOn != "2026-11-30" || items[0].SourceID != "notification/8083fa37-246f-4ecd-8460-5f08e72fb711" {
		t.Fatalf("%d %+v", len(items), items[0])
	}
}
