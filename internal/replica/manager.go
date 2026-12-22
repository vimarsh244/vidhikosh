// Package replica keeps app.db durable in the bucket and makes sure only one
// container writes it.
//
// Every writer lease has a generation number and replicates to its own path,
// db/app/<generation>/. A marker object names the generation to restore from.
// A container that wrongly believes it is still the writer can therefore only
// add to its own, abandoned, path: it can never damage the live replica.
package replica

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"
	ls3 "github.com/benbjohnson/litestream/s3"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// Role is what this container may do with the database.
type Role string

// Roles.
const (
	Starting Role = "starting"
	Follower Role = "read-only follower"
	Writer   Role = "writer"
	Stopped  Role = "stopped"
)

// SyncSettings come from admin and may change at any time.
type SyncSettings struct {
	Interval time.Duration
	Urgent   bool // sync within a few seconds of changes people cannot redo
}

// Options configure a Manager.
type Options struct {
	DB    *db.DB
	Dir   string
	Store storage.Store // nil: no bucket, local disk is the durable copy
	// Client opens a Litestream client for a key prefix in the bucket.
	Client   func(prefix string) litestream.ReplicaClient
	TTL      time.Duration
	Settings func() SyncSettings
	// OnWriter runs after this instance may write. ctx ends when it may not.
	OnWriter func(ctx context.Context)
	// OnOpen runs whenever a new database file is in place.
	OnOpen func()
	// Fatal is called if taking over fails in a way that needs a person.
	Fatal func(error)
	Log   *slog.Logger
	// KeepGenerations is how long abandoned generations are kept.
	KeepGenerations time.Duration
	// UrgentDelay groups urgent changes into one sync.
	UrgentDelay time.Duration
}

// Status is shown in admin.
type Status struct {
	Role        Role
	Since       time.Time // when it took this role
	Owner       string
	Generation  int64
	Replicated  bool
	Conditional bool
	LastSync    time.Time
	LastError   string
	Unsynced    int64
	OldestDirty time.Time
	Syncs       int64
	Holder      Lease
}

// Manager owns the database life cycle.
type Manager struct {
	o      Options
	lease  *leaser
	marker Marker
	lock   *os.File

	mu        sync.Mutex
	st        Status
	syncStart time.Time
	ls        *litestream.Store
	lsdb      *litestream.DB
	synced    int64
	dirtyAt   time.Time
	syncMu    sync.Mutex

	writerCancel context.CancelFunc
	writerDone   chan struct{}
	stop         context.CancelFunc
	done         chan struct{}
}

// S3Client builds the Litestream client for a bucket.
func S3Client(c config.S3) func(string) litestream.ReplicaClient {
	return func(prefix string) litestream.ReplicaClient {
		x := ls3.NewReplicaClient()
		x.AccessKeyID, x.SecretAccessKey = c.AccessKey, c.SecretKey
		x.Bucket, x.Region, x.Endpoint = c.Bucket, c.Region, c.Endpoint
		x.ForcePathStyle = c.PathStyle
		x.Path = prefix
		if c.Prefix != "" {
			x.Path = c.Prefix + "/" + prefix
		}
		if strings.Contains(c.Endpoint, "r2.cloudflarestorage.com") {
			x.Concurrency = ls3.DefaultR2Concurrency
		}
		return x
	}
}

// FileClient replicates to a directory, for tests.
func FileClient(dir string) func(string) litestream.ReplicaClient {
	return func(prefix string) litestream.ReplicaClient {
		return file.NewReplicaClient(filepath.Join(dir, filepath.FromSlash(prefix)))
	}
}

// New builds a Manager.
func New(o Options) *Manager {
	if o.TTL == 0 {
		o.TTL = 30 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.KeepGenerations == 0 {
		o.KeepGenerations = 7 * 24 * time.Hour
	}
	if o.UrgentDelay == 0 {
		o.UrgentDelay = 3 * time.Second
	}
	b := make([]byte, 6)
	rand.Read(b)
	host, _ := os.Hostname()
	owner := host + "-" + hex.EncodeToString(b)
	return &Manager{o: o, st: Status{Role: Starting, Owner: owner, Replicated: o.Store != nil}}
}

// Status returns a snapshot for admin.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.st
	if s.Role == Writer {
		s.Unsynced = m.o.DB.Changes() - m.synced
		if s.Unsynced > 0 {
			s.OldestDirty = m.dirtyAt
		}
	}
	return s
}

