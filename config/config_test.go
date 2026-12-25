package config

import (
	"os"
	"strings"
	"testing"

	"github.com/moznion/soundman/dsp"
)

func TestParseExample(t *testing.T) {
	data, err := os.ReadFile("../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := cfg.BuildChain()
	if err != nil {
		t.Fatal(err)
	}
	// 6 stages in the file, one bypassed.
	if chain.Len() != 5 {
		t.Errorf("chain length = %d, want 5", chain.Len())
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SampleRate != RateAuto || cfg.Channels != 2 || cfg.VirtualSink != "soundman" || cfg.BufferFrames != 1024 || cfg.Backend != "auto" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestSampleRate(t *testing.T) {
	for yaml, want := range map[string]struct {
		rate    Rate
		nominal int
	}{
		"sample_rate: auto":  {RateAuto, 48000},
		"sample_rate: 44100": {44100, 44100},
	} {
		cfg, err := Parse([]byte(yaml))
		if err != nil {
			t.Errorf("%s: %v", yaml, err)
			continue
		}
		if cfg.SampleRate != want.rate || cfg.NominalRate() != want.nominal {
			t.Errorf("%s: got %v (nominal %d), want %v", yaml, cfg.SampleRate, cfg.NominalRate(), want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown type":    {"chain: [{type: reverb}]", "unknown processor type"},
		"missing type":    {"chain: [{freq: 100}]", "missing \"type\""},
		"bad freq":        {"chain: [{type: peaking, freq: 99999}]", "freq"},
		"bad ratio":       {"chain: [{type: compressor, ratio: 0.5}]", "ratio"},
		"zero rate":       {"sample_rate: 0", "sample_rate"},
		"low rate":        {"sample_rate: 4000", "sample_rate"},
		"bad rate":        {"sample_rate: fast", `must be "auto" or a number`},
		"bad channels":    {"channels: 6", "channels"},
		"small buffer":    {"buffer_frames: 0", "buffer_frames"},
		"large buffer":    {"buffer_frames: 8192", "buffer_frames"},
		"bad backend":     {"backend: alsa", "backend must be one of auto, pipewire, pulse"},
		"bad mix":         {"chain: [{type: gain, db: 1, mix: 3}]", "mix"},
		"stage typo":      {"chain: [{type: compressor, treshold_db: -40}]", `unknown key "treshold_db" (did you mean "threshold_db"?)`},
		"band typo":       {"chain: [{type: eq, bands: [{type: peaking, freq: 1000, gian_db: 3}]}]", `"gian_db" (did you mean "gain_db"?)`},
		"top-level typo":  {"sample_rat: 44100", "sample_rat"},
		"bypassed typo":   {"chain: [{type: gain, dbb: 3, bypass: true}]", `"dbb"`},
		"no suggestion":   {"chain: [{type: limiter, something_else: 1}]", "valid keys: ceiling_db, release_ms, type, bypass, mix"},
		"merge list typo": {"chain: [{type: eq, bands: [{<<: [{type: peaking, freq: 500, gian_db: 9}]}]}]", `"gian_db"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestErrorReportsLine(t *testing.T) {
	_, err := Parse([]byte("chain:\n  - type: gain\n    db: 1\n  - type: compressor\n    ratio: 2\n    atack_ms: 5\n"))
	if err == nil || !strings.Contains(err.Error(), "line 6") || !strings.Contains(err.Error(), `"attack_ms"`) {
		t.Errorf("got %v", err)
	}
}

func TestCustomProcessorKeysChecked(t *testing.T) {
	// Factories that decode into a map accept arbitrary keys; struct-based ones are checked.
	dsp.Register("test-map", func(decode dsp.Decoder) (dsp.Processor, error) {
		var m map[string]any
		if err := decode(&m); err != nil {
			return nil, err
		}
		return dsp.NewGain(0), nil
	})
	if _, err := Parse([]byte("chain: [{type: test-map, anything: 1}]")); err != nil {
		t.Errorf("map-based factory rejected keys: %v", err)
	}
}

func TestBuildChainAtLowerRate(t *testing.T) {
	cfg, err := Parse([]byte(`
sample_rate: 48000
chain:
  - { type: lowpass, freq: 20000 }
  - type: eq
    mix: 0.5
    bands:
      - { type: highshelf, freq: 10000, gain_db: 3 }
      - { type: peaking, freq: 1000, gain_db: -2 }
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, rate := range []int{8000, 16000, 44100, 96000} {
		chain, err := cfg.BuildChainAt(rate)
		if err != nil {
			t.Errorf("%d Hz: %v", rate, err)
			continue
		}
		buf := make([]float32, 2*rate)
		buf[0], buf[1] = 1, 1
		chain.Process(buf)
		for _, v := range buf[len(buf)-100:] {
			if !(v > -1e-3 && v < 1e-3) {
				t.Errorf("%d Hz: impulse response does not decay: %v", rate, v)
				break
			}
		}
	}
	// The configuration itself must still be valid at its own rate.
	if _, err := Parse([]byte("sample_rate: 16000\nchain:\n  - { type: lowpass, freq: 10000 }\n")); err == nil {
		t.Error("a filter above the configured Nyquist frequency was accepted")
	}
}
