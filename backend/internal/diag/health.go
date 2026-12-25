// Package diag finds problems with the audio that a backend moves through a pipeline:
// it records audio, counts gaps in it and logs conditions that leave the user without
// sound.
package diag

import (
	"log/slog"
	"time"
)

const (
	// stallTimeout is how long the system may not ask for audio before it is an error.
	stallTimeout = 3 * time.Second
	// silenceTimeout is how long other processes may play with nothing captured
	// before a problem with capturing is suspected.
	silenceTimeout = 10 * time.Second
)

// Health logs conditions that leave the user without sound. It outlives restarts of
// the backend's streams.
type Health struct {
	Log     *slog.Logger
	Stalled string // logged when audio stops being requested while others play
	Silent  string // logged when others play but nothing was ever captured

	heard       bool      // any sound was captured, so capturing works
	silentSince time.Time // since when others play without anything captured; zero if not
	silenceDone bool      // the silence warning was logged

	callbacks    int64
	lastCallback time.Time // when callbacks was last seen to change, or not to matter
	stalled      bool
}

// Started resets what belongs to a single run of the streams.
func (h *Health) Started(now time.Time) {
	h.callbacks, h.lastCallback = 0, now
	h.silentSince = time.Time{}
}

// Check looks at the state of the streams: the number of callbacks so far, whether it ever
// captured sound, and whether other processes are playing (only called if needed).
func (h *Health) Check(now time.Time, callbacks int64, heard bool, playing func() bool) {
	h.heard = h.heard || heard
	idle := callbacks == h.callbacks
	if idle || !h.heard && !h.silenceDone {
		h.checkPlaying(now, idle, playing())
	}
	if !idle {
		if h.stalled {
			h.stalled = false
			h.Log.Info("audio is flowing again")
		}
		h.callbacks, h.lastCallback = callbacks, now
	}
}

func (h *Health) checkPlaying(now time.Time, idle, playing bool) {
	if !playing { // nothing to hear, so nothing is wrong
		h.lastCallback, h.silentSince = now, time.Time{}
		return
	}
	if idle {
		if d := now.Sub(h.lastCallback); d >= stallTimeout && !h.stalled {
			h.stalled = true
			h.Log.Error(h.Stalled)
		}
		return
	}
	if h.heard || h.silenceDone {
		return
	}
	if h.silentSince.IsZero() {
		h.silentSince = now
	}
	if now.Sub(h.silentSince) >= silenceTimeout {
		h.silenceDone = true
		h.Log.Warn(h.Silent)
	}
}
