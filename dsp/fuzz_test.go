package dsp

import (
	"encoding/binary"
	"math"
	"testing"
)

// signalFromBytes decodes little-endian int16 samples into [-1, 1).
func signalFromBytes(b []byte, channels int) []float32 {
	n := len(b) / 2
	n -= n % channels
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(b[2*i:]))) / (1 << 15)
	}
	return out
}

var fuzzRates = []float64{8000, 44100, 48000, 96000}

// buildFuzzProcessor maps fuzz input to a processor; parameters are passed through
// unvalidated so that Prepare's validation is exercised as well.
func buildFuzzProcessor(kind uint8, p1, p2, p3, p4, p5, p6 float64) Processor {
	filters := []FilterType{Peaking, LowShelf, HighShelf, LowPass, HighPass, Notch}
	switch k := int(kind) % 10; {
	case k < len(filters):
		return NewBiquad(Band{Type: filters[k], Freq: p1, GainDB: p2, Q: p3})
	case k == 6:
		return NewCompressor(CompressorParams{ThresholdDB: p1, Ratio: p2, AttackMs: p3, ReleaseMs: p4, KneeDB: p5, MakeupDB: p6})
	case k == 7:
		return NewLimiter(p1, p2)
	case k == 8:
		return NewGain(p1)
	default:
		return &Mix{Inner: NewGain(p1), Wet: p2}
	}
}

func FuzzProcessor(f *testing.F) {
	sig := make([]byte, 512)
	for i := range 256 {
		binary.LittleEndian.PutUint16(sig[2*i:], uint16(int16(20000*math.Sin(float64(i)/5))))
	}
	f.Add(uint8(0), uint8(1), 1000.0, 6.0, 1.0, 0.0, 0.0, 0.0, sig)
	f.Add(uint8(4), uint8(2), 30.0, 0.0, 0.0, 0.0, 0.0, 0.0, sig)
	f.Add(uint8(6), uint8(1), -20.0, 4.0, 10.0, 100.0, 6.0, 3.0, sig)
	f.Add(uint8(7), uint8(0), -3.0, 50.0, 0.0, 0.0, 0.0, 0.0, sig)
	f.Add(uint8(8), uint8(3), 12.0, 0.0, 0.0, 0.0, 0.0, 0.0, sig)
	f.Add(uint8(9), uint8(1), 6.0, 0.5, 0.0, 0.0, 0.0, 0.0, sig)
	f.Add(uint8(0), uint8(1), math.NaN(), 0.0, 0.0, 0.0, 0.0, 0.0, sig)

	f.Fuzz(func(t *testing.T, kind, setup uint8, p1, p2, p3, p4, p5, p6 float64, data []byte) {
		rate := fuzzRates[int(setup)%len(fuzzRates)]
		channels := int(setup/4)%2 + 1
		p := buildFuzzProcessor(kind, p1, p2, p3, p4, p5, p6)
		if err := p.Prepare(rate, channels); err != nil {
			return // rejected parameters are fine; accepted ones must behave
		}
		in := signalFromBytes(data, channels)
		out := append([]float32(nil), in...)
		p.Process(out)

		for i, s := range out {
			if math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) {
				t.Fatalf("%T %+v: sample %d is %v for input %v", p, p, i, s, in[i])
			}
		}
		const eps = 1e-6
		switch p := p.(type) {
		case *Limiter:
			ceiling := dbToLinear(p.CeilingDB)
			for i, s := range out {
				if math.Abs(float64(s)) > ceiling+eps {
					t.Fatalf("limiter: |sample %d| = %v exceeds ceiling %v", i, s, ceiling)
				}
			}
		case *Compressor:
			// Gain reduction is never negative, so output is bounded by input * makeup.
			bound := dbToLinear(p.Params.MakeupDB)
			for i := range out {
				if math.Abs(float64(out[i])) > math.Abs(float64(in[i]))*bound*(1+eps)+eps {
					t.Fatalf("compressor amplified beyond makeup: in %v out %v", in[i], out[i])
				}
			}
		}
	})
}

func FuzzBlockSizeIndependence(f *testing.F) {
	f.Add(uint16(1), uint16(480), make([]byte, 4096))
	f.Add(uint16(7), uint16(1024), []byte{0xff, 0x7f, 0x00, 0x80, 0x01, 0x00, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, blockA, blockB uint16, data []byte) {
		in := signalFromBytes(data, 2)
		run := func(frames int) []float32 {
			c := fullChain()
			if err := c.Prepare(testRate, 2); err != nil {
				t.Fatal(err)
			}
			buf := append([]float32(nil), in...)
			step := (frames%2048 + 1) * 2
			for i := 0; i < len(buf); i += step {
				c.Process(buf[i:min(i+step, len(buf))])
			}
			return buf
		}
		a, b := run(int(blockA)), run(int(blockB))
		for i := range a {
			if math.Float32bits(a[i]) != math.Float32bits(b[i]) {
				t.Fatalf("blocks %d vs %d: sample %d differs: %v != %v", blockA, blockB, i, a[i], b[i])
			}
		}
	})
}
