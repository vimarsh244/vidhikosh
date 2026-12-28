package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/model"
)

// ActText is an Act or set of rules whose provisions a source can give.
type ActText struct{ Slug, Title, Short, Law, Kind, URL string }

// Provision is one section or rule as it reads today.
type Provision struct {
	Number, Heading, Chapter, Body string
	Position                       int
}

// ProvisionSource gives the current text of Acts. The app keeps a version each
// time the text changes.
type ProvisionSource interface {
	// LoadProvisions goes on from where an earlier run stopped, or from the
	// start if from is empty. With an error it returns where it stopped.
	LoadProvisions(ctx context.Context, e *Env, from string, emit func(ActText, Provision) error) (next string, err error)
}

// cbicActs reads sections and rules, one small page each, from CBIC's portal.
type cbicActs struct{}

func init() { register(cbicActs{}) }

// CBIC's numbers for the Acts and rules we follow. Slugs match the reference
// reader's, so citations and text meet.
var cbicTexts = []struct {
	id int
	ActText
}{
	{1000006, ActText{"cgst-act", "Central Goods and Services Tax Act, 2017", "CGST Act", "gst", "act", ""}},
	{1000015, ActText{"igst-act", "Integrated Goods and Services Tax Act, 2017", "IGST Act", "gst", "act", ""}},
	{1000016, ActText{"utgst-act", "Union Territory Goods and Services Tax Act, 2017", "UTGST Act", "gst", "act", ""}},
	{1000006, ActText{"cgst-rules", "Central Goods and Services Tax Rules, 2017", "CGST Rules", "gst", "rules", ""}},
	{1000001, ActText{"customs-act-1962", "Customs Act, 1962", "Customs Act", "customs", "act", ""}},
	{1000009, ActText{"customs-tariff-act", "Customs Tariff Act, 1975", "Customs Tariff Act", "customs", "act", ""}},
	{1000007, ActText{"central-excise-act", "Central Excise Act, 1944", "Central Excise Act", "excise", "act", ""}},
}

func (cbicActs) Info() Info {
	return Info{Key: "cbic-acts", Name: "CBIC: Acts and rules, by section", Home: "https://taxinformation.cbic.gov.in/",
		Covers:   "The current text of each section of the CGST, IGST, UTGST, Customs, Customs Tariff and Central Excise Acts, and the CGST Rules, with a version kept whenever the text changes.",
		Missing:  "Versions from before this library began reading. Other Acts: India Code refuses robots at present.",
		Schedule: 7 * 24 * time.Hour, Delay: 1500 * time.Millisecond, Laws: []string{"gst", "customs", "excise"},
		Check: cbicAPI + "cbic-act-chapter-msts/chapterListByActId/1000006", CheckWant: "chapterName"}
}

// Discover is unused: LoadProvisions fills the provision tables.
func (cbicActs) Discover(_ context.Context, _ *Env, c string, _ Emit) (string, error) { return c, nil }

// Fetch is unused.
func (cbicActs) Fetch(context.Context, *Env, Item) (*Raw, error) { return nil, ErrGone }

type cbicSection struct {
	ID      int    `json:"id"`
	No      string `json:"sectionNo"`
	Name    string `json:"sectionName"`
	Active  string `json:"isActive"`
	Content string `json:"contentFilePath"`
	Order   int    `json:"orderId"`
	Chapter *struct {
		ID   int    `json:"id"`
		No   string `json:"chapterNo"`
		Name string `json:"chapterName"`
	} `json:"cbicRuleChapterMst"`
}

type cbicChapter struct {
	ID   int    `json:"id"`
	No   string `json:"chapterNo"`
	Name string `json:"chapterName"`
}

// startAt finds where a run goes on: the Act's place in cbicTexts, and the
// section to read first, or 0 for its first one.
func (cbicActs) startAt(from string) (act, section int) {
	slug, id, _ := strings.Cut(from, "/")
	for i, a := range cbicTexts {
		if a.Slug == slug {
			section, _ = strconv.Atoi(id)
			return i, section
		}
	}
	return 0, 0
}

func (c cbicActs) LoadProvisions(ctx context.Context, e *Env, from string, emit func(ActText, Provision) error) (string, error) {
	first, section := c.startAt(from)
	for _, a := range cbicTexts[first:] {
		id, err := c.load(ctx, e, a.id, a.ActText, section, emit)
		if err != nil {
			return a.Slug + "/" + strconv.Itoa(id), err
		}
		section = 0
	}
	return "", nil
}

