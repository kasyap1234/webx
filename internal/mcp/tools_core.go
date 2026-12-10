package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/research"
	"github.com/kasyap1234/webx/web/search"
)

// Limits for synchronous MCP calls: a tool call blocks the agent, so
// crawls and batches are bounded well below the CLI's.
const (
	maxCrawlPages  = 25
	defaultReadTok = 4000
)

// allTools is the full catalogue: the curated default set followed by the
// legacy surface (still addressable by name via WEBX_MCP_TOOLS).
func allTools(d Deps) []*Tool {
	return append(coreTools(d), legacyTools(d)...)
}

// coreTools are the agent-facing defaults: few, sharply described, each with
// an outputSchema so clients get typed structuredContent.
func coreTools(d Deps) []*Tool {
	return []*Tool{
		{
			Name: "webx_search", Title: "Search the web", Default: true,
			Description: "Use when you need to find pages and don't know the URL — web search fused across " +
				"free providers (DuckDuckGo, Hacker News, Stack Overflow, Wikipedia, GitHub, code search, " +
				"package registries) plus the local docs index. Returns ranked URLs with snippets and " +
				"provenance. Set scrape=true to read the top pages inline as query-relevant highlights. " +
				"Follow up with webx_read on the best URL.",
			Input: object(props{
				"query":     str("search query"),
				"num":       num("max results (default 10)"),
				"site":      str("restrict to a domain, e.g. go.dev"),
				"providers": str("comma list: index,ddg,hn,so,wiki,gh,reddit,sg,npm,crates,searxng,brave"),
				"scrape":    flag("fetch top pages and return query-relevant highlights inline"),
				"rerank":    flag("re-sort by page-content relevance (implies scrape)"),
			}, "query"),
			Output:      searchOutputSchema,
			Annotations: readOnlyWeb,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runSearch(ctx, d, c, false) },
		},
		{
			Name: "webx_read", Title: "Read a web page", Default: true,
			Description: "Use when you have a URL and need its content as clean markdown — docs, blog posts, " +
				"GitHub files, PDFs. Pass query to get only the passages relevant to it (saves most of the " +
				"tokens); output is capped at max_tokens. For JS-rendered pages set render=true (or " +
				"auto_render=true to escalate only when needed); browser=true defeats TLS-fingerprint bot checks.",
			Input: object(props{
				"url":         str("URL to read"),
				"query":       str("return only the blocks relevant to this question — the token-saving path"),
				"max_tokens":  num(fmt.Sprintf("cap output at ~N tokens (default %d)", defaultReadTok)),
				"raw":         flag("skip main-content extraction, convert the full page"),
				"browser":     flag("Chrome TLS fingerprint for bot-checked sites"),
				"render":      flag("run JavaScript in Chrome — for SPA/client-rendered pages"),
				"auto_render": flag("render only when the page looks JS-required"),
				"wait_for":    str("CSS selector to wait for before extracting"),
				"actions":     str(`browser steps: "click:.accept | wait:.q | type:#s=x | press:enter | scroll"`),
			}, "url"),
			Output:      readOutputSchema,
			Annotations: readOnlyWeb,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runRead(ctx, d, c) },
		},
		{
			Name: "webx_crawl", Title: "Crawl a site toward a goal", Default: true,
			Description: "Use to find information somewhere on a site you can't pinpoint — an adaptive crawl " +
				"that scores each page against your goal, goes deeper where it's promising and stops when it " +
				"has enough. Better than read+guess for 'find the API docs on X'. Bounded to " +
				fmt.Sprint(maxCrawlPages) + " pages per call.",
			Input: object(props{
				"url":   str("start URL"),
				"goal":  str("what you're looking for — steers the crawl"),
				"limit": num("max pages (default 10)"),
				"depth": num("max link depth (default 2)"),
			}, "url"),
			Output:      crawlOutputSchema,
			Annotations: readOnlyWeb,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runCrawl(ctx, d, c) },
		},
		{
			Name: "webx_extract", Title: "Extract structured data", Default: true,
			Description: "Use to pull structured fields out of a page (prices, specs, API parameters) — " +
				"fetches it and runs schema-driven LLM extraction (needs WEBX_LLM_*). Returns JSON matching " +
				"your schema. For plain text use webx_read instead.",
			Input: object(props{
				"url":    str("URL to extract from"),
				"schema": props{"type": "object", "description": "JSON Schema for the output"},
				"prompt": str("extraction instructions"),
			}, "url"),
			Output:      extractOutputSchema,
			Annotations: readOnlyWeb,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runExtract(ctx, d, c) },
		},
		{
			Name: "webx_research", Title: "Research a question", Default: true,
			Description: "Use for questions that need several sources — expands into sub-queries, reads the " +
				"top pages and returns a cited markdown report (or JSON when output_schema is set). Slow " +
				"(tens of seconds); for a single known page use webx_read, for a quick lookup webx_search.",
			Input: object(props{
				"query":         str("research question"),
				"max_sources":   num("pages to read (default 6)"),
				"output_schema": props{"type": "object", "description": "JSON Schema — report returned as matching JSON"},
			}, "query"),
			Output:      researchOutputSchema,
			Annotations: readOnlyWeb,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runResearch(ctx, d, c) },
		},
		{
			Name: "webx_query", Title: "Search the local docs index", Default: true,
			Description: "Use to search ONLY the local docs index — corpora you indexed with `webx index` or " +
				"`webx seed`. Faster than web search, works offline and sees docs the public web can't. " +
				"Try this first for libraries you've indexed.",
			Input: object(props{
				"query": str("search query"),
				"num":   num("max results (default 10)"),
			}, "query"),
			Output:      searchOutputSchema,
			Annotations: readOnlyLocal,
			Run:         func(ctx context.Context, c *Call) (*ToolResult, error) { return runSearch(ctx, d, c, true) },
		},
		docsTool(),
	}
}

