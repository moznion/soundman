package dsp

import (
	"math"
	"math/rand/v2"
	"testing"
)

// fullChain returns a chain exercising every stateful processor.
func fullChain() *Chain {
	return NewChain(
		NewEqualizer(
			Band{Type: HighPass, Freq: 30},
			Band{Type: LowShelf, Freq: 100, GainDB: 4},
			Band{Type: Peaking, Freq: 2500, GainDB: -3, Q: 1.4},
			Band{Type: HighShelf, Freq: 9000, GainDB: 2},
		),
		NewCompressor(CompressorParams{ThresholdDB: -24, Ratio: 4, AttackMs: 5, ReleaseMs: 80, KneeDB: 6, MakeupDB: 3}),
		&Mix{Inner: NewCompressor(CompressorParams{ThresholdDB: -30, Ratio: 8, AttackMs: 1, ReleaseMs: 50}), Wet: 0.4},
		NewLimiter(-1, 50),
	)
}

// noiseBursts returns stereo noise whose level jumps between loud and quiet sections.
func noiseBursts(frames int) []float32 {
	r := rand.New(rand.NewPCG(1, 2))
	buf := make([]float32, frames*2)
	for i := range frames {
		amp := 0.02
		if (i/4800)%2 == 0 {
			amp = 0.8
		}
		buf[2*i] = float32(amp * (r.Float64()*2 - 1))
		buf[2*i+1] = float32(amp * (r.Float64()*2 - 1))
	}
	return buf
}

func TestBlockSizeIndependence(t *testing.T) {
	input := noiseBursts(48000)

	ref := append([]float32(nil), input...)
	c := fullChain()
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	c.Process(ref)

	for _, frames := range []int{1, 7, 64, 128, 441, 1024} {
		got := append([]float32(nil), input...)
		c := fullChain()
		if err := c.Prepare(testRate, 2); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(got); i += frames * 2 {
			c.Process(got[i:min(i+frames*2, len(got))])
		}
		for i := range ref {
			if got[i] != ref[i] {
				t.Fatalf("block size %d: sample %d differs: %v != %v", frames, i, got[i], ref[i])
			}
		}
	}
}

func isSubnormal(v float64) bool {
	return v != 0 && math.Abs(v) < 0x1p-1022
}

// stateValues returns every float64 state variable in the chain.
func stateValues(p Processor) []float64 {
	switch p := p.(type) {
	case *Chain:
		var vs []float64
		for _, s := range p.stages {
			vs = append(vs, stateValues(s)...)
		}
		return vs
	case *Mix:
		return stateValues(p.Inner)
	case *Biquad:
		return append(append([]float64(nil), p.z1...), p.z2...)
	case *Compressor:
		return []float64{p.reductionDB}
	case *Limiter:
		return []float64{p.reductionDB}
	}
	return nil
}

func TestNoSubnormalStateAfterSilence(t *testing.T) {
	c := fullChain()
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	c.Process(noiseBursts(4800))

	silence := make([]float32, 480*2)
	for block := range 3000 { // 30 s
		clear(silence)
		c.Process(silence)
		for _, v := range stateValues(c) {
			if isSubnormal(v) {
				t.Fatalf("subnormal state %g after %d ms of silence", v, block*10)
			}
		}
		for _, s := range silence {
			if isSubnormal(float64(s)) || (s != 0 && math.Abs(float64(s)) < 0x1p-126) {
				t.Fatalf("subnormal output %g after %d ms of silence", s, block*10)
			}
		}
	}
}

func BenchmarkSilenceAfterSignal(b *testing.B) {
	c := fullChain()
	if err := c.Prepare(testRate, 2); err != nil {
		b.Fatal(err)
	}
	c.Process(noiseBursts(4800))
	silence := make([]float32, 480*2)
	for range 3000 { // let state decay into the subnormal range, if it would
		c.Process(silence)
	}
	b.ResetTimer()
	for b.Loop() {
		c.Process(silence)
	}
}

func BenchmarkSignal(b *testing.B) {
	c := fullChain()
	if err := c.Prepare(testRate, 2); err != nil {
		b.Fatal(err)
	}
	src := noiseBursts(480)
	buf := make([]float32, len(src))
	for b.Loop() {
		copy(buf, src)
		c.Process(buf)
	}
}

// constant returns a stereo buffer with every sample set to v; its peak level is exact.
func constant(v float32, frames int) []float32 {
	buf := make([]float32, frames*2)
	for i := range buf {
		buf[i] = v
	}
	return buf
}

func msToFrames(ms float64) int {
	return int(math.Round(ms / 1000 * testRate))
}

