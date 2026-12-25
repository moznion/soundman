// Package pipeline connects an audio capture callback to a playback callback
// through a DSP chain and a bounded FIFO.
//
// Capture and playback devices run on independent clocks, so over time the FIFO
// would slowly fill up or run dry. With drift compensation enabled, playback reads
// the FIFO through a variable-rate sinc interpolator whose speed is steered by a
// PI controller to hold the fill level at a target.
package pipeline

import (
	"errors"
	"math"
	"sync"

	"github.com/moznion/soundman/dsp"
)

// Controller tuning. The loop settles within about a minute, which keeps speed changes
// slow and small enough to be inaudible. The fill level legitimately wanders with the
// phase between capture and playback callbacks (their beat period grows as drift
// shrinks), so the loop is deliberately slow enough not to chase it: in simulation the
// residual wobble stays below ±500 ppm (< 1 cent).
const (
	fillSmoothingSec = 3.0      // averaging of the fill level, which jitters with callback sizes
	gainP            = 0.05     // speed correction per second of fill error
	gainI            = 0.000625 // gainP²/4: critically damped
	maxCorrection    = 0.002    // ±2000 ppm ≈ ±3.5 cents
	// integrateBandSec clamps the error fed to the integrator. Clock drift is learned
	// just the same (only more slowly while far off target), but large, short errors from
	// scheduling stalls and catch-up bursts cannot wind the integral up.
	integrateBandSec = 0.010
	// resyncFactor: a fill beyond this multiple of the target cannot come from drift or
	// callback jitter, only from a burst after a stall. The excess is dropped at once;
	// draining it by speeding up would raise latency and pitch for tens of seconds.
	resyncFactor = 2.5
	// silenceThreshold (-100 dBFS) separates digital silence from audio.
	silenceThreshold = 1e-5
)

// Options configures a Pipeline.
type Options struct {
	Channels   int
	SampleRate int
	// CapacityFrames bounds the FIFO; beyond it the oldest frames are dropped.
	CapacityFrames int
	// DriftCompensation enables adaptive resampling to hold the fill at TargetFrames.
	// When disabled, the pipeline is a plain FIFO that pads underruns with silence.
	DriftCompensation bool
	// TargetFrames is the buffered amount aimed for, and prebuffered before playback starts.
	// It sets the pipeline's contribution to latency. Only used with DriftCompensation.
	TargetFrames int
	// CrossfadeFrames is the length of the crossfade when the chain is replaced or
	// bypass is toggled. 0 switches instantly, which can click.
	CrossfadeFrames int
	// Bypass starts with processing bypassed, without a crossfade from the chain.
	Bypass bool
}

// Stats is a snapshot of the pipeline's state.
type Stats struct {
	Dropped    int64   // frames discarded because the FIFO was full
	Starved    int64   // frames of silence played because the FIFO was empty (including prebuffering)
	Underruns  int64   // times playback ran dry mid-audio (an audible gap) and restarted prebuffering
	Buffered   int     // frames currently buffered
	RatioPPM   float64 // current playback speed correction in parts per million
	SampleRate int     // rate the pipeline runs at
	Bypassed   bool    // processing is bypassed (requested state; the crossfade may still be running)
}

// Pipeline processes captured audio and buffers it for playback.
// Push and Pull may be called from different goroutines.
type Pipeline struct {
	opts    Options
	sw      *switcher
	scratch []float32 // only touched by Push

	mu    sync.Mutex
	ring  []float32
	r, n  int // read position and buffered amount, in frames
	stats Stats

	// Drift compensation state, guarded by mu.
	running    bool
	frac       float64 // fractional read position in [0, 1)
	ratio      float64 // input frames consumed per output frame
	avgFill    float64 // seconds
	integral   float64
	silentRun  int     // trailing captured frames that were digital silence
	fixedRatio float64 // tests only: bypasses the controller when non-zero
	kernel     [sincTaps]float64
}

// MinCapacity returns the smallest CapacityFrames accepted with drift compensation for a target.
func MinCapacity(targetFrames int) int {
	return 2 * (targetFrames + sincTaps)
}

