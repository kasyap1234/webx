package main

// corpus_server.go — hermetic synthetic corpus for the throughput bench.
//
// Pages are generated once up front, deterministically from their index, so
// every run (and every concurrency level) sees byte-identical input and the
// load generator never spends CPU rendering HTML while a request is in flight.
// Each page looks like a real article: nav chrome, boilerplate scripts and
// styles to be stripped, prose, a GFM-able table, a fenced code block and a
// footer. A unique marker per page lets the runner verify extraction really
// returned that page's content rather than counting an empty 200 as success.

import (
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// words is a small lorem-style vocabulary; deterministic prose, no network.
var words = strings.Fields(`the of and to in is that for it as with was on be by this are from or an at
which but not have had they you were their one all we can her has there been if more when will would who so
no out up said what about than into them could other time some these two may then do first any my now such
like our over man me even most made after also did many before must through back years where much your way
well down should because each just those people how too little state good very make world still own see men
work long get here between both life being under never day same another know while last might us great old
year off come since against go came right used take three system server request response latency cache
index query token buffer stream parse render socket thread kernel memory schedule`)

// marker returns the content-check token embedded in page i.
func marker(i int) string { return "webxbenchmark" + strconv.Itoa(i) }

// buildCorpus generates n pages of roughly pageKB kilobytes of HTML each.
func buildCorpus(n, pageKB int) [][]byte {
	pages := make([][]byte, n)
	for i := range pages {
		pages[i] = buildPage(i, pageKB<<10)
	}
	return pages
}

func buildPage(i, target int) []byte {
	rng := rand.New(rand.NewPCG(uint64(i), 0x9e3779b97f4a7c15))
	var b strings.Builder
	b.Grow(target + 4096)

	fmt.Fprintf(&b, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Synthetic page %d %s</title>`+
		`<meta name="description" content="Synthetic benchmark page %d">`+
		`<style>body{font:16px/1.5 sans-serif}.nav a{margin:0 8px}%s</style></head><body>`,
		i, marker(i), i, strings.Repeat(".c{color:#123}", 40))
	b.WriteString(`<nav class="nav">`)
	for l := 0; l < 24; l++ {
		fmt.Fprintf(&b, `<a href="/p/%d">Link %d</a>`, (i+l+1)%1000, l)
	}
	b.WriteString(`</nav><main><article>`)
	fmt.Fprintf(&b, `<h1>Benchmark article %d</h1>`, i)

	// Prose, table and code are emitted round-robin until the size target.
	for sec := 0; b.Len() < target; sec++ {
		fmt.Fprintf(&b, `<h2>Section %d.%d</h2>`, i, sec)
		for p := 0; p < 3; p++ {
			b.WriteString(`<p>`)
			for w := 0; w < 60+rng.IntN(40); w++ {
				b.WriteString(words[rng.IntN(len(words))])
				b.WriteByte(' ')
			}
			if sec == 0 && p == 0 {
				b.WriteString(marker(i)) // marker lives in the main content
			}
			b.WriteString(`.</p>`)
		}
		switch sec % 3 {
		case 0:
			b.WriteString(`<table><thead><tr><th>Key</th><th>Value</th><th>Note</th></tr></thead><tbody>`)
			for r := 0; r < 6; r++ {
				fmt.Fprintf(&b, `<tr><td>%s</td><td>%d</td><td>%s</td></tr>`,
					words[rng.IntN(len(words))], rng.IntN(10000), words[rng.IntN(len(words))])
			}
			b.WriteString(`</tbody></table>`)
		case 1:
			fmt.Fprintf(&b, "<pre><code>func handle%d(w http.ResponseWriter, r *http.Request) {\n\tw.WriteHeader(%d)\n}\n</code></pre>",
				sec, 200+rng.IntN(5))
		}
	}
	b.WriteString(`</article></main><footer>`)
	for l := 0; l < 12; l++ {
		fmt.Fprintf(&b, `<a href="/legal/%d">Legal %d</a> `, l, l)
	}
	b.WriteString(`<p>Copyright synthetic corp.</p></footer><script>window.__analytics=[`)
	b.WriteString(strings.Repeat("1,", 200))
	b.WriteString(`0]</script></body></html>`)
	return []byte(b.String())
}

// startCorpusServer serves pages at /p/{i} on an ephemeral loopback port and
// answers /robots.txt and /llms.txt with 404 (no crawl policy, no probe hit).
// The returned function shuts the server down.
func startCorpusServer(pages [][]byte) (baseURL string, stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /p/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 0 || id >= len(pages) {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Length", strconv.Itoa(len(pages[id])))
		_, _ = w.Write(pages[id])
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() { _ = srv.Close() }, nil
}
