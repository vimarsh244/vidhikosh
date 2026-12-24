// Package web is the user interface: pages, the admin panel and small JSON
// endpoints for the document viewer.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/app"
	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/mcpsrv"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/oauth"
	"github.com/vimarsh244/vidhikosh/internal/secret"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Server serves the whole site.
type Server struct {
	App   *app.App
	Auth  *auth.Auth
	Log   *slog.Logger
	pages map[string]*template.Template
	parts *template.Template
	asset map[string]string // static path -> content hash
	mux   *http.ServeMux
	OAuth *oauth.Server
	held  lately[map[string]holding]
	byLaw lately[[]library.Count]
	cited lately[[]library.SectionCount]
	count lately[int]
}

// New builds the handler.
func New(a *app.App) (http.Handler, error) {
	_, h, err := build(a)
	return h, err
}

func build(a *app.App) (*Server, http.Handler, error) {
	s := &Server{App: a, Log: a.Log, asset: map[string]string{}, mux: http.NewServeMux()}
	s.Auth = auth.New(a.DB, a.Cfg, a.Settings, &http.Client{Timeout: 20 * time.Second})
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := staticFS.ReadFile(p)
		if err != nil {
			return err
		}
		h := sha256.Sum256(b)
		s.asset[strings.TrimPrefix(p, "static/")] = hex.EncodeToString(h[:6])
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if err := s.loadTemplates(); err != nil {
		return nil, nil, err
	}
	s.OAuth = &oauth.Server{DB: a.DB, Auth: s.Auth, Settings: a.Settings, Issuer: a.Cfg.BaseURL, Box: secret.New(a.Cfg.SecretKey, "oauth"), User: userOf, Consent: s.consent,
		Problem: func(w http.ResponseWriter, r *http.Request, msg string) {
			s.renderStatus(w, r, 400, "message", s.page(r, "Cannot connect", "", map[string]string{"Title": "Cannot connect", "Text": msg}))
		}}
	s.OAuth.Routes(s.mux)
	s.mux.Handle("/mcp", (&mcpsrv.Server{App: a, OAuth: s.OAuth}).Handler())
	s.routes()
	return s, s.middleware(s.mux), nil
}

func (s *Server) loadTemplates() error {
	s.pages = map[string]*template.Template{}
	base, err := template.New("").Funcs(s.funcs()).ParseFS(templateFS, "templates/_*.html")
	if err != nil {
		return err
	}
	s.parts = base
	ents, err := templateFS.ReadDir("templates")
	if err != nil {
		return err
	}
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, "_") {
			continue
		}
		t, err := base.Clone()
		if err != nil {
			return err
		}
		if t, err = t.ParseFS(templateFS, "templates/"+n); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
		s.pages[strings.TrimSuffix(n, ".html")] = t
	}
	return nil
}

