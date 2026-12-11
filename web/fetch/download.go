package fetch

// download.go — stage 1 of the fetch pipeline: turn a FetchRequest into an
// HTTP response held in memory. Everything network-facing lives here: the
// SSRF/proxy/session preflight, request construction, the Retry-After
// retry, status triage (conditional GET, payment gates, bot-wall render
// recovery) and the size-capped body read.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	maxBodyBytes     = 10 << 20 // 10MiB
	defaultTimeout   = 30 * time.Second
	defaultUserAgent = "webx/0.1 (+https://github.com/kasyap1234/webx)"
	chromeUserAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	probeTimeout     = 6 * time.Second // well-known / agent-ready probes
)

// fetcher carries the state of one Fetch call through the pipeline stages.
type fetcher struct {
	freq     FetchRequest
	fetchURL string // freq.URL after site rewrites (GitHub blob → raw)
	rawCode  bool   // fetchURL is a raw source file to wrap in a code fence
	started  time.Time

	jar    *sessionJar  // session cookies, nil without --session
	client *http.Client // page fetches: jar, timeout, redirect policy
	probe  *http.Client // host probes: same transport + policy, no jar
}

// fetched is a downloaded response. body is only read for 200s.
type fetched struct {
	status      int
	header      http.Header
	finalURL    *url.URL
	contentType string
	body        []byte
}

// newFetcher normalizes the request: options that imply a browser (a11y,
// a numeric wait) switch rendering on so they are honored, not dropped.
func newFetcher(freq FetchRequest) *fetcher {
	if freq.WantA11y {
		freq.Render = true
	}
	// A numeric wait becomes a leading sleep action so delayed JS injection
	// lands before extraction (FC waitFor parity).
	if freq.WaitMs > 0 {
		if freq.Actions != "" {
			freq.Actions = " | " + freq.Actions
		}
		freq.Actions = "sleep:" + strconv.Itoa(freq.WaitMs) + freq.Actions
		freq.Render = true
	}
	fetchURL, rawCode := rewriteSiteURL(freq.URL)
	return &fetcher{freq: freq, fetchURL: fetchURL, rawCode: rawCode, started: time.Now()}
}

func (f *fetcher) timeout() time.Duration {
	if f.freq.Timeout > 0 {
		return f.freq.Timeout
	}
	return defaultTimeout
}

// preflight is the policy gate shared by every entry point (prepare and the
// session-only render path): the caller-supplied proxy and, when the request
// names one, the target URL. A session-only request has no URL here — the
// renderer re-checks the tab's current page before it acts.
func (f *fetcher) preflight(ctx context.Context) error {
	p := f.freq.Policy
	if err := checkProxy(p, f.freq.Proxy); err != nil {
		return ferr(CodeBlockedByPolicy, "fetch "+f.freq.URL, err)
	}
	if f.fetchURL == "" {
		return nil
	}
	if err := p.CheckURL(ctx, f.fetchURL); err != nil {
		return ferr(CodeBlockedByPolicy, "fetch "+f.freq.URL, err)
	}
	return nil
}

// prepare vets the request against the policy and builds the HTTP clients.
// Nothing touches the network before it passes.
func (f *fetcher) prepare(ctx context.Context) error {
	if err := f.preflight(ctx); err != nil {
		return err
	}
	p := f.freq.Policy
	if f.freq.Session != "" {
		jar, err := openSessionJar(f.freq.Session)
		if err != nil {
			return ferr(CodeInvalidURL, "session", err)
		}
		f.jar = jar
	}
	opts := ClientOptions{
		Browser: f.freq.Browser, Proxy: f.freq.Proxy, SkipTLS: f.freq.SkipTLS, Policy: p,
		Timeout: probeTimeout,
	}
	f.probe = NewClient(opts)
	opts.Session, opts.Timeout = f.freq.Session, f.timeout()
	f.client = NewClient(opts)
	return nil
}

// download issues the GET and returns the response in memory. Non-200
// responses carry no body; the caller triages them with nonOK.
func (f *fetcher) download(ctx context.Context) (*fetched, error) {
	req, err := f.newRequest(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := f.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer drainClose(resp.Body)

	pg := &fetched{
		status: resp.StatusCode, header: resp.Header, finalURL: resp.Request.URL,
		contentType: resp.Header.Get("Content-Type"),
	}
	if pg.status != http.StatusOK {
		return pg, nil
	}
	if err := f.checkType(pg.contentType); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: read body: %w", f.freq.URL, err)
	}
	if int64(len(body)) > maxBodyBytes {
		return nil, &FetchError{Code: CodeBodyTooLarge,
			Message: fmt.Sprintf("fetch %s: body exceeds %d bytes", f.freq.URL, maxBodyBytes)}
	}
	pg.body = body
	return pg, nil
}

