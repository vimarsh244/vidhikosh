// Package alerts tells people about new documents that match their saved
// searches: a daily email and a webhook. RSS is served by the web package.
package alerts

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/search"
	"github.com/vimarsh244/vidhikosh/internal/settings"
)

// Service sends alerts.
type Service struct {
	DB       *db.DB
	Settings *settings.Settings
	Index    *search.Index
	Lib      *library.Library
	Base     string
	Log      *slog.Logger
	// Hook posts webhooks; tests replace it.
	Hook *http.Client
	// Now is the clock.
	Now func() time.Time
	// Send delivers one message; tests replace it.
	Send func(ctx context.Context, to string, msg []byte) error
}

// New builds the service.
func New(d *db.DB, s *settings.Settings, x *search.Index, l *library.Library, base string, log *slog.Logger) *Service {
	a := &Service{DB: d, Settings: s, Index: x, Lib: l, Base: base, Log: log, Now: time.Now,
		Hook: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: httpx.SafeDialer().DialContext, TLSHandshakeTimeout: 5 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	a.Send = a.smtp
	return a
}

// Run works until ctx ends. Only the writer runs it.
func (a *Service) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := a.Webhooks(ctx); err != nil && ctx.Err() == nil {
			a.Log.Error("webhook alerts", "err", err)
		}
		if err := a.Digest(ctx); err != nil && ctx.Err() == nil {
			a.Log.Error("email alerts", "err", err)
		}
	}
}

type saved struct {
	id, user    int64
	name, query string
	hook        string
	created     int64
	email       string
}

func (a *Service) saved(ctx context.Context, where string) ([]saved, error) {
	rows, err := a.DB.Read().QueryContext(ctx, `SELECT s.id,s.user_id,s.name,s.query,s.webhook,s.created_at,u.email FROM saved_searches s JOIN users u ON u.id=s.user_id WHERE u.disabled=0 AND `+where+` ORDER BY s.user_id, s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []saved
	for rows.Next() {
		var s saved
		if err := rows.Scan(&s.id, &s.user, &s.name, &s.query, &s.hook, &s.created, &s.email); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

const (
	window = 7 * 24 * time.Hour
	// Backfill adds old documents, which are not news.
	fresh = 45 * 24 * time.Hour
	most  = 25
)

// news finds what a search has matched lately and has not been told.
func (a *Service) news(ctx context.Context, s saved, channel string, syn map[string][]string) ([]library.Document, error) {
	v, err := url.ParseQuery(s.query)
	if err != nil {
		return nil, nil
	}
	now := a.Now()
	q := search.FromValues(v)
	q.Sort, q.Page, q.PerPage, q.Strict, q.Brief = "newest", 1, 200, true, true
	q.Since = max(s.created, now.Add(-window).Unix())
	if from := now.Add(-fresh).Format("2006-01-02"); q.Filters.From < from {
		q.Filters.From = from
	}
	res, err := a.Index.Search(ctx, q, syn)
	if err != nil {
		return nil, err
	}
	var out []library.Document
	for _, h := range res.Hits {
		switch h.Doc.State {
		case "listed", "fetching", "skipped":
			continue
		}
		var n int
		if err := a.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM alerts_sent WHERE saved_search_id=? AND document_id=? AND channel=?`, s.id, h.Doc.ID, channel).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			if out = append(out, h.Doc); len(out) == most {
				break
			}
		}
	}
	return out, nil
}

