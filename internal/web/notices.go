package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/notices"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

const (
	factorCookie = "vk_factor"
	factorLife   = 30 * time.Minute
)

func (s *Server) noticeRoutes() {
	m := s.mux
	m.HandleFunc("GET /notices/verify", s.member(s.factorPage))
	m.HandleFunc("POST /notices/verify", s.member(s.factorCheck))
	m.HandleFunc("GET /notices", s.notice(s.noticeHome))
	m.HandleFunc("GET /notices/clients", s.notice(s.noticeClients))
	m.HandleFunc("GET /notices/clients/{id}", s.notice(s.noticeClient))
	m.HandleFunc("POST /notices/clients/{id}", s.notice(s.saveNoticeClient))
	m.HandleFunc("POST /notices/clients/{id}/add", s.notice(s.addNotice))
	m.HandleFunc("GET /notices/n/{id}", s.notice(s.noticePage))
	m.HandleFunc("POST /notices/n/{id}", s.notice(s.saveNotice))
	m.HandleFunc("POST /notices/n/{id}/files", s.notice(s.addNoticeFile))
	m.HandleFunc("GET /notices/f/{id}", s.notice(s.noticeFile))
	m.HandleFunc("POST /notices/recovery", s.notice(s.newRecovery))
}

// noticesOn reports whether the module may be used at all.
func (s *Server) noticesOn() bool {
	return s.App.Notices != nil && s.App.Settings.Bool("notices.enabled") && !s.App.Settings.Bool("site.public") && s.App.Notices.DB.Path() != ""
}

type factor struct {
	User int64  `json:"u"`
	Ses  string `json:"s"`
	At   int64  `json:"t"`
}

// verified reports whether this session passed the second factor lately.
func (s *Server) verified(r *http.Request, u *auth.User) bool {
	c, err := r.Cookie(factorCookie)
	if err != nil {
		return false
	}
	t, err := s.Auth.Box.Open(c.Value, "factor")
	if err != nil {
		return false
	}
	var f factor
	return json.Unmarshal([]byte(t), &f) == nil && f.User == u.ID && f.Ses == s.Auth.SessionID(r) && time.Since(time.Unix(f.At, 0)) < factorLife
}

func (s *Server) setVerified(w http.ResponseWriter, r *http.Request, u *auth.User) {
	b, _ := json.Marshal(factor{u.ID, s.Auth.SessionID(r), time.Now().Unix()})
	http.SetCookie(w, &http.Cookie{Name: factorCookie, Value: s.Auth.Box.Seal(string(b), "factor"), Path: "/notices", HttpOnly: true, Secure: s.App.Cfg.Secure(), SameSite: http.SameSiteStrictMode, MaxAge: int(factorLife.Seconds())})
}

// notice guards every page of the module: on, signed in, second factor.
func (s *Server) notice(f http.HandlerFunc) http.HandlerFunc {
	return s.member(func(w http.ResponseWriter, r *http.Request) {
		if !s.noticesOn() {
			s.fail(w, r, library.ErrNotFound)
			return
		}
		u := userOf(r)
		if !s.verified(r, u) {
			http.Redirect(w, r, "/notices/verify?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		s.setVerified(w, r, u)
		w.Header().Set("Cache-Control", "no-store")
		f(w, r)
	})
}

func (s *Server) record(r *http.Request, action, detail string, client, notice int64) {
	u := userOf(r)
	s.App.Notices.Record(r.Context(), u.ID, u.Label(), s.Auth.IP(r), action, detail, client, notice)
}

func (s *Server) noticeFail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, notices.ErrNoAccess) || errors.Is(err, notices.ErrNotFound) {
		err = library.ErrNotFound
	}
	s.fail(w, r, err)
}

