//go:build darwin && cgo

package coreaudio

/*
#cgo CFLAGS: -fobjc-arc -Wall -Werror=unguarded-availability-new
#cgo LDFLAGS: -framework CoreAudio -framework Foundation
#include <stdlib.h>
#include "engine_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/cgo"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/moznion/soundman/backend/internal/diag"
	"github.com/moznion/soundman/pipeline"
)

// minBluetoothBuffer is the buffer size below which a Bluetooth headset was observed to
// drop out, without any sign of it on this side.
const minBluetoothBuffer = 1024

// session is what the IOProc reaches through a cgo.Handle.
type session struct {
	p        *pipeline.Pipeline
	channels int
	rate     int            // set before audio flows
	rec      *diag.Recorder // nil unless recording
	gaps     diag.GapDetector
}

var inputGaps atomic.Int64

//export soundmanProcess
func soundmanProcess(h C.uintptr_t, in, out *C.float, frames C.int) {
	s := cgo.Handle(h).Value().(*session)
	n := int(frames) * s.channels
	captured, played := unsafe.Slice((*float32)(unsafe.Pointer(in)), n), unsafe.Slice((*float32)(unsafe.Pointer(out)), n)
	s.p.Push(captured)
	s.p.Pull(played)
	if g := s.gaps.Count(captured, s.channels, s.rate); g > 0 {
		inputGaps.Add(int64(g))
	}
	if s.rec != nil {
		s.rec.AddIn(captured)
		s.rec.AddOut(played)
	}
}

// Overloads returns how many times Core Audio reported that audio was not processed
// in time, since the process started. Dropouts past Core Audio, such as on a
// Bluetooth link, are not included.
func Overloads() int64 { return int64(C.sm_overloads()) }

// Discontinuities returns how many times the device's clock skipped audio while
// sound was playing, since the process started.
func Discontinuities() int64 { return int64(C.sm_discontinuities()) }

// LateCallbacks returns how many times processing finished only after its audio was due
// at the output device, since the process started.
func LateCallbacks() int64 { return int64(C.sm_late()) }

// InputGaps returns how many times the captured audio was cut off by a short stretch of
// digital silence, since the process started. The source may have played it like that.
func InputGaps() int64 { return inputGaps.Load() }

// Run taps system audio and streams it through p until ctx is done or the output
// device fails. Other processes' playback is unmuted on return.
func Run(ctx context.Context, opts Options, p *pipeline.Pipeline) error {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	if opts.Channels != 1 && opts.Channels != 2 {
		return fmt.Errorf("unsupported channel count: %d", opts.Channels)
	}

	s := &session{p: p, channels: opts.Channels, rec: diag.NewRecorder(opts.RecordDir)}
	h := cgo.NewHandle(s)
	deleteHandle := true
	defer func() {
		// Only once the engine can no longer call into Go.
		if deleteHandle {
			h.Delete()
			s.rec.Save(log, opts.RecordDir, "max_callback_ms", float64(C.sm_max_callback_ns())/1e6,
				"min_margin_ms", float64(C.sm_min_margin_ns())/1e6)
		}
	}()

	hl := &diag.Health{
		Log:     log,
		Stalled: "audio stopped: Core Audio is not requesting any although other applications are playing",
		Silent: "other applications are playing but only silence is captured; unless they really play silence, " +
			"allow recording system audio for the application that started soundman and restart it " +
			"(System Settings > Privacy & Security > Screen & System Audio Recording)",
	}
	return supervise(ctx, log, opts.OutputDevice, func(ctx context.Context) (engine, error) {
		e, info, err := start(ctx, log, opts, s, h)
		if err != nil {
			return nil, err
		}
		if e == nil { // interrupted while starting; the engine may still come up
			deleteHandle = false
			return nil, nil
		}
		attrs := []any{
			"name", C.GoString(&info.device_name[0]), "uid", C.GoString(&info.device_uid[0]),
			"rate", float64(info.sample_rate), "buffer_frames", uint32(info.buffer_frames),
			"channels", uint32(info.output_channels),
		}
		if info.original_rate > 0 {
			attrs = append(attrs, "rate_changed_from", float64(info.original_rate))
		}
		log.Info("output device", attrs...)
		if got := int(info.buffer_frames); opts.BufferFrames > 0 && got != opts.BufferFrames {
			log.Warn("the output device does not use the requested buffer size", "requested", opts.BufferFrames, "actual", got)
		}
		if n := int(info.buffer_frames); info.bluetooth != 0 && n < minBluetoothBuffer {
			log.Warn("the buffer is small for a Bluetooth device; if the sound drops out, raise buffer_frames",
				"buffer_frames", n, "recommended", minBluetoothBuffer)
		}
		log.Info("tapping system audio")
		hl.Started(time.Now())
		return &tapEngine{e, hl}, nil
	})
}

// startHint is how long starting may take before the permission hint is logged.
const startHint = 3 * time.Second

// start starts an engine. Starting blocks while macOS asks for the System Audio
// Recording permission; if ctx is done meanwhile, start returns a nil engine and
// leaves the pending start behind (the process is about to exit, which removes the tap).
func start(ctx context.Context, log *slog.Logger, opts Options, s *session, h cgo.Handle) (*C.sm_engine, *C.sm_info, error) {
	type result struct {
		e    *C.sm_engine
		info *C.sm_info
		err  error
	}
	done := make(chan result, 1)
	go func() {
		device := C.CString(opts.OutputDevice)
		defer C.free(unsafe.Pointer(device))
		name := C.CString(opts.Name)
		defer C.free(unsafe.Pointer(name))
		info := (*C.sm_info)(C.calloc(1, C.size_t(unsafe.Sizeof(C.sm_info{}))))
		defer C.free(unsafe.Pointer(info))
		var errBuf [512]C.char
		e := C.sm_open(device, name, C.double(opts.SampleRate), C.int(opts.Channels), C.uint32_t(opts.BufferFrames), C.uintptr_t(h),
			info, &errBuf[0], C.size_t(len(errBuf)))
		if e == nil {
			err := errors.New(C.GoString(&errBuf[0]))
			done <- result{err: err}
			return
		}
		rate := int(info.sample_rate)
		var err error
		if opts.Prepare != nil {
			err = opts.Prepare(rate, int(info.buffer_frames))
		} else if rate != opts.SampleRate {
			err = errors.New("the pipeline is set up for another sample rate")
		}
		if err != nil {
			C.sm_stop(e)
			done <- result{err: fmt.Errorf("prepare for %d Hz: %w", rate, err)}
			return
		}
		s.rate, s.gaps = rate, diag.GapDetector{}
		if s.rec != nil {
			s.rec.Prepare(rate, opts.Channels)
		}
		if C.sm_run(e, &errBuf[0], C.size_t(len(errBuf))) == 0 {
			err := errors.New(C.GoString(&errBuf[0]))
			C.sm_stop(e)
			done <- result{err: err}
			return
		}
		cp := *info
		done <- result{e: e, info: &cp}
	}()

	hint := time.NewTimer(startHint)
	defer hint.Stop()
	for {
		select {
		case r := <-done:
			return r.e, r.info, r.err
		case <-hint.C:
			log.Warn("still waiting for Core Audio; if macOS is asking for permission to record system audio, allow it " +
				"(System Settings > Privacy & Security > Screen & System Audio Recording)")
		case <-ctx.Done():
			return nil, nil, nil
		}
	}
}

// tapEngine is an engine backed by Core Audio.
type tapEngine struct {
	e      *C.sm_engine
	health *diag.Health
}

func (t *tapEngine) stop() { C.sm_stop(t.e) }

// watch polls the engine until ctx is done or it needs a restart.
func (t *tapEngine) watch(ctx context.Context) event {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return eventDone
		case now := <-tick.C:
			t.health.Check(now, int64(C.sm_callbacks(t.e)), C.sm_heard(t.e) != 0,
				func() bool { return C.sm_others_playing() != 0 })
			switch C.sm_check(t.e) {
			case C.SM_DEVICE_GONE:
				return eventDeviceGone
			case C.SM_DEFAULT_CHANGED:
				return eventDefaultChanged
			case C.SM_RATE_CHANGED:
				return eventRateChanged
			}
		}
	}
}
