package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/reader"
	"github.com/vimarsh244/vidhikosh/internal/runner"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

func (s *Server) adminRoutes() {
	m := s.mux
	m.HandleFunc("GET /admin", s.admin(s.adminHome))
	m.HandleFunc("GET /admin/sources", s.admin(s.adminSources))
	m.HandleFunc("POST /admin/sources/{key}", s.admin(s.adminSaveSource))
	m.HandleFunc("GET /admin/sources/{key}", s.admin(s.adminSource))
	m.HandleFunc("POST /admin/sources-check", s.admin(func(w http.ResponseWriter, r *http.Request) {
		s.done(w, r, "/admin/check", "Checking every source from this server.", s.App.Runner.CheckAll(r.Context()))
	}))
	m.HandleFunc("GET /admin/check", s.admin(s.adminCheck))
	m.HandleFunc("GET /admin/custom", s.admin(s.adminCustom))
	m.HandleFunc("POST /admin/custom", s.admin(s.adminSaveCustom))
	m.HandleFunc("GET /admin/documents", s.admin(s.adminDocuments))
	m.HandleFunc("GET /admin/ocr", s.admin(s.adminOCR))
	m.HandleFunc("POST /admin/ocr", s.admin(s.adminOCRAct))
	m.HandleFunc("GET /admin/search", s.admin(s.adminSearch))
	m.HandleFunc("POST /admin/search", s.admin(s.adminSearchAct))
	m.HandleFunc("GET /admin/login", s.admin(s.adminLogin))
	m.HandleFunc("GET /admin/login/{id}", s.admin(s.adminProvider))
	m.HandleFunc("POST /admin/login/{id}", s.admin(s.adminSaveProvider))
	m.HandleFunc("GET /admin/users", s.admin(s.adminUsers))
	m.HandleFunc("POST /admin/users", s.admin(s.adminUsersAct))
	m.HandleFunc("GET /admin/mcp", s.admin(s.adminMCP))
	m.HandleFunc("POST /admin/mcp", s.admin(s.adminMCPAct))
	m.HandleFunc("GET /admin/storage", s.admin(s.adminStorage))
	m.HandleFunc("POST /admin/storage", s.admin(s.adminStorageAct))
	m.HandleFunc("GET /admin/alerts", s.admin(s.adminGroup("alerts", "Mail and alerts", "alerts", "inbox")))
	m.HandleFunc("GET /admin/general", s.admin(s.adminGroup("general", "General", "general", "fetch")))
	m.HandleFunc("GET /admin/embeddings", s.admin(s.adminEmbed))
	m.HandleFunc("GET /admin/system", s.admin(s.adminSystem))
	m.HandleFunc("POST /admin/system", s.admin(s.adminSystemAct))
	m.HandleFunc("POST /admin/settings", s.admin(s.adminSettings))
	m.HandleFunc("POST /admin/test/{what}", s.admin(s.adminTest))
}

type settingView struct {
	settings.Def
	Value   string
	FromEnv bool
	Set     bool
	Env     string
}

func (s *Server) group(names ...string) []settingView {
	var out []settingView
	for _, d := range settings.Defs {
		for _, n := range names {
			if d.Group != n {
				continue
			}
			v := settingView{Def: d, Value: s.App.Settings.Get(d.Key), FromEnv: settings.FromEnv(d.Key), Env: settings.EnvName(d.Key)}
			v.Set = v.Value != ""
			if d.Kind == settings.Secret {
				v.Value = ""
			}
			if d.Kind == settings.Duration {
				v.Value = durText(s.App.Settings.Duration(d.Key))
				if v.Value == "off" {
					v.Value = "0"
				}
			}
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request, tpl, title, tab string, data map[string]any) {
	data["Tab"] = tab
	s.render(w, r, tpl, s.page(r, title, "admin", data))
}

func (s *Server) adminGroup(tab, title string, groups ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.adminPage(w, r, "admin_group", title, tab, map[string]any{"Groups": s.group(groups...), "Mail": tab == "alerts", "MailOn": s.App.Settings.Get("smtp.host") != "", "MailErr": s.App.Settings.State(r.Context(), "mail.error")})
	}
}

// parseDuration accepts 1d as well as Go durations.
func parseDuration(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	if d, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.ParseFloat(d, 64); err == nil {
			return time.Duration(n * 24 * float64(time.Hour)).String()
		}
	}
	if v == "0" || v == "off" {
		return "0s"
	}
	return v
}

func (s *Server) adminSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, err)
		return
	}
	vals := map[string]string{}
	var keys []string
	// Unticked boxes are not sent, so the form names every field it shows.
	for _, k := range r.Form["_field"] {
		for _, d := range settings.Defs {
			if d.Key != k || settings.FromEnv(k) {
				continue
			}
			v := r.FormValue(k)
			if d.Kind == settings.Bool {
				v = strconv.FormatBool(v != "")
			}
			if d.Kind == settings.Duration {
				v = parseDuration(v)
			}
			if d.Kind == settings.Secret && r.FormValue(k+".clear") != "" {
				s.App.Settings.Clear(r.Context(), k)
				continue
			}
			vals[k] = v
			keys = append(keys, k)
		}
	}
	err := s.App.Settings.Set(r.Context(), vals)
	if err == nil {
		s.audit(r, "settings changed", strings.Join(keys, ", "))
	}
	s.done(w, r, r.FormValue("_back"), "Saved.", err)
}

