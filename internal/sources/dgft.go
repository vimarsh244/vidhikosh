package sources

import (
	"bytes"
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// dgft publishes each list whole on one page. Most files are scans.
type dgft struct{}

func init() { register(dgft{}) }

var dgftLists = []struct{ opt, kind, prefix string }{
	{"notification", "notification", "Notification No. "},
	{"public-notice", "public-notice", "Public Notice No. "},
	{"circular", "circular", "Policy Circular No. "},
	{"trade-notice", "trade-notice", "Trade Notice No. "},
}

func (dgft) Info() Info {
	return Info{Key: "dgft", Name: "DGFT", Home: "https://www.dgft.gov.in/",
		Covers:   "Notifications, public notices, policy circulars and trade notices.",
		Schedule: 4 * time.Hour, Delay: 2 * time.Second, Laws: []string{"foreign-trade"}, Priority: 5,
		Check: "https://www.dgft.gov.in/CP/?opt=notification", CheckWant: "content.dgft.gov.in"}
}

func (dgft) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	for _, l := range dgftLists {
		r, err := s.Get(ctx, "https://www.dgft.gov.in/CP/?opt="+l.opt)
		if err != nil {
			return cursor, err
		}
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
		if err != nil {
			return cursor, err
		}
		items := parseDGFT(doc, r.URL, l.kind, l.prefix)
		if len(items) == 0 {
			return cursor, ErrDrift{"no rows in " + l.opt}
		}
		for _, it := range items {
			if err := emit(it); err != nil {
				return cursor, err
			}
		}
	}
	return cursor, nil
}

func parseDGFT(doc *goquery.Document, base *url.URL, kind, prefix string) []Item {
	var out []Item
	col := map[string]int{}
	doc.Find("#metaTable thead th").Each(func(i int, th *goquery.Selection) { col[strings.ToLower(model.Clean(th.Text()))] = i })
	doc.Find("#metaTable tbody tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		get := func(n string) string {
			if i, ok := col[n]; ok {
				return model.Clean(td.Eq(i).Text())
			}
			return ""
		}
		href := Abs(base, tr.Find("a.attachmentBtn[href], a[href*='content.dgft']").First().AttrOr("href", ""))
		title := get("description")
		if href == "" || title == "" {
			return
		}
		id := href
		if u, err := url.Parse(href); err == nil {
			if p := strings.Split(strings.Trim(u.Path, "/"), "/"); len(p) >= 3 {
				id = p[2]
			}
		}
		num := get("number")
		if num != "" && !strings.ContainsAny(strings.ToLower(num), "abcdefghijklmnopqrstuvwxyz") {
			num = prefix + num
		}
		out = append(out, Item{SourceID: kind + "/" + id, Kind: kind, Law: "foreign-trade", Authority: "DGFT", Title: title, Number: num,
			IssuedOn: model.ParseDate(get("date")), PageURL: base.String(), Files: []FileRef{{URL: href}}, Meta: map[string]string{"year": get("year")}})
	})
	return out
}

func (dgft) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	fs, err := Download(ctx, e.Client.Session(), it.Files)
	if err != nil {
		return nil, err
	}
	return &Raw{Files: fs}, nil
}
