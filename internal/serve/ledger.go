package serve

// ledger.go — usage metering and the audit trail, written off the request
// path. Events queue into a bounded channel; one goroutine coalesces them
// (usage by key/endpoint, audit rows in batches) into a few transactions per
// second instead of two round-trips per request. Nothing is silently
// dropped: a full queue waits briefly, then falls back to a synchronous
// write, and Close drains whatever is queued.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kasyap1234/webx/internal/store"
)

const (
	ledgerQueue      = 4096
	ledgerFlushEvery = time.Second
	ledgerAuditBatch = 256
	ledgerEnqueueMax = 250 * time.Millisecond
	ledgerWriteMax   = 10 * time.Second
	unitsCacheTTL    = 5 * time.Second
	anonKey          = "anon"
)

type ledgerEvent struct {
	usage store.UsageDelta
	audit *store.AuditEvent
}

type unitsEntry struct {
	n  int64
	at time.Time
}

type ledger struct {
	st   store.Store
	ch   chan ledgerEvent
	done chan struct{}

	mu     sync.RWMutex // guards closed + sends on ch
	closed bool

	unitsMu sync.Mutex
	units   map[string]unitsEntry // key id → this month's units (short-lived cache)
}

func newLedger(st store.Store) *ledger {
	l := &ledger{
		st: st, ch: make(chan ledgerEvent, ledgerQueue),
		done: make(chan struct{}), units: map[string]unitsEntry{},
	}
	go l.run()
	return l
}

// Usage records metered work for a key. Failed work (units == 0) still
// counts as a request.
func (l *ledger) Usage(keyID, endpoint string, units, ms int64) {
	if keyID == "" {
		keyID = anonKey
	}
	serverMetrics.units.Add(units)
	l.bump(keyID, units)
	l.enqueue(ledgerEvent{usage: store.UsageDelta{
		KeyID: keyID, Endpoint: endpoint, Requests: 1, Units: units, Ms: ms,
	}})
}

// Audit records one authenticated request.
func (l *ledger) Audit(e store.AuditEvent) {
	e.At = time.Now()
	l.enqueue(ledgerEvent{audit: &e})
}

func (l *ledger) enqueue(ev ledgerEvent) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		l.writeSync(ev)
		return
	}
	select {
	case l.ch <- ev:
		return
	default:
	}
	t := time.NewTimer(ledgerEnqueueMax)
	defer t.Stop()
	select {
	case l.ch <- ev:
	case <-t.C:
		l.writeSync(ev) // durable fallback — backpressure instead of loss
	}
}

func (l *ledger) writeSync(ev ledgerEvent) {
	var u []store.UsageDelta
	var a []store.AuditEvent
	if ev.audit != nil {
		a = append(a, *ev.audit)
	} else {
		u = append(u, ev.usage)
	}
	l.flush(u, a)
}

func (l *ledger) run() {
	defer close(l.done)
	tick := time.NewTicker(ledgerFlushEvery)
	defer tick.Stop()
	usage := map[[2]string]*store.UsageDelta{}
	var audits []store.AuditEvent
	flush := func() {
		deltas := make([]store.UsageDelta, 0, len(usage))
		for _, d := range usage {
			deltas = append(deltas, *d)
		}
		l.flush(deltas, audits)
		clear(usage)
		audits = audits[:0]
	}
	for {
		select {
		case ev, ok := <-l.ch:
			if !ok {
				flush()
				return
			}
			if ev.audit != nil {
				if audits = append(audits, *ev.audit); len(audits) >= ledgerAuditBatch {
					flush()
				}
				continue
			}
			k := [2]string{ev.usage.KeyID, ev.usage.Endpoint}
			if d := usage[k]; d != nil {
				d.Requests += ev.usage.Requests
				d.Units += ev.usage.Units
				d.Ms += ev.usage.Ms
			} else {
				d := ev.usage
				usage[k] = &d
			}
		case <-tick.C:
			flush()
		}
	}
}

func (l *ledger) flush(deltas []store.UsageDelta, audits []store.AuditEvent) {
	if len(deltas) == 0 && len(audits) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteMax)
	defer cancel()
	if err := l.st.PutUsageBatch(ctx, deltas); err != nil {
		serverMetrics.ledgerErrs.Add(1)
		slog.Error("webx ledger: usage write failed", "err", err, "rows", len(deltas))
	}
	if err := l.st.PutAuditBatch(ctx, audits); err != nil {
		serverMetrics.ledgerErrs.Add(1)
		slog.Error("webx ledger: audit write failed", "err", err, "rows", len(audits))
	}
}

// Close stops intake and waits for the queue to drain (bounded by ctx).
func (l *ledger) Close(ctx context.Context) error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.ch)
	}
	l.mu.Unlock()
	select {
	case <-l.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MonthUnits is the quota-check read: a short-lived cache over the store
// that also counts this process's own writes immediately, so a burst cannot
// overshoot the cap by a cache interval.
func (l *ledger) MonthUnits(ctx context.Context, keyID string) (int64, error) {
	l.unitsMu.Lock()
	e, ok := l.units[keyID]
	l.unitsMu.Unlock()
	if ok && time.Since(e.at) < unitsCacheTTL {
		return e.n, nil
	}
	n, err := l.st.MonthUnits(ctx, keyID)
	if err != nil {
		return 0, err
	}
	l.unitsMu.Lock()
	l.units[keyID] = unitsEntry{n: n, at: time.Now()}
	l.unitsMu.Unlock()
	return n, nil
}

func (l *ledger) bump(keyID string, units int64) {
	l.unitsMu.Lock()
	defer l.unitsMu.Unlock()
	if e, ok := l.units[keyID]; ok {
		e.n += units
		l.units[keyID] = e
	}
}

// meterUnits prices a finished request in credit-units — the number a
// billing layer would invoice. Failed requests don't bill. Job-submitting
// routes override this to 0 (see skipMetering): their work is metered per
// page by the job runner instead.
func meterUnits(route string, status int) int64 {
	if status >= 400 {
		return 0
	}
	switch {
	case strings.HasSuffix(route, "/extract"):
		return 2 // LLM extraction — pricier like Firecrawl's +4
	default:
		return 1
	}
}

// requestMeter lets a handler override the edge metering for its request.
type requestMeter struct{ skip atomic.Bool }

type meterCtxKey struct{}

// skipMetering marks the request as already-or-later metered per unit of
// work (async job submission), so the edge charges nothing for it.
func skipMetering(r *http.Request) {
	if m, ok := r.Context().Value(meterCtxKey{}).(*requestMeter); ok {
		m.skip.Store(true)
	}
}
