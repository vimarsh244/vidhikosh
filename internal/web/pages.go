package web

import (
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/microcosm-cc/bluemonday"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/reader"
	"github.com/vimarsh244/vidhikosh/internal/runner"
	"github.com/vimarsh244/vidhikosh/internal/search"
)

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /{$}", s.reader(s.home))
	m.HandleFunc("GET /search", s.reader(s.search))
	m.HandleFunc("GET /d/{id}/{slug}", s.reader(s.document))
	m.HandleFunc("GET /d/{id}", s.reader(s.document))
	m.HandleFunc("GET /index", s.reader(s.index))
	m.HandleFunc("GET /files/{sha}", s.reader(s.file))
	m.HandleFunc("GET /api/suggest", s.reader(s.suggest))
	m.HandleFunc("GET /api/text/{sha}", s.reader(s.apiText))
	m.HandleFunc("GET /api/page/{sha}/{page}", s.reader(s.apiPage))
	m.HandleFunc("POST /api/hurry/{sha}", s.reader(s.apiHurry))
	m.HandleFunc("GET /laws", s.reader(s.laws))
	m.HandleFunc("GET /laws/{law}", s.reader(s.law))
	m.HandleFunc("GET /acts/{act}", s.reader(s.act))
	m.HandleFunc("GET /acts/{act}/{num}", s.reader(s.section))
	m.HandleFunc("GET /compare", s.reader(s.compare))
	m.HandleFunc("GET /calendar", s.reader(s.calendar))
	m.HandleFunc("GET /hsn", s.reader(s.hsn))
	m.HandleFunc("GET /sources", s.reader(s.sourcesPage))
	m.HandleFunc("GET /inbox", s.editor(s.inbox))
	m.HandleFunc("POST /inbox/upload", s.editor(s.upload))
	m.HandleFunc("POST /inbox/{id}/ignore", s.editor(s.ignoreHuman))
	m.HandleFunc("POST /calendar", s.editor(s.saveDue))
	m.HandleFunc("POST /calendar/{id}/delete", s.editor(s.deleteDue))
	m.HandleFunc("POST /calendar/{id}/extend", s.editor(s.extendDue))
	m.HandleFunc("GET /d/{id}/edit", s.editor(s.editDoc))
	m.HandleFunc("POST /d/{id}/edit", s.editor(s.saveDoc))
	m.HandleFunc("GET /manifest.webmanifest", s.manifest)
	m.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		if s.App.Settings.Bool("site.public") {
			fmt.Fprint(w, "User-agent: *\nDisallow: /admin\nDisallow: /search\nDisallow: /api/\n")
			return
		}
		fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
	})
	m.HandleFunc("GET /metrics", s.metrics)
	m.HandleFunc("POST /api/agent/next", s.App.Relay.Next)
	m.HandleFunc("POST /api/agent/done/{id}", s.App.Relay.Done)
	s.accountRoutes()
	s.noticeRoutes()
	s.adminRoutes()
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { s.fail(w, r, library.ErrNotFound) })
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	latest, err := s.App.Lib.Latest(ctx, "", 60)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	now := time.Now().In(s.App.Settings.Location())
	from := now.AddDate(0, 0, -6).Format("2006-01-02")
	due, err := s.App.Lib.DueDates(ctx, now.Format("2006-01-02"), now.AddDate(0, 0, 21).Format("2006-01-02"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var total, week int
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*), coalesce(sum(date>=? AND date<=?),0) FROM documents WHERE hidden=0 AND state<>'skipped'`, from, now.Format("2006-01-02")).Scan(&total, &week)
	var fresh []savedSearch
	var gone []library.Related
	if u := userOf(r); u != nil && u.ID != 0 {
		saved, _ := s.savedSearches(ctx, u.ID, true)
		for _, x := range saved {
			for _, d := range x.Docs {
				if d.Date >= from {
					x.New++
				}
			}
			if x.New > 0 {
				fresh = append(fresh, x)
			}
		}
		gone = s.replacedMarks(ctx, u.ID, now.AddDate(0, 0, -30).Format("2006-01-02"))
	}
	days, more := homeDays(latest, 14)
	s.render(w, r, "home", s.page(r, "Today", "home", map[string]any{"Date": now.Format("Mon 2 January"), "Days": days, "More": more, "From": from, "Week": week, "Ahead": dueAhead(due, now, 5), "Total": total, "Fresh": fresh, "Gone": gone, "Setup": total == 0 && userOf(r).IsAdmin()}))
}

// homeDay is a day on Today. Pronouncement lists are kept apart: there
// are many each day and few people need them.
type homeDay struct {
	Date        string
	Docs, Lists []library.Document
}

func homeDays(gs []library.DayGroup, limit int) (out []homeDay, more bool) {
	n := 0
	for _, g := range gs {
		if n >= limit {
			return out, true
		}
		h := homeDay{Date: g.Date}
		for _, l := range g.ByLaw() {
			for _, d := range l.Docs {
				if d.Kind == "cause-list" {
					h.Lists = append(h.Lists, d)
				} else {
					h.Docs = append(h.Docs, d)
				}
			}
		}
		n += len(h.Docs)
		out = append(out, h)
	}
	return out, false
}

// dueDay is a day with something due on it.
type dueDay struct {
	Date, Weekday, Month, M string
	Day, In, More           int
	Items                   []library.DueDate
}

// dueAhead gathers dates by day, for the first days that have any.
func dueAhead(due []library.DueDate, now time.Time, days int) []dueDay {
	const show = 3
	today, _ := time.Parse("2006-01-02", now.Format("2006-01-02"))
	var out []dueDay
	for _, d := range due {
		if len(out) == 0 || out[len(out)-1].Date != d.On {
			t, err := time.Parse("2006-01-02", d.On)
			if err != nil {
				continue
			}
			if len(out) == days {
				break
			}
			out = append(out, dueDay{Date: d.On, Weekday: t.Format("Monday"), Month: t.Format("January"), M: t.Format("2006-01"), Day: t.Day(), In: int(t.Sub(today).Hours() / 24)})
		}
		x := &out[len(out)-1]
		if len(x.Items) < show {
			x.Items = append(x.Items, d)
		} else {
			x.More++
		}
	}
	return out
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := search.FromValues(r.URL.Query())
	res, err := s.App.Index.Search(ctx, q, s.App.Lib.Synonyms(ctx))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	u := userOf(r)
	if q.Raw != "" && q.Page == 1 && s.App.Settings.Bool("search.history") && s.App.DB.Writable() && !ahead(r) {
		var uid any
		if u != nil && u.ID != 0 {
			uid = u.ID
		}
		go func() {
			ctx, c := bg(5 * time.Second)
			defer c()
			s.App.DB.Exec(ctx, `INSERT INTO search_history(user_id,query,results,ms,at) VALUES(?,?,?,?,?)`, uid, model.Trunc(q.Raw, 300), res.Total+len(res.Exact), res.MS, time.Now().Unix())
		}()
	}
	var recent []string
	if q.Raw == "" && u != nil && u.ID != 0 {
		rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT query FROM search_history WHERE user_id=? GROUP BY query ORDER BY max(at) DESC LIMIT 12`, u.ID)
		if err == nil {
			for rows.Next() {
				var x string
				rows.Scan(&x)
				recent = append(recent, x)
			}
			rows.Close()
		}
	}
	v := r.URL.Query()
	v.Del("page")
	pages := (res.Total + q.PerPage - 1) / q.PerPage
	picked := map[string]string{}
	f := q.Filters
	for k, label := range map[string]string{"law": model.LawShort(f.Law), "kind": model.KindName(f.Kind), "court": model.CourtName(f.Court), "authority": f.Authority, "language": f.Language, "year": f.Year, "source": f.Source, "from": f.From, "to": f.To} {
		if v.Get(k) != "" {
			picked[k] = label
		}
	}
	title := "Search"
	if q.Raw != "" {
		title = q.Raw
	}
	p := s.page(r, title, "search", map[string]any{"Res": res, "Q": q, "V": v, "Pages": pages, "Recent": recent, "Picked": picked})
	s.render(w, r, "search", p)
}

