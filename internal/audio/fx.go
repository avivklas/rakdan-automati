package audio

import (
	"math"

	"rakdan-automati/internal/dj"
)

// TransparentSoftClip is a C1-continuous mastering ceiling limiter:
//   - 100% linear & distortion-free below ±0.88 (-1.1 dBFS)
//   - Smooth tanh soft-knee above 0.88 that asymptotes cleanly to ±1.0 without digital clipping.
func TransparentSoftClip(x float64) float64 {
	const knee = 0.88
	const headroom = 1.0 - knee
	if x >= -knee && x <= knee {
		return x
	}
	if x > knee {
		return knee + headroom*math.Tanh((x-knee)/headroom)
	}
	return -(knee + headroom*math.Tanh((-x-knee)/headroom))
}

// ComputeAutoGain computes a perceptual loudness-matching linear gain for an analyzed track
// targeting -15.0 dBFS active body loudness (~-14 LUFS Spotify/club reference) so transitions
// between quiet vintage masters and loud modern masters maintain rock-steady party volume.
// Unanalyzed or synthetic test buffers (LoudnessDB == 0 && PeakRMS == 0) return exact unity (1.0).
func ComputeAutoGain(meta *dj.TrackMetadata) float64 {
	if meta == nil || (meta.LoudnessDB == 0 && meta.PeakRMS <= 0) {
		return 1.0
	}
	loudDB := meta.LoudnessDB
	if loudDB == 0 && meta.PeakRMS > 1e-5 {
		loudDB = 20.0 * math.Log10(meta.PeakRMS*0.82)
	}
	if loudDB <= -55.0 {
		return 1.0
	}
	const targetDB = -15.0
	deltaDB := targetDB - loudDB
	if deltaDB > 6.5 {
		deltaDB = 6.5
	} else if deltaDB < -5.0 {
		deltaDB = -5.0
	}
	gain := math.Pow(10.0, deltaDB/20.0)
	if meta.PeakRMS > 1e-4 && gain*meta.PeakRMS > 0.44 {
		gain = 0.44 / meta.PeakRMS
	}
	if gain < 0.56 {
		gain = 0.56
	} else if gain > 2.12 {
		gain = 2.12
	}
	return gain
}

// StereoDJFilter is a zero-delay-feedback Cytomic trapezoidal 2nd-order State Variable Filter (SVF)
// modeling a Pioneer DJM bipolar Sound Color Filter knob:
//   - pos == 0.0: bypassed / flat full-spectrum
//   - pos in (0.0 .. +1.0]: resonant High-Pass Filter sweep (22 Hz -> 2200 Hz)
//   - pos in [-1.0 .. 0.0): resonant Low-Pass Filter sweep (18.5 kHz -> 250 Hz)
type StereoDJFilter struct {
	sr             float64
	ic1L, ic2L     float64
	ic1R, ic2R     float64
	lastPos        float64
	a1, a2, a3, k  float64
	highpass       bool
	wet            float64
	coeffsComputed bool
}

// NewStereoDJFilter creates a bipolar stereo DJ resonant filter at sampleRate.
func NewStereoDJFilter(sampleRate int) *StereoDJFilter {
	sr := float64(sampleRate)
	if sr <= 0 {
		sr = DefaultSampleRate
	}
	return &StereoDJFilter{sr: sr}
}

// Reset clears internal integrator states.
func (f *StereoDJFilter) Reset() {
	f.ic1L, f.ic2L = 0, 0
	f.ic1R, f.ic2R = 0, 0
	f.lastPos = 0
	f.wet = 0
	f.coeffsComputed = false
}

func (f *StereoDJFilter) updateCoeffs(pos float64) {
	f.lastPos = pos
	f.coeffsComputed = true
	absPos := math.Abs(pos)
	if absPos < 1e-4 {
		f.wet = 0
		return
	}
	f.wet = math.Min(1.0, absPos/0.035)

	var cutoff, q float64
	if pos > 0 {
		f.highpass = true
		// Exponential HPF sweep: 22 Hz -> 2200 Hz with warm club resonance.
		cutoff = 22.0 * math.Pow(100.0, math.Min(1.0, pos))
		q = 0.86
	} else {
		f.highpass = false
		// Exponential LPF sweep: 18500 Hz -> 250 Hz.
		cutoff = 18500.0 * math.Pow(250.0/18500.0, math.Min(1.0, -pos))
		q = 0.84
	}
	maxCut := f.sr * 0.45
	if cutoff > maxCut {
		cutoff = maxCut
	} else if cutoff < 16.0 {
		cutoff = 16.0
	}

	g := math.Tan(math.Pi * cutoff / f.sr)
	f.k = 1.0 / q
	f.a1 = 1.0 / (1.0 + g*(g+f.k))
	f.a2 = g * f.a1
	f.a3 = g * f.a2
}

