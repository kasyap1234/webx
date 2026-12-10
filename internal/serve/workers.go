package serve

// workers.go — the job runner. Workers claim jobs under a lease and
// heartbeat it while they run, so a crashed worker's job is reclaimed by
// the next claim after the lease lapses. On shutdown workers stop claiming
// and hand in-flight jobs back to the queue (written with a fresh context,
// since the job's own is already cancelled).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
)

const (
	// leaseTTL is how long a claim stays valid without a heartbeat; workers
	// renew every third of it.
	leaseTTL = 60 * time.Second
	// idlePoll is the claim-loop backoff when the queue is empty.
	idlePoll = 2 * time.Second
	// errBackoff is the claim-loop backoff after a store error.
	errBackoff = 5 * time.Second
	// finalWriteTimeout bounds terminal-state writes made after cancellation.
	finalWriteTimeout = 10 * time.Second
	// batchWorkers bounds the batch job's page fetch fan-out.
	batchWorkers = 4
)

// RunWorkers starts n claim-loop workers consuming queued jobs from the
// store until ctx cancels. Callers pick n by edition: lite gets a couple,
// webxd gets a pool sized to CPU/render budget. Shutdown waits for them.
func (s *Server) RunWorkers(ctx context.Context, n int) {
	if s.store == nil {
		return
	}
	for i := 0; i < n; i++ {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			s.worker(ctx)
		}()
	}
}

func (s *Server) worker(ctx context.Context) {
	for ctx.Err() == nil {
		job, err := s.store.ClaimJob(ctx, leaseTTL)
		switch {
		case err == nil:
			s.execute(ctx, job)
		case errors.Is(err, store.ErrNoJob):
			sleepCtx(ctx, idlePoll)
		case ctx.Err() == nil:
			slog.Error("webx worker: claim failed", "err", err)
			sleepCtx(ctx, errBackoff)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// jobRun is one claimed job in flight. ctx is the job's own context: it is
// cancelled on shutdown, when the user cancels, or when the lease is gone.
type jobRun struct {
	s      *Server
	job    *store.Job
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
}

// execute runs a claimed job to a terminal state — or hands it back to the
// queue if the server is shutting down.
func (s *Server) execute(parent context.Context, job *store.Job) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	run := &jobRun{s: s, job: job, parent: parent, ctx: ctx, cancel: cancel}
	stopLease := run.keepLease()
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("webx worker: job panicked", "job", job.ID, "panic", rec)
				run.fail(fmt.Sprintf("internal error: %v", rec))
			}
		}()
		s.dispatch(run)
	}()
	stopLease()
	if parent.Err() != nil {
		fresh, done := run.finalContext()
		defer done()
		if err := s.store.Requeue(fresh, job.ID, job.Token); err != nil && !errors.Is(err, store.ErrLeaseLost) {
			slog.Error("webx worker: requeue on shutdown failed", "job", job.ID, "err", err)
		}
	}
}

func (s *Server) dispatch(run *jobRun) {
	switch run.job.Kind {
	case "crawl":
		s.runCrawl(run)
	case "batch":
		s.runBatch(run)
	case "research":
		s.runResearchJob(run)
	case "extract":
		s.runExtractJob(run)
	case "agent":
		s.runAgentJob(run)
	default:
		run.fail("unknown job kind: " + run.job.Kind)
	}
}

// guard is deferred in every goroutine a job runner spawns: dispatch's own
// recover cannot see their panics, and one bad page must not take the whole
// server down. The job is failed like a panic in the runner itself.
func (r *jobRun) guard() {
	if rec := recover(); rec != nil {
		slog.Error("webx worker: job goroutine panicked", "job", r.job.ID, "panic", rec)
		r.fail(fmt.Sprintf("internal error: %v", rec))
	}
}

// guardGo is guard for fan-out goroutines that have no job to fail.
func guardGo(what string) {
	if rec := recover(); rec != nil {
		slog.Error("webx: goroutine panicked", "where", what, "panic", rec)
	}
}

// keepLease heartbeats the claim until stopped. If the job is no longer
// running (cancelled) it cancels the job context so runners stop promptly.
func (r *jobRun) keepLease() (stop func()) {
	quit, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(leaseTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-r.ctx.Done():
				return
			case <-t.C:
				if ok, err := r.s.store.Heartbeat(r.ctx, r.job.ID, r.job.Token, leaseTTL); err == nil && !ok {
					r.cancel()
					return
				}
			}
		}
	}()
	return func() { close(quit); <-stopped }
}