func (a *Service) sent(ctx context.Context, channel string, m map[int64][]library.Document) error {
	return a.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		for id, docs := range m {
			for _, d := range docs {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO alerts_sent(saved_search_id,document_id,channel,at) VALUES(?,?,?,?)`, id, d.ID, channel, a.Now().Unix()); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Webhooks posts new matches as JSON.
func (a *Service) Webhooks(ctx context.Context) error {
	ss, err := a.saved(ctx, `s.webhook<>''`)
	if err != nil || len(ss) == 0 {
		return err
	}
	syn := a.Lib.Synonyms(ctx)
	var errs []error
	for _, s := range ss {
		docs, err := a.news(ctx, s, "webhook", syn)
		if err != nil {
			return err
		}
		if len(docs) == 0 {
			continue
		}
		type item struct {
			ID     int64  `json:"id"`
			Title  string `json:"title"`
			Number string `json:"number"`
			Kind   string `json:"kind"`
			Law    string `json:"law"`
			Date   string `json:"date"`
			URL    string `json:"url"`
		}
		var items []item
		var lines []string
		for _, d := range docs {
			items = append(items, item{d.ID, d.Title, d.Number, d.Kind, d.Law, d.Date, a.Base + d.URL()})
			lines = append(lines, d.Title+" "+a.Base+d.URL())
		}
		// "text" and "content" make the same body readable by Slack,
		// Mattermost and Discord.
		text := s.name + "\n" + strings.Join(lines, "\n")
		b, _ := json.Marshal(map[string]any{"search": s.name, "documents": items, "text": text, "content": model.Trunc(text, 1900)})
		if err := a.post(ctx, s.hook, b); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.name, err))
			continue
		}
		if err := a.sent(ctx, "webhook", map[int64][]library.Document{s.id: docs}); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

func (a *Service) post(ctx context.Context, to string, b []byte) error {
	req, err := http.NewRequestWithContext(ctx, "POST", to, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.Hook.Do(req)
	if err != nil {
		// The address may hold a secret, so it is not repeated in logs.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("answered %d", res.StatusCode)
	}
	return nil
}

// Digest emails each person once a day, if there is anything to say.
func (a *Service) Digest(ctx context.Context) error {
	if a.Settings.Get("smtp.host") == "" {
		return nil
	}
	now := a.Now().In(a.Settings.Location())
	today := now.Format("2006-01-02")
	if now.Hour() < a.Settings.Int("alerts.hour") || a.Settings.State(ctx, "alerts.digest") == today {
		return nil
	}
	ss, err := a.saved(ctx, `s.email=1`)
	if err != nil {
		return err
	}
	syn := a.Lib.Synonyms(ctx)
	var errs []error
	for i := 0; i < len(ss); {
		j := i
		type part struct {
			s    saved
			docs []library.Document
		}
		var parts []part
		n := 0
		told := map[int64][]library.Document{}
		for ; j < len(ss) && ss[j].user == ss[i].user; j++ {
			docs, err := a.news(ctx, ss[j], "email", syn)
			if err != nil {
				return err
			}
			if len(docs) > 0 {
				parts = append(parts, part{ss[j], docs})
				told[ss[j].id] = docs
				n += len(docs)
			}
		}
		to := ss[i].email
		i = j
		if n == 0 {
			continue
		}
		var text, rich strings.Builder
		for _, p := range parts {
			fmt.Fprintf(&text, "%s\n%s/search?%s\n\n", p.s.name, a.Base, p.s.query)
			fmt.Fprintf(&rich, `<h2 style="font-size:16px;margin:24px 0 8px"><a href="%s" style="color:#1f4b8f">%s</a></h2><ul style="padding-left:18px;margin:0">`, html.EscapeString(a.Base+"/search?"+p.s.query), html.EscapeString(p.s.name))
			for _, d := range p.docs {
				meta := strings.Join(nonEmpty(d.LawShort(), d.Cite(), d.Date), ", ")
				fmt.Fprintf(&text, "- %s\n  %s\n  %s\n", d.Title, meta, a.Base+d.URL())
				fmt.Fprintf(&rich, `<li style="margin:0 0 10px"><a href="%s" style="color:#1f4b8f">%s</a><br><span style="color:#666;font-size:13px">%s</span></li>`, html.EscapeString(a.Base+d.URL()), html.EscapeString(d.Title), html.EscapeString(meta))
			}
			text.WriteString("\n")
			rich.WriteString("</ul>")
		}
		subject := fmt.Sprintf("%d new in your saved searches", n)
		if n == 1 {
			subject = "1 new in your saved searches"
		}
		foot := "Change or stop these emails: " + a.Base + "/saved"
		body := `<div style="font:15px/1.5 system-ui,sans-serif;max-width:640px">` + rich.String() + `<p style="color:#666;font-size:13px;margin-top:28px">` + html.EscapeString(foot) + `</p></div>`
		msg, err := a.message(to, subject, text.String()+foot+"\n", body)
		if err == nil {
			err = a.Send(ctx, to, msg)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := a.sent(ctx, "email", told); err != nil {
			return err
		}
	}
	// What failed is tried again tomorrow, as it was not marked as sent.
	a.Settings.SetState(ctx, "alerts.digest", today)
	return errors.Join(errs...)
}

func nonEmpty(v ...string) []string {
	var out []string
	for _, x := range v {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}

// Mail sends a plain message.
func (a *Service) Mail(ctx context.Context, to, subject, text string) error {
	if a.Settings.Get("smtp.host") == "" {
		return errors.New("email is not set up")
	}
	m, err := a.message(to, subject, text, `<p style="font:15px/1.5 system-ui,sans-serif;white-space:pre-wrap">`+html.EscapeString(text)+"</p>")
	if err != nil {
		return err
	}
	return a.Send(ctx, to, m)
}

// TestMail sends a short message to check the settings.
func (a *Service) TestMail(ctx context.Context, to string) error {
	if a.Settings.Get("smtp.host") == "" {
		return errors.New("set the mail server first")
	}
	m, err := a.message(to, "Test from "+a.Settings.Get("site.name"), "Email works.\n", "<p>Email works.</p>")
	if err != nil {
		return err
	}
	return a.Send(ctx, to, m)
}

func (a *Service) message(to, subject, text, rich string) ([]byte, error) {
	from := a.Settings.Get("smtp.from")
	if from == "" {
		from = a.Settings.Get("smtp.user")
	}
	f, err := mail.ParseAddress(from)
	if err != nil {
		return nil, errors.New("the From address is not valid")
	}
	t, err := mail.ParseAddress(to)
	if err != nil {
		return nil, errors.New("the recipient's address is not valid")
	}
	if f.Name == "" {
		f.Name = a.Settings.Get("site.name")
	}
	host := f.Address[strings.LastIndex(f.Address, "@")+1:]
	b := &bytes.Buffer{}
	const bound = "vidhikosh-part"
	for _, h := range [][2]string{{"From", f.String()}, {"To", t.String()}, {"Subject", mime.QEncoding.Encode("utf-8", strings.NewReplacer("\r", " ", "\n", " ").Replace(subject))},
		{"Date", a.Now().Format(time.RFC1123Z)}, {"Message-ID", fmt.Sprintf("<%d.vidhikosh@%s>", a.Now().UnixNano(), host)}, {"MIME-Version", "1.0"}, {"Auto-Submitted", "auto-generated"},
		{"Content-Type", `multipart/alternative; boundary="` + bound + `"`}} {
		fmt.Fprintf(b, "%s: %s\r\n", h[0], h[1])
	}
	for _, p := range [][2]string{{"text/plain", text}, {"text/html", rich}} {
		fmt.Fprintf(b, "\r\n--%s\r\nContent-Type: %s; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", bound, p[0])
		q := quotedprintable.NewWriter(b)
		q.Write([]byte(p[1]))
		q.Close()
	}
	fmt.Fprintf(b, "\r\n--%s--\r\n", bound)
	return b.Bytes(), nil
}

// smtp delivers a message, always over TLS unless the server is this machine.
func (a *Service) smtp(ctx context.Context, to string, msg []byte) error {
	host, port := a.Settings.Get("smtp.host"), a.Settings.Int("smtp.port")
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	d := &net.Dialer{Timeout: 15 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Minute))
	conf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if port == 465 {
		c = tls.Client(c, conf)
	}
	s, err := smtp.NewClient(c, host)
	if err != nil {
		return err
	}
	defer s.Close()
	if port != 465 {
		if ok, _ := s.Extension("STARTTLS"); ok {
			if err := s.StartTLS(conf); err != nil {
				return err
			}
		} else if host != "localhost" && host != "127.0.0.1" {
			return errors.New("the mail server does not offer encryption")
		}
	}
	if u := a.Settings.Get("smtp.user"); u != "" {
		if err := s.Auth(smtp.PlainAuth("", u, a.Settings.Get("smtp.password"), host)); err != nil {
			return err
		}
	}
	from := a.Settings.Get("smtp.from")
	if from == "" {
		from = a.Settings.Get("smtp.user")
	}
	f, err := mail.ParseAddress(from)
	if err != nil {
		return err
	}
	if err := s.Mail(f.Address); err != nil {
		return err
	}
	if err := s.Rcpt(to); err != nil {
		return err
	}
	w, err := s.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	s.Quit() // already accepted
	return nil
}
