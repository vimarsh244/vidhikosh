package library

import (
	"html"
	"regexp"
	"strings"
	"unicode"
)

// The official pages break an Act's text wherever their own markup does: in
// the middle of a sentence, around every link, after a clause's mark.
var (
	reMark     = regexp.MustCompile(`^(\d{1,3}\s*)?\[?\(\s*([0-9]{1,2}[A-Z]{0,2}|[a-zA-Z]{1,3}|[ivxl]{1,6})\s*\)`)
	reMarkOnly = regexp.MustCompile(`^((\d{1,3}\s*)?\[?\(\s*\w{1,6}\s*\)|\d{1,3}\.?|\d{0,3}\s*\[)$`)
	reProviso  = regexp.MustCompile(`^(\d{1,3}\s*)?\[?(Provided\b|Explanation\b|Illustration\b)`)
	reLoose    = regexp.MustCompile(` +([,;:)\]]|\.(?: |-|$))`)
	reRefers   = regexp.MustCompile(`(?i)\b(clauses?|sections?|sub-?\s?sections?|rules?|sub-?\s?rules?|paragraphs?|serial number)$`)
)

// LawText joins those pieces into paragraphs, one for each sub-section,
// clause, proviso and explanation, and leaves out the heading, which is kept
// apart.
func LawText(body, number, heading string) string {
	var out []string
	for _, f := range strings.Split(strings.ReplaceAll(html.UnescapeString(body), "\r", ""), "\n\n") {
		f = strings.Join(strings.Fields(strings.ReplaceAll(f, "&nbsp;", " ")), " ")
		if f == "" || f == "*" {
			continue
		}
		if len(out) == 0 {
			out = append(out, f)
			continue
		}
		p := &out[len(out)-1]
		c := rune(f[0])
		switch {
		case strings.ContainsRune(",;.:)]", c):
			*p += f
		case reRefers.MatchString(*p):
			*p += " " + f
		case strings.HasSuffix(*p, "["):
			*p += f
		case reMarkOnly.MatchString(*p) && !(reMark.MatchString(f) && !strings.HasPrefix(f, "[") && strings.HasSuffix(*p, ".")):
			*p += " " + f
		case reMark.MatchString(f), reProviso.MatchString(f), endsParagraph(*p):
			out = append(out, f)
		default:
			*p += " " + f
		}
	}
	text := reLoose.ReplaceAllString(strings.Join(dropHeading(out, number, heading), "\n\n"), "$1")
	return strings.ReplaceAll(text, "[ ", "[")
}

func endsParagraph(s string) bool {
	s = strings.TrimRight(s, `]"”' `)
	return strings.HasSuffix(s, ".") || strings.HasSuffix(s, ";") || strings.HasSuffix(s, ":") || strings.HasSuffix(s, "-") || strings.HasSuffix(s, "—") || strings.HasSuffix(s, "–")
}

// dropHeading removes the number and heading that official pages repeat at the
// top of the text, once or twice.
func dropHeading(ps []string, number, heading string) []string {
	reNum := regexp.MustCompile(`(?i)^(\*\s*)?((section|rule)\s*)?` + regexp.QuoteMeta(number) + `\s*[.:]?\s*(\*\s*)?`)
	want := letters(heading)
	for len(ps) > 1 || len(ps) == 1 && want != "" {
		p := ps[0]
		rest := p
		if number != "" {
			for i := 0; i < 2; i++ {
				rest = strings.TrimSpace(reNum.ReplaceAllString(rest, ""))
			}
		}
		if want != "" {
			rest = cutLetters(rest, want)
		}
		if rest == p {
			return ps
		}
		if rest != "" {
			return append([]string{rest}, ps[1:]...)
		}
		ps = ps[1:]
	}
	return ps
}

func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// cutLetters removes want from the start of s, whatever the spacing.
func cutLetters(s, want string) string {
	w := []rune(want)
	n := 0
	for i, r := range s {
		if n == len(w) {
			return strings.TrimLeft(s[i:], " .:-–—")
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			continue
		}
		if unicode.ToLower(r) != w[n] {
			return s
		}
		n++
	}
	if n == len(w) {
		return ""
	}
	return s
}
