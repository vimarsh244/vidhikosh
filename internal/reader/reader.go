// Package reader turns original files into page text. Poppler and Tesseract
// run as separate, time- and memory-limited processes.
package reader

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// Page is the text of one page.
type Page struct {
	N          int     `json:"n"`
	Text       string  `json:"text"`
	Method     string  `json:"method"` // text | ocr | none
	Confidence float64 `json:"conf"`
	Quality    float64 `json:"quality"`
	Language   string  `json:"lang,omitempty"`
	NeedsOCR   bool    `json:"needs_ocr,omitempty"`
	// Low means the OCR that is still wanted is only for Hindi text.
	HindiOnly bool   `json:"hindi_only,omitempty"`
	Words     []Word `json:"words,omitempty"`
}

// Word is one OCR word with its box as fractions of the page.
type Word struct {
	T string     `json:"t"`
	B [4]float64 `json:"b"`
	C float64    `json:"c"`
}

// MaxPages bounds the work one file can cause.
const MaxPages = 3000

var (
	havePrlimit = sync.OnceValue(func() bool { _, err := exec.LookPath("prlimit"); return err == nil })
)

// command builds a low-priority, resource-limited child process.
func command(ctx context.Context, cpuSeconds int, name string, args ...string) *exec.Cmd {
	all := append([]string{name}, args...)
	if havePrlimit() {
		all = append([]string{"prlimit", "--cpu=" + strconv.Itoa(cpuSeconds), "--as=4294967296", "--fsize=1073741824", "--core=0"}, all...)
	}
	all = append([]string{"nice", "-n", "10"}, all...)
	c := exec.CommandContext(ctx, all[0], all[1:]...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp", "LANG=C.UTF-8", "OMP_THREAD_LIMIT=1"}
	if t := os.Getenv("TESSDATA_PREFIX"); t != "" {
		c.Env = append(c.Env, "TESSDATA_PREFIX="+t)
	}
	c.WaitDelay = 5 * time.Second
	return c
}

func run(ctx context.Context, timeout time.Duration, limit int64, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := command(ctx, int(timeout.Seconds()), name, args...)
	var out limited
	out.max = limit
	var errb limited
	errb.max = 4 << 10
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(errb.String()))
	}
	if out.over {
		return nil, fmt.Errorf("%s: output too large", name)
	}
	return out.Bytes(), nil
}

type limited struct {
	bytes.Buffer
	max  int64
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(l.Len()+len(p)) > l.max {
		l.over = true
		return len(p), nil
	}
	return l.Buffer.Write(p)
}

var pagesLine = regexp.MustCompile(`(?m)^Pages:\s+(\d+)`)

// PageCount reads the number of pages in a PDF.
func PageCount(ctx context.Context, path string) (int, error) {
	b, err := run(ctx, time.Minute, 1<<20, "pdfinfo", path)
	if err != nil {
		return 0, err
	}
	m := pagesLine.FindSubmatch(b)
	if m == nil {
		return 0, errors.New("pdfinfo gave no page count")
	}
	n, _ := strconv.Atoi(string(m[1]))
	if n < 1 {
		return 0, errors.New("the PDF has no pages")
	}
	if n > MaxPages {
		return 0, fmt.Errorf("the PDF has %d pages; the limit is %d", n, MaxPages)
	}
	return n, nil
}

// Options tune the decision to OCR.
type Options struct {
	MinQuality int
	Hindi      bool
}

// PDF extracts text from each page and marks pages that need OCR.
func PDF(ctx context.Context, path string, o Options) ([]Page, error) {
	n, err := PageCount(ctx, path)
	if err != nil {
		return nil, err
	}
	b, err := run(ctx, 5*time.Minute, 256<<20, "pdftotext", "-enc", "UTF-8", "-eol", "unix", path, "-")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(b), "\f")
	pages := make([]Page, n)
	for i := range pages {
		var t string
		if i < len(parts) {
			t = Tidy(parts[i])
		}
		pages[i] = judge(Page{N: i + 1, Text: t}, o)
	}
	return pages, nil
}

