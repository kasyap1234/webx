#!/usr/bin/env bash
# Build doc packs for every spec in a libs file and export them, with an
# index.json, as release assets.
#
#   scripts/docpacks/build.sh [libs.txt] [out-dir]
#
# Env:
#   WEBX        path to a webx binary (default: `go build ./cmd/webx`)
#   JOBS        parallel builds (default 6; politeness is per host)
#   PAGE_LIMIT  max pages per pack (default 500)
#   WEBX_EMBED_MODEL / WEBX_EMBED_BASE / WEBX_EMBED_KEY
#               when set, packs ship with int8 chunk vectors
#
# out-dir may already hold a previous index.json; entries are merged so older
# versions stay downloadable. A failing library is reported and skipped.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
libs="${1:-$root/scripts/docpacks/libs.txt}"
out="${2:-$root/dist/docpacks}"
jobs="${JOBS:-6}"
limit="${PAGE_LIMIT:-500}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export WEBX_DOCS_DIR="$work/store"

if [[ -z "${WEBX:-}" ]]; then
  WEBX="$work/webx"
  (cd "$root" && go build -o "$WEBX" ./cmd/webx)
fi
export WEBX limit

mkdir -p "$out"
failed="$work/failed"
: >"$failed"
export failed

build_one() {
  local spec="$1" log
  log="$(mktemp)"
  if "$WEBX" docs build "$spec" --limit "$limit" >/dev/null 2>"$log"; then
    echo "ok    $spec"
  else
    echo "FAIL  $spec: $(tail -n1 "$log")" | tee -a "$failed"
  fi
  rm -f "$log"
}
export -f build_one

# Strip comments and blank lines, then fan out.
grep -vE '^\s*(#|$)' "$libs" | sed -E 's/[[:space:]]+#.*$//' |
  xargs -P "$jobs" -I{} bash -c 'build_one "$1"' _ {}

"$WEBX" docs export "$out"
built="$(find "$WEBX_DOCS_DIR" -name '*.db' | wc -l | tr -d ' ')"
echo "built $built packs into $out ($(wc -l <"$failed" | tr -d ' ') failed)"
[[ "$built" -gt 0 ]] # an all-failed run must not publish an empty index
