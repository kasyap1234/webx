package serve

// target.go — the single choke point for "may the server fetch this URL?".
// Every outbound URL — handler input, job params, schedule params, crawl
// results, webhook endpoints — goes through checkTarget, so the policy
// engine behind it can be swapped without touching a caller.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/search"
)

// checkTarget reports whether rawURL may be fetched. It is the only place
// the server consults the target guard.
func (s *Server) checkTarget(_ context.Context, rawURL string) error {
	return s.guard.CheckURL(rawURL)
}

// fetch is the only way the server fetches a page: it stamps the target
// policy onto the request, so the dialer (DNS-rebinding safe), every
// redirect hop and robots lookups enforce it however the request was built.
func (s *Server) fetch(ctx context.Context, req fetch.FetchRequest) (*fetch.Document, error) {
	req.Policy = s.guard.Policy()
	return fetchFn(ctx, req)
}

// discoverOpts guards sitemap/robots discovery with the server's policy.
func (s *Server) discoverOpts() index.DiscoverOptions {
	return index.DiscoverOptions{Policy: s.guard.Policy()}
}

// searchWeb is the only way the server queries providers; like fetch it stamps
// the policy, which guards the pages search fetches itself (scrape, subpages).
func (s *Server) searchWeb(ctx context.Context, req search.Request) *search.Response {
	req.Policy = s.guard.Policy()
	return searchFn(ctx, req)
}

// checkTargets vets every URL, returning the first refusal.
func (s *Server) checkTargets(ctx context.Context, urls []string) error {
	for _, u := range urls {
		if err := s.checkTarget(ctx, u); err != nil {
			return fmt.Errorf("%s: %w", u, err)
		}
	}
	return nil
}

// withScheme defaults a bare host to https, matching what fetchers do.
func withScheme(u string) string {
	if strings.Contains(u, "://") {
		return u
	}
	return "https://" + u
}

// wildcardHost strips the trailing "*" of an "example.com/*" extract target
// down to a fetchable base URL.
func wildcardHost(u string) string {
	return withScheme(strings.TrimSuffix(strings.TrimSuffix(u, "*"), "/"))
}

// jobTargets lists every URL a job of this kind will fetch directly from
// its params: the crawl seed, batch urls, extract targets (wildcards reduced
// to their host), agent site/candidates. Discovered URLs (crawl frontier,
// map results, search hits) are vetted by the runner as they appear.
func jobTargets(kind string, params json.RawMessage) []string {
	var p struct {
		URL  string   `json:"url"`
		URLs []string `json:"urls"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	var out []string
	for _, u := range append([]string{p.URL}, p.URLs...) {
		switch {
		case u == "":
		case strings.Contains(u, "*"):
			out = append(out, wildcardHost(u))
		case kind == "crawl" || kind == "agent" || kind == "extract":
			out = append(out, withScheme(u))
		default:
			out = append(out, u)
		}
	}
	return out
}

// jobWebhook extracts the webhook endpoint a job's params carry.
func jobWebhook(params json.RawMessage) string {
	var p struct {
		Webhook string `json:"webhook_url"`
	}
	_ = json.Unmarshal(params, &p)
	return p.Webhook
}

// vetJobParams applies the target policy to everything a stored job spec
// would fetch or call — used at schedule create/patch and again at fire time
// (policy or DNS may have changed since).
func (s *Server) vetJobParams(ctx context.Context, kind string, params json.RawMessage, webhook string) error {
	if err := s.checkTargets(ctx, jobTargets(kind, params)); err != nil {
		return err
	}
	for _, hook := range []string{webhook, jobWebhook(params)} {
		if hook == "" {
			continue
		}
		if err := s.checkTarget(ctx, hook); err != nil {
			return fmt.Errorf("webhook %s: %w", hook, err)
		}
	}
	return nil
}
