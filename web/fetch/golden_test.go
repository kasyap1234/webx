package fetch

// golden_test.go — extraction corpus: synthetic pages in testdata/golden are
// served by an httptest server and run through the full Fetch pipeline
// offline; output is compared byte-for-byte with the .md next to each page.
// Regenerate after an intentional change with `go test ./web/fetch -update`.

import (
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

var update = flag.Bool("update", false, "rewrite golden .md files")

const goldenDir = "testdata/golden"

func compareGolden(t *testing.T, path, got string) {
	t.Helper()
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing golden %s (run with -update): %v", path, err)
	}
	if got != string(want) {
		t.Errorf("%s mismatch\n--- got\n%s\n--- want\n%s", path, got, want)
	}
}

func TestGoldenExtraction(t *testing.T) {
	pages, err := filepath.Glob(filepath.Join(goldenDir, "*.html"))
	if err != nil || len(pages) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	// No charset in Content-Type (http.FileServer would claim utf-8): legacy
	// pages must be decoded from their <meta> declaration, as in the wild.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := os.ReadFile(filepath.Join(goldenDir, filepath.Base(r.URL.Path)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	for _, page := range pages {
		name := filepath.Base(page)
		t.Run(name, func(t *testing.T) {
			doc, err := Fetch(context.Background(), FetchRequest{URL: srv.URL + "/" + name})
			if err != nil {
				t.Fatal(err)
			}
			compareGolden(t, strings.TrimSuffix(page, ".html")+".md", strings.ReplaceAll(doc.Markdown, srv.URL, "http://fixture.test")+"\n") // port is random
		})
	}
}

func TestGoldenTables(t *testing.T) {
	pages, _ := filepath.Glob(filepath.Join(goldenDir, "tables", "*.html"))
	if len(pages) == 0 {
		t.Fatal("no table fixtures")
	}
	for _, page := range pages {
		t.Run(filepath.Base(page), func(t *testing.T) {
			f, err := os.Open(page)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			root, err := html.Parse(f)
			if err != nil {
				t.Fatal(err)
			}
			md, err := htmlToMarkdown(root, "http://example.test")
			if err != nil {
				t.Fatal(err)
			}
			compareGolden(t, strings.TrimSuffix(page, ".html")+".md", string(md)+"\n")
		})
	}
}
