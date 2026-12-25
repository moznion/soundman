package pulse

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

const (
	nullSinkModule = "module-null-sink"
	// description marks virtual sinks as ours.
	description = "device.description=Soundman"
	// prevDefaultKey is a property of the virtual sink with the default sink to restore
	// after a crash.
	prevDefaultKey = "soundman.previous_default"
	// captureName is the media name of the stream that records the virtual sink.
	captureName = "soundman capture"
	// unquotable are characters that sink names must not have in module arguments.
	unquotable = " \t\n'\""
)

// sinkArgs returns the module arguments for the virtual sink.
func sinkArgs(name string, rate, channels int, prevDefault string) string {
	props := description
	if prevDefault != "" && !strings.ContainsAny(prevDefault, unquotable) {
		props = fmt.Sprintf("'%s %s=%s'", description, prevDefaultKey, prevDefault)
	}
	return fmt.Sprintf("sink_name=%s rate=%d channels=%d sink_properties=%s", name, rate, channels, props)
}

// isOurSink reports whether a module is a virtual sink called name made by sinkArgs.
func isOurSink(module, args, name string) bool {
	return module == nullSinkModule && strings.HasPrefix(args, "sink_name="+name+" ") && strings.Contains(args, description)
}

// findSink looks up the output device by its name, then by its description.
func findSink(c *pulse.Client, opts Options) (*pulse.Sink, error) {
	sink, err := c.SinkByID(opts.OutputDevice)
	if !errors.Is(err, proto.ErrNoSuchEntity) {
		return sink, err
	}
	sinks, listErr := c.ListSinks()
	if listErr != nil {
		return nil, listErr
	}
	var found *pulse.Sink
	for _, s := range sinks {
		if s.Name() != opts.OutputDevice || s.ID() == opts.VirtualSink {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("several sinks have this description, such as %s and %s; use the name of one", found.ID(), s.ID())
		}
		found = s
	}
	if found == nil {
		return nil, err
	}
	return found, nil
}

// createSink creates the virtual sink. remove removes it again.
func createSink(c *pulse.Client, opts Options, rate int, prevDefault string) (sink *pulse.Sink, remove func() error, err error) {
	var mod proto.LoadModuleReply
	args := sinkArgs(opts.VirtualSink, rate, opts.Channels, prevDefault)
	if err := c.RawRequest(&proto.LoadModule{Name: nullSinkModule, Args: args}, &mod); err != nil {
		return nil, nil, fmt.Errorf("load %s: %w", nullSinkModule, err)
	}
	remove = func() error { return removeSink(c, opts.VirtualSink, mod.ModuleIndex) }
	if sink, err = waitSink(c, opts.VirtualSink); err != nil {
		return nil, nil, errors.Join(err, remove())
	}
	return sink, remove, nil
}

func removeSink(c *pulse.Client, name string, module uint32) error {
	if err := c.RawRequest(&proto.UnloadModule{ModuleIndex: module}, nil); err != nil {
		return fmt.Errorf("unload virtual sink: %w", err)
	}
	// PipeWire removes it asynchronously.
	for range 20 {
		if _, err := c.SinkByID(name); err != nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("virtual sink %q did not disappear", name)
}

// removeLeftover removes a virtual sink that a crashed instance left behind. It is an
// error if the sink is in use or was not made by soundman.
func removeLeftover(c *pulse.Client, name string, log *slog.Logger) error {
	var sink proto.GetSinkInfoReply
	err := c.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined, SinkName: name}, &sink)
	if errors.Is(err, proto.ErrNoSuchEntity) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up sink %q: %w", name, err)
	}
	var mod proto.GetModuleInfoReply
	if err := c.RawRequest(&proto.GetModuleInfo{ModuleIndex: sink.ModuleIndex}, &mod); err != nil ||
		!isOurSink(mod.ModuleName, mod.ModuleArgs, name) {
		return fmt.Errorf("a sink %q that soundman did not create already exists; choose another virtual_sink", name)
	}
	// Any running instance counts, as it cannot be told reliably which sink it records.
	var recorders proto.GetSourceOutputInfoListReply
	if err := c.RawRequest(&proto.GetSourceOutputInfoList{}, &recorders); err != nil {
		return fmt.Errorf("check whether sink %q is in use: %w", name, err)
	}
	for _, r := range recorders {
		if r.MediaName == captureName {
			return fmt.Errorf("sink %q already exists and soundman is running; choose another virtual_sink", name)
		}
	}

	log.Warn("removing the virtual sink that a crashed instance left behind", "id", name)
	def, defErr := c.DefaultSink()
	if err := removeSink(c, name, sink.ModuleIndex); err != nil {
		return err
	}
	if defErr != nil || def.ID() != name {
		return nil // nothing to restore
	}
	// The server picks another default, on PipeWire asynchronously.
	waitDefault(c, func(id string) bool { return id != name })
	prev, ok := sink.Properties[prevDefaultKey]
	if !ok {
		return nil
	}
	err = c.RawRequest(&proto.SetDefaultSink{SinkName: prev.String()}, nil)
	if errors.Is(err, proto.ErrNoSuchEntity) {
		return nil // keep the server's choice
	}
	if err != nil {
		return fmt.Errorf("restore default sink: %w", err)
	}
	waitDefault(c, func(id string) bool { return id == prev.String() })
	return nil
}

// waitSink waits briefly for a freshly loaded sink to appear; PipeWire registers it asynchronously.
func waitSink(c *pulse.Client, name string) (*pulse.Sink, error) {
	var err error
	for range 20 {
		var s *pulse.Sink
		if s, err = c.SinkByID(name); err == nil {
			return s, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("virtual sink %q did not appear: %w", name, err)
}
