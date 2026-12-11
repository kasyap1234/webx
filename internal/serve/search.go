package serve

// search.go — POST /search and POST /answer.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/search"
)

type searchReq struct {
	Query          string   `json:"query"`
	Limit          int      `json:"limit"`
	Providers      []string `json:"providers"`
	Scrape         bool     `json:"scrape"`
	ScrapeChars    int      `json:"scrape_chars"`    // cap per-result content chars
	HighlightsOnly bool     `json:"highlights_only"` // excerpts only, no full content (token-saver)
	Rerank         bool     `json:"rerank"`
	Site           string   `json:"site"`
	Domains        []string `json:"domains"`         // Exa includeDomains
	ExcludeDomains []string `json:"exclude_domains"` // Exa excludeDomains
	After          string   `json:"after"`           // RFC3339 or YYYY-MM-DD — Exa startPublishedDate
	Before         string   `json:"before"`          // Exa endPublishedDate
	Topic          string   `json:"topic"`           // "news" → freshness + news providers
	Lang           string   `json:"lang"`
	Location       string   `json:"location"` // ISO country hint (Exa userLocation / FC location)
	Category       string   `json:"category"` // vertical preset: developer → code/docs providers only
	Answer         bool     `json:"answer"`   // cited extractive answer (Tavily include_answer)
	Exact          bool     `json:"exact"`    // phrase-match verbatim
	Semantic       bool     `json:"semantic"`
	Fresh          bool     `json:"fresh"`          // bypass the result cache — still writes
	Render         bool     `json:"render"`         // render every scraped result
	AutoRender     bool     `json:"auto_render"`    // escalate scrapes on JS-shells/bot-walls
	Browser        bool     `json:"browser"`        // Chrome-fingerprint transport for scrapes
	Session        string   `json:"session"`        // cookie jar for provider calls + scrapes
	Depth          string   `json:"depth"`          // fast | basic | advanced (Tavily search_depth)
	Sources        []string `json:"sources"`        // web (default) | news | images
	Subpages       int      `json:"subpages"`       // subpages to crawl per top result (Exa)
	SubpageTarget  []string `json:"subpage_target"` // keywords steering subpage picks
	Collection     string   `json:"collection"`     // named local-index corpus
}

// search answers Firecrawl's /search shape: {query} → {data:[{url,...}]} —
// plus webx extras (sources, errors) that clients can ignore harmlessly.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	var req searchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {query}")
		return
	}
	after, err := parseDate(req.After)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "after: "+err.Error())
		return
	}
	before, err := parseDate(req.Before)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "before: "+err.Error())
		return
	}
	scrape, highlightsOnly := req.Scrape, req.HighlightsOnly
	if req.Answer && !scrape {
		// Answers need evidence — scrape top results at highlights depth.
		scrape, highlightsOnly = true, true
	}
	if err := validSessionName(req.Session); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Collections open arbitrary ~/.webx/index-<name>.db files, so only
	// admins may name one; everyone else searches their own tenant index.
	if req.Collection != "" && !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "collection requires an admin key")
		return
	}
	idxPath, ok := indexPath(ownerID(r))
	if !ok {
		writeErr(w, http.StatusForbidden, "no index for this key")
		return
	}
	if req.Collection != "" {
		idxPath = "" // admin-chosen corpus; Collection resolves it
	}
	resp := s.searchWeb(r.Context(), search.Request{
		IndexPath: idxPath,
		Query:     req.Query, Num: req.Limit, Providers: req.Providers,
		Site: req.Site, Scrape: scrape, ScrapeChars: req.ScrapeChars,
		HighlightsOnly: highlightsOnly, Rerank: req.Rerank, Answer: req.Answer,
		Domains: req.Domains, ExcludeDomains: req.ExcludeDomains,
		After: after, Before: before, Topic: req.Topic, Lang: req.Lang,
		Location: req.Location, Category: req.Category,
		Exact: req.Exact, Semantic: req.Semantic, Fresh: req.Fresh,
		Render: req.Render, AutoRender: req.AutoRender,
		Browser: req.Browser, Session: scopedSession(ownerID(r), req.Session),
		Depth: req.Depth, Sources: req.Sources,
		Subpages: req.Subpages, SubpageTarget: req.SubpageTarget,
		Collection: req.Collection,
	})
	out := map[string]any{"success": true}
	// Typed sources get a Firecrawl/Exa-shaped grouped payload; a plain
	// web search keeps the flat array for backward compatibility.
	if typed := typedSources(req.Sources); typed {
		out["data"] = groupByType(resp.Results)
	} else {
		out["data"] = resp.Results
	}
	if len(resp.Errors) > 0 {
		out["errors"] = resp.Errors
	}
	if len(resp.ProviderMs) > 0 {
		out["provider_ms"] = resp.ProviderMs
	}
	if resp.CacheHit {
		out["cache_hit"] = true
	}
	if resp.Answer != "" {
		out["answer"] = resp.Answer
	}
	writeJSON(w, out)
}

// typedSources reports whether the request asks for non-web verticals.
func typedSources(sources []string) bool {
	for _, s := range sources {
		if s == "news" || s == "images" {
			return true
		}
	}
	return false
}

