package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/moznion/soundman/config"
)

func TestLoggerWritesJSON(t *testing.T) {
	var buf bytes.Buffer
	newLogger(&buf).Info("starting", "rate", config.RateAuto, "configured", config.Rate(48000),
		"correction_ppm", round1(17.94), "err", errors.New(`device "gone" disconnected`))
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v: %q", err, buf.String())
	}
	for k, want := range map[string]any{
		"level": "INFO", "msg": "starting", "rate": "auto", "configured": 48000.0,
		"correction_ppm": 17.9, "err": `device "gone" disconnected`,
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if got["time"] == nil {
		t.Error("no time")
	}
}
