package main

import (
	"bufio"
	"flag"
	"fmt"
	"math"
	"os"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/internal/wav"
)

// levels summarizes a signal for quick comparison and regression checks.
type levels struct {
	PeakDB  float64
	RMSDB   float64
	Clipped int // samples with |x| > 1
}

func measure(samples []float32) levels {
	var peak, sum float64
	var clipped int
	for _, s := range samples {
		a := math.Abs(float64(s))
		peak = max(peak, a)
		sum += a * a
		if a > 1 {
			clipped++
		}
	}
	db := func(x float64) float64 { return 20 * math.Log10(max(x, 1e-10)) }
	rms := 0.0
	if len(samples) > 0 {
		rms = math.Sqrt(sum / float64(len(samples)))
	}
	return levels{PeakDB: db(peak), RMSDB: db(rms), Clipped: clipped}
}

type processOptions struct {
	format      string // empty keeps the input format
	blockFrames int
}

// processFile applies the configured chain to a WAV file, feeding it in fixed-size
// blocks like a live stream would.
func processFile(cfgPath, inPath, outPath string, opts processOptions) (in, out levels, err error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return in, out, err
	}
	audio, err := readWAV(inPath)
	if err != nil {
		return in, out, err
	}
	format := audio.Format
	if opts.format != "" {
		if format, err = wav.ParseFormat(opts.format); err != nil {
			return in, out, err
		}
	}
	if opts.blockFrames <= 0 {
		return in, out, fmt.Errorf("block size must be positive: %d", opts.blockFrames)
	}

	// The file dictates the stream parameters, not the config.
	cfg.SampleRate, cfg.Channels = config.Rate(audio.SampleRate), audio.Channels
	chain, err := cfg.BuildChain()
	if err != nil {
		return in, out, fmt.Errorf("%s: %w", cfgPath, err)
	}

	in = measure(audio.Samples)
	block := opts.blockFrames * audio.Channels
	for i := 0; i < len(audio.Samples); i += block {
		chain.Process(audio.Samples[i:min(i+block, len(audio.Samples))])
	}
	out = measure(audio.Samples)

	return in, out, writeWAV(outPath, audio, format)
}

func readWAV(path string) (*wav.Audio, error) {
	f, err := os.Open(path) //nolint:gosec // G304: reading the user-specified input file is the purpose of this command
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // nothing to recover when closing a file opened read-only
	a, err := wav.Decode(bufio.NewReader(f))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return a, nil
}

func writeWAV(path string, a *wav.Audio, format wav.Format) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: writing the user-specified output file is the purpose of this command
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	w := bufio.NewWriter(f)
	if err := wav.Encode(w, a, format); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return w.Flush()
}

func process(args []string) error {
	fs := flag.NewFlagSet("process", flag.ExitOnError)
	cfgPath := fs.String("c", "", "path to the configuration file")
	format := fs.String("format", "", "output sample format: s16, s24, s32, f32, f64 (default: same as input)")
	blockFrames := fs.Int("block", 480, "frames per processing block (simulates the live stream's buffer size)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" || fs.NArg() != 2 {
		return fmt.Errorf("usage: soundman process -c <config.yaml> [-format f32] [-block 480] <in.wav> <out.wav>")
	}

	in, out, err := processFile(*cfgPath, fs.Arg(0), fs.Arg(1), processOptions{format: *format, blockFrames: *blockFrames})
	if err != nil {
		return err
	}
	fmt.Printf("        %9s %9s %8s\n", "peak dB", "RMS dB", "clipped")
	fmt.Printf("input   %9.2f %9.2f %8d\n", in.PeakDB, in.RMSDB, in.Clipped)
	fmt.Printf("output  %9.2f %9.2f %8d\n", out.PeakDB, out.RMSDB, out.Clipped)
	return nil
}