// groupByType buckets fused results by vertical — web results stay
// untyped in the "web" bucket so mixed sources never lose hits.
func groupByType(results []search.Result) map[string]any {
	out := map[string]any{"web": []search.Result{}, "news": []search.Result{}, "images": []search.Result{}}
	for _, r := range results {
		switch r.Type {
		case "news":
			out["news"] = append(out["news"].([]search.Result), r)
		case "images":
			out["images"] = append(out["images"].([]search.Result), r)
		default:
			out["web"] = append(out["web"].([]search.Result), r)
		}
	}
	return out
}

// parseDate accepts RFC3339 or bare YYYY-MM-DD (Exa's startPublishedDate
// takes ISO-8601; bare dates are friendlier for agents typing requests).
func parseDate(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

type answerReq struct {
	Query     string   `json:"query"`
	Num       int      `json:"num"`       // sources to cite (default 5)
	Providers []string `json:"providers"` // restrict the fused-search set
	Domains   []string `json:"domains"`   // Exa includeDomains
	LLM       bool     `json:"llm"`       // synthesize via WEBX_LLM_* (else extractive only)
	MaxTokens int      `json:"max_tokens"`
}

// answer is Exa's /answer + Tavily's include_answer — the product they
// bill for. We ground every response in extractive evidence (free,
// deterministic) and only mark answer_type:"llm" when a configured LLM
// actually synthesized; when none did the caller gets citations they can
// synthesize themselves instead of a confident-sounding guess.
func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	var req answerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {query}")
		return
	}
	num := req.Num
	if num <= 0 {
		num = 5
	}
	idxPath, ok := indexPath(ownerID(r))
	if !ok {
		writeErr(w, http.StatusForbidden, "no index for this key")
		return
	}
	resp := s.searchWeb(r.Context(), search.Request{
		IndexPath: idxPath,
		Query:     req.Query, Num: num, Providers: req.Providers,
		Domains: req.Domains, Scrape: true, ScrapeChars: 8000,
	})

	budget := req.MaxTokens * 4
	if budget <= 0 {
		budget = 12000
	}
	cites, evidence := answerSources(resp, budget)

	out := map[string]any{
		"success":     true,
		"answer":      nil,
		"answer_type": "extractive",
		"evidence_md": evidence,
		"citations":   cites,
	}
	if req.LLM && evidence != "" {
		sys := "You answer questions using only the numbered web sources provided. " +
			"Cite claims with [n] markers matching the source numbers. Be precise; " +
			"say when sources disagree or are silent on part of the question."
		user := fmt.Sprintf("Question: %s\n\nSources:\n%s", req.Query, evidence)
		if text, err := fetch.LLMChat(r.Context(), sys, user, false); err == nil {
			out["answer"] = text
			out["answer_type"] = "llm"
			// ALCE-style groundedness: every [n] marker must tag a sentence
			// the source actually supports. Cheap lexical proxy, honest flag.
			v, u := VerifyCitations(text, evidenceSections(evidence))
			if len(v)+len(u) > 0 {
				out["citation_check"] = map[string]any{"verified": v, "unverified": u}
			}
		} else {
			out["llm_error"] = err.Error()
		}
	}
	if len(resp.Errors) > 0 {
		out["errors"] = resp.Errors
	}
	if len(resp.ProviderMs) > 0 {
		out["provider_ms"] = resp.ProviderMs
	}
	if resp.CacheHit {
		out["cache_hit"] = true
	}
	writeJSON(w, out)
}

// answerSources renders the numbered-source evidence block (same shape as
// `webx ask`) and the parallel citations array — [n] markers line up.
func answerSources(resp *search.Response, budget int) ([]map[string]any, string) {
	var cites []map[string]any
	var b strings.Builder
	n := 0
	for _, r := range resp.Results {
		if len(r.Highlights) == 0 && r.Content == "" && r.Snippet == "" {
			continue
		}
		var sec strings.Builder
		fmt.Fprintf(&sec, "## [%d] %s\n%s\n\n", n+1, r.Title, r.URL)
		if len(r.Highlights) > 0 {
			for _, h := range r.Highlights {
				fmt.Fprintf(&sec, "> %s\n\n", h)
			}
		} else if r.Content != "" {
			c := r.Content
			if len(c) > 1500 {
				c = c[:1500] + "…"
			}
			sec.WriteString(c + "\n\n")
		} else {
			fmt.Fprintf(&sec, "> %s\n\n", r.Snippet)
		}
		if b.Len()+sec.Len() > budget {
			break
		}
		b.WriteString(sec.String())
		n++
		cite := map[string]any{"n": n, "url": r.URL, "title": r.Title}
		if len(r.Highlights) > 0 {
			cite["highlights"] = r.Highlights
		}
		if r.Snippet != "" {
			cite["snippet"] = r.Snippet
		}
		if !r.Published.IsZero() {
			cite["published"] = r.Published.Format(time.RFC3339)
		}
		cites = append(cites, cite)
	}
	return cites, b.String()
}
