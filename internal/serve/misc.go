package serve

// misc.go — the smaller stateless endpoints: probes, license info, map,
// research, verify, wayback, similar, the OpenAPI document and stored-page
// reads.

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/render"
	"github.com/kasyap1234/webx/web/research"
	"github.com/kasyap1234/webx/web/search"
)

// Version is the build version reported by /version — cmd/webx and webxd
// stamp it at startup; "dev" means an unstamped build.
var Version = "dev"

// versionString resolves what /version reports: the stamped Version when
// goreleaser/ldflags set one, else the Go module's own build info — which
// is how `go install …@latest` binaries identify themselves honestly
// instead of answering "dev" forever.
func versionString() string {
	if Version != "" && Version != "dev" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return Version
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "name": "webx", "ts": time.Now().UTC()})
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"version": versionString(), "name": "webx"})
}

// ready is the readiness probe — distinct from /health's liveness: the
// process is up, but is the store reachable and a render backend around?
// Orchestrators should gate traffic on this, not on /health.
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	checks := map[string]any{"render": render.Available()}
	ready := true
	if s.store == nil {
		checks["store"] = "disabled"
	} else if _, err := s.store.ListJobs(r.Context(), 1); err != nil {
		checks["store"] = "error: " + err.Error()
		ready = false
	} else {
		checks["store"] = "ok"
	}
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ready": ready, "checks": checks})
}

func (s *Server) doctor(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"success": true, "providers": search.Diagnose(r.Context(), "")})
}

// licenseInfo — GET /license. Buyers verify their tier is active; we surface
// only what an operator needs to confirm (never the signature/email).
func (s *Server) licenseInfo(w http.ResponseWriter, r *http.Request) {
	l := s.license
	out := map[string]any{
		"success":  true,
		"tier":     l.TierName(),
		"upgrade":  s.opts.UpgradeURL,
		"features": []string{},
	}
	if l != nil {
		out["id"] = l.ID
		out["expires"] = l.Expires
		out["features"] = l.Features
	}
	writeJSON(w, out)
}

type mapReq struct {
	URL   string `json:"url"`
	Limit int    `json:"limit"`
}

func (s *Server) mapURLs(w http.ResponseWriter, r *http.Request) {
	var req mapReq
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
	urls, err := index.DiscoverURLsWith(r.Context(), base, req.Limit, s.discoverOpts())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "links": urls})
}

// research runs the deep-research pipeline — Tavily's /research equivalent.
// async:true queues it as a job: reports take minutes and webhooks/SSE
// fit long runs better than a held-open request.
func (s *Server) research(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Query        string         `json:"query"`
		MaxSources   int            `json:"max_sources"`
		SubQueries   int            `json:"sub_queries"`
		OutputSchema map[string]any `json:"output_schema"` // Tavily parity
		Async        bool           `json:"async"`
		Webhook      string         `json:"webhook_url"`
		Secret       string         `json:"webhook_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Query == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {query}")
		return
	}
	if p.Async {
		job, _, ok := s.submitJob(w, r, jobSpec{kind: "research", params: p, webhook: p.Webhook})
		if !ok {
			return
		}
		writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": "/crawl/" + job.ID})
		return
	}
	rep, err := research.Run(r.Context(), p.Query, research.Options{
		MaxSources: p.MaxSources, SubQueries: p.SubQueries, Schema: p.OutputSchema,
		Policy: s.guard.Policy(),
	}, nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": rep})
}

// verify fact-checks a claim — Jina's g.jina.ai grounding equivalent.
func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Claim      string `json:"claim"`
		MaxSources int    `json:"max_sources"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Claim == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {claim}")
		return
	}
	v, err := research.VerifyWith(r.Context(), p.Claim, p.MaxSources, s.guard.Policy(), nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": v})
}

