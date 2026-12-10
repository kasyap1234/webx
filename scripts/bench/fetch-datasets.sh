#!/usr/bin/env bash
# Download the public QA benchmarks and convert them to the JSONL shape that
# `webx eval --bench` loads (question / answers / gold_urls).
#
#   scripts/bench/fetch-datasets.sh                  # all three
#   scripts/bench/fetch-datasets.sh simpleqa frames  # a subset
#
# Output (eval/datasets/, large files gitignored):
#   raw/<name>.*                    untouched downloads
#   <name>.jsonl                    full converted set
#   samples/<name>-50.jsonl         50-item evenly spaced sample (committed)
#
# Env overrides: HF_REV (Hugging Face revision, default main — pin a commit
# SHA for a reproducible nightly), FRESHQA_SHEET_ID (FreshQA is republished
# as a new Google Sheet each refresh; default is the 2026-04-21 version).
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
dest="$root/eval/datasets"
hf_rev="${HF_REV:-main}"
freshqa_sheet="${FRESHQA_SHEET_ID:-1_8mi-yuK30mvoDJu1KQXD6ODem7MKMcIgVAwDSzJkjM}"
mkdir -p "$dest/raw" "$dest/samples"

get() { # url out
  curl -fsSL --retry 3 --retry-delay 2 --max-time 120 -o "$2.part" "$1"
  mv "$2.part" "$2"
}

convert() { # dataset raw
  (cd "$root" && go run ./scripts/bench/convert -dataset "$1" -in "$2" \
    -out "$dest/$1.jsonl" -sample 50 -sample-out "$dest/samples/$1-50.jsonl")
}

fetch_simpleqa() { # MIT
  get "https://huggingface.co/datasets/google/simpleqa-verified/resolve/$hf_rev/simpleqa_verified.csv" "$dest/raw/simpleqa_verified.csv"
  convert simpleqa "$dest/raw/simpleqa_verified.csv"
}

fetch_freshqa() { # Apache-2.0
  get "https://docs.google.com/spreadsheets/d/$freshqa_sheet/export?format=csv" "$dest/raw/freshqa.csv"
  convert freshqa "$dest/raw/freshqa.csv"
}

fetch_frames() { # Apache-2.0
  get "https://huggingface.co/datasets/google/frames-benchmark/resolve/$hf_rev/test.tsv" "$dest/raw/frames.tsv"
  convert frames "$dest/raw/frames.tsv"
}

targets=("$@")
[ ${#targets[@]} -gt 0 ] || targets=(simpleqa freshqa frames)
for t in "${targets[@]}"; do
  case "$t" in
    simpleqa|freshqa|frames) "fetch_$t" ;;
    *) echo "unknown dataset: $t (simpleqa|freshqa|frames)" >&2; exit 2 ;;
  esac
done
