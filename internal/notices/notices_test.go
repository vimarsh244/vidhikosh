package notices

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/replica"
)

func open(t *testing.T, dir string) *Service {
	t.Helper()
	s, err := New(config.Config{SecretKey: strings.Repeat("k", 40), CacheDir: dir, StorageDriver: "local"}, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() replica.SyncSettings { return replica.SyncSettings{Interval: time.Minute} }, func(error) {}, func(ctx context.Context) { <-ctx.Done() })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Replica.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClientsAreSeparate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	const name, gstin = "Zephyr Tradelink Private Limited", "24AABCU9603R1ZX"
	id, err := s.SaveClient(ctx, 1, Client{Name: name, GSTIN: gstin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nid, err := s.SaveNotice(ctx, 1, Notice{ClientID: id, Title: "Quixotic demand", Kind: "drc-01", Law: "gst", DueOn: "2026-12-20", Status: "open"})
	if err != nil {
		t.Fatal(err)
	}
	secretBody := []byte("%PDF-1.4 the very private contents of a notice")
	if err := s.AddFile(ctx, 1, nid, "notice", "n.pdf", "application/pdf", secretBody, "the very private contents"); err != nil {
		t.Fatal(err)
	}
	fs, err := s.Files(ctx, 1, nid)
	if err != nil || len(fs) != 1 || fs[0].Name != "n.pdf" {
		t.Fatalf("%v %+v", err, fs)
	}
	if _, b, err := s.OpenFile(ctx, 1, fs[0].ID); err != nil || !bytes.Equal(b, secretBody) {
		t.Fatal(err)
	}
	// Another member of staff sees none of it.
	if cs, _ := s.Clients(ctx, 2, false); len(cs) != 0 {
		t.Fatal("a stranger lists the client")
	}
	if ns, _ := s.Notices(ctx, 2, 0, ""); len(ns) != 0 {
		t.Fatal("a stranger lists the notice")
	}
	for name, err := range map[string]error{
		"client":   func() error { _, e := s.Client(ctx, 2, id); return e }(),
		"notice":   func() error { _, _, e := s.Notice(ctx, 2, nid); return e }(),
		"missing":  func() error { _, _, e := s.Notice(ctx, 2, 999); return e }(),
		"file":     func() error { _, _, e := s.OpenFile(ctx, 2, fs[0].ID); return e }(),
		"files":    func() error { _, e := s.Files(ctx, 2, nid); return e }(),
		"save":     func() error { _, e := s.SaveNotice(ctx, 2, Notice{ID: nid, ClientID: id}); return e }(),
		"add":      s.AddFile(ctx, 2, nid, "notice", "x", "application/pdf", nil, ""),
		"log":      func() error { _, e := s.Events(ctx, 2, id, 10); return e }(),
		"takeover": func() error { _, e := s.SaveClient(ctx, 2, Client{ID: id, Name: "x"}, []int64{2}); return e }(),
	} {
		if !errors.Is(err, ErrNoAccess) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A notice cannot be moved into another person's client.
	other, _ := s.SaveClient(ctx, 2, Client{Name: "Other"}, nil)
	if _, err := s.SaveNotice(ctx, 2, Notice{ID: nid, ClientID: other, Title: "stolen"}); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("notice moved: %v", err)
	}
	if err := s.Replica.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	// Nothing readable is on disk.
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, w := range []string{"Zephyr", gstin, "Quixotic", "private contents", "n.pdf"} {
			if bytes.Contains(b, []byte(w)) {
				t.Errorf("%q is readable in %s", w, p)
			}
		}
		return nil
	})
	// It opens again, and the next due date is found.
	s = open(t, dir)
	defer s.Replica.Stop(ctx)
	cs, err := s.Clients(ctx, 1, false)
	if err != nil || len(cs) != 1 || cs[0].Name != name || cs[0].PAN != "AABCU9603R" || cs[0].Open != 1 || cs[0].NextDue != "2026-12-20" {
		t.Fatalf("%v %+v", err, cs)
	}
	due, err := s.Due(ctx, time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), 3)
	if err != nil || len(due[1]) != 1 {
		t.Fatalf("%v %+v", err, due)
	}
	s.Reminded(ctx, due[1][0], 3)
	if due, _ := s.Due(ctx, time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), 3); len(due) != 0 {
		t.Fatal("reminded twice")
	}
}

