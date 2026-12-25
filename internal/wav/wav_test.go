package wav

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"runtime"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	src := &Audio{SampleRate: 44100, Channels: 2, Samples: []float32{0, 0.5, -0.5, 0.25, -1, 0.999, 0.123, -0.456}}
	for f, tol := range map[Format]float64{S16: 1.0 / (1 << 15), S24: 1.0 / (1 << 23), S32: 1e-7, F32: 0, F64: 0} {
		var buf bytes.Buffer
		if err := Encode(&buf, src, f); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		got, err := Decode(&buf)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if got.SampleRate != 44100 || got.Channels != 2 || got.Format != f || got.Frames() != 4 {
			t.Fatalf("%s: unexpected header %+v", f, got)
		}
		for i := range src.Samples {
			if d := math.Abs(float64(got.Samples[i] - src.Samples[i])); d > tol {
				t.Errorf("%s: sample %d = %v, want %v", f, i, got.Samples[i], src.Samples[i])
			}
		}
	}
}

func TestEncodeClipsIntegerFormats(t *testing.T) {
	var buf bytes.Buffer
	if err := Encode(&buf, &Audio{SampleRate: 8000, Channels: 1, Samples: []float32{2, -2}}, S16); err != nil {
		t.Fatal(err)
	}
	got, err := Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Samples[0] < 0.999 || got.Samples[1] != -1 {
		t.Errorf("not clipped: %v", got.Samples)
	}
}

func TestDecodeSkipsUnknownChunksAndExtensible(t *testing.T) {
	le := binary.LittleEndian
	var b bytes.Buffer
	b.WriteString("RIFF\x00\x00\x00\x00WAVE")
	b.WriteString("LIST")
	b.Write(le.AppendUint32(nil, 3))
	b.WriteString("abc\x00") // odd-sized chunk with pad byte

	fmtChunk := make([]byte, 40)
	le.PutUint16(fmtChunk[0:], tagExtensible)
	le.PutUint16(fmtChunk[2:], 1)
	le.PutUint32(fmtChunk[4:], 48000)
	le.PutUint16(fmtChunk[14:], 24)
	le.PutUint16(fmtChunk[24:], tagPCM)
	b.WriteString("fmt ")
	b.Write(le.AppendUint32(nil, uint32(len(fmtChunk))))
	b.Write(fmtChunk)

	b.WriteString("data")
	b.Write(le.AppendUint32(nil, 6))
	b.Write([]byte{0x00, 0x00, 0x40, 0x00, 0x00, 0xC0}) // +0.5, -0.5 in 24-bit

	got, err := Decode(&b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Format != S24 || len(got.Samples) != 2 || got.Samples[0] != 0.5 || got.Samples[1] != -0.5 {
		t.Errorf("unexpected result: %+v", got)
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	if _, err := Decode(bytes.NewReader([]byte("not a wav file at all"))); err == nil {
		t.Error("expected error")
	}
}

func TestDecodeTruncatedAndOversizedHeader(t *testing.T) {
	var buf bytes.Buffer
	if err := Encode(&buf, &Audio{SampleRate: 8000, Channels: 1, Samples: []float32{0.5, -0.5, 0.25}}, S16); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	// Claim a ~2 GiB data chunk while only 6 bytes are present; also drop the last sample.
	binary.LittleEndian.PutUint32(b[40:], 0x7fffffff)
	b = b[:len(b)-2]

	var ms runtime.MemStats
	before := totalAlloc(&ms)
	got, err := Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Samples) != 2 {
		t.Errorf("got %d samples, want 2", len(got.Samples))
	}
	if grown := totalAlloc(&ms) - before; grown > 1<<20 {
		t.Errorf("decoding a tiny file allocated %d bytes", grown)
	}
}

func totalAlloc(ms *runtime.MemStats) uint64 {
	runtime.ReadMemStats(ms)
	return ms.TotalAlloc
}

func TestEncodeRejectsUnrepresentableHeader(t *testing.T) {
	for name, a := range map[string]*Audio{
		"too many channels":    {SampleRate: 48000, Channels: 1 << 16},
		"sample rate":          {SampleRate: 1 << 31, Channels: 2},
		"zero channels":        {SampleRate: 48000, Channels: 0},
		"negative sample rate": {SampleRate: -1, Channels: 1},
	} {
		if err := Encode(io.Discard, a, F64); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// wavWithEmptyData builds a file whose data chunk is empty and followed by metadata.
func wavWithEmptyData(riffSize uint32) []byte {
	le := binary.LittleEndian
	var b bytes.Buffer
	b.WriteString("RIFF")
	b.Write(le.AppendUint32(nil, riffSize))
	b.WriteString("WAVE")
	fmtChunk := make([]byte, 16)
	le.PutUint16(fmtChunk[0:], tagPCM)
	le.PutUint16(fmtChunk[2:], 1)
	le.PutUint32(fmtChunk[4:], 8000)
	le.PutUint16(fmtChunk[14:], 16)
	b.WriteString("fmt ")
	b.Write(le.AppendUint32(nil, 16))
	b.Write(fmtChunk)
	b.WriteString("data")
	b.Write(le.AppendUint32(nil, 0))
	b.WriteString("LIST")
	b.Write(le.AppendUint32(nil, 8))
	b.WriteString("INFOabcd")
	return b.Bytes()
}

func TestDecodeEmptyDataChunk(t *testing.T) {
	b := wavWithEmptyData(4 + 24 + 8 + 16)
	got, err := Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Samples) != 0 {
		t.Errorf("decoded %d samples from an empty data chunk", len(got.Samples))
	}
}

func TestDecodeStreamedDataChunk(t *testing.T) {
	// A streamed file (RIFF size unknown) with data size 0 is read to EOF.
	got, err := Decode(bytes.NewReader(wavWithEmptyData(0)))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Samples) != 8 {
		t.Errorf("got %d samples, want 8 (read to EOF)", len(got.Samples))
	}
}

func TestEncodeNaN(t *testing.T) {
	var buf bytes.Buffer
	if err := Encode(&buf, &Audio{SampleRate: 8000, Channels: 1, Samples: []float32{float32(math.NaN())}}, S16); err != nil {
		t.Fatal(err)
	}
	got, err := Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Samples[0] != 0 {
		t.Errorf("NaN encoded as %v, want 0", got.Samples[0])
	}
}
