// Package pulse runs a pipeline against a PulseAudio-protocol server.
// This covers both PulseAudio and PipeWire (via pipewire-pulse).
//
// It creates a virtual null sink, makes it the default sink, records from its
// monitor, and plays the processed audio to the real output device.
package pulse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"

	"github.com/moznion/soundman/backend/internal/diag"
	"github.com/moznion/soundman/backend/internal/follow"
	"github.com/moznion/soundman/pipeline"
)

// Options configures the backend.
type Options struct {
	// SampleRate of the virtual sink and the streams. 0 uses the output device's rate.
	SampleRate int
	Channels   int
	Latency    time.Duration
	// BufferFrames is how much the server hands over at a time when capturing. 0 derives it from Latency.
	BufferFrames int
	// OutputDevice is the name or description of the sink to play to. Empty or "default" selects the current
	// default sink and moves along when another one is made the default or it is removed.
	OutputDevice string
	// VirtualSink is the name of the null sink that applications play to.
	VirtualSink string
	// Prepare sets the pipeline up for a sample rate, to buffer at least minBuffer frames,
	// before audio flows, also on each restart. It is required if SampleRate is 0.
	Prepare func(sampleRate, minBuffer int) error
	// RecordDir, if set, is where the last minute of captured (in.wav) and played
	// (out.wav) audio is written when Run returns.
	RecordDir string
	Logger    *slog.Logger
}

// Run sets up the virtual sink and streams audio through p until ctx is done or a
// stream fails. If the output device changes, everything is set up again for the new
// one. The original default sink is restored on return.
func Run(ctx context.Context, opts Options, p *pipeline.Pipeline) error {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if _, err := channelMap(opts.Channels); err != nil {
		return err
	}
	if strings.ContainsAny(opts.VirtualSink, unquotable) {
		return fmt.Errorf("virtual sink name must not contain whitespace or quotes: %q", opts.VirtualSink)
	}
	obs := &observer{rec: diag.NewRecorder(opts.RecordDir), health: &diag.Health{
		Log:     opts.Logger,
		Stalled: "audio stopped: the sound server is not requesting any although applications are playing",
		Silent: "applications are playing but only silence is captured; unless they really play silence, " +
			"check that neither they nor the virtual sink are muted",
	}}
	defer func() { obs.rec.Save(opts.Logger, opts.RecordDir, "max_callback_ms", obs.rec.MaxCallbackMs()) }()
	return follow.Run(ctx, opts.Logger, opts.OutputDevice, func(ctx context.Context, rate int, running func()) (follow.Change, error) {
		return session(ctx, opts, rate, p, obs, running)
	})
}

// session streams to one output device. rate is as for follow.Session.
func session(ctx context.Context, opts Options, rate int, p *pipeline.Pipeline, obs *observer, running func()) (ch follow.Change, err error) {
	c, err := pulse.NewClient(pulse.ClientApplicationName("soundman"))
	if err != nil {
		return ch, fmt.Errorf("connect to sound server: %w", err)
	}
	defer c.Close()

	if err := removeLeftover(c, opts.VirtualSink, opts.Logger); err != nil {
		return ch, err
	}
	prevDefault, output, err := resolveOutput(c, opts)
	if err != nil {
		return ch, err
	}
	watcher := follow.Watcher{Virtual: opts.VirtualSink, FollowDefault: follow.IsDefault(opts.OutputDevice)}
	if opts.SampleRate != 0 {
		rate = opts.SampleRate
	} else {
		if rate == 0 {
			rate = output.SampleRate()
		}
		watcher.Rate = rate
	}
	opts.Logger.Info("output device", "id", output.ID(), "name", output.Name(), "device_rate", output.SampleRate(), "rate", rate)
	if opts.Prepare != nil {
		if err := opts.Prepare(rate, 2*opts.BufferFrames); err != nil {
			return ch, fmt.Errorf("prepare for %d Hz: %w", rate, err)
		}
	}

	virtual, remove, err := createSink(c, opts, rate, prevDefault.ID())
	if err != nil {
		return ch, err
	}
	defer func() { err = errors.Join(err, remove()) }()

	if err := c.RawRequest(&proto.SetDefaultSink{SinkName: virtual.ID()}, nil); err != nil {
		return ch, fmt.Errorf("set default sink: %w", err)
	}
	defer func() { err = errors.Join(err, restoreDefault(c, opts.VirtualSink, prevDefault.ID())) }()
	if watcher.WasDefault = waitDefault(c, func(id string) bool { return id == virtual.ID() }); watcher.WasDefault {
		opts.Logger.Info("virtual sink is now the default", "id", virtual.ID())
	} else {
		opts.Logger.Warn("the sound server did not make the virtual sink the default", "id", virtual.ID())
	}

	tap := diag.NewTap(p, obs.rec, &inputGaps, rate, opts.Channels)
	s, err := startStreams(c, opts, rate, virtual, output, tap)
	if err != nil {
		return ch, err
	}
	defer s.close()
	running()
	return watcher.Watch(ctx, func() (follow.State, error) {
		tap.CheckBlock(opts.Logger, opts.BufferFrames)
		s.observe(c, tap, obs.health, virtual)
		return pollState(c, output)
	}, s.err)
}

