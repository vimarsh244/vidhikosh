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

	"github.com/vimarsh244/vidhikosh/internal/model"
)

type ibbi struct{}

func init() { register(ibbi{}) }

const ibbiHome = "https://ibbi.gov.in"

var ibbiLists = []struct{ path, kind, court string }{
	{"/legal-framework/circulars", "circular", ""},
	{"/legal-framework/notifications", "notification", ""},
	{"/legal-framework/updated", "regulation", ""},
	{"/orders/supreme-court", "judgment", "sc"},
	{"/orders/high-courts", "judgment", "hc"},
	{"/orders/nclat", "judgment", "nclat"},
}

func (ibbi) Info() Info {
	return Info{Key: "ibbi", Name: "IBBI", Home: ibbiHome,
		Covers:   "Circulars, notifications, updated regulations, and insolvency orders of the Supreme Court, High Courts and NCLAT.",
		Missing:  "NCLT orders.",
		Schedule: 6 * time.Hour, Delay: 2 * time.Second, Laws: []string{"insolvency"}, Priority: 5,
		Check: ibbiHome + "/legal-framework/circulars", CheckWant: "/uploads/legalframwork/"}
}

func (ibbi) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	for _, l := range ibbiLists {
		items, err := ibbiPage(ctx, e, s.Get, l.path, 1, l.kind, l.court)
		if err != nil {
			if strings.Contains(l.path, "updated") {
				e.Log.Warn("ibbi list", "path", l.path, "err", err)
				continue
			}
			return cursor, err
		}
		for _, it := range items {
			if err := emit(it); err != nil {
				return cursor, err
			}
		}
	}
	return cursor, nil
}

// Backfill reads one listing page per call: "list index/page".
func (ibbi) Backfill(ctx context.Context, e *Env, from, _, cursor string, emit Emit) (string, bool, error) {
	li, page := 0, 1
	fmt.Sscanf(cursor, "%d/%d", &li, &page)
	if li >= len(ibbiLists) {
		return cursor, true, nil
	}
	l := ibbiLists[li]
	items, err := ibbiPage(ctx, e, e.Client.Session().Get, l.path, page, l.kind, l.court)
	if err != nil {
		if _, drift := err.(ErrDrift); !drift || page == 1 {
			return cursor, false, err
		}
		items = nil
	}
	old := len(items) > 0
	for _, it := range items {
		if it.IssuedOn >= from {
			old = false
		}
		if err := emit(it); err != nil {
			return cursor, false, err
		}
	}
	if len(items) == 0 || old || page > 400 {
		li, page = li+1, 0
	}
	return fmt.Sprintf("%d/%d", li, page+1), li >= len(ibbiLists), nil
}

func ibbiPage(ctx context.Context, _ *Env, get func(context.Context, string) (*respT, error), path string, page int, kind, court string) ([]Item, error) {
	u := ibbiHome + path
	if page > 1 {
		u += "?page=" + strconv.Itoa(page)
	}
	r, err := get(ctx, u)
	if err != nil {
		return nil, err
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	items := parseIBBI(doc, r.URL, kind, court)
	if len(items) == 0 {
		return nil, ErrDrift{"no rows on " + path}
	}
	return items, nil
}

var ibbiCase = regexp.MustCompile(`\[([^\]]{6,})\]`)
var ibbiSize = regexp.MustCompile(`\s*\(?[\d.,]+ ?[KM]B\)?\s*$`)
var ibbiVs = regexp.MustCompile(`(?i)^(?:in the matter of\s+)?(.+?)\s+(?:vs?\.?|versus)\s+(.+?)[,.]?\s*(?:\[|$)`)

func parseIBBI(doc *goquery.Document, base *url.URL, kind, court string) []Item {
	var out []Item
	doc.Find("table.reporttable tbody tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		if td.Length() < 3 {
			return
		}
		date := model.ParseDate(model.Clean(td.Eq(1).Text()))
		var files []FileRef
		tr.Find("a[href]").Each(func(i int, a *goquery.Selection) {
			h := Abs(base, a.AttrOr("href", ""))
			if !strings.Contains(strings.ToLower(h), ".pdf") {
				return
			}
			h = strings.Replace(h, ".in//", ".in/", 1)
			label := ""
			if i > 0 {
				label = "Hindi"
			}
			files = append(files, FileRef{h, label})
		})
		title := model.Clean(ibbiSize.ReplaceAllString(model.Clean(td.Eq(2).Text()), ""))
		if len(files) == 0 || title == "" {
			return
		}
		id := files[0].URL[strings.LastIndex(files[0].URL, "/")+1:]
		it := Item{SourceID: strings.TrimSuffix(id, ".pdf"), Kind: kind, Law: "insolvency", Authority: "IBBI", Title: title,
			IssuedOn: date, PageURL: base.String(), Files: files}
		if court != "" {
			j := &Judgment{Court: court}
			if m := ibbiCase.FindStringSubmatch(title); m != nil {
				j.CaseNumber = model.Clean(m[1])
			}
			if m := ibbiVs.FindStringSubmatch(title); m != nil {
				j.Petitioner, j.Respondent = model.Clean(m[1]), model.Clean(m[2])
			}
			if td.Length() > 3 {
				it.Summary = model.Clean(td.Eq(3).Text())
			}
			it.Judgment, it.Authority = j, model.CourtName(court)
		}
		out = append(out, it)
	})
	return out
}

func (ibbi) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
