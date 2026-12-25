package main

import (
	"runtime/metrics"
)

// runtimeStats is a cheap snapshot of the process's own resource use, logged with
// the pipeline stats so that leaks show up as a steady climb over hours or days.
type runtimeStats struct {
	HeapKiB    uint64 // live heap as of the last GC; unlike total heap use, it excludes garbage
	Goroutines uint64
}

var runtimeSamples = []metrics.Sample{
	{Name: "/gc/heap/live:bytes"},
	{Name: "/sched/goroutines:goroutines"},
}

// readRuntimeStats reads runtime metrics. Unlike runtime.ReadMemStats it does not
// stop the world, so it is safe to call next to the audio goroutines.
func readRuntimeStats() runtimeStats {
	s := make([]metrics.Sample, len(runtimeSamples))
	copy(s, runtimeSamples)
	metrics.Read(s)
	return runtimeStats{HeapKiB: value(s[0]) / 1024, Goroutines: value(s[1])}
}

func value(s metrics.Sample) uint64 {
	if s.Value.Kind() != metrics.KindUint64 {
		return 0 // metric not supported by this runtime
	}
	return s.Value.Uint64()
}
