package web

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/notices"
)

// paperOf is the colour of paper a document is shown on. The colour says what
// it is before the words do.
func paperOf(kind string) string {
	switch kind {
	case "notification", "public-notice", "trade-notice", "gazette", "order":
		return "yellow"
	case "circular", "master-circular", "master-direction", "instruction", "advisory", "press-release", "guidance":
		return "pink"
	case "judgment", "advance-ruling", "cause-list":
		return "green"
	case "act", "rules", "regulation":
		return "cream"
	}
	return "white"
}

// sizeOf keeps a very long official title from filling the sheet.
func sizeOf(title string) string {
	switch n := len([]rune(title)); {
	case n > 190:
		return "xl"
	case n > 90:
		return "long"
	}
	return ""
}

// shortDate leaves the year out when it is this year.
func shortDate(s string, now time.Time) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	if t.Year() == now.Year() {
		return t.Format("2 Jan")
	}
	return t.Format("2 Jan 2006")
}

// moment is a due date as people think of it.
type moment struct {
	Day                 int
	Weekday, Month, Far string
	Near, Past          bool
}

func whenIs(s string, now time.Time) moment {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return moment{}
	}
	today, _ := time.Parse("2006-01-02", now.Format("2006-01-02"))
	n := int(t.Sub(today).Hours() / 24)
	m := moment{Day: t.Day(), Weekday: t.Format("Monday"), Month: t.Format("January"), Near: n >= 0 && n < 4, Past: n < 0}
	switch {
	case n == 0:
		m.Far = "today"
	case n == 1:
		m.Far = "tomorrow"
	case n > 1:
		m.Far = "in " + strconv.Itoa(n) + " days"
	case n == -1:
		m.Far = "yesterday"
	default:
		m.Far = strconv.Itoa(-n) + " days ago"
	}
	return m
}

// clause is one paragraph of an Act. A clause such as (a) hangs its mark.
type clause struct {
	Mark string
	Text template.HTML
}

var (
	reClause  = regexp.MustCompile(`^(\d{0,3})\s*(\[?)\(([a-z]{1,3}|[ivx]{1,5})\)\s*`)
	reFoot    = regexp.MustCompile(`^(\d{1,3})\s*(\[)`)
	reSection = regexp.MustCompile(`(?i)\b(section|rule)\s+(\d+[A-Z]{0,3})\b`)
	reOther   = regexp.MustCompile(`(?i)^\s*(\([^)]*\)\s*)*(or \([^)]*\)\s*)*of\s+(the|that)\s`)
)

// clauses sets an Act's plain text, and links the sections of the same Act it
// refers to when they are held.
func clauses(body, act, word string, held map[string]bool) []clause {
	var out []clause
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var c clause
		var b strings.Builder
		// A small number before a bracket is the official note of an amendment.
		if m := reClause.FindStringSubmatch(line); m != nil {
			c.Mark, line = "("+m[3]+")", line[len(m[0]):]
			if m[1] != "" {
				b.WriteString("<sup>" + m[1] + "</sup>")
			}
			b.WriteString(m[2])
		} else if m := reFoot.FindStringSubmatch(line); m != nil {
			b.WriteString("<sup>" + m[1] + "</sup>[")
			line = line[len(m[0]):]
		}
		at := 0
		for _, m := range reSection.FindAllStringSubmatchIndex(line, -1) {
			num := line[m[4]:m[5]]
			if !strings.EqualFold(line[m[2]:m[3]], word) || !held[strings.ToLower(num)] || reOther.MatchString(line[m[1]:]) {
				continue
			}
			b.WriteString(template.HTMLEscapeString(line[at:m[0]]))
			b.WriteString(`<a href="/acts/` + act + "/" + num + `">` + template.HTMLEscapeString(line[m[0]:m[1]]) + `</a>`)
			at = m[1]
		}
		b.WriteString(template.HTMLEscapeString(line[at:]))
		c.Text = template.HTML(raiseMarks(b.String()))
		out = append(out, c)
	}
	return out
}

var reNote = regexp.MustCompile(`(^|[^\s\[(]*)([\s\[(]+)(\d{1,3})\s+\[`)

