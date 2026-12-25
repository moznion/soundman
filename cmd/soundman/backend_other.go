//go:build !darwin

package main

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/moznion/soundman/backend/pipewire"
	"github.com/moznion/soundman/backend/pulse"
	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/pipeline"
)

// nativePipeWire is set while the native PipeWire backend is in use.
var nativePipeWire atomic.Bool

// backendStats returns backend counters for the statistics log, as cumulative values.
// Only PipeWire's native API tells when a cycle was due, so the pulse backend has fewer.
func backendStats() []counter {
	if !nativePipeWire.Load() {
		return []counter{
			{"overloads", pulse.Overloads()},
			{"input_gaps", pulse.InputGaps()},
		}
	}
	return []counter{
		{"overloads", pipewire.Overloads()},
		{"discontinuities", pipewire.Discontinuities()},
		{"late_callbacks", pipewire.LateCallbacks()},
		{"input_gaps", pipewire.InputGaps()},
	}
}

// runBackend streams system audio through p with the backend selected in cfg.
// "auto" uses native PipeWire when this binary supports it and a PipeWire daemon
// is reachable, and the PulseAudio protocol otherwise. Both servers convert sample
// rates themselves, so p is only prepared for another one if the rate is automatic.
func runBackend(ctx context.Context, cfg *config.Config, latency time.Duration, recordDir string, p *pipeline.Pipeline, prepare func(rate, bufferFrames int) error) error {
	// The default suits Core Audio, and the example file sets it, so it cannot be told from
	// a choice. The backends derive a better value from the latency.
	bufferFrames := cfg.BufferFrames
	if bufferFrames == config.Default().BufferFrames {
		bufferFrames = 0
	}
	runPulse := func() error {
		slog.Info("backend", "name", "pulse")
		return pulse.Run(ctx, pulse.Options{
			SampleRate:   int(cfg.SampleRate),
			Channels:     cfg.Channels,
			Latency:      latency,
			BufferFrames: bufferFrames,
			OutputDevice: cfg.OutputDevice,
			VirtualSink:  cfg.VirtualSink,
			Prepare:      prepare,
			RecordDir:    recordDir,
		}, p)
	}
	if cfg.Backend == "pulse" {
		return runPulse()
	}
	nativePipeWire.Store(true)
	err := pipewire.Run(ctx, pipewire.Options{
		SampleRate:   int(cfg.SampleRate),
		Channels:     cfg.Channels,
		Latency:      latency,
		BufferFrames: bufferFrames,
		OutputDevice: cfg.OutputDevice,
		VirtualSink:  cfg.VirtualSink,
		Prepare:      prepare,
		RecordDir:    recordDir,
		Logger:       slog.Default().With("backend", "pipewire"),
	}, p)
	if cfg.Backend == "auto" && errors.Is(err, pipewire.ErrUnavailable) {
		nativePipeWire.Store(false)
		slog.Debug("falling back to the PulseAudio protocol", "reason", err)
		return runPulse()
	}
	return err
}
