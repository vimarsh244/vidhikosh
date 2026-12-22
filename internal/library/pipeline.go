package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/jobs"
	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/reader"
	"github.com/vimarsh244/vidhikosh/internal/refs"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

type textJob struct {
	SHA string `json:"sha"`
}
type ocrJob struct {
	SHA  string `json:"sha"`
	Page int    `json:"page"`
}
type parseJob struct {
	ID int64 `json:"id"`
}

// SourceResolver finds a source by key, built-in or made in admin.
type SourceResolver func(ctx context.Context, key string) (sources.Source, *sources.Env, error)

// RegisterJobs connects the pipeline to the queue.
func (l *Library) RegisterJobs(resolve SourceResolver) {
	l.Queue.Register("fetch", func() int { return 8 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p fetchJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return l.fetch(ctx, p, resolve)
	})
	l.Queue.PerGroup("fetch", 2)
	l.Queue.Register("text", func() int { return 3 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p textJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return l.extract(ctx, p.SHA)
	})
	l.Queue.Register("ocr", func() int {
		if !l.Settings.Bool("ocr.enabled") {
			return 0
		}
		if n := l.Settings.Int("ocr.workers"); n > 0 {
			return n
		}
		return l.OCRSlots
	}, func() int {
		// Outside the allowed hours only pages someone is viewing are read.
		if !inHours(l.Settings.Get("ocr.hours"), time.Now().In(l.Settings.Location()).Hour()) {
			return 100
		}
		return -1 << 30
	}, func(ctx context.Context, j jobs.Job) error {
		var p ocrJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return l.ocr(ctx, p)
	})
	l.Queue.Register("parse", func() int { return 2 }, nil, func(ctx context.Context, j jobs.Job) error {
		var p parseJob
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return jobs.Permanent{Err: err}
		}
		return l.parse(ctx, p.ID)
	})
}

func inHours(spec string, h int) bool {
	a, b, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return true
	}
	from, e1 := strconv.Atoi(strings.TrimSpace(a))
	to, e2 := strconv.Atoi(strings.TrimSpace(b))
	if e1 != nil || e2 != nil || from == to {
		return true
	}
	if from < to {
		return h >= from && h < to
	}
	return h >= from || h < to
}

