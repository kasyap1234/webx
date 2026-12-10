# Public QA benchmark datasets

`scripts/bench/fetch-datasets.sh` downloads the three public retrieval-QA sets
and converts them to the JSONL that `webx eval --bench` loads
(`question`, `answers[]`, `gold_urls[]`). Full downloads are gitignored; only
the 50-item samples in `samples/` are committed, so tests and quick runs work
offline.

| dataset | rows (converted) | source | license | committed sample |
|---|---|---|---|---|
| SimpleQA Verified | 1000 | [google/simpleqa-verified](https://huggingface.co/datasets/google/simpleqa-verified) (`simpleqa_verified.csv`) | MIT | `samples/simpleqa-50.jsonl` |
| FreshQA | 451 (false-premise rows dropped) | [freshllms/freshqa](https://github.com/freshllms/freshqa) (Google Sheet CSV export) | Apache-2.0 | `samples/freshqa-50.jsonl` |
| FRAMES | 824 | [google/frames-benchmark](https://huggingface.co/datasets/google/frames-benchmark) (`test.tsv`) | Apache-2.0 | `samples/frames-50.jsonl` |

All three licenses permit redistribution with attribution, which is why the
small samples are committed; each sample row is unmodified apart from the
column mapping below. Licenses were read from the dataset pages on
2026-12-10; re-check them before redistributing more than the samples.

```bash
scripts/bench/fetch-datasets.sh              # all three
scripts/bench/fetch-datasets.sh simpleqa     # one
webx eval --bench eval/datasets/samples/simpleqa-50.jsonl --k 10
```

Samples are evenly spaced picks (`index * N / 50`), deterministic and not
cherry-picked.

## Field mapping

| dataset | question | answers | gold_urls |
|---|---|---|---|
| SimpleQA Verified | `problem` | `answer` | `urls` |
| FreshQA | `question` | `answer_0`..`answer_9` | `source` (text-fragment anchors stripped) |
| FRAMES | `Prompt` | `Answer` | `wikipedia_link_1`..`_10`, `_11+` |

## Caveats on what the numbers mean

- The metric is **answer string within the top-k retrieved passages**, not an
  LLM-graded answer. It is a retrieval-grounding score; it is not comparable
  to the LLM-graded accuracies vendors publish for SimpleQA Verified, FreshQA
  and FRAMES.
- FreshQA drops its false-premise questions: their gold answers are
  rebuttal sentences that substring matching cannot score. FreshQA is also
  refreshed regularly, so pin the sheet with `FRESHQA_SHEET_ID` when
  comparing runs; time-sensitive gold answers go stale.
- FRAMES questions need several Wikipedia pages combined; single-pass
  retrieval will score low by construction. Use `--bench-scrape` to give the
  scorer page content, not just snippets.
- Free metasearch providers (DDG, Wikipedia) rate-limit hard under benchmark
  load; check the `errors` count before reading the accuracy.
