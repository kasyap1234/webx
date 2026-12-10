package serve

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/render"
	"github.com/kasyap1234/webx/web/search"
)

// ── Firecrawl /v2 byte-compat ────────────────────────────────────────────────
// Field names match https://docs.firecrawl.dev/api-reference so Firecrawl
// SDKs can point at a self-hosted webx by only changing base_url + api_key.

// v2ScrapeOptions is the shared options block Firecrawl nests under
// scrapeOptions on crawl/batch/search.
type v2ScrapeOptions struct {
	Formats          v2Formats  `json:"formats"`
	OnlyMainContent  *bool      `json:"onlyMainContent"`
	IncludeTags      []string   `json:"includeTags"`
	ExcludeTags      []string   `json:"excludeTags"`
	WaitFor          int        `json:"waitFor"` // ms — mapped to wait_for via sleep action
	Timeout          int        `json:"timeout"` // ms
	Actions          *v2Actions `json:"actions"`
	MaxAge           int64      `json:"maxAge"` // ms
	Proxy            string     `json:"proxy"`  // "basic"|"stealth"|"auto" — mapped to render escalation
	StoreInCache     *bool      `json:"storeInCache"`
	Parsers          []any      `json:"parsers"`
	Mobile           bool       `json:"mobile"`
	SkipTLS          bool       `json:"skipTlsVerification"`
	RemoveBase64Imgs bool       `json:"removeBase64Images"`
	Location         *struct {
		Country   string   `json:"country"`
		Languages []string `json:"languages"`
	} `json:"location"`
}

// v2Formats accepts Firecrawl's mixed formats array — bare strings
// ("markdown", "screenshot@fullPage") and typed objects
// ({"type":"screenshot","fullPage":true,"quality":80,"viewport":{w,h}},
//
//	{"type":"json","schema":{...},"prompt":"..."},
//	{"type":"highlights","query":"..."}, {"type":"question","question":"..."}).
type v2Format struct {
	name     string
	shot     *shotOpts
	schema   map[string]any
	prompt   string
	query    string // highlights
	question string // question
}
type v2Formats []v2Format