// raiseMarks sets the amendment numbers inside a line small, as at its start:
// "41 5 [***]" is note 5, not a number of the law. "section 5 [" is the law's.
func raiseMarks(s string) string {
	return reNote.ReplaceAllStringFunc(s, func(m string) string {
		p := reNote.FindStringSubmatch(m)
		switch strings.ToLower(p[1][strings.LastIndexAny(p[1], ">")+1:]) {
		case "section", "sections", "rule", "rules", "sub-section", "clause", "act", "no.":
			return m
		}
		return p[1] + p[2] + "<sup>" + p[3] + "</sup>["
	})
}

// docRef finds the document a person means: its address here, its number such
// as 08/2026-Central Tax, or d123.
func (s *Server) docRef(ctx context.Context, ref string) (int64, error) {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "/d/"); i >= 0 {
		ref, _, _ = strings.Cut(ref[i+3:], "/")
		ref, _, _ = strings.Cut(ref, "?")
	}
	if ref == "" {
		return 0, errors.New("say which document")
	}
	if id, err := strconv.ParseInt(strings.TrimPrefix(strings.ToLower(ref), "d"), 10, 64); err == nil {
		return id, nil
	}
	ids, err := s.App.Lib.ByNumber(ctx, ref)
	switch {
	case err != nil:
		return 0, err
	case len(ids) == 0:
		return 0, errors.New("no document here has the number " + model.Trunc(ref, 60))
	case len(ids) > 1:
		return 0, errors.New("more than one document has the number " + model.Trunc(ref, 60) + "; paste the address of the one you mean")
	}
	return ids[0], nil
}

// showSections writes the sections of a notice for people: "16(2)@cgst-act" is
// kept, and "16(2) CGST Act" is shown and typed.
func showSections(list string) string {
	ps := strings.Split(list, ",")
	for i, p := range ps {
		p = strings.TrimSpace(p)
		if num, key, ok := strings.Cut(p, "@"); ok {
			if a, ok := library.ActByKey(key); ok {
				p = num + " " + a.Short
			}
		}
		ps[i] = p
	}
	return strings.Join(ps, ", ")
}

func readSections(list string) string {
	ps := strings.Split(list, ",")
	for i, p := range ps {
		p = strings.TrimSpace(p)
		for _, a := range library.Acts {
			if len(p) > len(a.Short) && strings.EqualFold(p[len(p)-len(a.Short):], a.Short) {
				num := strings.TrimSpace(p[:len(p)-len(a.Short)])
				if w, rest, ok := strings.Cut(num, " "); ok && (strings.EqualFold(w, "section") || strings.EqualFold(w, "rule")) {
					num = strings.TrimSpace(rest)
				}
				num = strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(num, " of")), " of the")
				if num != "" {
					p = num + "@" + a.Key
				}
				break
			}
		}
		ps[i] = p
	}
	return strings.Join(ps, ", ")
}

// inFours splits a key so that it can be typed.
func inFours(s string) []string {
	var out []string
	for len(s) > 4 {
		out, s = append(out, s[:4]), s[4:]
	}
	return append(out, s)
}

// index is the sheet that leads everywhere.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	now := time.Now().In(s.App.Settings.Location())
	n := map[string]int{}
	q := func(k, sql string, args ...any) {
		var x int
		s.App.DB.Read().QueryRowContext(ctx, sql, args...).Scan(&x)
		n[k] = x
	}
	q("docs", `SELECT count(*) FROM documents WHERE hidden=0 AND state<>'skipped'`)
	q("due", `SELECT count(*) FROM due_dates WHERE due_on BETWEEN ? AND ?`, now.Format("2006-01-02"), now.AddDate(0, 1, -now.Day()).Format("2006-01-02"))
	q("sources", `SELECT count(*) FROM sources WHERE enabled=1`)
	if u != nil && u.ID != 0 {
		q("saved", `SELECT count(*) FROM bookmarks WHERE user_id=?`, u.ID)
	}
	if u.CanEdit() {
		q("inbox", `SELECT (SELECT count(*) FROM human_queue WHERE state='open')+(SELECT count(*) FROM documents WHERE state='review')`)
	}
	if u.IsAdmin() {
		q("trouble", `SELECT count(*) FROM sources WHERE enabled=1 AND (alarm<>'' OR last_error<>'')`)
	}
	s.render(w, r, "index", s.page(r, "Index", "index", n))
}

