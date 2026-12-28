// Package runner schedules sources: discovery, backfill, the source check and
// the drift alarm.
package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

// Runner owns the sources table.
type Runner struct {
	DB       *db.DB
	Lib      *library.Library
	Queue    *jobs.Queue
	Client   *httpx.Client
	Settings *settings.Settings
	Log      *slog.Logger
}

// Row is a source as stored.
type Row struct {
	Key, Kind, Name string
	Enabled         bool
	Every           time.Duration
	Delay           time.Duration
	Config          map[string]string
	Cursor          string
	Backfill        Backfill
	LastRun, LastOK time.Time
	LastNew         time.Time
	LastError       string
	LastCount       int
	Alarm           string
	Failures        int       // runs that failed in a row
	RetryAt         time.Time // when to try again after them
}

// Backfill is the state of a walk through history.
type Backfill struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Cursor  string `json:"cursor"`
	Running bool   `json:"running"`
	Done    bool   `json:"done"`
	Chunks  int    `json:"chunks"`
	Added   int    `json:"added"`
}

// Ensure adds rows for built-in sources that are new in this version.
func (r *Runner) Ensure(ctx context.Context) error {
	return r.DB.Write(ctx, func(tx *sql.Tx) error {
		for _, s := range sources.All() {
			i := s.Info()
			if _, err := tx.ExecContext(ctx, `INSERT INTO sources(key,kind,name,enabled,schedule_minutes,delay_ms,created_at) VALUES(?,'builtin',?,0,?,?,?)
				ON CONFLICT(key) DO UPDATE SET name=excluded.name`, i.Key, i.Name, int(i.Schedule.Minutes()), i.Delay.Milliseconds(), time.Now().Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

const cols = `key,kind,name,enabled,schedule_minutes,delay_ms,config,cursor,backfill,last_run_at,last_ok_at,last_new_at,last_error,last_count,alarm,failures,retry_at`

func scan(s interface{ Scan(...any) error }) (Row, error) {
	var x Row
	var mins, delay int64
	var cfg, bf string
	var run, ok, nw sql.NullInt64
	var retry int64
	err := s.Scan(&x.Key, &x.Kind, &x.Name, &x.Enabled, &mins, &delay, &cfg, &x.Cursor, &bf, &run, &ok, &nw, &x.LastError, &x.LastCount, &x.Alarm, &x.Failures, &retry)
	x.RetryAt = time.Unix(retry, 0)
	x.Every, x.Delay = time.Duration(mins)*time.Minute, time.Duration(delay)*time.Millisecond
	json.Unmarshal([]byte(cfg), &x.Config)
	if x.Config == nil {
		x.Config = map[string]string{}
	}
	json.Unmarshal([]byte(bf), &x.Backfill)
	t := func(n sql.NullInt64) time.Time {
		if !n.Valid {
			return time.Time{}
		}
		return time.Unix(n.Int64, 0)
	}
	x.LastRun, x.LastOK, x.LastNew = t(run), t(ok), t(nw)
	return x, err
}

// Rows lists every source.
func (r *Runner) Rows(ctx context.Context) ([]Row, error) {
	rows, err := r.DB.Read().QueryContext(ctx, `SELECT `+cols+` FROM sources ORDER BY enabled DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		x, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Row returns one source.
func (r *Runner) Row(ctx context.Context, key string) (Row, error) {
	return scan(r.DB.Read().QueryRowContext(ctx, `SELECT `+cols+` FROM sources WHERE key=?`, key))
}

// Resolve finds the code for a source.
func (r *Runner) Resolve(ctx context.Context, key string) (sources.Source, *sources.Env, error) {
	row, err := r.Row(ctx, key)
	if err != nil {
		return nil, nil, fmt.Errorf("unknown source %q", key)
	}
	s, err := r.source(row)
	if err != nil {
		return nil, nil, err
	}
	return s, r.Env(row), nil
}

func (r *Runner) source(row Row) (sources.Source, error) {
	if row.Kind == "builtin" {
		s, ok := sources.Get(row.Key)
		if !ok {
			return nil, fmt.Errorf("source %q is not in this version", row.Key)
		}
		return s, nil
	}
	return sources.Custom{Key: row.Key, Name: row.Name, Type: row.Kind, Config: row.Config, Every: row.Every, Delay: row.Delay}, nil
}

// Env is what a source may use.
func (r *Runner) Env(row Row) *sources.Env {
	if s, err := r.source(row); err == nil {
		for _, a := range []string{s.Info().Home, s.Info().Check} {
			if u, err := url.Parse(a); err == nil && u.Hostname() != "" && row.Delay > 0 {
				r.Client.SetDelay(u.Hostname(), row.Delay)
			}
		}
	}
	return &sources.Env{Client: r.Client, Log: r.Log.With("source", row.Key), Config: row.Config, Get: r.Settings.Get, Now: time.Now}
}

type runJob struct {
	Key string `json:"key"`
	// Timer marks a run nobody asked for. It is dropped if the source is no
	// longer due, as when it ran while this waited.
	Timer bool `json:"timer,omitempty"`
}

// RegisterJobs connects discovery and backfill to the queue.
func (r *Runner) RegisterJobs() {
	r.Queue.Register("discover", func() int { return 4 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p runJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return r.discover(ctx, p)
	})
	r.Queue.Register("backfill", func() int { return 2 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p runJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return r.backfill(ctx, p.Key)
	})
	// History is walked until it is done, however often a site is down.
	r.Queue.Attempts("backfill", 1000)
	r.Queue.Limit("backfill", runMost)
	r.Queue.Register("check", func() int { return 3 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p runJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		_, err := r.Check(ctx, p.Key)
		return err
	})
	// A download outlasts a night of its site being down.
	r.Queue.Attempts("fetch", 12)
	r.Queue.Limit("fetch", 30*time.Minute)
}

// Schedule runs until ctx ends, queueing whatever is due.
func (r *Runner) Schedule(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		rows, err := r.Rows(ctx)
		if err == nil {
			for _, x := range rows {
				if !x.Enabled {
					continue
				}
				if x.due() {
					r.Queue.Enqueue(ctx, "discover", x.Key, runJob{Key: x.Key, Timer: true}, jobs.Opt{Attempts: 1, Keep: true})
				}
				if x.Backfill.Running && !x.Backfill.Done {
					r.Queue.Enqueue(ctx, "backfill", x.Key, runJob{Key: x.Key}, jobs.Opt{Priority: -5, Keep: true})
				}
				r.watch(ctx, x)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunNow queues a discovery a person asked for. It runs even if the source is
// waiting after a failure.
func (r *Runner) RunNow(ctx context.Context, key string) error {
	return r.Queue.Enqueue(ctx, "discover", key, runJob{Key: key}, jobs.Opt{Attempts: 1, Priority: 50})
}

// watch raises the "nothing new" alarm.
func (r *Runner) watch(ctx context.Context, x Row) {
	days := r.Settings.Int("fetch.alarmdays")
	quiet := !x.LastNew.IsZero() && time.Since(x.LastNew) > time.Duration(days)*24*time.Hour
	want := x.Alarm
	switch {
	case quiet && x.Alarm == "":
		want = fmt.Sprintf("nothing new for %d days", days)
	case !quiet && strings.HasPrefix(x.Alarm, "nothing new"):
		want = ""
	}
	if want != x.Alarm {
		r.DB.Exec(ctx, `UPDATE sources SET alarm=? WHERE key=?`, want, x.Key)
	}
}

func (r *Runner) discover(ctx context.Context, p runJob) error {
	key := p.Key
	row, err := r.Row(ctx, key)
	if err != nil {
		return jobs.Permanent{Err: err}
	}
	if p.Timer && (!row.Enabled || !row.due()) {
		return nil
	}
	src, err := r.source(row)
	if err != nil {
		return jobs.Permanent{Err: err}
	}
	work := ctx
	ctx, cancel := context.WithTimeout(ctx, runMost)
	defer cancel()
	if !p.Timer {
		ctx = httpx.Insist(ctx)
	}
	start := time.Now()
	g, err := r.Lib.NewIngester(ctx, src.Info(), false)
	if err != nil {
		return err
	}
	var next string
	if tb, ok := src.(sources.Tables); ok {
		var n int
		n, err = r.tables(ctx, tb, row)
		g.Found, next = n, row.Cursor
		if err == nil {
			g.Added = 0
		}
	} else if ps, ok := src.(sources.ProvisionSource); ok {
		g.Found, g.Added, next, err = r.provisions(ctx, ps, row)
	} else {
		next, err = src.Discover(ctx, r.Env(row), row.Cursor, func(it sources.Item) error { return g.Emit(ctx, it) })
	}
	if work.Err() != nil {
		return work.Err()
	}
	moved := g.Added > 0 || g.Found > 0 && next != row.Cursor
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("stopped after %s so that others get a turn: %w", runMost, err)
	}
	alarm, msg := "", ""
	if err != nil {
		msg, alarm = err.Error(), refusal(err)
	}
	if err == nil && g.Found == 0 {
		alarm = "the last run found nothing at all"
	}
	// Titles and dates missing from most rows is also drift.
	done := time.Now()
	now := done.Unix()
	failures, retry := after(row, err, moved, done)
	// The run's own context may have ended. A run that used up its time must
	// still be recorded, or it starts again at once and never gets further.
	ctx = work
	werr := r.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `INSERT INTO source_runs(source,mode,started_at,finished_at,found,added,error) VALUES(?,'discover',?,?,?,?,?)`, key, start.Unix(), now, g.Found, g.Added, msg); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `DELETE FROM source_runs WHERE source=? AND id NOT IN (SELECT id FROM source_runs WHERE source=? ORDER BY id DESC LIMIT 200)`, key, key); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `UPDATE sources SET cursor=?, last_run_at=?, last_ok_at=CASE WHEN ?='' THEN ? ELSE last_ok_at END,
			last_new_at=CASE WHEN ?>0 THEN ? ELSE last_new_at END, last_error=?, last_count=?, alarm=?, failures=?, retry_at=? WHERE key=?`,
			next, start.Unix(), msg, now, g.Added, now, msg, g.Found, alarm, failures, retry.Unix(), key)
		return e
	})
	r.Queue.Wake("fetch")
	if err != nil {
		r.Log.Warn("source run failed", "source", key, "failures", failures, "found", g.Found, "added", g.Added, "retry", retry.Sub(done).Round(time.Second), "err", err)
	}
	// The schedule retries, so a failed run that is recorded is a finished job.
	return werr
}

func (r *Runner) tables(ctx context.Context, tb sources.Tables, row Row) (int, error) {
	t, err := tb.LoadTables(ctx, r.Env(row))
	if err != nil {
		return 0, err
	}
	n := len(t.HSN) + len(t.Rates)
	return n, r.DB.Write(ctx, func(tx *sql.Tx) error {
		if len(t.HSN) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM hsn_codes`); err != nil {
				return err
			}
			st, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO hsn_codes(code,type,description) VALUES(?,?,?)`)
			if err != nil {
				return err
			}
			defer st.Close()
			for _, h := range t.HSN {
				if _, err := st.ExecContext(ctx, h.Code, h.Type, h.Description); err != nil {
					return err
				}
			}
		}
		if len(t.Rates) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM gst_rates`); err != nil {
				return err
			}
			for _, x := range t.Rates {
				d, _ := json.Marshal(x.Detail)
				if _, err := tx.ExecContext(ctx, `INSERT INTO gst_rates(kind,heading,description,rate,detail) VALUES(?,?,?,?,?)`, x.Kind, x.Heading, x.Description, x.Rate, string(d)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// provisions stores the text of Acts, keeping a version when it changes. next
// is where an unfinished run goes on.
func (r *Runner) provisions(ctx context.Context, ps sources.ProvisionSource, row Row) (found, changed int, next string, err error) {
	acts := map[string]int64{}
	today := time.Now().In(r.Settings.Location()).Format("2006-01-02")
	next, err = ps.LoadProvisions(ctx, r.Env(row), row.Cursor, func(a sources.ActText, p sources.Provision) error {
		found++
		return r.DB.Write(ctx, func(tx *sql.Tx) error {
			id := acts[a.Slug]
			if id == 0 {
				if err := tx.QueryRowContext(ctx, `INSERT INTO acts(slug,title,short,law,kind,url,updated_at) VALUES(?,?,?,?,?,?,?)
					ON CONFLICT(slug) DO UPDATE SET title=excluded.title, short=excluded.short, url=excluded.url, updated_at=excluded.updated_at RETURNING id`, a.Slug, a.Title, a.Short, a.Law, a.Kind, a.URL, time.Now().Unix()).Scan(&id); err != nil {
					return err
				}
				acts[a.Slug] = id
			}
			var pid int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO provisions(act_id,number,heading,chapter,position) VALUES(?,?,?,?,?)
				ON CONFLICT(act_id,number) DO UPDATE SET heading=excluded.heading, chapter=excluded.chapter, position=excluded.position RETURNING id`, id, p.Number, p.Heading, p.Chapter, p.Position).Scan(&pid); err != nil {
				return err
			}
			h := secret.Hash(p.Body)
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO provision_versions(provision_id,body,hash,seen_on) VALUES(?,?,?,?)`, pid, p.Body, h, today)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed++
			}
			_, err = tx.ExecContext(ctx, `UPDATE provisions SET current_version=(SELECT id FROM provision_versions WHERE provision_id=? AND hash=?) WHERE id=?`, pid, h, pid)
			return err
		})
	})
	return found, changed, next, err
}

func (r *Runner) backfill(ctx context.Context, key string) error {
	row, err := r.Row(ctx, key)
	if err != nil {
		return jobs.Permanent{Err: err}
	}
	b := row.Backfill
	if !row.Enabled || !b.Running || b.Done {
		return nil
	}
	src, err := r.source(row)
	if err != nil {
		return jobs.Permanent{Err: err}
	}
	bf, ok := src.(sources.Backfiller)
	if !ok {
		return jobs.Permanent{Err: errors.New("this source has no history to walk")}
	}
	// New documents come first: wait while downloads are piling up.
	var waiting int
	r.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind='fetch' AND state='queued'`).Scan(&waiting)
	if waiting > 2000 {
		return jobs.Later{After: 5 * time.Minute, Why: fmt.Sprintf("%d downloads are queued", waiting)}
	}
	g, err := r.Lib.NewIngester(ctx, src.Info(), true)
	if err != nil {
		return err
	}
	next, done, err := bf.Backfill(ctx, r.Env(row), b.From, b.To, b.Cursor, func(it sources.Item) error { return g.Emit(ctx, it) })
	if err != nil {
		return err
	}
	return r.DB.Write(ctx, func(tx *sql.Tx) error {
		// Re-read: admin may have paused or changed it meanwhile.
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT backfill FROM sources WHERE key=?`, key).Scan(&cur); err != nil {
			return err
		}
		var now Backfill
		json.Unmarshal([]byte(cur), &now)
		if now.From != b.From || now.To != b.To || now.Cursor != b.Cursor {
			return nil
		}
		now.Cursor, now.Done = next, done
		now.Chunks++
		now.Added += g.Added
		if done {
			now.Running = false
		}
		x, _ := json.Marshal(now)
		_, err := tx.ExecContext(ctx, `UPDATE sources SET backfill=?, last_new_at=CASE WHEN ?>0 THEN ? ELSE last_new_at END WHERE key=?`, string(x), g.Added, time.Now().Unix(), key)
		return err
	})
}

// SetBackfill starts, pauses or resets a walk through history.
func (r *Runner) SetBackfill(ctx context.Context, key, action, from, to string) error {
	row, err := r.Row(ctx, key)
	if err != nil {
		return err
	}
	src, err := r.source(row)
	if err != nil {
		return err
	}
	if _, ok := src.(sources.Backfiller); !ok {
		return errors.New("this source has no history to walk; its list already holds everything it offers")
	}
	b := row.Backfill
	switch action {
	case "pause":
		b.Running = false
	case "resume":
		b.Running = true
	case "start":
		from, to = model.ParseDate(from), model.ParseDate(to)
		if from == "" || to == "" || from > to {
			return errors.New("choose a start date before the end date")
		}
		b = Backfill{From: from, To: to, Running: true}
	default:
		return errors.New("unknown action")
	}
	x, _ := json.Marshal(b)
	if err := r.DB.ExecUrgent(ctx, `UPDATE sources SET backfill=? WHERE key=?`, string(x), key); err != nil || !b.Running || !row.Enabled {
		return err
	}
	// Now, even if it is waiting after a failure.
	return r.Queue.Enqueue(ctx, "backfill", key, runJob{Key: key}, jobs.Opt{Priority: -5})
}

// CanBackfill reports whether a source has history to walk.
func (r *Runner) CanBackfill(row Row) bool {
	s, err := r.source(row)
	if err != nil {
		return false
	}
	_, ok := s.(sources.Backfiller)
	return ok
}

// Info returns a source's description.
func (r *Runner) Info(row Row) sources.Info {
	s, err := r.source(row)
	if err != nil {
		return sources.Info{Key: row.Key, Name: row.Name}
	}
	return s.Info()
}

// CheckResult is one line of the source check page.
type CheckResult struct {
	Key, Name, URL, Detail string
	OK                     bool
	Status, Bytes, MS      int
	At                     time.Time
}

// CheckAll queues a check of every source.
func (r *Runner) CheckAll(ctx context.Context) error {
	rows, err := r.Rows(ctx)
	if err != nil {
		return err
	}
	for _, x := range rows {
		if err := r.Queue.Enqueue(ctx, "check", x.Key, runJob{Key: x.Key}, jobs.Opt{Attempts: 1, Priority: 50}); err != nil {
			return err
		}
	}
	return nil
}

// Check fetches one source's test address from this server.
func (r *Runner) Check(ctx context.Context, key string) (CheckResult, error) {
	row, err := r.Row(ctx, key)
	if err != nil {
		return CheckResult{}, err
	}
	src, err := r.source(row)
	if err != nil {
		return CheckResult{}, err
	}
	i := src.Info()
	c := CheckResult{Key: key, Name: i.Name, URL: i.Check, At: time.Now()}
	if i.Check == "" {
		c.URL = i.Home
	}
	ctx, cancel := context.WithTimeout(httpx.Insist(ctx), 90*time.Second)
	defer cancel()
	s := r.Client.Session()
	s.Limit = 64 << 20
	start := time.Now()
	res, err := s.Do(ctx, "GET", c.URL, nil, nil)
	c.MS = int(time.Since(start).Milliseconds())
	switch {
	case err != nil:
		c.Detail = err.Error()
	default:
		c.Status, c.Bytes = res.Status, len(res.Body)
		switch {
		case res.Status != 200:
			c.Detail = fmt.Sprintf("the site answered %d", res.Status)
		case i.CheckWant != "" && !strings.Contains(string(res.Body), i.CheckWant):
			c.Detail = "the page opened but does not look as expected"
			if httpx.LooksBlocked(res.Body) {
				c.Detail = "the site refused this server"
			}
		default:
			c.OK, c.Detail = true, "works"
		}
	}
	return c, r.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO source_checks(key,name,url,ok,status,bytes,ms,detail,checked_at) VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET name=excluded.name,url=excluded.url,ok=excluded.ok,status=excluded.status,bytes=excluded.bytes,ms=excluded.ms,detail=excluded.detail,checked_at=excluded.checked_at`,
		c.Key, c.Name, c.URL, c.OK, c.Status, c.Bytes, c.MS, c.Detail, c.At.Unix())
}

// Checks returns the last results.
func (r *Runner) Checks(ctx context.Context) ([]CheckResult, error) {
	rows, err := r.DB.Read().QueryContext(ctx, `SELECT key,name,url,ok,status,bytes,ms,detail,checked_at FROM source_checks ORDER BY ok, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckResult
	for rows.Next() {
		var c CheckResult
		var at int64
		if err := rows.Scan(&c.Key, &c.Name, &c.URL, &c.OK, &c.Status, &c.Bytes, &c.MS, &c.Detail, &at); err != nil {
			return nil, err
		}
		c.At = time.Unix(at, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Update saves admin's settings for a source.
func (r *Runner) Update(ctx context.Context, key string, enabled bool, every, delay time.Duration) error {
	if every < 5*time.Minute || every > 30*24*time.Hour {
		return errors.New("the schedule must be between 5 minutes and 30 days")
	}
	if delay < 500*time.Millisecond || delay > 5*time.Minute {
		return errors.New("the delay between requests must be between 0.5 seconds and 5 minutes")
	}
	return r.DB.ExecUrgent(ctx, `UPDATE sources SET enabled=?, schedule_minutes=?, delay_ms=?, retry_at=0 WHERE key=?`, enabled, int(every.Minutes()), delay.Milliseconds(), key)
}

// SetOptions stores the settings only this source has.
func (r *Runner) SetOptions(ctx context.Context, key string, v map[string]string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.DB.ExecUrgent(ctx, `UPDATE sources SET config=? WHERE key=?`, string(b), key)
}

// SaveCustom adds or changes a source made in admin.
func (r *Runner) SaveCustom(ctx context.Context, key, kind, name string, cfg map[string]string) (string, error) {
	if kind != "feed" && kind != "listing" {
		return "", errors.New("choose feed or listing")
	}
	if name = model.Clean(name); name == "" {
		return "", errors.New("a name is needed")
	}
	if key == "" {
		key = "x-" + model.Slug(name, 40)
	}
	if !strings.HasPrefix(key, "x-") {
		return "", errors.New("built-in sources cannot be edited this way")
	}
	b, _ := json.Marshal(cfg)
	return key, r.DB.ExecUrgent(ctx, `INSERT INTO sources(key,kind,name,enabled,schedule_minutes,delay_ms,config,created_at) VALUES(?,?,?,0,240,2000,?,?)
		ON CONFLICT(key) DO UPDATE SET kind=excluded.kind, name=excluded.name, config=excluded.config`, key, kind, name, string(b), time.Now().Unix())
}

// DeleteCustom removes a source made in admin. Its documents stay.
func (r *Runner) DeleteCustom(ctx context.Context, key string) error {
	return r.DB.ExecUrgent(ctx, `DELETE FROM sources WHERE key=? AND kind<>'builtin'`, key)
}
