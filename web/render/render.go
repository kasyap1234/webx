// Package render drives a real browser (Chrome via go-rod/CDP) to render
// JavaScript pages the HTTP fast path can't see — the "chrome" tier behind
// the fetch pipeline's escalation model.
//
// Chrome is discovered via go-rod's launcher (system Chrome, or downloaded
// to ~/.cache/rod on first use). A lighter deployment can delegate to a
// remote render endpoint instead — set WEBX_RENDER_URL to any service that
// accepts {url, wait_ms} POST and returns rendered HTML (including our own
// `webx serve --with-render`).
//
// Browsers are pooled (LRU, WEBX_RENDER_BROWSERS, default 2) and concurrent
// pages are bounded (WEBX_RENDER_TABS, default 8); named page sessions are
// capped (WEBX_RENDER_SESSIONS) and expire when idle (WEBX_RENDER_SESSION_TTL).
// Call Shutdown on process exit. Request.AllowURL is the SSRF hook.
package render

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// Action is one browser step — the pipe-separated mini-language agents can
// script: "click:.accept | wait:.quote | type:#q=golang | fill:@e3=me@x.com |
// get:@e1 | hover:.menu | press:enter | sleep:400 | scroll |
// eval:window.scrollTo(0,9999) | screenshot". Targets take @eN a11y refs
// (page sessions) or CSS selectors; clicks occlusion-check first.
type Action struct {
	Op   string `json:"op"`   // wait|click|type|fill|get|hover|press|sleep|scroll|eval|act|screenshot
	Arg  string `json:"arg"`  // selector / key / ms / js
	Arg2 string `json:"arg2"` // second operand (type's text)
}

