package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/oauth"
	"github.com/vimarsh244/vidhikosh/internal/replica"
)

type replicaStatus = replica.Status

// consent asks the person whether an app may connect.
func (s *Server) consent(w http.ResponseWriter, r *http.Request, c oauth.ConsentPage) {
	// Browsers apply form-action to the redirect that follows, so the app's
	// own address must be allowed on this one page.
	w.Header().Set("Content-Security-Policy", strings.Replace(csp, "form-action 'self'", "form-action 'self' "+formSource(c.FormHost), 1))
	s.render(w, r, "consent", s.page(r, "Connect an app", "login", map[string]any{"C": c, "Names": oauth.Scopes}))
}

// formSource keeps only characters that cannot end a CSP directive.
func formSource(origin string) string {
	if strings.ContainsAny(origin, " ;,'\"\r\n\t") {
		return ""
	}
	scheme, host, _ := strings.Cut(origin, "://")
	if scheme != "http" && scheme != "https" {
		return scheme + ":"
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func (s *Server) createStaticClient(ctx context.Context, name string, redirects []string, public bool) (id, sec string, err error) {
	return s.OAuth.Create(ctx, "static", name, redirects, public, "")
}

func (s *Server) adminTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	switch r.PathValue("what") {
	case "embeddings":
		msg, err := s.App.Index.TestEmbedding(ctx)
		s.done(w, r, "/admin/embeddings", msg, err)
	case "mail":
		to := strings.TrimSpace(r.FormValue("to"))
		err := s.App.Alerts.TestMail(ctx, to)
		s.audit(r, "test mail", to)
		s.done(w, r, "/admin/alerts", "Sent to "+to+".", err)
	default:
		s.done(w, r, "/admin", "", errors.New("unknown test"))
	}
}

// metrics is Prometheus text, for an administrator or a personal token of one.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && u == nil {
		if g, err := s.OAuth.Verify(r.Context(), tok); err == nil {
			u = g.User
		}
	}
	if !u.IsAdmin() {
		http.Error(w, "administrators only", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	out := map[string]float64{}
	q := func(name, query string) {
		var f float64
		if s.App.DB.Read().QueryRowContext(ctx, query).Scan(&f) == nil {
			out[name] = f
		}
	}
	q("vidhikosh_documents", `SELECT count(*) FROM documents`)
	q("vidhikosh_files", `SELECT count(*) FROM files`)
	q("vidhikosh_files_bytes", `SELECT coalesce(sum(size),0) FROM files`)
	q("vidhikosh_pages", `SELECT count(*) FROM pages`)
	q("vidhikosh_pages_waiting_ocr", `SELECT count(*) FROM pages WHERE needs_ocr=1`)
	q("vidhikosh_jobs_queued", `SELECT count(*) FROM jobs WHERE state='queued'`)
	q("vidhikosh_jobs_failed", `SELECT count(*) FROM jobs WHERE state='failed'`)
	q("vidhikosh_sources_alarm", `SELECT count(*) FROM sources WHERE enabled=1 AND alarm<>''`)
	st := s.App.Replica.Status()
	out["vidhikosh_writer"] = b2f(st.Role == replica.Writer)
	if st.Replicated {
		out["vidhikosh_unsynced_changes"] = float64(st.Unsynced)
	}
	if !st.LastSync.IsZero() {
		out["vidhikosh_last_sync_seconds"] = time.Since(st.LastSync).Seconds()
	}
	ix := s.App.Index.Status(ctx)
	out["vidhikosh_index_pages"], out["vidhikosh_index_behind"], out["vidhikosh_index_bytes"] = float64(ix.Pages), float64(ix.Behind), float64(ix.Bytes)
	out["vidhikosh_uptime_seconds"] = time.Since(s.App.Started).Seconds()
	names := make([]string, 0, len(out))
	for k := range out {
		names = append(names, k)
	}
	sort.Strings(names)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for _, k := range names {
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %g\n", k, k, out[k])
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