func (l *Library) fetch(ctx context.Context, p fetchJob, resolve SourceResolver) error {
	var id int64
	var raw string
	err := l.DB.Read().QueryRowContext(ctx, `SELECT document_id, raw FROM document_sources WHERE source=? AND source_id=?`, p.Source, p.SourceID).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var it sources.Item
	if err := json.Unmarshal([]byte(raw), &it); err != nil {
		return jobs.Permanent{Err: err}
	}
	src, env, err := resolve(ctx, p.Source)
	if err != nil {
		return jobs.Permanent{Err: err}
	}
	got, err := src.Fetch(ctx, env, it)
	if err != nil {
		fail := func(state string) error {
			l.DB.Exec(ctx, `UPDATE documents SET state=?, updated_at=? WHERE id=? AND state IN ('listed','failed')`, state, time.Now().Unix(), id)
			return jobs.Permanent{Err: err}
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, sources.ErrGone), errors.Is(err, httpx.ErrTooLarge):
			return fail("failed")
		case errors.Is(err, sources.ErrNeedsPerson), errors.Is(err, httpx.ErrRobots):
			l.DB.Exec(ctx, `INSERT OR IGNORE INTO human_queue(source,source_id,title,detail,official_url,date,document_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
				p.Source, p.SourceID, it.Title, err.Error(), firstURL(it), sortDate(it.IssuedOn, it.PublishedOn), id, time.Now().Unix())
			return fail("failed")
		}
		return err
	}
	if got == nil || len(got.Files) == 0 {
		return jobs.Permanent{Err: errors.New("the source returned no files")}
	}
	limit := int64(l.Settings.Int("fetch.maxmb")) << 20
	var files []File
	for _, f := range got.Files {
		if int64(len(f.Body)) > limit {
			return jobs.Permanent{Err: fmt.Errorf("%s is %d MB, above the limit", f.URL, len(f.Body)>>20)}
		}
		x, err := l.PutOriginal(ctx, f.Body, f.Mime)
		if err != nil {
			return err
		}
		x.URL, x.Label = f.URL, f.Label
		files = append(files, x)
	}
	if got.Patch != nil {
		got.Patch(&it)
	}
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		// The document may have been merged meanwhile.
		if err := tx.QueryRowContext(ctx, `SELECT document_id FROM document_sources WHERE source=? AND source_id=?`, p.Source, p.SourceID).Scan(&id); err != nil {
			return err
		}
		// The same single file already belongs to another document with the
		// same number or none: it is the same document from another site.
		if len(files) == 1 {
			var twin int64
			err := tx.QueryRowContext(ctx, twinByFile, files[0].SHA, id, p.Source).Scan(&twin)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if twin != 0 {
				if err := l.merge(ctx, tx, id, twin); err != nil {
					return err
				}
				id = twin
			}
		}
		for i, f := range files {
			if err := attachFile(ctx, tx, id, f, f.URL, f.Label, i); err != nil {
				return err
			}
			if err := l.Queue.EnqueueTx(ctx, tx, "text", f.SHA, textJob{f.SHA}, jobs.Opt{Priority: 5}); err != nil {
				return err
			}
		}
		if got.Patch != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET number=CASE WHEN number='' THEN ? ELSE number END, number_norm=CASE WHEN number_norm='' THEN ? ELSE number_norm END,
				issued_on=CASE WHEN issued_on='' THEN ? ELSE issued_on END, date=CASE WHEN date='' THEN ? ELSE date END WHERE id=? AND edited=0`,
				it.Number, normNumber(it.Kind, it.Number), it.IssuedOn, it.IssuedOn, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET state='fetching', updated_at=? WHERE id=? AND state IN ('listed','failed','skipped')`, time.Now().Unix(), id); err != nil {
			return err
		}
		return l.touch(ctx, tx, id)
	})
	if err == nil {
		l.Queue.Wake("text")
		l.changed()
	}
	return err
}

func firstURL(it sources.Item) string {
	if len(it.Files) > 0 {
		return it.Files[0].URL
	}
	return it.PageURL
}

// extract reads the text of a stored original.
func (l *Library) extract(ctx context.Context, sha string) error {
	f, _, err := l.FileBySHA(ctx, sha)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	src, err := l.OpenOriginal(ctx, f)
	if err != nil {
		return err
	}
	defer src.Close()
	var pages []reader.Page
	switch f.Mime {
	case "application/pdf":
		pages, err = reader.PDF(ctx, src.Name(), reader.Options{MinQuality: l.Settings.Int("ocr.minquality"), Hindi: l.Settings.Bool("ocr.hindi")})
	case "text/html":
		var b []byte
		if b, err = readAll(src); err == nil {
			pages = reader.HTML(b)
		}
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		var b []byte
		if b, err = readAll(src); err == nil {
			pages, err = reader.DOCX(b)
		}
	case "application/msword":
		pages, err = reader.DOC(ctx, src.Name())
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	state := "ready"
	if err != nil {
		l.Log.Warn("cannot read file", "sha", sha, "err", err)
		state, pages = "failed", nil
	}
	if err := l.putText(ctx, sha, pages); err != nil {
		return err
	}
	var ids []int64
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pages WHERE sha256=?`, sha); err != nil {
			return err
		}
		waiting := false
		for _, p := range pages {
			if _, err := tx.ExecContext(ctx, `INSERT INTO pages(sha256,page,method,confidence,quality,words,language,needs_ocr) VALUES(?,?,?,?,?,?,?,?)`,
				sha, p.N, p.Method, p.Confidence, p.Quality, len(strings.Fields(p.Text)), p.Language, p.NeedsOCR); err != nil {
				return err
			}
			if !p.NeedsOCR {
				continue
			}
			pr := 0
			if p.HindiOnly {
				pr = -10
			} else {
				waiting = true
			}
			// First pages first: they name the document.
			if p.N <= 3 && !p.HindiOnly {
				pr += 3
			}
			if err := l.Queue.EnqueueTx(ctx, tx, "ocr", fmt.Sprintf("%s:%d", sha, p.N), ocrJob{sha, p.N}, jobs.Opt{Priority: pr, Attempts: 3}); err != nil {
				return err
			}
		}
		if state == "ready" && waiting {
			state = "ocr"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE files SET page_count=?, text_state=? WHERE sha256=?`, len(pages), state, sha); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT document_id FROM document_files WHERE sha256=?`, sha)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			if err := l.Queue.EnqueueTx(ctx, tx, "parse", fmt.Sprint(id), parseJob{id}, jobs.Opt{Priority: 5}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		l.Queue.Wake("parse")
		l.Queue.Wake("ocr")
	}
	return err
}

func readAll(f *os.File) ([]byte, error) { return io.ReadAll(io.LimitReader(f, 64<<20)) }

// ocr reads one page image.
func (l *Library) ocr(ctx context.Context, p ocrJob) error {
	f, _, err := l.FileBySHA(ctx, p.SHA)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var lang string
	var need bool
	err = l.DB.Read().QueryRowContext(ctx, `SELECT language, needs_ocr FROM pages WHERE sha256=? AND page=?`, p.SHA, p.Page).Scan(&lang, &need)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !need) {
		return nil
	}
	if err != nil {
		return err
	}
	if !reader.Languages()["eng"] {
		return jobs.Later{After: time.Hour, Why: "Tesseract is not installed"}
	}
	hindi := l.Settings.Bool("ocr.hindi")
	if (lang == "hi" || lang == "mixed") && !reader.Languages()["hin"] {
		return jobs.Later{After: 6 * time.Hour, Why: "Tesseract's Hindi data is not installed"}
	}
	src, err := l.OpenOriginal(ctx, f)
	if err != nil {
		return err
	}
	src.Close()
	page, err := reader.OCR(ctx, src.Name(), p.Page, hindi)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := l.putPage(ctx, p.SHA, page); err != nil {
		return err
	}
	left := 0
	var ids []int64
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE pages SET method=?, confidence=?, quality=?, words=?, language=?, needs_ocr=0 WHERE sha256=? AND page=?`,
			page.Method, page.Confidence, page.Quality, len(strings.Fields(page.Text)), page.Language, p.SHA, p.Page); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pages WHERE sha256=? AND needs_ocr=1`, p.SHA).Scan(&left); err != nil {
			return err
		}
		if left == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE files SET text_state='ready' WHERE sha256=?`, p.SHA); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT document_id FROM document_files WHERE sha256=?`, p.SHA)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		// Re-index as pages arrive, but not once per page of a long scan.
		if left == 0 || p.Page <= 2 || left%25 == 0 {
			for _, id := range ids {
				if err := l.Queue.EnqueueTx(ctx, tx, "parse", fmt.Sprint(id), parseJob{id}, jobs.Opt{Priority: 4}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	l.Queue.Wake("parse")
	if left == 0 {
		// Fold the page objects into one, so later reads need one request.
		l.forget(p.SHA)
		if pages, err := l.Text(ctx, p.SHA); err == nil && len(pages) > 0 {
			if err := l.putText(ctx, p.SHA, pages); err != nil {
				l.Log.Warn("cannot fold page text", "sha", p.SHA, "err", err)
			}
		}
	}
	return nil
}

// Hurry moves a file's unread pages to the front of the queue.
func (l *Library) Hurry(ctx context.Context, sha string, page int) {
	if !l.DB.Writable() {
		return
	}
	infos, err := l.PageInfos(ctx, sha)
	if err != nil {
		return
	}
	var want []int
	for _, p := range infos {
		if p.NeedsOCR {
			want = append(want, p.Page)
		}
	}
	if len(want) == 0 {
		return
	}
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		for i, n := range want {
			if i >= 40 {
				break
			}
			d := n - page
			if d < 0 {
				d = -d
			}
			if err := l.Queue.EnqueueTx(ctx, tx, "ocr", fmt.Sprintf("%s:%d", sha, n), ocrJob{sha, n}, jobs.Opt{Priority: 200 - min(d, 90), Attempts: 3}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		l.Queue.Wake("ocr")
	}
}

// RequeueOCR asks for pages to be read again. With maxConf above zero, only
// pages read by OCR below that confidence.
func (l *Library) RequeueOCR(ctx context.Context, maxConf float64, limit int) (int, error) {
	rows, err := l.DB.Read().QueryContext(ctx, `SELECT sha256,page FROM pages WHERE (needs_ocr=1) OR (method='ocr' AND confidence<?) LIMIT ?`, maxConf, limit)
	if err != nil {
		return 0, err
	}
	var all []ocrJob
	for rows.Next() {
		var j ocrJob
		rows.Scan(&j.SHA, &j.Page)
		all = append(all, j)
	}
	rows.Close()
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		for _, j := range all {
			if _, err := tx.ExecContext(ctx, `UPDATE pages SET needs_ocr=1 WHERE sha256=? AND page=?`, j.SHA, j.Page); err != nil {
				return err
			}
			if err := l.Queue.EnqueueTx(ctx, tx, "ocr", fmt.Sprintf("%s:%d", j.SHA, j.Page), j, jobs.Opt{Attempts: 3}); err != nil {
				return err
			}
		}
		return nil
	})
	return len(all), err
}

// Refetch downloads a document again from every source that lists it.
func (l *Library) Refetch(ctx context.Context, id int64) error {
	seen, err := l.Sources(ctx, id)
	if err != nil {
		return err
	}
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		for _, s := range seen {
			if s.Source == "upload" {
				continue
			}
			if err := l.Queue.EnqueueTx(ctx, tx, "fetch", s.Source+"|"+s.SourceID, fetchJob{s.Source, s.SourceID}, jobs.Opt{Priority: 50}); err != nil {
				return err
			}
		}
		return nil
	})
	l.Queue.Wake("fetch")
	return err
}

