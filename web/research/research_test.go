package research

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/search"
)

func noLLM(context.Context, string, string, bool) (string, error) {
	return "", errors.New("no llm")
}

// peak tracks the maximum concurrency observed.
type peak struct{ cur, max atomic.Int32 }

func (p *peak) enter() {
	c := p.cur.Add(1)
	for {
		m := p.max.Load()
		if c <= m || p.max.CompareAndSwap(m, c) {
			return
		}
	}
}
func (p *peak) leave() { p.cur.Add(-1) }

func hitsFor(prefix string, n int) []search.Result {
	rs := make([]search.Result, n)
	for i := range rs {
		rs[i] = search.Result{Title: fmt.Sprintf("%s%d", prefix, i), URL: fmt.Sprintf("https://%s.example/%d", prefix, i)}
	}
	return rs
}

func okFetch(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
	return &fetch.Document{FinalURL: r.URL, Title: "T " + r.URL, Markdown: "body of " + r.URL}, nil
}

// MaxSources must hold even with many workers racing on the cap (the old
// code read len(rep.Sources) without the lock). Run under -race.
func TestMaxSourcesNeverExceeded(t *testing.T) {
	for range 20 {
		deps := Deps{
			Search: func(context.Context, search.Request) *search.Response {
				return &search.Response{Results: hitsFor("a", 8)}
			},
			Fetch: func(ctx context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
				time.Sleep(time.Millisecond)
				return okFetch(ctx, r)
			},
			Chat: noLLM,
		}
		rep, err := RunWith(context.Background(), "q", Options{MaxSources: 3, FetchConcurrency: 8}, deps, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Sources) > 3 || len(rep.Sources) == 0 {
			t.Fatalf("sources = %d, want 1..3", len(rep.Sources))
		}
	}
}

func TestSourcesKeepRankOrderDespiteFetchLatency(t *testing.T) {
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response {
			return &search.Response{Results: hitsFor("r", 6)}
		},
		Fetch: func(ctx context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
			// Earlier ranks are slower, so completion order is reversed.
			n := int(r.URL[len(r.URL)-1] - '0')
			time.Sleep(time.Duration(6-n) * 4 * time.Millisecond)
			return okFetch(ctx, r)
		},
		Chat: noLLM,
	}
	rep, err := RunWith(context.Background(), "q", Options{MaxSources: 6, FetchConcurrency: 6}, deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range rep.Sources {
		if want := fmt.Sprintf("https://r.example/%d", i); s.URL != want {
			t.Fatalf("source %d = %s, want %s (rank order)", i, s.URL, want)
		}
	}
}

func TestSubQueriesRunInParallelBounded(t *testing.T) {
	var p peak
	var mu sync.Mutex
	var searched []string
	deps := Deps{
		Chat: func(context.Context, string, string, bool) (string, error) {
			return `{"queries":["s1","s2","s3","s4","s5"]}`, nil
		},
		Search: func(_ context.Context, r search.Request) *search.Response {
			p.enter()
			defer p.leave()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			searched = append(searched, r.Query)
			mu.Unlock()
			return &search.Response{Results: hitsFor(r.Query, 2)}
		},
		Fetch: okFetch,
	}
	rep, err := RunWith(context.Background(), "q", Options{SubQueries: 5, SearchConcurrency: 2}, deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(searched) != 6 { // original + 5 sub-queries
		t.Fatalf("searched %v", searched)
	}
	if m := p.max.Load(); m != 2 {
		t.Fatalf("peak search concurrency = %d, want exactly the bound 2", m)
	}
	if len(rep.Queries) != 6 || rep.Queries[0] != "q" {
		t.Fatalf("queries = %v", rep.Queries)
	}
}

func TestSearchDedupIsDeterministicAcrossQueries(t *testing.T) {
	shared := search.Result{URL: "https://shared.example/x", Title: "shared"}
	deps := Deps{
		Chat: func(context.Context, string, string, bool) (string, error) {
			return `{"queries":["b","c"]}`, nil
		},
		Search: func(_ context.Context, r search.Request) *search.Response {
			// Later queries answer first; merge order must still follow query order.
			if r.Query != "q" {
				time.Sleep(5 * time.Millisecond)
			}
			return &search.Response{Results: append([]search.Result{shared}, hitsFor(r.Query, 1)...)}
		},
		Fetch: okFetch,
	}
	for range 10 {
		rep, err := RunWith(context.Background(), "q", Options{MaxSources: 10}, deps, nil)
		if err != nil {
			t.Fatal(err)
		}
		var urls []string
		for _, s := range rep.Sources {
			urls = append(urls, s.URL)
		}
		want := "https://shared.example/x,https://q.example/0,https://b.example/0,https://c.example/0"
		if strings.Join(urls, ",") != want {
			t.Fatalf("urls = %v", urls)
		}
	}
}

func TestFailedFetchesSkippedAndAllFailErrors(t *testing.T) {
	var logs atomic.Int32
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response {
			return &search.Response{Results: hitsFor("f", 4)}
		},
		Fetch: func(ctx context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
			if strings.HasSuffix(r.URL, "/0") || strings.HasSuffix(r.URL, "/1") {
				return nil, errors.New("blocked")
			}
			return okFetch(ctx, r)
		},
		Chat: noLLM,
	}
	rep, err := RunWith(context.Background(), "q", Options{MaxSources: 4}, deps, func(string, ...any) { logs.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Sources) != 2 || logs.Load() != 2 {
		t.Fatalf("sources=%d logs=%d", len(rep.Sources), logs.Load())
	}
	deps.Fetch = func(context.Context, fetch.FetchRequest) (*fetch.Document, error) { return nil, errors.New("down") }
	if _, err := RunWith(context.Background(), "q", Options{}, deps, nil); err == nil {
		t.Fatal("all-fail must error")
	}
}

func TestNoResultsErrors(t *testing.T) {
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response { return &search.Response{} },
		Chat:   noLLM,
	}
	if _, err := RunWith(context.Background(), "q", Options{}, deps, nil); err == nil {
		t.Fatal("no hits must error")
	}
}

