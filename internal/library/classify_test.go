package library

import (
	"sort"
	"strings"
	"testing"
)

func TestNumberLaw(t *testing.T) {
	for n, want := range map[string]string{
		"Notification No. 100/2026-Customs (N.T.)":  "customs",
		"Notification No. 05/2026-Central Tax":      "gst",
		"Notification No. 2/2026-Central Excise":    "excise",
		"Notification No. 2/2026-Compensation Cess": "gst",
		"S.O. 1234(E)": "",
		"":             "",
	} {
		if got := numberLaw(n); got != want {
			t.Errorf("%q: got %q, want %q", n, got, want)
		}
	}
}

func TestSectionOrder(t *testing.T) {
	s := []string{"11A", "11", "2", "Schedule I", "10", "11B", "11AA"}
	sort.SliceStable(s, func(i, j int) bool {
		a, as := sectionOrder(s[i])
		b, bs := sectionOrder(s[j])
		if a != b {
			return a < b
		}
		return as < bs
	})
	if got := strings.Join(s, " "); got != "2 10 11 11A 11AA 11B Schedule I" {
		t.Fatal(got)
	}
}

// Only a document that has a number of its own may take one from its text.
func TestNumberedKinds(t *testing.T) {
	for _, k := range []string{"minutes", "advisory", "circular", "judgment", "gazette", "press-release"} {
		if numbered[k] {
			t.Error(k)
		}
		if amending[k] != (k == "circular" || k == "gazette") {
			t.Error(k)
		}
	}
	if p := ParseText("Attention is drawn to the circular dated 12.03.2024 of the Board."); !p.Loose || p.IssuedOn != "2024-03-12" {
		t.Errorf("%+v", p)
	}
}

func TestCiteAndByLaw(t *testing.T) {
	for _, c := range []struct{ kind, number, want string }{
		{"circular", "34/2026", "Circular 34/2026"},
		{"instruction", "Instruction No.25/2026-Customs", "Instruction No.25/2026-Customs"},
		{"judgment", "", "Judgment"},
	} {
		if got := (Document{Kind: c.kind, Number: c.number}).Cite(); got != c.want {
			t.Errorf("%q: got %q, want %q", c.number, got, c.want)
		}
	}
	g := DayGroup{Docs: []Document{{ID: 1, Law: "customs"}, {ID: 2, Law: "gst"}, {ID: 3, Law: "customs"}}}.ByLaw()
	if len(g) != 2 || g[0].Law != "gst" || len(g[1].Docs) != 2 || g[1].Docs[0].ID != 1 {
		t.Errorf("by law: %+v", g)
	}
}
