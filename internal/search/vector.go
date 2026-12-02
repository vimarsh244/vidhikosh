package search

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/bits"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/model"
)

// Search by meaning. Vectors are stored as one byte per dimension. Only their
// signs are kept in memory, 64 bytes for 512 dimensions, which is enough to
// pick candidates; those are then compared in full.

const embedChars = 6000 // about 1,500 tokens

type vectorCache struct {
	mu    sync.RWMutex
	model string
	ids   []int64
	signs []uint64
	words int // uint64s per vector

	qmu     sync.Mutex
	queries map[string][]float32

	smu    sync.Mutex
	status string
}

// reset forgets what is in memory; the next search loads it again.
func (v *vectorCache) reset() {
	v.mu.Lock()
	v.model, v.ids, v.signs = "", nil, nil
	v.mu.Unlock()
}

func (v *vectorCache) say(f string, a ...any) {
	v.smu.Lock()
	v.status = fmt.Sprintf(f, a...)
	v.smu.Unlock()
}

// EmbedStatus says what the embedder is doing.
func (x *Index) EmbedStatus() string {
	x.vec.smu.Lock()
	defer x.vec.smu.Unlock()
	return x.vec.status
}

func textHash(title, text string) int64 {
	h := fnv.New64a()
	io.WriteString(h, title)
	io.WriteString(h, "\x00")
	io.WriteString(h, text)
	return int64(h.Sum64())
}

func (x *Index) embedModel() string {
	return x.Lib.Settings.Get("embed.model") + "@" + x.Lib.Settings.Get("embed.dims")
}

// embed asks the provider for vectors.
func (x *Index) embed(ctx context.Context, texts []string) ([][]float32, error) {
	s := x.Lib.Settings
	base := strings.TrimRight(s.Get("embed.url"), "/")
	if base == "" {
		return nil, errors.New("no API address is set")
	}
	in := map[string]any{"model": s.Get("embed.model"), "input": texts}
	if strings.Contains(s.Get("embed.model"), "text-embedding-3") {
		in["dimensions"] = s.Int("embed.dims")
	}
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/embeddings", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if k := s.Get("embed.key"); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("the provider answered %s: %s", res.Status, model.Trunc(string(body), 200))
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("asked for %d vectors, got %d", len(texts), len(out.Data))
	}
	vs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(vs) || len(d.Embedding) == 0 {
			return nil, errors.New("the provider's answer is incomplete")
		}
		v := d.Embedding
		if n := s.Int("embed.dims"); len(v) > n {
			v = v[:n]
		}
		vs[d.Index] = unit(v)
	}
	for _, v := range vs {
		if len(v) != len(vs[0]) || len(v) == 0 {
			return nil, errors.New("the provider's vectors differ in length")
		}
	}
	return vs, nil
}

func unit(v []float32) []float32 {
	var n float64
	for _, f := range v {
		n += float64(f) * float64(f)
	}
	if n = math.Sqrt(n); n == 0 {
		return v
	}
	out := make([]float32, len(v))
	for i, f := range v {
		out[i] = float32(float64(f) / n)
	}
	return out
}

// pack stores a unit vector scaled to one byte per dimension.
func pack(v []float32) []byte {
	var top float32
	for _, f := range v {
		if f < 0 {
			f = -f
		}
		top = max(top, f)
	}
	if top == 0 {
		top = 1
	}
	b := make([]byte, 4+len(v))
	binary.LittleEndian.PutUint32(b, math.Float32bits(top/127))
	for i, f := range v {
		b[4+i] = byte(int8(math.Round(float64(f / top * 127))))
	}
	return b
}

func dot(q []float32, b []byte) float64 {
	if len(b) != len(q)+4 {
		return -1
	}
	scale := float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
	var s float64
	for i, f := range q {
		s += float64(f) * float64(int8(b[4+i]))
	}
	return s * scale
}

func signs(dst []uint64, at func(int) bool, n int) {
	for i := range n {
		if at(i) {
			dst[i/64] |= 1 << (i % 64)
		}
	}
}

// TestEmbedding checks the provider's settings.
func (x *Index) TestEmbedding(ctx context.Context) (string, error) {
	start := time.Now()
	v, err := x.embed(ctx, []string{"input tax credit on capital goods", "reversal of ITC under rule 43", "weather in Shimla"})
	if err != nil {
		return "", err
	}
	sim := func(a, b []float32) float64 {
		var s float64
		for i := range a {
			s += float64(a[i]) * float64(b[i])
		}
		return s
	}
	return fmt.Sprintf("Works: %d dimensions in %d ms. Related texts scored %.2f, unrelated %.2f.", len(v[0]), time.Since(start).Milliseconds(), sim(v[0], v[1]), sim(v[0], v[2])), nil
}

