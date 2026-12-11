package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/docs"
)

// buildTestPack installs a one-lib pack crawled from an offline site.
func buildTestPack(t *testing.T) {
	t.Helper()
	page := func(h, body string) string {
		p := strings.Repeat("This paragraph documents behavior in enough detail to count as article content. ", 3)
		return fmt.Sprintf("<html><head><title>%s</title></head><body><main><article><h1>%s</h1><h2>%s</h2><p>%s%s</p><p>%s</p></article></main></body></html>",
			h, h, h, body, p, p)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/d/":
			fmt.Fprint(w, page("Intro", `Read <a href="/d/routing">routing</a>.`))
		case "/d/routing":
			fmt.Fprint(w, page("Routing", "Use app.get to register a route handler for GET requests."))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)
	_, err := docs.Store{Dir: docs.DefaultDir()}.Build(context.Background(), &docs.Source{
		Lib: "mini", Version: "2.1.0", Ecosystem: docs.NPM, Roots: []string{site.URL + "/d/"},
	}, docs.BuildOptions{RatePerSec: 200, Limit: 10, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDocsToolSearchesInstalledPacks(t *testing.T) {
	testconf.Set(t, docs.Configure, docs.Settings{Dir: t.TempDir()})

	s := testServer("", stubDeps())
	tool := s.reg.byName["webx_docs"]
	if tool == nil || !tool.Default || tool.Output == nil || !tool.Annotations.ReadOnly || tool.Annotations.OpenWorld {
		t.Fatalf("webx_docs must be a default, read-only, closed-world tool with an outputSchema: %+v", tool)
	}

	// Nothing installed: a hint, not an error.
	empty := callTool(t, s, v20250618, "webx_docs", `{"query":"route handler"}`)
	if sc := empty["structuredContent"].(map[string]any); len(sc["results"].([]any)) != 0 || sc["hint"] == "" {
		t.Errorf("empty store: %v", sc)
	}

	buildTestPack(t)
	res := callTool(t, s, v20250618, "webx_docs", `{"query":"register a route handler","lib":"mini","max_tokens":500}`)
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("no structuredContent: %v", res)
	}
	hits := sc["results"].([]any)
	if len(hits) == 0 {
		t.Fatalf("no hits: %v", sc)
	}
	top := hits[0].(map[string]any)
	if top["lib"] != "mini" || top["version"] != "2.1.0" || !strings.HasSuffix(top["url"].(string), "/d/routing") ||
		!strings.Contains(top["text"].(string), "app.get") || top["heading_path"] == "" {
		t.Errorf("top hit = %v", top)
	}
	if sc["est_tokens"].(float64) > 500 {
		t.Errorf("token budget exceeded: %v", sc["est_tokens"])
	}
	content, _ := json.Marshal(res["content"])
	if !strings.Contains(string(content), "mini@2.1.0") {
		t.Errorf("text content should carry lib@version: %s", content)
	}

	if other := callTool(t, s, v20250618, "webx_docs", `{"query":"route","lib":"other"}`); len(other["structuredContent"].(map[string]any)["results"].([]any)) != 0 {
		t.Error("lib filter ignored")
	}
}

func TestDocsToolRequiresQuery(t *testing.T) {
	s := testServer("", stubDeps())
	params := map[string]any{"name": "webx_docs", "arguments": json.RawMessage(`{}`)}
	resp := s.handle(context.Background(), req(1, "tools/call", params), newSession(v20250618, true), nil)
	m := resultMap(t, resp)
	if m["isError"] != true {
		t.Errorf("missing query should be a tool error: %v", m)
	}
}
