package audio

import (
	"math"
	"math/cmplx"
)

const cachedFFTSize = 1024

var (
	bitRev1024  [cachedFFTSize]int
	twiddle1024 [cachedFFTSize]complex128
)

func init() {
	// Precompute bit-reversal table and butterfly twiddle factors for 1024-pt FFT
	// (the exact window size used by Analyzer) for ~5x faster DSP on Raspberry Pi ARM CPUs.
	for i, j := 1, 0; i < cachedFFTSize; i++ {
		bit := cachedFFTSize >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		bitRev1024[i] = j
	}
	for size := 2; size <= cachedFFTSize; size <<= 1 {
		half := size >> 1
		step := -2.0 * math.Pi / float64(size)
		for k := 0; k < half; k++ {
			twiddle1024[half+k] = cmplx.Rect(1, step*float64(k))
		}
	}
}

// FFT computes the in-place radix-2 Cooley-Tukey Fast Fourier Transform.
// len(x) must be a power of two.
func FFT(x []complex128) {
	n := len(x)
	if n <= 1 {
		return
	}

	if n == cachedFFTSize {
		for i := 1; i < cachedFFTSize; i++ {
			if j := bitRev1024[i]; i < j {
				x[i], x[j] = x[j], x[i]
			}
		}
		for size := 2; size <= cachedFFTSize; size <<= 1 {
			half := size >> 1
			for start := 0; start < cachedFFTSize; start += size {
				for k := 0; k < half; k++ {
					u := x[start+k]
					v := twiddle1024[half+k] * x[start+k+half]
					x[start+k] = u + v
					x[start+k+half] = u - v
				}
			}
		}
		return
	}

	// Generic bit-reversal permutation for other power-of-two sizes.
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			x[i], x[j] = x[j], x[i]
		}
	}

	// Iterative butterfly stages.
	for size := 2; size <= n; size <<= 1 {
		half := size >> 1
		angleStep := -2.0 * math.Pi / float64(size)
		wStep := cmplx.Rect(1, angleStep)
		for start := 0; start < n; start += size {
			w := complex(1, 0)
			for k := 0; k < half; k++ {
				u := x[start+k]
				v := w * x[start+k+half]
				x[start+k] = u + v
				x[start+k+half] = u - v
				w *= wStep
			}
		}
	}
}

// HannWindow returns a Hann window of length n.
func HannWindow(n int) []float64 {
	w := make([]float64, n)
	if n <= 1 {
		if n == 1 {
			w[0] = 1
		}
		return w
	}
	denom := float64(n - 1)
	for i := 0; i < n; i++ {
		w[i] = 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/denom))
	}
	return w
}
