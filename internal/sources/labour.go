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

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// epfo reads the provident fund organisation's circulars, all on one page.
type epfo struct{}

func init() { register(epfo{}); register(icai{}) }

const epfoURL = "https://www.epfo.gov.in/circulars/"

func (epfo) Info() Info {
	return Info{Key: "epfo", Name: "EPFO", Home: epfoURL,
		Covers:   "Circulars, complete as the site lists them.",
		Missing:  "Staff matters (HRD, examinations) are listed without being downloaded.",
		Schedule: 12 * time.Hour, Delay: 3 * time.Second, Laws: []string{"labour"}, Priority: 3,
		Check: epfoURL, CheckWant: "download-title"}
}

func (epfo) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	s := e.Client.Session()
	s.Limit = 32 << 20
	r, err := s.Get(ctx, epfoURL)
	if err != nil {
		return cursor, err
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(r.Body))
	if err != nil {
		return cursor, err
	}
	items := parseEPFO(doc, r.URL)
	if len(items) == 0 {
		return cursor, ErrDrift{"no circulars"}
	}
	for _, it := range items {
		if err := emit(it); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

var reStaff = regexp.MustCompile(`(?i)^(hrd|hrm|exam|asd|admn|administration|vigilance|natrss|pdnass|rajbhasha|hindi|physical facilit|estate|caiu|is division)`)

func parseEPFO(doc *goquery.Document, base *url.URL) []Item {
	var out []Item
	seen := map[string]bool{}
	doc.Find(".download-title").Each(func(_ int, h *goquery.Selection) {
		// The card around the title holds its details and link.
		card := h.Parent()
		for range 3 {
			if card.Find("a[href$='.pdf'],a[href*='.pdf']").Length() > 0 {
				break
			}
			card = card.Parent()
		}
		if card.Find(".download-title").Length() != 1 {
			return
		}
		u := Abs(base, card.Find("a[href*='.pdf']").First().AttrOr("href", ""))
		title := model.Clean(h.Text())
		if u == "" || title == "" || seen[u] {
			return
		}
		seen[u] = true
		it := Item{SourceID: strings.TrimPrefix(mustPath(u), "/"), Kind: "circular", Law: "labour", Authority: "EPFO", Title: title, PageURL: epfoURL, Files: []FileRef{{u, ""}}, Meta: map[string]string{}}
		card.Find(".meta-item").Each(func(_ int, m *goquery.Selection) {
			t := model.Clean(m.Text())
			if d := model.ParseDate(t); d != "" {
				it.IssuedOn = d
			} else if t != "" && it.Department == "" {
				it.Department = t
			}
		})
		it.ListOnly = reStaff.MatchString(it.Department)
		out = append(out, it)
	})
	return out
}

func (epfo) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	return PDFOnly(Download(ctx, e.Client.Session(), it.Files))
}

// icai reads the Institute's announcements.
type icai struct{}

const icaiURL = "https://www.icai.org/category/announcements"

func (icai) Info() Info {
	return Info{Key: "icai", Name: "ICAI", Home: "https://www.icai.org/",
		Covers:   "Announcements: standards, guidance, peer review, UDIN, code of ethics.",
		Missing:  "Examination and course notices are left out. Standards themselves are added by upload.",
		Schedule: 12 * time.Hour, Delay: 4 * time.Second, Laws: []string{"professional"}, Priority: 3,
		Check: icaiURL, CheckWant: "list-group-item"}
}

func (icai) Discover(ctx context.Context, e *Env, cursor string, emit Emit) (string, error) {
	for p := 1; p <= 2; p++ {
		if n, err := icaiPage(ctx, e, p, emit); err != nil {
			return cursor, err
		} else if n == 0 && p == 1 {
			return cursor, ErrDrift{"no announcements"}
		}
	}
	return cursor, nil
}

// Backfill reads two pages per call.
func (icai) Backfill(ctx context.Context, e *Env, _, _, cursor string, emit Emit) (string, bool, error) {
	p, _ := strconv.Atoi(cursor)
	p = max(p, 1)
	for range 2 {
		n, err := icaiPage(ctx, e, p, emit)
		if err != nil {
			return strconv.Itoa(p), false, err
		}
		if n == 0 || p > 200 {
			return strconv.Itoa(p), true, nil
		}
		p++
	}
	return strconv.Itoa(p), false, nil
}

func icaiPage(ctx context.Context, e *Env, p int, emit Emit) (int, error) {
	u := icaiURL
	if p > 1 {
		u += "/" + strconv.Itoa(p)
	}
	doc, base, err := page(ctx, e, u)
	if err != nil {
		return 0, err
	}
	items, rows := parseICAI(doc, base)
	for _, it := range items {
		if err := emit(it); err != nil {
			return 0, err
		}
	}
	return rows, nil
}

var (
	reICAIDate = regexp.MustCompile(`\s*-?\s*\((\d{2}-\d{2}-\d{4})\)\s*$`)
	reICAISkip = regexp.MustCompile(`(?i)\bexam|\bcourse|\bbatch|classes|students?\b|articleship|campus|convocation|result|admit card|tender|\beoi\b|vacanc|recruit|webinar|seminar|conference|programme\b|quiz|\bMCQ|orientation|scholarship|award|congratulat|condol|revisionary|question bank|certificate`)
)

// parseICAI also returns how many rows the page had, wanted or not.
func parseICAI(doc *goquery.Document, base *url.URL) (out []Item, rows int) {
	doc.Find("li.list-group-item a[href]").Each(func(_ int, a *goquery.Selection) {
		t := model.Clean(a.Text())
		m := reICAIDate.FindStringSubmatch(t)
		if m == nil {
			return
		}
		rows++
		title := strings.TrimSpace(reICAIDate.ReplaceAllString(t, ""))
		u := Abs(base, a.AttrOr("href", ""))
		if u == "" || title == "" || reICAISkip.MatchString(title) {
			return
		}
		it := Item{SourceID: strings.TrimPrefix(mustPath(u), "/"), Kind: "guidance", Law: "professional", Authority: "ICAI", Title: title, IssuedOn: model.ParseDate(m[1]), PageURL: icaiURL, Files: []FileRef{{u, ""}}}
		out = append(out, it)
	})
	return out, rows
}

func (icai) Fetch(ctx context.Context, e *Env, it Item) (*Raw, error) {
	fs, err := Download(ctx, e.Client.Session(), it.Files)
	if err != nil {
		return nil, err
	}
	return &Raw{Files: fs}, nil
}
