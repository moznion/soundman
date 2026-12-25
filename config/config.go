// Package config loads soundman configuration files and builds DSP chains from them.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/moznion/soundman/dsp"
)

// Rate is a sample rate in Hz, or RateAuto.
type Rate int

// RateAuto, "auto" in the file, follows the sample rate of the output device.
const RateAuto Rate = 0

// autoNominalRate is what parameters are checked against when the rate is automatic.
const autoNominalRate = 48000

func (r Rate) String() string {
	if r == RateAuto {
		return "auto"
	}
	return strconv.Itoa(int(r))
}

// LogValue logs r as it is written in the file: "auto" or a number.
func (r Rate) LogValue() slog.Value {
	if r == RateAuto {
		return slog.StringValue(r.String())
	}
	return slog.IntValue(int(r))
}

func (r *Rate) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "auto" {
		*r = RateAuto
		return nil
	}
	var hz int
	if err := n.Decode(&hz); err != nil {
		return fmt.Errorf("line %d: sample_rate must be \"auto\" or a number: %q", n.Line, n.Value)
	}
	if hz < 8000 || hz > 768000 { // checked here because 0 means automatic from now on
		return fmt.Errorf("line %d: sample_rate must be \"auto\" or within [8000, 768000]: %d", n.Line, hz)
	}
	*r = Rate(hz)
	return nil
}

// Config is the top-level configuration.
type Config struct {
	SampleRate Rate    `yaml:"sample_rate"`
	Channels   int     `yaml:"channels"`
	LatencyMs  float64 `yaml:"latency_ms"`
	// BufferFrames is how much audio is transferred at a time: the output device's IO
	// buffer on macOS, the graph period or capture fragment on Linux, where the default
	// means to derive it from LatencyMs. Larger values add latency but give more slack.
	BufferFrames int `yaml:"buffer_frames"`
	// OutputDevice is the sink name/description (Linux) or device name/UID (macOS) that processed audio
	// is played to. Empty or "default" means the default output device.
	OutputDevice string `yaml:"output_device"`
	// VirtualSink is the name of the sink that applications play to. On macOS, where
	// audio is tapped instead, it only names the tap.
	VirtualSink string `yaml:"virtual_sink"`
	// DriftCompensation adapts the playback speed slightly (< 0.2%) so that the capture
	// and playback clocks drifting apart do not cause periodic dropouts.
	DriftCompensation bool `yaml:"drift_compensation"`
	// Backend selects how to talk to the sound server on Linux: "pipewire" (native, needs a
	// build with -tags pipewire), "pulse" (PulseAudio protocol, also served by
	// pipewire-pulse), or "auto" (native PipeWire when available, else pulse).
	Backend string  `yaml:"backend"`
	Chain   []Stage `yaml:"chain"`
}

// Backends lists the accepted values of Config.Backend.
var Backends = []string{"auto", "pipewire", "pulse"}

// Stage is one entry of the processing chain. Fields other than the common ones
// below are passed to the processor factory registered for Type.
type Stage struct {
	Type   string
	Bypass bool
	// Mix is the dry/wet ratio in [0, 1]; nil means fully wet.
	Mix *float64

	node yaml.Node
}

func (s *Stage) UnmarshalYAML(n *yaml.Node) error {
	var common struct {
		Type   string   `yaml:"type"`
		Bypass bool     `yaml:"bypass"`
		Mix    *float64 `yaml:"mix"`
	}
	if err := n.Decode(&common); err != nil {
		return err
	}
	if common.Type == "" {
		return fmt.Errorf("line %d: stage is missing \"type\"", n.Line)
	}
	s.Type, s.Bypass, s.Mix = common.Type, common.Bypass, common.Mix
	s.node = *n
	return nil
}

// Build constructs the processor for this stage.
func (s *Stage) Build() (dsp.Processor, error) {
	var keyErr error // already carries the offending key's line number
	decode := func(v any) error {
		if keyErr = checkKnownFields(&s.node, reflect.TypeOf(v), stageCommonKeys...); keyErr != nil {
			return keyErr
		}
		return s.node.Decode(v)
	}
	p, err := dsp.New(s.Type, decode)
	if err != nil {
		if keyErr != nil {
			return nil, err
		}
		return nil, fmt.Errorf("line %d: %w", s.node.Line, err)
	}
	if s.Mix != nil {
		p = &dsp.Mix{Inner: p, Wet: *s.Mix}
	}
	return p, nil
}

// Default returns a configuration with default values and an empty chain.
func Default() Config {
	return Config{
		SampleRate:        RateAuto,
		Channels:          2,
		LatencyMs:         30,
		BufferFrames:      1024,
		VirtualSink:       "soundman",
		DriftCompensation: true,
		Backend:           "auto",
	}
}

// Parse parses a YAML configuration, filling unspecified values with defaults.
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Load reads and parses a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the configuration path is supplied by the user
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Channels != 1 && c.Channels != 2 {
		return fmt.Errorf("channels must be 1 or 2: %d", c.Channels)
	}
	if !(c.LatencyMs >= 1 && c.LatencyMs <= 2000) { // also rejects NaN
		return fmt.Errorf("latency_ms must be within [1, 2000]: %v", c.LatencyMs)
	}
	if c.BufferFrames < 32 || c.BufferFrames > 4096 {
		return fmt.Errorf("buffer_frames must be within [32, 4096]: %d", c.BufferFrames)
	}
	if c.VirtualSink == "" {
		return errors.New("virtual_sink must not be empty")
	}
	if !slices.Contains(Backends, c.Backend) {
		return fmt.Errorf("backend must be one of %s: %q", strings.Join(Backends, ", "), c.Backend)
	}
	// Bypassed stages are skipped by BuildChain, but typos in them should still be reported.
	for i := range c.Chain {
		if s := &c.Chain[i]; s.Bypass {
			if _, err := s.Build(); err != nil {
				return fmt.Errorf("chain[%d] (%s): %w", i, s.Type, err)
			}
		}
	}
	// Build and prepare once so that parameter errors surface at load time.
	_, err := c.BuildChain()
	return err
}

// NominalRate is the configured sample rate, or a stand-in while it is automatic and
// the output device is not known yet.
func (c *Config) NominalRate() int {
	if c.SampleRate == RateAuto {
		return autoNominalRate
	}
	return int(c.SampleRate)
}

// BuildChain constructs a prepared processing chain, skipping bypassed stages.
func (c *Config) BuildChain() (*dsp.Chain, error) {
	return c.BuildChainAt(c.NominalRate())
}

// BuildChainAt is BuildChain for a stream that runs at another rate than NominalRate.
// Filters too high for a lower rate are moved just below its Nyquist frequency.
func (c *Config) BuildChainAt(sampleRate int) (*dsp.Chain, error) {
	chain := dsp.NewChain()
	for i := range c.Chain {
		s := &c.Chain[i]
		if s.Bypass {
			continue
		}
		p, err := s.Build()
		if err != nil {
			return nil, fmt.Errorf("chain[%d] (%s): %w", i, s.Type, err)
		}
		if sampleRate < c.NominalRate() {
			dsp.LimitFreq(p, 0.49*float64(sampleRate))
		}
		if err := p.Prepare(float64(sampleRate), c.Channels); err != nil {
			return nil, fmt.Errorf("chain[%d] (%s): %w", i, s.Type, err)
		}
		chain.Append(p)
	}
	return chain, nil
}
