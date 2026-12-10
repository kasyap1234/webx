package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/search"
)

// legacyTools is the original wide surface. Hidden by default (17 tools is
// too many for agent tool selection) and enabled with WEBX_MCP_TOOLS=all or
// by name. Names and argument shapes are frozen for existing integrations.
func legacyTools(d Deps) []*Tool {
	text := func(f func(context.Context, *Call) (string, error)) func(context.Context, *Call) (*ToolResult, error) {
		return func(ctx context.Context, c *Call) (*ToolResult, error) {
			s, err := f(ctx, c)
			if err != nil {
				return nil, err
			}
			return &ToolResult{Text: s}, nil
		}
	}
	return []*Tool{
		{
			Name: "webx_scrape", Title: "Scrape a URL to markdown", Annotations: readOnlyWeb,
			Description: "Use when you already have a URL and need its content as clean markdown. Legacy " +
				"alias of webx_read (without max_tokens); fit=query keeps only relevant blocks. " +
				"actions scripts browser steps: \"click:.accept | wait:.quote | screenshot\".",
			Input: object(props{
				"url":         str("URL to fetch"),
				"max_chars":   num("truncate output (default no limit)"),
				"raw":         flag("skip extraction, full page"),
				"browser":     flag("Chrome TLS fingerprint for bot-checked sites"),
				"render":      flag("run JavaScript in Chrome — for SPA/client-rendered pages"),
				"auto_render": flag("render only when the page looks JS-required"),
				"wait_for":    str("CSS selector to wait for before extracting"),
				"actions":     str("browser steps"),
				"fit":         str("return only blocks relevant to this query — the token-saving path"),
			}, "url"),
			Run: text(func(ctx context.Context, c *Call) (string, error) { return scrape(ctx, d, c) }),
		},
		{
			Name: "webx_ask", Title: "Ask across several sources", Annotations: readOnlyWeb,
			Description: "Use for research questions needing several sources — searches the web, reads the " +
				"top pages, and returns citation-numbered excerpts under a token budget.",
			Input: object(props{
				"question":   str("the question"),
				"num":        num("sources to cite (default 5)"),
				"max_tokens": num("output budget (default 3000)"),
			}, "question"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				var a struct {
					Question  string `json:"question"`
					Num       int    `json:"num"`
					MaxTokens int    `json:"max_tokens"`
				}
				if err := c.bind(&a); err != nil {
					return "", err
				}
				if a.Question == "" {
					return "", errRequired("question")
				}
				resp := d.Search(ctx, search.Request{
					Query: a.Question, Num: orDefault(a.Num, 5), Scrape: true, ScrapeChars: 8000,
				})
				return marshalAsk(a.Question, resp, orDefault(a.MaxTokens, 3000)*4), nil
			}),
		},
		{
			Name: "webx_map", Title: "List a site's pages", Annotations: readOnlyWeb,
			Description: "Use to discover what pages exist on a site — reads its sitemap. Run before bulk-scraping or indexing a docs domain.",
			Input: object(props{
				"domain": str("site domain or URL"),
				"limit":  num("max URLs (default 200)"),
			}, "domain"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				var a struct {
					Domain string `json:"domain"`
					Limit  int    `json:"limit"`
				}
				if err := c.bind(&a); err != nil {
					return "", err
				}
				if a.Domain == "" {
					return "", errRequired("domain")
				}
				raw := a.Domain
				if !strings.Contains(raw, "://") {
					raw = "https://" + raw
				}
				base, err := url.Parse(raw)
				if err != nil {
					return "", err
				}
				urls, err := index.DiscoverURLs(ctx, base, orDefault(a.Limit, 200))
				if err != nil {
					return "", err
				}
				return strings.Join(urls, "\n"), nil
			}),
		},
		{
			Name: "webx_doctor", Title: "Probe search providers", Annotations: readOnlyWeb,
			Description: "Use when search results look empty or wrong — probes every provider and reports which are live, their latency, and configuration errors.",
			Input:       object(props{}),
			Run:         text(func(ctx context.Context, _ *Call) (string, error) { return doctor(ctx), nil }),
		},
		{
			Name: "webx_diff", Title: "Diff a page against the index", Annotations: readOnlyWeb,
			Description: "Use to check whether a previously-indexed page changed — diffs the live page against the indexed version (webx index must have seen it first).",
			Input:       object(props{"url": str("indexed URL to compare")}, "url"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				u, err := urlArg(c)
				if err != nil {
					return "", err
				}
				idx, err := index.Open(index.ConfiguredPath())
				if err != nil {
					return "", err
				}
				defer idx.Close()
				old, err := idx.Get(ctx, u)
				if err != nil {
					return "", fmt.Errorf("no indexed version of %s — index it first (webx index)", u)
				}
				doc, err := d.Fetch(ctx, fetch.FetchRequest{URL: u})
				if err != nil {
					return "", err
				}
				added, removed := multisetDiff(old.Body, doc.Markdown)
				var b strings.Builder
				fmt.Fprintf(&b, "%s\nindexed %s → now: +%d −%d lines\n\n",
					u, old.FetchedAt.Format("2006-01-02 15:04"), len(added), len(removed))
				for _, l := range removed {
					fmt.Fprintf(&b, "- %s\n", l)
				}
				for _, l := range added {
					fmt.Fprintf(&b, "+ %s\n", l)
				}
				return b.String(), nil
			}),
		},
		{
			Name: "webx_verify", Title: "Fact-check a claim", Annotations: readOnlyWeb,
			Description: "Use to fact-check a factual claim against live web sources — returns a verdict (supported|refuted|unclear) with confidence and cited sources.",
			Input: object(props{
				"claim":       str("the claim to check"),
				"max_sources": num("pages to read (default 4)"),
			}, "claim"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				var a struct {
					Claim      string `json:"claim"`
					MaxSources int    `json:"max_sources"`
				}
				if err := c.bind(&a); err != nil {
					return "", err
				}
				if a.Claim == "" {
					return "", errRequired("claim")
				}
				v, err := d.Verify(ctx, a.Claim, a.MaxSources, c.Progress.Logf(0))
				if err != nil {
					return "", err
				}
				var b strings.Builder
				fmt.Fprintf(&b, "verdict: %s", v.Verdict)
				if v.Confidence > 0 {
					fmt.Fprintf(&b, " (%.0f%%)", v.Confidence*100)
				}
				if v.Reasoning != "" {
					fmt.Fprintf(&b, "\nreasoning: %s", v.Reasoning)
				}
				fmt.Fprintln(&b, "\nsources:")
				for i, s := range v.Sources {
					fmt.Fprintf(&b, "[%d] %s — %s\n", i+1, s.Title, s.URL)
				}
				return b.String(), nil
			}),
		},
		{
			Name: "webx_watch", Title: "Check a page for changes", Annotations: writesIndex,
			Description: "Use to check a watched page once for changes — fetches with a conditional GET against the indexed snapshot and reports changed|unchanged. Records a baseline on first call.",
			Input:       object(props{"url": str("URL to check (indexed or not)")}, "url"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				u, err := urlArg(c)
				if err != nil {
					return "", err
				}
				idx, err := index.Open(index.ConfiguredPath())
				if err != nil {
					return "", err
				}
				defer idx.Close()
				old, oerr := idx.Get(ctx, u)
				doc, err := d.Fetch(ctx, fetch.FetchRequest{URL: u})
				if err != nil {
					return "", err
				}
				page := index.Page{URL: doc.FinalURL, Title: doc.Title, Body: doc.Markdown}
				if oerr != nil {
					_ = idx.Put(ctx, page)
					return "baseline indexed — future calls report changes", nil
				}
				added, removed := multisetDiff(old.Body, doc.Markdown)
				if len(added) == 0 && len(removed) == 0 {
					return "unchanged", nil
				}
				_ = idx.Put(ctx, page)
				return fmt.Sprintf("CHANGED +%d −%d lines", len(added), len(removed)), nil
			}),
		},
		{
			Name: "webx_similar", Title: "Find similar pages", Annotations: writesIndex,
			Description: "Use to find pages similar to a URL — distills the page's signature terms and matches against the local index (or live web with web=true).",
			Input: object(props{
				"url": str("URL to find similar pages for"),
				"num": num("max results (default 10)"),
				"web": flag("search the live web instead of the index"),
			}, "url"),
			Run: text(func(ctx context.Context, c *Call) (string, error) { return similar(ctx, d, c) }),
		},
		{
			Name: "webx_wayback", Title: "Fetch an archived snapshot", Annotations: readOnlyWeb,
			Description: "Use for deleted/paywalled/changed pages — pulls the nearest Wayback Machine snapshot as clean markdown.",
			Input: object(props{
				"url": str("URL to look up in the archive"),
				"ts":  str("target timestamp YYYYMMDD[hhmmss] — nearest capture wins"),
			}, "url"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				var a struct {
					URL string `json:"url"`
					TS  string `json:"ts"`
				}
				if err := c.bind(&a); err != nil {
					return "", err
				}
				if a.URL == "" {
					return "", errRequired("url")
				}
				body, _, ts, err := index.FetchWayback(ctx, a.URL, a.TS)
				if err != nil {
					return "", err
				}
				snap, cut := truncate(strings.TrimSpace(string(body)), 60000)
				if cut {
					snap += "\n\n(truncated)"
				}
				return fmt.Sprintf("# %s\nwayback snapshot %s\n\n%s", a.URL, ts, snap), nil
			}),
		},
		{
			Name: "webx_llms", Title: "Generate llms.txt from the index", Annotations: readOnlyLocal,
			Description: "Use to generate a whole-site llms.txt from the local index — the agent-discovery file, built from pages webx already knows.",
			Input: object(props{
				"host":  str("indexed host, e.g. go.dev"),
				"limit": num("max pages (default 200)"),
			}, "host"),
			Run: text(func(ctx context.Context, c *Call) (string, error) { return llmsTxt(ctx, c) }),
		},
		{
			Name: "webx_answer", Title: "Answer with citations", Annotations: readOnlyWeb,
			Description: "Use for a direct answer with citations — searches, reads top sources, and synthesizes via the configured LLM (extractive evidence when none is set).",
			Input: object(props{
				"query": str("question to answer"),
				"num":   num("sources to read (default 5)"),
				"llm":   flag("synthesize via WEBX_LLM_* (default true)"),
			}, "query"),
			Run: text(func(ctx context.Context, c *Call) (string, error) {
				var a struct {
					Query string `json:"query"`
					Num   int    `json:"num"`
					LLM   *bool  `json:"llm"`
				}
				if err := c.bind(&a); err != nil {
					return "", err
				}
				if a.Query == "" {
					return "", errRequired("query")
				}
				resp := d.Search(ctx, search.Request{
					Query: a.Query, Num: orDefault(a.Num, 5), Scrape: true, ScrapeChars: 8000,
				})
				evidence := marshalAsk(a.Query, resp, 12000)
				if a.LLM != nil && !*a.LLM {
					return evidence, nil
				}
				sys := "You answer questions using only the numbered web sources provided. " +
					"Cite claims with [n] markers matching the source numbers. Be precise; " +
					"say when sources disagree or are silent on part of the question."
				answer, err := fetch.LLMChat(ctx, sys, fmt.Sprintf("Question: %s\n\nSources:\n%s", a.Query, evidence), false)
				if err != nil {
					return evidence + "\n\n(llm unavailable: " + err.Error() + ")", nil
				}
				return answer + "\n\n---\n" + evidence, nil
			}),
		},
		{
			Name: "webx_batch", Title: "Scrape many URLs", Annotations: readOnlyWeb,
			Description: "Use to scrape many URLs in one call — concurrent fetches merged into one markdown result per URL. Faster than N webx_scrape calls.",
			Input: object(props{
				"urls":      arrOf(props{"type": "string"}, "URLs to fetch (max 20)"),
				"max_chars": num("truncate each page (default 8000)"),
				"fit":       str("keep only blocks relevant to this query"),
			}, "urls"),
			Run: text(func(ctx context.Context, c *Call) (string, error) { return batch(ctx, d, c) }),
		},
	}
}

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func urlArg(c *Call) (string, error) {
	var a struct {
		URL string `json:"url"`
	}
	if err := c.bind(&a); err != nil {
		return "", err
	}
	if a.URL == "" {
		return "", errRequired("url")
	}
	return a.URL, nil
}

