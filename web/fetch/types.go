package fetch

// types.go — the request/response model of a page fetch.

import (
	"encoding/json"
	"time"

	"github.com/kasyap1234/webx/web/netguard"
	"github.com/kasyap1234/webx/web/render"
)

// FetchRequest configures a single page fetch.
type FetchRequest struct {
	URL              string
	Raw              bool          // skip extraction, convert the full page
	Timeout          time.Duration // 0 -> defaultTimeout
	UserAgent        string        // "" -> defaultUserAgent
	Browser          bool          // Chrome TLS fingerprint (uTLS) — passes first-line bot checks
	Session          string        // persistent cookie jar name under ~/.webx/sessions/
	Render           bool          // always render via Chrome/remote (JS pages)
	AutoRender       bool          // escalate to render only when JS-required is detected
	WaitFor          string        // CSS selector to wait for when rendering
	WaitMs           int           // ms to wait after load (delayed JS injects); implies render
	Scrolls          int           // scroll passes for infinite/virtual pages when rendering
	Actions          string        // render action spec: "click:.a | wait:.q | screenshot"
	Screenshot       bool          // capture an image while rendering (ScreenshotB64 out)
	ShotFullPage     *bool         // nil -> full-page; &false -> viewport only
	ShotQuality      int           // 1..100 -> JPEG at that quality (0 -> PNG)
	ViewportW        int           // explicit viewport width for render (0 -> default)
	ViewportH        int           // explicit viewport height for render
	Proxy            string        // http://proxy for both HTTP fetch and Chrome
	Stealth          bool          // patch webdriver/plugins/chrome fingerprints when rendering
	Profile          string        // persistent Chrome profile (~/.webx/profiles/<name>)
	BlockTrackers    bool          // drop tracker/ad requests when rendering (avoid_ads)
	BlockMedia       bool          // drop image/font/media/css when rendering (text_mode)
	Mobile           bool          // emulate phone viewport + UA when rendering
	Locale           string        // e.g. "fr-FR" — Accept-Language + navigator.language
	Timezone         string        // e.g. "Europe/Paris" — CDP timezone override
	NetworkCapture   bool          // record page XHR traffic → Document.Network
	ConsoleCapture   bool          // record console.* → Document.Console
	WantPDF          bool          // page→PDF capture when rendering (PDFB64 out)
	WantMHTML        bool          // single-file archive capture when rendering
	SkipTLS          bool          // ignore certificate errors (fetch + render)
	PageSession      string        // named live tab — persists across renders (multi-step flows)
	PierceDOM        bool          // flatten shadow roots + same-origin iframes when rendering
	ScrollSelector   string        // scroll this element instead of window (virtual lists)
	ScrollBy         float64       // px per scroll pass (0 -> viewport)
	Fit              string        // BM25-filter the markdown to this query ("fit markdown")
	IfModifiedSince  time.Time     // conditional GET — 304 → Document{NotModified:true}
	IncludeSelectors []string      // keep only matching elements before extraction
	ExcludeSelectors []string      // drop matching elements before extraction
	WantHTML         bool          // populate Document.HTML with the page source
	WantLinks        bool          // populate Document.Links from the markdown
	WantImages       bool          // populate Document.Images from the markdown
	LinkSummary      bool          // append aggregated ## Links/## Images refs to the markdown (Jina-style)
	WantBrand        bool          // site identity (logo/theme-color/icons) → Document.Brand
	Summary          bool          // LLM-summarize the page (WEBX_LLM_* — best effort)
	WantChunks       bool          // RAG-ready heading-path chunks → Document.Chunks
	WantAgentReady   bool          // host agent-friendliness probe → Document.AgentReady
	WantA11y         bool          // accessibility snapshot (implies render) → Document.A11y
	RenderEngine     string        // "light" → Lightpanda over CDP (default chrome)
	CookieFile       string        // Netscape cookies.txt to load (browser export → SSO'd docs)
	CookieText       string        // inline Netscape-format cookies (remote API — content, not a path)
	RetryAfter       bool          // honor Retry-After once on 429/503 (bounded by maxRetryWait)
	Transcript       bool          // YouTube-only fast path: InnerTube captions → Document.Transcript/Markdown
	TranscriptLang   string        // preferred caption language ("en", "es", …)
	RedactPII        bool          // mask emails/phones/SSN-ish strings in the output
	WantAnchors      bool          // collect raw-DOM <a href> targets → Document.Anchors (crawl discovery)

	// Policy, when non-nil, is enforced on every connection (DNS-rebinding
	// safe), redirect hop, robots/llms.txt/agent-ready probe and proxy
	// choice of this fetch. nil = unguarded, the CLI default; the server
	// sets it from its netguard policy.
	Policy *netguard.Policy
}