// finalContext is for writes that must land even though the job context is
// cancelled (terminal state, shutdown requeue).
func (r *jobRun) finalContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.parent), finalWriteTimeout)
}

// interrupted reports a server shutdown: the job must be requeued, not
// recorded as failed or finished.
func (r *jobRun) interrupted() bool { return r.parent.Err() != nil }

// userCancelled reports whether the job was cancelled through the API.
func (r *jobRun) userCancelled() bool {
	j, err := r.s.store.GetJob(r.parent, r.job.ID)
	return err == nil && j.Status == store.Cancelled
}

// page persists one result page, meters its units against the job's owner,
// and cancels the run if the job was cancelled meanwhile — so cancel takes
// effect at page granularity and durable results up to it are kept.
func (r *jobRun) page(p store.JobPage, units int64) {
	if err := r.s.store.PutPage(r.ctx, r.job.ID, r.job.Token, p); err != nil {
		if errors.Is(err, store.ErrLeaseLost) {
			r.cancel() // reclaimed elsewhere: stop work that can no longer land
		} else if r.ctx.Err() == nil {
			slog.Warn("webx worker: put page failed", "job", r.job.ID, "err", err)
		}
		return
	}
	if units > 0 {
		r.s.ledger.Usage(r.job.OwnerID, "job/"+r.job.Kind, units, 0)
	}
	if r.userCancelled() {
		r.cancel()
	}
}

// complete records the terminal state and fires the optional webhook. A job
// cancelled through the API keeps its cancelled status (Transition refuses
// to overwrite it) but still notifies.
func (r *jobRun) complete(webhook, secret string) {
	if r.interrupted() {
		return
	}
	fresh, done := r.finalContext()
	defer done()
	ok, err := r.s.store.Finish(fresh, r.job.ID, r.job.Token, store.Completed, "")
	if err != nil {
		slog.Error("webx worker: finish failed", "job", r.job.ID, "err", err)
		return
	}
	if !ok {
		// Finish refuses a cancelled job (still notify) or a lost lease
		// (another worker owns the job and will notify).
		j, err := r.s.store.GetJob(fresh, r.job.ID)
		if err != nil || j.Status != store.Cancelled {
			return
		}
	}
	if webhook != "" {
		r.s.hooks.Fire(webhook, r.job.ID, secret)
	}
}

func (r *jobRun) fail(msg string) {
	if r.interrupted() {
		return
	}
	fresh, done := r.finalContext()
	defer done()
	if _, err := r.s.store.Finish(fresh, r.job.ID, r.job.Token, store.Failed, msg); err != nil {
		slog.Error("webx worker: fail write failed", "job", r.job.ID, "err", err)
	}
}

// webhookParams reads the webhook endpoint and HMAC key off a job's params.
func webhookParams(params json.RawMessage) (hook, secret string) {
	var p struct {
		Webhook string `json:"webhook_url"`
		Secret  string `json:"webhook_secret"`
	}
	_ = json.Unmarshal(params, &p)
	return p.Webhook, p.Secret
}

// errPage is the page recorded for a URL that could not be fetched —
// failures are results, not job failures.
func errPage(u string, err error) store.JobPage {
	m := map[string]any{"error": err.Error()}
	if code := fetch.ErrorCode(err); code != "" {
		m["code"] = code
	}
	meta, _ := json.Marshal(m)
	return store.JobPage{URL: u, Meta: meta}
}

// refusedPage records a URL the target policy rejected.
func refusedPage(u string, err error) store.JobPage {
	return errPage(u, fmt.Errorf("target refused: %w", err))
}

// ── crawl ────────────────────────────────────────────────────────────────

