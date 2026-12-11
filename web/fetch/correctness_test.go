package fetch

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kasyap1234/webx/web/render"
)

const goldenMarkdown = "# Title\n\nIntro paragraph.\n\n| Name | Type |\n|------|------|\n| id | string |\n| age | int |\n\n" +
	"```go\nfunc main() {\n\n\tfmt.Println(\"hi\") // <!-- not a comment -->\n}\n```\n\n- one\n- two\n  - nested\n\n1. first\n2. second\n\nClosing line."

// C1: the cleanup passes must be the identity on already-clean markdown —
// they once doubled every newline, splitting tables and spacing out code.
func TestCleanupPassesPreserveStructure(t *testing.T) {
	for name, fn := range map[string]func(string) string{
		"stripHTMLComments": stripHTMLComments,
		"stripLinkClusters": stripLinkClusters,
		"both":              func(s string) string { return stripLinkClusters(stripHTMLComments(s)) },
	} {
		if got := fn(goldenMarkdown); got != goldenMarkdown {
			t.Errorf("%s changed clean markdown:\n--- got\n%q\n--- want\n%q", name, got, goldenMarkdown)
		}
	}
}

func TestCleanupPassesTildeFences(t *testing.T) {
	in := "a\n~~~\n<!-- keep -->\n[a](/1) [b](/2) [c](/3) [d](/4)\n~~~\nb"
	if got := stripLinkClusters(stripHTMLComments(in)); got != in {
		t.Fatalf("tilde fence not respected: %q", got)
	}
}

// End to end: fenced code and lists survive a real fetch single-spaced.
func TestFetchKeepsCodeAndListsSingleSpaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><article><h1>T</h1>` + strings.Repeat("<p>Some filler prose so extraction keeps the article. </p>", 12) +
			`<ul><li>one</li><li>two</li></ul>
<pre><code>line1
line2</code></pre></article></body></html>`))
	}))
	defer srv.Close()
	doc, err := Fetch(context.Background(), FetchRequest{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Markdown, "line1\nline2") || !strings.Contains(doc.Markdown, "-   one\n-   two") && !strings.Contains(doc.Markdown, "- one\n- two") {
		t.Fatalf("code block double-spaced:\n%s", doc.Markdown)
	}
}

func TestChunkHeadingsInsideFencesAreCode(t *testing.T) {
	md := "# Install\n\nRun:\n\n```sh\n# this is a shell comment, not a heading\nmake install\n```\n\n## Usage\n\nGo."
	chunks := ChunkMarkdown(md)
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2: %+v", len(chunks), chunks)
	}
	if chunks[0].HeadingPath != "Install" || !strings.Contains(chunks[0].Text, "# this is a shell comment") {
		t.Fatalf("fenced '#' line split the chunk: %+v", chunks[0])
	}
	if chunks[1].HeadingPath != "Install > Usage" {
		t.Fatalf("second chunk path = %q", chunks[1].HeadingPath)
	}
}

func TestChunkSplitsLongUnbrokenSectionsAtSentences(t *testing.T) {
	long := strings.Repeat("This is one sentence of prose. ", 200) // ~6k chars, no newlines
	for _, text := range []string{long, strings.Repeat("Một câu tiếng Việt rất dài。", 400)} {
		chunks := ChunkMarkdown("# H\n\n" + text)
		if len(chunks) < 2 {
			t.Fatalf("long section not split: %d chunk(s)", len(chunks))
		}
		for _, c := range chunks {
			if len(c.Text) > chunkMaxChars {
				t.Errorf("chunk of %d bytes exceeds max %d", len(c.Text), chunkMaxChars)
			}
			if !utf8.ValidString(c.Text) {
				t.Fatal("chunk split inside a multi-byte rune")
			}
		}
	}
	chunks := ChunkMarkdown("# H\n\n" + long)
	if !strings.HasSuffix(chunks[0].Text, "sentence of prose.") {
		t.Errorf("cut was not on a sentence boundary: …%q", chunks[0].Text[len(chunks[0].Text)-30:])
	}
}