func indentJSON(v any) string {
	out, _ := json.MarshalIndent(v, "", "  ")
	return string(out)
}

func scrape(ctx context.Context, d Deps, c *Call) (string, error) {
	var a struct {
		URL        string `json:"url"`
		MaxChars   int    `json:"max_chars"`
		Raw        bool   `json:"raw"`
		Browser    bool   `json:"browser"`
		Render     bool   `json:"render"`
		AutoRender bool   `json:"auto_render"`
		WaitFor    string `json:"wait_for"`
		Actions    string `json:"actions"`
		Fit        string `json:"fit"`
	}
	if err := c.bind(&a); err != nil {
		return "", err
	}
	if a.URL == "" {
		return "", errRequired("url")
	}
	doc, err := d.Fetch(ctx, fetch.FetchRequest{
		URL: a.URL, Raw: a.Raw, Browser: a.Browser,
		Render: a.Render || a.Actions != "", AutoRender: a.AutoRender,
		WaitFor: a.WaitFor, Actions: a.Actions, Fit: a.Fit,
	})
	if err != nil {
		return "", err
	}
	md := doc.Markdown
	if a.Fit != "" && doc.FitMarkdown != "" {
		md = doc.FitMarkdown
	}
	md, cut := truncate(md, a.MaxChars)
	note := ""
	if cut {
		note = " (truncated)"
	}
	return fmt.Sprintf("# %s\n%s%s\n\n%s", doc.Title, doc.FinalURL, note, md), nil
}

