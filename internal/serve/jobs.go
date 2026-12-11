package serve

// jobs.go — the research, extract and agent job kinds, plus the synchronous
// /agent endpoint they share a pipeline with. Job runners write their
// primary payload into job.Result and per-URL evidence into job_pages so the
// same status/pagination/SSE machinery serves every kind.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/research"
	"github.com/kasyap1234/webx/web/search"
)

// ── async research ───────────────────────────────────────────────────────

// runResearchJob executes a queued research job — same pipeline as the
// synchronous /research route, result stored on the job record.
func (s *Server) runResearchJob(run *jobRun) {
	var p struct {
		Query        string         `json:"query"`
		MaxSources   int            `json:"max_sources"`
		SubQueries   int            `json:"sub_queries"`
		OutputSchema map[string]any `json:"output_schema"`
		Webhook      string         `json:"webhook_url"`
		Secret       string         `json:"webhook_secret"`
	}
	if err := json.Unmarshal(run.job.Params, &p); err != nil || p.Query == "" {
		run.fail("bad params: need query")
		return
	}
	rep, err := research.Run(run.ctx, p.Query, research.Options{
		MaxSources: p.MaxSources, SubQueries: p.SubQueries, Schema: p.OutputSchema,
		Policy: s.guard.Policy(),
	}, nil)
	if err != nil {
		run.fail(err.Error())
		return
	}
	raw, _ := json.Marshal(rep)
	_ = s.store.SetResult(run.ctx, run.job.ID, run.job.Token, string(raw))
	// Sources land as pages too — the pagination/SSE/progress views stay
	// meaningful for long reports. Each source is one metered result.
	for _, src := range rep.Sources {
		meta, _ := json.Marshal(map[string]any{"kind": "source"})
		run.page(store.JobPage{URL: src.URL, Title: src.Title, Body: src.Excerpt, Meta: meta}, 1)
	}
	run.complete(p.Webhook, p.Secret)
}

// ── async extract (wildcard + multi-url) ─────────────────────────────────

// extractWorkers bounds extract fan-out — extraction is fetch-bound, not CPU.
const extractWorkers = 4

// runExtractJob handles "extract" jobs — wildcard domains
// (example.com/* → map → extract each discovered page) or an explicit
// URL list. Extraction honors css-selector schemas (free) and LLM schemas.
func (s *Server) runExtractJob(run *jobRun) {
	var p extractReq
	if err := json.Unmarshal(run.job.Params, &p); err != nil {
		run.fail("bad params: " + err.Error())
		return
	}
	targets, err := s.extractTargets(run, p)
	if err != nil {
		run.fail(err.Error())
		return
	}
	if len(targets) == 0 {
		run.fail("no urls resolved")
		return
	}
	_ = s.store.SetTotal(run.ctx, run.job.ID, run.job.Token, len(targets))

	sem := make(chan struct{}, extractWorkers)
	var wg sync.WaitGroup
	for _, u := range targets {
		if run.ctx.Err() != nil || run.userCancelled() {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			defer func() { <-sem }()
			defer run.guard()
			s.extractOne(run, p, u)
		}(u)
	}
	wg.Wait()
	run.complete(p.Webhook, p.Secret)
}

// extractTargets expands wildcards ("example.com/*" maps the site first,
// like Firecrawl's extract job). Every wildcard host and every discovered
// URL passes the target policy; refused discoveries are dropped.
func (s *Server) extractTargets(run *jobRun, p extractReq) ([]string, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 50
	}
	var targets []string
	for _, u := range append([]string{p.URL}, p.URLs...) {
		switch {
		case u == "":
		case strings.Contains(u, "*"):
			host := wildcardHost(u)
			if err := s.checkTarget(run.ctx, host); err != nil {
				return nil, fmt.Errorf("target refused: %w", err)
			}
			base, err := url.Parse(host)
			if err != nil {
				continue
			}
			found, err := index.DiscoverURLsWith(run.ctx, base, limit, s.discoverOpts())
			if err != nil {
				return nil, fmt.Errorf("map %s: %w", host, err)
			}
			targets = append(targets, s.allowedURLs(run.ctx, found)...)
		default:
			targets = append(targets, u)
		}
	}
	return targets, nil
}