func (s *Server) adminHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := s.App.Replica.Status()
	var docs, files, pages, waiting, ocr, failed, human, review, users int
	var bytes int64
	q := func(dst any, sqlText string) { s.App.DB.Read().QueryRowContext(ctx, sqlText).Scan(dst) }
	q(&docs, `SELECT count(*) FROM documents WHERE state<>'skipped'`)
	q(&files, `SELECT count(*) FROM files`)
	q(&bytes, `SELECT coalesce(sum(size),0) FROM files`)
	q(&pages, `SELECT count(*) FROM pages`)
	q(&waiting, `SELECT count(*) FROM jobs WHERE state='queued'`)
	q(&ocr, `SELECT count(*) FROM pages WHERE needs_ocr=1`)
	q(&failed, `SELECT count(*) FROM jobs WHERE state='failed'`)
	q(&human, `SELECT count(*) FROM human_queue WHERE state='open'`)
	q(&review, `SELECT count(*) FROM documents WHERE state='review'`)
	q(&users, `SELECT count(*) FROM users`)
	rows, err := s.App.Runner.Rows(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	views, err := s.sourceViews(r, rows)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	enabled := 0
	for _, x := range rows {
		if x.Enabled {
			enabled++
		}
	}
	ps, _ := s.Auth.Providers(ctx, true)
	s.adminPage(w, r, "admin_home", "Admin", "home", map[string]any{"Status": st, "Docs": docs, "Files": files, "Bytes": bytes, "Pages": pages, "Waiting": waiting, "OCR": ocr, "Failed": failed,
		"Human": human, "Review": review, "Users": users, "Sources": views, "Enabled": enabled, "Index": s.App.Index.Status(ctx), "Warnings": s.warnings(ctx, st), "Providers": len(ps)})
}

// warnings are the things an administrator should look at.
func (s *Server) warnings(ctx context.Context, st replicaStatus) []string {
	var out []string
	iv := s.App.Settings.Duration("sync.interval")
	switch {
	case !st.Replicated:
		out = append(out, "No bucket is configured. Everything is on this server's disk only.")
	case !st.Conditional:
		out = append(out, "The bucket does not enforce conditional writes. Stop the old container before starting a new one.")
	}
	if st.Replicated && iv > 15*time.Minute {
		out = append(out, fmt.Sprintf("The database is copied to the bucket every %s. A hard crash can lose that much.", durText(iv)))
	}
	if st.LastError != "" {
		out = append(out, "The last sync failed: "+st.LastError)
	}
	for _, k := range s.App.Settings.Undecryptable() {
		out = append(out, "The setting "+k+" cannot be decrypted. SECRET_KEY may have changed; enter it again.")
	}
	if !reader.Languages()["eng"] {
		out = append(out, "Tesseract is not installed, so scans cannot be read.")
	} else if !reader.Languages()["hin"] && s.App.Settings.Bool("ocr.hindi") {
		out = append(out, "Tesseract's Hindi data is not installed, so Hindi pages wait.")
	}
	if s.App.Cfg.BaseURL == "http://localhost:8080" {
		out = append(out, "BASE_URL is still http://localhost:8080. Sign-in and MCP need the public address.")
	}
	if e := s.App.Settings.State(ctx, "restoretest.error"); e != "" {
		out = append(out, "The last restore test failed: "+e)
	}
	return out
}

func (s *Server) adminSources(w http.ResponseWriter, r *http.Request) {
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
	g := map[string]any{}
	add := func(k string, v sourceView) { x, _ := g[k].([]sourceView); g[k] = append(x, v) }
	for _, v := range views {
		switch {
		case !v.Enabled:
			add("Off", v)
		case v.Alarm != "" || v.LastError != "":
			add("Trouble", v)
		default:
			add("Fine", v)
		}
	}
	s.adminPage(w, r, "admin_sources", "Sources", "sources", g)
}