func (m *Manager) set(f func(*Status)) {
	m.mu.Lock()
	f(&m.st)
	m.mu.Unlock()
}

// Start opens the database, as writer if possible, else as a follower. It
// returns an error only when it would be unsafe to continue.
func (m *Manager) Start(ctx context.Context) error {
	if err := os.MkdirAll(m.o.Dir, 0o750); err != nil {
		return err
	}
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	m.stop, m.done = cancel, make(chan struct{})
	if m.o.Store == nil {
		if err := m.startLocal(ctx); err != nil {
			cancel()
			return err
		}
		m.becameWriter(run)
		close(m.done)
		return nil
	}
	cond, err := probe(ctx, m.o.Store, m.st.Owner)
	if err != nil {
		cancel()
		return err
	}
	if !cond {
		m.o.Log.Warn("the bucket does not enforce conditional writes; stop the old container before starting a new one")
	}
	m.set(func(s *Status) { s.Conditional = cond })
	m.lease = &leaser{store: m.o.Store, owner: m.st.Owner, ttl: m.o.TTL, conditional: cond}
	m.cleanLocal("")
	l, err := m.lease.acquire(ctx)
	switch {
	case err == nil:
		if err := m.promote(ctx, run); err != nil {
			m.lease.release(context.WithoutCancel(ctx))
			cancel()
			return err
		}
	case errors.Is(err, errHeld):
		m.set(func(s *Status) { s.Role, s.Since, s.Holder = Follower, time.Now(), l })
		m.o.Log.Info("another instance is the writer; following", "holder", l.Owner)
		if err := m.follow(ctx); err != nil {
			cancel()
			return err
		}
	default:
		cancel()
		return fmt.Errorf("writer lease: %w", err)
	}
	go m.loop(run)
	return nil
}

func (m *Manager) startLocal(ctx context.Context) error {
	f, err := os.OpenFile(filepath.Join(m.o.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return err
	}
	// Wait for an old container on the same volume to finish.
	deadline := time.Now().Add(60 * time.Second)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			f.Close()
			return fmt.Errorf("another process is using %s", m.o.Dir)
		}
		time.Sleep(500 * time.Millisecond)
	}
	m.lock = f
	if err := m.o.DB.Use(filepath.Join(m.o.Dir, "app.db"), true, false); err != nil {
		return err
	}
	return m.o.DB.Migrate(ctx)
}

func (m *Manager) becameWriter(run context.Context) {
	ctx, cancel := context.WithCancel(run)
	m.mu.Lock()
	m.st.Role, m.st.Since = Writer, time.Now()
	m.writerCancel = cancel
	m.writerDone = make(chan struct{})
	done := m.writerDone
	m.mu.Unlock()
	if m.o.OnOpen != nil {
		m.o.OnOpen()
	}
	go func() {
		defer close(done)
		if m.o.OnWriter != nil {
			m.o.OnWriter(ctx)
		}
	}()
}

// readMarker returns the marker, or ok=false for a brand new bucket.
func (m *Manager) readMarker(ctx context.Context) (Marker, bool, error) {
	var x Marker
	b, _, err := storage.ReadAll(ctx, m.o.Store, markerKey, 1<<16)
	if errors.Is(err, storage.ErrNotFound) {
		stop := errors.New("found")
		err := m.o.Store.List(ctx, appPrefix, func(o storage.Object) error {
			// A crash between the very first sync and the marker leaves files
			// but no marker. Refuse rather than guess.
			return stop
		})
		if errors.Is(err, stop) {
			return x, false, fmt.Errorf("the bucket holds a database replica under %s but %s is missing; refusing to start empty over it. Restore the marker object, or remove that prefix if it is not wanted", appPrefix, markerKey)
		}
		return x, false, err
	}
	if err != nil {
		return x, false, err
	}
	if err := json.Unmarshal(b, &x); err != nil || x.Generation == 0 {
		return x, false, fmt.Errorf("%s is not readable; refusing to start", markerKey)
	}
	return x, true, nil
}

func genPrefix(g int64) string { return fmt.Sprintf("%s%010d", appPrefix, g) }

