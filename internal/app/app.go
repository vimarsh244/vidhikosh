// Package app wires everything together.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/agent"
	"github.com/vimarsh244/vidhikosh/internal/alerts"
	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/disk"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/notices"
	"github.com/vimarsh244/vidhikosh/internal/replica"
	"github.com/vimarsh244/vidhikosh/internal/runner"
	"github.com/vimarsh244/vidhikosh/internal/search"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// App is one running instance.
type App struct {
	Cfg      config.Config
	Version  string
	Log      *slog.Logger
	DB       *db.DB
	Settings *settings.Settings
	Store    storage.Store
	Replica  *replica.Manager
	Queue    *jobs.Queue
	Client   *httpx.Client
	Lib      *library.Library
	Index    *search.Index
	Runner   *runner.Runner
	Alerts   *alerts.Service
	Relay    *agent.Relay
	Notices  *notices.Service // nil unless NOTICES_ENABLED
	Started  time.Time
	// Background runs while this instance is the writer.
	Background []func(ctx context.Context)
	Fatal      chan error
	inUse      *os.File // holds CacheDir for this copy of the app

	wg     sync.WaitGroup
	cancel context.CancelFunc
	run    context.Context
	busy   sync.Map
	mirror storage.Store // replaced in tests
}

// New builds an App without starting it.
func New(cfg config.Config, version string, log *slog.Logger) (*App, error) {
	a := &App{Cfg: cfg, Version: version, Log: log, DB: db.New(), Fatal: make(chan error, 1), Started: time.Now()}
	a.Settings = settings.New(a.DB, cfg.SecretKey)
	a.Relay = agent.NewRelay(a.Settings.Get)
	if err := os.MkdirAll(cfg.CacheDir, 0o750); err != nil {
		return nil, err
	}
	if cfg.StorageDriver == "s3" {
		dir, f, err := disk.Own(cfg.CacheDir)
		if err != nil {
			return nil, err
		}
		if dir != cfg.CacheDir {
			log.Info("another copy of the app is using the cache folder; using one beside it", "folder", dir)
		}
		cfg.CacheDir, a.Cfg.CacheDir, a.inUse = dir, dir, f
	}
	// What a crash left half done.
	for _, p := range []string{"mirror-*", "export-*", "search/snapshot.tmp*", "search/*.dl", "*/restore-test-*", "*/*/restore-test-*"} {
		old, _ := filepath.Glob(filepath.Join(cfg.CacheDir, p))
		for _, f := range old {
			os.RemoveAll(f)
		}
	}
	o := replica.Options{DB: a.DB, Dir: filepath.Join(cfg.LiveDir(), "db"), Log: log}
	if cfg.DBDir != "" {
		a.DB.Pin = log
		o.Saved = filepath.Join(cfg.CacheDir, "saved")
	}
	var bucket storage.Store
	if cfg.StorageDriver == "s3" {
		s3 := storage.NewS3(cfg.S3)
		a.Store, bucket, o.Store, o.Client = s3, s3, s3, replica.S3Client(cfg.S3)
	} else {
		l, err := storage.NewLocal(filepath.Join(cfg.CacheDir, "store"))
		if err != nil {
			return nil, err
		}
		a.Store = l
	}
	var err error
	if a.Client, err = httpx.New(httpx.Options{UserAgent: cfg.FetchUserAgent, Relay: a.Relay}); err != nil {
		return nil, err
	}
	a.Queue = jobs.New(a.DB, log)
	a.Lib = &library.Library{DB: a.DB, Store: a.Store, Cache: storage.NewCache(a.Store, filepath.Join(cfg.CacheDir, "objects"), 2<<30),
		Queue: a.Queue, Client: a.Client, Settings: a.Settings, Log: log, OCRSlots: cfg.OCRWorkers}
	a.Index = search.New(filepath.Join(cfg.CacheDir, "search"), a.Lib, bucket, log)
	a.Lib.OnChange = a.Index.Wake
	a.Runner = &runner.Runner{DB: a.DB, Lib: a.Lib, Queue: a.Queue, Client: a.Client, Settings: a.Settings, Log: log}
	a.Lib.RegisterJobs(a.Runner.Resolve)
	a.Runner.RegisterJobs()
	a.Alerts = alerts.New(a.DB, a.Settings, a.Index, a.Lib, cfg.BaseURL, log)
	o.Settings = func() replica.SyncSettings {
		return replica.SyncSettings{Interval: a.Settings.Duration("sync.interval"), Urgent: a.Settings.Bool("sync.urgent")}
	}
	o.OnOpen = func() {
		if err := a.Settings.Load(context.Background()); err != nil {
			log.Error("cannot read settings", "err", err)
		}
		a.Index.Wake()
	}
	o.OnWriter = a.writer
	o.Fatal = func(err error) {
		select {
		case a.Fatal <- err:
		default:
		}
	}
	a.Replica = replica.New(o)
	if cfg.NoticesEnabled {
		if a.Notices, err = notices.New(cfg, log.With("module", "notices"), o.Settings, o.Fatal, a.remind); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Start opens the database and begins work.
func (a *App) Start(ctx context.Context) error {
	// The search index does not need the database to open, and either may take
	// half a minute to come from the bucket.
	index := make(chan error, 1)
	go func() { index <- a.Index.Open(ctx) }()
	if err := a.Replica.Start(ctx); err != nil {
		return err
	}
	if a.Notices != nil {
		if err := a.Notices.Replica.Start(ctx); err != nil {
			return fmt.Errorf("notices: %w", err)
		}
	}
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.run, a.cancel = run, cancel
	if err := <-index; err != nil {
		return fmt.Errorf("search index: %w", err)
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		// A brand new bucket's follower has no database until the writer syncs.
		for a.DB.Path() == "" {
			select {
			case <-run.Done():
				return
			case <-time.After(time.Second):
			}
		}
		a.Index.Run(run)
	}()
	return nil
}

func (a *App) writer(ctx context.Context) {
	if err := a.Runner.Ensure(ctx); err != nil {
		a.Log.Error("cannot register sources", "err", err)
	}
	var wg sync.WaitGroup
	for _, f := range append([]func(context.Context){a.Queue.Run, a.Runner.Schedule, a.periodic, a.Index.EmbedLoop, a.Alerts.Run}, a.Background...) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(ctx)
		}()
	}
	wg.Wait()
}