func (s *Server) adminSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row, err := s.App.Runner.Row(ctx, r.PathValue("key"))
	if err != nil {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	views, err := s.sourceViews(r, []runner.Row{row})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type run struct {
		At           time.Time
		Took         time.Duration
		Found, Added int
		Err          string
	}
	var runs []run
	q, err := s.App.DB.Read().QueryContext(ctx, `SELECT started_at,coalesce(finished_at,started_at),found,added,error FROM source_runs WHERE source=? ORDER BY id DESC LIMIT 20`, row.Key)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for q.Next() {
		var x run
		var a, b int64
		q.Scan(&a, &b, &x.Found, &x.Added, &x.Err)
		x.At, x.Took = time.Unix(a, 0), time.Duration(b-a)*time.Second
		runs = append(runs, x)
	}
	q.Close()
	per, err := s.App.DB.Read().QueryContext(ctx, `SELECT date(first_seen,'unixepoch','+5 hours','+30 minutes'), count(*) FROM document_sources WHERE source=? AND first_seen>? GROUP BY 1 ORDER BY 1`, row.Key, time.Now().AddDate(0, 0, -30).Unix())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type day struct {
		Date string
		N    int
	}
	found := map[string]int{}
	most := 1
	for per.Next() {
		var d day
		per.Scan(&d.Date, &d.N)
		found[d.Date] = d.N
		most = max(most, d.N)
	}
	per.Close()
	var days []day
	if len(found) > 1 { // one day says nothing about the others
		now := time.Now().In(s.App.Settings.Location())
		for i := 29; i >= 0; i-- {
			d := now.AddDate(0, 0, -i).Format("2006-01-02")
			days = append(days, day{d, found[d]})
		}
	}
	var failed []jobRow
	failed, _ = s.jobRows(ctx, `kind='fetch' AND state='failed' AND key LIKE ?`, row.Key+"|%")
	s.adminPage(w, r, "admin_source", row.Name, "sources", map[string]any{"Options": s.App.Runner.Info(row).Options, "S": views[0], "Info": s.App.Runner.Info(row), "Runs": runs, "Days": days, "Most": most, "CanBackfill": s.App.Runner.CanBackfill(row), "Failed": failed,
		"DefFrom": map[string]string{"egazette": "2015-01-01"}[row.Key], "Today": time.Now().Format("2006-01-02")})
}

