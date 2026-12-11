package fetch

// llmstxt.go — does the host publish /llms.txt? The probe is a courtesy
// annotation on the document, never a cost to the fetch: it starts the
// moment the final URL is known, runs beside extraction, and is attached
// only if it answered in time. Results (including negatives) are cached per
// origin in a bounded LRU, so a slow host costs one background probe, not
// one per fetch.

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	llmsProbeTimeout = 2 * time.Second        // hard cap on the background probe
	llmsGrace        = 250 * time.Millisecond // how long Fetch will still wait for it at the end
	llmsCacheSize    = 4096
	llmsCacheTTL     = 6 * time.Hour
	llmsSniffBytes   = 512
)

// llmsTxtCache maps origin → "publishes a real llms.txt".
var llmsTxtCache = newLRU[string, bool](llmsCacheSize, nil)

// startLLMSProbe begins probing u's origin and returns a collector. The
// collector waits at most llmsGrace for the answer and reports false when
// the probe is still running. client must not follow redirects (see
// noRedirects); it is the fetch's own client so proxy, TLS profile and the
// SSRF policy apply to the probe exactly as to the page.
func startLLMSProbe(ctx context.Context, client *http.Client, u *url.URL) (collect func() bool) {
	origin := u.Scheme + "://" + u.Host
	if known, ok := llmsTxtCache.Get(origin); ok {
		return func() bool { return known }
	}
	done := make(chan bool, 1)
	// Detached from the request's cancellation so a slow probe still warms
	// the cache; its own timeout bounds the goroutine's lifetime.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), llmsProbeTimeout)
	go func() {
		defer cancel()
		found, definitive := probeLLMSTxt(pctx, client, origin)
		if definitive {
			llmsTxtCache.Add(origin, found, llmsCacheTTL)
		}
		done <- found
	}()
	return func() bool {
		t := time.NewTimer(llmsGrace)
		defer t.Stop()
		select {
		case found := <-done:
			return found
		case <-t.C:
			return false
		}
	}
}

// probeLLMSTxt GETs origin/llms.txt. Only 200, 404 and 410 are definitive;
// transport errors and every other status must not be cached as "absent".
func probeLLMSTxt(ctx context.Context, client *http.Client, origin string) (found, definitive bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/llms.txt", nil)
	if err != nil {
		return false, true
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	signBotRequest(req)
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	defer drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return !isSoft404(resp), true
	case http.StatusNotFound, http.StatusGone:
		return false, true
	}
	// 403/429/5xx/3xx say nothing durable about the file: a rate limit or a
	// blip must not read as "absent" for the whole cache lifetime.
	return false, false
}

// isSoft404 detects a 200 that is really an HTML error/landing page: SPAs
// and catch-all routers answer every path with their app shell.
func isSoft404(resp *http.Response) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "xhtml") {
		return true
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, llmsSniffBytes))
	body := strings.ToLower(strings.TrimSpace(string(head)))
	return body == "" || strings.HasPrefix(body, "<!doctype") || strings.HasPrefix(body, "<html")
}

// noRedirects returns a shallow copy of c that hands back 3xx responses
// instead of following them — a redirect from /llms.txt is not the file.
func noRedirects(c *http.Client) *http.Client {
	nc := *c
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &nc
}
