package pipeline

import (
	"sync/atomic"

	"github.com/moznion/soundman/dsp"
)

// warmupSec is how much recent input a chain is run over before it is faded in,
// so its filters and envelopes start from a settled state instead of from zero.
const warmupSec = 0.1

// switcher applies the active chain and performs click-free transitions between
// chains (including bypass, represented as a nil chain).
//
// The requested state is set from any goroutine through atomics; transitions are
// carried out on the Push goroutine, the only one that runs chains.
type switcher struct {
	configured atomic.Pointer[dsp.Chain]
	bypass     atomic.Bool

	channels  int
	fadeLen   int // frames; 0 switches instantly
	current   *dsp.Chain
	next      *dsp.Chain
	fading    bool
	fadePos   int
	nextBuf   []float32
	history   []float32 // ring of recent raw input, for warming up the next chain
	histPos   int       // samples
	histFull  bool
	warmupBuf []float32
}

func newSwitcher(chain *dsp.Chain, channels, sampleRate, fadeFrames int, bypass bool) *switcher {
	s := &switcher{}
	s.bypass.Store(bypass)
	s.reconfigure(chain, channels, sampleRate, fadeFrames)
	return s
}

// reconfigure starts over with chain, without a transition, keeping the requested
// bypass state. process must not run meanwhile.
func (s *switcher) reconfigure(chain *dsp.Chain, channels, sampleRate, fadeFrames int) {
	s.channels, s.fadeLen = channels, fadeFrames
	s.configured.Store(chain)
	s.current = s.target()
	s.next, s.fading, s.fadePos = nil, false, 0
	s.history, s.warmupBuf, s.nextBuf = nil, nil, nil
	s.histPos, s.histFull = 0, false
	if fadeFrames > 0 {
		n := int(warmupSec*float64(sampleRate)) * channels
		s.history = make([]float32, n)
		s.warmupBuf = make([]float32, n)
		// Sized for any capture fragment up to the warm-up length, so that a
		// transition does not allocate on the capture callback.
		s.nextBuf = make([]float32, n)
	}
}

// target returns the chain that should be active now.
func (s *switcher) target() *dsp.Chain {
	if s.bypass.Load() {
		return nil
	}
	return s.configured.Load()
}

// process writes the processed version of in to out (same length).
func (s *switcher) process(in, out []float32) {
	if !s.fading {
		if t := s.target(); t != s.current {
			s.start(t)
		}
	}
	copy(out, in)
	if !s.fading {
		apply(s.current, out)
		s.remember(in)
		return
	}

	if cap(s.nextBuf) < len(in) {
		s.nextBuf = make([]float32, len(in))
	}
	nb := s.nextBuf[:len(in)]
	copy(nb, in)
	apply(s.current, out)
	apply(s.next, nb)

	// Linear crossfade: both paths carry the same, correlated signal, so their
	// sum stays at constant level.
	ch := s.channels
	for f := 0; f < len(out)/ch; f++ {
		g := float32(1)
		if s.fadePos < s.fadeLen {
			s.fadePos++
			g = float32(s.fadePos) / float32(s.fadeLen)
		}
		for c := range ch {
			i := f*ch + c
			out[i] += (nb[i] - out[i]) * g
		}
	}
	if s.fadePos >= s.fadeLen {
		s.current, s.next, s.fading = s.next, nil, false
	}
	s.remember(in)
}

// start begins a transition to t.
func (s *switcher) start(t *dsp.Chain) {
	if s.fadeLen == 0 {
		s.current = t
		return
	}
	if t != nil {
		// t may have run earlier (e.g. before a bypass); discard that stale state and
		// settle it on recent input so it fades in without a transient. This runs 100 ms
		// of audio through t once per transition, well under a millisecond of CPU for
		// typical chains, which the capture callback's slack easily absorbs.
		t.Reset()
		w := s.warmupBuf[:0]
		if s.histFull {
			w = append(w, s.history[s.histPos:]...)
		}
		w = append(w, s.history[:s.histPos]...)
		t.Process(w)
	}
	s.next, s.fading, s.fadePos = t, true, 0
}

// remember appends raw input to the warm-up history.
func (s *switcher) remember(in []float32) {
	if len(s.history) == 0 {
		return
	}
	if len(in) >= len(s.history) {
		copy(s.history, in[len(in)-len(s.history):])
		s.histPos, s.histFull = 0, true
		return
	}
	n := copy(s.history[s.histPos:], in)
	if n < len(in) {
		copy(s.history, in[n:])
		s.histFull = true
	}
	s.histPos = (s.histPos + len(in)) % len(s.history)
	if s.histPos == 0 {
		s.histFull = true
	}
}

func apply(c *dsp.Chain, buf []float32) {
	if c != nil {
		c.Process(buf)
	}
}
