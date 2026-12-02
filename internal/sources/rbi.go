package sources

import (
	"bytes"
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mmcdole/gofeed"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// rbi reads notification pages as HTML: the PDF copies sit behind a CAPTCHA,
// while the pages carry the full text.
type rbi struct{}

func init() { register(rbi{}) }

const rbiBase = "https://www.rbi.org.in/Scripts/"

func (rbi) Info() Info {
	return Info{Key: "rbi", Name: "Reserve Bank of India", Home: "https://www.rbi.org.in/",
		Covers:   "Notifications as they are issued, and every current Master Direction, as full page text.",
		Missing:  "RBI's own PDF copies, which ask for a CAPTCHA. Notifications from before this library started, except Master Directions.",
		Schedule: 2 * time.Hour, Delay: 3 * time.Second, Laws: []string{"banking", "fema"}, Priority: 6,
		Check: "https://www.rbi.org.in/notifications_rss.xml", CheckWant: "<item>"}
}

func (rbi) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	r, err := s.Get(ctx, "https://www.rbi.org.in/notifications_rss.xml")
	if err != nil {
		return cursor, err
	}
	items, err := parseRBIFeed(r.Body)
	if err != nil {
		return cursor, err
	}
	// Master directions are listed on one page; once a day is enough.
	today := e.Now().In(ist).Format("2006-01-02")
	if cursor != today {
		r, err := s.Get(ctx, rbiBase+"BS_ViewMasterDirections.aspx")
		if err != nil {
			return cursor, err
		}
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
		if err != nil {
			return cursor, err
		}
		md := parseRBIDirections(doc, r.URL)
		if len(md) == 0 {
			return cursor, ErrDrift{"no master directions listed"}
		}
		items = append(items, md...)
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return today, nil
}

var rbiID = regexp.MustCompile(`(?i)[?&]id=(\d+)`)

func parseRBIFeed(b []byte) ([]Item, error) {
	f, err := gofeed.NewParser().Parse(bytes.NewReader(b))
	if err != nil {
		return nil, ErrDrift{"feed is not readable"}
	}
	var out []Item
	for _, x := range f.Items {
		m := rbiID.FindStringSubmatch(x.Link)
		if m == nil {
			continue
		}
		it := Item{SourceID: "n" + m[1], Kind: "notification", Law: rbiLaw(x.Title), Authority: "RBI", Title: model.Clean(x.Title),
			PageURL: rbiBase + "NotificationUser.aspx?Id=" + m[1] + "&Mode=0"}
		if x.PublishedParsed != nil {
			it.IssuedOn = x.PublishedParsed.In(ist).Format("2006-01-02")
		}
		if d := rbiDate(x.Description); d != "" {
			it.IssuedOn = d
		}
		out = append(out, it)
	}
	if len(out) == 0 {
		return nil, ErrDrift{"no items in the feed"}
	}
	return out, nil
}

var rbiRight = regexp.MustCompile(`(?is)align="?right"?[^>]*>\s*([A-Z][a-z]+ \d{1,2}, \d{4})`)

func rbiDate(h string) string {
	if m := rbiRight.FindStringSubmatch(h); m != nil {
		return model.ParseDate(m[1])
	}
	return ""
}

func rbiLaw(title string) string {
	l := strings.ToLower(title)
	for _, w := range []string{"foreign exchange", "fema", "overseas", "external commercial", "a.p. (dir", "export of goods", "foreign investment", "liberalised remittance", "money changing", "nri", "authorised person"} {
		if strings.Contains(l, w) {
			return "fema"
		}
	}
	return "banking"
}

func parseRBIDirections(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	have := map[string]bool{}
	dept, date := "", ""
	doc.Find("table.tablebg tr").Each(func(_ int, tr *goquery.Selection) {
		if h := tr.Find("td.tableheader"); h.Length() > 0 {
			t := model.Clean(h.Text())
			if d := model.ParseDate(t); d != "" {
				date = d
			} else if t != "" {
				dept, date = t, ""
			}
			return
		}
		a := tr.Find(`a[href*="ViewMasDirections.aspx"]`).First()
		m := rbiID.FindStringSubmatch(a.AttrOr("href", ""))
		if m == nil || have[m[1]] {
			return
		}
		have[m[1]] = true
		t := model.Clean(a.Text())
		out = append(out, Item{SourceID: "md" + m[1], Kind: "master-direction", Law: rbiLaw(t), Authority: "RBI", Department: dept,
			Title: t, IssuedOn: date, PageURL: rbiBase + "BS_ViewMasDirections.aspx?id=" + m[1]})
	})
	return out
}

func (rbi) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	r, err := e.Client.Session().Get(ctx, it.PageURL)
	if err != nil {
		return nil, err
	}
	m, err := Sniff(r.Body, "text/html", it.PageURL)
	if err != nil {
		return nil, err
	}
	body, num := rbiBody(r.Body)
	if body == nil {
		return nil, ErrDrift{"no notification text on the page"}
	}
	return &Raw{Files: []RawFile{{Body: body, URL: it.PageURL, Mime: m}},
		Patch: func(x *Item) {
			if num != "" && x.Number == "" {
				x.Number = num
			}
			if x.IssuedOn == "" {
				x.IssuedOn = rbiDate(string(body))
			}
		}}, nil
}

var rbiNumber = regexp.MustCompile(`RBI/[A-Z0-9/]*\d{4}-\d{2,4}/\d+`)

// rbiBody keeps the notification and drops the site's menus, which change on
// every visit and would otherwise make each fetch look like a new version.
func rbiBody(b []byte) ([]byte, string) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(b))
	if err != nil {
		return nil, ""
	}
	sel := doc.Find("table.tablebg tr.tablecontent2 td").First()
	if sel.Length() == 0 {
		sel = doc.Find("#doublescroll, #example-min").First()
	}
	if sel.Length() == 0 || len(model.Clean(sel.Text())) < 200 {
		return nil, ""
	}
	h, err := sel.Html()
	if err != nil {
		return nil, ""
	}
	title := model.Clean(doc.Find("table.tablebg td.tableheader b").First().Text())
	out := "<!doctype html>\n<html><head><meta charset=\"utf-8\"><title>" + htmlEscape(title) + "</title></head><body>\n" + h + "\n</body></html>\n"
	return []byte(out), rbiNumber.FindString(model.Clean(sel.Text()))
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}
