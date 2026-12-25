package diag

import (
	"bufio"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/moznion/soundman/internal/wav"
)

// recordSeconds is how much of the most recent audio a recorder keeps.
const recordSeconds = 60

// Recorder keeps the most recent audio on both sides of the pipeline in memory, so
// that audio callbacks never wait for a file. AddIn and AddOut may run concurrently.
type Recorder struct {
	rate, channels int
	in, out        track
	maxCallback    atomic.Int64 // nanoseconds, see noteCallback
}

// track is a ring of samples, written at pos.
type track struct {
	ring []float32
	pos  int
	full bool
}

// NewRecorder returns a recorder, or nil if dir is empty, which means not to record.
func NewRecorder(dir string) *Recorder {
	if dir == "" {
		return nil
	}
	return &Recorder{}
}

// Prepare makes room for audio at rate. It must not run while audio flows. Audio from
// before is kept unless the rate changed.
func (r *Recorder) Prepare(rate, channels int) {
	if r.rate == rate && r.channels == channels {
		return
	}
	n := recordSeconds * rate * channels
	r.rate, r.channels = rate, channels
	r.in, r.out = track{ring: make([]float32, n)}, track{ring: make([]float32, n)}
	// Touch the memory now: page faults could delay audio callbacks.
	for i := range r.in.ring {
		r.in.ring[i], r.out.ring[i] = 0, 0
	}
}

// noteCallback keeps the longest time that an audio callback took.
func (r *Recorder) noteCallback(d time.Duration) {
	for {
		cur := r.maxCallback.Load()
		if int64(d) <= cur || r.maxCallback.CompareAndSwap(cur, int64(d)) {
			return
		}
	}
}

// MaxCallbackMs returns the longest time that a callback of a Tap took. r may be nil.
func (r *Recorder) MaxCallbackMs() float64 {
	if r == nil {
		return 0
	}
	return float64(r.maxCallback.Load()) / 1e6
}

// AddIn stores captured audio.
func (r *Recorder) AddIn(samples []float32) { r.in.add(samples) }

// AddOut stores played audio.
func (r *Recorder) AddOut(samples []float32) { r.out.add(samples) }

func (t *track) add(samples []float32) {
	for len(samples) > 0 {
		k := copy(t.ring[t.pos:], samples)
		samples = samples[k:]
		if t.pos += k; t.pos == len(t.ring) {
			t.pos, t.full = 0, true
		}
	}
}

// latest returns the samples from the oldest to the newest.
func (t *track) latest() []float32 {
	if !t.full {
		return t.ring[:t.pos]
	}
	return append(append([]float32{}, t.ring[t.pos:]...), t.ring[:t.pos]...)
}

// Save writes the recording, if any, to dir and logs the outcome, with attrs added. It
// must not run while audio flows. r may be nil.
func (r *Recorder) Save(log *slog.Logger, dir string, attrs ...any) {
	if r == nil || r.rate == 0 {
		return
	}
	if err := r.save(dir); err != nil {
		log.Error("saving the recording failed", "err", err)
		return
	}
	log.Info("recording saved", append([]any{"dir", dir}, attrs...)...)
}

// save writes in.wav and out.wav to dir. It must not run while audio flows.
func (r *Recorder) save(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, t := range map[string]*track{"in.wav": &r.in, "out.wav": &r.out} {
		a := &wav.Audio{SampleRate: r.rate, Channels: r.channels, Samples: t.latest()}
		if err := writeRecording(filepath.Join(dir, name), a); err != nil {
			return err
		}
	}
	return nil
}

func writeRecording(path string, a *wav.Audio) (err error) {
	// Only for the user: it holds whatever was playing.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: writing to the user-specified directory is the purpose
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	w := bufio.NewWriter(f)
	if err := wav.Encode(w, a, wav.F32); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return w.Flush()
}

const (
	// minGapFrames is the shortest run of digital silence that counts as a gap.
	minGapFrames = 32
	// maxGapSec is the longest one; beyond it, a pause is more likely.
	maxGapSec = 0.2
	// gapEdge (-60 dBFS) is how loud audio must be cut off for a gap. Real pauses fade.
	gapEdge = 1e-3
)

// GapDetector finds short stretches of digital silence that cut into audio.
type GapDetector struct {
	level float32 // peak of the last frame that was not silent
	zeros int     // silent frames since
}

// Count returns how many gaps ended within the interleaved samples.
func (g *GapDetector) Count(samples []float32, channels, rate int) int {
	gaps := 0
	for ; len(samples) >= channels; samples = samples[channels:] {
		var peak float32
		for _, s := range samples[:channels] {
			peak = max(peak, float32(math.Abs(float64(s))))
		}
		if peak == 0 {
			g.zeros++
			continue
		}
		if g.level >= gapEdge && g.zeros >= minGapFrames && float64(g.zeros) <= maxGapSec*float64(rate) {
			gaps++
		}
		g.level, g.zeros = peak, 0
	}
	return gaps
}
