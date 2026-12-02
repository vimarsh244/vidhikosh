package sources

import (
	"context"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// maharashtra reads the state GST department's circular tables.
type maharashtra struct{}

func init() { register(maharashtra{}); register(gujarat{}) }

const mhBase = "https://www.mahagst.gov.in"

var mhLists = []struct{ path, what, kind, law string }{
	{"gst-circulars-mgst", "MGST", "circular", "gst"},
	{"gst-circulars-cgst", "CGST", "circular", "gst"},
	{"gst-circulars-igst", "IGST", "circular", "gst"},
	{"vat-trade-circulars", "VAT", "circular", "gst"},
	{"profession-tax-and-allied-acts-trade-circulars", "Profession Tax", "circular", "general"},
}

func (maharashtra) Info() Info {
	return Info{Key: "maharashtra-gst", Name: "Maharashtra GST", Home: mhBase + "/",
		Covers:   "Trade circulars: MGST, CGST, IGST, VAT and profession tax.",
		Missing:  "State notifications, which come in the state gazette.",
		Schedule: 6 * time.Hour, Delay: 3 * time.Second, Laws: []string{"gst"}, Priority: 4,
		Check: mhBase + "/en/gst-circulars-mgst", CheckWant: "Trade Circular"}
}

func (m maharashtra) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	for i, l := range mhLists {
		n, err := m.list(ctx, e, i, 1, emit)
		if err != nil {
			return cursor, err
		}
		if n == 0 && i == 0 {
			return cursor, ErrDrift{"no rows in " + l.path}
		}
	}
	return cursor, nil
}

func (maharashtra) list(ctx context.Context, e *Env, i, p int, emit Emit) (int, error) {
	l := mhLists[i]
	u := mhBase + "/en/" + l.path
	if p > 1 {
		u += "?page=" + strconv.Itoa(p)
	}
	doc, base, err := page(ctx, e, u)
	if err != nil {
		return 0, err
	}
	items := parseMaharashtra(doc, base, i)
	for _, it := range items {
		if err := emit(it); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

// Backfill reads one page per call.
func (m maharashtra) Backfill(ctx context.Context, e *Env, _, _, cursor string, emit Emit) (string, bool, error) {
	a, b, _ := strings.Cut(cursor, "/")
	i, _ := strconv.Atoi(a)
	p, _ := strconv.Atoi(b)
	p = max(p, 1)
	if i >= len(mhLists) {
		return cursor, true, nil
	}
	n, err := m.list(ctx, e, i, p, emit)
	if err != nil {
		return cursor, false, err
	}
	if n == 0 || p >= 100 {
		i, p = i+1, 0
	}
	return strconv.Itoa(i) + "/" + strconv.Itoa(p+1), i >= len(mhLists), nil
}

func parseMaharashtra(doc *goquery.Document, base *url.URL, list int) []Item {
	l := mhLists[list]
	var out []Item
	doc.Find("table tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		if td.Length() < 4 {
			return
		}
		u := Abs(base, tr.Find("a[href]").Last().AttrOr("href", ""))
		number, title := model.Clean(td.Eq(2).Text()), model.Clean(td.Eq(3).Text())
		if !strings.Contains(strings.ToLower(u), ".pdf") || (number == "" && title == "") {
			return
		}
		if title == "" {
			title = number
		}
		out = append(out, Item{SourceID: l.path + "/" + path.Base(mustPath(u)), Kind: l.kind, Law: l.law, Authority: "Maharashtra State Tax", Title: title, Number: number, IssuedOn: model.ParseDate(model.Clean(td.Eq(1).Text())),
			PageURL: mhBase + "/en/" + l.path, Files: []FileRef{{u, ""}}, Meta: map[string]string{"state": "Maharashtra", "category": l.what}})
	})
	return out
}

func mustPath(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	return p.Path
}

func (maharashtra) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}

// gujarat reads the links on the state department's home page.
type gujarat struct{}

const gjHome = "https://commercialtax.gujarat.gov.in/vatwebsite/home/home.jsp"

func (gujarat) Info() Info {
	return Info{Key: "gujarat-gst", Name: "Gujarat GST", Home: gjHome,
		Covers:   "Circulars, notifications, orders and GST updates linked from the department's home page.",
		Missing:  "Pages the site builds with scripts.",
		Schedule: 12 * time.Hour, Delay: 4 * time.Second, Laws: []string{"gst"}, Priority: 4,
		Check: gjHome, CheckWant: "cir_noti"}
}

func (gujarat) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	doc, base, err := page(ctx, e, gjHome)
	if err != nil {
		return cursor, err
	}
	items := parseGujarat(doc, base)
	if len(items) < 20 {
		return cursor, ErrDrift{"few links on the home page"}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var (
	reGJDate = regexp.MustCompile(`(?i)(\d{1,2})[\s._-]*(?:st|nd|rd|th)?[\s._-]*(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*[\s.,_-]*(20\d\d)`)
	reGJNum  = regexp.MustCompile(`(\d{1,2}[./-]\d{1,2}[./-]20\d\d)`)
	reGJSkip = regexp.MustCompile(`(?i)user.?manual|process flow|tender|holiday|recruit`)
)

func parseGujarat(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	seen := map[string]bool{}
	doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		u := Abs(base, a.AttrOr("href", ""))
		title := model.Clean(a.Text())
		if !strings.Contains(u, "/cir_noti/") || !strings.HasSuffix(strings.ToLower(u), ".pdf") || len(title) < 6 || seen[path.Base(u)] || reGJSkip.MatchString(title) {
			return
		}
		seen[path.Base(u)] = true
		it := Item{SourceID: strings.TrimPrefix(mustPath(u), "/vatwebsite/download/"), Kind: "guidance", Law: "gst", Authority: "Gujarat State Tax", Title: title, PageURL: gjHome, Files: []FileRef{{u, ""}}, Meta: map[string]string{"state": "Gujarat"}}
		l := strings.ToLower(title + " " + mustPath(u))
		switch {
		case strings.Contains(l, "notification"):
			it.Kind = "notification"
		case strings.Contains(l, "circular"):
			it.Kind = "circular"
		case strings.Contains(l, "order"):
			it.Kind = "order"
		}
		if strings.Contains(l, "/vat/") {
			it.Meta["category"] = "VAT"
		}
		if m := reGJDate.FindStringSubmatch(title); m != nil {
			it.IssuedOn = model.ParseDate(m[1] + " " + m[2] + " " + m[3])
		} else if m := reGJNum.FindStringSubmatch(title); m != nil {
			it.IssuedOn = model.ParseDate(m[1])
		}
		out = append(out, it)
	})
	return out
}

func (gujarat) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
