package render

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

func TestConfigFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	def := configFromEnv(env(nil))
	if def.browsers != 2 || def.tabs != 8 || def.sessions != 8 || def.sessionTTL != 10*time.Minute || !def.headless {
		t.Fatalf("defaults = %+v", def)
	}
	got := configFromEnv(env(map[string]string{
		envBrowsers: "5", envTabs: "3", envSessions: "1", envSessionTTL: "90s", envHeadful: "true",
	}))
	if got.browsers != 5 || got.tabs != 3 || got.sessions != 1 || got.sessionTTL != 90*time.Second || got.headless {
		t.Fatalf("parsed = %+v", got)
	}
	bad := configFromEnv(env(map[string]string{
		envBrowsers: "0", envTabs: "-4", envSessions: "x", envSessionTTL: "-1s",
	}))
	if bad != def {
		t.Fatalf("invalid values must fall back to defaults, got %+v", bad)
	}
}

func TestBrowserKeyIdentity(t *testing.T) {
	cfg := config{headless: true}
	base := Request{Proxy: "http://p:1", Profile: "work", Stealth: true}
	k := browserKey(base, cfg)
	if k != browserKey(base, cfg) {
		t.Fatal("key must be deterministic")
	}
	for name, mutate := range map[string]func(*Request){
		"proxy":   func(r *Request) { r.Proxy = "http://other:2" },
		"profile": func(r *Request) { r.Profile = "other" },
		"stealth": func(r *Request) { r.Stealth = false },
		"skipTLS": func(r *Request) { r.SkipTLS = true },
	} {
		r := base
		mutate(&r)
		if browserKey(r, cfg) == k {
			t.Errorf("changing %s must change the pool key", name)
		}
	}
	if browserKey(base, config{headless: false}) == k {
		t.Error("headless option must be part of the key")
	}
	// Fields that don't affect a Lightpanda launch must not split its pool.
	l1 := browserKey(Request{Engine: "light", Proxy: "a"}, cfg)
	l2 := browserKey(Request{Engine: "lightpanda", Profile: "b"}, cfg)
	if l1 != l2 || l1.engine != "lightpanda" {
		t.Errorf("lightpanda keys diverge: %+v vs %+v", l1, l2)
	}
	if c := browserKey(Request{CDPURL: "ws://x/devtools"}, cfg); c.engine != "cdp" || c.endpoint != "ws://x/devtools" {
		t.Errorf("cdp key = %+v", c)
	}
}

func TestEngineName(t *testing.T) {
	t.Setenv("WEBX_RENDER_ENGINE", "")
	t.Setenv("WEBX_CDP_URL", "")
	cases := []struct {
		req  Request
		want string
	}{
		{Request{}, "chrome"},
		{Request{Engine: "light"}, "lightpanda"},
		{Request{Engine: "lightpanda"}, "lightpanda"},
		{Request{CDPURL: "ws://x"}, "cdp"},
		{Request{Engine: "light", CDPURL: "ws://x"}, "lightpanda"},
	}
	for _, c := range cases {
		if got := engineName(c.req); got != c.want {
			t.Errorf("engineName(%+v) = %s, want %s", c.req, got, c.want)
		}
	}
	t.Setenv("WEBX_RENDER_ENGINE", "light")
	if engineName(Request{}) != "lightpanda" {
		t.Error("env engine ignored")
	}
}

func TestSanitizeNameKeepsSafeAndDisambiguatesUnsafe(t *testing.T) {
	if sanitizeName("work-1_a") != "work-1_a" {
		t.Error("safe names must be unchanged (existing profiles keep working)")
	}
	if sanitizeName("") != "default" {
		t.Error("empty name")
	}
	a, b := sanitizeName("a/b"), sanitizeName("a_b")
	if a == b {
		t.Errorf("distinct names collided: %q", a)
	}
	if strings.ContainsAny(a, "/.\\") {
		t.Errorf("unsafe chars survived: %q", a)
	}
	if strings.Contains(sanitizeName("../../etc"), "..") {
		t.Error("path traversal survived")
	}
}