func (s *Server) adminSaveSource(w http.ResponseWriter, r *http.Request) {
	ctx, key := r.Context(), r.PathValue("key")
	back := "/admin/sources/" + key
	if b := r.FormValue("_back"); b != "" {
		back = b
	}
	row, err := s.App.Runner.Row(ctx, key)
	if err != nil {
		s.fail(w, r, library.ErrNotFound)
		return
	}
	act := r.FormValue("action")
	msg := "Saved."
	switch act {
	case "enable", "disable":
		err = s.App.Runner.Update(ctx, key, act == "enable", row.Every, row.Delay)
		msg = row.Name + " is " + map[string]string{"enable": "on. It runs within a minute.", "disable": "off."}[act]
	case "run":
		err, msg = s.App.Runner.RunNow(ctx, key), "Queued."
	case "check":
		var c runner.CheckResult
		c, err = s.App.Runner.Check(ctx, key)
		msg = c.Detail
		if err == nil && !c.OK {
			err = errors.New(c.Detail)
		}
	case "backfill":
		err = s.App.Runner.SetBackfill(ctx, key, r.FormValue("op"), r.FormValue("from"), r.FormValue("to"))
	case "clear-alarm":
		err = s.App.DB.Exec(ctx, `UPDATE sources SET alarm='' WHERE key=?`, key)
	case "retry":
		err = s.App.DB.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE OR IGNORE jobs SET state='queued', attempts=0, run_at=?, error='' WHERE kind='fetch' AND state='failed' AND key LIKE ?`, time.Now().Unix(), key+"|%")
			return err
		})
		s.App.Queue.Wake("fetch")
		msg = "Failed downloads queued again."
	case "delete":
		if row.Kind == "builtin" {
			err = errors.New("a built-in source can be turned off, not removed")
		} else {
			err, back, msg = s.App.Runner.DeleteCustom(ctx, key), "/admin/sources", "Removed. Its documents stay."
		}
	default:
		every, e1 := time.ParseDuration(parseDuration(r.FormValue("every")))
		delay, e2 := time.ParseDuration(parseDuration(r.FormValue("delay")))
		if err = errors.Join(e1, e2); err != nil {
			err = errors.New("write times like 2h, 30m or 1.5s")
		} else {
			err = s.App.Runner.Update(ctx, key, r.FormValue("enabled") != "", every, delay)
			if opts := s.App.Runner.Info(row).Options; err == nil && len(opts) > 0 {
				v := map[string]string{}
				for _, o := range opts {
					v[o.Key] = model.Trunc(strings.TrimSpace(r.FormValue("o."+o.Key)), 2000)
				}
				err = s.App.Runner.SetOptions(ctx, key, v)
			}
		}
	}
	if err == nil {
		s.audit(r, "source "+act, key)
	}
	s.done(w, r, back, msg, err)
}

func (s *Server) adminCheck(w http.ResponseWriter, r *http.Request) {
	res, err := s.App.Runner.Checks(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var running int
	s.App.DB.Read().QueryRowContext(r.Context(), `SELECT count(*) FROM jobs WHERE kind='check' AND state IN ('queued','running')`).Scan(&running)
	s.adminPage(w, r, "admin_check", "Source check", "sources", map[string]any{"Results": res, "Running": running})
}

func (s *Server) adminCustom(w http.ResponseWriter, r *http.Request) {
	row := runner.Row{Kind: "feed", Config: map[string]string{}}
	if k := r.URL.Query().Get("key"); k != "" {
		x, err := s.App.Runner.Row(r.Context(), k)
		if err != nil || x.Kind == "builtin" {
			s.fail(w, r, library.ErrNotFound)
			return
		}
		row = x
	}
	s.adminPage(w, r, "admin_custom", "Add a source", "sources", map[string]any{"Row": row, "Fields": sources.CustomFields})
}

func (s *Server) adminSaveCustom(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row := runner.Row{Key: r.FormValue("key"), Kind: r.FormValue("type"), Name: r.FormValue("name"), Config: map[string]string{}}
	for _, f := range sources.CustomFields {
		if v := strings.TrimSpace(r.FormValue("c." + f.Key)); v != "" {
			row.Config[f.Key] = v
		}
	}
	if r.FormValue("action") == "preview" {
		pctx, c := context.WithTimeout(httpx.Insist(ctx), time.Minute)
		defer c()
		src := sources.Custom{Key: "preview", Name: row.Name, Type: row.Kind, Config: row.Config}
		items, err := src.List(pctx, &sources.Env{Client: s.App.Client, Log: s.Log, Get: s.App.Settings.Get, Now: time.Now})
		if len(items) > 15 {
			items = items[:15]
		}
		s.adminPage(w, r, "admin_custom", "Add a source", "sources", map[string]any{"Row": row, "Fields": sources.CustomFields, "Preview": items, "Err": errText(err), "Previewed": true})
		return
	}
	key, err := s.App.Runner.SaveCustom(ctx, row.Key, row.Kind, row.Name, row.Config)
	if err != nil {
		s.adminPage(w, r, "admin_custom", "Add a source", "sources", map[string]any{"Row": row, "Fields": sources.CustomFields, "Err": errText(err)})
		return
	}
	s.audit(r, "custom source saved", key)
	s.done(w, r, "/admin/sources/"+key, "Saved. Turn it on when the preview looks right.", nil)
}

func (s *Server) adminDocuments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where, args := `1=1`, []any{}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		where += ` AND (d.title LIKE ? OR d.number LIKE ? OR d.id=?)`
		id, _ := strconv.ParseInt(strings.TrimPrefix(v, "d"), 10, 64)
		args = append(args, "%"+v+"%", "%"+v+"%", id)
	}
	for _, c := range []string{"state", "law", "kind"} {
		if v := q.Get(c); v != "" {
			where += ` AND d.` + c + `=?`
			args = append(args, v)
		}
	}
	if q.Get("hidden") != "" {
		where += ` AND d.hidden=1`
	}
	if q.Get("dupes") != "" {
		where += ` AND d.number_norm<>'' AND d.number_norm IN (SELECT number_norm FROM documents WHERE number_norm<>'' AND hidden=0 GROUP BY number_norm, law HAVING count(*)>1)`
	}
	order := `d.id DESC`
	if q.Get("dupes") != "" {
		order = `d.number_norm, d.law, d.id`
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(1, page)
	docs, err := s.App.Lib.Query(r.Context(), where, order, 100, (page-1)*100, args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	states, _ := s.App.DB.Read().QueryContext(r.Context(), `SELECT state, count(*) FROM documents GROUP BY state ORDER BY 2 DESC`)
	type st struct {
		Key string
		N   int
	}
	var sts []st
	if states != nil {
		for states.Next() {
			var x st
			states.Scan(&x.Key, &x.N)
			sts = append(sts, x)
		}
		states.Close()
	}
	s.adminPage(w, r, "admin_documents", "Documents", "documents", map[string]any{"Docs": docs, "V": q, "States": sts, "Page": page})
}

func (s *Server) adminOCR(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type low struct {
		Doc  library.Document
		Page int
		Conf float64
		SHA  string
	}
	var lows []low
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT df.document_id,p.page,p.confidence,p.sha256 FROM pages p JOIN document_files df ON df.sha256=p.sha256 WHERE p.method='ocr' AND p.confidence<0.7 AND p.words>10 ORDER BY p.confidence LIMIT 40`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var l low
		var id int64
		rows.Scan(&id, &l.Page, &l.Conf, &l.SHA)
		ids = append(ids, id)
		lows = append(lows, l)
	}
	rows.Close()
	for i, id := range ids {
		lows[i].Doc, _ = s.App.Lib.Get(ctx, id)
	}
	var left, done, queued, running int
	var avg sql.NullFloat64
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM pages WHERE needs_ocr=1`).Scan(&left)
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*), avg(confidence) FROM pages WHERE method='ocr'`).Scan(&done, &avg)
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind='ocr' AND state='queued'`).Scan(&queued)
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind='ocr' AND state='running'`).Scan(&running)
	failed, _ := s.jobRows(ctx, `kind='ocr' AND state='failed'`)
	var langs []string
	for l := range reader.Languages() {
		if n := map[string]string{"eng": "English", "hin": "Hindi"}[l]; n != "" {
			langs = append(langs, n)
		}
	}
	sort.Strings(langs)
	s.adminPage(w, r, "admin_ocr", "Reading scans", "ocr", map[string]any{"Groups": s.group("ocr"), "Low": lows, "Left": left, "Done": done, "Avg": avg.Float64, "Queued": queued, "Running": running, "Failed": failed, "Langs": langs, "Slots": s.App.Lib.OCRSlots})
}

func (s *Server) adminOCRAct(w http.ResponseWriter, r *http.Request) {
	var n int
	var err error
	switch r.FormValue("action") {
	case "low":
		n, err = s.App.Lib.RequeueOCR(r.Context(), 0.7, 5000)
	case "missing":
		n, err = s.App.Lib.RequeueOCR(r.Context(), 0, 20000)
	case "retry":
		var x int64
		x, err = s.App.Queue.Retry(r.Context(), "ocr")
		n = int(x)
	}
	s.App.Queue.Wake("ocr")
	s.done(w, r, "/admin/ocr", fmt.Sprintf("%d pages queued.", n), err)
}

