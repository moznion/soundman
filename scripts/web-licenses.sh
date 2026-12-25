#!/usr/bin/env bash
# Prints the licenses of everything compiled into web/soundman.wasm: soundman, Go and
# the modules it depends on. Fails if one of them has no LICENSE file.
set -euo pipefail
cd "$(dirname "$0")/.."
go=${GO:-go}

section() { # name file...
	printf '==== %s ====\n\n' "$1"
	shift
	for f in "$@"; do
		cat "$f"
		echo
	done
}

section "soundman" LICENSE
section "Go" "$("$go" env GOROOT)/LICENSE"

modules=$(GOOS=wasip1 GOARCH=wasm "$go" list -deps \
	-f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}	{{.Dir}}{{end}}{{end}}' ./cmd/soundman-wasm | sort -u)
while IFS=$'\t' read -r name dir; do
	[ -n "$name" ] || continue
	files=("$dir/LICENSE")
	if [ -f "$dir/NOTICE" ]; then files+=("$dir/NOTICE"); fi
	section "$name" "${files[@]}"
done <<<"$modules"

# yaml.v3 only links to the Apache License, which requires a copy to be included.
section "Apache License 2.0" third_party/apache-2.0.txt
