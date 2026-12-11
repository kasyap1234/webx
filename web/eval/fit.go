package eval

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/kasyap1234/webx/web/search"
)

// Labeled is one eval query with its cached pre-fusion provider lists, so a
// candidate weight vector can be scored with no network at all.
type Labeled struct {
	Query      string
	Expect     []string
	Candidates search.Candidates
}

// CollectLabeled runs every query's provider fan-out once (workers in
// parallel) and keeps the unfused lists. This is the only networked step of
// fitting; coordinate ascent then re-fuses these lists thousands of times.
func CollectLabeled(ctx context.Context, s Set, num int, providers []string, workers int, logf func(string, ...any)) []Labeled {
	if num <= 0 {
		num = 10
	}
	workers = max(workers, 1)
	out := make([]Labeled, len(s.Queries))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for i, c := range s.Queries {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i] = Labeled{
				Query:  c.Query,
				Expect: c.Expect,
				Candidates: search.Collect(ctx, search.Request{
					Query: c.Query, Num: num, Providers: providers,
				}),
			}
			if logf != nil {
				mu.Lock()
				done++
				if done%25 == 0 || done == len(s.Queries) {
					logf("collected [%d/%d]", done, len(s.Queries))
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}

// MRROf scores weights w over the labeled queries: mean reciprocal rank of
// the first expected host within the request's Num.
func MRROf(set []Labeled, w *search.Weights) float64 {
	if len(set) == 0 {
		return 0
	}
	var sum float64
	urls := make([]string, 0, 32)
	for _, l := range set {
		urls = urls[:0]
		for _, r := range l.Candidates.Fuse(w) {
			urls = append(urls, r.URL)
		}
		if rank, _, ok := scoreHit(urls, l.Expect); ok {
			sum += 1 / float64(rank)
		}
	}
	return sum / float64(len(set))
}

// FitOptions tunes the coordinate ascent.
type FitOptions struct {
	Passes  int             // full sweeps over every parameter, 0 -> 4
	Start   *search.Weights // starting point, nil -> hand-tuned defaults
	Epsilon float64         // minimum MRR gain to accept a move, 0 -> 1e-9
}

// FitReport records what the fit did, with train and held-out MRR before and
// after, the honest check on overfitting.
type FitReport struct {
	TrainQueries, HeldQueries int
	TrainBefore, TrainAfter   float64
	HeldBefore, HeldAfter     float64
	Passes                    int // sweeps that were executed
	Moves                     int // accepted parameter changes
}

// Text renders the report.
func (r FitReport) Text() string {
	return fmt.Sprintf("fit: %d train / %d held-out queries, %d passes, %d accepted moves\n"+
		"  train   MRR %.4f -> %.4f\n  heldout MRR %.4f -> %.4f\n",
		r.TrainQueries, r.HeldQueries, r.Passes, r.Moves,
		r.TrainBefore, r.TrainAfter, r.HeldBefore, r.HeldAfter)
}

const (
	minProviderWeight = 0.05 // search treats 0 as "unset -> 1.0", so never emit it
	maxProviderWeight = 5.0
)

var (
	providerFactors = []float64{0.5, 0.75, 1.25, 1.5, 2.0}
	domainPriorGrid = []float64{0, 0.5, 1, 1.5, 2}
	titleMatchGrid  = []float64{0, 0.5, 1, 2, 3}
	bm25BlendGrid   = []float64{0, 0.1, 0.3, 0.6, 1}
)

// FitWeights learns provider weights and prior multipliers by coordinate
// ascent on the MRR of the *train* split only; the held-out split is scored
// before and after but never influences a move. Deterministic: parameters are
// visited in a fixed order and a move must improve MRR strictly, so ties keep
// the hand-tuned value.
func FitWeights(set []Labeled, opts FitOptions) (*search.Weights, FitReport) {
	var train, held []Labeled
	for _, l := range set {
		if SplitOf(l.Query) == SplitHeldOut {
			held = append(held, l)
		} else {
			train = append(train, l)
		}
	}
	if opts.Passes <= 0 {
		opts.Passes = 4
	}
	if opts.Epsilon <= 0 {
		opts.Epsilon = 1e-9
	}
	w := search.DefaultWeights()
	if opts.Start != nil {
		w = opts.Start.Clone()
	}
	if w.Providers == nil { // e.g. loaded from a file with "providers": null
		w.Providers = map[string]float64{}
	}
	rep := FitReport{
		TrainQueries: len(train), HeldQueries: len(held),
		TrainBefore: MRROf(train, w), HeldBefore: MRROf(held, w),
	}

	// Only providers that actually returned something can be tuned.
	seen := map[string]bool{}
	for _, l := range train {
		for p := range l.Candidates.Lists {
			seen[p] = true
		}
	}
	names := make([]string, 0, len(seen))
	for p := range seen {
		names = append(names, p)
	}
	sort.Strings(names)

	best := rep.TrainBefore
	// try installs a candidate value via set, keeps it if MRR strictly improves.
	try := func(set func(*search.Weights), improved *bool) {
		cand := w.Clone()
		set(cand)
		if m := MRROf(train, cand); m > best+opts.Epsilon {
			best, w = m, cand
			rep.Moves++
			*improved = true
		}
	}

	for pass := 0; pass < opts.Passes; pass++ {
		improved := false
		for _, p := range names {
			cur := w.Providers[p]
			if cur == 0 {
				cur = 1
			}
			for _, f := range providerFactors {
				v := min(max(cur*f, minProviderWeight), maxProviderWeight)
				try(func(c *search.Weights) { c.Providers[p] = v }, &improved)
			}
		}
		for _, v := range domainPriorGrid {
			try(func(c *search.Weights) { c.DomainPrior = v }, &improved)
		}
		for _, v := range titleMatchGrid {
			try(func(c *search.Weights) { c.TitleMatch = v }, &improved)
		}
		for _, v := range bm25BlendGrid {
			try(func(c *search.Weights) { c.BM25Blend = v }, &improved)
		}
		rep.Passes++
		if !improved {
			break
		}
	}
	rep.TrainAfter, rep.HeldAfter = best, MRROf(held, w)
	return w, rep
}

// Fit collects candidates for the whole set, fits on the train split and
// writes the weights JSON to outPath (the file `search` loads when
// WEBX_SEARCH_WEIGHTS points at it). An empty outPath skips the write.
func Fit(ctx context.Context, s Set, num int, providers []string, workers int, outPath string, logf func(string, ...any)) (*search.Weights, FitReport, error) {
	labeled := CollectLabeled(ctx, s, num, providers, workers, logf)
	w, rep := FitWeights(labeled, FitOptions{})
	if outPath != "" {
		if err := w.Save(outPath); err != nil {
			return w, rep, fmt.Errorf("write weights: %w", err)
		}
	}
	return w, rep, nil
}