func (s *Server) suggest(w http.ResponseWriter, r *http.Request) {
	out, err := s.App.Index.Suggest(r.Context(), r.URL.Query().Get("q"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.part(w, r, "suggest", map[string]any{"Items": out, "Q": r.URL.Query().Get("q")})
}

func (s *Server) loadDoc(w http.ResponseWriter, r *http.Request) (library.Document, bool) {
	d, err := s.App.Lib.Get(r.Context(), pathID(r, "id"))
	if err == nil && d.Hidden && !userOf(r).CanEdit() {
		err = library.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, err)
		return d, false
	}
	return d, true
}

type docView struct {
	Doc       library.Document
	Files     []library.File
	File      library.File
	Seen      []library.Seen
	Related   []library.Related
	Citations []library.Cited
	Judgment  library.Judgment
	IsCourt   bool
	Notes     []note
	Marked    bool
	Pages     []reader.Page
	Infos     []library.PageInfo
	OCRLeft   int
	HTML      template.HTML
	Text      string
	Query     string
	Page      int
	Official  string
	Cite      string
	SrcNames  map[string]string
	CanEdit   bool
	HasUser   bool
	LowConf   bool
}

func (s *Server) document(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d, ok := s.loadDoc(w, r)
	if !ok {
		return
	}
	if r.PathValue("slug") != d.Slug {
		u := d.URL()
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, u, http.StatusMovedPermanently)
		return
	}
	v := docView{Doc: d, Query: r.URL.Query().Get("q"), CanEdit: userOf(r).CanEdit()}
	var err error
	try := func(e error) {
		if err == nil {
			err = e
		}
	}
	var e error
	v.Files, e = s.App.Lib.Files(ctx, d.ID)
	try(e)
	v.Seen, e = s.App.Lib.Sources(ctx, d.ID)
	try(e)
	v.Related, e = s.App.Lib.Related(ctx, d.ID, 60)
	try(e)
	v.Citations, e = s.App.Lib.Citations(ctx, d.ID, 24)
	try(e)
	v.Judgment, v.IsCourt, e = s.App.Lib.JudgmentOf(ctx, d.ID)
	try(e)
	if u := userOf(r); u != nil && u.ID != 0 {
		v.HasUser = true
		v.Notes, e = s.notes(ctx, u.ID, d.ID)
		try(e)
		s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM bookmarks WHERE user_id=? AND document_id=?`, u.ID, d.ID).Scan(&v.Marked)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.Page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	want := r.URL.Query().Get("file")
	for i, f := range v.Files {
		if i == 0 || f.SHA == want {
			v.File = f
		}
	}
	for _, x := range v.Seen {
		if v.Official == "" || (x.FileURL != "" && !strings.Contains(v.Official, ".pdf")) {
			v.Official = x.PageURL
			if x.FileURL != "" && !strings.Contains(x.FileURL, "/api/") {
				v.Official = x.FileURL
			}
		}
	}
	if v.File.URL != "" && v.Official == "" {
		v.Official = v.File.URL
	}
	if v.File.SHA != "" {
		if v.Infos, err = s.App.Lib.PageInfos(ctx, v.File.SHA); err != nil {
			s.fail(w, r, err)
			return
		}
		for _, p := range v.Infos {
			if p.NeedsOCR {
				v.OCRLeft++
			}
			if p.Method == "ocr" && p.Confidence < 0.75 {
				v.LowConf = true
			}
		}
		if v.OCRLeft > 0 && !ahead(r) {
			sha, page := v.File.SHA, max(1, v.Page)
			go func() {
				ctx, c := bg(10 * time.Second)
				defer c()
				s.App.Lib.Hurry(ctx, sha, page)
			}()
		}
		if !v.File.IsPDF() {
			if v.Pages, err = s.App.Lib.Text(ctx, v.File.SHA); err != nil {
				s.fail(w, r, err)
				return
			}
			if v.File.Mime == "text/html" {
				v.HTML = s.cleanHTML(r, v.File)
			}
		}
	}
	v.Cite = citation(d, v.Judgment, v.IsCourt)
	v.SrcNames = s.sourceNames(r)
	s.render(w, r, "document", s.page(r, d.Title, "", v))
}

func (s *Server) sourceNames(r *http.Request) map[string]string {
	m := map[string]string{"upload": "Uploaded here"}
	rows, err := s.App.Runner.Rows(r.Context())
	if err == nil {
		for _, x := range rows {
			m[x.Key] = x.Name
		}
	}
	return m
}

var htmlPolicy = func() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements("p", "div", "span", "br", "hr", "b", "strong", "i", "em", "u", "sup", "sub", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "li", "blockquote", "table", "thead", "tbody", "tfoot", "tr", "td", "th", "caption", "dl", "dt", "dd")
	p.AllowAttrs("colspan", "rowspan").Matching(bluemonday.Integer).OnElements("td", "th")
	p.AllowAttrs("align").Matching(bluemonday.CellAlign).OnElements("td", "th", "p", "div")
	return p
}()

// cleanHTML shows an HTML original with every script, style, link and image
// removed.
func (s *Server) cleanHTML(r *http.Request, f library.File) template.HTML {
	src, err := s.App.Lib.OpenOriginal(r.Context(), f)
	if err != nil {
		return ""
	}
	defer src.Close()
	b, err := io.ReadAll(io.LimitReader(src, 8<<20))
	if err != nil {
		return ""
	}
	return template.HTML(htmlPolicy.SanitizeBytes(b))
}

func citation(d library.Document, j library.Judgment, court bool) string {
	var p []string
	if court {
		if j.Petitioner != "" && j.Respondent != "" {
			p = append(p, j.Petitioner+" v. "+j.Respondent)
		} else {
			p = append(p, d.Title)
		}
		if j.CaseNumber != "" {
			p = append(p, j.CaseNumber)
		}
		c := model.CourtName(j.Court)
		if j.Bench != "" {
			c += ", " + j.Bench
		}
		p = append(p, c)
	} else {
		if d.Authority != "" {
			p = append(p, d.Authority)
		}
		if d.Number != "" {
			p = append(p, d.Number)
		}
		p = append(p, d.Title)
		if g := d.Meta["gazette_id"]; g != "" {
			p = append(p, "Gazette ID "+g)
		}
	}
	if d.Date != "" {
		p = append(p, "dated "+niceDate(d.Date))
	}
	return strings.Join(p, ", ")
}

// file serves an original. Anything that is not a PDF is downloaded, never
// displayed, so a hostile file cannot run here.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	sha, _, _ := strings.Cut(r.PathValue("sha"), ".")
	f, visible, err := s.App.Lib.FileBySHA(r.Context(), sha)
	if err == nil && !visible && !userOf(r).CanEdit() {
		err = library.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	src, err := s.App.Lib.OpenOriginal(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer src.Close()
	h := w.Header()
	h.Set("Content-Type", f.Mime)
	h.Set("ETag", `"`+f.SHA[:32]+`"`)
	if s.App.Settings.Bool("site.public") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, max-age=86400")
	}
	disp := "inline"
	if !f.IsPDF() || r.URL.Query().Get("dl") != "" {
		disp = "attachment"
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	name := r.URL.Query().Get("name")
	if name = model.Slug(name, 90); name == "" {
		name = f.SHA[:16]
	}
	h.Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s.%s"`, disp, name, f.Ext()))
	http.ServeContent(w, r, "", f.FetchedAt, src)
}

