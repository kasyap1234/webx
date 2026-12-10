package serve

// ssrf.go — server-side facade over web/netguard. The policy (private-range
// blocking, allow/deny lists, fail-closed DNS) lives in netguard so the
// fetch dialer, redirect handling and the HTTP handlers all enforce the same
// rules; this file keeps the handler-facing names stable.
//
// Env: WEBX_BLOCK_PRIVATE (default on), WEBX_ALLOW_DOMAINS, WEBX_DENY_DOMAINS.

import (
	"context"

	"github.com/kasyap1234/webx/web/netguard"
)

// TargetGuard decides whether an outbound fetch URL is permitted.
type TargetGuard struct {
	policy *netguard.Policy
}

// NewTargetGuard builds the guard around p (nil = unguarded).
func NewTargetGuard(p *netguard.Policy) *TargetGuard {
	return &TargetGuard{policy: p}
}

// Policy exposes the underlying policy so fetch requests and job workers
// can enforce it at the dialer (FetchRequest.Policy, CrawlRequest.Policy).
func (g *TargetGuard) Policy() *netguard.Policy { return g.policy }

// CheckURL vetoes a target URL: nil when allowed, else the reason.
func (g *TargetGuard) CheckURL(rawURL string) error {
	return g.policy.CheckURL(context.Background(), rawURL)
}

func splitCSV(s string) []string { return netguard.SplitCSV(s) }
