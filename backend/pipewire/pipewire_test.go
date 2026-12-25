package pipewire

import (
	"testing"
	"time"
)

func TestSinkJSON(t *testing.T) {
	for _, name := range []string{"soundman", `odd "name"\`, "alsa_output.pci-0000_00_1f.3.analog-stereo"} {
		if got := sinkName(sinkJSON(name)); got != name {
			t.Errorf("round trip of %q gave %q", name, got)
		}
	}
	// As written by WirePlumber and pipewire-pulse.
	if got := sinkName(`{ "name": "real" }`); got != "real" {
		t.Errorf("sinkName = %q, want real", got)
	}
	for _, v := range []string{"", "real", `{"name": 1}`, "{}"} {
		if got := sinkName(v); got != "" {
			t.Errorf("sinkName(%q) = %q, want empty", v, got)
		}
	}
}

func TestQuantum(t *testing.T) {
	if got := quantum(30*time.Millisecond, 48000); got != 720 {
		t.Errorf("quantum(30ms) = %d, want 720", got)
	}
	if got := quantum(time.Millisecond, 8000); got != 16 {
		t.Errorf("quantum(1ms @ 8k) = %d, want the floor of 16", got)
	}
}

func TestPeriod(t *testing.T) {
	o := Options{Latency: 30 * time.Millisecond}
	if frames, minBuffer := o.period(48000); frames != 720 || minBuffer != 0 {
		t.Errorf("from the latency: %d frames, buffer %d", frames, minBuffer)
	}
	o.BufferFrames = 2048
	if frames, minBuffer := o.period(48000); frames != 2048 || minBuffer != 4096 {
		t.Errorf("chosen: %d frames, buffer %d", frames, minBuffer)
	}
}