func judge(p Page, o Options) Page {
	q := Assess(p.Text)
	p.Quality, p.Language = q.Score, q.Language
	switch {
	case q.Words < 5:
		p.Method, p.NeedsOCR = "none", true
	case q.HindiBad:
		// Keep the English half now; the Hindi must be read from the image.
		en := English(p.Text)
		eq := Assess(en)
		if eq.EnglishOK {
			p.Text, p.Method, p.Confidence, p.Language = en, "text", eq.Score/100, "mixed"
			p.Quality = eq.Score
			p.NeedsOCR, p.HindiOnly = o.Hindi, true
		} else {
			p.Text, p.Method, p.Confidence, p.Language = en, "none", 0, "hi"
			p.Quality = 0
			p.NeedsOCR, p.HindiOnly = o.Hindi, true
		}
	case q.Score < float64(o.MinQuality):
		p.Method, p.NeedsOCR = "text", true
		p.Confidence = q.Score / 100
	default:
		p.Method, p.Confidence = "text", 1
	}
	return p
}

var blankLines = regexp.MustCompile(`\n{3,}`)
var trailing = regexp.MustCompile(`[ \t]+\n`)

// A court's signature stamp lands in the middle of the text it covers. Its two
// halves can even have a line of the order between them.
var stamp = regexp.MustCompile(`(?im)^[ \t]*Signature Not Verified[ \t]*$|^[ \t]*Digitally signed by[^\n]*\n+(?:[^\n]*\n+){0,2}?[ \t]*Date:[^\n]*(?:\n+[^\n]*\d\d:\d\d:\d\d[^\n]*)?(?:\n+[ \t]*Reason:[^\n]*)?`)

// "namely:-" at the end of a line loses its dash and its line break.
var namely = regexp.MustCompile(`\b(namely)[ \t]*:[ \t]*([A-Z"“])`)

func unstamp(s string) string {
	at := stamp.FindAllStringIndex(s, -1)
	if at == nil {
		return s
	}
	const space = " \t\n"
	out, last := "", 0
	for _, m := range at {
		out = strings.TrimRight(out+s[last:m[0]], space)
		rest := strings.TrimLeft(s[m[1]:], space)
		last = len(s) - len(rest)
		// A sentence the stamp cut in two runs on.
		if rest != "" && rest[0] >= 'a' && rest[0] <= 'z' {
			out += "\n"
		} else {
			out += "\n\n"
		}
	}
	return out + s[last:]
}

// Tidy cleans text read from a file. It can be used on its own result.
func Tidy(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ReplaceAll(s, "­", "")
	s = trailing.ReplaceAllString(s, "\n")
	s = namely.ReplaceAllString(unstamp(s), "$1:\n\n$2")
	s = blankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// HTML extracts readable text from a page.
func HTML(b []byte) []Page {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	doc.Find("script,style,noscript,iframe,nav,header,footer,form,button").Remove()
	var sb strings.Builder
	root := doc.Find("body")
	if root.Length() == 0 {
		root = doc.Selection
	}
	for _, n := range root.Nodes {
		flow(&sb, n)
	}
	t := Tidy(spaceRuns.ReplaceAllString(sb.String(), " "))
	q := Assess(t)
	p := Page{N: 1, Text: t, Method: "text", Confidence: 1, Quality: q.Score, Language: q.Language}
	if t == "" {
		p.Method, p.Confidence = "none", 0
	}
	return []Page{p}
}

var spaceRuns = regexp.MustCompile(`[ \t\r\x{00a0}]+`)

func flow(b *strings.Builder, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(strings.ReplaceAll(n.Data, "\n", " "))
		return
	case html.CommentNode:
		return
	}
	block := false
	if n.Type == html.ElementNode {
		switch n.Data {
		case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "li", "tr", "table", "ul", "ol", "blockquote", "section", "article", "pre", "dt", "dd":
			block = true
		case "br":
			b.WriteByte('\n')
		case "td", "th":
			b.WriteString("  ")
		}
	}
	if block {
		b.WriteByte('\n')
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		flow(b, c)
	}
	if block {
		b.WriteByte('\n')
	}
}

