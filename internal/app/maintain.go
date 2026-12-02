package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/vimarsh244/vidhikosh/internal/notices"
	"github.com/vimarsh244/vidhikosh/internal/replica"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/storage"
)

// Task runs one maintenance job by name.
func (a *App) task(name string) func(context.Context) error {
	switch name {
	case "snapshot":
		return a.Index.Snapshot
	case "restoretest":
		return a.RestoreTest
	case "mirror":
		return a.MirrorBucket
	case "parquet":
		return a.ExportParquet
	case "orphans":
		return a.CheckOrphans
	}
	return nil
}

// RunTask starts a maintenance job now, in the background.
func (a *App) RunTask(name string) error {
	f := a.task(name)
	if f == nil {
		return fmt.Errorf("unknown task %q", name)
	}
	if _, busy := a.busy.LoadOrStore(name, true); busy {
		return errors.New("that is already running")
	}
	ctx := a.run
	if ctx == nil {
		a.busy.Delete(name)
		return errors.New("the app is still starting")
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer a.busy.Delete(name)
		a.record(ctx, name, f(ctx))
	}()
	return nil
}

func (a *App) record(ctx context.Context, name string, err error) {
	if ctx.Err() != nil {
		return
	}
	msg := ""
	if err != nil {
		msg = err.Error()
		a.Log.Error("maintenance failed", "task", name, "err", err)
	}
	a.Settings.SetState(ctx, name, time.Now().UTC().Format(time.RFC3339))
	a.Settings.SetState(ctx, name+".error", msg)
}

// StorageTest writes, reads, lists and deletes one object.
func (a *App) StorageTest(ctx context.Context) (string, error) {
	key := "tmp/check-" + secret.Token(8)
	body := []byte("vidhikosh storage check")
	start := time.Now()
	if _, err := a.Store.Put(ctx, key, body, "text/plain", storage.Cond{}); err != nil {
		return "", fmt.Errorf("write: %w", err)
	}
	defer a.Store.Delete(context.WithoutCancel(ctx), key)
	put := time.Since(start)
	start = time.Now()
	got, _, err := storage.ReadAll(ctx, a.Store, key, 1<<10)
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	get := time.Since(start)
	if string(got) != string(body) {
		return "", errors.New("the object read back was different")
	}
	found := false
	if err := a.Store.List(ctx, "tmp/", func(o storage.Object) error { found = found || o.Key == key; return nil }); err != nil {
		return "", fmt.Errorf("list: %w", err)
	}
	if !found {
		return "", errors.New("the object was not listed")
	}
	if _, err := a.Store.Put(ctx, key, body, "text/plain", storage.Cond{IfAbsent: true}); a.Cfg.StorageDriver == "s3" && err == nil {
		return "", errors.New("the bucket ignored a conditional write, so two instances could both become the writer")
	}
	if err := a.Store.Delete(ctx, key); err != nil {
		return "", fmt.Errorf("delete: %w", err)
	}
	return fmt.Sprintf("Works. Write %d ms, read %d ms.", put.Milliseconds(), get.Milliseconds()), nil
}

// mirrored are the prefixes copied to the second bucket. The search snapshot
// can be rebuilt, and temporary objects need no copy.
func mirrored(key string) bool {
	return !strings.HasPrefix(key, "db/search/") && !strings.HasPrefix(key, "tmp/") && !strings.HasPrefix(key, notices.Prefix+"/") && key != "db/lease.json"
}

// MirrorBucket copies new and changed objects to the second bucket. It never
// deletes originals there, so a mistake here cannot reach the copy.
func (a *App) MirrorBucket(ctx context.Context) error {
	if !a.Cfg.Mirror.Configured() {
		return errors.New("no mirror bucket is set")
	}
	dst := storage.Store(storage.NewS3(a.Cfg.Mirror))
	if a.mirror != nil {
		dst = a.mirror
	}
	n, size, err := a.mirrorStore(ctx, a.Store, dst, a.Replica)
	if err != nil {
		return err
	}
	if a.Notices != nil && a.mirror == nil {
		// Client notices are encrypted, and go under their own prefix.
		n2, size2, err := a.mirrorStore(ctx, a.Notices.Store, storage.NewS3(notices.StoreConfig(a.Cfg.Mirror)), a.Notices.Replica)
		if err != nil {
			return fmt.Errorf("notices: %w", err)
		}
		n, size = n+n2, size+size2
	}
	a.Settings.SetState(ctx, "mirror.result", fmt.Sprintf("%d objects copied, %d KB", n, size>>10))
	return nil
}

