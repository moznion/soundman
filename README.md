# soundman

A Go library and CLI that applies a chain of effects (equalizer, compressor, etc.) to the system audio output.

**[Try the demo in your browser](https://moznion.github.io/soundman/)**: apply the effects to a built-in sample, an audio file or the microphone, with nothing to install. See [Browser demo](#browser-demo) for supported browsers and differences from the CLI.

soundman supports PulseAudio and PipeWire on Linux, and Core Audio on macOS 14.2 or later. It connects to PipeWire through pipewire-pulse (default build) or the native API (built with `-tags pipewire`).

## How it works

```
[apps] → [virtual sink "soundman" (set as the default)]
                  │ record the monitor
                  ▼
          [dsp.Chain: applies effects in config file order]
                  │ play
                  ▼
           [actual output device]
```

On exit (SIGINT / SIGTERM), soundman removes the virtual sink and restores the original default sink.

### Linux backends

Choose one with `backend` in the config (default: `auto`). macOS always uses Core Audio and ignores this setting.

| `backend` | Connection | Build |
|---|---|---|
| `pulse` | PulseAudio protocol. Works with both PulseAudio and pipewire-pulse | Pure Go (no cgo) |
| `pipewire` | Native libpipewire API. Does not need pipewire-pulse | Requires `-tags pipewire` |
| `auto` | Native PipeWire if available, otherwise `pulse` | Either |

The native build requires cgo and the libpipewire-0.3 development package (Debian/Ubuntu: `libpipewire-0.3-dev`, Fedora: `pipewire-devel`).

```sh
CGO_ENABLED=1 go install -tags pipewire github.com/moznion/soundman/cmd/soundman@latest
```

The native backend differs as follows:

- The virtual sink is an `Audio/Sink` node owned by soundman, so it disappears with the process even after a crash (no leftover `module-null-sink`)
- The recording and playback streams are in the same node group, so both are processed in the same cycle on the output device's clock
- It switches the default sink through `default.configured.audio.sink` of the session manager (WirePlumber), and restores the original value (or unset state) on exit. A session manager is required

Both backends follow output device changes:

- With `output_device: default`, when you select another sink as the default (in the desktop sound settings or with `pactl set-default-sink`), soundman restarts automatically with that sink as the output and makes the virtual sink the default again. If the output device disappears, soundman switches to the device the sound server selects
- soundman does not switch to a newly connected device unless the sound server makes it the default. To switch, select it as the default
- `output_device` accepts a sink name (`pactl list short sinks`) or the description shown in the desktop sound settings (Description in `pactl list sinks`). If several sinks share the description, soundman reports an error; use the sink name instead
- If `output_device` names a device, soundman exits when that device disappears
- With `sample_rate: auto`, soundman also restarts automatically when the output device's rate changes
- During a restart, app audio may go directly to the output device unprocessed

`buffer_frames` (derived from `latency_ms` if left at the default 1024):

- For `pipewire`, this is the graph period requested from PipeWire (default: half of `latency_ms`). For `pulse`, it is the size of each chunk of recorded data (default: a quarter of `latency_ms`). `pipewire` rounds it down to a power of two, and a shorter period requested by another app takes precedence
- Increase it if the audio drops out. The pipeline buffer grows to twice `buffer_frames` even if `latency_ms` is shorter
- The actual value appears in the `buffer size` log line right after startup. soundman warns if it differs from the configured value
- An explicit 1024 cannot be distinguished from the default, so it is also treated as automatic

### macOS

On macOS, soundman uses no virtual device. It captures the audio of all processes except itself with a Core Audio Process Tap (macOS 14.2+). While tapped, the apps' own output is muted, and the processed audio is played on the actual output device. The tap and the output device are combined into one private aggregate device, so they run on the same clock.

```
[apps] ───(muted)───→ [output device]
     │ Process Tap                ▲
     ▼                            │ play
[dsp.Chain] ──────────────────────┘
```

- The default output device is not changed. The OS removes the tap and the aggregate device when the process exits, even after a crash
- On first launch, macOS asks for the "Screen & System Audio Recording" permission for the app that started soundman, such as your terminal. Startup waits until you allow it. If you deny it, the output is silent (you can change this in System Settings > Privacy & Security)
- With `output_device: default`, soundman restarts automatically when the default output changes (e.g. you connect headphones) or is disconnected. If you specify a device, soundman exits when that device is disconnected
- With `sample_rate: auto` (default), soundman uses the output device's current sample rate and does not change the device's settings. When the device changes, soundman adapts to the new device's rate
- If `sample_rate` is a number and the output device's rate differs, soundman changes the device to `sample_rate` and restores it on exit. Bluetooth devices and devices whose rate cannot be changed are left as they are, and audio is processed at the device's rate
- soundman restarts automatically when the output device's sample rate changes. While a Bluetooth headset's microphone is in use, the rate drops to a call rate such as 16kHz; soundman keeps processing at that rate and switches back when it recovers. Filters whose frequency is too high for the rate are lowered to near the upper limit
- `buffer_frames` is the number of frames in the output device's IO buffer (default 1024, about 21ms at 48kHz). Increase it if the audio drops out, especially over Bluetooth; decrease it to reduce latency. It is clamped to the range the device supports, and the actual value appears in the `output device` log line at startup. If `latency_ms` is shorter, the pipeline buffer grows to `buffer_frames`
- `output_device` accepts a device name shown in Audio MIDI Setup or a UID. `virtual_sink` is used only to name the tap and the aggregate device
- Building requires cgo (Xcode Command Line Tools). With `CGO_ENABLED=0`, `run` returns an error (`process` and others still work)

## Usage

```sh
go install github.com/moznion/soundman/cmd/soundman@latest

soundman validate -c examples/config.yaml   # validate a config file
soundman run -c examples/config.yaml        # run (-stats 1m: interval of the stats log, 0 disables it)
soundman types                              # list available effects
soundman process -c examples/config.yaml in.wav out.wav  # apply to a WAV file (no sound server needed)
soundman toggle                             # turn the running instance's effects on/off
```

Changes to `sample_rate`, `channels`, `latency_ms`, `buffer_frames`, `output_device`, `virtual_sink`, `drift_compensation` and `backend` require a restart.

### Toggling and reloading while running

You can control a running instance without stopping the audio. The virtual sink and streams stay in place; only the processing changes.

```sh
soundman disable   # disable effects (pass-through)
soundman enable    # enable effects
soundman toggle    # toggle (for key bindings; kill -USR1 <pid> also works)
soundman reload    # reload the chain from the config file (kill -HUP <pid> also works)
soundman status    # state=enabled|bypassed, buffer and dropout stats, heap size and goroutine count
```

- Switching uses a 30ms crossfade, so it does not click. A new chain first settles its filter state on the last 100ms of input, so there is no startup transient either
- `run -bypass` starts with effects disabled
- Control uses `$XDG_RUNTIME_DIR/soundman.sock` (mode 0600; on macOS, usually `$TMPDIR/soundman-<uid>/soundman.sock`). Change it with `-socket`, and use a separate path for each instance
  - Starting a second instance on the same path is an error (detected by a lock on `<socket>.lock`). A socket left by a crash is replaced on the next start. Files other than sockets are never overwritten
  - You must own the socket's directory, and other users must not be able to write to it (without `XDG_RUNTIME_DIR`, `$TMPDIR/soundman-<uid>` is created with mode 0700)

### Log format

`run` logs to stderr as JSON, one object per line (`time`, `level`, `msg` and a key per item). Errors that end the process, such as startup failures, use the same format. You can filter the logs with tools such as `jq`.

```sh
soundman run -c examples/config.yaml 2>&1 | jq -c 'select(.level != "INFO")'
```

Other subcommands print plain text.

### Clock drift compensation and stats log

The clocks of the virtual sink (recording) and the actual device (playback) differ slightly, so a simple buffer eventually overflows or runs dry, causing periodic dropouts. With `drift_compensation: true` (default), soundman smoothly adjusts the playback speed by up to ±0.2% (about ±3.5 cents) to keep the buffer at `latency_ms`. In simulations, audio stays continuous even with ±1000 ppm of drift, and the steady-state speed variation is about 0.2 cents.

By default, `run` logs stats every minute. A line with nonzero `dropped_frames` or `underruns` means that a dropout occurred, and is logged at WARN. `heap_kib` (Go heap live at the last GC; 0 until the first GC) and `goroutines` are current values; if they keep growing over a long run, there is a leak.

```json
{"time":"2026-01-01T12:00:00.000000+09:00","level":"INFO","msg":"stats","buffered_ms":31.2,"correction_ppm":17.9,"dropped_frames":0,"starved_frames":0,"underruns":0,"heap_kib":512,"goroutines":12}
```

`soundman status` shows the same values except `starved_frames` (event and frame counts are totals since startup).

- `buffered_ms`: current buffer level (target: `latency_ms`)
- `correction_ppm`: playback speed correction (≈ the difference between the two clocks)
- `starved_frames`: frames filled with silence (including prebuffering at startup and right after an app starts playing)
- `underruns`: times the buffer ran dry in the middle of audio (running dry after silence, i.e. an app stopped playing, is not counted)
- `dropped_frames`: discarded frames. If a scheduling delay delivers recorded data in a burst and the buffer exceeds 2.5 times the target, the excess is discarded immediately rather than slowly drained by speed adjustment

The meaning of the following values depends on the backend. Any nonzero value is logged at WARN.

- `overloads`: times processing could not keep up
  - macOS: reported by Core Audio
  - `pipewire`: audio loss reported by the output device's driver (only when built with PipeWire 1.0 or later headers; otherwise always 0)
  - `pulse`: playback data ran out (checked every 0.5 seconds, so repeated events within an interval count as one)
- `discontinuities` (except `pulse`): times the clock of the output device (the graph for `pipewire`) jumped while audio was playing
- `late_callbacks` (except `pulse`): times processing finished after the audio was due for output (the start of the next period for `pipewire`)
- `input_gaps`: times captured audio was cut off abnormally by a short silence (200ms or less). Gaps already present in the source audio are also counted

To investigate dropouts, use `run -record <dir>`. On exit, it saves the last 60 seconds of captured audio (`in.wav`) and output audio (`out.wav`) to `<dir>`, overwriting files with the same names. **The recordings include audio from every app that was playing.** On Linux, recording and playback run separately, so the two files are offset by the buffer length. The log line written on save also shows the longest callback time, `max_callback_ms`, and the smallest margin before the deadline, `min_margin_ms` (except `pulse`).

On macOS, one callback handles both recording and playback, so processing delays show up in `overloads`, `discontinuities` and `late_callbacks`, not in `underruns`. Dropouts after Core Audio, such as on the Bluetooth link, do not show up in any value, so all-zero stats do not guarantee that there were no dropouts.

### Audio problem warnings

Separately from the stats log (even with `-stats 0`), soundman logs problems as soon as they occur.

| Level | Message | Meaning |
|---|---|---|
| WARN | `audio glitch` | A stat above that indicates dropouts increased (shows the increase). Continuing glitches are grouped every 10 seconds |
| ERROR | `audio stopped` | Audio exchange with Core Audio or the sound server has stopped for 3 seconds or more while another app is playing. On recovery, `audio is flowing again` is logged at INFO |
| WARN | `only silence is captured` | No sound has been captured since startup although another app has been playing for 10 seconds or more. On macOS, the recording permission may be missing; on Linux, the app or the virtual sink may be muted (the app may also simply be playing silence) |
| WARN | `the buffer is small for a Bluetooth device` | macOS: `buffer_frames` is below 1024 with Bluetooth output |

### `process` command

Applies the config to a WAV file and shows the peak, RMS and clip count of the input and output. Use it to compare and tune configs.

- The sample rate and channel count come from the input file (the config values are ignored)
- `-format`: output format, one of `s16` `s24` `s32` `f32` `f64` (default: same as the input)
- `-block`: frames per processing block (default 480 = 10ms at 48kHz). The result does not depend on the block size

## Config file

See [examples/config.yaml](examples/config.yaml). Effects are applied in the order listed in `chain`.

| type | Parameters |
|---|---|
| `eq` | `bands: [{type, freq, gain_db, q}]` |
| `peaking` `lowshelf` `highshelf` `lowpass` `highpass` `notch` | `freq`, `gain_db`, `q` (default 0.707) |
| `compressor` | `threshold_db`, `ratio`, `attack_ms`, `release_ms`, `knee_db`, `makeup_db` |
| `limiter` | `ceiling_db`, `release_ms` |
| `gain` | `db` |

Every stage also accepts `bypass: true` (disable) and `mix` from 0 to 1 (dry/wet). Unknown keys (typos) are errors that show the line number and a suggestion.

```
chain[0] (compressor): line 3: unknown key "treshold_db" (did you mean "threshold_db"?)
```

Valid parameter ranges (out-of-range values, NaN and Inf are errors at load time):

| Parameter | Range |
|---|---|
| `freq` | 0 < freq < sample rate / 2 |
| `q` | 0.01 to 100 (0 or omitted: 0.707) |
| `gain_db` `db` `makeup_db` | -150 to +60 dB |
| `threshold_db` `ceiling_db` | -150 to 0 dB |
| `ratio` | 1 or more (`.inf` allowed) |
| `attack_ms` `release_ms` | 0 to 60000 |
| `knee_db` | 0 to 60 |
| `mix` | 0 to 1 |
| `sample_rate` | `auto` (default: the output device's rate) or 8000 to 768000. With `auto`, `freq` is checked against an upper limit of 48000 Hz |
| `latency_ms` | 1 to 2000 |
| `buffer_frames` | 32 to 4096 |

## Browser demo

[`web/`](web) is a page that runs the effects in the browser on a built-in sample, an audio file or the microphone. The DSP, config and pipeline packages are compiled to WebAssembly and run in an AudioWorklet. It differs from the CLI as follows:

- A browser cannot capture the system audio, so only `chain` has an effect; the other settings are validated but ignored
- Audio is processed at the browser's sample rate, regardless of `sample_rate`. Filters whose frequency is too high for that rate are lowered to near the upper limit
- Audio is always processed in stereo, even with `channels: 1`

The page requires a browser with AudioWorklet support, and must be served over HTTPS or from localhost. It has been tested only in Chromium, not in Safari or Firefox.

```sh
make web-serve   # build and serve at http://localhost:8000 (requires Python 3)
make web-test    # test the WebAssembly build (requires Node.js)
```

`.github/workflows/pages.yml` publishes the page to GitHub Pages on every push to `main`. In the repository settings, set Pages > Source to "GitHub Actions" first.

## Using as a library

```go
chain := dsp.NewChain(
	dsp.NewEqualizer(
		dsp.Band{Type: dsp.LowShelf, Freq: 100, GainDB: 3},
		dsp.Band{Type: dsp.Peaking, Freq: 3000, GainDB: -2, Q: 1.2},
	),
	dsp.NewCompressor(dsp.DefaultCompressorParams()),
	dsp.NewLimiter(-1, 50),
)
if err := chain.Prepare(48000, 2); err != nil { ... }
chain.Process(interleaved) // []float32, in place
```

To use your own effect from the config file, implement `dsp.Processor` and register it with `dsp.Register("name", factory)`.

## Testing

Run `make` to list the targets.

```sh
make check       # run everything from vet to cross-build below
make vet         # go vet
make lint        # golangci-lint (config: .golangci.yml)
make complexity  # check function complexity (config: cccc.toml, https://github.com/moznion/cccc)
make test-race   # unit tests + fuzz seed corpus (with the race detector)
make test        # the above + long drift compensation simulations (skipped with -race)
make cross-build # build for the same targets as CI (without cgo)
make vulncheck   # govulncheck
make fuzz FUZZTIME=5m  # run every fuzz target for 5 minutes each (default 30s); continues after a failure
make fuzz FUZZTIME=1m FUZZTARGET=FuzzDecode  # run a single target
make web-test    # test the browser demo's WebAssembly build (requires Node.js; not part of make check)
make e2e         # E2E + soak tests with PulseAudio / PipeWire (pipewire-pulse and native) on Docker (SOAK_SECONDS=60)
```

For each PR, CI (`.github/workflows/ci.yml`) runs the tests, lint, complexity check, browser demo tests and E2E tests above (120-second soak), cross-builds and govulncheck. Fuzzing (`fuzz.yml`) runs once a day, 5 minutes per target.

In the E2E environment, both sinks run on the same system clock, so real clock drift is not reproduced. The simulation tests in `pipeline` verify drift compensation.

| Fuzz target | Verified property |
|---|---|
| `dsp.FuzzProcessor` | With any accepted parameters, the output is always finite. The limiter never exceeds the ceiling. The compressor never amplifies beyond the makeup gain |
| `dsp.FuzzBlockSizeIndependence` | For any signal and any block split, the output is bit-identical |
| `config.FuzzParse` | No input causes a panic. An accepted config can always build and run a chain |
| `pipeline.FuzzAgainstModel` | For any Push/Pull sequence, the output matches a simple slice-based FIFO |
| `pipeline.FuzzResampled` | With drift compensation, for any Push/Pull sequence, the output is finite and within the interpolation kernel's bound, and the correction is within ±0.2% |
| `wav.FuzzDecode` | No byte sequence causes a panic or a huge allocation. Re-encoding and decoding a decoded result reproduces it exactly |

Failing inputs found by fuzzing are saved in `<package>/testdata/fuzz/` and then run as regression tests by `go test` (committing them is recommended).

## Packages

- `dsp`: Processor, Chain and the effects (pure Go, no allocation during Process)
- `config`: loads the YAML config and builds the chain
- `pipeline`: recording callback → chain → FIFO → (sinc interpolation with drift compensation) → playback callback
- `backend/pulse`: PulseAudio protocol backend (works with PulseAudio and PipeWire, no cgo)
- `backend/pipewire`: native PipeWire backend (cgo + libpipewire, enabled only with `-tags pipewire`)
- `backend/coreaudio`: Core Audio backend for macOS (Process Tap + aggregate device, cgo)
- `internal/wav`: reads and writes WAV (PCM 16/24/32-bit, float 32/64-bit)
- `cmd/soundman`: CLI
- `cmd/soundman-wasm`: WebAssembly build of the engine for the browser demo in `web/`

## Limitations and future work

- Latency is roughly 2 to 3 times `latency_ms` (recording, pipeline and playback buffers)
- Drift compensation has not been verified in long runs on real hardware (check in the stats log that `correction_ppm` is stable and `underruns` is 0)
- If the `pulse` backend crashes, the virtual sink remains. The next start with the `pulse` backend removes it and restores the default sink (unless another soundman is running). To remove it without starting soundman, run `pactl unload-module module-null-sink`
- The macOS Core Audio backend has no automated tests except for restart control and problem detection logic (CI does not handle real audio). Run `run` manually, check that no warnings such as `audio glitch` appear, and listen for dropouts
- On macOS, the control socket path must be at most 104 bytes
- Exporting a PipeWire filter-chain config is not implemented

## License

[MIT](LICENSE). `make web` writes the licenses of the code in the browser demo's WebAssembly binary to `web/licenses.txt`, which the page links to.
