package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kasyap1234/webx/web/search"
)

func TestSplitOfDeterministicAndBalanced(t *testing.T) {
	held := 0
	const n = 5000
	for i := range n {
		q := fmt.Sprintf("query number %d", i)
		if SplitOf(q) != SplitOf(q) {
			t.Fatal("split not stable")
		}
		if SplitOf(q) == SplitHeldOut {
			held++
		}
	}
	// 20% +- 3 points
	if frac := float64(held) / n; frac < 0.17 || frac > 0.23 {
		t.Fatalf("held-out fraction %.3f, want about 0.20", frac)
	}
}

func TestPartitionIsDisjointAndOrderIndependent(t *testing.T) {
	var s Set
	for i := range 200 {
		s.Queries = append(s.Queries, Case{Query: fmt.Sprintf("q%d", i)})
	}
	train, held := s.Partition()
	if len(train.Queries)+len(held.Queries) != 200 || len(held.Queries) == 0 {
		t.Fatalf("partition sizes %d/%d", len(train.Queries), len(held.Queries))
	}
	// Reverse the set: every query must land on the same side.
	rev := Set{}
	for i := len(s.Queries) - 1; i >= 0; i-- {
		rev.Queries = append(rev.Queries, s.Queries[i])
	}
	rt, rh := rev.Partition()
	if len(rt.Queries) != len(train.Queries) || len(rh.Queries) != len(held.Queries) {
		t.Fatal("split depends on set order")
	}
	for _, c := range held.Queries {
		if SplitOf(c.Query) != SplitHeldOut {
			t.Fatalf("%q in held but hashes to train", c.Query)
		}
	}
}

// labeledSynthetic builds queries where the hand-tuned weights rank a decoy
// (from hn, boosted 1.17x on concept queries) above the right answer (ddg).
func labeledSynthetic(n int) []Labeled {
	var out []Labeled
	for i := range n {
		q := fmt.Sprintf("concept question %d", i)
		req := search.Request{Query: q, Num: 10}
		out = append(out, Labeled{
			Query:  q,
			Expect: []string{"right.example"},
			Candidates: search.Candidates{Request: req, Lists: map[string][]search.Result{
				"ddg": {{URL: fmt.Sprintf("https://right.example/%d", i)}},
				"hn":  {{URL: fmt.Sprintf("https://decoy.example/%d", i)}},
			}},
		})
	}
	return out
}

func TestFitWeightsImprovesTrainWithoutPeekingAtHeldOut(t *testing.T) {
	set := labeledSynthetic(120)
	w, rep := FitWeights(set, FitOptions{})
	if rep.TrainQueries == 0 || rep.HeldQueries == 0 {
		t.Fatalf("need both splits: %+v", rep)
	}
	if rep.TrainAfter <= rep.TrainBefore {
		t.Fatalf("train MRR did not improve: %v -> %v", rep.TrainBefore, rep.TrainAfter)
	}
	if rep.TrainAfter < 0.99 {
		t.Fatalf("separable data should reach MRR 1, got %v", rep.TrainAfter)
	}
	// The held-out gain is real here because the signal generalizes; the
	// point of the assertion is that it is measured on unseen queries.
	if rep.HeldAfter < rep.HeldBefore {
		t.Fatalf("held-out regressed: %v -> %v", rep.HeldBefore, rep.HeldAfter)
	}
	if got := MRROf(set, w); got < 0.99 {
		t.Fatalf("fitted weights MRR over all = %v", got)
	}
	for p, v := range w.Providers {
		if v < minProviderWeight || v > maxProviderWeight {
			t.Fatalf("provider %s weight %v out of bounds", p, v)
		}
	}
}

