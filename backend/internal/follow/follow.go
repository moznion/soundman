// Package follow restarts a backend when its output device changes. It is shared by
// the Linux backends, which play to a real sink while a virtual sink of theirs is the
// default one.
package follow

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	// pollInterval is how often the output device is looked at and restarts are retried.
	pollInterval = 500 * time.Millisecond
	// maxRestartFailures is how many restarts in a row may fail before giving up. The
	// sound server can take a moment to settle on another device.
	maxRestartFailures = 10
	// maxPollFailures is how many polls in a row may fail before the session is given
	// up. A stream can fail just before the removal of its device becomes visible.
	maxPollFailures = 4
)

// Reason is why a session ended.
type Reason int

const (
	Done           Reason = iota // the context is done, or an error is returned
	DefaultChanged               // another sink was made the default
	DeviceGone                   // the output device was removed
	RateChanged                  // the output device runs at another sample rate
)

// Change is a reason to start a new session.
type Change struct {
	Reason Reason
	Rate   int // the new sample rate, for RateChanged
}

// IsDefault reports whether an output_device setting means the default device.
func IsDefault(device string) bool { return device == "" || device == "default" }

// Session runs one session until it has to be replaced or ctx is done. rate is the
// sample rate observed on the output device, or 0 if it still has to be determined.
// Session calls running once audio flows.
type Session func(ctx context.Context, rate int, running func()) (Change, error)

// Run runs sessions until ctx is done. A failure to start the first one, or of one
// that is running, is final; replacing a session is retried.
func Run(ctx context.Context, log *slog.Logger, device string, session Session) error {
	rate, failures, ran := 0, 0, false
	for {
		up := false
		ch, err := session(ctx, rate, func() { up = true })
		if up {
			ran, failures = true, 0
		}
		switch {
		case ch.Reason != Done:
			if err != nil {
				log.Warn("cleaning up for a restart failed", "err", err)
			}
			if ch.Reason == DeviceGone && !IsDefault(device) {
				return fmt.Errorf("output device %q disconnected", device)
			}
			ch.log(log)
			rate = ch.Rate
			continue
		case err == nil || !ran || up || ctx.Err() != nil:
			return err
		}
		if failures++; failures >= maxRestartFailures {
			return err
		}
		log.Warn("restart failed; retrying", "err", err)
		rate = 0
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pollInterval):
		}
	}
}

func (c Change) log(log *slog.Logger) {
	switch c.Reason {
	case DefaultChanged:
		log.Info("default output device changed; restarting on the new one")
	case DeviceGone:
		log.Info("output device disconnected; restarting on the default device")
	case RateChanged:
		log.Info("output device sample rate changed; restarting", "rate", c.Rate)
	case Done:
	}
}

// State is what a poll sees.
type State struct {
	Default string // name of the default sink; empty if unknown
	Present bool   // the output device still exists
	Rate    int    // sample rate of the output device; 0 if unknown
}

// Watcher decides when a session has to be replaced.
type Watcher struct {
	Virtual       string // name of the virtual sink
	FollowDefault bool   // another default sink becomes the output device
	Rate          int    // rate to compare the output device's with; 0 to ignore it
	WasDefault    bool   // the virtual sink has been the default

	newRate int // a different rate seen in the previous poll
}

func (w *Watcher) check(s State) Change {
	if !s.Present {
		return Change{Reason: DeviceGone}
	}
	// Until the virtual sink has become the default, another default is just the old one.
	if s.Default == w.Virtual {
		w.WasDefault = true
	} else if w.FollowDefault && w.WasDefault && s.Default != "" {
		return Change{Reason: DefaultChanged}
	}
	if w.Rate == 0 || s.Rate == 0 || s.Rate == w.Rate {
		w.newRate = 0
		return Change{}
	}
	if s.Rate == w.newRate { // it has settled
		return Change{Reason: RateChanged, Rate: s.Rate}
	}
	w.newRate = s.Rate
	return Change{}
}

// Watch polls until the session has to be replaced, ctx is done, or poll or streamErr
// keep failing.
func (w *Watcher) Watch(ctx context.Context, poll func() (State, error), streamErr func() error) (Change, error) {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return Change{}, nil
		case <-tick.C:
		}
		s, err := poll()
		if err == nil {
			if ch := w.check(s); ch.Reason != Done {
				return ch, nil
			}
			err = streamErr()
		}
		if err == nil {
			failures = 0
		} else if failures++; failures >= maxPollFailures {
			return Change{}, err
		}
	}
}