// Reparse reads a document's text again.
func (l *Library) Reparse(ctx context.Context, id int64, text bool) error {
	if text {
		files, err := l.Files(ctx, id)
		if err != nil {
			return err
		}
		for _, f := range files {
			if err := l.Queue.Enqueue(ctx, "text", f.SHA, textJob{f.SHA}, jobs.Opt{Priority: 50}); err != nil {
				return err
			}
		}
	}
	return l.Queue.Enqueue(ctx, "parse", fmt.Sprint(id), parseJob{id}, jobs.Opt{Priority: 50})
}

// ownRefs records the names a document goes by, so an exact search finds it.
func ownRefs(ctx context.Context, tx *sql.Tx, id int64, d Document, j *sources.Judgment) error {
	add := func(kind, norm, raw string) error {
		if norm == "" {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO refs(document_id,kind,norm,raw,law,own) VALUES(?,?,?,?,?,1)`, id, kind, norm, raw, d.Law)
		return err
	}
	if k, n, ok := strings.Cut(d.NumberNorm, ":"); ok {
		if err := add(k, n, d.Number); err != nil {
			return err
		}
		// "8/2026:ct" is also found by "8/2026".
		if bare, _, ok := strings.Cut(n, ":"); ok {
			if err := add(k, bare, d.Number); err != nil {
				return err
			}
		}
	}
	if g := d.Meta["gazette_id"]; g != "" {
		if err := add("gazette", strings.ToUpper(g), g); err != nil {
			return err
		}
	}
	for _, x := range strings.Fields(d.Meta["gsr"]) {
		if err := add("gsr", x+"(e)", "G.S.R. "+x+"(E)"); err != nil {
			return err
		}
	}
	for _, x := range strings.Fields(d.Meta["so"]) {
		if err := add("so", x+"(e)", "S.O. "+x+"(E)"); err != nil {
			return err
		}
	}
	if j != nil && j.CaseNumber != "" {
		for _, r := range refs.Find(j.CaseNumber, 0, "") {
			if r.Kind == "case" {
				if err := add("case", r.Norm, j.CaseNumber); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// parse reads metadata, references and relations from a document's text.
func (l *Library) parse(ctx context.Context, id int64) error {
	d, err := l.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	pages, err := l.DocText(ctx, id)
	if err != nil {
		return err
	}
	var sb strings.Builder
	var all []refs.Ref
	langs := map[string]int{}
	total := 0
	for _, p := range pages {
		if p.File.Label == "Hindi" {
			total++
			continue
		}
		total++
		langs[p.Language]++
		if sb.Len() < 400<<10 {
			sb.WriteString(p.Text)
			sb.WriteString("\n\n")
		}
		if p.N <= 600 {
			all = append(all, refs.Find(p.Text, p.N, d.Law)...)
		}
	}
	text := sb.String()
	ps := ParseText(text)
	j, isJudgment, err := l.JudgmentOf(ctx, id)
	if err != nil {
		return err
	}
	meta := d.Meta
	if !d.Edited {
		if d.Kind == "gazette" || d.Kind == "" {
			if ps.Kind != "" {
				d.Kind = ps.Kind
			}
			if l2 := numberLaw(ps.Number); l2 != "" {
				d.Law = l2
			} else if l2 := GuessLaw(d.Title, d.Department, d.Authority, text); l2 != "" {
				d.Law = l2
			}
		} else if d.Law == "" || d.Law == "general" {
			d.Law = GuessLaw(d.Title, d.Department, d.Authority, text)
		}
		// Minutes, advisories and circulars mention notifications that are not
		// themselves, so only these kinds take a number from their text.
		if d.Number == "" && !isJudgment && numbered[d.Kind] {
			d.Number = ps.Number
			d.NumberNorm = normNumber(d.Kind, d.Number)
		}
		if d.IssuedOn == "" && !isJudgment {
			d.IssuedOn = ps.IssuedOn
			if ps.Loose && d.PublishedOn != "" && !numbered[d.Kind] {
				d.IssuedOn = ""
			}
		}
		if d.EffectiveOn == "" {
			d.EffectiveOn = ps.EffectiveOn
		}
		if strings.HasPrefix(d.Title, "Weekly gazette") || strings.HasPrefix(d.Title, "Extraordinary gazette") {
			if t := firstSentence(text); t != "" && meta["gazette_type"] != "Weekly" {
				d.Title = t
			}
		}
	}
	// A weekly gazette bundles many notifications; none of them is its own.
	if meta["gazette_type"] != "Weekly" {
		if len(ps.GSR) > 0 && len(ps.GSR) <= 3 {
			meta["gsr"] = strings.Join(ps.GSR, " ")
		}
		if len(ps.SO) > 0 && len(ps.SO) <= 3 {
			meta["so"] = strings.Join(ps.SO, " ")
		}
	}
	best, bestN := "", 0
	for k, n := range langs {
		if n > bestN && k != "" {
			best, bestN = k, n
		}
	}
	if d.Summary == "" && !isJudgment {
		d.Summary = shorten(firstSentence(text), 300)
		if strings.EqualFold(d.Summary, d.Title) {
			d.Summary = ""
		}
	}
	// An advisory or a judgment talks about amendments; it does not make them.
	var rel map[string]string
	if amending[d.Kind] {
		rel = refs.Relations(text)
	}
	mj, _ := json.Marshal(meta)
	state := d.State
	if state == "fetching" || state == "failed" || state == "listed" {
		state = "ready"
	}
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET kind=?, law=?, title=?, number=?, number_norm=?, issued_on=?, effective_on=?, date=?, language=?, summary=?, meta=?, page_count=?, state=?, updated_at=? WHERE id=?`,
			d.Kind, d.Law, d.Title, d.Number, d.NumberNorm, d.IssuedOn, d.EffectiveOn, sortDate(d.IssuedOn, d.PublishedOn), best, d.Summary, string(mj), total, state, time.Now().Unix(), id); err != nil {
			return err
		}
		if !d.Edited && d.State != "review" {
			// The gazette copy and the department's copy of one notification
			// differ in bytes but share a number.
			twin, err := findTwin(ctx, tx, id, d.Kind, d.Law, d.NumberNorm, sortDate(d.IssuedOn, d.PublishedOn), d.Source)
			if err != nil {
				return err
			}
			if twin != 0 && !strings.HasPrefix(d.NumberNorm, "gsr:") && !strings.HasPrefix(d.NumberNorm, "so:") {
				from, into := id, twin
				if err := l.merge(ctx, tx, from, into); err != nil {
					return err
				}
				return l.Queue.EnqueueTx(ctx, tx, "parse", fmt.Sprint(into), parseJob{into}, jobs.Opt{Priority: 4})
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM refs WHERE document_id=?`, id); err != nil {
			return err
		}
		var sj *sources.Judgment
		if isJudgment {
			sj = &sources.Judgment{CaseNumber: j.CaseNumber}
		}
		if err := ownRefs(ctx, tx, id, d, sj); err != nil {
			return err
		}
		for _, r := range mergeRefs(all) {
			if d.NumberNorm == r.Kind+":"+r.Norm {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO refs(document_id,kind,norm,raw,law,page,count) VALUES(?,?,?,?,?,?,?)`, id, r.Kind, r.Norm, r.Raw, r.Law, r.Page, r.N); err != nil {
				return err
			}
		}
		if err := linkRefs(ctx, tx, id, rel); err != nil {
			return err
		}
		if meta["pronouncement"] == "itat" {
			if err := queuePronounced(ctx, tx, d, all); err != nil {
				return err
			}
		}
		return l.touch(ctx, tx, id)
	})
	if err == nil {
		l.changed()
	}
	return err
}

