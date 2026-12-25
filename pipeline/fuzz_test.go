package pipeline

import (
	"testing"

	"github.com/moznion/soundman/dsp"
)

// FuzzAgainstModel drives Push/Pull with arbitrary frame counts and compares the
// output to a trivially correct slice-based FIFO that drops the oldest frames.
func FuzzAgainstModel(f *testing.F) {
	f.Add(uint8(2), uint8(4), []byte{3, 0x82, 5, 0x81, 0x83})
	f.Add(uint8(1), uint8(1), []byte{10, 0x8a, 1, 0x81})
	f.Add(uint8(2), uint8(0), []byte{1, 0x81})

	f.Fuzz(func(t *testing.T, ch, capFrames uint8, ops []byte) {
		channels := int(ch)%2 + 1
		capacity := int(capFrames) + 1
		// Toggling bypass with an identity chain must not change the output at all,
		// crossfade or not.
		p, err := New(dsp.NewChain(), Options{Channels: channels, SampleRate: 48000, CapacityFrames: capacity, CrossfadeFrames: 16})
		if err != nil {
			t.Fatal(err)
		}

		var model []float32
		next := float32(1)
		for _, op := range ops {
			frames := int(op & 0x7f)
			if op == 0 {
				p.SetBypass(!p.Bypassed())
				continue
			}
			if op&0x80 == 0 {
				in := make([]float32, frames*channels)
				for i := range in {
					in[i] = next
					next++
				}
				p.Push(in)
				model = append(model, in...)
				if over := len(model) - capacity*channels; over > 0 {
					model = model[over:]
				}
			} else {
				out := make([]float32, frames*channels)
				p.Pull(out)
				want := make([]float32, len(out))
				n := copy(want, model)
				model = model[n:]
				for i := range out {
					if out[i] != want[i] {
						t.Fatalf("pull: got %v, want %v", out, want)
					}
				}
			}
		}
	})
}
