package render

// lightpanda.go — the "light" render engine. Lightpanda (the Zig headless
// browser built for agents — ~16x lighter than Chrome, ~9x faster) speaks
// CDP, so the whole session/action pipeline rides it unchanged via ControlURL.
// Fidelity is lower — parts of CDP and the web platform are unimplemented —
// so it's opt-in (--engine=light / WEBX_RENDER_ENGINE=light) and every
// document carries a render-engine warning.
import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// engineName reports which backend a request will use — for Result.Engine
// and honest warnings (explicit CDP attach counts as its own engine).
func engineName(req Request) string {
	e := req.Engine
	if e == "" {
		e = os.Getenv("WEBX_RENDER_ENGINE")
	}
	if e == "light" || e == "lightpanda" {
		return "lightpanda"
	}
	if cdpEndpoint(req) != "" {
		return "cdp"
	}
	return "chrome"
}

// launchLightpanda attaches to a Lightpanda CDP server: explicit
// WEBX_LIGHTPANDA_URL, then a server already on :9222, then a spawned
// `lightpanda serve` on a free port. A child we spawned is killed and waited
// on when the handle closes; attached servers are left running.
func launchLightpanda(ctx context.Context) (handle, error) {
	ws, cmd, err := lightCDP(ctx)
	if err != nil {
		return nil, err
	}
	b, cancel, err := connect(ctx, ws)
	if err != nil {
		stopChild(cmd)
		return nil, fmt.Errorf("lightpanda connect %s: %w", ws, err)
	}
	return &browserHandle{browser: b, cancel: cancel, stop: func() {
		_ = b.Close()
		stopChild(cmd)
	}}, nil
}

func lightCDP(ctx context.Context) (ws string, cmd *exec.Cmd, err error) {
	if ep := os.Getenv("WEBX_LIGHTPANDA_URL"); ep != "" {
		ws, _, err = cdpVersion(ctx, ep)
		return ws, nil, err
	}
	if ws, err := probeLightpanda(ctx, "http://127.0.0.1:9222"); err == nil {
		return ws, nil, nil
	}
	bin, ok := lightpandaBinary()
	if !ok {
		return "", nil, fmt.Errorf("engine=light needs lightpanda — `webx install lightpanda`, brew, or set WEBX_LIGHTPANDA_URL to a running server")
	}
	port, err := freePort()
	if err != nil {
		return "", nil, err
	}
	cmd = exec.Command(bin, "serve", "--host", "127.0.0.1", "--port", port, "--log-level", "error")
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("lightpanda serve: %w", err)
	}
	base := "http://127.0.0.1:" + port
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ws, err := probeLightpanda(ctx, base); err == nil {
			return ws, cmd, nil
		}
		if !sleepCtx(ctx, 150*time.Millisecond) {
			break
		}
	}
	stopChild(cmd)
	return "", nil, fmt.Errorf("lightpanda did not open CDP on :%s", port)
}

// stopChild kills and reaps a process we spawned; nil-safe and idempotent
// (a second Wait just returns an error we ignore).
func stopChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// probeLightpanda resolves a base URL's ws endpoint and only accepts it when
// /json/version identifies the browser as Lightpanda — a Chrome devtools
// listener on :9222 must not be silently hijacked as the "light" engine.
func probeLightpanda(ctx context.Context, base string) (string, error) {
	ws, browser, err := cdpVersion(ctx, base)
	if err != nil {
		return "", err
	}
	if !strings.Contains(strings.ToLower(browser), "lightpanda") {
		return "", fmt.Errorf("%s is %q, not lightpanda", base, browser)
	}
	return ws, nil
}

var cdpProbeClient = &http.Client{Timeout: 3 * time.Second}

// cdpVersion resolves a CDP endpoint to its browser websocket URL. ws://
// inputs pass through; http(s):// queries /json/version.
func cdpVersion(ctx context.Context, base string) (ws, browser string, err error) {
	if strings.HasPrefix(base, "ws://") || strings.HasPrefix(base, "wss://") {
		return base, "", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/json/version", nil)
	if err != nil {
		return "", "", err
	}
	resp, err := cdpProbeClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var v struct {
		Browser string `json:"Browser"`
		WS      string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.WS == "" {
		return "", "", fmt.Errorf("no webSocketDebuggerUrl at %s", base)
	}
	return v.WS, v.Browser, nil
}

func freePort() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("lightpanda: no free port: %w", err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port), nil
}

// sleepCtx waits d or until ctx is done; it reports whether the full wait
// elapsed. Replaces time.Sleep everywhere so deadlines cut waits short.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
