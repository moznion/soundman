package dsp

import (
	"fmt"
	"math"
)

// Parameter limits. They keep every accepted configuration numerically well-behaved
// (no Inf/NaN for full-scale input) while staying far beyond musically useful values.
const (
	maxGainDB     = 60.0   // upper bound for gain, makeup and filter gain parameters
	minLevelParam = -150.0 // lower bound for levels and gains (attenuation cannot overflow)
	maxTimeMs     = 60000.0
	maxKneeDB     = 60.0
	minQ, maxQ    = 0.01, 100.0
)

// inRange reports whether lo <= v <= hi; it is false for NaN.
func inRange(v, lo, hi float64) bool {
	return v >= lo && v <= hi
}

// minLevelDB is the floor used when converting silence to decibels.
const minLevelDB = -150.0

// denormalThreshold is far below audibility (about -400 dB) yet far above the
// subnormal range, where arithmetic can be orders of magnitude slower on x86.
const denormalThreshold = 1e-20

// flushDenormal snaps decaying state to zero before it becomes subnormal.
// It is applied per sample so that results do not depend on block boundaries.
func flushDenormal(v float64) float64 {
	if v > -denormalThreshold && v < denormalThreshold {
		return 0
	}
	return v
}

func dbToLinear(db float64) float64 {
	return math.Pow(10, db/20)
}

func linearToDB(x float64) float64 {
	if x <= 0 {
		return minLevelDB
	}
	return math.Max(20*math.Log10(x), minLevelDB)
}

// timeCoeff returns the one-pole smoothing coefficient for a time constant.
func timeCoeff(ms, sampleRate float64) float64 {
	if ms <= 0 {
		return 0
	}
	return math.Exp(-1 / (ms / 1000 * sampleRate))
}

