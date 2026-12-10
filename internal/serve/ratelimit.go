package serve

// ratelimit.go — per-client request limiting: token buckets, concurrency
// caps, and trusted-proxy aware client IP resolution.

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kasyap1234/webx/internal/store"
)

// ── trusted proxies ──────────────────────────────────────────────────────

// proxyTrust is the set of peers allowed to assert X-Forwarded-For
// (WEBX_TRUSTED_PROXIES: comma-separated CIDRs or bare IPs). Empty trusts
// no one, so a spoofed header can never choose its own rate-limit bucket.
type proxyTrust []netip.Prefix

func parseProxyTrust(csv string) proxyTrust {
	var out proxyTrust
	for _, item := range splitCSV(csv) {
		if p, err := netip.ParsePrefix(item); err == nil {
			out = append(out, p)
		} else if a, err := netip.ParseAddr(item); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out
}

func (t proxyTrust) trusts(a netip.Addr) bool {
	for _, p := range t {
		if p.Contains(a.Unmap()) {
			return true
		}
	}
	return false
}

// clientIP returns the caller's address. X-Forwarded-For is honoured only
// when the TCP peer is a trusted proxy, and is walked right-to-left to the
// first address that is not itself a trusted proxy.
func (t proxyTrust) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !t.trusts(peer) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		a, err := netip.ParseAddr(hop)
		if err != nil {
			return host // malformed chain — distrust it entirely
		}
		if !t.trusts(a) || i == 0 {
			return hop
		}
	}
	return host
}

// ── token bucket ─────────────────────────────────────────────────────────

// rateRPM reads WEBX_RATE_RPM; 0 → 240 (a generous single-tenant default —
// the knob exists so deploys can tighten it, not to throttle dev work).
func rateRPM() int {
	if n := envInt("WEBX_RATE_RPM", 0); n > 0 {
		return n
	}
	return 240
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

// rateLimiter is a per-key token bucket — one refill of `perMin` tokens per
// minute. Buckets for quiet IPs are reaped lazily on each request sweep.
type rateLimiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*bucket
	lastGC  time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(perMin int) *rateLimiter {
	return &rateLimiter{perMin: float64(perMin), buckets: map[string]*bucket{}}
}

// allow takes one token for key at rate rpm (0 → the limiter's default).
// Per-key RPM overrides live on the same bucket map, keyed "key:<id>".
func (rl *rateLimiter) allow(key string, rpm int) bool {
	perMin := rl.perMin
	if rpm > 0 {
		perMin = float64(rpm)
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	b := rl.buckets[key]
	if b == nil {
		b = &bucket{tokens: perMin, last: now}
		rl.buckets[key] = b
	}
	b.tokens += float64(now.Sub(b.last)) / float64(time.Minute) * perMin
	if b.tokens > perMin {
		b.tokens = perMin
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	// sweep idle buckets hourly so a long-lived server doesn't grow the map
	if now.Sub(rl.lastGC) > time.Hour {
		rl.lastGC = now
		for k, v := range rl.buckets {
			if now.Sub(v.last) > time.Hour {
				delete(rl.buckets, k)
			}
		}
	}
	return true
}

// ── concurrency ──────────────────────────────────────────────────────────

// concLimits bounds in-flight requests — globally via WEBX_MAX_CONCURRENCY
// and per-key via key.Concurrency. The per-key limit is read from the key
// on every acquire, so a PATCH takes effect immediately.
type concLimits struct {
	global   chan struct{}
	mu       sync.Mutex
	inflight map[string]int
}

func newConcLimits() *concLimits {
	c := &concLimits{inflight: map[string]int{}}
	if n := envInt("WEBX_MAX_CONCURRENCY", 0); n > 0 {
		c.global = make(chan struct{}, n)
	}
	return c
}

// acquire takes a global + per-key slot; the returned func releases both.
func (c *concLimits) acquire(k *store.APIKey) (func(), bool) {
	if c.global != nil {
		select {
		case c.global <- struct{}{}:
		default:
			return func() {}, false
		}
	}
	releaseGlobal := func() {
		if c.global != nil {
			<-c.global
		}
	}
	if k == nil || k.Concurrency <= 0 {
		return releaseGlobal, true
	}
	c.mu.Lock()
	if c.inflight[k.ID] >= k.Concurrency {
		c.mu.Unlock()
		releaseGlobal()
		return func() {}, false
	}
	c.inflight[k.ID]++
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		if c.inflight[k.ID]--; c.inflight[k.ID] <= 0 {
			delete(c.inflight, k.ID)
		}
		c.mu.Unlock()
		releaseGlobal()
	}, true
}
