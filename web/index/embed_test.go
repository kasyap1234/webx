package index

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// embedStub is an OpenAI-compatible /embeddings stub that counts requests
// and inputs, and can be told to fail.
type embedStub struct {
	srv      *httptest.Server
	requests atomic.Int32
	inputs   atomic.Int32
	maxBatch atomic.Int32
	failNext atomic.Int32 // number of upcoming requests to answer with failCode
	failCode atomic.Int32
}

func newEmbedStub(t *testing.T) *embedStub {
	t.Helper()
	s := &embedStub{}
	s.failCode.Store(500)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		if s.failNext.Load() > 0 {
			s.failNext.Add(-1)
			http.Error(w, "boom", int(s.failCode.Load()))
			return
		}
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", 400)
			return
		}
		var arr []string
		if err := json.Unmarshal(req.Input, &arr); err != nil {
			arr = []string{"single"}
		}
		s.inputs.Add(int32(len(arr)))
		for {
			m := s.maxBatch.Load()
			if int32(len(arr)) <= m || s.maxBatch.CompareAndSwap(m, int32(len(arr))) {
				break
			}
		}
		data := make([]map[string]any, len(arr))
		for i, text := range arr {
			// Texts mentioning "widget" point one way, everything else another,
			// so semantic ranking is meaningful.
			v := []float32{0, 1, 0, 1}
			if strings.Contains(strings.ToLower(text), "widget") {
				v = []float32{1, 0.2, 0, 0}
			}
			data[i] = map[string]any{"embedding": v, "index": i}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func useEmbedStub(t *testing.T, s *embedStub) {
	t.Helper()
	testconf.Update(t, Configure, func(c *Settings) { c.EmbedModel, c.EmbedBase = "test-embed", s.srv.URL })
	t.Cleanup(func(old, oldQ time.Duration) func() {
		return func() { embedBackoffBase, queueBackoffBase = old, oldQ }
	}(embedBackoffBase, queueBackoffBase))
	embedBackoffBase = time.Millisecond
	queueBackoffBase = time.Millisecond
}

func openTemp(t *testing.T) *Index {
	t.Helper()
	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

func count(t *testing.T, idx *Index, q string, args ...any) int {
	t.Helper()
	var n int
	if err := idx.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const guideBody = "# Guide\n\nFirst section about widgets and their care.\n\n## Install\n\nSteps to install on linux with apt.\n\n## Usage\n\nHow to run the widget daily."

func TestChunkEmbedEndToEnd(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)

	if err := idx.Put(ctx, Page{URL: "https://ex.com/guide", Title: "Guide", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	n := count(t, idx, `SELECT count(*) FROM embeddings`)
	if n == 0 || count(t, idx, `SELECT count(*) FROM chunks`) != n {
		t.Fatalf("chunks/embeddings out of step (%d vectors)", n)
	}
	hits, err := idx.QuerySemantic(ctx, "widget care", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].URL != "https://ex.com/guide" || hits[0].Snippet == "" {
		t.Fatalf("semantic hits = %+v", hits)
	}
	// Re-Put identical content: nothing is re-embedded, counts are stable.
	if err := idx.Put(ctx, Page{URL: "https://ex.com/guide", Title: "Guide", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if n2 := count(t, idx, `SELECT count(*) FROM embeddings`); n2 != n {
		t.Fatalf("re-index changed vec count %d -> %d", n, n2)
	}
}

// Vectors are stored normalized and int8-quantized: decoding one must give a
// unit-length vector to within quantization error.
func TestStoredVectorsAreNormalizedInt8(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)
	if err := idx.Put(ctx, Page{URL: "https://ex.com/a", Title: "A", Body: "widget body"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	vs, err := idx.vectors(ctx)
	if err != nil || vs.n == 0 || vs.dim != 4 {
		t.Fatalf("vectors: %+v %v", vs, err)
	}
	var ss float64
	for _, c := range vs.vec(0) {
		f := float64(vs.scales[0]) * float64(c)
		ss += f * f
	}
	if ss < 0.99 || ss > 1.01 {
		t.Fatalf("stored vector norm² = %v, want ≈1", ss)
	}
}

func TestEmbedBatchesAcrossDocuments(t *testing.T) {
	stub := newEmbedStub(t)
	useEmbedStub(t, stub)
	ctx := context.Background()
	idx := openTemp(t)

	const docs = 24
	var wg sync.WaitGroup
	for i := range docs {
		wg.Go(func() {
			if err := idx.Put(ctx, Page{URL: fmt.Sprintf("https://ex.com/%d", i), Title: "T", Body: fmt.Sprintf("body %d about widgets", i)}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(t, idx, `SELECT count(DISTINCT doc_id) FROM embeddings`); got != docs {
		t.Fatalf("embedded %d/%d docs", got, docs)
	}
	if int(stub.requests.Load()) >= int(stub.inputs.Load()) {
		t.Fatalf("no batching: %d requests for %d inputs", stub.requests.Load(), stub.inputs.Load())
	}
	if stub.maxBatch.Load() < 2 {
		t.Fatalf("largest batch was %d inputs", stub.maxBatch.Load())
	}
}

// A transient 5xx is retried inside the call with backoff and succeeds.
func TestEmbedTransientErrorRetried(t *testing.T) {
	stub := newEmbedStub(t)
	useEmbedStub(t, stub)
	stub.failNext.Store(2)
	e := newEmbedder()
	vecs, err := e.embedBatch(context.Background(), []string{"a", "b"})
	if err != nil || len(vecs) != 2 {
		t.Fatalf("vecs=%v err=%v", vecs, err)
	}
	if stub.requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3 (2 failures + success)", stub.requests.Load())
	}
	// A 4xx other than 429 is permanent: no retry storm.
	stub.requests.Store(0)
	stub.failCode.Store(401)
	stub.failNext.Store(10)
	if _, err := e.embedBatch(context.Background(), []string{"a"}); err == nil || stub.requests.Load() != 1 {
		t.Fatalf("permanent error retried: err=%v requests=%d", err, stub.requests.Load())
	}
}

// Failed embeds are recorded (not silently missing), visible via
// EmbedStatus, and succeed once the endpoint recovers.
func TestFailedEmbedsRecordedAndRetried(t *testing.T) {
	stub := newEmbedStub(t)
	useEmbedStub(t, stub)
	stub.failCode.Store(503)
	stub.failNext.Store(1000)
	ctx := context.Background()
	idx := openTemp(t)

	if err := idx.Put(ctx, Page{URL: "https://ex.com/a", Title: "A", Body: "widget body"}); err != nil {
		t.Fatalf("Put must succeed even when embedding is down: %v", err)
	}
	if err := idx.Flush(ctx); err == nil {
		t.Fatal("Flush should report the backlog")
	}
	st, err := idx.EmbedStatus(ctx)
	if err != nil || st.Failed != 1 || !strings.Contains(st.LastError, "503") {
		t.Fatalf("status = %+v err=%v", st, err)
	}
	// The page itself is searchable regardless.
	if hits, _ := idx.Query(ctx, "widget", 5); len(hits) != 1 {
		t.Fatal("lexical search must work while embeddings are down")
	}

	stub.failNext.Store(0) // endpoint recovers
	if err := idx.Flush(ctx); err != nil {
		t.Fatalf("retry after recovery: %v", err)
	}
	st, _ = idx.EmbedStatus(ctx)
	if st.Pending+st.Failed != 0 || count(t, idx, `SELECT count(*) FROM embeddings`) == 0 {
		t.Fatalf("not recovered: %+v", st)
	}
}

// Failed docs left in embed_queue are picked up by a later process.
func TestEmbedQueueSurvivesReopen(t *testing.T) {
	stub := newEmbedStub(t)
	useEmbedStub(t, stub)
	stub.failCode.Store(503)
	stub.failNext.Store(1000)
	path := filepath.Join(t.TempDir(), "idx.db")
	ctx := context.Background()

	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	idx.Put(ctx, Page{URL: "https://ex.com/a", Title: "A", Body: "widget body"})
	idx.Close() // grace flush fails; row stays queued

	stub.failNext.Store(0)
	idx2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if err := idx2.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx2, `SELECT count(*) FROM embeddings`) == 0 {
		t.Fatal("queued doc never embedded after reopen")
	}
}

// An embedder configured after the corpus was built backfills on Flush.
func TestFlushBackfillsUnembeddedDocs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idx.db")
	ctx := context.Background()
	idx, err := Open(path) // no embedder yet
	if err != nil {
		t.Fatal(err)
	}
	idx.Put(ctx, Page{URL: "https://ex.com/a", Title: "A", Body: "widget body"})
	idx.Close()

	useEmbedStub(t, newEmbedStub(t))
	idx2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if err := idx2.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx2, `SELECT count(*) FROM embeddings`) == 0 {
		t.Fatal("backfill did not embed existing doc")
	}
}

// The corpus records its embed model; querying with another must fail loudly.
func TestModelStampMismatch(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	testconf.Update(t, Configure, func(s *Settings) { s.EmbedModel = "model-a" })
	path := filepath.Join(t.TempDir(), "idx.db")
	ctx := context.Background()

	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Put(ctx, Page{URL: "https://ex.com/a", Title: "A", Body: "alpha body text"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	idx.Close()

	testconf.Update(t, Configure, func(s *Settings) { s.EmbedModel = "model-b" })
	idx2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if _, err := idx2.QuerySemantic(ctx, "alpha", 5); err == nil {
		t.Fatal("model mismatch should fail, not score garbage")
	}
}

func TestPageModeStillWorks(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	testconf.Update(t, Configure, func(s *Settings) { s.PageEmbed = true })
	ctx := context.Background()
	idx := openTemp(t)
	if err := idx.Put(ctx, Page{URL: "https://ex.com/p", Title: "T", Body: "body text"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var n, seq int
	if err := idx.db.QueryRow(`SELECT count(*), max(seq) FROM embeddings`).Scan(&n, &seq); err != nil {
		t.Fatal(err)
	}
	if n != 1 || seq != 0 {
		t.Fatalf("page mode should store exactly one seq=0 vector, got n=%d seq=%d", n, seq)
	}
}

func TestCosine(t *testing.T) {
	if c := cosine([]float32{1, 0}, []float32{1, 0}); c != 1.0 {
		t.Fatalf("identical cosine = %v", c)
	}
	if c := cosine([]float32{1, 0}, []float32{0, 1}); c != 0.0 {
		t.Fatalf("orthogonal cosine = %v", c)
	}
	if c := cosine([]float32{1, 1}, []float32{1, 1}); c < 0.99 {
		t.Fatalf("same-dir cosine = %v", c)
	}
}

func TestEmbedFlushWithoutEmbedderIsNoop(t *testing.T) {
	idx := openTemp(t)
	if err := idx.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
}
