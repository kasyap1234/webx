// Package serve runs webx's HTTP API — shared by the lite `webx serve`
// (SQLite store, in-process workers) and the durable `webxd` (Postgres
// store, multi-worker). Routes mirror Firecrawl's shape so existing
// integrations can point at a local webx instead: POST /scrape,
// POST /search, POST /map, POST /crawl (async) → GET /crawl/{id}.
package serve

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/mcp"
	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/render"
	"github.com/kasyap1234/webx/web/search"
)

// searchFn, fetchFn and crawlFn are the outbound web entries — vars so tests
// can stub providers/origins without network.
var (
	searchFn = search.Search
	fetchFn  = fetch.Fetch
	crawlFn  = fetch.Crawl
)

// shutdownGrace bounds how long Run waits for in-flight requests, jobs,
// webhooks and queued ledger writes after a stop signal.
const shutdownGrace = 30 * time.Second

// Server exposes the toolkit over HTTP.
type Server struct {
	Mux           *http.ServeMux
	store         store.Store
	guard         *TargetGuard
	license       *license.License
	auth          *authenticator
	ledger        *ledger // nil without a store
	conc          *concLimits
	proxies       proxyTrust
	metricsPublic bool
	indexes       *indexSet
	hooks         *webhookSender
	workers       sync.WaitGroup // job workers + scheduler
}

// indexFor leases the page index of the request's tenant; call done when the
// handler no longer needs it. idx is nil when the index cannot be opened.
func (s *Server) indexFor(r *http.Request) (idx *index.Index, done func()) {
	return s.indexes.For(ownerID(r))
}

