# Benchmark results — 2026-10-03

Measured with `go run ./bench` on `bench/corpus.txt` (15 URLs: docs,
articles, repos, JS-heavy sites). Same machine, sequential requests,
300ms politeness gap. macOS arm64, residential connection, IST.

**Cold cache** (fresh server, empty store):

| provider | p50 | p95 | mean | success | content-check | md bytes |
|---|---|---|---|---|---|---|
| raw-http (floor) | 359ms | 1198ms | 463ms | 100% | 100% | 3,958,411 |
| jina-reader (anon) | 516ms | 1185ms | 554ms | 93% | 93% | 699,976 |
| **webx** | **996ms** | **3028ms** | **1042ms** | **100%** | **100%** | **249,167** |

## What the numbers say (and don't)

- **Jina's edge cache is warmer** — r.jina.ai is a shared cache for popular
  URLs; its ~500ms p50 is a served-cache number, not compute. webx's ~1s p50
  is cold fetch + local extraction. On un-cached / niche URLs the gap
  narrows or inverts; re-run on your own corpus before quoting.
- **webx hit 15/15** — jina got `403 AbuseAlleviation` on httpbin.org
  (domain policy). Raw+webx handled it.
- **webx emits 2.8× tighter output than jina** (249KB vs 700KB) — stricter
  main-content extraction drops nav/footer chrome. Raw HTML ceiling was
  3.9MB → webx compresses ~16×. Caveat: tighter is usually better for LLM
  context budgets, but bytes ≠ completeness — the content-check only
  verifies an expected substring per URL.
- **No keys needed to reproduce** — `go run ./bench` runs webx + jina-anon
  + raw floor out of the box. Set `FIRECRAWL_API_KEY` / `TAVILY_API_KEY` to
  add their rows.

## JS-heavy corpus — 2026-10-03

`bench/corpus-js.txt` — 15 harder targets: SPAs (youtube, spotify, whatsapp,
discord, claude.ai, chatgpt), commerce (airbnb, tiktok, amazon), news
(cnn, medium, producthunt), app walls (x.com), bot-test (nowsecure.nl).
webx ran with `auto_render` — escalate to Chrome only when the page demands it.

| provider | p50 | p95 | mean | success | content-check | md bytes |
|---|---|---|---|---|---|---|
| **webx (auto-render)** | **1572ms** | 32230ms | 5947ms | **100%** | **100%** | 93,932 |
| jina-reader (anon) | 611ms | 8172ms | 1738ms | 93% | 100% | 174,196 |
| raw-http (floor) | 383ms | 998ms | 403ms | 80% | 80% | 9,171,211 |

### What this run actually showed

- **webx 15/15, jina 14/15, raw 12/15.** raw-http 403'd on npmjs/medium/
  claude.ai (UA/bot walls) — webx's first run did too, which exposed a real
  gap: `auto_render` only escalated on 200-with-JS-shell, never on challenge
  statuses. **Fixed this session**: 403/429/503 now escalate to Chrome —
  npmjs recovered 10.4KB of package docs, medium and claude.ai landed real
  content. Jina got those three via its own infra; it 403'd on x.com where
  webx's chrome still returned a page.
- **Jina is faster** (p50 611ms vs 1572ms) — shared edge cache plus
  datacenter render fleet. webx pays cold-Chrome cost per first-hit page
  (youtube 32s, medium 30s = challenge-solving time). That's the honest
  trade for self-hosted + no API key.
- **webx emitted ~half jina's bytes** (94KB vs 174KB) — tighter extraction,
  same content-check pass rate.
- Honest caveat on "success": x.com/nowsecure/amazon returned thin payloads
  (49–333B wall/interstitial text) — they count as ok because they didn't
  error; the `bytes` column shows how thin. Per-URL rows in the JSON are
  the ground truth.

## Reproduce

```bash
webx serve --jobs-db /tmp/bench.db &
WEBX_BENCH_BASE=http://localhost:8080 go run ./bench -out results/r1.json
WEBX_BENCH_BASE=http://localhost:8080 go run ./bench -corpus bench/corpus-js.txt   # hard sites
```

Numbers age fast — providers change pricing, caching, and edge behavior.
Regenerate before publishing; record the date.

## Throughput, hermetic corpus — 2026-12-10

`go run ./bench throughput -pages 1000` at commit 0e63e7d (improve/100x
tip). Apple M1 (8 cores, 16 GB), macOS arm64, go1.27.3, a laptop running
other work. Target: 1000 distinct synthetic ~24 KiB HTML pages served from
loopback; cold `webx serve` per level; 0 errors at every level.

| concurrency | pages/s | pages/cpu-s | p50 | p95 | p99 | peak RSS | md bytes/page | ~tokens/page |
|---|---|---|---|---|---|---|---|---|
| 1 | 102.4 | 99.0 | 9.6ms | 10.5ms | 11.7ms | 104 MB | 21530 | 5382 |
| 4 | 323.2 | 81.6 | 11.9ms | 15.8ms | 18.3ms | 116 MB | 21530 | 5382 |
| 16 | 369.3 | 62.0 | 40.2ms | 77.3ms | 98.0ms | 135 MB | 21530 | 5382 |
| 64 | 360.9 | 59.6 | 124.9ms | 484.6ms | 690.9ms | 190 MB | 21530 | 5382 |

What this does and does not say:

- Throughput saturates around c=16 at roughly 370 pages/s; beyond that it is
  queueing (latency climbs, pages/s does not). pages/cpu-s falls from 99 to 60
  as concurrency rises, so contention and GC cost real CPU.
- Peak RSS is the server's lifetime `ru_maxrss`, which includes a ~100 MB
  floor reached at c=1 (SQLite stores, caches, runtime). Not a steady-state
  figure.
- The load generator and corpus server run on the same 8 cores as webx, so
  these are a floor for webx on dedicated hardware; run-to-run variation of
  5-10% is normal here (an earlier 200-page run measured 133-156 pages/s at
  c=4..64, dominated by warm-up).
- Synthetic prose is almost all content (24 KiB HTML becomes 21.5 KB markdown),
  so output-size numbers here say nothing about extraction ratio; the
  real-URL tables above are the reference for that.
- Not comparable to Firecrawl Local's published figures (100 pages in ~0.55 s
  from a locally served Python-docs site; peak 0.5-0.7 GB). Their page
  content, hardware and concurrency are undisclosed. This table is for
  tracking webx against itself across commits.

## SimpleQA Verified, 50-item sample — 2026-12-10

`webx eval --bench eval/datasets/samples/simpleqa-50.jsonl --k 10 --workers 4`
with the default free providers (no SearXNG, no keys), from a residential
connection. Metric: gold answer string appears in the top-10 snippets (not
LLM-graded; see `eval/datasets/README.md`).

| run | answer-in-top-10 | gold-URL-in-top-10 | retrieval errors |
|---|---|---|---|
| 1 | 4/50 (8.0%) | 4/50 | 39 |
| 2 | 7/50 (14.0%) | 6/50 | 34 |

This is a rate-limit measurement as much as a quality one: DuckDuckGo
returned 403 and Wikipedia 429 for most questions once the run got going, so
34-39 of 50 questions got no results at all. On the 16 questions that did
return results in run 2, 7 contained the answer (44%), but that subset is
self-selected (whichever questions escaped throttling) and too small to
quote as a quality number. Run-to-run variance is large for the same reason.
A meaningful number needs the nightly workflow's SearXNG backend.
