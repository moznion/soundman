package pulse

import (
	"sync/atomic"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"

	"github.com/moznion/soundman/backend/internal/diag"
)

var overloads, inputGaps atomic.Int64

// Overloads returns how many times the sound server ran out of audio to play because it
// was not delivered in time, since the process started. Playback is looked at twice a
// second, so several in quick succession count once.
func Overloads() int64 { return overloads.Load() }

// InputGaps returns how many times the captured audio was cut off by a short stretch of
// digital silence, since the process started. The source may have played it like that.
func InputGaps() int64 { return inputGaps.Load() }

// observer is what outlives sessions.
type observer struct {
	rec    *diag.Recorder
	health *diag.Health
}

// observe looks for problems with the streams. Requests that fail are ignored here; a
// lost connection is noticed elsewhere.
func (s *streams) observe(c *pulse.Client, tap *diag.Tap, h *diag.Health, virtual *pulse.Sink) {
	now := time.Now()
	select {
	case <-s.started:
	default:
		h.Started(now) // starting can take a while, and has its own timeout
		return
	}
	tap.Check(h, now, func() bool { return appsPlaying(c, virtual) })

	var l proto.GetPlaybackLatencyReply
	if err := c.RawRequest(&proto.GetPlaybackLatency{StreamIndex: s.play.StreamIndex()}, &l); err != nil {
		return
	}
	if l.PlayingFor < s.playingFor { // it starts over after an underrun
		overloads.Add(1)
	}
	s.playingFor = l.PlayingFor
}

// appsPlaying reports whether any application is playing to the virtual sink.
func appsPlaying(c *pulse.Client, virtual *pulse.Sink) bool {
	var inputs proto.GetSinkInputInfoListReply
	if err := c.RawRequest(&proto.GetSinkInputInfoList{}, &inputs); err != nil {
		return false
	}
	for _, in := range inputs {
		if in.SinkIndex == virtual.SinkIndex() && !in.Corked && !in.Muted {
			return true
		}
	}
	return false
}
