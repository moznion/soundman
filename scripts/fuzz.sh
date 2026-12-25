#!/usr/bin/env bash
# Runs fuzz targets for FUZZTIME each (default 30s).
#
#   scripts/fuzz.sh [fuzztime] [target]   e.g. scripts/fuzz.sh 1m FuzzDecode
#
# Without a target, every target runs, and a failing one does not stop the rest.
# New failing inputs are saved under <package>/testdata/fuzz/ and replayed by plain `go test`.
set -uo pipefail
cd "$(dirname "$0")/.."
fuzztime="${1:-${FUZZTIME:-30s}}"
only="${2:-}"

targets=(
	"./dsp FuzzProcessor"
	"./dsp FuzzBlockSizeIndependence"
	"./config FuzzParse"
	"./pipeline FuzzAgainstModel"
	"./pipeline FuzzResampled"
	"./internal/wav FuzzDecode"
)
failed=()
ran=0
for t in "${targets[@]}"; do
	read -r pkg name <<<"$t"
	[[ -z $only || $only == "$name" ]] || continue
	ran=$((ran + 1))
	echo "=== $name ($pkg, $fuzztime)"
	go test "$pkg" -run '^$' -fuzz "^${name}\$" -fuzztime "$fuzztime" || failed+=("$name")
done
if ((ran == 0)); then
	echo "unknown fuzz target: $only" >&2
	exit 2
fi
if ((${#failed[@]} > 0)); then
	echo "FAILED: ${failed[*]}" >&2
	exit 1
fi
