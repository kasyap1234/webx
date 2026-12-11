// Package research implements multi-query deep research — the Tavily
// /research idea, composed from pieces webx already has: query expansion
// via the configured LLM, fused metasearch per sub-query, --fit-scraped
// source content, and a cited synthesis pass. Every stage degrades
// gracefully: no LLM → single-query + excerpts instead of a report.
package research

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/netguard"
	"github.com/kasyap1234/webx/web/search"
)

// Report is the research run's output — the synthesized markdown plus the
// sources it cites and the sub-queries it fanned out to.
type Report struct {
	Query    string          `json:"query"`
	Queries  []string        `json:"queries"`        // expanded sub-queries actually searched
	Report   string          `json:"report"`         // markdown, [n]-cited
	JSON     json.RawMessage `json:"json,omitempty"` // set when output_schema was requested
	Sources  []Source        `json:"sources"`
	Fallback bool            `json:"fallback,omitempty"` // no LLM → excerpts only
}

// Source is one fetched page the report may cite — index i maps to [i+1].
type Source struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt,omitempty"` // fit-filtered content used as evidence
}

// Options tunes a research run.
type Options struct {
	MaxSources int // sources to fetch, 0 -> 6
	SubQueries int // expansion count, 0 -> 3
	// SearchConcurrency bounds parallel sub-query searches, 0 -> 3.
	SearchConcurrency int
	// FetchConcurrency bounds parallel source fetches, 0 -> 4.
	FetchConcurrency int
	// Schema, when set, switches the synthesis pass to structured output —
	// Tavily's output_schema: the report comes back as JSON matching the
	// schema, with a "sources" field listing cited indices.
	Schema map[string]any
	// Policy, when non-nil, guards every fetch (and the search scrape path).
	// nil = no guard.
	Policy *netguard.Policy
}

// Deps are the pipeline's external effects, injectable so the orchestration
// (parallelism, dedup, source cap, ordering) is testable without a network.
// Zero fields fall back to the real implementations.
type Deps struct {
	Search func(ctx context.Context, req search.Request) *search.Response
	Fetch  func(ctx context.Context, req fetch.FetchRequest) (*fetch.Document, error)
	Chat   func(ctx context.Context, system, user string, jsonMode bool) (string, error)
}

func (d Deps) withDefaults() Deps {
	if d.Search == nil {
		d.Search = search.Search
	}
	if d.Fetch == nil {
		d.Fetch = fetch.Fetch
	}
	if d.Chat == nil {
		d.Chat = fetch.LLMChat
	}
	return d
}

// Run executes the pipeline: expand → search → fit-scrape → synthesize.
func Run(ctx context.Context, query string, opts Options, logf func(string, ...any)) (*Report, error) {
	return RunWith(ctx, query, opts, Deps{}, logf)
}

// RunWith is Run with injectable dependencies.
func RunWith(ctx context.Context, query string, opts Options, deps Deps, logf func(string, ...any)) (*Report, error) {
	deps = deps.withDefaults()
	if opts.MaxSources <= 0 {
		opts.MaxSources = 6
	}
	if opts.SubQueries <= 0 {
		opts.SubQueries = 3
	}
	if opts.SearchConcurrency <= 0 {
		opts.SearchConcurrency = 3
	}
	if opts.FetchConcurrency <= 0 {
		opts.FetchConcurrency = 4
	}
	rep := &Report{Query: query}

	// 1 — expand into sub-queries. LLM down → just the original query.
	queries := expand(ctx, deps.Chat, query, opts.SubQueries)
	rep.Queries = queries
	if logf != nil && len(queries) > 1 {
		logf("expanded into %d sub-queries", len(queries))
	}

	// 2 — fused search per sub-query (bounded parallelism), dedup by URL in
	// query order so the merged candidate list is deterministic.
	hits := searchAll(ctx, deps.Search, queries, opts.SearchConcurrency)
	if len(hits) == 0 {
		return nil, fmt.Errorf("research: no sources found for %q", query)
	}
	if len(hits) > opts.MaxSources*2 {
		hits = hits[:opts.MaxSources*2]
	}

	// 3 — fetch sources with --fit so each contributes only relevant chunks.
	rep.Sources = fetchSources(ctx, deps.Fetch, query, hits, opts, logf)
	if len(rep.Sources) == 0 {
		return nil, fmt.Errorf("research: all %d candidate sources failed to fetch", len(hits))
	}

	// 4 — synthesize a cited report; LLM down → structured excerpts.
	if len(opts.Schema) > 0 {
		rep.JSON, rep.Fallback = synthesizeSchema(ctx, deps.Chat, query, rep.Sources, opts.Schema)
		if len(rep.JSON) > 0 {
			rep.Report = string(rep.JSON)
		}
		return rep, nil
	}
	rep.Report, rep.Fallback = synthesize(ctx, deps.Chat, query, rep.Sources)
	return rep, nil
}

// searchAll runs one search per query with at most conc in flight and merges
// the results deduplicated by URL, ordered by (query order, rank).
func searchAll(ctx context.Context, do func(context.Context, search.Request) *search.Response, queries []string, conc int) []search.Result {
	perQuery := make([][]search.Result, len(queries))
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if resp := do(ctx, search.Request{Query: q, Num: 8}); resp != nil {
				perQuery[i] = resp.Results
			}
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	var hits []search.Result
	for _, results := range perQuery {
		for _, r := range results {
			if !seen[r.URL] {
				seen[r.URL] = true
				hits = append(hits, r)
			}
		}
	}
	return hits
}