// localState remembers which generation the local file belongs to, so a plain
// restart can keep newer local data instead of restoring an older replica.
type localState struct {
	MarkerID   string `json:"marker_id"`
	Generation int64  `json:"generation"`
	File       string `json:"file"`
}

func (m *Manager) statePath() string { return filepath.Join(m.o.Dir, "state.json") }

func (m *Manager) readState() (s localState) {
	b, err := os.ReadFile(m.statePath())
	if err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

func (m *Manager) writeState(s localState) error {
	b, _ := json.Marshal(s)
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

func (m *Manager) restore(ctx context.Context, gen int64, out string) error {
	c := m.o.Client(genPrefix(gen))
	if err := c.Init(ctx); err != nil {
		return err
	}
	opt := litestream.NewRestoreOptions()
	opt.OutputPath = out
	return litestream.NewReplicaWithClient(nil, c).Restore(ctx, opt)
}

func (m *Manager) newLocalFile() string {
	b := make([]byte, 4)
	rand.Read(b)
	return filepath.Join(m.o.Dir, "app-"+hex.EncodeToString(b)+".db")
}

// cleanLocal removes local database files other than keep and the one named
// in the state file.
func (m *Manager) cleanLocal(keep string) {
	st := m.readState()
	ents, _ := os.ReadDir(m.o.Dir)
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "app-") && !strings.HasPrefix(n, ".app-") {
			continue
		}
		p := filepath.Join(m.o.Dir, n)
		if (keep != "" && strings.Contains(n, strings.TrimSuffix(filepath.Base(keep), ".db"))) ||
			(st.File != "" && strings.Contains(n, strings.TrimSuffix(st.File, ".db"))) {
			continue
		}
		if cur := m.o.DB.Path(); cur != "" && strings.Contains(n, strings.TrimSuffix(filepath.Base(cur), ".db")) {
			continue
		}
		os.RemoveAll(p)
	}
}

// follow opens a fresh read-only copy.
func (m *Manager) follow(ctx context.Context) error {
	mk, ok, err := m.readMarker(ctx)
	if err != nil {
		// The first writer may still be creating the bucket's first replica.
		m.o.Log.Warn("cannot read the marker yet", "err", err)
		return nil
	}
	if !ok {
		return nil
	}
	p := m.newLocalFile()
	if err := m.restore(ctx, mk.Generation, p); err != nil {
		return fmt.Errorf("restore a read-only copy: %w", err)
	}
	if err := m.o.DB.Use(p, false, false); err != nil {
		return err
	}
	m.marker = mk
	if m.o.OnOpen != nil {
		m.o.OnOpen()
	}
	time.AfterFunc(30*time.Second, func() { m.cleanLocal(p) })
	return nil
}

// promote runs with the lease held: restore, migrate, replicate, then write.
func (m *Manager) promote(ctx, run context.Context) error {
	gen, mine := m.lease.current.Generation, m.lease.current
	m.set(func(s *Status) { s.Holder = mine })
	// Keep the lease alive while restoring a large file.
	keepCtx, stopKeep := context.WithCancel(ctx)
	kept := make(chan error, 1)
	go func() {
		t := time.NewTicker(m.o.TTL / 3)
		defer t.Stop()
		for {
			select {
			case <-keepCtx.Done():
				kept <- nil
				return
			case <-t.C:
				if err := m.lease.renew(keepCtx); errors.Is(err, errHeld) {
					kept <- err
					return
				}
			}
		}
	}()
	err := m.open(ctx, gen)
	stopKeep()
	if lerr := <-kept; lerr != nil && err == nil {
		err = lerr
	}
	if err != nil {
		m.closeLitestream(ctx)
		m.o.DB.SetWritable(false)
		return err
	}
	m.set(func(s *Status) { s.Generation, s.Holder = gen, m.lease.current })
	m.becameWriter(run)
	m.o.Log.Info("this instance is the writer", "generation", gen)
	go m.prune(context.WithoutCancel(ctx))
	return nil
}