// New builds the route table. st may be nil — async job endpoints then
// return 503; the stateless routes (scrape/search/map/extract) still work.
func New(st store.Store) *Server {
	lic, err := license.LoadEnv()
	if err != nil {
		slog.Warn("webx: license rejected (running free tier)", "err", err)
	}
	s := &Server{
		Mux: http.NewServeMux(), store: st, guard: NewTargetGuard(), license: lic,
		auth: newAuthenticator(st, os.Getenv("WEBX_API_KEY")), conc: newConcLimits(),
		proxies:       parseProxyTrust(os.Getenv("WEBX_TRUSTED_PROXIES")),
		metricsPublic: metricsPublic(), indexes: newIndexSet(),
	}
	s.hooks = newWebhookSender(s)
	if st != nil {
		s.ledger = newLedger(st)
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	m := s.Mux
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /ready", s.ready)
	m.HandleFunc("GET /metrics", s.metricsHandler)
	m.HandleFunc("GET /version", s.version)
	m.HandleFunc("GET /license", s.licenseInfo)
	m.HandleFunc("POST /scrape", s.scrape)
	m.HandleFunc("POST /search", s.search)
	m.HandleFunc("POST /answer", s.answer)
	m.HandleFunc("POST /map", s.mapURLs)
	m.HandleFunc("POST /extract", s.extract)
	m.HandleFunc("POST /research", s.research)
	m.HandleFunc("POST /verify", s.verify)
	m.HandleFunc("POST /similar", s.similar)
	m.HandleFunc("POST /wayback", s.wayback)
	m.HandleFunc("GET /openapi.json", s.openapi)
	m.HandleFunc("GET /doctor", s.doctor)
	// Jina-style reader — the zero-setup front door: curl /r/<url> → markdown.
	// {url...} matches /r/ too (empty remainder prints usage).
	m.HandleFunc("GET /r/{url...}", s.reader)
	m.HandleFunc("GET /pages/md", s.pageMD)

	// Firecrawl compat: v2 paths, aliased under /v1 so both generations of
	// SDKs work against a self-hosted webx.
	for _, v := range []string{"/v2", "/v1"} {
		m.HandleFunc("POST "+v+"/scrape", s.v2Scrape)
		m.HandleFunc("POST "+v+"/search", s.v2Search)
		m.HandleFunc("POST "+v+"/map", s.v2Map)
		m.HandleFunc("POST "+v+"/crawl", s.v2Crawl)
		m.HandleFunc("GET "+v+"/crawl/{id}", s.v2JobStatus)
		m.HandleFunc("POST "+v+"/batch/scrape", s.v2Batch)
		m.HandleFunc("GET "+v+"/batch/scrape/{id}", s.v2JobStatus)
		m.HandleFunc("POST "+v+"/extract", s.v2Extract)
		m.HandleFunc("POST "+v+"/agent", s.v2Agent)
		m.HandleFunc("GET "+v+"/agent/{id}", s.v2AgentStatus)
	}

	// native async jobs
	m.HandleFunc("POST /crawl", s.crawlStart)
	m.HandleFunc("GET /crawl/{id}", s.crawlStatus)
	m.HandleFunc("GET /crawl/{id}/events", s.jobEvents)
	m.HandleFunc("GET /crawl/{id}/errors", s.jobErrors)
	m.HandleFunc("POST /crawl/{id}/retry", s.jobRetry)
	m.HandleFunc("POST /crawl/{id}/cancel", s.jobCancel)
	m.HandleFunc("POST /agent", s.agent)
	m.HandleFunc("POST /batch/scrape", s.batchStart)
	m.HandleFunc("GET /jobs", s.jobs)

	// tenancy + billing substrate
	m.HandleFunc("POST /keys", s.keysCreate)
	m.HandleFunc("GET /keys", s.keysList)
	m.HandleFunc("PATCH /keys/{id}", s.keysPatch)
	m.HandleFunc("DELETE /keys/{id}", s.keysDelete)
	m.HandleFunc("GET /usage", s.usage)
	m.HandleFunc("GET /audit", s.audit)
	m.HandleFunc("POST /schedules", s.schedulesCreate)
	m.HandleFunc("GET /schedules", s.schedulesList)
	m.HandleFunc("PATCH /schedules/{id}", s.schedulesPatch)
	m.HandleFunc("DELETE /schedules/{id}", s.schedulesDelete)

	// MCP streamable HTTP transport — same tools as `webx mcp` over stdio,
	// exposed for remote agents (claude mcp add --transport http).
	m.Handle("/mcp", mcp.StreamableHandler())
}

// Run serves addr with the full production lifecycle: job workers and the
// scheduler start, and when ctx is cancelled the server stops accepting,
// drains in-flight requests, hands running jobs back to the queue, and
// flushes webhooks and queued usage/audit writes, and closes the browser
// pool before returning. Close the store only after Run returns.
func (s *Server) Run(ctx context.Context, addr string, workers int) error {
	s.RunWorkers(ctx, workers)
	if s.store != nil {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			s.RunScheduler(ctx)
		}()
	}
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 15 * time.Second}
	listenErr := make(chan error, 1)
	go func() { listenErr <- srv.ListenAndServe() }()

	var serveErr error
	select {
	case serveErr = <-listenErr:
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	httpErr := srv.Shutdown(grace)
	// Order matters: workers drain first (they may be mid-render), then the
	// browser pool closes.
	shutErr := s.Shutdown(grace)
	return errors.Join(ignoreClosed(serveErr), httpErr, shutErr, render.Shutdown(grace))
}

func ignoreClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown waits for background work to finish: workers (which requeue
// their in-flight jobs once the context given to RunWorkers is cancelled),
// webhook deliveries, then the usage/audit queue. Cancel that context first;
// ctx only bounds the wait.
func (s *Server) Shutdown(ctx context.Context) error {
	var errs []error
	done := make(chan struct{})
	go func() { s.workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, errors.New("serve: workers still running at shutdown deadline"))
	}
	errs = append(errs, s.hooks.Wait(ctx))
	if s.ledger != nil {
		errs = append(errs, s.ledger.Close(ctx))
	}
	s.indexes.Close()
	return errors.Join(errs...)
}