// load reads one Act, from a section on. With an error it returns the section
// it had come to.
func (cbicActs) load(ctx context.Context, e *Env, act int, a ActText, from int, emit func(ActText, Provision) error) (int, error) {
	s := e.Client.Session()
	get := func(p string, into any) error {
		r, err := s.Get(ctx, cbicAPI+p)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(r.Body, into); err != nil {
			if httpx.LooksBlocked(r.Body) {
				return ErrNeedsPerson
			}
			return ErrDrift{"not the expected JSON from " + p}
		}
		return nil
	}
	a.URL = "https://taxinformation.cbic.gov.in/"
	type sec struct {
		cbicSection
		chapter string
	}
	var secs []sec
	var chapters []cbicChapter
	if a.Kind == "act" {
		if err := get("cbic-act-chapter-msts/chapterListByActId/"+strconv.Itoa(act), &chapters); err != nil {
			return from, err
		}
		for _, c := range chapters {
			var ss []cbicSection
			if err := get("cbic-act-section-msts/findByChapterId/"+strconv.Itoa(c.ID), &ss); err != nil {
				return from, err
			}
			for _, x := range ss {
				secs = append(secs, sec{x, model.Clean(c.No + " " + c.Name)})
			}
		}
	} else {
		if err := get("cbic-rule-chapter-msts/findChapterByRuleId/"+strconv.Itoa(act), &chapters); err != nil {
			return from, err
		}
		names := map[int]string{}
		for _, c := range chapters {
			names[c.ID] = model.Clean(c.No + " " + c.Name)
		}
		var ss []cbicSection
		if err := get("cbic-rule-section-msts/findSectionByRuleId/"+strconv.Itoa(act), &ss); err != nil {
			return from, err
		}
		for _, x := range ss {
			ch := ""
			if x.Chapter != nil {
				ch = names[x.Chapter.ID]
			}
			secs = append(secs, sec{x, ch})
		}
	}
	if len(secs) == 0 {
		return from, ErrDrift{"no sections in " + a.Title}
	}
	// A section that is gone since then means starting this Act again.
	start := max(0, slices.IndexFunc(secs, func(x sec) bool { return x.ID == from }))
	missing := 0
	for i, x := range secs {
		if i < start {
			continue
		}
		num := sectionNumber(x.No)
		if num == "" || x.Content == "" || x.Active == "N" {
			continue
		}
		u := "https://taxinformation.cbic.gov.in/content/html/" + escapePath(strings.ReplaceAll(x.Content, `\`, "/"))
		r, err := s.Do(ctx, "GET", u, nil, nil)
		if err == nil && (r.Status == 429 || r.Status > 500) {
			err = httpx.StatusError{Status: r.Status, URL: u}
		}
		if err != nil {
			var rest *httpx.Resting
			if x.ID != from || ctx.Err() != nil || errors.As(err, &rest) {
				return x.ID, err
			}
			// The last run stopped at this section too. The rest must not wait
			// for one bad page; the next full reading asks for it again.
			missing++
			continue
		}
		body, err := provisionText(r.Body)
		if r.Status != 200 || err != nil || body == "" {
			// The portal answers some paths with its empty application page.
			if missing++; missing > 10 && missing > len(secs)/3 {
				return x.ID, ErrDrift{fmt.Sprintf("%d of %d sections of the %s have no text", missing, len(secs), a.Short)}
			}
			continue
		}
		if err := emit(a, Provision{Number: num, Heading: model.Clean(x.Name), Chapter: x.chapter, Body: body, Position: i + 1}); err != nil {
			return x.ID, err
		}
	}
	return 0, nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

var reSecNo = regexp.MustCompile(`(?i)^(?:section|rule|sec\.?)?\s*\.?\s*(\d+[A-Z]{0,3}(?:-?[A-Z]{1,2})?)\b`)

func sectionNumber(s string) string {
	m := reSecNo.FindStringSubmatch(model.Clean(s))
	if m == nil {
		return ""
	}
	return strings.ToUpper(m[1])
}

var blankLines = regexp.MustCompile(`\n\s*\n+`)

// provisionText keeps paragraphs, as text. Formatting is the portal's own and
// would hide real changes behind changed styles.
func provisionText(b []byte) (string, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	if doc.Find("jhi-main,app-root").Length() > 0 {
		return "", nil
	}
	doc.Find("script,style,title").Remove()
	doc.Find("br").ReplaceWithHtml("\n")
	doc.Find("td,th").Each(func(_ int, c *goquery.Selection) { c.AppendHtml(" | ") })
	var out []string
	doc.Find("p,li,tr,h1,h2,h3,h4,h5,h6").Each(func(_ int, p *goquery.Selection) {
		// Only the innermost block holds each piece of text.
		if p.Find("p,li,tr").Length() > 0 && !p.Is("tr") || p.ParentsFiltered("tr").Length() > 0 {
			return
		}
		var lines []string
		for _, l := range strings.Split(p.Text(), "\n") {
			if l = strings.Trim(model.Clean(l), " |"); l != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) > 0 {
			out = append(out, strings.Join(lines, " "))
		}
	})
	t := strings.Join(out, "\n\n")
	if t == "" {
		t = model.Clean(doc.Find("body").Text())
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(t, "\n\n")), nil
}
