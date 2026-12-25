package dsp

import (
	"fmt"
	"math"
)

// FilterType identifies a biquad filter response.
type FilterType string

const (
	Peaking   FilterType = "peaking"
	LowShelf  FilterType = "lowshelf"
	HighShelf FilterType = "highshelf"
	LowPass   FilterType = "lowpass"
	HighPass  FilterType = "highpass"
	Notch     FilterType = "notch"
)

// DefaultQ is the Butterworth Q, used when Q is not specified.
const DefaultQ = 1 / math.Sqrt2

// Band describes a single biquad filter.
type Band struct {
	Type   FilterType `yaml:"type"`
	Freq   float64    `yaml:"freq"`
	GainDB float64    `yaml:"gain_db"`
	Q      float64    `yaml:"q"`
}

type biquadCoeffs struct {
	b0, b1, b2, a1, a2 float64
}

// coeffs computes normalized coefficients following the RBJ Audio EQ Cookbook.
func (b Band) coeffs(sampleRate float64) (biquadCoeffs, error) {
	if !(b.Freq > 0 && b.Freq < sampleRate/2) {
		return biquadCoeffs{}, fmt.Errorf("%s: freq %v Hz must be within (0, %v)", b.Type, b.Freq, sampleRate/2)
	}
	if !inRange(b.GainDB, minLevelParam, maxGainDB) {
		return biquadCoeffs{}, fmt.Errorf("%s: gain_db must be within [%v, %v]: %v", b.Type, minLevelParam, maxGainDB, b.GainDB)
	}
	q := b.Q
	if q == 0 {
		q = DefaultQ
	}
	if !inRange(q, minQ, maxQ) {
		return biquadCoeffs{}, fmt.Errorf("%s: q must be within [%v, %v]: %v", b.Type, minQ, maxQ, q)
	}

	a := math.Pow(10, b.GainDB/40)
	w0 := 2 * math.Pi * b.Freq / sampleRate
	cosW, sinW := math.Cos(w0), math.Sin(w0)
	alpha := sinW / (2 * q)
	sqrtA2alpha := 2 * math.Sqrt(a) * alpha

	var b0, b1, b2, a0, a1, a2 float64
	switch b.Type {
	case Peaking:
		b0, b1, b2 = 1+alpha*a, -2*cosW, 1-alpha*a
		a0, a1, a2 = 1+alpha/a, -2*cosW, 1-alpha/a
	case LowShelf:
		b0 = a * ((a + 1) - (a-1)*cosW + sqrtA2alpha)
		b1 = 2 * a * ((a - 1) - (a+1)*cosW)
		b2 = a * ((a + 1) - (a-1)*cosW - sqrtA2alpha)
		a0 = (a + 1) + (a-1)*cosW + sqrtA2alpha
		a1 = -2 * ((a - 1) + (a+1)*cosW)
		a2 = (a + 1) + (a-1)*cosW - sqrtA2alpha
	case HighShelf:
		b0 = a * ((a + 1) + (a-1)*cosW + sqrtA2alpha)
		b1 = -2 * a * ((a - 1) + (a+1)*cosW)
		b2 = a * ((a + 1) + (a-1)*cosW - sqrtA2alpha)
		a0 = (a + 1) - (a-1)*cosW + sqrtA2alpha
		a1 = 2 * ((a - 1) - (a+1)*cosW)
		a2 = (a + 1) - (a-1)*cosW - sqrtA2alpha
	case LowPass:
		b0, b1, b2 = (1-cosW)/2, 1-cosW, (1-cosW)/2
		a0, a1, a2 = 1+alpha, -2*cosW, 1-alpha
	case HighPass:
		b0, b1, b2 = (1+cosW)/2, -(1 + cosW), (1+cosW)/2
		a0, a1, a2 = 1+alpha, -2*cosW, 1-alpha
	case Notch:
		b0, b1, b2 = 1, -2*cosW, 1
		a0, a1, a2 = 1+alpha, -2*cosW, 1-alpha
	default:
		return biquadCoeffs{}, fmt.Errorf("unknown filter type: %q", b.Type)
	}

	return biquadCoeffs{b0 / a0, b1 / a0, b2 / a0, a1 / a0, a2 / a0}, nil
}

// Biquad is a single multichannel biquad filter (transposed direct form II).
type Biquad struct {
	Band Band

	c        biquadCoeffs
	channels int
	z1, z2   []float64
}

// NewBiquad returns a filter for the given band.
func NewBiquad(b Band) *Biquad {
	return &Biquad{Band: b}
}

func (f *Biquad) Prepare(sampleRate float64, channels int) error {
	c, err := f.Band.coeffs(sampleRate)
	if err != nil {
		return err
	}
	f.c = c
	f.channels = channels
	f.z1 = make([]float64, channels)
	f.z2 = make([]float64, channels)
	return nil
}

func (f *Biquad) Process(buf []float32) {
	checkPrepared(f.channels, "Biquad")
	c := f.c
	for i := 0; i+f.channels <= len(buf); i += f.channels {
		for ch := 0; ch < f.channels; ch++ {
			x := float64(buf[i+ch])
			y := c.b0*x + f.z1[ch]
			f.z1[ch] = flushDenormal(c.b1*x - c.a1*y + f.z2[ch])
			f.z2[ch] = flushDenormal(c.b2*x - c.a2*y)
			buf[i+ch] = float32(y)
		}
	}
}

func (f *Biquad) Reset() {
	clear(f.z1)
	clear(f.z2)
}

// NewEqualizer returns a chain of biquad filters, one per band.
func NewEqualizer(bands ...Band) *Chain {
	c := NewChain()
	for _, b := range bands {
		c.Append(NewBiquad(b))
	}
	return c
}

// LimitFreq lowers the filter frequencies in p that exceed hz, for running a chain
// meant for a higher sample rate at one whose Nyquist frequency is below them. The
// parts of the responses that would lie above hz are lost, as is audio up there.
// It takes effect on the next Prepare.
func LimitFreq(p Processor, hz float64) {
	switch p := p.(type) {
	case *Biquad:
		p.Band.Freq = min(p.Band.Freq, hz)
	case *Mix:
		LimitFreq(p.Inner, hz)
	case *Chain:
		for _, s := range p.stages {
			LimitFreq(s, hz)
		}
	}
}
