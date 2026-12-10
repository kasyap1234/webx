package search

import (
	"context"
	"errors"
	"fmt"
	"os"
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

	// Env overrides (Go duration syntax, e.g. "2500ms").
	providerTimeoutEnv = "WEBX_SEARCH_PROVIDER_TIMEOUT"
	searchTimeoutEnv   = "WEBX_SEARCH_TIMEOUT"
)

// timeouts resolves the per-provider and overall fan-out deadlines:
// request field, then env, then default. The overall deadline is never
// shorter than the per-provider one.
func timeouts(req Request) (perProvider, overall time.Duration) {
	perProvider = firstPositive(req.ProviderTimeout, envDuration(providerTimeoutEnv), defaultProviderTimeout)
	overall = firstPositive(req.Timeout, envDuration(searchTimeoutEnv), defaultSearchTimeout)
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

func envDuration(name string) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil || d <= 0 {
		return 0
	}
	return d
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
	for len(pending) > 0 {
		select {
		case o := <-ch:
			delete(pending, o.idx)
			g.ms[o.name] = o.ms
			if o.err != nil {
				g.errs[o.name] = o.err.Error()
			} else if len(o.results) > 0 {
				g.lists[o.name] = o.results
			}
		case <-ctx.Done():
			for _, name := range pending {
				g.errs[name] = "timeout: no response before the search deadline"
			}
			clear(pending)
		}
	}
	return g
}
