#!/usr/bin/env bash
# Append one dated row to bench/HISTORY.md from the nightly result files.
#
#   scripts/bench/append-history.sh <results-dir> [history-file]
#
# Expects <results-dir>/throughput.json and optionally qa-{simpleqa,freshqa,
# frames}.json (webx eval --bench --json). Missing QA files render as "-".
# Idempotent per (date, commit): re-running replaces nothing, it just skips.
set -euo pipefail

dir=${1:?usage: append-history.sh <results-dir> [history-file]}
hist=${2:-bench/HISTORY.md}
tput="$dir/throughput.json"
[ -f "$tput" ] || { echo "missing $tput" >&2; exit 1; }

day=$(date -u +%F)
sha=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)

if [ ! -f "$hist" ]; then
  printf '%s\n' '# Benchmark history' '' \
    '| date | commit | pages/s (c=16) | p95 (c=16) | peak RSS (c=64) | SimpleQA | FreshQA | FRAMES |' \
    '|---|---|---|---|---|---|---|---|' > "$hist"
fi
if grep -q "^| $day | $sha |" "$hist"; then
  echo "row for $day $sha already present"; exit 0
fi

qa() { # file -> "NN.N% (a/q)" or "-"
  [ -f "$1" ] || { echo "-"; return; }
  jq -r '"\((.accuracy * 1000 | round) / 10)% (\(.answered)/\(.questions), \(.errors) err)"' "$1"
}

pps=$(jq -r '.levels[] | select(.concurrency == 16) | .pages_per_sec | . * 10 | round / 10' "$tput")
p95=$(jq -r '.levels[] | select(.concurrency == 16) | .p95_ms | . * 10 | round / 10' "$tput")
rss=$(jq -r '.levels[] | select(.concurrency == 64) | .peak_rss_mb | round' "$tput")

printf '| %s | %s | %s | %sms | %s MB | %s | %s | %s |\n' \
  "$day" "$sha" "${pps:-n/a}" "${p95:-n/a}" "${rss:-n/a}" \
  "$(qa "$dir/qa-simpleqa.json")" "$(qa "$dir/qa-freshqa.json")" "$(qa "$dir/qa-frames.json")" >> "$hist"
echo "appended row for $day $sha"
