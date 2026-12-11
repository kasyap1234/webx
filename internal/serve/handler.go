package serve

// handler.go — the tenancy chain wrapped around the mux: request-id → panic
// guard → CORS → body cap → gzip → auth → monthly quota → rate limit →
// concurrency cap → mux → metrics + metering + audit. /health, /ready and
// /version stay open for probes (and /metrics when WEBX_METRICS_PUBLIC=1).

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/store"
)

// Handler returns the full request chain around the mux.
func (s *Server) Handler() http.Handler {
	g := &gate{
		s: s, rl: newRateLimiter(s.opts.RateRPM), cors: newCORS(s.opts.CORSOrigins),
		open: map[string]bool{"/health": true, "/ready": true, "/version": true},
	}
	if s.opts.MetricsPublic {
		g.open["/metrics"] = true
	}
	return g
}

type gate struct {
	s    *Server
	rl   *rateLimiter
	cors *corsConfig
	open map[string]bool
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqID := newRequestID(r)
	w.Header().Set("X-Request-Id", reqID)
	r = r.WithContext(context.WithValue(r.Context(), reqIDKey, reqID))
	g.s.recoverGuard(w, r, func() { g.handle(w, r) })
}

func (g *gate) handle(w http.ResponseWriter, r *http.Request) {
	s := g.s
	if g.cors != nil && !g.cors.handle(w, r) {
		return // preflight answered
	}
	if g.open[r.URL.Path] {
		s.Mux.ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	}
	if wantGzip(r) {
		gzw := &gzipResponseWriter{ResponseWriter: w}
		defer gzw.Close()
		w = gzw
	}

	// auth — open when nothing is configured, else env-key or table key
	key, ok := s.auth.resolve(r.Context(), r)
	if !ok && s.auth.required(r.Context()) {
		writeErr(w, http.StatusUnauthorized, "missing/invalid Authorization: Bearer key")
		return
	}
	meter := &requestMeter{}
	ctx := context.WithValue(r.Context(), meterCtxKey{}, meter)
	if key != nil {
		ctx = context.WithValue(ctx, ctxKey{}, key)
	}
	r = r.WithContext(ctx)

	if !g.withinQuota(w, r, key) || !g.withinRate(w, r, key) {
		return
	}
	release, ok := s.conc.acquire(key)
	if !ok {
		w.Header().Set("Retry-After", "2")
		writeCoded(w, http.StatusTooManyRequests, "concurrency_limit", "concurrency limit reached — retry shortly")
		return
	}
	defer release()

	start := time.Now()
	cw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	s.Mux.ServeHTTP(cw, r) // sets r.Pattern to the matched route
	g.record(r, key, cw.status, time.Since(start).Milliseconds(), meter)
}

// writeCoded is writeErr with a stable machine-readable code.
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"success":false,"code":%q,"error":%q}`+"\n", code, msg)
}

// withinQuota enforces the monthly cap — the paid-tier lever; over-limit is
// a 402 like the payment gates we detect on other hosts. The env key is
// exempt.
func (g *gate) withinQuota(w http.ResponseWriter, r *http.Request, key *store.APIKey) bool {
	s := g.s
	if key == nil || key.ID == envKeyID || key.MonthlyUnits <= 0 || s.ledger == nil {
		return true
	}
	if used, err := s.ledger.MonthUnits(r.Context(), key.ID); err == nil && used >= key.MonthlyUnits {
		writeCoded(w, http.StatusPaymentRequired, "quota_exceeded",
			fmt.Sprintf("monthly quota %d units used", key.MonthlyUnits))
		return false
	}
	return true
}

// withinRate applies the key's RPM (or the global default per client IP).
// Keyed limits are shared across replicas when the store supports it
// (approximate: one-minute windows, see RateCheck), falling back to the local
// bucket if the store is unreachable.
func (g *gate) withinRate(w http.ResponseWriter, r *http.Request, key *store.APIKey) bool {
	s := g.s
	var allowed bool
	switch {
	case key == nil:
		allowed = g.rl.allow(s.proxies.clientIP(r), 0)
	case key.RPM > 0 && s.store != nil:
		bucket := "key:" + key.ID
		ok, err := s.store.RateCheck(r.Context(), bucket, key.RPM, 60)
		allowed = ok
		if err != nil {
			allowed = g.rl.allow(bucket, key.RPM)
		}
	default:
		allowed = g.rl.allow("key:"+key.ID, key.RPM)
	}
	if !allowed {
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusTooManyRequests, "rate limit exceeded")
	}
	return allowed
}

// record publishes the finished request to metrics, the usage ledger and the
// audit trail, all labelled by route pattern — never the raw path.
func (g *gate) record(r *http.Request, key *store.APIKey, status int, ms int64, meter *requestMeter) {
	s := g.s
	route := routeLabel(r)
	serverMetrics.observe(route, ms, status)
	if s.ledger == nil {
		return
	}
	keyID := anonKey
	if key != nil {
		keyID = key.ID
	}
	units := meterUnits(route, status)
	if meter.skip.Load() {
		units = 0 // async submit: the job runner meters per unit of work
	}
	s.ledger.Usage(keyID, route, units, ms)
	if s.license.Allows(license.FeatAudit) {
		s.ledger.Audit(store.AuditEvent{
			KeyID: keyID, Method: r.Method, Path: r.URL.Path, Status: status, Ms: ms,
		})
	}
}
