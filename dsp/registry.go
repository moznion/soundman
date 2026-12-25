package dsp

import (
	"fmt"
	"sort"
	"sync"
)

// Decoder decodes stage parameters into v (typically a pointer to a struct with yaml tags).
type Decoder func(v any) error

// Factory builds a Processor from its parameters.
type Factory func(decode Decoder) (Processor, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register makes a processor type available by name (e.g. for configuration files).
// Registering an existing name replaces it.
func Register(name string, f Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[name] = f
}

// New builds a registered processor type.
func New(name string, decode Decoder) (Processor, error) {
	registryMu.RLock()
	f, ok := registry[name]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown processor type: %q (available: %v)", name, Types())
	}
	return f(decode)
}

// Types returns the registered processor type names in sorted order.
func Types() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func init() {
	Register("eq", func(decode Decoder) (Processor, error) {
		var p struct {
			Bands []Band `yaml:"bands"`
		}
		if err := decode(&p); err != nil {
			return nil, err
		}
		return NewEqualizer(p.Bands...), nil
	})

	for _, t := range []FilterType{Peaking, LowShelf, HighShelf, LowPass, HighPass, Notch} {
		Register(string(t), func(decode Decoder) (Processor, error) {
			var b Band
			if err := decode(&b); err != nil {
				return nil, err
			}
			b.Type = t
			return NewBiquad(b), nil
		})
	}

	Register("compressor", func(decode Decoder) (Processor, error) {
		p := DefaultCompressorParams()
		if err := decode(&p); err != nil {
			return nil, err
		}
		return NewCompressor(p), nil
	})

	Register("limiter", func(decode Decoder) (Processor, error) {
		l := NewLimiter(-1, 0)
		if err := decode(l); err != nil {
			return nil, err
		}
		return l, nil
	})

	Register("gain", func(decode Decoder) (Processor, error) {
		g := NewGain(0)
		if err := decode(g); err != nil {
			return nil, err
		}
		return g, nil
	})
}