func TestCompressorAttackRelease(t *testing.T) {
	const attackMs, releaseMs = 20.0, 200.0
	c := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, AttackMs: attackMs, ReleaseMs: releaseMs})
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	loud := float32(dbToLinear(-4)) // 16 dB over threshold -> 12 dB target reduction
	const target = 12.0

	// One time constant after the step, a one-pole smoother reaches 1-1/e of the target.
	c.Process(constant(loud, msToFrames(attackMs)))
	near(t, "after attack time", c.ReductionDB(), target*(1-1/math.E), 0.05)
	c.Process(constant(loud, msToFrames(10*attackMs)))
	near(t, "attack settled", c.ReductionDB(), target, 0.01)

	// Below threshold the target is 0; one release time constant leaves 1/e of the reduction.
	quiet := float32(dbToLinear(-40))
	c.Process(constant(quiet, msToFrames(releaseMs)))
	near(t, "after release time", c.ReductionDB(), target/math.E, 0.05)
	c.Process(constant(quiet, msToFrames(10*releaseMs)))
	near(t, "release settled", c.ReductionDB(), 0, 0.01)
}

func TestCompressorAppliedGainFollowsEnvelope(t *testing.T) {
	c := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, AttackMs: 20, ReleaseMs: 200, MakeupDB: 2})
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	in := float32(dbToLinear(-4))
	buf := constant(in, msToFrames(20))
	c.Process(buf)
	last := float64(buf[len(buf)-1])
	near(t, "output level", linearToDB(last), -4+2-c.ReductionDB(), 1e-3)
}

func TestLimiterInstantAttackAndRelease(t *testing.T) {
	const releaseMs = 100.0
	l := NewLimiter(-6, releaseMs)
	if err := l.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	// The very first loud frame must already be at the ceiling: no overshoot.
	buf := constant(1, 1)
	l.Process(buf)
	near(t, "first frame", linearToDB(float64(buf[0])), -6, 1e-3)
	l.Process(constant(1, msToFrames(10)))

	l.Process(constant(0.01, msToFrames(releaseMs))) // -40 dBFS: target reduction 0
	near(t, "after release time", l.reductionDB, 6/math.E, 0.05)
}

// A single non-finite sample, e.g. from an application playing float audio, must
// not poison filter or envelope state: once it has passed, output is clean again.
func TestChainRecoversFromNonFiniteInput(t *testing.T) {
	inf := float32(math.Inf(1))
	for _, bad := range []float32{float32(math.NaN()), inf, -inf, 1e30} {
		c := fullChain()
		if err := c.Prepare(testRate, 2); err != nil {
			t.Fatal(err)
		}
		buf := sine(1000, 0.5, 4800)
		buf[1000] = bad
		c.Process(buf)
		for i, v := range buf {
			if math.IsNaN(float64(v)) || math.Abs(float64(v)) > 1 {
				t.Fatalf("input %v: bad output %v at %d", bad, v, i)
			}
		}
		// Released and settled again: the tail matches a chain that never saw the bad sample.
		ref := fullChain()
		if err := ref.Prepare(testRate, 2); err != nil {
			t.Fatal(err)
		}
		want, got := sine(1000, 0.5, 48000), sine(1000, 0.5, 48000)
		ref.Process(want)
		c.Process(got)
		if g, w := rmsDB(got[len(got)-9600:]), rmsDB(want[len(want)-9600:]); math.Abs(g-w) > 0.1 {
			t.Errorf("input %v: tail level %.2f dB, want %.2f dB", bad, g, w)
		}
	}
}

// Stacked gains each within limits can exceed float32 range; the chain clamps between stages.
func TestChainSurvivesOverflowingGains(t *testing.T) {
	stages := []Processor{NewBiquad(Band{Type: Peaking, Freq: 1000, GainDB: 60, Q: 100})}
	for range 15 {
		stages = append(stages, NewGain(60))
	}
	stages = append(stages, NewBiquad(Band{Type: Peaking, Freq: 1000, GainDB: 60, Q: 100}), NewLimiter(-1, 0))
	c := NewChain(stages...)
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	buf := sine(1000, 0.5, 4800)
	c.Process(buf)
	ceiling := math.Pow(10, -1.0/20)
	for i, v := range buf {
		if math.IsNaN(float64(v)) || math.Abs(float64(v)) > ceiling+1e-6 {
			t.Fatalf("bad output %v at %d", v, i)
		}
	}
}

func TestLimiterClampsNaN(t *testing.T) {
	l := NewLimiter(-1, 0)
	if err := l.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	buf := []float32{float32(math.NaN()), 0.5}
	l.Process(buf)
	if math.IsNaN(float64(buf[0])) {
		t.Errorf("limiter passed NaN through")
	}
}

func TestUnpreparedProcessorsPanic(t *testing.T) {
	for name, p := range map[string]Processor{
		"biquad":     NewBiquad(Band{Type: Peaking, Freq: 1000, GainDB: 3}),
		"compressor": NewCompressor(DefaultCompressorParams()),
		"limiter":    NewLimiter(-1, 0),
		"mix":        &Mix{Inner: NewGain(0), Wet: 0.5},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			p.Process(make([]float32, 2))
		}()
	}
}
