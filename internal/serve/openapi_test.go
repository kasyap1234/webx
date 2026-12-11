package serve

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// opKey is "METHOD /path" in OpenAPI spelling ({param}, no "..." wildcard).
type opKey string

// routeKeys converts the server's route table to OpenAPI operations. A
// method-less pattern (the MCP transport) serves every method, so it only
// requires the path to be documented: it maps to "* /path".
func routeKeys(rs []route) map[opKey]bool {
	out := map[opKey]bool{}
	for _, r := range rs {
		method, path, ok := strings.Cut(r.Pattern, " ")
		if !ok {
			method, path = "*", r.Pattern
		}
		path = strings.Replace(path, "...}", "}", 1)
		out[opKey(method+" "+path)] = true
	}
	return out
}

func specKeys(t *testing.T) (ops map[opKey]bool, paths map[string]bool) {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(openapiSpec, &doc); err != nil {
		t.Fatalf("openapi.json: %v", err)
	}
	methods := []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}
	ops, paths = map[opKey]bool{}, map[string]bool{}
	for path, item := range doc.Paths {
		paths[path] = true
		for m := range item {
			if slices.Contains(methods, m) {
				ops[opKey(strings.ToUpper(m)+" "+path)] = true
			}
		}
	}
	return ops, paths
}

// TestOpenAPIMatchesRouteTable fails on drift in either direction: a route
// without documentation, or documentation for a route that does not exist.
func TestOpenAPIMatchesRouteTable(t *testing.T) {
	routes := routeKeys(newServer(t, nil).routeTable())
	ops, paths := specKeys(t)

	for k := range routes {
		method, path, _ := strings.Cut(string(k), " ")
		if method == "*" {
			if !paths[path] {
				t.Errorf("route %s is not in openapi.json", path)
			}
		} else if !ops[k] {
			t.Errorf("route %s is not in openapi.json", k)
		}
	}
	for k := range ops {
		method, path, _ := strings.Cut(string(k), " ")
		if !routes[k] && !routes[opKey("* "+path)] {
			t.Errorf("openapi.json documents %s, which the server does not serve (method %s)", k, method)
		}
	}
}

// TestRouteTableHasNoDuplicates guards registration: ServeMux panics on
// conflicting patterns, so New would crash at startup.
func TestRouteTableHasNoDuplicates(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range newServer(t, nil).routeTable() {
		if seen[r.Pattern] {
			t.Errorf("duplicate route %q", r.Pattern)
		}
		seen[r.Pattern] = true
	}
}