func TestCookieParamsHostOnlyUsesURL(t *testing.T) {
	exp := time.Unix(2_000_000_000, 0)
	in := []*http.Cookie{
		{Name: "host", Value: "1", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: exp},
		{Name: "dom", Value: "2", Domain: ".example.com"},
		{Name: "", Value: "skipped"},
		nil,
	}
	got := cookieParams(in, "https://app.example.com/x")
	if len(got) != 2 {
		t.Fatalf("got %d params", len(got))
	}
	host, dom := got[0], got[1]
	if host.Domain != "" || host.URL != "https://app.example.com/x" {
		t.Errorf("host-only cookie must be scoped by URL, not Domain: %+v", host)
	}
	if !host.Secure || !host.HTTPOnly || host.SameSite != proto.NetworkCookieSameSiteLax || host.Expires != 2_000_000_000 {
		t.Errorf("attributes lost: %+v", host)
	}
	if dom.Domain != ".example.com" || dom.URL != "" {
		t.Errorf("domain cookie must keep Domain and no URL: %+v", dom)
	}
}

func TestCookieParamsUnscopableSkipped(t *testing.T) {
	if got := cookieParams([]*http.Cookie{{Name: "x", Value: "1"}}, ""); len(got) != 0 {
		t.Fatalf("cookie with neither Domain nor URL must be skipped, got %+v", got)
	}
}

func TestCookiesFromProtoRoundTrip(t *testing.T) {
	got := cookiesFromProto([]*proto.NetworkCookie{
		{Name: "s", Value: "v", Domain: "d.com", Path: "/", Session: true, Expires: -1, SameSite: proto.NetworkCookieSameSiteStrict},
		{Name: "p", Value: "v", Domain: "d.com", Secure: true, HTTPOnly: true, Expires: 2_000_000_000},
	})
	if got[0].Expires.IsZero() == false || got[0].SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie: %+v", got[0])
	}
	if got[1].Expires.Unix() != 2_000_000_000 || !got[1].Secure || !got[1].HttpOnly {
		t.Errorf("persistent cookie: %+v", got[1])
	}
}

