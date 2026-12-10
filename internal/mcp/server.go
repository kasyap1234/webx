package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/netguard"
)

// Version is the build version reported in serverInfo. cmd/webx stamps it at
// startup from its -X main.version value.
var Version = "dev"

const instructions = `webx gives you the live web as clean, token-efficient text.
- For questions about a library or API this project depends on, call webx_docs first: it searches version-matched docs packs offline.
- webx_search finds pages when you don't know the URL; webx_read reads one URL (pass query to get only the relevant passages).
- webx_crawl hunts through one site toward a goal; webx_research answers multi-source questions with citations.
- webx_extract pulls structured JSON out of a page; webx_query searches the local docs index (fast, offline).
Prefer webx_read with a query over reading whole pages. Tool errors are returned with isError and a message you can act on.`

// Options configures a Server. The zero value is usable: real engines, the
// default tool set, loopback-only origins.
type Options struct {
	Deps    Deps   // nil funcs fall back to the real engines
	Tools   string // WEBX_MCP_TOOLS spec: ""|default, all, or a comma list
	Version string // serverInfo.version; defaults to the package Version
	Origins []string
	// MaxConcurrent bounds simultaneously executing tool calls (default 32).
	MaxConcurrent int
	Warn          io.Writer // misconfiguration warnings; default os.Stderr
	// Policy guards every outbound fetch/crawl/search/research request made
	// by the default engines. nil (stdio) = unguarded.
	Policy *netguard.Policy
	// IndexFor names the local index file a request's searches read, keyed
	// by the request context (per-tenant corpora). nil/"" = default index.
	IndexFor func(context.Context) string
}

// Server is an MCP server instance. It is safe for concurrent use and holds
// no per-client state: stdio sessions and HTTP requests each carry their own.
type Server struct {
	info    serverInfo
	reg     *registry
	sem     chan struct{}
	origins originPolicy
}

type serverInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

// New builds a Server from opts.
func New(o Options) *Server {
	d := o.Deps.withDefaults(DefaultDepsWith(o.Policy, o.IndexFor))
	picked, unknown := selectTools(allTools(d), o.Tools)
	if len(unknown) > 0 {
		w := o.Warn
		if w == nil {
			w = os.Stderr
		}
		fmt.Fprintf(w, "webx mcp: ignoring unknown tools in WEBX_MCP_TOOLS: %s\n", strings.Join(unknown, ", "))
	}
	if o.Version == "" {
		o.Version = Version
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = 32
	}
	return &Server{
		info:    serverInfo{Name: "webx", Title: "webx — web toolkit for AI agents", Version: o.Version},
		reg:     newRegistry(picked),
		sem:     make(chan struct{}, o.MaxConcurrent),
		origins: newOriginPolicy(o.Origins),
	}
}

func (d Deps) withDefaults(def Deps) Deps {
	if d.Search == nil {
		d.Search = def.Search
	}
	if d.Fetch == nil {
		d.Fetch = def.Fetch
	}
	if d.Crawl == nil {
		d.Crawl = def.Crawl
	}
	if d.Extract == nil {
		d.Extract = def.Extract
	}
	if d.Research == nil {
		d.Research = def.Research
	}
	if d.Verify == nil {
		d.Verify = def.Verify
	}
	return d
}

// ── sessions ─────────────────────────────────────────────────────────────

// notifier delivers a server→client notification on the channel of the
// request being served (stdio stream, or the request's SSE response).
type notifier func(method string, params any)

// session is the protocol state of one connection. On stdio it lives for the
// process and tracks the negotiated version plus in-flight requests (for
// notifications/cancelled); on HTTP it is built per request from headers.
type session struct {
	mu       sync.Mutex
	version  string
	fixed    bool // version came from a transport header; initialize can't change it
	inflight map[string]*inflightReq
}

