package refs

import "testing"

func has(rs []Ref, kind, norm string) bool {
	for _, r := range rs {
		if r.Kind == kind && r.Norm == norm {
			return true
		}
	}
	return false
}

func TestFind(t *testing.T) {
	for _, c := range []struct{ text, kind, norm string }{
		{"issued under section 143(2) of the Income-tax Act, 1961", "section", "143(2)"},
		{"under section 143 (2) of the Income-tax Act, 1961", "section", "143(2)@income-tax-act-1961"},
		{"section 16(2)(aa) of the CGST Act", "section", "16(2)(aa)@cgst-act"},
		{"u/s 10(23C)", "section", "10(23c)"},
		{"Notification No. 08/2026- Central Tax", "notification", "8/2026:ct"},
		{"Notification No. 08/2026 – Central Tax (Rate)", "notification", "8/2026:ctr"},
		{"notification No. 50/2017-Customs, dated the 30th June", "notification", "50/2017:cus"},
		{"No. 12/2017-Central Tax (Rate), dated", "notification", "12/2017:ctr"},
		{"Circular No. 164/20/2021-GST", "circular", "164/20/2021"},
		{"circular 266/12/2026-GST", "circular", "266/12/2026"},
		{"G.S.R. 1006(E).— In exercise", "gsr", "1006(e)"},
		{"GSR 968 (E)", "gsr", "968(e)"},
		{"S.O. 2204(E) dated", "so", "2204(e)"},
		{"ITA No. 2565/Ahd/2025", "case", "ita/2565/ahd/2025"},
		{"I.T.A. No.02565/AHD/2025", "case", "ita/2565/ahd/2025"},
		{"Writ Petition (C) No. 1234 of 2024", "case", "wp/1234/2024"},
		{"W.P.(C) 1234/2024", "case", "wp/1234/2024"},
		{"CA (AT) (Ins) No. 1959 & 1978 of 2026", "case", "caatins/1959/2026"},
		{"CG-DL-E-04112026-277682", "gazette", "CG-DL-E-04112026-277682"},
		{"in FORM GST DRC-01", "form", "drc01"},
		{"rule 36(4) of the CGST Rules", "rule", "36(4)@cgst-rules"},
		{"Income-tax Act, 2025", "act", "income-tax-act-2025"},
	} {
		if rs := Find(c.text, 1, ""); !has(rs, c.kind, c.norm) {
			t.Errorf("%q: wanted %s %s, got %+v", c.text, c.kind, c.norm, rs)
		}
	}
}

func TestQuery(t *testing.T) {
	for _, c := range []struct{ q, kind, norm string }{
		{"143(2)", "section", "143(2)"}, {"16(2)(aa)", "section", "16(2)(aa)"}, {"194Q", "section", "194q"},
		{"Notification 08/2026", "notification", "8/2026"}, {"08/2026", "notification", "8/2026"},
		{"8/2026-Central Tax", "notification", "8/2026:ct"},
		{"G.S.R. 1006(E)", "gsr", "1006(e)"}, {"1006(E)", "gsr", "1006(e)"}, {"ITA 2565/Ahd/2025", "case", "ita/2565/ahd/2025"},
		{"CG-DL-E-04112026-277682", "gazette", "CG-DL-E-04112026-277682"}, {"section 73", "section", "73"}, {"gstr-3b", "form", "gstr3b"},
	} {
		if rs := Query(c.q); !has(rs, c.kind, c.norm) {
			t.Errorf("%q: wanted %s %s, got %+v", c.q, c.kind, c.norm, rs)
		}
	}
	if rs := Query("input tax credit reversal"); len(rs) != 0 {
		t.Errorf("plain words read as references: %+v", rs)
	}
}

func TestOwn(t *testing.T) {
	for _, c := range []struct{ kind, num, k, n string }{
		{"notification", "08/2026- Central Tax", "notification", "8/2026:ct"},
		{"notification", "01/2020-Central Tax", "notification", "1/2020:ct"},
		{"notification", "Notification No. 08/2026 – Central Tax", "notification", "8/2026:ct"},
		{"circular", "164/20/2021-GST", "circular", "164/20/2021"},
		{"notification", "Notification No. 155/2026", "notification", "155/2026"},
		{"instruction", "Instruction No. 24/2026- Customs", "instruction", "24/2026"},
		{"notification", "Notification No. 52/2026-27", "notification", "52/2026-27"},
	} {
		if k, n := Own(c.kind, c.num); k != c.k || n != c.n {
			t.Errorf("%q: %s %s", c.num, k, n)
		}
	}
}

func TestRelations(t *testing.T) {
	r := Relations("the Central Government hereby makes the following further amendments in the notification No. 12/2017-Central Tax (Rate), dated the 28th June, 2017; the principal was notified")
	if r["notification|12/2017:ctr"] != "amends" {
		t.Error(r)
	}
	r = Relations("in supersession of the notification No. 1/2017-Customs, the Government notifies")
	if r["notification|1/2017:cus"] != "supersedes" {
		t.Error(r)
	}
	r = Relations("as clarified in Circular No. 5/2020 the position is settled")
	if r["circular|5/2020"] != "" {
		t.Error(r)
	}
}