// periodic runs the slow maintenance work.
func (a *App) periodic(ctx context.Context) {
	last := func(k string) time.Time {
		t, _ := time.Parse(time.RFC3339, a.Settings.State(ctx, k))
		return t
	}
	do := func(k string, every time.Duration, f func(context.Context) error) {
		if every <= 0 || time.Since(last(k)) < every {
			return
		}
		if _, busy := a.busy.LoadOrStore(k, true); busy {
			return
		}
		defer a.busy.Delete(k)
		a.record(ctx, k, f(ctx))
	}
	do("duedates", 24*time.Hour, a.dueDates)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if a.Cfg.StorageDriver == "s3" {
			do("snapshot", a.Settings.Duration("sync.search"), a.Index.Snapshot)
			do("restoretest", a.Settings.Duration("sync.restoretest"), a.RestoreTest)
		}
		if a.Cfg.Mirror.Configured() {
			do("mirror", a.Settings.Duration("sync.mirror"), a.MirrorBucket)
		}
		do("parquet", a.Settings.Duration("sync.parquet"), a.ExportParquet)
		do("orphans", 7*24*time.Hour, a.CheckOrphans)
		do("duedates", 24*time.Hour, a.dueDates)
		do("tidy", 24*time.Hour, a.tidy)
		if a.Settings.Get("imap.host") != "" {
			do("mail", 10*time.Minute, a.ReadMail)
		}
	}
}

// RestoreTest restores the replica to a scratch file and checks it.
func (a *App) RestoreTest(ctx context.Context) error {
	n, err := a.Replica.RestoreTest(ctx)
	if err != nil {
		return err
	}
	a.Settings.SetState(ctx, "restoretest.size", fmt.Sprint(n))
	return nil
}

// dueDates keeps a year of usual dates ahead.
func (a *App) dueDates(ctx context.Context) error {
	_, err := a.Lib.GenerateDue(ctx, time.Now().In(a.Settings.Location()), 13)
	return err
}

// tidy trims logs and superseded change records.
func (a *App) tidy(ctx context.Context) error {
	now := time.Now()
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`DELETE FROM sessions WHERE expires_at<?`, now.Unix()},
		{`DELETE FROM oauth_codes WHERE expires_at<?`, now.Add(-24 * time.Hour).Unix()},
		{`DELETE FROM oauth_tokens WHERE expires_at<?`, now.Add(-30 * 24 * time.Hour).Unix()},
		{`DELETE FROM search_history WHERE at<?`, now.AddDate(0, -6, 0).Unix()},
		{`DELETE FROM audit_log WHERE at<?`, now.AddDate(-2, 0, 0).Unix()},
		// An index older than this is rebuilt rather than caught up.
		{`DELETE FROM change_log WHERE at<? AND seq<(SELECT max(seq) FROM change_log)`, now.AddDate(0, 0, -30).UnixNano()},
	} {
		if err := a.DB.Exec(ctx, q.sql, q.arg); err != nil {
			return err
		}
	}
	return nil
}

// Stop finishes background work, syncs and releases the lease.
func (a *App) Stop(ctx context.Context) error {
	err := a.Replica.Stop(ctx)
	if a.Notices != nil {
		err = errors.Join(err, a.Notices.Replica.Stop(ctx))
	}
	if a.cancel != nil {
		a.cancel()
	}
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		err = errors.Join(err, errors.New("the search index did not stop in time"))
	}
	a.Index.Close()
	if err == nil {
		// Only now is it certain that the database holds all that the index does.
		a.Index.Keep()
	}
	if a.inUse != nil {
		a.inUse.Close()
	}
	return err
}
