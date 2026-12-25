package pipeline

import (
	"math"
	"testing"
)

// maxKernelGain bounds |output| / max|input| for the interpolator.
func maxKernelGain() float64 {
	var worst float64
	for p := range kernels {
		var sum float64
		for _, v := range kernels[p] {
			sum += math.Abs(v)
		}
		worst = math.Max(worst, sum)
	}
	return worst
}

// FuzzResampled drives the drift-compensated path with arbitrary push/pull sizes.
func FuzzResampled(f *testing.F) {
	f.Add(uint8(2), uint16(100), []byte{40, 0x8a, 10, 0x85, 0x9f, 3})
	f.Add(uint8(1), uint16(0), []byte{0x7f, 0x7f, 0xff, 0xff, 0xff})

	bound := maxKernelGain()
	f.Fuzz(func(t *testing.T, ch uint8, target uint16, ops []byte) {
		channels := int(ch)%2 + 1
		tgt := int(target)%500 + 1
		p := newResampled(t, channels, tgt, MinCapacity(tgt))

		var seq float32
		for _, op := range ops {
			frames := int(op&0x7f) * 4
			if op&0x80 == 0 {
				in := make([]float32, frames*channels)
				for i := range in {
					// A bounded, varying signal in [-1, 1].
					in[i] = float32(math.Sin(float64(seq) * 0.1))
					seq++
				}
				p.Push(in)
			} else {
				out := make([]float32, frames*channels)
				p.Pull(out)
				for i, v := range out {
					if math.IsNaN(float64(v)) || math.Abs(float64(v)) > bound+1e-6 {
						t.Fatalf("sample %d = %v exceeds kernel bound %v", i, v, bound)
					}
				}
			}
			s := p.Stats()
			if s.Buffered < 0 || s.Buffered > MinCapacity(tgt) || math.Abs(s.RatioPPM) > maxCorrection*1e6+1e-6 {
				t.Fatalf("invalid state: %+v", s)
			}
		}
	})
}
