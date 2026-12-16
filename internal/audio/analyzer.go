package audio

import (
	"context"
	"math"
	"sort"
	"time"

	"rakdan-automati/internal/dj"
)

const (
	fftSize        = 1024
	hopSize        = 512
	minPartyBPM    = 90.0
	maxPartyBPM    = 160.0
	highEnergyFrac = 0.70
)

// Analyzer performs pure-Go FFT BPM detection, key estimation, RMS energy curve
// analysis, structural segmentation, and optimal cue-point discovery.
type Analyzer struct {
	MinBPM              float64
	MaxBPM              float64
	HighEnergyThreshold float64
}

// NewAnalyzer creates an Analyzer configured for party/electronic music (90-160 BPM).
func NewAnalyzer() *Analyzer {
	return &Analyzer{
		MinBPM:              minPartyBPM,
		MaxBPM:              maxPartyBPM,
		HighEnergyThreshold: highEnergyFrac,
	}
}

// Analyze inspects raw PCM samples and returns complete TrackMetadata.
func (a *Analyzer) Analyze(base dj.PlaylistTrack, buf *Buffer) dj.TrackMetadata {
	meta := dj.TrackMetadata{
		ID:       base.ID,
		URI:      base.URI,
		Title:    base.Title,
		Artist:   base.Artist,
		Duration: buf.Duration(),
		Analyzed: true,
	}
	if buf == nil || buf.NumFrames() < fftSize {
		meta.BPM = 124.0
		meta.Key = "8A"
		return meta
	}

	sr := float64(buf.SampleRate)
	feat := computeSpectralFeatures(buf, sr)

	bpm, beatOffset := a.detectBPMAndPhase(feat.onset, sr)
	meta.BPM = math.Round(bpm*100) / 100
	meta.FirstBeatOffset = beatOffset
	meta.Key = detectCamelotKey(feat.chroma)

	curve, segments, cueIn, cueOut, peakRMS, avgEnergy, loudnessDB := a.analyzeEnergyAndStructure(buf, sr, meta.BPM, beatOffset)
	meta.EnergyCurve = curve
	meta.Segments = segments
	meta.OptimalCueIn = cueIn
	meta.OptimalCueOut = cueOut
	meta.PeakRMS = peakRMS
	meta.AvgEnergy = avgEnergy
	meta.LoudnessDB = loudnessDB

	el := a.analyzeBeatAndMelodyStructure(
		buf, sr, feat, meta.BPM, beatOffset, peakRMS, cueIn, cueOut,
	)
	meta.BeatCurve = el.beatCurve
	meta.RhythmCurve = el.rhythmCurve
	meta.VocalCurve = el.vocalCurve
	meta.MelodyCurve = el.melodyCurve
	meta.BeatCueIn = el.beatCueIn
	meta.BeatCueOut = el.beatCueOut
	meta.RhythmCueIn = el.rhythmCueIn
	meta.MelodyCueIn = el.melodyCueIn
	meta.HasBeat = el.hasBeat

	// Track dynamic sample-accurate BeatGrid and detect true 4/4 Bar Downbeat ("The One").
	meta.BeatGrid = trackBeatGrid(feat, sr, meta.BPM, beatOffset, meta.Duration)
	if len(meta.BeatGrid) >= 4 {
		downIdx, barOff := detectBarDownbeat(meta.BeatGrid, feat, sr, meta.BeatCueIn, meta.OptimalCueIn, meta.HasBeat)
		meta.DownbeatIndex = downIdx
		meta.BarOffset = barOff
		if len(meta.BeatGrid) > 0 && meta.BeatGrid[0] < meta.BeatDuration() {
			meta.FirstBeatOffset = meta.BeatGrid[0]
		}
		if meta.RhythmCueIn > 0 {
			meta.RhythmCueIn = meta.SnapToBarCeil(meta.RhythmCueIn, meta.RhythmCueIn, meta.Duration-2*time.Second)
		}
	}

	return meta
}

func monoAt(buf *Buffer, frame int) float64 {
	if buf.Channels == 1 {
		return float64(buf.Samples[frame])
	}
	base := frame * buf.Channels
	var sum float64
	for c := 0; c < buf.Channels; c++ {
		sum += float64(buf.Samples[base+c])
	}
	return sum / float64(buf.Channels)
}

type spectralFeatures struct {
	onset            []float64
	kickOnset        []float64
	midPercOnset     []float64
	hatOnset         []float64
	lowEnergy        []float64
	vocalEnergy      []float64
	vocalTonalEnergy []float64
	highEnergy       []float64
	chroma           [12]float64
	chunkChroma      [][12]float32 // Normalized 12-bin chroma every 4 FFT frames (~46ms)
}

