package index

import (
	"context"
	"github.com/kasyap1234/webx/internal/testconf"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func randUnit(rng *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	for i := range v {
		v[i] = float32(rng.NormFloat64())
	}
	return normalized(v)
}

// buildStore makes a vecStore of n clustered random unit vectors.
func buildStore(n, dim int, seed uint64) (*vecStore, [][]float32) {
	rng := rand.New(rand.NewPCG(seed, 99))
	centers := make([][]float32, 20)
	for i := range centers {
		centers[i] = randUnit(rng, dim)
	}
	s := &vecStore{dim: dim, n: n, slab: make([]int8, n*dim), scales: make([]float32, n),
		docIDs: make([]int64, n), seqs: make([]int32, n)}
	raw := make([][]float32, n)
	for i := range n {
		c := centers[i%len(centers)]
		v := make([]float32, dim)
		for d := range v {
			v[d] = c[d] + 0.35*float32(rng.NormFloat64())/float32(math.Sqrt(float64(dim)))
		}
		raw[i] = normalized(v)
		s.scales[i] = quantizeInto(s.slab[i*dim:(i+1)*dim], raw[i])
		s.docIDs[i] = int64(i)
	}
	return s, raw
}

func exactTop(raw [][]float32, q []float32, k int) []int32 {
	type p struct {
		i int32
		s float64
	}
	ps := make([]p, len(raw))
	for i, v := range raw {
		ps[i] = p{int32(i), cosine(q, v)}
	}
	slices.SortFunc(ps, func(a, b p) int {
		if a.s > b.s {
			return -1
		}
		if a.s < b.s {
			return 1
		}
		return 0
	})
	out := make([]int32, k)
	for i := range k {
		out[i] = ps[i].i
	}
	return out
}

func TestQuantizeAccuracyAndNormalization(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	const dim = 384
	worst := 0.0
	for range 200 {
		a, b := randUnit(rng, dim), randUnit(rng, dim)
		for i := range b { // make them correlated so cosine is not ~0
			b[i] = 0.7*a[i] + 0.3*b[i]
		}
		want := cosine(a, b)
		qb := make([]int8, dim)
		scale := quantizeInto(qb, b)
		bn := normalized(b)
		_ = bn
		got := float64(scale * dotF32I8(normalized(a), qb))
		worst = math.Max(worst, math.Abs(got-want))
	}
	if worst > 0.005 {
		t.Fatalf("worst int8 cosine error = %v, want < 0.005", worst)
	}
	// Zero vector: no NaNs, scale 0.
	z := make([]int8, 4)
	if s := quantizeInto(z, []float32{0, 0, 0, 0}); s != 0 {
		t.Fatalf("zero-vector scale = %v", s)
	}
}

func TestDotKernelsMatchNaive(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for _, dim := range []int{1, 3, 4, 5, 7, 64, 385} {
		q := make([]float32, dim)
		a := make([]int8, dim)
		b := make([]int8, dim)
		var wantF float64
		var wantI int32
		for i := range dim {
			q[i] = float32(rng.NormFloat64())
			a[i] = int8(rng.IntN(255) - 127)
			b[i] = int8(rng.IntN(255) - 127)
			wantF += float64(q[i]) * float64(a[i])
			wantI += int32(a[i]) * int32(b[i])
		}
		if got := float64(dotF32I8(q, a)); math.Abs(got-wantF) > 1e-3*math.Max(1, math.Abs(wantF)) {
			t.Fatalf("dim %d: dotF32I8 = %v want %v", dim, got, wantF)
		}
		if got := dotI8I8(a, b); got != wantI {
			t.Fatalf("dim %d: dotI8I8 = %d want %d", dim, got, wantI)
		}
	}
}

func TestTopKExactAndOrdered(t *testing.T) {
	s, raw := buildStore(9000, 32, 7) // > minShard so the parallel path runs
	rng := rand.New(rand.NewPCG(11, 12))
	for range 10 {
		q := randUnit(rng, 32)
		got := s.topK(q, 10)
		want := exactTop(raw, q, 10)
		if len(got) != 10 {
			t.Fatalf("len = %d", len(got))
		}
		overlap := 0
		for _, g := range got {
			if slices.Contains(want, g.idx) {
				overlap++
			}
		}
		// int8 quantization may swap near-ties at the boundary, nothing more.
		if overlap < 9 {
			t.Fatalf("overlap with exact = %d/10", overlap)
		}
		if !slices.IsSortedFunc(got, func(a, b scored) int {
			if a.score > b.score {
				return -1
			}
			if a.score < b.score {
				return 1
			}
			return 0
		}) {
			t.Fatal("results not sorted best-first")
		}
	}
	if s.topK(make([]float32, 5), 3) != nil {
		t.Fatal("dimension mismatch must return nil")
	}
}

func TestTopHeapKeepsBestK(t *testing.T) {
	h := newTopHeap(3)
	for i, sc := range []float32{0.1, 0.9, 0.5, 0.7, 0.2, 0.95, 0.3} {
		h.offer(int32(i), sc)
	}
	var got []float32
	for _, it := range h.items {
		got = append(got, it.score)
	}
	slices.Sort(got)
	if !slices.Equal(got, []float32{0.7, 0.9, 0.95}) {
		t.Fatalf("heap = %v", got)
	}
}

func TestHNSWRecallAndPersistence(t *testing.T) {
	const n, dim, k = 2000, 32, 10
	s, raw := buildStore(n, dim, 21)
	g, err := buildHNSW(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(31, 32))
	queries := make([][]float32, 40)
	for i := range queries {
		// In-distribution queries: a perturbed corpus vector, as real
		// queries land near the documents they are looking for.
		base := raw[rng.IntN(n)]
		q := make([]float32, dim)
		for d := range q {
			q[d] = base[d] + 0.1*float32(rng.NormFloat64())/float32(math.Sqrt(dim))
		}
		queries[i] = normalized(q)
	}
	recall := func(g *hnsw) float64 {
		hit := 0
		for _, q := range queries {
			want := exactTop(raw, q, k)
			for _, r := range g.search(q, k, hnswEfSearch) {
				if slices.Contains(want, r.idx) {
					hit++
				}
			}
		}
		return float64(hit) / float64(len(queries)*k)
	}
	t.Logf("recall@%d = %.3f", k, recall(g))
	if r := recall(g); r < 0.9 {
		t.Fatalf("HNSW recall@%d = %.3f, want >= 0.90", k, r)
	}

	// Round-trip through the persisted encoding: identical answers.
	g2, err := unmarshalHNSW(g.marshal(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queries[:10] {
		a, b := g.search(q, k, hnswEfSearch), g2.search(q, k, hnswEfSearch)
		if !slices.Equal(a, b) {
			t.Fatal("persisted graph answers differ")
		}
	}
	// Corrupt / mismatched blobs are rejected, never trusted.
	blob := g.marshal()
	if _, err := unmarshalHNSW(blob[:len(blob)/2], s); err == nil {
		t.Fatal("truncated graph accepted")
	}
	other, _ := buildStore(n+1, dim, 5)
	if _, err := unmarshalHNSW(blob, other); err == nil {
		t.Fatal("graph for a different store accepted")
	}
}

func TestHNSWDeterministicBuild(t *testing.T) {
	s, _ := buildStore(500, 16, 5)
	a, _ := buildHNSW(context.Background(), s)
	b, _ := buildHNSW(context.Background(), s)
	if string(a.marshal()) != string(b.marshal()) {
		t.Fatal("graph construction is not deterministic")
	}
}

// End to end: BuildANN persists, a reopened Index loads the graph and
// QuerySemantic goes through it; a new write invalidates it (exact fallback).
func TestBuildANNPersistsAndInvalidates(t *testing.T) {
	testconf.Update(t, Configure, func(s *Settings) { s.ANNMin = 10 })
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)
	for i := range 30 {
		body := "widget plain text number " + string(rune('a'+i%26))
		if err := idx.Put(ctx, Page{URL: "https://ex.com/" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Title: "T", Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := idx.BuildANN(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx, `SELECT count(*) FROM ann`) != 1 {
		t.Fatal("graph not persisted")
	}
	vs, err := idx.vectors(ctx)
	if err != nil || vs.ann == nil {
		t.Fatalf("snapshot after BuildANN has no graph: %v", err)
	}
	if hits, err := idx.QuerySemantic(ctx, "widget", 5); err != nil || len(hits) == 0 {
		t.Fatalf("semantic via ANN: %v %v", hits, err)
	}
	// New content bumps the generation: graph is stale -> exact scan.
	idx.Put(ctx, Page{URL: "https://ex.com/new", Title: "N", Body: "fresh widget page"})
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if vs, _ := idx.vectors(ctx); vs.ann != nil {
		t.Fatal("stale graph still used after the corpus changed")
	}
	// Below the threshold the graph is dropped.
	testconf.Update(t, Configure, func(s *Settings) { s.ANNMin = 1000000 })
	if err := idx.BuildANN(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx, `SELECT count(*) FROM ann`) != 0 {
		t.Fatal("stale graph row kept below threshold")
	}
}

// ─── benchmarks ─────────────────────────────────────────────────────────────

func BenchmarkDotF32I8_384(b *testing.B) {
	rng := rand.New(rand.NewPCG(1, 1))
	q := randUnit(rng, 384)
	v := make([]int8, 384)
	quantizeInto(v, randUnit(rng, 384))
	b.SetBytes(384)
	var sink float32
	for b.Loop() {
		sink += dotF32I8(q, v)
	}
	_ = sink
}

func BenchmarkTopK_100k_384(b *testing.B) {
	s, _ := buildStore(100_000, 384, 1)
	q := randUnit(rand.New(rand.NewPCG(5, 5)), 384)
	b.SetBytes(int64(s.n * s.dim))
	b.ReportAllocs()
	for b.Loop() {
		s.topK(q, 50)
	}
}

func benchHNSW(b *testing.B, n int) {
	s, _ := buildStore(n, 384, 1)
	g, err := buildHNSW(context.Background(), s)
	if err != nil {
		b.Fatal(err)
	}
	q := randUnit(rand.New(rand.NewPCG(5, 5)), 384)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		g.search(q, 50, hnswEfSearch)
	}
}

func BenchmarkHNSWSearch_20k_384(b *testing.B) { benchHNSW(b, 20_000) }

func BenchmarkHNSWBuild_5k_384(b *testing.B) {
	s, _ := buildStore(5_000, 384, 1)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := buildHNSW(context.Background(), s); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLoadVecStore_50k_384(b *testing.B) {
	t := &testing.T{}
	_ = t
	idx, err := Open(b.TempDir() + "/v.db")
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()
	s, _ := buildStore(50_000, 384, 1)
	tx, _ := idx.db.Begin()
	for i := range s.n {
		if i%4 == 0 {
			tx.Exec(`INSERT INTO docs(id, url) VALUES (?, ?)`, i/4+1, "u"+string(rune(i)))
		}
		tx.Exec(`INSERT INTO embeddings(doc_id, seq, dim, scale, vec) VALUES (?,?,?,?,?)`,
			i/4+1, i%4, s.dim, float64(s.scales[i]), i8ToBlob(s.slab[i*s.dim:(i+1)*s.dim]))
	}
	tx.Commit()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := loadVecStore(context.Background(), idx.db, 0); err != nil {
			b.Fatal(err)
		}
	}
}