func (a *App) mirrorStore(ctx context.Context, src, dst storage.Store, rep *replica.Manager) (n int, bytes int64, err error) {
	// What is recorded must be in the bucket before it is copied.
	if a.Cfg.StorageDriver == "s3" {
		if err := rep.Sync(ctx); err != nil {
			return 0, 0, err
		}
	}
	have := map[string]int64{}
	if err := dst.List(ctx, "", func(o storage.Object) error { have[o.Key] = o.Size; return nil }); err != nil {
		return 0, 0, fmt.Errorf("list the mirror: %w", err)
	}
	var todo []storage.Object
	live := map[string]bool{}
	if err := src.List(ctx, "", func(o storage.Object) error {
		if !mirrored(o.Key) {
			return nil
		}
		live[o.Key] = true
		// Originals and text never change; the marker does, at the same size.
		if n, ok := have[o.Key]; !ok || n != o.Size || o.Key == "db/marker.json" {
			todo = append(todo, o)
		}
		return nil
	}); err != nil {
		return 0, 0, fmt.Errorf("list the bucket: %w", err)
	}
	// An emptied bucket must never empty its copy.
	if _, ok := have["db/marker.json"]; ok && !live["db/marker.json"] {
		return 0, 0, errors.New("the main bucket has no database marker, so nothing was mirrored")
	}
	var marker *storage.Object
	for _, o := range todo {
		if o.Key == "db/marker.json" {
			marker = &o
			continue
		}
		if err := a.copyTo(ctx, src, dst, o); errors.Is(err, storage.ErrNotFound) {
			continue // compacted away since it was listed
		} else if err != nil {
			return 0, 0, fmt.Errorf("%s: %w", o.Key, err)
		}
		n++
		bytes += o.Size
	}
	// The marker goes last: it names a generation that is then complete.
	if marker != nil {
		if err := a.copyTo(ctx, src, dst, *marker); err != nil {
			return n, bytes, err
		}
	}
	// Replica files are compacted all the time; drop ones that are gone here.
	for k := range have {
		if strings.HasPrefix(k, "db/app/") && !live[k] {
			if err := dst.Delete(ctx, k); err != nil {
				return n, bytes, err
			}
		}
	}
	return n, bytes, nil
}

