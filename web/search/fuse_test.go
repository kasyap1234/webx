package search

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// Five independent providers agreeing on #1 must beat a lone local-index hit,
// even one with a perfect bm25 score (audit C2: the blend used to be 6x too
// large and let the index win alone).
func TestFiveProvidersAgreeingBeatLoneIndexHit(t *testing.T) {
	const consensus = "https://consensus.example/answer"
	lists := map[string][]Result{
		"index": {{Title: "lone", URL: "https://lone.example/page", RawScore: 42}},
	}
	for _, p := range []string{"ddg", "searxng", "brave", "so", "gh"} {
		lists[p] = []Result{{Title: "answer", URL: consensus}}
	}
	got := fuse(lists, Request{Query: "some concept question", Num: 10})
	if len(got) != 2 || got[0].URL != consensus {
		t.Fatalf("consensus should rank first, got %+v", got)
	}
	if got[0].Score <= got[1].Score {
		t.Fatalf("scores not ordered: %v <= %v", got[0].Score, got[1].Score)
	}
}

// The bm25 blend lives on the same scale as an RRF vote: a perfect raw score
// adds at most BM25Blend of that provider's rank-1 vote.
func TestBM25BlendIsScaledToRRFVote(t *testing.T) {
	w := DefaultWeights()
	plain := fuseWith(map[string][]Result{"index": {{URL: "https://a.example/x"}}}, Request{Query: "q", Num: 5}, w)
	boosted := fuseWith(map[string][]Result{"index": {{URL: "https://a.example/x", RawScore: 9}}}, Request{Query: "q", Num: 5}, w)
	extra := boosted[0].Score - plain[0].Score
	maxExtra := w.BM25Blend * baseProviderWeights["index"] * 1.5 / (rrfK + 1) // KindConcept index multiplier is 1.0; bound loosely
	if extra <= 0 || extra > maxExtra {
		t.Fatalf("bm25 extra %v outside (0, %v]", extra, maxExtra)
	}
}

func TestFuseKeepsOriginalURL(t *testing.T) {
	orig := "https://www.Example.com/Docs/?utm_source=x"
	got := fuse(map[string][]Result{"ddg": {{Title: "t", URL: orig}}}, Request{Query: "q", Num: 5})
	if len(got) != 1 || got[0].URL != orig {
		t.Fatalf("original URL must be preserved, got %+v", got)
	}
}

// The surfaced spelling of a deduped URL must not depend on which provider
// answered first.
func TestFuseDedupURLChoiceIsStable(t *testing.T) {
	a := map[string][]Result{
		"ddg": {{URL: "https://foo.dev/page?utm_source=news"}},
		"hn":  {{URL: "https://foo.dev/page"}},
	}
	for range 20 {
		got := fuse(a, Request{Query: "q", Num: 5})
		if len(got) != 1 || got[0].URL != "https://foo.dev/page" {
			t.Fatalf("got %+v", got)
		}
	}
}

func TestFuseDeterministic(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	lists := map[string][]Result{}
	for _, p := range []string{"ddg", "hn", "so", "wiki", "gh", "index", "brave"} {
		var rs []Result
		for i := 0; i < 15; i++ {
			rs = append(rs, Result{
				Title:    fmt.Sprintf("t%d", i),
				URL:      fmt.Sprintf("https://site%d.example/p%d", rng.Intn(12), rng.Intn(3)),
				RawScore: rng.Float64(),
			})
		}
		lists[p] = rs
	}
	req := Request{Query: "deterministic ranking", Num: 20}
	want := fuse(lists, req)
	for i := 0; i < 50; i++ {
		if got := fuse(lists, req); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d differs from first run", i)
		}
	}
}

func TestDomainBoostLongestSuffixWins(t *testing.T) {
	cases := []struct {
		host string
		want float64
	}{
		{"docs.github.com", 1.5},  // exact entry beats the github.com suffix
		{"gist.github.com", 1.35}, // falls back to github.com
		{"a.b.stackexchange.com", 1.25},
		{"developer.mozilla.org", 1.6},
		{"docs.unknown.example", 1.2}, // prefix heuristic
		{"unknown.example", 1.0},
	}
	for _, c := range cases {
		for range 25 { // map-iteration order used to make this flaky
			if got := domainBoost(c.host); got != c.want {
				t.Fatalf("domainBoost(%q) = %v, want %v", c.host, got, c.want)
			}
		}
	}
}

func TestWeightsOverlayAndPriorScale(t *testing.T) {
	w := DefaultWeights()
	w.DomainPrior = 0 // prior off: medium.com at rank 1 beats MDN at rank 2
	lists := map[string][]Result{"ddg": {
		{URL: "https://medium.com/x/post"},
		{URL: "https://developer.mozilla.org/en-US/docs/x"},
	}}
	got := Fuse(lists, Request{Query: "q", Num: 5}, w)
	if got[0].URL != "https://medium.com/x/post" {
		t.Fatalf("with the prior off rank must decide: %+v", got)
	}
}

func TestLoadWeights(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/w.json"
	w := DefaultWeights()
	w.Providers["ddg"] = 2.5
	w.BM25Blend = 0.1
	if err := w.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadWeights(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Providers["ddg"] != 2.5 || got.BM25Blend != 0.1 || got.Providers["hn"] != baseProviderWeights["hn"] {
		t.Fatalf("round trip: %+v", got)
	}
	// Partial file overlays the defaults instead of zeroing the rest.
	if err := writeFile(dir+"/p.json", `{"domain_prior": 2}`); err != nil {
		t.Fatal(err)
	}
	p, err := LoadWeights(dir + "/p.json")
	if err != nil || p.DomainPrior != 2 || p.TitleMatch != 1 || p.Providers["so"] != baseProviderWeights["so"] {
		t.Fatalf("partial overlay: %+v %v", p, err)
	}
	if err := writeFile(dir+"/null.json", `{"providers":null}`); err != nil {
		t.Fatal(err)
	}
	n, err := LoadWeights(dir + "/null.json")
	if err != nil || n.Providers == nil || n.Providers["so"] != baseProviderWeights["so"] {
		t.Fatalf("null providers must keep defaults: %+v %v", n, err)
	}
	if err := writeFile(dir+"/bad.json", `{"providers":{"ddg":-1}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWeights(dir + "/bad.json"); err == nil {
		t.Fatal("negative weight must be rejected")
	}
}

func BenchmarkFuse(b *testing.B) {
	lists := map[string][]Result{}
	for _, p := range []string{"ddg", "hn", "so", "wiki", "gh", "index"} {
		var rs []Result
		for i := 0; i < 30; i++ {
			rs = append(rs, Result{Title: "title word", URL: fmt.Sprintf("https://site%d.example/p/%d", i%9, i), RawScore: float64(30 - i)})
		}
		lists[p] = rs
	}
	req := Request{Query: "benchmark query words", Num: 10}
	b.ReportAllocs()
	for b.Loop() {
		fuse(lists, req)
	}
}
