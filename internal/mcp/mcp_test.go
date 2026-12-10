package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/research"
	"github.com/kasyap1234/webx/web/search"
)

// stubDeps makes every engine offline and deterministic.
func stubDeps() Deps {
	return Deps{
		Search: func(_ context.Context, r search.Request) *search.Response {
			return &search.Response{Query: r.Query, Results: []search.Result{
				{Title: "Go", URL: "https://go.dev", Snippet: "snip", Sources: []string{"ddg"}, Score: 1.5},
			}}
		},
		Fetch: func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
			md := strings.Repeat("lorem ipsum dolor sit amet ", 100)
			d := &fetch.Document{URL: r.URL, FinalURL: r.URL, Title: "T", Markdown: md}
			if r.Fit != "" {
				d.FitMarkdown = "fitted passage about " + r.Fit
			}
			return d, nil
		},
		Crawl: func(_ context.Context, r fetch.CrawlRequest, _ func(string, ...any)) (*fetch.CrawlResult, error) {
			for _, u := range []string{"a", "b", "c"} {
				r.Progress(fetch.CrawlPage{FinalURL: "https://x/" + u})
			}
			return &fetch.CrawlResult{Fetched: 3, Relevant: 1, Pages: []fetch.CrawlPage{
				{FinalURL: "https://x/a", Title: "A", Relevance: 0.9, Relevant: true},
			}}, nil
		},
		Research: func(_ context.Context, q string, _ research.Options, logf func(string, ...any)) (*research.Report, error) {
			if logf != nil {
				logf("expanded")
			}
			return &research.Report{Query: q, Report: "report [1]", Sources: []research.Source{{URL: "https://s", Title: "S"}}}, nil
		},
	}
}

func testServer(tools string, d Deps) *Server {
	return New(Options{Deps: d, Tools: tools, Version: "9.9.9", Warn: io.Discard})
}

func req(id int, method string, params any) *rpcRequest {
	var p json.RawMessage
	if params != nil {
		p, _ = json.Marshal(params)
	}
	return &rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(string(rune('0' + id))), Method: method, Params: p}
}

// call runs one request through a fresh stdio-style session.
func call(t *testing.T, s *Server, r *rpcRequest) *rpcResponse {
	t.Helper()
	resp := s.handle(context.Background(), r, newSession(handshakeFallback, false), nil)
	if resp == nil {
		t.Fatalf("%s: nil response", r.Method)
	}
	return resp
}

