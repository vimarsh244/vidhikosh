package sources

import (
	"bytes"
	"context"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

func init() { register(itat{}); register(nclat{}); register(sci{}) }

// itat reads the tribunal's notice board. Pronouncement lists say which orders
// exist; the orders themselves sit behind a CAPTCHA, so they go to a person.
type itat struct{}

const (
	itatNotices = "https://itat.gov.in/judicial/notice_board"
	// ITATOrders is where a person looks an order up.
	ITATOrders = "https://itat.gov.in/judicial/tribunalorders"
)

func (itat) Info() Info {
	return Info{Key: "itat", Name: "ITAT pronouncement lists", Home: itatNotices,
		Covers:   "Lists of orders the tribunal has pronounced. Each case goes to the inbox with a link to the official search.",
		Missing:  "The orders, because the official search has a CAPTCHA. Upload them, or paste the official link.",
		Schedule: 6 * time.Hour, Delay: 3 * time.Second, Laws: []string{"income-tax"}, Priority: 4,
		Check: itatNotices, CheckWant: "Pronouncement"}
}

func (itat) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	doc, base, err := page(ctx, e, itatNotices)
	if err != nil {
		return cursor, err
	}
	items, rows := parseITAT(doc, base)
	if rows == 0 {
		return cursor, ErrDrift{"no notices"}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var reForDate = regexp.MustCompile(`(?i)(\d{1,2})\s*(?:st|nd|rd|th)?[\s.,/-]*(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*[\s.,/-]*(20\d\d)|(\d{1,2}[./-]\d{1,2}[./-]20\d\d)`)

func parseITAT(doc *goquery.Document, base *url.URL) (out []Item, rows int) {
	doc.Find("tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		if td.Length() < 3 {
			return
		}
		title := model.Clean(td.Eq(0).Text())
		u := Abs(base, tr.Find("a[href]").First().AttrOr("href", ""))
		if u == "" || title == "" {
			return
		}
		rows++
		if !strings.Contains(strings.ToLower(title), "pronounce") {
			return
		}
		date := ""
		if m := reForDate.FindStringSubmatch(title); m != nil {
			if m[4] != "" {
				date = model.ParseDate(m[4])
			} else {
				date = model.ParseDate(m[1] + " " + m[2] + " " + m[3])
			}
		}
		bench := strings.TrimSpace(strings.SplitN(title, "-", 2)[0])
		out = append(out, Item{SourceID: path.Base(mustPath(u)), Kind: "cause-list", Law: "income-tax", Authority: "ITAT", Title: title, IssuedOn: date, PublishedOn: model.ParseDate(model.Clean(td.Eq(2).Text())), PageURL: itatNotices,
			Files: []FileRef{{u, ""}}, Meta: map[string]string{"bench": bench, "pronouncement": "itat"}})
	})
	return out, rows
}

func (itat) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}

// nclat reads the appellate tribunal's latest judgments and circulars.
type nclat struct{}

const nclatHome = "https://nclat.nic.in/"

func (nclat) Info() Info {
	return Info{Key: "nclat", Name: "NCLAT", Home: nclatHome,
		Covers:   "Judgments as they appear on the home page, and circulars and office orders.",
		Missing:  "Earlier judgments, which the official search gives only after a CAPTCHA.",
		Schedule: 3 * time.Hour, Delay: 3 * time.Second, Laws: []string{"insolvency", "company"}, Priority: 4,
		Check: nclatHome, CheckWant: "view_order_pdf"}
}