func computeSpectralFeatures(buf *Buffer, sampleRate float64) spectralFeatures {
	totalFrames := buf.NumFrames()
	numFrames := (totalFrames - fftSize) / hopSize
	if numFrames < 2 {
		return spectralFeatures{}
	}

	window := HannWindow(fftSize)
	fftBuf := make([]complex128, fftSize)
	halfBins := fftSize / 2
	prevMag := make([]float64, halfBins)
	flux := make([]float64, numFrames)
	kickFlux := make([]float64, numFrames)
	midPercFlux := make([]float64, numFrames)
	hatFlux := make([]float64, numFrames)
	lowEnergy := make([]float64, numFrames)
	vocalEnergy := make([]float64, numFrames)
	rawVocalTonal := make([]float64, numFrames)
	highEnergy := make([]float64, numFrames)
	var chroma [12]float64
	chunkChroma := make([][12]float32, (numFrames+3)/4)

	binHz := sampleRate / float64(fftSize)
	minFluxBin := int(math.Max(1, math.Floor(40.0/binHz)))
	kickMaxBin := int(math.Min(float64(halfBins-1), math.Ceil(200.0/binHz)))
	subKickMaxBin := int(math.Min(float64(kickMaxBin), math.Ceil(160.0/binHz)))
	maxFluxBin := int(math.Min(float64(halfBins-1), math.Ceil(4500.0/binHz)))
	hatMinBin := int(math.Min(float64(halfBins-1), math.Floor(2600.0/binHz)))
	maxHighBin := int(math.Min(float64(halfBins-1), math.Ceil(8800.0/binHz)))
	if maxHighBin < maxFluxBin {
		maxHighBin = maxFluxBin
	}

	vocalMinBin := int(math.Max(float64(kickMaxBin+1), math.Floor(280.0/binHz)))
	vocalMaxBin := int(math.Min(float64(maxFluxBin), math.Ceil(3200.0/binHz)))
	vocalBins := float64(vocalMaxBin - vocalMinBin + 1)
	if vocalBins < 1 {
		vocalBins = 1
	}

	minChromaBin := int(math.Max(1, math.Floor(65.0/binHz)))
	maxChromaBin := int(math.Min(float64(halfBins-1), math.Ceil(2000.0/binHz)))

	// Precompute pitch-class mapping per bin once instead of calling math.Log2 every frame.
	binPitchClass := make([]int, maxChromaBin+1)
	for k := minChromaBin; k <= maxChromaBin; k++ {
		freq := float64(k) * binHz
		midi := 69.0 + 12.0*math.Log2(freq/440.0)
		pc := int(math.Round(midi)) % 12
		if pc < 0 {
			pc += 12
		}
		binPitchClass[k] = pc
	}

	isStereo := buf.Channels >= 2
	ch := buf.Channels

	for f := 0; f < numFrames; f++ {
		start := f * hopSize
		var midSq, sideSq float64
		if isStereo {
			for i := 0; i < fftSize; i++ {
				base := (start + i) * ch
				l := float64(buf.Samples[base])
				r := float64(buf.Samples[base+1])
				m := 0.5 * (l + r)
				s := 0.5 * (l - r)
				w := window[i]
				mw := m * w
				sw := s * w
				midSq += mw * mw
				sideSq += sw * sw
				fftBuf[i] = complex(mw, 0)
			}
		} else {
			for i := 0; i < fftSize; i++ {
				v := float64(buf.Samples[start+i]) * window[i]
				midSq += v * v
				fftBuf[i] = complex(v, 0)
			}
		}
		centerFocus := 1.0
		if isStereo {
			midR := math.Sqrt(midSq)
			sideR := math.Sqrt(sideSq)
			centerFocus = midR / (midR + 0.85*sideR + 1e-9)
		}

		FFT(fftBuf)

		var (
			frameFlux, frameKickFlux, frameMidPercFlux, frameHatFlux float64
			lowSq, vocalSq, highSq                                   float64
			vocalMagSum, vocalLogSum                                 float64
			localChroma                                              [12]float64
		)
		sampleChroma := (f % 4) == 0

		for k := minFluxBin; k <= maxHighBin; k++ {
			re := real(fftBuf[k])
			im := imag(fftBuf[k])
			mag := math.Sqrt(re*re + im*im)
			if f > 0 {
				diff := mag - prevMag[k]
				if diff > 0 {
					if k <= maxFluxBin {
						weight := 1.0
						if k <= kickMaxBin {
							weight = 1.6 // Emphasize kick/bass transients
						}
						if k <= subKickMaxBin {
							frameKickFlux += diff
						} else if k >= vocalMinBin && k <= vocalMaxBin {
							frameMidPercFlux += diff
						}
						frameFlux += diff * weight
					}
					if k >= hatMinBin {
						frameHatFlux += diff
					}
				}
			}
			prevMag[k] = mag

			if k <= subKickMaxBin {
				lowSq += mag * mag
			} else if k >= vocalMinBin && k <= vocalMaxBin {
				vocalSq += mag * mag
				vocalMagSum += mag
				vocalLogSum += math.Log(mag + 1e-9)
			}
			if k >= hatMinBin {
				highSq += mag * mag
			}

			if sampleChroma && k >= minChromaBin && k <= maxChromaBin {
				e := mag * mag
				pc := binPitchClass[k]
				chroma[pc] += e
				localChroma[pc] += e
			}
		}

		if sampleChroma {
			idx := f / 4
			var norm float64
			for pc := 0; pc < 12; pc++ {
				norm += localChroma[pc]
			}
			if norm > 1e-12 {
				inv := 1.0 / norm
				for pc := 0; pc < 12; pc++ {
					chunkChroma[idx][pc] = float32(localChroma[pc] * inv)
				}
			}
		}

		vocRMS := math.Sqrt(vocalSq)
		hiRMS := math.Sqrt(highSq)
		flux[f] = frameFlux
		kickFlux[f] = frameKickFlux
		lowEnergy[f] = math.Sqrt(lowSq)
		vocalEnergy[f] = vocRMS
		highEnergy[f] = hiRMS
		hatFlux[f] = frameHatFlux

		// Spectral flatness in vocal formant band [280 Hz .. 3.2 kHz]:
		// Sung vocals & melodic leads have peaked harmonic partials (low flatness -> high tonality),
		// whereas broadband snares, claps, and noise risers have flat spectra (high flatness -> percussive).
		arith := vocalMagSum / vocalBins
		flatness := 1.0
		if arith > 1e-8 {
			geom := math.Exp(vocalLogSum / vocalBins)
			flatness = geom / arith
		}
		tonality := clamp01((0.68 - flatness) / 0.42)
		percWeight := clamp01((flatness - 0.25) / 0.45)
		midPercFlux[f] = frameMidPercFlux * (0.35 + 0.65*percWeight)

		// Suppress frames dominated by broadband cymbal/hi-hat wash above 2.6 kHz.
		formantFocus := 1.0
		if vocRMS+hiRMS > 1e-8 {
			formantShare := vocRMS / (vocRMS + 0.75*hiRMS)
			formantFocus = clamp01((formantShare - 0.22) / 0.45)
		}
		rawVocalTonal[f] = vocRMS * tonality * formantFocus * (0.50 + 0.50*centerFocus)
	}

	// 5-frame (~58 ms) median filter rejects transient drum/snare spikes (<35 ms) while preserving sustained vocals.
	vocalTonal := medianFilter5(rawVocalTonal)

	return spectralFeatures{
		onset:            adaptiveRectify(flux, 6),
		kickOnset:        adaptiveRectify(kickFlux, 6),
		midPercOnset:     adaptiveRectify(midPercFlux, 6),
		hatOnset:         adaptiveRectify(hatFlux, 6),
		lowEnergy:        lowEnergy,
		vocalEnergy:      vocalEnergy,
		vocalTonalEnergy: vocalTonal,
		highEnergy:       highEnergy,
		chroma:           chroma,
		chunkChroma:      chunkChroma,
	}
}

func medianFilter5(in []float64) []float64 {
	n := len(in)
	out := make([]float64, n)
	if n == 0 {
		return out
	}
	var w [5]float64
	for i := 0; i < n; i++ {
		for k := -2; k <= 2; k++ {
			idx := i + k
			if idx < 0 {
				idx = 0
			} else if idx >= n {
				idx = n - 1
			}
			w[k+2] = in[idx]
		}
		// Partial insertion sort of 5 elements for exact median w[2] with zero heap allocations.
		for a := 1; a < 5; a++ {
			v := w[a]
			b := a - 1
			for b >= 0 && w[b] > v {
				w[b+1] = w[b]
				b--
			}
			w[b+1] = v
		}
		out[i] = w[2]
	}
	return out
}

// adaptiveRectify applies local mean subtraction + half-wave rectification to isolate rhythmic transients.
func adaptiveRectify(flux []float64, halfWin int) []float64 {
	onset := make([]float64, len(flux))
	for i := range flux {
		lo := i - halfWin
		if lo < 0 {
			lo = 0
		}
		hi := i + halfWin
		if hi >= len(flux) {
			hi = len(flux) - 1
		}
		var sum float64
		for j := lo; j <= hi; j++ {
			sum += flux[j]
		}
		mean := sum / float64(hi-lo+1)
		v := flux[i] - mean
		if v > 0 {
			onset[i] = v
		}
	}
	return onset
}

