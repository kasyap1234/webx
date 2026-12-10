package render

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const (
	defaultBudget = 30 * time.Second
	// settleCap bounds every "wait for the page to go quiet" step. Polling
	// pages (live tickers, long-poll XHR) never reach network-idle; without a
	// cap they would burn the entire render budget on one wait.
	settleCap    = 3 * time.Second
	settleQuiet  = 300 * time.Millisecond
	teardownWait = 5 * time.Second
)

func (r Request) budget() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return defaultBudget
}

// renderLocal renders through a pooled local browser. One deadline — the
// caller's ctx narrowed by Request.Timeout — covers acquiring the browser and
// a tab, navigation, waits, scrolls, actions and capture. rod panics (its
// Must* family, CDP decoding bugs) surface as errors, never crash the host.
func renderLocal(ctx context.Context, req Request) (res *Result, err error) {
	defer recoverPanic(&err)
	ctx, cancel := context.WithTimeout(ctx, req.budget())
	defer cancel()

	if req.AllowURL != nil && req.URL != "" {
		// Fail fast with a clean error; the interceptor below still guards
		// every request the navigation itself makes (redirects included).
		if err := req.AllowURL(ctx, req.URL); err != nil {
			return nil, fmt.Errorf("blocked %s: %w", req.URL, err)
		}
	}

	r := getRuntime()
	l, err := r.browsers.acquire(ctx, browserKey(req, r.cfg))
	if err != nil {
		return nil, err
	}
	defer l.Release()
	if err := r.tabs.acquire(ctx); err != nil {
		return nil, err
	}
	defer r.tabs.release()

	t, err := openTab(ctx, r, l, req)
	if err != nil {
		return nil, err
	}
	defer t.close()
	if t.abort != nil {
		// A session tab's input devices are bound to the tab, not to this
		// render, so a hung page could outlive the deadline; closing the tab
		// when the deadline fires unblocks every pending CDP call.
		defer context.AfterFunc(ctx, t.abort)()
	}
	return renderPage(ctx, t, req)
}

// rodBrowser unwraps the pool lease to the go-rod browser.
func rodBrowser(l *lease) *rod.Browser {
	return l.Handle().(*browserHandle).browser
}

// tab is the page a render works on: a throwaway tab, or a live session tab.
type tab struct {
	page    *rod.Page
	sess    *pageSession // nil for throwaway tabs
	created bool         // fresh page — one-time setup (stealth) still due
	close   func()       // end of render: close the tab / hand the session back
	abort   func()       // session tabs: discard the tab (deadline watchdog)
}

func openTab(ctx context.Context, r *runtime, l *lease, req Request) (*tab, error) {
	b := rodBrowser(l)
	if req.PageSession == "" {
		// Bound to ctx: rod's mouse/keyboard follow the page they were
		// created on, so the render deadline covers input too.
		p, err := b.Context(ctx).Page(proto.TargetCreateTarget{URL: "about:blank"})
		if err != nil {
			return nil, fmt.Errorf("open tab: %w", err)
		}
		return &tab{page: p, created: true, close: func() { closePage(p) }}, nil
	}
	key := sessionKey{browser: browserKey(req, r.cfg), name: req.PageSession}
	s, created, err := r.sessions.open(ctx, key, l, func(ctx context.Context) (*rod.Page, error) {
		return newDetachedPage(ctx, b)
	})
	if err != nil {
		return nil, fmt.Errorf("page session: %w", err)
	}
	return &tab{
		page: s.page, sess: s, created: created,
		close: func() {
			// Whatever the render left the tab on must not stay loaded
			// between renders if the policy refuses it.
			blankIfBlocked(s, req)
			r.sessions.unlock(s)
		},
		abort: func() { r.sessions.discard(key, s) },
	}, nil
}

// newDetachedPage opens a tab that outlives ctx (session tabs span many
// renders). Creation itself stays bounded by ctx; a tab that arrives after
// the deadline is closed rather than leaked.
func newDetachedPage(ctx context.Context, b *rod.Browser) (*rod.Page, error) {
	type result struct {
		page *rod.Page
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var r result
		defer func() { ch <- r }()
		defer recoverPanic(&r.err)
		r.page, r.err = b.Page(proto.TargetCreateTarget{URL: "about:blank"})
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, fmt.Errorf("open tab: %w", r.err)
		}
		return r.page, nil
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.page != nil {
				closePage(r.page)
			}
		}()
		return nil, fmt.Errorf("open tab: %w", ctx.Err())
	}
}

