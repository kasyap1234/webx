---
title: Evaluation and benchmarks
description: webx eval, the throughput benchmark, public QA sets, learned ranking weights, and how to read the numbers honestly.
---

Every number here is dated and reproducible. Full tables and caveats live in `bench/RESULTS.md` in the repository; re-run before quoting.

## `webx eval`

| Mode | What it scores |
|---|---|
| `webx eval` | Search hit rate and MRR on the bundled 30-query dev set (`--set file.yaml` for your own; Wilson 95% CI reported) |
| `webx eval --extract` | Extraction quality on golden pages: marker coverage and code recall |
| `webx eval --cite` | Citation-verifier precision and recall on labeled claim/evidence pairs |
| `webx eval --gen [--gen-out f.yaml]` | Builds a ~1000-query corpus from ORCAS click logs, Stack Exchange titles and GitHub descriptions, then scores it |
| `webx eval --vs exa,tavily,firecrawl` | Scores the same corpus through other engines (needs their API keys; missing keys are skipped) |
| `webx eval --bench file.jsonl --k 10` | Public QA benchmark: is the gold answer in the top-k retrieved passages |
| `webx eval --fit weights.json` | Fits fusion weights on a train split by coordinate ascent and reports held-out MRR before and after |

Common flags: `--workers N`, `--providers a,b`, `--json`, `-n` results per query, `--bench-scrape` (retrieve full pages, not snippets).

### Learned weights

`--fit` writes a JSON file; point `WEBX_SEARCH_WEIGHTS` at it and search fusion uses those weights instead of the built-in prior table. Fitting uses a train/held-out split so the reported improvement is not scored on the data it was tuned on.

## Public QA sets

`scripts/bench/fetch-datasets.sh` downloads SimpleQA Verified, FreshQA and FRAMES and converts them to JSONL (`question`, `answers[]`, `gold_urls[]`). 50-item samples are committed under `eval/datasets/samples/`. The metric is the answer string appearing in the top-k passages, not LLM-graded accuracy, so it is not comparable to published accuracy figures. See `eval/datasets/README.md`.

### SimpleQA Verified, 50-item sample (2026-12-10)

Default free providers, no SearXNG, residential connection.

| run | answer in top 10 | retrieval errors |
|---|---|---|
| 1 | 4/50 (8%) | 39 |
| 2 | 7/50 (14%) | 34 |

This is mostly a rate-limit measurement: DuckDuckGo returned 403 and Wikipedia 429 once the run got going, so most questions got no results at all. On the 16 questions that returned results in run 2, 7 contained the answer, but that subset selected itself and is too small to quote. Free anonymous providers cannot answer broad factual questions at volume; use `WEBX_SEARXNG_URL` or a keyed provider for general-web recall. A nightly workflow (`.github/workflows/bench.yml`) is set up to run these against SearXNG and record rows in `bench/HISTORY.md`; it has not run in CI yet.

## Throughput

```bash
go run ./bench throughput -pages 1000          # hermetic corpus, c = 1, 4, 16, 64
go run ./bench throughput -real bench/corpus.txt
```

A loopback corpus of synthetic ~24 KiB pages, a cold `webx serve` per concurrency level, measured 2026-12-10 on an Apple M1 laptop that also ran the load generator (0 errors):

| concurrency | pages/s | pages/cpu-s | p50 | p95 | p99 | peak RSS |
|---|---|---|---|---|---|---|
| 1 | 102.4 | 99.0 | 9.6 ms | 10.5 ms | 11.7 ms | 104 MB |
| 4 | 323.2 | 81.6 | 11.9 ms | 15.8 ms | 18.3 ms | 116 MB |
| 16 | 369.3 | 62.0 | 40.2 ms | 77.3 ms | 98.0 ms | 135 MB |
| 64 | 360.9 | 59.6 | 124.9 ms | 484.6 ms | 690.9 ms | 190 MB |

Reading it: throughput saturates around c=16; beyond that you are queueing. Peak RSS is the lifetime maximum and includes a ~100 MB floor, so it is not a steady-state figure. Because the load generator shares the machine, these are a floor for dedicated hardware. Synthetic prose is almost all content, so it says nothing about extraction ratio. This is not comparable to other vendors' published numbers; it tracks webx against itself.

## Real-URL scrape comparison (2026-10-03)

`go run ./bench` runs a URL corpus through webx, raw HTTP and Jina Reader (add `FIRECRAWL_API_KEY` / `TAVILY_API_KEY` for more rows).

| corpus | webx | jina-reader | raw-http |
|---|---|---|---|
| Static, 15 URLs | 15/15, p50 996 ms | 14/15, p50 516 ms | 15/15 |
| JS-heavy, 15 URLs | 15/15, p50 1572 ms (auto-render) | 14/15, p50 611 ms | 12/15 |

webx output was about 2.8x smaller than Jina's on the static set and about half on the JS set. Jina is faster because it serves from a shared edge cache. Some "successes" on bot-walled pages are thin interstitials; the per-URL rows in the JSON are the ground truth.
