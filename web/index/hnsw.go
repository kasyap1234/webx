package index

// hnsw.go — a compact, pure-Go HNSW (Malkov & Yashunin) approximate nearest
// neighbour index over a vecStore. Graph construction uses integer int8·int8
// dot products; queries use the asymmetric float32·int8 kernel. The graph is
// built explicitly (BuildANN, run at the end of an indexing job), persisted
// in the collection's own SQLite file, and used only while its corpus
// generation matches; otherwise search silently falls back to the exact
// parallel scan, so a stale graph can never return stale answers.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
)

const (
	hnswM        = 16 // max links per node on upper layers
	hnswM0       = 32 // max links at layer 0
	hnswEfBuild  = 64
	hnswEfSearch = 64
	hnswMaxLevel = 15
	hnswMagic    = "WXH1"

	// defaultANNMin is the vector count from which BuildANN builds a graph.
	// Below it the parallel exact scan is already fast (100k x 384-d in ~4 ms on
	// 8 cores) and exact, while the build costs minutes at this scale.
	defaultANNMin = 250_000
)

// annMin returns the build threshold (WEBX_ANN_MIN overrides, for tests/tuning).
func annMin() int {
	if v, err := strconv.Atoi(os.Getenv("WEBX_ANN_MIN")); err == nil && v > 0 {
		return v
	}
	return defaultANNMin
}

type cand struct {
	node int32
	sim  float32
}

type hnsw struct {
	vs    *vecStore
	links [][][]uint32 // links[node][level] -> neighbour node ids
	entry int32
	top   int
	pool  sync.Pool // *visited
}

// visited is an epoch-stamped visited set: reset is O(1).
type visited struct {
	mark  []uint32
	epoch uint32
}

func (v *visited) reset(n int) {
	if len(v.mark) < n {
		v.mark = make([]uint32, n)
		v.epoch = 0
	}
	v.epoch++
	if v.epoch == 0 {
		clear(v.mark)
		v.epoch = 1
	}
}

func (v *visited) seen(i int32) bool {
	if v.mark[i] == v.epoch {
		return true
	}
	v.mark[i] = v.epoch
	return false
}

// heap is a binary heap of cand ordered by sim; max=true puts the best on top.
type heap struct {
	a   []cand
	max bool
}

func (h *heap) before(x, y cand) bool {
	if h.max {
		return x.sim > y.sim
	}
	return x.sim < y.sim
}

func (h *heap) push(c cand) {
	h.a = append(h.a, c)
	for i := len(h.a) - 1; i > 0; {
		p := (i - 1) / 2
		if !h.before(h.a[i], h.a[p]) {
			break
		}
		h.a[i], h.a[p] = h.a[p], h.a[i]
		i = p
	}
}

func (h *heap) pop() cand {
	top := h.a[0]
	last := len(h.a) - 1
	h.a[0] = h.a[last]
	h.a = h.a[:last]
	for p := 0; ; {
		l, r, m := 2*p+1, 2*p+2, p
		if l < len(h.a) && h.before(h.a[l], h.a[m]) {
			m = l
		}
		if r < len(h.a) && h.before(h.a[r], h.a[m]) {
			m = r
		}
		if m == p {
			return top
		}
		h.a[p], h.a[m] = h.a[m], h.a[p]
		p = m
	}
}

// simNodes is the exact cosine similarity between two stored vectors.
func (h *hnsw) simNodes(a, b int32) float32 {
	s := h.vs
	return float32(dotI8I8(s.vec(a), s.vec(b))) * s.scales[a] * s.scales[b]
}

// searchLayer is the beam search of one layer: it returns up to ef nearest
// nodes (best first) reachable from the entry points, scoring with sim.
func (h *hnsw) searchLayer(sim func(int32) float32, entries []cand, ef, level int, vis *visited) []cand {
	frontier := &heap{max: true} // best candidate first
	best := &heap{}              // worst kept result on top
	for _, e := range entries {
		vis.seen(e.node)
		frontier.push(e)
		best.push(e)
	}
	for len(frontier.a) > 0 {
		c := frontier.pop()
		if len(best.a) >= ef && c.sim < best.a[0].sim {
			break
		}
		for _, nb := range h.links[c.node][level] {
			if vis.seen(int32(nb)) {
				continue
			}
			s := sim(int32(nb))
			if len(best.a) < ef || s > best.a[0].sim {
				frontier.push(cand{int32(nb), s})
				best.push(cand{int32(nb), s})
				if len(best.a) > ef {
					best.pop()
				}
			}
		}
	}
	out := best.a
	slices.SortFunc(out, func(x, y cand) int {
		switch {
		case x.sim > y.sim:
			return -1
		case x.sim < y.sim:
			return 1
		}
		return int(x.node - y.node)
	})
	return out
}

