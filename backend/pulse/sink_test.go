package pulse

import "testing"

func TestIsOurSink(t *testing.T) {
	ours := sinkArgs("soundman", 48000, 2, "alsa_output.usb")
	if want := "sink_name=soundman rate=48000 channels=2 sink_properties='device.description=Soundman soundman.previous_default=alsa_output.usb'"; ours != want {
		t.Errorf("got  %s\nwant %s", ours, want)
	}
	for name, tc := range map[string]struct {
		module, args string
		want         bool
	}{
		"ours":                {nullSinkModule, ours, true},
		"unquotable default":  {nullSinkModule, sinkArgs("soundman", 48000, 2, "it's"), true},
		"older version":       {nullSinkModule, "sink_name=soundman rate=48000 channels=2 sink_properties=device.description=Soundman", true},
		"another virtual one": {nullSinkModule, sinkArgs("soundman2", 48000, 2, ""), false},
		"made by the user":    {nullSinkModule, "sink_name=soundman rate=48000", false},
		"another module":      {"module-alsa-sink", ours, false},
	} {
		if got := isOurSink(tc.module, tc.args, "soundman"); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