// framePeak returns the absolute peak of one interleaved frame.
// Channels are linked so that the stereo image does not shift under gain reduction.
func framePeak(frame []float32) float64 {
	var peak float32
	for _, s := range frame {
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	return float64(peak)
}

// CompressorParams configures a Compressor.
type CompressorParams struct {
	ThresholdDB float64 `yaml:"threshold_db"`
	Ratio       float64 `yaml:"ratio"`
	AttackMs    float64 `yaml:"attack_ms"`
	ReleaseMs   float64 `yaml:"release_ms"`
	KneeDB      float64 `yaml:"knee_db"`
	MakeupDB    float64 `yaml:"makeup_db"`
}

// DefaultCompressorParams returns moderate settings suitable as a starting point.
func DefaultCompressorParams() CompressorParams {
	return CompressorParams{
		ThresholdDB: -18,
		Ratio:       4,
		AttackMs:    10,
		ReleaseMs:   120,
		KneeDB:      6,
	}
}

// Compressor is a feed-forward, stereo-linked peak compressor with a soft knee.
type Compressor struct {
	Params CompressorParams

	channels    int
	attack      float64
	release     float64
	makeup      float64
	reductionDB float64 // smoothed gain reduction (>= 0)
}

// NewCompressor returns a compressor with the given parameters.
func NewCompressor(p CompressorParams) *Compressor {
	return &Compressor{Params: p}
}

func (c *Compressor) Prepare(sampleRate float64, channels int) error {
	p := c.Params
	switch {
	case !inRange(p.ThresholdDB, minLevelParam, 0):
		return fmt.Errorf("compressor: threshold_db must be within [%v, 0]: %v", minLevelParam, p.ThresholdDB)
	case !(p.Ratio >= 1): // +Inf is allowed and acts as a limiter
		return fmt.Errorf("compressor: ratio must be >= 1: %v", p.Ratio)
	case !inRange(p.AttackMs, 0, maxTimeMs) || !inRange(p.ReleaseMs, 0, maxTimeMs):
		return fmt.Errorf("compressor: attack_ms and release_ms must be within [0, %v]", maxTimeMs)
	case !inRange(p.KneeDB, 0, maxKneeDB):
		return fmt.Errorf("compressor: knee_db must be within [0, %v]: %v", maxKneeDB, p.KneeDB)
	case !inRange(p.MakeupDB, minLevelParam, maxGainDB):
		return fmt.Errorf("compressor: makeup_db must be within [%v, %v]: %v", minLevelParam, maxGainDB, p.MakeupDB)
	}
	c.channels = channels
	c.attack = timeCoeff(p.AttackMs, sampleRate)
	c.release = timeCoeff(p.ReleaseMs, sampleRate)
	c.makeup = p.MakeupDB
	c.reductionDB = 0
	return nil
}

// staticReduction returns the target gain reduction in dB for an input level.
func (c *Compressor) staticReduction(levelDB float64) float64 {
	t, r, w := c.Params.ThresholdDB, c.Params.Ratio, c.Params.KneeDB
	over := levelDB - t
	var out float64
	switch {
	case 2*over < -w:
		out = levelDB
	case w > 0 && 2*math.Abs(over) <= w:
		x := over + w/2
		out = levelDB + (1/r-1)*x*x/(2*w)
	default:
		out = t + over/r
	}
	return levelDB - out
}

func (c *Compressor) Process(buf []float32) {
	checkPrepared(c.channels, "Compressor")
	for i := 0; i+c.channels <= len(buf); i += c.channels {
		frame := buf[i : i+c.channels]
		target := c.staticReduction(linearToDB(framePeak(frame)))
		coeff := c.release
		if target > c.reductionDB {
			coeff = c.attack
		}
		c.reductionDB = flushDenormal(coeff*c.reductionDB + (1-coeff)*target)
		g := float32(dbToLinear(c.makeup - c.reductionDB))
		for ch := range frame {
			frame[ch] *= g
		}
	}
}

func (c *Compressor) Reset() {
	c.reductionDB = 0
}

// ReductionDB returns the current gain reduction in dB (useful for metering).
func (c *Compressor) ReductionDB() float64 {
	return c.reductionDB
}

// Limiter is a peak limiter with instant attack, guaranteeing output never exceeds the ceiling.
type Limiter struct {
	CeilingDB float64 `yaml:"ceiling_db"`
	ReleaseMs float64 `yaml:"release_ms"`

	channels    int
	ceiling     float64
	release     float64
	reductionDB float64
}

// NewLimiter returns a limiter. A releaseMs of 0 selects a 50 ms default.
func NewLimiter(ceilingDB, releaseMs float64) *Limiter {
	return &Limiter{CeilingDB: ceilingDB, ReleaseMs: releaseMs}
}

func (l *Limiter) Prepare(sampleRate float64, channels int) error {
	if !inRange(l.CeilingDB, minLevelParam, 0) {
		return fmt.Errorf("limiter: ceiling_db must be within [%v, 0]: %v", minLevelParam, l.CeilingDB)
	}
	if !inRange(l.ReleaseMs, 0, maxTimeMs) {
		return fmt.Errorf("limiter: release_ms must be within [0, %v]: %v", maxTimeMs, l.ReleaseMs)
	}
	rel := l.ReleaseMs
	if rel == 0 {
		rel = 50
	}
	l.channels = channels
	l.ceiling = dbToLinear(l.CeilingDB)
	l.release = timeCoeff(rel, sampleRate)
	l.reductionDB = 0
	return nil
}

func (l *Limiter) Process(buf []float32) {
	checkPrepared(l.channels, "Limiter")
	for i := 0; i+l.channels <= len(buf); i += l.channels {
		frame := buf[i : i+l.channels]
		target := math.Max(0, linearToDB(framePeak(frame))-l.CeilingDB)
		if target > l.reductionDB {
			l.reductionDB = target
		} else {
			l.reductionDB = flushDenormal(l.release*l.reductionDB + (1-l.release)*target)
		}
		g := float32(dbToLinear(-l.reductionDB))
		for ch := range frame {
			// Clamp guards against float rounding pushing a sample just over the ceiling,
			// and keeps the guarantee for NaN input, which comparisons let through.
			v := float64(frame[ch] * g)
			switch {
			case v > l.ceiling:
				v = l.ceiling
			case v < -l.ceiling:
				v = -l.ceiling
			case v != v:
				v = 0
			}
			frame[ch] = float32(v)
		}
	}
}

func (l *Limiter) Reset() {
	l.reductionDB = 0
}

// Gain applies a fixed gain.
type Gain struct {
	DB float64 `yaml:"db"`

	g float32
}

// NewGain returns a fixed gain stage.
func NewGain(db float64) *Gain {
	return &Gain{DB: db}
}

func (g *Gain) Prepare(float64, int) error {
	if !inRange(g.DB, minLevelParam, maxGainDB) {
		return fmt.Errorf("gain: db must be within [%v, %v]: %v", minLevelParam, maxGainDB, g.DB)
	}
	g.g = float32(dbToLinear(g.DB))
	return nil
}

func (g *Gain) Process(buf []float32) {
	for i := range buf {
		buf[i] *= g.g
	}
}

func (g *Gain) Reset() {}