// noDevice is the name of the sink that the server provides while there is no other.
const noDevice = "auto_null"

// resolveOutput returns the current default sink and the sink to play to.
func resolveOutput(c *pulse.Client, opts Options) (prevDefault, output *pulse.Sink, err error) {
	prevDefault, err = c.DefaultSink()
	if err != nil {
		return nil, nil, fmt.Errorf("get default sink: %w", err)
	}
	if !follow.IsDefault(opts.OutputDevice) {
		if output, err = findSink(c, opts); err != nil {
			return nil, nil, fmt.Errorf("output device %q: %w", opts.OutputDevice, err)
		}
		return prevDefault, output, nil
	}
	if id := prevDefault.ID(); id == noDevice || id == opts.VirtualSink {
		return nil, nil, errors.New("there is no output device")
	}
	return prevDefault, prevDefault, nil
}

// waitDefault waits briefly until the default sink satisfies cond; PipeWire applies
// changes asynchronously.
func waitDefault(c *pulse.Client, cond func(id string) bool) bool {
	for range 40 {
		if s, err := c.DefaultSink(); err == nil && cond(s.ID()) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func pollState(c *pulse.Client, output *pulse.Sink) (follow.State, error) {
	var s follow.State
	switch def, err := c.DefaultSink(); {
	case err == nil:
		s.Default = def.ID()
	case !errors.Is(err, proto.ErrNoSuchEntity):
		return s, fmt.Errorf("get default sink: %w", err)
	}
	switch cur, err := c.SinkByID(output.ID()); {
	case err == nil:
		s.Present, s.Rate = cur.SinkIndex() == output.SinkIndex(), cur.SampleRate()
	case !errors.Is(err, proto.ErrNoSuchEntity):
		return s, fmt.Errorf("get output device: %w", err)
	}
	return s, nil
}

// restoreDefault makes prev the default sink again, unless another sink than the
// virtual one was chosen meanwhile. If prev is gone, the server picks another one once
// the virtual sink is removed.
func restoreDefault(c *pulse.Client, virtual, prev string) error {
	if cur, err := c.DefaultSink(); err == nil && cur.ID() != virtual {
		return nil
	}
	err := c.RawRequest(&proto.SetDefaultSink{SinkName: prev}, nil)
	if err != nil && !errors.Is(err, proto.ErrNoSuchEntity) {
		return fmt.Errorf("restore default sink: %w", err)
	}
	return nil
}

// streams are the capture of the virtual sink and the playback to the output device.
type streams struct {
	rec  *pulse.RecordStream
	play *pulse.PlaybackStream

	starting time.Time     // when starting playback began
	started  chan struct{} // closed once it plays

	playingFor uint64 // as of the last poll, see observe

	mu     sync.RWMutex // read-held while the pipeline is in use
	closed bool
}

// startTimeout limits how long playback may take to start.
const startTimeout = 5 * time.Second

func startStreams(c *pulse.Client, opts Options, rate int, virtual, output *pulse.Sink, tap *diag.Tap) (*streams, error) {
	channels, err := channelMap(opts.Channels)
	if err != nil {
		return nil, err
	}
	s := &streams{}
	// Small capture fragments keep the pipeline's fill level smooth, leaving more
	// headroom below its target than fragments as large as the whole latency would.
	latency := opts.Latency.Seconds()
	fragment := latency / 4
	if opts.BufferFrames > 0 {
		fragment = float64(opts.BufferFrames) / float64(rate)
		latency = max(latency, 2*fragment)
	}
	s.rec, err = c.NewRecord(
		pulse.Float32Writer(func(buf []float32) (int, error) {
			s.use(func() { tap.Push(buf) })
			return len(buf), nil
		}),
		pulse.RecordMonitor(virtual),
		pulse.RecordSampleRate(rate),
		pulse.RecordChannels(channels),
		pulse.RecordLatency(fragment),
		// RecordLatency caps the server-side buffer at two fragments; with small fragments
		// a brief scheduling delay on our side would make the server discard captured audio.
		// A generous cap only matters when we fall behind, and the pipeline absorbs the burst.
		pulse.RecordRawOption(func(r *proto.CreateRecordStream) {
			frames := max(r.Rate/2, 4*uint32(opts.BufferFrames)) //nolint:gosec // G115: at most 4096
			r.BufferMaxLength = frames * uint32(r.Channels) * 4  // at least 500 ms of float32
			// When another sink becomes the default, PulseAudio would move the stream to its
			// monitor, which may well be what we play to.
			r.NoMove = true
		}),
		pulse.RecordMediaName(captureName),
	)
	if err != nil {
		return nil, fmt.Errorf("create record stream: %w", err)
	}

	s.play, err = c.NewPlayback(
		pulse.Float32Reader(func(buf []float32) (int, error) {
			clear(buf)
			s.use(func() { tap.Pull(buf) })
			return len(buf), nil
		}),
		// The sink must be explicit: following the default would feed our output back into
		// the virtual sink. So would the server moving the stream there when the device is
		// removed.
		pulse.PlaybackSink(output),
		pulse.PlaybackRawOption(func(r *proto.CreatePlaybackStream) { r.NoMove = true }),
		pulse.PlaybackSampleRate(rate),
		pulse.PlaybackChannels(channels),
		pulse.PlaybackLatency(latency),
		pulse.PlaybackMediaName("soundman output"),
	)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("create playback stream: %w", err)
	}

	s.rec.Start()
	// Start blocks until the device plays, which can take seconds and never happens if the
	// device disappears meanwhile. Do not keep the caller from noticing that.
	s.starting, s.started = time.Now(), make(chan struct{})
	go func() {
		s.play.Start()
		close(s.started)
	}()
	return s, nil
}

// use runs f, which uses the pipeline, unless the streams are closed.
func (s *streams) use(f func()) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.closed {
		f()
	}
}

// close stops the streams. The pipeline is not used anymore when it returns.
func (s *streams) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.rec.Stop()
	if s.play != nil {
		s.play.Stop()
		s.play.Close()
	}
	s.rec.Close()
}

func (s *streams) err() error {
	select {
	case <-s.started:
	default:
		if time.Since(s.starting) > startTimeout {
			return errors.New("playback did not start")
		}
		return nil
	}
	if err := s.play.Error(); err != nil {
		return fmt.Errorf("playback stream: %w", err)
	}
	if err := s.rec.Error(); err != nil {
		return fmt.Errorf("record stream: %w", err)
	}
	if s.play.Closed() || s.rec.Closed() {
		return errors.New("stream closed by server")
	}
	return nil
}

func channelMap(channels int) (proto.ChannelMap, error) {
	switch channels {
	case 1:
		return proto.ChannelMap{proto.ChannelMono}, nil
	case 2:
		return proto.ChannelMap{proto.ChannelLeft, proto.ChannelRight}, nil
	default:
		return nil, fmt.Errorf("unsupported channel count: %d", channels)
	}
}