func resultMap(t *testing.T, resp *rpcResponse) map[string]any {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	// round-trip through JSON so assertions see wire types
	b, _ := json.Marshal(resp.Result)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ── negotiation ──────────────────────────────────────────────────────────

func TestInitializeNegotiation(t *testing.T) {
	s := testServer("", stubDeps())
	for _, tc := range []struct{ ask, want string }{
		{v20250326, v20250326},
		{v20250618, v20250618},
		{v20251125, v20251125},
		{"1999-01-01", handshakeFallback}, // unknown → newest handshake revision
		{v20260728, handshakeFallback},    // modern has no handshake
		{"", handshakeFallback},
	} {
		m := resultMap(t, call(t, s, req(1, "initialize", map[string]any{"protocolVersion": tc.ask})))
		if m["protocolVersion"] != tc.want {
			t.Errorf("initialize(%q) = %v, want %s", tc.ask, m["protocolVersion"], tc.want)
		}
		info := m["serverInfo"].(map[string]any)
		if info["version"] != "9.9.9" || info["name"] != "webx" {
			t.Errorf("serverInfo = %v", info)
		}
		if m["instructions"] == "" || m["instructions"] == nil {
			t.Error("initialize must carry instructions")
		}
	}
}

func TestServerDiscover(t *testing.T) {
	s := testServer("", stubDeps())
	m := resultMap(t, call(t, s, req(1, "server/discover", nil)))
	vs, _ := m["supportedVersions"].([]any)
	if len(vs) != 4 || vs[0] != v20260728 {
		t.Fatalf("supportedVersions = %v", vs)
	}
	if m["resultType"] != "complete" {
		t.Fatalf("resultType = %v", m["resultType"])
	}
	if _, ok := m["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatal("discover must advertise tools capability")
	}
	if m["ttlMs"] == nil || m["cacheScope"] == nil {
		t.Fatal("discover is a CacheableResult: needs ttlMs + cacheScope")
	}
}

func TestPerRequestMetaVersion(t *testing.T) {
	s := testServer("", stubDeps())
	meta := func(v string) map[string]any {
		return map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": v}}
	}
	// modern: envelope fields present
	m := resultMap(t, call(t, s, req(1, "tools/list", meta(v20260728))))
	if m["resultType"] != "complete" || m["ttlMs"] == nil {
		t.Fatalf("modern tools/list missing envelope: %v", m)
	}
	if m["_meta"].(map[string]any)[metaServerInfoKey] == nil {
		t.Fatal("modern result must carry serverInfo in _meta")
	}
	// legacy: no envelope
	m = resultMap(t, call(t, s, req(1, "tools/list", meta(v20250326))))
	if _, has := m["resultType"]; has {
		t.Fatal("legacy result must not carry resultType")
	}
	// unsupported → -32022 with supported list
	resp := call(t, s, req(1, "tools/list", meta("1900-01-01")))
	if resp.Error == nil || resp.Error.Code != codeUnsupportedVersion {
		t.Fatalf("want -32022, got %+v", resp.Error)
	}
	data := resp.Error.Data.(map[string]any)
	if data["requested"] != "1900-01-01" || len(data["supported"].([]string)) != 4 {
		t.Fatalf("error data = %v", data)
	}
}

func TestToolsListShapePerVersion(t *testing.T) {
	s := testServer("", stubDeps())
	list := func(v string) []any {
		resp := s.handle(context.Background(), req(1, "tools/list", nil), newSession(v, true), nil)
		return resultMap(t, resp)["tools"].([]any)
	}
	old := list(v20250326)[0].(map[string]any)
	if _, has := old["outputSchema"]; has {
		t.Error("2025-03-26 predates outputSchema")
	}
	if _, has := old["title"]; has {
		t.Error("2025-03-26 predates title")
	}
	if old["annotations"] == nil {
		t.Error("2025-03-26 has annotations")
	}
	cur := list(v20251125)[0].(map[string]any)
	if cur["title"] == nil || cur["outputSchema"] == nil {
		t.Errorf("2025-11-25 tool missing title/outputSchema: %v", cur)
	}
	ann := cur["annotations"].(map[string]any)
	for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
		if _, ok := ann[k]; !ok {
			t.Errorf("annotation %s must always be sent", k)
		}
	}
}

// ── tool surface ─────────────────────────────────────────────────────────

func toolNames(s *Server) []string {
	var n []string
	for _, t := range s.reg.list {
		n = append(n, t.Name)
	}
	return n
}

