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
	"runtime/debug"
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
}

// PerGroup limits a registered kind per key prefix.
func (q *Queue) PerGroup(name string, n int) { q.kinds[name].perGroup = n }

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
}

// EnqueueTx adds a job. With a key, an existing live job of the same kind and
// key is kept; its priority is raised and its start brought forward.
func (q *Queue) EnqueueTx(ctx context.Context, tx *sql.Tx, name, key string, payload any, o Opt) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if o.Attempts == 0 {
		o.Attempts = 5
	}
	now := time.Now()
	run := now.Add(o.Delay).Unix()
	if key != "" {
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
	cond := ""
	if k.perGroup > 0 {
		cond = fmt.Sprintf(` AND substr(key,1,instr(key,'|')) NOT IN (SELECT substr(key,1,instr(key,'|')) FROM jobs WHERE kind='%s' AND state='running' GROUP BY 1 HAVING count(*)>=%d)`, name, k.perGroup)
	}
	// A cheap read first, so idle polling never writes.
	var one int
	err = q.db.Read().QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE kind=? AND state='queued' AND run_at<=? AND priority>=?`+cond+` LIMIT 1`, name, now, minP).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	if err != nil {
		return j, false, err
	}
	err = q.db.Write(ctx, func(tx *sql.Tx) error {
		var p string
		e := tx.QueryRowContext(ctx, `UPDATE jobs SET state='running', started_at=?, attempts=attempts+1 WHERE id=(
			SELECT id FROM jobs WHERE kind=? AND state='queued' AND run_at<=? AND priority>=?`+cond+` ORDER BY priority DESC, run_at, id LIMIT 1)
			RETURNING id, kind, key, payload, priority, attempts`, now, name, now, minP).Scan(&j.ID, &j.Kind, &j.Key, &p, &j.Priority, &j.Attempts)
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
		return k.h(ctx, j)
	}()
	// Finish even when shutting down, unless writes are already refused, in
	// which case the next writer re-queues it.
	fctx := context.WithoutCancel(ctx)
	var later Later
	var perm Permanent
	now := time.Now()
	switch {
	case err == nil:
		err = q.db.Exec(fctx, `UPDATE jobs SET state='done', finished_at=?, error='' WHERE id=?`, now.Unix(), j.ID)
	case ctx.Err() != nil:
		err = q.db.Exec(fctx, `UPDATE jobs SET state='queued', attempts=attempts-1 WHERE id=?`, j.ID)
	case errors.As(err, &later):
		err = q.db.Exec(fctx, `UPDATE jobs SET state='queued', attempts=attempts-1, run_at=?, error=? WHERE id=?`, now.Add(later.After).Unix(), later.Error(), j.ID)
	case errors.As(err, &perm):
		q.log.Warn("job failed", "kind", j.Kind, "key", j.Key, "err", err)
		err = q.db.Exec(fctx, `UPDATE jobs SET state='failed', finished_at=?, error=? WHERE id=?`, now.Unix(), err.Error(), j.ID)
	default:
		q.log.Warn("job failed", "kind", j.Kind, "key", j.Key, "attempt", j.Attempts, "err", err)
		back := time.Duration(1<<min(j.Attempts, 8)) * 30 * time.Second
		err = q.db.Exec(fctx, `UPDATE jobs SET state=CASE WHEN attempts>=max_attempts THEN 'failed' ELSE 'queued' END,
			finished_at=CASE WHEN attempts>=max_attempts THEN ? ELSE NULL END, run_at=?, error=? WHERE id=?`, now.Unix(), now.Add(back).Unix(), err.Error(), j.ID)
	}
	if err != nil && !errors.Is(err, db.ErrReadOnly) && !errors.Is(err, db.ErrNotOpen) {
		q.log.Error("finish job", "id", j.ID, "err", err)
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