func TestChunkHardCutIsRuneSafe(t *testing.T) {
	chunks := ChunkMarkdown(strings.Repeat("字", 3000)) // no spaces, no newlines, 3-byte runes
	for _, c := range chunks {
		if !utf8.ValidString(c.Text) {
			t.Fatal("hard cut split a rune")
		}
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "ab字cd" // 字 is bytes 2..4
	for n, want := range map[int]string{0: "", 2: "ab", 3: "ab", 4: "ab", 5: "ab字", 99: s} {
		if got := truncateUTF8(s, n); got != want {
			t.Errorf("truncateUTF8(%q, %d) = %q, want %q", s, n, got, want)
		}
	}
	if got := truncateStr("héllo wörld", 2); !utf8.ValidString(got) {
		t.Errorf("truncateStr produced invalid UTF-8: %q", got)
	}
}

func TestNormalizeURL(t *testing.T) {
	same := [][]string{
		{"https://Example.com/a/", "https://www.example.com/a", "https://example.com:443/a#frag", "HTTPS://EXAMPLE.COM/a?utm_source=x"},
		{"http://example.com", "http://example.com/", "http://example.com:80/"},
		{"https://e.com/p?b=2&a=1", "https://e.com/p?a=1&b=2&gclid=zzz"},
	}
	for _, group := range same {
		want := NormalizeURL(group[0])
		if want == "" {
			t.Fatalf("NormalizeURL(%q) empty", group[0])
		}
		for _, u := range group[1:] {
			if got := NormalizeURL(u); got != want {
				t.Errorf("NormalizeURL(%q) = %q, want %q", u, got, want)
			}
		}
	}
	if NormalizeURL("https://e.com/p?id=1") == NormalizeURL("https://e.com/p?id=2") {
		t.Error("distinct queries must stay distinct")
	}
	for _, bad := range []string{"", "ftp://x.com/", "mailto:a@b.c", "javascript:void(0)", "/relative"} {
		if got := NormalizeURL(bad); got != "" {
			t.Errorf("NormalizeURL(%q) = %q, want empty", bad, got)
		}
	}
}

func TestNeedsRenderChallengePlatformAlone(t *testing.T) {
	script := `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>`
	healthy := []byte(`<html><body>` + strings.Repeat("<p>real content paragraph. </p>", 60) + script + `</body></html>`)
	if NeedsRender(healthy, 1500) {
		t.Fatal("Cloudflare's injected challenge-platform script alone must not force a render")
	}
	if NeedsRender([]byte(`<html><body><p>`+strings.Repeat("hello world ", 40)+`</p>`+script+`</body></html>`), 600) {
		t.Fatal("moderately sized real content with the script must not render")
	}
	if !NeedsRender([]byte(`<html><body>`+script+`</body></html>`), 5) {
		t.Fatal("thin body + challenge-platform is a challenge shell")
	}
	if !NeedsRender([]byte(`<html><body>`+strings.Repeat("x ", 900)+script+`<p>Just a moment...</p></body></html>`), 2000) {
		t.Fatal("real challenge text must still force a render")
	}
}

// C8: Chrome serializes UTF-8; a stale <meta charset> must not trigger a
// second (mojibake) decode.
func TestRenderedHTMLIsNotRedecoded(t *testing.T) {
	html := `<html><head><meta charset="iso-8859-1"><title>t</title></head><body><p>café naïve — ok</p></body></html>`
	res := &render.Result{URL: "https://e.com/", FinalURL: "https://e.com/", HTML: []byte(html)}
	doc := docFromRendered(&Document{URL: "https://e.com/"}, res, FetchRequest{Raw: true}, nil)
	if !strings.Contains(doc.Markdown, "café naïve — ok") {
		t.Fatalf("rendered HTML re-decoded as Latin-1: %q", doc.Markdown)
	}
}

func TestHTTPBodyCharsetStillDecoded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
		_, _ = w.Write([]byte("<html><body><p>caf\xe9 au lait</p></body></html>"))
	}))
	defer srv.Close()
	doc, err := Fetch(context.Background(), FetchRequest{URL: srv.URL, Raw: true})
	if err != nil || !strings.Contains(doc.Markdown, "café au lait") {
		t.Fatalf("legacy charset not decoded: %v %q", err, doc.Markdown)
	}
}

// C8: a retried (still-failing) Retry-After response must be closed, or its
// connection stays pinned.
func TestRetryAfterClosesBothBodies(t *testing.T) {
	var active sync.Map
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(strings.Repeat("busy ", 1<<16))) // bigger than any auto-drain
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateActive {
			active.Store(c, true)
		} else {
			active.Delete(c)
		}
	}
	srv.Start()
	defer srv.Close()

	_, err := Fetch(context.Background(), FetchRequest{URL: srv.URL, RetryAfter: true})
	if ErrorCode(err) != CodeHTTPStatus {
		t.Fatalf("err = %v, want http_status", err)
	}
	time.Sleep(100 * time.Millisecond)
	n := 0
	active.Range(func(_, _ any) bool { n++; return true })
	if n != 0 {
		t.Fatalf("%d connection(s) still active: response bodies leaked", n)
	}
}

