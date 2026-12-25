#!/usr/bin/env bash
# End-to-end tests against real sound servers running in Docker.
#
#   e2e/run.sh [pulseaudio|pipewire|pipewire-native|all] [functional|soak|all]
#
# pipewire runs the default (pure Go) build, which reaches PipeWire through
# pipewire-pulse; pipewire-native runs a build with -tags pipewire (built in Docker).
#
# SOAK_SECONDS (default 60) sets the length of the soak phase.
set -euo pipefail
cd "$(dirname "$0")/.."

servers=("${1:-all}")
phase=${2:-all}
case $phase in
functional | soak | all) ;;
*)
	echo "unknown phase: $phase" >&2
	exit 2
	;;
esac
if [[ ${servers[0]} == all ]]; then
	servers=(pulseaudio pipewire pipewire-native)
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go build -o "$work/soundman" ./cmd/soundman
if [[ " ${servers[*]} " == *" pipewire-native "* ]]; then
	docker run --rm -v "$PWD:/src:ro" -v "$work:/out" -w /src \
		-e GOFLAGS=-buildvcs=false -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod \
		golang:"$(go env GOVERSION | sed 's/^go//')"-trixie bash -c '
			apt-get update -qq >/dev/null && apt-get install -y -qq libpipewire-0.3-dev >/dev/null 2>&1 &&
			go build -tags pipewire -o /out/soundman-pipewire ./cmd/soundman'
fi
cp e2e/inside.sh e2e/gain.yaml examples/config.yaml "$work/"

for server in "${servers[@]}"; do
	echo "===== $server ($phase)"
	docker run --rm --name "soundman-e2e-$server-$$" \
		-v "$work:/work" \
		-e XDG_RUNTIME_DIR=/run/user/0 \
		-e SOAK_SECONDS="${SOAK_SECONDS:-60}" -e STATS_INTERVAL="${STATS_INTERVAL:-10s}" \
		debian:trixie bash /work/inside.sh "$server" "$phase"
done
