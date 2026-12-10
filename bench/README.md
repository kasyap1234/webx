# webx-bench — comparative benchmark harness

Runs a fixed URL corpus through webx and external providers, measures
latency / success / extracted-content volume, and prints a markdown table
suitable for README inclusion.

```bash
webx serve --jobs-db /tmp/bench.db &     # start the server under test
go run ./bench                          # webx + raw-http + jina (no keys needed)
go run ./bench -n 3 -warm -out results.json
```

## Providers

| provider | env required | what it calls |
|---|---|---|
| `webx` | — (`WEBX_BENCH_BASE`, `WEBX_API_KEY` optional) | `POST {base}/scrape` |
| `raw-http` | — | plain `GET` — the floor; shows what extraction costs |
| `jina-reader` | `JINA_API_KEY` optional | `r.jina.ai/{url}` anonymous tier |
| `firecrawl` | `FIRECRAWL_API_KEY` | `api.firecrawl.dev/v2/scrape` |
| `tavily-extract` | `TAVILY_API_KEY` | `api.tavily.com/extract` |

Unset keys → provider is **skipped**, never faked. Add providers by
implementing the `Provider` interface (~20 lines).

## Metrics

- **p50 / p95 / mean latency** — median over `-n` runs per URL
- **success %** — response parsed to non-empty content
- **content-check %** — expected substring present (catches "succeeded but
  returned a captcha page" which inflates naive success rates)
- **md bytes** — total extracted-content volume (raw-html provider shows
  ceiling; differences show extraction vs passthrough)

## Methodology & honesty rules

- Same corpus, same order, same machine, sequential requests with a 300ms
  politeness gap. We benchmark *ourselves* under the same client code.
- `raw-http` is always included so readers see the network floor.
- `webx` runs **cold** (fresh server) and optionally `-warm` (cache-on
  second pass — labeled separately, never merged into cold numbers).
- Failures are printed in-line (`FAIL …`), not dropped from stats.
- Cloud providers are called on their default/free tier — not comparable
  to their paid render tiers; the table says "cloud" tier explicitly.
- Results go to `-out` JSON for reproducibility; commit snapshots under
  `bench/results/` if you publish numbers.

## Cost model (per request, list prices — verify before publishing)

| provider | unit cost of a markdown scrape |
|---|---|
| webx | self-hosted: compute only; hosted tiers: 1 unit |
| jina-reader | free tier 20 RPM anon; paid tiers per-token |
| firecrawl | 1 credit/page (≈$0.0016–0.0083 depending on plan) |
| tavily | extract billed per successful URL (≈1 credit/5 urls basic) |

Numbers in results are **as measured on the day** — re-run before quoting.

## Throughput mode

```bash
go run ./bench throughput                                # hermetic, c=1,4,16,64
go run ./bench throughput -concurrency 8,32 -pages 2000 -out tput.json -md tput.md
go run ./bench throughput -real bench/corpus.txt         # opt-in: real URLs
go run ./bench throughput -webx-bin ./webx               # skip the auto-build
```

Measures `webx serve` as a child process at each client concurrency:

- **pages/s** (wall) and **pages/cpu-s** (pages per CPU-second the server
  actually burned: the honest "per core" number, immune to how many cores
  the box has).
- **p50 / p95 / p99** request latency (nearest-rank), failures excluded.
- **peak RSS** of the server: `ru_maxrss` read from the kernel after exit
  (bytes on darwin, KiB on linux), so spikes are not missed by sampling.
  A fresh server per level keeps peaks independent and the cache cold.
- **md bytes/page** and **~tokens/page** (bytes/4, webx's own heuristic).

Hermetic target: a loopback `httptest`-style server of synthetic ~24 KiB
article pages (nav, prose, tables, code, scripts, footer), generated
deterministically; each response must contain its page's marker or it counts
as an error. The server runs with `WEBX_BLOCK_PRIVATE=0` (to reach loopback)
and the per-IP rate limiter lifted; `-real` keeps the SSRF guard on.

Caveats: the load generator and corpus server share the machine with the
server under test, so high-concurrency numbers are a floor. Synthetic prose
is nearly all content, so output bytes show little extraction shrinkage;
real pages compress far more (see RESULTS.md). Nightly runs:
`.github/workflows/bench.yml`, history in `HISTORY.md`.

## Public QA benchmarks

SimpleQA Verified, FreshQA and FRAMES: see `eval/datasets/README.md` and
`scripts/bench/fetch-datasets.sh`. Score a sample with
`webx eval --bench eval/datasets/samples/simpleqa-50.jsonl --k 10 --workers 4`.
With free anonymous providers most questions hit rate limits and return no
results, so the number measures throttling more than ranking; the one recorded
run is in `RESULTS.md`. Use a SearXNG backend (`WEBX_SEARXNG_URL`) for a
meaningful figure. The nightly workflow has not run in CI yet, so
`HISTORY.md` is empty.
