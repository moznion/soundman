package dsp

import (
	"math"
	"testing"
)

const testRate = 48000.0

// sine returns an interleaved stereo sine wave.
func sine(freq, amp float64, frames int) []float32 {
	buf := make([]float32, frames*2)
	for i := range frames {
		v := float32(amp * math.Sin(2*math.Pi*freq*float64(i)/testRate))
		buf[2*i], buf[2*i+1] = v, v
	}
	return buf
}

// rmsDB returns the RMS level of the second half of buf (after transients settle).
func rmsDB(buf []float32) float64 {
	tail := buf[len(buf)/2:]
	var sum float64
	for _, s := range tail {
		sum += float64(s) * float64(s)
	}
	return linearToDB(math.Sqrt(sum / float64(len(tail))))
}

func gainAt(t *testing.T, p Processor, freq float64) float64 {
	t.Helper()
	return gainAtAmp(t, p, freq, 0.1)
}

func gainAtAmp(t *testing.T, p Processor, freq, amp float64) float64 {
	t.Helper()
	if err := p.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	in := sine(freq, amp, 48000)
	out := append([]float32(nil), in...)
	p.Process(out)
	return rmsDB(out) - rmsDB(in)
}

func near(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s: got %.2f, want %.2f ±%.2f", name, got, want, tol)
	}
}

func TestBiquadResponses(t *testing.T) {
	near(t, "peaking at center", gainAt(t, NewBiquad(Band{Type: Peaking, Freq: 1000, GainDB: 6, Q: 1}), 1000), 6, 0.1)
	near(t, "peaking far away", gainAt(t, NewBiquad(Band{Type: Peaking, Freq: 1000, GainDB: 6, Q: 1}), 10000), 0, 0.3)
	near(t, "lowshelf below", gainAt(t, NewBiquad(Band{Type: LowShelf, Freq: 200, GainDB: -6}), 30), -6, 0.3)
	near(t, "highshelf above", gainAt(t, NewBiquad(Band{Type: HighShelf, Freq: 2000, GainDB: 4}), 15000), 4, 0.3)
	near(t, "lowpass cutoff", gainAt(t, NewBiquad(Band{Type: LowPass, Freq: 1000}), 1000), -3, 0.1)
	if g := gainAt(t, NewBiquad(Band{Type: HighPass, Freq: 1000}), 50); g > -40 {
		t.Errorf("highpass should strongly attenuate 50 Hz, got %.2f dB", g)
	}
	if g := gainAt(t, NewBiquad(Band{Type: Notch, Freq: 1000, Q: 2}), 1000); g > -30 {
		t.Errorf("notch should remove center frequency, got %.2f dB", g)
	}
}

func TestBiquadRejectsBadParams(t *testing.T) {
	for _, b := range []Band{
		{Type: Peaking, Freq: 0},
		{Type: Peaking, Freq: 30000},
		{Type: "bogus", Freq: 1000},
		{Type: Peaking, Freq: 1000, Q: -1},
	} {
		if err := NewBiquad(b).Prepare(testRate, 2); err == nil {
			t.Errorf("expected error for %+v", b)
		}
	}
}

func TestCompressorStaticCurve(t *testing.T) {
	c := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, KneeDB: 0})
	near(t, "below threshold", c.staticReduction(-30), 0, 1e-9)
	near(t, "above threshold", c.staticReduction(-8), 9, 1e-9) // 12 dB over -> 3 dB out
	soft := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, KneeDB: 10})
	near(t, "soft knee start", soft.staticReduction(-25), 0, 1e-9)
	near(t, "soft knee end", soft.staticReduction(-15), 3.75, 1e-9)
	if r := soft.staticReduction(-20); r <= 0 || r >= 3.75 {
		t.Errorf("soft knee midpoint reduction out of range: %v", r)
	}
}

func TestCompressorReducesLoudSignal(t *testing.T) {
	c := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, AttackMs: 1, ReleaseMs: 100})
	// A 0.5 amplitude sine peaks at about -6 dBFS: 14 dB over, so ~10.5 dB of reduction.
	near(t, "steady-state gain", gainAtAmp(t, c, 1000, 0.5), -10.5, 0.7)
	quiet := NewCompressor(CompressorParams{ThresholdDB: -20, Ratio: 4, AttackMs: 1, ReleaseMs: 100})
	if err := quiet.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	in := sine(1000, 0.01, 4800)
	out := append([]float32(nil), in...)
	quiet.Process(out)
	near(t, "below threshold untouched", rmsDB(out)-rmsDB(in), 0, 1e-6)
}

func TestLimiterCeiling(t *testing.T) {
	l := NewLimiter(-3, 50)
	if err := l.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	buf := sine(440, 1.5, 9600)
	l.Process(buf)
	ceiling := float32(dbToLinear(-3))
	for i, s := range buf {
		if s > ceiling || s < -ceiling {
			t.Fatalf("sample %d = %v exceeds ceiling %v", i, s, ceiling)
		}
	}
}

func TestChainOrderMatters(t *testing.T) {
	// limiter -> +6 dB exceeds the ceiling; +6 dB -> limiter does not.
	build := func(stages ...Processor) float32 {
		c := NewChain(stages...)
		if err := c.Prepare(testRate, 2); err != nil {
			t.Fatal(err)
		}
		buf := sine(440, 0.9, 4800)
		c.Process(buf)
		var peak float32
		for _, s := range buf {
			peak = max(peak, s, -s)
		}
		return peak
	}
	ceiling := float32(dbToLinear(-6))
	if p := build(NewGain(6), NewLimiter(-6, 0)); p > ceiling {
		t.Errorf("gain->limiter peak %v exceeds %v", p, ceiling)
	}
	if p := build(NewLimiter(-6, 0), NewGain(6)); p <= ceiling*1.5 {
		t.Errorf("limiter->gain peak %v should be well above %v", p, ceiling)
	}
}

func TestMix(t *testing.T) {
	m := &Mix{Inner: NewGain(-120), Wet: 0.25}
	if err := m.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	buf := []float32{1, 1}
	m.Process(buf)
	near(t, "mix", float64(buf[0]), 0.75, 1e-6)
	if err := (&Mix{Inner: NewGain(0), Wet: 2}).Prepare(testRate, 2); err == nil {
		t.Error("expected error for mix > 1")
	}
}

func TestProcessDoesNotAllocate(t *testing.T) {
	c := NewChain(
		NewEqualizer(Band{Type: Peaking, Freq: 1000, GainDB: 3}, Band{Type: HighPass, Freq: 30}),
		NewCompressor(DefaultCompressorParams()),
		&Mix{Inner: NewGain(3), Wet: 0.5},
		NewLimiter(-1, 0),
	)
	if err := c.Prepare(testRate, 2); err != nil {
		t.Fatal(err)
	}
	// Including block sizes that do not fit Mix's sub-blocks.
	for _, frames := range []int{480, 4800, 1} {
		buf := sine(1000, 0.5, frames)
		if n := testing.AllocsPerRun(10, func() { c.Process(buf) }); n != 0 {
			t.Errorf("%d frames: Process allocated %v times per run", frames, n)
		}
	}
}
