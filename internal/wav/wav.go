// Package wav reads and writes WAV files as interleaved float32 samples.
package wav

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// Format is a sample encoding.
type Format string

const (
	S16 Format = "s16"
	S24 Format = "s24"
	S32 Format = "s32"
	F32 Format = "f32"
	F64 Format = "f64"
)

const (
	tagPCM        = 1
	tagFloat      = 3
	tagExtensible = 0xFFFE
)

// maxFmtSize bounds the fmt chunk; real ones are 16, 18 or 40 bytes.
const maxFmtSize = 1024

// Audio is decoded audio data.
type Audio struct {
	SampleRate int
	Channels   int
	// Format is the encoding the file was read from.
	Format Format
	// Samples are interleaved and nominally in [-1, 1].
	Samples []float32
}

// Frames returns the number of frames.
func (a *Audio) Frames() int {
	return len(a.Samples) / a.Channels
}

func formatOf(tag uint16, bits uint16) (Format, error) {
	switch {
	case tag == tagPCM && bits == 16:
		return S16, nil
	case tag == tagPCM && bits == 24:
		return S24, nil
	case tag == tagPCM && bits == 32:
		return S32, nil
	case tag == tagFloat && bits == 32:
		return F32, nil
	case tag == tagFloat && bits == 64:
		return F64, nil
	}
	return "", fmt.Errorf("unsupported encoding: format tag %d, %d bits", tag, bits)
}

func (f Format) tag() uint16 {
	if f == F32 || f == F64 {
		return tagFloat
	}
	return tagPCM
}

// Bits returns the sample size in bits.
func (f Format) Bits() int {
	switch f {
	case S16:
		return 16
	case S24:
		return 24
	case S32, F32:
		return 32
	case F64:
		return 64
	}
	return 0
}

// ParseFormat validates a format name.
func ParseFormat(s string) (Format, error) {
	f := Format(s)
	if f.Bits() == 0 {
		return "", fmt.Errorf("unknown sample format %q (want s16, s24, s32, f32 or f64)", s)
	}
	return f, nil
}

// Decode reads a whole WAV file.
func Decode(r io.Reader) (*Audio, error) {
	streamed, err := readRIFFHeader(r)
	if err != nil {
		return nil, err
	}
	var a *Audio
	for {
		id, size, err := readChunkHeader(r)
		if err != nil {
			return nil, err
		}
		switch id {
		case "fmt ":
			if a, err = readFormat(r, size); err != nil {
				return nil, err
			}
		case "data":
			if a == nil {
				return nil, errors.New("data chunk before fmt chunk")
			}
			if a.Samples, err = readSamples(r, size, streamed, a); err != nil {
				return nil, err
			}
			return a, nil
		default:
			if _, err := io.CopyN(io.Discard, r, int64(size)+int64(size%2)); err != nil {
				return nil, fmt.Errorf("skip %q chunk: %w", id, err)
			}
		}
	}
}

// readRIFFHeader reads the file header and reports whether the file was written while
// streaming: its writer could not fill in sizes and left a RIFF size of 0 or 0xFFFFFFFF.
func readRIFFHeader(r io.Reader) (streamed bool, err error) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return false, fmt.Errorf("read RIFF header: %w", err)
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return false, errors.New("not a RIFF/WAVE file")
	}
	size := binary.LittleEndian.Uint32(hdr[4:8])
	return size == 0 || size == math.MaxUint32, nil
}

func readChunkHeader(r io.Reader) (id string, size uint32, err error) {
	var ch [8]byte
	if _, err := io.ReadFull(r, ch[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return "", 0, errors.New("no data chunk")
		}
		return "", 0, err
	}
	return string(ch[0:4]), binary.LittleEndian.Uint32(ch[4:8]), nil
}

