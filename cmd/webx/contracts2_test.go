package main

// contracts2_test.go — eval --fit / --bench, map, and text-format paths.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/web/index"
)

const evalSetYAML = `queries:
  - q: "gizmo reference"
    expect: [docs.example.test]
  - q: "widget frobnicate"
    expect: [docs.example.test]
  - q: "daemon restart guide"
    expect: [docs.example.test]
  - q: "install gizmo command"
    expect: [docs.example.test]
`

func seedDocs(t *testing.T, home string) {
	t.Helper()
	seedIndex(t, filepath.Join(home, ".webx", "index.db"),
		index.Page{URL: "https://docs.example.test/gizmo", Title: "Gizmo reference", Body: "The gizmo frobnicates widgets. Install gizmo command."},
		index.Page{URL: "https://docs.example.test/daemon", Title: "Daemon", Body: "Restart guide for the daemon and widget frobnicate."},
	)
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEvalDefaultPathOverIndex(t *testing.T) {
	home := isolate(t)
	seedDocs(t, home)
	set := writeFile(t, "set.yaml", evalSetYAML)

	code, out, errs := runCLI(t, "eval", "--set", set, "--providers", "index", "-f", "json")
	if code != exitOK || !strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("eval → %d %.200q %q", code, out, errs)
	}
}

func TestEvalFitWritesWeights(t *testing.T) {
	home := isolate(t)
	seedDocs(t, home)
	set := writeFile(t, "set.yaml", evalSetYAML)
	out := filepath.Join(t.TempDir(), "weights.json")

	code, stdout, errs := runCLI(t, "eval", "--set", set, "--providers", "index", "--fit", out)
	if code != exitOK {
		t.Fatalf("eval --fit → %d %q", code, errs)
	}
	if !strings.Contains(stdout, "held-out") && !strings.Contains(stdout, "heldout") {
		t.Errorf("fit report lacks held-out MRR: %q", stdout)
	}
	if st, err := os.Stat(out); err != nil || st.Size() == 0 {
		t.Errorf("weights file not written: %v", err)
	}
}

func TestEvalBenchJSONLOverIndex(t *testing.T) {
	home := isolate(t)
	seedDocs(t, home)
	bench := writeFile(t, "bench.jsonl",
		`{"question":"gizmo frobnicates","answer":"widgets"}`+"\n"+
			`{"question":"restart guide","answer":"daemon","urls":["https://docs.example.test/daemon"]}`+"\n")

	code, out, errs := runCLI(t, "eval", "--bench", bench, "--k", "3", "--providers", "index", "-f", "json")
	if code != exitOK {
		t.Fatalf("eval --bench → %d %q", code, errs)
	}
	for _, key := range []string{`"k": 3`, `"questions": 2`, `"accuracy"`, `"mrr"`} {
		if !strings.Contains(out, key) {
			t.Errorf("bench report missing %s:\n%s", key, out)
		}
	}
}

func TestMapJSONFromSitemap(t *testing.T) {
	isolate(t)
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sitemap.xml" {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s/docs/a</loc></url><url><loc>%s/blog/b</loc></url></urlset>`, base, base)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	base = srv.URL
	t.Cleanup(func() { mSearch = "" })

	m := cliJSON(t, "map", "--search", "docs", srv.URL)
	urls, _ := m["urls"].([]any)
	if len(urls) != 1 || urls[0] != srv.URL+"/docs/a" {
		t.Errorf("map = %v", m)
	}
}

func TestTextFormatsOverIndex(t *testing.T) {
	home := isolate(t)
	seedDocs(t, home)

	code, out, _ := runCLI(t, "search", "--providers", "index", "gizmo")
	if code != exitOK || !strings.Contains(out, "1. Gizmo reference") || !strings.Contains(out, "via index") {
		t.Errorf("search text → %d %q", code, out)
	}
	code, out, _ = runCLI(t, "llms", "docs.example.test")
	if code != exitOK || !strings.Contains(out, "# docs.example.test") || !strings.Contains(out, "[Gizmo reference](") {
		t.Errorf("llms text → %d %q", code, out)
	}
}

func TestLineDiffAndFirstLine(t *testing.T) {
	added, removed := lineDiff("a\nb\nb\nc", "a\nb\nd")
	if len(added) != 1 || added[0] != "d" || len(removed) != 2 {
		t.Errorf("lineDiff added=%v removed=%v", added, removed)
	}
	if got := firstLine("# Title\n\n**Bold** `code` text here", 80); got != "Title" {
		t.Errorf("firstLine = %q", got)
	}
	if got := firstLine("[link](x)\n![img](y)\nplain words", 5); got != "plai…" {
		t.Errorf("firstLine truncation = %q", got)
	}
}
