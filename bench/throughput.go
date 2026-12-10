package main

// throughput.go — `go run ./bench throughput`: pages/sec, pages per CPU-second,
// latency percentiles, peak RSS and output volume for `webx serve`, swept over
// client concurrency.
//
// Method (modelled on how Firecrawl Local and cloro publish theirs, with the
// gaps they leave filled in):
//   - Default target is a hermetic loopback corpus of synthetic pages, so the
//     result measures webx, not the internet. -real swaps in a URL corpus file.
//   - A fresh `webx serve` child per concurrency level: cold cache, independent
//     peak RSS (ru_maxrss at exit), CPU time from the same rusage.
//   - Closed-loop load: C workers each issue the next request as soon as the
//     previous finishes, until the page budget is spent.
//   - "pages/cpu-sec" divides by CPU actually consumed by the server, which is
//     the honest per-core figure; wall pages/sec is reported next to it.
//   - Failed requests and pages missing their content marker count as errors
//     and are excluded from latency and volume stats, never silently dropped.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// LevelResult is one concurrency level.
type LevelResult struct {
	Concurrency   int     `json:"concurrency"`
	Requests      int     `json:"requests"`
	OK            int     `json:"ok"`
	Errors        int     `json:"errors"`
	WallSeconds   float64 `json:"wall_seconds"`
	PagesPerSec   float64 `json:"pages_per_sec"`
	CPUSeconds    float64 `json:"server_cpu_seconds"`
	PagesPerCPUs  float64 `json:"pages_per_cpu_sec"`
	P50MS         float64 `json:"p50_ms"`
	P95MS         float64 `json:"p95_ms"`
	P99MS         float64 `json:"p99_ms"`
	PeakRSSMB     float64 `json:"peak_rss_mb"`
	MeanMDBytes   int     `json:"mean_md_bytes"`
	MeanMDTokens  int     `json:"mean_md_tokens_est"` // bytes/4, webx's own tokens heuristic
	FirstError    string  `json:"first_error,omitempty"`
	MeanHTMLBytes int     `json:"mean_html_bytes,omitempty"`
}

// ThroughputReport is the JSON document written by -out.
type ThroughputReport struct {
	Generated string        `json:"generated"`
	Mode      string        `json:"mode"` // hermetic | real
	GOOS      string        `json:"goos"`
	GOARCH    string        `json:"goarch"`
	NumCPU    int           `json:"num_cpu"`
	GoVersion string        `json:"go_version"`
	WebxBin   string        `json:"webx_bin"`
	Pages     int           `json:"pages_per_level"`
	PageKB    int           `json:"page_kb,omitempty"`
	Levels    []LevelResult `json:"levels"`
}

type throughputOpts struct {
	levels  []int
	pages   int
	pageKB  int
	real    string // corpus file; "" = hermetic
	webxBin string
	workers int
	out     string
	md      string
}

func parseLevels(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("bad concurrency %q", f)
		}
		out = append(out, n)
	}
	return out, nil
}

func runThroughput(args []string) error {
	fs := flag.NewFlagSet("throughput", flag.ExitOnError)
	var o throughputOpts
	levels := fs.String("concurrency", "1,4,16,64", "comma-separated client concurrency sweep")
	fs.IntVar(&o.pages, "pages", 400, "requests per level (hermetic: distinct pages in the corpus)")
	fs.IntVar(&o.pageKB, "page-kb", 24, "hermetic: approximate HTML size per page, KiB")
	fs.StringVar(&o.real, "real", "", "opt in: benchmark a real-URL corpus file (e.g. bench/corpus.txt) instead of the hermetic corpus")
	fs.StringVar(&o.webxBin, "webx-bin", "", "webx binary to run (default: build ./cmd/webx)")
	fs.IntVar(&o.workers, "workers", 2, "webx serve --workers")
	fs.StringVar(&o.out, "out", "", "write JSON report here")
	fs.StringVar(&o.md, "md", "", "write the markdown table here")
	_ = fs.Parse(args)

	var err error
	if o.levels, err = parseLevels(*levels); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	workDir, err := os.MkdirTemp("", "webx-bench-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)
	if o.webxBin == "" {
		if o.webxBin, err = buildWebx(workDir); err != nil {
			return err
		}
	}

	// Build the request URL list for the chosen target.
	var urls []string
	mode := "hermetic"
	var htmlBytes int
	if o.real != "" {
		mode = "real"
		cases, err := loadCorpus(o.real)
		if err != nil {
			return err
		}
		for i := 0; i < o.pages; i++ {
			urls = append(urls, cases[i%len(cases)].URL)
		}
	} else {
		pages := buildCorpus(o.pages, o.pageKB)
		base, stop, err := startCorpusServer(pages)
		if err != nil {
			return err
		}
		defer stop()
		var total int
		for i, p := range pages {
			urls = append(urls, base+"/p/"+strconv.Itoa(i))
			total += len(p)
		}
		htmlBytes = total / len(pages)
	}

	rep := &ThroughputReport{
		Generated: time.Now().UTC().Format(time.RFC3339), Mode: mode,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU(),
		GoVersion: runtime.Version(), WebxBin: filepath.Base(o.webxBin),
		Pages: len(urls), PageKB: o.pageKB,
	}
	if mode == "real" {
		rep.PageKB = 0
	}
	for _, c := range o.levels {
		fmt.Fprintf(os.Stderr, "level c=%d: %d requests...\n", c, len(urls))
		lr, err := runLevel(ctx, o, c, urls, mode == "hermetic", workDir)
		if err != nil {
			return err
		}
		lr.MeanHTMLBytes = htmlBytes
		rep.Levels = append(rep.Levels, lr)
	}

	table := rep.Markdown()
	fmt.Println(table)
	if o.md != "" {
		if err := os.WriteFile(o.md, []byte(table), 0o644); err != nil {
			return err
		}
	}
	if o.out != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		return os.WriteFile(o.out, append(b, '\n'), 0o644)
	}
	return nil
}