func (m *Manager) open(ctx context.Context, gen int64) error {
	mk, exists, err := m.readMarker(ctx)
	if err != nil {
		return err
	}
	var p string
	st := m.readState()
	local := filepath.Join(m.o.Dir, st.File)
	switch {
	case exists && st.File != "" && st.MarkerID == mk.ID && st.Generation == mk.Generation && fileExists(local):
		// We were the only writer of the marked generation, so the local file
		// is at least as new as the replica.
		p = local
		m.o.Log.Info("using the local database from before the restart", "generation", st.Generation)
	case exists:
		p = m.newLocalFile()
		t := time.Now()
		if err := m.restore(ctx, mk.Generation, p); err != nil {
			return fmt.Errorf("the bucket says a database exists (generation %d) but it could not be restored, so the app will not start empty over it: %w", mk.Generation, err)
		}
		m.o.Log.Info("database restored from the bucket", "generation", mk.Generation, "took", time.Since(t).Round(time.Millisecond))
	default:
		p = m.newLocalFile()
		b := make([]byte, 8)
		rand.Read(b)
		mk = Marker{ID: hex.EncodeToString(b), Created: time.Now().UTC()}
		m.o.Log.Info("the bucket is empty; starting a new database")
	}
	// A previous Litestream metadata directory belongs to another generation.
	os.RemoveAll(filepath.Join(filepath.Dir(p), "."+filepath.Base(p)+"-litestream"))
	if err := m.o.DB.Use(p, true, true); err != nil {
		return err
	}
	if err := m.o.DB.Migrate(ctx); err != nil {
		return err
	}
	if err := m.openLitestream(ctx, p, gen); err != nil {
		return fmt.Errorf("start replication: %w", err)
	}
	if err := m.Sync(ctx); err != nil {
		return fmt.Errorf("first sync of the new generation: %w", err)
	}
	mk.Generation, mk.Updated = gen, time.Now().UTC()
	// The lease is checked once more so a slow takeover cannot move the marker.
	if err := m.lease.renew(ctx); err != nil {
		return err
	}
	b, _ := json.Marshal(mk)
	if _, err := m.o.Store.Put(ctx, markerKey, b, "application/json", storage.Cond{}); err != nil {
		return err
	}
	m.marker = mk
	if err := m.writeState(localState{MarkerID: mk.ID, Generation: gen, File: filepath.Base(p)}); err != nil {
		return err
	}
	m.cleanLocal(p)
	return nil
}

