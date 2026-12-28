// Package jobs is a small durable queue in SQLite. Every handler must be safe
// to run twice: a crash re-queues whatever was running.
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
)

// Job is one unit of work.
type Job struct {
	ID       int64
	Kind     string
	Key      string
	Payload  json.RawMessage
	Priority int
	Attempts int
}

// Handler does the work.
type Handler func(ctx context.Context, j Job) error

// Permanent marks an error that must not be retried.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }
func (p Permanent) Unwrap() error { return p.Err }

// Later re-queues the job without counting an attempt.
type Later struct {
	After time.Duration
	Why   string
}

func (l Later) Error() string { return "waiting: " + l.Why }

// waiter is an error that says when trying again makes sense, such as a site
// that is being left alone. The job is not to blame, so no attempt is counted.
type waiter interface{ RetryIn() time.Duration }

type kind struct {
	h       Handler
	workers func() int
	wake    chan struct{}
	// minPriority lets a kind hold back background work, for example outside
	// its hours. Nil means no limit.
	minPriority func() int
	// perGroup limits jobs running at once for each key prefix before "|", so
	// one slow site cannot hold every worker. Zero means no limit.
	perGroup int
	limit    time.Duration
	attempts int

	mu     sync.Mutex
	paused map[string]time.Time // key prefixes to leave alone, and until when
}

// PerGroup limits a registered kind per key prefix.
func (q *Queue) PerGroup(name string, n int) { q.kinds[name].perGroup = n }

// Limit stops a registered kind's jobs that run longer than d.
func (q *Queue) Limit(name string, d time.Duration) { q.kinds[name].limit = d }

// Attempts sets how often a registered kind is tried when Opt does not say.
func (q *Queue) Attempts(name string, n int) { q.kinds[name].attempts = n }

func group(key string) string { return key[:strings.IndexByte(key, '|')+1] }

// pause holds back jobs with a key prefix. It reports whether they were not
// held back already.
func (k *kind) pause(g string, d time.Duration) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	fresh := !now.Before(k.paused[g])
	if k.paused == nil {
		k.paused = map[string]time.Time{}
	}
	if t := now.Add(d); t.After(k.paused[g]) {
		k.paused[g] = t
	}
	return fresh
}

func (k *kind) resting() (gs []any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for g, t := range k.paused {
		if time.Now().Before(t) {
			gs = append(gs, g)
		} else {
			delete(k.paused, g)
		}
	}
	return gs
}

// Queue runs jobs while this instance is the writer.
type Queue struct {
	db    *db.DB
	log   *slog.Logger
	kinds map[string]*kind
}

// New builds a queue.
func New(d *db.DB, log *slog.Logger) *Queue {
	return &Queue{db: d, log: log, kinds: map[string]*kind{}}
}

// Register adds a kind of job. workers is read before each claim.
func (q *Queue) Register(name string, workers func() int, minPriority func() int, h Handler) {
	q.kinds[name] = &kind{h: h, workers: workers, minPriority: minPriority, wake: make(chan struct{}, 1)}
}

// Opt adjusts an enqueue.
type Opt struct {
	Priority int
	Delay    time.Duration
	Attempts int
	// Keep leaves a live job as it is. Work that is queued again and again on
	// a timer needs it, or each round would cut short the wait after a failure.
	Keep bool
}

// EnqueueTx adds a job. With a key, an existing live job of the same kind and
// key is kept; its priority is raised and its start brought forward.
func (q *Queue) EnqueueTx(ctx context.Context, tx *sql.Tx, name, key string, payload any, o Opt) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if k := q.kinds[name]; o.Attempts == 0 && k != nil {
		o.Attempts = k.attempts
	}
	if o.Attempts == 0 {
		o.Attempts = 5
	}
	now := time.Now()
	run := now.Add(o.Delay).Unix()
	if key != "" && o.Keep {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE kind=? AND key=? AND state IN ('queued','running')`, name, key).Scan(&one)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else if key != "" {
		res, err := tx.ExecContext(ctx, `UPDATE jobs SET priority=max(priority,?), run_at=min(run_at,?) WHERE kind=? AND key=? AND state IN ('queued','running')`, o.Priority, run, name, key)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs(kind,key,payload,priority,max_attempts,run_at,created_at) VALUES(?,?,?,?,?,?,?)`,
		name, key, string(b), o.Priority, o.Attempts, run, now.Unix())
	return err
}