func doctor(ctx context.Context) string {
	var b strings.Builder
	for _, h := range search.Diagnose(ctx, "") {
		mark := "ok  "
		if !h.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(&b, "%s %-8s", mark, h.Name)
		if h.Results > 0 {
			fmt.Fprintf(&b, " %3d results", h.Results)
		}
		if h.Latency > 0 {
			fmt.Fprintf(&b, " %7s", h.Latency)
		}
		if h.Note != "" {
			b.WriteString("  " + h.Note)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func similar(ctx context.Context, d Deps, c *Call) (string, error) {
	var a struct {
		URL string `json:"url"`
		Num int    `json:"num"`
		Web bool   `json:"web"`
	}
	if err := c.bind(&a); err != nil {
		return "", err
	}
	if a.URL == "" {
		return "", errRequired("url")
	}
	a.Num = orDefault(a.Num, 10)
	idx, err := index.Open(index.ConfiguredPath())
	if err != nil {
		return "", err
	}
	defer idx.Close()
	if !a.Web {
		hits, err := index.Similar(ctx, idx, a.URL, a.Num)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		for _, h := range hits {
			fmt.Fprintf(&b, "%.1f  %s\n   %s\n", h.Score, h.Title, h.URL)
		}
		if b.Len() == 0 {
			return "no similar pages — index may be too thin (webx index/seed)", nil
		}
		return b.String(), nil
	}
	// Web mode — distill the page's signature, search live providers.
	page, err := idx.Get(ctx, a.URL)
	if err != nil {
		doc, ferr := d.Fetch(ctx, fetch.FetchRequest{URL: a.URL})
		if ferr != nil {
			return "", ferr
		}
		page = &index.Page{URL: doc.FinalURL, Title: doc.Title, Body: doc.Markdown}
		_ = idx.Put(ctx, *page)
	}
	terms := index.SignatureTerms(page)
	if terms == "" {
		return "", fmt.Errorf("couldn't distill a signature from %s", a.URL)
	}
	return marshalSearch(d.Search(ctx, search.Request{Query: terms, Num: a.Num + 4})), nil
}

func llmsTxt(ctx context.Context, c *Call) (string, error) {
	var a struct {
		Host  string `json:"host"`
		Limit int    `json:"limit"`
	}
	if err := c.bind(&a); err != nil {
		return "", err
	}
	if a.Host == "" {
		return "", errRequired("host")
	}
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(a.Host, "https://"), "http://"), "/")
	idx, err := index.Open(index.ConfiguredPath())
	if err != nil {
		return "", err
	}
	defer idx.Close()
	pages, err := idx.ListHost(ctx, host, orDefault(a.Limit, 200))
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		return "", fmt.Errorf("no pages for %s in the index — run webx index %s first", host, host)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n> Generated by webx from a local index (%d pages).\n\n", host, len(pages))
	bySection := map[string][]index.Page{}
	var order []string
	for _, p := range pages {
		section := "Pages"
		if u, err := url.Parse(p.URL); err == nil {
			if seg, _, _ := strings.Cut(strings.Trim(u.Path, "/"), "/"); seg != "" {
				section = seg
			}
		}
		if _, seen := bySection[section]; !seen {
			order = append(order, section)
		}
		bySection[section] = append(bySection[section], p)
	}
	for _, sec := range order {
		fmt.Fprintf(&b, "## %s\n\n", sec)
		for _, p := range bySection[sec] {
			title := p.Title
			if title == "" {
				title = p.URL
			}
			if blurb := firstLine(p.Body, 120); blurb != "" {
				fmt.Fprintf(&b, "- [%s](%s): %s\n", title, p.URL, blurb)
			} else {
				fmt.Fprintf(&b, "- [%s](%s)\n", title, p.URL)
			}
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

func batch(ctx context.Context, d Deps, c *Call) (string, error) {
	var a struct {
		URLs     []string `json:"urls"`
		MaxChars int      `json:"max_chars"`
		Fit      string   `json:"fit"`
	}
	if err := c.bind(&a); err != nil {
		return "", err
	}
	if len(a.URLs) == 0 {
		return "", errRequired("urls[]")
	}
	a.MaxChars = orDefault(a.MaxChars, 8000)
	a.URLs = a.URLs[:min(len(a.URLs), 20)] // synchronous call — bound the batch
	type result struct {
		body string
		err  error
	}
	out := make([]result, len(a.URLs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, u := range a.URLs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				out[i].err = ctx.Err()
				return
			}
			defer c.Progress.Report(float64(len(a.URLs)), u)
			doc, err := d.Fetch(ctx, fetch.FetchRequest{URL: u, Fit: a.Fit})
			if err != nil {
				out[i].err = err
				return
			}
			md := doc.Markdown
			if a.Fit != "" && doc.FitMarkdown != "" {
				md = doc.FitMarkdown
			}
			md, cut := truncate(md, a.MaxChars)
			if cut {
				md += "…"
			}
			out[i].body = fmt.Sprintf("# %s\n%s\n\n%s", doc.Title, doc.FinalURL, md)
		}()
	}
	wg.Wait()
	var b strings.Builder
	for i, r := range out {
		if r.err != nil {
			fmt.Fprintf(&b, "## %s\nERROR: %s\n\n---\n\n", a.URLs[i], r.err)
			continue
		}
		fmt.Fprintf(&b, "%s\n\n---\n\n", r.body)
	}
	return b.String(), nil
}

// ── formatting helpers ───────────────────────────────────────────────────

// firstLine returns the first non-empty content line, de-markdowned and
// truncated — a one-line blurb for llms.txt entries.
func firstLine(body string, max int) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "#*>- ")
		line = strings.NewReplacer("*", "", "`", "", "&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(line)
		if line == "" || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "!") {
			continue
		}
		if cut, ok := truncate(line, max-1); ok {
			return cut + "…"
		}
		return line
	}
	return ""
}