// ── output schemas ───────────────────────────────────────────────────────

var (
	searchOutputSchema = object(props{
		"query": str("the query searched"),
		"results": arrOf(object(props{
			"title":      str("page title"),
			"url":        str("result URL"),
			"snippet":    str("provider snippet"),
			"highlights": arrOf(props{"type": "string"}, "query-relevant passages (scrape=true)"),
			"sources":    arrOf(props{"type": "string"}, "providers that returned this URL"),
			"score":      props{"type": "number", "description": "fused rank score"},
		}, "title", "url"), "ranked results"),
		"errors": props{"type": "object", "description": "provider name → failure message", "additionalProperties": props{"type": "string"}},
	}, "query", "results")

	readOutputSchema = object(props{
		"url":          str("final URL after redirects"),
		"title":        str("page title"),
		"text":         str("markdown content"),
		"truncated":    flag("output was cut at max_tokens"),
		"tokens":       num("approximate tokens in text"),
		"tokens_saved": num("approximate tokens saved vs the full page"),
		"query_fit":    flag("text was filtered to the query"),
	}, "url", "text")

	crawlOutputSchema = object(props{
		"goal":          str("crawl goal"),
		"fetched":       num("pages fetched"),
		"relevant":      num("pages scoring above the relevance threshold"),
		"stopped_early": flag("goal met before limits"),
		"pages": arrOf(object(props{
			"url":       str("final URL"),
			"title":     str("page title"),
			"relevance": props{"type": "number"},
			"relevant":  flag("counts as a find"),
			"excerpt":   str("leading excerpt"),
		}, "url"), "fetched pages, in crawl order"),
	}, "fetched", "pages")

	extractOutputSchema = object(props{
		"url":   str("page URL"),
		"data":  props{"type": "object", "description": "extracted fields"},
		"model": str("LLM model used"),
	}, "data")

	researchOutputSchema = object(props{
		"query":  str("research question"),
		"report": str("markdown report with [n] citations"),
		"json":   props{"description": "structured report when output_schema was given"},
		"sources": arrOf(object(props{
			"url": str("source URL"), "title": str("source title"),
		}, "url"), "citable sources; index i is [i+1]"),
	}, "report", "sources")
)

