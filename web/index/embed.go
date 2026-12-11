package index

// embed.go — the OpenAI-compatible /v1/embeddings client plus the corpus
// metadata that guards against mixing vector spaces. The optional semantic
// layer over the FTS5 corpus turns on when WEBX_EMBED_MODEL is set (with
// WEBX_EMBED_BASE defaulting to Ollama's OpenAI-compatible endpoint). The
// pipeline lives in embedq.go (async, batched, retried), the vector math in
// vec.go and the ANN graph in hnsw.go; no C extension is involved.
//
// Two granularities, selected by WEBX_INDEX_EMBED:
//
//	chunk (default) — one vector per markdown chunk (~350 tokens), so a
//	  buried paragraph on a long page can still win the query. Per-URL
//	  score is the best chunk's cosine; the chunk's own text is stored so
//	  hits can surface the matching passage, not just the page.
//	page — one vector per page, kept for cheap re-embedding and small corpora.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

// embedder is an OpenAI-compatible /v1/embeddings client — Ollama
// (nomic-embed-text), OpenAI, vLLM, etc. all speak this shape.
type embedder struct {
	base  string // e.g. http://localhost:11434/v1
	key   string // optional bearer
	model string
	hc    *http.Client
}

// newEmbedder builds the embedder from Settings; nil when no model is set.
func newEmbedder() *embedder {
	s := current()
	model := s.EmbedModel
	if model == "" {
		return nil
	}
	base := s.EmbedBase
	if base == "" {
		base = "http://localhost:11434/v1" // Ollama's OpenAI-compat surface
	}
	return &embedder{
		base: strings.TrimSuffix(base, "/"), key: s.EmbedKey,
		model: model, hc: &http.Client{Timeout: 30 * time.Second},
	}
}

// SemanticEnabled reports whether embedding is configured.
func SemanticEnabled() bool { return newEmbedder() != nil }

// Embedder exposes the configured embedder as a plain func — fetch's focused
// crawler takes it without importing this package (index → fetch already).
// Nil when semantic search is off.
func Embedder() func(context.Context, string) ([]float32, error) {
	e := newEmbedder()
	if e == nil {
		return nil
	}
	return e.embed
}

// EmbedBatch exposes the batch endpoint — search rerank embeds the
// query plus every candidate in one round-trip. Nil when semantic search is off.
func EmbedBatch() func(context.Context, []string) ([][]float32, error) {
	e := newEmbedder()
	if e == nil {
		return nil
	}
	return e.embedBatch
}

// Cosine exposes the similarity metric for out-of-package reranking.
func Cosine(a, b []float32) float64 { return cosine(a, b) }

func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// statusError is a non-200 embeddings response.
type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string { return fmt.Sprintf("embed: status %d: %s", e.code, e.body) }

// transient reports whether retrying the same request can plausibly succeed:
// network errors, 408/425/429 and 5xx. Other 4xx are the caller's fault.
func transient(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code == 408 || se.code == 425 || se.code == 429 || se.code >= 500
	}
	// Network-level failures (refused, reset, client timeout) are worth a retry;
	// a cancelled caller context is not (embedBatch also checks ctx.Err()).
	return !errors.Is(err, context.Canceled)
}

// Retry tuning (vars so tests can run fast).
var (
	embedRetries     = 3
	embedBackoffBase = 300 * time.Millisecond
)

func (e *embedder) embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.embedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// embedBatch sends one request for many inputs — the OpenAI embeddings
// shape takes input as a string array, so many chunks ride a single HTTP
// round-trip instead of N. Transient failures retry with exponential backoff
// and jitter; an endpoint that rejects batching (400/404/422 on a multi-input
// call) degrades to per-text calls.
func (e *embedder) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	var lastErr error
	for attempt := range embedRetries {
		if attempt > 0 {
			d := embedBackoffBase << (attempt - 1)
			d += time.Duration(rand.Int64N(int64(d/2) + 1))
			if !sleep(ctx, d) {
				return nil, ctx.Err()
			}
		}
		vecs, err := e.embedOnce(ctx, texts)
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		var se *statusError
		if errors.As(err, &se) && len(texts) > 1 && (se.code == 400 || se.code == 404 || se.code == 422) {
			return e.embedEach(ctx, texts)
		}
		if ctx.Err() != nil || !transient(err) {
			break
		}
	}
	return nil, lastErr
}

func (e *embedder) embedEach(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		vecs, err := e.embedOnce(ctx, []string{t})
		if err != nil {
			return nil, err
		}
		out[i] = vecs[0]
	}
	return out, nil
}

func (e *embedder) embedOnce(ctx context.Context, texts []string) ([][]float32, error) {
	payload, _ := json.Marshal(map[string]any{"model": e.model, "input": texts})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &statusError{resp.StatusCode, TruncateUTF8(string(body), 200)}
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Data) == 0 {
		return nil, fmt.Errorf("embed: bad response")
	}
	// Responses may come back unordered — place each by its index.
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index >= 0 && d.Index < len(vecs) {
			vecs[d.Index] = d.Embedding
		}
	}
	for i, v := range vecs {
		if len(v) == 0 {
			return nil, fmt.Errorf("embed: response missing vector %d of %d", i, len(texts))
		}
	}
	return vecs, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// stampModel records the model the corpus was embedded with — the query
// path refuses to cosine-rank vectors from a different model.
func (i *Index) stampModel(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) {
	mode := "page"
	if chunkMode() {
		mode = "chunk"
	}
	for k, v := range map[string]string{"embed_model": i.emb.model, "embed_mode": mode} {
		_, _ = exec.ExecContext(ctx,
			`INSERT INTO meta(key,value) VALUES(?, ?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
	}
}

// checkModel verifies the configured embedder matches the corpus'
// recorded model — mismatches mean every semantic score is noise, so we
// fail loudly with the fix instead of returning plausible-looking junk.
func (i *Index) checkModel(ctx context.Context) error {
	var stored string
	err := i.db.QueryRowContext(ctx,
		`SELECT value FROM meta WHERE key='embed_model'`).Scan(&stored)
	if err == sql.ErrNoRows {
		return nil // corpus predates stamping — nothing to check against
	}
	if err != nil {
		return err
	}
	if stored != "" && stored != i.emb.model {
		return fmt.Errorf("index embedded with %q but WEBX_EMBED_MODEL=%q — re-index or set the env to %q",
			stored, i.emb.model, stored)
	}
	return nil
}

// chunkMode reports the embedding granularity — "chunk" is default;
// Settings.PageEmbed keeps the old one-vector-per-page behavior.
func chunkMode() bool {
	return !current().PageEmbed
}
