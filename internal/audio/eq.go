package audio

import (
	"math"

	"rakdan-automati/internal/dj"
)

// biquad implements a Direct Form II Transposed 2nd-order IIR filter for one channel.
type biquad struct {
	b0, b1, b2 float64
	a1, a2     float64
	z1, z2     float64
}

func (b *biquad) reset() {
	b.z1 = 0
	b.z2 = 0
}

func (b *biquad) process(x float64) float64 {
	y := b.b0*x + b.z1
	b.z1 = b.b1*x - b.a1*y + b.z2
	b.z2 = b.b2*x - b.a2*y
	return y
}

func newLowpassBiquad(sampleRate, cutoffHz, q float64) biquad {
	w0 := 2.0 * math.Pi * cutoffHz / sampleRate
	cosW0 := math.Cos(w0)
	alpha := math.Sin(w0) / (2.0 * q)
	a0 := 1.0 + alpha
	return biquad{
		b0: ((1.0 - cosW0) / 2.0) / a0,
		b1: (1.0 - cosW0) / a0,
		b2: ((1.0 - cosW0) / 2.0) / a0,
		a1: (-2.0 * cosW0) / a0,
		a2: (1.0 - alpha) / a0,
	}
}

func newHighpassBiquad(sampleRate, cutoffHz, q float64) biquad {
	w0 := 2.0 * math.Pi * cutoffHz / sampleRate
	cosW0 := math.Cos(w0)
	alpha := math.Sin(w0) / (2.0 * q)
	a0 := 1.0 + alpha
	return biquad{
		b0: ((1.0 + cosW0) / 2.0) / a0,
		b1: -(1.0 + cosW0) / a0,
		b2: ((1.0 + cosW0) / 2.0) / a0,
		a1: (-2.0 * cosW0) / a0,
		a2: (1.0 - alpha) / a0,
	}
}

// stereoLR2 is a 2nd-order Linkwitz-Riley crossover pair (Q = 0.7071 Butterworth)
// splitting a stereo signal into complementary low and high bands.
type stereoCrossover struct {
	lpL, lpR biquad
	hpL, hpR biquad
}

func newStereoCrossover(sampleRate, cutoffHz float64) stereoCrossover {
	const butterworthQ = math.Sqrt2 / 2.0
	lp := newLowpassBiquad(sampleRate, cutoffHz, butterworthQ)
	hp := newHighpassBiquad(sampleRate, cutoffHz, butterworthQ)
	return stereoCrossover{
		lpL: lp, lpR: lp,
		hpL: hp, hpR: hp,
	}
}

func (c *stereoCrossover) reset() {
	c.lpL.reset()
	c.lpR.reset()
	c.hpL.reset()
	c.hpR.reset()
}

func (c *stereoCrossover) split(l, r float64) (lowL, lowR, highL, highR float64) {
	lowL = c.lpL.process(l)
	lowR = c.lpR.process(r)
	// Subtracting low from input guarantees phase-coherent flat reconstruction when gains are 1.0.
	highL = l - lowL
	highR = r - lowR
	return lowL, lowR, highL, highR
}

// ThreeBandEQ is a real-time stereo DJ isolator with Low (<250 Hz), Mid (250 Hz - 2.5 kHz),
// and High (>2.5 kHz) bands. At unity gains (1, 1, 1) it passes audio with flat magnitude.
type ThreeBandEQ struct {
	lowSplit  stereoCrossover
	highSplit stereoCrossover
}

// NewThreeBandEQ initializes a stereo 3-band isolator at the given sample rate.
func NewThreeBandEQ(sampleRate int) *ThreeBandEQ {
	sr := float64(sampleRate)
	if sr <= 0 {
		sr = DefaultSampleRate
	}
	return &ThreeBandEQ{
		lowSplit:  newStereoCrossover(sr, 250.0),
		highSplit: newStereoCrossover(sr, 2500.0),
	}
}

// Reset clears internal filter delay lines when loading a new track onto a deck.
func (eq *ThreeBandEQ) Reset() {
	eq.lowSplit.reset()
	eq.highSplit.reset()
}

// Process applies the Low, Mid, and High band gains to a single stereo frame.
func (eq *ThreeBandEQ) Process(l, r float32, gains dj.EQBandLevels) (float32, float32) {
	lowL, lowR, restL, restR := eq.lowSplit.split(float64(l), float64(r))
	midL, midR, highL, highR := eq.highSplit.split(restL, restR)

	outL := lowL*gains.Low + midL*gains.Mid + highL*gains.High
	outR := lowR*gains.Low + midR*gains.Mid + highR*gains.High
	return float32(outL), float32(outR)
}

