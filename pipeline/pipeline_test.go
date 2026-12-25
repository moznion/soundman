package pipeline

import (
	"math"
	"slices"
	"testing"

	"github.com/moznion/soundman/dsp"
)

func newFIFO(t testing.TB, channels, capacity int) *Pipeline {
	t.Helper()
	p, err := New(dsp.NewChain(), Options{Channels: channels, SampleRate: 48000, CapacityFrames: capacity})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPushPull(t *testing.T) {
	p := newFIFO(t, 2, 4)
	p.Push([]float32{1, 2, 3, 4})
	out := make([]float32, 6)
	p.Pull(out)
	if !slices.Equal(out, []float32{1, 2, 3, 4, 0, 0}) {
		t.Errorf("got %v", out)
	}
	if s := p.Stats(); s.Starved != 1 {
		t.Errorf("starved = %d, want 1", s.Starved)
	}
}

func TestOverflowDropsOldest(t *testing.T) {
	p := newFIFO(t, 2, 2) // capacity: 2 frames
	p.Push([]float32{1, 1, 2, 2})
	p.Push([]float32{3, 3})
	out := make([]float32, 4)
	p.Pull(out)
	if !slices.Equal(out, []float32{2, 2, 3, 3}) {
		t.Errorf("got %v", out)
	}
	if s := p.Stats(); s.Dropped != 1 {
		t.Errorf("dropped = %d, want 1", s.Dropped)
	}
}

func TestWrapAroundAndChainSwap(t *testing.T) {
	p := newFIFO(t, 1, 3)
	out := make([]float32, 2)
	p.Push([]float32{1, 2})
	p.Pull(out)
	g := dsp.NewGain(20) // x10
	if err := g.Prepare(48000, 1); err != nil {
		t.Fatal(err)
	}
	p.SetChain(dsp.NewChain(g))
	p.Push([]float32{3, 4}) // wraps around the ring end
	p.Pull(out)
	if !slices.Equal(out, []float32{30, 40}) {
		t.Errorf("got %v", out)
	}
}

func TestPushDoesNotModifyInput(t *testing.T) {
	g := dsp.NewGain(20)
	if err := g.Prepare(48000, 1); err != nil {
		t.Fatal(err)
	}
	p, err := New(dsp.NewChain(g), Options{Channels: 1, SampleRate: 48000, CapacityFrames: 4})
	if err != nil {
		t.Fatal(err)
	}
	in := []float32{1}
	p.Push(in)
	if in[0] != 1 {
		t.Errorf("input modified: %v", in)
	}
}

func TestNewValidates(t *testing.T) {
	for name, o := range map[string]Options{
		"channels":     {SampleRate: 48000, CapacityFrames: 10},
		"rate":         {Channels: 1, CapacityFrames: 10},
		"capacity":     {Channels: 1, SampleRate: 48000},
		"no target":    {Channels: 1, SampleRate: 48000, CapacityFrames: 1000, DriftCompensation: true},
		"small buffer": {Channels: 1, SampleRate: 48000, CapacityFrames: 100, DriftCompensation: true, TargetFrames: 100},
	} {
		if _, err := New(dsp.NewChain(), o); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func newResampled(t testing.TB, channels, target, capacity int) *Pipeline {
	t.Helper()
	p, err := New(dsp.NewChain(), Options{
		Channels: channels, SampleRate: 48000, CapacityFrames: capacity,
		DriftCompensation: true, TargetFrames: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResampledPassthroughIsExact(t *testing.T) {
	p := newResampled(t, 2, 64, 1000)
	p.fixedRatio = 1
	in := make([]float32, 400*2)
	for i := range in {
		in[i] = float32(math.Sin(float64(i) * 0.37))
	}
	p.Push(in)
	out := make([]float32, 200*2)
	p.Pull(out)
	// The kernel center sits sincTaps/2-1 frames into the buffer.
	delay := (sincTaps/2 - 1) * 2
	if !slices.Equal(out, in[delay:delay+len(out)]) {
		t.Error("ratio 1 should reproduce the input exactly (delayed)")
	}
}

func TestResamplerAccuracy(t *testing.T) {
	const rate = 48000.0
	for _, tc := range []struct {
		freq, ratio, maxErrDB float64
	}{
		{1000, 1.001, -90},
		{1000, 0.999, -90},
		{10000, 1.002, -85},
		{18000, 0.998, -80},
	} {
		const n = 48000
		p := newResampled(t, 1, 64, 2*n)
		p.fixedRatio, p.ratio = tc.ratio, tc.ratio
		w := 2 * math.Pi * tc.freq / rate
		in := make([]float32, n)
		for i := range in {
			in[i] = float32(math.Sin(w * float64(i)))
		}
		p.Push(in)
		out := make([]float32, int(float64(n-2*sincTaps)/tc.ratio))
		p.Pull(out)

		var errSum float64
		for k, y := range out {
			ideal := math.Sin(w * (float64(k)*tc.ratio + sincTaps/2 - 1))
			errSum += (float64(y) - ideal) * (float64(y) - ideal)
		}
		errDB := 10 * math.Log10(errSum/float64(len(out))/0.5) // relative to the sine's power
		if errDB > tc.maxErrDB {
			t.Errorf("%v Hz at ratio %v: error %.1f dB, want < %v dB", tc.freq, tc.ratio, errDB, tc.maxErrDB)
		}
		t.Logf("%v Hz at ratio %v: error %.1f dB", tc.freq, tc.ratio, errDB)
	}
}

// simResult summarizes a drift simulation after its warm-up period.
type simResult struct {
	warm, end     Stats
	meanRatioPPM  float64
	maxRatioDev   float64 // max |correction - drift| in ppm
	minBufferedMs float64
}

// simulate runs a producer at rate*(1+driftPPM) against a consumer at rate, pushing
// pushFrames per capture callback and pulling 10 ms per playback callback.
func simulate(t *testing.T, compensate bool, driftPPM float64, pushFrames int, seconds float64) simResult {
	t.Helper()
	if raceEnabled {
		t.Skip("single-goroutine simulation gains nothing from -race and runs ~10x slower; run without -race")
	}
	const (
		rate       = 48000.0
		target     = 1440 // 30 ms
		pullFrames = 480
	)
	warmupSecs := seconds / 2 // the loop settles within about a minute; keep transients out of the means
	var p *Pipeline
	if compensate {
		p = newResampled(t, 1, target, 4*target)
	} else {
		p = newFIFO(t, 1, 4*target)
	}
	in := audible(pushFrames)
	out := make([]float32, pullFrames)
	prodRate := rate * (1 + driftPPM*1e-6)
	tPush, tPull := 0.0, 0.0
	var r simResult
	var ratioSum float64
	var samples int
	r.minBufferedMs = math.Inf(1)
	for tPull < seconds {
		if tPush <= tPull {
			p.Push(in)
			tPush += float64(pushFrames) / prodRate
			continue
		}
		p.Pull(out)
		tPull += pullFrames / rate
		if tPull < warmupSecs {
			continue
		}
		s := p.Stats()
		if samples == 0 {
			r.warm = s
		}
		samples++
		ratioSum += s.RatioPPM
		r.maxRatioDev = math.Max(r.maxRatioDev, math.Abs(s.RatioPPM-driftPPM))
		r.minBufferedMs = math.Min(r.minBufferedMs, float64(s.Buffered)/rate*1000)
	}
	r.end = p.Stats()
	r.meanRatioPPM = ratioSum / float64(samples)
	return r
}

func TestDriftCompensation(t *testing.T) {
	type driftCase struct {
		drift      float64
		pushFrames int
	}
	seconds := 900.0
	cases := []driftCase{
		// The pulse backend captures in quarter-latency fragments (7.5 ms at 30 ms).
		{300, 360}, {-300, 360}, {50, 360}, {0, 360}, {1000, 360}, {-1000, 360},
		// Worst case: capture fragments as large as the whole target.
		{300, 1440}, {-300, 1440},
	}
	if testing.Short() {
		seconds = 480
		cases = []driftCase{{-1000, 360}, {0, 360}, {-300, 1440}}
	}
	for _, tc := range cases {
		drift := tc.drift
		r := simulate(t, true, drift, tc.pushFrames, seconds)
		if d, u, s := r.end.Dropped-r.warm.Dropped, r.end.Underruns-r.warm.Underruns, r.end.Starved-r.warm.Starved; d != 0 || u != 0 || s != 0 {
			t.Errorf("drift %+v ppm: %d dropped, %d underruns and %d starved frames after warm-up", drift, d, u, s)
		}
		if r.minBufferedMs <= 0 {
			t.Errorf("drift %+v ppm: the FIFO ran dry after warm-up", drift)
		}
		if math.Abs(r.meanRatioPPM-drift) > 30 {
			t.Errorf("drift %+v ppm: mean correction %.1f ppm", drift, r.meanRatioPPM)
		}
		// 600 ppm is about 1 cent, well below audibility for slow pitch changes.
		if r.maxRatioDev > 600 {
			t.Errorf("drift %+v ppm: correction wandered %.1f ppm from the drift", drift, r.maxRatioDev)
		}
		t.Logf("push %4d, drift %+5.0f ppm: mean correction %7.1f ppm, max deviation %5.1f ppm, min buffered %.1f ms, total underruns %d",
			tc.pushFrames, drift, r.meanRatioPPM, r.maxRatioDev, r.minBufferedMs, r.end.Underruns)
	}
}

func TestPlainFIFOFailsUnderDrift(t *testing.T) {
	// The reason drift compensation exists: a plain FIFO glitches periodically.
	for _, drift := range []float64{300, -300} {
		r := simulate(t, false, drift, 360, 600)
		dropped, starved := r.end.Dropped-r.warm.Dropped, r.end.Starved-r.warm.Starved
		if dropped+starved == 0 {
			t.Errorf("drift %+v ppm: expected the plain FIFO to drop or starve", drift)
		}
		t.Logf("drift %+v ppm without compensation: %d dropped, %d starved frames after warm-up", drift, dropped, starved)
	}
}

func TestPushPullDoNotAllocate(t *testing.T) {
	for _, compensate := range []bool{false, true} {
		var p *Pipeline
		if compensate {
			p = newResampled(t, 2, 1440, 4*1440)
		} else {
			p = newFIFO(t, 2, 4*1440)
		}
		in := make([]float32, 360*2)
		out := make([]float32, 480*2)
		for range 20 { // warm up: grow scratch buffers and finish prebuffering
			p.Push(in)
			p.Push(in)
			p.Pull(out)
		}
		if n := testing.AllocsPerRun(200, func() {
			p.Push(in)
			p.Pull(out)
		}); n != 0 {
			t.Errorf("compensate=%v: %v allocations per Push+Pull", compensate, n)
		}
	}
}

func TestUnderrunAfterSilenceIsNotCounted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal float32
		want   int64
	}{
		{"source went idle", 0, 0},
		{"gap in audio", 0.5, 1},
	} {
		p := newResampled(t, 1, 100, MinCapacity(100))
		in := make([]float32, 400)
		for i := range in {
			in[i] = tc.signal
		}
		p.Push(in)
		p.Pull(make([]float32, 1000)) // drains the buffer and runs dry
		if got := p.Stats().Underruns; got != tc.want {
			t.Errorf("%s: underruns = %d, want %d", tc.name, got, tc.want)
		}
	}
}