func (m *Manager) openLitestream(ctx context.Context, path string, gen int64) error {
	d := litestream.NewDB(path)
	d.MonitorInterval = 0 // we decide when to sync
	d.CheckpointInterval = 0
	d.ShutdownSyncTimeout = 0
	c := m.o.Client(genPrefix(gen))
	r := litestream.NewReplicaWithClient(d, c)
	r.MonitorEnabled = false
	d.Replica = r
	if fc, ok := c.(*file.ReplicaClient); ok {
		fc.Replica = r
	}
	s := litestream.NewStore([]*litestream.DB{d}, litestream.CompactionLevels{
		{Level: 0}, {Level: 1, Interval: 5 * time.Minute}, {Level: 2, Interval: time.Hour},
	})
	s.SnapshotInterval = 24 * time.Hour
	s.SnapshotRetention = 7 * 24 * time.Hour
	s.L0RetentionCheckInterval = 5 * time.Minute
	s.SetL0Retention(15 * time.Minute)
	s.SetShutdownSyncTimeout(0)
	quiet := slog.New(levelFilter{m.o.Log.Handler(), slog.LevelWarn})
	s.Logger = quiet
	d.SetLogger(quiet)
	if err := s.Open(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.ls, m.lsdb = s, d
	m.mu.Unlock()
	return nil
}

func (m *Manager) closeLitestream(ctx context.Context) error {
	m.mu.Lock()
	s := m.ls
	m.ls, m.lsdb = nil, nil
	m.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.Close(ctx)
}

// Sync copies everything committed so far to the bucket.
func (m *Manager) Sync(ctx context.Context) error {
	m.mu.Lock()
	d := m.lsdb
	m.mu.Unlock()
	if d == nil {
		if m.o.Store == nil {
			return nil
		}
		return errors.New("only the writer can sync")
	}
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	n := m.o.DB.Changes()
	m.o.DB.ClearUrgent()
	start := time.Now()
	m.mu.Lock()
	m.syncStart = start
	m.mu.Unlock()
	err := d.SyncAndWait(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.st.LastError = err.Error()
		return err
	}
	m.synced = n
	m.dirtyAt = start
	m.st.LastSync, m.st.LastError = time.Now(), ""
	m.st.Syncs++
	return nil
}

func (m *Manager) loop(run context.Context) {
	defer close(m.done)
	tick := time.NewTicker(min(250*time.Millisecond, m.o.TTL/10))
	defer tick.Stop()
	var lastRenew, lastTry, lastFollow, lastAttempt time.Time
	lastRenew, lastFollow = time.Now(), time.Now()
	renewed := time.Now()
	syncing := make(chan struct{}, 1)
	for {
		select {
		case <-run.Done():
			return
		case <-tick.C:
		}
		switch m.Status().Role {
		case Follower:
			if time.Since(lastTry) < m.o.TTL/10 {
				continue
			}
			lastTry = time.Now()
			l, err := m.lease.acquire(run)
			if err == nil {
				if err := m.promote(run, run); err != nil {
					m.o.Log.Error("takeover failed", "err", err)
					m.lease.release(context.WithoutCancel(run))
					m.o.Fatal(err)
					return
				}
				lastRenew, renewed = time.Now(), time.Now()
				continue
			}
			if errors.Is(err, errHeld) {
				m.set(func(s *Status) { s.Holder = l })
			} else if run.Err() == nil {
				m.o.Log.Warn("cannot read the writer lease", "err", err)
			}
			if time.Since(lastFollow) > 2*time.Minute || m.o.DB.Path() == "" {
				lastFollow = time.Now()
				if err := m.follow(run); err != nil {
					m.o.Log.Warn("cannot refresh the read-only copy", "err", err)
				}
			}
		case Writer:
			if time.Since(lastRenew) >= m.o.TTL/3 {
				lastRenew = time.Now()
				rctx, c := context.WithTimeout(run, m.o.TTL/3)
				err := m.lease.renew(rctx)
				c()
				switch {
				case err == nil:
					renewed = time.Now()
					m.set(func(s *Status) { s.Holder = m.lease.current })
					if !m.o.DB.Writable() {
						m.o.DB.SetWritable(true)
						m.o.Log.Info("lease renewed; writing again")
					}
				case errors.Is(err, errHeld):
					m.demote(run)
					lastFollow = time.Time{}
					continue
				default:
					m.o.Log.Warn("lease renewal failed", "err", err)
				}
			}
			if time.Since(renewed) > m.o.TTL*3/4 && m.o.DB.Writable() {
				m.o.DB.SetWritable(false)
				m.o.Log.Warn("the bucket cannot be reached; writes are paused")
			}
			m.trackDirty()
			if m.due() && time.Since(lastAttempt) > m.backoff() {
				lastAttempt = time.Now()
				select {
				case syncing <- struct{}{}:
					go func() {
						defer func() { <-syncing }()
						sctx, c := context.WithTimeout(run, 10*time.Minute)
						defer c()
						if err := m.Sync(sctx); err != nil && run.Err() == nil {
							m.o.Log.Error("sync failed", "err", err)
						}
					}()
				default:
				}
			}
		}
	}
}

func (m *Manager) backoff() time.Duration {
	if m.Status().LastError != "" {
		return 10 * time.Second
	}
	return 0
}

func (m *Manager) trackDirty() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.o.DB.Changes() == m.synced {
		m.dirtyAt = time.Now()
	}
}

func (m *Manager) due() bool {
	s := m.o.Settings()
	m.mu.Lock()
	dirty := m.o.DB.Changes() != m.synced
	// From when the last sync began, so a slow sync does not stretch the gap.
	since := m.syncStart
	m.mu.Unlock()
	if !dirty {
		return false
	}
	if s.Urgent {
		if u := m.o.DB.UrgentSince(); !u.IsZero() && time.Since(u) >= m.o.UrgentDelay {
			return true
		}
	}
	return time.Since(since) >= s.Interval
}

// demote stops writing at once after the lease is lost.
func (m *Manager) demote(ctx context.Context) {
	m.o.Log.Error("writer lease lost; this instance is now read-only")
	m.o.DB.SetWritable(false)
	m.set(func(s *Status) { s.Role, s.Since = Follower, time.Now() })
	m.stopWriter()
	m.closeLitestream(ctx)
	// Its file may hold writes the new writer never saw.
	os.Remove(m.statePath())
	if err := m.follow(ctx); err != nil {
		m.o.Log.Warn("cannot open a read-only copy", "err", err)
	}
}

