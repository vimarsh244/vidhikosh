package search

import (
	"math/rand/v2"
	"testing"
)

func TestVectorsFindNearest(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	const dims, n = 256, 5000
	vec := func() []float32 {
		v := make([]float32, dims)
		for i := range v {
			v[i] = float32(r.NormFloat64())
		}
		return unit(v)
	}
	var ids []int64
	var sg []uint64
	var packed [][]byte
	var all [][]float32
	for i := range n {
		v := vec()
		all = append(all, v)
		b := pack(v)
		packed = append(packed, b)
		s := make([]uint64, dims/64)
		signs(s, func(i int) bool { return int8(b[4+i]) > 0 }, dims)
		sg = append(sg, s...)
		ids = append(ids, int64(i))
	}
	for k := range 20 {
		q := make([]float32, dims)
		for i, f := range all[k*37] {
			q[i] = f + float32(r.NormFloat64())*0.03
		}
		q = unit(q)
		qs := make([]uint64, dims/64)
		signs(qs, func(i int) bool { return q[i] > 0 }, dims)
		best, at := -2.0, int64(-1)
		got := closest(ids, sg, dims/64, qs, 100)
		for _, id := range got {
			if d := dot(q, packed[id]); d > best {
				best, at = d, id
			}
		}
		if at != int64(k*37) || best < 0.7 || len(got) < 100 {
			t.Fatalf("query %d found %d (%.2f) among %d", k*37, at, best, len(got))
		}
	}
}