func (s *Server) funcs() template.FuncMap {
	return template.FuncMap{
		"asset":   func(p string) string { return "/static/" + p + "?v=" + s.asset[p] },
		"lawName": model.LawName, "lawShort": model.LawShort, "kindName": model.KindName, "courtName": model.CourtName,
		"actShort": func(k string) string {
			if a, ok := library.ActByKey(k); ok {
				return a.Short
			}
			return k
		},
		"upfirst": func(s string) string {
			if s == "" {
				return s
			}
			return strings.ToUpper(s[:1]) + s[1:]
		},
		"calm":  model.Calm,
		"laws":  func() []model.Law { return model.Laws },
		"kinds": func() []model.Kind { return model.Kinds },
		"date":  niceDate,
		"day":   func(d string) string { return dayLabel(d, time.Now().In(s.App.Settings.Location())) },
		"ago":   ago,
		"short": func(d string) string { return shortDate(d, time.Now().In(s.App.Settings.Location())) },
		"month": monthOf,
		"slim": func(d string) string { // beside words that already say how far off it is
			if t, err := time.Parse("2006-01-02", d); err == nil {
				return t.Format("2 Jan")
			}
			return d
		},
		"when":    func(d string) moment { return whenIs(d, time.Now().In(s.App.Settings.Location())) },
		"size":    sizeOf,
		"icon":    icon,
		"kicon":   kindIcon,
		"dial":    func(d string) template.HTML { return dial(d, time.Now().In(s.App.Settings.Location())) },
		"first":   first,
		"browser": browserOf, "plainErr": plainErr, "inFours": inFours, "showSections": showSections, "docState": docState, "jobName": jobName, "noticeForm": noticeForm,
		"section": func(g string) string {
			return map[string]string{"fetch": "Fetching", "inbox": "Receiving", "alerts": "Sending"}[g]
		},
		"time": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			return t.In(s.App.Settings.Location()).Format("2 Jan 2006, 15:04")
		},
		"bytes":    bytesText,
		"num":      num,
		"pct":      func(f float64) string { return fmt.Sprintf("%.0f%%", f*100) },
		"trunc":    func(n int, s string) string { return model.Trunc(s, n) },
		"dict":     dict,
		"emptyset": func() map[int64]bool { return map[int64]bool{} },
		"list":     func(v ...any) []any { return v },
		"add":      func(a, b int) int { return a + b },
		"sub":      func(a, b int) int { return a - b },
		"join":     strings.Join,
		"split":    strings.Split,
		"lower":    strings.ToLower,
		"has":      strings.Contains,
		"prefix":   strings.HasPrefix,
		"json": func(v any) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		// Already encoded, so the template must not escape it a second time.
		"qs": func(v url.Values, kv ...string) template.URL {
			c := url.Values{}
			for k, x := range v {
				c[k] = x
			}
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i+1] == "" {
					c.Del(kv[i])
				} else {
					c.Set(kv[i], kv[i+1])
				}
			}
			return template.URL(c.Encode())
		},
		"plural": func(n any, one, many string) string {
			if fmt.Sprint(n) == "1" {
				return one
			}
			return many
		},
		"host": func(u string) string {
			p, err := url.Parse(u)
			if err != nil {
				return ""
			}
			return strings.TrimPrefix(p.Hostname(), "www.")
		},
		"dur": durText,
		"safeURL": func(u string) string {
			if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
				return u
			}
			return ""
		},
	}
}

func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, errors.New("dict needs pairs")
	}
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, errors.New("dict keys must be text")
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

func niceDate(s string) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	return t.Format("2 Jan 2006")
}

func dayLabel(s string, now time.Time) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	today := now.Format("2006-01-02")
	switch s {
	case today:
		return "Today"
	case now.AddDate(0, 0, -1).Format("2006-01-02"):
		return "Yesterday"
	case now.AddDate(0, 0, 1).Format("2006-01-02"):
		return "Tomorrow"
	}
	if t.Year() == now.Year() {
		return t.Format("Mon 2 Jan")
	}
	return t.Format("2 Jan 2006")
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	f := ""
	if d < 0 {
		d, f = -d, "in "
	}
	var x string
	switch {
	case d < 10*time.Second:
		return "just now"
	case d < time.Minute:
		x = fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		x = fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		x = "1 hour"
		if n := int(d.Hours()); n > 1 {
			x = fmt.Sprintf("%d hours", n)
		}
	default:
		x = fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	if f != "" {
		return f + x
	}
	return x + " ago"
}