func (nclat) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	doc, base, err := page(ctx, e, nclatHome)
	if err != nil {
		return cursor, err
	}
	items := parseNCLAT(doc, base)
	if len(items) == 0 {
		return cursor, ErrDrift{"no judgments on the home page"}
	}
	doc, base, err = page(ctx, e, nclatHome+"circulars-orders")
	if err != nil {
		return cursor, err
	}
	for _, it := range append(items, parseNCLATCirculars(doc, base)...) {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var reVersus = regexp.MustCompile(`(?i)\s+(?:vs?\.?|versus)\s+`)

func parties(s string) (a, b string) {
	if p := reVersus.Split(s, 2); len(p) == 2 {
		return strings.TrimSpace(p[0]), strings.TrimSpace(p[1])
	}
	return s, ""
}

func parseNCLAT(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	doc.Find("a[href*='view_order_pdf']").Each(func(_ int, a *goquery.Selection) {
		u, err := url.Parse(Abs(base, a.AttrOr("href", "")))
		if err != nil {
			return
		}
		q := u.Query()
		fid, date, bench, typ := q.Get("fid"), q.Get("d"), q.Get("l"), q.Get("order_type")
		title := model.Clean(a.Text())
		if fid == "" || typ != "J" || title == "" {
			return
		}
		link := nclatHome + "display-board/view_order_pdf?" + url.Values{"fid": {fid}, "l": {bench}, "d": {date}, "order_type": {typ}}.Encode()
		p, r := parties(title)
		if bench != "" {
			bench = strings.ToUpper(bench[:1]) + bench[1:]
		}
		out = append(out, Item{SourceID: fid + "/" + date + "/" + typ, Kind: "judgment", Law: "insolvency", Authority: "NCLAT", Title: title, IssuedOn: model.ParseDate(date), PageURL: link, Files: []FileRef{{link, ""}},
			Judgment: &Judgment{Court: "nclat", Bench: bench, Petitioner: p, Respondent: r}})
	})
	return out
}

func parseNCLATCirculars(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	doc.Find("tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		u := Abs(base, tr.Find("a[href*='.pdf']").First().AttrOr("href", ""))
		title := model.Clean(td.Eq(1).Text())
		if u == "" || title == "" {
			return
		}
		it := Item{SourceID: strings.TrimPrefix(mustPath(u), "/"), Kind: "circular", Law: "insolvency", Authority: "NCLAT", Title: title, IssuedOn: model.ParseDate(model.Clean(td.Eq(2).Text())), PageURL: nclatHome + "circulars-orders", Files: []FileRef{{u, ""}}}
		if strings.Contains(strings.ToLower(title), "order") {
			it.Kind = "order"
		}
		if it.IssuedOn == "" {
			if m := reForDate.FindStringSubmatch(title); m != nil && m[4] != "" {
				it.IssuedOn = model.ParseDate(m[4])
			}
		}
		out = append(out, it)
	})
	return out
}

// Fetch presses the form the viewer page submits by itself.
func (nclat) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	s := e.Client.Session()
	if it.Kind != "judgment" {
		return PDFOnly(Download(ctx, s, it.Files))
	}
	r, err := s.Get(ctx, it.Files[0].URL)
	if err != nil {
		return nil, err
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	form := doc.Find("form[name='view_order']")
	if form.Length() == 0 {
		return nil, ErrDrift{"no order form"}
	}
	v := url.Values{}
	form.Find("input[name]").Each(func(_ int, i *goquery.Selection) { v.Set(i.AttrOr("name", ""), i.AttrOr("value", "")) })
	to := Abs(r.URL, form.AttrOr("action", ""))
	if r, err = s.PostForm(ctx, to, v); err != nil {
		return nil, err
	}
	m, err := Sniff(r.Body, r.Header.Get("Content-Type"), to)
	if err != nil {
		return nil, err
	}
	return PDFOnly([]RawFile{{Body: r.Body, URL: it.PageURL, Mime: m}}, nil)
}

// sci reads the Supreme Court's list of recent orders and judgments, keeping
// tax and corporate matters.
type sci struct{}

const sciList = "https://www.sci.gov.in/latest-orders/"

func (sci) Info() Info {
	return Info{Key: "sci", Name: "Supreme Court: latest", Home: sciList,
		Covers:   "Recent orders and judgments where a tax authority, SEBI, RBI or a similar body is a party.",
		Missing:  "Tax matters that cannot be told from the names of the parties. Reported judgments come from the open dataset.",
		Schedule: 3 * time.Hour, Delay: 4 * time.Second, Laws: []string{"income-tax", "gst"}, Priority: 5,
		Check: sciList, CheckWant: "view-pdf"}
}

