package diag

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/moznion/soundman/internal/wav"
)

func TestRecorderKeepsLatest(t *testing.T) {
	const rate = 10 // 600 frames
	var r Recorder
	r.Prepare(rate, 2)
	const total = 1000
	for f := 0; f < total; f += 8 {
		in, out := make([]float32, 16), make([]float32, 16)
		for i := range in {
			in[i] = float32(f + i/2)
			out[i] = -in[i]
		}
		r.AddIn(in)
		r.AddOut(out)
	}
	r.Prepare(rate, 2) // a restart at the same rate keeps the audio
	dir := filepath.Join(t.TempDir(), "rec")
	if err := r.save(dir); err != nil {
		t.Fatal(err)
	}
	for name, sign := range map[string]float32{"in.wav": 1, "out.wav": -1} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		a, err := wav.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if a.Frames() != recordSeconds*rate || a.SampleRate != rate {
			t.Fatalf("%s: %d frames at %d Hz", name, a.Frames(), a.SampleRate)
		}
		for i, s := range a.Samples {
			if want := sign * float32(total-recordSeconds*rate+i/2); s != want {
				t.Fatalf("%s: sample %d = %v, want %v", name, i, s, want)
			}
		}
	}
}

func TestGapDetector(t *testing.T) {
	const rate = 48000
	for name, tc := range map[string]struct {
		level float32
		zeros int
		want  int
	}{
		"gap":           {0.5, 1024, 1},
		"zero crossing": {0.5, 2, 0},
		"pause":         {0.5, rate, 0},
		"faded out":     {1e-4, 1024, 0},
	} {
		var samples []float32
		for range 100 {
			samples = append(samples, tc.level, 0)
		}
		samples = append(samples, make([]float32, 2*tc.zeros)...)
		samples = append(samples, tc.level, 0)
		var g GapDetector
		got := 0
		for len(samples) > 0 { // across buffers
			n := min(len(samples), 2*100)
			got += g.Count(samples[:n], 2, rate)
			samples = samples[n:]
		}
		if got != tc.want {
			t.Errorf("%s: %d gaps, want %d", name, got, tc.want)
		}
	}
}
