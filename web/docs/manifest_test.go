package docs

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

// brief renders deps as "eco:name@version[=]" (= marks an exact pin,
// +dev a dev dep, ^ an indirect one) for compact table comparisons.
func brief(deps []Dep) []string {
	out := make([]string, 0, len(deps))
	for _, d := range deps {
		s := fmt.Sprintf("%s:%s@%s", d.Ecosystem, d.Name, d.Version)
		if d.Exact {
			s += "="
		}
		if d.Dev {
			s += "+dev"
		}
		if d.Indirect {
			s += "^"
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func TestResolveDir(t *testing.T) {
	all := ResolveOptions{Indirect: true, Dev: true}
	for _, tc := range []struct {
		dir  string
		opt  ResolveOptions
		want []string
	}{
		{"gomod", all, []string{
			"go:github.com/spf13/cobra@v1.8.0=", "go:github.com/stretchr/testify@v1.9.0=",
			"go:golang.org/x/sync@v0.7.0=^"}},
		{"gomod", ResolveOptions{}, []string{"go:github.com/spf13/cobra@v1.8.0=", "go:github.com/stretchr/testify@v1.9.0="}},
		{"npm-lock", all, []string{"npm:@scope/pkg@1.0.7=", "npm:react@18.3.1=", "npm:vitest@1.6.0=+dev", "npm:wild@"}},
		{"npm-lock", ResolveOptions{}, []string{"npm:@scope/pkg@1.0.7=", "npm:react@18.3.1=", "npm:wild@"}},
		{"pnpm", all, []string{"npm:next@14.2.5=", "npm:typescript@5.5.4=+dev", "npm:zod@3.23.8="}},
		{"yarn", all, []string{"npm:@babel/core@7.24.9=", "npm:lodash@4.17.21="}},
		{"py-uv", all, []string{
			"pypi:Pydantic_Core@2.23.4=", "pypi:fastapi@0.115.0=", "pypi:httpx@0.27.0=",
			"pypi:pytest@8+dev", "pypi:rich@13"}},
		{"py-req", all, []string{"pypi:flask@3.0", "pypi:numpy@", "pypi:requests@2.32.3="}},
		{"py-poetry", all, []string{"pypi:black@24.4.2=+dev", "pypi:django@5.0", "pypi:sqlalchemy@2.0.30"}},
		{"cargo", all, []string{
			"crates:criterion@0.5+dev", "crates:libc@0.2", "crates:real-crate@0.3.1",
			"crates:serde@1.0.203=", "crates:tokio@1.38.0="}},
	} {
		t.Run(fmt.Sprintf("%s/dev=%v", tc.dir, tc.opt.Dev), func(t *testing.T) {
			deps, err := ResolveDir(filepath.Join("testdata", tc.dir), tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			if got := brief(deps); !slices.Equal(got, tc.want) {
				t.Errorf("deps =\n %q\nwant\n %q", got, tc.want)
			}
		})
	}
}

func TestResolveDirEmptyAndMalformed(t *testing.T) {
	deps, err := ResolveDir(t.TempDir(), ResolveOptions{})
	if err != nil || len(deps) != 0 {
		t.Fatalf("empty dir: %v %v", deps, err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{not json`)
	writeFile(t, filepath.Join(dir, "go.mod"), "module x\nrequire a.b/c v1.0.0\n")
	deps, err = ResolveDir(dir, ResolveOptions{})
	if err == nil || len(deps) != 1 {
		t.Fatalf("want the go dep plus an error, got %v / %v", deps, err)
	}
}

func TestMinVersion(t *testing.T) {
	for in, want := range map[string]struct {
		v     string
		exact bool
	}{
		"^18.2.0":       {"18.2.0", false},
		"~1.0.0":        {"1.0.0", false},
		">=2.0,<3":      {"2.0", false},
		">= 1.2":        {"1.2", false},
		"~=1.4":         {"1.4", false},
		"<3":            {"", false},
		"< 3":           {"", false},
		"<3,>=2.1":      {"2.1", false},
		"!=1.0,>=1.2":   {"1.2", false},
		"<=2.0":         {"2.0", false},
		"==1.0.0":       {"1.0.0", true},
		"1.2.3":         {"1.2.3", true},
		"1.2.3-beta.1":  {"1.2.3-beta.1", true},
		"*":             {"", false},
		"latest":        {"", false},
		"":              {"", false},
		"git+https://x": {"", false},
	} {
		if v, exact := minVersion(in); v != want.v || exact != want.exact {
			t.Errorf("minVersion(%q) = %q,%v want %q,%v", in, v, exact, want.v, want.exact)
		}
	}
}

func TestParseTOML(t *testing.T) {
	tbl, err := parseTOML("a = 1\n[b]\nc = 'lit'\nd.e = \"x\\ty\"\n[[f]]\ng = [1, 2,\n 3]\n[[f]]\nh = { i = true, j = [\"k\"] }\n")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := tomlGet(tbl, "b", "d", "e"); v != "x\ty" {
		t.Errorf("dotted key/escape: %v", v)
	}
	if v, _ := tomlGet(tbl, "b", "c"); v != "lit" {
		t.Errorf("literal: %v", v)
	}
	f := tbl["f"].([]any)
	if len(f) != 2 || len(f[0].(tomlTable)["g"].([]any)) != 3 {
		t.Errorf("array of tables: %v", f)
	}
	if got := tomlStrings(f[1].(tomlTable)["h"].(tomlTable)["j"]); !slices.Equal(got, []string{"k"}) {
		t.Errorf("inline table: %v", got)
	}
	for _, bad := range []string{"a = ", "[x", "a = \"unterminated", "a b"} {
		if _, err := parseTOML(bad); err == nil {
			t.Errorf("parseTOML(%q) should fail", bad)
		}
	}
}

func TestCmpVersion(t *testing.T) {
	if cmpVersion("1.10.0", "1.9.0") <= 0 || cmpVersion("v2.0.0", "1.99.9") <= 0 || cmpVersion("1.0.0", "1.0.0-rc1") <= 0 {
		t.Error("numeric ordering broken")
	}
	if !hasVersionPrefix("19.2.1", "19") || hasVersionPrefix("190.0.0", "19") {
		t.Error("prefix match must respect component boundaries")
	}
}
