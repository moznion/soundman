package pipeline

import (
	"math"
	"sync"
	"testing"

	"github.com/moznion/soundman/dsp"
)

const swRate = 48000

func prepared(t testing.TB, stages ...dsp.Processor) *dsp.Chain {
	t.Helper()
	c := dsp.NewChain(stages...)
	if err := c.Prepare(swRate, 1); err != nil {
		t.Fatal(err)
	}
	return c
}

func newSwitching(t testing.TB, chain *dsp.Chain, crossfade int) *Pipeline {
	t.Helper()
	p, err := New(chain, Options{Channels: 1, SampleRate: swRate, CapacityFrames: swRate, CrossfadeFrames: crossfade})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// run pushes signal in 10 ms blocks, calling at(frame) before each block, and returns the output.
func run(p *Pipeline, signal []float32, at func(frame int)) []float32 {
	const block = 480
	out := make([]float32, len(signal))
	for i := 0; i < len(signal); i += block {
		at(i)
		end := min(i+block, len(signal))
		p.Push(signal[i:end])
		p.Pull(out[i:end])
	}
	return out
}

func sineSignal(freq, amp, dc float64, frames int) []float32 {
	s := make([]float32, frames)
	for i := range s {
		s[i] = float32(dc + amp*math.Sin(2*math.Pi*freq*float64(i)/swRate))
	}
	return s
}

func maxStep(x []float32) float64 {
	var m float64
	for i := 1; i < len(x); i++ {
		m = math.Max(m, math.Abs(float64(x[i]-x[i-1])))
	}
	return m
}

func TestBypassCrossfadeIsSmooth(t *testing.T) {
	signal := sineSignal(440, 0.5, 0, swRate)
	signalStep := maxStep(signal)
	const at = 480 * 41 // 180.4 cycles in: away from a zero crossing, where a switch is audible
	toggle := func(p *Pipeline) func(int) {
		return func(frame int) {
			if frame == at {
				p.SetBypass(true)
			}
		}
	}

	smooth := newSwitching(t, prepared(t, dsp.NewGain(-20)), 1440)
	out := run(smooth, signal, toggle(smooth))
	if s := maxStep(out); s > signalStep*1.05 {
		t.Errorf("crossfaded toggle: max step %.4f, signal's own max step %.4f", s, signalStep)
	}
	// After the fade the output is the untouched input.
	for i := at + 1440; i < len(out); i++ {
		if out[i] != signal[i] {
			t.Fatalf("bypassed output differs at %d: %v != %v", i, out[i], signal[i])
		}
	}

	instant := newSwitching(t, prepared(t, dsp.NewGain(-20)), 0)
	if s := maxStep(run(instant, signal, toggle(instant))); s < 0.1 {
		t.Errorf("instant toggle should produce a step (click); got %.4f", s)
	}
}

func TestStartBypassed(t *testing.T) {
	signal := sineSignal(440, 0.5, 0, swRate/10)
	p, err := New(prepared(t, dsp.NewGain(-20)), Options{Channels: 1, SampleRate: swRate, CapacityFrames: swRate, CrossfadeFrames: 1440, Bypass: true})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Bypassed() {
		t.Fatal("not bypassed")
	}
	out := run(p, signal, func(int) {})
	for i := range out {
		if out[i] != signal[i] {
			t.Fatalf("output differs from input at %d: %v != %v", i, out[i], signal[i])
		}
	}
}

func TestSwitchingWarmsUpChains(t *testing.T) {
	// A 20 Hz high-pass on a signal with a DC offset settles slowly: switched in from a
	// cold state, it would ring for tens of milliseconds.
	hp := func() *dsp.Chain { return prepared(t, dsp.NewBiquad(dsp.Band{Type: dsp.HighPass, Freq: 20})) }
	signal := sineSignal(2000, 0.2, 0.5, 4*swRate)
	ref := append([]float32(nil), signal...)
	hp().Process(ref) // settled from the start

	target := hp()
	p := newSwitching(t, prepared(t, dsp.NewGain(0)), 1440)
	out := run(p, signal, func(frame int) {
		switch frame {
		case 1 * swRate:
			p.SetChain(target)
		case 2 * swRate:
			p.SetBypass(true)
		case 3 * swRate:
			p.SetBypass(false)
		}
	})

	check := func(name string, from, to int, want []float32, tol float64) {
		t.Helper()
		var worst float64
		for i := from; i < to; i++ {
			worst = math.Max(worst, math.Abs(float64(out[i]-want[i])))
		}
		if worst > tol {
			t.Errorf("%s: max deviation %.2e, want <= %.0e", name, worst, tol)
		}
	}
	fade := 1440
	check("switched in", 1*swRate+fade, 2*swRate, ref, 1e-3)
	check("bypassed", 2*swRate+fade, 3*swRate, signal, 0)
	check("re-enabled", 3*swRate+fade, 4*swRate, ref, 1e-3)
	// During the fades the output stays between the two paths: no overshoot.
	if s, lim := maxStep(out[swRate:]), maxStep(signal)+0.01; s > lim {
		t.Errorf("max step %.4f exceeds %.4f", s, lim)
	}
}

func TestSwitchingConcurrently(t *testing.T) {
	p := newSwitching(t, prepared(t, dsp.NewGain(0)), 64)
	chains := make([]*dsp.Chain, 200)
	for i := range chains { // prepared calls t.Fatal, which must stay on the test goroutine
		chains[i] = prepared(t, dsp.NewGain(-6), dsp.NewBiquad(dsp.Band{Type: dsp.Peaking, Freq: 1000, GainDB: 3}))
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i, c := range chains {
			p.SetBypass(i%2 == 0)
			p.SetChain(c)
		}
	}()
	signal := sineSignal(440, 0.5, 0, 480)
	out := make([]float32, 480)
	for range 400 {
		p.Push(signal)
		p.Pull(out)
	}
	wg.Wait()
	for _, v := range out {
		if math.IsNaN(float64(v)) || math.Abs(float64(v)) > 1 {
			t.Fatalf("bad output %v", v)
		}
	}
}

func TestSteadyStateWithCrossfadeDoesNotAllocate(t *testing.T) {
	p := newSwitching(t, prepared(t, dsp.NewGain(-3)), 1440)
	in := make([]float32, 480)
	out := make([]float32, 480)
	for range 20 {
		p.Push(in)
		p.Pull(out)
	}
	if n := testing.AllocsPerRun(200, func() { p.Push(in); p.Pull(out) }); n != 0 {
		t.Errorf("%v allocations per Push+Pull", n)
	}
}

// Transitions run on the capture callback too, so they must not allocate either,
// including into a chain with a mix stage.
func TestTransitionsDoNotAllocate(t *testing.T) {
	p := newSwitching(t, prepared(t, dsp.NewGain(-3)), 1440)
	in := sineSignal(440, 0.5, 0, 480)
	out := make([]float32, 480)
	for range 20 {
		p.Push(in)
		p.Pull(out)
	}
	chains := make([]*dsp.Chain, 20)
	for i := range chains {
		chains[i] = prepared(t, &dsp.Mix{Inner: dsp.NewChain(dsp.NewGain(-6)), Wet: 0.5},
			dsp.NewBiquad(dsp.Band{Type: dsp.HighPass, Freq: 30}))
	}
	i := 0
	n := testing.AllocsPerRun(len(chains)-1, func() {
		p.SetChain(chains[i])
		p.SetBypass(i%3 == 0)
		i++
		for range 4 { // through the whole 30 ms crossfade
			p.Push(in)
			p.Pull(out)
		}
	})
	if n != 0 {
		t.Errorf("%v allocations per transition", n)
	}
}
