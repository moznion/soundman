package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/moznion/soundman/internal/wav"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sineWAV(t *testing.T, path string, rate, channels int, amp float64) {
	t.Helper()
	a := &wav.Audio{SampleRate: rate, Channels: channels, Samples: make([]float32, rate*channels)}
	for i := range a.Samples {
		a.Samples[i] = float32(amp * math.Sin(2*math.Pi*1000*float64(i/channels)/float64(rate)))
	}
	if err := writeWAV(path, a, wav.F32); err != nil {
		t.Fatal(err)
	}
}

func TestProcessFileAppliesChain(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cfg.yaml")
	writeFile(t, cfg, "chain:\n  - type: gain\n    db: -6\n")
	in, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "out.wav")
	sineWAV(t, in, 44100, 2, 0.5)

	inLv, outLv, err := processFile(cfg, in, out, processOptions{format: "s24", blockFrames: 480})
	if err != nil {
		t.Fatal(err)
	}
	if d := outLv.RMSDB - inLv.RMSDB; math.Abs(d+6) > 0.01 {
		t.Errorf("RMS change = %.3f dB, want -6", d)
	}
	got, err := readWAV(out)
	if err != nil {
		t.Fatal(err)
	}
	// The file's rate and format win over the config defaults and the input encoding.
	if got.SampleRate != 44100 || got.Channels != 2 || got.Format != wav.S24 {
		t.Errorf("unexpected output header: rate=%d ch=%d fmt=%s", got.SampleRate, got.Channels, got.Format)
	}
}

func TestProcessFileBlockSizeIndependent(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	sineWAV(t, in, 48000, 2, 0.9)

	var outputs [][]float32
	for _, block := range []int{1, 333, 4096} {
		out := filepath.Join(dir, "out.wav")
		if _, _, err := processFile("../../examples/config.yaml", in, out, processOptions{blockFrames: block}); err != nil {
			t.Fatal(err)
		}
		a, err := readWAV(out)
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, a.Samples)
	}
	for i := 1; i < len(outputs); i++ {
		if !slices.Equal(outputs[0], outputs[i]) {
			t.Errorf("output %d differs from output 0", i)
		}
	}
}

func TestProcessFileErrors(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	sineWAV(t, in, 48000, 1, 0.5)
	out := filepath.Join(dir, "out.wav")
	cfg := "../../examples/config.yaml"
	for name, tc := range map[string]struct {
		cfg, in string
		opts    processOptions
	}{
		"missing input": {cfg, filepath.Join(dir, "nope.wav"), processOptions{blockFrames: 480}},
		"bad format":    {cfg, in, processOptions{format: "mp3", blockFrames: 480}},
		"bad block":     {cfg, in, processOptions{blockFrames: 0}},
		"missing cfg":   {filepath.Join(dir, "nope.yaml"), in, processOptions{blockFrames: 480}},
	} {
		if _, _, err := processFile(tc.cfg, tc.in, out, tc.opts); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