// closePage closes a tab with its own short deadline — the render context
// may already be expired, and a leaked tab would hold a browser slot forever.
func closePage(p *rod.Page) {
	ctx, cancel := context.WithTimeout(context.Background(), teardownWait)
	defer cancel()
	_ = p.Context(ctx).Close()
}

// renderPage drives the tab through setup, navigation, scrolling, actions
// and capture. Every browser call goes through a page bound to ctx.
func renderPage(ctx context.Context, t *tab, req Request) (*Result, error) {
	page := t.page.Context(ctx)
	res := &Result{URL: req.URL, Engine: engineName(req)}
	if res.Engine == "lightpanda" {
		res.Warnings = append(res.Warnings,
			"render_engine=lightpanda — fast+light, but reduced web-platform fidelity; some CDP features may be absent")
	}
	tel := startTelemetry(page, req)

	stopGuard, err := setupGuard(ctx, page, t.sess, req, res)
	if err != nil {
		if t.sess != nil && req.AllowURL != nil && t.abort != nil {
			t.abort() // a tab that cannot be guarded must not stay alive
		}
		return nil, err
	}
	defer stopGuard()

	if err := prepare(page, req, t.created, res); err != nil {
		return nil, err
	}
	// Navigate only when a URL is given — a reused session page with URL ""
	// acts on the live tab as-is (multi-step flows).
	if req.URL != "" {
		if err := navigate(ctx, page, req); err != nil {
			return nil, err
		}
	}
	// A live session tab may be sitting on a page the policy refuses (a prior
	// render, a timer-driven navigation): act on nothing until it is vetted.
	if err := checkSessionURL(ctx, page, t.sess, req); err != nil {
		return nil, err
	}
	for i := 0; i < req.Scrolls; i++ {
		if err := scrollPass(ctx, page, req); err != nil {
			return nil, fmt.Errorf("scroll: %w", err)
		}
	}
	png, err := runActions(ctx, page, req, t.sess, req.budget(), res)
	if err != nil {
		return nil, fmt.Errorf("actions: %w", err)
	}
	res.Screenshot = png
	// Actions can navigate; vet the final page before anything is read off it.
	if err := checkSessionURL(ctx, page, t.sess, req); err != nil {
		return nil, err
	}
	if err := capture(ctx, page, t.sess, req, res); err != nil {
		return nil, err
	}
	tel.finish(res)
	return res, nil
}

// setupGuard installs the request interceptor (SSRF policy + ad/media
// filters) when the request asks for one. A security policy that cannot be
// installed fails the render; a cosmetic filter degrades to a warning.
func setupGuard(ctx context.Context, page *rod.Page, sess *pageSession, req Request, res *Result) (func(), error) {
	if sess != nil {
		if g := sess.currentGuard(); g != nil {
			// The tab already carries its interceptor: re-aim it at this
			// render's filters and hand it back clean afterwards.
			g.configure(req)
			return func() { g.configure(Request{}) }, nil
		}
	}
	g := newGuard(req)
	if g == nil {
		return func() {}, nil
	}
	if sess != nil && g.enforcing() {
		return persistGuard(ctx, sess, g)
	}
	detach, err := g.install(page)
	if err != nil {
		if g.enforcing() {
			return nil, err
		}
		res.Warnings = append(res.Warnings, "request filtering unavailable on this engine: "+err.Error())
		return func() {}, nil
	}
	if !g.enforcing() {
		return detach, nil
	}
	script, err := proto.PageAddScriptToEvaluateOnNewDocument{Source: blockWebSocketJS}.Call(page)
	if err != nil {
		detach()
		return nil, fmt.Errorf("disable websockets: %w", err)
	}
	return func() {
		detach()
		// A session tab outlives this render: drop the script so later
		// renders on it start from a clean slate.
		fresh, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownWait)
		defer cancel()
		_ = proto.PageRemoveScriptToEvaluateOnNewDocument{Identifier: script.Identifier}.Call(page.Context(fresh))
	}, nil
}