func (a *Analyzer) detectBPMAndPhase(onset []float64, sampleRate float64) (float64, time.Duration) {
	if len(onset) < 64 {
		return 124.0, 0
	}
	onsetRate := sampleRate / float64(hopSize)

	minBPM := a.MinBPM
	maxBPM := a.MaxBPM
	if minBPM <= 0 {
		minBPM = minPartyBPM
	}
	if maxBPM <= minBPM {
		maxBPM = maxPartyBPM
	}

	minLag := int(math.Floor(60.0 * onsetRate / maxBPM))
	maxLag := int(math.Ceil(60.0 * onsetRate / minBPM))
	if minLag < 4 {
		minLag = 4
	}
	if maxLag >= len(onset)/2 {
		maxLag = len(onset)/2 - 1
	}
	if maxLag <= minLag {
		return 124.0, 0
	}

	// Light 3-point Gaussian smoothing so sharp onset spikes overlap cleanly at fractional lags.
	smooth := make([]float64, len(onset))
	for i := range onset {
		prev := onset[i]
		next := onset[i]
		if i > 0 {
			prev = onset[i-1]
		}
		if i+1 < len(onset) {
			next = onset[i+1]
		}
		smooth[i] = 0.25*prev + 0.50*onset[i] + 0.25*next
	}

	// Precompute autocorrelation for lags up to 4*maxLag+2 (for multi-beat harmonic reinforcement).
	acfLimit := maxLag*4 + 2
	if acfLimit >= len(smooth) {
		acfLimit = len(smooth) - 1
	}
	acf := make([]float64, acfLimit+1)
	startLag := minLag / 2
	if startLag < 1 {
		startLag = 1
	}
	for lag := startLag; lag <= acfLimit; lag++ {
		n := len(smooth) - lag
		var sum float64
		for i := 0; i < n; i++ {
			sum += smooth[i] * smooth[i+lag]
		}
		acf[lag] = sum / float64(n)
	}

	interpACF := func(lagF float64) float64 {
		i0 := int(math.Floor(lagF))
		if i0 < 1 || i0+1 >= len(acf) {
			return 0
		}
		frac := lagF - float64(i0)
		return acf[i0]*(1.0-frac) + acf[i0+1]*frac
	}

	// Evaluate candidate BPMs directly at 0.10 BPM steps using exact fractional-lag harmonics.
	const stepBPM = 0.10
	numSteps := int(math.Round((maxBPM-minBPM)/stepBPM)) + 1
	scores := make([]float64, numSteps)
	bestIdx := 0
	bestScore := -1.0

	for idx := 0; idx < numSteps; idx++ {
		candBPM := minBPM + float64(idx)*stepBPM
		lagF := 60.0 * onsetRate / candBPM
		s := interpACF(lagF) + 0.65*interpACF(lagF*2.0) + 0.35*interpACF(lagF*4.0)

		// Subtle Gaussian prior centered at 126 BPM (sigma=30) to break octave ties cleanly.
		z := (candBPM - 126.0) / 30.0
		prior := 0.88 + 0.12*math.Exp(-0.5*z*z)
		score := s * prior
		scores[idx] = score
		if score > bestScore {
			bestScore = score
			bestIdx = idx
		}
	}

	// Parabolic interpolation around bestIdx for sub-0.02 BPM precision.
	refinedIdx := float64(bestIdx)
	if bestIdx > 0 && bestIdx < numSteps-1 {
		y0 := scores[bestIdx-1]
		y1 := scores[bestIdx]
		y2 := scores[bestIdx+1]
		denom := y0 - 2*y1 + y2
		if math.Abs(denom) > 1e-12 {
			delta := 0.5 * (y0 - y2) / denom
			if delta > -0.5 && delta < 0.5 {
				refinedIdx += delta
			}
		}
	}

	bpm := minBPM + refinedIdx*stepBPM
	if bpm < minBPM || bpm > maxBPM || math.IsNaN(bpm) || math.IsInf(bpm, 0) {
		bpm = 124.0
	}

	// Estimate initial beat phase offset by folding onset energy into 64 bins with parabolic refinement.
	periodFrames := 60.0 * onsetRate / bpm
	const phaseBins = 64
	phaseEnergy := make([]float64, phaseBins)
	for i, v := range onset {
		if v <= 0 {
			continue
		}
		phase := math.Mod(float64(i), periodFrames) / periodFrames
		idx := int(math.Floor(phase * phaseBins))
		if idx >= phaseBins {
			idx = phaseBins - 1
		}
		phaseEnergy[idx] += v
	}
	bestBin := 0
	for i := 1; i < phaseBins; i++ {
		if phaseEnergy[i] > phaseEnergy[bestBin] {
			bestBin = i
		}
	}
	prevBin := phaseEnergy[(bestBin+phaseBins-1)%phaseBins]
	curBin := phaseEnergy[bestBin]
	nextBin := phaseEnergy[(bestBin+1)%phaseBins]
	refinedBin := float64(bestBin)
	if denom := prevBin - 2*curBin + nextBin; math.Abs(denom) > 1e-12 {
		if delta := 0.5 * (prevBin - nextBin) / denom; delta > -0.5 && delta < 0.5 {
			refinedBin += delta
			if refinedBin < 0 {
				refinedBin += phaseBins
			} else if refinedBin >= phaseBins {
				refinedBin -= phaseBins
			}
		}
	}
	offsetFrames := (refinedBin / float64(phaseBins)) * periodFrames
	beatOffset := time.Duration(offsetFrames / onsetRate * float64(time.Second))

	return bpm, beatOffset
}

// Krumhansl-Schmuckler major & minor pitch-class profiles (C=0 .. B=11).
var (
	majorProfile = [12]float64{6.35, 2.23, 3.48, 2.33, 4.38, 4.09, 2.52, 5.19, 2.39, 3.66, 2.29, 2.88}
	minorProfile = [12]float64{6.33, 2.68, 3.52, 5.38, 2.60, 3.53, 2.54, 4.75, 3.98, 2.69, 3.34, 3.17}
	// Camelot mappings indexed by pitch class (C=0, C#=1, ..., B=11).
	camelotMajor = [12]string{"8B", "3B", "10B", "5B", "12B", "7B", "2B", "9B", "4B", "11B", "6B", "1B"}
	camelotMinor = [12]string{"5A", "12A", "7A", "2A", "9A", "4A", "11A", "6A", "1A", "8A", "3A", "10A"}
)

func detectCamelotKey(chroma [12]float64) string {
	var total float64
	for _, v := range chroma {
		total += v
	}
	if total <= 1e-12 {
		return "8A"
	}

	bestCorr := -math.MaxFloat64
	bestKey := "8A"
	for root := 0; root < 12; root++ {
		maj := pearsonRotated(chroma, majorProfile, root)
		if maj > bestCorr {
			bestCorr = maj
			bestKey = camelotMajor[root]
		}
		min := pearsonRotated(chroma, minorProfile, root)
		if min > bestCorr {
			bestCorr = min
			bestKey = camelotMinor[root]
		}
	}
	return bestKey
}

func pearsonRotated(chroma [12]float64, profile [12]float64, root int) float64 {
	var meanC, meanP float64
	for i := 0; i < 12; i++ {
		meanC += chroma[i]
		meanP += profile[i]
	}
	meanC /= 12.0
	meanP /= 12.0

	var num, denC, denP float64
	for i := 0; i < 12; i++ {
		dc := chroma[(i+root)%12] - meanC
		dp := profile[i] - meanP
		num += dc * dp
		denC += dc * dc
		denP += dp * dp
	}
	den := math.Sqrt(denC * denP)
	if den <= 1e-12 {
		return 0
	}
	return num / den
}