// Held-out queries must never influence the fit: flipping their labels may
// not change the fitted weights.
func TestFitIgnoresHeldOutLabels(t *testing.T) {
	a := labeledSynthetic(120)
	b := labeledSynthetic(120)
	for i := range b {
		if SplitOf(b[i].Query) == SplitHeldOut {
			b[i].Expect = []string{"decoy.example"}
		}
	}
	wa, _ := FitWeights(a, FitOptions{})
	wb, _ := FitWeights(b, FitOptions{})
	if fmt.Sprint(wa.Providers, wa.DomainPrior, wa.TitleMatch, wa.BM25Blend) !=
		fmt.Sprint(wb.Providers, wb.DomainPrior, wb.TitleMatch, wb.BM25Blend) {
		t.Fatal("held-out labels leaked into the fit")
	}
}

func TestFitKeepsDefaultsWhenNothingHelps(t *testing.T) {
	var set []Labeled
	for i := range 60 {
		q := fmt.Sprintf("concept question %d", i)
		set = append(set, Labeled{
			Query: q, Expect: []string{"right.example"},
			Candidates: search.Candidates{
				Request: search.Request{Query: q, Num: 10},
				Lists:   map[string][]search.Result{"ddg": {{URL: fmt.Sprintf("https://right.example/%d", i)}}},
			},
		})
	}
	w, rep := FitWeights(set, FitOptions{})
	if rep.Moves != 0 || w.DomainPrior != 1 || w.Providers["ddg"] != 1.0 {
		t.Fatalf("already-perfect data must keep defaults: %+v %+v", rep, w)
	}
}

func TestFitWritesLoadableWeightsFile(t *testing.T) {
	w, _ := FitWeights(labeledSynthetic(80), FitOptions{})
	path := filepath.Join(t.TempDir(), "w.json")
	if err := w.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := search.LoadWeights(path)
	if err != nil || got.Providers["ddg"] != w.Providers["ddg"] {
		t.Fatalf("round trip: %+v %v", got, err)
	}
}

func BenchmarkMRROf(b *testing.B) {
	set := labeledSynthetic(500)
	w := search.DefaultWeights()
	b.ReportAllocs()
	for b.Loop() {
		MRROf(set, w)
	}
}

func TestTruncateIsRuneSafe(t *testing.T) {
	s := strings.Repeat("日本語", 40)
	for n := 5; n < 60; n++ {
		if got := truncate(s, n); !utf8.ValidString(got) || len(got) > n+len("…") {
			t.Fatalf("truncate(%d) = %q", n, got)
		}
	}
}

// ─── public benchmark loader ────────────────────────────────────────────────

const simpleQACSV = `metadata,problem,answer,urls
"{}","Who wrote ""Dune""?","Frank Herbert","https://en.wikipedia.org/wiki/Dune_(novel), https://example.com/a"
"{}","How many moons does Mars have?","2",""
`

func TestParseBenchCSVSimpleQAShape(t *testing.T) {
	items, err := ParseBenchCSV(strings.NewReader(simpleQACSV))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Question != `Who wrote "Dune"?` || items[0].Answers[0] != "Frank Herbert" {
		t.Fatalf("items: %+v", items)
	}
	if len(items[0].GoldURLs) != 2 || items[0].GoldURLs[1] != "https://example.com/a" {
		t.Fatalf("gold urls: %v", items[0].GoldURLs)
	}
	if len(items[1].GoldURLs) != 0 {
		t.Fatalf("empty urls cell: %v", items[1].GoldURLs)
	}
}

func TestParseBenchCSVFreshQAAnswerColumns(t *testing.T) {
	// A BOM (Excel exports) must not hide the first column's name.
	csv := bom + "question,answer_0,answer_1\nWho is the CEO?,Alice,Alice Smith\n"
	items, err := ParseBenchCSV(strings.NewReader(csv))
	if err != nil || len(items) != 1 || len(items[0].Answers) != 2 {
		t.Fatalf("freshqa: %+v %v", items, err)
	}
}