// persistGuard installs the interceptor on a session tab and keeps it there
// until the tab is discarded or closed: between renders the page's own timers
// and requests keep running, so an SSRF policy that only lived for one render
// would leave the tab free to reach internal hosts. The Fetch router and the
// WebSocket block are bound to a context of their own, not the render's, and
// the render deadline only bounds the installation itself.
func persistGuard(ctx context.Context, sess *pageSession, g *guard) (func(), error) {
	ictx, cancel := context.WithCancel(context.Background())
	stopWatch := context.AfterFunc(ctx, cancel)
	page := sess.page.Context(ictx)
	detach, err := g.install(page)
	if err == nil {
		if _, err = (proto.PageAddScriptToEvaluateOnNewDocument{Source: blockWebSocketJS}).Call(page); err != nil {
			detach()
			err = fmt.Errorf("disable websockets: %w", err)
		}
	}
	if !stopWatch() && err == nil { // deadline fired mid-install
		detach()
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	sess.setGuard(g, func() { detach(); cancel() })
	return func() { g.configure(Request{}) }, nil
}

// checkSessionURL refuses to act on a session tab whose current page the URL
// policy rejects. Throwaway tabs are covered by the interceptor alone — their
// only page is the one this render navigated to.
func checkSessionURL(ctx context.Context, page *rod.Page, sess *pageSession, req Request) error {
	if sess == nil {
		return nil
	}
	allow := sessionAllow(sess, req)
	if allow == nil {
		return nil
	}
	cur, err := currentURL(page)
	if err != nil {
		return fmt.Errorf("page session: read current url: %w", err)
	}
	if err := vetURL(ctx, allow, cur); err != nil {
		return fmt.Errorf("blocked %s: %w", cur, err)
	}
	return nil
}

// sessionAllow is the policy in force for a session tab: the installed
// guard's when there is one, else the request's.
func sessionAllow(sess *pageSession, req Request) func(context.Context, string) error {
	if g := sess.currentGuard(); g != nil {
		if a := g.allowFn(); a != nil {
			return a
		}
	}
	return req.AllowURL
}

// blankIfBlocked navigates a session tab to about:blank when its current URL
// fails the policy, so a refused page does not sit loaded between renders.
// Best-effort, on its own short deadline (the render ctx may be spent).
func blankIfBlocked(sess *pageSession, req Request) {
	allow := sessionAllow(sess, req)
	if allow == nil || sess.page == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), teardownWait)
	defer cancel()
	page := sess.page.Context(ctx)
	cur, err := currentURL(page)
	if err == nil && vetURL(ctx, allow, cur) == nil {
		return
	}
	_ = page.Navigate("about:blank")
}

// currentURL is the tab's live URL as the browser reports it.
func currentURL(page *rod.Page) (string, error) {
	info, err := page.Info()
	if err != nil {
		return "", err
	}
	return info.URL, nil
}

// vetURL runs the policy on a page URL; empty and non-network schemes
// (about:blank, data:, blob:) need no decision.
func vetURL(ctx context.Context, allow func(context.Context, string) error, rawURL string) error {
	if rawURL == "" {
		return nil
	}
	u, perr := url.Parse(rawURL)
	if isLocalScheme(u, perr) {
		return nil
	}
	return callPolicy(ctx, allow, rawURL)
}

// prepare applies stealth, emulation and cookies. Emulation overrides are
// best-effort (engines differ in CDP coverage); a stealth script that can't
// be installed is an error — the caller asked for it explicitly.
func prepare(page *rod.Page, req Request, fresh bool, res *Result) error {
	if req.Stealth && fresh {
		if _, err := page.EvalOnNewDocument(stealthJS); err != nil {
			return fmt.Errorf("stealth: %w", err)
		}
	}
	if req.Mobile {
		_ = proto.EmulationSetDeviceMetricsOverride{
			Width: 390, Height: 844, DeviceScaleFactor: 3, Mobile: true,
		}.Call(page)
		_ = proto.NetworkSetUserAgentOverride{UserAgent: mobileUA}.Call(page)
	}
	// Explicit viewport wins over Mobile — an exact (w,h) request is the
	// caller saying "I know precisely what layout I want".
	if req.ViewportW > 0 && req.ViewportH > 0 {
		_ = proto.EmulationSetDeviceMetricsOverride{
			Width: req.ViewportW, Height: req.ViewportH,
			DeviceScaleFactor: 1, Mobile: req.Mobile,
		}.Call(page)
	}
	if req.Locale != "" {
		_ = proto.EmulationSetLocaleOverride{Locale: req.Locale}.Call(page)
		_, _ = page.SetExtraHeaders([]string{"Accept-Language", req.Locale})
	}
	if req.Timezone != "" {
		_ = proto.EmulationSetTimezoneOverride{TimezoneID: req.Timezone}.Call(page)
	}
	if params := cookieParams(req.Cookies, req.URL); len(params) > 0 {
		if err := page.SetCookies(params); err != nil {
			res.Warnings = append(res.Warnings, "cookies not applied: "+err.Error())
		}
	}
	return nil
}

