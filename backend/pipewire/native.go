//go:build linux && cgo && pipewire

package pipewire

/*
#cgo pkg-config: libpipewire-0.3
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

struct sm_pw;
void sm_init(void);
struct sm_pw *sm_connect(char *err, size_t errlen);
int64_t sm_find_node(struct sm_pw *s, const char *name, char *cls, size_t clslen);
int64_t sm_find_sink(struct sm_pw *s, const char *description, char *name, size_t len);
int sm_node_rate(struct sm_pw *s, uint32_t id);
int sm_get_default(struct sm_pw *s, int configured, char *out, size_t len);
int sm_set_configured_default(struct sm_pw *s, const char *value);
int sm_start_capture(struct sm_pw *s, const char *node_name, const char *group, uint32_t rate,
		     uint32_t channels, uint32_t quantum, uintptr_t handle);
int sm_start_playback(struct sm_pw *s, const char *node_name, const char *group, uint32_t rate,
		      uint32_t quantum, const char *target, uint32_t target_id);
int sm_apps_playing(struct sm_pw *s);
int64_t sm_overloads(void);
int64_t sm_discontinuities(void);
int64_t sm_late(void);
int64_t sm_min_margin_ns(void);
void sm_stop_streams(struct sm_pw *s);
int sm_error(struct sm_pw *s, char *out, size_t len);
void sm_destroy(struct sm_pw *s);
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/cgo"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/moznion/soundman/backend/internal/diag"
	"github.com/moznion/soundman/backend/internal/follow"
	"github.com/moznion/soundman/pipeline"
)

var initOnce sync.Once

var inputGaps atomic.Int64

// Overloads returns how many times the output device's driver reported lost audio since
// the process started. It stays 0 if built with PipeWire headers older than 1.0.
func Overloads() int64 { return int64(C.sm_overloads()) }

// Discontinuities returns how many times the graph's clock skipped audio while sound was
// playing, since the process started: cycles that soundman missed, or that the driver did.
func Discontinuities() int64 { return int64(C.sm_discontinuities()) }

// LateCallbacks returns how many times processing finished only after the next graph
// cycle was due, since the process started.
func LateCallbacks() int64 { return int64(C.sm_late()) }

// InputGaps returns how many times the captured audio was cut off by a short stretch of
// digital silence, since the process started. The source may have played it like that.
func InputGaps() int64 { return inputGaps.Load() }

// client wraps a connection; all methods are safe to call from any goroutine.
type client struct{ s *C.struct_sm_pw }

func connect() (*client, error) {
	initOnce.Do(func() { C.sm_init() })
	var buf [256]C.char
	s := C.sm_connect(&buf[0], C.size_t(len(buf)))
	if s == nil {
		return nil, errors.New(C.GoString(&buf[0]))
	}
	return &client{s}, nil
}

func (c *client) close() { C.sm_destroy(c.s) }

// err returns the first fatal error of the connection or its streams.
func (c *client) err() error {
	var buf [256]C.char
	if C.sm_error(c.s, &buf[0], C.size_t(len(buf))) == 0 {
		return nil
	}
	return errors.New(C.GoString(&buf[0]))
}

// errOr returns the connection's error, which explains a failed call better, or else fallback.
func (c *client) errOr(fallback string) error {
	if err := c.err(); err != nil {
		return err
	}
	return errors.New(fallback)
}

// node returns the id and media class of the node named name.
func (c *client) node(name string) (id uint32, class string, ok bool) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	var buf [128]C.char
	r := C.sm_find_node(c.s, cname, &buf[0], C.size_t(len(buf)))
	if r < 0 {
		return 0, "", false
	}
	return uint32(r), C.GoString(&buf[0]), true
}

// sinkByDescription returns the name of the sink with a description, or "" if there is none.
func (c *client) sinkByDescription(description string) (string, error) {
	cdesc := C.CString(description)
	defer C.free(unsafe.Pointer(cdesc))
	var buf [512]C.char
	switch n := C.sm_find_sink(c.s, cdesc, &buf[0], C.size_t(len(buf))); {
	case n == 0:
		return "", nil
	case n > 1:
		return "", errors.New("several sinks have this description; use the name of one")
	}
	return C.GoString(&buf[0]), nil
}

// nodeRate returns the sample rate that the node runs at, or prefers while it is suspended.
func (c *client) nodeRate(id uint32) (int, error) {
	rate := int(C.sm_node_rate(c.s, C.uint32_t(id)))
	if rate <= 0 {
		return 0, c.errOr("cannot determine its sample rate; set sample_rate to a number")
	}
	return rate, nil
}

// defaultSink returns the effective (configured == false) or configured default sink
// metadata value as raw JSON; set is false when it is unset.
func (c *client) defaultSink(configured bool) (value string, set bool, err error) {
	var buf [1024]C.char
	flag := C.int(0)
	if configured {
		flag = 1
	}
	switch C.sm_get_default(c.s, flag, &buf[0], C.size_t(len(buf))) {
	case 1:
		return C.GoString(&buf[0]), true, nil
	case 0:
		return "", false, nil
	default:
		return "", false, errors.New("no \"default\" metadata (is a session manager such as WirePlumber running?)")
	}
}

// setConfiguredDefault sets the configured default sink to a raw JSON value, or clears it when set is false.
func (c *client) setConfiguredDefault(value string, set bool) error {
	var cval *C.char
	if set {
		cval = C.CString(value)
		defer C.free(unsafe.Pointer(cval))
	}
	if C.sm_set_configured_default(c.s, cval) < 0 {
		return c.errOr("set default sink failed")
	}
	return nil
}

// waitDefault polls until the effective default sink satisfies cond, for at most timeout.
func (c *client) waitDefault(cond func(name string) bool, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); ; time.Sleep(20 * time.Millisecond) {
		v, _, _ := c.defaultSink(false)
		if cond(sinkName(v)) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// Run creates the virtual sink, makes it the default sink, and streams audio through
// p until ctx is done or a stream fails. If the output device changes, everything is
// set up again for the new one. The original default sink is restored on return.
func Run(ctx context.Context, opts Options, p *pipeline.Pipeline) error {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Channels != 1 && opts.Channels != 2 {
		return fmt.Errorf("unsupported channel count: %d", opts.Channels)
	}
	ran := false
	obs := &observer{rec: diag.NewRecorder(opts.RecordDir), health: &diag.Health{
		Log:     opts.Logger,
		Stalled: "audio stopped: PipeWire is not requesting any although applications are playing",
		Silent: "applications are playing but only silence is captured; unless they really play silence, " +
			"check that neither they nor the virtual sink are muted",
	}}
	defer func() {
		obs.rec.Save(opts.Logger, opts.RecordDir, "max_callback_ms", obs.rec.MaxCallbackMs(),
			"min_margin_ms", float64(C.sm_min_margin_ns())/1e6)
	}()
	err := follow.Run(ctx, opts.Logger, opts.OutputDevice, func(ctx context.Context, rate int, running func()) (follow.Change, error) {
		return session(ctx, opts, rate, p, obs, func() { ran = true; running() })
	})
	if ran && errors.Is(err, ErrUnavailable) {
		return fmt.Errorf("connection to PipeWire lost: %v", err) //nolint:errorlint // it was available, so the caller must not fall back
	}
	return err
}

// observer is what outlives sessions.
type observer struct {
	rec    *diag.Recorder
	health *diag.Health
}

// session streams to one output device. rate is as for follow.Session.
func session(ctx context.Context, opts Options, rate int, p *pipeline.Pipeline, obs *observer, running func()) (ch follow.Change, err error) {
	c, err := connect()
	if err != nil {
		return ch, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer c.close()

	if _, _, ok := c.node(opts.VirtualSink); ok {
		return ch, fmt.Errorf("a node named %q already exists; choose another virtual_sink, or if the pulse backend left it behind, "+
			"remove it with `pactl unload-module module-null-sink`", opts.VirtualSink)
	}
	out, err := c.resolveOutput(opts.OutputDevice)
	if err != nil {
		return ch, err
	}
	watcher := follow.Watcher{Virtual: opts.VirtualSink, FollowDefault: follow.IsDefault(opts.OutputDevice)}
	if opts.SampleRate != 0 {
		rate = opts.SampleRate
	} else {
		if rate == 0 {
			if rate, err = c.nodeRate(out.id); err != nil {
				return ch, fmt.Errorf("output device %q: %w", out.name, err)
			}
		}
		watcher.Rate = rate
	}
	period, minBuffer := opts.period(rate)
	opts.Logger.Info("output device", "id", out.id, "name", out.name, "requested_frames", period, "rate", rate)
	if opts.Prepare != nil {
		if err := opts.Prepare(rate, minBuffer); err != nil {
			return ch, fmt.Errorf("prepare for %d Hz: %w", rate, err)
		}
	}

	tap := diag.NewTap(p, obs.rec, &inputGaps, rate, opts.Channels)
	h := cgo.NewHandle(tap)
	defer h.Delete()
	stop, err := c.start(opts, out, rate, h, &watcher)
	if err != nil {
		return ch, err
	}
	defer func() { err = errors.Join(err, stop()) }()
	running()
	obs.health.Started(time.Now())
	return watcher.Watch(ctx, func() (follow.State, error) {
		tap.CheckBlock(opts.Logger, opts.BufferFrames)
		tap.Check(obs.health, time.Now(), c.appsPlaying)
		return c.poll(out, watcher.Rate != 0), nil
	}, c.err)
}

// appsPlaying reports whether any application is playing to the virtual sink.
func (c *client) appsPlaying() bool { return C.sm_apps_playing(c.s) > 0 }

// start creates the virtual sink, makes it the default one and starts playback to out.
// stop undoes all of it; h is not used anymore when it returns.
func (c *client) start(opts Options, out output, sampleRate int, h cgo.Handle, w *follow.Watcher) (stop func() error, err error) {
	prevConfigured, prevSet, err := c.defaultSink(true)
	if err != nil {
		return nil, err
	}
	madeDefault := false
	stop = func() error {
		// The virtual sink must be gone when the default is restored.
		C.sm_stop_streams(c.s)
		if !madeDefault {
			return nil
		}
		return c.restoreDefault(prevConfigured, prevSet, opts.VirtualSink, opts.Logger)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, stop())
			stop = nil
		}
	}()

	// Both streams in one group are scheduled together by the output device's driver.
	group := fmt.Sprintf("soundman-%d", os.Getpid())
	period, _ := opts.period(sampleRate)
	rate, q := C.uint32_t(sampleRate), C.uint32_t(period)
	cvirt, cgroup := C.CString(opts.VirtualSink), C.CString(group)
	defer C.free(unsafe.Pointer(cvirt))
	defer C.free(unsafe.Pointer(cgroup))
	if C.sm_start_capture(c.s, cvirt, cgroup, rate, C.uint32_t(opts.Channels), q, C.uintptr_t(h)) < 0 {
		return stop, fmt.Errorf("create virtual sink: %w", c.errOr("failed"))
	}

	if err := c.setConfiguredDefault(sinkJSON(opts.VirtualSink), true); err != nil {
		return stop, fmt.Errorf("set default sink: %w", err)
	}
	madeDefault = true
	w.WasDefault = c.waitDefault(func(name string) bool { return name == opts.VirtualSink }, 2*time.Second)
	if w.WasDefault {
		opts.Logger.Info("virtual sink is now the default", "name", opts.VirtualSink)
	} else {
		opts.Logger.Warn("session manager did not make the virtual sink the default", "name", opts.VirtualSink)
	}

	cplay, cout := C.CString(opts.VirtualSink+".output"), C.CString(out.name)
	defer C.free(unsafe.Pointer(cplay))
	defer C.free(unsafe.Pointer(cout))
	if C.sm_start_playback(c.s, cplay, cgroup, rate, q, cout, C.uint32_t(out.id)) < 0 {
		return stop, fmt.Errorf("create playback stream: %w", c.errOr("failed"))
	}
	return stop, nil
}

// poll looks at the default sink and the output device. What cannot be determined is
// left unknown; errors of the connection are reported by err.
func (c *client) poll(out output, withRate bool) follow.State {
	var s follow.State
	if v, _, err := c.defaultSink(false); err == nil {
		s.Default = sinkName(v)
	}
	id, _, ok := c.node(out.name)
	s.Present = ok && id == out.id
	if s.Present && withRate {
		if rate, err := c.nodeRate(id); err == nil {
			s.Rate = rate
		}
	}
	return s
}

// output is the sink to play to.
type output struct {
	id   uint32
	name string
}

// resolveOutput returns the sink to play to; an empty device or
// "default" selects the current default sink.
func (c *client) resolveOutput(device string) (output, error) {
	name := device
	if follow.IsDefault(device) {
		v, set, err := c.defaultSink(false)
		if err != nil {
			return output{}, err
		}
		if name = sinkName(v); !set || name == "" || name == "auto_null" { // auto_null: a dummy while there is no device
			return output{}, errors.New("there is no default sink; set output_device")
		}
	}
	id, class, ok := c.node(name)
	if !ok && !follow.IsDefault(device) {
		byDesc, err := c.sinkByDescription(device)
		if err != nil {
			return output{}, fmt.Errorf("output device %q: %w", device, err)
		}
		if byDesc != "" {
			name = byDesc
			id, class, ok = c.node(name)
		}
	}
	if !ok {
		return output{}, fmt.Errorf("output device %q: no such node", name)
	}
	if !strings.HasPrefix(class, "Audio/Sink") && class != "Audio/Duplex" {
		return output{}, fmt.Errorf("output device %q is not a sink (media.class %s)", name, class)
	}
	return output{id, name}, nil
}

// restoreDefault resets the configured default sink after the virtual sink was removed,
// unless another one was chosen meanwhile.
func (c *client) restoreDefault(value string, set bool, virtualSink string, log *slog.Logger) error {
	if cur, _, err := c.defaultSink(true); err == nil && sinkName(cur) != virtualSink {
		return nil
	}
	if err := c.setConfiguredDefault(value, set); err != nil {
		return fmt.Errorf("restore default sink: %w", err)
	}
	// The session manager picks the new default asynchronously; wait for it so
	// that the system is back to its previous state when Run returns.
	if !c.waitDefault(func(name string) bool { return name != virtualSink }, 2*time.Second) {
		log.Warn("default sink still points to the removed virtual sink")
	}
	return nil
}

//export soundmanCapture
func soundmanCapture(h C.uintptr_t, data *C.float, n C.int) (audible C.int) {
	if n <= 0 {
		return 0
	}
	t := cgo.Handle(h).Value().(*diag.Tap)
	if t.Push(unsafe.Slice((*float32)(unsafe.Pointer(data)), int(n))) { //nolint:gosec // G103: PipeWire's buffer, used only during the call
		return 1
	}
	return 0
}

//export soundmanPlayback
func soundmanPlayback(h C.uintptr_t, data *C.float, n C.int) {
	if n <= 0 {
		return
	}
	t := cgo.Handle(h).Value().(*diag.Tap)
	t.Pull(unsafe.Slice((*float32)(unsafe.Pointer(data)), int(n))) //nolint:gosec // G103: PipeWire's buffer, used only during the call
}
