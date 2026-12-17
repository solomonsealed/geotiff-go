#!/usr/bin/env bash
# Builds the Go WebAssembly module and copies Go's JS support file next to it, then
# reports what it built and the module's size, raw and gzipped. In GitHub Actions the
# report also goes in the job summary, to compare with a local run of the same commit
# and Go.
set -euo pipefail
cd "$(dirname "$0")"
export GOOS=js GOARCH=wasm
flags=(-trimpath "-ldflags=-s -w")
compress=(gzip -9)

mkdir -p build
go build "${flags[@]}" -o build/app.wasm .
cp -f "$(go env GOROOT)/lib/wasm/wasm_exec.js" build/
raw=$(wc -c < build/app.wasm | tr -d ' ')
gz=$("${compress[@]}" -c build/app.wasm | wc -c | tr -d ' ')
if ! [[ $raw =~ ^[1-9][0-9]*$ && $gz =~ ^[1-9][0-9]*$ ]]; then
  echo "no size for build/app.wasm: '$raw' bytes, '$gz' gzipped" >&2
  exit 1
fi

commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
if [[ -n $(git status --porcelain 2>/dev/null) ]]; then
  commit+=", modified"
fi
flagstr=$(printf '%q ' "${flags[@]}")
report="commit    $commit
go        $(go env GOVERSION)
target    $GOOS/$GOARCH
flags     ${flagstr% }
compress  ${compress[*]} ($("${compress[0]}" --version 2>/dev/null | sed -n 1p || true))
app.wasm  $raw bytes, $gz gzipped"
echo "$report"
if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
  printf '### Worker size\n\n~~~\n%s\n~~~\n' "$report" >> "$GITHUB_STEP_SUMMARY"
fi