// replacedMarks are documents a person saved that have since been replaced.
func (s *Server) replacedMarks(ctx context.Context, user int64, since string) []library.Related {
	marks, err := s.App.Lib.Query(ctx, `d.hidden=0 AND d.id IN (SELECT b.document_id FROM bookmarks b JOIN relations r ON r.to_id=b.document_id JOIN documents n ON n.id=r.from_id WHERE b.user_id=? AND r.kind IN ('supersedes','rescinds','amends') AND n.hidden=0 AND n.date>=?)`, `d.date DESC`, 5, 0, user, since)
	if err != nil {
		return nil
	}
	var out []library.Related
	for _, d := range marks {
		rel, _ := s.App.Lib.Related(ctx, d.ID, 10)
		for _, x := range rel {
			if x.Incoming && x.Date >= since && (x.Relation == "supersedes" || x.Relation == "rescinds" || x.Relation == "amends") {
				out = append(out, library.Related{Document: d, Relation: x.RelationLabel() + " " + first(x.Number, x.Title)})
				break
			}
		}
	}
	return out
}

func first(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}

var reRate = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*%$`)

// oneRate is the rate of a code when every row for its heading agrees.
func oneRate(code string, rates []library.Rate) string {
	if len(code) < 4 || strings.Trim(code, "0123456789") != "" {
		return ""
	}
	out := ""
	for _, r := range rates {
		x := strings.TrimSpace(r.Rate)
		if !reRate.MatchString(x) || (out != "" && x != out) {
			return ""
		}
		out = x
	}
	return out
}

// docState and jobName say in plain words what the database calls a thing.
func docState(s string) string {
	return first(map[string]string{"listed": "waiting", "fetching": "downloading", "ready": "ready", "failed": "failed", "review": "to check", "skipped": "details only"}[s], s)
}

func jobName(k string) string {
	return first(map[string]string{"discover": "Reading sources", "backfill": "Older documents", "check": "Source checks", "fetch": "Downloads", "text": "Reading text", "ocr": "Reading scans", "parse": "Sorting documents"}[k], k)
}

// noticeForm is the short name of a kind of notice, such as ASMT-10.
func noticeForm(key string) string {
	for _, k := range notices.Kinds {
		if k.Key == key && strings.ContainsAny(key, "0123456789") {
			n, _, _ := strings.Cut(k.Name, ",")
			return n
		}
	}
	return ""
}

// browserOf reads a browser's name out of its user agent.
func browserOf(ua string) string {
	find := func(names ...string) string {
		for i := 0; i < len(names); i += 2 {
			if strings.Contains(ua, names[i]) {
				return names[i+1]
			}
		}
		return ""
	}
	b := find("Edg", "Edge", "OPR/", "Opera", "Firefox/", "Firefox", "FxiOS", "Firefox", "CriOS", "Chrome", "Chrome/", "Chrome", "Safari/", "Safari")
	o := find("iPhone", "iPhone", "iPad", "iPad", "Android", "Android", "Windows", "Windows", "Mac OS X", "Mac", "CrOS", "ChromeOS", "Linux", "Linux")
	switch {
	case b != "" && o != "":
		return b + " on " + o
	case b != "" || o != "":
		return b + o
	case ua == "":
		return "Unknown browser"
	}
	return model.Trunc(ua, 60)
}

func lawWord(kind string) string {
	if kind == "rule" {
		return "Rule"
	}
	return "Section"
}

// plainErr says what went wrong with a site without the network's own words.
func plainErr(s string) string {
	l := strings.ToLower(s)
	for _, x := range [][2]string{
		{"timeout", "It took too long to answer"}, {"timed out", "It took too long to answer"}, {"deadline exceeded", "It took too long to answer"},
		{"no such host", "Its address could not be found"}, {"connection refused", "It refused the connection"}, {"connection reset", "It cut the connection"},
		{"x509", "Its security certificate was not accepted"}, {"certificate", "Its security certificate was not accepted"},
	} {
		if strings.Contains(l, x[0]) {
			return x[1]
		}
	}
	return model.Trunc(s, 160)
}