// scrapeSample is one request's outcome.
type scrapeSample struct {
	dur   time.Duration
	bytes int
	err   string
}

func runLevel(ctx context.Context, o throughputOpts, conc int, urls []string, hermetic bool, workDir string) (LevelResult, error) {
	srv, err := startServe(ctx, o.webxBin, workDir, o.workers, !hermetic)
	if err != nil {
		return LevelResult{}, err
	}
	// Sized for the sweep: the default Transport keeps only 2 idle conns per
	// host, which would turn high concurrency into a connect-per-request test.
	client := &http.Client{
		Timeout:   60 * time.Second,
		Transport: &http.Transport{MaxIdleConns: conc, MaxIdleConnsPerHost: conc, MaxConnsPerHost: conc},
	}

	samples := make([]scrapeSample, len(urls))
	var next atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(urls) {
					return
				}
				samples[i] = scrapeOnce(ctx, client, srv.base, urls[i], hermetic, i)
			}
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	client.CloseIdleConnections()
	rss, cpu := srv.stop()
	if err := ctx.Err(); err != nil {
		return LevelResult{}, err
	}
	return summarizeLevel(conc, samples, wall, rss, cpu), nil
}

// scrapeOnce POSTs one /scrape and, in hermetic mode, verifies the page's
// content marker survived extraction.
func scrapeOnce(ctx context.Context, c *http.Client, base, url string, hermetic bool, idx int) scrapeSample {
	body, _ := json.Marshal(map[string]any{"url": url, "formats": []string{"markdown"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/scrape", bytes.NewReader(body))
	if err != nil {
		return scrapeSample{err: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	t0 := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return scrapeSample{err: err.Error()}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	dur := time.Since(t0)
	if err != nil {
		return scrapeSample{err: err.Error()}
	}
	if resp.StatusCode >= 400 {
		return scrapeSample{err: fmt.Sprintf("http %d: %.100s", resp.StatusCode, raw)}
	}
	var out struct {
		Data struct {
			Markdown string `json:"markdown"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return scrapeSample{err: "decode: " + err.Error()}
	}
	md := out.Data.Markdown
	if md == "" {
		return scrapeSample{err: "empty markdown"}
	}
	if hermetic && !strings.Contains(md, marker(idx)) {
		return scrapeSample{err: "content marker missing"}
	}
	return scrapeSample{dur: dur, bytes: len(md)}
}

func summarizeLevel(conc int, s []scrapeSample, wall time.Duration, rss int64, cpu time.Duration) LevelResult {
	lr := LevelResult{Concurrency: conc, Requests: len(s), WallSeconds: wall.Seconds(),
		CPUSeconds: cpu.Seconds(), PeakRSSMB: float64(rss) / (1 << 20)}
	var lat []float64
	var bytesSum int
	for _, x := range s {
		if x.err != "" {
			lr.Errors++
			if lr.FirstError == "" {
				lr.FirstError = x.err
			}
			continue
		}
		lr.OK++
		lat = append(lat, float64(x.dur)/float64(time.Millisecond))
		bytesSum += x.bytes
	}
	if lr.OK > 0 {
		slices.Sort(lat)
		lr.P50MS, lr.P95MS, lr.P99MS = pct(lat, 50), pct(lat, 95), pct(lat, 99)
		lr.MeanMDBytes = bytesSum / lr.OK
		lr.MeanMDTokens = lr.MeanMDBytes / 4
	}
	if wall > 0 {
		lr.PagesPerSec = float64(lr.OK) / wall.Seconds()
	}
	if cpu > 0 {
		lr.PagesPerCPUs = float64(lr.OK) / cpu.Seconds()
	}
	return lr
}

// pct is nearest-rank percentile over an ascending-sorted slice.
func pct(sorted []float64, p int) float64 {
	rank := (p*len(sorted) + 99) / 100
	return sorted[max(rank, 1)-1]
}

// Markdown renders the report as a README-ready table.
func (r *ThroughputReport) Markdown() string {
	var b strings.Builder
	target := fmt.Sprintf("hermetic synthetic corpus, %d pages/level, ~%d KiB HTML each", r.Pages, r.PageKB)
	if r.Mode == "real" {
		target = fmt.Sprintf("real-URL corpus, %d requests/level (network-bound, not comparable to hermetic)", r.Pages)
	}
	fmt.Fprintf(&b, "Throughput: %s. %s/%s, %d logical CPUs, %s. Cold `webx serve` per level.\n\n",
		target, r.GOOS, r.GOARCH, r.NumCPU, r.GoVersion)
	b.WriteString("| concurrency | pages/s | pages/cpu-s | p50 | p95 | p99 | peak RSS | md bytes/page | ~tokens/page | errors |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
	for _, l := range r.Levels {
		fmt.Fprintf(&b, "| %d | %.1f | %.1f | %.1fms | %.1fms | %.1fms | %.0f MB | %d | %d | %d/%d |\n",
			l.Concurrency, l.PagesPerSec, l.PagesPerCPUs, l.P50MS, l.P95MS, l.P99MS,
			l.PeakRSSMB, l.MeanMDBytes, l.MeanMDTokens, l.Errors, l.Requests)
	}
	return b.String()
}
