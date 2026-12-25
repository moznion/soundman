package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/moznion/soundman/pipeline"
)

const (
	// glitchCheckInterval is how often the glitch counters are looked at.
	glitchCheckInterval = time.Second
	// glitchReportInterval limits warnings while glitches keep occurring.
	glitchReportInterval = 10 * time.Second
)

// monitorGlitches warns soon after audio glitches, independently of the periodic
// statistics, until ctx is done.
func monitorGlitches(ctx context.Context, p *pipeline.Pipeline) {
	m := glitchMonitor{reported: glitchCounters(p)}
	tick := time.NewTicker(glitchCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if attrs := m.check(now, glitchCounters(p)); attrs != nil {
				slog.Warn("audio glitch", attrs...)
			}
		}
	}
}

// glitchCounters returns all counters of which any increase is an audible glitch.
func glitchCounters(p *pipeline.Pipeline) []counter {
	s := p.Stats()
	return append([]counter{{"dropped_frames", s.Dropped}, {"underruns", s.Underruns}}, backendStats()...)
}

// glitchMonitor decides when to report glitches: the first one at once, further ones
// summed up at most every glitchReportInterval.
type glitchMonitor struct {
	reported []counter // values as of the last report
	last     time.Time // of the last report; zero if none
}

// check returns the increases since the last report as log attributes, or nil if there
// is nothing to report now.
func (m *glitchMonitor) check(now time.Time, cur []counter) []any {
	if !m.last.IsZero() && now.Sub(m.last) < glitchReportInterval {
		return nil
	}
	var attrs []any
	for _, c := range cur {
		if d := c.value - valueOf(m.reported, c.name); d != 0 {
			attrs = append(attrs, c.name, d)
		}
	}
	if attrs != nil {
		m.reported, m.last = cur, now
	}
	return attrs
}
