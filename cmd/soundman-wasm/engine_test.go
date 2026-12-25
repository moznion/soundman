package main

import (
	"math"
	"os"
	"slices"
	"strings"
	"testing"
)

const testRate = 48000

// run processes n blocks of 128 frames of a 440 Hz sine and returns the last input
// and output blocks.
func run(e *engine, n int) (in, out []float32) {
	in, out = make([]float32, 256), make([]float32, 256)
	for b := range n {
		for f := range 128 {
			v := float32(0.25 * math.Sin(2*math.Pi*440*float64(b*128+f)/testRate))
			in[2*f], in[2*f+1] = v, v
		}
		e.process(in, out)
	}
	return in, out
}

func started(t *testing.T) *engine {
	t.Helper()
	e := &engine{}
	if err := e.start(testRate); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEmptyChainPassesThroughWithoutLatency(t *testing.T) {
	if in, out := run(started(t), 3); !slices.Equal(in, out) {
		t.Error("output differs from input")
	}
}

func TestLoadAndBypass(t *testing.T) {
	e := started(t)
	run(e, 100)
	if err := e.load([]byte("chain: [{type: gain, db: -20}]")); err != nil {
		t.Fatal(err)
	}
	in, out := run(e, 100) // longer than the crossfade
	for i := range in {
		if math.Abs(float64(out[i]-in[i]*0.1)) > 1e-6 {
			t.Fatalf("sample %d: got %v, want %v", i, out[i], in[i]*0.1)
		}
	}
	e.setBypass(true)
	if in, out := run(e, 100); !slices.Equal(in, out) {
		t.Error("bypassed output differs from input")
	}
}

func TestLoadErrorKeepsChain(t *testing.T) {
	e := started(t)
	if err := e.load([]byte("chain: [{type: gain, db: -20}]")); err != nil {
		t.Fatal(err)
	}
	err := e.load([]byte("chain: [{type: gain, dbb: 0}]"))
	if err == nil || !strings.Contains(err.Error(), "did you mean") {
		t.Fatalf("got error %v", err)
	}
	if in, out := run(e, 100); math.Abs(float64(out[3]-in[3]*0.1)) > 1e-6 {
		t.Error("the previous chain is no longer active")
	}
}

func TestMonoConfigIsRunInStereo(t *testing.T) {
	e := started(t)
	if err := e.load([]byte("channels: 1\nchain: [{type: lowpass, freq: 1000}]")); err != nil {
		t.Fatal(err)
	}
	_, out := run(e, 100)
	if out[100] == 0 || out[100] != out[101] {
		t.Errorf("left %v, right %v", out[100], out[101])
	}
}

func TestExampleConfigAtBrowserRates(t *testing.T) {
	yaml, err := os.ReadFile("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, rate := range []int{16000, 44100, 48000, 96000} {
		if _, err := buildChain(yaml, rate); err != nil {
			t.Errorf("%d Hz: %v", rate, err)
		}
	}
}

func TestNotStarted(t *testing.T) {
	e := &engine{}
	if err := e.load(nil); err == nil {
		t.Error("load succeeded")
	}
	e.setBypass(true)
	if _, out := run(e, 1); slices.ContainsFunc(out, func(v float32) bool { return v != 0 }) {
		t.Error("output is not silent")
	}
	if err := e.start(1); err == nil {
		t.Error("start accepted 1 Hz")
	}
}
