package serve

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/search"
)

func TestRunStopsCleanlyOnCancel(t *testing.T) {
	st := mustStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(st, Options{}).Run(ctx, "127.0.0.1:0", 1) }()
	time.Sleep(100 * time.Millisecond) // let the listener and workers start
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// Defense in depth: whatever route built the request, the policy reaches the
// fetcher (dialer, redirects) and the search layer (its own page fetches).
func TestOutboundCallsCarryThePolicy(t *testing.T) {
	var fetched, searched []bool
	stubFetch(t, func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
		fetched = append(fetched, r.Policy != nil)
		return &fetch.Document{URL: r.URL, FinalURL: r.URL, Markdown: "ok"}, nil
	})
	stubSearch(t, func(_ context.Context, r search.Request) *search.Response {
		searched = append(searched, r.Policy != nil)
		return &search.Response{}
	})
	h := newServer(t, nil).Handler()
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/scrape", `{"url":"http://8.8.8.8/"}`},
		{"POST", "/v2/scrape", `{"url":"http://8.8.8.8/"}`},
		{"GET", "/r/http:/8.8.8.8/", ""},
		{"POST", "/extract", `{"url":"http://8.8.8.8/"}`},
		{"POST", "/search", `{"query":"q","scrape":true}`},
		{"POST", "/v2/search", `{"query":"q"}`},
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
	}
	if len(fetched) < 4 || len(searched) < 2 {
		t.Fatalf("stubs saw %d fetches, %d searches", len(fetched), len(searched))
	}
	for i, ok := range append(fetched, searched...) {
		if !ok {
			t.Errorf("outbound call %d had no policy", i)
		}
	}
}