// selectNeighbors applies the diversity heuristic: keep a candidate only if it
// is closer to base than to every neighbour already kept (cands best-first),
// then top up with the discarded ones so well-connected nodes stay connected.
func (h *hnsw) selectNeighbors(cands []cand, m int) []cand {
	if len(cands) <= m {
		return cands
	}
	kept := make([]cand, 0, m)
	var pruned []cand
	for _, c := range cands {
		if len(kept) >= m {
			break
		}
		ok := true
		for _, k := range kept {
			if h.simNodes(c.node, k.node) > c.sim {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, c)
		} else {
			pruned = append(pruned, c)
		}
	}
	for _, c := range pruned {
		if len(kept) >= m {
			break
		}
		kept = append(kept, c)
	}
	return kept
}

func maxLinks(level int) int {
	if level == 0 {
		return hnswM0
	}
	return hnswM
}

// buildHNSW constructs the graph over every row of vs. Deterministic: the
// level generator is seeded, and insertion order is row order.
func buildHNSW(ctx context.Context, vs *vecStore) (*hnsw, error) {
	n := vs.n
	h := &hnsw{vs: vs, links: make([][][]uint32, n), entry: -1}
	rng := rand.New(rand.NewPCG(0x77656278, 0x686e7377))
	mL := 1 / math.Log(hnswM)
	vis := &visited{}
	for node := range int32(n) {
		if node&0xff == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		level := min(int(-math.Log(1-rng.Float64())*mL), hnswMaxLevel)
		h.links[node] = make([][]uint32, level+1)
		if h.entry < 0 {
			h.entry, h.top = node, level
			continue
		}
		sim := func(o int32) float32 { return h.simNodes(node, o) }
		ep := []cand{{h.entry, sim(h.entry)}}
		for l := h.top; l > level; l-- {
			vis.reset(n)
			ep = h.searchLayer(sim, ep[:1], 1, l, vis)
		}
		for l := min(level, h.top); l >= 0; l-- {
			vis.reset(n)
			found := h.searchLayer(sim, ep, hnswEfBuild, l, vis)
			nbrs := h.selectNeighbors(found, maxLinks(l))
			for _, nb := range nbrs {
				h.links[node][l] = append(h.links[node][l], uint32(nb.node))
				h.connect(nb.node, node, l)
			}
			ep = found
		}
		if level > h.top {
			h.entry, h.top = node, level
		}
	}
	return h, nil
}

// connect adds the back-link from -> to at level, re-selecting from's
// neighbours with the heuristic when it overflows.
func (h *hnsw) connect(from, to int32, level int) {
	ls := append(h.links[from][level], uint32(to))
	if len(ls) <= maxLinks(level) {
		h.links[from][level] = ls
		return
	}
	cs := make([]cand, len(ls))
	for i, nb := range ls {
		cs[i] = cand{int32(nb), h.simNodes(from, int32(nb))}
	}
	slices.SortFunc(cs, func(x, y cand) int {
		switch {
		case x.sim > y.sim:
			return -1
		case x.sim < y.sim:
			return 1
		}
		return int(x.node - y.node)
	})
	sel := h.selectNeighbors(cs, maxLinks(level))
	out := ls[:0]
	for _, c := range sel {
		out = append(out, uint32(c.node))
	}
	h.links[from][level] = out
}