// ComputeBassSwapEQ calculates DJ-style EQ crossfade gains for progress p in [0, 1].
// - Mid & High use smooth equal-power curves across the transition.
// - Low (bass/kick) avoids muddy double-bass by holding outgoing bass until 45%,
//   rapidly swapping to incoming bass between 45% and 55% (midpoint swap!).
func ComputeBassSwapEQ(progress float64) (outEQ dj.EQBandLevels, inEQ dj.EQBandLevels) {
	if progress < 0 {
		progress = 0
	} else if progress > 1 {
		progress = 1
	}

	// Equal-power crossfade for mids and highs.
	angle := progress * (math.Pi / 2.0)
	outPower := math.Cos(angle)
	inPower := math.Sin(angle)

	// Highs enter slightly earlier for smooth hi-hat/air blending.
	highIn := math.Sin(math.Min(1.0, progress*1.25) * (math.Pi / 2.0))
	highOut := math.Cos(math.Max(0.0, (progress-0.15)/0.85) * (math.Pi / 2.0))

	// Crisp bass swap around the midpoint [0.42 .. 0.58].
	var lowOut, lowIn float64
	switch {
	case progress <= 0.42:
		lowOut = 1.0
		lowIn = 0.08 * (progress / 0.42) // subtle presence without low-end clash
	case progress >= 0.58:
		lowOut = 0.08 * (1.0 - (progress-0.58)/0.42)
		lowIn = 1.0
	default:
		t := (progress - 0.42) / 0.16
		lowOut = math.Cos(t * (math.Pi / 2.0))
		lowIn = math.Sin(t * (math.Pi / 2.0))
	}

	outEQ = dj.EQBandLevels{
		Low:  clampGain(lowOut),
		Mid:  clampGain(outPower),
		High: clampGain(highOut),
	}
	inEQ = dj.EQBandLevels{
		Low:  clampGain(lowIn),
		Mid:  clampGain(inPower),
		High: clampGain(highIn),
	}
	return outEQ, inEQ
}

// ComputeTransitionEQ dispatches to the EQ phasing curve matching the active CueStrategy.
func ComputeTransitionEQ(strategy dj.CueStrategy, progress float64, beatSwapProgress float64) (outEQ dj.EQBandLevels, inEQ dj.EQBandLevels) {
	if strategy == dj.StrategyMashup {
		return ComputeMashupEQ(progress, beatSwapProgress)
	}
	return ComputeBassSwapEQ(progress)
}

// ComputeMashupEQ calculates 3-band isolator gains for a DJ vocal/melody mashup transition:
//   - Stage 1 [0 .. swapStart]: keeps outgoing track's full beat/low-end (Low=1.0) while
//     carving outgoing mids (1.0 -> 0.28) to create vocal headroom; cuts incoming bass completely
//     (Low=0.0) while bringing incoming voice/melody (Mid -> 1.0, High -> 0.90) on top.
//   - Stage 2 [swapStart .. swapEnd]: phases outgoing beat out (Low 1.0 -> 0.0) and incoming beat
//     in (Low 0.0 -> 1.0) right at beatSwapProgress (aligned to incoming BeatCueIn / phrase boundary).
//   - Stage 3 [swapEnd .. 1.0]: completes the phase by fading out remaining outgoing mid/high
//     while locking incoming track at full unity (1.0, 1.0, 1.0).
func ComputeMashupEQ(progress float64, beatSwapProgress float64) (outEQ dj.EQBandLevels, inEQ dj.EQBandLevels) {
	if progress < 0 {
		progress = 0
	} else if progress > 1 {
		progress = 1
	}

	swap := beatSwapProgress
	if swap <= 0 {
		swap = 0.65
	}
	if swap < 0.35 {
		swap = 0.35
	} else if swap > 0.82 {
		swap = 0.82
	}

	const halfWidth = 0.08
	swapStart := swap - halfWidth
	swapEnd := swap + halfWidth
	if swapStart < 0.15 {
		swapStart = 0.15
	}
	if swapEnd > 0.92 {
		swapEnd = 0.92
	}

	var outLow, outMid, outHigh float64
	var inLow, inMid, inHigh float64

	switch {
	case progress <= swapStart:
		// Stage 1: Mashup layer — outgoing beat drives the floor while incoming voice/melody rides on top.
		m := progress / swapStart
		outLow = 1.0
		outMid = 0.18 + 0.82*math.Cos(m*(math.Pi/2.0))
		outHigh = 0.45 + 0.55*math.Cos(m*(math.Pi/2.0))

		inLow = 0.0
		inMid = 1.10 * math.Sin(math.Min(1.0, m*1.45)*(math.Pi/2.0))
		inHigh = 0.95 * math.Sin(math.Min(1.0, m*1.30)*(math.Pi/2.0))

	case progress <= swapEnd:
		// Stage 2: Beat phase-in — smoothly swap low-end beat at the aligned drop/section.
		t := (progress - swapStart) / (swapEnd - swapStart)
		outLow = math.Cos(t * (math.Pi / 2.0))
		outMid = 0.18 - 0.10*t
		outHigh = 0.45 - 0.25*t

		inLow = math.Sin(t * (math.Pi / 2.0))
		inMid = 1.10 - 0.10*t
		inHigh = 0.95 + 0.05*t

	default:
		// Stage 3: Complete phase — outgoing fades cleanly to silence, incoming holds full unity.
		e := (progress - swapEnd) / (1.0 - swapEnd)
		outLow = 0.0
		outMid = 0.08 * math.Cos(e*(math.Pi/2.0))
		outHigh = 0.20 * math.Cos(e*(math.Pi/2.0))

		inLow = 1.0
		inMid = 1.0
		inHigh = 1.0
	}

	outEQ = dj.EQBandLevels{
		Low:  clampGain(outLow),
		Mid:  clampGain(outMid),
		High: clampGain(outHigh),
	}
	inEQ = dj.EQBandLevels{
		Low:  clampGain(inLow),
		Mid:  clampGain(inMid),
		High: clampGain(inHigh),
	}
	return outEQ, inEQ
}

func clampGain(v float64) float64 {
	if v < 1e-9 {
		return 0
	}
	if v > 1.2 {
		return 1.2
	}
	return v
}
