package mcp

// http.go — the MCP Streamable HTTP transport. One endpoint: POST carries a
// JSON-RPC message and is answered with application/json (or, when the client
// sent a progressToken and accepts it, a text/event-stream that carries
// progress notifications followed by the response). webx is stateless, so
// there is no session id and no server-initiated stream: GET returns 405
// rather than parking a connection (and a concurrency slot) on a heartbeat.

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxBodyBytes     = 4 << 20
	headerProtoVer   = "MCP-Protocol-Version"
	headerMethod     = "Mcp-Method"
	mimeJSON         = "application/json"
	mimeEventStream  = "text/event-stream"
	allowedMethodsRH = "POST, DELETE"
)

// StreamableHandler serves the MCP Streamable HTTP transport for a default
// (environment-configured) server. Mount it at /mcp.
func StreamableHandler() http.Handler { return NewFromEnv().HTTPHandler() }

// HTTPHandler returns the Streamable HTTP handler for s.
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS-rebinding defence (spec MUST): browsers always send Origin.
		if !s.origins.allows(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodPost:
			s.post(w, r)
		case http.MethodDelete:
			w.WriteHeader(http.StatusOK) // stateless: nothing to tear down
		default: // incl. GET: no server-initiated stream is offered
			w.Header().Set("Allow", allowedMethodsRH)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != mimeJSON {
			http.Error(w, "content-type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
	}
	accept := r.Header.Get("Accept")
	if !acceptsJSON(accept) {
		http.Error(w, "Accept must include application/json", http.StatusNotAcceptable)
		return
	}

	ver := httpDefaultVersion
	hdrVer := r.Header.Get(headerProtoVer)
	if hdrVer != "" {
		if !isSupported(hdrVer) {
			writeJSON(w, http.StatusBadRequest, unsupportedVersionErr(nil, hdrVer))
			return
		}
		ver = hdrVer
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errResp(nil, codeParse, "parse error", nil))
		return
	}
	ss := newSession(ver, true)

	// Cross-check headers against the body for a single request.
	var probe rpcRequest
	if json.Unmarshal(body, &probe) == nil {
		if m := r.Header.Get(headerMethod); m != "" && m != probe.Method {
			writeJSON(w, http.StatusBadRequest, errResp(probe.ID, codeHeaderMismatch,
				"Mcp-Method header does not match request method", nil))
			return
		}
		if mv := parseMeta(probe.Params).Meta.ProtocolVersion; mv != "" && hdrVer != "" && mv != hdrVer {
			writeJSON(w, http.StatusBadRequest, errResp(probe.ID, codeHeaderMismatch,
				"MCP-Protocol-Version header does not match _meta protocol version", nil))
			return
		}
	}

	// Progress needs a streamed response; only open one when asked for and
	// accepted, so plain clients always get a single JSON body.
	if probe.ID != nil && probe.Method == "tools/call" &&
		len(parseMeta(probe.Params).Meta.ProgressToken) > 0 && strings.Contains(accept, mimeEventStream) {
		s.streamCall(w, r, &probe, ss)
		return
	}

	resp := s.handleRaw(r.Context(), body, ss, nil)
	switch v := resp.(type) {
	case nil:
		w.WriteHeader(http.StatusAccepted) // notifications only
	case *rpcResponse:
		writeJSON(w, statusFor(v), v)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

// streamCall answers one request as an SSE stream: progress notifications
// as they happen, then the final response.
func (s *Server) streamCall(w http.ResponseWriter, r *http.Request, req *rpcRequest, ss *session) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusOK, s.handle(r.Context(), req, ss, nil))
		return
	}
	h := w.Header()
	h.Set("Content-Type", mimeEventStream)
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		fl.Flush()
	}
	// handle runs synchronously and notify is only called from the goroutines
	// it waits for, so writes here never race with the final send.
	notify := func(method string, params any) {
		send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}
	if resp := s.handle(r.Context(), req, ss, notify); resp != nil {
		send(resp)
	}
}

// statusFor maps transport-level JSON-RPC failures to HTTP 400; method and
// tool errors stay 200 with the error in the body.
func statusFor(resp *rpcResponse) int {
	if resp.Error != nil {
		switch resp.Error.Code {
		case codeParse, codeInvalidRequest, codeHeaderMismatch, codeUnsupportedVersion:
			return http.StatusBadRequest
		}
	}
	return http.StatusOK
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", mimeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// acceptsJSON is true when Accept is absent or admits application/json.
func acceptsJSON(accept string) bool {
	if strings.TrimSpace(accept) == "" {
		return true
	}
	for _, part := range strings.Split(accept, ",") {
		mt, _, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err == nil && (mt == mimeJSON || mt == "application/*" || mt == "*/*") {
			return true
		}
	}
	return false
}

// ── Origin policy ────────────────────────────────────────────────────────

// originPolicy decides which browser origins may call the endpoint.
// Requests without an Origin header (CLI/agent clients) are always allowed.
type originPolicy struct {
	any     bool
	allowed map[string]bool
}

func newOriginPolicy(extra []string) originPolicy {
	p := originPolicy{allowed: map[string]bool{}}
	for _, o := range extra {
		if o == "*" {
			p.any = true
		}
		p.allowed[strings.ToLower(strings.TrimRight(o, "/"))] = true
	}
	return p
}

// allows reports whether r's Origin is acceptable: absent, loopback, or
// explicitly configured. (Same-origin-by-Host is deliberately not accepted:
// a rebinding attacker controls both headers.)
func (p originPolicy) allows(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || p.any {
		return true
	}
	if p.allowed[strings.ToLower(strings.TrimRight(origin, "/"))] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false // includes the opaque "null" origin
	}
	return isLoopbackHost(u.Hostname())
}

func isLoopbackHost(h string) bool {
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