// Enqueue is EnqueueTx in its own transaction, waking a worker.
func (q *Queue) Enqueue(ctx context.Context, name, key string, payload any, o Opt) error {
	err := q.db.Write(ctx, func(tx *sql.Tx) error { return q.EnqueueTx(ctx, tx, name, key, payload, o) })
	if err == nil {
		q.Wake(name)
	}
	return err
}

// Wake prompts workers to look for work now.
func (q *Queue) Wake(name string) {
	if k := q.kinds[name]; k != nil {
		select {
		case k.wake <- struct{}{}:
		default:
		}
	}
}

// Run works until ctx ends. Jobs left running by a crash are re-queued first.
func (q *Queue) Run(ctx context.Context) {
	if err := q.db.Exec(ctx, `UPDATE jobs SET state='queued', started_at=NULL WHERE state='running'`); err != nil {
		q.log.Error("cannot recover jobs", "err", err)
	}
	var wg sync.WaitGroup
	for name, k := range q.kinds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.runKind(ctx, name, k)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			q.db.Exec(ctx, `DELETE FROM jobs WHERE state='done' AND finished_at < ?`, time.Now().Add(-48*time.Hour).Unix())
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	wg.Wait()
}

func (q *Queue) runKind(ctx context.Context, name string, k *kind) {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, 64)
	poll := time.NewTicker(3 * time.Second)
	defer poll.Stop()
	for {
		for len(slots) < k.workers() && ctx.Err() == nil {
			j, ok, err := q.claim(ctx, name, k)
			if err != nil {
				if !errors.Is(err, db.ErrReadOnly) && ctx.Err() == nil {
					q.log.Error("claim job", "kind", name, "err", err)
				}
				break
			}
			if !ok {
				break
			}
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				q.work(ctx, k, j)
				<-slots
				q.Wake(name)
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-k.wake:
		case <-poll.C:
		}
	}
}