func (fs *v2Formats) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		var s string // tolerate formats:"markdown"
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*fs = v2Formats{{name: strings.ToLower(s)}}
		return nil
	}
	for _, r := range raw {
		var name string
		if err := json.Unmarshal(r, &name); err == nil {
			*fs = append(*fs, v2Format{name: strings.ToLower(name)})
			continue
		}
		var obj struct {
			Type     string `json:"type"`
			FullPage *bool  `json:"fullPage"`
			Quality  int    `json:"quality"`
			Viewport *struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"viewport"`
			Schema   map[string]any `json:"schema"`
			Prompt   string         `json:"prompt"`
			Query    string         `json:"query"`
			Question string         `json:"question"`
		}
		if err := json.Unmarshal(r, &obj); err != nil {
			return err
		}
		f := v2Format{name: strings.ToLower(obj.Type), schema: obj.Schema, prompt: obj.Prompt,
			query: obj.Query, question: obj.Question}
		if f.name == "screenshot" {
			f.shot = &shotOpts{FullPage: obj.FullPage, Quality: obj.Quality}
			if obj.Viewport != nil {
				f.shot.Viewport.Width, f.shot.Viewport.Height = obj.Viewport.Width, obj.Viewport.Height
			}
		}
		*fs = append(*fs, f)
	}
	return nil
}

func (fs v2Formats) has(name string) bool {
	for _, f := range fs {
		if f.name == name {
			return true
		}
	}
	return false
}

func (fs v2Formats) shot() *shotOpts {
	for _, f := range fs {
		if f.name == "screenshot" && f.shot != nil {
			return f.shot
		}
	}
	return nil
}

// jsonSpec returns the schema/prompt for a {"type":"json"} format object.
func (fs v2Formats) jsonSpec() (map[string]any, string, bool) {
	for _, f := range fs {
		if f.name == "json" {
			return f.schema, f.prompt, true
		}
	}
	return nil, "", false
}

// readSpec lowers the highlights/question format objects onto the shared
// read spec, in Firecrawl's response shapes.
func (fs v2Formats) readSpec() (readSpec, error) {
	var query, question string
	for _, f := range fs {
		switch f.name {
		case "highlights":
			query = f.query
		case "question":
			question = f.question
		}
	}
	sp, err := newReadSpec(fmtSet(fs), query, question, 0)
	sp.firecrawl = true
	return sp, err
}

// v2Actions mirrors Firecrawl's structured actions object → our DSL.
type v2Actions struct {
	Waits []struct {
		Milliseconds int `json:"milliseconds"`
	} `json:"-"`
	// Firecrawl actions arrive as an array of typed objects:
	// [{"type":"wait","milliseconds":500},{"type":"click","selector":"#x"},
	//  {"type":"write","text":"hi","selector":"#q"},{"type":"press","key":"Enter"},
	//  {"type":"scroll","direction":"down"},{"type":"screenshot"},
	//  {"type":"executeJavascript","script":"..."},{"type":"pdf"}]
	raw []map[string]any
}

// UnmarshalJSON accepts Firecrawl's action array form.
func (a *v2Actions) UnmarshalJSON(b []byte) error {
	return json.Unmarshal(b, &a.raw)
}

// toDSL converts structured actions to our pipe DSL.
func (a *v2Actions) toDSL() string {
	var parts []string
	for _, act := range a.raw {
		typ, _ := act["type"].(string)
		sel, _ := act["selector"].(string)
		switch typ {
		case "wait":
			if sel != "" {
				parts = append(parts, "wait:"+sel)
			} else if ms, ok := act["milliseconds"].(float64); ok && ms > 0 {
				parts = append(parts, "sleep:"+itoa(int(ms)))
			}
		case "click":
			parts = append(parts, "click:"+sel)
		case "write":
			text, _ := act["text"].(string)
			parts = append(parts, "type:"+sel+"="+text)
		case "press":
			key, _ := act["key"].(string)
			parts = append(parts, "press:"+strings.ToLower(key))
		case "scroll":
			parts = append(parts, "scroll")
		case "scrape", "screenshot":
			parts = append(parts, "screenshot")
		case "executeJavascript":
			script, _ := act["script"].(string)
			parts = append(parts, "eval:"+script)
		}
	}
	return strings.Join(parts, " | ")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// scrapeReq lowers v2 options onto the shared option set, so Firecrawl-compat
// routes use the same fetch mapping as every native route. Nil-safe.
func (o *v2ScrapeOptions) scrapeReq() *scrapeReq {
	if o == nil {
		return &scrapeReq{}
	}
	names := make([]string, len(o.Formats))
	for i, f := range o.Formats {
		names[i] = f.name
	}
	req := &scrapeReq{
		Formats:    names,
		Render:     o.WaitFor > 0 || o.Proxy == "stealth" || o.Proxy == "auto",
		WaitMs:     o.WaitFor,
		Timeout:    time.Duration(o.Timeout) * time.Millisecond,
		Include:    o.IncludeTags,
		Exclude:    o.ExcludeTags,
		ShotOpts:   o.Formats.shot(),
		Screenshot: o.Formats.has("screenshot") || o.Formats.has("screenshot@fullpage"),
	}
	if o.Actions != nil {
		req.Actions = o.Actions.toDSL()
	}
	return req
}

// fetchRequest maps v2 options (nil-safe) for one URL.
func (o *v2ScrapeOptions) fetchRequest(url string) fetch.FetchRequest {
	req := o.scrapeReq()
	req.URL = url
	return req.fetchRequest("")
}

// webhookOf unpacks Firecrawl's webhook field: a URL string or {url, secret}.
func webhookOf(v any) (url, secret string) {
	switch wh := v.(type) {
	case string:
		return wh, ""
	case map[string]any:
		url, _ = wh["url"].(string)
		secret, _ = wh["secret"].(string) // HMAC key — X-Webx-Signature
	}
	return url, secret
}

// v2Doc reshapes a Document into Firecrawl's data object — field names are
// the compat contract.
func v2Doc(doc *fetch.Document, fmts map[string]bool) map[string]any {
	data := map[string]any{
		"markdown": doc.Markdown,
		"metadata": map[string]any{
			"title":      doc.Title,
			"language":   doc.Language,
			"sourceURL":  doc.FinalURL,
			"statusCode": doc.StatusCode,
			"error":      nil,
		},
	}
	if doc.Excerpt != "" {
		data["metadata"].(map[string]any)["description"] = doc.Excerpt
	}
	if fmts["html"] || fmts["rawhtml"] {
		data["html"] = doc.HTML
	}
	if fmts["links"] {
		data["links"] = doc.Links
	}
	if fmts["screenshot"] || fmts["screenshot@fullpage"] {
		data["screenshot"] = doc.ScreenshotB64
	}
	if fmts["summary"] {
		data["summary"] = doc.Summary
	}
	if doc.FitMarkdown != "" {
		data["fitMarkdown"] = doc.FitMarkdown
	}
	return data
}

func fmtSet(formats v2Formats) map[string]bool {
	m := map[string]bool{}
	for _, f := range formats {
		m[f.name] = true
	}
	if len(m) == 0 {
		m["markdown"] = true
	}
	return m
}

// v2Scrape handles POST /v2/scrape.
func (s *Server) v2Scrape(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
		v2ScrapeOptions
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	if err := s.checkTarget(r.Context(), req.URL); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	opts := req.v2ScrapeOptions
	read, err := opts.Formats.readSpec()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// maxAge — serve the indexed snapshot when fresh.
	if opts.MaxAge > 0 {
		if idx, done := s.indexFor(r); idx != nil {
			defer done()
			if page, err := idx.Get(r.Context(), req.URL); err == nil &&
				time.Since(page.FetchedAt).Milliseconds() < opts.MaxAge {
				data := map[string]any{
					"markdown": page.Body,
					"metadata": map[string]any{
						"title": page.Title, "sourceURL": page.URL,
						"cachedAt":   page.FetchedAt.UTC().Format("2006-01-02T15:04:05Z"),
						"statusCode": 200,
					},
				}
				read.apply(r.Context(), page.Body, data)
				writeJSON(w, map[string]any{"success": true, "data": data, "warning": "cached"})
				return
			}
		}
	}

	freq := opts.fetchRequest(req.URL)
	if req.Actions != nil {
		if _, err := render.ParseActions(freq.Actions); err != nil {
			writeErr(w, http.StatusBadRequest, "actions: "+err.Error())
			return
		}
	}
	doc, err := s.fetch(r.Context(), freq)
	if err != nil {
		writeFetchErr(w, err)
		return
	}
	data := v2Doc(doc, fmtSet(opts.Formats))
	read.apply(r.Context(), doc.Markdown, data)
	// {"type":"json","schema":..,"prompt":..} → LLM extraction on the doc we
	// already fetched.
	if schema, prompt, ok := opts.Formats.jsonSpec(); ok {
		res, err := s.llmExtract(r.Context(), fetch.ExtractRequest{
			URL: doc.FinalURL, Markdown: doc.Markdown, Title: doc.Title,
			Schema: schema, Prompt: prompt,
		})
		if err != nil {
			data["metadata"].(map[string]any)["error"] = "json format: " + err.Error()
		} else {
			data["json"] = res.Data
		}
	}
	writeJSON(w, map[string]any{"success": true, "data": data})
}

// v2Search handles POST /v2/search — {query, limit, sources, scrapeOptions}
// → {data:{web:[...]}}.
func (s *Server) v2Search(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query          string           `json:"query"`
		Limit          int              `json:"limit"`
		Sources        []any            `json:"sources"`
		Country        string           `json:"country"`
		Location       string           `json:"location"`
		Categories     []string         `json:"categories"`
		IncludeDomains []string         `json:"includeDomains"`
		ExcludeDomains []string         `json:"excludeDomains"`
		IncludeAnswer  bool             `json:"include_answer"`
		Timeout        int              `json:"timeout"`
		ScrapeOptions  *v2ScrapeOptions `json:"scrapeOptions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {query}")
		return
	}
	sreq := search.Request{
		Query: req.Query, Num: req.Limit,
		Domains: req.IncludeDomains, ExcludeDomains: req.ExcludeDomains,
		Answer: req.IncludeAnswer,
	}
	sreq.Location = req.Location
	if sreq.Location == "" {
		sreq.Location = req.Country
	}
	for _, c := range req.Categories {
		if c == "developer" || c == "dev" {
			sreq.Category = "developer"
		}
	}
	// FC sources entries are strings or {type:"news",...} objects — keep the
	// vertical names we actually serve.
	for _, src := range req.Sources {
		switch v := src.(type) {
		case string:
			sreq.Sources = append(sreq.Sources, v)
		case map[string]any:
			if t, ok := v["type"].(string); ok {
				sreq.Sources = append(sreq.Sources, t)
			}
		}
	}
	if sreq.Answer && !sreq.Scrape {
		sreq.Scrape, sreq.HighlightsOnly = true, true
	}
	resp := s.searchWeb(r.Context(), sreq)
	data := map[string]any{"web": []map[string]any{}}
	for i, res := range resp.Results {
		item := map[string]any{
			"title":       res.Title,
			"url":         res.URL,
			"description": res.Snippet,
			"position":    i + 1,
		}
		if res.Type == "images" && res.ImageURL != "" {
			item["imageUrl"] = res.ImageURL
		}
		// Firecrawl inline-scrapes when scrapeOptions asks for it.
		if req.ScrapeOptions != nil && len(req.ScrapeOptions.Formats) > 0 && s.checkTarget(r.Context(), res.URL) == nil {
			if doc, err := s.fetch(r.Context(), req.ScrapeOptions.fetchRequest(res.URL)); err == nil {
				d := v2Doc(doc, fmtSet(req.ScrapeOptions.Formats))
				delete(d, "metadata")
				for k, v := range d {
					item[k] = v
				}
			}
		}
		bucket := "web"
		if res.Type == "news" || res.Type == "images" {
			bucket = res.Type
			if _, ok := data[bucket]; !ok {
				data[bucket] = []map[string]any{}
			}
		}
		data[bucket] = append(data[bucket].([]map[string]any), item)
	}
	out := map[string]any{"success": true, "data": data}
	if resp.Answer != "" {
		out["answer"] = resp.Answer
	}
	writeJSON(w, out)
}

