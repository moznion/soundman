package follow

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
)

func TestCheck(t *testing.T) {
	ours := State{Default: "soundman", Present: true, Rate: 48000}
	with := func(f func(*State)) State { s := ours; f(&s); return s }
	other := with(func(s *State) { s.Default = "usb" })
	rate := func(r int) State { return with(func(s *State) { s.Rate = r }) }
	for name, tc := range map[string]struct {
		w      Watcher
		states []State
		want   Change // of the last state; the others must not cause any
	}{
		"steady":                     {Watcher{FollowDefault: true, Rate: 48000}, []State{ours, ours}, Change{}},
		"default changed":            {Watcher{FollowDefault: true}, []State{ours, other}, Change{Reason: DefaultChanged}},
		"default not taken yet":      {Watcher{FollowDefault: true}, []State{other, other}, Change{}},
		"default changed at once":    {Watcher{FollowDefault: true, WasDefault: true}, []State{other}, Change{Reason: DefaultChanged}},
		"default unknown":            {Watcher{FollowDefault: true}, []State{ours, with(func(s *State) { s.Default = "" })}, Change{}},
		"default changed, fixed":     {Watcher{}, []State{ours, other}, Change{}},
		"device gone":                {Watcher{}, []State{ours, with(func(s *State) { s.Present = false })}, Change{Reason: DeviceGone}},
		"rate changed":               {Watcher{Rate: 48000}, []State{ours, rate(44100), rate(44100)}, Change{RateChanged, 44100}},
		"rate not settled":           {Watcher{Rate: 48000}, []State{rate(44100), rate(96000)}, Change{}},
		"rate changed only briefly":  {Watcher{Rate: 48000}, []State{rate(44100), ours, rate(44100)}, Change{}},
		"rate unknown":               {Watcher{Rate: 48000}, []State{rate(0), rate(0)}, Change{}},
		"rate changed, not followed": {Watcher{}, []State{rate(44100), rate(44100)}, Change{}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.w.Virtual = "soundman"
			for i, s := range tc.states {
				want := Change{}
				if i == len(tc.states)-1 {
					want = tc.want
				}
				if got := tc.w.check(s); got != want {
					t.Errorf("state %d: got %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func TestWatchToleratesBriefFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		n := 0
		// The stream fails first, then the device turns out to be gone.
		w := Watcher{}
		ch, err := w.Watch(t.Context(), func() (State, error) {
			n++
			return State{Present: n < 3}, nil
		}, func() error { return boom })
		if ch.Reason != DeviceGone || err != nil {
			t.Errorf("got %+v, %v", ch, err)
		}
		if _, err := w.Watch(t.Context(), func() (State, error) { return State{}, boom }, nil); !errors.Is(err, boom) {
			t.Errorf("lasting failure: got %v", err)
		}
	})
}

type step struct {
	up  bool
	ch  Change
	err error
}

// runSteps runs sessions that end as given and returns the rates they were started with.
func runSteps(t *testing.T, device string, steps ...step) (rates []int, err error) {
	t.Helper()
	err = Run(t.Context(), slog.New(slog.DiscardHandler), device, func(_ context.Context, rate int, running func()) (Change, error) {
		if len(rates) == len(steps) {
			t.Fatal("too many sessions")
		}
		s := steps[len(rates)]
		rates = append(rates, rate)
		if s.up {
			running()
		}
		return s.ch, s.err
	})
	return rates, err
}

func TestRun(t *testing.T) {
	boom := errors.New("boom")
	gone := step{up: true, ch: Change{Reason: DeviceGone}}
	failed := step{err: boom}
	done := step{up: true}
	manyFailures := []step{gone}
	for range maxRestartFailures {
		manyFailures = append(manyFailures, failed)
	}
	for name, tc := range map[string]struct {
		device string
		steps  []step
		err    string
	}{
		"done":                         {"", []step{done}, ""},
		"first start fails":            {"", []step{failed}, "boom"},
		"fails while running":          {"", []step{{up: true, err: boom}}, "boom"},
		"restart is retried":           {"default", []step{gone, failed, failed, done}, ""},
		"restart keeps failing":        {"", manyFailures, "boom"},
		"chosen device gone":           {"usb", []step{gone}, "\"usb\" disconnected"},
		"cleanup failure is not final": {"", []step{{up: true, ch: Change{Reason: DefaultChanged}, err: boom}, done}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rates, err := runSteps(t, tc.device, tc.steps...)
				if len(rates) != len(tc.steps) {
					t.Errorf("%d sessions, want %d", len(rates), len(tc.steps))
				}
				if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
					t.Errorf("got %v, want %q", err, tc.err)
				}
			})
		})
	}
}

// The observed rate is handed on, as the device may report another one while idle. It
// does not apply to another device.
func TestRunHandsRateOn(t *testing.T) {
	rates, err := runSteps(t, "",
		step{up: true, ch: Change{RateChanged, 44100}},
		step{up: true, ch: Change{Reason: DefaultChanged}},
		step{up: true})
	if err != nil || len(rates) != 3 || rates[0] != 0 || rates[1] != 44100 || rates[2] != 0 {
		t.Errorf("rates %v, err %v", rates, err)
	}
}
