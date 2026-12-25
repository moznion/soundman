package main

import (
	"log/slog"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRepeatedControlDoesNotLeak runs the state changes a long-lived instance sees
// (reloads, toggles, status queries over the socket) many times while audio flows,
// and checks that the heap and goroutine count return to where they started.
// Steady-state audio processing is covered by the allocation tests in pipeline.
func TestRepeatedControlDoesNotLeak(t *testing.T) {
	// The controller logs every command; keep thousands of lines out of the test output.
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	socket, cfgPath, p := startController(t)
	in := make([]float32, 480*2)
	for i := range in {
		in[i] = float32(0.5 * math.Sin(float64(i)/10))
	}
	out := make([]float32, len(in))
	cycle := func(i int) {
		// Alternate between two configs so that every reload builds a different chain.
		if i%2 == 0 {
			writeFile(t, cfgPath, "chain:\n  - type: gain\n    db: -6\n  - type: compressor\n    mix: 0.5\n")
		} else {
			writeFile(t, cfgPath, "chain:\n  - type: eq\n    bands: [{type: peaking, freq: 1000, gain_db: 3}]\n")
		}
		for _, cmd := range []string{"reload", "toggle", "status"} {
			mustSend(t, socket, cmd)
			for range 4 { // through the whole crossfade, so every transition completes
				p.Push(in)
				p.Pull(out)
			}
		}
	}

	const warmup, cycles = 200, 3000
	for i := range warmup {
		cycle(i)
	}
	heap0, gr0 := settledHeap(), runtime.NumGoroutine()
	for i := range cycles {
		cycle(i)
	}
	heap1 := settledHeap()
	gr1 := runtime.NumGoroutine()
	// Connection handlers exit right after replying; give the last ones a moment.
	for deadline := time.Now().Add(2 * time.Second); gr1 > gr0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		gr1 = runtime.NumGoroutine()
	}

	t.Logf("heap %d -> %d KiB, goroutines %d -> %d after %d cycles", heap0/1024, heap1/1024, gr0, gr1, cycles)
	// A leak of 10 bytes per command would exceed this (3000 cycles x 3 commands).
	// What does grow, by some tens of KiB, is the runtime's own bookkeeping for
	// threads and goroutines, which levels off.
	if grown := int64(heap1) - int64(heap0); grown > 256<<10 {
		t.Errorf("heap grew by %d KiB over %d cycles", grown/1024, cycles)
	}
	if gr1 > gr0 {
		t.Errorf("goroutines grew from %d to %d", gr0, gr1)
	}
	if s := mustSend(t, socket, "status"); !strings.Contains(s, "heap_kib=") || !strings.Contains(s, "goroutines=") {
		t.Errorf("status lacks runtime stats: %q", s)
	}
}

// settledHeap returns the live heap after garbage collection.
func settledHeap() uint64 {
	var ms runtime.MemStats
	runtime.GC()
	runtime.GC() // the second cycle frees objects whose finalizers ran in the first
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}