func (a *Analyzer) analyzeEnergyAndStructure(
	buf *Buffer,
	sampleRate float64,
	bpm float64,
	beatOffset time.Duration,
) (
	energyCurve []float64,
	segments []dj.AudioSegment,
	cueIn time.Duration,
	cueOut time.Duration,
	peakRMS float64,
	avgEnergy float64,
	loudnessDB float64,
) {
	totalFrames := buf.NumFrames()
	totalDur := time.Duration(float64(totalFrames) / sampleRate * float64(time.Second))
	winSamples := int(math.Round(sampleRate)) // 1-second analysis windows
	if winSamples < 1 {
		winSamples = DefaultSampleRate
	}
	numWins := (totalFrames + winSamples - 1) / winSamples
	if numWins == 0 {
		return nil, nil, 0, totalDur, 0, 0, -60.0
	}

	rmsVals := make([]float64, numWins)
	for w := 0; w < numWins; w++ {
		start := w * winSamples
		end := start + winSamples
		if end > totalFrames {
			end = totalFrames
		}
		var sumSq float64
		for i := start; i < end; i++ {
			v := monoAt(buf, i)
			sumSq += v * v
		}
		rmsVals[w] = math.Sqrt(sumSq / float64(end-start))
	}

	// Use 95th percentile RMS as reference peak so single transients do not crush the curve.
	sorted := make([]float64, len(rmsVals))
	copy(sorted, rmsVals)
	sort.Float64s(sorted)
	p95Idx := int(math.Floor(0.95 * float64(len(sorted)-1)))
	peakRMS = sorted[p95Idx]
	if peakRMS < 1e-6 {
		peakRMS = sorted[len(sorted)-1]
	}
	if peakRMS < 1e-6 {
		peakRMS = 1.0
	}

	// Gated integrated perceptual loudness across active body windows (>= 30% of peakRMS)
	// so long quiet intros/outros do not skew auto-gain loudness matching.
	var gatedSqSum float64
	var gatedCount int
	gateThresh := peakRMS * 0.30
	for _, r := range rmsVals {
		if r >= gateThresh && r > 1e-5 {
			gatedSqSum += r * r
			gatedCount++
		}
	}
	loudnessDB = -14.0
	if gatedCount > 0 {
		gatedRMS := math.Sqrt(gatedSqSum / float64(gatedCount))
		if gatedRMS > 1e-5 {
			loudnessDB = math.Round(20.0*math.Log10(gatedRMS)*100) / 100
		}
	}

	rawCurve := make([]float64, numWins)
	var sumNorm float64
	for i, r := range rmsVals {
		norm := r / peakRMS
		if norm > 1.0 {
			norm = 1.0
		}
		rawCurve[i] = math.Round(norm*1000) / 1000
		sumNorm += norm
	}
	avgEnergy = math.Round((sumNorm/float64(numWins))*1000) / 1000

	thresh := a.HighEnergyThreshold
	if thresh <= 0 {
		thresh = highEnergyFrac
	}

	// Compute a 3-second rolling energy average so isolated 1-second swells in an ambient
	// intro or quiet outro do not trigger OptimalCueIn or delay OptimalCueOut prematurely.
	sustained := make([]float64, numWins)
	for i := 0; i < numWins; i++ {
		lo := i - 1
		if lo < 0 {
			lo = 0
		}
		hi := i + 1
		if hi >= numWins {
			hi = numWins - 1
		}
		var sum float64
		for j := lo; j <= hi; j++ {
			sum += rawCurve[j]
		}
		sustained[i] = sum / float64(hi-lo+1)
	}

	// Locate first and last sustained high-energy window indices.
	firstPeakIdx := -1
	lastPeakIdx := -1
	for i := 0; i < numWins; i++ {
		if rawCurve[i] >= thresh && sustained[i] >= thresh*0.92 {
			if firstPeakIdx == -1 {
				firstPeakIdx = i
			}
			lastPeakIdx = i
		}
	}
	if firstPeakIdx == -1 {
		for i, e := range rawCurve {
			if e >= thresh {
				if firstPeakIdx == -1 {
					firstPeakIdx = i
				}
				lastPeakIdx = i
			}
		}
	}
	if firstPeakIdx == -1 {
		firstPeakIdx = 0
		lastPeakIdx = numWins - 1
	}

	// Label every 1-second window and merge adjacent segments of the same structural type.
	labels := make([]string, numWins)
	for i, e := range rawCurve {
		switch {
		case e >= thresh:
			labels[i] = "peak"
		case i > lastPeakIdx:
			labels[i] = "outro"
		case e >= 0.40 || (i > 0 && i < firstPeakIdx && rawCurve[i] > rawCurve[i-1]+0.05):
			labels[i] = "build"
		default:
			labels[i] = "low_energy"
		}
	}

	for i := 0; i < numWins; {
		j := i + 1
		for j < numWins && labels[j] == labels[i] {
			j++
		}
		var rmsSum float64
		for k := i; k < j; k++ {
			rmsSum += rmsVals[k]
		}
		segRMS := rmsSum / float64(j-i)
		loudness := -60.0
		if segRMS > 1e-6 {
			loudness = 20.0 * math.Log10(segRMS)
		}
		start := time.Duration(i) * time.Second
		dur := time.Duration(j-i) * time.Second
		if start+dur > totalDur {
			dur = totalDur - start
		}
		segments = append(segments, dj.AudioSegment{
			Start:    start,
			Duration: dur,
			RMS:      math.Round(segRMS*10000) / 10000,
			Loudness: math.Round(loudness*10) / 10,
			Type:     labels[i],
		})
		i = j
	}

	beatDur := time.Duration(60.0 / math.Max(bpm, 60.0) * float64(time.Second))
	rawCueIn := time.Duration(firstPeakIdx) * time.Second
	cueIn = snapToBeat(rawCueIn, beatOffset, beatDur)
	if cueIn < 0 {
		cueIn = 0
	}

	// Cue-out targets the end of the last high-energy phrase before outro drop-off.
	rawCueOut := time.Duration(lastPeakIdx+1) * time.Second
	if rawCueOut > totalDur-2*time.Second && totalDur > 10*time.Second {
		rawCueOut = totalDur - 2*time.Second
	}
	cueOut = snapToBeat(rawCueOut, beatOffset, beatDur)
	if cueOut <= cueIn+4*time.Second {
		cueOut = totalDur - 4*time.Second
		if cueOut <= cueIn {
			cueIn = 0
			cueOut = totalDur
		}
	}

	energyCurve = downsampleCurve(rawCurve, 160)
	return energyCurve, segments, cueIn, cueOut, peakRMS, avgEnergy, loudnessDB
}

func downsampleCurve(curve []float64, maxBars int) []float64 {
	if len(curve) <= maxBars || maxBars <= 0 {
		return curve
	}
	out := make([]float64, maxBars)
	n := float64(len(curve))
	for i := 0; i < maxBars; i++ {
		lo := int(math.Floor(float64(i) * n / float64(maxBars)))
		hi := int(math.Ceil(float64(i+1) * n / float64(maxBars)))
		if hi > len(curve) {
			hi = len(curve)
		}
		if hi <= lo {
			hi = lo + 1
		}
		var sum float64
		for j := lo; j < hi; j++ {
			sum += curve[j]
		}
		out[i] = math.Round((sum/float64(hi-lo))*1000) / 1000
	}
	return out
}

func snapToBeat(ts, offset, beatDur time.Duration) time.Duration {
	if beatDur <= 0 {
		return ts
	}
	n := math.Round(float64(ts-offset) / float64(beatDur))
	if n < 0 {
		n = 0
	}
	return offset + time.Duration(n)*beatDur
}

func snapToBeatCeil(ts, offset, beatDur time.Duration) time.Duration {
	if beatDur <= 0 {
		return ts
	}
	n := math.Ceil(float64(ts-offset)/float64(beatDur) - 1e-6)
	if n < 0 {
		n = 0
	}
	return offset + time.Duration(n)*beatDur
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func percentile95(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	idx := int(math.Floor(0.95 * float64(len(cp)-1)))
	v := cp[idx]
	if v < 1e-9 {
		v = cp[len(cp)-1]
	}
	return v
}

func topFractionMean(vals []float64, frac float64, minCount int) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	k := int(math.Ceil(float64(len(cp)) * frac))
	if k < minCount {
		k = minCount
	}
	if k > len(cp) {
		k = len(cp)
	}
	var sum float64
	for i := len(cp) - k; i < len(cp); i++ {
		sum += cp[i]
	}
	return sum / float64(k)
}

func localMax3(s []float64, idx int) float64 {
	if idx < 0 || idx >= len(s) {
		return 0
	}
	best := s[idx]
	if idx > 0 && s[idx-1] > best {
		best = s[idx-1]
	}
	if idx+1 < len(s) && s[idx+1] > best {
		best = s[idx+1]
	}
	return best
}

type elementAnalysisResult struct {
	beatCurve   []float64
	rhythmCurve []float64
	vocalCurve  []float64
	melodyCurve []float64
	beatCueIn   time.Duration
	beatCueOut  time.Duration
	rhythmCueIn time.Duration
	melodyCueIn time.Duration
	hasBeat     bool
}