// allowedURLs filters URLs through the target policy.
func (s *Server) allowedURLs(ctx context.Context, urls []string) []string {
	kept := make([]string, 0, len(urls))
	for _, u := range urls {
		if s.checkTarget(ctx, u) == nil {
			kept = append(kept, u)
		}
	}
	return kept
}

// extractOne runs the css-or-llm extraction for one URL into the job's
// page list — failures become error-meta pages, not job failures.
func (s *Server) extractOne(run *jobRun, p extractReq, u string) {
	if err := s.checkTarget(run.ctx, u); err != nil {
		run.page(refusedPage(u, err), 0)
		return
	}
	if len(p.CSS) > 0 {
		s.extractCSS(run, p, u)
		return
	}
	res, err := s.llmExtract(run.ctx, fetch.ExtractRequest{
		URL: u, Schema: p.Schema, Prompt: p.Prompt, Browser: p.Browser,
		Session: scopedSession(run.job.OwnerID, p.Session),
	})
	if err != nil {
		run.page(errPage(u, err), 0)
		return
	}
	body, _ := json.Marshal(res.Data)
	meta, _ := json.Marshal(map[string]any{"extractor": "llm", "model": res.Model, "ok": res.OK, "err": res.Err})
	run.page(store.JobPage{URL: u, Title: res.Title, Body: string(body), Meta: meta}, 2) // LLM extraction bills double
}

func (s *Server) extractCSS(run *jobRun, p extractReq, u string) {
	doc, err := s.fetch(run.ctx, p.scrapeOptions(u).fetchRequest(run.job.OwnerID))
	if err != nil {
		run.page(errPage(u, err), 0)
		return
	}
	if err := s.checkTarget(run.ctx, doc.FinalURL); err != nil {
		run.page(refusedPage(u, err), 0)
		return
	}
	data, err := fetch.ExtractCSS([]byte(doc.HTML), p.CSS)
	if err != nil {
		run.page(errPage(u, err), 0)
		return
	}
	body, _ := json.Marshal(data)
	run.page(store.JobPage{
		URL: u, Title: doc.Title, Body: string(body),
		Meta: json.RawMessage(`{"extractor":"css"}`),
	}, 1)
}

// ── /agent — goal-driven extraction ──────────────────────────────────────

// agentReq drives the goal-only endpoint — Firecrawl /agent parity:
// hand us a goal, we find the pages and extract what's asked.
type agentReq struct {
	Goal    string         `json:"goal"`
	URL     string         `json:"url"`    // optional site constraint
	URLs    []string       `json:"urls"`   // explicit candidate pages (skips discovery)
	Schema  map[string]any `json:"schema"` // optional structured output
	Limit   int            `json:"limit"`  // candidate pages to read, default 5
	Async   bool           `json:"async"`  // queue as a job when a store is attached
	Render  bool           `json:"render"` // render candidate pages
	Webhook string         `json:"webhook_url"`
	Secret  string         `json:"webhook_secret"`
}

// normalize applies the same URL handling as Firecrawl's /v2/agent: a single
// url in urls[] is a site hint that drives discovery.
func (r *agentReq) normalize() {
	if r.URL != "" {
		r.URL = withScheme(r.URL)
	} else if len(r.URLs) == 1 {
		r.URL = withScheme(r.URLs[0])
	}
}

// agent composes primitives: site given → map + pick candidates; no site
// → fused search for candidates. Each candidate is fit-scraped then
// LLM-extracted toward the goal. Provenance always comes back.
func (s *Server) agent(w http.ResponseWriter, r *http.Request) {
	var req agentReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Goal == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {goal}")
		return
	}
	req.normalize()
	if req.Async {
		job, _, ok := s.submitJob(w, r, jobSpec{kind: "agent", total: 1, params: req, webhook: req.Webhook})
		if !ok {
			return
		}
		writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": "/crawl/" + job.ID})
		return
	}
	if err := s.checkTargets(r.Context(), jobTargets("agent", mustJSON(req))); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	out, err := s.runAgent(r.Context(), ownerID(r), req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, out)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// runAgentJob is the queued form of /agent.