// EmbedLoop keeps vectors up to date while embeddings are on. Only the writer
// runs it, so nothing is paid for twice.
func (x *Index) EmbedLoop(ctx context.Context) {
	wait := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if !x.Lib.Settings.Bool("embed.enabled") {
			x.vec.say("")
			wait = 15 * time.Second
			continue
		}
		n, err := x.embedSome(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			x.vec.say("Stopped: %v. Trying again in a minute.", err)
			wait = time.Minute
		case n == 0:
			x.vec.say("Up to date.")
			wait = 30 * time.Second
		default:
			x.vec.say("Working.")
			wait = 10 * time.Millisecond
		}
	}
}

func (x *Index) embedSome(ctx context.Context) (int, error) {
	md := x.embedModel()
	if err := x.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE model<>? OR NOT EXISTS (SELECT 1 FROM page_rows r WHERE r.id=embeddings.id)`, md)
		return err
	}); err != nil {
		return 0, err
	}
	total := 0
	for total < 2000 {
		rows, err := x.rd().QueryContext(ctx, `SELECT r.id, r.hash, d.title, b.body FROM page_rows r JOIN page_body b ON b.id=r.id JOIN docs d ON d.id=(r.id>>14)
			LEFT JOIN embeddings e ON e.id=r.id WHERE e.id IS NULL OR e.hash<>r.hash LIMIT 32`)
		if err != nil {
			return total, err
		}
		type item struct{ id, hash int64 }
		var items []item
		var texts []string
		for rows.Next() {
			var it item
			var title string
			var body []byte
			if err := rows.Scan(&it.id, &it.hash, &title, &body); err != nil {
				rows.Close()
				return total, err
			}
			raw, err := x.dec.DecodeAll(body, nil)
			if err != nil {
				rows.Close()
				return total, err
			}
			items = append(items, it)
			texts = append(texts, model.Trunc(title+"\n"+string(raw), embedChars))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if len(items) == 0 {
			break
		}
		c, cancel := context.WithTimeout(ctx, 2*time.Minute)
		vs, err := x.embed(c, texts)
		cancel()
		if err != nil {
			return total, err
		}
		err = x.write(ctx, func(tx *sql.Tx) error {
			for i, it := range items {
				if _, err := tx.ExecContext(ctx, `INSERT INTO embeddings(id,hash,model,vec) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET hash=excluded.hash, model=excluded.model, vec=excluded.vec`, it.id, it.hash, md, pack(vs[i])); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		total += len(items)
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
	if total > 0 {
		x.vec.reset()
	}
	return total, nil
}

// load reads the signs of every vector of the current model.
func (x *Index) loadVectors(ctx context.Context, md string) error {
	x.vec.mu.RLock()
	ok := x.vec.model == md
	x.vec.mu.RUnlock()
	if ok {
		return nil
	}
	x.vec.mu.Lock()
	defer x.vec.mu.Unlock()
	if x.vec.model == md {
		return nil
	}
	rows, err := x.rd().QueryContext(ctx, `SELECT e.id, e.vec FROM embeddings e JOIN page_rows r ON r.id=e.id AND r.hash=e.hash WHERE e.model=?`, md)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	var sg []uint64
	words := 0
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return err
		}
		n := len(b) - 4
		if words == 0 {
			words = (n + 63) / 64
		}
		if (n+63)/64 != words {
			continue
		}
		ids = append(ids, id)
		at := len(sg)
		sg = append(sg, make([]uint64, words)...)
		signs(sg[at:], func(i int) bool { return int8(b[4+i]) > 0 }, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	x.vec.model, x.vec.ids, x.vec.signs, x.vec.words = md, ids, sg, words
	return nil
}

func (x *Index) queryVector(ctx context.Context, md, text string) ([]float32, error) {
	k := md + "\x00" + strings.ToLower(text)
	x.vec.qmu.Lock()
	v, ok := x.vec.queries[k]
	x.vec.qmu.Unlock()
	if ok {
		return v, nil
	}
	c, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	vs, err := x.embed(c, []string{text})
	if err != nil {
		return nil, err
	}
	x.vec.qmu.Lock()
	if x.vec.queries == nil || len(x.vec.queries) > 500 {
		x.vec.queries = map[string][]float32{}
	}
	x.vec.queries[k] = vs[0]
	x.vec.qmu.Unlock()
	return vs[0], nil
}

const (
	nearest    = 400
	rrfK       = 60
	minSimilar = 0.25
)

// hybrid merges word search with meaning search by reciprocal rank. It leaves
// the ranking alone when anything is wrong, so search never depends on it.
func (x *Index) hybrid(ctx context.Context, q Query, ranked []rankedDoc, pages map[int64]int64) ([]rankedDoc, bool) {
	// Someone asking for exact words should get exactly those.
	if len(q.Phrases) > 0 || len(q.Not) > 0 || len(q.Words) < 2 {
		return nil, false
	}
	md := x.embedModel()
	if err := x.loadVectors(ctx, md); err != nil {
		return nil, false
	}
	x.vec.mu.RLock()
	ids, sg, words := x.vec.ids, x.vec.signs, x.vec.words
	x.vec.mu.RUnlock()
	if len(ids) == 0 {
		return nil, false
	}
	qv, err := x.queryVector(ctx, md, q.Text)
	if err != nil || (len(qv)+63)/64 != words {
		if err != nil {
			x.vec.say("Search by meaning was skipped: %v", err)
		}
		return nil, false
	}
	qs := make([]uint64, words)
	signs(qs, func(i int) bool { return qv[i] > 0 }, len(qv))
	near := closest(ids, sg, words, qs, nearest)
	type hit struct {
		rid int64
		sim float64
	}
	var hits []hit
	for len(near) > 0 {
		n := min(len(near), 200)
		args := make([]any, n)
		for i := range args {
			args[i] = near[i]
		}
		rows, err := x.rd().QueryContext(ctx, `SELECT id, vec FROM embeddings WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...)
		if err != nil {
			return nil, false
		}
		for rows.Next() {
			var h hit
			var b []byte
			rows.Scan(&h.rid, &b)
			if h.sim = dot(qv, b); h.sim >= minSimilar {
				hits = append(hits, h)
			}
		}
		rows.Close()
		near = near[n:]
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].sim > hits[j].sim })
	var docs, seen = []int64{}, map[int64]int64{}
	for _, h := range hits {
		if id := h.rid >> pageBits; seen[id] == 0 {
			seen[id] = h.rid
			docs = append(docs, id)
		}
	}
	ok, err := x.allowed(ctx, docs, q.Filters)
	if err != nil {
		return nil, false
	}
	score := map[int64]float64{}
	for i, d := range ranked {
		score[d.id] += 1 / float64(rrfK+i)
	}
	i := 0
	for _, id := range docs {
		if !ok[id] {
			continue
		}
		score[id] += 1 / float64(rrfK+i)
		i++
		if _, have := pages[id]; !have {
			pages[id] = seen[id]
		}
	}
	out := make([]rankedDoc, 0, len(score))
	for id, s := range score {
		out = append(out, rankedDoc{id, s})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].id > out[j].id
	})
	return out, true
}

