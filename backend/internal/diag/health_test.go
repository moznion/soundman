package diag

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestHealth(t *testing.T) {
	const pollInterval = 500 * time.Millisecond
	const (
		stall   = "level=ERROR"
		silence = "level=WARN"
		resumed = "level=INFO"
	)
	type phase struct {
		sec                       int
		flowing, audible, playing bool
		restart                   bool // a new engine starts first
	}
	for name, tc := range map[string]struct {
		phases []phase
		want   []string
	}{
		"normal":                  {[]phase{{sec: 60, flowing: true, audible: true, playing: true}}, nil},
		"nothing playing":         {[]phase{{sec: 60, flowing: true}}, nil},
		"IO pauses when idle":     {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 60}, {sec: 5, flowing: true, audible: true, playing: true}}, nil},
		"no permission":           {[]phase{{sec: 60, flowing: true, playing: true}}, []string{silence}},
		"short silent playback":   {[]phase{{sec: 5, flowing: true, playing: true}, {sec: 5, flowing: true}, {sec: 5, flowing: true, playing: true}}, nil},
		"silence after sound":     {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 60, flowing: true, playing: true}}, nil},
		"silence after restart":   {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 60, flowing: true, playing: true, restart: true}}, nil},
		"stall":                   {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 60, playing: true}}, []string{stall}},
		"stall and recovery":      {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 10, playing: true}, {sec: 5, flowing: true, audible: true, playing: true}}, []string{stall, resumed}},
		"recovery by restart":     {[]phase{{sec: 10, playing: true}, {sec: 5, flowing: true, audible: true, playing: true, restart: true}}, []string{stall, resumed}},
		"hiccup":                  {[]phase{{sec: 5, flowing: true, audible: true, playing: true}, {sec: 2, playing: true}, {sec: 5, flowing: true, audible: true, playing: true}}, nil},
		"playing after long idle": {[]phase{{sec: 60}, {sec: 2, playing: true}, {sec: 5, flowing: true, audible: true, playing: true}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			h := &Health{Log: slog.New(slog.NewTextHandler(&buf, nil)), Stalled: "stalled", Silent: "silent"}
			now := time.Now()
			h.Started(now)
			var callbacks int64
			heard := false
			for _, p := range tc.phases {
				if p.restart {
					callbacks, heard = 0, false
					h.Started(now)
				}
				for range p.sec * 2 {
					now = now.Add(pollInterval)
					if p.flowing {
						callbacks += 40
						heard = heard || p.audible
					}
					h.Check(now, callbacks, heard, func() bool { return p.playing })
				}
			}
			var got []string
			for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				if line != "" {
					got = append(got, line)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d message(s), want %d:\n%s", len(got), len(tc.want), buf.String())
			}
			for i := range got {
				if !strings.Contains(got[i], tc.want[i]) {
					t.Errorf("message %d: got %q, want %s", i, got[i], tc.want[i])
				}
			}
		})
	}
}
