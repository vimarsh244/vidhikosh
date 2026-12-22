package web

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/vimarsh244/vidhikosh/internal/reader"
)

// DiffRow is one aligned line of a comparison.
type DiffRow struct {
	A, B []DiffSpan
	Kind string // same | changed | added | removed
}

// DiffSpan is part of a line.
type DiffSpan struct {
	Text string
	Mark bool
}

// DiffResult is a whole comparison.
type DiffResult struct {
	Rows           []DiffRow
	Added, Removed int
}

// Diff compares two texts paragraph by paragraph, then word by word inside
// paragraphs that changed.
func Diff(a, b string) DiffResult {
	pa, pb := paras(a), paras(b)
	var res DiffResult
	ops := lcs(pa, pb)
	for i := 0; i < len(ops); {
		if ops[i].kind == 0 {
			t := []DiffSpan{{Text: pa[ops[i].a]}}
			res.Rows = append(res.Rows, DiffRow{A: t, B: t, Kind: "same"})
			i++
			continue
		}
		var del, ins []string
		for i < len(ops) && ops[i].kind != 0 {
			if ops[i].kind < 0 {
				del = append(del, pa[ops[i].a])
			} else {
				ins = append(ins, pb[ops[i].b])
			}
			i++
		}
		// Pair removed and added paragraphs that are mostly alike.
		for len(del) > 0 || len(ins) > 0 {
			switch {
			case len(del) > 0 && len(ins) > 0 && similar(del[0], ins[0]):
				x, y := words2(del[0], ins[0])
				res.Rows = append(res.Rows, DiffRow{A: x, B: y, Kind: "changed"})
				del, ins = del[1:], ins[1:]
				res.Added++
				res.Removed++
			case len(del) > 0:
				res.Rows = append(res.Rows, DiffRow{A: []DiffSpan{{del[0], true}}, Kind: "removed"})
				del = del[1:]
				res.Removed++
			default:
				res.Rows = append(res.Rows, DiffRow{B: []DiffSpan{{ins[0], true}}, Kind: "added"})
				ins = ins[1:]
				res.Added++
			}
		}
	}
	return res
}

func paras(s string) []string {
	var out []string
	s = reTable.ReplaceAllString(reader.Tidy(s), "\n\n$1\n\n")
	for _, p := range strings.Split(s, "\n\n") {
		if p = reStuck.ReplaceAllString(strings.Join(strings.Fields(p), " "), "$1 $2"); p != "" {
			out = append(out, p)
		}
	}
	out = tableRows(out)
	if len(out) > 4000 {
		out = out[:4000]
	}
	return out
}

// reStuck is a colon that lost the space after it.
var reStuck = regexp.MustCompile(`([a-z][:;])([A-Z"“])`)

// reTable is the name of a table on a line of its own.
var reTable = regexp.MustCompile(`(?m)\n*^[ \t]*(["“]?TABLE[ -]*[0-9IVX]+)[ \t]*$\n*`)

// reSerial is the first cell of a table's heading.
var reSerial = regexp.MustCompile(`(?i)^s[rl]?\.? *no\.?$`)

// tableRows puts the cells of a numbered table back into rows. A PDF gives
// each cell as a paragraph, so a row is a serial number, then short pieces
// until the next number.
func tableRows(ps []string) []string {
	var out []string
	for i := 0; i < len(ps); {
		next := func(at, n int) int { // where row n+1 starts, or 0
			for j := at + 1; j < len(ps) && j <= at+12 && len(ps[j]) < 200; j++ {
				if ps[j] == strconv.Itoa(n+1) || ps[j] == strconv.Itoa(n+1)+"." {
					return j
				}
			}
			return 0
		}
		if reSerial.MatchString(ps[i]) {
			j := i + 1
			for j < len(ps) && j < i+12 && len(ps[j]) < 120 && strings.TrimSuffix(ps[j], ".") != "1" {
				j++
			}
			if j < len(ps) && strings.TrimSuffix(ps[j], ".") == "1" {
				out = append(out, strings.Join(ps[i:j], " "))
				i = j
				continue
			}
		}
		if t := strings.TrimSuffix(ps[i], "."); t != "1" || next(i, 1) < i+2 {
			out = append(out, ps[i])
			i++
			continue
		}
		width := 0
		for n := 1; ; n++ {
			j := next(i, n)
			if j == 0 {
				j = i + 1
				for j < len(ps) && j < i+width && len(ps[j]) < 200 && !strings.HasPrefix(strings.ToUpper(ps[j]), "TABLE") {
					j++
				}
				out = append(out, strings.Join(ps[i:j], " "))
				i = j
				break
			}
			width = max(width, j-i)
			out = append(out, strings.Join(ps[i:j], " "))
			i = j
		}
	}
	return out
}