func TestIsTrackerHost(t *testing.T) {
	for host, want := range map[string]bool{
		"doubleclick.net":       true,
		"ad.doubleclick.net":    true,
		"AD.DoubleClick.NET":    true,
		"notdoubleclick.net":    false,
		"doubleclick.net.evil":  false,
		"example.com":           false,
		"connect.facebook.net":  true,
		"static.hotjar.com":     true,
		"hotjar.com.example.io": false,
	} {
		if got := isTrackerHost(host); got != want {
			t.Errorf("isTrackerHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestNewGuardNilWithoutRules(t *testing.T) {
	if newGuard(Request{}) != nil {
		t.Fatal("no rules must mean no interception (and no Fetch-domain cost)")
	}
	for _, r := range []Request{
		{BlockTrackers: true}, {BlockMedia: true},
		{AllowURL: func(context.Context, string) error { return nil }},
	} {
		if newGuard(r) == nil {
			t.Errorf("guard missing for %+v", r)
		}
	}
}

func TestGuardVerdictAdBlocking(t *testing.T) {
	g := newGuard(Request{BlockTrackers: true, BlockMedia: true})
	ctx := context.Background()
	cases := []struct {
		url   string
		rtype proto.NetworkResourceType
		block bool
	}{
		{"https://ad.doubleclick.net/x.js", proto.NetworkResourceTypeScript, true},
		{"https://example.com/logo.png", proto.NetworkResourceTypeImage, true},
		{"https://example.com/a.woff", proto.NetworkResourceTypeFont, true},
		{"https://example.com/app.css", proto.NetworkResourceTypeStylesheet, true},
		{"https://example.com/app.js", proto.NetworkResourceTypeScript, false},
		{"https://example.com/", proto.NetworkResourceTypeDocument, false},
		// Tracker name in the query string is not a tracker request.
		{"https://example.com/?ref=doubleclick.net", proto.NetworkResourceTypeDocument, false},
	}
	for _, c := range cases {
		if got := g.verdict(ctx, c.url, c.rtype) != nil; got != c.block {
			t.Errorf("verdict(%s, %s) blocked=%v, want %v", c.url, c.rtype, got, c.block)
		}
	}
	if g.enforcing() {
		t.Error("ad-blocking alone is not a security policy")
	}
}

func TestGuardVerdictPolicy(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	errPrivate := errors.New("private address")
	g := newGuard(Request{AllowURL: func(_ context.Context, raw string) error {
		mu.Lock()
		calls[raw]++
		mu.Unlock()
		if strings.Contains(raw, "169.254.169.254") || strings.Contains(raw, "10.0.0.1") {
			return errPrivate
		}
		return nil
	}})
	ctx := context.Background()
	doc := proto.NetworkResourceTypeDocument

	if !g.enforcing() {
		t.Fatal("AllowURL is a security policy")
	}
	if err := g.verdict(ctx, "https://example.com/", doc); err != nil {
		t.Fatalf("public url blocked: %v", err)
	}
	for _, u := range []string{"http://169.254.169.254/latest/meta-data", "http://10.0.0.1/admin"} {
		if err := g.verdict(ctx, u, proto.NetworkResourceTypeXHR); !errors.Is(err, errPrivate) {
			t.Errorf("%s not blocked: %v", u, err)
		}
	}
	// Local schemes never reach the network and skip the policy.
	for _, u := range []string{"data:text/html,hi", "blob:https://x/uuid", "about:blank"} {
		if err := g.verdict(ctx, u, doc); err != nil {
			t.Errorf("%s should pass: %v", u, err)
		}
		if calls[u] != 0 {
			t.Errorf("policy consulted for local scheme %s", u)
		}
	}
	// Verdicts are memoised per URL within a render.
	for i := 0; i < 5; i++ {
		_ = g.verdict(ctx, "http://10.0.0.1/admin", doc)
	}
	if calls["http://10.0.0.1/admin"] != 1 {
		t.Errorf("policy called %d times for one URL, want 1", calls["http://10.0.0.1/admin"])
	}
	// Unparsable URLs go to the policy rather than slipping through.
	if err := g.verdict(ctx, "http://%zz", doc); err != nil && !errors.Is(err, errPrivate) {
		t.Logf("unparsable url verdict: %v", err)
	}
	if calls["http://%zz"] != 1 {
		t.Error("unparsable URL must be vetted by the policy")
	}
}

func TestGuardPolicyPanicFailsClosed(t *testing.T) {
	g := newGuard(Request{AllowURL: func(context.Context, string) error { panic("policy bug") }})
	if err := g.verdict(context.Background(), "https://example.com/", proto.NetworkResourceTypeDocument); err == nil {
		t.Fatal("panicking policy must block")
	}
}

func TestGuardDoesNotCacheCancellation(t *testing.T) {
	var n int
	g := newGuard(Request{AllowURL: func(ctx context.Context, _ string) error {
		n++
		return ctx.Err()
	}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = g.verdict(ctx, "https://example.com/", proto.NetworkResourceTypeDocument)
	if err := g.verdict(context.Background(), "https://example.com/", proto.NetworkResourceTypeDocument); err != nil {
		t.Fatalf("cancelled verdict leaked into cache: %v", err)
	}
	if n != 2 {
		t.Fatalf("policy calls = %d, want 2", n)
	}
}

func TestGuardVerdictCacheBounded(t *testing.T) {
	g := newGuard(Request{AllowURL: func(context.Context, string) error { return nil }})
	for i := 0; i < maxVerdicts+10; i++ {
		_ = g.verdict(context.Background(), fmt.Sprintf("https://example.com/%d", i), proto.NetworkResourceTypeXHR)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.verdicts) > maxVerdicts {
		t.Fatalf("cache grew to %d", len(g.verdicts))
	}
}

func TestSessionStoreSweepAndCap(t *testing.T) {
	now := time.Unix(1000, 0)
	st := newSessionStore(2, time.Minute)
	st.now = func() time.Time { return now }
	mk := func(age time.Duration, busy bool) *pageSession {
		s := &pageSession{busy: make(chan struct{}, 1), lastUsed: now.Add(-age)}
		if busy {
			s.busy <- struct{}{}
		}
		return s
	}
	old, fresh, busyOld := mk(2*time.Minute, false), mk(10*time.Second, false), mk(2*time.Hour, true)
	st.m[sessionKey{name: "old"}] = old
	st.m[sessionKey{name: "fresh"}] = fresh
	st.m[sessionKey{name: "busy"}] = busyOld

	expired := st.sweepLocked(now)
	if len(expired) != 1 || expired[0] != old || !old.dead {
		t.Fatalf("sweep expired %v, want only the idle stale session", expired)
	}
	if _, ok := st.m[sessionKey{name: "busy"}]; !ok {
		t.Fatal("a session in use must never expire")
	}

	// Full store (fresh+busy = 2): the stalest idle one is evicted.
	ev, err := st.makeRoomLocked()
	if err != nil || len(ev) != 1 || ev[0] != fresh {
		t.Fatalf("makeRoom = %v, %v", ev, err)
	}
	// Full again with everything busy -> refuse rather than kill a live tab.
	st.m[sessionKey{name: "b2"}] = mk(0, true)
	if _, err := st.makeRoomLocked(); !errors.Is(err, errTooManySessions) {
		t.Fatalf("err = %v, want errTooManySessions", err)
	}
}

func TestSessionNamesAreOpaque(t *testing.T) {
	// Names that sanitize identically must remain distinct sessions.
	st := newSessionStore(8, time.Minute)
	st.m[sessionKey{name: "t1:work"}] = &pageSession{busy: make(chan struct{}, 1)}
	st.m[sessionKey{name: "t1_work"}] = &pageSession{busy: make(chan struct{}, 1)}
	if len(st.m) != 2 {
		t.Fatal("session names collided")
	}
	st.closeByName("t1:work")
	if _, ok := st.m[sessionKey{name: "t1_work"}]; !ok || len(st.m) != 1 {
		t.Fatal("closeByName must remove only the exact name")
	}
}

func TestSessionStoreCloseAllRefusesNewSessions(t *testing.T) {
	st := newSessionStore(2, time.Minute)
	st.m[sessionKey{name: "a"}] = &pageSession{busy: make(chan struct{}, 1)}
	st.closeAll(context.Background())
	if len(st.m) != 0 {
		t.Fatal("sessions survived closeAll")
	}
	_, _, err := st.open(context.Background(), sessionKey{name: "b"}, nil, nil)
	if !errors.Is(err, errShutdown) {
		t.Fatalf("open after shutdown: %v", err)
	}
}

func TestShotParams(t *testing.T) {
	full, p := shotParams(Request{})
	if !full || p.Format != "" {
		t.Errorf("default must be full-page PNG: full=%v fmt=%q", full, p.Format)
	}
	off := false
	full, p = shotParams(Request{ShotFullPage: &off, ShotQuality: 250})
	if full || p.Format != proto.PageCaptureScreenshotFormatJpeg || *p.Quality != 100 {
		t.Errorf("jpeg viewport: full=%v fmt=%q q=%v", full, p.Format, p.Quality)
	}
}

func TestScrollStepAndBudget(t *testing.T) {
	if scrollStep(Request{}) != 1200 || scrollStep(Request{ScrollBy: 300}) != 300 {
		t.Error("scrollStep")
	}
	if (Request{}).budget() != defaultBudget || (Request{Timeout: time.Second}).budget() != time.Second {
		t.Error("budget")
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Fatal("short sleep should complete")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, time.Minute) || time.Since(start) > time.Second {
		t.Fatal("cancelled sleep must return immediately")
	}
}

func TestKeyFor(t *testing.T) {
	for in, want := range map[string]input.Key{
		"enter": input.Enter, "RETURN": input.Enter, "esc": input.Escape, "down": input.ArrowDown,
	} {
		if k := keyFor(in); k == nil || *k != want {
			t.Errorf("keyFor(%q) = %v, want %v", in, k, want)
		}
	}
	if keyFor("nope") != nil {
		t.Error("unknown key must be nil")
	}
}

func TestRenderRemoteHonoursURLPolicy(t *testing.T) {
	deny := errors.New("denied")
	_, err := renderRemote(context.Background(), "http://127.0.0.1:1", Request{
		URL:      "http://169.254.169.254/",
		AllowURL: func(context.Context, string) error { return deny },
	})
	if !errors.Is(err, deny) {
		t.Fatalf("remote render must vet the initial URL, got %v", err)
	}
}

func TestRenderRecoversPanics(t *testing.T) {
	t.Setenv("WEBX_RENDER_URL", "")
	res, err := Render(context.Background(), Request{
		URL:      "https://example.com",
		AllowURL: func(context.Context, string) error { panic("policy exploded") },
	})
	if err == nil || res != nil {
		t.Fatalf("panic must surface as an error: %v %v", res, err)
	}
}

func TestSplitActionsEscapes(t *testing.T) {
	got := splitActions(`a|b\|c|d`)
	if len(got) != 3 || got[1] != `b\|c` {
		t.Fatalf("splitActions = %q", got)
	}
}
