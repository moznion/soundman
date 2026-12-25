//go:build darwin && cgo

package coreaudio

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

type fakeEngine struct {
	ev      event // eventDone runs until the context is done
	running *int
}

func (f *fakeEngine) watch(ctx context.Context) event {
	if f.ev == eventDone {
		<-ctx.Done()
	}
	return f.ev
}

func (f *fakeEngine) stop() { *f.running-- }

func TestSupervise(t *testing.T) {
	broken := errors.New("broken")
	repeat := func(n int, err error) []any {
		s := make([]any, n)
		for i := range s {
			s[i] = err
		}
		return s
	}
	seq := func(parts ...[]any) (s []any) {
		for _, p := range parts {
			s = append(s, p...)
		}
		return s
	}

	tests := []struct {
		name    string
		device  string
		starts  []any // each an event that ends the engine, or an error from start
		want    error
		wantErr bool
	}{
		{name: "runs until done", starts: []any{eventDone}},
		{name: "first start fails", starts: []any{broken}, want: broken},
		{name: "rate changed", starts: []any{eventRateChanged, eventDone}},
		{name: "rate changed on a named device", device: "Headphones", starts: []any{eventRateChanged, eventDone}},
		{name: "default changed", starts: []any{eventDefaultChanged, eventDone}},
		{name: "device gone", starts: []any{eventDeviceGone, eventDone}},
		{name: "named device gone", device: "Headphones", starts: []any{eventDeviceGone}, wantErr: true},
		{name: "transient failures", starts: seq([]any{eventRateChanged}, repeat(maxRestartFailures-1, broken), []any{eventDone})},
		{name: "persistent failure", starts: seq([]any{eventRateChanged}, repeat(maxRestartFailures, broken)), want: broken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				n, running := 0, 0
				err := supervise(ctx, slog.New(slog.DiscardHandler), tt.device, func(context.Context) (engine, error) {
					if running != 0 {
						t.Error("started an engine while another one is running")
					}
					if n == len(tt.starts) {
						t.Fatal("too many starts")
					}
					s := tt.starts[n]
					n++
					if err, ok := s.(error); ok {
						return nil, err
					}
					running++
					return &fakeEngine{ev: s.(event), running: &running}, nil
				})
				if tt.want != nil && !errors.Is(err, tt.want) {
					t.Errorf("err = %v, want %v", err, tt.want)
				}
				if wantErr := tt.wantErr || tt.want != nil; (err != nil) != wantErr {
					t.Errorf("err = %v, want error: %v", err, wantErr)
				}
				if n != len(tt.starts) {
					t.Errorf("%d starts, want %d", n, len(tt.starts))
				}
				if running != 0 {
					t.Errorf("%d engine(s) left running", running)
				}
			})
		})
	}
}

func TestSuperviseStopsWhileRetrying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*pollInterval)
		defer cancel()
		first, running := true, 0
		err := supervise(ctx, slog.New(slog.DiscardHandler), "", func(context.Context) (engine, error) {
			if first {
				first = false
				running++
				return &fakeEngine{ev: eventRateChanged, running: &running}, nil
			}
			return nil, errors.New("broken")
		})
		if err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}