func (s *Server) adminSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type syn struct {
		ID         int64
		Term, Exps string
	}
	var syns []syn
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id,term,expansions FROM synonyms ORDER BY term`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var x syn
		rows.Scan(&x.ID, &x.Term, &x.Exps)
		syns = append(syns, x)
	}
	rows.Close()
	type qrow struct {
		Query   string
		N, Hits int
		MS      float64
		At      time.Time
	}
	list := func(q string, args ...any) []qrow {
		rows, err := s.App.DB.Read().QueryContext(ctx, q, args...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []qrow
		for rows.Next() {
			var x qrow
			var at int64
			rows.Scan(&x.Query, &x.N, &x.Hits, &x.MS, &at)
			x.At = time.Unix(at, 0)
			out = append(out, x)
		}
		return out
	}
	since := time.Now().AddDate(0, 0, -30).Unix()
	zero := list(`SELECT query,count(*),0,max(ms),max(at) FROM search_history WHERE results=0 AND at>? GROUP BY query ORDER BY 2 DESC, 5 DESC LIMIT 25`, since)
	slow := list(`SELECT query,count(*),max(results),max(ms),max(at) FROM search_history WHERE at>? GROUP BY query ORDER BY 4 DESC LIMIT 25`, since)
	s.adminPage(w, r, "admin_search", "Search", "search", map[string]any{"Groups": s.group("search"), "Index": s.App.Index.Status(ctx), "Synonyms": syns, "Zero": zero, "Slow": slow})
}

func (s *Server) adminSearchAct(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var err error
	msg := "Saved."
	switch r.FormValue("action") {
	case "reindex":
		err, msg = s.App.Index.Reindex(ctx), "Rebuilding the index. Search keeps working meanwhile."
	case "synonym":
		t, e := strings.ToLower(model.Clean(r.FormValue("term"))), model.Clean(r.FormValue("expansions"))
		if t == "" || e == "" {
			err = errors.New("a term and its meanings are needed")
		} else {
			err = s.App.DB.ExecUrgent(ctx, `INSERT INTO synonyms(term,expansions) VALUES(?,?) ON CONFLICT(term) DO UPDATE SET expansions=excluded.expansions`, t, e)
		}
	case "remove":
		err = s.App.DB.ExecUrgent(ctx, `DELETE FROM synonyms WHERE id=?`, r.FormValue("id"))
	}
	s.audit(r, "search "+r.FormValue("action"), r.FormValue("term"))
	s.done(w, r, "/admin/search", msg, err)
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) {
	ps, err := s.Auth.Providers(r.Context(), false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.adminPage(w, r, "admin_login", "Sign-in", "login", map[string]any{"Providers": ps, "Types": auth.ProviderTypes, "Groups": s.group("login")})
}

func (s *Server) adminProvider(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	p := auth.Provider{Type: r.URL.Query().Get("type"), Role: "reader", Enabled: true, Config: map[string]string{}}
	if id != 0 {
		var err error
		if p, err = s.Auth.Provider(r.Context(), id); err != nil {
			s.fail(w, r, library.ErrNotFound)
			return
		}
	}
	s.providerForm(w, r, p, "")
}

func (s *Server) providerForm(w http.ResponseWriter, r *http.Request, p auth.Provider, msg string) {
	for _, t := range auth.ProviderTypes {
		if t.Key != p.Type {
			continue
		}
		if p.Name == "" {
			p.Name = t.Name
		}
		cb := ""
		if p.ID != 0 {
			cb = s.Auth.Callback(p.ID)
		}
		s.adminPage(w, r, "admin_provider", t.Name, "login", map[string]any{"P": p, "T": t, "Callback": cb, "Roles": auth.Roles, "Err": msg})
		return
	}
	s.fail(w, r, library.ErrNotFound)
}

func (s *Server) adminSaveProvider(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), pathID(r, "id")
	var p auth.Provider
	var err error
	if id != 0 {
		if p, err = s.Auth.Provider(ctx, id); err != nil {
			s.fail(w, r, library.ErrNotFound)
			return
		}
	}
	switch r.FormValue("action") {
	case "delete":
		s.audit(r, "sign-in provider removed", p.Name)
		s.done(w, r, "/admin/login", "Removed.", s.Auth.DeleteProvider(ctx, id))
		return
	case "test":
		if err := s.Auth.Begin(w, r, p, "/admin/login", 0, true); err != nil {
			s.done(w, r, "/admin/login", "", err)
		}
		return
	}
	if id == 0 {
		p.Type = r.FormValue("type")
	}
	p.Name, p.ClientID = model.Trunc(model.Clean(r.FormValue("name")), 60), strings.TrimSpace(r.FormValue("client_id"))
	p.Domains, p.Role, p.Enabled = strings.TrimSpace(r.FormValue("domains")), r.FormValue("role"), r.FormValue("enabled") != ""
	p.Position, _ = strconv.Atoi(r.FormValue("position"))
	p.Config = map[string]string{}
	for _, t := range auth.ProviderTypes {
		if t.Key == p.Type {
			for _, f := range t.Fields {
				if v := strings.TrimSpace(r.FormValue("c." + f.Key)); v != "" {
					p.Config[f.Key] = v
				}
			}
		}
	}
	nid, err := s.Auth.SaveProvider(ctx, p, strings.TrimSpace(r.FormValue("client_secret")))
	if err != nil {
		s.providerForm(w, r, p, errText(err))
		return
	}
	s.audit(r, "sign-in provider saved", p.Name)
	s.done(w, r, fmt.Sprintf("/admin/login/%d", nid), "Saved. Now test it.", nil)
}

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type user struct {
		ID                int64
		Email, Name, Role string
		Disabled          bool
		Created, Seen     time.Time
		Sessions          int
		Via               string
	}
	var us []user
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT u.id,u.email,u.name,u.role,u.disabled,u.created_at,u.last_seen,(SELECT count(*) FROM sessions s WHERE s.user_id=u.id AND s.expires_at>?),
		coalesce((SELECT group_concat(p.name,', ') FROM identities i JOIN login_providers p ON p.id=i.provider WHERE i.user_id=u.id),'') FROM users u ORDER BY u.email`, time.Now().Unix())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var u user
		var c int64
		var seen sql.NullInt64
		rows.Scan(&u.ID, &u.Email, &u.Name, &u.Role, &u.Disabled, &c, &seen, &u.Sessions, &u.Via)
		u.Created, u.Seen = time.Unix(c, 0), unix(seen)
		us = append(us, u)
	}
	rows.Close()
	type invite struct {
		ID              int64
		Email, Role, By string
		Expires         time.Time
		Expired         bool
	}
	var inv []invite
	rows, err = s.App.DB.Read().QueryContext(ctx, `SELECT id,email,role,invited_by,expires_at FROM invites WHERE accepted_at IS NULL ORDER BY id DESC`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var i invite
		var e int64
		rows.Scan(&i.ID, &i.Email, &i.Role, &i.By, &e)
		i.Expires = time.Unix(e, 0)
		i.Expired = i.Expires.Before(time.Now())
		inv = append(inv, i)
	}
	rows.Close()
	s.adminPage(w, r, "admin_users", "Users", "users", map[string]any{"Users": us, "Invites": inv, "Roles": auth.Roles})
}

