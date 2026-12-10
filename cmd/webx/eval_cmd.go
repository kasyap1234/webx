package main

// eval_cmd.go — `webx eval --fit` (learn fusion weights, report held-out
// before/after) and `webx eval --bench` (public-benchmark harness).

import (
	"fmt"
	"strings"

	"github.com/kasyap1234/webx/web/eval"
	"github.com/spf13/cobra"
)

var (
	eFit        string
	eBench      string
	eK          int
	eBenchPages bool
)

func evalProviders() []string {
	if eProviders == "" {
		return nil
	}
	return strings.Split(eProviders, ",")
}

// runEvalFit fits search weights on the train split of set, writes them to
// eFit and reports train and held-out MRR before/after. Point
// WEBX_SEARCH_WEIGHTS at the file to use it.
func runEvalFit(cmd *cobra.Command, set eval.Set, logf func(string, ...any)) error {
	_, rep, err := eval.Fit(cmd.Context(), set, eNum, evalProviders(), eWorkers, eFit, logf)
	if err != nil {
		return err
	}
	logf("weights → %s (use with WEBX_SEARCH_WEIGHTS=%s)", eFit, eFit)
	return evalOut(cmd, eJSON || format == "json", rep)
}

// runEvalBench scores a public-benchmark file (CSV/JSONL of question, answer
// and optional gold URLs) against webx search at top-k.
func runEvalBench(cmd *cobra.Command, logf func(string, ...any)) error {
	items, err := eval.LoadBenchmark(eBench)
	if err != nil {
		return fmt.Errorf("load benchmark: %w", err)
	}
	ret := eval.SearchRetriever(max(eK, eNum), evalProviders(), eBenchPages)
	rep := eval.RunBenchmark(cmd.Context(), items, eK, eWorkers, ret, logf)
	return evalOut(cmd, eJSON || format == "json", rep)
}
