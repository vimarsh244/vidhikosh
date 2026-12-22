package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

// Ingester records items from one source run. It remembers what is already
// known, so a list of thousands of unchanged items costs one read.
type Ingester struct {
	l        *Library
	source   string
	name     string
	priority int
	backfill bool
	known    map[string]string // source id -> digest of the listing
	Found    int
	Added    int
}

// NewIngester prepares a run.
func (l *Library) NewIngester(ctx context.Context, info sources.Info, backfill bool) (*Ingester, error) {
	g := &Ingester{l: l, source: info.Key, name: info.Name, priority: info.Priority, backfill: backfill, known: map[string]string{}}
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT source_id, raw FROM document_sources WHERE source=?`, info.Key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		g.known[id] = secret.Hash(raw)[:16]
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	hq, err := l.DB.Read().QueryContext(ctx, `SELECT source_id FROM human_queue WHERE source=?`, info.Key)
	if err != nil {
		return nil, err
	}
	defer hq.Close()
	for hq.Next() {
		var id string
		hq.Scan(&id)
		g.known["h:"+id] = "1"
	}
	return g, hq.Err()
}

// reSubject is the label some sites print before a title.
var reSubject = regexp.MustCompile(`(?i)^(subject|sub)\s*[:–-]+\s*`)

// Emit records one item.
func (g *Ingester) Emit(ctx context.Context, it sources.Item) error {
	g.Found++
	it.Title = model.Trunc(model.Calm(reSubject.ReplaceAllString(model.Clean(it.Title), "")), 1000)
	if j := it.Judgment; j != nil {
		j.Petitioner, j.Respondent = model.Calm(j.Petitioner), model.Calm(j.Respondent)
	}
	if it.SourceID == "" || it.Title == "" {
		return nil
	}
	if it.Human {
		return g.human(ctx, it)
	}
	raw, err := json.Marshal(it)
	if err != nil {
		return err
	}
	old, seen := g.known[it.SourceID]
	if seen && old == secret.Hash(string(raw))[:16] {
		return nil
	}
	if seen {
		return g.update(ctx, it, string(raw))
	}
	if err := g.insert(ctx, it, string(raw)); err != nil {
		return err
	}
	g.known[it.SourceID] = secret.Hash(string(raw))[:16]
	g.Added++
	return nil
}

func (g *Ingester) human(ctx context.Context, it sources.Item) error {
	if g.known["h:"+it.SourceID] != "" {
		return nil
	}
	g.known["h:"+it.SourceID] = "1"
	g.Added++
	return g.l.DB.Exec(ctx, `INSERT OR IGNORE INTO human_queue(source,source_id,title,detail,official_url,date,created_at) VALUES(?,?,?,?,?,?,?)`,
		g.source, it.SourceID, it.Title, it.Summary, it.PageURL, sortDate(it.IssuedOn, it.PublishedOn), time.Now().Unix())
}

func (g *Ingester) insert(ctx context.Context, it sources.Item, raw string) error {
	l := g.l
	now := time.Now().Unix()
	law := it.Law
	if law == "" {
		law = GuessLaw(it.Title, it.Department, it.Authority, "")
	}
	norm := normNumber(it.Kind, it.Number)
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		id, err := findTwin(ctx, tx, 0, it.Kind, law, norm, sortDate(it.IssuedOn, it.PublishedOn), g.source)
		if err != nil {
			return err
		}
		if id == 0 {
			d := Document{Kind: it.Kind, Title: it.Title, Number: it.Number}
			state := "listed"
			if it.ListOnly {
				state = "skipped"
			}
			meta, _ := json.Marshal(orEmpty(it.Meta))
			res, err := tx.ExecContext(ctx, `INSERT INTO documents(slug,kind,title,number,number_norm,authority,department,law,issued_on,published_on,effective_on,date,summary,meta,primary_source,state,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, "new-"+secret.Token(9), it.Kind, it.Title, it.Number, norm, it.Authority, it.Department, law,
				it.IssuedOn, it.PublishedOn, it.EffectiveOn, sortDate(it.IssuedOn, it.PublishedOn), it.Summary, string(meta), g.source, state, now, now)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET slug=? WHERE id=?`, makeSlug(d), id); err != nil {
				return err
			}
			if it.Judgment != nil {
				j := it.Judgment
				if _, err := tx.ExecContext(ctx, `INSERT INTO judgments(document_id,court,bench,case_number,petitioner,respondent,judges,outcome,cnr) VALUES(?,?,?,?,?,?,?,?,?)`,
					id, j.Court, j.Bench, j.CaseNumber, j.Petitioner, j.Respondent, j.Judges, j.Outcome, j.CNR); err != nil {
					return err
				}
			}
			if err := ownRefs(ctx, tx, id, Document{Kind: it.Kind, Number: it.Number, NumberNorm: norm, Law: law, Meta: it.Meta}, it.Judgment); err != nil {
				return err
			}
			if err := l.touch(ctx, tx, id); err != nil {
				return err
			}
		}
		fileURL := ""
		if len(it.Files) > 0 {
			fileURL = it.Files[0].URL
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO document_sources(document_id,source,source_id,page_url,file_url,first_seen,last_seen,raw) VALUES(?,?,?,?,?,?,?,?)`,
			id, g.source, it.SourceID, it.PageURL, fileURL, now, now, raw); err != nil {
			return err
		}
		if it.ListOnly {
			return nil
		}
		return g.queueFetch(ctx, tx, it)
	})
	if err == nil {
		l.changed()
	}
	return err
}

