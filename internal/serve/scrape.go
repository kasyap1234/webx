package serve

// scrape.go — POST /scrape, the option set every scraping route shares, and
// the one mapping from that option set onto a fetch.FetchRequest.

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/render"
)

type scrapeReq struct {
	URL             string    `json:"url"`
	Formats         []string  `json:"formats"`          // ["markdown"] default; also html,links,screenshot,summary,highlights,question
	Query           string    `json:"query"`            // highlights shorthand: the passages to find
	HighlightsQuery string    `json:"highlights_query"` // query for the highlights format (wins over query)
	Question        string    `json:"question"`         // asked by the question format
	Browser         bool      `json:"browser"`
	Render          bool      `json:"render"`
	AutoRender      bool      `json:"auto_render"`
	Session         string    `json:"session"`
	WaitFor         string    `json:"wait_for"`
	WaitMs          int       `json:"wait_ms"` // fixed delay after load — delayed JS injects
	Scrolls         int       `json:"scrolls"`
	Actions         string    `json:"actions"` // "click:.a | wait:.q | screenshot"
	Screenshot      bool      `json:"screenshot"`
	ShotOpts        *shotOpts `json:"screenshot_options"` // Firecrawl v2 shape
	Proxy           string    `json:"proxy"`
	Stealth         bool      `json:"stealth"`
	Profile         string    `json:"profile"`
	BlockAds        bool      `json:"block_ads"` // tracker/ad request interception
	TextMode        bool      `json:"text_mode"` // drop images/fonts/media/css
	Mobile          bool      `json:"mobile"`
	Locale          string    `json:"locale"`
	Timezone        string    `json:"timezone"`
	Network         bool      `json:"capture_network"` // record XHR traffic
	Console         bool      `json:"capture_console"` // record console.* messages
	SkipTLS         bool      `json:"skip_tls_verification"`
	PageSession     string    `json:"page_session"` // named live tab across renders
	PierceDOM       bool      `json:"pierce_dom"`   // flatten shadow roots + same-origin iframes
	ScrollSel       string    `json:"scroll_selector"`
	ScrollBy        float64   `json:"scroll_by"`
	Fit             string    `json:"fit"` // BM25-filter markdown to this query
	MaxChars        int       `json:"max_chars"`
	MaxTokens       int       `json:"max_tokens"` // ~4 chars/token cap (Jina X-Token-Budget style)
	Include         []string  `json:"include_tags"`
	Exclude         []string  `json:"exclude_tags"`
	MaxAge          int64     `json:"max_age"` // ms — serve the cached index copy if younger
	ChangeTrack     bool      `json:"change_tracking"`
	Engine          string    `json:"engine"`  // "light" → Lightpanda CDP render (default chrome)
	Lang            string    `json:"lang"`    // preferred transcript caption language
	Cookies         string    `json:"cookies"` // Netscape-format cookie text — content, never a path
	RetryAfter      bool      `json:"retry_after"`
	ZDR             bool      `json:"zdr"` // zero data retention — no index/cache persistence (enterprise)

	Timeout time.Duration `json:"-"` // per-request fetch deadline (set by the Firecrawl compat layer)
}

