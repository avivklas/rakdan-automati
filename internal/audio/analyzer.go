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
	meta.BPM = math.Round(bpm*10) / 10
	meta.FirstBeatOffset = beatOffset
	meta.Key = detectCamelotKey(feat.chroma)

	curve, segments, cueIn, cueOut, peakRMS, avgEnergy := a.analyzeEnergyAndStructure(buf, sr, meta.BPM, beatOffset)
	meta.EnergyCurve = curve
	meta.Segments = segments
	meta.OptimalCueIn = cueIn
	meta.OptimalCueOut = cueOut
	meta.PeakRMS = peakRMS
	meta.AvgEnergy = avgEnergy

	beatCurve, melodyCurve, beatCueIn, beatCueOut, melodyCueIn, hasBeat := a.analyzeBeatAndMelodyStructure(
		buf, sr, feat, meta.BPM, beatOffset, peakRMS, cueIn, cueOut,
	)
	meta.BeatCurve = beatCurve
	meta.MelodyCurve = melodyCurve
	meta.BeatCueIn = beatCueIn
	meta.BeatCueOut = beatCueOut
	meta.MelodyCueIn = melodyCueIn
	meta.HasBeat = hasBeat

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
	onset       []float64
	kickOnset   []float64
	lowEnergy   []float64
	vocalEnergy []float64
	chroma      [12]float64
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
	lowEnergy := make([]float64, numFrames)
	vocalEnergy := make([]float64, numFrames)
	var chroma [12]float64

	binHz := sampleRate / float64(fftSize)
	minFluxBin := int(math.Max(1, math.Floor(40.0/binHz)))
	kickMaxBin := int(math.Min(float64(halfBins-1), math.Ceil(200.0/binHz)))
	subKickMaxBin := int(math.Min(float64(kickMaxBin), math.Ceil(160.0/binHz)))
	maxFluxBin := int(math.Min(float64(halfBins-1), math.Ceil(4500.0/binHz)))

	vocalMinBin := int(math.Max(float64(kickMaxBin+1), math.Floor(280.0/binHz)))
	vocalMaxBin := int(math.Min(float64(maxFluxBin), math.Ceil(3200.0/binHz)))

	minChromaBin := int(math.Max(1, math.Floor(65.0/binHz)))
	maxChromaBin := int(math.Min(float64(halfBins-1), math.Ceil(2000.0/binHz)))

	for f := 0; f < numFrames; f++ {
		start := f * hopSize
		for i := 0; i < fftSize; i++ {
			fftBuf[i] = complex(monoAt(buf, start+i)*window[i], 0)
		}
		FFT(fftBuf)

		var frameFlux, frameKickFlux, lowSq, vocalSq float64
		for k := minFluxBin; k <= maxFluxBin; k++ {
			re := real(fftBuf[k])
			im := imag(fftBuf[k])
			mag := math.Sqrt(re*re + im*im)
			if f > 0 {
				diff := mag - prevMag[k]
				if diff > 0 {
					weight := 1.0
					if k <= kickMaxBin {
						weight = 1.6 // Emphasize kick/bass transients
					}
					if k <= subKickMaxBin {
						frameKickFlux += diff
					}
					frameFlux += diff * weight
				}
			}
			prevMag[k] = mag

			if k <= subKickMaxBin {
				lowSq += mag * mag
			} else if k >= vocalMinBin && k <= vocalMaxBin {
				vocalSq += mag * mag
			}

			// Accumulate chromagram every 4th frame for efficiency.
			if f%4 == 0 && k >= minChromaBin && k <= maxChromaBin {
				freq := float64(k) * binHz
				midi := 69.0 + 12.0*math.Log2(freq/440.0)
				pc := int(math.Round(midi)) % 12
				if pc < 0 {
					pc += 12
				}
				chroma[pc] += mag * mag
			}
		}
		flux[f] = frameFlux
		kickFlux[f] = frameKickFlux
		lowEnergy[f] = math.Sqrt(lowSq)
		vocalEnergy[f] = math.Sqrt(vocalSq)
	}

	return spectralFeatures{
		onset:       adaptiveRectify(flux, 6),
		kickOnset:   adaptiveRectify(kickFlux, 6),
		lowEnergy:   lowEnergy,
		vocalEnergy: vocalEnergy,
		chroma:      chroma,
	}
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

	// Evaluate candidate BPMs directly at 0.25 BPM steps using exact fractional-lag harmonics.
	const stepBPM = 0.25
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

	// Parabolic interpolation around bestIdx for sub-0.1 BPM precision.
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

	// Estimate downbeat phase offset by folding onset energy modulo the beat period.
	periodFrames := 60.0 * onsetRate / bpm
	const phaseBins = 32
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
	offsetFrames := (float64(bestBin) / float64(phaseBins)) * periodFrames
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
) {
	totalFrames := buf.NumFrames()
	totalDur := time.Duration(float64(totalFrames) / sampleRate * float64(time.Second))
	winSamples := int(math.Round(sampleRate)) // 1-second analysis windows
	if winSamples < 1 {
		winSamples = DefaultSampleRate
	}
	numWins := (totalFrames + winSamples - 1) / winSamples
	if numWins == 0 {
		return nil, nil, 0, totalDur, 0, 0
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
	return energyCurve, segments, cueIn, cueOut, peakRMS, avgEnergy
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

// analyzeBeatAndMelodyStructure builds normalized per-second rhythmic beat presence and vocal/melody
// presence curves using drift-proof local beat-period repeating-kick correlation and local 8-bin
// phase folding. This strictly distinguishes repeating drum beats from loud beatless waves, vocal
// intros, ambient pads, and single chord hits — even across 4+ minute songs with slight BPM drift.
func (a *Analyzer) analyzeBeatAndMelodyStructure(
	buf *Buffer,
	sampleRate float64,
	feat spectralFeatures,
	bpm float64,
	beatOffset time.Duration,
	peakRMS float64,
	fallbackCueIn time.Duration,
	fallbackCueOut time.Duration,
) (
	beatCurve []float64,
	melodyCurve []float64,
	beatCueIn time.Duration,
	beatCueOut time.Duration,
	melodyCueIn time.Duration,
	hasBeat bool,
) {
	totalFrames := buf.NumFrames()
	totalDur := time.Duration(float64(totalFrames) / sampleRate * float64(time.Second))
	winSamples := int(math.Round(sampleRate))
	if winSamples < 1 {
		winSamples = DefaultSampleRate
	}
	numWins := (totalFrames + winSamples - 1) / winSamples
	nFrames := len(feat.kickOnset)
	if numWins == 0 || nFrames < 8 {
		return nil, nil, fallbackCueIn, fallbackCueOut, fallbackCueIn, false
	}

	onsetRate := sampleRate / float64(hopSize)
	beatSec := 60.0 / math.Max(bpm, 60.0)
	beatDur := time.Duration(beatSec * float64(time.Second))
	periodFrames := beatSec * onsetRate
	lag1 := int(math.Round(periodFrames))
	lag2 := int(math.Round(periodFrames * 2.0))
	if lag1 < 4 {
		lag1 = 4
	}
	if lag2 < 8 {
		lag2 = 8
	}

	// 1. Light 3-point Gaussian smoothing of 40-160 Hz kick onset to absorb ±1 frame drum swing.
	smoothKick := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		prev, next := feat.kickOnset[i], feat.kickOnset[i]
		if i > 0 {
			prev = feat.kickOnset[i-1]
		}
		if i+1 < nFrames {
			next = feat.kickOnset[i+1]
		}
		smoothKick[i] = 0.25*prev + 0.50*feat.kickOnset[i] + 0.25*next
	}

	// 2. Repeating-beat impulse envelope: a genuine kick drum MUST repeat 1 beat away (4-on-the-floor)
	// or 2 beats away (half-time / hip-hop / rock kick on 1 & 3). A single loud wave, vocal swell,
	// or chord hit has zero repeating impulse at ±lag1/±lag2 and collapses to 0.
	repFwd := make([]float64, nFrames)
	repBwd := make([]float64, nFrames)
	repKick := make([]float64, nFrames)
	for f := 0; f < nFrames; f++ {
		sk := smoothKick[f]
		if sk <= 0 {
			continue
		}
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

	// 3. Per-second local 8-bin phase folding over a 2-second window centered at each second.
	// Local folding eliminates cumulative BPM phase drift over 3-10 minute tracks while cancelling
	// uniform non-percussive vibrato/rumble via peak-minus-median-floor contrast.
	const phaseBins = 8
	winRepPeak := make([]float64, numWins)
	winRepFloor := make([]float64, numWins)
	winBeatPulse := make([]float64, numWins)
	winLow := make([]float64, numWins)
	winVocal := make([]float64, numWins)

	var binSums [phaseBins]float64
	var binCounts [phaseBins]int
	var binMeans [phaseBins]float64
	var sortedBins [phaseBins]float64

	for w := 0; w < numWins; w++ {
		// Exact 1-second window for low & vocal energy.
		fStart := int(math.Floor(float64(w) * onsetRate))
		fEnd := int(math.Floor(float64(w+1) * onsetRate))
		if fStart < 0 {
			fStart = 0
		}
		if fEnd > nFrames {
			fEnd = nFrames
		}
		if fEnd > fStart {
			var lowSum, vocalSum float64
			for f := fStart; f < fEnd; f++ {
				lowSum += feat.lowEnergy[f]
				vocalSum += feat.vocalEnergy[f]
			}
			cnt := float64(fEnd - fStart)
			winLow[w] = lowSum / cnt
			winVocal[w] = vocalSum / cnt
		}

		// Local 2-second window [w-0.5s .. w+1.5s] (~4 beats) for drift-free phase folding.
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
			binCounts[b]++
		}
		for b := 0; b < phaseBins; b++ {
			if binCounts[b] > 0 {
				binMeans[b] = binSums[b] / float64(binCounts[b])
			} else {
				binMeans[b] = 0
			}
			sortedBins[b] = binMeans[b]
		}
		sort.Float64s(sortedBins[:])
		floorVal := 0.5 * (sortedBins[phaseBins/2-1] + sortedBins[phaseBins/2])

		bestPeak := 0.0
		for b := 0; b < phaseBins; b++ {
			left := binMeans[(b+phaseBins-1)%phaseBins]
			right := binMeans[(b+1)%phaseBins]
			adj := left
			if right > adj {
				adj = right
			}
			v := 0.65*binMeans[b] + 0.35*adj
			if v > bestPeak {
				bestPeak = v
			}
		}

		winRepPeak[w] = bestPeak
		winRepFloor[w] = floorVal
		if pulse := bestPeak - 1.35*floorVal; pulse > 0 {
			winBeatPulse[w] = pulse
		}
	}

	p95RepPeak := percentile95(winRepPeak)
	p95BeatPulse := percentile95(winBeatPulse)
	p95Low := percentile95(winLow)
	p95Vocal := percentile95(winVocal)

	melodyRaw := make([]float64, numWins)
	if p95Vocal > 1e-6 {
		for w := 0; w < numWins; w++ {
			melodyRaw[w] = math.Round(clamp01(winVocal[w]/p95Vocal)*1000) / 1000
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
	if trackHasRhythm {
		for w := 0; w < numWins; w++ {
			pulseNorm := clamp01(winBeatPulse[w] / p95BeatPulse)
			lowNorm := clamp01(winLow[w] / p95Low)
			v := clamp01(pulseNorm * (0.35 + 0.65*clamp01(lowNorm/0.25)))
			beatRaw[w] = math.Round(v*1000) / 1000
		}
	}

	beatCurve = downsampleCurve(beatRaw, 160)
	melodyCurve = downsampleCurve(melodyRaw, 160)

	if !trackHasRhythm {
		return beatCurve, melodyCurve, fallbackCueIn, fallbackCueOut, fallbackCueIn, false
	}

	const beatActiveThresh = 0.28

	// Find first sustained beat window (checking forward lookahead so a brief fill inside a
	// beatless intro never tricks keep-the-beat into cueing before the groove locks).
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
		return beatCurve, melodyCurve, fallbackCueIn, fallbackCueOut, fallbackCueIn, false
	}

	hasBeat = true

	// Drift-proof sub-second refinement for BeatCueIn: find exact first repeating kick frame
	// near firstBeatIdx using repFwd (so we land directly on the first real beat, never before it).
	p95RepFrame := percentile95(repKick)
	inLoF := int(math.Floor(math.Max(0, float64(firstBeatIdx)-1.0) * onsetRate))
	inHiF := int(math.Ceil(math.Min(totalDur.Seconds(), float64(firstBeatIdx)+1.5) * onsetRate))
	if inHiF > nFrames {
		inHiF = nFrames
	}
	beatCueIn = snapToBeatCeil(time.Duration(firstBeatIdx)*time.Second, beatOffset, beatDur)
	for f := inLoF; f < inHiF; f++ {
		if repFwd[f] >= 0.30*p95RepFrame {
			// Walk forward a few frames while rising to lock onto the exact kick peak attack.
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

	// Drift-proof sub-second refinement for BeatCueOut: find last repeating kick frame near lastBeatIdx.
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
	beatCueOut = rawBeatOut
	if beatCueOut <= beatCueIn+4*time.Second {
		beatCueOut = fallbackCueOut
		if beatCueOut <= beatCueIn+2*time.Second {
			beatCueOut = totalDur
		}
	}

	// Discover MelodyCueIn: earliest continuous vocal/melodic section leading directly into BeatCueIn
	// (used by the Mashup strategy to overlay incoming vocals/melody onto outgoing track's beat).
	melodyCueIn = beatCueIn
	if firstBeatIdx > 0 {
		melStart := firstBeatIdx
		quietGap := 0
		for i := firstBeatIdx - 1; i >= 0; i-- {
			if melodyRaw[i] >= 0.15 {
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

	return beatCurve, melodyCurve, beatCueIn, beatCueOut, melodyCueIn, hasBeat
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
