package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const docsFixtures = "../../web/docs/testdata/"

func TestDocsResolve(t *testing.T) {
	t.Setenv("WEBX_DOCS_DIR", t.TempDir())
	code, out, errOut := runCLI(t, "docs", "resolve", "-f", "json", docsFixtures+"cargo")
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var deps []struct {
		Name, Version, Ecosystem string
		Exact                    bool
	}
	if err := json.Unmarshal([]byte(out), &deps); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	got := map[string]string{}
	for _, d := range deps {
		got[d.Name] = fmt.Sprintf("%s/%s/%v", d.Ecosystem, d.Version, d.Exact)
	}
	if got["serde"] != "crates/1.0.203/true" || got["tokio"] != "crates/1.38.0/true" || got["real-crate"] != "crates/0.3.1/false" {
		t.Errorf("deps = %v", got)
	}
	if _, ok := got["criterion"]; ok {
		t.Error("dev deps must be hidden without --dev")
	}

	code, out, _ = runCLI(t, "docs", "resolve", docsFixtures+"gomod")
	if code != exitOK || !strings.Contains(out, "github.com/spf13/cobra") || !strings.Contains(out, "v1.8.0") {
		t.Errorf("text output (exit %d): %s", code, out)
	}
}

func TestDocsEmptyStore(t *testing.T) {
	t.Setenv("WEBX_DOCS_DIR", t.TempDir())
	if code, out, _ := runCLI(t, "docs", "ls", "-f", "json"); code != exitOK || strings.TrimSpace(out) != "[]" {
		t.Errorf("ls json on empty store: %d %q", code, out)
	}
	code, out, _ := runCLI(t, "docs", "search", "-f", "json", "useEffect")
	var res struct {
		Results []any `json:"results"`
	}
	if code != exitOK || json.Unmarshal([]byte(out), &res) != nil || res.Results == nil || len(res.Results) != 0 {
		t.Errorf("search json on empty store: %d %q", code, out)
	}
	if code, _, _ := runCLI(t, "docs", "rm", "ghost"); code != exitGeneric {
		t.Errorf("rm of missing pack should fail, got %d", code)
	}
}

func TestDocsSpecErrors(t *testing.T) {
	t.Setenv("WEBX_DOCS_DIR", t.TempDir())
	if code, _, errOut := runCLI(t, "docs", "build", "totally-unknown-lib"); code != exitUsage || !strings.Contains(errOut, "ecosystem") {
		t.Errorf("ambiguous ecosystem: exit %d, %q", code, errOut)
	}
	if code, _, _ := runCLI(t, "docs", "build"); code != exitUsage {
		t.Errorf("missing arg: exit %d", code)
	}
}

func TestDocsPullNoBuildWhenUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"packs":[]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WEBX_DOCS_DIR", t.TempDir())
	t.Setenv("WEBX_DOCPACKS_URL", srv.URL)
	code, _, errOut := runCLI(t, "docs", "pull", "--no-build", "npm:react@19")
	if code != exitGeneric || !strings.Contains(errOut, "no prebuilt pack") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}
