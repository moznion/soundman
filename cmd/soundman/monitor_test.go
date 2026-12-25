package main

import (
	"reflect"
	"testing"
	"time"
)

func TestGlitchMonitor(t *testing.T) {
	counters := func(dropped, underruns int64) []counter {
		return []counter{{"dropped_frames", dropped}, {"underruns", underruns}}
	}
	m := glitchMonitor{reported: counters(5, 0)}
	start := time.Now()
	for _, step := range []struct {
		sec  int
		cur  []counter
		want []any
	}{
		{0, counters(5, 0), nil}, // glitches from before are not reported
		{1, counters(5, 1), []any{"underruns", int64(1)}},
		{2, counters(5, 2), nil}, // held back
		{9, counters(7, 3), nil},
		{11, counters(7, 3), []any{"dropped_frames", int64(2), "underruns", int64(2)}},
		{30, counters(7, 3), nil},
		{31, counters(8, 3), []any{"dropped_frames", int64(1)}}, // at once again
	} {
		got := m.check(start.Add(time.Duration(step.sec)*time.Second), step.cur)
		if !reflect.DeepEqual(got, step.want) {
			t.Errorf("at %d s: got %v, want %v", step.sec, got, step.want)
		}
	}
}
