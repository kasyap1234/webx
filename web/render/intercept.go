package render

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// trackerHosts — the common analytics/ad domains crawl4ai's avoid_ads
// blocks. Content extraction never needs them; blocking speeds renders and
// strips tracker noise from network captures.
var trackerHosts = []string{
	"doubleclick.net", "googlesyndication.com", "google-analytics.com",
	"googletagmanager.com", "facebook.net", "connect.facebook.net",
	"hotjar.com", "clarity.ms", "fullstory.com", "segment.io", "segment.com",
	"mixpanel.com", "amplitude.com", "newrelic.com", "nr-data.net",
	"optimizely.com", "adnxs.com", "quantserve.com", "scorecardresearch.com",
	"outbrain.com", "taboola.com", "adroll.com", "criteo.com", "criteo.net",
	"ads-twitter.com", "analytics.twitter.com", "bat.bing.com",
	"pinimg.com", "ct.pinterest.com", "mc.yandex.ru", "mc.yandex.com",
	"chartbeat.com", "chartbeat.net", "parsely.com", "bounceexchange.com",
}

// blockWebSocketJS removes WebSocket from the page when a URL policy is
// active: the CDP Fetch domain cannot intercept websocket handshakes, so an
// SSRF-restricted page must not be able to open one at all.
const blockWebSocketJS = `window.WebSocket = class WebSocket {
	constructor() { throw new DOMException('WebSocket is disabled by the URL policy', 'SecurityError'); }
};`

// errBlockedByPolicy marks a request refused by an ad-block / media rule.
var errBlockedByPolicy = errors.New("blocked by request filter")

// policyTimeout bounds one AllowURL decision made from the interceptor.
const policyTimeout = 15 * time.Second

// maxVerdicts bounds the per-render policy cache.
const maxVerdicts = 2048

// guard decides, per network request, whether the page may make it. One guard
// serves one render and merges the SSRF policy (AllowURL) with the ad/media
// filters so a single Fetch-domain router handles everything.
type guard struct {
	blockTrackers bool
	blockMedia    bool
	allow         func(ctx context.Context, rawURL string) error

	mu       sync.Mutex
	verdicts map[string]error // AllowURL results — policies often resolve DNS
}

// newGuard returns nil when the request needs no interception, so renders
// without filters pay nothing for the Fetch domain.
func newGuard(req Request) *guard {
	if !req.BlockTrackers && !req.BlockMedia && req.AllowURL == nil {
		return nil
	}
	return &guard{
		blockTrackers: req.BlockTrackers, blockMedia: req.BlockMedia,
		allow: req.AllowURL, verdicts: map[string]error{},
	}
}

// enforcing reports whether the guard carries a security policy. A failure
// to install a purely cosmetic filter degrades to a warning; a failure to
// install a security policy must fail the render.
func (g *guard) enforcing() bool { return g.allowFn() != nil }

// allowFn returns the current policy hook (nil when none).
func (g *guard) allowFn() func(ctx context.Context, rawURL string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allow
}

// configure re-targets a long-lived (session-tab) guard for the next render:
// the ad/media filters follow the request, a supplied policy replaces the old
// one, and memoised verdicts are dropped so DNS answers are not trusted for
// the tab's whole life. Passing a zero Request resets the filters while the
// policy stays.
func (g *guard) configure(req Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blockTrackers, g.blockMedia = req.BlockTrackers, req.BlockMedia
	if req.AllowURL != nil {
		g.allow = req.AllowURL
	}
	clear(g.verdicts)
}

// verdict returns nil when the request may proceed, otherwise the reason it
// is refused.
func (g *guard) verdict(ctx context.Context, rawURL string, rtype proto.NetworkResourceType) error {
	g.mu.Lock()
	blockMedia, blockTrackers, allow := g.blockMedia, g.blockTrackers, g.allow
	g.mu.Unlock()
	if blockMedia {
		switch rtype {
		case proto.NetworkResourceTypeImage, proto.NetworkResourceTypeMedia,
			proto.NetworkResourceTypeFont, proto.NetworkResourceTypeStylesheet:
			return errBlockedByPolicy
		}
	}
	u, perr := url.Parse(rawURL)
	if blockTrackers && perr == nil && isTrackerHost(u.Hostname()) {
		return errBlockedByPolicy
	}
	if allow == nil || isLocalScheme(u, perr) {
		return nil
	}
	return g.allowed(ctx, rawURL)
}

// allowed consults AllowURL, memoised per URL for the render. A panicking or
// failing policy refuses the request (fail closed).
func (g *guard) allowed(ctx context.Context, rawURL string) error {
	g.mu.Lock()
	err, ok := g.verdicts[rawURL]
	g.mu.Unlock()
	if ok {
		return err
	}
	err = callPolicy(ctx, g.allowFn(), rawURL)
	if ctx.Err() != nil {
		return ctx.Err() // don't cache a verdict produced by cancellation
	}
	g.mu.Lock()
	if len(g.verdicts) >= maxVerdicts {
		clear(g.verdicts)
	}
	g.verdicts[rawURL] = err
	g.mu.Unlock()
	return err
}

func callPolicy(ctx context.Context, allow func(context.Context, string) error, rawURL string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("url policy panicked: %v", r)
		}
	}()
	return allow(ctx, rawURL)
}

// isLocalScheme reports URLs that never touch the network (data:, blob:,
// about:) and so need no policy decision. An unparsable URL is not local —
// it goes to the policy, which will refuse it.
func isLocalScheme(u *url.URL, parseErr error) bool {
	if parseErr != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "data", "blob", "about":
		return true
	}
	return false
}

// isTrackerHost matches host against trackerHosts on label boundaries, so
// "notdoubleclick.net" is not a tracker but "ad.doubleclick.net" is.
func isTrackerHost(host string) bool {
	host = strings.ToLower(host)
	for _, t := range trackerHosts {
		if host == t || strings.HasSuffix(host, "."+t) {
			return true
		}
	}
	return false
}

// install attaches the guard to page through one Fetch-domain router and
// returns the function that detaches it. Fetch intercepts documents,
// iframes, subresources and every redirect hop. page must carry the render
// context: the router dies with it.
func (g *guard) install(page *rod.Page) (stop func(), err error) {
	router := page.HijackRequests()
	err = router.Add("*", "", func(h *rod.Hijack) {
		req := h.Request
		// A long-lived session guard has no render deadline; bound each
		// policy decision (DNS) so a stalled lookup cannot pin the request.
		vctx, cancel := context.WithTimeout(req.Req().Context(), policyTimeout)
		verr := g.verdict(vctx, req.URL().String(), req.Type())
		cancel()
		if verr != nil {
			h.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
			return
		}
		h.ContinueRequest(&proto.FetchContinueRequest{})
	})
	if err != nil {
		_ = router.Stop()
		return nil, fmt.Errorf("request interception: %w", err)
	}
	go router.Run()
	return func() {
		_ = router.Stop()
		// router.Stop talks over the render context, which may already be
		// expired; a session tab outlives the render, so disable Fetch with
		// a fresh deadline or it would keep pausing requests nobody resumes.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = proto.FetchDisable{}.Call(page.Context(ctx))
	}, nil
}