// Process filters a single stereo frame according to bipolar knob pos in [-1.0, +1.0].
func (f *StereoDJFilter) Process(l, r float32, pos float64) (float32, float32) {
	if pos < -1.0 {
		pos = -1.0
	} else if pos > 1.0 {
		pos = 1.0
	}
	if math.Abs(pos) < 1e-4 {
		stateEnergy := math.Abs(f.ic1L) + math.Abs(f.ic2L) + math.Abs(f.ic1R) + math.Abs(f.ic2R)
		if stateEnergy < 1e-7 {
			f.wet = 0
			f.lastPos = 0
			return l, r
		}
	}
	if !f.coeffsComputed || math.Abs(pos-f.lastPos) > 1.5e-4 {
		f.updateCoeffs(pos)
	}
	if f.wet <= 0 {
		return l, r
	}

	inL, inR := float64(l), float64(r)

	v3L := inL - f.ic2L
	v1L := f.a1*f.ic1L + f.a2*v3L
	v2L := f.ic2L + f.a2*f.ic1L + f.a3*v3L
	f.ic1L = 2.0*v1L - f.ic1L
	f.ic2L = 2.0*v2L - f.ic2L

	v3R := inR - f.ic2R
	v1R := f.a1*f.ic1R + f.a2*v3R
	v2R := f.ic2R + f.a2*f.ic1R + f.a3*v3R
	f.ic1R = 2.0*v1R - f.ic1R
	f.ic2R = 2.0*v2R - f.ic2R

	var filtL, filtR float64
	if f.highpass {
		filtL = inL - f.k*v1L - v2L
		filtR = inR - f.k*v1R - v2R
	} else {
		filtL = v2L
		filtR = v2R
	}

	if f.wet >= 0.999 {
		return float32(filtL), float32(filtR)
	}
	dry := 1.0 - f.wet
	return float32(inL*dry + filtL*f.wet), float32(inR*dry + filtR*f.wet)
}

// StereoDubEcho implements a tempo-synced, band-limited (280 Hz - 3.8 kHz) stereo ping-pong dub echo
// so outgoing cuts, drop slams, and filter sweeps decay rhythmically in time with the live beat
// without ever muddying the incoming track's sub-bass.
type StereoDubEcho struct {
	sr       float64
	bufL     []float32
	bufR     []float32
	size     int
	writeIdx int
	curDelay float64
	hpL, hpR float64
	lpL, lpR float64
	hpAlpha  float64
	lpAlpha  float64
	env      float64
}

// NewStereoDubEcho pre-allocates a 1.3-second stereo circular delay buffer.
func NewStereoDubEcho(sampleRate int) *StereoDubEcho {
	sr := float64(sampleRate)
	if sr <= 0 {
		sr = DefaultSampleRate
	}
	size := int(math.Ceil(sr * 1.35))
	if size < 4096 {
		size = 4096
	}
	hpCut := 280.0
	lpCut := 3800.0
	hpRC := 1.0 / (2.0 * math.Pi * hpCut)
	lpRC := 1.0 / (2.0 * math.Pi * lpCut)
	dt := 1.0 / sr

	return &StereoDubEcho{
		sr:       sr,
		bufL:     make([]float32, size),
		bufR:     make([]float32, size),
		size:     size,
		curDelay: sr * 0.24, // ~125 BPM 1/2-beat initial default
		hpAlpha:  dt / (hpRC + dt),
		lpAlpha:  dt / (lpRC + dt),
	}
}

// Reset clears the echo delay tail immediately (called on Stop or hard Skip).
func (e *StereoDubEcho) Reset() {
	if e.env <= 0 && e.hpL == 0 && e.lpL == 0 {
		return
	}
	clear(e.bufL)
	clear(e.bufR)
	e.writeIdx = 0
	e.hpL, e.hpR = 0, 0
	e.lpL, e.lpR = 0, 0
	e.env = 0
}