type inflightReq struct {
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

func newSession(version string, fixed bool) *session {
	return &session{version: version, fixed: fixed, inflight: map[string]*inflightReq{}}
}

func (ss *session) current() string {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.version
}

func (ss *session) negotiated(v string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if !ss.fixed {
		ss.version = v
	}
}

// begin registers a request so a later notifications/cancelled can find it.
// ok is false when a request with the same id is already in flight: ids
// must be unique per session, and sharing one would let either request's
// cancel or completion hit the other.
func (ss *session) begin(parent context.Context, id json.RawMessage) (ctx context.Context, inf *inflightReq, done func(), ok bool) {
	key := string(bytes.TrimSpace(id))
	ss.mu.Lock()
	if _, dup := ss.inflight[key]; dup {
		ss.mu.Unlock()
		return nil, nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	inf = &inflightReq{cancel: cancel}
	ss.inflight[key] = inf
	ss.mu.Unlock()
	return ctx, inf, func() {
		ss.mu.Lock()
		delete(ss.inflight, key)
		ss.mu.Unlock()
		cancel()
	}, true
}

// notification handles a client→server notification. Only cancellation has
// an effect: the request's context is cancelled and its response suppressed.
func (ss *session) notification(req *rpcRequest) {
	if req.Method != "notifications/cancelled" {
		return
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(req.Params, &p) != nil || len(p.RequestID) == 0 {
		return
	}
	ss.mu.Lock()
	inf := ss.inflight[string(bytes.TrimSpace(p.RequestID))]
	ss.mu.Unlock()
	if inf != nil {
		inf.cancelled.Store(true)
		inf.cancel()
	}
}

// resolve determines the protocol version a request is served under:
// a per-request _meta version (2026-07-28) wins, otherwise the session's.
func (ss *session) resolve(req *rpcRequest) (string, *rpcResponse) {
	if v := parseMeta(req.Params).Meta.ProtocolVersion; v != "" {
		if !isSupported(v) {
			return "", unsupportedVersionErr(req.ID, v)
		}
		return v, nil
	}
	return ss.current(), nil
}

// ── dispatch ─────────────────────────────────────────────────────────────

// handle serves one JSON-RPC request. Notifications (no id) return nil.
func (s *Server) handle(ctx context.Context, req *rpcRequest, ss *session, notify notifier) *rpcResponse {
	if req.ID == nil {
		ss.notification(req)
		return nil
	}
	if req.Method == "initialize" {
		return s.initialize(req, ss)
	}
	ver, rerr := ss.resolve(req)
	if rerr != nil {
		return rerr
	}
	ok := func(result map[string]any) *rpcResponse {
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: s.decorate(result, ver)}
	}
	switch req.Method {
	case "server/discover": // modern-era RPC: always answered with the modern envelope
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: s.decorate(map[string]any{
			"supportedVersions": supportedVersions,
			"capabilities":      s.capabilities(),
			"serverInfo":        s.info,
			"instructions":      instructions,
			"ttlMs":             3_600_000,
			"cacheScope":        "public",
		}, v20260728)}
	case "ping":
		return ok(map[string]any{})
	case "tools/list":
		res := map[string]any{"tools": s.reg.wire(ver)}
		if isModern(ver) {
			res["ttlMs"], res["cacheScope"] = 3_600_000, "public"
		}
		return ok(res)
	case "tools/call":
		return s.toolsCall(ctx, req, ver, notify, ok)
	}
	return errResp(req.ID, codeMethodNotFound, "method not found: "+req.Method, nil)
}

func (s *Server) capabilities() map[string]any {
	return map[string]any{"tools": map[string]any{"listChanged": false}}
}

func (s *Server) initialize(req *rpcRequest, ss *session) *rpcResponse {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &p)
	// Echo any handshake-era version we implement, otherwise offer our newest
	// one. (2026-07-28 has no handshake, so asking for it here means the
	// client is confused; the fallback tells it what initialize speaks.)
	negotiated := handshakeFallback
	if isSupported(p.ProtocolVersion) && !isModern(p.ProtocolVersion) {
		negotiated = p.ProtocolVersion
	}
	ss.negotiated(negotiated)
	return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
		"protocolVersion": negotiated,
		"capabilities":    s.capabilities(),
		"serverInfo":      s.info,
		"instructions":    instructions,
	}}
}