func (s *Server) runCrawl(run *jobRun) {
	var p struct {
		URL          string   `json:"url"`
		Goal         string   `json:"goal"`
		Limit        int      `json:"limit"`
		Depth        int      `json:"depth"`
		Semantic     bool     `json:"semantic"`
		Concurrency  int      `json:"concurrency"`
		IncludePaths []string `json:"include_paths"`
		ExcludePaths []string `json:"exclude_paths"`
	}
	if err := json.Unmarshal(run.job.Params, &p); err != nil {
		run.fail("bad params: " + err.Error())
		return
	}
	if err := s.checkTarget(run.ctx, p.URL); err != nil {
		run.fail("target refused: " + err.Error())
		return
	}
	var embedder func(context.Context, string) ([]float32, error)
	if p.Semantic {
		if embedder = index.Embedder(); embedder == nil {
			run.fail("semantic:true needs WEBX_EMBED_MODEL (+optional WEBX_EMBED_BASE/KEY)")
			return
		}
	}
	_, err := crawlFn(run.ctx, fetch.CrawlRequest{
		Start: p.URL, Query: p.Goal, Limit: p.Limit, Depth: p.Depth,
		Concurrency: p.Concurrency, SameHost: true,
		IncludePaths: p.IncludePaths, ExcludePaths: p.ExcludePaths,
		Embedder: embedder, Policy: s.guard.Policy(),
		Progress: func(pg fetch.CrawlPage) { s.crawlPage(run, pg) },
	}, nil)
	if err != nil && !run.userCancelled() {
		run.fail(err.Error())
		return
	}
	hook, secret := webhookParams(run.job.Params)
	run.complete(hook, secret)
}

// crawlPage stores a crawled page — unless the page it landed on (after
// redirects) is a refused target, in which case only the refusal is kept.
func (s *Server) crawlPage(run *jobRun, pg fetch.CrawlPage) {
	for _, u := range []string{pg.URL, pg.FinalURL} {
		if u == "" {
			continue
		}
		if err := s.checkTarget(run.ctx, u); err != nil {
			run.page(refusedPage(pg.URL, err), 0)
			return
		}
	}
	meta, _ := json.Marshal(map[string]any{
		"final_url": pg.FinalURL, "depth": pg.Depth,
		"relevance": pg.Relevance, "relevant": pg.Relevant,
	})
	run.page(store.JobPage{URL: pg.URL, Title: pg.Title, Body: pg.Markdown, Meta: meta}, 1)
}

// ── batch ────────────────────────────────────────────────────────────────

func (s *Server) runBatch(run *jobRun) {
	var p struct {
		URLs    []string  `json:"urls"`
		Options scrapeReq `json:"options"`
	}
	if err := json.Unmarshal(run.job.Params, &p); err != nil || len(p.URLs) == 0 {
		run.fail("bad params: need urls[]")
		return
	}
	// Worker pool over the URL list — PutPage is atomic in the store
	// (done = done+1), so fan-out is safe. Workers keep draining on cancel
	// so the feeder never wedges.
	var wg sync.WaitGroup
	urls := make(chan string)
	for i := 0; i < batchWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range urls {
				if run.ctx.Err() == nil && !run.userCancelled() {
					// Per URL, so a panic never kills the worker and
					// leaves the feeder blocked on an unread channel.
					func() {
						defer run.guard()
						s.batchOne(run, p.Options, u)
					}()
				}
			}
		}()
	}
	for _, u := range p.URLs {
		if run.ctx.Err() != nil {
			break
		}
		urls <- u
	}
	close(urls)
	wg.Wait()
	hook, secret := webhookParams(run.job.Params)
	run.complete(hook, secret)
}

// batchOne fetches one batch URL. The target policy is applied here, in the
// runner, so schedules, retries and replayed params are covered no matter
// how the job was created.
func (s *Server) batchOne(run *jobRun, opts scrapeReq, u string) {
	if err := s.checkTarget(run.ctx, u); err != nil {
		run.page(refusedPage(u, err), 0)
		return
	}
	opts.URL = u
	doc, err := s.fetch(run.ctx, opts.fetchRequest(run.job.OwnerID))
	if err != nil {
		run.page(errPage(u, err), 0)
		return
	}
	if err := s.checkTarget(run.ctx, doc.FinalURL); err != nil {
		run.page(refusedPage(u, err), 0)
		return
	}
	meta, _ := json.Marshal(map[string]any{
		"final_url": doc.FinalURL, "tier_used": doc.TierUsed,
		"status_code": doc.StatusCode, "extractor": doc.Extractor,
	})
	body := doc.Markdown
	if doc.ScreenshotB64 != "" {
		body += "\n\nscreenshot_b64:" + doc.ScreenshotB64
	}
	run.page(store.JobPage{URL: doc.URL, Title: doc.Title, Body: body, Meta: meta}, 1)
}