// Document is the extracted result of fetching a page.
type Document struct {
	URL           string              `json:"url"`
	FinalURL      string              `json:"final_url"`
	StatusCode    int                 `json:"status_code"`
	Title         string              `json:"title,omitempty"`
	Byline        string              `json:"byline,omitempty"`
	Excerpt       string              `json:"excerpt,omitempty"`
	SiteName      string              `json:"site_name,omitempty"`
	Language      string              `json:"language,omitempty"`
	Published     string              `json:"published,omitempty"`
	Extracted     bool                `json:"extracted"`              // main content was isolated
	Extractor     string              `json:"extractor,omitempty"`    // readability|trafilatura|raw
	LLMSTxt       bool                `json:"llms_txt,omitempty"`     // host publishes /llms.txt
	TierUsed      string              `json:"tier_used"`              // http|tls|chrome|cdp|lightpanda — which engine produced this
	NeedsRender   bool                `json:"needs_render,omitempty"` // page looks JS-required; retry with --render
	TextLength    int                 `json:"text_length"`
	Markdown      string              `json:"markdown"`
	Truncated     bool                `json:"truncated,omitempty"`
	ScreenshotB64 string              `json:"screenshot_b64,omitempty"` // PNG, when rendered+requested
	FitMarkdown   string              `json:"fit_markdown,omitempty"`   // BM25-filtered content for --fit queries
	NotModified   bool                `json:"not_modified,omitempty"`   // 304 on a conditional request
	HTML          string              `json:"html,omitempty"`           // page source when requested (WantHTML)
	Links         []string            `json:"links,omitempty"`          // absolute links on the page (WantLinks)
	Images        []string            `json:"images,omitempty"`         // absolute image URLs + alt text (WantImages)
	JSONLD        []json.RawMessage   `json:"jsonld,omitempty"`         // schema.org entities found in ld+json
	Summary       string              `json:"summary,omitempty"`        // LLM page summary (best effort)
	Warnings      []string            `json:"warnings,omitempty"`       // content anomalies (prompt-injection signals etc.)
	PDFB64        string              `json:"pdf_b64,omitempty"`        // page→PDF when rendered+requested
	MHTML         string              `json:"mhtml,omitempty"`          // single-file archive when rendered+requested
	Network       []render.NetRequest `json:"network,omitempty"`        // page XHR/fetch traffic (render)
	Brand         *Brand              `json:"branding,omitempty"`       // site identity (logo/colors/icons)
	Console       []string            `json:"console,omitempty"`        // console.* messages (render)
	ActionReturns []any               `json:"action_returns,omitempty"` // eval action return values
	Chunks        []Chunk             `json:"chunks,omitempty"`         // RAG-ready segments (WantChunks)
	EstTokens     int                 `json:"est_tokens,omitempty"`     // ~chars/4 of markdown
	Anchors       []string            `json:"-"`                        // raw-DOM <a href> targets, assets excluded (WantAnchors)
	AgentReady    *AgentReady         `json:"agent_ready,omitempty"`    // host agent-friendliness probe
	A11y          string              `json:"a11y,omitempty"`           // accessibility tree snapshot (render)
	Transcript    *VideoTranscript    `json:"transcript,omitempty"`     // YouTube captions (Transcript req)
	DurationMs    int64               `json:"duration_ms,omitempty"`    // wall time — honest perf for agents budgeting
}