// v2Map handles POST /v2/map — {url, search?, limit} → {links:[{url,title?}]}.
func (s *Server) v2Map(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL               string `json:"url"`
		Search            string `json:"search"`
		Limit             int    `json:"limit"`
		IncludeSubdomains bool   `json:"includeSubdomains"`
		IgnoreSitemap     bool   `json:"ignoreSitemap"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	u := req.URL
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	if err := s.checkTarget(r.Context(), u); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	base, err := url.Parse(u)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var urls []string
	if req.IgnoreSitemap {
		// No sitemap (or caller wants fresh discovery) — harvest links
		// from the live page tree instead.
		urls, err = fetch.MapLinks(r.Context(), base, req.Limit, req.IncludeSubdomains, s.fetch)
	} else {
		urls, err = index.DiscoverURLsWith(r.Context(), base, req.Limit, s.discoverOpts())
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	links := make([]map[string]any, 0, len(urls))
	for _, l := range urls {
		if !req.IncludeSubdomains && !fetch.SameOrWWW(l, base.Hostname()) {
			continue
		}
		if req.Search != "" && !strings.Contains(strings.ToLower(l), strings.ToLower(req.Search)) {
			continue
		}
		links = append(links, map[string]any{"url": l})
	}
	writeJSON(w, map[string]any{"success": true, "links": links})
}

// v2Crawl queues a crawl job — {url, includePaths, excludePaths, maxDepth,
// limit, webhook, scrapeOptions} → {id, url}.
func (s *Server) v2Crawl(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	var req struct {
		URL           string           `json:"url"`
		IncludePaths  []string         `json:"includePaths"`
		ExcludePaths  []string         `json:"excludePaths"`
		MaxDepth      int              `json:"maxDepth"`
		Limit         int              `json:"limit"`
		Webhook       any              `json:"webhook"` // string or {url}
		ScrapeOptions *v2ScrapeOptions `json:"scrapeOptions"`
		IgnoreQuery   bool             `json:"ignoreQueryParameters"`
		AllowExternal bool             `json:"allowExternalLinks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	if req.Limit <= 0 {
		req.Limit = 30
	}
	hook, hookSecret := webhookOf(req.Webhook)
	job, replayed, ok := s.submitJob(w, r, jobSpec{
		kind: "crawl", total: req.Limit, webhook: hook,
		params: map[string]any{
			"url": withScheme(req.URL), "limit": req.Limit, "depth": req.MaxDepth,
			"include_paths": req.IncludePaths, "exclude_paths": req.ExcludePaths,
			"webhook_url": hook, "webhook_secret": hookSecret,
		},
	})
	if !ok {
		return
	}
	statusURL := "/v2/crawl/" + job.ID
	if replayed {
		writeJSON(w, replayBody(job, statusURL))
		return
	}
	writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": statusURL})
}