// search returns the k approximately most similar rows to q (unit-length).
func (h *hnsw) search(q []float32, k, ef int) []scored {
	vs := h.vs
	if vs.n == 0 || h.entry < 0 || len(q) != vs.dim {
		return nil
	}
	vis, _ := h.pool.Get().(*visited)
	if vis == nil {
		vis = &visited{}
	}
	defer h.pool.Put(vis)
	sim := func(o int32) float32 { return vs.scales[o] * dotF32I8(q, vs.vec(o)) }
	ep := []cand{{h.entry, sim(h.entry)}}
	for l := h.top; l > 0; l-- {
		vis.reset(vs.n)
		ep = h.searchLayer(sim, ep[:1], 1, l, vis)
	}
	vis.reset(vs.n)
	found := h.searchLayer(sim, ep, max(ef, k), 0, vis)
	out := make([]scored, 0, min(k, len(found)))
	for _, c := range found[:min(k, len(found))] {
		out = append(out, scored{c.node, c.sim})
	}
	return out
}

// ─── persistence ────────────────────────────────────────────────────────────

func (h *hnsw) marshal() []byte {
	var b bytes.Buffer
	b.WriteString(hnswMagic)
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	w(uint32(h.vs.n))
	w(uint32(h.vs.dim))
	w(h.entry)
	w(uint8(h.top))
	for _, lv := range h.links {
		w(uint8(len(lv) - 1))
		for _, ls := range lv {
			w(uint16(len(ls)))
			w(ls)
		}
	}
	return b.Bytes()
}

var errBadGraph = errors.New("corrupt ann graph")

func unmarshalHNSW(data []byte, vs *vecStore) (*hnsw, error) {
	if len(data) < 17 || string(data[:4]) != hnswMagic {
		return nil, errBadGraph
	}
	r := bytes.NewReader(data[4:])
	var n, dim uint32
	var entry int32
	var top uint8
	for _, p := range []any{&n, &dim, &entry, &top} {
		if err := binary.Read(r, binary.LittleEndian, p); err != nil {
			return nil, errBadGraph
		}
	}
	if int(n) != vs.n || int(dim) != vs.dim || entry < 0 || int(entry) >= vs.n {
		return nil, errBadGraph
	}
	h := &hnsw{vs: vs, links: make([][][]uint32, n), entry: entry, top: int(top)}
	for i := range h.links {
		lvl, err := r.ReadByte()
		if err != nil || lvl > hnswMaxLevel {
			return nil, errBadGraph
		}
		h.links[i] = make([][]uint32, int(lvl)+1)
		for l := range h.links[i] {
			var cnt uint16
			if err := binary.Read(r, binary.LittleEndian, &cnt); err != nil || int(cnt) > hnswM0*2 {
				return nil, errBadGraph
			}
			ls := make([]uint32, cnt)
			if err := binary.Read(r, binary.LittleEndian, ls); err != nil {
				return nil, errBadGraph
			}
			for _, nb := range ls {
				if int(nb) >= vs.n {
					return nil, errBadGraph
				}
			}
			h.links[i][l] = ls
		}
	}
	return h, nil
}

// BuildANN builds and persists the HNSW graph for the current embeddings.
// It is a no-op (and clears any stale graph) below the build threshold.
// Safe to call repeatedly; call it once after a bulk indexing job.
func (i *Index) BuildANN(ctx context.Context) error {
	gen, err := i.embGen(ctx)
	if err != nil {
		return err
	}
	vs, err := loadVecStore(ctx, i.db, gen)
	if err != nil {
		return err
	}
	if vs.n < annMin() {
		_, err := i.db.ExecContext(ctx, `DELETE FROM ann`)
		return err
	}
	g, err := buildHNSW(ctx, vs)
	if err != nil {
		return err
	}
	_, err = i.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO ann(id, gen, n, graph) VALUES (1, ?, ?, ?)`, gen, vs.n, g.marshal())
	if err != nil {
		return fmt.Errorf("persist ann: %w", err)
	}
	vs.ann = g
	i.vsMu.Lock()
	i.vs.Store(vs)
	i.vsMu.Unlock()
	return nil
}

// loadANN returns the persisted graph if it matches vs, else nil (exact scan).
func (i *Index) loadANN(ctx context.Context, vs *vecStore) *hnsw {
	if vs.n == 0 {
		return nil
	}
	var gen int64
	var n int
	var blob []byte
	err := i.db.QueryRowContext(ctx, `SELECT gen, n, graph FROM ann WHERE id = 1`).Scan(&gen, &n, &blob)
	if err == sql.ErrNoRows || err != nil || gen != vs.gen || n != vs.n {
		return nil
	}
	g, err := unmarshalHNSW(blob, vs)
	if err != nil {
		return nil
	}
	return g
}
