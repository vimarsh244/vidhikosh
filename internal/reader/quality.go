package reader

import (
	"strings"
	"unicode"
)

// Common English and legal words. Real English text hits these far more often
// than a broken text layer does, so no full dictionary is needed.
var enWords = set(`the of and to in a is that for it as was with be by on not he this are or his from at which but have an had they you were
their one all we can her has there been if more when will would who so no out up into than them only other time new some could these two may
then do first any my now such like our over man me even most made after also did many before must through back years where much your way well
down should because each just those people how too little state good very make world still own see men work long get here between both life being under
shall section act rules rule sub clause said notification government central india tax date gazette ministry department order number no dated whereas
hereby exercise powers conferred provisions person persons amount paid payment assessment year income goods services supply registered company board
director officer authority court tribunal appeal appellant respondent case law provided further explanation form schedule part chapter means
made subject within period days month months following same per cent rupees value rate published published extraordinary secretary joint
commissioner circular regulation regulations scheme financial bank account public issued issue issues dear sir madam reference above below para paragraph
it its your etc where wherein thereof therein therefore upon without against during about national state new delhi may be necessary required submit application`)

var hiWords = set(`के का की में है और से को पर यह कि लिए द्वारा हैं एक इस या भारत सरकार अधिनियम अधिसूचना नियम धारा तथा जो नहीं किया गया करने होगा हो राजपत्र सं दिनांक मंत्रालय विभाग
केन्द्रीय केंद्रीय कर तारीख उप खंड अनुसार उक्त अधीन संख्या नई दिल्ली आदेश साथ तक भी अन्य प्रकार जाता जाए गई वह अपने किसी व्यक्ति बाद समय प्रयोग शक्तियों प्रदत्त`)

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// Quality is a judgement of one page of extracted text.
type Quality struct {
	Score      float64 // 0–100
	Words      int
	Devanagari float64 // share of letters
	Language   string  // en | hi | mixed | ""
	HindiBad   bool    // Devanagari present but not real Hindi
	EnglishOK  bool
}

// Assess scores text. Pages with almost no text score 0.
func Assess(s string) Quality {
	var letters, deva, odd, total int
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		switch {
		case r >= 0x0900 && r <= 0x097F:
			deva++
			letters++
		case unicode.IsLetter(r):
			letters++
			// Letters from scripts an Indian gazette would not use.
			if r > 0x024F && !(r >= 0x0900 && r <= 0x0DFF) {
				odd++
			}
		case r == unicode.ReplacementChar, r >= 0xE000 && r <= 0xF8FF, r < 32, r >= 0x80 && r < 0xA0:
			odd++
		}
	}
	var q Quality
	if total == 0 {
		return q
	}
	q.Devanagari = float64(deva) / float64(max(letters, 1))
	var enN, enHit, hiN, hiHit, hiBroken, junk int
	for _, w := range strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && r != '-'
	}) {
		q.Words++
		isDeva := false
		hasLetter := false
		for _, r := range w {
			if r >= 0x0900 && r <= 0x097F {
				isDeva = true
			}
			if unicode.IsLetter(r) {
				hasLetter = true
			}
		}
		if !hasLetter {
			continue
		}
		if isDeva {
			hiN++
			if brokenDevanagari(w) {
				hiBroken++
			}
			if hiWords[w] {
				hiHit++
			}
			continue
		}
		enN++
		l := strings.ToLower(w)
		if enWords[l] {
			enHit++
		} else if len(l) > 22 || (len(l) > 4 && !strings.ContainsAny(l, "aeiouy")) {
			junk++
		}
	}
	rate := func(hit, n int) float64 {
		if n == 0 {
			return 0
		}
		return float64(hit) / float64(n)
	}
	enRate, hiRate := rate(enHit, enN), rate(hiHit, hiN)
	q.EnglishOK = enN >= 8 && enRate >= 0.14
	brokenRate := rate(hiBroken, hiN)
	// Garbled gazette layers break 5–20% of words; real Hindi almost none.
	q.HindiBad = hiN >= 8 && (hiRate < 0.12 || brokenRate > 0.02)
	switch {
	case q.Devanagari > 0.75:
		q.Language = "hi"
	case q.Devanagari > 0.2:
		q.Language = "mixed"
	case enN > 0:
		q.Language = "en"
	}
	score := func(r, good float64) float64 { return min(r/good, 1) * 100 }
	var s1 float64
	if enN+hiN > 0 {
		s1 = (score(enRate, 0.30)*float64(enN) + score(hiRate, 0.24)*float64(hiN)) / float64(enN+hiN)
	}
	s1 -= 200 * brokenRate
	s1 -= 150 * float64(odd) / float64(total)
	s1 -= 60 * rate(junk, enN)
	// Number tables are fine without common words.
	if enN+hiN < q.Words/2 && odd == 0 && q.Words >= 15 {
		s1 = max(s1, 70)
	}
	if q.Words < 5 {
		s1 = 0
	} else if q.Words < 20 {
		s1 = min(s1, 60)
	}
	q.Score = max(0, min(100, s1))
	return q
}

// English returns the lines that are mostly Latin script, so a page whose
// Hindi half is garbled can still be read and searched in English.
func English(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		var lat, dev int
		for _, r := range line {
			switch {
			case r >= 0x0900 && r <= 0x097F:
				dev++
			case unicode.IsLetter(r), unicode.IsDigit(r):
				lat++
			}
		}
		if dev > lat/4 {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return tidy(b.String())
}

// brokenDevanagari spots sequences Hindi spelling cannot produce: a vowel sign
// at the start of a word, after another vowel sign, or after a virama.
func brokenDevanagari(w string) bool {
	var prev rune
	for i, r := range w {
		matra := r >= 0x093E && r <= 0x094C
		mark := matra || r == 0x094D || (r >= 0x0900 && r <= 0x0903)
		switch {
		case i == 0 && mark:
			return true
		case matra && ((prev >= 0x093E && prev <= 0x094D) || (prev >= 0x0900 && prev <= 0x0903) || (prev < 0x0900 && prev != 0)):
			return true
		case matra && prev >= 0x0904 && prev <= 0x0914:
			return true // vowel sign on a full vowel
		case r == 0x094D && ((prev >= 0x093E && prev <= 0x094D) || (prev >= 0x0904 && prev <= 0x0914)):
			return true
		}
		prev = r
	}
	return false
}
