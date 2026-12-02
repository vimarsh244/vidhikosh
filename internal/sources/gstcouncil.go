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

// gstCouncil reads Council meetings and the two advance ruling tables.
type gstCouncil struct{}

func init() { register(gstCouncil{}) }

const gstcBase = "https://gstcouncil.gov.in"

func (gstCouncil) Info() Info {
	return Info{Key: "gst-council", Name: "GST Council", Home: gstcBase + "/",
		Covers:   "Council agendas and minutes, and advance rulings (AAR and AAAR) with the orders.",
		Missing:  "Rulings the states have not yet sent to the Council.",
		Schedule: 12 * time.Hour, Delay: 3 * time.Second, Laws: []string{"gst"}, Priority: 5,
		Check: gstcBase + "/authority-for-advance-ruling", CheckWant: "Name of the Applicant"}
}

func (g gstCouncil) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	// The newer page has the latest ten; the older has the rest.
	seen := map[string]bool{}
	for _, p := range []string{"/gst-council-meeting", "/gst-council-meetings"} {
		doc, base, err := page(ctx, e, gstcBase+p)
		if err != nil {
			return cursor, err
		}
		meet := parseCouncil(doc, base)
		if len(meet) == 0 {
			return cursor, ErrDrift{"no Council meetings on " + p}
		}
		for _, it := range meet {
			if seen[it.SourceID] {
				continue
			}
			seen[it.SourceID] = true
			if err := emit(it); err != nil {
				return cursor, err
			}
		}
	}
	for _, t := range []string{"aar", "aaar"} {
		for p := range 2 {
			if _, err := g.rulings(ctx, e, t, p, emit); err != nil {
				return cursor, err
			}
		}
	}
	return cursor, nil
}

func (gstCouncil) rulings(ctx context.Context, e *Env, kind string, p int, emit Emit) (int, error) {
	u := gstcBase + "/authority-for-advance-ruling"
	if kind == "aaar" {
		u = gstcBase + "/appellate-orders"
	}
	if p > 0 {
		u += "?page=" + strconv.Itoa(p)
	}
	doc, base, err := page(ctx, e, u)
	if err != nil {
		return 0, err
	}
	items := parseRulings(doc, base, kind)
	if len(items) == 0 && p == 0 {
		return 0, ErrDrift{"no rulings on " + u}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

// Backfill reads five pages of rulings per call: first AAR, then AAAR.
func (g gstCouncil) Backfill(ctx context.Context, e *Env, from, _, cursor string, emit Emit) (string, bool, error) {
	kind, ps, ok := strings.Cut(cursor, "/")
	p, _ := strconv.Atoi(ps)
	if !ok {
		kind, p = "aar", 0
	}
	for range 5 {
		n, err := g.rulings(ctx, e, kind, p, emit)
		if err != nil {
			return fmt.Sprintf("%s/%d", kind, p), false, err
		}
		p++
		if n == 0 || p > 1000 {
			if kind == "aaar" {
				return "aaar/0", true, nil
			}
			kind, p = "aaar", 0
		}
	}
	return fmt.Sprintf("%s/%d", kind, p), false, nil
}

// page fetches and parses one HTML page.
func page(ctx context.Context, e *Env, u string) (*goquery.Document, *url.URL, error) {
	r, err := e.Client.Session().Get(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
	return doc, r.URL, err
}

func parseCouncil(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	doc.Find("tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		name := model.Clean(td.Eq(0).Text())
		date := model.ParseDate(model.Clean(td.Eq(1).Text()))
		if !strings.Contains(strings.ToLower(name), "meeting") || date == "" {
			return
		}
		at := map[string]int{}
		tr.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			u := Abs(base, a.AttrOr("href", ""))
			if !strings.Contains(strings.ToLower(u), ".pdf") {
				return
			}
			what := "Agenda"
			if strings.Contains(strings.ToLower(a.Closest("td").AttrOr("class", "")+u), "minutes") {
				what = "Minutes"
			}
			// An agenda may come in volumes.
			if i, ok := at[what]; ok {
				out[i].Files = append(out[i].Files, FileRef{u, fmt.Sprintf("Volume %d", len(out[i].Files)+1)})
				return
			}
			at[what] = len(out)
			out = append(out, Item{SourceID: model.Slug(name, 60) + "/" + strings.ToLower(what), Kind: "minutes", Law: "gst", Authority: "GST Council", Title: what + " of the " + name, IssuedOn: date,
				PageURL: gstcBase + "/gst-council-meeting", Files: []FileRef{{u, ""}}, Meta: map[string]string{"meeting": name, "venue": model.Clean(td.Eq(2).Text())}})
		})
	})
	return out
}

