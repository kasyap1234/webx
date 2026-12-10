// Package serve runs webx's HTTP API — shared by the lite `webx serve`
// (SQLite store, in-process workers) and the durable `webxd` (Postgres
// store, multi-worker). Routes mirror Firecrawl's shape so existing
// integrations can point at a local webx instead: POST /scrape,
// POST /search, POST /map, POST /crawl (async) → GET /crawl/{id}.
package serve

import (
	"context"
	"errors"
	"net"
	"net/http"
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

// Shutdown is bounded per phase so a slow one cannot starve the next:
// in-flight HTTP requests, then workers/webhooks/ledger, then the browser pool.
const (
	httpGrace   = 15 * time.Second
	drainGrace  = 30 * time.Second
	renderGrace = 10 * time.Second
)

// Server exposes the toolkit over HTTP.
type Server struct {
	Mux     *http.ServeMux
	store   store.Store
	opts    Options // resolved: defaults applied
	guard   *TargetGuard
	license *license.License
	auth    *authenticator
	ledger  *ledger // nil without a store
	conc    *concLimits
	proxies proxyTrust
	indexes *indexSet
	hooks   *webhookSender
	workers sync.WaitGroup // job workers + scheduler
}

// indexFor leases the page index of the request's tenant; call done when the
// handler no longer needs it. idx is nil when the index cannot be opened.
func (s *Server) indexFor(r *http.Request) (idx *index.Index, done func()) {
	return s.indexes.For(ownerID(r))
}

// New builds the route table. st may be nil — async job endpoints then
// return 503; the stateless routes (scrape/search/map/extract) still work.
func New(st store.Store, opts Options) *Server {
	o := opts.resolve()
	s := &Server{
		Mux: http.NewServeMux(), store: st, opts: o, guard: NewTargetGuard(o.Policy), license: o.License,
		auth: newAuthenticator(st, o.APIKey), conc: newConcLimits(o.MaxConcurrency),
		proxies: parseProxyTrust(o.TrustedProxies), indexes: newIndexSet(o.TenantIndexMax),
	}
	s.hooks = newWebhookSender(s)
	if st != nil {
		s.ledger = newLedger(st)
	}
	s.routes()
	return s
}

// route is one entry of the server's route table: the single source of
// truth for registration and for the OpenAPI drift test.
type route struct {
	Pattern string // net/http ServeMux pattern: "[METHOD ]/path/{param}"
	Handler http.Handler
}

func (s *Server) routes() {
	for _, rt := range s.routeTable() {
		s.Mux.Handle(rt.Pattern, rt.Handler)
	}
}

// routeTable lists every route the server serves.
func (s *Server) routeTable() []route {
	var t []route
	add := func(pattern string, h http.HandlerFunc) { t = append(t, route{pattern, h}) }

	add("GET /health", s.health)
	add("GET /ready", s.ready)
	add("GET /metrics", s.metricsHandler)
	add("GET /version", s.version)
	add("GET /license", s.licenseInfo)
	add("POST /scrape", s.scrape)
	add("POST /search", s.search)
	add("POST /answer", s.answer)
	add("POST /map", s.mapURLs)
	add("POST /extract", s.extract)
	add("POST /research", s.research)
	add("POST /verify", s.verify)
	add("POST /similar", s.similar)
	add("POST /wayback", s.wayback)
	add("GET /openapi.json", s.openapi)
	add("GET /doctor", s.doctor)
	// Jina-style reader — the zero-setup front door: curl /r/<url> → markdown.
	// {url...} matches /r/ too (empty remainder prints usage).
	add("GET /r/{url...}", s.reader)
	add("GET /pages/md", s.pageMD)

	// Firecrawl compat: v2 paths, aliased under /v1 so both generations of
	// SDKs work against a self-hosted webx.
	for _, v := range []string{"/v2", "/v1"} {
		add("POST "+v+"/scrape", s.v2Scrape)
		add("POST "+v+"/search", s.v2Search)
		add("POST "+v+"/map", s.v2Map)
		add("POST "+v+"/crawl", s.v2Crawl)
		add("GET "+v+"/crawl/{id}", s.v2JobStatus)
		add("POST "+v+"/batch/scrape", s.v2Batch)
		add("GET "+v+"/batch/scrape/{id}", s.v2JobStatus)
		add("POST "+v+"/extract", s.v2Extract)
		add("POST "+v+"/agent", s.v2Agent)
		add("GET "+v+"/agent/{id}", s.v2AgentStatus)
	}

	// native async jobs
	add("POST /crawl", s.crawlStart)
	add("GET /crawl/{id}", s.crawlStatus)
	add("GET /crawl/{id}/events", s.jobEvents)
	add("GET /crawl/{id}/errors", s.jobErrors)
	add("POST /crawl/{id}/retry", s.jobRetry)
	add("POST /crawl/{id}/cancel", s.jobCancel)
	add("POST /agent", s.agent)
	add("POST /batch/scrape", s.batchStart)
	add("GET /jobs", s.jobs)

	// tenancy + billing substrate
	add("POST /keys", s.keysCreate)
	add("GET /keys", s.keysList)
	add("PATCH /keys/{id}", s.keysPatch)
	add("DELETE /keys/{id}", s.keysDelete)
	add("GET /usage", s.usage)
	add("GET /audit", s.audit)
	add("POST /schedules", s.schedulesCreate)
	add("GET /schedules", s.schedulesList)
	add("PATCH /schedules/{id}", s.schedulesPatch)
	add("DELETE /schedules/{id}", s.schedulesDelete)

	// MCP streamable HTTP transport: the same tools as the stdio server,
	// exposed for remote agents.
	mo := s.opts.MCP
	mo.Policy = s.guard.Policy()
	mo.IndexFor = func(ctx context.Context) string {
		owner := ""
		if k, ok := ctx.Value(ctxKey{}).(*store.APIKey); ok {
			owner = k.ID
		}
		if p, ok := indexPath(owner); ok {
			return p
		}
		return index.PathFor("t-invalid") // never the owner's corpus
	}
	return append(t, route{"/mcp", mcp.StreamableHandler(mo)})
}

// Run serves addr with the full production lifecycle: job workers and the
// scheduler start, and when ctx is cancelled the server stops accepting,
// drains in-flight requests, hands running jobs back to the queue, and
// flushes webhooks and queued usage/audit writes, and closes the browser
// pool before returning. Close the store only after Run returns.
func (s *Server) Run(ctx context.Context, addr string, workers int) error {
	// runCtx stops the workers and scheduler on a stop signal and also when
	// the listener fails early (ctx alone would never fire then).
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	s.RunWorkers(runCtx, workers)
	if s.store != nil {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			s.RunScheduler(runCtx)
		}()
	}
	// baseCtx is every request's parent; it is cancelled when shutdown begins
	// so long-lived SSE streams end instead of holding the HTTP phase open.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv := &http.Server{
		Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 15 * time.Second,
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}
	srv.RegisterOnShutdown(cancelBase)
	listenErr := make(chan error, 1)
	go func() { listenErr <- srv.ListenAndServe() }()

	var serveErr error
	select {
	case serveErr = <-listenErr:
		cancelRun()
	case <-ctx.Done():
	}
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), httpGrace)
	defer cancelHTTP()
	httpErr := srv.Shutdown(httpCtx)
	if httpErr != nil {
		_ = srv.Close() // grace expired: drop what is left
	}
	// Order matters: workers drain first (they may be mid-render), then the
	// browser pool closes. Each phase gets its own deadline.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainGrace)
	defer cancelDrain()
	shutErr := s.Shutdown(drainCtx)
	renderCtx, cancelRender := context.WithTimeout(context.Background(), renderGrace)
	defer cancelRender()
	return errors.Join(ignoreClosed(serveErr), httpErr, shutErr, render.Shutdown(renderCtx))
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
