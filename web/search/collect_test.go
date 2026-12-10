package search

import (
	"context"
	"testing"
)

// Regression: a result that already arrived must not be reported as a
// timeout just because the deadline fired too (select picks at random).
func TestCollectKeepsArrivedResultsAtDeadline(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ch := make(chan outcome, 2)
		ch <- outcome{idx: 0, name: "fast", results: []Result{{URL: "https://a/"}}}
		pending := map[int]string{0: "fast", 1: "slow"}
		g := gathered{lists: map[string][]Result{}, errs: map[string]string{}, ms: map[string]int64{}}
		collect(ctx, ch, pending, &g)
		if len(g.lists["fast"]) != 1 || g.errs["fast"] != "" {
			t.Fatalf("arrived result lost: lists=%v errs=%v", g.lists, g.errs)
		}
		if g.errs["slow"] == "" {
			t.Fatal("straggler not marked timed out")
		}
	}
}
