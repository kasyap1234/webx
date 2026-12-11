package mcp

import (
	"context"
	"unicode/utf8"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/netguard"
	"github.com/kasyap1234/webx/web/research"
	"github.com/kasyap1234/webx/web/search"
)

// Deps are the engine entry points the tools call. Production wiring is
// DefaultDeps; tests substitute stubs so tool execution needs no network.
type Deps struct {
	Search   func(context.Context, search.Request) *search.Response
	Fetch    func(context.Context, fetch.FetchRequest) (*fetch.Document, error)
	Crawl    func(context.Context, fetch.CrawlRequest, func(string, ...any)) (*fetch.CrawlResult, error)
	Extract  func(context.Context, fetch.ExtractRequest) (*fetch.ExtractResult, error)
	Research func(context.Context, string, research.Options, func(string, ...any)) (*research.Report, error)
	Verify   func(context.Context, string, int, func(string, ...any)) (*research.Verdict, error)
}

// DefaultDeps wires the real engines with no SSRF policy (stdio: the
// operator's own machine).
func DefaultDeps() Deps { return DefaultDepsWith(nil, nil) }

// DefaultDepsWith wires the real engines, stamping policy on every outbound
// request so a network-facing server cannot be steered at internal hosts.
// indexFor, when non-nil, names the local index file each search reads
// (per-tenant corpora); "" keeps the default index.
func DefaultDepsWith(policy *netguard.Policy, indexFor func(context.Context) string) Deps {
	if policy == nil && indexFor == nil {
		return Deps{
			Search:   search.Search,
			Fetch:    fetch.Fetch,
			Crawl:    fetch.Crawl,
			Extract:  fetch.Extract,
			Research: research.Run,
			Verify:   research.Verify,
		}
	}
	return Deps{
		Search: func(ctx context.Context, r search.Request) *search.Response {
			r.Policy = policy
			if indexFor != nil && r.IndexPath == "" {
				r.IndexPath = indexFor(ctx)
			}
			return search.Search(ctx, r)
		},
		Fetch: func(ctx context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
			r.Policy = policy
			return fetch.Fetch(ctx, r)
		},
		Crawl: func(ctx context.Context, r fetch.CrawlRequest, logf func(string, ...any)) (*fetch.CrawlResult, error) {
			r.Policy = policy
			return fetch.Crawl(ctx, r, logf)
		},
		Extract: func(ctx context.Context, r fetch.ExtractRequest) (*fetch.ExtractResult, error) {
			r.Policy = policy
			return fetch.Extract(ctx, r)
		},
		Research: func(ctx context.Context, q string, o research.Options, logf func(string, ...any)) (*research.Report, error) {
			o.Policy = policy
			return research.Run(ctx, q, o, logf)
		},
		Verify: func(ctx context.Context, claim string, n int, logf func(string, ...any)) (*research.Verdict, error) {
			return research.VerifyWith(ctx, claim, n, policy, logf)
		},
	}
}

// approxTokens is the 4-chars-per-token estimate used across webx.
func approxTokens(s string) int { return (len(s) + 3) / 4 }

// truncate cuts s to at most max bytes without splitting a UTF-8 rune.
func truncate(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
