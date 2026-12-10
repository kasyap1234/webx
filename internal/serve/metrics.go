package serve

// metrics.go — tiny in-process counters rendered as Prometheus text, with
// no client dependency. Values are process-local (aggregate in the scraper).
// Series are labelled by the mux route pattern, never the raw path, so
// cardinality is bounded by the route table and URLs never leak into labels.

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kasyap1234/webx/internal/store"
)

type metrics struct {
	started    time.Time
	requests   atomic.Int64
	errs       atomic.Int64 // 5xx responses
	sumMs      atomic.Int64
	units      atomic.Int64 // metered credit-units
	ledgerErrs atomic.Int64 // failed usage/audit writes
	byRoute    sync.Map     // route pattern -> *routeStats
}

type routeStats struct {
	count atomic.Int64
	sumMs atomic.Int64
	errs  atomic.Int64
}

var serverMetrics = &metrics{started: time.Now()}

// routeLabel maps a served request to its route pattern without the method
// ("/crawl/{id}"); unmatched requests collapse into one bucket.
func routeLabel(r *http.Request) string {
	_, path, ok := strings.Cut(r.Pattern, " ")
	if !ok {
		path = r.Pattern
	}
	if path == "" {
		return "unmatched"
	}
	return path
}

func (m *metrics) observe(route string, ms int64, status int) {
	m.requests.Add(1)
	m.sumMs.Add(ms)
	v, _ := m.byRoute.LoadOrStore(route, &routeStats{})
	rs := v.(*routeStats)
	rs.count.Add(1)
	rs.sumMs.Add(ms)
	if status >= 500 {
		m.errs.Add(1)
		rs.errs.Add(1)
	}
}

// render emits Prometheus text exposition format.
func (m *metrics) render(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder
	b.WriteString("# HELP webx_requests_total HTTP requests by route\n# TYPE webx_requests_total counter\n")
	m.byRoute.Range(func(k, v any) bool {
		rs := v.(*routeStats)
		route := strings.ReplaceAll(k.(string), `"`, `\"`)
		fmt.Fprintf(&b, "webx_requests_total{route=%q} %d\n", route, rs.count.Load())
		fmt.Fprintf(&b, "webx_request_errors_total{route=%q} %d\n", route, rs.errs.Load())
		fmt.Fprintf(&b, "webx_request_ms_sum{route=%q} %d\n", route, rs.sumMs.Load())
		return true
	})
	fmt.Fprintf(&b, "# HELP webx_meter_units_total Metered credit units\n# TYPE webx_meter_units_total counter\nwebx_meter_units_total %d\n", m.units.Load())
	fmt.Fprintf(&b, "# HELP webx_ledger_write_errors_total Failed usage/audit writes\n# TYPE webx_ledger_write_errors_total counter\nwebx_ledger_write_errors_total %d\n", m.ledgerErrs.Load())
	b.WriteString("# HELP webx_uptime_seconds Process uptime\n# TYPE webx_uptime_seconds gauge\nwebx_uptime_seconds " +
		strconv.FormatInt(int64(time.Since(m.started).Seconds()), 10) + "\n")
	_, _ = w.Write([]byte(b.String()))
}

// metricsPublic reports whether /metrics may skip authentication
// (WEBX_METRICS_PUBLIC=1) — off by default since route labels and queue
// depth are operational data.
func metricsPublic() bool {
	switch strings.ToLower(os.Getenv("WEBX_METRICS_PUBLIC")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// metricsHandler exposes Prometheus-format counters plus queue-depth gauges.
// Behind the auth chain, it additionally demands an admin when credentials
// are configured, unless WEBX_METRICS_PUBLIC is set.
func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if !s.metricsPublic && s.auth.required(r.Context()) && !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "metrics need an admin key")
		return
	}
	serverMetrics.render(w)
	if s.store == nil {
		return
	}
	var queued, running int64
	if jobs, err := s.store.ListJobs(r.Context(), 500); err == nil {
		for _, j := range jobs {
			switch j.Status {
			case store.Queued:
				queued++
			case store.Running:
				running++
			}
		}
	}
	fmt.Fprintf(w, "# HELP webx_jobs Job counts by status (recent 500)\n# TYPE webx_jobs gauge\n")
	fmt.Fprintf(w, "webx_jobs{status=\"queued\"} %d\nwebx_jobs{status=\"running\"} %d\n", queued, running)
}