// Process feeds stereo input scaled by sendGain into the 1/2-beat tempo-synced feedback loop
// and returns the band-limited wet echo tail to sum onto the master bus.
func (e *StereoDubEcho) Process(inL, inR float32, sendGain float64, bpm float64) (float32, float32) {
	if sendGain <= 1e-5 && e.env <= 1e-6 {
		return 0, 0
	}
	if bpm < 60.0 {
		bpm = 124.0
	} else if bpm > 200.0 {
		bpm = 200.0
	}

	// 1/2-beat (eighth-note) club echo locked to live BPM.
	targetSamples := (30.0 / bpm) * e.sr
	maxSamples := float64(e.size - 4)
	if targetSamples < e.sr*0.10 {
		targetSamples = e.sr * 0.10
	} else if targetSamples > maxSamples {
		targetSamples = maxSamples
	}
	e.curDelay += (targetSamples - e.curDelay) * 0.0008

	readPos := float64(e.writeIdx) - e.curDelay
	if readPos < 0 {
		readPos += float64(e.size)
	}
	i0 := int(readPos)
	frac := readPos - float64(i0)
	if i0 >= e.size {
		i0 %= e.size
	}
	i1 := i0 + 1
	if i1 >= e.size {
		i1 = 0
	}

	delL := float64(e.bufL[i0])*(1.0-frac) + float64(e.bufL[i1])*frac
	delR := float64(e.bufR[i0])*(1.0-frac) + float64(e.bufR[i1])*frac

	inSendL := float64(inL) * sendGain
	inSendR := float64(inR) * sendGain

	// Band-pass (HPF 280 Hz + LPF 3.8 kHz) inside the feedback path + subtle stereo ping-pong spread.
	const feedback = 0.42
	mixFbL := inSendL + feedback*(0.74*delL+0.26*delR)
	mixFbR := inSendR + feedback*(0.74*delR+0.26*delL)

	e.hpL += e.hpAlpha * (mixFbL - e.hpL)
	highPassedL := mixFbL - e.hpL
	e.lpL += e.lpAlpha * (highPassedL - e.lpL)

	e.hpR += e.hpAlpha * (mixFbR - e.hpR)
	highPassedR := mixFbR - e.hpR
	e.lpR += e.lpAlpha * (highPassedR - e.lpR)

	e.bufL[e.writeIdx] = float32(e.lpL)
	e.bufR[e.writeIdx] = float32(e.lpR)
	e.writeIdx++
	if e.writeIdx >= e.size {
		e.writeIdx = 0
	}

	absPeak := math.Max(math.Abs(delL), math.Abs(delR))
	inPeak := math.Max(math.Abs(inSendL), math.Abs(inSendR))
	if inPeak > absPeak {
		absPeak = inPeak
	}
	if absPeak > e.env {
		e.env = absPeak
	} else {
		e.env = e.env*0.9995 + absPeak*0.0005
	}

	const wetGain = 0.46
	return float32(delL * wetGain), float32(delR * wetGain)
}

// PartyTransitionCurves holds the instantaneous per-deck EQ, resonant DJ filter, dub echo send,
// and visual crossfader position at a given beat progress during a transition.
type PartyTransitionCurves struct {
	OutEQ       dj.EQBandLevels
	InEQ        dj.EQBandLevels
	OutFilter   float64 // [-1..+1] SVF filter knob on outgoing deck
	InFilter    float64 // [-1..+1] SVF filter knob on incoming deck
	EchoSend    float64 // [0..1] tempo-synced dub echo send from outgoing deck
	Crossfader  float64 // [0..1] visual crossfader progression (0 = outgoing, 1 = incoming)
}

func smoothStep01(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	return 0.5 - 0.5*math.Cos(t*math.Pi)
}

