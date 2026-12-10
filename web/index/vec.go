package index

// vec.go — vector storage and exact search.
//
// Vectors are stored L2-normalized and int8-quantized with a per-vector scale
// (v ≈ scale·q, q ∈ [-127,127]), so cosine similarity is a plain dot product.
// Why int8 and not float32: a 768-d chunk is 768 B instead of 3 KiB, so a
// 100k-chunk corpus fits in ~75 MiB of RAM and the scan is memory-bandwidth
// bound at a quarter of the traffic. Scalar quantization of unit vectors costs
// well under 1% recall@10 (published SQ8 results report ≈96–99% before any
// rescoring); the query stays float32 (asymmetric distance), which removes the
// query-side quantization error entirely. Pure Go, CGO-free.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// normalized returns v scaled to unit L2 norm (a copy). Zero vectors stay zero.
func normalized(v []float32) []float32 {
	out := make([]float32, len(v))
	var ss float64
	for _, x := range v {
		ss += float64(x) * float64(x)
	}
	if ss == 0 {
		return out
	}
	inv := float32(1 / math.Sqrt(ss))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// quantizeInto normalizes v and writes its int8 code into dst (len(dst) ==
// len(v)), returning the per-vector scale. A zero vector yields scale 0.
func quantizeInto(dst []int8, v []float32) float32 {
	var ss float64
	var maxAbs float32
	for _, x := range v {
		ss += float64(x) * float64(x)
	}
	if ss == 0 {
		clear(dst)
		return 0
	}
	inv := float32(1 / math.Sqrt(ss))
	for _, x := range v {
		if a := float32(math.Abs(float64(x * inv))); a > maxAbs {
			maxAbs = a
		}
	}
	scale := maxAbs / 127
	for i, x := range v {
		dst[i] = int8(math.Round(float64(x * inv / scale)))
	}
	return scale
}

// dotF32I8 is the asymmetric dot product of a float32 query with an int8
// vector. Four independent accumulators keep the FP pipeline full.
func dotF32I8(q []float32, v []int8) float32 {
	v = v[:len(q)]
	var a0, a1, a2, a3 float32
	i := 0
	for ; i+4 <= len(q); i += 4 {
		a0 += q[i] * float32(v[i])
		a1 += q[i+1] * float32(v[i+1])
		a2 += q[i+2] * float32(v[i+2])
		a3 += q[i+3] * float32(v[i+3])
	}
	for ; i < len(q); i++ {
		a0 += q[i] * float32(v[i])
	}
	return a0 + a1 + a2 + a3
}

// dotI8I8 is the exact integer dot product of two int8 vectors, used while
// building the ANN graph (node-to-node similarity needs no float conversion).
func dotI8I8(a, b []int8) int32 {
	b = b[:len(a)]
	var s0, s1, s2, s3 int32
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += int32(a[i]) * int32(b[i])
		s1 += int32(a[i+1]) * int32(b[i+1])
		s2 += int32(a[i+2]) * int32(b[i+2])
		s3 += int32(a[i+3]) * int32(b[i+3])
	}
	for ; i < len(a); i++ {
		s0 += int32(a[i]) * int32(b[i])
	}
	return s0 + s1 + s2 + s3
}

// scored is one search hit: a row of the vecStore and its cosine similarity.
type scored struct {
	idx   int32
	score float32
}

// vecStore is the in-memory, read-only snapshot of every embedding: one
// contiguous int8 slab (no per-row allocation), parallel scale/id arrays.
type vecStore struct {
	dim    int
	n      int
	slab   []int8
	scales []float32
	docIDs []int64
	seqs   []int32
	gen    int64 // meta emb_gen this snapshot was loaded at
	ann    *hnsw // nil until built/loaded; see hnsw.go
}

func (s *vecStore) vec(i int32) []int8 {
	lo := int(i) * s.dim
	return s.slab[lo : lo+s.dim : lo+s.dim]
}

// minShard is the smallest scan range worth its own goroutine.
const minShard = 4096