// wayback replays an archived capture — {url} lists snapshots,
// {url, at} fetches the nearest one extracted like a live page.
func (s *Server) wayback(w http.ResponseWriter, r *http.Request) {
	var p struct {
		URL string `json:"url"`
		At  string `json:"at"` // yyyy|yyyymmdd|yyyymmddhhmmss — nearest capture
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	target := p.URL
	if !strings.Contains(target, "://") {
		target = "https://" + target
	}
	if p.At == "" {
		snaps, err := index.WaybackSnapshots(r.Context(), target, "", "", 200)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{"success": true, "data": snaps})
		return
	}
	body, ct, ts, err := index.FetchWayback(r.Context(), target, p.At)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	doc, err := fetch.ExtractFromBody(body, ct, target)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	doc.TierUsed = "wayback"
	doc.Warnings = append([]string{"wayback capture " + ts + " — content may be stale or rewritten"}, doc.Warnings...)
	writeJSON(w, map[string]any{"success": true, "data": doc})
}

// similar finds pages like a given URL — Exa's findSimilar. Default mode
// searches the local index (FTS over our corpus); web:true distills the
// page's signature terms and hits live providers, which is closer to
// Exa's actual product for URLs you've never indexed.
func (s *Server) similar(w http.ResponseWriter, r *http.Request) {
	var p struct {
		URL   string `json:"url"`
		Limit int    `json:"limit"`
		Web   bool   `json:"web"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url}")
		return
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 10
	}
	idx, done := s.indexFor(r)
	defer done()
	if !p.Web {
		if idx == nil {
			writeErr(w, http.StatusServiceUnavailable, "no local index — run webx index/seed first")
			return
		}
		hits, err := index.Similar(r.Context(), idx, p.URL, limit)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{"success": true, "data": hits})
		return
	}

	// Web mode: fetch the page (or reuse its index entry), distill the
	// signature, query live providers, drop the page itself.
	var page *index.Page
	if idx != nil {
		page, _ = idx.Get(r.Context(), p.URL)
	}
	if page == nil {
		if err := s.checkTarget(r.Context(), p.URL); err != nil {
			writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
			return
		}
		doc, ferr := s.fetch(r.Context(), (&scrapeReq{URL: p.URL}).fetchRequest(ownerID(r)))
		if ferr != nil {
			writeErr(w, http.StatusBadGateway, "fetch source page: "+ferr.Error())
			return
		}
		page = &index.Page{URL: doc.FinalURL, Title: doc.Title, Body: doc.Markdown}
	}
	terms := index.SignatureTerms(page)
	if terms == "" {
		writeErr(w, http.StatusUnprocessableEntity, "couldn't distill a signature from "+p.URL)
		return
	}
	resp := s.searchWeb(r.Context(), search.Request{Query: terms, Num: limit + 4})
	self := strings.TrimSuffix(strings.TrimPrefix(
		strings.TrimPrefix(strings.TrimPrefix(page.URL, "https://"), "http://"), "www."), "/")
	out := make([]search.Result, 0, limit)
	for _, res := range resp.Results {
		u := strings.TrimSuffix(strings.TrimPrefix(
			strings.TrimPrefix(strings.TrimPrefix(res.URL, "https://"), "http://"), "www."), "/")
		if u == self {
			continue
		}
		out = append(out, res)
		if len(out) >= limit {
			break
		}
	}
	payload := map[string]any{"success": true, "data": out}
	if len(resp.Errors) > 0 {
		payload["errors"] = resp.Errors
	}
	writeJSON(w, payload)
}

// openapi serves the embedded OpenAPI 3 spec — generated-client tooling
// and humans both get the full route surface from one file.
//
//go:embed openapi.json
var openapiSpec []byte

func (s *Server) openapi(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(openapiSpec)
}

// pageMD serves a stored snapshot back by URL — Olostep's markdown_hosted_url
// equivalent, backed by our index instead of a page store.
// GET /pages/md?url=https://… → text/markdown body (404 when not indexed).
func (s *Server) pageMD(w http.ResponseWriter, r *http.Request) {
	u := r.URL.Query().Get("url")
	if u == "" {
		writeErr(w, http.StatusBadRequest, "?url= required")
		return
	}
	idx, done := s.indexFor(r)
	defer done()
	if idx == nil {
		writeErr(w, http.StatusServiceUnavailable, "no index")
		return
	}
	page, err := idx.Get(r.Context(), u)
	if err != nil || page.Body == "" {
		writeErr(w, http.StatusNotFound, "not indexed: "+u)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Source-URL", page.URL)
	w.Header().Set("X-Fetched-At", page.FetchedAt.UTC().Format(time.RFC3339))
	_, _ = w.Write([]byte(page.Body))
}