// ComputePartyTransitionCurves evaluates the element-aware, non-fade DJ isolator, filter, and echo
// curves for the active TransitionStyle at normalized beat progress p in [0, 1].
func ComputePartyTransitionCurves(
	style dj.TransitionStyle,
	progress float64,
	totalOutBeats float64,
	beatSwapProgress float64,
	outVocal float64,
	inVocal float64,
) PartyTransitionCurves {
	p := clamp01(progress)
	if totalOutBeats < 4.0 {
		totalOutBeats = 16.0
	}
	outVocal = clamp01(outVocal)
	inVocal = clamp01(inVocal)

	switch style {
	case dj.StyleVocalOverlay:
		swap := beatSwapProgress
		if swap <= 0 {
			swap = 0.88
		}
		outEQ, inEQ := ComputeMashupEQ(p, swap)
		const hw = 0.015
		var inFilt, echoSend, xf float64
		switch {
		case p < swap-hw:
			// Clean sub-rumble off incoming vocals during the mashup hold.
			inFilt = 0.14 * math.Min(1.0, p/0.08)
			if p >= swap-hw-0.08 {
				echoSend = 0.24 * smoothStep01((p-(swap-hw-0.08))/0.08)
			}
			xf = 0.45 * math.Min(1.0, p/0.14)
		case p <= swap+hw:
			t := (p - (swap - hw)) / (2.0 * hw)
			inFilt = 0.14 * (1.0 - t)
			echoSend = 0.28 * (1.0 - t)
			xf = 0.45 + 0.55*t
		default:
			inFilt = 0.0
			echoSend = 0.0
			xf = 1.0
		}
		return PartyTransitionCurves{
			OutEQ:      outEQ,
			InEQ:       inEQ,
			OutFilter:  0,
			InFilter:   inFilt,
			EchoSend:   echoSend,
			Crossfader: xf,
		}

	case dj.StyleDropCut:
		// High-energy party build-to-drop slam: outgoing holds full energy, sweeps a resonant HPF riser
		// + dub echo send over the final bar, and cuts cleanly on Beat 1 as incoming's drop slams to unity!
		swap := beatSwapProgress
		if swap <= 0.20 || swap > 0.96 {
			swap = 0.86
		}
		cutHalfW := math.Max(0.014, math.Min(0.032, 0.25/totalOutBeats))
		swapStart := math.Max(0.18, swap-cutHalfW)
		swapEnd := math.Min(0.985, swap+cutHalfW)
		riserBeats := math.Min(4.0, totalOutBeats*0.45)
		riserStart := math.Max(0.04, swapStart-(riserBeats/totalOutBeats))

		var outLow, outMid, outHigh, outFilt, echoSend float64
		var inLow, inMid, inHigh, inFilt, xf float64

		switch {
		case p <= swapStart:
			outLow, outMid, outHigh = 1.0, 1.0, 1.0
			// Incoming teases crisp high-passed pre-drop anticipation without touching sub-bass.
			tease := smoothStep01(p / swapStart)
			vocalDuck := 1.0 - 0.55*outVocal*inVocal
			inLow = 0.0
			inMid = 0.38 * tease * vocalDuck
			inHigh = 0.58 * tease
			inFilt = 0.32 * math.Min(1.0, p/0.06)

			if p > riserStart && swapStart > riserStart {
				r := smoothStep01((p - riserStart) / (swapStart - riserStart))
				outFilt = 0.56 * r
				outLow = 1.0 - 0.52*r
				outMid = 1.0 - 0.14*r*inVocal
				echoSend = 0.42 * r
			}
			xf = 0.35 * tease

		case p <= swapEnd:
			// Instant ~140ms click-free fader slam right on Beat 1 of the Drop!
			t := (p - swapStart) / (swapEnd - swapStart)
			c := math.Cos(t * (math.Pi / 2.0))
			s := math.Sin(t * (math.Pi / 2.0))

			outLow = 0.48 * c
			outMid = (1.0 - 0.14*inVocal) * c
			outHigh = c
			outFilt = 0.56 + 0.18*t
			echoSend = 0.42 * c

			vocalDuck := 1.0 - 0.55*outVocal*inVocal
			startMid := 0.38 * vocalDuck
			inLow = s
			inMid = startMid + (1.0-startMid)*s
			inHigh = 0.58 + 0.42*s
			inFilt = 0.32 * (1.0 - s)
			xf = 0.35 + 0.65*t

		default:
			tail := smoothStep01((p - swapEnd) / math.Max(1e-4, 1.0-swapEnd))
			outLow, outMid, outHigh = 0, 0, 0
			inLow, inMid, inHigh = 1, 1, 1
			outFilt = 0.74 * (1.0 - tail)
			inFilt, echoSend = 0, 0
			xf = 1.0
		}

		return PartyTransitionCurves{
			OutEQ:      dj.EQBandLevels{Low: clampGain(outLow), Mid: clampGain(outMid), High: clampGain(outHigh)},
			InEQ:       dj.EQBandLevels{Low: clampGain(inLow), Mid: clampGain(inMid), High: clampGain(inHigh)},
			OutFilter:  outFilt,
			InFilter:   inFilt,
			EchoSend:   echoSend,
			Crossfader: xf,
		}

	case dj.StyleFilterSweep:
		// Pioneer DJM-style dual resonant filter sweep + beat-synced dub echo hand-off:
		// Outgoing sweeps upward in frequency via HPF + echo while incoming opens upward via LPF -> full open,
		// preventing vocal and harmonic midrange collisions without a dull volume dip!
		swap := beatSwapProgress
		if swap < 0.30 || swap > 0.75 {
			swap = 0.50
		}
		bassHalfW := math.Max(0.035, math.Min(0.08, 0.75/totalOutBeats))
		bStart := swap - bassHalfW
		bEnd := swap + bassHalfW

		// Outgoing bass holds 1.0 until midpoint bar downbeat, then swaps cleanly.
		var outLow, inLow float64
		switch {
		case p <= bStart:
			outLow, inLow = 1.0, 0.0
		case p >= bEnd:
			outLow, inLow = 0.0, 1.0
		default:
			t := (p - bStart) / (bEnd - bStart)
			outLow = math.Cos(t * (math.Pi / 2.0))
			inLow = math.Sin(t * (math.Pi / 2.0))
		}

		// Outgoing sweeps HPF up from p=0.14..0.92 and dissolves into rhythmic dub echo.
		outSweep := smoothStep01((p - 0.14) / 0.78)
		outFilt := 0.82 * outSweep
		outRelease := 1.0 - smoothStep01((p-0.78)/0.22)
		vocalCarveOut := 1.0 - 0.45*inVocal*smoothStep01((p-0.25)/0.35)
		outMid := (1.0 - 0.55*outSweep) * vocalCarveOut * outRelease
		outHigh := (1.0 - 0.25*outSweep) * outRelease

		var echoSend float64
		if p > 0.30 && p < 0.96 {
			rise := smoothStep01((p - 0.30) / 0.35)
			tail := 1.0 - smoothStep01((p-0.84)/0.12)
			echoSend = 0.44 * rise * tail
		}

		// Incoming emerges from warm resonant LPF (-0.68 -> 0.0) across [0 .. swap+0.22].
		inEntry := smoothStep01(p / 0.10)
		inOpen := smoothStep01(p / math.Min(0.92, swap+0.22))
		inFilt := -0.68 * (1.0 - inOpen) * inEntry
		inMid := inEntry * (0.48 + 0.52*inOpen)
		inHigh := inEntry * (0.35 + 0.65*inOpen)
		if p >= 0.96 {
			u := (p - 0.96) / 0.04
			inMid = inMid + (1.0-inMid)*u
			inHigh = inHigh + (1.0-inHigh)*u
			inFilt *= (1.0 - u)
		}

		return PartyTransitionCurves{
			OutEQ:      dj.EQBandLevels{Low: clampGain(outLow), Mid: clampGain(outMid), High: clampGain(outHigh)},
			InEQ:       dj.EQBandLevels{Low: clampGain(inLow), Mid: clampGain(inMid), High: clampGain(inHigh)},
			OutFilter:  outFilt,
			InFilter:   inFilt,
			EchoSend:   echoSend,
			Crossfader: smoothStep01(p),
		}

	case dj.StyleSmoothFade:
		// Reserved strictly for beatless/ambient bridges or compatible atmospheric blends.
		s := smoothStep01(p)
		outEQ, inEQ := ComputeBassSwapEQ(s)
		return PartyTransitionCurves{
			OutEQ:      outEQ,
			InEQ:       inEQ,
			Crossfader: s,
		}

	default: // dj.StyleBassSwap — Club Groove Layer & Bar-Downbeat Bass Swap (zero fade-in-out sag!)
		swap := beatSwapProgress
		if swap < 0.25 || swap > 0.80 {
			swap = 0.50
		}
		entryEnd := math.Max(0.05, math.Min(0.16, 2.0/totalOutBeats))
		swapHalfW := math.Max(0.020, math.Min(0.065, 0.55/totalOutBeats))
		swapStart := math.Max(entryEnd+0.02, swap-swapHalfW)
		swapEnd := math.Min(0.92, swap+swapHalfW)
		exitStart := math.Max(swapEnd+0.02, 1.0-math.Max(0.07, math.Min(0.18, 2.0/totalOutBeats)))

		// Dynamic vocal pocket: prevent two active vocal tracks from shouting simultaneously in Mid.
		inGrooveMid := 0.56 * (1.0 - 0.52*outVocal)
		outPreSwapMid := 0.92 - 0.28*inVocal*(1.0-outVocal)
		outPostSwapMid := 0.28 * (1.0 - 0.65*inVocal)

		var outLow, outMid, outHigh, outFilt, echoSend float64
		var inLow, inMid, inHigh, inFilt, xf float64

		switch {
		case p <= entryEnd:
			// Crisp 2-beat groove layer entry right on Bar 1 Beat 1: outgoing stays 100% punchy,
			// incoming brings hi-hats & percussion locked to the grid with sub-bass completely killed.
			u := smoothStep01(p / entryEnd)
			outLow = 1.0
			outMid = 1.0 - (1.0-outPreSwapMid)*u
			outHigh = 1.0 - 0.14*u

			inLow = 0.0
			inMid = inGrooveMid * u
			inHigh = 0.84 * u
			inFilt = 0.15 * u
			xf = 0.28 * u

		case p <= swapStart:
			// Phase 1 Groove Ride: outgoing owns full kick/bass & body, incoming rides rhythm cleanly on top.
			u := (p - entryEnd) / math.Max(1e-6, swapStart-entryEnd)
			outLow = 1.0
			outMid = outPreSwapMid
			outHigh = 0.86 - 0.06*u

			inLow = 0.0
			inMid = inGrooveMid + 0.10*u*(1.0-outVocal)
			inHigh = 0.84 + 0.06*u
			inFilt = 0.15
			xf = 0.28 + 0.14*u

		case p <= swapEnd:
			// Phase 2 Crisp 1-Beat DJ Bass Swap right on the Bar Downbeat!
			t := (p - swapStart) / math.Max(1e-6, swapEnd-swapStart)
			c := math.Cos(t * (math.Pi / 2.0))
			s := math.Sin(t * (math.Pi / 2.0))

			outLow = c
			outMid = outPostSwapMid + (outPreSwapMid-outPostSwapMid)*c
			outHigh = 0.66 + (0.80-0.66)*c
			outFilt = 0.18 * s

			inMidBefore := inGrooveMid + 0.10*(1.0-outVocal)
			inLow = s
			inMid = inMidBefore + (1.0-inMidBefore)*s
			inHigh = 0.90 + 0.10*s
			inFilt = 0.15 * (1.0 - s)
			xf = 0.42 + 0.36*t

		case p <= exitStart:
			// Phase 3 Incoming Full Drive + Outgoing Ghost Percussion Ride.
			u := (p - swapEnd) / math.Max(1e-6, exitStart-swapEnd)
			outLow = 0.0
			outMid = outPostSwapMid * (1.0 - 0.35*u)
			outHigh = 0.66 - 0.12*u
			outFilt = 0.18 + 0.26*u
			if u > 0.55 {
				echoSend = 0.22 * smoothStep01((u-0.55)/0.45)
			}

			inLow, inMid, inHigh = 1.0, 1.0, 1.0
			inFilt = 0.0
			xf = 0.78 + 0.12*u

		default:
			// Crisp 2-beat bar-aligned release of outgoing ghost groove into subtle beat-synced echo tail.
			u := smoothStep01((p - exitStart) / math.Max(1e-6, 1.0-exitStart))
			rem := 1.0 - u
			outLow = 0.0
			outMid = outPostSwapMid * 0.65 * rem
			outHigh = 0.54 * rem
			outFilt = 0.44 + 0.24*u
			echoSend = 0.22 * rem

			inLow, inMid, inHigh = 1.0, 1.0, 1.0
			inFilt = 0.0
			xf = 0.90 + 0.10*u
		}

		return PartyTransitionCurves{
			OutEQ:      dj.EQBandLevels{Low: clampGain(outLow), Mid: clampGain(outMid), High: clampGain(outHigh)},
			InEQ:       dj.EQBandLevels{Low: clampGain(inLow), Mid: clampGain(inMid), High: clampGain(inHigh)},
			OutFilter:  outFilt,
			InFilter:   inFilt,
			EchoSend:   echoSend,
			Crossfader: xf,
		}
	}
}
