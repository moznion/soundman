package pipeline

import (
	"math"
	"testing"
)

// TestRecoversFromStalls injects scheduling hiccups like those seen in soak tests:
// one side stops for a while, then catches up in a single burst. Afterwards the
// controller must settle back without repeated underruns or a wound-up correction.
func TestRecoversFromStalls(t *testing.T) {
	if raceEnabled {
		t.Skip("single-goroutine simulation; run without -race")
	}
	const (
		rate       = 48000.0
		target     = 1440
		pushFrames = 360
		pullFrames = 480
		drift      = 100.0 // ppm
		stallAt    = 120.0
		seconds    = 300.0
	)
	for _, tc := range []struct {
		name    string
		stallMs float64
		capture bool // stall the capture side (else playback)
	}{
		{"capture stall 100ms", 100, true},
		{"capture stall 300ms", 300, true},
		{"playback stall 100ms", 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newResampled(t, 1, target, 4*target)
			in := audible(pushFrames)
			out := make([]float32, pullFrames)
			prodRate := rate * (1 + drift*1e-6)
			stallEnd := stallAt + tc.stallMs/1000
			tPush, tPull := 0.0, 0.0
			var after Stats
			var maxDev float64
			for tPull < seconds {
				// During a capture stall nothing is delivered; once it ends, the server hands
				// over the backlog at once (every push due before "now" runs back to back).
				pushHeld := tc.capture && tPush >= stallAt && tPull < stallEnd
				if tPush <= tPull && !pushHeld {
					p.Push(in)
					tPush += pushFrames / prodRate
					continue
				}
				if !tc.capture && tPull >= stallAt && tPull < stallEnd {
					tPull = stallEnd // playback stall: no pulls, time passes
					continue
				}
				p.Pull(out)
				tPull += pullFrames / rate
				if tPull >= stallAt+60 {
					if after == (Stats{}) {
						after = p.Stats()
					}
					maxDev = math.Max(maxDev, math.Abs(p.Stats().RatioPPM-drift))
				}
			}
			end := p.Stats()
			// Sanity check that underruns are observable at all: a capture stall longer
			// than the buffered audio must run the FIFO dry.
			if tc.capture && end.Underruns == 0 {
				t.Errorf("no underrun recorded for the stall itself")
			}
			if u := end.Underruns - after.Underruns; u != 0 {
				t.Errorf("%d underruns from 60 s after the stall onwards", u)
			}
			if maxDev > 300 {
				t.Errorf("correction still %v ppm away from the drift 60 s after the stall", maxDev)
			}
			t.Logf("underruns total %d (after recovery %d), dropped %d, max deviation after recovery %.1f ppm",
				end.Underruns, end.Underruns-after.Underruns, end.Dropped, maxDev)
		})
	}
}

// audible returns a constant non-silent input. Silent input would hide underruns,
// which are not counted right after silence (see silenceThreshold).
func audible(frames int) []float32 {
	in := make([]float32, frames)
	for i := range in {
		in[i] = 0.5
	}
	return in
}