// New creates a pipeline. chain must already be prepared for the stream's sample
// rate and channel count.
func New(chain *dsp.Chain, opts Options) (*Pipeline, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	p := &Pipeline{
		opts:  opts,
		sw:    newSwitcher(chain, opts.Channels, opts.SampleRate, opts.CrossfadeFrames, opts.Bypass),
		ring:  make([]float32, opts.CapacityFrames*opts.Channels),
		ratio: 1,
	}
	return p, nil
}

// Reconfigure restarts the pipeline with an empty buffer for a stream with other
// parameters, such as another sample rate. chain must be prepared for them. The
// counters and the bypass state are kept; opts.Bypass is ignored. Push, Pull and
// SetChain must not run meanwhile; the other methods may.
func (p *Pipeline) Reconfigure(chain *dsp.Chain, opts Options) error {
	if err := opts.validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opts = opts
	p.sw.reconfigure(chain, opts.Channels, opts.SampleRate, opts.CrossfadeFrames)
	p.ring = make([]float32, opts.CapacityFrames*opts.Channels)
	p.r, p.n = 0, 0
	p.running = false
	p.frac, p.ratio, p.avgFill, p.integral, p.silentRun = 0, 1, 0, 0, 0
	return nil
}

func (opts *Options) validate() error {
	switch {
	case opts.Channels <= 0:
		return errors.New("pipeline: channels must be positive")
	case opts.SampleRate <= 0:
		return errors.New("pipeline: sample rate must be positive")
	case opts.CapacityFrames <= 0:
		return errors.New("pipeline: capacity must be positive")
	case opts.DriftCompensation && opts.TargetFrames <= 0:
		return errors.New("pipeline: target must be positive with drift compensation")
	case opts.DriftCompensation && opts.CapacityFrames < MinCapacity(opts.TargetFrames):
		return errors.New("pipeline: capacity must be at least twice the target (plus interpolation margin)")
	case opts.CrossfadeFrames < 0:
		return errors.New("pipeline: crossfade must not be negative")
	}
	return nil
}

// SetChain replaces the processing chain (e.g. on config reload), crossfading from
// the old one. The new chain must already be prepared and must not be in use elsewhere.
// It is safe to call from any goroutine.
func (p *Pipeline) SetChain(c *dsp.Chain) {
	p.sw.configured.Store(c)
}

// SetBypass enables or disables processing, crossfading between the processed and
// unprocessed signal. The chain is kept and resumes from a settled state.
// It is safe to call from any goroutine.
func (p *Pipeline) SetBypass(bypass bool) {
	p.sw.bypass.Store(bypass)
}

// Bypassed reports whether processing is bypassed.
func (p *Pipeline) Bypassed() bool {
	return p.sw.bypass.Load()
}