// queuePronounced lists the cases of a pronouncement list for a person, as the
// tribunal gives out its orders only after a CAPTCHA.
func queuePronounced(ctx context.Context, tx *sql.Tx, d Document, found []refs.Ref) error {
	for _, r := range found {
		if r.Kind != "case" {
			continue
		}
		var held int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM refs INDEXED BY refs_own WHERE kind='case' AND norm=? AND own=1`, r.Norm).Scan(&held); err != nil {
			return err
		}
		if held > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO human_queue(source,source_id,title,detail,official_url,date,created_at) VALUES('itat',?,?,?,?,?,?)`,
			r.Norm, r.Raw, "ITAT "+d.Meta["bench"]+", in: "+d.Title, sources.ITATOrders, d.Date, time.Now().Unix()); err != nil {
			return err
		}
	}
	return nil
}

// mergeRefs adds up the same reference across pages.
func mergeRefs(in []refs.Ref) []refs.Ref {
	ix := map[string]int{}
	var out []refs.Ref
	for _, r := range in {
		k := r.Kind + "|" + r.Norm + "|" + r.Law
		if i, ok := ix[k]; ok {
			out[i].N += r.N
			continue
		}
		ix[k] = len(out)
		out = append(out, r)
		if len(out) >= 3000 {
			break
		}
	}
	return out
}

