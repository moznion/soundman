package pipeline

import (
	"math"
	"testing"

	"github.com/moznion/soundman/dsp"
)

func TestReconfigure(t *testing.T) {
	chainAt := func(rate float64) *dsp.Chain {
		c := dsp.NewChain(dsp.NewGain(-20))
		if err := c.Prepare(rate, 1); err != nil {
			t.Fatal(err)
		}
		return c
	}
	optsAt := func(rate int) Options {
		target := rate * 30 / 1000
		return Options{Channels: 1, SampleRate: rate, CapacityFrames: 4 * target, TargetFrames: target,
			DriftCompensation: true, CrossfadeFrames: target}
	}
	// peak plays one second of a 440 Hz tone and returns the peak of its second half.
	peak := func(p *Pipeline, rate int) (m float64) {
		in, out := make([]float32, 256), make([]float32, 256)
		for n := 0; n < rate; n += len(in) {
			for i := range in {
				in[i] = float32(math.Sin(2 * math.Pi * 440 * float64(n+i) / float64(rate)))
			}
			p.Push(in)
			p.Pull(out)
			if n > rate/2 {
				for _, v := range out {
					m = math.Max(m, math.Abs(float64(v)))
				}
			}
		}
		return m
	}

	p, err := New(chainAt(44100), optsAt(44100))
	if err != nil {
		t.Fatal(err)
	}
	for _, rate := range []int{44100, 16000, 44100} {
		if err := p.Reconfigure(chainAt(float64(rate)), optsAt(rate)); err != nil {
			t.Fatal(err)
		}
		if s := p.Stats(); s.SampleRate != rate || s.Buffered != 0 {
			t.Errorf("after reconfiguring to %d Hz: %+v", rate, s)
		}
		if m := peak(p, rate); math.Abs(m-0.1) > 0.005 {
			t.Errorf("%d Hz: peak %.3f, want 0.1", rate, m)
		}
	}
	if s := p.Stats(); s.Underruns != 0 || s.Dropped != 0 {
		t.Errorf("glitches: %+v", s)
	}

	p.SetBypass(true)
	if err := p.Reconfigure(chainAt(16000), optsAt(16000)); err != nil {
		t.Fatal(err)
	}
	if m := peak(p, 16000); !p.Bypassed() || math.Abs(m-1) > 0.02 {
		t.Errorf("bypass was not kept: bypassed=%v, peak %.3f, want 1", p.Bypassed(), m)
	}

	if err := p.Reconfigure(chainAt(16000), Options{Channels: 1}); err == nil {
		t.Error("invalid options were accepted")
	}
}
