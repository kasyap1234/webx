// Package mcp exposes webx's capabilities as an MCP server over stdio
// (newline-delimited JSON-RPC 2.0) and Streamable HTTP, so coding agents can
// call search, read, crawl, extract and research as native tools.
//
// The server is dual-era: it speaks the handshake-based revisions
// (2025-03-26, 2025-06-18, 2025-11-25) and the stateless 2026-07-28 revision
// (per-request _meta version, server/discover). Every request is served
// according to the version it declares; see session.resolve.
package mcp

import (
	"encoding/json"
	"slices"
)

// Protocol revisions this server implements, newest first.
const (
	v20260728 = "2026-07-28"
	v20251125 = "2025-11-25"
	v20250618 = "2025-06-18"
	v20250326 = "2025-03-26"
)

var supportedVersions = []string{v20260728, v20251125, v20250618, v20250326}

const (
	// handshakeFallback is what initialize answers when the client asks for a
	// version we don't know: the newest handshake-based revision.
	handshakeFallback = v20251125
	// httpDefaultVersion is assumed for HTTP requests without an
	// MCP-Protocol-Version header (spec: backwards compatibility rule).
	httpDefaultVersion = v20250326
)

// Reserved _meta key carrying the server identity in 2026-07-28 results.
const metaServerInfoKey = "io.modelcontextprotocol/serverInfo"

// JSON-RPC and MCP error codes.
const (
	codeParse              = -32700
	codeInvalidRequest     = -32600
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeHeaderMismatch     = -32020
	codeUnsupportedVersion = -32022
)

func isSupported(v string) bool { return slices.Contains(supportedVersions, v) }

// atLeast reports whether version v is min or newer. Revisions are ISO
// dates, so lexical order is chronological order.
func atLeast(v, min string) bool { return v >= min }

// isModern reports whether v is a stateless (per-request _meta) revision.
func isModern(v string) bool { return atLeast(v, v20260728) }

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// paramsMeta is the slice of request params every method shares.
type paramsMeta struct {
	Meta struct {
		ProtocolVersion string          `json:"io.modelcontextprotocol/protocolVersion"`
		ProgressToken   json.RawMessage `json:"progressToken"`
	} `json:"_meta"`
}

func parseMeta(params json.RawMessage) (m paramsMeta) {
	if len(params) > 0 {
		_ = json.Unmarshal(params, &m)
	}
	return m
}

func errResp(id json.RawMessage, code int, msg string, data any) *rpcResponse {
	if id == nil {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg, Data: data}}
}

func unsupportedVersionErr(id json.RawMessage, requested string) *rpcResponse {
	return errResp(id, codeUnsupportedVersion, "Unsupported protocol version",
		map[string]any{"supported": supportedVersions, "requested": requested})
}
