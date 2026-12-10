package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Tool is one MCP tool: its wire description plus the handler.
type Tool struct {
	Name        string
	Title       string
	Description string
	Input       map[string]any // JSON Schema for arguments
	Output      map[string]any // JSON Schema for structuredContent; nil = text only
	Annotations Annotations
	Default     bool // part of the curated default surface
	Run         func(ctx context.Context, c *Call) (*ToolResult, error)
}

// Annotations are the MCP tool behaviour hints. All four are always sent:
// the spec's defaults (destructive=true, openWorld=true) are pessimistic, so
// omitting a false hint would silently change its meaning.
type Annotations struct {
	Title       string `json:"title,omitempty"`
	ReadOnly    bool   `json:"readOnlyHint"`
	Destructive bool   `json:"destructiveHint"`
	Idempotent  bool   `json:"idempotentHint"`
	OpenWorld   bool   `json:"openWorldHint"`
}

// Call is what a handler receives besides its context.
type Call struct {
	Args     json.RawMessage
	Progress *Progress // nil-safe; no-op unless the client sent a progressToken
}

// ToolResult is a handler's output: human/LLM text plus optional structured
// data. Text is always sent (older clients only read content blocks);
// Structured is sent as structuredContent on >= 2025-06-18.
type ToolResult struct {
	Text       string
	Structured any
}

// bind decodes tool arguments into dst. Empty arguments are valid ({}).
func (c *Call) bind(dst any) error {
	if len(c.Args) == 0 || string(c.Args) == "null" {
		return nil
	}
	if err := json.Unmarshal(c.Args, dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// errRequired is the uniform "missing argument" failure.
func errRequired(name string) error { return fmt.Errorf("required argument: %s", name) }

// wireTool is a tool as listed on the wire for a given protocol version.
type wireTool struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitempty"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
	Annotations  *Annotations   `json:"annotations,omitempty"`
}

// wire renders the tool for version v: title/outputSchema arrived in
// 2025-06-18, annotations in 2025-03-26.
func (t *Tool) wire(v string) wireTool {
	w := wireTool{Name: t.Name, Description: t.Description, InputSchema: t.Input, Annotations: &t.Annotations}
	if atLeast(v, v20250618) {
		w.Title, w.OutputSchema = t.Title, t.Output
	}
	return w
}

// registry is an ordered, immutable tool set. Order is deterministic so
// clients and prompt caches see a stable tools/list.
type registry struct {
	list   []*Tool
	byName map[string]*Tool
}

func newRegistry(tools []*Tool) *registry {
	r := &registry{list: tools, byName: make(map[string]*Tool, len(tools))}
	for _, t := range tools {
		r.byName[t.Name] = t
	}
	return r
}

func (r *registry) wire(v string) []wireTool {
	out := make([]wireTool, len(r.list))
	for i, t := range r.list {
		out[i] = t.wire(v)
	}
	return out
}

// selectTools applies a WEBX_MCP_TOOLS spec to the full tool set:
//
//	""|"default"   the curated agent-facing set
//	"all"          every tool, including the legacy surface
//	"a,b,default"  an explicit comma list (names may omit the webx_ prefix;
//	               "default"/"all" expand in place)
//
// Unknown names are returned so the caller can warn without failing startup.
func selectTools(all []*Tool, spec string) (picked []*Tool, unknown []string) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "default") {
		spec = "default"
	}
	want := map[string]bool{}
	for _, name := range strings.Split(spec, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "":
		case "all":
			for _, t := range all {
				want[t.Name] = true
			}
		case "default":
			for _, t := range all {
				if t.Default {
					want[t.Name] = true
				}
			}
		default:
			if !strings.HasPrefix(name, "webx_") {
				name = "webx_" + name
			}
			if !hasTool(all, name) {
				unknown = append(unknown, name)
				continue
			}
			want[name] = true
		}
	}
	for _, t := range all {
		if want[t.Name] {
			picked = append(picked, t)
		}
	}
	return picked, unknown
}

func hasTool(all []*Tool, name string) bool {
	for _, t := range all {
		if t.Name == name {
			return true
		}
	}
	return false
}

// Progress reports monotonically increasing progress for one tools/call.
// It is safe for concurrent use and a no-op on a nil receiver.
type Progress struct {
	mu   sync.Mutex
	n    float64
	send func(progress, total float64, message string)
}

// Report advances progress by one step. total is the expected number of
// steps (0 = unknown).
func (p *Progress) Report(total float64, message string) {
	if p == nil || p.send == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	if total > 0 && p.n > total {
		total = p.n
	}
	p.send(p.n, total, message)
}

// Logf adapts Progress to the printf-style callbacks of the engine packages.
func (p *Progress) Logf(total float64) func(string, ...any) {
	if p == nil || p.send == nil {
		return nil
	}
	return func(f string, a ...any) { p.Report(total, fmt.Sprintf(f, a...)) }
}

// ── JSON Schema helpers ──────────────────────────────────────────────────

type props = map[string]any

func str(desc string) props  { return props{"type": "string", "description": desc} }
func num(desc string) props  { return props{"type": "integer", "description": desc} }
func flag(desc string) props { return props{"type": "boolean", "description": desc} }
func arrOf(item props, desc string) props {
	return props{"type": "array", "items": item, "description": desc}
}

func object(p props, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": p}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// readOnlyWeb / readOnlyLocal / writes are the annotation presets.
var (
	readOnlyWeb   = Annotations{ReadOnly: true, Idempotent: true, OpenWorld: true}
	readOnlyLocal = Annotations{ReadOnly: true, Idempotent: true}
	writesIndex   = Annotations{OpenWorld: true} // fetches the web, updates the local index
)
