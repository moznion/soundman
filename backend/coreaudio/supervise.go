//go:build darwin && cgo

package coreaudio

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// event is why an engine has to stop.
type event int

const (
	eventDone           event = iota // the context is done
	eventDeviceGone                  // the output device was disconnected
	eventDefaultChanged              // the default output device changed
	eventRateChanged                 // something else changed the output device's sample rate
)

// engine is a running tap and output device.
type engine interface {
	// watch blocks until the engine has to stop.
	watch(ctx context.Context) event
	stop()
}

// pollInterval is how often device changes are checked for and restarts are retried.
const pollInterval = 500 * time.Millisecond

// maxRestartFailures is how many restarts in a row may fail before giving up. Devices
// can be briefly unusable while they reconfigure.
const maxRestartFailures = 10

// supervise runs engines from start until ctx is done, replacing them when the output
// device changes. start returns a nil engine if ctx ended first. Failing to start the
// first engine is an error right away; later ones are retried.
func supervise(ctx context.Context, log *slog.Logger, device string, start func(context.Context) (engine, error)) error {
	follow := device == "" || device == "default"
	e, err := start(ctx)
	if err != nil {
		return err
	}
	for e != nil {
		ev := e.watch(ctx)
		e.stop()
		switch ev {
		case eventDone:
			return nil
		case eventDefaultChanged:
			log.Info("default output device changed; restarting on the new one")
		case eventRateChanged:
			log.Info("output device sample rate changed; restarting")
		case eventDeviceGone:
			if !follow {
				return fmt.Errorf("output device %q disconnected", device)
			}
			log.Info("output device disconnected; restarting on the default device")
		}
		if e, err = restart(ctx, log, start); err != nil {
			return err
		}
	}
	return nil
}

// restart starts an engine, retrying while the device settles. No engine runs
// meanwhile, so other processes play directly to their output device.
func restart(ctx context.Context, log *slog.Logger, start func(context.Context) (engine, error)) (engine, error) {
	for failures := 0; ; {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(pollInterval):
		}
		e, err := start(ctx)
		if err == nil {
			return e, nil
		}
		if failures++; failures >= maxRestartFailures {
			return nil, err
		}
		log.Warn("restart failed; retrying", "err", err)
	}
}
