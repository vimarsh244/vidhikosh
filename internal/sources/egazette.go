package sources

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/model"
)

// egazette reads the Gazette of India through its public search by publish
// date, which needs no CAPTCHA and states how many gazettes a day has, so a
// short read is noticed. The "latest" lists are a fallback.
type egazette struct{}

func init() { register(egazette{}) }

const egHome = "https://egazette.gov.in/"

func (egazette) Info() Info {
	return Info{
		Key: "egazette", Name: "Gazette of India", Home: egHome,
		Covers:   "Every gazette's details; full PDFs for the ministries chosen in admin.",
		Missing:  "State gazettes.",
		Schedule: 2 * time.Hour, Delay: 2 * time.Second, Priority: 5,
		Check: egHome, CheckWant: "lnk_Extra_All",
	}
}

func (g egazette) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	// The cursor is the last day read. Two days before it are read again,
	// because gazettes are published late with an earlier date.
	today := e.Now().In(ist)
	start := today.AddDate(0, 0, -3)
	if t, err := time.ParseInLocation("2006-01-02", cursor, ist); err == nil {
		start = t.AddDate(0, 0, -2)
		if today.Sub(start) > 60*24*time.Hour {
			start = today.AddDate(0, 0, -60)
		}
	}
	s, err := g.open(ctx, e)
	if err != nil {
		return cursor, err
	}
	for d := start; !d.After(today); d = d.AddDate(0, 0, 1) {
		if err := g.day(ctx, e, s, d, emit); err != nil {
			return cursor, fmt.Errorf("%s: %w", d.Format("2 Jan 2006"), err)
		}
		cursor = d.Format("2006-01-02")
	}
	return cursor, nil
}

// Backfill reads one day per call, newest first.
func (g egazette) Backfill(ctx context.Context, e *Env, from, to, cursor string, emit Emit) (string, bool, error) {
	if cursor == "" {
		cursor = to
	}
	d, err := time.ParseInLocation("2006-01-02", cursor, ist)
	if err != nil {
		return cursor, true, err
	}
	if cursor < from {
		return cursor, true, nil
	}
	s, err := g.open(ctx, e)
	if err != nil {
		return cursor, false, err
	}
	if err := g.day(ctx, e, s, d, emit); err != nil {
		return cursor, false, err
	}
	next := d.AddDate(0, 0, -1).Format("2006-01-02")
	return next, next < from, nil
}

func (egazette) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}

type egSearch struct {
	s   *httpx.Session
	url string
	doc *goquery.Document
}

// open walks from the home page to the search form, as a visitor would.
func (egazette) open(ctx context.Context, e *Env) (*egSearch, error) {
	s := e.Client.Session()
	s.Limit = 8 << 20
	r, err := s.Get(ctx, egHome)
	if err != nil {
		return nil, err
	}
	for _, step := range []map[string]string{{"__EVENTTARGET": "sgzt"}, {"btnPublish": "x"}} {
		doc, err := egPage(r)
		if err != nil {
			return nil, err
		}
		f := hiddenFields(doc)
		for k, v := range step {
			f.Set(k, v)
		}
		if r, err = s.PostForm(ctx, formAction(r.URL, doc), f); err != nil {
			return nil, err
		}
	}
	doc, err := egPage(r)
	if err != nil {
		return nil, err
	}
	if doc.Find("#txtDateFrom, [name=txtDateFrom]").Length() == 0 {
		return nil, ErrDrift{"no date search form"}
	}
	return &egSearch{s: s, url: formAction(r.URL, doc), doc: doc}, nil
}

func (g egazette) day(ctx context.Context, e *Env, x *egSearch, d time.Time, emit Emit) error {
	f := hiddenFields(x.doc)
	ds := d.Format("02-Jan-2006")
	f.Set("txtDateFrom", ds)
	f.Set("txtDateTo", ds)
	f.Set("ImgSubmit.x", "5")
	f.Set("ImgSubmit.y", "5")
	r, err := x.s.PostForm(ctx, x.url, f)
	if err != nil {
		return err
	}
	got, total := 0, -1
	for page := 1; ; page++ {
		doc, err := egPage(r)
		if err != nil {
			return err
		}
		items, n, err := parseEgazette(doc)
		if err != nil {
			return err
		}
		if page == 1 {
			total = n
			// Later days can reuse this page's form.
			x.doc, x.url = doc, formAction(r.URL, doc)
		}
		for _, it := range items {
			it.ListOnly = !egWanted(e.Get("fetch.ministries"), it)
			if err := emit(it); err != nil {
				return err
			}
		}
		got += len(items)
		if got >= total || len(items) == 0 || page >= 60 {
			break
		}
		f := hiddenFields(doc)
		f.Set("__EVENTTARGET", "gvGazetteList")
		f.Set("__EVENTARGUMENT", "Page$"+strconv.Itoa(page+1))
		if r, err = x.s.PostForm(ctx, formAction(r.URL, doc), f); err != nil {
			return err
		}
	}
	if got < total {
		return ErrDrift{fmt.Sprintf("the site says %d gazettes but only %d were listed", total, got)}
	}
	return nil
}