func (q *Queue) claim(ctx context.Context, name string, k *kind) (j Job, ok bool, err error) {
	minP := -1 << 30
	if k.minPriority != nil {
		minP = k.minPriority()
	}
	now := time.Now().Unix()
	cond, args := "", []any{name, now, minP}
	if k.perGroup > 0 {
		cond = ` AND substr(key,1,instr(key,'|')) NOT IN (SELECT substr(key,1,instr(key,'|')) FROM jobs WHERE kind=? AND state='running' GROUP BY 1 HAVING count(*)>=?)`
		args = append(args, name, k.perGroup)
		if gs := k.resting(); len(gs) > 0 {
			cond += ` AND substr(key,1,instr(key,'|')) NOT IN (` + db.Placeholders(len(gs)) + `)`
			args = append(args, gs...)
		}
	}
	// Choosing may read many rows, so it happens before the write, which
	// everyone waits for. Only this goroutine claims jobs of this kind.
	var id int64
	err = q.db.Read().QueryRowContext(ctx, `SELECT id FROM jobs WHERE kind=? AND state='queued' AND run_at<=? AND priority>=?`+cond+` ORDER BY priority DESC, run_at, id LIMIT 1`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	if err != nil {
		return j, false, err
	}
	err = q.db.Write(ctx, func(tx *sql.Tx) error {
		var p string
		e := tx.QueryRowContext(ctx, `UPDATE jobs SET state='running', started_at=?, attempts=attempts+1 WHERE id=? AND state='queued'
			RETURNING id, kind, key, payload, priority, attempts`, now, id).Scan(&j.ID, &j.Kind, &j.Key, &p, &j.Priority, &j.Attempts)
		j.Payload = json.RawMessage(p)
		return e
	})
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	return j, err == nil, err
}

func (q *Queue) work(ctx context.Context, k *kind, j Job) {
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			}
		}()
		ctx, cancel := ctx, context.CancelFunc(func() {})
		if k.limit > 0 {
			ctx, cancel = context.WithTimeout(ctx, k.limit)
		}
		defer cancel()
		return k.h(ctx, j)
	}()
	var later Later
	var perm Permanent
	var w waiter
	now := time.Now()
	again := func(d time.Duration, why string) {
		q.finish(ctx, j, `UPDATE jobs SET state='queued', attempts=attempts-1, run_at=?, error=? WHERE id=?`, now.Add(d).Unix(), why, j.ID)
	}
	switch {
	case err == nil:
		q.finish(ctx, j, `UPDATE jobs SET state='done', finished_at=?, error='' WHERE id=?`, now.Unix(), j.ID)
	case ctx.Err() != nil:
		q.finish(ctx, j, `UPDATE jobs SET state='queued', attempts=attempts-1 WHERE id=?`, j.ID)
	case errors.As(err, &later):
		again(later.After, later.Error())
	case errors.As(err, &perm):
		q.log.Warn("job failed", "kind", j.Kind, "key", j.Key, "err", err)
		q.finish(ctx, j, `UPDATE jobs SET state='failed', finished_at=?, error=? WHERE id=?`, now.Unix(), err.Error(), j.ID)
	case errors.As(err, &w):
		// The others for this site would only find out the same.
		if g := group(j.Key); k.perGroup > 0 && g != "" && k.pause(g, w.RetryIn()) {
			q.log.Info("jobs held back", "kind", j.Kind, "for", strings.TrimSuffix(g, "|"), "wait", w.RetryIn().Round(time.Second), "err", err)
		}
		again(w.RetryIn(), err.Error())
	default:
		q.log.Warn("job failed", "kind", j.Kind, "key", j.Key, "attempt", j.Attempts, "err", err)
		back := time.Duration(1<<min(j.Attempts, 8)) * 30 * time.Second
		back += rand.N(back / 10)
		q.finish(ctx, j, `UPDATE jobs SET state=CASE WHEN attempts>=max_attempts THEN 'failed' ELSE 'queued' END,
			finished_at=CASE WHEN attempts>=max_attempts THEN ? ELSE NULL END, run_at=?, error=? WHERE id=?`, now.Unix(), now.Add(back).Unix(), err.Error(), j.ID)
	}
}

// finish records how a job ended, trying until it is written. A job left
// "running" would block its key, and its share of the workers, until the next
// restart. When the work stops it tries once more and leaves the rest to the
// next writer, which queues it again.
func (q *Queue) finish(ctx context.Context, j Job, query string, args ...any) {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		stopping := ctx.Err() != nil
		err := q.db.Exec(context.WithoutCancel(ctx), query, args...)
		if err == nil {
			return
		}
		if !errors.Is(err, db.ErrReadOnly) && !errors.Is(err, db.ErrNotOpen) {
			q.log.Error("finish job", "id", j.ID, "err", err)
		}
		if stopping {
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		t.Stop()
	}
}

// Retry re-queues failed jobs of a kind ("" for all).
func (q *Queue) Retry(ctx context.Context, name string) (int64, error) {
	var n int64
	err := q.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE OR IGNORE jobs SET state='queued', attempts=0, run_at=?, error='' WHERE state='failed' AND (?='' OR kind=?)`, time.Now().Unix(), name, name)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		// Anything still failed has a live twin.
		_, err = tx.ExecContext(ctx, `DELETE FROM jobs WHERE state='failed' AND (?='' OR kind=?)`, name, name)
		return err
	})
	return n, err
}