// analyzeBeatAndMelodyStructure builds normalized per-second Beat (kick/sub), Rhythm (percussive
// groove: kicks/snares/hi-hats), Vocal (sustained tonal formant leads), and Melody presence curves
// using drift-proof local beat-period repeating correlation and local 8-bin phase folding.
func (a *Analyzer) analyzeBeatAndMelodyStructure(
	buf *Buffer,
	sampleRate float64,
	feat spectralFeatures,
	bpm float64,
	beatOffset time.Duration,
	peakRMS float64,
	fallbackCueIn time.Duration,
	fallbackCueOut time.Duration,
) elementAnalysisResult {
	res := elementAnalysisResult{
		beatCueIn:   fallbackCueIn,
		beatCueOut:  fallbackCueOut,
		rhythmCueIn: fallbackCueIn,
		melodyCueIn: fallbackCueIn,
	}

	totalFrames := buf.NumFrames()
	totalDur := time.Duration(float64(totalFrames) / sampleRate * float64(time.Second))
	winSamples := int(math.Round(sampleRate))
	if winSamples < 1 {
		winSamples = DefaultSampleRate
	}
	numWins := (totalFrames + winSamples - 1) / winSamples
	nFrames := len(feat.kickOnset)
	if numWins == 0 || nFrames < 8 {
		return res
	}

	onsetRate := sampleRate / float64(hopSize)
	beatSec := 60.0 / math.Max(bpm, 60.0)
	beatDur := time.Duration(beatSec * float64(time.Second))
	periodFrames := beatSec * onsetRate
	lagHalf := int(math.Round(periodFrames * 0.5))
	lag1 := int(math.Round(periodFrames))
	lag2 := int(math.Round(periodFrames * 2.0))
	if lagHalf < 2 {
		lagHalf = 2
	}
	if lag1 < 4 {
		lag1 = 4
	}
	if lag2 < 8 {
		lag2 = 8
	}

	// 1. Light 3-point Gaussian smoothing of kick onset and upper percussive groove (snares + hi-hats).
	smoothKick := make([]float64, nFrames)
	smoothGroove := make([]float64, nFrames)
	p95KickF := math.Max(percentile95(feat.kickOnset), 1e-6)
	p95MidPercF := math.Max(percentile95(feat.midPercOnset), 1e-6)
	p95HatF := math.Max(percentile95(feat.hatOnset), 1e-6)

	rawGroove := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		kN := feat.kickOnset[i] / p95KickF
		mN := 0
		if i < len(feat.midPercOnset) {
			mN = 1
		}
		var midV, hatV float64
		if mN == 1 {
			midV = feat.midPercOnset[i] / p95MidPercF
		}
		if i < len(feat.hatOnset) {
			hatV = feat.hatOnset[i] / p95HatF
		}
		rawGroove[i] = 0.45*kN + 0.30*midV + 0.35*hatV
	}

	for i := 0; i < nFrames; i++ {
		prevK, nextK := feat.kickOnset[i], feat.kickOnset[i]
		prevG, nextG := rawGroove[i], rawGroove[i]
		if i > 0 {
			prevK = feat.kickOnset[i-1]
			prevG = rawGroove[i-1]
		}
		if i+1 < nFrames {
			nextK = feat.kickOnset[i+1]
			nextG = rawGroove[i+1]
		}
		smoothKick[i] = 0.25*prevK + 0.50*feat.kickOnset[i] + 0.25*nextK
		smoothGroove[i] = 0.25*prevG + 0.50*rawGroove[i] + 0.25*nextG
	}

	// 2. Repeating-beat impulse envelope for kick (1x / 2x beat) and rhythmic groove (0.5x / 1x / 2x beat).
	repFwd := make([]float64, nFrames)
	repBwd := make([]float64, nFrames)
	repKick := make([]float64, nFrames)
	repGroove := make([]float64, nFrames)
	for f := 0; f < nFrames; f++ {
		if sk := smoothKick[f]; sk > 0 {
			var fwd, bwd float64
			if f+lag1 < nFrames {
				if v := math.Sqrt(sk * localMax3(smoothKick, f+lag1)); v > fwd {
					fwd = v
				}
			}
			if f+lag2 < nFrames {
				if v := 0.85 * math.Sqrt(sk*localMax3(smoothKick, f+lag2)); v > fwd {
					fwd = v
				}
			}
			if f-lag1 >= 0 {
				if v := math.Sqrt(sk * localMax3(smoothKick, f-lag1)); v > bwd {
					bwd = v
				}
			}
			if f-lag2 >= 0 {
				if v := 0.85 * math.Sqrt(sk*localMax3(smoothKick, f-lag2)); v > bwd {
					bwd = v
				}
			}
			repFwd[f] = fwd
			repBwd[f] = bwd
			if fwd >= bwd {
				repKick[f] = fwd
			} else {
				repKick[f] = bwd
			}
		}

		if sg := smoothGroove[f]; sg > 0 {
			var gBest float64
			if f+lag1 < nFrames {
				if v := math.Sqrt(sg * localMax3(smoothGroove, f+lag1)); v > gBest {
					gBest = v
				}
			}
			if f-lag1 >= 0 {
				if v := math.Sqrt(sg * localMax3(smoothGroove, f-lag1)); v > gBest {
					gBest = v
				}
			}
			if f+lagHalf < nFrames {
				if v := 0.82 * math.Sqrt(sg*localMax3(smoothGroove, f+lagHalf)); v > gBest {
					gBest = v
				}
			}
			repGroove[f] = gBest
		}
	}

	// 3. Per-second local 8-bin phase folding over a 2-second window centered at each second.
	const phaseBins = 8
	winRepPeak := make([]float64, numWins)
	winRepFloor := make([]float64, numWins)
	winBeatPulse := make([]float64, numWins)
	winGroovePulse := make([]float64, numWins)
	winLow := make([]float64, numWins)
	winVocal := make([]float64, numWins)
	winVocalTonal := make([]float64, numWins)

	var binSums [phaseBins]float64
	var gBinSums [phaseBins]float64
	var binCounts [phaseBins]int
	var binMeans [phaseBins]float64
	var gBinMeans [phaseBins]float64
	var sortedBins [phaseBins]float64
	var gSortedBins [phaseBins]float64

	for w := 0; w < numWins; w++ {
		fStart := int(math.Floor(float64(w) * onsetRate))
		fEnd := int(math.Floor(float64(w+1) * onsetRate))
		if fStart < 0 {
			fStart = 0
		}
		if fEnd > nFrames {
			fEnd = nFrames
		}
		if fEnd > fStart {
			var lowSum, vocalSum, tonalSum float64
			for f := fStart; f < fEnd; f++ {
				lowSum += feat.lowEnergy[f]
				vocalSum += feat.vocalEnergy[f]
				if f < len(feat.vocalTonalEnergy) {
					tonalSum += feat.vocalTonalEnergy[f]
				}
			}
			cnt := float64(fEnd - fStart)
			winLow[w] = lowSum / cnt
			winVocal[w] = vocalSum / cnt
			winVocalTonal[w] = tonalSum / cnt
		}

		locStart := int(math.Floor((float64(w) - 0.5) * onsetRate))
		locEnd := int(math.Ceil((float64(w) + 1.5) * onsetRate))
		if locStart < 0 {
			locStart = 0
		}
		if locEnd > nFrames {
			locEnd = nFrames
		}
		if locEnd <= locStart {
			continue
		}

		for b := 0; b < phaseBins; b++ {
			binSums[b] = 0
			gBinSums[b] = 0
			binCounts[b] = 0
		}
		for f := locStart; f < locEnd; f++ {
			ph := math.Mod(float64(f-locStart), periodFrames) / periodFrames
			b := int(math.Floor(ph * phaseBins))
			if b < 0 {
				b = 0
			} else if b >= phaseBins {
				b = phaseBins - 1
			}
			binSums[b] += repKick[f]
			gBinSums[b] += repGroove[f]
			binCounts[b]++
		}
		for b := 0; b < phaseBins; b++ {
			if binCounts[b] > 0 {
				inv := 1.0 / float64(binCounts[b])
				binMeans[b] = binSums[b] * inv
				gBinMeans[b] = gBinSums[b] * inv
			} else {
				binMeans[b] = 0
				gBinMeans[b] = 0
			}
			sortedBins[b] = binMeans[b]
			gSortedBins[b] = gBinMeans[b]
		}
		sort.Float64s(sortedBins[:])
		sort.Float64s(gSortedBins[:])
		floorVal := 0.5 * (sortedBins[phaseBins/2-1] + sortedBins[phaseBins/2])
		gFloorVal := 0.5 * (gSortedBins[phaseBins/2-1] + gSortedBins[phaseBins/2])

		bestPeak := 0.0
		bestGPeak := 0.0
		for b := 0; b < phaseBins; b++ {
			left := binMeans[(b+phaseBins-1)%phaseBins]
			right := binMeans[(b+1)%phaseBins]
			adj := math.Max(left, right)
			if v := 0.65*binMeans[b] + 0.35*adj; v > bestPeak {
				bestPeak = v
			}

			gLeft := gBinMeans[(b+phaseBins-1)%phaseBins]
			gRight := gBinMeans[(b+1)%phaseBins]
			gAdj := math.Max(gLeft, gRight)
			if gv := 0.65*gBinMeans[b] + 0.35*gAdj; gv > bestGPeak {
				bestGPeak = gv
			}
		}

		winRepPeak[w] = bestPeak
		winRepFloor[w] = floorVal
		if pulse := bestPeak - 1.35*floorVal; pulse > 0 {
			winBeatPulse[w] = pulse
		}
		if gPulse := bestGPeak - 1.15*gFloorVal; gPulse > 0 {
			winGroovePulse[w] = gPulse
		}
	}

	p95RepPeak := percentile95(winRepPeak)
	p95BeatPulse := percentile95(winBeatPulse)
	p95GroovePulse := percentile95(winGroovePulse)
	p95Low := percentile95(winLow)
	p95Vocal := percentile95(winVocal)
	p95VocalTonal := percentile95(winVocalTonal)

	melodyRaw := make([]float64, numWins)
	if p95Vocal > 1e-6 {
		for w := 0; w < numWins; w++ {
			melodyRaw[w] = math.Round(clamp01(winVocal[w]/p95Vocal)*1000) / 1000
		}
	}

	// Normalize VocalCurve against an energy-aware reference floor so purely percussive/drum-only tracks
	// keep low vocal scores instead of normalizing negligible background bleed up to 1.0.
	vocalRaw := make([]float64, numWins)
	vocalFloor := 0.022 * peakRMS * float64(fftSize)
	vocalRef := math.Max(p95VocalTonal, vocalFloor)
	if vocalRef > 1e-6 {
		for w := 0; w < numWins; w++ {
			vocalRaw[w] = math.Round(clamp01(winVocalTonal[w]/vocalRef)*1000) / 1000
		}
	}

	// Measure local phase contrast across the strongest rhythmic windows.
	var activePeakSum, activeFloorSum float64
	for w := 0; w < numWins; w++ {
		if winRepPeak[w] >= 0.45*p95RepPeak {
			activePeakSum += winRepPeak[w]
			activeFloorSum += winRepFloor[w]
		}
	}
	beatContrast := activePeakSum / (activeFloorSum + 1e-9)

	// Scale-invariant verification that the track contains genuine repeating percussive beats.
	lowShare := p95Low / (p95Low + p95Vocal + 1e-9)
	kickTransientScale := p95BeatPulse / (peakRMS*float64(fftSize) + 1e-9)
	trackHasRhythm := p95BeatPulse > 1e-3 && p95Low > 1e-3 && lowShare >= 0.03 && kickTransientScale >= 0.012 && beatContrast >= 1.85

	beatRaw := make([]float64, numWins)
	rhythmRaw := make([]float64, numWins)
	if trackHasRhythm {
		for w := 0; w < numWins; w++ {
			pulseNorm := clamp01(winBeatPulse[w] / p95BeatPulse)
			lowNorm := clamp01(winLow[w] / p95Low)
			v := clamp01(pulseNorm * (0.35 + 0.65*clamp01(lowNorm/0.25)))
			beatRaw[w] = math.Round(v*1000) / 1000

			var gNorm float64
			if p95GroovePulse > 1e-6 {
				gNorm = clamp01(winGroovePulse[w] / p95GroovePulse)
			}
			rv := math.Max(v, 0.85*gNorm)
			rhythmRaw[w] = math.Round(clamp01(rv)*1000) / 1000
		}
	}

	res.beatCurve = downsampleCurve(beatRaw, 160)
	res.rhythmCurve = downsampleCurve(rhythmRaw, 160)
	res.vocalCurve = downsampleCurve(vocalRaw, 160)
	res.melodyCurve = downsampleCurve(melodyRaw, 160)

	if !trackHasRhythm {
		return res
	}

	const beatActiveThresh = 0.28

	// Find first sustained beat window.
	firstBeatIdx := -1
	for i := 0; i < numWins; i++ {
		if beatRaw[i] < beatActiveThresh {
			continue
		}
		hi := i + 3
		if hi >= numWins {
			hi = numWins - 1
		}
		var sum float64
		for j := i; j <= hi; j++ {
			sum += beatRaw[j]
		}
		fwdAvg := sum / float64(hi-i+1)
		nextOK := i+1 >= numWins || beatRaw[i+1] >= beatActiveThresh*0.70
		if fwdAvg >= beatActiveThresh*0.90 && nextOK {
			firstBeatIdx = i
			break
		}
	}
	if firstBeatIdx == -1 {
		for i := 0; i < numWins; i++ {
			if beatRaw[i] >= beatActiveThresh {
				firstBeatIdx = i
				break
			}
		}
	}

	// Find last sustained beat window before beat drops out for outro.
	lastBeatIdx := -1
	if firstBeatIdx >= 0 {
		for i := numWins - 1; i >= firstBeatIdx; i-- {
			if beatRaw[i] < beatActiveThresh {
				continue
			}
			lo := i - 2
			if lo < firstBeatIdx {
				lo = firstBeatIdx
			}
			var sum float64
			for j := lo; j <= i; j++ {
				sum += beatRaw[j]
			}
			backAvg := sum / float64(i-lo+1)
			if backAvg >= beatActiveThresh*0.90 {
				lastBeatIdx = i
				break
			}
		}
		if lastBeatIdx == -1 {
			lastBeatIdx = firstBeatIdx
		}
	}

	if firstBeatIdx < 0 || lastBeatIdx <= firstBeatIdx {
		return res
	}

	res.hasBeat = true

	// Drift-proof sub-second refinement for BeatCueIn.
	p95RepFrame := percentile95(repKick)
	inLoF := int(math.Floor(math.Max(0, float64(firstBeatIdx)-1.0) * onsetRate))
	inHiF := int(math.Ceil(math.Min(totalDur.Seconds(), float64(firstBeatIdx)+1.5) * onsetRate))
	if inHiF > nFrames {
		inHiF = nFrames
	}
	beatCueIn := snapToBeatCeil(time.Duration(firstBeatIdx)*time.Second, beatOffset, beatDur)
	for f := inLoF; f < inHiF; f++ {
		if repFwd[f] >= 0.30*p95RepFrame {
			peakF := f
			limit := f + 5
			if limit > inHiF {
				limit = inHiF
			}
			for g := f + 1; g < limit; g++ {
				if repFwd[g] > repFwd[peakF] {
					peakF = g
				} else {
					break
				}
			}
			beatCueIn = time.Duration((float64(peakF) / onsetRate) * float64(time.Second))
			break
		}
	}
	if beatCueIn < 0 {
		beatCueIn = 0
	}
	res.beatCueIn = beatCueIn

	// Discover RhythmCueIn: if an energetic repeating hi-hat/percussion groove leads directly into BeatCueIn,
	// capture its entry point so party Groove Layer mixes can cue rhythmic percussion cleanly.
	rhythmCueIn := beatCueIn
	const rhythmActiveThresh = 0.36
	for i := 0; i < firstBeatIdx; i++ {
		if rhythmRaw[i] < rhythmActiveThresh {
			continue
		}
		hi := i + 3
		if hi >= numWins {
			hi = numWins - 1
		}
		var sum float64
		for j := i; j <= hi; j++ {
			sum += rhythmRaw[j]
		}
		if sum/float64(hi-i+1) >= rhythmActiveThresh*0.92 {
			cand := snapToBeatCeil(time.Duration(i)*time.Second, beatOffset, beatDur)
			if cand >= 0 && cand <= beatCueIn && beatCueIn-cand <= 16*time.Second {
				rhythmCueIn = cand
			}
			break
		}
	}
	res.rhythmCueIn = rhythmCueIn

	// Drift-proof sub-second refinement for BeatCueOut.
	outLoF := int(math.Floor(math.Max(beatCueIn.Seconds(), float64(lastBeatIdx)-1.0) * onsetRate))
	outHiF := int(math.Ceil(math.Min(totalDur.Seconds(), float64(lastBeatIdx)+1.5) * onsetRate))
	if outHiF > nFrames {
		outHiF = nFrames
	}
	rawBeatOut := time.Duration(lastBeatIdx+1) * time.Second
	lastKickF := -1
	for f := outHiF - 1; f >= outLoF; f-- {
		if repBwd[f] >= 0.25*p95RepFrame {
			lastKickF = f
			break
		}
	}
	if lastKickF >= 0 {
		rawBeatOut = time.Duration((float64(lastKickF)/onsetRate)*float64(time.Second)) + beatDur
	}
	if rawBeatOut > totalDur-2*time.Second && totalDur > 10*time.Second {
		rawBeatOut = totalDur - 2*time.Second
	}
	beatCueOut := rawBeatOut
	if beatCueOut <= beatCueIn+4*time.Second {
		beatCueOut = fallbackCueOut
		if beatCueOut <= beatCueIn+2*time.Second {
			beatCueOut = totalDur
		}
	}
	res.beatCueOut = beatCueOut

	// Discover MelodyCueIn: earliest continuous vocal/melodic section leading directly into BeatCueIn.
	melodyCueIn := beatCueIn
	if firstBeatIdx > 0 {
		melStart := firstBeatIdx
		quietGap := 0
		for i := firstBeatIdx - 1; i >= 0; i-- {
			if melodyRaw[i] >= 0.15 || vocalRaw[i] >= 0.15 {
				melStart = i
				quietGap = 0
			} else {
				quietGap++
				if quietGap > 2 {
					break
				}
			}
		}
		if melStart < firstBeatIdx {
			cand := time.Duration(melStart) * time.Second
			if cand < 0 {
				cand = 0
			}
			if cand <= beatCueIn {
				melodyCueIn = cand
			}
		}
	}
	res.melodyCueIn = melodyCueIn

	return res
}

