package diag

import (
	"bytes"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moznion/soundman/dsp"
	"github.com/moznion/soundman/pipeline"
)

func newTap(t *testing.T, rec *Recorder, gaps *atomic.Int64) *Tap {
	t.Helper()
	const rate, channels = 48000, 2
	chain := dsp.NewChain()
	if err := chain.Prepare(rate, channels); err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(chain, pipeline.Options{Channels: channels, SampleRate: rate, CapacityFrames: 4096})
	if err != nil {
		t.Fatal(err)
	}
	return NewTap(p, rec, gaps, rate, channels)
}

func TestTapObservesAudio(t *testing.T) {
	var gaps atomic.Int64
	rec := NewRecorder("dir")
	tap := newTap(t, rec, &gaps)
	loud := constant(0.5, 256)
	if !tap.Push(loud) || tap.Push(make([]float32, 256)) || !tap.Push(loud) {
		t.Error("audible buffers are not told from silent ones")
	}
	if n := gaps.Load(); n != 1 {
		t.Errorf("%d gaps, want 1", n)
	}
	out := make([]float32, 256)
	tap.Pull(out)
	if out[0] != 0.5 {
		t.Errorf("played %v", out[0])
	}
	if in, played := len(rec.in.latest()), len(rec.out.latest()); in != 3*256 || played != 256 {
		t.Errorf("recorded %d captured and %d played samples", in, played)
	}
}

// Audio has stopped as soon as one of the two directions has.
func TestTapStall(t *testing.T) {
	for name, tc := range map[string]struct {
		push, pull bool
		want       bool
	}{
		"both flow":        {true, true, false},
		"playback stopped": {true, false, true},
		"capture stopped":  {false, true, true},
	} {
		var gaps atomic.Int64
		var buf bytes.Buffer
		tap := newTap(t, nil, &gaps)
		h := &Health{Log: slog.New(slog.NewTextHandler(&buf, nil)), Stalled: "stalled", Silent: "silent"}
		now := time.Now()
		h.Started(now)
		for range 20 {
			if tc.push {
				tap.Push(constant(0.5, 64))
			}
			if tc.pull {
				tap.Pull(make([]float32, 64))
			}
			now = now.Add(500 * time.Millisecond)
			tap.Check(h, now, func() bool { return true })
		}
		if got := strings.Contains(buf.String(), "msg=stalled"); got != tc.want {
			t.Errorf("%s: log %q", name, buf.String())
		}
	}
}

func TestTapBlockSize(t *testing.T) {
	for name, tc := range map[string]struct {
		requested int
		want      string
	}{
		"not chosen": {0, "level=INFO msg=\"buffer size\" buffer_frames=512"},
		"granted":    {512, "level=INFO msg=\"buffer size\" buffer_frames=512"},
		"resampled":  {513, "level=INFO msg=\"buffer size\" buffer_frames=512"},
		"refused":    {700, "level=WARN msg=\"the sound server does not use the requested buffer size\" requested=700 actual=512"},
	} {
		var gaps atomic.Int64
		var buf bytes.Buffer
		tap := newTap(t, nil, &gaps)
		log := slog.New(slog.NewTextHandler(&buf, nil))
		tap.CheckBlock(log, tc.requested) // nothing captured yet
		tap.Push(make([]float32, 2*2048)) // the size at the start does not matter
		for range 10 {
			tap.CheckBlock(log, tc.requested)
			tap.Push(make([]float32, 2*512))
		}
		if n := strings.Count(buf.String(), "\n"); n != 1 || !strings.Contains(buf.String(), tc.want) {
			t.Errorf("%s: log %q", name, buf.String())
		}
	}
}

func TestTapTimesCallbacksWhenRecording(t *testing.T) {
	var gaps atomic.Int64
	rec := NewRecorder("dir")
	newTap(t, rec, &gaps).Push(constant(0.5, 4096))
	if rec.MaxCallbackMs() <= 0 {
		t.Error("the callback was not timed")
	}
	if ms := NewRecorder("").MaxCallbackMs(); ms != 0 {
		t.Errorf("%v ms without a recorder", ms)
	}
}

func constant(v float32, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = v
	}
	return s
}
