package serve

// jobs_api.go — the HTTP face of the job pipeline: submitting crawl/batch
// jobs, polling status, SSE progress, cancel, errors, retry and listing.
// Every read and mutation is scoped to the caller's tenant; admins see all.

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/kasyap1234/webx/internal/store"
)

const maxIdemKeyLen = 128

// jobSpec describes a job to enqueue. targets need not be listed: they are
// derived from params, so no submit path can forget to vet one.
type jobSpec struct {
	kind    string
	total   int
	params  any
	webhook string
}

// submitJob is the single enqueue path for every job-creating route. It
// vets every URL the job will fetch plus its webhook, honours the caller's
// Idempotency-Key (scoped to their key), persists the job under the caller's
// ownership, and exempts the submit request from edge metering — the runner
// meters per unit of work instead. When ok is false a response was written.
func (s *Server) submitJob(w http.ResponseWriter, r *http.Request, spec jobSpec) (job *store.Job, replayed, ok bool) {
	if !s.needStore(w) {
		return nil, false, false
	}
	params, err := json.Marshal(spec.params)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad job params")
		return nil, false, false
	}
	if err := s.vetJobParams(r.Context(), spec.kind, params, spec.webhook); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return nil, false, false
	}
	owner := ownerID(r)
	idem := r.Header.Get("Idempotency-Key")
	if len(idem) > maxIdemKeyLen {
		idem = ""
	}
	if idem != "" {
		if prev, _ := s.store.JobByIdem(r.Context(), owner, spec.kind, idem); prev != nil {
			return prev, true, true
		}
	}
	job = &store.Job{
		ID: store.NewID(), OwnerID: owner, Kind: spec.kind, Total: spec.total,
		Params: params, IdemKey: idem,
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		// Lost a race with a concurrent retry of the same Idempotency-Key.
		if idem != "" {
			if prev, _ := s.store.JobByIdem(r.Context(), owner, spec.kind, idem); prev != nil {
				return prev, true, true
			}
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, false, false
	}
	skipMetering(r)
	return job, false, true
}

// jobFor loads the job named in the path, scoped to the caller. Another
// tenant's job is indistinguishable from a missing one.
func (s *Server) jobFor(w http.ResponseWriter, r *http.Request) (*store.Job, bool) {
	if !s.needStore(w) {
		return nil, false
	}
	job, err := s.store.GetJobFor(r.Context(), s.visibleOwner(r), r.PathValue("id"))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeErr(w, http.StatusNotFound, "job not found")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
	default:
		return job, true
	}
	return nil, false
}

// replayBody is the response body for an idempotent replay.
func replayBody(job *store.Job, statusURL string) map[string]any {
	return map[string]any{
		"success": true, "id": job.ID, "url": statusURL,
		"warning": "idempotent replay — returning existing job",
	}
}

// crawlStart queues an adaptive crawl — Firecrawl's async /crawl shape:
// {url, ...} → {success, id, url}.
func (s *Server) crawlStart(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	var p struct {
		URL         string `json:"url"`
		Goal        string `json:"goal"`
		Limit       int    `json:"limit"`
		Depth       int    `json:"depth"`
		Semantic    bool   `json:"semantic"`    // embedding-scored relevance (WEBX_EMBED_*)
		Concurrency int    `json:"concurrency"` // parallel page fetches
		Webhook     string `json:"webhook_url"`
		Secret      string `json:"webhook_secret"` // HMAC key for signed webhooks
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must be JSON {url, goal?}")
		return
	}
	p.URL = withScheme(p.URL)
	if p.Limit <= 0 {
		p.Limit = 30
	}
	job, replayed, ok := s.submitJob(w, r, jobSpec{kind: "crawl", total: p.Limit, params: p, webhook: p.Webhook})
	if !ok {
		return
	}
	statusURL := "/v1/crawl/" + job.ID // firecrawl-style status path
	if replayed {
		writeJSON(w, replayBody(job, statusURL))
		return
	}
	writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": statusURL})
}