// v2Batch queues a batch scrape — {urls, ...options, webhook} → {id, url}.
// Firecrawl v2 accepts scrape options at the top level or under
// scrapeOptions; both are honoured.
func (s *Server) v2Batch(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	var req struct {
		URLs          []string         `json:"urls"`
		Webhook       any              `json:"webhook"`
		ScrapeOptions *v2ScrapeOptions `json:"scrapeOptions"`
		v2ScrapeOptions
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.URLs) == 0 {
		writeErr(w, http.StatusBadRequest, "body must be JSON {urls:[...]}")
		return
	}
	if len(req.URLs) > 200 {
		writeErr(w, http.StatusBadRequest, "max 200 urls per batch")
		return
	}
	if req.URLs = s.allowedTargets(r, req.URLs); len(req.URLs) == 0 {
		writeErr(w, http.StatusForbidden, "all urls refused by target policy")
		return
	}
	opts := &req.v2ScrapeOptions
	if req.ScrapeOptions != nil {
		opts = req.ScrapeOptions
	}
	hook, hookSecret := webhookOf(req.Webhook)
	job, replayed, ok := s.submitJob(w, r, jobSpec{
		kind: "batch", total: len(req.URLs), webhook: hook,
		params: map[string]any{
			"urls": req.URLs, "webhook_url": hook, "webhook_secret": hookSecret,
			"options": opts.scrapeReq(),
		},
	})
	if !ok {
		return
	}
	statusURL := "/v2/batch/scrape/" + job.ID
	if replayed {
		writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": statusURL})
		return
	}
	writeJSON(w, map[string]any{
		"success": true, "id": job.ID, "url": statusURL, "invalidURLs": []string{},
	})
}