func (s *Server) factorPage(w http.ResponseWriter, r *http.Request) {
	if !s.noticesOn() {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	u, n := userOf(r), s.App.Notices
	d := map[string]any{"Next": auth.SafeNext(r.URL.Query().Get("next"))}
	if !n.HasFactor(r.Context(), u.ID) {
		e, err := n.Enrol(r.Context(), u.ID, u.Email, s.App.Settings.Get("site.name"))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		d["Secret"], d["QR"] = e.Secret, template.URL("data:image/png;base64,"+base64.StdEncoding.EncodeToString(e.PNG))
	}
	s.render(w, r, "notices_verify", s.page(r, "Second step", "notices", d))
}

func (s *Server) factorCheck(w http.ResponseWriter, r *http.Request) {
	if !s.noticesOn() {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	u, n := userOf(r), s.App.Notices
	next := auth.SafeNext(r.FormValue("next"))
	if !strings.HasPrefix(next, "/notices") {
		next = "/notices"
	}
	back := "/notices/verify?next=" + url.QueryEscape(next)
	if !s.Auth.Allow("factor:"+strconv.FormatInt(u.ID, 10), 6, 5*time.Minute) {
		s.done(w, r, back, "", errors.New("too many attempts; wait a few minutes"))
		return
	}
	first := !n.HasFactor(r.Context(), u.ID)
	ok, err := n.CheckCode(r.Context(), u.ID, r.FormValue("code"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !ok {
		n.Record(r.Context(), u.ID, u.Label(), s.Auth.IP(r), "second step failed", "", 0, 0)
		s.done(w, r, back, "", errors.New("that code is not right, or was already used"))
		return
	}
	s.setVerified(w, r, u)
	n.Record(r.Context(), u.ID, u.Label(), s.Auth.IP(r), "second step passed", "", 0, 0)
	if first {
		s.showRecovery(w, r, next)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) showRecovery(w http.ResponseWriter, r *http.Request, next string) {
	codes, err := s.App.Notices.NewRecovery(r.Context(), userOf(r).ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "notices_verify", s.page(r, "Recovery codes", "notices", map[string]any{"Next": next, "Codes": codes}))
}

func (s *Server) newRecovery(w http.ResponseWriter, r *http.Request) {
	s.record(r, "recovery codes replaced", "", 0, 0)
	s.showRecovery(w, r, "/notices")
}

func (s *Server) noticeHome(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "live"
	}
	if status == "all" {
		status = ""
	}
	ns, err := s.App.Notices.Notices(r.Context(), userOf(r).ID, 0, status)
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	s.record(r, "list viewed", "", 0, 0)
	s.render(w, r, "notices", s.page(r, "Notices", "notices", map[string]any{"Notices": ns, "Status": status, "Statuses": notices.Statuses}))
}

func (s *Server) noticeClients(w http.ResponseWriter, r *http.Request) {
	cs, err := s.App.Notices.Clients(r.Context(), userOf(r).ID, r.URL.Query().Get("archived") != "")
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	s.record(r, "clients viewed", "", 0, 0)
	people, err := s.people(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "notices_clients", s.page(r, "Clients", "notices", map[string]any{"Clients": cs, "People": people, "Me": userOf(r).ID, "C": notices.Client{}, "Archived": r.URL.Query().Get("archived") != ""}))
}

type person struct {
	ID    int64
	Label string
}

func (s *Server) people(ctx context.Context) ([]person, error) {
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id, CASE WHEN name='' THEN email ELSE name END FROM users WHERE disabled=0 ORDER BY 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []person
	for rows.Next() {
		var p person
		if err := rows.Scan(&p.ID, &p.Label); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Server) noticeClient(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	c, err := s.App.Notices.Client(ctx, u.ID, pathID(r, "id"))
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	ns, err := s.App.Notices.Notices(ctx, u.ID, c.ID, "")
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	ev, err := s.App.Notices.Events(ctx, u.ID, c.ID, 100)
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	people, err := s.people(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.record(r, "client viewed", "", c.ID, 0)
	on := map[int64]bool{}
	for _, x := range c.Staff {
		on[x] = true
	}
	s.render(w, r, "notices_client", s.page(r, c.Name, "notices", map[string]any{"C": c, "Notices": ns, "Events": ev, "People": people, "On": on, "Me": u.ID, "Kinds": notices.Kinds}))
}

func (s *Server) saveNoticeClient(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	id := pathID(r, "id") // 0 makes a new one
	c := notices.Client{ID: id, Name: r.FormValue("name"), GSTIN: r.FormValue("gstin"), PAN: r.FormValue("pan"), Email: strings.TrimSpace(r.FormValue("email")), Phone: model.Clean(r.FormValue("phone")), Note: model.Trunc(r.FormValue("note"), 2000), Consent: model.ParseDate(r.FormValue("consent")), Archived: r.FormValue("archived") != ""}
	var staff []int64
	for _, v := range r.Form["staff"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			staff = append(staff, n)
		}
	}
	nid, err := s.App.Notices.SaveClient(r.Context(), userOf(r).ID, c, staff)
	if errors.Is(err, notices.ErrNoAccess) {
		s.noticeFail(w, r, err)
		return
	}
	if err != nil {
		to := "/notices/clients"
		if id != 0 {
			to = fmt.Sprintf("/notices/clients/%d", id)
		}
		s.done(w, r, to, "", err)
		return
	}
	s.record(r, "client saved", "", nid, 0)
	s.done(w, r, fmt.Sprintf("/notices/clients/%d", nid), "Saved.", nil)
}

// formFile reads an upload, or returns nothing when none was sent.
func formFile(r *http.Request) (body []byte, name, mime string, err error) {
	f, h, err := r.FormFile("file")
	if errors.Is(err, http.ErrMissingFile) {
		return nil, "", "", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	defer f.Close()
	if body, err = io.ReadAll(io.LimitReader(f, 60<<20+1)); err != nil {
		return nil, "", "", err
	}
	if len(body) > 60<<20 {
		return nil, "", "", errors.New("the file is larger than 60 MB")
	}
	m, err := sources.Sniff(body, h.Header.Get("Content-Type"), h.Filename)
	if err != nil {
		// Images are fine here; anything else that is unknown is not.
		if t := http.DetectContentType(body); strings.HasPrefix(t, "image/png") || strings.HasPrefix(t, "image/jpeg") {
			return body, h.Filename, t, nil
		}
		return nil, "", "", errors.New("choose a PDF, Word or image file")
	}
	if m == "text/html" {
		return nil, "", "", errors.New("choose a PDF, Word or image file")
	}
	return body, h.Filename, m, nil
}

func (s *Server) addNotice(w http.ResponseWriter, r *http.Request) {
	ctx, u, cid := r.Context(), userOf(r), pathID(r, "id")
	back := fmt.Sprintf("/notices/clients/%d", cid)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.done(w, r, back, "", errors.New("the file is too large"))
		return
	}
	defer r.MultipartForm.RemoveAll()
	if _, err := s.App.Notices.Client(ctx, u.ID, cid); err != nil {
		s.noticeFail(w, r, err)
		return
	}
	body, name, mime, err := formFile(r)
	if err != nil {
		s.done(w, r, back, "", err)
		return
	}
	var n notices.Notice
	var text string
	if body != nil {
		text = s.App.Notices.ReadText(ctx, body, mime)
		n = notices.Parse(text)
	}
	if t := model.Clean(r.FormValue("title")); t != "" {
		n.Title = t
	}
	if n.Kind == "" {
		n.Kind = "other"
	}
	n.ClientID, n.Status = cid, "open"
	id, err := s.App.Notices.SaveNotice(ctx, u.ID, n)
	if err == nil && body != nil {
		err = s.App.Notices.AddFile(ctx, u.ID, id, "notice", name, mime, body, text)
	}
	if err != nil {
		s.done(w, r, back, "", err)
		return
	}
	s.record(r, "notice added", "", cid, id)
	s.done(w, r, fmt.Sprintf("/notices/n/%d", id), "Added. Check what was read from the file.", nil)
}

type lawLink struct{ Text, URL string }

// lawLinks turns "section 16(2), rule 36" into links to the law pages.
func lawLinks(law, list string) []lawLink {
	act, rules := "", ""
	switch law {
	case "gst":
		act, rules = "cgst-act", "cgst-rules"
	case "income-tax":
		act, rules = "income-tax-act-1961", "income-tax-rules"
	case "company":
		act = "companies-act-2013"
	case "customs":
		act = "customs-act-1962"
	}
	var out []lawLink
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		l := lawLink{Text: p}
		q := p
		if num, key, ok := strings.Cut(p, "@"); ok {
			// The reference reader writes number@act.
			if a, ok := library.ActByKey(key); ok {
				l.Text = lawWord(a.Kind) + " " + num + ", " + a.Short
				num, _, _ = strings.Cut(num, "(")
				l.URL = "/acts/" + a.Key + "/" + url.PathEscape(strings.ToUpper(num))
				out = append(out, l)
				continue
			}
			q = num
		}
		k := act
		if strings.HasPrefix(strings.ToLower(p), "rule") {
			k = rules
		}
		num, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(q), "section"), "rule")), "(")
		if k != "" && num != "" {
			if a, ok := library.ActByKey(k); ok {
				if p[0] >= '0' && p[0] <= '9' {
					l.Text = lawWord(a.Kind) + " " + p
				}
				l.Text += ", " + a.Short
			}
			l.URL = "/acts/" + k + "/" + url.PathEscape(strings.ToUpper(num))
		} else {
			l.URL = "/search?q=" + url.QueryEscape(p)
		}
		out = append(out, l)
	}
	return out
}