func TestToolSelection(t *testing.T) {
	def := toolNames(testServer("", stubDeps()))
	want := []string{"webx_search", "webx_read", "webx_crawl", "webx_extract", "webx_research", "webx_query", "webx_docs"}
	if strings.Join(sorted(def), ",") != strings.Join(sorted(want), ",") {
		t.Fatalf("default tools = %v", def)
	}
	if all := toolNames(testServer("all", stubDeps())); len(all) != 19 {
		t.Fatalf("all = %d tools: %v", len(all), all)
	}
	got := toolNames(testServer("scrape, webx_batch,default", stubDeps()))
	has := map[string]bool{}
	for _, n := range got {
		has[n] = true
	}
	if !has["webx_scrape"] || !has["webx_batch"] || !has["webx_read"] || has["webx_wayback"] {
		t.Fatalf("comma list = %v", got)
	}
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestEveryToolIsWellFormed(t *testing.T) {
	for _, tl := range testServer("all", stubDeps()).reg.list {
		if tl.Title == "" || !strings.HasPrefix(tl.Description, "Use ") || tl.Input["type"] != "object" {
			t.Errorf("%s: title/description/schema malformed", tl.Name)
		}
		if tl.Default && tl.Output == nil {
			t.Errorf("default tool %s needs an outputSchema", tl.Name)
		}
	}
}

func callTool(t *testing.T, s *Server, ver, name, args string) map[string]any {
	t.Helper()
	params := map[string]any{"name": name, "arguments": json.RawMessage(args)}
	resp := s.handle(context.Background(), req(1, "tools/call", params), newSession(ver, true), nil)
	return resultMap(t, resp)
}

func TestUnknownToolIsInvalidParams(t *testing.T) {
	s := testServer("", stubDeps())
	resp := call(t, s, req(1, "tools/call", map[string]any{"name": "webx_nope"}))
	if resp.Error == nil || resp.Error.Code != codeInvalidParams {
		t.Fatalf("want -32602, got %+v", resp)
	}
	// a legacy tool that exists but is not enabled is equally unknown
	resp = call(t, s, req(1, "tools/call", map[string]any{"name": "webx_scrape", "arguments": map[string]any{"url": "x"}}))
	if resp.Error == nil || resp.Error.Code != codeInvalidParams {
		t.Fatalf("disabled tool: %+v", resp)
	}
}

func TestBadToolCallParams(t *testing.T) {
	s := testServer("", stubDeps())
	r := req(1, "tools/call", nil)
	r.Params = json.RawMessage(`{bad`)
	if resp := call(t, s, r); resp.Error == nil || resp.Error.Code != codeInvalidParams {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestMissingArgumentIsToolError(t *testing.T) {
	m := callTool(t, testServer("", stubDeps()), v20251125, "webx_search", `{}`)
	if m["isError"] != true {
		t.Fatal("missing query must be a tool-level error the model can fix")
	}
}

func TestSearchToolExecution(t *testing.T) {
	m := callTool(t, testServer("", stubDeps()), v20251125, "webx_search", `{"query":"go"}`)
	text := m["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "https://go.dev") {
		t.Fatalf("text = %q", text)
	}
	sc := m["structuredContent"].(map[string]any)
	hits := sc["results"].([]any)
	if sc["query"] != "go" || hits[0].(map[string]any)["url"] != "https://go.dev" {
		t.Fatalf("structuredContent = %v", sc)
	}
}

func TestStructuredContentOnlyFrom20250618(t *testing.T) {
	m := callTool(t, testServer("", stubDeps()), v20250326, "webx_search", `{"query":"go"}`)
	if _, has := m["structuredContent"]; has {
		t.Fatal("2025-03-26 has no structuredContent")
	}
	if m["content"] == nil {
		t.Fatal("text content must always be present")
	}
}

const readPage = "# Docs\n\n## Routing\n\nRoutes map URLs to handlers. Use the routing table to register one.\n\n" +
	"## Deploy\n\nDeploy with the CLI. It uploads the build and swaps traffic.\n\n" +
	"```sh\ndeploy --prod\n```\n"

func readDeps() Deps {
	d := stubDeps()
	d.Fetch = func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
		return &fetch.Document{URL: r.URL, FinalURL: r.URL, Title: "T", Markdown: readPage}, nil
	}
	return d
}

func TestReadToolQueryReturnsHighlights(t *testing.T) {
	m := callTool(t, testServer("", readDeps()), v20251125, "webx_read", `{"url":"https://x.dev","query":"routing table"}`)
	sc := m["structuredContent"].(map[string]any)
	hs, _ := sc["highlights"].([]any)
	if sc["query_fit"] != true || len(hs) == 0 || !strings.Contains(sc["text"].(string), "routing table") {
		t.Fatalf("query-focused read = %v", sc)
	}
	if hs[0].(map[string]any)["heading_path"] != "Docs > Routing" {
		t.Fatalf("heading path missing: %v", hs[0])
	}
	if sc["tokens_saved"].(float64) <= 0 || sc["tokens_full"].(float64) <= sc["tokens_returned"].(float64) {
		t.Fatalf("token accounting missing: %v", sc)
	}
	if _, has := sc["answer"]; has {
		t.Fatal("a plain query must not carry an answer field")
	}
}

func TestReadToolQuestionWithoutLLM(t *testing.T) {
	for _, k := range []string{"WEBX_LLM_BASE", "WEBX_LLM_MODEL", "WEBX_LLM_KEY"} {
		t.Setenv(k, "")
	}
	m := callTool(t, testServer("", readDeps()), v20251125, "webx_read", `{"url":"https://x.dev","question":"how do I deploy?"}`)
	sc := m["structuredContent"].(map[string]any)
	if v, has := sc["answer"]; !has || v != nil {
		t.Fatalf("answer must be an explicit null: %v", sc)
	}
	if hs, _ := sc["highlights"].([]any); len(hs) == 0 || !strings.Contains(sc["text"].(string), "no LLM configured") {
		t.Fatalf("question without LLM must still return passages: %v", sc)
	}
}

func TestReadToolBudgetAndFullRead(t *testing.T) {
	s := testServer("", stubDeps())
	m := callTool(t, s, v20251125, "webx_read", `{"url":"https://x.dev","max_tokens":50}`)
	sc := m["structuredContent"].(map[string]any)
	if sc["truncated"] != true || len(sc["text"].(string)) > 200 || sc["tokens_saved"].(float64) <= 0 {
		t.Fatalf("max_tokens not honoured: %v", sc)
	}
	big := strings.Repeat("Routing sends each request to a handler. ", 400)
	d := stubDeps()
	d.Fetch = func(context.Context, fetch.FetchRequest) (*fetch.Document, error) {
		return &fetch.Document{FinalURL: "https://x.dev", Markdown: big}, nil
	}
	m = callTool(t, testServer("", d), v20251125, "webx_read", `{"url":"https://x.dev","query":"routing","max_tokens":60}`)
	sc = m["structuredContent"].(map[string]any)
	if sc["tokens_returned"].(float64) > 60 {
		t.Fatalf("highlight budget exceeded: %v", sc["tokens_returned"])
	}
}

func TestTruncateKeepsRunesIntact(t *testing.T) {
	got, cut := truncate("ééééé", 5) // 2 bytes each
	if !cut || got != "éé" {
		t.Fatalf("got %q cut=%v", got, cut)
	}
}

func TestCrawlAndResearchStructured(t *testing.T) {
	s := testServer("", stubDeps())
	m := callTool(t, s, v20251125, "webx_crawl", `{"url":"https://x","goal":"api"}`)
	if m["structuredContent"].(map[string]any)["fetched"].(float64) != 3 {
		t.Fatalf("crawl = %v", m)
	}
	m = callTool(t, s, v20251125, "webx_research", `{"query":"q"}`)
	if m["structuredContent"].(map[string]any)["report"] != "report [1]" {
		t.Fatalf("research = %v", m)
	}
}

func TestToolPanicBecomesError(t *testing.T) {
	d := stubDeps()
	d.Fetch = func(context.Context, fetch.FetchRequest) (*fetch.Document, error) { panic("rod exploded") }
	m := callTool(t, testServer("", d), v20251125, "webx_read", `{"url":"https://x"}`)
	if m["isError"] != true {
		t.Fatalf("panic must surface as isError, got %v", m)
	}
}

func TestToolErrorCarriesCode(t *testing.T) {
	d := stubDeps()
	d.Fetch = func(context.Context, fetch.FetchRequest) (*fetch.Document, error) {
		return nil, &fetch.FetchError{Code: fetch.CodeBlockedByPolicy, Message: "blocked"}
	}
	m := callTool(t, testServer("", d), v20251125, "webx_read", `{"url":"http://169.254.169.254"}`)
	text := m["content"].([]any)[0].(map[string]any)["text"].(string)
	if m["isError"] != true || !strings.Contains(text, "blocked_by_policy") {
		t.Fatalf("text = %q", text)
	}
}

func TestMethodNotFoundAndNotifications(t *testing.T) {
	s := testServer("", stubDeps())
	if resp := call(t, s, req(1, "bogus/method", nil)); resp.Error == nil || resp.Error.Code != codeMethodNotFound {
		t.Fatalf("resp = %+v", resp)
	}
	n := &rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"}
	if resp := s.handle(context.Background(), n, newSession(v20251125, false), nil); resp != nil {
		t.Fatalf("notification produced %+v", resp)
	}
}

// ── stdio: concurrency, cancellation, progress ───────────────────────────

// stdioHarness drives Serve over pipes and collects decoded messages.
type stdioHarness struct {
	in   io.WriteCloser
	msgs chan map[string]any
	done chan struct{}
}

func startStdio(t *testing.T, s *Server) *stdioHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &stdioHarness{in: inW, msgs: make(chan map[string]any, 64), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		_ = s.Serve(context.Background(), inR, outW)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				h.msgs <- m
			}
		}
		close(h.msgs)
	}()
	t.Cleanup(func() { inW.Close() })
	return h
}