// v2JobStatus reports crawl/batch progress in Firecrawl's shape:
// {status: scraping|completed|failed|cancelled, data:[{markdown,metadata}]}.
// Pages paginate via ?cursor= or ?limit=&offset= like the native status route.
func (s *Server) v2JobStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	pages, q, ok := s.pagesFor(w, r, job)
	if !ok {
		return
	}
	data := make([]map[string]any, 0, len(pages))
	for _, p := range pages {
		meta := map[string]any{"sourceURL": p.URL, "title": p.Title, "statusCode": 200}
		var extra map[string]any
		if json.Unmarshal(p.Meta, &extra) == nil {
			for k, v := range extra {
				meta[k] = v
			}
		}
		data = append(data, map[string]any{"markdown": p.Body, "metadata": meta})
	}
	out := pageEnvelope(q, pages, len(pages))
	out["success"] = true
	out["status"] = map[store.Status]string{
		store.Queued:    "scraping",
		store.Running:   "scraping",
		store.Completed: "completed",
		store.Failed:    "failed",
		store.Cancelled: "cancelled",
	}[job.Status]
	out["total"] = job.Total
	out["completed"] = job.Done
	out["data"] = data
	if job.Error != "" {
		out["error"] = job.Error
	}
	writeJSON(w, out)
}