func (a *App) copyTo(ctx context.Context, src, dst storage.Store, o storage.Object) error {
	r, _, err := src.Get(ctx, o.Key)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.CreateTemp(a.Cfg.CacheDir, "mirror-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return dst.PutFile(ctx, o.Key, f.Name(), contentType(o.Key))
}

func contentType(key string) string {
	switch path.Ext(key) {
	case ".pdf":
		return "application/pdf"
	case ".html":
		return "text/html"
	case ".jpg":
		return "image/jpeg"
	case ".json":
		return "application/json"
	}
	return "application/octet-stream"
}

// CheckOrphans compares the bucket's originals with the catalogue. It only
// reports: nothing is deleted.
func (a *App) CheckOrphans(ctx context.Context) error {
	known := map[string]bool{}
	rows, err := a.DB.Read().QueryContext(ctx, `SELECT storage_key FROM files`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		known[k] = false
	}
	rows.Close()
	var extra int
	var size int64
	var sample string
	if err := a.Store.List(ctx, "originals/", func(o storage.Object) error {
		if _, ok := known[o.Key]; ok {
			known[o.Key] = true
			return nil
		}
		// A file stored moments ago may not be recorded yet.
		if time.Since(o.Modified) > time.Hour {
			extra++
			size += o.Size
			sample = o.Key
		}
		return nil
	}); err != nil {
		return err
	}
	missing := 0
	var gone string
	for k, ok := range known {
		if !ok {
			missing++
			gone = k
		}
	}
	msg := fmt.Sprintf("%d originals recorded, %d missing from storage, %d stored but not recorded (%d KB).", len(known), missing, extra, size>>10)
	if sample != "" {
		msg += " For example " + sample + "."
	}
	a.Settings.SetState(ctx, "orphans.result", msg)
	if missing > 0 {
		return fmt.Errorf("%d originals are missing from storage, for example %s", missing, gone)
	}
	return nil
}

// The catalogue as it is exported: plain columns any Parquet reader opens.
type (
	docRow struct {
		ID          int64  `parquet:"id"`
		Slug        string `parquet:"slug"`
		Kind        string `parquet:"kind,dict"`
		Title       string `parquet:"title"`
		Number      string `parquet:"number"`
		Authority   string `parquet:"authority,dict"`
		Department  string `parquet:"department,dict"`
		Law         string `parquet:"law,dict"`
		IssuedOn    string `parquet:"issued_on"`
		PublishedOn string `parquet:"published_on"`
		EffectiveOn string `parquet:"effective_on"`
		Date        string `parquet:"date"`
		Status      string `parquet:"status,dict"`
		Language    string `parquet:"language,dict"`
		Summary     string `parquet:"summary"`
		Meta        string `parquet:"meta"`
		Source      string `parquet:"source,dict"`
		State       string `parquet:"state,dict"`
		Hidden      int64  `parquet:"hidden"`
		Edited      int64  `parquet:"edited"`
		Pages       int64  `parquet:"pages"`
		CreatedAt   int64  `parquet:"created_at"`
		UpdatedAt   int64  `parquet:"updated_at"`
	}
	fileRow struct {
		SHA        string `parquet:"sha256"`
		StorageKey string `parquet:"storage_key"`
		Mime       string `parquet:"mime,dict"`
		Size       int64  `parquet:"size"`
		Pages      int64  `parquet:"pages"`
		FetchedAt  int64  `parquet:"fetched_at"`
		Document   int64  `parquet:"document_id"`
		URL        string `parquet:"url"`
		Label      string `parquet:"label,dict"`
		Position   int64  `parquet:"position"`
	}
	sourceRow struct {
		Document int64  `parquet:"document_id"`
		Source   string `parquet:"source,dict"`
		SourceID string `parquet:"source_id"`
		PageURL  string `parquet:"page_url"`
		FileURL  string `parquet:"file_url"`
		First    int64  `parquet:"first_seen"`
		Last     int64  `parquet:"last_seen"`
	}
	refRow struct {
		Document int64  `parquet:"document_id"`
		Kind     string `parquet:"kind,dict"`
		Norm     string `parquet:"norm"`
		Raw      string `parquet:"raw"`
		Law      string `parquet:"law,dict"`
		Page     int64  `parquet:"page"`
		Own      int64  `parquet:"own"`
		Target   int64  `parquet:"target_id"`
		Count    int64  `parquet:"count"`
	}
	relRow struct {
		From       int64   `parquet:"from_id"`
		To         int64   `parquet:"to_id"`
		Kind       string  `parquet:"kind,dict"`
		Confidence float64 `parquet:"confidence"`
		Origin     string  `parquet:"origin,dict"`
	}
	judgmentRow struct {
		Document   int64  `parquet:"document_id"`
		Court      string `parquet:"court,dict"`
		Bench      string `parquet:"bench,dict"`
		Case       string `parquet:"case_number"`
		Petitioner string `parquet:"petitioner"`
		Respondent string `parquet:"respondent"`
		Judges     string `parquet:"judges"`
		Outcome    string `parquet:"outcome,dict"`
		CNR        string `parquet:"cnr"`
	}
	hsnRow struct {
		Code        string `parquet:"code"`
		Type        string `parquet:"type,dict"`
		Description string `parquet:"description"`
	}
	dueRow struct {
		On       string `parquet:"due_on"`
		Law      string `parquet:"law,dict"`
		Title    string `parquet:"title"`
		Detail   string `parquet:"detail"`
		Original string `parquet:"original_due_on"`
		Origin   string `parquet:"origin,dict"`
		Document int64  `parquet:"document_id"`
	}
	provisionRow struct {
		Act     string `parquet:"act,dict"`
		Number  string `parquet:"number"`
		Heading string `parquet:"heading"`
		Chapter string `parquet:"chapter,dict"`
		SeenOn  string `parquet:"seen_on"`
		Body    string `parquet:"body"`
	}
)

// ExportParquet writes the catalogue to the bucket as Parquet files. People's
// accounts, notes and settings are left out.
func (a *App) ExportParquet(ctx context.Context) error {
	day := time.Now().UTC().Format("2006-01-02")
	var total int
	tables := []struct {
		name string
		run  func(string) (int, error)
	}{
		{"documents", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT id,slug,kind,title,number,authority,department,law,issued_on,published_on,effective_on,date,status,language,summary,meta,primary_source,state,hidden,edited,page_count,created_at,updated_at FROM documents`, func(r *docRow) []any {
				return []any{&r.ID, &r.Slug, &r.Kind, &r.Title, &r.Number, &r.Authority, &r.Department, &r.Law, &r.IssuedOn, &r.PublishedOn, &r.EffectiveOn, &r.Date, &r.Status, &r.Language, &r.Summary, &r.Meta, &r.Source, &r.State, &r.Hidden, &r.Edited, &r.Pages, &r.CreatedAt, &r.UpdatedAt}
			})
		}},
		{"files", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT f.sha256,f.storage_key,f.mime,f.size,f.page_count,f.fetched_at,df.document_id,df.url,df.label,df.position FROM files f JOIN document_files df ON df.sha256=f.sha256`, func(r *fileRow) []any {
				return []any{&r.SHA, &r.StorageKey, &r.Mime, &r.Size, &r.Pages, &r.FetchedAt, &r.Document, &r.URL, &r.Label, &r.Position}
			})
		}},
		{"sources", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT document_id,source,source_id,page_url,file_url,first_seen,last_seen FROM document_sources`, func(r *sourceRow) []any {
				return []any{&r.Document, &r.Source, &r.SourceID, &r.PageURL, &r.FileURL, &r.First, &r.Last}
			})
		}},
		{"refs", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT document_id,kind,norm,raw,law,page,own,coalesce(target_id,0),count FROM refs`, func(r *refRow) []any {
				return []any{&r.Document, &r.Kind, &r.Norm, &r.Raw, &r.Law, &r.Page, &r.Own, &r.Target, &r.Count}
			})
		}},
		{"relations", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT from_id,to_id,kind,confidence,origin FROM relations`, func(r *relRow) []any { return []any{&r.From, &r.To, &r.Kind, &r.Confidence, &r.Origin} })
		}},
		{"judgments", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT document_id,court,bench,case_number,petitioner,respondent,judges,outcome,cnr FROM judgments`, func(r *judgmentRow) []any {
				return []any{&r.Document, &r.Court, &r.Bench, &r.Case, &r.Petitioner, &r.Respondent, &r.Judges, &r.Outcome, &r.CNR}
			})
		}},
		{"hsn", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT code,type,description FROM hsn_codes`, func(r *hsnRow) []any { return []any{&r.Code, &r.Type, &r.Description} })
		}},
		{"due_dates", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT due_on,law,title,detail,original_due_on,origin,coalesce(document_id,0) FROM due_dates`, func(r *dueRow) []any {
				return []any{&r.On, &r.Law, &r.Title, &r.Detail, &r.Original, &r.Origin, &r.Document}
			})
		}},
		{"provisions", func(p string) (int, error) {
			return dump(ctx, a, p, `SELECT a.slug,p.number,p.heading,p.chapter,v.seen_on,v.body FROM provision_versions v JOIN provisions p ON p.id=v.provision_id JOIN acts a ON a.id=p.act_id`, func(r *provisionRow) []any {
				return []any{&r.Act, &r.Number, &r.Heading, &r.Chapter, &r.SeenOn, &r.Body}
			})
		}},
	}
	for _, t := range tables {
		tmp := filepath.Join(a.Cfg.CacheDir, "export-"+t.name+".parquet")
		n, err := t.run(tmp)
		if err == nil {
			err = a.Store.PutFile(ctx, "export/"+day+"/"+t.name+".parquet", tmp, "application/vnd.apache.parquet")
		}
		os.Remove(tmp)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		total += n
	}
	// Keep a week of exports.
	old := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	var drop []string
	if err := a.Store.List(ctx, "export/", func(o storage.Object) error {
		if p := strings.Split(o.Key, "/"); len(p) == 3 && p[1] < old {
			drop = append(drop, o.Key)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, k := range drop {
		if err := a.Store.Delete(ctx, k); err != nil {
			return err
		}
	}
	a.Settings.SetState(ctx, "parquet.result", fmt.Sprintf("%d rows in export/%s", total, day))
	return nil
}

func dump[T any](ctx context.Context, a *App, path, query string, dst func(*T) []any) (n int, err error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	w := parquet.NewGenericWriter[T](f, parquet.Compression(&parquet.Zstd))
	rows, err := a.DB.Read().QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	buf := make([]T, 0, 512)
	flush := func() error {
		_, err := w.Write(buf)
		n += len(buf)
		buf = buf[:0]
		return err
	}
	for rows.Next() {
		var r T
		if err := rows.Scan(dst(&r)...); err != nil {
			return n, err
		}
		if buf = append(buf, r); len(buf) == cap(buf) {
			if err := flush(); err != nil {
				return n, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	if err := flush(); err != nil {
		return n, err
	}
	if err := w.Close(); err != nil {
		return n, err
	}
	return n, f.Close()
}
