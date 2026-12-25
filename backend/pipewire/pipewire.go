// Package pipewire runs a pipeline against PipeWire through its native API (libpipewire).
//
// The virtual sink is a stream node of class Audio/Sink owned by this process, so it
// disappears with the process even on a crash. Processed audio is played by a second
// stream pinned to the real output device. Both streams share a node group, so they are
// driven by the output device's clock in the same graph cycle.
//
// The native backend needs cgo and libpipewire-0.3 and is only built with
// `-tags pipewire` on Linux; otherwise Run reports ErrUnavailable.
package pipewire

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

// ErrUnavailable is returned (wrapped) by Run when the native backend cannot be used
// at all: the binary was built without it, or no PipeWire daemon accepts connections.
// Nothing has been changed on the system when it is returned, so the caller may fall
// back to another backend.
var ErrUnavailable = errors.New("PipeWire native backend unavailable")

// Options configures the backend.
type Options struct {
	// SampleRate of the virtual sink and the streams. 0 uses the output device's rate.
	SampleRate int
	Channels   int
	Latency    time.Duration
	// BufferFrames is the graph period to request. 0 derives it from Latency.
	BufferFrames int
	// OutputDevice is the node name or description of the sink to play to. Empty or "default" selects
	// the current default sink and moves along when another one is made the default or it
	// is removed.
	OutputDevice string
	// VirtualSink is the node name of the sink that applications play to.
	VirtualSink string
	// Prepare sets the pipeline up for a sample rate, to buffer at least minBuffer frames,
	// before audio flows, also on each restart. It is required if SampleRate is 0.
	Prepare func(sampleRate, minBuffer int) error
	// RecordDir, if set, is where the last minute of captured (in.wav) and played
	// (out.wav) audio is written when Run returns.
	RecordDir string
	Logger    *slog.Logger
}

// sinkJSON encodes a node name the way the session manager stores default sinks in
// the "default" metadata.
func sinkJSON(name string) string {
	b, _ := json.Marshal(struct { // cannot fail for a string field
		Name string `json:"name"`
	}{name})
	return string(b)
}

// sinkName decodes a default-sink metadata value; it returns "" when the value is not of that form.
func sinkName(value string) string {
	var v struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(value), &v) != nil {
		return ""
	}
	return v.Name
}

// quantum returns the graph period, in frames, requested for a latency: half of it.
// PipeWire rounds it down to a power of two, and the whole graph then has to finish
// within that period. A cycle that capture misses while playback runs drains the
// pipeline by one period, so a shorter period, which is missed far more often, causes
// underruns; a longer one would leave no headroom below the pipeline's target.
func quantum(latency time.Duration, rate int) int {
	return max(16, int(latency.Seconds()*float64(rate)/2))
}

// period returns the graph period to request, in frames, and how much the pipeline has
// to buffer at least for it: two periods, as quantum explains.
func (o *Options) period(rate int) (frames, minBuffer int) {
	if o.BufferFrames > 0 {
		return o.BufferFrames, 2 * o.BufferFrames
	}
	return quantum(o.Latency, rate), 0
}
