# Benchmark history

One row per nightly run of `.github/workflows/bench.yml` (appended by
`scripts/bench/append-history.sh`). Throughput is the hermetic corpus on a
GitHub-hosted runner, so compare rows with each other, not with numbers from a
laptop. QA columns are answer-in-top-10 on a sample, with retrieval errors
shown; a row with many errors measures upstream rate limits, not webx.

| date | commit | pages/s (c=16) | p95 (c=16) | peak RSS (c=64) | SimpleQA | FreshQA | FRAMES |
|---|---|---|---|---|---|---|---|