// fetchSources fetches candidate hits with bounded concurrency and returns at
// most opts.MaxSources sources in candidate (rank) order. The cap is enforced
// under the lock that guards the result set, so concurrent workers can never
// push it past MaxSources (the old unlocked len() check could).
func fetchSources(ctx context.Context, do func(context.Context, fetch.FetchRequest) (*fetch.Document, error),
	query string, hits []search.Result, opts Options, logf func(string, ...any)) []Source {

	type ranked struct {
		rank int
		src  Source
	}
	var (
		mu       sync.Mutex
		accepted []ranked
		next     int // next candidate index to claim
		wg       sync.WaitGroup
	)
	// claim hands out the next candidate, or false once the cap is reached or
	// candidates run out.
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(accepted) >= opts.MaxSources || next >= len(hits) || ctx.Err() != nil {
			return 0, false
		}
		next++
		return next - 1, true
	}
	for range min(opts.FetchConcurrency, len(hits)) {
		wg.Go(func() {
			for {
				i, ok := claim()
				if !ok {
					return
				}
				r := hits[i]
				doc, err := do(ctx, fetch.FetchRequest{URL: r.URL, Fit: query, AutoRender: false, Policy: opts.Policy})
				if err != nil {
					if logf != nil {
						logf("source %s: %v", r.URL, err)
					}
					continue
				}
				content := doc.FitMarkdown
				if content == "" {
					content = doc.Markdown
				}
				content = index.TruncateEllipsis(content, 3000)
				title := doc.Title
				if title == "" {
					title = r.Title
				}
				mu.Lock()
				if len(accepted) < opts.MaxSources {
					accepted = append(accepted, ranked{i, Source{URL: doc.FinalURL, Title: title, Excerpt: content}})
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	sort.Slice(accepted, func(a, b int) bool { return accepted[a].rank < accepted[b].rank })
	out := make([]Source, len(accepted))
	for i, a := range accepted {
		out[i] = a.src
	}
	return out
}

type chatFunc = func(ctx context.Context, system, user string, jsonMode bool) (string, error)

// synthesizeSchema is synthesize with a JSON-schema contract — the LLM
// fills the caller's shape from the same numbered sources.
func synthesizeSchema(ctx context.Context, chat chatFunc, query string, sources []Source, schema map[string]any) (json.RawMessage, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "QUESTION: %s\n\nSOURCES (cite as [n]):\n", query)
	for i, s := range sources {
		fmt.Fprintf(&b, "---\n[%d] %s\n%s\n%s\n", i+1, s.Title, s.URL, s.Excerpt)
	}
	schemaJSON, _ := json.Marshal(schema)
	out, err := chat(ctx,
		`You are a research engine for coding agents. Answer the question from the numbered sources and return ONLY a JSON object matching this JSON Schema: `+string(schemaJSON)+`. Include a "citations" array of source indices you relied on (e.g. [1,3]). No prose outside the JSON.`,
		b.String(), true)
	if err != nil {
		return nil, true
	}
	out = strings.TrimSpace(out)
	out = strings.TrimPrefix(out, "```json")
	out = strings.TrimPrefix(out, "```")
	out = strings.TrimSuffix(out, "```")
	out = strings.TrimSpace(out)
	if !json.Valid([]byte(out)) {
		return nil, true
	}
	return json.RawMessage(out), false
}

// expand asks the LLM for search sub-queries; graceful single-query fallback.
func expand(ctx context.Context, chat chatFunc, query string, n int) []string {
	out, err := chat(ctx,
		`You expand a research question into web search sub-queries. Reply ONLY as JSON: {"queries":["q1","q2","q3"]}. Make them diverse: definition/mechanism, practical how-to, current state/pitfalls.`,
		fmt.Sprintf("Question: %s\nReturn %d sub-queries.", query, n), true)
	if err != nil {
		return []string{query}
	}
	out = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(out), "```json"), "```")
	out = strings.TrimSuffix(out, "```")
	var parsed struct {
		Queries []string `json:"queries"`
	}
	if json.Unmarshal([]byte(out), &parsed) != nil || len(parsed.Queries) == 0 {
		return []string{query}
	}
	queries := append([]string{query}, parsed.Queries...)
	if len(queries) > n+1 {
		queries = queries[:n+1]
	}
	return queries
}

// synthesize writes the cited report. Fallback = numbered excerpts when no
// LLM is configured — still useful, honestly labeled.
func synthesize(ctx context.Context, chat chatFunc, query string, sources []Source) (string, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "QUESTION: %s\n\nSOURCES (cite as [n]):\n", query)
	for i, s := range sources {
		fmt.Fprintf(&b, "---\n[%d] %s\n%s\n%s\n", i+1, s.Title, s.URL, s.Excerpt)
	}
	report, err := chat(ctx,
		`You are a research engine for coding agents. Write a concise markdown report answering the question from the numbered sources. Rules: cite every claim as [n] inline; prefer code/API specifics over generalities; end with a "Sources" section listing [n] title — URL. Under 600 words.`,
		b.String(), false)
	if err != nil {
		var fb strings.Builder
		fmt.Fprintf(&fb, "# %s\n\n*(LLM unavailable — source excerpts below)*\n\n", query)
		for i, s := range sources {
			fmt.Fprintf(&fb, "## [%d] %s\n%s\n\n%s\n\n", i+1, s.Title, s.URL, s.Excerpt)
		}
		return fb.String(), true
	}
	return report, false
}