func (s *Server) adminUsersAct(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	act := r.FormValue("action")
	self := userOf(r).ID != 0 && userOf(r).ID == id
	var err error
	msg := "Saved."
	switch act {
	case "invite":
		email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
		role := r.FormValue("role")
		if !strings.Contains(email, "@") || strings.ContainsAny(email, " ,;") {
			err = errors.New("one email address is needed")
			break
		}
		if role != "reader" && role != "editor" && role != "admin" {
			role = "reader"
		}
		now := time.Now()
		err = s.App.DB.ExecUrgent(ctx, `INSERT INTO invites(email,role,invited_by,created_at,expires_at) VALUES(?,?,?,?,?) ON CONFLICT(email) DO UPDATE SET role=excluded.role, expires_at=excluded.expires_at, accepted_at=NULL`,
			email, role, userOf(r).Label(), now.Unix(), now.AddDate(0, 0, 30).Unix())
		msg = "Invited. They can sign in with " + email + " at " + s.App.Cfg.BaseURL + "/login for the next 30 days."
	case "uninvite":
		err = s.App.DB.ExecUrgent(ctx, `DELETE FROM invites WHERE id=?`, id)
	case "role":
		role := r.FormValue("role")
		if self {
			err = errors.New("you cannot change your own role")
		} else if role != "reader" && role != "editor" && role != "admin" {
			err = errors.New("choose a role")
		} else {
			err = s.App.DB.ExecUrgent(ctx, `UPDATE users SET role=? WHERE id=?`, role, id)
		}
	case "disable", "enable":
		if self {
			err = errors.New("you cannot disable yourself")
			break
		}
		err = s.App.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled=? WHERE id=?`, act == "disable", id); err != nil {
				return err
			}
			if act == "enable" {
				return nil
			}
			for _, q := range []string{`DELETE FROM sessions WHERE user_id=?`, `UPDATE oauth_grants SET revoked_at=unixepoch() WHERE user_id=? AND revoked_at IS NULL`, `DELETE FROM api_tokens WHERE user_id=?`} {
				if _, err := tx.ExecContext(ctx, q, id); err != nil {
					return err
				}
			}
			return nil
		})
	case "factor":
		if s.App.Notices == nil {
			err = errors.New("client notices are off")
		} else {
			err, msg = s.App.Notices.ResetFactor(ctx, id), "They will set up a second step again at their next visit to Notices."
		}
	case "signout":
		err = s.App.DB.ExecUrgent(ctx, `DELETE FROM sessions WHERE user_id=?`, id)
	case "delete":
		if self {
			err = errors.New("you cannot delete yourself")
		} else {
			err, msg = s.App.DB.ExecUrgent(ctx, `DELETE FROM users WHERE id=?`, id), "Deleted, with their notes and saved searches."
		}
	}
	if err == nil {
		s.audit(r, "user "+act, fmt.Sprint(r.FormValue("email"), " ", id, " ", r.FormValue("role")))
	}
	s.done(w, r, "/admin/users", msg, err)
}

func (s *Server) adminMCP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	grants, err := s.grants(ctx, 0)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	type client struct {
		ID, Name, Kind, URIs string
		Disabled             bool
		Created, Used        time.Time
		Grants               int
	}
	var cs []client
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT c.id,c.name,c.kind,c.redirect_uris,c.disabled,c.created_at,c.last_used,(SELECT count(*) FROM oauth_grants g WHERE g.client_id=c.id AND g.revoked_at IS NULL) FROM oauth_clients c ORDER BY c.created_at DESC LIMIT 200`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var c client
		var a int64
		var u sql.NullInt64
		rows.Scan(&c.ID, &c.Name, &c.Kind, &c.URIs, &c.Disabled, &a, &u, &c.Grants)
		c.Created, c.Used = time.Unix(a, 0), unix(u)
		cs = append(cs, c)
	}
	rows.Close()
	var newSecret string
	if c, err := r.Cookie("vk_newtoken"); err == nil {
		newSecret, _ = s.Auth.Box.Open(c.Value, "newtoken")
		http.SetCookie(w, &http.Cookie{Name: "vk_newtoken", Path: "/admin/mcp", MaxAge: -1})
	}
	s.adminPage(w, r, "admin_mcp", "AI apps", "mcp", map[string]any{"Groups": s.group("mcp"), "Grants": grants, "Clients": cs, "URL": s.App.Cfg.BaseURL + "/mcp", "New": newSecret})
}

