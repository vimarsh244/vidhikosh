package library

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vimarsh244/vidhikosh/internal/db"
)

func linkDB(t *testing.T) *db.DB {
	t.Helper()
	d := db.New()
	if err := d.Use(filepath.Join(t.TempDir(), "app.db"), true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

// A new document is linked from the documents that cited it before it came.
func TestLinkEarlier(t *testing.T) {
	ctx := context.Background()
	d := linkDB(t)
	want := map[int64]bool{}
	err := d.Write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 12; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO documents(id,slug,kind,title,created_at,updated_at) VALUES(?,?,'circular','x',1,1)`, i, fmt.Sprint(i)); err != nil {
				return err
			}
		}
		for i, r := range []struct {
			doc             int64
			kind, norm, law string
			own             int
			target          any
			link            bool
		}{
			{1, "notification", "8/2026", "gst", 1, nil, false},
			{1, "gsr", "1006(e)", "gst", 1, nil, false},
			{1, "notification", "8/2026:ct", "gst", 1, nil, false},
			{1, "section", "16", "gst", 1, nil, false},
			{2, "notification", "8/2026", "gst", 0, nil, true},
			{3, "notification", "8/2026", "", 0, nil, true},
			{4, "notification", "8/2026", "customs", 0, nil, false},   // another law's number 8
			{5, "notification", "8/2026:ct", "customs", 0, nil, true}, // the series settles it
			{6, "gsr", "1006(e)", "gst", 0, nil, true},
			{7, "circular", "8/2026", "gst", 0, nil, false},     // another kind
			{8, "notification", "8/2026", "gst", 1, nil, false}, // its own number
			{9, "notification", "8/2026", "gst", 0, 10, false},  // already linked
			{1, "notification", "8/2026", "gst", 0, nil, false}, // itself
			{11, "section", "16", "gst", 0, nil, false},         // not a document
			{12, "notification", "9/2026", "gst", 0, nil, false},
		} {
			id := int64(i + 1)
			if _, err := tx.ExecContext(ctx, `INSERT INTO refs(id,document_id,kind,norm,raw,law,own,target_id) VALUES(?,?,?,?,'x',?,?,?)`, id, r.doc, r.kind, r.norm, r.law, r.own, r.target); err != nil {
				return err
			}
			if r.link {
				want[id] = true
			}
		}
		_, err := tx.ExecContext(ctx, linkEarlier, 1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.Read().Query(`SELECT id FROM refs WHERE target_id=1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got[id] = true
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("linked %v, want %v", got, want)
	}
}

// These run for every document, most of them holding the only write lock, so none
// may read a whole table, or everything of one source or law.
func TestLookupsUseIndexes(t *testing.T) {
	r := linkDB(t).Read()
	for name, c := range map[string]struct {
		q     string
		args  int
		index []string
	}{
		"linkOwn":      {linkOwn, 1, []string{"refs_own "}},
		"linkEarlier":  {linkEarlier, 1, []string{"refs_norm "}},
		"twinByNumber": {twinByNumber, 6, []string{"documents_number (number_norm=?)", "document_sources_doc (document_id=?)"}},
		"twinByFile":   {twinByFile, 3, []string{"document_files_sha (sha256=?)", "document_sources_doc (document_id=?)"}},
		"scannedPages": {scannedPages, 1, []string{"PRIMARY KEY (sha256=?)"}},
	} {
		rows, err := r.Query(`EXPLAIN QUERY PLAN `+c.q, make([]any, c.args)...)
		if err != nil {
			t.Fatal(name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, x int
			var s string
			if err := rows.Scan(&id, &parent, &x, &s); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, s)
			if strings.HasPrefix(s, "SCAN") {
				t.Errorf("%s reads a whole table: %s", name, s)
			}
		}
		rows.Close()
		for _, x := range c.index {
			if !strings.Contains(strings.Join(plan, "; "), x) {
				t.Errorf("%s does not use %s: %q", name, x, plan)
			}
		}
	}
}