func egPage(r *httpx.Response) (*goquery.Document, error) {
	if strings.Contains(strings.ToLower(r.URL.Path), "error.aspx") {
		return nil, fmt.Errorf("the gazette site returned its error page")
	}
	return goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
}

var (
	egTotal = regexp.MustCompile(`Total No\. of Gazettes\s*:?\s*(\d+)`)
	egID    = regexp.MustCompile(`^([CS]G)-([A-Z]{2})-([EW])-(\d{2})(\d{2})(\d{4})-(\d+)$`)
	egNone  = regexp.MustCompile(`(?i)no (records?|gazettes?|data)\b|not found`)
)

func parseEgazette(doc *goquery.Document) ([]Item, int, error) {
	text := model.Clean(doc.Text())
	total := -1
	if m := egTotal.FindStringSubmatch(text); m != nil {
		total, _ = strconv.Atoi(m[1])
	}
	var out []Item
	var bad int
	doc.Find("#gvGazetteList tr").Each(func(_ int, tr *goquery.Selection) {
		get := func(n string) string {
			return model.Clean(tr.Find(`[id^="gvGazetteList_lbl_` + n + `_"]`).First().Text())
		}
		id := get("UGID")
		if id == "" {
			return
		}
		m := egID.FindStringSubmatch(id)
		if m == nil {
			bad++
			return
		}
		clean := func(s string) string {
			if strings.HasPrefix(s, "This Gazette may contain") {
				return ""
			}
			return s
		}
		min, dep, off, sub := clean(get("Ministry")), clean(get("Department")), clean(get("Office")), clean(get("Subject"))
		typ := "Extraordinary"
		if m[3] == "W" {
			typ = "Weekly"
		}
		pub := model.ParseDate(get("PublishDate"))
		title := sub
		if title == "" {
			title = fmt.Sprintf("%s gazette, %s", typ, get("PartSection"))
		}
		out = append(out, Item{
			SourceID: id, Kind: "gazette", Title: title, Authority: min, Department: dep,
			IssuedOn: model.ParseDate(get("IssueDate")), PublishedOn: pub,
			PageURL: egHome,
			Files:   []FileRef{{URL: fmt.Sprintf("%sWriteReadData/%s/%s.pdf", egHome, m[6], m[7])}},
			Meta: map[string]string{"gazette_id": id, "gazette_type": typ, "part_section": get("PartSection"),
				"office": off, "size": get("FileSize")},
		})
	})
	if bad > 0 {
		return nil, 0, ErrDrift{fmt.Sprintf("%d unreadable gazette IDs", bad)}
	}
	if total < 0 {
		if len(out) == 0 && !egNone.MatchString(text) {
			return nil, 0, ErrDrift{"neither a gazette list nor a no-records message"}
		}
		total = len(out)
	}
	return out, total, nil
}

// egWanted matches the admin's ministry list. Weekly gazettes carry many
// ministries under one number, so they match only when asked for by name.
func egWanted(list string, it Item) bool {
	hay := strings.ToLower(it.Authority + " | " + it.Department + " | " + it.Meta["office"] + " | " + it.Meta["gazette_type"])
	for _, l := range strings.Split(list, "\n") {
		if l = strings.ToLower(strings.TrimSpace(l)); l != "" && strings.Contains(hay, l) {
			return true
		}
	}
	return false
}

var ist = time.FixedZone("IST", 5*3600+1800)

// hiddenFields collects what a browser would send back with an ASP.NET form:
// its hidden state and the text boxes as filled in.
func hiddenFields(doc *goquery.Document) url.Values {
	f := url.Values{}
	doc.Find("form input[type=hidden], form input[type=text]").Each(func(_ int, i *goquery.Selection) {
		if n, ok := i.Attr("name"); ok {
			f.Set(n, i.AttrOr("value", ""))
		}
	})
	return f
}

func formAction(base *url.URL, doc *goquery.Document) string {
	if a := Abs(base, doc.Find("form").First().AttrOr("action", "")); a != "" {
		return a
	}
	return base.String()
}
