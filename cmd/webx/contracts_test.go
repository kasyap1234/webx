package main

// contracts_test.go — JSON output contracts of the scrape / search / query /
// index / llms / similar / diff commands, exercised through the real
// entrypoint against an httptest origin and a throwaway HOME (no network).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/index"
)

// cliJSON runs `webx -f json <args>`, requires success and decodes stdout.
func cliJSON(t *testing.T, args ...string) map[string]any {
	t.Helper()
	code, out, errs := runCLI(t, append([]string{"-f", "json"}, args...)...)
	if code != exitOK {
		t.Fatalf("webx %v → exit %d\nstderr: %s", args, code, errs)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("webx %v: stdout is not one JSON object: %v\n%.300s", args, err, out)
	}
	return m
}

// isolate points HOME at a temp dir (index, caches) and resets the command
// globals that cobra keeps between Execute calls.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	reset := func() {
		iDB, iColl, iStatus, iFlush, iGC = "", "", false, false, false
		sProviders, maxChars, sNum, fit = "", 0, 10, ""
		eCite, eBench, eFit = false, "", ""
	}
	reset()
	t.Cleanup(reset)
	return home
}

func seedIndex(t *testing.T, path string, pages ...index.Page) {
	t.Helper()
	idx, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	for _, p := range pages {
		if p.FetchedAt.IsZero() {
			p.FetchedAt = time.Now()
		}
		if err := idx.Put(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
}

func originServer(t *testing.T, body *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(*body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const articleHTML = `<html><head><title>Gizmo Guide</title></head><body><article><h1>Gizmo Guide</h1>` +
	`<p>The gizmo frobnicates widgets quickly and reliably across every supported platform today.</p>` +
	`<p>Install the gizmo with one command and read the reference for advanced configuration options.</p>` +
	`<p>Troubleshooting the gizmo usually means checking the widget version and restarting the daemon.</p>` +
	`</article></body></html>`

func TestScrapeJSONContract(t *testing.T) {
	isolate(t)
	page := articleHTML
	srv := originServer(t, &page)

	m := cliJSON(t, "scrape", srv.URL)
	for _, key := range []string{"url", "final_url", "status_code", "title", "markdown"} {
		if _, ok := m[key]; !ok {
			t.Errorf("scrape json missing %q: %v", key, m)
		}
	}
	if m["status_code"].(float64) != 200 || m["title"] != "Gizmo Guide" {
		t.Errorf("status/title = %v / %v", m["status_code"], m["title"])
	}
	if !strings.Contains(m["markdown"].(string), "frobnicates widgets") {
		t.Errorf("markdown lost the article body: %v", m["markdown"])
	}
}

func TestScrapeMaxCharsTruncates(t *testing.T) {
	isolate(t)
	page := articleHTML
	srv := originServer(t, &page)

	m := cliJSON(t, "scrape", "--max-chars", "40", srv.URL)
	if md := m["markdown"].(string); len(md) > 40 || m["truncated"] != true {
		t.Errorf("truncation: len=%d truncated=%v", len(md), m["truncated"])
	}
}

func TestScrapeTextFormatPrintsMarkdown(t *testing.T) {
	isolate(t)
	page := articleHTML
	srv := originServer(t, &page)

	code, out, _ := runCLI(t, "scrape", srv.URL)
	if code != exitOK || !strings.Contains(out, "Install the gizmo") {
		t.Errorf("text scrape → %d %.200q", code, out)
	}
}

func TestSearchAndQueryIndexJSONContract(t *testing.T) {
	home := isolate(t)
	seedIndex(t, filepath.Join(home, ".webx", "index.db"),
		index.Page{URL: "https://docs.example.test/gizmo", Title: "Gizmo reference", Body: "The gizmo frobnicates widgets."},
		index.Page{URL: "https://docs.example.test/other", Title: "Other", Body: "Nothing relevant here at all."},
	)

	for name, args := range map[string][]string{
		"search": {"search", "--providers", "index", "gizmo"},
		"query":  {"query", "gizmo"},
	} {
		m := cliJSON(t, args...)
		results, ok := m["results"].([]any)
		if !ok || len(results) != 1 {
			t.Fatalf("%s: results = %v", name, m["results"])
		}
		r := results[0].(map[string]any)
		if r["url"] != "https://docs.example.test/gizmo" || r["title"] != "Gizmo reference" {
			t.Errorf("%s: top result = %v", name, r)
		}
		if srcs, _ := r["sources"].([]any); len(srcs) != 1 || srcs[0] != "index" {
			t.Errorf("%s: sources = %v", name, r["sources"])
		}
	}
}

func TestSearchRejectsBadDate(t *testing.T) {
	isolate(t)
	if code, _, errs := runCLI(t, "search", "--after", "yesterday", "q"); code == exitOK || !strings.Contains(errs, "YYYY-MM-DD") {
		t.Errorf("bad --after → %d %q", code, errs)
	}
}

func TestIndexStatusJSONContract(t *testing.T) {
	home := isolate(t)
	db := filepath.Join(home, "x.db")
	seedIndex(t, db, index.Page{URL: "https://a.test/1", Title: "A", Body: "alpha"})

	m := cliJSON(t, "index", "--db", db, "--status")
	if m["path"] != db || m["schema_version"].(float64) != index.SchemaVersion || m["pages"].(float64) != 1 {
		t.Errorf("status = %v", m)
	}
	for _, key := range []string{"embed_pending", "embed_failed"} {
		if _, ok := m[key]; !ok {
			t.Errorf("status missing %q", key)
		}
	}
}

func TestIndexFlushWithoutEmbedderIsNoop(t *testing.T) {
	home := isolate(t)
	t.Setenv("WEBX_EMBED_MODEL", "")
	db := filepath.Join(home, "x.db")
	seedIndex(t, db, index.Page{URL: "https://a.test/1", Title: "A", Body: "alpha"})

	code, out, errs := runCLI(t, "index", "--db", db, "--flush")
	if code != exitOK || !strings.Contains(out, "schema:  v2") || !strings.Contains(out, "pages:   1") {
		t.Errorf("flush → %d %q %q", code, out, errs)
	}
}

func TestIndexNeedsDomain(t *testing.T) {
	isolate(t)
	if code, _, errs := runCLI(t, "index"); code == exitOK || !strings.Contains(errs, "--status") {
		t.Errorf("bare index → %d %q", code, errs)
	}
}

func TestIndexGCReportsRemoved(t *testing.T) {
	home := isolate(t)
	db := filepath.Join(home, "x.db")
	seedIndex(t, db,
		index.Page{URL: "https://a.test/old", Title: "Old", Body: "old", FetchedAt: time.Now().Add(-200 * 24 * time.Hour)},
		index.Page{URL: "https://a.test/new", Title: "New", Body: "new"},
	)
	code, out, _ := runCLI(t, "index", "--db", db, "--gc")
	if code != exitOK || !strings.Contains(out, "removed 1 pages") {
		t.Errorf("gc → %d %q", code, out)
	}
}

func TestLLMsJSONContract(t *testing.T) {
	home := isolate(t)
	seedIndex(t, filepath.Join(home, ".webx", "index.db"),
		index.Page{URL: "https://docs.example.test/guide/start", Title: "Start", Body: "# Start\n\nBegin here."},
	)
	m := cliJSON(t, "llms", "docs.example.test")
	pages, _ := m["pages"].([]any)
	if m["domain"] != "docs.example.test" || m["page_count"].(float64) != 1 || len(pages) != 1 {
		t.Fatalf("llms = %v", m)
	}
	p := pages[0].(map[string]any)
	if p["section"] != "guide" || p["blurb"] != "Start" {
		t.Errorf("llms page = %v", p)
	}
}

func TestLLMsEmptyIndexIsAnError(t *testing.T) {
	isolate(t)
	if code, _, errs := runCLI(t, "llms", "nowhere.test"); code == exitOK || !strings.Contains(errs, "no pages for") {
		t.Errorf("empty llms → %d %q", code, errs)
	}
}

func TestSimilarJSONContract(t *testing.T) {
	home := isolate(t)
	seedIndex(t, filepath.Join(home, ".webx", "index.db"),
		index.Page{URL: "https://a.test/1", Title: "Gizmo setup", Body: "gizmo widget frobnicate install setup guide"},
		index.Page{URL: "https://a.test/2", Title: "Gizmo config", Body: "gizmo widget frobnicate configuration guide"},
	)
	m := cliJSON(t, "similar", "https://a.test/1")
	if m["mode"] != "index" || m["url"] != "https://a.test/1" {
		t.Fatalf("similar = %v", m)
	}
	if _, ok := m["similar"]; !ok {
		t.Error("similar json missing \"similar\" key")
	}
}

func TestDiffJSONContract(t *testing.T) {
	home := isolate(t)
	page := articleHTML
	srv := originServer(t, &page)
	db := filepath.Join(home, "x.db")

	m := cliJSON(t, "scrape", srv.URL)
	seedIndex(t, db, index.Page{
		URL: srv.URL, Title: "Gizmo Guide", Body: m["markdown"].(string),
		FetchedAt: time.Now().Add(-time.Hour),
	})

	page = strings.Replace(articleHTML, "restarting the daemon", "reinstalling the daemon entirely", 1)
	d := cliJSON(t, "diff", "--db", db, srv.URL)
	if d["changed"] != true || d["added"].(float64) < 1 || d["removed"].(float64) < 1 {
		t.Errorf("diff = %v", d)
	}
	if _, err := time.Parse(time.RFC3339, d["indexed_at"].(string)); err != nil {
		t.Errorf("indexed_at: %v", err)
	}
}

func TestDiffUnindexedURL(t *testing.T) {
	home := isolate(t)
	if code, _, errs := runCLI(t, "diff", "--db", filepath.Join(home, "x.db"), "https://a.test/"); code == exitOK || !strings.Contains(errs, "no indexed version") {
		t.Errorf("diff unindexed → %d %q", code, errs)
	}
}

func TestEvalBenchMissingFileFails(t *testing.T) {
	isolate(t)
	if code, _, errs := runCLI(t, "eval", "--bench", filepath.Join(t.TempDir(), "nope.csv")); code == exitOK || !strings.Contains(errs, "load benchmark") {
		t.Errorf("bench missing file → %d %q", code, errs)
	}
}

func TestIndexHealth(t *testing.T) {
	home := isolate(t)
	if ok, note := indexHealth(context.Background(), filepath.Join(home, "absent.db")); !ok || note != "" {
		t.Errorf("absent index should produce no row, got %v %q", ok, note)
	}
	db := filepath.Join(home, "x.db")
	seedIndex(t, db, index.Page{URL: "https://a.test/1", Title: "A", Body: "alpha"})
	ok, note := indexHealth(context.Background(), db)
	if !ok || !strings.Contains(note, "schema v2") || !strings.Contains(note, "1 pages") {
		t.Errorf("health = %v %q", ok, note)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatal(err)
	}
}
