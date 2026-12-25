package main

import (
	"context"
	"time"

	"github.com/moznion/soundman/backend/coreaudio"
	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/pipeline"
)

// backendStats returns backend counters for the statistics log, as cumulative values.
// Overloads are missed deadlines, which the pipeline cannot see on macOS because one
// callback both captures and plays.
func backendStats() []counter {
	return []counter{
		{"overloads", coreaudio.Overloads()},
		{"discontinuities", coreaudio.Discontinuities()},
		{"late_callbacks", coreaudio.LateCallbacks()},
		{"input_gaps", coreaudio.InputGaps()},
	}
}

// runBackend streams system audio through p with Core Audio. The latency is held
// by the pipeline, plus the IO buffer of the one device that the tap and the output
// share. prepare sets p up for the output device. recordDir may be empty.
func runBackend(ctx context.Context, cfg *config.Config, _ time.Duration, recordDir string, p *pipeline.Pipeline, prepare func(rate, bufferFrames int) error) error {
	return coreaudio.Run(ctx, coreaudio.Options{
		SampleRate:   int(cfg.SampleRate),
		Channels:     cfg.Channels,
		BufferFrames: cfg.BufferFrames,
		OutputDevice: cfg.OutputDevice,
		Name:         cfg.VirtualSink,
		Prepare:      prepare,
		RecordDir:    recordDir,
	}, p)
}
