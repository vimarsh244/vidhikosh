package sources

import (
	"bytes"
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// budget reads the Union Budget site.
type budget struct{}

func init() { register(budget{}) }

const budgetHome = "https://www.indiabudget.gov.in/"

func (budget) Info() Info {
	return Info{Key: "budget", Name: "Union Budget", Home: budgetHome,
		Covers:   "The current Budget: speech, Finance Bill, memorandum and the notifications issued with it.",
		Missing:  "Earlier Budgets.",
		Schedule: 12 * time.Hour, Delay: 2 * time.Second, Laws: []string{"general"}, Priority: 4,
		Check: budgetHome, CheckWant: "Budget"}
}

func (budget) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	r, err := s.Get(ctx, budgetHome)
	if err != nil {
		return cursor, err
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
	if err != nil {
		return cursor, err
	}
	items := parseBudget(doc, r.URL)
	if len(items) < 5 {
		return cursor, ErrDrift{"few Budget documents"}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var (
	reBudYear = regexp.MustCompile(`(?i)(?:Key_to_Budget_Document_|Budget[^0-9]{0,20})(20\d\d)`)
	reBudNot  = regexp.MustCompile(`(?i)notification\s+no\.?\s*(\d+\s*/\s*20\d\d)\s*[-–]?\s*(customs(?:\s*\(n\.?t\.?\))?|central excise(?:\s*\(n\.?t\.?\))?)`)
	// The spending side of the Budget is not tax law.
	reBudSkip = regexp.MustCompile(`(?i)doc/(eb/|afs/|rec/|sbe|dg|stat|vol1)`)
)

func parseBudget(doc *goquery.Document, base *url.URL) []Item {
	year := ""
	doc.Find("a[href]").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		if m := reBudYear.FindStringSubmatch(a.AttrOr("href", "")); m != nil {
			year = m[1]
		}
		return year == ""
	})
	var out []Item
	seen := map[string]bool{}
	doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		h := a.AttrOr("href", "")
		u := Abs(base, h)
		title := model.Clean(a.Text())
		if !strings.HasSuffix(strings.ToLower(u), ".pdf") || !strings.Contains(u, "/doc/") || len(title) < 5 || seen[u] || reBudSkip.MatchString(u) {
			return
		}
		seen[u] = true
		it := Item{SourceID: year + "/" + strings.TrimPrefix(u, budgetHome), Kind: "budget", Title: title, Authority: "Ministry of Finance", Law: "general", PageURL: budgetHome, Files: []FileRef{{u, ""}}, Meta: map[string]string{"budget_year": year}}
		if year != "" && !strings.Contains(title, year) {
			it.Title = title + " (Budget " + year + ")"
		}
		if m := reBudNot.FindStringSubmatch(title); m != nil {
			it.Kind, it.Title, it.Authority = "notification", title, "CBIC"
			it.Number = strings.ReplaceAll(m[1], " ", "") + "-" + model.Clean(m[2])
			it.Law = "customs"
			if strings.Contains(strings.ToLower(m[2]), "excise") {
				it.Law = "excise"
			}
		}
		out = append(out, it)
	})
	return out
}

func (budget) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
