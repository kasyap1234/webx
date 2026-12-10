package render

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
)

// runtime is the process-wide render state: configuration, the browser pool,
// the tab semaphore and the page-session store. It is created on first use so
// importing the package costs nothing.
type runtime struct {
	cfg      config
	browsers *pool
	tabs     semaphore
	sessions *sessionStore
}

var (
	rtOnce sync.Once
	rt     *runtime
)

func getRuntime() *runtime {
	rtOnce.Do(func() {
		cfg := configFromEnv(os.Getenv)
		rt = &runtime{
			cfg:      cfg,
			browsers: newPool(cfg.browsers, launchBrowser),
			tabs:     newSemaphore(cfg.tabs),
			sessions: newSessionStore(cfg.sessions, cfg.sessionTTL),
		}
	})
	return rt
}

// Shutdown closes every page session and browser the package opened —
// Chrome processes are closed and reaped, Lightpanda children are killed and
// waited on. Call it once on process exit; renders started afterwards fail
// with an error. It returns ctx.Err() if cleanup outlived ctx (the remaining
// closes keep running in the background).
func Shutdown(ctx context.Context) error {
	r := getRuntime()
	r.sessions.closeAll(ctx)
	return r.browsers.shutdown(ctx)
}

// CloseBrowser releases the pooled browsers (server shutdown).
//
// Deprecated: use Shutdown, which accepts a deadline.
func CloseBrowser() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = Shutdown(ctx)
}

// browserKey derives the pool identity of a request. An explicit CDP attach wins
// over everything, then the Lightpanda engine, then a launched Chrome.
func browserKey(req Request, cfg config) poolKey {
	if cdp := cdpEndpoint(req); cdp != "" {
		return poolKey{engine: "cdp", endpoint: cdp}
	}
	if engineName(req) == "lightpanda" {
		return poolKey{engine: "lightpanda", endpoint: os.Getenv("WEBX_LIGHTPANDA_URL")}
	}
	return poolKey{
		engine: "chrome", endpoint: os.Getenv("WEBX_CHROME_BIN"),
		proxy: req.Proxy, profile: req.Profile,
		stealth: req.Stealth, skipTLS: req.SkipTLS, headless: cfg.headless,
	}
}

func cdpEndpoint(req Request) string {
	if req.CDPURL != "" {
		return req.CDPURL
	}
	return os.Getenv("WEBX_CDP_URL")
}

// launchBrowser is the pool's launchFunc: it dispatches on the engine.
func launchBrowser(ctx context.Context, key poolKey) (handle, error) {
	switch key.engine {
	case "cdp":
		return attachCDP(ctx, key.endpoint)
	case "lightpanda":
		return launchLightpanda(ctx)
	default:
		return launchChrome(ctx, key)
	}
}

// browserHandle adapts a rod.Browser (plus the process behind it) to handle.
type browserHandle struct {
	browser *rod.Browser
	cancel  context.CancelFunc
	stop    func() // releases the process / profile; nil for attached browsers
	once    sync.Once
}

func (h *browserHandle) Alive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := h.browser.Context(ctx).Version()
	return err == nil
}

// Close is idempotent.
func (h *browserHandle) Close() error {
	h.once.Do(func() {
		if h.stop != nil {
			h.stop()
		}
		h.cancel()
	})
	return nil
}

// connect dials controlURL with a browser bound to a cancelable context so
// Close also tears down the CDP event loops.
func connect(ctx context.Context, controlURL string) (*rod.Browser, context.CancelFunc, error) {
	bctx, cancel := context.WithCancel(ctx)
	b := rod.New().Context(bctx).ControlURL(controlURL)
	if err := b.Connect(); err != nil {
		cancel()
		return nil, nil, err
	}
	return b, cancel, nil
}

// attachCDP connects to an already-running browser (WEBX_CDP_URL /
// Request.CDPURL). We never close a browser we didn't launch — Close only
// drops our connection.
func attachCDP(ctx context.Context, endpoint string) (handle, error) {
	b, cancel, err := connect(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("cdp connect %s: %w", endpoint, err)
	}
	return &browserHandle{browser: b, cancel: cancel}, nil
}

// launchChrome starts a Chrome through go-rod's launcher.
func launchChrome(ctx context.Context, key poolKey) (handle, error) {
	l := launcher.New().
		Context(ctx).
		Headless(key.headless).
		Leakless(true).
		Set("no-sandbox"). // containers/CI need it; harmless on desktop
		Set("disable-gpu").
		Set("disable-dev-shm-usage")
	if key.endpoint != "" {
		l = l.Bin(key.endpoint)
	}
	if key.proxy != "" {
		l = l.Proxy(key.proxy)
	}
	ephemeral := key.profile == ""
	if !ephemeral {
		// Persistent user-data dir — cookies, localStorage and login state
		// survive across renders and process restarts.
		dir := filepath.Join(profileRoot(), sanitizeName(key.profile))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("profile dir: %w", err)
		}
		l = l.UserDataDir(dir)
	}
	if key.skipTLS {
		l = l.Set("ignore-certificate-errors")
	}
	if key.stealth {
		// Headless-markers that fingerprint checks key on.
		l = l.Set("disable-blink-features", "AutomationControlled")
	}
	controlURL, err := l.Launch()
	if err != nil {
		return nil, fmt.Errorf("chrome launch: %w", err)
	}
	b, cancel, err := connect(ctx, controlURL)
	if err != nil {
		l.Kill()
		return nil, fmt.Errorf("chrome connect: %w", err)
	}
	return &browserHandle{browser: b, cancel: cancel, stop: func() {
		_ = b.Close()
		reap(l, ephemeral)
	}}, nil
}

// reap waits for an ephemeral Chrome to exit (killing it if it lingers) and
// removes its temp profile via launcher.Cleanup. A persistent profile is not
// ours to delete, and Chrome exits on Browser.close by itself.
func reap(l *launcher.Launcher, ephemeral bool) {
	if !ephemeral {
		return
	}
	exited := make(chan struct{})
	go func() {
		l.Cleanup() // blocks until the process exits
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		l.Kill()
		<-exited
	}
}

func profileRoot() string {
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".webx", "profiles")
	}
	return ".webx-profiles"
}

var badName = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// sanitizeName maps a profile name to a safe directory name. Names that are
// already safe are kept verbatim (existing profiles keep working); anything
// else gets a hash suffix so "a/b" and "a_b" can't share a login.
func sanitizeName(s string) string {
	if s == "" {
		return "default"
	}
	clean := badName.ReplaceAllString(s, "_")
	if clean == s {
		return s
	}
	return clean + "-" + shortHash(s)
}

// chromeAvailable reports whether a local Chrome can be launched without a
// download — Available()'s browser half, reused by tests to skip cleanly.
func chromeAvailable() bool {
	if os.Getenv("WEBX_CHROME_BIN") != "" {
		return true
	}
	_, ok := launcher.LookPath()
	return ok
}

// lightpandaBinary resolves the lightpanda executable: PATH, then the
// `webx install lightpanda` location.
func lightpandaBinary() (string, bool) {
	if p, err := exec.LookPath("lightpanda"); err == nil {
		return p, true
	}
	if h, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(h, ".webx", "bin", "lightpanda")
		if _, err := os.Stat(cand); err == nil {
			return cand, true
		}
	}
	return "", false
}
