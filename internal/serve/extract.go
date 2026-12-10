package serve

// extract.go — POST /extract: structured extraction from one URL inline, or
// from many/wildcard targets through the job pipeline.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kasyap1234/webx/web/fetch"
)

type extractReq struct {
	URL     string         `json:"url"`
	URLs    []string       `json:"urls"` // multi-url — or "example.com/*" wildcard
	Schema  map[string]any `json:"schema"`
	CSS     map[string]any `json:"css"` // selector schema — no-LLM deterministic path
	Prompt  string         `json:"prompt"`
	Browser bool           `json:"browser"`
	Render  bool           `json:"render"`
	Session string         `json:"session"`
	Async   bool           `json:"async"` // queue as an extract job (required for wildcards)
	Limit   int            `json:"limit"` // wildcard discovery cap (default 50)
	Webhook string         `json:"webhook_url"`
	Secret  string         `json:"webhook_secret"`
}

// scrapeOptions is the html-fetch option set css extraction shares.
func (e *extractReq) scrapeOptions(url string) *scrapeReq {
	return &scrapeReq{
		URL: url, Browser: e.Browser, Session: e.Session, Render: e.Render,
		Formats: []string{"html"},
	}
}

func (e *extractReq) isWildcard() bool {
	return strings.Contains(e.URL, "*") || strings.Contains(strings.Join(e.URLs, "\n"), "*")
}

func (s *Server) extract(w http.ResponseWriter, r *http.Request) {
	var req extractReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.URL == "" && len(req.URLs) == 0) {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url, schema}")
		return
	}
	if err := validSessionName(req.Session); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Wildcards and explicit async go through the job pipeline — a domain
	// crawl+extract can take minutes, far past a polite request timeout.
	if req.Async || req.isWildcard() || len(req.URLs) > 1 {
		if !s.needStore(w) {
			return
		}
		job, _, ok := s.submitJob(w, r, jobSpec{kind: "extract", params: req, webhook: req.Webhook})
		if !ok {
			return
		}
		writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": "/crawl/" + job.ID})
		return
	}
	if req.URL == "" {
		req.URL = req.URLs[0]
	}
	if err := s.checkTarget(r.Context(), req.URL); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	owner := ownerID(r)
	// CSS-selector extraction — deterministic, zero LLM cost (Crawl4AI's
	// JsonCssExtractionStrategy equivalent).
	if len(req.CSS) > 0 {
		doc, err := s.fetch(r.Context(), req.scrapeOptions(req.URL).fetchRequest(owner))
		if err != nil {
			writeFetchErr(w, err)
			return
		}
		data, err := fetch.ExtractCSS([]byte(doc.HTML), req.CSS)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, map[string]any{"success": true, "data": data, "url": doc.FinalURL})
		return
	}
	res, err := s.llmExtract(r.Context(), fetch.ExtractRequest{
		URL: req.URL, Schema: req.Schema, Prompt: req.Prompt,
		Browser: req.Browser, Session: scopedSession(owner, req.Session),
	})
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": res.OK, "data": res.Data, "model": res.Model, "err": res.Err})
}

// llmExtract runs fetch.Extract under the server's SSRF policy. The page is
// fetched through s.fetch (the single stubbable outbound entry) and handed
// over as text; Policy still guards any fetch Extract performs itself.
// req.Session is already tenant-scoped.
func (s *Server) llmExtract(ctx context.Context, req fetch.ExtractRequest) (*fetch.ExtractResult, error) {
	if req.Markdown == "" {
		doc, err := s.fetch(ctx, fetch.FetchRequest{URL: req.URL, Browser: req.Browser, Session: req.Session})
		if err != nil {
			return nil, err
		}
		req.Title, req.Markdown = doc.Title, doc.Markdown
	}
	if req.Markdown == "" { // a non-empty value is what stops Extract refetching unguarded
		req.Markdown = "(the page has no extractable text)"
	}
	req.Policy = s.guard.Policy()
	return fetch.Extract(ctx, req)
}