const linkable = `('notification','circular','instruction','order','gsr','so','case','gazette')`

// twinByFile finds another document with the same file and number, or none. The
// plus sign is there for the reason twinByNumber gives.
const twinByFile = `SELECT d.id FROM document_files f JOIN documents d ON d.id=f.document_id JOIN documents me ON me.id=?2
	WHERE f.sha256=?1 AND d.id<>me.id AND (d.number_norm=me.number_norm OR d.number_norm='' OR me.number_norm='')
	AND NOT EXISTS (SELECT 1 FROM document_sources s WHERE s.document_id=d.id AND +s.source=?3) LIMIT 1`

// linkOwn finds what a document cites. refs_own keeps it from reading every
// other mention of the same number.
const linkOwn = `UPDATE refs SET target_id=(
		SELECT o.document_id FROM refs o INDEXED BY refs_own JOIN documents d ON d.id=o.document_id WHERE o.kind=refs.kind AND o.norm=refs.norm AND o.own=1 AND o.document_id<>refs.document_id
		AND (refs.law='' OR o.law=refs.law OR refs.kind IN ('gsr','so','gazette','case') OR instr(refs.norm,':')>0)
		GROUP BY o.norm HAVING count(DISTINCT o.document_id)=1)
	WHERE document_id=? AND own=0 AND kind IN ` + linkable