type apiPageInfo struct {
	N          int     `json:"n"`
	Method     string  `json:"method"`
	Confidence float64 `json:"conf"`
	NeedsOCR   bool    `json:"needs_ocr"`
	Language   string  `json:"lang"`
	Text       string  `json:"text"`
}

func (s *Server) apiFile(w http.ResponseWriter, r *http.Request) (library.File, bool) {
	f, visible, err := s.App.Lib.FileBySHA(r.Context(), r.PathValue("sha"))
	if err == nil && !visible && !userOf(r).CanEdit() {
		err = library.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, err)
		return f, false
	}
	return f, true
}

func (s *Server) apiText(w http.ResponseWriter, r *http.Request) {
	f, ok := s.apiFile(w, r)
	if !ok {
		return
	}
	pages, err := s.App.Lib.Text(r.Context(), f.SHA)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	infos, err := s.App.Lib.PageInfos(r.Context(), f.SHA)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiPageInfo, len(infos))
	for i, p := range infos {
		out[i] = apiPageInfo{N: p.Page, Method: p.Method, Confidence: p.Confidence, NeedsOCR: p.NeedsOCR, Language: p.Language}
		if p.Page >= 1 && p.Page <= len(pages) {
			out[i].Text = reader.Tidy(pages[p.Page-1].Text)
		}
	}
	s.json(w, 200, map[string]any{"pages": out})
}

