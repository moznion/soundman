package pipeline

import "math"

const (
	// sincTaps is the interpolation kernel length. The kernel is centered between
	// taps sincTaps/2-1 and sincTaps/2, so it adds sincTaps/2 frames of latency.
	sincTaps = 32
	// sincPhases is the number of precomputed fractional positions; positions in
	// between are linearly interpolated between adjacent kernels.
	sincPhases = 512
	kaiserBeta = 8.6 // ~ -90 dB sidelobes
)

// kernelTable holds sincPhases+1 kernels for fractional positions p/sincPhases in [0, 1].
type kernelTable [sincPhases + 1][sincTaps]float64

var kernels = func() *kernelTable {
	var t kernelTable
	half := float64(sincTaps / 2)
	for p := range t {
		frac := float64(p) / sincPhases
		var sum float64
		for j := range sincTaps {
			x := float64(j-(sincTaps/2-1)) - frac
			v := sinc(x) * kaiser(x/half)
			t[p][j] = v
			sum += v
		}
		// Unity DC gain at every phase avoids gain modulation as the position moves.
		for j := range sincTaps {
			t[p][j] /= sum
		}
	}
	return &t
}()

func sinc(x float64) float64 {
	if x == math.Trunc(x) { // exact zeros make an integer position a lossless copy
		if x == 0 {
			return 1
		}
		return 0
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// kaiser evaluates the Kaiser window at x in [-1, 1].
func kaiser(x float64) float64 {
	if x <= -1 || x >= 1 {
		return 0
	}
	return besselI0(kaiserBeta*math.Sqrt(1-x*x)) / besselI0(kaiserBeta)
}

func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1; k < 50; k++ {
		term *= (x / (2 * float64(k))) * (x / (2 * float64(k)))
		sum += term
		if term < sum*1e-17 {
			break
		}
	}
	return sum
}

// kernelAt writes the interpolated kernel for a fractional position in [0, 1) into dst.
func kernelAt(frac float64, dst *[sincTaps]float64) {
	pf := frac * sincPhases
	p := int(pf)
	t := pf - float64(p)
	a, b := &kernels[p], &kernels[p+1]
	for j := range sincTaps {
		dst[j] = a[j] + t*(b[j]-a[j])
	}
}
