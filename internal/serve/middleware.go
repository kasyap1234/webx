package serve

// middleware.go — cross-cutting HTTP concerns kept out of the handlers:
// request IDs, panic recovery, body size caps, CORS, gzip and status
// capture. All of it wraps the mux in Server.Handler so every route —
// including Firecrawl compat — gets the same treatment.

import (
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
)

// maxRequestBody caps JSON bodies. The largest legit payload is a batch
// (≤200 urls) or inline cookies — single-digit MB tops. Anything bigger is
// a bug or a DoS; MaxBytesReader turns it into a decode error the
// handlers already report as 400.
const maxRequestBody = 4 << 20 // 4 MiB

// reqIDCKey carries the request id through context — distinct name from
// billing.go's ctxKey so the two context slots never collide.
type reqIDCKey struct{}

var reqIDKey reqIDCKey

// RequestID returns the id assigned to this request's context ("" if none).
func RequestID(r *http.Request) string {
	if v, ok := r.Context().Value(reqIDKey).(string); ok {
		return v
	}
	return ""
}

// newRequestID honors an inbound X-Request-Id (bounded length, printable)
// so calls can be correlated through an agent's logs; else mint one.
func newRequestID(r *http.Request) string {
	if in := r.Header.Get("X-Request-Id"); in != "" && len(in) <= 64 && strings.IndexFunc(in, func(r rune) bool {
		return r < 0x20 || r > 0x7e
	}) == -1 {
		return in
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "req_" + hex.EncodeToString(b)
}

// ── CORS ────────────────────────────────────────────────────────────────

// corsConfig parses WEBX_CORS_ORIGINS — comma-separated origins or "*".
// Empty (default) = CORS off: an API for agents/CLIs shouldn't answer
// browser cross-origin calls unless the operator opts in.
type corsConfig struct {
	any     bool
	origins map[string]bool
}

func corsFromEnv() *corsConfig {
	v := os.Getenv("WEBX_CORS_ORIGINS")
	if v == "" {
		return nil
	}
	c := &corsConfig{origins: map[string]bool{}}
	for _, o := range strings.Split(v, ",") {
		o = strings.TrimSpace(o)
		if o == "*" {
			c.any = true
		} else if o != "" {
			c.origins[o] = true
		}
	}
	return c
}

// handle applies CORS headers; returns false when a preflight was answered.
func (c *corsConfig) handle(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser request — nothing to do
	}
	if !c.any && !c.origins[origin] {
		// Disallowed origin: still serve the request (curl doesn't care)
		// but emit no ACAO so browsers block it.
	} else if c.any {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	} else {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		if c.any || c.origins[origin] {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-Id")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	return true
}

// ── gzip ────────────────────────────────────────────────────────────────

var gzipPool = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

// gzipResponseWriter compresses responses when the client accepts gzip. The
// decision is made at WriteHeader time from the response itself: bodiless
// statuses, already-encoded payloads and text/event-stream pass through
// untouched (buffering would delay events). Flush forwards through the
// compressor so streaming handlers keep working.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	started bool
}

func wantGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.started {
		return
	}
	g.started = true
	h := g.Header()
	compress := code != http.StatusNoContent && code != http.StatusNotModified &&
		h.Get("Content-Encoding") == "" &&
		!strings.HasPrefix(h.Get("Content-Type"), "text/event-stream")
	if compress {
		g.gz = gzipPool.Get().(*gzip.Writer)
		g.gz.Reset(g.ResponseWriter)
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		h.Del("Content-Length")
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.started {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz == nil {
		return g.ResponseWriter.Write(b)
	}
	return g.gz.Write(b)
}

func (g *gzipResponseWriter) Flush() {
	if !g.started {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// Close finishes the gzip stream and recycles the compressor.
func (g *gzipResponseWriter) Close() {
	if g.gz != nil {
		_ = g.gz.Close()
		gzipPool.Put(g.gz)
		g.gz = nil
	}
}

// ── wrappers ────────────────────────────────────────────────────────────

// statusWriter captures the response code for metering/audit.
// Flush/Unwrap forward to the underlying writer so SSE (and anything else
// streaming through ResponseController) keeps working through the wrap.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverGuard turns a handler panic into a controlled 500 carrying the
// request id — one bad page must never take the server down.
func (s *Server) recoverGuard(w http.ResponseWriter, r *http.Request, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("webx handler panic",
				"req", RequestID(r), "path", r.URL.Path, "panic", rec)
			writeErr(w, http.StatusInternalServerError, "internal error ("+RequestID(r)+")")
		}
	}()
	fn()
}