func (f *fetcher) newRequest(ctx context.Context) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.fetchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", f.freq.URL, err)
	}
	ua := f.freq.UserAgent
	if ua == "" {
		ua = defaultUserAgent
		if f.freq.Browser {
			ua = chromeUserAgent // Chrome fingerprint + bot UA is self-defeating — match the wire
		}
	}
	req.Header.Set("User-Agent", ua)
	// Prefer native markdown — Cloudflare/Vercel edge zones serve
	// LLM-ready text on negotiation (80%+ token savings); HTML fallback
	// keeps universal coverage.
	req.Header.Set("Accept", "text/markdown;q=1.0, text/html;q=0.9, application/xhtml+xml;q=0.8, */*;q=0.5")
	if !f.freq.IfModifiedSince.IsZero() {
		req.Header.Set("If-Modified-Since", f.freq.IfModifiedSince.UTC().Format(http.TimeFormat))
	}
	signBotRequest(req) // Web Bot Auth — honest crypto identity when configured

	// Imported cookies ride the request directly — a browser-exported
	// cookies.txt carries an SSO session without a persistent jar.
	loaded, err := f.freq.importedCookies()
	if err != nil {
		return nil, ferr(CodeInvalidURL, "cookies", err)
	}
	for _, c := range cookiesFor(loaded, req.URL) {
		req.AddCookie(c)
	}
	return req, nil
}

// do sends req, honoring one polite Retry-After retry when the server names
// a wait (429/503). The wait is capped at maxRetryWait — beyond that,
// rate_limited says so plainly. The caller owns (and must close) the
// returned response; superseded responses are closed here.
func (f *fetcher) do(ctx context.Context, req *http.Request) (*http.Response, error) {
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, ferr(CodeUpStream, fmt.Sprintf("fetch %s", f.freq.URL), err)
	}
	if !f.freq.RetryAfter || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return resp, nil
	}
	wait := retryAfterHint(resp.Header.Get("Retry-After"))
	switch {
	case wait > maxRetryWait:
		drainClose(resp.Body)
		return nil, &FetchError{Code: CodeRateLimited,
			Message: fmt.Sprintf("fetch %s: rate limited — server wants %s wait (>%s cap)", f.freq.URL, wait, maxRetryWait)}
	case wait <= 0:
		return resp, nil
	}
	drainClose(resp.Body)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
	}
	retry := req.Clone(ctx)
	signBotRequest(retry) // fresh nonce — a replayed signature is rejected
	resp, err = f.client.Do(retry)
	if err != nil {
		return nil, ferr(CodeUpStream, fmt.Sprintf("fetch %s (retry)", f.freq.URL), err)
	}
	return resp, nil
}

// checkType rejects declared content types we cannot extract anything from,
// before a byte of body is read. Generic/missing types pass — they get
// body-sniffed later.
func (f *fetcher) checkType(contentType string) error {
	if f.rawCode || isGenericType(contentType) || isHTML(contentType) ||
		isPDF(contentType, f.fetchURL) || isMarkdown(contentType) || isTextPlain(contentType) {
		return nil
	}
	return &FetchError{Code: CodeUnsupportedType,
		Message: fmt.Sprintf("fetch %s: unsupported content type %q", f.freq.URL, contentType)}
}

// nonOK triages a non-200 response: not-modified, payment gate, bot-wall
// render recovery, or a coded status error.
func (f *fetcher) nonOK(ctx context.Context, pg *fetched) (*Document, error) {
	switch pg.status {
	case http.StatusNotModified:
		return &Document{URL: f.freq.URL, FinalURL: f.fetchURL, StatusCode: 304, NotModified: true, TierUsed: "http"}, nil
	case http.StatusPaymentRequired:
		// x402/AP2 payment gates are real now (Cloudflare pay-per-crawl) —
		// report the ask honestly so an agent's wallet layer can decide.
		return nil, &FetchError{Code: CodePaymentRequired,
			Message: fmt.Sprintf("fetch %s: payment required", f.freq.URL),
			Payment: paymentGate(pg.header)}
	}
	code := CodeHTTPStatus
	if pg.status == http.StatusTooManyRequests {
		code = CodeRateLimited
	}
	if f.freq.AutoRender && isBotWallStatus(pg.status) {
		if doc := f.recoverByRender(ctx, pg); doc != nil {
			return doc, nil
		}
	}
	return nil, &FetchError{Code: code, Message: fmt.Sprintf("fetch %s: status %d", f.freq.URL, pg.status)}
}

// isBotWallStatus: 403/429/503 are exactly what --auto-render exists for —
// a real Chrome often walks through where a plain HTTP client is bounced.
func isBotWallStatus(status int) bool {
	return status == http.StatusForbidden || status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

// recoverByRender retries a bot-walled URL in the browser. nil = no luck.
func (f *fetcher) recoverByRender(ctx context.Context, pg *fetched) *Document {
	rendered, err := renderPage(ctx, req2render(f.freq, f.jar))
	if err != nil || len(rendered.HTML) == 0 {
		return nil
	}
	doc := docFromRendered(&Document{URL: f.freq.URL}, rendered, f.freq, f.jar)
	f.markRendered(doc, rendered.Engine)
	doc.Warnings = append(doc.Warnings,
		fmt.Sprintf("http tier got %d; %s render recovered", pg.status, doc.TierUsed))
	f.finish(ctx, doc, pg, nil, nil)
	return doc
}

// markRendered records which browser engine produced doc.
func (f *fetcher) markRendered(doc *Document, engine string) {
	doc.TierUsed = "chrome"
	if engine != "" {
		doc.TierUsed = engine
	}
}

// httpTier names the non-browser tier for TierUsed.
func (f *fetcher) httpTier() string {
	if f.freq.Browser {
		return "tls"
	}
	return "http"
}
