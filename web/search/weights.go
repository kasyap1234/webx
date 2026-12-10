package search

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"sync"
	"sync/atomic"
)

// WeightsEnv names the JSON file holding learned fusion weights. When the
// variable is unset (or the file is missing/invalid) the hand-tuned defaults
// below stay in force, so a bad weights file can never break search.
const WeightsEnv = "WEBX_SEARCH_WEIGHTS"

// Weights are the tunable knobs of fusion. Defaults are the hand-tuned
// values; `eval.Fit` learns replacements by coordinate ascent on MRR.
type Weights struct {
	// Providers is the per-provider multiplier on a 1/(k+rank) vote. Keys
	// missing here fall back to the default table.
	Providers map[string]float64 `json:"providers"`
	// DomainPrior is the exponent applied to the domain authority boost:
	// 0 disables the prior, 1 keeps the hand-tuned table, >1 sharpens it.
	DomainPrior float64 `json:"domain_prior"`
	// TitleMatch scales the (up to +30%) title-term-coverage bonus.
	TitleMatch float64 `json:"title_match"`
	// BM25Blend is the weight of a provider-native score (index bm25),
	// expressed as a fraction of a rank-1 RRF vote from the same provider.
	BM25Blend float64 `json:"bm25_blend"`
}

// DefaultWeights returns a fresh copy of the hand-tuned defaults.
func DefaultWeights() *Weights {
	return &Weights{
		Providers:   maps.Clone(baseProviderWeights),
		DomainPrior: 1,
		TitleMatch:  1,
		BM25Blend:   0.3,
	}
}

// Clone deep-copies w so a caller can mutate it while others read the original.
func (w *Weights) Clone() *Weights {
	c := *w
	c.Providers = maps.Clone(w.Providers)
	return &c
}

// LoadWeights reads a weights file, overlaying it on the defaults so a file
// that sets only some fields leaves the rest hand-tuned.
func LoadWeights(path string) (*Weights, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	w := DefaultWeights()
	if err := json.Unmarshal(data, w); err != nil {
		return nil, fmt.Errorf("weights %s: %w", path, err)
	}
	for _, v := range w.Providers {
		if v < 0 {
			return nil, fmt.Errorf("weights %s: negative provider weight", path)
		}
	}
	if w.DomainPrior < 0 || w.TitleMatch < 0 || w.BM25Blend < 0 {
		return nil, fmt.Errorf("weights %s: negative scalar weight", path)
	}
	return w, nil
}

// Save writes the weights as indented JSON (the format LoadWeights reads).
func (w *Weights) Save(path string) error {
	data, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

var (
	activeW    atomic.Pointer[Weights]
	weightsOne sync.Once
)

// ActiveWeights returns the weights fusion currently uses: whatever
// SetWeights installed, else the WEBX_SEARCH_WEIGHTS file, else defaults.
// The returned value must be treated as read-only.
func ActiveWeights() *Weights {
	if w := activeW.Load(); w != nil {
		return w
	}
	weightsOne.Do(func() {
		w := DefaultWeights()
		if p := os.Getenv(WeightsEnv); p != "" {
			if loaded, err := LoadWeights(p); err == nil {
				w = loaded
			}
		}
		activeW.CompareAndSwap(nil, w)
	})
	return activeW.Load()
}

// SetWeights installs w process-wide (nil installs the hand-tuned defaults).
func SetWeights(w *Weights) {
	weightsOne.Do(func() {}) // an explicit choice beats the env file
	if w == nil {
		w = DefaultWeights()
	}
	activeW.Store(w)
}