type op struct{ kind, a, b int }

// lcs is Myers' diff with a bounded search, so two unrelated long texts end
// quickly as "all removed, all added".
func lcs(a, b []string) []op {
	n, m := len(a), len(b)
	pre := 0
	for pre < n && pre < m && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < n-pre && suf < m-pre && a[n-1-suf] == b[m-1-suf] {
		suf++
	}
	var out []op
	for i := 0; i < pre; i++ {
		out = append(out, op{0, i, i})
	}
	out = append(out, myers(a[pre:n-suf], b[pre:m-suf], pre)...)
	for i := suf; i > 0; i-- {
		out = append(out, op{0, n - i, m - i})
	}
	return out
}

func myers(a, b []string, off int) []op {
	n, m := len(a), len(b)
	limit := min(n+m, 2000)
	v := map[int]int{1: 0}
	var trace []map[int]int
	found := false
	for d := 0; d <= limit && !found; d++ {
		cp := make(map[int]int, len(v))
		for k, x := range v {
			cp[k] = x
		}
		trace = append(trace, cp)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[k-1] < v[k+1]) {
				x = v[k+1]
			} else {
				x = v[k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[k] = x
			if x >= n && y >= m {
				found = true
				break
			}
		}
	}
	var rev []op
	if !found {
		for i := range a {
			rev = append(rev, op{-1, off + i, 0})
		}
		for j := range b {
			rev = append(rev, op{1, 0, off + j})
		}
		return rev
	}
	x, y := n, m
	for d := len(trace) - 1; d >= 0 && (x > 0 || y > 0); d-- {
		v := trace[d]
		k := x - y
		var pk int
		if k == -d || (k != d && v[k-1] < v[k+1]) {
			pk = k + 1
		} else {
			pk = k - 1
		}
		px := v[pk]
		py := px - pk
		for x > px && y > py && x > 0 && y > 0 {
			x--
			y--
			rev = append(rev, op{0, off + x, off + y})
		}
		if d == 0 {
			break
		}
		if x == px {
			y--
			rev = append(rev, op{1, 0, off + y})
		} else {
			x--
			rev = append(rev, op{-1, off + x, 0})
		}
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func similar(a, b string) bool {
	wa, wb := strings.Fields(a), strings.Fields(b)
	if len(wa) == 0 || len(wb) == 0 {
		return false
	}
	set := map[string]int{}
	for _, w := range wa {
		set[w]++
	}
	n := 0
	for _, w := range wb {
		if set[w] > 0 {
			set[w]--
			n++
		}
	}
	return float64(2*n)/float64(len(wa)+len(wb)) > 0.4
}

func words2(a, b string) (x, y []DiffSpan) {
	wa, wb := strings.Fields(a), strings.Fields(b)
	if len(wa) > 3000 || len(wb) > 3000 {
		return []DiffSpan{{a, true}}, []DiffSpan{{b, true}}
	}
	put := func(dst *[]DiffSpan, w string, mark bool) {
		if n := len(*dst); n > 0 && (*dst)[n-1].Mark == mark {
			(*dst)[n-1].Text += " " + w
			return
		}
		*dst = append(*dst, DiffSpan{w, mark})
	}
	for _, o := range lcs(wa, wb) {
		switch o.kind {
		case 0:
			put(&x, wa[o.a], false)
			put(&y, wb[o.b], false)
		case -1:
			put(&x, wa[o.a], true)
		case 1:
			put(&y, wb[o.b], true)
		}
	}
	return x, y
}

var reFigure = regexp.MustCompile(`^[^\d]{0,3}(\d[\d,]*(?:\.\d+)?)[^\d]{0,2}$`)

// Delta is how far a figure moved, when one figure is all that changed.
func (r DiffRow) Delta() string {
	one := func(s []DiffSpan) (float64, int, bool) {
		n, v, dec := 0, 0.0, 0
		for _, x := range s {
			if !x.Mark {
				continue
			}
			m := reFigure.FindStringSubmatch(strings.TrimSpace(x.Text))
			if n++; m == nil || n > 1 {
				return 0, 0, false
			}
			t := strings.ReplaceAll(m[1], ",", "")
			if _, d, ok := strings.Cut(t, "."); ok {
				dec = len(d)
			}
			v, _ = strconv.ParseFloat(t, 64)
		}
		return v, dec, n == 1
	}
	a, da, ok1 := one(r.A)
	b, db, ok2 := one(r.B)
	if r.Kind != "changed" || !ok1 || !ok2 || a == b {
		return ""
	}
	return fmt.Sprintf("%+.*f", max(da, db), b-a)
}