// DOCX extracts paragraph text.
func DOCX(b []byte) ([]Page, error) {
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	for _, f := range z.File {
		if f.Name != "word/document.xml" {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer r.Close()
		d := xml.NewDecoder(io.LimitReader(r, 64<<20))
		var sb strings.Builder
		inText := false
		for {
			t, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			switch x := t.(type) {
			case xml.StartElement:
				inText = x.Name.Local == "t"
				if x.Name.Local == "tab" {
					sb.WriteByte(' ')
				}
			case xml.EndElement:
				inText = false
				if x.Name.Local == "p" {
					sb.WriteByte('\n')
				}
			case xml.CharData:
				if inText {
					sb.Write(x)
				}
			}
		}
		t := Tidy(sb.String())
		q := Assess(t)
		return []Page{{N: 1, Text: t, Method: "text", Confidence: 1, Quality: q.Score, Language: q.Language}}, nil
	}
	return nil, errors.New("not a Word document")
}

// DOC converts an old Word file if antiword is available.
func DOC(ctx context.Context, path string) ([]Page, error) {
	b, err := run(ctx, time.Minute, 64<<20, "antiword", "-m", "UTF-8.txt", path)
	if err != nil {
		return nil, err
	}
	t := Tidy(string(b))
	q := Assess(t)
	return []Page{{N: 1, Text: t, Method: "text", Confidence: 1, Quality: q.Score, Language: q.Language}}, nil
}

// Languages lists what Tesseract can read here.
var Languages = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "tesseract", "--list-langs").CombinedOutput()
	if err != nil {
		return m
	}
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.Contains(l, " ") {
			m[l] = true
		}
	}
	return m
})

// OCR reads one page of a PDF from its image.
func OCR(ctx context.Context, path string, page int, hindi bool) (Page, error) {
	dir, err := os.MkdirTemp("", "vk-ocr-")
	if err != nil {
		return Page{}, err
	}
	defer os.RemoveAll(dir)
	n := strconv.Itoa(page)
	// 300 dpi, bounded so a huge sheet cannot exhaust memory.
	if _, err := run(ctx, 3*time.Minute, 1<<20, "pdftoppm", "-r", "300", "-f", n, "-l", n, "-gray", "-png", "-singlefile", path, filepath.Join(dir, "p")); err != nil {
		return Page{}, err
	}
	img := filepath.Join(dir, "p.png")
	st, err := os.Stat(img)
	if err != nil {
		return Page{}, err
	}
	if st.Size() > 120<<20 {
		return Page{}, errors.New("page image is too large to read")
	}
	return OCRImage(ctx, img, page, hindi)
}

// OCRImage reads an image file.
func OCRImage(ctx context.Context, img string, page int, hindi bool) (Page, error) {
	lang := "eng"
	if hindi && Languages()["hin"] {
		lang = "eng+hin"
	}
	args := []string{img, "stdout", "-l", lang, "--psm", "3"}
	if Languages()["osd"] {
		args[len(args)-1] = "1"
	}
	b, err := run(ctx, 5*time.Minute, 64<<20, "tesseract", append(args, "tsv")...)
	if err != nil {
		// Orientation detection fails on nearly empty pages.
		args[len(args)-1] = "3"
		if b, err = run(ctx, 5*time.Minute, 64<<20, "tesseract", append(args, "tsv")...); err != nil {
			return Page{}, err
		}
	}
	return parseTSV(string(b), page), nil
}

func parseTSV(s string, page int) Page {
	p := Page{N: page, Method: "ocr"}
	var sb strings.Builder
	var pw, ph, sum float64
	lastLine, lastPar := "", ""
	for i, line := range strings.Split(s, "\n") {
		f := strings.Split(line, "\t")
		if i == 0 || len(f) < 12 {
			continue
		}
		num := func(k int) float64 { x, _ := strconv.ParseFloat(f[k], 64); return x }
		if f[0] == "1" {
			pw, ph = num(8), num(9)
			continue
		}
		w := strings.TrimSpace(f[11])
		if f[0] != "5" || w == "" || pw == 0 || ph == 0 {
			continue
		}
		conf := num(10)
		if conf < 0 {
			continue
		}
		par := f[2] + "/" + f[3]
		ln := par + "/" + f[4]
		switch {
		case lastLine == "":
		case par != lastPar:
			sb.WriteString("\n\n")
		case ln != lastLine:
			sb.WriteByte('\n')
		default:
			sb.WriteByte(' ')
		}
		lastLine, lastPar = ln, par
		sb.WriteString(w)
		sum += conf
		r := func(x float64) float64 { return float64(int(x*10000+0.5)) / 10000 }
		p.Words = append(p.Words, Word{T: w, C: conf, B: [4]float64{r(num(6) / pw), r(num(7) / ph), r(num(8) / pw), r(num(9) / ph)}})
	}
	p.Text = Tidy(sb.String())
	if len(p.Words) > 0 {
		p.Confidence = sum / float64(len(p.Words)) / 100
	} else {
		p.Method = "none"
	}
	q := Assess(p.Text)
	p.Quality, p.Language = q.Score, q.Language
	return p
}
