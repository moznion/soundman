// Command soundman applies an equalizer/compressor chain to the system audio output.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/dsp"
	"github.com/moznion/soundman/pipeline"
)

const usage = `Usage:
  soundman run -c <config.yaml> [-stats 1m] [-bypass] [-record dir] [-socket path]
                                      process system audio
  soundman enable|disable|toggle [-socket path]
                                      switch processing of a running instance on/off (crossfaded)
  soundman reload [-socket path]      reload the chain of a running instance from its config
  soundman status [-socket path]      show the state of a running instance
  soundman validate -c <config.yaml>  check a configuration file
  soundman process -c <config.yaml> [-format s16|s24|s32|f32|f64] [-block frames] <in.wav> <out.wav>
                                      apply the chain to a WAV file
  soundman types                      list available processor types
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd := os.Args[1]; {
	case slices.Contains(controlCommands, cmd):
		err = controlCommand(cmd, os.Args[2:])
	case cmd == "run":
		slog.SetDefault(newLogger(os.Stderr))
		if err := run(os.Args[2:]); err != nil {
			slog.Error("soundman failed", "err", err)
			os.Exit(1)
		}
	case cmd == "validate":
		err = validate(os.Args[2:])
	case cmd == "process":
		err = process(os.Args[2:])
	case cmd == "types":
		for _, t := range dsp.Types() {
			fmt.Println(t)
		}
	case cmd == "-h", cmd == "--help", cmd == "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "soundman:", err)
		os.Exit(1)
	}
}

// newLogger returns the logger of the run command, which writes one JSON object per line.
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

func configFlag(name string, args []string) (string, error) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	path := fs.String("c", "", "path to the configuration file")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if *path == "" {
		return "", fmt.Errorf("%s: -c <config> is required", name)
	}
	return *path, nil
}

func validate(args []string) error {
	path, err := configFlag("validate", args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	fmt.Printf("ok: %d stage(s), sample rate %s, %d ch\n", len(cfg.Chain), cfg.SampleRate, cfg.Channels)
	return nil
}

func run(args []string) error {
	// Register before any slow startup work: the default action of SIGUSR1 is to
	// terminate, so a toggle key pressed while starting would kill the process.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(sigs)

	fs := flag.NewFlagSet("run", flag.ExitOnError)
	configPath := fs.String("c", "", "path to the configuration file")
	statsInterval := fs.Duration("stats", time.Minute, "interval for logging buffer and glitch statistics (0 disables)")
	bypass := fs.Bool("bypass", false, "start with processing bypassed")
	recordDir := fs.String("record", "", "directory to save the last minute of captured and played audio to on exit")
	socket := fs.String("socket", defaultSocketPath(), "control socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *configPath
	if path == "" {
		return errors.New("run: -c <config> is required")
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	chain, err := cfg.BuildChain()
	if err != nil {
		return err
	}

	latency := time.Duration(cfg.LatencyMs * float64(time.Millisecond))
	opts := pipelineOptions(cfg, cfg.NominalRate(), 0)
	opts.Bypass = *bypass
	p, err := pipeline.New(chain, opts)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctl := &controller{configPath: path, stream: cfg, p: p}
	l, err := listenControl(*socket)
	if err != nil {
		return err
	}
	// Close synchronously so the socket file is gone before the process exits.
	defer l.Close() //nolint:errcheck // shutting down; serveControl may have closed it already
	go serveControl(ctx, l, ctl)
	go handleSignals(ctx, ctl, sigs)
	go monitorGlitches(ctx, p)
	if *statsInterval > 0 {
		go logStats(ctx, p, *statsInterval)
	}
	defer func() {
		s := p.Stats()
		slog.Info("stopped", "dropped_frames", s.Dropped, "starved_frames", s.Starved, "underruns", s.Underruns)
	}()

	slog.Info("starting", "config", path, "stages", chain.Len(), "rate", cfg.SampleRate, "latency_ms", cfg.LatencyMs,
		"drift_compensation", cfg.DriftCompensation, "state", stateName(*bypass), "socket", *socket)
	return runBackend(ctx, cfg, latency, *recordDir, p, ctl.prepare)
}

// pipelineOptions returns the options for a stream at rate. The buffer holds
// latency_ms, but at least minTarget frames.
func pipelineOptions(cfg *config.Config, rate, minTarget int) pipeline.Options {
	target := max(int(cfg.LatencyMs/1000*float64(rate)), minTarget)
	return pipeline.Options{
		Channels:   cfg.Channels,
		SampleRate: rate,
		// Allow up to 4x the target latency to absorb jitter before dropping old audio.
		CapacityFrames:    max(4*target, pipeline.MinCapacity(target)),
		DriftCompensation: cfg.DriftCompensation,
		TargetFrames:      target,
		CrossfadeFrames:   int(crossfade.Seconds() * float64(rate)),
	}
}

// crossfade is the transition time when the chain is replaced or processing toggled.
const crossfade = 30 * time.Millisecond

// handleSignals maps SIGHUP to reload and SIGUSR1 to toggle, e.g. for key bindings.
func handleSignals(ctx context.Context, c *controller, sigs <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case sig := <-sigs:
			cmd := "reload"
			if sig == syscall.SIGUSR1 {
				cmd = "toggle"
			}
			_, _ = c.handle(cmd) // outcomes are logged by the controller
		}
	}
}

// counter is a named cumulative count of glitches.
type counter struct {
	name  string
	value int64
}

// valueOf returns the value of the counter called name, or 0 if there is none: the
// backend, and so the set of counters, is only settled a moment after the start.
func valueOf(counters []counter, name string) int64 {
	for _, c := range counters {
		if c.name == name {
			return c.value
		}
	}
	return 0
}

// round1 rounds x to one decimal place.
func round1(x float64) float64 { return math.Round(x*10) / 10 }

// logStats periodically logs the pipeline state. Counters are reported as deltas
// since the previous line, so any non-zero value marks an audible glitch in that period.
// heap_kib and goroutines are current values; a steady climb across lines is a leak.
func logStats(ctx context.Context, p *pipeline.Pipeline, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	prev, prevBackend := p.Stats(), backendStats()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s, rt := p.Stats(), readRuntimeStats()
		level := slog.LevelInfo
		if s.Dropped != prev.Dropped || s.Underruns != prev.Underruns {
			level = slog.LevelWarn
		}
		backend := backendStats()
		var backendAttrs []any
		for _, c := range backend {
			delta := c.value - valueOf(prevBackend, c.name)
			if delta != 0 {
				level = slog.LevelWarn
			}
			backendAttrs = append(backendAttrs, c.name, delta)
		}
		slog.Log(ctx, level, "stats", append([]any{
			"buffered_ms", round1(bufferedMs(s)),
			"correction_ppm", round1(s.RatioPPM),
			"dropped_frames", s.Dropped - prev.Dropped,
			"starved_frames", s.Starved - prev.Starved,
			"underruns", s.Underruns - prev.Underruns,
			"heap_kib", rt.HeapKiB,
			"goroutines", rt.Goroutines,
		}, backendAttrs...)...)
		prev, prevBackend = s, backend
	}
}
