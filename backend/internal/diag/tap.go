package diag

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/moznion/soundman/pipeline"
)

// Tap passes audio to and from a pipeline, for a backend with separate capture and
// playback callbacks, and observes it. It serves a single run of the streams.
type Tap struct {
	p              *pipeline.Pipeline
	rec            *Recorder // nil unless recording
	rate, channels int

	gaps      GapDetector // only touched by Push
	inputGaps *atomic.Int64

	pushes, pulls atomic.Int64
	heard         atomic.Bool
	block         atomic.Int64 // frames of the largest Push since the last Check

	// Only touched by Check:
	lastPushes, lastPulls int64
	progress              int64
	checks                int
}

// NewTap returns a Tap for streams at rate. Gaps in the captured audio are added to
// inputGaps. rec may be nil; it must not be in use by another Tap anymore.
func NewTap(p *pipeline.Pipeline, rec *Recorder, inputGaps *atomic.Int64, rate, channels int) *Tap {
	if rec != nil {
		rec.Prepare(rate, channels)
	}
	return &Tap{p: p, rec: rec, rate: rate, channels: channels, inputGaps: inputGaps}
}

// Push hands captured audio to the pipeline and reports whether it has any sound.
func (t *Tap) Push(samples []float32) (audible bool) {
	start := time.Now()
	t.block.Store(max(t.block.Load(), int64(len(samples)/t.channels)))
	t.p.Push(samples)
	if g := t.gaps.Count(samples, t.channels, t.rate); g > 0 {
		t.inputGaps.Add(int64(g))
	}
	if t.rec != nil {
		t.rec.AddIn(samples)
	}
	for _, s := range samples {
		if s != 0 {
			audible = true
			t.heard.Store(true)
			break
		}
	}
	t.pushes.Add(1)
	t.noteCallback(start)
	return audible
}

// Pull fills samples with audio to play.
func (t *Tap) Pull(samples []float32) {
	start := time.Now()
	t.p.Pull(samples)
	if t.rec != nil {
		t.rec.AddOut(samples)
	}
	t.pulls.Add(1)
	t.noteCallback(start)
}

func (t *Tap) noteCallback(start time.Time) {
	if t.rec != nil {
		t.rec.noteCallback(time.Since(start))
	}
}

// CheckBlock logs once, when the streams have settled, how many frames are captured at a
// time, as a warning if that is not what was requested. requested is 0 if it was not
// chosen by the user. Call it right before Check.
func (t *Tap) CheckBlock(log *slog.Logger, requested int) {
	const settled = 3
	if t.checks > settled {
		return
	}
	got := int(t.block.Swap(0))
	if got == 0 { // nothing captured yet
		return
	}
	if t.checks++; t.checks != settled {
		return
	}
	t.checks++
	// Resampling makes the size vary a little.
	if diff := got - requested; requested > 0 && max(diff, -diff) > requested/16 {
		log.Warn("the sound server does not use the requested buffer size", "requested", requested, "actual", got)
		return
	}
	log.Info("buffer size", "buffer_frames", got)
}

// Check updates h. Audio only counts as flowing if it is both captured and played.
// playing reports whether other applications play to the virtual sink.
func (t *Tap) Check(h *Health, now time.Time, playing func() bool) {
	pushes, pulls := t.pushes.Load(), t.pulls.Load()
	if pushes != t.lastPushes && pulls != t.lastPulls {
		t.lastPushes, t.lastPulls = pushes, pulls
		t.progress++
	}
	h.Check(now, t.progress, t.heard.Load(), playing)
}