func TestLLMSTxtSoft404AndRealFile(t *testing.T) {
	mk := func(ct, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/llms.txt" {
				w.Header().Set("Content-Type", ct)
				_, _ = w.Write([]byte(body))
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body><p>page</p></body></html>"))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	for name, c := range map[string]struct {
		ct, body string
		want     bool
	}{
		"html content-type":     {"text/html", "<html>app shell</html>", false},
		"doctype w/ text/plain": {"text/plain", "  <!DOCTYPE html><html>", false},
		"real file":             {"text/plain; charset=utf-8", "# Acme\n> docs for agents", true},
		"markdown":              {"text/markdown", "# Acme", true},
		"empty":                 {"text/plain", "", false},
	} {
		doc, err := Fetch(context.Background(), FetchRequest{URL: mk(c.ct, c.body)})
		if err != nil {
			t.Fatal(err)
		}
		if doc.LLMSTxt != c.want {
			t.Errorf("%s: LLMSTxt = %v, want %v", name, doc.LLMSTxt, c.want)
		}
	}
}

// The probe must never hold the fetch hostage.
func TestLLMSTxtProbeDoesNotBlockFetch(t *testing.T) {
	var probed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/llms.txt" {
			probed.Store(true)
			time.Sleep(1500 * time.Millisecond)
			_, _ = w.Write([]byte("# slow"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><p>hi</p></body></html>"))
	}))
	defer srv.Close()
	start := time.Now()
	doc, err := Fetch(context.Background(), FetchRequest{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 900*time.Millisecond {
		t.Fatalf("fetch took %v waiting on a slow /llms.txt", el)
	}
	if doc.LLMSTxt {
		t.Fatal("LLMSTxt attached though the probe had not answered in time")
	}
	if !probed.Load() {
		t.Fatal("probe never started")
	}
}

func TestAnchorsFromRawDOM(t *testing.T) {
	page := `<html><head><base href="https://e.com/docs/"></head><body>
<nav><a href="intro">Intro</a> <a href="/api#x">API</a> <a href="https://other.org/p">Ext</a></nav>
<a href="logo.png">logo</a><a href="/app.js">js</a><a href="mailto:a@b.c">m</a><a href="javascript:void(0)">j</a>
<a href="intro">dup</a><a href="/guide.html?v=2">guide</a><a href="">empty</a></body></html>`
	p, err := parsePage([]byte(page))
	if err != nil {
		t.Fatal(err)
	}
	u := mustURL(t, "https://e.com/docs/index")
	got := strings.Join(p.anchors(u), " ")
	want := "https://e.com/docs/intro https://e.com/api https://other.org/p https://e.com/guide.html?v=2 https://e.com/docs/"
	if got != want {
		t.Fatalf("anchors =\n%s\nwant\n%s", got, want)
	}
}

func TestCrawlDiscoversNavLinksSkipsAssetsAndMarksRedirectsSeen(t *testing.T) {
	filler := strings.Repeat("<p>Plenty of body text so extraction keeps this page around. </p>", 10)
	var cHits atomic.Int64
	mux := http.NewServeMux()
	page := func(id, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body><nav>" + body + "</nav><article>" + strings.ReplaceAll(filler, "Plenty", id) + "</article></body></html>"))
		}
	}
	mux.HandleFunc("/", page("root", `<a href="/old">old</a><a href="/a">a</a><a href="/logo.png">logo</a>`))
	mux.HandleFunc("/a", page("alpha", `<a href="/c">c</a>`))
	mux.HandleFunc("/c", func(w http.ResponseWriter, r *http.Request) { cHits.Add(1); page("gamma", "")(w, r) })
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/c", http.StatusFound) })
	mux.HandleFunc("/logo.png", func(w http.ResponseWriter, _ *http.Request) { t.Error("crawler fetched an image asset") })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, err := Crawl(context.Background(), CrawlRequest{
		Start: srv.URL + "/", Limit: 10, Depth: 3, SameHost: true, Concurrency: 1, RatePerSec: 1000,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, p := range res.Pages {
		urls = append(urls, strings.TrimPrefix(p.URL, srv.URL))
	}
	got := strings.Join(urls, ",")
	for _, want := range []string{"/", "/old", "/a"} {
		if !strings.Contains(","+got+",", ","+want+",") {
			t.Errorf("crawl missed %s (nav-only link?): pages = %s", want, got)
		}
	}
	if n := cHits.Load(); n != 1 {
		t.Errorf("/c fetched %d times, want 1 — the redirect to it must count as seen", n)
	}
}