func (s *Server) noticePage(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	n, c, err := s.App.Notices.Notice(ctx, u.ID, pathID(r, "id"))
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	fs, err := s.App.Notices.Files(ctx, u.ID, n.ID)
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	s.record(r, "notice viewed", "", c.ID, n.ID)
	s.render(w, r, "notices_notice", s.page(r, n.Title, "notices", map[string]any{"N": n, "C": c, "Files": fs, "Kinds": notices.Kinds, "Statuses": notices.Statuses, "Roles": notices.Roles, "Links": lawLinks(n.Law, n.Sections)}))
}

func (s *Server) saveNotice(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	n, c, err := s.App.Notices.Notice(ctx, u.ID, pathID(r, "id"))
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	f := func(k string, max int) string { return model.Trunc(strings.TrimSpace(r.FormValue(k)), max) }
	n.Title, n.Kind, n.Law, n.Status = f("title", 300), f("kind", 30), f("law", 30), f("status", 20)
	n.IssuedOn, n.DueOn, n.Hearing, n.RepliedOn = model.ParseDate(f("issued", 20)), model.ParseDate(f("due", 20)), f("hearing", 100), model.ParseDate(f("replied", 20))
	n.Reference, n.Sections, n.Period, n.Demand, n.Officer, n.ARN, n.Notes = f("reference", 100), readSections(f("sections", 500)), f("period", 60), f("demand", 60), f("officer", 200), f("arn", 100), f("notes", 20000)
	if n.RepliedOn != "" && n.Status == "open" {
		n.Status = "replied"
	}
	_, err = s.App.Notices.SaveNotice(ctx, u.ID, n)
	s.record(r, "notice saved", "", c.ID, n.ID)
	s.done(w, r, fmt.Sprintf("/notices/n/%d", n.ID), "Saved.", err)
}