func (sci) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	doc, _, err := page(ctx, e, sciList)
	if err != nil {
		return cursor, err
	}
	items, rows := parseSCI(doc)
	if rows == 0 {
		return cursor, ErrDrift{"no orders"}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var (
	reSCITail = regexp.MustCompile(`(?i)\s*-\s*\d{1,2}-[A-Za-z]{3}-\d{4}\s*\(Uploaded On.*$`)
	reSCICase = regexp.MustCompile(`(?i)^(.*?)\s+-\s+(.*?)\s*-?\s*Diary Number\s+(\d+\s*/\s*\d{4})`)
)

func parseSCI(doc *goquery.Document) (out []Item, rows int) {
	doc.Find("a[href*='view-pdf']").Each(func(_ int, a *goquery.Selection) {
		u, err := url.Parse(a.AttrOr("href", ""))
		if err != nil {
			return
		}
		q := u.Query()
		diary, date, typ := q.Get("diary_no"), q.Get("order_date"), q.Get("type")
		if diary == "" || date == "" {
			return
		}
		rows++
		t := strings.TrimSpace(reSCITail.ReplaceAllString(model.Clean(a.Text()), ""))
		name, num := t, ""
		if m := reSCICase.FindStringSubmatch(t); m != nil {
			name, num = strings.Trim(m[1], " -"), strings.Trim(m[2], " -")
			if num == "" {
				num = "Diary No. " + strings.ReplaceAll(m[3], " ", "")
			}
		}
		law, ok := TaxParty(name)
		if !ok {
			return
		}
		kind := "Order"
		if typ == "j" {
			kind = "Judgment"
		}
		p, r := parties(name)
		out = append(out, Item{SourceID: diary + "/" + date + "/" + typ, Kind: "judgment", Law: law, Authority: "Supreme Court of India", Title: name, Number: num, IssuedOn: model.ParseDate(date),
			PageURL: u.String(), Files: []FileRef{{"https://www.sci.gov.in/sci-get-pdf/?" + u.RawQuery, ""}}, Meta: map[string]string{"type": kind},
			Judgment: &Judgment{Court: "sc", CaseNumber: num, Petitioner: p, Respondent: r}})
	})
	return out, rows
}

func (sci) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}

// Party names that make a case ours, and the law they suggest.
var taxParties = []struct {
	law string
	re  *regexp.Regexp
}{
	{"gst", regexp.MustCompile(`(?i)\bGST\b|\bC\.?G\.?S\.?T\b|goods\s+and\s+services?\s+tax|state\s+tax\b|commercial\s+tax|sales\s+tax|\bGSTAT\b|anti[- ]profiteering`)},
	{"customs", regexp.MustCompile(`(?i)\bcustoms\b|directorate\s+of\s+revenue\s+intelligence|\bD\.?R\.?I\b|central\s+board\s+of\s+(?:excise|indirect)`)},
	{"excise", regexp.MustCompile(`(?i)central\s+excise|\bcommissioner\s+of\s+(?:c\.?\s*ex|excise)`)},
	{"service-tax", regexp.MustCompile(`(?i)service\s+tax`)},
	{"income-tax", regexp.MustCompile(`(?i)income[- ]?tax|\b(?:P?CIT|PR?\.?\s*CIT|CIT\(A\)|DCIT|ACIT|ADIT|CCIT|NFAC|ITO)\b|assessing\s+officer|central\s+board\s+of\s+direct|faceless\s+(?:assessment|appeal)|commissioner\s+of\s+I\.?\s*T\.?\b|wealth[- ]tax|gift[- ]tax`)},
	{"securities", regexp.MustCompile(`(?i)securities\s+and\s+exchange\s+board|\bSEBI\b`)},
	{"insolvency", regexp.MustCompile(`(?i)\binsolvency\b|resolution\s+professional|official\s+liquidator|committee\s+of\s+creditors|\bIBBI\b`)},
	{"fema", regexp.MustCompile(`(?i)directorate\s+of\s+enforcement|enforcement\s+directorate|foreign\s+exchange`)},
	{"company", regexp.MustCompile(`(?i)registrar\s+of\s+companies|serious\s+fraud|regional\s+director.*corporate|corporate\s+affairs`)},
	{"foreign-trade", regexp.MustCompile(`(?i)foreign\s+trade\b|\bDGFT\b`)},
	{"labour", regexp.MustCompile(`(?i)provident\s+fund|employees'?\s+state\s+insurance|\bE\.?P\.?F\.?O\b`)},
	{"professional", regexp.MustCompile(`(?i)institute\s+of\s+chartered\s+accountants|\bNFRA\b|national\s+financial\s+reporting`)},
	{"banking", regexp.MustCompile(`(?i)reserve\s+bank\s+of\s+india`)},
}

// TaxParty reports whether a case name involves an authority we follow.
func TaxParty(s string) (law string, ok bool) {
	for _, t := range taxParties {
		if t.re.MatchString(s) {
			return t.law, true
		}
	}
	return "", false
}
