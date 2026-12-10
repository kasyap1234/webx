package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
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
				"GitHub files, PDFs. Pass query to get only the verbatim passages relevant to it, with heading " +
				"paths (saves most of the tokens); pass question to also get an answer grounded in them " +
				"(needs WEBX_LLM_*, else answer is null and you get the passages). Output is capped at " +
				"max_tokens. For JS-rendered pages set render=true (or " +
				"auto_render=true to escalate only when needed); browser=true defeats TLS-fingerprint bot checks.",
			Input: object(props{
				"url":         str("URL to read"),
				"query":       str("return only the passages relevant to this query — the token-saving path"),
				"question":    str("answer this question from the page, citing passages [n]"),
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
		"url":             str("final URL after redirects"),
		"title":           str("page title"),
		"text":            str("markdown content"),
		"truncated":       flag("output was cut at max_tokens"),
		"tokens":          num("approximate tokens in text"),
		"tokens_full":     num("approximate tokens of the whole page"),
		"tokens_returned": num("approximate tokens of the returned passages/text"),
		"tokens_saved":    num("approximate tokens saved vs the full page"),
		"query_fit":       flag("text was filtered to the query"),
		"highlights": arrOf(object(props{
			"text":         str("verbatim passage"),
			"heading_path": str("section the passage sits under"),
			"score":        num("relevance score, comparable within this response"),
		}, "text"), "ranked passages in document order (query/question)"),
		"answer": props{"type": []string{"string", "null"}, "description": "answer grounded in the highlights with [n] citations; null without an LLM (question)"},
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

	TokensFull     int               `json:"tokens_full"`
	TokensReturned int               `json:"tokens_returned"`
	Highlights     []fetch.Highlight `json:"highlights,omitempty"`
	Answer         json.RawMessage   `json:"answer,omitempty"` // "null" when a question had no LLM to answer it
}

func runRead(ctx context.Context, d Deps, c *Call) (*ToolResult, error) {
	var a struct {
		URL        string `json:"url"`
		Query      string `json:"query"`
		Question   string `json:"question"`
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
	doc, err := d.Fetch(ctx, fetch.FetchRequest{
		URL: a.URL, Raw: a.Raw, Browser: a.Browser,
		Render: a.Render || a.Actions != "", AutoRender: a.AutoRender,
		WaitFor: a.WaitFor, Actions: a.Actions,
	})
	if err != nil {
		return nil, err
	}
	if a.Query != "" || a.Question != "" {
		return readPassages(ctx, doc, a.Query, a.Question, a.MaxTokens), nil
	}
	if a.MaxTokens <= 0 {
		a.MaxTokens = defaultReadTok
	}
	text, truncated := truncate(doc.Markdown, a.MaxTokens*4)
	full, returned := approxTokens(doc.Markdown), approxTokens(text)
	out := readOut{
		URL: doc.FinalURL, Title: doc.Title, Text: text, Truncated: truncated,
		Tokens: returned, TokensFull: full, TokensReturned: returned, TokensSaved: max(0, full-returned),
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

// readPassages is the token-efficient read: verbatim highlights for query
// (or for question, which also asks the configured LLM for a cited answer).
// maxTokens <= 0 uses the highlights default budget.
func readPassages(ctx context.Context, doc *fetch.Document, query, question string, maxTokens int) *ToolResult {
	opts := fetch.HighlightOptions{Budget: maxTokens}
	if eb := index.EmbedBatchFromEnv(); eb != nil {
		opts.Embed = eb
	}
	var set fetch.HighlightSet
	out := readOut{URL: doc.FinalURL, Title: doc.Title, QueryFit: true}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n%s\n\n", doc.Title, doc.FinalURL)
	if question != "" {
		q := fetch.AnswerQuestion(ctx, doc.Markdown, question, fetch.QuestionOptions{HighlightOptions: opts})
		set, out.Answer = q.HighlightSet, json.RawMessage("null")
		switch {
		case q.Answer != nil:
			out.Answer, _ = json.Marshal(*q.Answer)
			fmt.Fprintf(&b, "**Answer:** %s\n\n", *q.Answer)
		case q.AnswerError != "":
			fmt.Fprintf(&b, "(no answer: %s)\n\n", q.AnswerError)
		default:
			b.WriteString("(no answer: no LLM configured — set WEBX_LLM_*; passages below)\n\n")
		}
	} else {
		set = fetch.ExtractHighlights(ctx, doc.Markdown, query, opts)
	}
	if len(set.Highlights) == 0 {
		b.WriteString("(no passage matched — call again without query to read the page)")
	}
	for i, h := range set.Highlights {
		fmt.Fprintf(&b, "[%d]", i+1)
		if h.HeadingPath != "" {
			fmt.Fprintf(&b, " %s", h.HeadingPath)
		}
		fmt.Fprintf(&b, "\n%s\n\n", h.Text)
	}
	out.Text = strings.TrimSpace(b.String())
	out.Highlights = set.Highlights
	out.Tokens, out.TokensFull = approxTokens(out.Text), set.TokensFull
	out.TokensReturned, out.TokensSaved = set.TokensReturned, set.TokensSaved
	return &ToolResult{Text: out.Text, Structured: out}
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