func (h *stdioHarness) send(line string) { io.WriteString(h.in, line+"\n") }

func (h *stdioHarness) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m, ok := <-h.msgs:
		if !ok {
			t.Fatal("stdout closed")
		}
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a message")
		return nil
	}
}

func TestStdioRequestsRunConcurrently(t *testing.T) {
	release := make(chan struct{})
	d := stubDeps()
	d.Search = func(ctx context.Context, r search.Request) *search.Response {
		<-release
		return &search.Response{Query: r.Query}
	}
	h := startStdio(t, testServer("", d))
	h.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"webx_search","arguments":{"query":"slow"}}}`)
	h.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	// the ping must answer while the search is still blocked
	if m := h.next(t); m["id"].(float64) != 2 {
		t.Fatalf("expected ping (id 2) first, got %v", m)
	}
	close(release)
	if m := h.next(t); m["id"].(float64) != 1 {
		t.Fatalf("expected search (id 1), got %v", m)
	}
}

func TestStdioCancellation(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	d := stubDeps()
	d.Search = func(ctx context.Context, r search.Request) *search.Response {
		close(started)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return &search.Response{Query: r.Query}
	}
	h := startStdio(t, testServer("", d))
	h.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"webx_search","arguments":{"query":"x"}}}`)
	<-started
	h.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5,"reason":"user"}}`)
	select {
	case err := <-cancelled:
		if err != context.Canceled {
			t.Fatalf("ctx err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tool context was not cancelled")
	}
	// A cancelled request gets no response; the next message must be the ping's.
	h.send(`{"jsonrpc":"2.0","id":6,"method":"ping"}`)
	if m := h.next(t); m["id"].(float64) != 6 {
		t.Fatalf("cancelled request answered anyway: %v", m)
	}
}

func TestStdioProgressNotifications(t *testing.T) {
	h := startStdio(t, testServer("", stubDeps()))
	h.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"webx_crawl",` +
		`"arguments":{"url":"https://x","limit":10},"_meta":{"progressToken":"tok-1"}}}`)
	var progress []float64
	for {
		m := h.next(t)
		if m["method"] == "notifications/progress" {
			p := m["params"].(map[string]any)
			if p["progressToken"] != "tok-1" {
				t.Fatalf("token = %v", p["progressToken"])
			}
			progress = append(progress, p["progress"].(float64))
			continue
		}
		if m["id"].(float64) != 9 {
			t.Fatalf("unexpected %v", m)
		}
		break
	}
	if len(progress) != 3 || progress[0] >= progress[1] || progress[1] >= progress[2] {
		t.Fatalf("progress must be 3 strictly increasing steps, got %v", progress)
	}
}

