package main

import (
	"path/filepath"
	"testing"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/pipeline"
)

// A Bluetooth headset drops to 16 kHz while its microphone is in use and returns to
// 44.1 kHz afterwards. Processing has to keep up, including with reloads in between.
func TestPrepareFollowsDeviceRate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	writeFile(t, path, "sample_rate: 44100\nchain:\n  - { type: gain, db: -6 }\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := cfg.BuildChain()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(chain, pipelineOptions(cfg, cfg.NominalRate(), 0))
	if err != nil {
		t.Fatal(err)
	}
	c := &controller{configPath: path, stream: cfg, p: p}

	prepare := func(rate, bufferFrames int) {
		t.Helper()
		if err := c.prepare(rate, bufferFrames); err != nil {
			t.Fatalf("prepare(%d, %d): %v", rate, bufferFrames, err)
		}
		// Large device buffers must not starve the pipeline.
		in, out := make([]float32, 2*bufferFrames), make([]float32, 2*bufferFrames)
		for i := range in {
			in[i] = 0.5
		}
		before := p.Stats()
		for range 200 {
			p.Push(in)
			p.Pull(out)
		}
		s := p.Stats()
		if s.SampleRate != rate {
			t.Errorf("pipeline runs at %d Hz, want %d", s.SampleRate, rate)
		}
		if s.Underruns != before.Underruns || s.Dropped != before.Dropped {
			t.Errorf("%d Hz, %d frames: glitches: %+v", rate, bufferFrames, s)
		}
	}

	prepare(44100, 512)
	prepare(16000, 512)
	// 10 kHz is above the Nyquist frequency of the current rate, but not of the configured one.
	writeFile(t, path, "sample_rate: 44100\nchain:\n  - { type: gain, db: -6 }\n  - { type: highshelf, freq: 10000, gain_db: 3 }\n")
	if _, err := c.handle("reload"); err != nil {
		t.Fatalf("reload at a lower rate: %v", err)
	}
	if n := len(c.stream.Chain); n != 2 {
		t.Errorf("the reloaded chain is not kept for the next restart: %d stage(s)", n)
	}
	prepare(16000, 2048)
	prepare(44100, 512)
}

// With an automatic rate every device is processed at its own rate, above or below the
// nominal one, and a reload keeps the rate of the current device.
func TestPrepareAutoRate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	writeFile(t, path, "sample_rate: auto\nchain:\n  - { type: lowpass, freq: 20000 }\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := cfg.BuildChain()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(chain, pipelineOptions(cfg, cfg.NominalRate(), 0))
	if err != nil {
		t.Fatal(err)
	}
	c := &controller{configPath: path, stream: cfg, p: p}
	for _, rate := range []int{44100, 96000, 16000, 48000} {
		if err := c.prepare(rate, 512); err != nil {
			t.Fatalf("prepare(%d): %v", rate, err)
		}
		if _, err := c.handle("reload"); err != nil {
			t.Fatalf("reload at %d Hz: %v", rate, err)
		}
		if got := p.Stats().SampleRate; got != rate {
			t.Errorf("pipeline runs at %d Hz, want %d", got, rate)
		}
	}
}