func (s *Server) adminMCPAct(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var err error
	msg := "Saved."
	switch r.FormValue("action") {
	case "revoke":
		err = s.App.DB.ExecUrgent(ctx, `UPDATE oauth_grants SET revoked_at=? WHERE id=?`, time.Now().Unix(), r.FormValue("id"))
	case "disable", "enable":
		err = s.App.DB.ExecUrgent(ctx, `UPDATE oauth_clients SET disabled=? WHERE id=?`, r.FormValue("action") == "disable", r.FormValue("id"))
	case "delete":
		err = s.App.DB.ExecUrgent(ctx, `DELETE FROM oauth_clients WHERE id=?`, r.FormValue("id"))
	case "create":
		var id, sec string
		id, sec, err = s.createStaticClient(ctx, r.FormValue("name"), strings.Fields(r.FormValue("redirects")), r.FormValue("public") != "")
		if err == nil {
			show := "Client ID: " + id
			if sec != "" {
				show += "\nClient secret: " + sec
			}
			http.SetCookie(w, &http.Cookie{Name: "vk_newtoken", Value: s.Auth.Box.Seal(show, "newtoken"), Path: "/admin/mcp", HttpOnly: true, Secure: s.App.Cfg.Secure(), SameSite: http.SameSiteStrictMode, MaxAge: 120})
			msg = "Client made."
		}
	}
	s.audit(r, "mcp "+r.FormValue("action"), r.FormValue("id")+r.FormValue("name"))
	s.done(w, r, "/admin/mcp", msg, err)
}

func (s *Server) adminStorage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := s.App.Replica.Status()
	key, size, at, _ := s.App.Index.Pointer(ctx)
	state := func(k string) string { return s.App.Settings.State(ctx, k) }
	tm := func(k string) time.Time { t, _ := time.Parse(time.RFC3339, state(k)); return t }
	type task struct {
		Name, Key, Err string
		Last           time.Time
	}
	var tasks []task
	for _, t := range []task{{Name: "Search snapshot", Key: "snapshot"}, {Name: "Mirror bucket", Key: "mirror"}, {Name: "Parquet export", Key: "parquet"}, {Name: "Restore test", Key: "restoretest"}, {Name: "Orphan check", Key: "orphans"}} {
		t.Last, t.Err = tm(t.Key), state(t.Key+".error")
		tasks = append(tasks, t)
	}
	var files int
	var bytes int64
	s.App.DB.Read().QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size),0) FROM files`).Scan(&files, &bytes)
	s.adminPage(w, r, "admin_storage", "Storage", "storage", map[string]any{"Status": st, "Store": s.App.Store.Name(), "Groups": s.group("storage"), "SnapKey": key, "SnapSize": size, "SnapAt": at, "Tasks": tasks,
		"Files": files, "Bytes": bytes, "Mirror": s.App.Cfg.Mirror.Configured(), "Interval": s.App.Settings.Duration("sync.interval"), "Orphans": state("orphans.result"), "MirrorResult": state("mirror.result"), "ParquetResult": state("parquet.result"), "RestoreSize": state("restoretest.size")})
}

func (s *Server) adminStorageAct(w http.ResponseWriter, r *http.Request) {
	act := r.FormValue("action")
	s.audit(r, "storage "+act, "")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	switch act {
	case "sync":
		s.done(w, r, "/admin/storage", "Synced.", s.App.Replica.Sync(ctx))
	case "test":
		n, err := s.App.StorageTest(ctx)
		s.done(w, r, "/admin/storage", n, err)
	case "snapshot", "mirror", "parquet", "restoretest", "orphans":
		if !s.App.DB.Writable() {
			s.done(w, r, "/admin/storage", "", errors.New("this instance is read-only"))
			return
		}
		err := s.App.RunTask(act)
		s.done(w, r, "/admin/storage", "Started. Refresh this page to see the result.", err)
	default:
		s.done(w, r, "/admin/storage", "", errors.New("unknown action"))
	}
}

func (s *Server) adminEmbed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := s.App.Index.Status(ctx)
	var words sql.NullInt64
	s.App.DB.Read().QueryRowContext(ctx, `SELECT sum(words) FROM pages`).Scan(&words)
	price, _ := strconv.ParseFloat(s.App.Settings.Get("embed.price"), 64)
	tokens := float64(words.Int64) * 1.4
	s.adminPage(w, r, "admin_embed", "Search by meaning", "embeddings", map[string]any{"Groups": s.group("embed"), "Index": st, "Tokens": int64(tokens), "Cost": fmt.Sprintf("%.2f", tokens/1e6*price), "Status": s.App.Index.EmbedStatus()})
}

type jobRow struct {
	ID                    int64
	Kind, Key, State, Err string
	Priority, Attempts    int
	At                    time.Time
}

func (s *Server) jobRows(ctx context.Context, where string, args ...any) ([]jobRow, error) {
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT id,kind,key,state,error,priority,attempts,coalesce(finished_at,started_at,run_at) FROM jobs WHERE `+where+` ORDER BY 8 DESC LIMIT 100`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []jobRow
	for rows.Next() {
		var j jobRow
		var at int64
		if err := rows.Scan(&j.ID, &j.Kind, &j.Key, &j.State, &j.Err, &j.Priority, &j.Attempts, &at); err != nil {
			return nil, err
		}
		j.At = time.Unix(at, 0)
		j.Err = model.Trunc(j.Err, 300)
		out = append(out, j)
	}
	return out, rows.Err()
}

