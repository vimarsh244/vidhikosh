package library

import (
	"regexp"
	"strings"

	"github.com/vimarsh244/vidhikosh/internal/model"
	"github.com/vimarsh244/vidhikosh/internal/refs"
)

type lawRule struct {
	law string
	re  *regexp.Regexp
}

// Order matters: the more specific rule first.
var lawRules = []lawRule{
	{"gst", regexp.MustCompile(`(?i)\bGST\b|goods\s+and\s+services?\s+tax|\bCGST|\bIGST|\bSGST|\bUTGST|central tax|integrated tax`)},
	{"customs", regexp.MustCompile(`(?i)\bcustoms\b|anti[\s-]?dumping|countervailing|safeguard dut|tariff value`)},
	{"excise", regexp.MustCompile(`(?i)central excise`)},
	{"service-tax", regexp.MustCompile(`(?i)\bservice tax\b`)},
	{"income-tax", regexp.MustCompile(`(?i)income[\s-]?tax|direct taxes|\bCBDT\b|\bTDS\b|\bITR\b|\bsection 10\(`)},
	{"insolvency", regexp.MustCompile(`(?i)insolvency|bankruptcy|\bIBBI\b|corporate debtor`)},
	{"securities", regexp.MustCompile(`(?i)\bSEBI\b|securities and exchange board|stock exchange|mutual fund|depositor(?:y|ies)\b`)},
	{"fema", regexp.MustCompile(`(?i)foreign exchange management|\bFEMA\b|non-debt instruments`)},
	{"banking", regexp.MustCompile(`(?i)reserve bank|banking regulation|\bNBFC`)},
	{"company", regexp.MustCompile(`(?i)companies act|companies \(|corporate affairs|limited liability partnership|\bLLP\b|\bNFRA\b`)},
	{"foreign-trade", regexp.MustCompile(`(?i)foreign trade|\bDGFT\b|import policy|export policy|ITC ?\(HS\)`)},
	{"labour", regexp.MustCompile(`(?i)provident fund|employees.? state insurance|\bESIC?\b|\bEPFO?\b|labour|gratuity|wages|industrial relations`)},
	{"professional", regexp.MustCompile(`(?i)chartered accountants?|\bICAI\b|company secretar|cost accountants`)},
	{"real-estate", regexp.MustCompile(`(?i)\bRERA\b|real estate \(regulation`)},
}

// GuessLaw decides the subject area from the strongest evidence first.
func GuessLaw(title, department, authority, text string) string {
	for _, s := range []string{title, department} {
		if l := matchLaw(s); l != "" {
			return l
		}
	}
	if len(text) > 4000 {
		text = text[:4000]
	}
	if l := matchLaw(text); l != "" {
		return l
	}
	if l := matchLaw(authority); l != "" {
		return l
	}
	return "general"
}

func matchLaw(s string) string {
	best, pos := "", -1
	for _, r := range lawRules {
		if ix := r.re.FindStringIndex(s); ix != nil && (pos < 0 || ix[0] < pos) {
			best, pos = r.law, ix[0]
		}
	}
	return best
}

// numbered are the kinds whose own text states their number.
var numbered = map[string]bool{"notification": true, "order": true, "rules": true, "regulation": true, "public-notice": true, "trade-notice": true}

// amending are the kinds that can change another document.
var amending = map[string]bool{"notification": true, "order": true, "rules": true, "regulation": true, "circular": true, "master-circular": true, "master-direction": true, "instruction": true, "public-notice": true, "trade-notice": true, "gazette": true, "act": true, "": true}

var reNumLaw = regexp.MustCompile(`(?i)(customs|central excise|central tax|integrated tax|union territory tax|compensation cess)`)

// numberLaw reads the subject from a number such as 100/2026-Customs (N.T.).
func numberLaw(n string) string {
	switch strings.ToLower(reNumLaw.FindString(n)) {
	case "customs":
		return "customs"
	case "central excise":
		return "excise"
	case "":
		return ""
	}
	return "gst"
}

// Parsed is what the text of a document says about itself.
type Parsed struct {
	Number      string
	Kind        string
	IssuedOn    string
	Loose       bool // IssuedOn came from a "dated" that may be another paper's
	EffectiveOn string
	GSR, SO     []string
	Date        string
}