// closest returns the rows whose signs differ least from the query's.
func closest(ids []int64, sg []uint64, words int, q []uint64, k int) []int64 {
	// Count distances first, then keep those under the k-th smallest.
	counts := make([]int, words*64+1)
	dist := make([]uint16, len(ids))
	for i := range ids {
		d := 0
		v := sg[i*words : i*words+words]
		for j, w := range v {
			d += bits.OnesCount64(w ^ q[j])
		}
		dist[i] = uint16(d)
		counts[d]++
	}
	cut, n := 0, 0
	for ; cut < len(counts); cut++ {
		if n += counts[cut]; n >= k {
			break
		}
	}
	out := make([]int64, 0, k)
	for i, d := range dist {
		if int(d) < cut || (int(d) == cut && len(out) < 4*k) {
			out = append(out, ids[i])
		}
	}
	return out
}

// allowed applies filters to documents found by meaning.
func (x *Index) allowed(ctx context.Context, ids []int64, f Filters) (map[int64]bool, error) {
	out := make(map[int64]bool, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), 400)
		args := make([]any, n)
		for i := range args {
			args[i] = ids[i]
		}
		rows, err := x.rd().QueryContext(ctx, `SELECT id,law,kind,court,bench,authority,language,outcome,year,date,sources FROM docs WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var law, kind, court, bench, auth, lang, outcome, year, date, srcs string
			if err := rows.Scan(&id, &law, &kind, &court, &bench, &auth, &lang, &outcome, &year, &date, &srcs); err != nil {
				rows.Close()
				return nil, err
			}
			same := func(want, have string) bool { return want == "" || tag("x", want) == tag("x", have) }
			src := f.Source == ""
			for _, s := range strings.Fields(srcs) {
				src = src || s == f.Source
			}
			out[id] = same(f.Law, law) && same(f.Kind, kind) && same(f.Court, court) && same(f.Bench, bench) && same(f.Authority, auth) && same(f.Language, lang) &&
				same(f.Outcome, outcome) && same(f.Year, year) && src && f.Section == "" && (f.From == "" || date >= f.From) && (f.To == "" || (date != "" && date <= f.To))
		}
		rows.Close()
		ids = ids[n:]
	}
	return out, nil
}
