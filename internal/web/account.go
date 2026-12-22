package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/search"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

func bg(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func judgmentOf(court, bench, number string) *sources.Judgment {
	return &sources.Judgment{Court: court, Bench: model.Clean(bench), CaseNumber: number}
}

func (s *Server) accountRoutes() {
	m := s.mux
	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("POST /login", s.loginBreakGlass)
	m.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		s.Auth.Logout(r.Context(), w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
	m.HandleFunc("GET /auth/{id}/start", s.authStart)
	m.HandleFunc("GET /auth/{id}/callback", s.authCallback)
	m.HandleFunc("GET /account", s.member(s.account))
	m.HandleFunc("POST /account", s.member(s.saveAccount))
	m.HandleFunc("POST /account/link/{id}", s.member(s.linkProvider))
	m.HandleFunc("POST /account/unlink/{id}", s.member(s.unlinkProvider))
	m.HandleFunc("POST /account/sessions/end", s.member(s.endSessions))
	m.HandleFunc("POST /account/tokens", s.member(s.newToken))
	m.HandleFunc("POST /account/tokens/{id}/revoke", s.member(s.revokeToken))
	m.HandleFunc("POST /account/grants/{id}/revoke", s.member(s.revokeGrant))
	m.HandleFunc("POST /account/feed", s.member(s.newFeedToken))
	m.HandleFunc("GET /saved", s.member(s.saved))
	m.HandleFunc("POST /saved", s.member(s.saveSearch))
	m.HandleFunc("POST /saved/{id}", s.member(s.updateSearch))
	m.HandleFunc("POST /d/{id}/bookmark", s.member(s.bookmark))
	m.HandleFunc("POST /d/{id}/notes", s.member(s.addNote))
	m.HandleFunc("POST /notes/{id}", s.member(s.editNote))
	m.HandleFunc("GET /feeds/{name}", s.feed)
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := auth.SafeNext(r.URL.Query().Get("next"))
	if userOf(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	ps, err := s.Auth.Providers(r.Context(), true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "login", s.page(r, "Sign in", "login", map[string]any{"Providers": ps, "Next": next, "BreakGlass": s.App.Cfg.AdminUsername != "", "Open": len(ps) == 0 || r.URL.Query().Get("admin") != ""}))
}

func (s *Server) loginBreakGlass(w http.ResponseWriter, r *http.Request) {
	ip := s.Auth.IP(r)
	next := auth.SafeNext(r.FormValue("next"))
	back := "/login?admin=1&next=" + url.QueryEscape(next)
	if !s.Auth.Allow("login:"+ip, 8, 15*time.Minute) || !s.Auth.Allow("login-all", 60, 15*time.Minute) {
		s.done(w, r, back, "", errors.New("too many attempts; wait a few minutes"))
		return
	}
	if !s.Auth.CheckBreakGlass(r.FormValue("username"), r.FormValue("password")) {
		s.Auth.Audit(r.Context(), nil, ip, "environment admin sign-in failed", r.FormValue("username"))
		s.done(w, r, back, "", errors.New("wrong user name or password"))
		return
	}
	if err := s.Auth.Login(r.Context(), w, r, 0); err != nil {
		s.fail(w, r, err)
		return
	}
	s.Auth.Audit(r.Context(), &auth.User{Name: s.App.Cfg.AdminUsername, BreakGlass: true}, ip, "environment admin signed in", "")
	if next == "/" {
		next = "/admin"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) authStart(w http.ResponseWriter, r *http.Request) {
	p, err := s.Auth.Provider(r.Context(), pathID(r, "id"))
	if err != nil || !p.Enabled {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	if !s.Auth.Allow("start:"+s.Auth.IP(r), 30, 5*time.Minute) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	if err := s.Auth.Begin(w, r, p, auth.SafeNext(r.URL.Query().Get("next")), 0, false); err != nil {
		s.done(w, r, "/login", "", err)
	}
}

func (s *Server) authCallback(w http.ResponseWriter, r *http.Request) {
	ip := s.Auth.IP(r)
	if !s.Auth.Allow("callback:"+ip, 30, 5*time.Minute) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	res, err := s.Auth.Finish(w, r, pathID(r, "id"))
	if err != nil {
		s.Log.Warn("sign-in failed", "err", err)
		to := "/login"
		if userOf(r).IsAdmin() {
			to = "/admin/login"
		}
		s.done(w, r, to, "", err)
		return
	}
	ctx := r.Context()
	switch {
	case res.Test:
		if !userOf(r).IsAdmin() {
			s.done(w, r, "/login", "", errors.New("sign in as an administrator to test a provider"))
			return
		}
		s.audit(r, "sign-in provider tested", res.Provider.Name)
		s.done(w, r, "/admin/login", fmt.Sprintf("%s works. It says: %s, %s (ID %s, email confirmed: %v). No account was made.", res.Provider.Name, res.Profile.Name, res.Profile.Email, res.Profile.Subject, res.Profile.EmailVerified), nil)
		return
	case res.Link != 0:
		u := userOf(r)
		if u == nil || u.ID != res.Link {
			s.done(w, r, "/account", "", errors.New("sign in again before linking"))
			return
		}
		err := s.Auth.Link(ctx, u.ID, res.Provider, res.Profile)
		s.audit(r, "sign-in linked", res.Provider.Name)
		s.done(w, r, "/account", "Linked.", err)
		return
	}
	id, err := s.Auth.Accept(ctx, res.Provider, res.Profile)
	if err != nil {
		s.Auth.Audit(ctx, nil, ip, "sign-in refused", res.Provider.Name+" "+res.Profile.Email+": "+err.Error())
		s.done(w, r, "/login", "", err)
		return
	}
	if err := s.Auth.Login(ctx, w, r, id); err != nil {
		s.fail(w, r, err)
		return
	}
	s.Auth.Audit(ctx, &auth.User{Email: res.Profile.Email}, ip, "signed in", res.Provider.Name)
	http.Redirect(w, r, auth.SafeNext(res.Next), http.StatusSeeOther)
}

type sessionRow struct {
	IP, Agent     string
	Created, Seen time.Time
	Current       bool
}
type tokenRow struct {
	ID            int64
	Name, Scope   string
	Created, Used time.Time
	Calls         int
}
type grantRow struct {
	ID                    int64
	Client, Scope, User   string
	ClientID, Kind        string
	Created, Used, Revoke time.Time
	Calls                 int
}

func unix(n sql.NullInt64) time.Time {
	if !n.Valid || n.Int64 == 0 {
		return time.Time{}
	}
	return time.Unix(n.Int64, 0)
}

func (s *Server) account(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	type link struct {
		Provider auth.Provider
		Email    string
		On       bool
	}
	ps, err := s.Auth.Providers(ctx, true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var links []link
	for _, p := range ps {
		l := link{Provider: p}
		l.On = s.App.DB.Read().QueryRowContext(ctx, `SELECT email FROM identities WHERE provider=? AND user_id=?`, p.ID, u.ID).Scan(&l.Email) == nil
		links = append(links, l)
	}
	var sess []sessionRow
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT ip,agent,created_at,last_seen FROM sessions WHERE user_id=? AND expires_at>? ORDER BY last_seen DESC`, u.ID, time.Now().Unix())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var x sessionRow
		var a, b int64
		rows.Scan(&x.IP, &x.Agent, &a, &b)
		x.Created, x.Seen = time.Unix(a, 0), time.Unix(b, 0)
		sess = append(sess, x)
	}
	rows.Close()
	var toks []tokenRow
	rows, err = s.App.DB.Read().QueryContext(ctx, `SELECT id,name,scope,created_at,last_used,calls FROM api_tokens WHERE user_id=? ORDER BY id DESC`, u.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var x tokenRow
		var a int64
		var b sql.NullInt64
		rows.Scan(&x.ID, &x.Name, &x.Scope, &a, &b, &x.Calls)
		x.Created, x.Used = time.Unix(a, 0), unix(b)
		toks = append(toks, x)
	}
	rows.Close()
	grants, err := s.grants(ctx, u.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var newTok string
	if c, err := r.Cookie("vk_newtoken"); err == nil {
		newTok, _ = s.Auth.Box.Open(c.Value, "newtoken")
		http.SetCookie(w, &http.Cookie{Name: "vk_newtoken", Path: "/account", MaxAge: -1})
	}
	s.render(w, r, "account", s.page(r, "Account", "account", map[string]any{"Links": links, "Sessions": sess, "Tokens": toks, "Grants": grants, "NewToken": newTok,
		"MCP": s.App.Cfg.BaseURL + "/mcp", "MCPOn": s.App.Settings.Bool("mcp.enabled"), "TokensOn": s.App.Settings.Bool("mcp.tokens"), "Feed": s.App.Cfg.BaseURL + "/feeds/new.xml?key=" + u.FeedToken}))
}

func (s *Server) grants(ctx context.Context, user int64) ([]grantRow, error) {
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT g.id,c.name,c.id,c.kind,g.scope,u.email,g.created_at,g.last_used,g.revoked_at,g.calls FROM oauth_grants g JOIN oauth_clients c ON c.id=g.client_id JOIN users u ON u.id=g.user_id
		WHERE g.revoked_at IS NULL AND (?=0 OR g.user_id=?) AND EXISTS(SELECT 1 FROM oauth_tokens t WHERE t.grant_id=g.id) ORDER BY g.id DESC LIMIT 200`, user, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []grantRow
	for rows.Next() {
		var g grantRow
		var a int64
		var b, c sql.NullInt64
		if err := rows.Scan(&g.ID, &g.Client, &g.ClientID, &g.Kind, &g.Scope, &g.User, &a, &b, &c, &g.Calls); err != nil {
			return nil, err
		}
		g.Created, g.Used, g.Revoke = time.Unix(a, 0), unix(b), unix(c)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Server) saveAccount(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	name := model.Trunc(model.Clean(r.FormValue("name")), 120)
	err := s.App.DB.ExecUrgent(r.Context(), `UPDATE users SET name=? WHERE id=?`, name, u.ID)
	s.done(w, r, "/account", "Saved.", err)
}

func (s *Server) linkProvider(w http.ResponseWriter, r *http.Request) {
	p, err := s.Auth.Provider(r.Context(), pathID(r, "id"))
	if err != nil || !p.Enabled {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	if err := s.Auth.Begin(w, r, p, "/account", userOf(r).ID, false); err != nil {
		s.done(w, r, "/account", "", err)
	}
}

func (s *Server) unlinkProvider(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	err := s.App.DB.WriteUrgent(r.Context(), func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(r.Context(), `SELECT count(*) FROM identities WHERE user_id=?`, u.ID).Scan(&n); err != nil {
			return err
		}
		if n < 2 {
			return errors.New("this is your only way to sign in")
		}
		_, err := tx.ExecContext(r.Context(), `DELETE FROM identities WHERE user_id=? AND provider=?`, u.ID, pathID(r, "id"))
		return err
	})
	s.done(w, r, "/account", "Unlinked.", err)
}

func (s *Server) endSessions(w http.ResponseWriter, r *http.Request) {
	err := s.App.DB.ExecUrgent(r.Context(), `DELETE FROM sessions WHERE user_id=?`, userOf(r).ID)
	if err == nil {
		err = s.Auth.Login(r.Context(), w, r, userOf(r).ID)
	}
	s.done(w, r, "/account", "Signed out everywhere else.", err)
}

func (s *Server) newToken(w http.ResponseWriter, r *http.Request) {
	if !s.App.Settings.Bool("mcp.tokens") {
		s.done(w, r, "/account", "", errors.New("personal tokens are turned off"))
		return
	}
	u := userOf(r)
	name := model.Trunc(model.Clean(r.FormValue("name")), 60)
	if name == "" {
		name = "Token"
	}
	scope := "library:read"
	if r.FormValue("notes") != "" {
		scope += " notes:read"
	}
	t := "vkp_" + secret.Token(30)
	err := s.App.DB.ExecUrgent(r.Context(), `INSERT INTO api_tokens(user_id,name,token_hash,scope,created_at) VALUES(?,?,?,?,?)`, u.ID, name, secret.Hash(t), scope, time.Now().Unix())
	if err == nil {
		// Shown once, on the next page only.
		http.SetCookie(w, &http.Cookie{Name: "vk_newtoken", Value: s.Auth.Box.Seal(t, "newtoken"), Path: "/account", HttpOnly: true, Secure: s.App.Cfg.Secure(), SameSite: http.SameSiteStrictMode, MaxAge: 120})
	}
	s.audit(r, "personal token made", name)
	s.done(w, r, "/account#apps", "", err)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	err := s.App.DB.ExecUrgent(r.Context(), `DELETE FROM api_tokens WHERE id=? AND user_id=?`, pathID(r, "id"), userOf(r).ID)
	s.done(w, r, "/account#apps", "Token removed.", err)
}

func (s *Server) revokeGrant(w http.ResponseWriter, r *http.Request) {
	err := s.App.DB.ExecUrgent(r.Context(), `UPDATE oauth_grants SET revoked_at=? WHERE id=? AND user_id=?`, time.Now().Unix(), pathID(r, "id"), userOf(r).ID)
	s.done(w, r, "/account#apps", "Disconnected.", err)
}

func (s *Server) newFeedToken(w http.ResponseWriter, r *http.Request) {
	err := s.App.DB.ExecUrgent(r.Context(), `UPDATE users SET feed_token=? WHERE id=?`, secret.Token(18), userOf(r).ID)
	s.done(w, r, "/account", "New feed address made. The old one no longer works.", err)
}

type savedSearch struct {
	ID      int64
	Name    string
	Query   string
	Email   bool
	Webhook string
	URL     string
	Feed    string
	New     int
	Docs    []library.Document
}

// searchURL turns a stored query string back into a link.
func searchURL(q string) string { return "/search?" + q }

func (s *Server) savedSearches(ctx context.Context, user int64, recent bool) ([]savedSearch, error) {
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id,name,query,email,webhook FROM saved_searches WHERE user_id=? ORDER BY name`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []savedSearch
	for rows.Next() {
		var x savedSearch
		if err := rows.Scan(&x.ID, &x.Name, &x.Query, &x.Email, &x.Webhook); err != nil {
			return nil, err
		}
		x.URL = searchURL(x.Query)
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if recent {
		syn := s.App.Lib.Synonyms(ctx)
		for i := range out {
			v, _ := url.ParseQuery(out[i].Query)
			q := search.FromValues(v)
			q.Sort, q.PerPage, q.Strict, q.Brief = "newest", 4, true, true
			res, err := s.App.Index.Search(ctx, q, syn)
			if err != nil {
				continue
			}
			for _, h := range res.Hits {
				out[i].Docs = append(out[i].Docs, h.Doc)
			}
		}
	}
	return out, nil
}

func (s *Server) saved(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	ss, err := s.savedSearches(ctx, u.ID, false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for i := range ss {
		ss[i].Feed = fmt.Sprintf("%s/feeds/saved.xml?id=%d&key=%s", s.App.Cfg.BaseURL, ss[i].ID, u.FeedToken)
	}
	marks, err := s.App.Lib.Query(ctx, `d.hidden=0 AND d.id IN (SELECT document_id FROM bookmarks WHERE user_id=?)`, `d.date DESC`, 300, 0, u.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type noted struct {
		note
		Doc library.Document
	}
	var notes []noted
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id,document_id,page,quote,body,colour,updated_at FROM notes WHERE user_id=? ORDER BY updated_at DESC LIMIT 200`, u.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var n noted
		var at int64
		rows.Scan(&n.ID, &n.DocID, &n.Page, &n.Quote, &n.Body, &n.Colour, &at)
		n.At = time.Unix(at, 0)
		notes = append(notes, n)
	}
	rows.Close()
	for i := range notes {
		notes[i].Doc, _ = s.App.Lib.Get(ctx, notes[i].DocID)
	}
	s.render(w, r, "saved", s.page(r, "Saved", "saved", map[string]any{"Searches": ss, "Marks": marks, "Notes": notes, "Mail": s.App.Settings.Get("smtp.host") != ""}))
}

func (s *Server) saveSearch(w http.ResponseWriter, r *http.Request) {
	v, err := url.ParseQuery(r.FormValue("query"))
	if err != nil || len(r.FormValue("query")) > 2000 {
		s.done(w, r, "/search", "", errors.New("that search cannot be saved"))
		return
	}
	v.Del("page")
	name := model.Trunc(model.Clean(r.FormValue("name")), 120)
	if name == "" {
		name = v.Get("q")
	}
	if name == "" {
		name = "Saved search"
	}
	var maxID int64
	s.App.DB.Read().QueryRowContext(r.Context(), `SELECT coalesce(max(id),0) FROM documents`).Scan(&maxID)
	err = s.App.DB.ExecUrgent(r.Context(), `INSERT INTO saved_searches(user_id,name,query,email,last_doc,created_at) VALUES(?,?,?,?,?,?)`, userOf(r).ID, name, v.Encode(), r.FormValue("email") != "", maxID, time.Now().Unix())
	s.done(w, r, "/saved", "Saved.", err)
}

func (s *Server) updateSearch(w http.ResponseWriter, r *http.Request) {
	id, u := pathID(r, "id"), userOf(r)
	if r.FormValue("action") == "delete" {
		err := s.App.DB.ExecUrgent(r.Context(), `DELETE FROM saved_searches WHERE id=? AND user_id=?`, id, u.ID)
		s.done(w, r, "/saved", "Removed.", err)
		return
	}
	hook := strings.TrimSpace(r.FormValue("webhook"))
	if hook != "" && !strings.HasPrefix(hook, "https://") {
		s.done(w, r, "/saved", "", errors.New("a webhook address must start with https://"))
		return
	}
	err := s.App.DB.ExecUrgent(r.Context(), `UPDATE saved_searches SET name=?, email=?, webhook=? WHERE id=? AND user_id=?`, model.Trunc(model.Clean(r.FormValue("name")), 120), r.FormValue("email") != "", hook, id, u.ID)
	s.done(w, r, "/saved", "Saved.", err)
}

func (s *Server) bookmark(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadDoc(w, r)
	if !ok {
		return
	}
	u := userOf(r)
	on := false
	err := s.App.DB.WriteUrgent(r.Context(), func(tx *sql.Tx) error {
		res, err := tx.ExecContext(r.Context(), `DELETE FROM bookmarks WHERE user_id=? AND document_id=?`, u.ID, d.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		on = true
		_, err = tx.ExecContext(r.Context(), `INSERT INTO bookmarks VALUES(?,?,?)`, u.ID, d.ID, time.Now().Unix())
		return err
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if r.Header.Get("X-Part") == "" {
		http.Redirect(w, r, d.URL(), http.StatusSeeOther)
		return
	}
	s.part(w, r, "bookmark", map[string]any{"ID": d.ID, "On": on})
}

type note struct {
	ID, DocID int64
	Page      int
	Quote     string
	Body      string
	Colour    string
	At        time.Time
}

func (s *Server) notes(ctx context.Context, user, doc int64) ([]note, error) {
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id,document_id,page,quote,body,colour,updated_at FROM notes WHERE user_id=? AND document_id=? ORDER BY page, id`, user, doc)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []note
	for rows.Next() {
		var n note
		var at int64
		if err := rows.Scan(&n.ID, &n.DocID, &n.Page, &n.Quote, &n.Body, &n.Colour, &at); err != nil {
			return nil, err
		}
		n.At = time.Unix(at, 0)
		out = append(out, n)
	}
	return out, rows.Err()
}

var colours = map[string]bool{"yellow": true, "green": true, "blue": true, "pink": true}

func (s *Server) addNote(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadDoc(w, r)
	if !ok {
		return
	}
	u := userOf(r)
	page, _ := strconv.Atoi(r.FormValue("page"))
	quote := model.Trunc(model.Clean(r.FormValue("quote")), 4000)
	body := model.Trunc(strings.TrimSpace(r.FormValue("body")), 20000)
	col := r.FormValue("colour")
	if !colours[col] {
		col = "yellow"
	}
	if quote == "" && body == "" {
		http.Error(w, "nothing to save", http.StatusBadRequest)
		return
	}
	now := time.Now().Unix()
	err := s.App.DB.ExecUrgent(r.Context(), `INSERT INTO notes(user_id,document_id,page,quote,body,colour,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, u.ID, d.ID, page, quote, body, col, now, now)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.notesPart(w, r, d)
}

// notesPart answers the page's script with the notes alone, and a plain form
// with the document.
func (s *Server) notesPart(w http.ResponseWriter, r *http.Request, d library.Document) {
	if r.Header.Get("X-Part") == "" {
		http.Redirect(w, r, d.URL(), http.StatusSeeOther)
		return
	}
	ns, err := s.notes(r.Context(), userOf(r).ID, d.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.part(w, r, "notes", map[string]any{"Doc": d, "Notes": ns})
}

func (s *Server) editNote(w http.ResponseWriter, r *http.Request) {
	u, id := userOf(r), pathID(r, "id")
	var doc int64
	err := s.App.DB.Read().QueryRowContext(r.Context(), `SELECT document_id FROM notes WHERE id=? AND user_id=?`, id, u.ID).Scan(&doc)
	if err != nil {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	if r.FormValue("action") == "delete" {
		err = s.App.DB.ExecUrgent(r.Context(), `DELETE FROM notes WHERE id=? AND user_id=?`, id, u.ID)
	} else {
		err = s.App.DB.ExecUrgent(r.Context(), `UPDATE notes SET body=?, updated_at=? WHERE id=? AND user_id=?`, model.Trunc(strings.TrimSpace(r.FormValue("body")), 20000), time.Now().Unix(), id, u.ID)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.App.Lib.Get(r.Context(), doc)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.notesPart(w, r, d)
}

// feed serves RSS. The key in the address stands in for a session, because
// feed readers cannot sign in.
func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var user *auth.User
	if k := r.URL.Query().Get("key"); k != "" && len(k) < 100 {
		var id int64
		if s.App.DB.Read().QueryRowContext(ctx, `SELECT id FROM users WHERE feed_token=? AND feed_token<>''`, k).Scan(&id) == nil {
			user, _ = s.Auth.ByID(ctx, id)
		}
	}
	if user == nil && !s.App.Settings.Bool("site.public") {
		http.Error(w, "this feed address is not valid", http.StatusUnauthorized)
		return
	}
	title, link := s.App.Settings.Get("site.name"), s.App.Cfg.BaseURL+"/"
	var docs []library.Document
	var err error
	switch r.PathValue("name") {
	case "new.xml":
		law := r.URL.Query().Get("law")
		if law != "" {
			title += ": " + model.LawName(law)
			link += "laws/" + url.PathEscape(law)
		}
		docs, err = s.App.Lib.Query(ctx, `d.hidden=0 AND d.state NOT IN ('skipped','listed','fetching') AND (?='' OR d.law=?)`, `d.created_at DESC, d.id DESC`, 60, 0, law, law)
	case "saved.xml":
		if user == nil {
			http.Error(w, "this feed address is not valid", http.StatusUnauthorized)
			return
		}
		var name, q string
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if s.App.DB.Read().QueryRowContext(ctx, `SELECT name,query FROM saved_searches WHERE id=? AND user_id=?`, id, user.ID).Scan(&name, &q) != nil {
			s.fail(w, r, library.ErrNotFound)
			return
		}
		title += ": " + name
		link = s.App.Cfg.BaseURL + searchURL(q)
		v, _ := url.ParseQuery(q)
		sq := search.FromValues(v)
		sq.Sort, sq.PerPage, sq.Page, sq.Strict, sq.Brief = "newest", 50, 1, true, true
		var res search.Result
		res, err = s.App.Index.Search(ctx, sq, s.App.Lib.Synonyms(ctx))
		for _, h := range res.Hits {
			docs = append(docs, h.Doc)
		}
	default:
		s.fail(w, r, library.ErrNotFound)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeRSS(w, s.App.Cfg.BaseURL, title, link, docs)
}

var _ = json.Marshal