// batchStart queues a multi-URL scrape job — {urls:[...], options:{…}} → job.
func (s *Server) batchStart(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	var p struct {
		URLs    []string  `json:"urls"`
		Options scrapeReq `json:"options"`
		Webhook string    `json:"webhook_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || len(p.URLs) == 0 {
		writeErr(w, http.StatusBadRequest, "body must be JSON {urls:[...]}")
		return
	}
	if len(p.URLs) > 200 {
		writeErr(w, http.StatusBadRequest, "max 200 urls per batch")
		return
	}
	if err := p.Options.validateSessions(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.URLs = s.allowedTargets(r, p.URLs); len(p.URLs) == 0 {
		writeErr(w, http.StatusForbidden, "all urls refused by target policy")
		return
	}
	job, replayed, ok := s.submitJob(w, r, jobSpec{kind: "batch", total: len(p.URLs), params: p, webhook: p.Webhook})
	if !ok {
		return
	}
	statusURL := "/v1/crawl/" + job.ID
	if replayed {
		writeJSON(w, replayBody(job, statusURL))
		return
	}
	writeJSON(w, map[string]any{"success": true, "id": job.ID, "url": statusURL})
}

// allowedTargets keeps the URLs the target policy permits — batches degrade
// gracefully instead of failing wholesale on one bad entry.
func (s *Server) allowedTargets(r *http.Request, urls []string) []string {
	kept := urls[:0:0]
	for _, u := range urls {
		if s.checkTarget(r.Context(), u) == nil {
			kept = append(kept, u)
		}
	}
	return kept
}

// jobCancel marks a queued/running job cancelled — the worker stops at the
// next page boundary; pages already fetched stay queryable.
func (s *Server) jobCancel(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	moved, err := s.store.Transition(r.Context(), job.ID, store.Cancelled, "")
	switch {
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
	case !moved: // finished (or was cancelled) between our read and the write
		writeErr(w, http.StatusConflict, "job already finished")
	default:
		writeJSON(w, map[string]any{"success": true, "id": job.ID, "status": "cancelled"})
	}
}

// ── pagination ───────────────────────────────────────────────────────────

// pageQuery is a parsed page window: keyset when ?cursor= is present,
// offset (back-compat) otherwise.
type pageQuery struct {
	limit, offset int
	after         int64
	keyset        bool
}

func parsePageQuery(r *http.Request, defLimit, maxLimit int) (pageQuery, error) {
	q := pageQuery{limit: defLimit}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		q.limit = min(n, maxLimit)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		q.offset = n
	}
	if c := r.URL.Query().Get("cursor"); c != "" {
		raw, err := base64.RawURLEncoding.DecodeString(c)
		if err == nil {
			q.after, err = strconv.ParseInt(string(raw), 10, 64)
		}
		if err != nil || q.after < 0 {
			return q, errors.New("invalid cursor")
		}
		q.keyset, q.offset = true, 0
	}
	return q, nil
}

func (s *Server) loadPages(r *http.Request, jobID string, q pageQuery) ([]store.JobPage, error) {
	if q.keyset {
		return s.store.PagesAfter(r.Context(), jobID, q.after, q.limit)
	}
	return s.store.Pages(r.Context(), jobID, q.limit, q.offset)
}

// pageEnvelope renders the pagination fields of a status response.
func pageEnvelope(q pageQuery, pages []store.JobPage, count int) map[string]any {
	out := map[string]any{"page": map[string]int{"limit": q.limit, "offset": q.offset, "count": count}}
	if len(pages) == q.limit && len(pages) > 0 { // more pages may exist
		last := pages[len(pages)-1].ID
		out["next_cursor"] = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last, 10)))
		if !q.keyset {
			out["next_offset"] = q.offset + q.limit
		}
	}
	return out
}

// pagesFor parses the window and loads it, writing the error response itself.
func (s *Server) pagesFor(w http.ResponseWriter, r *http.Request, job *store.Job) ([]store.JobPage, pageQuery, bool) {
	q, err := parsePageQuery(r, 500, 5000)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, q, false
	}
	pages, err := s.loadPages(r, job.ID, q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, q, false
	}
	return pages, q, true
}

// crawlStatus reports job progress + pages — GET /crawl/{id} →
// {status, total, completed, data:[...]}. Pages paginate via ?cursor= (keyset)
// or the older ?limit=&offset= so big crawls don't wedge into one response.
func (s *Server) crawlStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	pages, q, ok := s.pagesFor(w, r, job)
	if !ok {
		return
	}
	out := pageEnvelope(q, pages, len(pages))
	out["success"] = true
	out["status"] = string(job.Status)
	out["total"] = job.Total
	out["completed"] = job.Done
	out["created_at"] = job.CreatedAt
	out["data"] = pages
	if job.Error != "" {
		out["error"] = job.Error
	}
	if job.Result != "" {
		out["result"] = job.Result // research/extract/agent job payloads
	}
	writeJSON(w, out)
}

// jobErrors surfaces just the failed pages — the crawl errors view — so
// a 500-page crawl doesn't bury the 3 pages that refused.
func (s *Server) jobErrors(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	pages, q, ok := s.pagesFor(w, r, job)
	if !ok {
		return
	}
	errs := make([]map[string]any, 0)
	for _, p := range pages {
		if e, code := pageError(p); e != "" {
			errs = append(errs, map[string]any{
				"url": p.URL, "error": e, "code": code, "failed_at": p.CreatedAt,
			})
		}
	}
	out := pageEnvelope(q, pages, len(errs))
	out["success"], out["job"], out["status"], out["errors"] = true, job.ID, string(job.Status), errs
	writeJSON(w, out)
}

// pageError extracts the failure recorded in a page's meta, if any.
func pageError(p store.JobPage) (msg string, code any) {
	var meta map[string]any
	if json.Unmarshal(p.Meta, &meta) != nil {
		return "", nil
	}
	msg, _ = meta["error"].(string)
	return msg, meta["code"]
}

// jobRetry requeues a job's failed pages as a fresh batch job — crawl
// frontier state isn't persisted so a same-job resume isn't honest; a
// batch of exactly the failed URLs is the faithful retry semantics.
func (s *Server) jobRetry(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	pages, _ := s.store.Pages(r.Context(), job.ID, 5000, 0)
	var failed []string
	for _, p := range pages {
		if e, _ := pageError(p); e != "" {
			failed = append(failed, p.URL)
		}
	}
	if failed = s.allowedTargets(r, failed); len(failed) == 0 {
		writeErr(w, http.StatusBadRequest, "job has no failed pages to retry")
		return
	}
	hook := r.URL.Query().Get("webhook_url")
	nj, _, ok := s.submitJob(w, r, jobSpec{
		kind: "batch", total: len(failed), webhook: hook,
		params: map[string]any{"urls": failed, "webhook_url": hook, "_retry_of": job.ID},
	})
	if !ok {
		return
	}
	writeJSON(w, map[string]any{
		"success": true, "id": nj.ID, "retry_of": job.ID,
		"retried": len(failed), "url": "/crawl/" + nj.ID,
	})
}

// jobEvents streams job progress as SSE — Firecrawl's crawl-ws/Tavily stream
// equivalent. data: {id,status,completed,total} every ~1s until the job
// reaches a terminal state, then the connection closes.
func (s *Server) jobEvents(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFor(w, r)
	if !ok {
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	owner := s.visibleOwner(r)
	for {
		payload, _ := json.Marshal(map[string]any{
			"id": job.ID, "status": job.Status, "kind": job.Kind,
			"completed": job.Done, "total": job.Total,
			"has_pages": job.Done > 0, "error": job.Error,
		})
		fmt.Fprintf(w, "data: %s\n\n", payload)
		fl.Flush()
		switch job.Status {
		case store.Completed, store.Failed, store.Cancelled:
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(1200 * time.Millisecond):
		}
		var err error
		if job, err = s.store.GetJobFor(r.Context(), owner, job.ID); err != nil {
			fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", err.Error())
			fl.Flush()
			return
		}
	}
}

// jobs lists the caller's recent jobs (all tenants' for admins). Webhook
// secrets never leave the store through this view.
func (s *Server) jobs(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	js, err := s.store.ListJobsFor(r.Context(), s.visibleOwner(r), 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]*store.Job, 0, len(js))
	for _, j := range js {
		j.Params = redactParams(j.Params)
		out = append(out, j)
	}
	writeJSON(w, map[string]any{"success": true, "jobs": out})
}

// redactParams blanks secret-bearing params (webhook HMAC key, cookies).
func redactParams(params json.RawMessage) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(params, &m) != nil {
		return params
	}
	for _, k := range []string{"webhook_secret", "cookies"} {
		if _, ok := m[k]; ok {
			m[k] = "[redacted]"
		}
	}
	if opts, ok := m["options"].(map[string]any); ok {
		if _, ok := opts["cookies"]; ok {
			opts["cookies"] = "[redacted]"
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return params
	}
	return out
}
