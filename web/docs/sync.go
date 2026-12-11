package docs

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sync/errgroup"
)

// Sync statuses.
const (
	StatusCached = "cached" // already installed
	StatusPulled = "pulled" // downloaded prebuilt pack
	StatusBuilt  = "built"  // crawled locally
	StatusFailed = "failed"
)

// SyncResult is the outcome for one dependency.
type SyncResult struct {
	Dep     Dep    `json:"dep"`
	Version string `json:"version,omitempty"` // resolved version when the dep was unpinned
	Status  string `json:"status"`
	Pages   int    `json:"pages,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Syncer ensures a pack is installed for each dependency, preferring a
// prebuilt download and falling back to a local crawl.
type Syncer struct {
	Store       Store
	Resolver    *Resolver
	Puller      *Puller
	Build       BuildOptions
	Concurrency int // parallel dependencies (default 3)
	Logf        func(string, ...any)
}

// Sync processes deps with bounded concurrency. Per-dependency failures are
// recorded in the results, never abort the run.
func (sy *Syncer) Sync(ctx context.Context, deps []Dep) []SyncResult {
	if sy.Concurrency <= 0 {
		sy.Concurrency = 3
	}
	logf := sy.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var mu sync.Mutex // serializes progress lines
	say := func(f string, a ...any) { mu.Lock(); logf(f, a...); mu.Unlock() }

	results := make([]SyncResult, len(deps))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(sy.Concurrency)
	for i, d := range deps {
		g.Go(func() error {
			res := sy.one(gctx, d, say)
			results[i] = res
			if res.Status == StatusFailed {
				say("[%d/%d] %s@%s failed: %s", i+1, len(deps), d.Name, d.Version, res.Error)
			} else {
				say("[%d/%d] %s@%s %s", i+1, len(deps), d.Name, res.Version, res.Status)
			}
			return nil
		})
	}
	_ = g.Wait()
	return results
}

func (sy *Syncer) one(ctx context.Context, d Dep, say func(string, ...any)) SyncResult {
	res := SyncResult{Dep: d, Version: d.Version}
	fail := func(err error) SyncResult { res.Status, res.Error = StatusFailed, err.Error(); return res }

	var src *Source
	if d.Version == "" { // unpinned: the registry decides "latest"
		var err error
		if src, err = sy.Resolver.Resolve(ctx, d.Ecosystem, d.Name, ""); err != nil {
			return fail(err)
		}
		res.Version = src.Version
	}
	if sy.Store.Has(d.Ecosystem, d.Name, res.Version) {
		res.Status = StatusCached
		return res
	}
	m, _, err := sy.Puller.Pull(ctx, Spec{Ecosystem: d.Ecosystem, Lib: d.Name, Version: res.Version})
	switch {
	case err == nil:
		res.Status, res.Pages = StatusPulled, m.Pages
		return res
	case errors.Is(err, ErrChecksum):
		return fail(err) // tampered or corrupt: never paper over it with a rebuild
	}
	if src == nil {
		if src, err = sy.Resolver.Resolve(ctx, d.Ecosystem, d.Name, res.Version); err != nil {
			return fail(err)
		}
	}
	say("%s@%s: no prebuilt pack, building locally", d.Name, res.Version)
	bm, err := sy.Store.Build(ctx, src, sy.Build)
	if err != nil {
		return fail(fmt.Errorf("build: %w", err))
	}
	res.Status, res.Pages = StatusBuilt, bm.Pages
	return res
}