func TestSecondFactor(t *testing.T) {
	// RFC 6238, appendix B, SHA-1, last six digits.
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 20000000000: "353130"} {
		if got := code([]byte("12345678901234567890"), at/30); got != want {
			t.Errorf("%d: %s, want %s", at, got, want)
		}
	}
	ctx := context.Background()
	s := open(t, t.TempDir())
	defer s.Replica.Stop(ctx)
	e, err := s.Enrol(ctx, 7, "a@b.c", "Site")
	if err != nil || len(e.PNG) == 0 {
		t.Fatal(err)
	}
	if again, _ := s.Enrol(ctx, 7, "a@b.c", "Site"); again.Secret != e.Secret {
		t.Fatal("reloading the page changed the key")
	}
	if s.HasFactor(ctx, 7) {
		t.Fatal("confirmed without a code")
	}
	key, _ := b32.DecodeString(e.Secret)
	now := code(key, time.Now().Unix()/30)
	if ok, _ := s.CheckCode(ctx, 7, "000000"); ok && now != "000000" {
		t.Fatal("wrong code accepted")
	}
	if ok, err := s.CheckCode(ctx, 7, now); !ok || err != nil {
		t.Fatal("right code refused", err)
	}
	if ok, _ := s.CheckCode(ctx, 7, now); ok {
		t.Fatal("code used twice")
	}
	if !s.HasFactor(ctx, 7) {
		t.Fatal("not confirmed")
	}
	if _, err := s.Enrol(ctx, 7, "a@b.c", "Site"); err == nil {
		t.Fatal("the key is shown again")
	}
	rc, err := s.NewRecovery(ctx, 7)
	if err != nil || len(rc) != 8 {
		t.Fatal(err)
	}
	if ok, _ := s.CheckCode(ctx, 7, rc[0]); !ok {
		t.Fatal("recovery code refused")
	}
	if ok, _ := s.CheckCode(ctx, 7, rc[0]); ok {
		t.Fatal("recovery code used twice")
	}
	if ok, _ := s.CheckCode(ctx, 8, rc[1]); ok {
		t.Fatal("someone else's recovery code accepted")
	}
}

func TestParse(t *testing.T) {
	n := Parse(`FORM GST DRC-01 [See rule 142(1)] Reference No: ZD240126012345X Date: 05/01/2026
	Tax Period: F.Y. 2021-22. Show cause notice under section 73 of the Central Goods and Services Tax Act, 2017.
	Input tax credit was availed in contravention of section 16(2)(c). Total demand: Rs. 12,34,567.00
	You are directed to furnish a reply on or before 04/02/2026.`)
	if n.Kind != "drc-01" || n.Law != "gst" || n.Reference != "ZD240126012345X" || n.IssuedOn != "2026-01-05" || n.DueOn != "2026-02-04" || n.Period != "2021-22" || n.Demand != "12,34,567.00" || !strings.Contains(n.Sections, "16") || !strings.Contains(n.Sections, "73@cgst-act") {
		t.Fatalf("%+v", n)
	}
	n = Parse(`FORM GST DRC-01A Part A dated 01.12.2026. You may make your submission within 15 days.`)
	if n.Kind != "drc-01a" || n.DueOn != "2026-12-16" {
		t.Fatalf("%+v", n)
	}
	n = Parse(`Notice under section 143(2) of the Income-tax Act, 1961. Assessment Year: 2025-26. DIN & Notice No: ITBA/AST/S/143(2)/2026-27/1234567890(1)`)
	if n.Kind != "it-143-2" || n.Law != "income-tax" || n.Period != "2025-26" || !strings.HasPrefix(n.Reference, "ITBA/AST") {
		t.Fatalf("%+v", n)
	}
}