func (s *Server) runAgentJob(run *jobRun) {
	var req agentReq
	if err := json.Unmarshal(run.job.Params, &req); err != nil {
		run.fail("bad params: " + err.Error())
		return
	}
	req.normalize()
	if err := s.checkTargets(run.ctx, jobTargets("agent", run.job.Params)); err != nil {
		run.fail("target refused: " + err.Error())
		return
	}
	out, err := s.runAgent(run.ctx, run.job.OwnerID, req)
	if err != nil {
		run.fail(err.Error())
		return
	}
	raw, _ := json.Marshal(out["data"])
	_ = s.store.SetResult(run.ctx, run.job.ID, run.job.Token, string(raw))
	if sources, ok := out["sources"].([]map[string]any); ok {
		for _, src := range sources {
			u, _ := src["url"].(string)
			t, _ := src["title"].(string)
			run.page(store.JobPage{URL: u, Title: t}, 1)
		}
	}
	run.complete(req.Webhook, req.Secret)
}

// runAgent does the actual goal → answer composition, bounded by Limit.
// One retry round when every extraction misses — widen the candidate set
// and try again. Literature on agent loops agrees on bounded iterations
// with a verifiable stop: two rounds max, success = a non-empty answer.
func (s *Server) runAgent(ctx context.Context, owner string, req agentReq) (map[string]any, error) {
	limit := min(max(req.Limit, 0), 10)
	if limit == 0 {
		limit = 5
	}
	expand := false // second round pulls the deeper candidate slice
	for round := 0; round < 2; round++ {
		candidates, err := s.agentCandidates(ctx, req, limit, expand)
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			return nil, fmt.Errorf("no candidate pages found for goal")
		}
		out := s.agentExtract(ctx, owner, req, candidates)
		if agentSucceeded(out) || round == 1 {
			return out, nil
		}
		expand = true
	}
	return nil, fmt.Errorf("unreachable")
}

// agentCandidates picks the pages to read — explicit URLs, site discovery,
// or fused search — and drops any the target policy refuses. expand pulls
// the deeper slice for the retry round.
func (s *Server) agentCandidates(ctx context.Context, req agentReq, limit int, expand bool) ([]string, error) {
	c, err := s.rawCandidates(ctx, req, limit, expand)
	if err != nil {
		return nil, err
	}
	return s.allowedURLs(ctx, c), nil
}

func (s *Server) rawCandidates(ctx context.Context, req agentReq, limit int, expand bool) ([]string, error) {
	if len(req.URLs) > 1 {
		return req.URLs[:min(limit, len(req.URLs))], nil
	}
	if req.URL != "" {
		base, err := url.Parse(req.URL)
		if err != nil {
			return nil, err
		}
		urls, err := index.DiscoverURLsWith(ctx, base, 200, s.discoverOpts())
		if err != nil {
			return nil, fmt.Errorf("map %s: %w", req.URL, err)
		}
		n := limit
		if expand {
			n = limit * 2 // retry reaches past the obvious pages
		}
		c := pickByGoal(urls, req.Goal, n)
		if expand && len(c) > limit {
			c = c[limit:] // skip what round 1 already read
		}
		if len(c) == 0 && !expand {
			c = []string{req.URL}
		}
		return c, nil
	}
	resp := s.searchWeb(ctx, search.Request{Query: req.Goal, Num: limit * 2})
	c := make([]string, 0, limit*2)
	for _, r := range resp.Results {
		c = append(c, r.URL)
	}
	if expand && len(c) > limit {
		c = c[limit:]
	} else if len(c) > limit {
		c = c[:limit]
	}
	return c, nil
}

// agentAnswer is one candidate's extraction outcome.
type agentAnswer struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

// agentWorkers bounds concurrent candidate reads.
const agentWorkers = 3