func (m *Manager) stopWriter() {
	m.mu.Lock()
	c, done := m.writerCancel, m.writerDone
	m.writerCancel = nil
	m.mu.Unlock()
	if c == nil {
		return
	}
	c()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		m.o.Log.Warn("background work did not stop in time")
	}
}

// Stop finishes cleanly: stop jobs, refuse writes, final sync, release.
func (m *Manager) Stop(ctx context.Context) error {
	if m.stop == nil {
		return nil
	}
	role := m.Status().Role
	// The loop keeps renewing the lease until background work has stopped.
	m.stopWriter()
	m.o.DB.Quiesce()
	m.stop()
	<-m.done
	var err error
	if role == Writer && m.o.Store != nil {
		// A long final sync must not let the lease go stale under us.
		keep, stopKeep := context.WithCancel(ctx)
		kept := make(chan struct{})
		go func() {
			defer close(kept)
			t := time.NewTicker(m.o.TTL / 3)
			defer t.Stop()
			for {
				select {
				case <-keep.Done():
					return
				case <-t.C:
					m.lease.renew(keep)
				}
			}
		}()
		err = m.Sync(ctx)
		stopKeep()
		<-kept
		if err != nil {
			m.o.Log.Error("final sync failed", "err", err)
		}
		if e := m.closeLitestream(ctx); e != nil && err == nil {
			err = e
		}
		if e := m.lease.release(ctx); e != nil && err == nil {
			err = e
		}
	}
	m.o.DB.Close()
	if m.lock != nil {
		m.lock.Close()
	}
	m.set(func(s *Status) { s.Role = Stopped })
	return err
}

// prune deletes abandoned generations, keeping recent ones for recovery.
func (m *Manager) prune(ctx context.Context) {
	newest := map[int64]time.Time{}
	err := m.o.Store.List(ctx, appPrefix, func(o storage.Object) error {
		g, ok := genOf(o.Key)
		if ok && o.Modified.After(newest[g]) {
			newest[g] = o.Modified
		}
		return nil
	})
	if err != nil {
		return
	}
	gens := make([]int64, 0, len(newest))
	for g := range newest {
		gens = append(gens, g)
	}
	sort.Slice(gens, func(i, j int) bool { return gens[i] > gens[j] })
	for i, g := range gens {
		if i < 3 || g >= m.marker.Generation || time.Since(newest[g]) < m.o.KeepGenerations {
			continue
		}
		var keys []string
		m.o.Store.List(ctx, genPrefix(g)+"/", func(o storage.Object) error { keys = append(keys, o.Key); return nil })
		for _, k := range keys {
			if err := m.o.Store.Delete(ctx, k); err != nil {
				return
			}
		}
		m.o.Log.Info("removed an old database generation", "generation", g)
	}
}

func genOf(key string) (int64, bool) {
	s, _, _ := strings.Cut(strings.TrimPrefix(key, appPrefix), "/")
	g, err := strconv.ParseInt(s, 10, 64)
	return g, err == nil
}

// RestoreTest restores the current replica to a scratch file, checks it, and
// removes it. It returns the size of the restored file.
func (m *Manager) RestoreTest(ctx context.Context) (int64, error) {
	if m.o.Store == nil {
		return 0, errors.New("there is no bucket to restore from")
	}
	mk, ok, err := m.readMarker(ctx)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("the bucket has no replica yet")
	}
	dir, err := os.MkdirTemp(m.o.Dir, "restore-test-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "app.db")
	if err := m.restore(ctx, mk.Generation, p); err != nil {
		return 0, err
	}
	t := db.New()
	if err := t.Use(p, false, false); err != nil {
		return 0, err
	}
	defer t.Close()
	var res string
	if err := t.Read().QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&res); err != nil {
		return 0, err
	}
	if res != "ok" {
		return 0, fmt.Errorf("restored database failed its check: %s", res)
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && !errors.Is(err, fs.ErrNotExist)
}

type levelFilter struct {
	slog.Handler
	min slog.Level
}

func (l levelFilter) Enabled(ctx context.Context, v slog.Level) bool {
	return v >= l.min && l.Handler.Enabled(ctx, v)
}
func (l levelFilter) WithAttrs(a []slog.Attr) slog.Handler {
	return levelFilter{l.Handler.WithAttrs(a), l.min}
}
func (l levelFilter) WithGroup(n string) slog.Handler {
	return levelFilter{l.Handler.WithGroup(n), l.min}
}
