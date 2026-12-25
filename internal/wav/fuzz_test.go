package wav

import (
	"bytes"
	"math"
	"testing"
)

func FuzzDecode(f *testing.F) {
	src := &Audio{SampleRate: 48000, Channels: 2, Samples: []float32{0, 0.5, -0.5, 1, -1, 0.25}}
	for _, fm := range []Format{S16, S24, S32, F32, F64} {
		var buf bytes.Buffer
		if err := Encode(&buf, src, fm); err != nil {
			f.Fatal(err)
		}
		f.Add(buf.Bytes())
	}
	f.Add([]byte("RIFF\x00\x00\x00\x00WAVEdata\xff\xff\xff\x7f"))

	f.Fuzz(func(t *testing.T, data []byte) {
		a, err := Decode(bytes.NewReader(data))
		if err != nil {
			return
		}
		if a.Channels <= 0 || a.SampleRate <= 0 || len(a.Samples)%a.Channels != 0 {
			t.Fatalf("inconsistent audio: rate=%d ch=%d samples=%d", a.SampleRate, a.Channels, len(a.Samples))
		}
		// Re-encoding in the source format must reproduce the decoded samples exactly.
		var buf bytes.Buffer
		if err := Encode(&buf, a, a.Format); err != nil {
			t.Fatalf("decoded audio cannot be re-encoded: %v", err)
		}
		b, err := Decode(&buf)
		if err != nil {
			t.Fatalf("re-encoded audio cannot be decoded: %v", err)
		}
		if b.SampleRate != a.SampleRate || b.Channels != a.Channels || b.Format != a.Format || len(b.Samples) != len(a.Samples) {
			t.Fatalf("header changed on round trip: %+v -> %+v", a, b)
		}
		for i := range a.Samples {
			x, y := a.Samples[i], b.Samples[i]
			if math.Float32bits(x) != math.Float32bits(y) && !(x != x && y != y) {
				t.Fatalf("%s sample %d changed on round trip: %v -> %v", a.Format, i, x, y)
			}
		}
	})
}