func TestStdioNoProgressWithoutToken(t *testing.T) {
	h := startStdio(t, testServer("", stubDeps()))
	h.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"webx_crawl","arguments":{"url":"https://x"}}}`)
	if m := h.next(t); m["method"] != nil {
		t.Fatalf("unsolicited notification %v", m)
	}
}

func TestStdioHandshakeThenStructured(t *testing.T) {
	h := startStdio(t, testServer("", stubDeps()))
	h.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	h.next(t)
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"webx_search","arguments":{"query":"x"}}}`)
	res := h.next(t)["result"].(map[string]any)
	if _, has := res["structuredContent"]; has {
		t.Fatal("session negotiated 2025-03-26: no structuredContent")
	}
}

func TestStdioParseErrorAndBatchRules(t *testing.T) {
	h := startStdio(t, testServer("", stubDeps()))
	h.send(`{not json`)
	// non-'{' garbage path is also handled
	if m := h.next(t); m["error"].(map[string]any)["code"].(float64) != codeParse {
		t.Fatalf("parse error = %v", m)
	}
	// default stdio session is >= 2025-06-18 → batches rejected
	h.send(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if m := h.next(t); m["error"].(map[string]any)["code"].(float64) != codeInvalidRequest {
		t.Fatalf("batch = %v", m)
	}
}

// ── HTTP transport ───────────────────────────────────────────────────────

func httpServer(t *testing.T, origins ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(New(Options{Deps: stubDeps(), Origins: origins, Version: "9.9.9", Warn: io.Discard}).HTTPHandler())
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, url, body string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	r, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

const pingBody = `{"jsonrpc":"2.0","id":7,"method":"ping"}`

func TestHTTPOriginValidation(t *testing.T) {
	srv := httpServer(t, "https://app.example.com")
	for origin, want := range map[string]int{
		"":                          200, // non-browser client
		"http://localhost:3000":     200,
		"http://127.0.0.1:8080":     200,
		"http://[::1]:9":            200,
		"https://app.example.com":   200, // configured
		"https://evil.example":      403,
		"http://localhost.evil.com": 403,
		"null":                      403,
	} {
		hdr := map[string]string{}
		if origin != "" {
			hdr["Origin"] = origin
		}
		if resp, _ := post(t, srv.URL, pingBody, hdr); resp.StatusCode != want {
			t.Errorf("Origin %q → %d, want %d", origin, resp.StatusCode, want)
		}
	}
}

func TestHTTPOriginEnv(t *testing.T) {
	t.Setenv("WEBX_CORS_ORIGINS", "https://a.example, https://b.example")
	t.Setenv("WEBX_MCP_ORIGINS", "https://c.example")
	s := NewFromEnv()
	for o, want := range map[string]bool{"https://a.example": true, "https://b.example": true, "https://c.example": true, "https://d.example": false} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Origin", o)
		if got := s.origins.allows(r); got != want {
			t.Errorf("%s allowed=%v want %v", o, got, want)
		}
	}
}

func TestHTTPContentTypeAndAccept(t *testing.T) {
	srv := httpServer(t)
	if resp, _ := post(t, srv.URL, pingBody, map[string]string{"Content-Type": "application/json; charset=utf-8"}); resp.StatusCode != 200 {
		t.Fatalf("charset content-type → %d", resp.StatusCode)
	}
	if resp, _ := post(t, srv.URL, pingBody, map[string]string{"Content-Type": "text/plain"}); resp.StatusCode != 415 {
		t.Fatalf("text/plain → %d", resp.StatusCode)
	}
	if resp, _ := post(t, srv.URL, pingBody, map[string]string{"Accept": "application/json, text/event-stream"}); resp.StatusCode != 200 {
		t.Fatalf("spec Accept → %d", resp.StatusCode)
	}
	if resp, _ := post(t, srv.URL, pingBody, map[string]string{"Accept": "text/html"}); resp.StatusCode != 406 {
		t.Fatalf("bad Accept → %d", resp.StatusCode)
	}
}

func TestHTTPVersionHeader(t *testing.T) {
	srv := httpServer(t)
	resp, body := post(t, srv.URL, pingBody, map[string]string{"MCP-Protocol-Version": "1999-01-01"})
	if resp.StatusCode != 400 || !strings.Contains(string(body), "-32022") {
		t.Fatalf("bad version → %d %s", resp.StatusCode, body)
	}
	// header vs _meta disagreement
	body2 := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	resp, b := post(t, srv.URL, body2, map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	if resp.StatusCode != 400 || !strings.Contains(string(b), "-32020") {
		t.Fatalf("mismatch → %d %s", resp.StatusCode, b)
	}
	// modern request works end to end
	resp, b = post(t, srv.URL, body2, map[string]string{"MCP-Protocol-Version": "2026-07-28"})
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"resultType":"complete"`) {
		t.Fatalf("modern → %d %s", resp.StatusCode, b)
	}
}

func TestHTTPBatchRules(t *testing.T) {
	srv := httpServer(t)
	batch := `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`
	// >= 2025-06-18: rejected
	resp, _ := post(t, srv.URL, batch, map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	if resp.StatusCode != 400 {
		t.Fatalf("batch on 2025-06-18 → %d", resp.StatusCode)
	}
	// 2025-03-26 (no header): still legal
	resp, b := post(t, srv.URL, batch, nil)
	var out []rpcResponse
	if resp.StatusCode != 200 || json.Unmarshal(b, &out) != nil || len(out) != 2 {
		t.Fatalf("legacy batch → %d %s", resp.StatusCode, b)
	}
}

func TestHTTPMethods(t *testing.T) {
	srv := httpServer(t)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET must be 405 (no heartbeat stream), got %d", resp.StatusCode)
	}
	r, _ := http.NewRequest(http.MethodDelete, srv.URL, nil)
	resp, _ = http.DefaultClient.Do(r)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE → %d", resp.StatusCode)
	}
}

func TestHTTPNotificationAndParseError(t *testing.T) {
	srv := httpServer(t)
	if resp, _ := post(t, srv.URL, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification → %d", resp.StatusCode)
	}
	if resp, _ := post(t, srv.URL, `{not json`, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("parse error → %d", resp.StatusCode)
	}
}

func TestHTTPToolCallStructured(t *testing.T) {
	srv := httpServer(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"webx_search","arguments":{"query":"go"}}}`
	_, b := post(t, srv.URL, body, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	if !strings.Contains(string(b), "structuredContent") {
		t.Fatalf("body = %s", b)
	}
}

func TestHTTPProgressOverSSE(t *testing.T) {
	srv := httpServer(t)
	body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"webx_crawl",` +
		`"arguments":{"url":"https://x"},"_meta":{"progressToken":7}}}`
	resp, b := post(t, srv.URL, body, map[string]string{
		"Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-11-25"})
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	if n := strings.Count(string(b), "notifications/progress"); n != 3 {
		t.Fatalf("want 3 progress events, got %d in %s", n, b)
	}
	if !strings.Contains(string(b), `"id":3`) {
		t.Fatalf("final response missing: %s", b)
	}
	// without text/event-stream in Accept the client gets plain JSON
	resp, _ = post(t, srv.URL, body, map[string]string{"Accept": "application/json"})
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("plain client got %q", ct)
	}
}

// ── misc ─────────────────────────────────────────────────────────────────

func TestStreamableHandlerDefaultsAreSafe(t *testing.T) {
	// serve.go mounts this; it must construct without env and enforce Origin.
	h := StreamableHandler()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(pingBody))
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("default handler Origin → %d", w.Code)
	}
}

func TestProgressMonotonicUnderConcurrency(t *testing.T) {
	var mu sync.Mutex
	var seen []float64
	p := &Progress{send: func(pr, _ float64, _ string) { mu.Lock(); seen = append(seen, pr); mu.Unlock() }}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() { defer wg.Done(); p.Report(10, "") }()
	}
	wg.Wait()
	if len(seen) != 50 || seen[49] != 50 {
		t.Fatalf("seen %d, last %v", len(seen), seen[len(seen)-1])
	}
}
