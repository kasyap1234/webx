package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// envReadAllowlist is the complete set of non-test files that may touch the
// process environment directly. Everything else receives configuration
// through config.Load and the libraries' Configure functions.
var envReadAllowlist = map[string]string{
	"internal/config/file.go": "the single, sanctioned process-environment accessor (OSEnv, EnvNames)",
	"bench/main.go":           "standalone benchmark tool; reads third-party competitor keys by dynamic name",
}

var envKeyLiteral = regexp.MustCompile(`^WEBXD?_[A-Z0-9_]+$`)

// repoSources parses every non-test Go file in the module.
func repoSources(t *testing.T) map[string]*ast.File {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string]*ast.File{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "node_modules", "testdata", "docs-site", "workers", "site", "sdk":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[filepath.ToSlash(rel)] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 50 {
		t.Fatalf("scan found only %d files — wrong root?", len(out))
	}
	return out
}

// No package may read the environment on its own: that is how silent
// defaults and hidden global state crept in.
func TestNoDirectEnvReadsOutsideAllowlist(t *testing.T) {
	banned := map[string]bool{"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true}
	for path, f := range repoSources(t) {
		if _, ok := envReadAllowlist[path]; ok {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "os" && banned[sel.Sel.Name] {
				t.Errorf("%s: os.%s outside internal/config — add the key to the schema and thread it through config.Config",
					path, sel.Sel.Name)
			}
			return true
		})
	}
	for path := range envReadAllowlist {
		if _, ok := repoSources(t)[path]; !ok {
			t.Errorf("allowlist entry %s no longer exists — remove it", path)
		}
	}
}

// Every WEBX_*/WEBXD_* name that appears as a string literal in code must be
// a registered key: a stale or misspelt name in code is the same bug as a
// misspelt variable in a deployment.
func TestEveryEnvKeyInCodeIsRegistered(t *testing.T) {
	registered := map[string]bool{}
	for _, k := range Registry() {
		registered[k.Name], registered[k.Alias] = true, true
	}
	for path, f := range repoSources(t) {
		if strings.HasPrefix(path, "internal/config/") && path != "internal/config/file.go" {
			continue // the schema itself, covered by TestRegistryIsConsistent
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && envKeyLiteral.MatchString(s) && !registered[s] {
				t.Errorf("%s: %q is used in code but not registered in internal/config/schema.go", path, s)
			}
			return true
		})
	}
}