var reDated = regexp.MustCompile(`(?i)[,\s/]*\b(?:dated?|dt)\b[\s.:\-]*`)
var reDateTail = regexp.MustCompile(`(\d{1,2}\s*[./-]\s*\d{1,2}\s*[./-]\s*\d{4})`)

func parseRulings(doc *goquery.Document, base *url.URL, kind string) []Item {
	var out []Item
	doc.Find("table").Each(func(_ int, tb *goquery.Selection) {
		col := map[string]int{}
		tb.Find("th").Each(func(i int, th *goquery.Selection) {
			t := strings.ToLower(strings.ReplaceAll(model.Clean(th.Text()), "­", ""))
			switch {
			case strings.Contains(t, "name of"):
				col["name"] = i
			case strings.Contains(t, "state"):
				col["state"] = i
			case strings.Contains(t, "brief"):
				col["brief"] = i
			case strings.HasPrefix(t, "order no") || strings.HasPrefix(t, "appeal order"):
				col["order"] = i
			case strings.Contains(t, "ar order no"):
				col["against"] = i
			case strings.Contains(t, "category"):
				col["category"] = i
			}
		})
		if len(col) < 4 {
			return
		}
		tb.Find("tr").Each(func(_ int, tr *goquery.Selection) {
			td := tr.Find("td")
			cell := func(k string) string {
				i, ok := col[k]
				if !ok {
					return ""
				}
				return strings.ReplaceAll(model.Clean(td.Eq(i).Text()), "­", "")
			}
			name, order := cell("name"), cell("order")
			var files []FileRef
			tr.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
				if u := Abs(base, a.AttrOr("href", "")); strings.Contains(strings.ToLower(u), ".pdf") {
					files = append(files, FileRef{u, ""})
				}
			})
			if name == "" || order == "" {
				return
			}
			date := ""
			if m := reDateTail.FindStringSubmatch(order); m != nil {
				date = model.ParseDate(strings.ReplaceAll(m[1], " ", ""))
			}
			number := model.Clean(order)
			if i := reDated.FindStringIndex(number); i != nil {
				number = strings.Trim(number[:i[0]], " ,/-")
			}
			// A ruling listed without its order still exists; a person can ask for it.
			id := kind + "/" + model.Slug(number+" "+name, 100)
			if len(files) > 0 {
				id = kind + "/" + strings.TrimPrefix(files[0].URL, gstcBase)
			}
			it := Item{SourceID: id, Human: len(files) == 0, Kind: "advance-ruling", Law: "gst", Title: "In re " + name, Number: number, IssuedOn: date, Summary: model.Trunc(cell("brief"), 900),
				PageURL: gstcBase + "/authority-for-advance-ruling", Files: files, Meta: map[string]string{"state": cell("state")},
				Judgment: &Judgment{Court: kind, Bench: cell("state"), CaseNumber: number, Petitioner: name}}
			it.Authority = "Authority for Advance Ruling, " + cell("state")
			if kind == "aaar" {
				it.Authority, it.PageURL = "Appellate Authority for Advance Ruling, "+cell("state"), gstcBase+"/appellate-orders"
				it.Meta["against"] = cell("against")
			}
			if c := cell("category"); c != "" {
				it.Meta["category"] = c
			}
			out = append(out, it)
		})
	})
	return out
}

func (gstCouncil) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}