// readFormat reads the body of a fmt chunk, including its pad byte, into an Audio without samples.
func readFormat(r io.Reader, size uint32) (*Audio, error) {
	if size < 16 || size > maxFmtSize {
		return nil, fmt.Errorf("invalid fmt chunk size: %d bytes", size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	tag := binary.LittleEndian.Uint16(b[0:2])
	bits := binary.LittleEndian.Uint16(b[14:16])
	if tag == tagExtensible {
		if size < 40 {
			return nil, errors.New("extensible fmt chunk too short")
		}
		tag = binary.LittleEndian.Uint16(b[24:26]) // first two bytes of the sub-format GUID
	}
	f, err := formatOf(tag, bits)
	if err != nil {
		return nil, err
	}
	a := &Audio{
		Channels:   int(binary.LittleEndian.Uint16(b[2:4])),
		SampleRate: int(binary.LittleEndian.Uint32(b[4:8])),
		Format:     f,
	}
	if err := validateHeader(a.Channels, a.SampleRate, f); err != nil {
		return nil, err
	}
	if _, err := io.CopyN(io.Discard, r, int64(size%2)); err != nil {
		return nil, err
	}
	return a, nil
}

// readSamples reads the body of a data chunk in the format and channel count of a.
//
// Some writers leave the size as 0xFFFFFFFF (or 0, in a streamed file) when
// streaming; read to EOF then. Otherwise the declared size is only an upper
// bound: buffers grow with the bytes actually present, so a corrupt header
// cannot force a huge allocation, and truncated files (e.g. interrupted
// recordings) decode as far as they go. An empty chunk in a complete file is
// empty audio, not a reason to decode the chunks after it.
func readSamples(r io.Reader, size uint32, streamed bool, a *Audio) ([]float32, error) {
	if size != math.MaxUint32 && (size != 0 || !streamed) {
		r = io.LimitReader(r, int64(size))
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read data chunk: %w", err)
	}
	frameBytes := a.Format.Bits() / 8 * a.Channels
	data = data[:len(data)-len(data)%frameBytes]
	return decodeSamples(data, a.Format), nil
}

func decodeSamples(b []byte, f Format) []float32 {
	n := len(b) / (f.Bits() / 8)
	out := make([]float32, n)
	le := binary.LittleEndian
	for i := range out {
		switch f {
		case S16:
			out[i] = float32(int16(le.Uint16(b[2*i:]))) / (1 << 15)
		case S24:
			v := int32(uint32(b[3*i]) | uint32(b[3*i+1])<<8 | uint32(b[3*i+2])<<16)
			out[i] = float32(v<<8>>8) / (1 << 23) // sign-extend 24 -> 32 bits
		case S32:
			out[i] = float32(float64(int32(le.Uint32(b[4*i:]))) / (1 << 31))
		case F32:
			out[i] = math.Float32frombits(le.Uint32(b[4*i:]))
		case F64:
			out[i] = float32(math.Float64frombits(le.Uint64(b[8*i:])))
		}
	}
	return out
}

// validateHeader reports whether the stream parameters fit the WAV header fields
// (16-bit block align, 32-bit byte rate). Decode and Encode share it so that
// anything Decode accepts can be encoded again.
func validateHeader(channels, sampleRate int, f Format) error {
	blockAlign := channels * f.Bits() / 8
	if channels <= 0 || blockAlign > math.MaxUint16 {
		return fmt.Errorf("invalid channel count: %d", channels)
	}
	if sampleRate <= 0 || sampleRate*blockAlign > math.MaxUint32 {
		return fmt.Errorf("invalid sample rate: %d", sampleRate)
	}
	return nil
}

// Encode writes a WAV file. Integer formats clip samples to [-1, 1].
func Encode(w io.Writer, a *Audio, f Format) error {
	if f.Bits() == 0 {
		return fmt.Errorf("unknown sample format %q", f)
	}
	// The header is range-checked here, so the integer conversions below cannot overflow.
	if err := validateHeader(a.Channels, a.SampleRate, f); err != nil {
		return err
	}
	bytesPerSample := f.Bits() / 8
	blockAlign := a.Channels * bytesPerSample
	dataSize := len(a.Samples) * bytesPerSample
	if dataSize > math.MaxUint32-64 {
		return errors.New("audio too large for a WAV file")
	}

	le := binary.LittleEndian
	riffSize := 4 + 8 + 16 + 8 + dataSize + dataSize%2
	if f.tag() == tagFloat {
		riffSize += 12 // fact chunk, required for non-PCM formats
	}
	hdr := make([]byte, 0, 56)
	hdr = append(hdr, "RIFF"...)
	hdr = le.AppendUint32(hdr, uint32(riffSize))
	hdr = append(hdr, "WAVEfmt "...)
	hdr = le.AppendUint32(hdr, 16)
	hdr = le.AppendUint16(hdr, f.tag())
	hdr = le.AppendUint16(hdr, uint16(a.Channels))
	hdr = le.AppendUint32(hdr, uint32(a.SampleRate))
	hdr = le.AppendUint32(hdr, uint32(a.SampleRate*blockAlign))
	hdr = le.AppendUint16(hdr, uint16(blockAlign))
	hdr = le.AppendUint16(hdr, uint16(f.Bits()))
	if f.tag() == tagFloat {
		hdr = append(hdr, "fact"...)
		hdr = le.AppendUint32(hdr, 4)
		hdr = le.AppendUint32(hdr, uint32(a.Frames()))
	}
	hdr = append(hdr, "data"...)
	hdr = le.AppendUint32(hdr, uint32(dataSize))
	if _, err := w.Write(hdr); err != nil {
		return err
	}

	data := make([]byte, dataSize+dataSize%2)
	for i, s := range a.Samples {
		switch f {
		case S16:
			le.PutUint16(data[2*i:], uint16(quantize(s, 1<<15)))
		case S24:
			v := quantize(s, 1<<23)
			data[3*i], data[3*i+1], data[3*i+2] = byte(v), byte(v>>8), byte(v>>16)
		case S32:
			le.PutUint32(data[4*i:], uint32(quantize(s, 1<<31)))
		case F32:
			le.PutUint32(data[4*i:], math.Float32bits(s))
		case F64:
			le.PutUint64(data[8*i:], math.Float64bits(float64(s)))
		}
	}
	_, err := w.Write(data)
	return err
}

// quantize converts a sample to a signed integer with the given full scale, clipping to range.
func quantize(s float32, scale float64) int32 {
	v := math.Round(float64(s) * scale)
	switch {
	case v != v: // NaN: converting it to an integer is implementation-defined
		return 0
	case v < -scale:
		return int32(-scale)
	case v > scale-1:
		return int32(scale - 1)
	}
	return int32(v)
}