// topK returns the k most similar rows to q (assumed unit-length), best
// first. The scan is split across GOMAXPROCS goroutines, each keeping a
// bounded min-heap, then merged: O(n·dim/P + k·log k), exact.
func (s *vecStore) topK(q []float32, k int) []scored {
	if s.n == 0 || k <= 0 || len(q) != s.dim {
		return nil
	}
	k = min(k, s.n)
	shards := max(1, min(runtime.GOMAXPROCS(0), s.n/minShard))
	parts := make([][]scored, shards)
	var wg sync.WaitGroup
	for sh := range shards {
		lo, hi := s.n*sh/shards, s.n*(sh+1)/shards
		wg.Go(func() {
			h := newTopHeap(k)
			for i := lo; i < hi; i++ {
				sc := s.scales[i] * dotF32I8(q, s.vec(int32(i)))
				h.offer(int32(i), sc)
			}
			parts[sh] = h.items
		})
	}
	wg.Wait()
	merged := slices.Concat(parts...)
	slices.SortFunc(merged, func(a, b scored) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return int(a.idx - b.idx) // deterministic ties
	})
	if len(merged) > k {
		merged = merged[:k]
	}
	return merged
}

// topHeap keeps the k best scores in a min-heap (root = current worst).
type topHeap struct {
	k     int
	items []scored
}

func newTopHeap(k int) *topHeap { return &topHeap{k: k, items: make([]scored, 0, k)} }

func (h *topHeap) offer(idx int32, score float32) {
	if len(h.items) < h.k {
		h.items = append(h.items, scored{idx, score})
		for c := len(h.items) - 1; c > 0; {
			p := (c - 1) / 2
			if h.items[p].score <= h.items[c].score {
				break
			}
			h.items[p], h.items[c] = h.items[c], h.items[p]
			c = p
		}
		return
	}
	if score <= h.items[0].score {
		return
	}
	h.items[0] = scored{idx, score}
	for p := 0; ; {
		l, r, m := 2*p+1, 2*p+2, p
		if l < len(h.items) && h.items[l].score < h.items[m].score {
			m = l
		}
		if r < len(h.items) && h.items[r].score < h.items[m].score {
			m = r
		}
		if m == p {
			return
		}
		h.items[p], h.items[m] = h.items[m], h.items[p]
		p = m
	}
}

// loadVecStore snapshots every embedding into a vecStore with one sequential
// scan. RawBytes avoids a per-row allocation: each blob is copied straight
// into the slab.
func loadVecStore(ctx context.Context, db *sql.DB, gen int64) (*vecStore, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&n); err != nil {
		return nil, err
	}
	s := &vecStore{gen: gen}
	if n == 0 {
		return s, nil
	}
	if err := db.QueryRowContext(ctx, `SELECT dim FROM embeddings LIMIT 1`).Scan(&s.dim); err != nil {
		return nil, err
	}
	s.slab = make([]int8, 0, n*s.dim)
	s.scales = make([]float32, 0, n)
	s.docIDs = make([]int64, 0, n)
	s.seqs = make([]int32, 0, n)

	rows, err := db.QueryContext(ctx,
		`SELECT doc_id, seq, scale, vec FROM embeddings WHERE dim = ? ORDER BY doc_id, seq`, s.dim)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var doc int64
		var seq int32
		var scale float64
		var raw sql.RawBytes
		if err := rows.Scan(&doc, &seq, &scale, &raw); err != nil {
			return nil, err
		}
		if len(raw) != s.dim {
			continue // corrupt row: skip rather than poison the snapshot
		}
		for _, b := range raw {
			s.slab = append(s.slab, int8(b))
		}
		s.scales = append(s.scales, float32(scale))
		s.docIDs = append(s.docIDs, doc)
		s.seqs = append(s.seqs, seq)
	}
	s.n = len(s.scales)
	return s, rows.Err()
}

// vectors returns the current snapshot, reloading when the corpus generation
// moved (any process embedding or deleting bumps meta emb_gen).
func (i *Index) vectors(ctx context.Context) (*vecStore, error) {
	gen, err := i.embGen(ctx)
	if err != nil {
		return nil, err
	}
	if s := i.vs.Load(); s != nil && s.gen == gen {
		return s, nil
	}
	i.vsMu.Lock()
	defer i.vsMu.Unlock()
	if s := i.vs.Load(); s != nil && s.gen == gen {
		return s, nil
	}
	s, err := loadVecStore(ctx, i.db, gen)
	if err != nil {
		return nil, fmt.Errorf("load vectors: %w", err)
	}
	s.ann = i.loadANN(ctx, s)
	i.vs.Store(s)
	return s, nil
}

func (i *Index) embGen(ctx context.Context) (int64, error) {
	var gen int64
	err := i.qEmbGen.QueryRowContext(ctx).Scan(&gen)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return gen, err
}

// vsCache is the Index's snapshot holder (embedded to keep Index readable).
type vsCache struct {
	vs   atomic.Pointer[vecStore]
	vsMu sync.Mutex
}
