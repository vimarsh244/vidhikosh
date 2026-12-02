package sources

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// sebi reads the newest page of each legal listing. The site's own paging
// request is refused to scripts, so older items come by upload.
type sebi struct{}

func init() { register(sebi{}) }

func (sebi) Info() Info {
	return Info{Key: "sebi", Name: "SEBI", Home: "https://www.sebi.gov.in/",
		Covers:   "Circulars, master circulars, regulations, rules, general orders and guidelines, from the newest 25 of each.",
		Missing:  "Anything older than the newest 25 in each list; enforcement orders.",
		Schedule: 4 * time.Hour, Delay: 2 * time.Second, Laws: []string{"securities"}, Priority: 6,
		Check: sebiList(7), CheckWant: "/legal/circulars/"}
}

func sebiList(ssid int) string {
	return fmt.Sprintf("https://www.sebi.gov.in/sebiweb/home/HomeAction.do?doListing=yes&sid=1&ssid=%d&smid=0", ssid)
}

var sebiLists = []struct {
	ssid int
	kind string
}{{7, "circular"}, {6, "master-circular"}, {3, "regulation"}, {2, "rules"}, {4, "order"}, {5, "guidance"}}

func (sebi) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	for _, l := range sebiLists {
		r, err := s.Get(ctx, sebiList(l.ssid))
		if err != nil {
			return cursor, err
		}
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
		if err != nil {
			return cursor, err
		}
		items := parseSEBI(doc, r.URL, l.kind)
		if len(items) == 0 && l.kind == "circular" {
			return cursor, ErrDrift{"no circulars listed"}
		}
		for _, it := range items {
			if err := emit(it); err != nil {
				return cursor, err
			}
		}
	}
	return cursor, nil
}

var sebiID = regexp.MustCompile(`_(\d+)\.html$`)

func parseSEBI(doc *goquery.Document, base *url.URL, kind string) []Item {
	var out []Item
	doc.Find("#sample_1 tr").Each(func(_ int, tr *goquery.Selection) {
		a := tr.Find("a[href]").First()
		href := Abs(base, a.AttrOr("href", ""))
		m := sebiID.FindStringSubmatch(href)
		if m == nil {
			return
		}
		date := ""
		tr.Find("td").EachWithBreak(func(_ int, td *goquery.Selection) bool {
			date = model.ParseDate(model.Clean(td.Text()))
			return date == ""
		})
		out = append(out, Item{SourceID: m[1], Kind: kind, Law: "securities", Authority: "SEBI",
			Title: model.Clean(a.Text()), IssuedOn: date, PageURL: href})
	})
	return out
}

func (sebi) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	s := e.Client.Session()
	r, err := s.Get(ctx, it.PageURL)
	if err != nil {
		return nil, err
	}
	f, ok := sebiFile(r.Body)
	if !ok {
		// A few items are the page itself.
		return &Raw{Files: []RawFile{{Body: r.Body, URL: it.PageURL, Mime: "text/html"}}}, nil
	}
	return PDFOnly(Download(ctx, s, []FileRef{{URL: f}}))
}

var sebiAttach = regexp.MustCompile(`https?://(?:www\.)?sebi\.gov\.in/sebi_data/(?:attachdocs|commondocs)/[^"'<>\s]+?\.pdf`)

func sebiFile(b []byte) (string, bool) {
	m := sebiAttach.FindString(string(b))
	return strings.Replace(m, "http://", "https://", 1), m != ""
}