// trackBeatGrid runs an Ellis-style dynamic programming beat tracker over the combined kick & percussive
// onset envelope, producing sample-accurate beat timestamps that follow real drum attacks and absorb
// tempo drift across multi-minute songs.
func trackBeatGrid(feat spectralFeatures, sampleRate, bpm float64, beatOffset, totalDur time.Duration) []time.Duration {
	nFrames := len(feat.onset)
	if nFrames < 16 || bpm <= 0 || sampleRate <= 0 {
		return nil
	}
	onsetRate := sampleRate / float64(hopSize)
	period := (60.0 / bpm) * onsetRate
	if period < 4 {
		return nil
	}

	p95Kick := math.Max(percentile95(feat.kickOnset), 1e-6)
	p95Onset := math.Max(percentile95(feat.onset), 1e-6)
	p95Hat := 1.0
	if len(feat.hatOnset) > 0 {
		p95Hat = math.Max(percentile95(feat.hatOnset), 1e-6)
	}

	comb := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		var k, o, h float64
		if i < len(feat.kickOnset) {
			k = feat.kickOnset[i] / p95Kick
		}
		o = feat.onset[i] / p95Onset
		if i < len(feat.hatOnset) {
			h = feat.hatOnset[i] / p95Hat
		}
		comb[i] = 1.35*k + 0.65*o + 0.20*h
	}

	smooth := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		prev, next := comb[i], comb[i]
		if i > 0 {
			prev = comb[i-1]
		}
		if i+1 < nFrames {
			next = comb[i+1]
		}
		smooth[i] = 0.25*prev + 0.50*comb[i] + 0.25*next
	}

	p95Smooth := percentile95(smooth)
	if p95Smooth <= 1e-6 {
		// Pure tonal/ambient track without transients: synthesize uniform grid from beatOffset.
		beatDur := time.Duration((60.0 / bpm) * float64(time.Second))
		var grid []time.Duration
		for ts := beatOffset; ts < totalDur; ts += beatDur {
			if ts >= 0 {
				grid = append(grid, ts)
			}
		}
		return grid
	}

	dMin := int(math.Max(2, math.Floor(0.76*period)))
	dMax := int(math.Ceil(1.28 * period))
	if dMax <= dMin {
		dMax = dMin + 2
	}

	// Precompute log-period deviation penalties for d in [dMin .. dMax].
	alpha := 15.0 * p95Smooth
	penalties := make([]float64, dMax+1)
	for d := dMin; d <= dMax; d++ {
		lg := math.Log(float64(d) / period)
		penalties[d] = alpha * lg * lg
	}

	score := make([]float64, nFrames)
	prev := make([]int32, nFrames)
	initLimit := int(math.Min(float64(nFrames), math.Ceil(2.0*period)))
	offsetFrame := beatOffset.Seconds() * onsetRate

	for f := 0; f < nFrames; f++ {
		prev[f] = -1
		if f < initLimit {
			// Gentle phase prior near beatOffset at start of track.
			phDist := math.Mod(math.Abs(float64(f)-offsetFrame), period)
			if phDist > 0.5*period {
				phDist = period - phDist
			}
			score[f] = smooth[f] - 0.15*p95Smooth*(phDist/period)
		} else {
			score[f] = -1e18
		}

		lo := f - dMax
		if lo < 0 {
			lo = 0
		}
		hi := f - dMin
		if hi < lo {
			continue
		}
		bestP := int32(-1)
		bestS := score[f]
		for p := lo; p <= hi; p++ {
			cand := score[p] - penalties[f-p] + smooth[f]
			if cand > bestS {
				bestS = cand
				bestP = int32(p)
			}
		}
		if bestP >= 0 {
			score[f] = bestS
			prev[f] = bestP
		}
	}

	// Pick highest-scoring terminal beat within the final 1.6 beat periods.
	tailLo := nFrames - int(math.Ceil(1.6*period))
	if tailLo < 0 {
		tailLo = 0
	}
	bestEnd := tailLo
	for f := tailLo + 1; f < nFrames; f++ {
		if score[f] > score[bestEnd] {
			bestEnd = f
		}
	}

	var framesRev []int
	for cur := bestEnd; cur >= 0; {
		framesRev = append(framesRev, cur)
		p := int(prev[cur])
		if p < 0 || p >= cur {
			break
		}
		cur = p
	}
	if len(framesRev) < 2 {
		return nil
	}

	// Reverse into chronological order and apply 3-point parabolic onset refinement for sub-frame accuracy.
	tracked := make([]float64, len(framesRev))
	for i := 0; i < len(framesRev); i++ {
		f := framesRev[len(framesRev)-1-i]
		fRef := float64(f)
		if f > 0 && f+1 < nFrames && smooth[f] > 0 {
			y0, y1, y2 := smooth[f-1], smooth[f], smooth[f+1]
			if y1 >= y0 && y1 >= y2 {
				if denom := y0 - 2*y1 + y2; math.Abs(denom) > 1e-12 {
					if delta := 0.5 * (y0 - y2) / denom; delta > -0.5 && delta < 0.5 {
						fRef += delta
					}
				}
			}
		}
		tracked[i] = fRef
	}

	// Prepend any leading intro beats before tracked[0] and append trailing beats up to totalDur.
	var prefix []float64
	leadStep := period
	if len(tracked) >= 5 {
		leadStep = (tracked[4] - tracked[0]) / 4.0
		if leadStep < 0.8*period || leadStep > 1.25*period {
			leadStep = period
		}
	}
	for f := tracked[0] - leadStep; f >= 0; f -= leadStep {
		prefix = append(prefix, f)
	}

	totalMaxFrame := totalDur.Seconds() * onsetRate
	tailStep := period
	if n := len(tracked); n >= 5 {
		tailStep = (tracked[n-1] - tracked[n-5]) / 4.0
		if tailStep < 0.8*period || tailStep > 1.25*period {
			tailStep = period
		}
	}

	allFrames := make([]float64, 0, len(prefix)+len(tracked)+4)
	for i := len(prefix) - 1; i >= 0; i-- {
		allFrames = append(allFrames, prefix[i])
	}
	allFrames = append(allFrames, tracked...)
	for f := tracked[len(tracked)-1] + tailStep; f < totalMaxFrame; f += tailStep {
		allFrames = append(allFrames, f)
	}

	grid := make([]time.Duration, len(allFrames))
	for i, f := range allFrames {
		grid[i] = time.Duration((f / onsetRate) * float64(time.Second))
	}
	return grid
}

