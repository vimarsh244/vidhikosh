// Package refs finds and normalises legal references: sections, rules,
// notifications, circulars, gazette numbers and case numbers. The same
// normalising is used for documents and for what people type in search.
package refs

import (
	"regexp"
	"sort"
	"strings"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// Ref is one reference found in text.
type Ref struct {
	Kind string // section | rule | notification | circular | instruction | order | gsr | so | case | act | gazette | form
	Norm string
	Raw  string
	Law  string
	Page int
	N    int
}

type pattern struct {
	kind string
	re   *regexp.Regexp
	norm func(m []string) string
}

var (
	ws      = regexp.MustCompile(`\s+`)
	nonWord = regexp.MustCompile(`[^a-z0-9]+`)
)

func squash(s string) string { return nonWord.ReplaceAllString(strings.ToLower(s), "") }

// Num normalises "08 / 2026" to "8/2026" and "52/2026-27" to "52/2026-27".
func Num(s string) string {
	s = ws.ReplaceAllString(strings.ToLower(s), "")
	parts := strings.Split(s, "/")
	for i, p := range parts {
		if t := strings.TrimLeft(p, "0"); t != "" && i < len(parts)-1 {
			parts[i] = t
		}
	}
	return strings.Join(parts, "/")
}

var series = []struct{ key, name string }{
	{"utr", "union territory tax (rate)"}, {"ut", "union territory tax"},
	{"ctr", "central tax (rate)"}, {"ct", "central tax"},
	{"itr", "integrated tax (rate)"}, {"igst", "integrated tax"},
	{"ccr", "compensation cess (rate)"}, {"cc", "compensation cess"},
	{"cusnt", "customs (n.t.)"}, {"cusadd", "customs (add)"}, {"cuscvd", "customs (cvd)"}, {"cus", "customs"},
	{"cent", "central excise (n.t.)"}, {"ce", "central excise"}, {"st", "service tax"},
}

var seriesSquash = []struct{ sq, key string }{
	{"centraltaxrate", "ctr"}, {"centraltax", "ct"}, {"cgstrate", "ctr"}, {"integratedtaxrate", "itr"}, {"integratedtax", "igst"},
	{"unionterritorytaxrate", "utr"}, {"unionterritorytax", "ut"}, {"utgst", "ut"}, {"compensationcessrate", "ccr"}, {"compensationcess", "cc"},
	{"customsnt", "cusnt"}, {"cusnt", "cusnt"}, {"customsadd", "cusadd"}, {"cusadd", "cusadd"}, {"customscvd", "cuscvd"}, {"customs", "cus"}, {"cus", "cus"},
	{"centralexcisent", "cent"}, {"cent", "cent"}, {"centralexcise", "ce"}, {"servicetax", "st"},
	{"cgst", "ct"}, {"igst", "igst"},
}

// Series recognises which notification series a suffix names.
func Series(s string) string {
	q := squash(s)
	for _, x := range seriesSquash {
		if strings.HasPrefix(q, x.sq) {
			return x.key
		}
	}
	return ""
}

func withSeries(num, tail string) string {
	n := Num(num)
	if s := Series(tail); s != "" {
		return n + ":" + s
	}
	return n
}

const numRe = `(\d{1,4}\s*/\s*(?:\d{1,4}\s*/\s*)?(?:19|20)\d{2}(?:\s*-\s*\d{2,4})?)`
const tailRe = `((?:\s*[-–—]?\s*(?:Central\s+Tax|Integrated\s+Tax|Union\s+Territory\s+Tax|Compensation\s+Cess|CGST|IGST|UTGST|Customs|Cus\.?|Central\s+Excise|C\.?E\.?|Service\s+Tax|S\.?T\.?|GST)\s*\.?(?:\s*\(\s*(?:Rate|N\.?\s?T\.?|ADD|CVD)\s*\.?\s*\))?)?)`

var patterns = []pattern{
	{"gazette", regexp.MustCompile(`(?i)\b([CS]G-[A-Z]{2}-[EW]-\d{8}-\d{4,7})\b`), func(m []string) string { return strings.ToUpper(m[1]) }},
	{"gsr", regexp.MustCompile(`(?i)\bG\.?\s?S\.?\s?R\.?\s*(?:No\.?\s*)?(\d{1,4})\s*\(\s*E\s*\)`), func(m []string) string { return m[1] + "(e)" }},
	{"so", regexp.MustCompile(`(?i)\bS\.?\s?O\.?\s*(?:No\.?\s*)?(\d{1,5})\s*\(\s*E\s*\)`), func(m []string) string { return m[1] + "(e)" }},
	{"notification", regexp.MustCompile(`(?i)\bnotifications?\s*(?:no\.?|number|nos\.?)?\s*:?\s*` + numRe + tailRe), func(m []string) string { return withSeries(m[1], m[2]) }},
	{"notification", regexp.MustCompile(`(?i)\bno\.?\s*` + numRe + `(\s*[-–—]?\s*(?:Central\s+Tax|Integrated\s+Tax|Union\s+Territory\s+Tax|Compensation\s+Cess|Customs|Central\s+Excise|Service\s+Tax)\s*(?:\(\s*(?:Rate|N\.?\s?T\.?)\s*\))?)`), func(m []string) string { return withSeries(m[1], m[2]) }},
	{"circular", regexp.MustCompile(`(?i)\bcirculars?\s*(?:no\.?|number|nos\.?)?\s*:?\s*` + numRe), func(m []string) string { return Num(m[1]) }},
	{"circular", regexp.MustCompile(`(?i)\b(\d{1,3}/\d{1,3}/(?:20)\d{2})\s*-\s*GST\b`), func(m []string) string { return Num(m[1]) }},
	{"instruction", regexp.MustCompile(`(?i)\binstructions?\s*(?:no\.?|number)\s*:?\s*` + numRe), func(m []string) string { return Num(m[1]) }},
	{"order", regexp.MustCompile(`(?i)\border\s*(?:no\.?|number)\s*:?\s*` + numRe), func(m []string) string { return Num(m[1]) }},
	{"case", regexp.MustCompile(`(?i)\b(I\.?T\.?\(?(?:SS|TP|IT)?\)?\.?\s?A\.?|ITA|IT\(SS\)A|IT\(TP\)A|S\.?T\.?A\.?|C\.?O\.?|M\.?A\.?|WTA|GTA|TDS)\s*\.?\s*(?:Nos?\.?)?\s*[:.]?\s*(\d{1,6})\s*/\s*([A-Za-z]{2,6})\s*/\s*(\d{4})\b`), func(m []string) string {
		return squash(m[1]) + "/" + strings.TrimLeft(m[2], "0") + "/" + strings.ToLower(m[3]) + "/" + m[4]
	}},
	{"case", regexp.MustCompile(`(?i)\b(W\.?P\.?\s?\(?C?\)?|Writ\s+Petition(?:\s*\((?:C|Civil|T)\))?|W\.?A\.?|Writ\s+Appeal|Writ\s+Tax|Civil\s+Appeal|C\.?A\.?|S\.?L\.?P\.?\s*\(?C?\)?|Special\s+Civil\s+Application|R/SCA|SCA|Tax\s+Appeal|Income\s+Tax\s+Appeal|ITTA|TCA)\s*(?:Nos?\.?)?\s*[:.]?\s*(\d{1,6})\s*(?:of|/)\s*((?:19|20)\d{2})\b`), func(m []string) string {
		return caseAlias(m[1]) + "/" + strings.TrimLeft(m[2], "0") + "/" + m[3]
	}},
	{"case", regexp.MustCompile(`(?i)\bCA\s*\(AT\)\s*\(Ins\.?\)?\s*(?:No\.?)?\s*(\d{1,5})\b[^\]]{0,40}?\bof\s+(\d{4})`), func(m []string) string { return "caatins/" + m[1] + "/" + m[2] }},
	{"form", regexp.MustCompile(`(?i)\b(GSTR-?\s?\d[A-Z]?|GST\s+(?:REG|RFD|DRC|APL|ASMT|CMP|ITC|PMT|ENR|EWB|INS|MOV|TRAN|PCT|RET|SPL|SRM)-?\s?\d{1,2}[A-Z]?|DRC-?\s?\d{2}[A-Z]?|ASMT-?\s?\d{2}|REG-?\s?\d{2}|RFD-?\s?\d{2}|ITR-?\s?[1-7]|Form\s+(?:No\.?\s*)?\d{2,3}[A-Z]{0,2})\b`), func(m []string) string {
		l := strings.ToLower(ws.ReplaceAllString(m[1], " "))
		return strings.TrimPrefix(strings.TrimPrefix(squash(strings.TrimPrefix(l, "gst ")), "formno"), "form")
	}},
	{"section", regexp.MustCompile(`(?i)\b(?:sections?|sec\.|u/s\.?|s\.)\s*(\d{1,3}[A-Z]{0,4}(?:\s?\(\s?[0-9A-Za-z]{1,4}\s?\))*)`), func(m []string) string { return prov(m[1]) }},
	{"rule", regexp.MustCompile(`(?i)\brules?\s+(\d{1,3}[A-Z]{0,3}(?:\s?\(\s?[0-9A-Za-z]{1,4}\s?\))*)`), func(m []string) string { return prov(m[1]) }},
}

var otherDoc = regexp.MustCompile(`(?i)(instruction|circular|order|notice|advisory)s?\s*$`)

func caseAlias(s string) string {
	q := squash(s)
	switch {
	case strings.HasPrefix(q, "wp"), strings.HasPrefix(q, "writpetition"):
		return "wp"
	case q == "wa", q == "writappeal":
		return "wa"
	case strings.HasPrefix(q, "slp"):
		return "slp"
	case q == "ca", q == "civilappeal":
		return "ca"
	case q == "sca", q == "rsca", q == "specialcivilapplication":
		return "sca"
	}
	return q
}

func prov(s string) string { return ws.ReplaceAllString(strings.ToLower(s), "") }

// actNames maps how an Act is named in text to a law and a short key.
var actNames = []struct {
	re       *regexp.Regexp
	key, law string
}{
	{regexp.MustCompile(`(?i)central\s+goods\s+and\s+services\s+tax\s+act|\bCGST\s+act`), "cgst-act", "gst"},
	{regexp.MustCompile(`(?i)integrated\s+goods\s+and\s+services\s+tax\s+act|\bIGST\s+act`), "igst-act", "gst"},
	{regexp.MustCompile(`(?i)union\s+territory\s+goods\s+and\s+services\s+tax\s+act|\bUTGST\s+act`), "utgst-act", "gst"},
	{regexp.MustCompile(`(?i)central\s+goods\s+and\s+services\s+tax\s+rules|\bCGST\s+rules`), "cgst-rules", "gst"},
	{regexp.MustCompile(`(?i)income[\s-]+tax\s+act,?\s+2025`), "income-tax-act-2025", "income-tax"},
	{regexp.MustCompile(`(?i)income[\s-]+tax\s+act(?:,?\s+1961)?`), "income-tax-act-1961", "income-tax"},
	{regexp.MustCompile(`(?i)income[\s-]+tax\s+rules`), "income-tax-rules", "income-tax"},
	{regexp.MustCompile(`(?i)companies\s+act,?\s+2013`), "companies-act-2013", "company"},
	{regexp.MustCompile(`(?i)customs\s+act,?\s+1962`), "customs-act-1962", "customs"},
	{regexp.MustCompile(`(?i)customs\s+tariff\s+act`), "customs-tariff-act", "customs"},
	{regexp.MustCompile(`(?i)central\s+excise\s+act`), "central-excise-act", "excise"},
	{regexp.MustCompile(`(?i)finance\s+act,?\s+1994`), "finance-act-1994", "service-tax"},
	{regexp.MustCompile(`(?i)insolvency\s+and\s+bankruptcy\s+code`), "ibc-2016", "insolvency"},
	{regexp.MustCompile(`(?i)foreign\s+exchange\s+management\s+act`), "fema-1999", "fema"},
	{regexp.MustCompile(`(?i)foreign\s+trade\s+\(development`), "ftdr-1992", "foreign-trade"},
	{regexp.MustCompile(`(?i)securities\s+and\s+exchange\s+board\s+of\s+india\s+act`), "sebi-act-1992", "securities"},
	{regexp.MustCompile(`(?i)chartered\s+accountants\s+act`), "ca-act-1949", "professional"},
	{regexp.MustCompile(`(?i)employees.?\s+provident\s+funds?`), "epf-act-1952", "labour"},
	{regexp.MustCompile(`(?i)real\s+estate\s+\(regulation`), "rera-2016", "real-estate"},
}

// Find extracts references from one page. law is the document's own law, used
// when a section does not say which Act it belongs to.
func Find(text string, page int, law string) []Ref {
	t := ws.ReplaceAllString(text, " ")
	found := map[string]*Ref{}
	var order []string
	add := func(kind, norm, raw, l string) {
		if norm == "" {
			return
		}
		k := kind + "|" + norm + "|" + l
		if r := found[k]; r != nil {
			r.N++
			return
		}
		found[k] = &Ref{Kind: kind, Norm: norm, Raw: model.Clean(raw), Law: l, Page: page, N: 1}
		order = append(order, k)
	}
	// Where each Act is named, so "section 16 of the CGST Act" is read right.
	type at struct {
		pos      int
		key, law string
	}
	var acts []at
	for _, a := range actNames {
		for _, ix := range a.re.FindAllStringIndex(t, 400) {
			acts = append(acts, at{ix[0], a.key, a.law})
		}
	}
	sort.SliceStable(acts, func(i, j int) bool { return acts[i].pos < acts[j].pos })
	for _, a := range acts {
		add("act", a.key, a.key, a.law)
	}
	for _, p := range patterns {
		for _, ix := range p.re.FindAllStringSubmatchIndex(t, 2000) {
			m := make([]string, len(ix)/2)
			for i := range m {
				if ix[2*i] >= 0 {
					m[i] = t[ix[2*i]:ix[2*i+1]]
				}
			}
			l := law
			norm := p.norm(m)
			// "Instruction No. 24/2026-Customs" is not a notification.
			if p.kind == "notification" && strings.HasPrefix(strings.ToLower(m[0]), "no") && !strings.HasPrefix(strings.ToLower(m[0]), "not") &&
				otherDoc.MatchString(t[max(0, ix[0]-16):ix[0]]) {
				continue
			}
			if p.kind == "section" || p.kind == "rule" {
				// "… of the <Act>" within a short distance after it.
				end := ix[1]
				for _, a := range acts {
					if a.pos >= end && a.pos-end < 60 && !strings.ContainsAny(t[end:a.pos], ".;") {
						l = a.law
						add(p.kind, norm+"@"+a.key, m[0], a.law)
						break
					}
				}
			}
			if p.kind == "form" || p.kind == "case" || p.kind == "gazette" {
				l = ""
			}
			add(p.kind, norm, m[0], l)
		}
	}
	out := make([]Ref, 0, len(order))
	for _, k := range order {
		out = append(out, *found[k])
	}
	return out
}

// Own normalises a document's own number, for matching and linking.
func Own(kind, number string) (refKind, norm string) {
	if number == "" {
		return "", ""
	}
	rs := Find(number, 0, "")
	for _, r := range rs {
		if r.Kind == kind {
			return r.Kind, r.Norm
		}
	}
	for _, r := range rs {
		switch r.Kind {
		case "gsr", "so", "gazette", "case", "notification", "circular", "instruction", "order", "form":
			return r.Kind, r.Norm
		}
	}
	if m := regexp.MustCompile(numRe + tailRe).FindStringSubmatch(number); m != nil {
		k := kind
		switch kind {
		case "notification", "circular", "instruction", "order":
		case "master-circular":
			k = "circular"
		default:
			k = kind
		}
		if k == "notification" {
			tail := m[2]
			if tail == "" {
				_, tail, _ = strings.Cut(number, strings.TrimSpace(m[1]))
			}
			return k, withSeries(m[1], tail)
		}
		return k, Num(m[1])
	}
	return kind, squash(number)
}

// Query reads what a person typed and returns exact references in it.
func Query(q string) []Ref {
	q = strings.TrimSpace(q)
	rs := Find(q, 0, "")
	have := map[string]bool{}
	for _, r := range rs {
		have[r.Kind+r.Norm] = true
	}
	add := func(k, n string) {
		if n != "" && !have[k+n] {
			have[k+n] = true
			rs = append(rs, Ref{Kind: k, Norm: n, Raw: q})
		}
	}
	// A bare "143(2)" or "16(2)(aa)" is a section.
	if m := regexp.MustCompile(`^(\d{1,3}[A-Za-z]{0,4})((?:\s?\(\s?[0-9A-Za-z]{1,4}\s?\))+)$`).FindStringSubmatch(q); m != nil {
		add("section", prov(m[0]))
	}
	if m := regexp.MustCompile(`^(\d{1,3}[A-Z]{1,4})$`).FindStringSubmatch(q); m != nil {
		add("section", prov(m[0]))
	}
	// A bare "08/2026" or "08/2026-Central Tax" may be a notification or circular.
	if m := regexp.MustCompile(`(?i)^` + numRe + tailRe + `$`).FindStringSubmatch(q); m != nil {
		add("notification", withSeries(m[1], m[2]))
		add("circular", Num(m[1]))
		add("instruction", Num(m[1]))
	}
	if m := regexp.MustCompile(`(?i)^(\d{1,5})\s?\(\s?E\s?\)$`).FindStringSubmatch(q); m != nil {
		add("gsr", m[1]+"(e)")
		add("so", m[1]+"(e)")
	}
	return rs
}

// SeriesName returns the display name of a series key.
func SeriesName(k string) string {
	for _, s := range series {
		if s.key == k {
			return s.name
		}
	}
	return k
}

// Relation verbs, in the order they are tried.
var relVerbs = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"corrigendum", regexp.MustCompile(`(?i)\bcorrigend(?:um|a)\b`)},
	{"supersedes", regexp.MustCompile(`(?i)\bin\s+supersession\s+of|\bsupersed(?:es|ing)\b`)},
	{"rescinds", regexp.MustCompile(`(?i)\brescind(?:s|ed)?\b|\bhereby\s+withdrawn|\bstands?\s+withdrawn`)},
	{"extends", regexp.MustCompile(`(?i)\bextend(?:s|ed|ing)?\s+the\s+(?:due\s+date|time\s+limit|last\s+date|date)`)},
	{"amends", regexp.MustCompile(`(?i)\b(?:further\s+)?amend(?:s|ed|ment|ments|ing)?\b`)},
}

// Relations reads how a document relates to the others it names. Only the
// sentence around the reference counts, so a passing mention stays a citation.
func Relations(text string) map[string]string {
	t := ws.ReplaceAllString(text, " ")
	out := map[string]string{}
	for _, p := range patterns {
		switch p.kind {
		case "notification", "circular", "gsr", "so", "instruction", "order":
		default:
			continue
		}
		for _, ix := range p.re.FindAllStringSubmatchIndex(t, 200) {
			m := make([]string, len(ix)/2)
			for i := range m {
				if ix[2*i] >= 0 {
					m[i] = t[ix[2*i]:ix[2*i+1]]
				}
			}
			from := max(0, ix[0]-260)
			if c := strings.LastIndexAny(t[from:ix[0]], ";"); c >= 0 {
				from += c
			}
			ctx := t[from:min(len(t), ix[1]+80)]
			k := p.kind + "|" + p.norm(m)
			if out[k] != "" {
				continue
			}
			for _, v := range relVerbs {
				if v.re.MatchString(ctx) {
					out[k] = v.kind
					break
				}
			}
		}
	}
	return out
}
