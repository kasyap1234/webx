package fetch

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fixturePage builds a realistic documentation page: nav chrome, an
// article with prose, a GFM-table source, code, JSON-LD and comments.
func fixturePage() []byte {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Widget API reference</title>
<script type="application/ld+json">{"@context":"https://schema.org","@type":"TechArticle","headline":"Widget API"}</script>
<meta property="og:site_name" content="Acme Docs"></head><body>
<nav>`)
	for i := range 30 {
		fmt.Fprintf(&b, `<a href="/docs/section-%d">Section %d</a> `, i, i)
	}
	b.WriteString(`</nav><main><article><h1>Widget API reference</h1><!-- cms: generated -->`)
	for i := range 120 {
		fmt.Fprintf(&b, `<h2>Method %d</h2><p>Method %d returns a widget. It accepts a <code>config</code> object, validates every field, and reports failures through the error channel described in <a href="/docs/errors">the error guide</a>. Rate limits apply per key.</p>`, i, i)
		if i%10 == 0 {
			b.WriteString(`<pre><code>client.Widgets.Get(ctx, "id")
// returns (*Widget, error)</code></pre><table><tr><th>Field</th><th>Type</th></tr><tr><td>id</td><td>string</td></tr></table>`)
		}
	}
	b.WriteString(`</article></main><footer>© Acme</footer></body></html>`)
	return []byte(b.String())
}

// BenchmarkExtractPipeline measures the full extraction cascade (parse,
// readability/trafilatura, markdown cleanup, JSON-LD, injection scan) on a
// ~100KB fixture page.
func BenchmarkExtractPipeline(b *testing.B) {
	page := fixturePage()
	b.SetBytes(int64(len(page)))
	b.ReportAllocs()
	for b.Loop() {
		doc, err := ExtractFromBody(page, "text/html; charset=utf-8", "https://docs.example.com/widgets")
		if err != nil || doc.Markdown == "" {
			b.Fatalf("extract failed: %v", err)
		}
	}
}

// BenchmarkFetchRepeated fetches one URL repeatedly from a local server.
// conns/op shows connection reuse: a pooled transport settles near 0, a
// per-fetch transport pays a fresh connection (and handshake) every time.
func BenchmarkFetchRepeated(b *testing.B) {
	page := fixturePage()
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Fetch(ctx, FetchRequest{URL: srv.URL}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(conns.Load())/float64(b.N), "conns/op")
}