func durText(d time.Duration) string {
	switch {
	case d == 0:
		return "off"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

func bytesText(v any) string {
	n, _ := whole(v)
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

func whole(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

func num(v any) string {
	n, ok := whole(v)
	if !ok {
		return fmt.Sprint(v)
	}
	s := strconv.FormatInt(n, 10)
	if n < 0 || len(s) <= 3 {
		return s
	}
	// Indian grouping: 12,34,567.
	head, tail := s[:len(s)-3], s[len(s)-3:]
	var parts []string
	for len(head) > 2 {
		parts = append([]string{head[len(head)-2:]}, parts...)
		head = head[:len(head)-2]
	}
	if head != "" {
		parts = append([]string{head}, parts...)
	}
	return strings.Join(parts, ",") + "," + tail
}

// Page is what every template receives.
type Page struct {
	Title    string
	Site     string
	User     *auth.User
	Path     string
	Nav      string
	Query    string
	Flash    string
	FlashErr string
	ReadOnly string // why nothing can be changed just now
	Public   bool
	Notices  bool
	Theme    string
	Version  string
	Data     any
	R        *http.Request
	Base     string
	// What the side menu shows beside its names.
	Waiting, Soon int
	Views         []savedSearch
}

type ctxKey int

const userKey ctxKey = 1

func userOf(r *http.Request) *auth.User {
	u, _ := r.Context().Value(userKey).(*auth.User)
	return u
}

func (s *Server) page(r *http.Request, title, nav string, data any) Page {
	p := Page{Title: title, Site: s.App.Settings.Get("site.name"), User: userOf(r), Path: r.URL.Path, Nav: nav, Data: data, R: r, Base: s.App.Cfg.BaseURL,
		ReadOnly: s.readOnly(userOf(r)), Public: s.App.Settings.Bool("site.public"), Notices: s.noticesOn(), Version: s.App.Version, Theme: "light"}
	if c, err := r.Cookie("vk_theme"); err == nil {
		switch c.Value {
		case "dark", "oled", "system":
			p.Theme = c.Value
		}
	}
	p.Query = r.URL.Query().Get("q")
	if nav != "search" {
		p.Query = ""
	}
	if r.Method == http.MethodGet && nav != "login" {
		s.menuCounts(r.Context(), &p)
	}
	return p
}

// menuCounts are the numbers beside names in the menu. A failure leaves the
// menu without a number, which is no reason to lose the page.
func (s *Server) menuCounts(ctx context.Context, p *Page) {
	count := func(key, query string, args ...any) int {
		n, _ := s.count.get(key, func() (n int, err error) {
			err = s.App.DB.Read().QueryRowContext(ctx, query, args...).Scan(&n)
			return n, err
		})
		return n
	}
	now := time.Now().In(s.App.Settings.Location())
	p.Soon = count("soon", `SELECT count(*) FROM due_dates WHERE due_on BETWEEN ? AND ?`, now.Format("2006-01-02"), now.AddDate(0, 0, 3).Format("2006-01-02"))
	if p.User.CanEdit() {
		p.Waiting = count("waiting", `SELECT (SELECT count(*) FROM human_queue WHERE state='open')+(SELECT count(*) FROM documents WHERE state='review')`)
	}
	if p.User != nil && p.User.ID != 0 {
		p.Views, _ = s.savedSearches(ctx, p.User.ID, false)
		p.Views = p.Views[:min(len(p.Views), 8)]
	}
}

// render writes a page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p Page) {
	s.renderStatus(w, r, 200, name, p)
}

func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, name string, p Page) {
	t := s.pages[name]
	if t == nil {
		s.fail(w, r, fmt.Errorf("no template %q", name))
		return
	}
	if c, err := r.Cookie("vk_flash"); err == nil && !ahead(r) {
		http.SetCookie(w, &http.Cookie{Name: "vk_flash", Path: "/", MaxAge: -1})
		// A page that answers a form directly says what it has to itself.
		if v, err := url.QueryUnescape(c.Value); err == nil && r.Method != http.MethodPost {
			if e, ok := strings.CutPrefix(v, "!"); ok {
				p.FlashErr = e
			} else {
				p.Flash = v
			}
		}
	}
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, "base", p); err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Speculation-Rules", `"/static/ahead.json?v=`+s.asset["ahead.json"]+`"`)
	w.WriteHeader(status)
	w.Write(b.Bytes())
}

// ahead reports whether a page is fetched before anyone asked for it. Browsers
// that know static/ahead.json do so while the pointer rests on a link, so by
// the click most of the wait is over. It lists only pages that stay the same
// however often they are read; searches are left out, as they are remembered.
func ahead(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Sec-Purpose"), "prefetch") || r.Header.Get("Purpose") == "prefetch"
}

// part writes one named template.
func (s *Server) part(w http.ResponseWriter, r *http.Request, name string, data any) {
	var b bytes.Buffer
	if err := s.parts.ExecuteTemplate(&b, name, data); err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b.Bytes())
}

func (s *Server) json(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) flash(w http.ResponseWriter, msg string, err error) {
	if err != nil {
		msg = "!" + errText(err)
	}
	http.SetCookie(w, &http.Cookie{Name: "vk_flash", Value: url.QueryEscape(model.Trunc(msg, 400)), Path: "/", HttpOnly: true, Secure: s.App.Cfg.Secure(), SameSite: http.SameSiteLaxMode, MaxAge: 60})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	t := err.Error()
	if t == "" {
		return t
	}
	return strings.ToUpper(t[:1]) + t[1:]
}