// ── handlers ─────────────────────────────────────────────────────────────

type searchHit struct {
	Title      string   `json:"title"`
	URL        string   `json:"url"`
	Snippet    string   `json:"snippet,omitempty"`
	Highlights []string `json:"highlights,omitempty"`
	Sources    []string `json:"sources,omitempty"`
	Score      float64  `json:"score"`
}

type searchOut struct {
	Query   string            `json:"query"`
	Results []searchHit       `json:"results"`
	Errors  map[string]string `json:"errors,omitempty"`
}

func newSearchOut(resp *search.Response, query string) searchOut {
	out := searchOut{Query: query, Results: make([]searchHit, 0, len(resp.Results)), Errors: resp.Errors}
	for _, r := range resp.Results {
		out.Results = append(out.Results, searchHit{
			Title: r.Title, URL: r.URL, Snippet: r.Snippet,
			Highlights: r.Highlights, Sources: r.Sources, Score: r.Score,
		})
	}
	return out
}

func runSearch(ctx context.Context, d Deps, c *Call, indexOnly bool) (*ToolResult, error) {
	var a struct {
		Query     string `json:"query"`
		Num       int    `json:"num"`
		Site      string `json:"site"`
		Providers string `json:"providers"`
		Scrape    bool   `json:"scrape"`
		Rerank    bool   `json:"rerank"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if a.Query == "" {
		return nil, errRequired("query")
	}
	req := search.Request{Query: a.Query, Num: a.Num}
	if indexOnly {
		req.Providers = []string{"index"}
	} else {
		req.Site, req.Scrape, req.Rerank = a.Site, a.Scrape || a.Rerank, a.Rerank
		if a.Providers != "" {
			req.Providers = strings.Split(a.Providers, ",")
		}
	}
	resp := d.Search(ctx, req)
	return &ToolResult{Text: marshalSearch(resp), Structured: newSearchOut(resp, a.Query)}, nil
}

type readOut struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	Text        string `json:"text"`
	Truncated   bool   `json:"truncated"`
	Tokens      int    `json:"tokens"`
	TokensSaved int    `json:"tokens_saved"`
	QueryFit    bool   `json:"query_fit"`
}

func runRead(ctx context.Context, d Deps, c *Call) (*ToolResult, error) {
	var a struct {
		URL        string `json:"url"`
		Query      string `json:"query"`
		MaxTokens  int    `json:"max_tokens"`
		Raw        bool   `json:"raw"`
		Browser    bool   `json:"browser"`
		Render     bool   `json:"render"`
		AutoRender bool   `json:"auto_render"`
		WaitFor    string `json:"wait_for"`
		Actions    string `json:"actions"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if a.URL == "" {
		return nil, errRequired("url")
	}
	if a.MaxTokens <= 0 {
		a.MaxTokens = defaultReadTok
	}
	doc, err := d.Fetch(ctx, fetch.FetchRequest{
		URL: a.URL, Raw: a.Raw, Browser: a.Browser,
		Render: a.Render || a.Actions != "", AutoRender: a.AutoRender,
		WaitFor: a.WaitFor, Actions: a.Actions, Fit: a.Query,
	})
	if err != nil {
		return nil, err
	}
	md, fitted := doc.Markdown, false
	if a.Query != "" && doc.FitMarkdown != "" {
		md, fitted = doc.FitMarkdown, true
	}
	text, truncated := truncate(md, a.MaxTokens*4)
	out := readOut{
		URL: doc.FinalURL, Title: doc.Title, Text: text, Truncated: truncated,
		Tokens: approxTokens(text), QueryFit: fitted,
		TokensSaved: max(0, approxTokens(doc.Markdown)-approxTokens(text)),
	}
	note := ""
	if truncated {
		note = " (truncated — raise max_tokens or pass a query)"
	}
	return &ToolResult{
		Text:       fmt.Sprintf("# %s\n%s%s\n\n%s", doc.Title, doc.FinalURL, note, text),
		Structured: out,
	}, nil
}

func runCrawl(ctx context.Context, d Deps, c *Call) (*ToolResult, error) {
	var a struct {
		URL   string `json:"url"`
		Goal  string `json:"goal"`
		Limit int    `json:"limit"`
		Depth int    `json:"depth"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if a.URL == "" {
		return nil, errRequired("url")
	}
	if a.Limit <= 0 {
		a.Limit = 10
	}
	a.Limit = min(a.Limit, maxCrawlPages)
	res, err := d.Crawl(ctx, fetch.CrawlRequest{
		Start: a.URL, Query: a.Goal, Limit: a.Limit, Depth: a.Depth, SameHost: true,
		Progress: func(p fetch.CrawlPage) { c.Progress.Report(float64(a.Limit), "fetched "+p.FinalURL) },
	}, nil)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "crawl %s — %d fetched, %d relevant%s\n\n", a.URL, res.Fetched, res.Relevant,
		map[bool]string{true: " (stopped early — goal met)"}[res.StoppedEarly])
	pages := make([]map[string]any, 0, len(res.Pages))
	for _, p := range res.Pages {
		mark := " "
		if p.Relevant {
			mark = "★"
		}
		fmt.Fprintf(&b, "%s %.2f  %s\n   %s\n   %s\n\n", mark, p.Relevance, p.FinalURL, p.Title, p.Excerpt)
		pages = append(pages, map[string]any{
			"url": p.FinalURL, "title": p.Title, "relevance": p.Relevance,
			"relevant": p.Relevant, "excerpt": p.Excerpt,
		})
	}
	return &ToolResult{Text: b.String(), Structured: map[string]any{
		"goal": a.Goal, "fetched": res.Fetched, "relevant": res.Relevant,
		"stopped_early": res.StoppedEarly, "pages": pages,
	}}, nil
}

func runExtract(ctx context.Context, d Deps, c *Call) (*ToolResult, error) {
	var a struct {
		URL    string         `json:"url"`
		Schema map[string]any `json:"schema"`
		Prompt string         `json:"prompt"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if a.URL == "" {
		return nil, errRequired("url")
	}
	if a.Schema == nil {
		a.Schema = map[string]any{"type": "object"}
	}
	res, err := d.Extract(ctx, fetch.ExtractRequest{URL: a.URL, Schema: a.Schema, Prompt: a.Prompt})
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("extract failed (%s): %s", res.Model, res.Err)
	}
	return &ToolResult{
		Text:       indentJSON(res.Data),
		Structured: map[string]any{"url": res.URL, "data": res.Data, "model": res.Model},
	}, nil
}

func runResearch(ctx context.Context, d Deps, c *Call) (*ToolResult, error) {
	var a struct {
		Query        string         `json:"query"`
		MaxSources   int            `json:"max_sources"`
		OutputSchema map[string]any `json:"output_schema"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if a.Query == "" {
		return nil, errRequired("query")
	}
	rep, err := d.Research(ctx, a.Query,
		research.Options{MaxSources: a.MaxSources, Schema: a.OutputSchema}, c.Progress.Logf(0))
	if err != nil {
		return nil, err
	}
	srcs := make([]map[string]any, 0, len(rep.Sources))
	for _, s := range rep.Sources {
		srcs = append(srcs, map[string]any{"url": s.URL, "title": s.Title})
	}
	out := map[string]any{"query": a.Query, "report": rep.Report, "sources": srcs}
	if len(rep.JSON) > 0 {
		out["json"] = rep.JSON
	}
	return &ToolResult{Text: rep.Report, Structured: out}, nil
}