type fetchJob struct {
	Source   string `json:"source"`
	SourceID string `json:"source_id"`
}

func (g *Ingester) queueFetch(ctx context.Context, tx *sql.Tx, it sources.Item) error {
	p := g.priority
	if g.backfill {
		p -= 20
	} else if d := sortDate(it.IssuedOn, it.PublishedOn); d != "" && d < time.Now().AddDate(0, -2, 0).Format("2006-01-02") {
		// A first full list is history, not news.
		p -= 10
	}
	return g.l.Queue.EnqueueTx(ctx, tx, "fetch", g.source+"|"+it.SourceID, fetchJob{g.source, it.SourceID}, jobs.Opt{Priority: p})
}

// update handles a listing that changed since last time.
func (g *Ingester) update(ctx context.Context, it sources.Item, raw string) error {
	g.known[it.SourceID] = secret.Hash(raw)[:16]
	var oldRaw string
	var id int64
	err := g.l.DB.Read().QueryRowContext(ctx, `SELECT document_id, raw FROM document_sources WHERE source=? AND source_id=?`, g.source, it.SourceID).Scan(&id, &oldRaw)
	if err != nil {
		return err
	}
	var old sources.Item
	json.Unmarshal([]byte(oldRaw), &old)
	filesChanged := fmt.Sprint(old.Files) != fmt.Sprint(it.Files)
	nowWanted := old.ListOnly && !it.ListOnly
	return g.l.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE document_sources SET raw=?, page_url=?, last_seen=? WHERE source=? AND source_id=?`, raw, it.PageURL, time.Now().Unix(), g.source, it.SourceID); err != nil {
			return err
		}
		if old.Title != it.Title || old.IssuedOn != it.IssuedOn || old.Number != it.Number {
			// Only the source that first described a document renames it.
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET title=?, number=CASE WHEN ?<>'' THEN ? ELSE number END,
				issued_on=CASE WHEN ?<>'' THEN ? ELSE issued_on END, updated_at=? WHERE id=? AND edited=0 AND primary_source=?`,
				it.Title, it.Number, it.Number, it.IssuedOn, it.IssuedOn, time.Now().Unix(), id, g.source); err != nil {
				return err
			}
			if err := g.l.touch(ctx, tx, id); err != nil {
				return err
			}
		}
		if !it.ListOnly && (filesChanged || nowWanted) {
			if nowWanted {
				if _, err := tx.ExecContext(ctx, `UPDATE documents SET state='listed' WHERE id=? AND state='skipped'`, id); err != nil {
					return err
				}
			}
			return g.queueFetch(ctx, tx, it)
		}
		return nil
	})
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// The index on numbers leaves out empty ones, and SQLite uses it only when told
// that this number is not one. The plus sign keeps it from going through all the
// documents of the source instead of the few sources of the document.
const twinByNumber = `SELECT d.id FROM documents d WHERE d.number_norm=? AND d.number_norm<>'' AND d.law=? AND d.id<>?
		AND d.date<>'' AND abs(julianday(d.date)-julianday(?))<=12
		AND NOT EXISTS (SELECT 1 FROM document_sources s WHERE s.document_id=d.id AND +s.source=?)
		ORDER BY abs(julianday(d.date)-julianday(?)), d.id LIMIT 1`

