package sources

import (
	"bytes"
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/model"
)

type respT = httpx.Response

// incomeTax reads the e-filing portal's news, which links notifications,
// circulars and utility releases.
type incomeTax struct{}

func init() { register(incomeTax{}) }

const itNews = "https://www.incometax.gov.in/iec/foportal/latest-news"

func (incomeTax) Info() Info {
	return Info{Key: "incometax", Name: "Income Tax portal", Home: "https://www.incometax.gov.in/",
		Covers:   "Notifications, circulars and announcements linked from the portal's latest news.",
		Missing:  "The portal is selective. The gazette has every notification; CBDT circulars are on incometaxindia.gov.in, which refuses scripts, so they come by upload.",
		Schedule: 3 * time.Hour, Delay: 2 * time.Second, Laws: []string{"income-tax"}, Priority: 8,
		Check: itNews, CheckWant: "up-date"}
}

func (incomeTax) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	return cursor, itPages(ctx, e, 0, 1, emit)
}

// Backfill reads one news page per call.
func (incomeTax) Backfill(ctx context.Context, e *Env, from, _, cursor string, emit Emit) (string, bool, error) {
	p, _ := strconv.Atoi(cursor)
	n, oldest := 0, "9999"
	err := itPages(ctx, e, p, p+1, func(it Item) error {
		n++
		if it.IssuedOn != "" && it.IssuedOn < oldest {
			oldest = it.IssuedOn
		}
		return emit(it)
	})
	if err != nil {
		if _, drift := err.(ErrDrift); drift && p > 0 {
			return cursor, true, nil
		}
		return cursor, false, err
	}
	return strconv.Itoa(p + 1), n == 0 || oldest < from || p > 300, nil
}

func itPages(ctx context.Context, e *Env, from, to int, emit Emit) error {
	s := e.Client.Session()
	for p := from; p < to; p++ {
		u := itNews
		if p > 0 {
			u += "?page=%2C" + strconv.Itoa(p) // the second pager on the page
		}
		r, err := s.Get(ctx, u)
		if err != nil {
			return err
		}
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
		if err != nil {
			return err
		}
		items := parseITNews(doc, r.URL)
		if len(items) == 0 {
			return ErrDrift{"no news rows"}
		}
		for _, it := range items {
			if err := emit(it); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	itNot  = regexp.MustCompile(`(?i)notification\s+(?:no\.?|number)\s*:?\s*(\d+\s*/\s*\d{4})`)
	itCirc = regexp.MustCompile(`(?i)circular\s+(?:no\.?|number)\s*:?\s*(\d+\s*/\s*\d{4})`)
	itOrd  = regexp.MustCompile(`(?i)order\s+(?:no\.?|number)\s*:?\s*(\d+\s*/\s*\d{4})`)
	itDate = regexp.MustCompile(`(?i)dated\s+(\d{1,2}(?:st|nd|rd|th)?[\s.-]+[A-Za-z]+[\s.,-]+\d{4}|\d{1,2}[./-]\d{1,2}[./-]\d{4})`)
)

func parseITNews(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	doc.Find(".views-row").Each(func(_ int, row *goquery.Selection) {
		date := model.ParseDate(model.Clean(row.Find(".up-date").First().Text()))
		if date == "" {
			return
		}
		body := row.Find(".gry-ft").First()
		links := body.Find("a[href]")
		var files []FileRef
		links.Each(func(_ int, a *goquery.Selection) {
			h := Abs(base, a.AttrOr("href", ""))
			if strings.Contains(strings.ToLower(h), ".pdf") {
				files = append(files, FileRef{h, ""})
			}
			a.SetText("")
		})
		title := model.Clean(body.Text())
		if title == "" {
			return
		}
		id, _ := row.Find("[id]").First().Attr("id")
		if id == "" {
			id = model.Slug(date+"-"+title, 80)
		}
		it := Item{SourceID: id, Kind: "press-release", Law: "income-tax", Authority: "CBDT", Title: title, PublishedOn: date, IssuedOn: date, PageURL: itNews, Files: files, ListOnly: len(files) == 0}
		switch {
		case itNot.MatchString(title):
			it.Kind, it.Number = "notification", "Notification No. "+strings.ReplaceAll(itNot.FindStringSubmatch(title)[1], " ", "")
		case itCirc.MatchString(title):
			it.Kind, it.Number = "circular", "Circular No. "+strings.ReplaceAll(itCirc.FindStringSubmatch(title)[1], " ", "")
		case itOrd.MatchString(title):
			it.Kind, it.Number = "order", "Order No. "+strings.ReplaceAll(itOrd.FindStringSubmatch(title)[1], " ", "")
		}
		if it.Number != "" {
			if m := itDate.FindStringSubmatch(title); m != nil {
				if d := model.ParseDate(m[1]); d != "" {
					it.IssuedOn = d
				}
			}
		}
		out = append(out, it)
	})
	return out
}

func (incomeTax) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
