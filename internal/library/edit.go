package library

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SetHidden hides or shows a document everywhere.
func (l *Library) SetHidden(ctx context.Context, id int64, hidden bool) error {
	err := l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET hidden=?, updated_at=? WHERE id=?`, hidden, time.Now().Unix(), id); err != nil {
			return err
		}
		return l.touch(ctx, tx, id)
	})
	l.changed()
	return err
}

// SaveEdits stores a person's corrections. The pipeline never overwrites them.
func (l *Library) SaveEdits(ctx context.Context, d Document) error {
	d.NumberNorm = normNumber(d.Kind, d.Number)
	if d.Status == "" {
		d.Status = "active"
	}
	err := l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET title=?,number=?,number_norm=?,kind=?,law=?,authority=?,issued_on=?,published_on=?,effective_on=?,date=?,summary=?,status=?,edited=1,
			state=CASE WHEN state='review' THEN 'ready' ELSE state END, updated_at=? WHERE id=?`,
			d.Title, d.Number, d.NumberNorm, d.Kind, d.Law, d.Authority, d.IssuedOn, d.PublishedOn, d.EffectiveOn, sortDate(d.IssuedOn, d.PublishedOn), d.Summary, d.Status, time.Now().Unix(), d.ID); err != nil {
			return err
		}
		if err := l.Queue.EnqueueTx(ctx, tx, "parse", itoa(d.ID), parseJob{d.ID}, jobsOpt(20)); err != nil {
			return err
		}
		return l.touch(ctx, tx, d.ID)
	})
	l.Queue.Wake("parse")
	l.changed()
	return err
}

// RelationKinds are what an editor may choose.
var RelationKinds = []string{"amends", "supersedes", "rescinds", "corrigendum", "extends", "issued-under", "appeal-from", "cites"}

// SetRelation adds or removes a link made by a person.
func (l *Library) SetRelation(ctx context.Context, from, to int64, kind string, on bool) error {
	ok := false
	for _, k := range RelationKinds {
		ok = ok || k == kind
	}
	if !ok || from == to {
		return errors.New("choose a relation and another document")
	}
	if _, err := l.Get(ctx, to); err != nil {
		return err
	}
	if !on {
		return l.DB.ExecUrgent(ctx, `DELETE FROM relations WHERE from_id=? AND to_id=? AND kind=?`, from, to, kind)
	}
	return l.DB.ExecUrgent(ctx, `INSERT INTO relations(from_id,to_id,kind,origin) VALUES(?,?,?,'person') ON CONFLICT DO UPDATE SET origin='person'`, from, to, kind)
}