func navigate(ctx context.Context, page *rod.Page, req Request) error {
	if err := page.Navigate(req.URL); err != nil {
		return fmt.Errorf("navigate %s: %w", req.URL, err)
	}
	if req.WaitFor != "" {
		if err := page.WaitElementsMoreThan(req.WaitFor, 0); err != nil {
			return fmt.Errorf("wait for %q: %w", req.WaitFor, err)
		}
		return nil
	}
	// Network-idle + DOM-stable is the general-purpose "page is done" — but
	// capped: a page that never idles is rendered as it stands.
	return settle(ctx, page)
}

// settle waits for the page to go quiet for at most settleCap. Only the
// caller's own cancellation is an error; hitting the cap is normal.
func settle(ctx context.Context, p *rod.Page) error {
	_ = p.Timeout(settleCap).WaitStable(settleQuiet)
	return ctx.Err()
}

// scrollPass scrolls the window (or ScrollSelector's element) one step and
// lets lazy content load. Scroll failures on busy pages are not fatal.
func scrollPass(ctx context.Context, p *rod.Page, req Request) error {
	step := scrollStep(req)
	if req.ScrollSelector != "" {
		_, _ = p.Eval(`(sel, dy) => { const el = document.querySelector(sel); if (el) el.scrollTop += dy; }`,
			req.ScrollSelector, step)
	} else {
		_ = p.Mouse.Scroll(0, step, 0)
	}
	return settle(ctx, p)
}

// scrollStep is the px distance per scroll pass — viewport height default.
func scrollStep(req Request) float64 {
	if req.ScrollBy > 0 {
		return req.ScrollBy
	}
	return 1200
}

// capture collects screenshot / PDF / MHTML / DOM / a11y / WebMCP / cookies.
// Optional artifacts that fail become warnings; the DOM must succeed.
func capture(ctx context.Context, page *rod.Page, sess *pageSession, req Request, res *Result) error {
	if req.Screenshot && res.Screenshot == nil {
		full, params := shotParams(req)
		png, err := page.Screenshot(full, params)
		if err != nil {
			return fmt.Errorf("screenshot: %w", err)
		}
		res.Screenshot = png
	}
	if req.PDF {
		if r, err := page.PDF(&proto.PagePrintToPDF{}); err != nil {
			res.Warnings = append(res.Warnings, "pdf capture failed: "+err.Error())
		} else {
			res.PDF, _ = io.ReadAll(r)
			_ = r.Close()
		}
	}
	if req.MHTML {
		snap, err := (&proto.PageCaptureSnapshot{Format: proto.PageCaptureSnapshotFormatMhtml}).Call(page)
		if err != nil {
			res.Warnings = append(res.Warnings, "mhtml capture failed: "+err.Error())
		} else {
			res.MHTML = []byte(snap.Data)
		}
	}
	if req.PierceDOM {
		// Flatten shadow roots and same-origin iframes into the light DOM —
		// crawl4ai's shadow-dom/iframe parity. Mutates the live page, so it
		// stays opt-in.
		_, _ = page.Eval("() => eval(" + strconv.Quote(pierceDOMJS) + ")")
	}
	info, err := page.Info()
	if err != nil {
		return fmt.Errorf("page info: %w", err)
	}
	res.FinalURL = info.URL
	html, err := page.HTML()
	if err != nil {
		return fmt.Errorf("page html: %w", err)
	}
	res.HTML = []byte(html)
	if req.WantA11y {
		if snap, err := captureA11y(page, sess); err == nil {
			res.A11y = snap
		} else {
			res.Warnings = append(res.Warnings, "a11y snapshot failed on this engine: "+err.Error())
		}
	}
	if req.WantAgentTools {
		if v, err := page.Eval(agentToolsJS); err == nil && !v.Value.Nil() {
			res.WebMCP = true
			for _, t := range v.Value.Get("tools").Arr() {
				res.AgentTools = append(res.AgentTools, t.Str())
			}
		}
	}
	if cs, err := page.Cookies(nil); err == nil {
		res.Cookies = cookiesFromProto(cs)
	}
	return ctx.Err()
}