func (s *Server) addNoticeFile(w http.ResponseWriter, r *http.Request) {
	ctx, u, id := r.Context(), userOf(r), pathID(r, "id")
	back := fmt.Sprintf("/notices/n/%d", id)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.done(w, r, back, "", errors.New("the file is too large"))
		return
	}
	defer r.MultipartForm.RemoveAll()
	n, c, err := s.App.Notices.Notice(ctx, u.ID, id)
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	body, name, mime, err := formFile(r)
	if err == nil && body == nil {
		err = errors.New("choose a file")
	}
	if err == nil {
		err = s.App.Notices.AddFile(ctx, u.ID, n.ID, r.FormValue("role"), name, mime, body, s.App.Notices.ReadText(ctx, body, mime))
	}
	s.record(r, "file added", r.FormValue("role"), c.ID, n.ID)
	s.done(w, r, back, "Added.", err)
}

func (s *Server) noticeFile(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), userOf(r)
	f, body, err := s.App.Notices.OpenFile(ctx, u.ID, pathID(r, "id"))
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	n, c, err := s.App.Notices.Notice(ctx, u.ID, f.NoticeID)
	if err != nil {
		s.noticeFail(w, r, err)
		return
	}
	s.record(r, "file downloaded", strconv.FormatInt(f.ID, 10), c.ID, n.ID)
	w.Header().Set("Content-Type", f.Mime)
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(f.Name))
	w.Write(body)
}