// detectBarDownbeat identifies which of the 4 beat phases (0..3) in BeatGrid corresponds to Beat 1
// ("The One") of 4/4 musical bars by combining harmonic chord-change flux, downbeat kick vs backbeat
// snare/clap (beats 2 & 4) accents, and structural drop entry alignment.
func detectBarDownbeat(
	beats []time.Duration,
	feat spectralFeatures,
	sampleRate float64,
	beatCueIn time.Duration,
	optimalCueIn time.Duration,
	hasBeat bool,
) (downbeatIdx int, barOffset time.Duration) {
	nBeats := len(beats)
	if nBeats < 4 || sampleRate <= 0 {
		if nBeats > 0 {
			return 0, beats[0]
		}
		return 0, 0
	}

	onsetRate := sampleRate / float64(hopSize)
	nFrames := len(feat.onset)

	kickScore := make([]float64, nBeats)
	backbeatScore := make([]float64, nBeats)
	chromaChange := make([]float64, nBeats)

	// Per-beat average 12-bin chroma vector for harmonic chord-change detection across beat boundaries.
	beatChroma := make([][12]float64, nBeats)
	nChunks := len(feat.chunkChroma)

	for b := 0; b < nBeats; b++ {
		centerF := int(math.Round(beats[b].Seconds() * onsetRate))
		lo := centerF - 2
		if lo < 0 {
			lo = 0
		}
		hi := centerF + 2
		if hi >= nFrames {
			hi = nFrames - 1
		}
		var maxK, maxMid, maxHat float64
		for f := lo; f <= hi; f++ {
			if f < len(feat.kickOnset) && feat.kickOnset[f] > maxK {
				maxK = feat.kickOnset[f]
			}
			if f < len(feat.midPercOnset) && feat.midPercOnset[f] > maxMid {
				maxMid = feat.midPercOnset[f]
			}
			if f < len(feat.hatOnset) && feat.hatOnset[f] > maxHat {
				maxHat = feat.hatOnset[f]
			}
		}
		kickScore[b] = maxK
		backbeatScore[b] = maxMid + 0.45*maxHat

		if nChunks > 0 {
			endTS := beats[b] + 500*time.Millisecond
			if b+1 < nBeats {
				endTS = beats[b+1]
			}
			c0 := int(math.Floor(beats[b].Seconds()*onsetRate)) / 4
			c1 := int(math.Ceil(endTS.Seconds()*onsetRate)) / 4
			if c0 < 0 {
				c0 = 0
			}
			if c1 > nChunks {
				c1 = nChunks
			}
			if c1 > c0 {
				var sum [12]float64
				var tot float64
				for c := c0; c < c1; c++ {
					for pc := 0; pc < 12; pc++ {
						v := float64(feat.chunkChroma[c][pc])
						sum[pc] += v
						tot += v
					}
				}
				if tot > 1e-9 {
					for pc := 0; pc < 12; pc++ {
						beatChroma[b][pc] = sum[pc] / tot
					}
				}
			}
		}
		if b > 0 {
			var l1 float64
			for pc := 0; pc < 12; pc++ {
				l1 += math.Abs(beatChroma[b][pc] - beatChroma[b-1][pc])
			}
			chromaChange[b] = l1
		}
	}

	p95K := math.Max(percentile95(kickScore), 1e-6)
	p95BB := math.Max(percentile95(backbeatScore), 1e-6)
	p95CC := math.Max(percentile95(chromaChange), 1e-6)

	var phaseScore [4]float64
	var phaseBars [4]int

	for p := 0; p < 4; p++ {
		for b := p; b+3 < nBeats; b += 4 {
			k1 := kickScore[b] / p95K
			k3 := kickScore[b+2] / p95K
			bb2 := backbeatScore[b+1] / p95BB
			bb4 := backbeatScore[b+3] / p95BB
			cc1 := chromaChange[b] / p95CC
			if k1 < 0.08 && bb2 < 0.08 && cc1 < 0.08 {
				continue
			}
			// Chord change on Beat 1 + strong kick on Beat 1 (& 3) + backbeat snare/clap on Beats 2 & 4.
			phaseScore[p] += 1.25*cc1 + 0.85*k1 + 0.35*k3 + 0.65*(bb2+bb4)
			phaseBars[p]++
		}
		if phaseBars[p] > 0 {
			phaseScore[p] /= float64(phaseBars[p])
		}
	}

	// Anchor tie-breaking strongly to the first sustained drum drop (BeatCueIn), which enters on Bar 1 Beat 1.
	anchorTS := optimalCueIn
	anchorWeight := 0.25
	if hasBeat && beatCueIn > 0 {
		anchorTS = beatCueIn
		anchorWeight = 0.55
	}
	if anchorTS > 0 {
		bestB := 0
		bestDiff := time.Duration(math.MaxInt64)
		for b := 0; b < nBeats; b++ {
			d := beats[b] - anchorTS
			if d < 0 {
				d = -d
			}
			if d < bestDiff {
				bestDiff = d
				bestB = b
			}
		}
		phaseScore[bestB%4] += anchorWeight
	}

	bestP := 0
	for p := 1; p < 4; p++ {
		if phaseScore[p] > phaseScore[bestP] {
			bestP = p
		}
	}
	return bestP, beats[bestP]
}