// done finishes a form post: a message, then back to a page.
func (s *Server) done(w http.ResponseWriter, r *http.Request, to, msg string, err error) {
	s.flash(w, msg, err)
	http.Redirect(w, r, auth.SafeNext(to), http.StatusSeeOther)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, title, text := 500, "Something went wrong", "The error has been logged."
	switch {
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, library.ErrNotFound):
		status, title, text = 404, "Page not found", "It may have been removed, or the address has a mistake in it."
	case errors.Is(err, db.ErrReadOnly), errors.Is(err, db.ErrNotOpen):
		status, title, text = 503, "One moment", "That cannot be done just now. Try again in a little while."
		w.Header().Set("Retry-After", "5")
	default:
		s.Log.Error("request failed", "path", r.URL.Path, "err", err)
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.json(w, status, map[string]string{"error": title})
		return
	}
	p := s.page(r, title, "", map[string]string{"Title": title, "Text": text})
	var b bytes.Buffer
	if t := s.pages["message"]; t == nil || t.ExecuteTemplate(&b, "base", p) != nil {
		http.Error(w, title, status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(b.Bytes())
}

const csp = "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' data: blob:; worker-src 'self' blob:; manifest-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func (s *Server) middleware(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
	}))
	// Machine endpoints authenticate by token, never by cookie.
	for _, p := range []string{"/mcp", "/oauth/token", "/oauth/register", "/oauth/revoke", "/api/agent/"} {
		cop.AddInsecureBypassPattern(p)
	}
	inner := cop.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if s.App.Cfg.Secure() {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/static/") {
			s.static(w, r)
			return
		}
		switch r.URL.Path {
		case "/healthz":
			w.Write([]byte("ok\n"))
			return
		case "/readyz":
			if s.App.DB.Path() == "" {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(string(s.App.Replica.Status().Role) + "\n"))
			return
		}
		if s.App.DB.Path() == "" {
			h.Set("Retry-After", "5")
			http.Error(w, "Starting. Try again in a few seconds.", http.StatusServiceUnavailable)
			return
		}
		if r.ContentLength > 120<<20 {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 120<<20)
		ctx := context.WithValue(r.Context(), userKey, s.Auth.User(r.Context(), r))
		inner.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/static/")
	if _, ok := s.asset[p]; !ok {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("v") == s.asset[p] {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	switch path.Ext(p) {
	case ".mjs", ".js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case ".wasm":
		w.Header().Set("Content-Type", "application/wasm")
	case ".gz":
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if p == "ahead.json" { // the browser takes the rules only under this type
		w.Header().Set("Content-Type", "application/speculationrules+json")
	}
	f, err := staticFS.Open("static/" + p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	b, _ := staticFS.ReadFile("static/" + p)
	http.ServeContent(w, r, p, time.Time{}, bytes.NewReader(b))
}

// reader requires someone who may read.
func (s *Server) reader(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if userOf(r) == nil && !s.App.Settings.Bool("site.public") {
			s.needLogin(w, r)
			return
		}
		f(w, r)
	}
}

// member requires a signed-in account of one's own.
func (s *Server) member(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := userOf(r)
		if u == nil {
			s.needLogin(w, r)
			return
		}
		if u.BreakGlass {
			if r.Method == "GET" && !strings.HasPrefix(r.URL.Path, "/api/") {
				s.done(w, r, "/admin", "", errors.New("the environment admin has no personal library; sign in with a provider for notes and saved searches"))
				return
			}
			http.Error(w, "sign in with a personal account", http.StatusForbidden)
			return
		}
		f(w, r)
	}
}

func (s *Server) editor(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if userOf(r) == nil {
			s.needLogin(w, r)
			return
		}
		if !userOf(r).CanEdit() {
			http.Error(w, "editors only", http.StatusForbidden)
			return
		}
		f(w, r)
	}
}

func (s *Server) admin(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if userOf(r) == nil {
			s.needLogin(w, r)
			return
		}
		if !userOf(r).IsAdmin() {
			http.Error(w, "administrators only", http.StatusForbidden)
			return
		}
		f(w, r)
	}
}

func (s *Server) needLogin(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.Method != "GET" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
}

func (s *Server) audit(r *http.Request, action, detail string) {
	s.Auth.Audit(r.Context(), userOf(r), s.Auth.IP(r), action, detail)
}

func pathID(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return n
}
