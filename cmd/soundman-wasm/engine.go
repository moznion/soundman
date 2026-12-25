package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/dsp"
	"github.com/moznion/soundman/pipeline"
)

const (
	channels = 2 // the page always converts audio to stereo
	// maxFrames is the largest block accepted by process. Web Audio uses 128 frames.
	maxFrames = 4096
	crossfade = 30 * time.Millisecond // same as the run command
)

var errNotStarted = errors.New("the engine is not started")

// engine runs a chain on audio blocks. Input and output share one clock, so the
// pipeline is a plain FIFO that is emptied by every block and adds no latency.
type engine struct {
	p    *pipeline.Pipeline
	rate int
}

// buildChain builds the chain of a YAML configuration for a stereo stream at rate.
// The other settings are validated but unused, since the browser owns the devices.
func buildChain(yaml []byte, rate int) (*dsp.Chain, error) {
	cfg, err := config.Parse(yaml)
	if err != nil {
		return nil, err
	}
	cfg.Channels = channels
	return cfg.BuildChainAt(rate)
}

// start prepares the engine for a stream at rate, with an empty chain.
func (e *engine) start(rate int) error {
	if rate < 8000 || rate > 768000 {
		return fmt.Errorf("unsupported sample rate: %d", rate)
	}
	chain, err := buildChain(nil, rate)
	if err != nil {
		return err
	}
	p, err := pipeline.New(chain, pipeline.Options{
		Channels:        channels,
		SampleRate:      rate,
		CapacityFrames:  maxFrames,
		CrossfadeFrames: int(crossfade.Seconds() * float64(rate)),
	})
	if err != nil {
		return err
	}
	e.p, e.rate = p, rate
	return nil
}

// load replaces the chain, crossfading from the old one. On error the old one stays.
func (e *engine) load(yaml []byte) error {
	if e.p == nil {
		return errNotStarted
	}
	chain, err := buildChain(yaml, e.rate)
	if err != nil {
		return err
	}
	e.p.SetChain(chain)
	return nil
}

func (e *engine) setBypass(bypass bool) {
	if e.p != nil {
		e.p.SetBypass(bypass)
	}
}

// process writes the processed version of in to out (same length, interleaved).
func (e *engine) process(in, out []float32) {
	if e.p == nil {
		clear(out)
		return
	}
	e.p.Push(in)
	e.p.Pull(out)
}
