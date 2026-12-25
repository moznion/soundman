#!/usr/bin/env bash
# Runs inside the e2e container: starts a sound server and exercises soundman against it.
set -euo pipefail
server=$1
phase=${2:-all} # functional, soak or all
log=/tmp/soundman.log

fail() {
	echo "FAIL: $*"
	[[ -f $log ]] && sed 's/^/  | /' "$log"
	exit 1
}

# The test drives soundman through the PulseAudio tools (pactl, paplay, parec) on
# every server; on PipeWire they talk to pipewire-pulse. want_backend is the backend
# soundman must pick with the default "backend: auto".
want_backend=pulse
sm_bin=/work/soundman
case $server in
pulseaudio) pkgs=(pulseaudio pulseaudio-utils sox) ;;
pipewire) pkgs=(pipewire pipewire-pulse wireplumber pulseaudio-utils sox dbus-daemon) ;;
pipewire-native)
	pkgs=(pipewire pipewire-pulse wireplumber pulseaudio-utils sox dbus-daemon)
	want_backend=pipewire
	sm_bin=/work/soundman-pipewire
	server=pipewire
	;;
*) fail "unknown server: $server" ;;
esac
apt-get update -qq >/dev/null
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${pkgs[@]}" procps >/dev/null 2>&1

mkdir -p -m 700 "$XDG_RUNTIME_DIR"
if [[ $server == pulseaudio ]]; then
	pulseaudio -D --exit-idle-time=-1 2>/dev/null
else
	DBUS_SESSION_BUS_ADDRESS=$(dbus-daemon --session --fork --print-address)
	export DBUS_SESSION_BUS_ADDRESS
	pipewire >/tmp/pipewire.log 2>&1 &
	sleep 1
	wireplumber >/tmp/wireplumber.log 2>&1 &
	pipewire-pulse >/tmp/pipewire-pulse.log 2>&1 &
fi
for _ in $(seq 50); do pactl info >/dev/null 2>&1 && break; sleep 0.1; done
echo "server: $(pactl info | sed -n 's/^Server Name: //p')"

# A null sink stands in for the real output device; its monitor is what "the speakers" hear.
pactl load-module module-null-sink sink_name=real >/dev/null
pactl set-default-sink real

# rms prints the median RMS of the 100 ms windows of a recording. A brief glitch in
# the server's capture (seen with PipeWire in containers, even without soundman)
# shifts a whole-file RMS by up to ~0.5%, but not the median.
rms() {
	local i
	for i in $(seq 0 27); do
		sox -t raw -r 48000 -e floating-point -b 32 -c 2 "$1" -n trim "$((i / 10)).$((i % 10))" 0.1 stat 2>&1 |
			awk '/RMS     amplitude/{print $3}'
	done | sort -g | awk '{ v[NR] = $1 } END { if (NR < 10) exit 1; print (NR % 2) ? v[(NR + 1) / 2] : (v[NR / 2] + v[NR / 2 + 1]) / 2 }'
}

# underruns prints the running instance's underrun counter.
underruns() { "$sm_bin" status | sed -n 's/.* underruns=\([0-9]*\).*/\1/p'; }

# capture plays a 1 kHz tone to the default sink and records what reaches the real
# device, or sink $2.
capture() {
	sox -n -r 48000 -c 2 -t wav - synth 8 sine 1000 vol 0.5 2>/dev/null | paplay &
	local player=$!
	sleep 3.5 # paplay prebuffers ~2 s; start recording well after the tone reaches the device
	timeout 3 parec --latency-msec=20 -d "${2:-real}.monitor" --format=float32le --channels=2 --rate=48000 >"$1" || true
	wait "$player"
}

start_soundman() {
	"$sm_bin" run "$@" >"$log" 2>&1 &
	sm=$!
	for _ in $(seq 50); do
		[[ $(pactl get-default-sink) == soundman ]] && return
		kill -0 "$sm" 2>/dev/null || fail "soundman exited during startup"
		sleep 0.1
	done
	fail "virtual sink did not become the default"
}

stop_soundman() {
	kill -TERM "$sm"
	wait "$sm" || fail "soundman exited with an error"
	[[ $(pactl get-default-sink) == real ]] || fail "default sink not restored: $(pactl get-default-sink)"
	! pactl list short sinks | grep -q soundman || fail "virtual sink left behind"
}

