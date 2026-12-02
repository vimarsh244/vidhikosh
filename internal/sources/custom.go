package sources

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mmcdole/gofeed"

	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/secret"
)

// Custom is a source made in admin without code: a feed, or a simple listing
// page described by CSS selectors.
type Custom struct {
	Key, Name string
	Type      string // feed | listing
	Config    map[string]string
	Every     time.Duration
	Delay     time.Duration
}

// CustomFields are the settings of a listing source.
var CustomFields = []struct{ Key, Label, Help string }{
	{"url", "Address", "The feed, or the page that lists documents."},
	{"row", "Row selector", "One row per document, for example table tbody tr."},
	{"title", "Title selector", "Inside the row. Empty uses the link text."},
	{"date", "Date selector", "Inside the row."},
	{"link", "Link selector", "Inside the row. Empty uses the first link."},
	{"number", "Number selector", "Optional."},
	{"kind", "Document type", "For example notification or circular."},
	{"law", "Subject", "For example gst. Empty guesses from the text."},
	{"authority", "Authority", "Who issues these."},
	{"file", "File link selector", "Optional. If the link opens a page, where the file is on that page."},
}

// Info implements Source.
func (c Custom) Info() Info {
	return Info{Key: c.Key, Name: c.Name, Home: c.Config["url"], Covers: c.Config["covers"], Schedule: c.Every, Delay: c.Delay, Priority: 3, Check: c.Config["url"]}
}

func (c Custom) check() (*url.URL, error) {
	u, err := url.Parse(c.Config["url"])
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("the address must start with https://")
	}
	return u, nil
}

// Discover implements Source.
func (c Custom) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	items, err := c.List(ctx, e)
	if err != nil {
		return cursor, err
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

// List reads the page once; admin uses it for the live preview.
func (c Custom) List(ctx context.Context, e *Env) ([]Item, error) {
	u, err := c.check()
	if err != nil {
		return nil, err
	}
	s := e.Client.Session()
	s.Limit = 16 << 20
	r, err := s.Get(ctx, u.String())
	if err != nil {
		return nil, err
	}
	var items []Item
	if c.Type == "feed" {
		items, err = c.feed(r.Body)
	} else {
		items, err = c.listing(r.Body, r.URL)
	}
	if err == nil && len(items) == 0 {
		err = ErrDrift{"nothing matched"}
	}
	return items, err
}

func (c Custom) base(it Item) Item {
	it.Kind, it.Law, it.Authority = c.Config["kind"], c.Config["law"], c.Config["authority"]
	if it.Kind == "" {
		it.Kind = "other"
	}
	return it
}

func (c Custom) feed(b []byte) ([]Item, error) {
	f, err := gofeed.NewParser().Parse(bytes.NewReader(b))
	if err != nil {
		return nil, ErrDrift{"not a feed"}
	}
	var out []Item
	for _, x := range f.Items {
		it := c.base(Item{Title: model.Clean(x.Title), PageURL: x.Link, SourceID: secret.Hash(x.Link + x.GUID)[:24]})
		if x.PublishedParsed != nil {
			it.IssuedOn = x.PublishedParsed.In(ist).Format("2006-01-02")
		}
		l := x.Link
		for _, en := range x.Enclosures {
			if strings.Contains(en.Type, "pdf") {
				l = en.URL
			}
		}
		if l == "" || it.Title == "" {
			continue
		}
		it.Files = []FileRef{{URL: l}}
		out = append(out, it)
	}
	return out, nil
}

func (c Custom) listing(b []byte, base *url.URL) (out []Item, err error) {
	defer func() {
		if r := recover(); r != nil { // goquery panics on a bad selector
			err = fmt.Errorf("a selector is not valid: %v", r)
		}
	}()
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	row := c.Config["row"]
	if row == "" {
		return nil, errors.New("a row selector is needed")
	}
	doc.Find(row).Each(func(_ int, tr *goquery.Selection) {
		get := func(k string) string {
			if s := c.Config[k]; s != "" {
				return model.Clean(tr.Find(s).First().Text())
			}
			return ""
		}
		ls := c.Config["link"]
		if ls == "" {
			ls = "a[href]"
		}
		a := tr.Find(ls).First()
		href := Abs(base, a.AttrOr("href", ""))
		title := get("title")
		if title == "" {
			title = model.Clean(a.Text())
		}
		if href == "" || title == "" {
			return
		}
		out = append(out, c.base(Item{SourceID: secret.Hash(href)[:24], Title: title, Number: get("number"), IssuedOn: model.ParseDate(get("date")),
			PageURL: href, Files: []FileRef{{URL: href}}}))
	})
	return out, nil
}

// Fetch implements Source.
func (c Custom) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	s := e.Client.Session()
	fs, err := Download(ctx, s, it.Files)
	if err != nil {
		return nil, err
	}
	if sel := c.Config["file"]; sel != "" && len(fs) == 1 && fs[0].Mime == "text/html" {
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(fs[0].Body))
		if err != nil {
			return nil, err
		}
		if h := Abs(mustURL(fs[0].URL), doc.Find(sel).First().AttrOr("href", "")); h != "" {
			if fs, err = Download(ctx, s, []FileRef{{URL: h}}); err != nil {
				return nil, err
			}
		}
	}
	return &Raw{Files: fs}, nil
}