func TestParseBenchJSONL(t *testing.T) {
	src := `{"question":"Capital of France?","answer":"Paris","gold_urls":["https://a.example/x"]}
{"problem":"Largest planet?","answers":["Jupiter","jupiter"]}

{"question":"no answer here"}
`
	items, err := ParseBenchJSONL(strings.NewReader(src))
	if err != nil || len(items) != 2 {
		t.Fatalf("jsonl: %+v %v", items, err)
	}
	if len(items[1].Answers) != 2 && len(items[1].Answers) != 1 {
		t.Fatalf("answers: %v", items[1].Answers)
	}
	if _, err := ParseBenchJSONL(strings.NewReader("not json")); err == nil {
		t.Fatal("bad json must error")
	}
}

func TestLoadBenchmarkByExtension(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.csv")
	if err := os.WriteFile(p, []byte(simpleQACSV), 0o644); err != nil {
		t.Fatal(err)
	}
	items, err := LoadBenchmark(p)
	if err != nil || len(items) != 2 {
		t.Fatalf("%v %v", items, err)
	}
	pj := filepath.Join(dir, "b.json")
	os.WriteFile(pj, []byte(`[{"question":"q","answer":"a"}]`), 0o644)
	if items, err := LoadBenchmark(pj); err != nil || len(items) != 1 {
		t.Fatalf("json array: %v %v", items, err)
	}
}

func TestContainsAnswerBoundaries(t *testing.T) {
	cases := []struct {
		text, ans string
		want      bool
	}{
		{"Frank Herbert wrote Dune.", "frank herbert", true},
		{"It was 1970.", "7", false}, // no substring-of-number match
		{"Mars has 2 moons", "2", true},
		{"Café Müller, Berlin", "café müller", true},
		{"U.S.A. wins", "usa", false},
		{"", "x", false},
		{"anything", "", false},
	}
	for _, c := range cases {
		if got := ContainsAnswer(c.text, c.ans); got != c.want {
			t.Errorf("ContainsAnswer(%q,%q) = %v, want %v", c.text, c.ans, got, c.want)
		}
	}
}

func TestRunBenchmarkScoresTopK(t *testing.T) {
	items := []BenchItem{
		{Question: "q1", Answers: []string{"alpha"}, GoldURLs: []string{"https://gold.example/p"}},
		{Question: "q2", Answers: []string{"beta"}},
		{Question: "q3", Answers: []string{"gamma"}},
	}
	ret := func(_ context.Context, q string) ([]Passage, error) {
		switch q {
		case "q1":
			return []Passage{{URL: "https://x.example", Text: "nothing"}, {URL: "https://www.gold.example/p/", Text: "the ALPHA answer"}}, nil
		case "q2":
			// answer only beyond top-k
			return []Passage{{Text: "a"}, {Text: "b"}, {Text: "beta"}}, nil
		}
		return nil, fmt.Errorf("retriever down")
	}
	rep := RunBenchmark(context.Background(), items, 2, 2, ret, nil)
	if rep.Answered != 1 || rep.Errors != 1 || rep.Questions != 3 {
		t.Fatalf("report: %+v", rep)
	}
	if r := rep.Results[0]; !r.Answered || r.AnswerRank != 2 || !r.GoldURLHit {
		t.Fatalf("q1: %+v", r)
	}
	if rep.Results[1].Answered {
		t.Fatal("q2 answer is outside top-2")
	}
	if rep.MRR != 0.5/3 || rep.WithGoldURLs != 1 || rep.GoldURLHits != 1 {
		t.Fatalf("aggregates: mrr=%v gold=%d/%d", rep.MRR, rep.GoldURLHits, rep.WithGoldURLs)
	}
	if !strings.Contains(rep.Text(), "answer-in-top-k") {
		t.Fatal("text report missing headline")
	}
}

// A weights file with "providers": null must not leave a nil map that panics
// when the fit writes a provider weight.
func TestFitWithNullProvidersWeights(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.json")
	if err := os.WriteFile(path, []byte(`{"providers": null}`), 0o644); err != nil {
		t.Fatal(err)
	}
	start, err := search.LoadWeights(path)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := FitWeights(labeledSynthetic(80), FitOptions{Start: start})
	if w.Providers == nil {
		t.Fatal("fitted weights must carry a non-nil providers map")
	}
}
