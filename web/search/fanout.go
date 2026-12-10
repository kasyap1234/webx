package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// defaultProviderTimeout bounds one provider call: a slow upstream must
	// not hold the whole fan-out hostage.
	defaultProviderTimeout = 4 * time.Second
	// defaultSearchTimeout bounds the whole fan-out; whatever arrived by then
	// is fused and the stragglers are reported as timeouts.
	defaultSearchTimeout = 10 * time.Second
)

// timeouts resolves the per-provider and overall fan-out deadlines:
// request field, then Settings, then default. The overall deadline is never
// shorter than the per-provider one.
func timeouts(req Request) (perProvider, overall time.Duration) {
	perProvider = firstPositive(req.ProviderTimeout, current().ProviderTimeout, defaultProviderTimeout)
	overall = firstPositive(req.Timeout, current().Timeout, defaultSearchTimeout)
	if overall < perProvider {
		overall = perProvider
	}
	return perProvider, overall
}

func firstPositive(ds ...time.Duration) time.Duration {
	for _, d := range ds {
		if d > 0 {
			return d
		}
	}
	return 0
}

// gathered is the raw output of one provider fan-out.
type gathered struct {
	lists map[string][]Result // provider -> ranked results (non-empty only)
	errs  map[string]string
	ms    map[string]int64
}

// Candidates is the pre-fusion state of a query: each provider's ranked list.
// Eval caches it so candidate fusion weights can be scored offline.
type Candidates struct {
	Request Request
	Lists   map[string][]Result
}

// Collect runs the provider fan-out for req and returns the unfused lists.
// It is Search without the cache, fusion, scrape and rerank stages.
func Collect(ctx context.Context, req Request) Candidates {
	if req.Num <= 0 {
		req.Num = defaultNum
	}
	g := gather(ctx, req, resolve(req))
	return Candidates{Request: req, Lists: g.lists}
}

// Fuse re-ranks the candidates under weights w.
func (c Candidates) Fuse(w *Weights) []Result { return Fuse(c.Lists, c.Request, w) }

type outcome struct {
	idx     int
	name    string
	results []Result
	err     error
	ms      int64
}

// providerRequest adapts the caller's request for one upstream call: it
// over-fetches (fusion needs a deeper pool than the caller's cap, because
// dedup, domain filters and overlapping hits shrink it before the trim — 3x
// with a floor of 20 is standard metasearch practice at the same request
// cost), phrase-quotes for Exact, and applies provider-specific rewrites.
func providerRequest(req Request, p Provider) Request {
	r := req
	r.Num = max(req.Num*3, 20)
	if r.Exact && !strings.HasPrefix(r.Query, `"`) {
		r.Query = `"` + r.Query + `"`
	}
	if rw, ok := p.(rewriter); ok {
		r = rw.Rewrite(r)
	}
	return r
}

// gather fans out to every provider concurrently under a per-provider
// deadline nested inside an overall one. A provider panic, error or timeout
// is recorded and never blocks the rest; late results are discarded.
func gather(ctx context.Context, req Request, providers []Provider) gathered {
	perProvider, overall := timeouts(req)
	ctx, cancel := context.WithTimeout(ctx, overall)
	defer cancel()

	// Buffered to len(providers): a goroutine finishing after we stopped
	// listening must not block forever.
	ch := make(chan outcome, len(providers))
	for i, p := range providers {
		go func() {
			// A provider panic (transport bug, bad response shape) must not
			// kill the process: under `serve` this goroutine is a daemon.
			defer func() {
				if rc := recover(); rc != nil {
					ch <- outcome{idx: i, name: p.Name(), err: fmt.Errorf("provider panic: %v", rc)}
				}
			}()
			pctx, pcancel := context.WithTimeout(ctx, perProvider)
			defer pcancel()
			start := time.Now()
			res, err := p.Search(pctx, providerRequest(req, p))
			if err != nil && errors.Is(pctx.Err(), context.DeadlineExceeded) {
				err = fmt.Errorf("timeout after %s: %w", perProvider, err)
			}
			ch <- outcome{i, p.Name(), res, err, time.Since(start).Milliseconds()}
		}()
	}

	g := gathered{
		lists: make(map[string][]Result, len(providers)),
		errs:  map[string]string{},
		ms:    make(map[string]int64, len(providers)),
	}
	pending := make(map[int]string, len(providers))
	for i, p := range providers {
		pending[i] = p.Name()
	}
	collect(ctx, ch, pending, &g)
	return g
}

// collect folds provider outcomes into g until none are pending or ctx ends,
// then marks the stragglers as timed out.
func collect(ctx context.Context, ch <-chan outcome, pending map[int]string, g *gathered) {
	record := func(o outcome) {
		delete(pending, o.idx)
		g.ms[o.name] = o.ms
		if o.err != nil {
			g.errs[o.name] = o.err.Error()
		} else if len(o.results) > 0 {
			g.lists[o.name] = o.results
		}
	}
	for len(pending) > 0 {
		select {
		case o := <-ch:
			record(o)
		case <-ctx.Done():
			// select picks at random when both are ready: take what has
			// already arrived before calling the rest timed out.
		drain:
			for len(pending) > 0 {
				select {
				case o := <-ch:
					record(o)
				default:
					break drain
				}
			}
			for _, name := range pending {
				g.errs[name] = "timeout: no response before the search deadline"
			}
			clear(pending)
		}
	}
}