func (s *Server) apiPage(w http.ResponseWriter, r *http.Request) {
	f, ok := s.apiFile(w, r)
	if !ok {
		return
	}
	n, _ := strconv.Atoi(r.PathValue("page"))
	infos, err := s.App.Lib.PageInfos(r.Context(), f.SHA)
	if err != nil || n < 1 || n > len(infos) {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	p := infos[n-1]
	out := map[string]any{"n": n, "method": p.Method, "conf": p.Confidence, "needs_ocr": p.NeedsOCR, "lang": p.Language}
	if p.Method == "ocr" {
		if d, err := s.App.Lib.PageDetail(r.Context(), f.SHA, n); err == nil {
			out["text"], out["words"] = d.Text, d.Words
		}
	}
	s.json(w, 200, out)
}

func (s *Server) apiHurry(w http.ResponseWriter, r *http.Request) {
	f, ok := s.apiFile(w, r)
	if !ok {
		return
	}
	if !s.Auth.Allow("hurry:"+s.Auth.IP(r), 30, time.Minute) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	s.App.Lib.Hurry(r.Context(), f.SHA, max(1, n))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) laws(w http.ResponseWriter, r *http.Request) {
	all, err := s.byLaw.get("", func() ([]library.Count, error) { return s.App.Lib.LawCounts(r.Context(), "") })
	if err != nil {
		s.fail(w, r, err)
		return
	}
	n := map[string]int{}
	for _, c := range all {
		n[c.Key] = c.N
	}
	type row struct {
		Law  model.Law
		N    int
		Acts []library.Act
	}
	var rows []row
	for _, l := range model.Laws {
		rows = append(rows, row{l, n[l.Key], library.ActsOf(l.Key)})
	}
	s.render(w, r, "laws", s.page(r, "Laws", "laws", rows))
}

func (s *Server) law(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("law")
	if model.LawName(key) == key {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	kinds, err := s.App.Lib.KindCounts(r.Context(), key)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	days, err := s.App.Lib.Latest(r.Context(), key, 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "law", s.page(r, model.LawName(key), "laws", map[string]any{"Law": key, "Kinds": kinds, "Days": days, "Acts": library.ActsOf(key)}))
}

var reNumber = regexp.MustCompile(`^\d+[A-Za-z]{0,3}$`)

func (s *Server) act(w http.ResponseWriter, r *http.Request) {
	a, ok := library.ActByKey(r.PathValue("act"))
	if !ok {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	cited, err := s.cited.get(a.Kind+" "+a.Key, func() ([]library.SectionCount, error) { return s.App.Lib.Sections(r.Context(), a.Kind, a.Key) })
	if err != nil {
		s.fail(w, r, err)
		return
	}
	held, err := s.App.Lib.Provisions(r.Context(), a.Key)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if num := strings.TrimSpace(r.URL.Query().Get("s")); reNumber.MatchString(num) {
		http.Redirect(w, r, "/acts/"+a.Key+"/"+num, http.StatusSeeOther)
		return
	}
	n := map[string]int{}
	for _, c := range cited {
		n[strings.ToLower(c.Number)] = c.N
	}
	type chapter struct {
		Name string
		List []library.Provision
	}
	var chapters []chapter
	for _, x := range held {
		if len(chapters) == 0 || chapters[len(chapters)-1].Name != x.Chapter {
			chapters = append(chapters, chapter{Name: x.Chapter})
		}
		c := &chapters[len(chapters)-1]
		c.List = append(c.List, x)
	}
	s.render(w, r, "act", s.page(r, a.Title, "laws", map[string]any{"Act": a, "Cited": cited, "Chapters": chapters, "N": n}))
}

func (s *Server) section(w http.ResponseWriter, r *http.Request) {
	a, ok := library.ActByKey(r.PathValue("act"))
	if !ok {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	num := r.PathValue("num")
	docs, err := s.App.Lib.CitingSection(r.Context(), a.Kind, a.Key, num, 300)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	vers, err := s.App.Lib.ProvisionVersions(r.Context(), a.Key, num)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(docs) == 0 && len(vers) == 0 {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	type group struct {
		Kind string
		Docs []library.Document
	}
	by := map[string][]library.Document{}
	for _, d := range docs {
		by[d.Kind] = append(by[d.Kind], d)
	}
	var groups []group
	for _, k := range model.Kinds {
		if x := by[k.Key]; len(x) > 0 {
			groups = append(groups, group{k.Key, x})
		}
	}
	word := "Section"
	if a.Kind == "rule" {
		word = "Rule"
	}
	var shown library.Provision
	var text []clause
	if len(vers) > 0 {
		shown = vers[0]
		for _, v := range vers {
			if strconv.FormatInt(v.ID, 10) == r.URL.Query().Get("v") {
				shown = v
			}
		}
		all, _ := s.App.Lib.Provisions(r.Context(), a.Key)
		held := map[string]bool{}
		for _, x := range all {
			held[strings.ToLower(x.Number)] = !strings.EqualFold(x.Number, num)
		}
		text = clauses(shown.Body, a.Key, word, held)
	}
	s.render(w, r, "section", s.page(r, word+" "+strings.ToUpper(num)+", "+a.Short, "laws", map[string]any{"Act": a, "Num": strings.ToUpper(num), "Word": word, "Groups": groups, "Versions": vers, "Shown": shown, "Text": text, "Total": len(docs)}))
}

func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	data := map[string]any{"A": q.Get("a"), "B": q.Get("b")}
	if q.Get("a") != "" && q.Get("b") != "" {
		la, ta, err1 := s.compareText(r, q.Get("a"))
		lb, tb, err2 := s.compareText(r, q.Get("b"))
		if lb.Date != "" && la.Date > lb.Date { // the older one goes first
			la, ta, lb, tb = lb, tb, la, ta
		}
		if err := errors.Join(err1, err2); err != nil {
			data["Err"] = errText(err)
		} else {
			d := Diff(ta, tb)
			same, deltas := 0, false
			for _, x := range d.Rows {
				if x.Kind == "same" {
					same++
				}
				deltas = deltas || x.Delta() != ""
			}
			data["SideA"], data["SideB"], data["Rows"], data["Same"], data["Changed"], data["Deltas"], data["Only"] = la, lb, d.Rows, same, len(d.Rows)-same, deltas, same > 12 && same < len(d.Rows)
		}
	}
	s.render(w, r, "compare", s.page(r, "Compare", "compare", data))
}

// compareSide is one of the two things being compared.
type compareSide struct{ Name, URL, Date, Title string }

// compareText accepts a document ("d123"), or a provision version ("v45").
func (s *Server) compareText(r *http.Request, ref string) (side compareSide, text string, err error) {
	ctx := r.Context()
	id, e := strconv.ParseInt(strings.TrimPrefix(ref, "v"), 10, 64)
	if e == nil && ref[0] == 'v' {
		var num, act, slug, heading, seen string
		err = s.App.DB.Read().QueryRowContext(ctx, `SELECT v.body,p.number,p.heading,a.short,a.slug,v.seen_on FROM provision_versions v JOIN provisions p ON p.id=v.provision_id JOIN acts a ON a.id=p.act_id WHERE v.id=?`, id).Scan(&text, &num, &heading, &act, &slug, &seen)
		name := act + ", section " + num
		if a, ok := library.ActByKey(slug); ok && a.Kind == "rule" {
			name = act + ", rule " + num
		}
		return compareSide{Name: name, Title: name, URL: "/acts/" + slug + "/" + num, Date: seen}, library.LawText(text, num, heading), err
	}
	if id, err = s.docRef(ctx, ref); err != nil {
		return side, "", err
	}
	d, err := s.App.Lib.Get(ctx, id)
	if err != nil {
		return side, "", err
	}
	if d.Hidden && !userOf(r).CanEdit() {
		return side, "", library.ErrNotFound
	}
	pages, err := s.App.Lib.DocText(ctx, id)
	if err != nil {
		return side, "", err
	}
	var b strings.Builder
	for _, p := range pages {
		if p.File.Label == "Hindi" {
			continue
		}
		b.WriteString(p.Text)
		b.WriteString("\n")
		if b.Len() > 600<<10 {
			break
		}
	}
	return compareSide{Name: first(d.Number, model.Trunc(d.Title, 60)), Title: d.Title, URL: d.URL(), Date: d.Date}, b.String(), nil
}

func (s *Server) calendar(w http.ResponseWriter, r *http.Request) {
	now := time.Now().In(s.App.Settings.Location())
	m, err := time.ParseInLocation("2006-01", r.URL.Query().Get("m"), now.Location())
	if err != nil {
		m = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	}
	end := m.AddDate(0, 1, -1)
	due, err := s.App.Lib.DueDates(r.Context(), m.Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type cell struct {
		Date  string
		N     int
		In    bool
		Today bool
		Past  bool
		Due   []library.DueDate
	}
	by := map[string][]library.DueDate{}
	for _, d := range due {
		by[d.On] = append(by[d.On], d)
	}
	var cells []cell
	start := m.AddDate(0, 0, -(int(m.Weekday())+6)%7)
	for d := start; d.Before(end.AddDate(0, 0, 1)) || d.Weekday() != time.Monday; d = d.AddDate(0, 0, 1) {
		k := d.Format("2006-01-02")
		cells = append(cells, cell{k, d.Day(), d.Month() == m.Month(), k == now.Format("2006-01-02"), k < now.Format("2006-01-02"), by[k]})
	}
	ext, err := s.App.Lib.Extensions(r.Context(), now.AddDate(0, 0, -45).Format("2006-01-02"), 8)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Dates that have passed fold away, so the list starts at what is next.
	var past []library.DueDate
	if m.Format("2006-01") == now.Format("2006-01") {
		n := sort.Search(len(due), func(i int) bool { return due[i].On >= now.Format("2006-01-02") })
		past, due = due[:n], due[n:]
	}
	s.render(w, r, "calendar", s.page(r, "Due dates", "calendar", map[string]any{"Month": m.Format("January 2006"), "Prev": m.AddDate(0, -1, 0), "Next": m.AddDate(0, 1, 0), "This": m.Format("2006-01") == now.Format("2006-01"), "Cells": cells, "Due": due, "Past": past, "M": m.Format("2006-01"), "Extensions": ext, "CanEdit": userOf(r).CanEdit()}))
}

func (s *Server) saveDue(w http.ResponseWriter, r *http.Request) {
	on := model.ParseDate(r.FormValue("on"))
	title := model.Trunc(model.Clean(r.FormValue("title")), 200)
	if on == "" || title == "" {
		s.done(w, r, "/calendar", "", errors.New("a date and a title are needed"))
		return
	}
	err := s.App.DB.ExecUrgent(r.Context(), `INSERT INTO due_dates(due_on,law,title,detail,origin,created_at) VALUES(?,?,?,?,'person',?)`, on, r.FormValue("law"), title, model.Trunc(model.Clean(r.FormValue("detail")), 500), time.Now().Unix())
	s.audit(r, "due date added", on+" "+title)
	s.done(w, r, "/calendar?m="+on[:7], "Date added.", err)
}

func (s *Server) deleteDue(w http.ResponseWriter, r *http.Request) {
	err := s.App.Lib.RemoveDue(r.Context(), pathID(r, "id"))
	s.audit(r, "due date removed", r.PathValue("id"))
	s.done(w, r, backTo(r, "/calendar"), "Date removed.", err)
}

func (s *Server) extendDue(w http.ResponseWriter, r *http.Request) {
	on := model.ParseDate(r.FormValue("on"))
	if on == "" {
		s.done(w, r, backTo(r, "/calendar"), "", errors.New("a date is needed"))
		return
	}
	doc := strings.TrimSpace(r.FormValue("doc"))
	if doc != "" {
		id, err := s.docRef(r.Context(), doc)
		if err != nil {
			s.done(w, r, backTo(r, "/calendar"), "", err)
			return
		}
		doc = strconv.FormatInt(id, 10)
	}
	err := s.App.Lib.ExtendDue(r.Context(), pathID(r, "id"), on, doc)
	s.audit(r, "due date moved", r.PathValue("id")+" to "+on)
	s.done(w, r, "/calendar?m="+on[:7], "Date moved.", err)
}

// backTo keeps the month a person was looking at.
func backTo(r *http.Request, p string) string {
	if m := r.FormValue("m"); m != "" {
		return p + "?m=" + url.QueryEscape(m)
	}
	return p
}

func (s *Server) hsn(w http.ResponseWriter, r *http.Request) {
	q, typ := strings.TrimSpace(r.URL.Query().Get("q")), r.URL.Query().Get("type")
	if typ != "HSN" && typ != "SAC" {
		typ = ""
	}
	rows, err := s.App.Lib.FindHSN(r.Context(), q, typ, 300)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var parents []library.HSN
	if len(rows) > 0 && q != "" && rows[0].Code == q {
		parents, _ = s.App.Lib.HSNParents(r.Context(), rows[0])
	}
	rates, err := s.App.Lib.RatesFor(r.Context(), q, 30)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var total int
	s.App.DB.Read().QueryRowContext(r.Context(), `SELECT count(*) FROM hsn_codes`).Scan(&total)
	p := s.page(r, "HSN and SAC", "hsn", map[string]any{"Q": q, "Type": typ, "Rows": rows, "Parents": parents, "Rates": rates, "Rate": oneRate(q, rates), "Total": total})
	s.render(w, r, "hsn", p)
}

type sourceView struct {
	runner.Row
	Covers, Missing, Home string
	Docs                  int
	Newest                string
}

func (s *Server) sourcesPage(w http.ResponseWriter, r *http.Request) {
	rows, err := s.App.Runner.Rows(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	views, err := s.sourceViews(r, rows)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "sources", s.page(r, "Sources", "sources", views))
}

// holding is what we have from one source.
type holding struct {
	n      int
	newest string
}

// lately keeps answers for a short while: for totals over the whole library,
// which nobody needs to the second. The keys must be few.
type lately[T any] struct {
	mu sync.Mutex
	m  map[string]dated[T]
}

type dated[T any] struct {
	at time.Time
	v  T
}

const lateBy = 20 * time.Second

func (l *lately[T]) get(key string, read func() (T, error)) (T, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if d, ok := l.m[key]; ok && time.Since(d.at) < lateBy {
		return d.v, nil
	}
	v, err := read()
	if err == nil {
		if l.m == nil {
			l.m = map[string]dated[T]{}
		}
		l.m[key] = dated[T]{time.Now(), v}
	}
	return v, err
}

func (s *Server) sourceViews(r *http.Request, rows []runner.Row) ([]sourceView, error) {
	by, err := s.held.get("", func() (map[string]holding, error) {
		by := map[string]holding{}
		q, err := s.App.DB.Read().QueryContext(r.Context(), `SELECT s.source, count(*), coalesce(max(CASE WHEN d.date<=date('now','+2 days') THEN d.date END),'') FROM document_sources s JOIN documents d ON d.id=s.document_id GROUP BY s.source`)
		if err != nil {
			return nil, err
		}
		defer q.Close()
		for q.Next() {
			var k string
			var h holding
			if err := q.Scan(&k, &h.n, &h.newest); err != nil {
				return nil, err
			}
			by[k] = h
		}
		return by, q.Err()
	})
	if err != nil {
		return nil, err
	}
	var out []sourceView
	for _, x := range rows {
		i := s.App.Runner.Info(x)
		out = append(out, sourceView{Row: x, Covers: i.Covers, Missing: i.Missing, Home: i.Home, Docs: by[x.Key].n, Newest: by[x.Key].newest})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Enabled && !out[j].Enabled })
	return out, nil
}

func (s *Server) inbox(w http.ResponseWriter, r *http.Request) {
	items, err := s.App.Lib.HumanQueue(r.Context(), r.URL.Query().Get("source"), "open", 200)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	review, err := s.App.Lib.Query(r.Context(), `d.state='review'`, `d.id DESC`, 100, 0)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var human library.HumanItem
	if id, _ := strconv.ParseInt(r.URL.Query().Get("for"), 10, 64); id != 0 {
		for _, h := range items {
			if h.ID == id {
				human = h
			}
		}
	}
	s.render(w, r, "inbox", s.page(r, "Inbox", "inbox", map[string]any{"Items": items, "Review": review, "For": human, "Names": s.sourceNames(r)}))
}

func (s *Server) ignoreHuman(w http.ResponseWriter, r *http.Request) {
	err := s.App.DB.ExecUrgent(r.Context(), `UPDATE human_queue SET state='ignored' WHERE id=?`, pathID(r, "id"))
	s.done(w, r, "/inbox", "Removed from the queue.", err)
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.done(w, r, "/inbox", "", errors.New("the file is too large"))
		return
	}
	defer r.MultipartForm.RemoveAll()
	u := library.Upload{Title: r.FormValue("title"), Kind: r.FormValue("kind"), Number: model.Clean(r.FormValue("number")), Authority: model.Clean(r.FormValue("authority")),
		Law: r.FormValue("law"), IssuedOn: model.ParseDate(r.FormValue("date")), OfficialURL: strings.TrimSpace(r.FormValue("url")), By: userOf(r).Label()}
	u.HumanID, _ = strconv.ParseInt(r.FormValue("for"), 10, 64)
	if model.KindName(u.Kind) == u.Kind {
		u.Kind = "other"
	}
	if c := r.FormValue("court"); u.Kind == "judgment" && model.CourtName(c) != c {
		u.Judgment = judgmentOf(c, r.FormValue("bench"), u.Number)
	}
	f, h, err := r.FormFile("file")
	switch {
	case err == nil:
		defer f.Close()
		u.Body, err = io.ReadAll(f)
		u.Mime = h.Header.Get("Content-Type")
		if u.Title == "" {
			u.Title = strings.TrimSuffix(h.Filename, ".pdf")
		}
	case u.OfficialURL != "":
		u.Body, err = s.fetchOfficial(r, u.OfficialURL)
		if u.Title == "" {
			u.Title = u.OfficialURL[strings.LastIndex(u.OfficialURL, "/")+1:]
		}
	default:
		err = errors.New("choose a file, or paste its official address")
	}
	if err != nil {
		s.done(w, r, "/inbox", "", err)
		return
	}
	id, err := s.App.Lib.AddUpload(r.Context(), u)
	if err != nil {
		s.done(w, r, "/inbox", "", err)
		return
	}
	s.audit(r, "document uploaded", fmt.Sprintf("%d %s", id, u.Title))
	s.done(w, r, fmt.Sprintf("/d/%d/edit", id), "Added. Check the details below.", nil)
}

// fetchOfficial downloads a pasted link under the same rules as every source.
func (s *Server) fetchOfficial(r *http.Request, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("paste a full https address")
	}
	res, err := s.App.Client.Session().Get(r.Context(), raw)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (s *Server) editDoc(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadDoc(w, r)
	if !ok {
		return
	}
	files, _ := s.App.Lib.Files(r.Context(), d.ID)
	seen, _ := s.App.Lib.Sources(r.Context(), d.ID)
	rel, _ := s.App.Lib.Related(r.Context(), d.ID, 100)
	s.render(w, r, "edit", s.page(r, "Edit", "", map[string]any{"Doc": d, "Files": files, "Seen": seen, "Related": rel, "Names": s.sourceNames(r)}))
}

func (s *Server) saveDoc(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadDoc(w, r)
	if !ok {
		return
	}
	back := fmt.Sprintf("/d/%d/edit", d.ID)
	ctx := r.Context()
	switch r.FormValue("action") {
	case "hide", "show":
		err := s.App.Lib.SetHidden(ctx, d.ID, r.FormValue("action") == "hide")
		s.audit(r, "document "+r.FormValue("action"), fmt.Sprint(d.ID, " ", d.Title))
		s.done(w, r, back, "Saved.", err)
	case "refetch":
		s.done(w, r, back, "Queued for download.", s.App.Lib.Refetch(ctx, d.ID))
	case "reparse":
		s.done(w, r, back, "Queued for reading.", s.App.Lib.Reparse(ctx, d.ID, true))
	case "merge":
		into, err := s.docRef(ctx, r.FormValue("into"))
		if err != nil {
			s.done(w, r, back, "", err)
			return
		}
		if err := s.App.Lib.Merge(ctx, d.ID, into); err != nil {
			s.done(w, r, back, "", err)
			return
		}
		s.audit(r, "documents merged", fmt.Sprintf("%d into %d", d.ID, into))
		s.done(w, r, fmt.Sprintf("/d/%d", into), "Merged.", nil)
	case "relate", "unrelate":
		other, err := s.docRef(ctx, r.FormValue("other"))
		if err == nil {
			err = s.App.Lib.SetRelation(ctx, d.ID, other, r.FormValue("kind"), r.FormValue("action") == "relate")
		}
		s.done(w, r, back, "Saved.", err)
	default:
		n := d
		n.Title = model.Trunc(model.Clean(r.FormValue("title")), 1000)
		n.Number = model.Clean(r.FormValue("number"))
		n.Kind, n.Law = r.FormValue("kind"), r.FormValue("law")
		n.Authority = model.Clean(r.FormValue("authority"))
		n.IssuedOn = model.ParseDate(r.FormValue("issued_on"))
		n.PublishedOn = model.ParseDate(r.FormValue("published_on"))
		n.EffectiveOn = model.ParseDate(r.FormValue("effective_on"))
		n.Summary = model.Trunc(strings.TrimSpace(r.FormValue("summary")), 2000)
		n.Status = r.FormValue("status")
		if n.Title == "" || model.KindName(n.Kind) == n.Kind || model.LawName(n.Law) == n.Law {
			s.done(w, r, back, "", errors.New("a title, a type and a subject are needed"))
			return
		}
		err := s.App.Lib.SaveEdits(ctx, n)
		s.audit(r, "document edited", fmt.Sprint(d.ID, " ", n.Title))
		s.done(w, r, n.URL(), "Saved.", err)
	}
}

func (s *Server) manifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	n := s.App.Settings.Get("site.name")
	s.json(w, 200, map[string]any{"name": n, "short_name": n, "start_url": "/", "display": "standalone", "background_color": "#1b2647", "theme_color": "#121a33",
		"icons": []map[string]string{{"src": "/static/icon.svg", "sizes": "any", "type": "image/svg+xml"}}})
}

var _ = auth.Roles