// defaultAgentSchema is the generic shape used when the caller didn't pin
// one — the model shapes the JSON; we only insist it answers the goal.
var defaultAgentSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"answer":   map[string]any{"type": "string", "description": "direct answer to the goal"},
		"evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"found":    map[string]any{"type": "boolean"},
	},
}

// agentExtract fit-scrapes each candidate then LLM-extracts toward the goal.
func (s *Server) agentExtract(ctx context.Context, owner string, req agentReq, candidates []string) map[string]any {
	answers := make([]agentAnswer, 0, len(candidates))
	sources := make([]map[string]any, 0, len(candidates))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, agentWorkers)
	for _, u := range candidates {
		wg.Add(1)
		sem <- struct{}{}
		go func(u string) {
			defer wg.Done()
			defer func() { <-sem }()
			defer guardGo("agent read")
			ans, src := s.agentRead(ctx, owner, req, u)
			mu.Lock()
			answers = append(answers, ans)
			if src != nil {
				sources = append(sources, src)
			}
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	return map[string]any{
		"success": true,
		"goal":    req.Goal,
		"data":    answers,
		"sources": sources,
	}
}

// agentRead fetches one candidate and extracts toward the goal; src is nil
// when the page could not be read.
func (s *Server) agentRead(ctx context.Context, owner string, req agentReq, u string) (agentAnswer, map[string]any) {
	opts := &scrapeReq{URL: u, Fit: req.Goal, Render: req.Render}
	doc, err := s.fetch(ctx, opts.fetchRequest(owner))
	if err == nil {
		err = s.checkTarget(ctx, doc.FinalURL)
	}
	if err != nil {
		return agentAnswer{URL: u, Error: err.Error()}, nil
	}
	src := map[string]any{"url": doc.FinalURL, "title": doc.Title}
	schema := req.Schema
	if schema == nil {
		schema = defaultAgentSchema
	}
	// Feed the already-scraped page back — no second fetch.
	md := doc.FitMarkdown
	if md == "" {
		md = doc.Markdown
	}
	res, err := s.llmExtract(ctx, fetch.ExtractRequest{
		URL: doc.FinalURL, Title: doc.Title, Markdown: md,
		Schema: schema, Prompt: req.Goal,
	})
	if err != nil {
		return agentAnswer{URL: doc.FinalURL, Title: doc.Title, Error: err.Error()}, src
	}
	return agentAnswer{URL: doc.FinalURL, Title: doc.Title, Data: res.Data}, src
}

// agentSucceeded reports whether any extraction produced real data —
// the verifiable stop for the retry loop.
func agentSucceeded(out map[string]any) bool {
	answers, _ := out["data"].([]agentAnswer)
	for _, a := range answers {
		if a.Data == nil {
			continue
		}
		// The default schema's found:false is an honest miss, not success.
		if m, ok := a.Data.(map[string]any); ok {
			if f, ok := m["found"].(bool); ok && !f {
				continue
			}
		}
		return true
	}
	return false
}

// pickByGoal scores discovered URLs by goal-term hits in the path —
// "pricing" goals land on /pricing pages without an LLM routing call.
func pickByGoal(urls []string, goal string, limit int) []string {
	terms := strings.Fields(strings.ToLower(goal))
	type scored struct {
		u string
		s int
	}
	list := make([]scored, 0, len(urls))
	for _, u := range urls {
		pu, err := url.Parse(u)
		if err != nil {
			continue
		}
		path := strings.ToLower(pu.Path + " " + pu.RawQuery)
		sc := 0
		for _, t := range terms {
			if len(t) > 2 && strings.Contains(path, t) {
				sc++
			}
		}
		list = append(list, scored{u, sc})
	}
	var out []string
	// two passes: scored hits first, then fill with discovery order.
	for want := 0; want < 2 && len(out) < limit; want++ {
		for _, c := range list {
			if len(out) >= limit {
				break
			}
			if want == 0 && c.s == 0 {
				continue
			}
			if want == 1 && c.s > 0 {
				continue
			}
			out = append(out, c.u)
		}
	}
	return out
}