// findTwin looks for the same document already known from another source.
func findTwin(ctx context.Context, tx *sql.Tx, not int64, kind, law, norm, date, source string) (int64, error) {
	if norm == "" || date == "" {
		return 0, nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, twinByNumber, norm, law, not, date, source, date).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// merge moves everything from one document into another and removes it. User
// notes and bookmarks move too.
func (l *Library) merge(ctx context.Context, tx *sql.Tx, from, into int64) error {
	for _, q := range []string{
		`UPDATE OR IGNORE document_sources SET document_id=?2 WHERE document_id=?1`,
		`UPDATE OR IGNORE document_files SET document_id=?2, position=position+100 WHERE document_id=?1`,
		`UPDATE notes SET document_id=?2 WHERE document_id=?1`,
		`UPDATE OR IGNORE bookmarks SET document_id=?2 WHERE document_id=?1`,
		`UPDATE due_dates SET document_id=?2 WHERE document_id=?1`,
		`UPDATE human_queue SET document_id=?2 WHERE document_id=?1`,
		`UPDATE OR IGNORE relations SET to_id=?2 WHERE to_id=?1 AND from_id<>?2`,
		`UPDATE OR IGNORE relations SET from_id=?2 WHERE from_id=?1 AND to_id<>?2`,
		`UPDATE OR IGNORE alerts_sent SET document_id=?2 WHERE document_id=?1`,
		`UPDATE OR IGNORE judgments SET document_id=?2 WHERE document_id=?1`,
		`UPDATE refs SET target_id=?2 WHERE target_id=?1`,
		// Fill gaps from the document being removed, such as its gazette ID.
		`UPDATE documents SET meta=json_patch((SELECT meta FROM documents WHERE id=?1), meta),
			issued_on=CASE WHEN issued_on='' THEN (SELECT issued_on FROM documents WHERE id=?1) ELSE issued_on END,
			published_on=CASE WHEN published_on='' THEN (SELECT published_on FROM documents WHERE id=?1) ELSE published_on END,
			effective_on=CASE WHEN effective_on='' THEN (SELECT effective_on FROM documents WHERE id=?1) ELSE effective_on END,
			state=CASE WHEN state IN ('listed','skipped','failed') THEN (SELECT state FROM documents WHERE id=?1) ELSE state END
			WHERE id=?2`,
		`DELETE FROM documents WHERE id=?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, into); err != nil {
			return fmt.Errorf("merge: %w", err)
		}
	}
	if err := l.touch(ctx, tx, from); err != nil {
		return err
	}
	return l.touch(ctx, tx, into)
}

// Merge is the admin action.
func (l *Library) Merge(ctx context.Context, from, into int64) error {
	if from == into {
		return errors.New("choose two different documents")
	}
	for _, id := range []int64{from, into} {
		if _, err := l.Get(ctx, id); err != nil {
			return err
		}
	}
	err := l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error { return l.merge(ctx, tx, from, into) })
	if err == nil {
		l.Queue.Enqueue(ctx, "parse", fmt.Sprint(into), parseJob{into}, jobs.Opt{Priority: 5})
		l.changed()
	}
	return err
}

// Upload adds a document by hand. The official address is kept with it.
type Upload struct {
	Title, Kind, Number, Authority, Law, IssuedOn, OfficialURL, By string
	Mime                                                           string
	Body                                                           []byte
	HumanID                                                        int64
	Judgment                                                       *sources.Judgment
}

// AddUpload stores an uploaded original and queues it like any other.
func (l *Library) AddUpload(ctx context.Context, u Upload) (int64, error) {
	if len(u.Body) == 0 {
		return 0, errors.New("the file is empty")
	}
	mime, err := sources.Sniff(u.Body, u.Mime, u.Title)
	if err != nil {
		return 0, errors.New("only PDF, Word, Excel and HTML files can be added")
	}
	f, err := l.PutOriginal(ctx, u.Body, mime)
	if err != nil {
		return 0, err
	}
	u.Title = model.Trunc(model.Clean(u.Title), 1000)
	if u.Title == "" {
		return 0, errors.New("a title is needed")
	}
	if u.Law == "" {
		u.Law = GuessLaw(u.Title, "", u.Authority, "")
	}
	now := time.Now().Unix()
	var id int64
	err = l.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		// The same bytes already here: attach instead of duplicating.
		err := tx.QueryRowContext(ctx, `SELECT document_id FROM document_files WHERE sha256=? LIMIT 1`, f.SHA).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if id == 0 {
			norm := normNumber(u.Kind, u.Number)
			meta, _ := json.Marshal(map[string]string{"uploaded_by": u.By})
			res, err := tx.ExecContext(ctx, `INSERT INTO documents(slug,kind,title,number,number_norm,authority,law,issued_on,date,meta,primary_source,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,'upload','review',?,?)`,
				makeSlug(Document{Kind: u.Kind, Title: u.Title, Number: u.Number})+"-"+strings.ToLower(secret.Token(4)), u.Kind, u.Title, u.Number, norm, u.Authority, u.Law, u.IssuedOn, u.IssuedOn, string(meta), now, now)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
			if j := u.Judgment; j != nil {
				if _, err := tx.ExecContext(ctx, `INSERT INTO judgments(document_id,court,bench,case_number,petitioner,respondent) VALUES(?,?,?,?,?,?)`, id, j.Court, j.Bench, j.CaseNumber, j.Petitioner, j.Respondent); err != nil {
					return err
				}
			}
			if err := attachFile(ctx, tx, id, f, u.OfficialURL, "", 0); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO document_sources(document_id,source,source_id,page_url,file_url,first_seen,last_seen) VALUES(?,'upload',?,?,?,?,?)`, id, f.SHA, u.OfficialURL, u.OfficialURL, now, now); err != nil {
			return err
		}
		if u.HumanID != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE human_queue SET state='done', document_id=? WHERE id=?`, id, u.HumanID); err != nil {
				return err
			}
		}
		if err := l.touch(ctx, tx, id); err != nil {
			return err
		}
		return l.Queue.EnqueueTx(ctx, tx, "text", f.SHA, textJob{f.SHA}, jobs.Opt{Priority: 30})
	})
	if err == nil {
		l.Queue.Wake("text")
		l.changed()
	}
	return id, err
}

func attachFile(ctx context.Context, tx *sql.Tx, id int64, f File, url, label string, pos int) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO files(sha256,storage_key,mime,size,fetched_at) VALUES(?,?,?,?,?)`, f.SHA, f.Key, f.Mime, f.Size, time.Now().Unix()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO document_files(document_id,sha256,url,label,position) VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET url=excluded.url, label=excluded.label`, id, f.SHA, url, label, pos)
	return err
}