// TrackJob represents an asynchronous pre-fetch and DSP analysis job for the AnalysisWorker.
type TrackJob struct {
	Track  dj.PlaylistTrack
	Result chan AnalysisResult
}

// AnalysisResult carries the pre-fetched PCM buffer and computed TrackMetadata back to DJController.
type AnalysisResult struct {
	TrackID string
	Meta    dj.TrackMetadata
	Buffer  *Buffer
	Err     error
}

// AnalysisWorker runs in a background goroutine, pre-fetching raw PCM audio for
// upcoming tracks and running FFT BPM / RMS energy analysis without blocking playback.
type AnalysisWorker struct {
	source   TrackSource
	analyzer *Analyzer
	jobs     chan TrackJob
}

// NewAnalysisWorker builds a background worker backed by the given TrackSource and Analyzer.
func NewAnalysisWorker(source TrackSource, analyzer *Analyzer) *AnalysisWorker {
	if analyzer == nil {
		analyzer = NewAnalyzer()
	}
	return &AnalysisWorker{
		source:   source,
		analyzer: analyzer,
		jobs:     make(chan TrackJob, 8),
	}
}

// Jobs returns the send-only channel for enqueueing track analysis jobs.
func (w *AnalysisWorker) Jobs() chan<- TrackJob {
	return w.jobs
}

// Run processes queued TrackJobs until ctx is canceled.
func (w *AnalysisWorker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-w.jobs:
			if !ok {
				return
			}
			buf, err := w.source.FetchPCM(ctx, job.Track)
			res := AnalysisResult{
				TrackID: job.Track.ID,
				Buffer:  buf,
				Err:     err,
			}
			if err == nil && buf != nil {
				res.Meta = w.analyzer.Analyze(job.Track, buf)
			}
			select {
			case job.Result <- res:
			case <-ctx.Done():
				return
			}
		}
	}
}