// nameJobs says what each job is about: a source, or a document.
func (s *Server) nameJobs(r *http.Request, js []jobRow) {
	names := s.sourceNames(r)
	for i, j := range js {
		key, rest, _ := strings.Cut(j.Key, "|")
		if n := names[key]; n != "" {
			js[i].Key = strings.TrimSuffix(n+", "+rest, ", ")
			continue
		}
		sha, page, _ := strings.Cut(j.Key, ":")
		var title string
		s.App.DB.Read().QueryRowContext(r.Context(), `SELECT title FROM documents WHERE id=(SELECT document_id FROM document_files WHERE sha256=? LIMIT 1) OR (?='parse' AND id=CAST(? AS INTEGER)) LIMIT 1`, sha, j.Kind, j.Key).Scan(&title)
		if title != "" {
			js[i].Key = title
			if page != "" {
				js[i].Key += ", page " + page
			}
		}
	}
}

func (s *Server) adminSystem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type kc struct {
		Kind, State string
		N           int
	}
	var kinds []kc
	rows, err := s.App.DB.Read().QueryContext(ctx, `SELECT kind,state,count(*) FROM jobs GROUP BY 1,2 ORDER BY 1,2`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var k kc
		rows.Scan(&k.Kind, &k.State, &k.N)
		kinds = append(kinds, k)
	}
	rows.Close()
	failed, _ := s.jobRows(ctx, `state='failed'`)
	running, _ := s.jobRows(ctx, `state='running'`)
	s.nameJobs(r, running)
	s.nameJobs(r, failed)
	type al struct {
		At                        time.Time
		Actor, Action, Detail, IP string
	}
	var audit []al
	rows, err = s.App.DB.Read().QueryContext(ctx, `SELECT at,actor,action,detail,ip FROM audit_log ORDER BY id DESC LIMIT 200`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var a al
		var at int64
		rows.Scan(&at, &a.Actor, &a.Action, &a.Detail, &a.IP)
		a.At = time.Unix(at, 0)
		audit = append(audit, a)
	}
	rows.Close()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.adminPage(w, r, "admin_system", "System", "system", map[string]any{"Kinds": kinds, "Failed": failed, "Running": running, "Audit": audit, "Go": runtime.Version(), "Mem": int64(ms.Sys), "Up": time.Since(s.App.Started).Round(time.Second), "Cfg": s.App.Cfg, "Groups": s.group("notices", "agent"), "AgentSeen": s.App.Relay.Seen(), "AgentOn": s.App.Settings.Bool("agent.enabled")})
}

func (s *Server) adminSystemAct(w http.ResponseWriter, r *http.Request) {
	var err error
	msg := "Done."
	switch r.FormValue("action") {
	case "retry":
		var n int64
		n, err = s.App.Queue.Retry(r.Context(), r.FormValue("kind"))
		msg = fmt.Sprintf("%d jobs queued again.", n)
	case "clear":
		err, msg = s.App.DB.Exec(r.Context(), `DELETE FROM jobs WHERE state='failed'`), "Failed jobs removed."
	}
	s.audit(r, "jobs "+r.FormValue("action"), r.FormValue("kind"))
	s.done(w, r, "/admin/system", msg, err)
}

var _ = secret.Token