// Push processes captured interleaved samples and enqueues them.
// When the FIFO is full, the oldest frames are dropped to bound latency.
func (p *Pipeline) Push(in []float32) {
	ch := p.opts.Channels
	in = in[:len(in)-len(in)%ch]
	if cap(p.scratch) < len(in) {
		p.scratch = make([]float32, len(in))
	}
	buf := p.scratch[:len(in)]
	p.sw.process(in, buf)

	lastAudible := -1 // index of the last frame with sound, measured before processing
	for i := len(in) - 1; i >= 0; i-- {
		if math.Abs(float64(in[i])) > silenceThreshold {
			lastAudible = i / ch
			break
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	capacity := p.opts.CapacityFrames
	frames := len(buf) / ch
	if lastAudible < 0 {
		p.silentRun += frames
	} else {
		p.silentRun = frames - 1 - lastAudible
	}
	if frames > capacity {
		buf = buf[(frames-capacity)*ch:]
		p.stats.Dropped += int64(frames - capacity)
		frames = capacity
	}
	if over := p.n + frames - capacity; over > 0 {
		p.r = (p.r + over) % capacity
		p.n -= over
		p.stats.Dropped += int64(over)
	}
	w := (p.r + p.n) % capacity
	k := copy(p.ring[w*ch:], buf)
	copy(p.ring, buf[k:])
	p.n += frames

	if p.opts.DriftCompensation && p.running {
		target := p.opts.TargetFrames + sincTaps
		if float64(p.n) > resyncFactor*float64(target) {
			excess := p.n - target
			p.r = (p.r + excess) % capacity
			p.n = target
			p.stats.Dropped += int64(excess)
			p.avgFill = p.fillSec(float64(p.n))
		}
	}
}

// Pull fills out with playback samples, padding with silence when not enough is buffered.
func (p *Pipeline) Pull(out []float32) {
	ch := p.opts.Channels
	frames := len(out) / ch
	clear(out[frames*ch:])

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opts.DriftCompensation {
		before := p.n
		p.pullResampled(out[:frames*ch])
		// The fill falls steadily during a pull and jumps on each push. Sampling it at
		// pull boundaries aliases that sawtooth into a slow wander; the midpoint is the
		// time-weighted mean over the pull.
		p.updateRatio(frames, float64(before+p.n)/2)
	} else {
		p.pullDirect(out[:frames*ch])
	}
}

func (p *Pipeline) pullDirect(out []float32) {
	ch, capacity := p.opts.Channels, p.opts.CapacityFrames
	m := min(len(out)/ch, p.n)
	k := copy(out[:m*ch], p.ring[p.r*ch:])
	copy(out[k:m*ch], p.ring)
	p.r = (p.r + m) % capacity
	p.n -= m
	if rest := out[m*ch:]; len(rest) > 0 {
		clear(rest)
		p.stats.Starved += int64(len(rest) / ch)
	}
}

func (p *Pipeline) pullResampled(out []float32) {
	ch, capacity := p.opts.Channels, p.opts.CapacityFrames
	for f := 0; f < len(out); f += ch {
		frame := out[f : f+ch]
		if !p.running {
			if p.n < p.opts.TargetFrames+sincTaps {
				clear(frame)
				p.stats.Starved++
				continue
			}
			p.running = true
			p.frac = 0
			p.avgFill = p.fillSec(float64(p.n))
		}
		// The kernel needs sincTaps frames, plus up to two more consumed by this step.
		if p.n < sincTaps+2 {
			p.running = false
			// Running dry right after silence is a source going idle (an app stopped and
			// the sink suspends), not a glitch anyone can hear.
			if p.silentRun < p.opts.TargetFrames {
				p.stats.Underruns++
			}
			clear(frame)
			p.stats.Starved++
			continue
		}

		kernelAt(p.frac, &p.kernel)
		for c := range ch {
			var acc float64
			idx := p.r
			for j := range sincTaps {
				acc += float64(p.ring[idx*ch+c]) * p.kernel[j]
				if idx++; idx == capacity {
					idx = 0
				}
			}
			frame[c] = float32(acc)
		}

		p.frac += p.ratio
		adv := int(p.frac)
		p.frac -= float64(adv)
		p.r = (p.r + adv) % capacity
		p.n -= adv
	}
}

// fillSec converts a buffered amount beyond the interpolation margin to seconds.
func (p *Pipeline) fillSec(buffered float64) float64 {
	return (buffered - sincTaps) / float64(p.opts.SampleRate)
}

// updateRatio runs one PI controller step after pulling frames, given the mean fill during the pull.
func (p *Pipeline) updateRatio(frames int, meanFill float64) {
	if p.fixedRatio != 0 {
		p.ratio = p.fixedRatio
		return
	}
	if !p.running || frames == 0 {
		return // keep the integral: it holds the learned clock drift across underruns
	}
	dt := float64(frames) / float64(p.opts.SampleRate)
	p.avgFill += (p.fillSec(meanFill) - p.avgFill) * (1 - math.Exp(-dt/fillSmoothingSec))
	errSec := p.avgFill - float64(p.opts.TargetFrames)/float64(p.opts.SampleRate)

	clamped := math.Max(-integrateBandSec, math.Min(integrateBandSec, errSec))
	limit := maxCorrection / gainI
	p.integral = math.Max(-limit, math.Min(limit, p.integral+clamped*dt))
	correction := gainP*errSec + gainI*p.integral
	p.ratio = 1 + math.Max(-maxCorrection, math.Min(maxCorrection, correction))
}

// Stats returns a snapshot of counters and state.
func (p *Pipeline) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Buffered = p.n
	s.SampleRate = p.opts.SampleRate
	s.RatioPPM = (p.ratio - 1) * 1e6
	s.Bypassed = p.Bypassed()
	return s
}