// shotOpts mirrors Firecrawl's screenshot_options — full_page, jpeg
// quality, and an explicit viewport for responsive-layout captures.
type shotOpts struct {
	FullPage *bool `json:"full_page"`
	Quality  int   `json:"quality"`
	Viewport struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"viewport"`
}

// shotFields spreads the options onto a FetchRequest.
func (o *shotOpts) shotFields(req *fetch.FetchRequest) {
	if o == nil {
		return
	}
	req.ShotFullPage = o.FullPage
	req.ShotQuality = o.Quality
	req.ViewportW = o.Viewport.Width
	req.ViewportH = o.Viewport.Height
}

// formatSet lowercases the requested output formats into a lookup set.
func (o *scrapeReq) formatSet() map[string]bool {
	set := make(map[string]bool, len(o.Formats))
	for _, f := range o.Formats {
		set[strings.ToLower(f)] = true
	}
	return set
}

// fetchRequest maps scrape options onto a fetch.FetchRequest. It is the one
// mapping used by the native routes, the Firecrawl compat layer, the batch
// worker and every job kind. Session names are namespaced by owner so
// tenants can never share a cookie jar or a live tab.
func (o *scrapeReq) fetchRequest(owner string) fetch.FetchRequest {
	fmts := o.formatSet()
	wantShot := o.Screenshot || o.ShotOpts != nil || fmts["screenshot"] || fmts["screenshot@fullpage"]
	wantPDF, wantMHTML, wantA11y := fmts["pdf"], fmts["mhtml"], fmts["a11y"]
	req := fetch.FetchRequest{
		URL: o.URL, Browser: o.Browser, Session: scopedSession(owner, o.Session),
		Render: o.Render || o.Actions != "" || wantShot || wantPDF || wantMHTML || wantA11y ||
			o.Network || o.Console,
		AutoRender: o.AutoRender,
		WaitFor:    o.WaitFor, WaitMs: o.WaitMs, Scrolls: o.Scrolls,
		Actions: o.Actions, Screenshot: wantShot, Proxy: o.Proxy,
		Stealth: o.Stealth, Profile: o.Profile,
		BlockTrackers: o.BlockAds, BlockMedia: o.TextMode,
		Mobile: o.Mobile, Locale: o.Locale, Timezone: o.Timezone,
		NetworkCapture: o.Network, ConsoleCapture: o.Console,
		WantPDF: wantPDF, WantMHTML: wantMHTML, SkipTLS: o.SkipTLS,
		PageSession: scopedSession(owner, o.PageSession), PierceDOM: o.PierceDOM,
		ScrollSelector: o.ScrollSel, ScrollBy: o.ScrollBy,
		Fit:              o.Fit,
		IncludeSelectors: o.Include, ExcludeSelectors: o.Exclude,
		WantHTML:   fmts["html"] || fmts["rawhtml"],
		WantLinks:  fmts["links"],
		WantImages: fmts["images"],
		WantBrand:  fmts["branding"],
		Summary:    fmts["summary"],
		WantChunks: fmts["chunks"], WantA11y: wantA11y,
		WantAgentReady: fmts["agent_ready"],
		Transcript:     fmts["transcript"], TranscriptLang: o.Lang,
		RedactPII:    fmts["redact_pii"],
		RenderEngine: o.Engine,
		CookieText:   o.Cookies, RetryAfter: o.RetryAfter,
		Timeout: o.Timeout,
	}
	o.ShotOpts.shotFields(&req)
	return req
}

// validateSessions rejects session names that could traverse paths or
// collide across tenants.
func (o *scrapeReq) validateSessions() error {
	if err := validSessionName(o.Session); err != nil {
		return err
	}
	return validSessionName(o.PageSession)
}

// scrape is Firecrawl-compatible in spirit: {url} → {data:{markdown,...}}.
func (s *Server) scrape(w http.ResponseWriter, r *http.Request) {
	var req scrapeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	read, err := req.readSpec()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Empty URL is legal only as "act on the open page_session tab".
	if req.URL == "" && req.PageSession == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	if err := req.validateSessions(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.URL != "" {
		if err := s.checkTarget(r.Context(), req.URL); err != nil {
			writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
			return
		}
	}
	if req.Actions != "" {
		if _, err := render.ParseActions(req.Actions); err != nil {
			writeErr(w, http.StatusBadRequest, "actions: "+err.Error())
			return
		}
	}
	// ZDR is the enterprise retention promise — refuse rather than silently
	// persist when the license doesn't cover it.
	if req.ZDR && !s.license.Allows(license.FeatZDR) {
		s.writeLicenseErr(w, "zdr requires an enterprise license")
		return
	}

	// max_age fast path — a fresh indexed snapshot beats a refetch.
	if req.MaxAge > 0 {
		if idx, done := s.indexFor(r); idx != nil {
			defer done()
			if page, err := idx.Get(r.Context(), req.URL); err == nil &&
				time.Since(page.FetchedAt) < time.Duration(req.MaxAge)*time.Millisecond {
				data := map[string]any{
					"url": req.URL, "final_url": page.URL, "title": page.Title,
					"markdown": page.Body, "text_length": len(page.Body),
					"cached_at": page.FetchedAt.UTC().Format(time.RFC3339), "extractor": "index",
				}
				read.apply(r.Context(), page.Body, data)
				writeJSON(w, map[string]any{"success": true, "data": data})
				return
			}
		}
	}

	doc, err := s.fetch(r.Context(), req.fetchRequest(ownerID(r)))
	if err != nil {
		writeFetchErr(w, err)
		return
	}
	fullMD := doc.Markdown // highlights/question read the whole page, not the truncated copy
	maxChars := req.MaxChars
	if req.MaxTokens > 0 && (maxChars == 0 || req.MaxTokens*4 < maxChars) {
		maxChars = req.MaxTokens * 4
	}
	if maxChars > 0 && len(doc.Markdown) > maxChars {
		doc.Markdown = doc.Markdown[:maxChars]
		doc.Truncated = true
	}

	// Flatten the document fields for Firecrawl-ish clients; extras merge on.
	docJSON, _ := json.Marshal(doc)
	var flat map[string]any
	_ = json.Unmarshal(docJSON, &flat)
	read.apply(r.Context(), fullMD, flat)
	if req.ChangeTrack && !req.ZDR {
		flat["change_tracking"] = s.changeTrack(r, doc)
	}
	if req.ZDR {
		flat["zdr"] = true // receipt for the retention promise
	}
	writeJSON(w, map[string]any{"success": true, "data": flat})
}

// changeTrack diffs the fresh document against the tenant's indexed snapshot
// and stores the new one — Firecrawl's changeTracking. It reads and writes
// the same key (the final URL), so consecutive runs actually compare.
func (s *Server) changeTrack(r *http.Request, doc *fetch.Document) map[string]any {
	ctx := r.Context()
	idx, done := s.indexFor(r)
	defer done()
	out := map[string]any{"change_status": "new"}
	if idx == nil {
		out["change_status"] = "unavailable"
		out["error"] = "no index"
		return out
	}
	prev, err := idx.Get(ctx, doc.FinalURL)
	if err == nil && prev.Body != "" {
		out["previous_scrape_at"] = prev.FetchedAt.UTC().Format(time.RFC3339)
		if prev.Body == doc.Markdown {
			out["change_status"] = "same"
		} else {
			out["change_status"] = "changed"
			a, rm := countDiff(prev.Body, doc.Markdown)
			out["added_lines"] = a
			out["removed_lines"] = rm
		}
	}
	_ = idx.Put(ctx, index.Page{URL: doc.FinalURL, Title: doc.Title, Body: doc.Markdown})
	return out
}

// countDiff reports line-level +/− counts between two texts (LCS-lite:
// multiset difference — good enough for a change signal).
func countDiff(oldText, newText string) (added, removed int) {
	old := map[string]int{}
	for _, l := range strings.Split(oldText, "\n") {
		old[l]++
	}
	for _, l := range strings.Split(newText, "\n") {
		if old[l] > 0 {
			old[l]--
		} else {
			added++
		}
	}
	for _, c := range old {
		removed += c
	}
	return added, removed
}