# soak plays noise through the example config for SOAK_SECONDS and checks for glitches and leaks.
soak() {
	echo "--- soak: example config for ${SOAK_SECONDS}s"
	# heap_kib is the live heap as of the last GC. A tiny GC target makes the collector
	# run every few seconds, so that the value is current within this short run.
	export GOGC=1
	start_soundman -c /work/config.yaml -stats ${STATS_INTERVAL:-10s}
	sox -n -r 48000 -c 2 -t wav - synth "$SOAK_SECONDS" pinknoise vol 0.5 2>/dev/null | paplay &
	player=$!
	# Sample the instance's own stats while playing. Glitches are judged between the
	# first and last sample taken during playback, so the end of the stream (which can
	# glitch independently of soundman) is excluded. The runtime's heap grows to a
	# steady size first, so leaks are judged on the second half of the run only.
	field() { sed -n "s/.* $1=\([0-9]*\).*/\1/p" <<<"$2"; }
	samples=()
	rss=()
	while kill -0 "$player" 2>/dev/null; do
		samples+=("$("$sm_bin" status)")
		rss+=("$(ps -o rss= -p "$sm" | tr -d ' ')")
		sleep 10
	done
	stop_soundman
	sed -n '/"level":"INFO","msg":"\(stats\|stopped\)"/s/^/  /p' "$log" | tail -4
	((${#samples[@]} >= 3)) || fail "too few samples during the soak (${#samples[@]})"
	first=${samples[0]} mid=${samples[$((${#samples[@]} / 2))]} last=${samples[-1]}
	heap=() goroutines=()
	for st in "${samples[@]}"; do
		heap+=("$(field heap_kib "$st")")
		goroutines+=("$(field goroutines "$st")")
	done
	echo "heap KiB (every 10s): ${heap[*]}"
	echo "goroutines (every 10s): ${goroutines[*]}"
	echo "RSS KiB (every 10s): ${rss[*]}"
	underruns=$(($(field underruns "$last") - $(field underruns "$first")))
	dropped=$(($(field dropped_frames "$last") - $(field dropped_frames "$first")))
	played=$(((${#samples[@]} - 1) * 10))
	# Underruns are audible gaps and must not happen. Sound servers without real-time
	# scheduling (as in containers and CI) occasionally deliver captured audio in late
	# bursts, which the pipeline resyncs by dropping the excess; tolerate rare ones.
	((underruns == 0)) || fail "$underruns underruns during soak"
	((dropped * 1000 < played * 48000)) || fail "$dropped frames dropped during soak (>= 0.1%)"
	heap_growth=$(($(field heap_kib "$last") - $(field heap_kib "$mid")))
	((heap_growth < 1024)) || fail "heap grew by $heap_growth KiB in the second half of the soak"
	((${goroutines[-1]} <= ${goroutines[$((${#goroutines[@]} / 2))]})) || fail "goroutines grew in the second half of the soak: ${goroutines[*]}"
}

if [[ $phase == soak ]]; then
	soak
	echo "PASS"
	exit
fi

echo "--- level: gain -6 dB"
capture /tmp/direct.raw
start_soundman -c /work/gain.yaml -stats 1s
grep -q "\"backend\":\"$want_backend\"\|\"msg\":\"backend\",\"name\":\"$want_backend\"" "$log" || fail "expected the $want_backend backend"
capture /tmp/processed.raw
stop_soundman
sed -n '/"level":"INFO","msg":"\(stats\|stopped\)"/s/^/  /p' "$log"
direct=$(rms /tmp/direct.raw)
processed=$(rms /tmp/processed.raw)
ratio=$(awk -v a="$processed" -v b="$direct" 'BEGIN { printf "%.3f", a / b }')
echo "direct RMS $direct, processed RMS $processed, ratio $ratio (expect 0.501)"
awk -v r="$ratio" 'BEGIN { exit !(r > 0.49 && r < 0.51) }' || fail "unexpected level ratio $ratio"

# expect_level checks the level reaching the device against the direct capture.
expect_level() {
	capture /tmp/level.raw
	local r
	r=$(awk -v a="$(rms /tmp/level.raw)" -v b="$direct" 'BEGIN { printf "%.3f", a / b }')
	echo "$1: ratio $r (expect $2)"
	awk -v r="$r" -v w="$2" 'BEGIN { exit !(r > w - 0.01 && r < w + 0.01) }' || fail "$1: level ratio $r, want $2"
}

echo "--- automatic sample rate: 44.1 kHz device"
pactl load-module module-null-sink sink_name=real44 rate=44100 >/dev/null
printf 'sample_rate: auto\noutput_device: real44\nchain: [{type: gain, db: -6}]\n' >/tmp/auto.yaml
start_soundman -c /tmp/auto.yaml
pactl list short sinks | grep -P '\tsoundman\t' | grep -q ' 44100Hz' || fail "virtual sink is not at 44100 Hz: $(pactl list short sinks)"
capture /tmp/auto.raw real44
stop_soundman
ratio=$(awk -v a="$(rms /tmp/auto.raw)" -v b="$direct" 'BEGIN { printf "%.3f", a / b }')
echo "44.1 kHz device: ratio $ratio (expect 0.501)"
awk -v r="$ratio" 'BEGIN { exit !(r > 0.49 && r < 0.51) }' || fail "44.1 kHz device: level ratio $ratio"

# wait_restart waits until soundman plays to sink $1 at rate $2 with its virtual sink as the default.
wait_restart() {
	for _ in $(seq 100); do
		grep '"msg":"output device"' "$log" | tail -1 | grep -q "\"\(id\|name\)\":\"$1\".*\"rate\":$2}\$" &&
			[[ $(pactl get-default-sink) == soundman ]] &&
			pactl list short sinks | grep -P '\tsoundman\t' | grep -q " $2Hz" && return
		kill -0 "$sm" 2>/dev/null || fail "soundman exited instead of restarting on $1"
		sleep 0.1
	done
	fail "soundman did not restart on $1 at $2 Hz: $(pactl list short sinks)"
}

# expect_follow checks the level reaching sink $1.
expect_follow() {
	capture /tmp/follow.raw "$1"
	ratio=$(awk -v a="$(rms /tmp/follow.raw)" -v b="$direct" 'BEGIN { printf "%.3f", a / b }')
	echo "$2: ratio $ratio (expect 0.501)"
	awk -v r="$ratio" 'BEGIN { exit !(r > 0.49 && r < 0.51) }' || fail "$2: level ratio $ratio"
}

echo "--- following the output device"
# PulseAudio switches an idle sink to the rate of whoever records it, as capture did.
unload_sink() { pactl unload-module "$(pactl list short modules | awk -v s="sink_name=$1" '{ for (i = 3; i <= NF; i++) if ($i == s) print $1 }')"; }
unload_sink real44
pactl load-module module-null-sink sink_name=real44 rate=44100 >/dev/null
start_soundman -c /work/gain.yaml
wait_restart real 48000
pactl set-default-sink real44
wait_restart real44 44100
expect_follow real44 "another default sink"
unload_sink real44
wait_restart real 48000
expect_follow real "output device removed"
stop_soundman
printf 'output_device: gone\n' >/tmp/gone.yaml
pactl load-module module-null-sink sink_name=gone >/dev/null
start_soundman -c /tmp/gone.yaml
sleep 1
unload_sink gone
for _ in $(seq 50); do kill -0 "$sm" 2>/dev/null || break; sleep 0.1; done
! kill -0 "$sm" 2>/dev/null || fail "soundman keeps running without its chosen output device"
! wait "$sm" || fail "no error although the chosen output device was removed"
grep -qF 'output device \"gone\" disconnected' "$log" || fail "unexpected error"
[[ $(pactl get-default-sink) == real ]] || fail "default sink not restored: $(pactl get-default-sink)"
echo "chosen output device removed: exits"

# With a chosen device, another default sink is left alone, and must not be captured.
printf 'output_device: real\n' >/tmp/fixed.yaml
start_soundman -c /tmp/fixed.yaml
pactl load-module module-null-sink sink_name=aside >/dev/null
pactl set-default-sink aside
sleep 2
[[ $(pactl get-default-sink) == aside ]] || fail "the user's default sink was overridden"
capture /tmp/aside.raw real
level=$(rms /tmp/aside.raw)
echo "other default sink with a chosen device: RMS $level (expect 0)"
awk -v l="$level" 'BEGIN { exit !(l < 0.001) }' || fail "soundman captured another sink"
kill -TERM "$sm"
wait "$sm" || fail "soundman exited with an error"
[[ $(pactl get-default-sink) == aside ]] || fail "the user's default sink was not kept on exit"
pactl set-default-sink real
unload_sink aside

echo "--- restart after a crash"
[[ $want_backend == pulse ]] && pactl load-module module-null-sink sink_name=other >/dev/null
start_soundman -c /work/gain.yaml
sleep 1
if [[ $want_backend == pulse ]]; then
	! "$sm_bin" run -c /work/gain.yaml -socket /tmp/second/s.sock >/tmp/second.log 2>&1 || fail "a second instance took over the virtual sink"
	grep -q 'soundman is running' /tmp/second.log || fail "second instance: $(cat /tmp/second.log)"
	pactl list short sinks | grep -q soundman || fail "the second instance removed the virtual sink in use"
fi
kill -KILL "$sm"
wait "$sm" || true
sleep 1
if [[ $want_backend == pulse ]]; then
	pactl list short sinks | grep -q soundman || fail "expected a leftover virtual sink"
fi
start_soundman -c /work/gain.yaml -stats 1s
wait_restart real 48000
[[ $(pactl list short sinks | grep -c soundman) == 1 ]] || fail "more than one virtual sink"
expect_follow real "after a crash"
stop_soundman
if [[ $want_backend == pulse ]]; then
	unload_sink other
fi

echo "--- online on/off"
start_soundman -c /work/gain.yaml
"$sm_bin" status | grep -q '^state=enabled ' || fail "status: $("$sm_bin" status)"
"$sm_bin" disable >/dev/null
expect_level "disabled via CLI" 1.000
"$sm_bin" enable >/dev/null
expect_level "enabled via CLI" 0.501
kill -USR1 "$sm"
expect_level "toggled via SIGUSR1" 1.000
"$sm_bin" status | grep -q '^state=bypassed ' || fail "status after SIGUSR1: $("$sm_bin" status)"

# Switch back and forth while a tone plays: the crossfades must not cause underruns.
# Only this window is judged; the end of a stream can glitch independently of soundman.
sox -n -r 48000 -c 2 -t wav - synth 10 sine 1000 vol 0.5 2>/dev/null | paplay &
player=$!
sleep 3.5
before=$(underruns)
for i in $(seq 10); do
	if ((i % 2)); then "$sm_bin" toggle >/dev/null; else kill -USR1 "$sm"; fi
	sleep 0.3
done
sleep 0.5
after=$(underruns)
wait "$player"
echo "toggled 10 times during playback: underruns $before -> $after"
((after == before)) || fail "$((after - before)) underruns while toggling during playback"
stop_soundman
[ ! -e "$XDG_RUNTIME_DIR/soundman.sock" ] || fail "control socket left behind after exit"

echo "--- diagnostics"
# stat_of prints a counter of the running instance.
stat_of() { "$sm_bin" status | sed -n "s/.* $1=\([0-9]*\).*/\1/p"; }
# wait_log waits up to $2 seconds until soundman has logged $1.
wait_log() {
	for _ in $(seq $(($2 * 10))); do grep -q "$1" "$log" && return; sleep 0.1; done
	fail "soundman did not log: $1"
}
wav_rms() { sox "$1" -n stat 2>&1 | awk '/RMS     amplitude/{print $3}'; }
play_tone() { sox -n -r 48000 -c 2 -t wav - synth "$1" sine 1000 vol "$2" 2>/dev/null | paplay & player=$!; }

# Both sides of the pipeline are recorded, across the whole run.
rm -rf /tmp/rec
start_soundman -c /work/gain.yaml -record /tmp/rec
play_tone 5 0.5
wait "$player"
sleep 1
stop_soundman
grep "recording saved" "$log" || fail "no recording saved"
grep -q "recording saved.*\"max_callback_ms\":[0-9]" "$log" || fail "no callback time logged"
ratio=$(awk -v a="$(wav_rms /tmp/rec/out.wav)" -v b="$(wav_rms /tmp/rec/in.wav)" 'BEGIN { printf "%.3f", a / b }')
echo "recording: out/in ratio $ratio (expect about 0.501)"
awk -v r="$ratio" 'BEGIN { exit !(r > 0.48 && r < 0.52) }' || fail "recorded level ratio $ratio"
! grep -q "only silence is captured\|audio stopped" "$log" || fail "unfounded warning"

# Go's preemption signal must not interrupt PipeWire's data thread.
if [[ $want_backend == pipewire ]]; then
	start_soundman -c /work/gain.yaml
	sleep 1
	threads=0
	for t in "/proc/$sm/task/"*; do
		grep -q "^data-loop" "$t/comm" || continue
		threads=$((threads + 1))
		# SIGURG is signal 23: bit 22 of the mask, so the sixth hex digit from the right.
		grep -q "^SigBlk:.*[4-7c-f][0-9a-f]\{5\}$" "$t/status" || fail "SIGURG is not blocked: $(grep SigBlk "$t/status")"
	done
	((threads > 0)) || fail "no data thread found: $(cat "/proc/$sm/task/"*/comm)"
	echo "SIGURG is blocked in $threads data thread(s)"
	stop_soundman
fi

# A chosen buffer size, larger than the latency allows for by itself.
printf 'buffer_frames: 2048\nchain: [{type: gain, db: -6}]\n' >/tmp/buffer.yaml
start_soundman -c /tmp/buffer.yaml
expect_level "buffer_frames 2048" 0.501
grep "buffer size" "$log" || fail "the buffer size was not logged"
! grep -q "does not use the requested buffer size" "$log" || fail "buffer_frames 2048 was not granted"
stop_soundman
if [[ $want_backend == pipewire ]]; then # rounded down to a power of two
	printf 'buffer_frames: 3000\n' >/tmp/buffer.yaml
	start_soundman -c /tmp/buffer.yaml
	wait_log "does not use the requested buffer size.*\"requested\":3000," 5
	stop_soundman
fi

# An output device chosen by its description.
pactl load-module module-null-sink sink_name=desk rate=48000 sink_properties=device.description=DeskSpeakers >/dev/null
printf 'output_device: DeskSpeakers\nchain: [{type: gain, db: -6}]\n' >/tmp/desk.yaml
start_soundman -c /tmp/desk.yaml
wait_restart desk 48000
expect_follow desk "output device by description"
stop_soundman
pactl load-module module-null-sink sink_name=desk2 rate=48000 sink_properties=device.description=DeskSpeakers >/dev/null
! timeout 10 "$sm_bin" run -c /tmp/desk.yaml >/tmp/several.log 2>&1 || fail "an ambiguous description was accepted"
grep -q "several sinks" /tmp/several.log || fail "ambiguous description: $(cat /tmp/several.log)"
unload_sink desk
unload_sink desk2

# Not being scheduled for a while is noticed.
start_soundman -c /work/gain.yaml
play_tone 10 0.5
sleep 4
missed=overloads
[[ $want_backend == pipewire ]] && missed=discontinuities
before=$(stat_of $missed)
kill -STOP "$sm"
sleep 1
kill -CONT "$sm"
sleep 2
after=$(stat_of $missed)
echo "stopped for 1 s: $missed $before -> $after; $("$sm_bin" status)"
((after > before)) || fail "$missed did not increase"
wait "$player"
stop_soundman

# Applications that play only silence, as opposed to nothing playing.
start_soundman -c /work/gain.yaml
play_tone 30 0
wait_log "only silence is captured" 20
kill "$player" 2>/dev/null || true
wait "$player" || true
stop_soundman
start_soundman -c /work/gain.yaml
sleep 13
! grep -q "only silence is captured\|audio stopped" "$log" || fail "warning although nothing plays"
echo "silence: warned about only while playing"

# A device that stops taking audio. PipeWire resumes a suspended sink that is in use.
if [[ $server == pulseaudio ]]; then
	play_tone 14 0.5
	sleep 3
	pactl suspend-sink real 1
	wait_log "audio stopped" 6
	pactl suspend-sink real 0
	wait_log "audio is flowing again" 3
	wait "$player"
	echo "suspended output device: reported, and its recovery"
fi
stop_soundman

if [[ $phase == all ]]; then
	soak
fi
echo "PASS"