// multisetDiff — lines only in new (added) / only in old (removed).
func multisetDiff(old, new string) (added, removed []string) {
	count := map[string]int{}
	for _, l := range strings.Split(old, "\n") {
		count[l]++
	}
	for _, l := range strings.Split(new, "\n") {
		if count[l] > 0 {
			count[l]--
		} else {
			added = append(added, l)
		}
	}
	for l, n := range count {
		for ; n > 0; n-- {
			removed = append(removed, l)
		}
	}
	return added, removed
}

func marshalSearch(resp *search.Response) string {
	var b strings.Builder
	for name, e := range resp.Errors {
		fmt.Fprintf(&b, "[provider %s failed: %s]\n", name, e)
	}
	for i, r := range resp.Results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, r.Title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", r.Snippet)
		}
		for _, h := range r.Highlights {
			fmt.Fprintf(&b, "   > %s\n", h)
		}
		fmt.Fprintf(&b, "   via %s\n\n", strings.Join(r.Sources, "+"))
	}
	if b.Len() == 0 {
		return "no results"
	}
	return b.String()
}

func marshalAsk(question string, resp *search.Response, charBudget int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", question)
	n := 0
	for i, r := range resp.Results {
		if len(r.Highlights) == 0 && r.Content == "" && r.Snippet == "" {
			continue
		}
		var sec strings.Builder
		fmt.Fprintf(&sec, "## [%d] %s\n%s\n\n", i+1, r.Title, r.URL)
		switch {
		case len(r.Highlights) > 0:
			for _, h := range r.Highlights {
				fmt.Fprintf(&sec, "> %s\n\n", h)
			}
		case r.Content != "":
			c, cut := truncate(r.Content, 1500)
			if cut {
				c += "…"
			}
			sec.WriteString(c + "\n\n")
		default:
			fmt.Fprintf(&sec, "> %s\n\n", r.Snippet)
		}
		if b.Len()+sec.Len() > charBudget {
			break
		}
		b.WriteString(sec.String())
		n++
	}
	for name, e := range resp.Errors {
		fmt.Fprintf(&b, "[provider %s failed: %s]\n", name, e)
	}
	if n == 0 {
		return "no usable sources found"
	}
	return b.String()
}
