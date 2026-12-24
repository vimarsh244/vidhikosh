package model

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	calmWord  = regexp.MustCompile(`[\p{L}\p{N}&'’./-]+`)
	calmSmall = map[string]bool{"of": true, "the": true, "and": true, "in": true, "on": true, "for": true, "to": true, "by": true, "at": true, "with": true, "from": true, "or": true, "a": true, "an": true, "under": true, "its": true, "as": true, "is": true, "vs": true, "v": true, "versus": true, "through": true, "not": true}
	calmKeep  = map[string]bool{}
	calmFixed = map[string]string{"M/S": "M/s", "PVT": "Pvt", "LTD": "Ltd", "MR": "Mr", "MRS": "Mrs", "MS": "Ms", "DR": "Dr", "SMT": "Smt", "ORS": "Ors", "ANR": "Anr", "CO": "Co", "NO": "No", "NOS": "Nos", "MFG": "Mfg", "BROS": "Bros", "DEPT": "Dept", "SH": "Sh"}
)

func init() {
	for _, w := range strings.Fields("GST CGST SGST IGST UTGST ITC ITO ITAT CIT DCIT ACIT JCIT PCIT CBDT CBIC CESTAT SEBI RBI DGFT IBBI NCLT NCLAT MCA FEMA EPFO ESIC ICAI NFRA LLP HUF UOI UP MP AP UT NCT FY AY TDS TCS IRP RP COC HSN SAC PAN TAN GSTIN OTS NPA BSE NSE SBI PNB LIC ONGC BHEL HDFC ICICI IDBI PIL SLP WP II III IV VI VII VIII IX XI XII IIT IIM USA UK UAE CENVAT MODVAT AAR AAAR SCN DRI DGGI ED") {
		calmKeep[w] = true
	}
}

// Calm turns text written in capitals into title case, leaving abbreviations
// and codes. Text that already has small letters is returned as it is.
func Calm(s string) string {
	if s == "OTHER" || s == "OTHERS" { // the usual last line of a tariff heading
		return "O" + strings.ToLower(s[1:])
	}
	var up, low int
	for _, r := range s {
		if unicode.IsUpper(r) {
			up++
		} else if unicode.IsLower(r) {
			low++
		}
	}
	// "Vs." and "dated" among capitals do not make it mixed case.
	if up < 7 || low*4 > up {
		return s
	}
	first := true
	return calmWord.ReplaceAllStringFunc(s, func(w string) string {
		was := first
		first = false
		bare := strings.Trim(w, "./-'’")
		switch {
		case bare == "" || strings.IndexFunc(bare, unicode.IsDigit) >= 0 || calmKeep[bare] || w != strings.ToUpper(w):
			return w
		case calmFixed[bare] != "":
			return strings.Replace(w, bare, calmFixed[bare], 1)
		case !was && calmSmall[strings.ToLower(bare)]:
			return strings.ToLower(w)
		case len([]rune(bare)) == 1 || strings.Count(bare, ".") > 0 && len(strings.ReplaceAll(bare, ".", "")) <= strings.Count(bare, ".")+1:
			return w
		case !strings.ContainsAny(bare, "AEIOUY"):
			return w
		}
		out, start := []rune(strings.ToLower(w)), true
		for i, r := range out {
			if unicode.IsLetter(r) {
				if start {
					out[i] = unicode.ToUpper(r)
				}
				start = false
			} else if r == '-' || r == '/' || r == '.' || r == '&' {
				start = true
			}
		}
		return string(out)
	})
}
