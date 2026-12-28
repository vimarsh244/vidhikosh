package web

import (
	"context"
	"strings"
	"testing"
)

func TestRaiseMarks(t *testing.T) {
	for in, want := range map[string]string{
		"under section 41 5 [***]":          "under section 41 <sup>5</sup>[***]",
		"after the 6 [thirtieth day]":       "after the <sup>6</sup>[thirtieth day]",
		"under section 5 [as it stood]":     "under section 5 [as it stood]",
		`<a href="/x">section 41</a> 5 [x]`: `<a href="/x">section 41</a> <sup>5</sup>[x]`,
		"invoice or 7 [****] debit note":    "invoice or <sup>7</sup>[****] debit note",
		"provisions of 4 [section 41]":      "provisions of <sup>4</sup>[section 41]",
		"no marks in 2017":                  "no marks in 2017",
	} {
		if got := raiseMarks(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestSections(t *testing.T) {
	kept := "61@cgst-act, 16(2)@cgst-act, rule 36, 36@cgst-rules"
	shown := showSections(kept)
	if shown != "61 CGST Act, 16(2) CGST Act, rule 36, 36 CGST Rules" {
		t.Errorf("shown as %q", shown)
	}
	if got := readSections(shown); got != kept {
		t.Errorf("read back as %q", got)
	}
	if got := readSections("Section 16(2) of the CGST Act, section 61"); got != "16(2)@cgst-act, section 61" {
		t.Errorf("typed in full gave %q", got)
	}
}

func TestDocRef(t *testing.T) {
	x := newSite(t)
	x.user("asha@firm.example", "editor")
	id := x.addDocument("Clarification on refund", "This circular clarifies the refund of input tax credit.")
	if err := x.a.DB.Exec(context.Background(), `UPDATE documents SET number='183/15/2022-GST' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"d1", "1", "/d/1/clarification-on-refund", "https://library.example/d/1?q=x", " 183/15/2022-gst "} {
		if got, err := x.s.docRef(context.Background(), ref); err != nil || got != id {
			t.Errorf("%q gave %d, %v", ref, got, err)
		}
	}
	for _, ref := range []string{"", "99/2099-GST"} {
		if _, err := x.s.docRef(context.Background(), ref); err == nil {
			t.Errorf("%q was accepted", ref)
		}
	}
}

func TestTableRows(t *testing.T) {
	got := paras("shall be substituted, namely:\"TABLE-1\nSl.\nNo.\n\nTariff item\n\nDescription of\ngoods\n\n1\n\n1511 10 00\n\nPalm Oil\n\n2\n\n7404 00 22\n\nBrass Scrap\nTABLE-2\nSl.\nNo.\n\nTariff item\n\nGoods\n\n1\n\n71\n\nGold\n\n2\n\n98\n\nSilver")
	want := []string{"shall be substituted, namely:", `"TABLE-1`, "Sl. No. Tariff item Description of goods", "1 1511 10 00 Palm Oil", "2 7404 00 22 Brass Scrap", "TABLE-2", "Sl. No. Tariff item Goods", "1 71 Gold", "2 98 Silver"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}