// v2Extract runs extraction over one or more urls — {urls, prompt, schema}
// → {success, data:{...}}. CSS selector schemas run the free deterministic
// path; JSON schemas go through the configured LLM.
func (s *Server) v2Extract(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URLs          []string         `json:"urls"`
		Prompt        string           `json:"prompt"`
		Schema        map[string]any   `json:"schema"`
		CSS           map[string]any   `json:"css"`
		ScrapeOptions *v2ScrapeOptions `json:"scrapeOptions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.URLs) == 0 {
		writeErr(w, http.StatusBadRequest, "body must be JSON {urls:[...]}")
		return
	}
	if err := s.checkTargets(r.Context(), req.URLs); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	results := make([]map[string]any, 0, len(req.URLs))
	for _, u := range req.URLs {
		results = append(results, s.v2ExtractOne(r, req.ScrapeOptions, u, req.Schema, req.CSS, req.Prompt))
	}
	data := map[string]any{"extractions": results}
	if len(results) == 1 {
		data = results[0] // single-url shape matches Firecrawl's flat data
	}
	writeJSON(w, map[string]any{"success": true, "data": data})
}

func (s *Server) v2ExtractOne(r *http.Request, opts *v2ScrapeOptions, u string,
	schema, css map[string]any, prompt string) map[string]any {
	item := map[string]any{"url": u}
	if len(css) == 0 {
		res, err := s.llmExtract(r.Context(), fetch.ExtractRequest{URL: u, Schema: schema, Prompt: prompt})
		if err != nil {
			item["error"] = err.Error()
		} else {
			item["data"] = res.Data
		}
		return item
	}
	sr := opts.scrapeReq()
	sr.URL, sr.Formats = u, append(sr.Formats, "html")
	doc, err := s.fetch(r.Context(), sr.fetchRequest(""))
	if err != nil {
		item["error"] = err.Error()
		if c := fetch.ErrorCode(err); c != "" {
			item["code"] = c
		}
	} else if data, err := fetch.ExtractCSS([]byte(doc.HTML), css); err != nil {
		item["error"] = err.Error()
	} else {
		item["data"] = data
	}
	return item
}

// v2Agent mirrors POST /v2/agent — {prompt, urls?, schema?, webhook?} → async
// job. Firecrawl's agent is always async: submit returns an id, clients poll
// GET /v2/agent/{id} (or get a webhook push).
func (s *Server) v2Agent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt     string         `json:"prompt"`
		URLs       []string       `json:"urls"`
		Schema     map[string]any `json:"schema"`
		Model      string         `json:"model"`      // accepted — we run the configured LLM
		MaxCredits int            `json:"maxCredits"` // accepted — bound maps to our page limit
		Webhook    string         `json:"webhook"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Prompt == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {prompt}")
		return
	}
	areq := agentReq{
		Goal: req.Prompt, Schema: req.Schema, URLs: req.URLs,
		Webhook: req.Webhook, Async: true,
	}
	if len(req.URLs) == 1 {
		areq.URL = req.URLs[0] // single-site hint → discovery
	}
	if req.MaxCredits > 0 && req.MaxCredits < 10 {
		areq.Limit = req.MaxCredits // credits ≈ pages read
	}
	job, _, ok := s.submitJob(w, r, jobSpec{kind: "agent", total: 1, params: areq, webhook: req.Webhook})
	if !ok {
		return
	}
	writeJSON(w, map[string]any{
		"success": true, "id": job.ID, "statusUrl": "/v2/agent/" + job.ID,
	})
}

// v2AgentStatus reports agent job progress in Firecrawl's shape:
// {success, status: processing|completed|failed, data, expiresAt}.
func (s *Server) v2AgentStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	out := map[string]any{
		"success": true,
		"status": map[store.Status]string{
			store.Queued:    "processing",
			store.Running:   "processing",
			store.Completed: "completed",
			store.Failed:    "failed",
			store.Cancelled: "cancelled",
		}[job.Status],
		"expiresAt": job.UpdatedAt.Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	}
	if job.Result != "" {
		var data any
		if json.Unmarshal([]byte(job.Result), &data) == nil {
			out["data"] = data
		}
	}
	if job.Error != "" {
		out["error"] = job.Error
	}
	writeJSON(w, out)
}
