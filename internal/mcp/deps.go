package mcp

import (
	"context"
	"unicode/utf8"

	"github.com/kasyap1234/webx/web/fetch"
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

// DefaultDeps wires the real engines.
func DefaultDeps() Deps {
	return Deps{
		Search:   search.Search,
		Fetch:    fetch.Fetch,
		Crawl:    fetch.Crawl,
		Extract:  fetch.Extract,
		Research: research.Run,
		Verify:   research.Verify,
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
