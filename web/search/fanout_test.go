package search

import (
	"context"
	"errors"
	"github.com/kasyap1234/webx/internal/testconf"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"
)

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o644) }

// stub is a scriptable Provider.
type stub struct {
	name  string
	delay time.Duration
	res   []Result
	err   error
	calls atomic.Int32
}

func (s *stub) Name() string { return s.name }
func (s *stub) Search(ctx context.Context, _ Request) ([]Result, error) {
	s.calls.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.res, s.err
}

func TestGatherPerProviderDeadline(t *testing.T) {
	fast := &stub{name: "fast", res: []Result{{URL: "https://a.example/"}}}
	slow := &stub{name: "slow", delay: 5 * time.Second}
	start := time.Now()
	g := gather(context.Background(), Request{Query: "q", Num: 5, ProviderTimeout: 80 * time.Millisecond, Timeout: 2 * time.Second},
		[]Provider{fast, slow})
	if time.Since(start) > time.Second {
		t.Fatalf("slow provider held the fan-out for %v", time.Since(start))
	}
	if len(g.lists["fast"]) != 1 {
		t.Fatalf("fast results lost: %+v", g.lists)
	}
	if !strings.Contains(g.errs["slow"], "timeout") {
		t.Fatalf("slow error = %q", g.errs["slow"])
	}
}

// A provider that ignores its context must still not block past the overall
// deadline: the fan-out stops listening and reports it.
func TestGatherOverallDeadlineWithStuckProvider(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stuck := providerFunc{"stuck", func(context.Context, Request) ([]Result, error) {
		<-release
		return nil, nil
	}}
	ok := &stub{name: "ok", res: []Result{{URL: "https://a.example/"}}}
	start := time.Now()
	g := gather(context.Background(), Request{Query: "q", Num: 5, ProviderTimeout: 50 * time.Millisecond, Timeout: 100 * time.Millisecond},
		[]Provider{stuck, ok})
	if time.Since(start) > time.Second {
		t.Fatalf("overall deadline not enforced: %v", time.Since(start))
	}
	if g.errs["stuck"] == "" || len(g.lists["ok"]) != 1 {
		t.Fatalf("errs=%v lists=%v", g.errs, g.lists)
	}
}

type providerFunc struct {
	name string
	fn   func(context.Context, Request) ([]Result, error)
}

func (p providerFunc) Name() string { return p.name }
func (p providerFunc) Search(ctx context.Context, r Request) ([]Result, error) {
	return p.fn(ctx, r)
}

func TestGatherCollectsErrorsAndResults(t *testing.T) {
	g := gather(context.Background(), Request{Query: "q", Num: 5},
		[]Provider{
			&stub{name: "bad", err: errors.New("boom")},
			&stub{name: "good", res: []Result{{URL: "https://a.example/"}}},
			&stub{name: "empty"},
		})
	if g.errs["bad"] != "boom" || len(g.lists["good"]) != 1 {
		t.Fatalf("errs=%v lists=%v", g.errs, g.lists)
	}
	if _, ok := g.lists["empty"]; ok {
		t.Fatal("empty provider must not appear in lists")
	}
	if len(g.ms) != 3 {
		t.Fatalf("latency recorded for %d providers, want 3", len(g.ms))
	}
}

func TestTimeoutsResolution(t *testing.T) {
	p, o := timeouts(Request{})
	if p != defaultProviderTimeout || o != defaultSearchTimeout {
		t.Fatalf("defaults: %v %v", p, o)
	}
	testconf.Update(t, Configure, func(s *Settings) { s.ProviderTimeout = 2500 * time.Millisecond })
	if p, _ := timeouts(Request{}); p != 2500*time.Millisecond {
		t.Fatalf("settings: %v", p)
	}
	if p, _ := timeouts(Request{ProviderTimeout: time.Second}); p != time.Second {
		t.Fatalf("request beats settings: %v", p)
	}
	if p, o := timeouts(Request{ProviderTimeout: time.Minute, Timeout: time.Second}); o < p {
		t.Fatalf("overall %v shorter than per-provider %v", o, p)
	}
}

// A cached fusion must be replayed without touching any provider, even when
// --scrape still has to run over it.
func TestCacheHitWithScrapeSkipsProviders(t *testing.T) {
	s := &stub{name: "cachestub", res: []Result{{URL: "https://a.example/"}}}
	registry["cachestub"] = func() Provider { return s }
	defer delete(registry, "cachestub")

	req := Request{Query: "cache hit scrape skip providers", Providers: []string{"cachestub"}, Num: 5, Scrape: true}
	storeResponse(context.Background(), cacheKey(req), &Response{})
	resp := Search(context.Background(), req)
	if !resp.CacheHit {
		t.Fatal("expected a cache hit")
	}
	if n := s.calls.Load(); n != 0 {
		t.Fatalf("provider queried %d times on a cache hit", n)
	}
}

const ddgHTML = `<div class="results">
 <div class="result"><h2><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fone.example%2F">One</a></h2>
   <a class="result__snippet">snippet one</a></div>
 <div class="result"><h2><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Ftwo.example%2F">Two (no snippet)</a></h2></div>
 <div class="result"><h2><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fthree.example%2F">Three</a></h2>
   <a class="result__snippet">snippet three</a></div>
</div>`

// A result without a snippet must not shift later snippets onto the wrong link.
func TestParseDDGStructuralSnippets(t *testing.T) {
	doc, err := html.Parse(strings.NewReader(ddgHTML))
	if err != nil {
		t.Fatal(err)
	}
	got := parseDDG(doc, "ddg")
	if len(got) != 3 {
		t.Fatalf("results = %+v", got)
	}
	want := []string{"snippet one", "", "snippet three"}
	for i, w := range want {
		if got[i].Snippet != w {
			t.Errorf("result %d snippet = %q, want %q", i, got[i].Snippet, w)
		}
	}
	if got[2].URL != "https://three.example/" {
		t.Errorf("url = %q", got[2].URL)
	}
}

const ddgLite = `<table>
<tr><td><a class="result-link" href="https://one.example/">One</a></td></tr>
<tr><td class="result-snippet">lite one</td></tr>
<tr><td><a class="result-link" href="https://two.example/">Two</a></td></tr>
<tr><td><a class="result-link" href="https://three.example/">Three</a></td></tr>
<tr><td class="result-snippet">lite three</td></tr>
</table>`

func TestParseDDGLiteLayout(t *testing.T) {
	doc, _ := html.Parse(strings.NewReader(ddgLite))
	got := parseDDG(doc, "ddg")
	if len(got) != 3 || got[0].Snippet != "lite one" || got[1].Snippet != "" || got[2].Snippet != "lite three" {
		t.Fatalf("lite pairing wrong: %+v", got)
	}
}

func TestSleepCtxCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, 5*time.Second) || time.Since(start) > time.Second {
		t.Fatal("sleepCtx must return promptly on cancelled ctx")
	}
}