// ParseActions compiles a " | "-separated action spec. Unknown ops error —
// silently skipping a "click" the caller intended would be worse.
// A literal pipe inside an argument escapes as \| (e.g. eval:x==='a|b').
func ParseActions(spec string) ([]Action, error) {
	var out []Action
	for _, part := range splitActions(spec) {
		part = unescapePipe(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		op, arg, _ := strings.Cut(part, ":")
		op = strings.ToLower(strings.TrimSpace(op))
		a := Action{Op: op}
		switch op {
		case "wait", "click", "press", "eval", "act", "get", "hover":
			a.Arg = strings.TrimSpace(arg)
			if a.Arg == "" {
				return nil, fmt.Errorf("action %q needs an argument", op)
			}
		case "type", "fill":
			sel, text, ok := strings.Cut(arg, "=")
			if !ok || strings.TrimSpace(sel) == "" {
				return nil, fmt.Errorf("%s needs \"sel=text\": %q", op, part)
			}
			a.Arg, a.Arg2 = strings.TrimSpace(sel), text
		case "sleep":
			ms, err := strconv.Atoi(strings.TrimSpace(arg))
			if err != nil || ms < 0 {
				return nil, fmt.Errorf("sleep needs ms: %q", arg)
			}
			a.Arg = strconv.Itoa(ms)
		case "scroll", "screenshot":
			// no args
		default:
			return nil, fmt.Errorf("unknown action %q (want wait|click|type|fill|get|hover|press|sleep|scroll|eval|act|screenshot)", op)
		}
		out = append(out, a)
	}
	return out, nil
}

// splitActions splits on unescaped '|' — \| inside an arg (JS in eval:,
// pipes in CSS selectors like [data-x="a|b"]) doesn't end the action.
func splitActions(spec string) []string {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(spec); i++ {
		if spec[i] == '\\' && i+1 < len(spec) && spec[i+1] == '|' {
			cur.WriteByte('\\')
			cur.WriteByte('|')
			i++
			continue
		}
		if spec[i] == '|' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(spec[i])
	}
	parts = append(parts, cur.String())
	return parts
}

func unescapePipe(s string) string {
	return strings.ReplaceAll(s, `\|`, `|`)
}

// Request configures one page render.
type Request struct {
	URL        string
	WaitFor    string        // CSS selector to wait for ("" -> wait for network-idle)
	Scrolls    int           // scroll-to-bottom passes for infinite/virtual pages
	Timeout    time.Duration // total render budget, 0 -> 30s
	Cookies    []*http.Cookie
	Actions    []Action // run after load+wait, before HTML capture
	Proxy      string   // http://user:pass@host:port — Chrome --proxy-server
	Screenshot bool     // capture an image into Result.Screenshot
	// ShotFullPage nil → full-page capture (webx's historic default);
	// &false → viewport-only (Firecrawl screenshot_options.full_page).
	ShotFullPage *bool
	// ShotQuality 1..100 switches the format to JPEG at that quality —
	// ~10× smaller than PNG for agents that only need to *see* the page.
	ShotQuality int
	// ViewportW/H emulate an exact viewport before rendering
	// (screenshot_options.viewport / responsive-layout checks). 0 →
	// default (or Mobile's 390×844 when Mobile is set).
	ViewportW      int
	ViewportH      int
	Stealth        bool    // patch webdriver/plugins/chrome fingerprints
	Profile        string  // persistent profile name under ~/.webx/profiles/ — logins+localStorage survive
	BlockTrackers  bool    // drop known tracker/ad requests (crawl4ai avoid_ads)
	BlockMedia     bool    // drop image/font/media/stylesheet requests (text_mode)
	Mobile         bool    // emulate a phone viewport + UA
	Locale         string  // e.g. "fr-FR" — Accept-Language + navigator.language
	Timezone       string  // e.g. "Europe/Paris" — CDP timezone override
	NetworkCapture bool    // record XHR/fetch traffic into Result.NetworkRequests
	ConsoleCapture bool    // record console.* messages into Result.Console
	PDF            bool    // capture the page as PDF (CDP print)
	MHTML          bool    // capture a single-file archive (Page.captureSnapshot)
	SkipTLS        bool    // ignore certificate errors
	CDPURL         string  // connect to a running Chrome via ws://…/devtools/browser/…
	PageSession    string  // named live tab — persists across renders for multi-step flows
	PierceDOM      bool    // flatten shadow roots + same-origin iframes into HTML
	ScrollSelector string  // scroll this element instead of the window (virtual lists)
	ScrollBy       float64 // px per scroll pass (0 -> viewport height)
	WantA11y       bool    // accessibility snapshot → Result.A11y (+ @eN refs for sessions)
	WantAgentTools bool    // probe navigator.modelContext (WebMCP) → Result.AgentTools
	Engine         string  // "light"/"lightpanda" → Lightpanda over CDP (default chrome)
	// ResolveAct turns a natural-language action into an element index
	// from the act-candidate dump (LLM-backed; nil = act: errors honestly).
	ResolveAct func(ctx context.Context, candidates, instruction string) (int, error)
	// AllowURL, when set, vets every network request the page makes —
	// the main document, iframes, subresources, XHR/fetch and each redirect
	// hop — before it leaves the browser; a non-nil error blocks the request.
	// It is the SSRF boundary for multi-tenant servers: reject private,
	// loopback and metadata addresses here. WebSockets cannot be vetted by
	// the CDP Fetch domain, so they are disabled while a policy is set. The
	// callback runs concurrently, must be safe for that, and fails closed
	// (a panic blocks the request). Honoured by local browsers only; the
	// remote render service is checked for the initial URL alone.
	AllowURL func(ctx context.Context, rawURL string) error
}

// NetRequest is one observed page network request — the "find the real
// JSON API this SPA calls" output for agents.
type NetRequest struct {
	Method       string `json:"method"`
	URL          string `json:"url"`
	ResourceType string `json:"type,omitempty"`
	Status       int    `json:"status,omitempty"`
	MimeType     string `json:"mime,omitempty"`
}

// Result is the rendered DOM plus harvested cookies.
type Result struct {
	URL             string
	FinalURL        string
	HTML            []byte
	Cookies         []*http.Cookie
	Screenshot      []byte // PNG when requested via action or flag
	PDF             []byte // page→PDF when requested
	MHTML           []byte // single-file archive when requested
	ActionReturns   []any  // return values of eval actions, in order
	NetworkRequests []NetRequest
	Console         []string
	A11y            string   // accessibility tree snapshot (WantA11y)
	WebMCP          bool     // navigator.modelContext detected
	AgentTools      []string // WebMCP tool names when listable
	Engine          string   // backend used — chrome|cdp|lightpanda
	Warnings        []string // engine/fidelity caveats for the caller
}

// Render returns fully-rendered HTML. Order of backends:
//  1. WEBX_RENDER_URL — remote render service (keeps the binary Chrome-free)
//  2. local Chrome via go-rod (system Chrome or ~/.cache/rod download)
//
// A panic anywhere below (rod's Must* family, CDP decoding bugs) is returned
// as an error. Cancel ctx to abort; Request.Timeout narrows the deadline.
func Render(ctx context.Context, req Request) (res *Result, err error) {
	defer recoverPanic(&err)
	if base := os.Getenv("WEBX_RENDER_URL"); base != "" {
		return renderRemote(ctx, base, req)
	}
	return renderLocal(ctx, req)
}

// Available reports whether any render backend is configured.
func Available() bool {
	if os.Getenv("WEBX_RENDER_URL") != "" {
		return true
	}
	if chromeAvailable() {
		return true
	}
	if _, ok := lightpandaBinary(); ok {
		return true // engine=light available
	}
	return false // will trigger a browser download on first render
}

// ── remote render service ────────────────────────────────────────────────────

var remoteClient = &http.Client{Timeout: 60 * time.Second}

// renderRemote POSTs {url,wait_ms,scrolls} to WEBX_RENDER_URL and expects
// {final_url, html} or a bare HTML body — our own serve's /render speaks the
// former; Browserless-style endpoints can be adapted by wrapping.
func renderRemote(ctx context.Context, base string, req Request) (*Result, error) {
	if req.AllowURL != nil && req.URL != "" {
		if err := req.AllowURL(ctx, req.URL); err != nil {
			return nil, fmt.Errorf("blocked %s: %w", req.URL, err)
		}
	}
	waitMs := int64(3000)
	if req.Timeout > 0 {
		waitMs = req.Timeout.Milliseconds()
	}
	payload, _ := json.Marshal(map[string]any{
		"url": req.URL, "wait_ms": waitMs, "scrolls": req.Scrolls, "wait_for": req.WaitFor,
		"actions": req.Actions, "screenshot": req.Screenshot,
		"stealth": req.Stealth, "profile": req.Profile,
		"block_ads": req.BlockTrackers, "text_mode": req.BlockMedia,
		"mobile": req.Mobile, "locale": req.Locale, "timezone": req.Timezone,
		"capture_network": req.NetworkCapture, "capture_console": req.ConsoleCapture,
		"pdf": req.PDF, "mhtml": req.MHTML, "skip_tls": req.SkipTLS,
		"page_session": req.PageSession, "pierce_dom": req.PierceDOM,
		"scroll_selector": req.ScrollSelector, "scroll_by": req.ScrollBy,
		"a11y": req.WantA11y, "agent_tools": req.WantAgentTools,
		"engine": req.Engine,
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/render", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := remoteClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("render service %s: %w", base, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("render service: status %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	}
	var out struct {
		FinalURL      string       `json:"final_url"`
		HTML          string       `json:"html"`
		Screenshot    string       `json:"screenshot"` // base64 PNG
		PDFB64        string       `json:"pdf_b64"`
		MHTML         string       `json:"mhtml"`
		Network       []NetRequest `json:"network"`
		Console       []string     `json:"console"`
		ActionReturns []any        `json:"action_returns"`
		A11y          string       `json:"a11y"`
		WebMCP        bool         `json:"webmcp"`
		AgentTools    []string     `json:"agent_tools"`
		Engine        string       `json:"engine"`
		Warnings      []string     `json:"warnings"`
	}
	if err := json.Unmarshal(body, &out); err == nil && out.HTML != "" {
		fu := out.FinalURL
		if fu == "" {
			fu = req.URL
		}
		res := &Result{URL: req.URL, FinalURL: fu, HTML: []byte(out.HTML),
			NetworkRequests: out.Network, Console: out.Console, ActionReturns: out.ActionReturns,
			A11y: out.A11y, WebMCP: out.WebMCP, AgentTools: out.AgentTools,
			Engine: out.Engine, Warnings: out.Warnings}
		if out.Screenshot != "" {
			res.Screenshot, _ = base64.StdEncoding.DecodeString(out.Screenshot)
		}
		if out.PDFB64 != "" {
			res.PDF, _ = base64.StdEncoding.DecodeString(out.PDFB64)
		}
		res.MHTML = []byte(out.MHTML)
		if req.AllowURL != nil {
			res.Warnings = append(res.Warnings,
				"URL policy applied to the initial URL only; the remote render service must enforce subresource policy")
		}
		return res, nil
	}
	return &Result{URL: req.URL, FinalURL: req.URL, HTML: body}, nil
}

// pierceDOMJS is evaluated on the page to flatten shadow roots and
// same-origin iframes into light DOM before HTML capture. Shadow content
// lands in <div data-webx-shadow>, iframes in <div data-webx-iframe> —
// markers survive into the markdown so agents see the boundary.
const pierceDOMJS = `(() => {
  const expandShadow = (root, depth) => {
    if (depth > 4) return;
    root.querySelectorAll('*').forEach(el => {
      if (el.shadowRoot) {
        const div = document.createElement('div');
        div.setAttribute('data-webx-shadow', '1');
        div.innerHTML = el.shadowRoot.innerHTML;
        el.appendChild(div);
        expandShadow(el.shadowRoot, depth + 1);
      }
    });
  };
  expandShadow(document, 0);
  document.querySelectorAll('iframe').forEach(f => {
    try {
      const d = f.contentDocument;
      if (d && d.body && d.body.innerHTML.trim()) {
        const div = document.createElement('div');
        div.setAttribute('data-webx-iframe', f.src || 'about:blank');
        div.innerHTML = d.body.innerHTML;
        f.replaceWith(div);
      }
    } catch (e) { /* cross-origin — leave the frame as-is */ }
  });
  return true;
})()`

// runActions executes the action list on the page; returns a PNG if any
// screenshot action ran. Each step is best-effort bounded by the render
// timeout so a dead selector can't hang the whole render. eval values land
// in res.ActionReturns (Firecrawl javascriptReturns parity).
func runActions(ctx context.Context, page *rod.Page, req Request, sess *pageSession, budget time.Duration, res *Result) ([]byte, error) {
	var png []byte
	per := budget / 4 // one action gets at most a quarter of the render budget
	if per <= 0 {
		per = 5 * time.Second
	}
	for i, a := range req.Actions {
		actx, cancel := context.WithTimeout(ctx, per)
		p := page.Context(actx)
		var err error
		switch a.Op {
		case "wait":
			err = p.WaitElementsMoreThan(a.Arg, 0)
		case "click":
			err = func() error {
				el, e := resolveElement(p, sess, a.Arg)
				if e != nil {
					return e
				}
				return clickElement(p, el, "click:"+a.Arg)
			}()
		case "act":
			err = act(ctx, p, req, a.Arg)
		case "type", "fill":
			err = func() error {
				el, e := resolveElement(p, sess, a.Arg)
				if e != nil {
					return e
				}
				return el.Input(a.Arg2)
			}()
		case "get":
			err = func() error {
				el, e := resolveElement(p, sess, a.Arg)
				if e != nil {
					return e
				}
				text, e := el.Text()
				if e == nil && res != nil {
					res.ActionReturns = append(res.ActionReturns, text)
				}
				return e
			}()
		case "hover":
			err = func() error {
				el, e := resolveElement(p, sess, a.Arg)
				if e != nil {
					return e
				}
				return el.Hover()
			}()
		case "press":
			if k := keyFor(a.Arg); k != nil {
				err = p.Keyboard.Press(*k)
			} else {
				err = fmt.Errorf("unknown key %q (enter|tab|esc|backspace|space|up|down)", a.Arg)
			}
		case "sleep":
			ms, _ := strconv.Atoi(a.Arg)
			if !sleepCtx(ctx, time.Duration(ms)*time.Millisecond) {
				err = ctx.Err()
			}
		case "scroll":
			err = scrollPass(actx, p, Request{})
		case "eval":
			// rod.Eval compiles js as a function to .apply() — a bare
			// expression like "document.title" isn't callable. eval() inside
			// a real function handles expressions AND statements.
			var v *proto.RuntimeRemoteObject
			v, err = p.Eval("() => eval(" + strconv.Quote(a.Arg) + ")")
			if err == nil && res != nil {
				res.ActionReturns = append(res.ActionReturns, v.Value.Val())
			}
		case "screenshot":
			full, params := shotParams(req)
			png, err = p.Screenshot(full, params)
		}
		cancel()
		if err != nil {
			return png, fmt.Errorf("step %d (%s %s): %w", i+1, a.Op, a.Arg, err)
		}
	}
	return png, nil
}

// shotParams resolves screenshot options into (fullPage, CDP params).
// Default is the historic full-page PNG; ShotFullPage=false gives the
// viewport-only shot, ShotQuality>0 switches to JPEG.
func shotParams(req Request) (bool, *proto.PageCaptureScreenshot) {
	full := true
	if req.ShotFullPage != nil {
		full = *req.ShotFullPage
	}
	p := &proto.PageCaptureScreenshot{}
	if req.ShotQuality > 0 {
		p.Format = proto.PageCaptureScreenshotFormatJpeg
		q := min(req.ShotQuality, 100)
		p.Quality = &q
	}
	return full, p
}

// keyFor maps friendly names to rod keys ("enter" → input.Enter).
func keyFor(name string) *input.Key {
	switch strings.ToLower(name) {
	case "enter", "return":
		return &input.Enter
	case "tab":
		return &input.Tab
	case "escape", "esc":
		return &input.Escape
	case "backspace":
		return &input.Backspace
	case "space":
		return &input.Space
	case "arrowdown", "down":
		return &input.ArrowDown
	case "arrowup", "up":
		return &input.ArrowUp
	}
	return nil
}

// ── stealth / emulation / interception ───────────────────────────────────────

// stealthJS neutralizes the DOM-level headless fingerprints bot checks
// read. Applied via EvalOnNewDocument so it runs before any page script.
// Kept tight — every patch is a detection surface of its own.
const stealthJS = `
Object.defineProperty(navigator, 'webdriver', {get: () => undefined});
if (!window.chrome) window.chrome = {runtime: {}, loadTimes: () => {}, csi: () => {}};
Object.defineProperty(navigator, 'plugins', {get: () => {
	const p = [{name:'PDF Viewer'},{name:'Chrome PDF Viewer'},{name:'Chromium PDF Viewer'},{name:'Microsoft Edge PDF Viewer'},{name:'WebKit built-in PDF'}];
	p.item = (i) => p[i]; p.namedItem = (n) => p.find(x => x.name === n) || null;
	p.refresh = () => {};
	return p;
}});
Object.defineProperty(navigator, 'languages', {get: () => ['en-US', 'en']});
if (navigator.permissions && navigator.permissions.query) {
	const orig = navigator.permissions.query.bind(navigator.permissions);
	navigator.permissions.query = (p) => p && p.name === 'notifications'
		? Promise.resolve({state: typeof Notification !== 'undefined' ? Notification.permission : 'default'})
		: orig(p);
}
// WebGL vendor/renderer — headless reports SwiftShader, real Chrome a GPU.
for (const proto of [WebGLRenderingContext.prototype, window.WebGL2RenderingContext && WebGL2RenderingContext.prototype]) {
	if (!proto) continue;
	const orig = proto.getParameter;
	proto.getParameter = function(p) {
		if (p === 37445) return 'Intel Inc.';
		if (p === 37446) return 'Intel Iris OpenGL Engine';
		return orig.call(this, p);
	};
}
// Chrome hairline feature-detect: real browsers expose connection.rtt.
if (navigator.connection && navigator.connection.rtt === undefined) {
	Object.defineProperty(navigator.connection, 'rtt', {get: () => 100});
}
`

const mobileUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) " +
	"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"

// ── session cookie bridging ──────────────────────────────────────────────────

// HarvestCookies returns the cookies a rendered page set — callers drop
// them into a session jar so a cf_clearance solved in Chrome is reusable
// by the HTTP path.
func HarvestCookies(res *Result) []*http.Cookie {
	if res == nil {
		return nil
	}
	return res.Cookies
}
