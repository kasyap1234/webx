package fetch

// renderbridge.go — glue between the fetch pipeline and web/render: map a
// FetchRequest onto a render.Request, and turn rendered HTML back into a
// Document through the same extraction cascade.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kasyap1234/webx/web/render"
)

// req2render maps a FetchRequest onto a render.Request, pulling session
// cookies so a warmed jar (cf_clearance, login) rides into the browser.
func req2render(freq FetchRequest, jar *sessionJar) render.Request {
	req := render.Request{
		URL:            freq.URL,
		WaitFor:        freq.WaitFor,
		Scrolls:        freq.Scrolls,
		Timeout:        freq.Timeout,
		Proxy:          freq.Proxy,
		Screenshot:     freq.Screenshot,
		ShotFullPage:   freq.ShotFullPage,
		ShotQuality:    freq.ShotQuality,
		ViewportW:      freq.ViewportW,
		ViewportH:      freq.ViewportH,
		Stealth:        freq.Stealth,
		Profile:        freq.Profile,
		BlockTrackers:  freq.BlockTrackers,
		BlockMedia:     freq.BlockMedia,
		Mobile:         freq.Mobile,
		Locale:         freq.Locale,
		Timezone:       freq.Timezone,
		NetworkCapture: freq.NetworkCapture,
		ConsoleCapture: freq.ConsoleCapture,
		PDF:            freq.WantPDF,
		MHTML:          freq.WantMHTML,
		SkipTLS:        freq.SkipTLS,
		PageSession:    freq.PageSession,
		PierceDOM:      freq.PierceDOM,
		ScrollSelector: freq.ScrollSelector,
		ScrollBy:       freq.ScrollBy,
		WantA11y:       freq.WantA11y,
		WantAgentTools: freq.WantAgentReady, // WebMCP probe rides agent_ready
		Engine:         freq.RenderEngine,
		ResolveAct:     llmActResolver,
	}
	if freq.Policy != nil {
		req.AllowURL = freq.Policy.CheckURL // vet subresources, iframes, redirects
	}
	if freq.Actions != "" {
		req.Actions, _ = render.ParseActions(freq.Actions) // validated by caller
	}
	u, err := url.Parse(freq.URL)
	if err != nil {
		return req
	}
	if jar != nil {
		req.Cookies = jar.Cookies(u)
	}
	if loaded, err := freq.importedCookies(); err == nil {
		req.Cookies = append(req.Cookies, cookiesFor(loaded, u)...)
	}
	return req
}

// importedCookies loads the request's Netscape-format cookies — inline text
// wins over a file path. Empty when neither is set.
func (freq FetchRequest) importedCookies() ([]*http.Cookie, error) {
	switch {
	case freq.CookieText != "":
		return ParseCookies(freq.CookieText, "request")
	case freq.CookieFile != "":
		return LoadCookieFile(freq.CookieFile)
	}
	return nil, nil
}

// renderPage is a var so tests can stub the browser — auto-render
// escalation logic is verifiable without Chrome.
var renderPage = func(ctx context.Context, req render.Request) (*render.Result, error) {
	if req.Timeout <= 0 {
		req.Timeout = defaultTimeout
	}
	return render.Render(ctx, req)
}

var actIndexRe = regexp.MustCompile(`\d+`)

// llmActResolver answers "which element index?" for act: actions — the
// model only sees the numbered candidate list, never raw HTML.
func llmActResolver(ctx context.Context, candidates, instruction string) (int, error) {
	if llmBase() == "" {
		return 0, fmt.Errorf("act needs an LLM — set WEBX_LLM_BASE (+WEBX_LLM_KEY)")
	}
	out, err := LLMChat(ctx,
		"You resolve browser instructions to element indices. Reply with ONLY the integer index of the best matching element, nothing else.",
		"Interactive elements (idx tag role \"text\"):\n"+candidates+"\n\nInstruction: "+instruction,
		false)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(actIndexRe.FindString(strings.TrimSpace(out)))
	if err != nil {
		return 0, fmt.Errorf("act: LLM returned %q — not an index", out)
	}
	return n, nil
}

// docFromRendered re-runs the extraction cascade on rendered HTML and
// bridges harvested cookies back into the session jar. The HTML is Chrome's
// own UTF-8 serialization, so it is parsed as-is — never charset-decoded.
func docFromRendered(prev *Document, res *render.Result, freq FetchRequest, jar *sessionJar) *Document {
	finalURL, err := url.Parse(res.FinalURL)
	if err != nil || finalURL == nil || finalURL.Host == "" {
		finalURL, _ = url.Parse(res.URL)
	}
	if finalURL == nil {
		return prev
	}
	page, err := parsePage(res.HTML)
	if err != nil {
		return prev
	}
	doc := &Document{URL: prev.URL, FinalURL: res.FinalURL, StatusCode: prev.StatusCode, Warnings: prev.Warnings}
	if freq.WantAnchors {
		doc.Anchors = page.anchors(finalURL)
	}
	if scoped, serr := page.scope(freq.IncludeSelectors, freq.ExcludeSelectors); serr == nil {
		page = scoped
	}
	if len(res.Screenshot) > 0 {
		doc.ScreenshotB64 = base64.StdEncoding.EncodeToString(res.Screenshot)
	}
	if len(res.PDF) > 0 {
		doc.PDFB64 = base64.StdEncoding.EncodeToString(res.PDF)
	}
	if len(res.MHTML) > 0 {
		doc.MHTML = string(res.MHTML)
	}
	doc.Network = res.NetworkRequests
	doc.Console = res.Console
	doc.ActionReturns = res.ActionReturns
	doc.A11y = res.A11y
	doc.AgentReady = prev.AgentReady
	if res.WebMCP || len(res.AgentTools) > 0 {
		if doc.AgentReady == nil {
			doc.AgentReady = &AgentReady{}
		}
		doc.AgentReady.WebMCP = res.WebMCP
		doc.AgentReady.AgentTools = res.AgentTools
	}
	if freq.WantHTML {
		doc.HTML = string(res.HTML)
	}
	out, err := extractFromDOM(doc, page, finalURL, freq.Raw, freq.WantBrand)
	if err != nil {
		return prev
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	if jar != nil {
		if u, uerr := url.Parse(res.FinalURL); uerr == nil {
			jar.SetCookies(u, render.HarvestCookies(res))
		}
	}
	return out
}
