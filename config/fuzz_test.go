package config

import (
	"os"
	"testing"
)

func FuzzParse(f *testing.F) {
	if data, err := os.ReadFile("../examples/config.yaml"); err == nil {
		f.Add(data)
	}
	f.Add([]byte("chain: [{type: peaking, freq: 1000, gain_db: 3}]"))
	f.Add([]byte("chain: [{type: compressor, mix: 0.5}, {type: limiter, bypass: true}]"))
	f.Add([]byte("latency_ms: .nan\nchain: [{type: gain, db: .inf}]"))
	f.Add([]byte("chain: [{type: eq, bands: [{type: lowshelf, freq: .nan}]}]"))

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data)
		if err != nil {
			return
		}
		// Anything Parse accepts must yield a chain that the CLI can run.
		if !(cfg.LatencyMs > 0) || cfg.NominalRate() <= 0 {
			t.Fatalf("accepted invalid stream settings: %+v", cfg)
		}
		chain, err := cfg.BuildChain()
		if err != nil {
			t.Fatalf("Parse accepted a config that BuildChain rejects: %v", err)
		}
		buf := make([]float32, 64*cfg.Channels)
		for i := range buf {
			buf[i] = float32(i%7) / 7
		}
		chain.Process(buf)
	})
}