// linkEarlier points citations of document ?1, made before we had it, at it.
// It starts from the document's own few numbers. Starting from the citations
// reads every one we hold, which takes the only write lock for many seconds
// and makes sign-in and every button wait. CROSS JOIN fixes that order.
const linkEarlier = `UPDATE refs SET target_id=?1 WHERE id IN (
	SELECT r.id FROM refs o CROSS JOIN refs r ON r.norm=o.norm AND r.kind=o.kind
	WHERE o.document_id=?1 AND o.own=1 AND r.own=0 AND r.target_id IS NULL AND r.document_id<>?1
	AND (r.law='' OR o.law=r.law OR instr(r.norm,':')>0) AND r.kind IN ` + linkable + `)`

// linkRefs resolves citations to documents we hold, in both directions, and
// records the relation each citation expresses.
func linkRefs(ctx context.Context, tx *sql.Tx, id int64, rel map[string]string) error {
	// What this document cites. A bare number must be unambiguous.
	if _, err := tx.ExecContext(ctx, linkOwn, id); err != nil {
		return err
	}
	// Documents that cited this one before we had it.
	if _, err := tx.ExecContext(ctx, linkEarlier, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM relations WHERE from_id=? AND origin='auto'`, id); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind,norm,target_id FROM refs WHERE document_id=? AND target_id IS NOT NULL`, id)
	if err != nil {
		return err
	}
	type lk struct {
		target int64
		kind   string
	}
	var links []lk
	for rows.Next() {
		var k, n string
		var t int64
		if err := rows.Scan(&k, &n, &t); err != nil {
			rows.Close()
			return err
		}
		r := rel[k+"|"+n]
		if r == "" {
			r = "cites"
		}
		links = append(links, lk{t, r})
	}
	rows.Close()
	for _, x := range links {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO relations(from_id,to_id,kind,confidence) VALUES(?,?,?,?)`, id, x.target, x.kind, 0.8); err != nil {
			return err
		}
	}
	// Earlier documents that cite this one only become links now.
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO relations(from_id,to_id,kind,confidence) SELECT DISTINCT document_id, ?1, 'cites', 0.6 FROM refs WHERE target_id=?1 AND document_id<>?1
		AND NOT EXISTS(SELECT 1 FROM relations r WHERE r.from_id=refs.document_id AND r.to_id=?1)`, id)
	return err
}

var subjLine = regexp.MustCompile(`(?is)\b(?:subject\s*[:.—–-]+|sub\s*(?:[:.—–]+-*|-+\s))\s*(.{20,400}?)(?:\n\s*\n|(?:-|–|—)?\s*reg(?:arding)?\.?|\n\s*(?:Sir|Madam|In exercise|Attention|Reference|Kind))`)

// firstSentence picks a short description from the text.
func firstSentence(text string) string {
	head := text
	if len(head) > 8000 {
		head = head[:8000]
	}
	if m := subjLine.FindStringSubmatch(head); m != nil {
		return model.Clean(m[1])
	}
	if i := strings.Index(head, "In exercise of"); i >= 0 {
		return model.Clean(strings.ToValidUTF8(head[i:min(len(head), i+1200)], ""))
	}
	return ""
}

// shorten cuts a sentence between two words.
func shorten(s string, n int) string {
	t := model.Trunc(s, n)
	if t == s {
		return s
	}
	if i := strings.LastIndexByte(t, ' '); i > 0 {
		t = strings.TrimRight(t[:i], " ,;:(") + "…"
	}
	return t
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func jobsOpt(p int) jobs.Opt { return jobs.Opt{Priority: p} }
