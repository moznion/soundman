// Package dsp provides allocation-free audio processors (equalizer filters,
// compressor, limiter, gain) and a Chain that applies them in order.
//
// All processors operate on interleaved float32 buffers in place. Processors
// assume finite input of sane magnitude; a Chain enforces that before every
// stage, so feed audio from untrusted sources through a Chain.
package dsp

import "fmt"

// maxSample bounds the input to every stage (+120 dBFS). Within it, all accepted
// parameter ranges keep filter states and envelopes finite.
const maxSample = 1e6

// Processor is the interface every effect implements.
type Processor interface {
	// Prepare is called once the sample rate and channel count are known.
	// Implementations compute coefficients and allocate state here.
	Prepare(sampleRate float64, channels int) error
	// Process processes an interleaved buffer in place.
	// It must not allocate in steady state.
	Process(buf []float32)
	// Reset clears internal state such as filter history and envelopes.
	Reset()
}

// Chain applies processors in order. A Chain is itself a Processor, so chains can be nested.
type Chain struct {
	stages []Processor
}

// NewChain returns a chain that applies stages in the given order.
func NewChain(stages ...Processor) *Chain {
	return &Chain{stages: stages}
}

// Append adds a stage to the end of the chain.
func (c *Chain) Append(p Processor) {
	c.stages = append(c.stages, p)
}

// Len returns the number of stages.
func (c *Chain) Len() int {
	return len(c.stages)
}

func (c *Chain) Prepare(sampleRate float64, channels int) error {
	if sampleRate <= 0 {
		return fmt.Errorf("invalid sample rate: %v", sampleRate)
	}
	if channels <= 0 {
		return fmt.Errorf("invalid channel count: %d", channels)
	}
	for i, s := range c.stages {
		if err := s.Prepare(sampleRate, channels); err != nil {
			return fmt.Errorf("stage %d: %w", i, err)
		}
	}
	return nil
}

// Process applies the stages in order. Before each stage, NaN samples are replaced
// with silence and others clamped to ±maxSample: a single NaN or Inf (e.g. from an
// application playing float audio, or from many gain stages overflowing) would
// otherwise poison filter and envelope state until the chain is reset.
func (c *Chain) Process(buf []float32) {
	for _, s := range c.stages {
		sanitize(buf)
		s.Process(buf)
	}
}

func sanitize(buf []float32) {
	for i, v := range buf {
		switch {
		case v != v: // NaN
			buf[i] = 0
		case v > maxSample:
			buf[i] = maxSample
		case v < -maxSample:
			buf[i] = -maxSample
		}
	}
}

// checkPrepared panics on a processor used before a successful Prepare, which
// would otherwise loop forever stepping through the buffer by zero channels.
func checkPrepared(channels int, name string) {
	if channels <= 0 {
		panic("dsp: " + name + ".Process called before a successful Prepare")
	}
}

func (c *Chain) Reset() {
	for _, s := range c.stages {
		s.Reset()
	}
}

// Mix blends the output of Inner with the unprocessed input (dry/wet).
// Wet is in the range [0, 1]; 1 means fully processed.
type Mix struct {
	Inner Processor
	Wet   float64

	dry []float32 // one sub-block, allocated in Prepare
}

// mixBlockFrames is the sub-block size Mix processes in, so that its scratch buffer
// has a fixed size and Process never allocates, whatever the block size.
const mixBlockFrames = 256

func (m *Mix) Prepare(sampleRate float64, channels int) error {
	if !inRange(m.Wet, 0, 1) {
		return fmt.Errorf("mix must be within [0, 1]: %v", m.Wet)
	}
	if channels > 0 {
		m.dry = make([]float32, mixBlockFrames*channels)
	}
	return m.Inner.Prepare(sampleRate, channels)
}

func (m *Mix) Process(buf []float32) {
	if len(m.dry) == 0 {
		panic("dsp: Mix.Process called before a successful Prepare")
	}
	wet := float32(m.Wet)
	for len(buf) > 0 {
		n := min(len(buf), len(m.dry))
		block, dry := buf[:n], m.dry[:n]
		copy(dry, block)
		m.Inner.Process(block)
		for i := range block {
			block[i] = dry[i] + (block[i]-dry[i])*wet
		}
		buf = buf[n:]
	}
}

func (m *Mix) Reset() {
	m.Inner.Reset()
}