// decorate adds the 2026-07-28 result envelope: resultType and the server
// identity in _meta. Earlier revisions get the result untouched.
func (s *Server) decorate(result map[string]any, ver string) map[string]any {
	if !isModern(ver) {
		return result
	}
	result["resultType"] = "complete"
	meta, _ := result["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[metaServerInfoKey] = s.info
	result["_meta"] = meta
	return result
}

func (s *Server) toolsCall(ctx context.Context, req *rpcRequest, ver string, notify notifier,
	ok func(map[string]any) *rpcResponse) *rpcResponse {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		return errResp(req.ID, codeInvalidParams, "invalid tools/call params", nil)
	}
	tool, found := s.reg.byName[p.Name]
	if !found {
		return errResp(req.ID, codeInvalidParams, fmt.Sprintf("unknown tool: %s", p.Name), nil)
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return errResp(req.ID, codeInvalidRequest, "request cancelled", nil)
	}
	call := &Call{Args: p.Arguments, Progress: newProgress(parseMeta(req.Params).Meta.ProgressToken, notify)}
	return ok(runTool(ctx, tool, call, ver))
}

func newProgress(token json.RawMessage, notify notifier) *Progress {
	if len(token) == 0 || notify == nil {
		return nil
	}
	return &Progress{send: func(progress, total float64, message string) {
		params := map[string]any{"progressToken": token, "progress": progress}
		if total > 0 {
			params["total"] = total
		}
		if message != "" {
			params["message"] = message
		}
		notify("notifications/progress", params)
	}}
}

// runTool executes a tool and shapes the MCP CallToolResult. Handler panics
// (e.g. from the browser driver) become tool errors instead of killing the
// server.
func runTool(ctx context.Context, t *Tool, c *Call, ver string) (out map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			out = toolError(fmt.Errorf("internal error: %v", r))
		}
	}()
	res, err := t.Run(ctx, c)
	if err != nil {
		return toolError(err)
	}
	out = map[string]any{"content": []map[string]any{{"type": "text", "text": res.Text}}}
	if res.Structured != nil && atLeast(ver, v20250618) {
		out["structuredContent"] = res.Structured
	}
	return out
}

func toolError(err error) map[string]any {
	msg := "webx error: " + err.Error()
	if code := fetch.ErrorCode(err); code != "" {
		msg = fmt.Sprintf("webx error [%s]: %s", code, err.Error())
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
}

// handleRaw serves one transport payload: a single request or a batch.
// It returns nil (nothing to send), an *rpcResponse, or []*rpcResponse.
func (s *Server) handleRaw(ctx context.Context, raw []byte, ss *session, notify notifier) any {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		if atLeast(ss.current(), v20250618) {
			return errResp(nil, codeInvalidRequest, "JSON-RPC batching is not supported by this protocol version", nil)
		}
		var reqs []rpcRequest
		if json.Unmarshal(raw, &reqs) != nil {
			return errResp(nil, codeParse, "parse error", nil)
		}
		if len(reqs) == 0 {
			return errResp(nil, codeInvalidRequest, "empty batch", nil)
		}
		var resps []*rpcResponse
		for i := range reqs {
			if r := s.handle(ctx, &reqs[i], ss, notify); r != nil {
				resps = append(resps, r)
			}
		}
		if resps == nil {
			return nil
		}
		return resps
	}
	var req rpcRequest
	if json.Unmarshal(raw, &req) != nil {
		return errResp(nil, codeParse, "parse error", nil)
	}
	if r := s.handle(ctx, &req, ss, notify); r != nil {
		return r
	}
	return nil
}