func TestSynthesisAndFallback(t *testing.T) {
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response {
			return &search.Response{Results: hitsFor("s", 2)}
		},
		Fetch: okFetch,
		Chat:  noLLM,
	}
	rep, err := RunWith(context.Background(), "q", Options{}, deps, nil)
	if err != nil || !rep.Fallback || !strings.Contains(rep.Report, "[1]") {
		t.Fatalf("fallback report: %+v %v", rep, err)
	}
	deps.Chat = func(_ context.Context, sys, _ string, jsonMode bool) (string, error) {
		if jsonMode {
			return "```json\n{\"queries\":[]}\n```", nil
		}
		return "synthesized [1]", nil
	}
	rep, err = RunWith(context.Background(), "q", Options{}, deps, nil)
	if err != nil || rep.Fallback || rep.Report != "synthesized [1]" {
		t.Fatalf("llm report: %+v %v", rep, err)
	}
}

func TestSchemaSynthesis(t *testing.T) {
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response {
			return &search.Response{Results: hitsFor("s", 1)}
		},
		Fetch: okFetch,
		Chat: func(_ context.Context, sys, _ string, _ bool) (string, error) {
			if strings.Contains(sys, "JSON Schema") {
				return "```json\n{\"answer\":\"x\",\"citations\":[1]}\n```", nil
			}
			return "", errors.New("skip expand")
		},
	}
	rep, err := RunWith(context.Background(), "q", Options{Schema: map[string]any{"type": "object"}}, deps, nil)
	if err != nil || rep.Fallback || !strings.Contains(string(rep.JSON), `"answer"`) {
		t.Fatalf("schema report: %+v %v", rep, err)
	}
}

func TestExcerptTruncationIsRuneSafe(t *testing.T) {
	// 4-byte runes: a naive [:3000] cut lands mid-rune (3000 % 4 != 0 after the prefix).
	body := "x" + strings.Repeat("😀", 2000)
	deps := Deps{
		Search: func(context.Context, search.Request) *search.Response {
			return &search.Response{Results: hitsFor("u", 1)}
		},
		Fetch: func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
			return &fetch.Document{FinalURL: r.URL, Markdown: body}, nil
		},
		Chat: noLLM,
	}
	rep, err := RunWith(context.Background(), "q", Options{}, deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ex := rep.Sources[0].Excerpt; strings.ToValidUTF8(ex, "�") != ex {
		t.Fatal("excerpt contains invalid UTF-8")
	}
}

func BenchmarkRunWith(b *testing.B) {
	deps := Deps{
		Search: func(_ context.Context, r search.Request) *search.Response {
			return &search.Response{Results: hitsFor(r.Query, 8)}
		},
		Fetch: okFetch,
		Chat:  noLLM,
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := RunWith(context.Background(), "q", Options{MaxSources: 6}, deps, nil); err != nil {
			b.Fatal(err)
		}
	}
}
