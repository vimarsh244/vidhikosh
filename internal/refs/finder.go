package refs

import (
	"regexp"
	"strings"
	"sync"
)

// finder finds what an expression matches, as FindAllStringSubmatchIndex does,
// but tries it only where a match can start. Most of a page has nothing to
// find, and going over all of it with every expression took most of the time
// spent on a new document.
type finder struct {
	starts []start
	at     *regexp.Regexp // from the start of what it is given
	whole  func() *regexp.Regexp
}

type start struct {
	s    string // lower case
	word bool   // only at the start of a word
}

// find makes a finder for an expression that ignores case. Every match must
// start with one of starts, in lower case, where "\b" before it asks for the
// start of a word. A run of spaces counts as one: Find squeezes them first.
func find(starts []string, expr string) finder {
	f := finder{at: regexp.MustCompile(`(?i)\A(?:` + expr + `)`), whole: sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)` + expr) })}
	for _, s := range starts {
		t := strings.TrimPrefix(s, `\b`)
		f.starts = append(f.starts, start{t, t != s})
	}
	return f
}

// window is how much text a match is looked for in. A match that comes near its
// end is looked for again in all of it.
const window = 320

// all returns the first most matches in t. low is t from lower.
func (f finder) all(t, low string, most int) (out [][]int) {
	if low == "" {
		return f.whole().FindAllStringSubmatchIndex(t, most)
	}
	// The next place each start is found, once looked for.
	next := make([]int, len(f.starts))
	for i := range next {
		next[i] = -1
	}
	for pos := 0; len(out) < most; {
		p := len(low)
		for i, s := range f.starts {
			if next[i] < pos {
				next[i] = s.after(low, pos)
			}
			p = min(p, next[i])
		}
		if p == len(low) {
			break
		}
		m := f.at.FindStringSubmatchIndex(t[p:min(len(t), p+window)])
		if m != nil && m[1] > window-16 {
			m = f.at.FindStringSubmatchIndex(t[p:])
		}
		if m == nil {
			pos = p + 1
			continue
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += p
			}
		}
		out = append(out, m)
		pos = m[1]
	}
	return out
}

// after returns the first place at or after pos, or the end.
func (s start) after(low string, pos int) int {
	for {
		n := strings.Index(low[pos:], s.s)
		if n < 0 {
			return len(low)
		}
		pos += n
		if !s.word || pos == 0 || !wordByte(low[pos-1]) {
			return pos
		}
		pos++
	}
}

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// lower lowers A to Z only, so that places in it are places in s. It gives ""
// if s has one of the two letters outside A to Z that expressions take for s
// or k.
func lower(s string) string {
	if strings.ContainsAny(s, "\u017f\u212a") {
		return ""
	}
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