var (
	reDelhi  = regexp.MustCompile(`(?i)(?:New\s+Delhi|Mumbai|Kolkata|Chennai|Hyderabad|Gandhinagar|Bengaluru)\s*,?\s*(?:the|dated)?\s*:?\s*(\d{1,2}(?:st|nd|rd|th)?\s+(?:day\s+of\s+)?[A-Za-z]+\s*,?\s*(?:19|20)\d{2})`)
	reDated  = regexp.MustCompile(`(?i)\bdated\s*:?\s*(?:the\s+)?(\d{1,2}(?:st|nd|rd|th)?[\s.]+[A-Za-z]+[\s.,]+(?:19|20)\d{2}|\d{1,2}[./-]\d{1,2}[./-](?:19|20)\d{2})`)
	reForce  = regexp.MustCompile(`(?i)(?:come|comes|brought)\s+into\s+(?:force|effect)\s+(?:on|from|with effect from)\s+(?:and\s+from\s+)?(?:the\s+)?(\d{1,2}(?:st|nd|rd|th)?\s*(?:day\s+of\s+)?[A-Za-z]+\s*,?\s*(?:19|20)\d{2})`)
	reGSR    = regexp.MustCompile(`(?i)G\.?\s?S\.?\s?R\.?\s*(\d{1,4})\s*\(\s*E\s*\)\s*\.?\s*[—–-]`)
	reSO     = regexp.MustCompile(`(?i)\bS\.?\s?O\.?\s*(\d{1,5})\s*\(\s*E\s*\)\s*\.?\s*[—–-]`)
	reOwnNot = regexp.MustCompile(`(?i)(?:\[\s*)?notification\s+no\.?\s*:?\s*(\d{1,4}\s*/\s*(?:19|20)\d{2}(?:-\d{2,4})?(?:\s*[-–—]\s*(?:Central\s+Tax|Integrated\s+Tax|Union\s+Territory\s+Tax|Compensation\s+Cess|Customs|Central\s+Excise)\s*(?:\(\s*(?:Rate|N\.?\s?T\.?)\s*\))?)?)`)
	reBare   = regexp.MustCompile(`(?i)(?:^|\n)\s*\[?\s*No\.?\s*(\d{1,4}\s*/\s*(?:19|20)\d{2}\s*[-–—]\s*(?:Central\s+Tax|Integrated\s+Tax|Union\s+Territory\s+Tax|Compensation\s+Cess|Customs|Central\s+Excise)\s*(?:\(\s*(?:Rate|N\.?\s?T\.?)\s*\))?)`)
	reKindUp = regexp.MustCompile(`(?m)^\s*(NOTIFICATION|ORDER|CORRIGENDUM|CIRCULAR|RESOLUTION)S?\s*$`)
)

// ParseText reads a document's own number and dates from its first pages.
func ParseText(text string) Parsed {
	head := text
	if len(head) > 12000 {
		head = head[:12000]
	}
	var p Parsed
	for _, m := range reGSR.FindAllStringSubmatch(text, 40) {
		p.GSR = appendUnique(p.GSR, m[1])
	}
	for _, m := range reSO.FindAllStringSubmatch(text, 40) {
		p.SO = appendUnique(p.SO, m[1])
	}
	if m := reBare.FindStringSubmatch(head); m != nil {
		p.Number = "Notification No. " + model.Clean(m[1])
	} else if m := reOwnNot.FindStringSubmatch(head); m != nil {
		p.Number = "Notification No. " + model.Clean(m[1])
	} else if m := reOwnNot.FindAllStringSubmatch(tail(text, 1500), 1); len(m) > 0 {
		p.Number = "Notification No. " + model.Clean(m[0][1])
	}
	if p.Number == "" && len(p.GSR) == 1 && len(p.SO) == 0 {
		p.Number = "G.S.R. " + p.GSR[0] + "(E)"
	}
	if p.Number == "" && len(p.SO) == 1 && len(p.GSR) == 0 {
		p.Number = "S.O. " + p.SO[0] + "(E)"
	}
	if m := reKindUp.FindStringSubmatch(head); m != nil {
		switch m[1] {
		case "ORDER":
			p.Kind = "order"
		case "CIRCULAR":
			p.Kind = "circular"
		default:
			p.Kind = "notification"
		}
	}
	if m := reDelhi.FindStringSubmatch(head); m != nil {
		p.IssuedOn = model.ParseDate(strings.ReplaceAll(m[1], "day of ", ""))
	}
	if p.IssuedOn == "" {
		if m := reDated.FindStringSubmatch(head); m != nil {
			p.IssuedOn, p.Loose = model.ParseDate(m[1]), true
		}
	}
	if m := reForce.FindStringSubmatch(text); m != nil {
		p.EffectiveOn = model.ParseDate(strings.ReplaceAll(m[1], "day of ", ""))
	}
	return p
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

// normNumber is the key used to recognise the same document from two sites.
func normNumber(kind, number string) string {
	k, n := refs.Own(kind, number)
	if n == "" || !strings.ContainsAny(n, "0123456789") {
		return ""
	}
	return k + ":" + n
}
