package dj

import (
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BuildMixPlan computes a beatmatched, high-energy transition plan using the conservative strategy.
func BuildMixPlan(outDeck DeckID, outgoing, incoming TrackMetadata) MixPlan {
	return BuildMixPlanWithStrategy(outDeck, outgoing, incoming, StrategyConservative)
}

type harmonicBeatCandidate struct {
	inBeats  int
	outBeats int
	penalty  float64 // Small preference for simpler ratios when pitch stretch is similar
}

var harmonicBeatCandidates = []harmonicBeatCandidate{
	{1, 1, 0.000}, // Standard 1:1 beatmatch
	{1, 2, 0.015}, // Half-time: 1 incoming beat = 2 outgoing beats (e.g. 150 -> 75 BPM)
	{2, 1, 0.015}, // Double-time: 2 incoming beats = 1 outgoing beat (e.g. 75 -> 150 BPM)
	{3, 4, 0.025}, // 3:4 metric modulation: 3 incoming bars = 4 outgoing bars (e.g. 128 -> 96 BPM)
	{4, 3, 0.025}, // 4:3 metric modulation: 4 incoming bars = 3 outgoing bars (e.g. 96 -> 128 BPM)
	{2, 3, 0.035}, // 2:3 triplet modulation: 2 incoming beats = 3 outgoing beats (e.g. 135 -> 90 BPM)
	{3, 2, 0.035}, // 3:2 hemiola modulation: 3 incoming beats = 2 outgoing beats (e.g. 90 -> 135 BPM)
}

// SelectHarmonicBeatRatio chooses the cleanest musical beat alignment ratio (inBeats : outBeats)
// between outgoing and incoming tempos so large BPM jumps never cause severe pitch/speed distortion.
// Within ±11% BPM difference, standard 1:1 beatmatching is always used.
func SelectHarmonicBeatRatio(outBPM, inBPM float64) (inBeats, outBeats int) {
	if outBPM <= 0 || inBPM <= 0 {
		return 1, 1
	}
	rawRatio := inBPM / outBPM
	if math.Abs(rawRatio-1.0) <= 0.11 {
		return 1, 1
	}

	bestIn, bestOut := 1, 1
	bestCost := math.MaxFloat64
	for _, c := range harmonicBeatCandidates {
		target := float64(c.inBeats) / float64(c.outBeats)
		cost := math.Abs(math.Log(rawRatio/target)) + c.penalty
		if cost < bestCost {
			bestCost = cost
			bestIn = c.inBeats
			bestOut = c.outBeats
		}
	}
	return bestIn, bestOut
}

const (
	// MaxTempoSlewPerSec caps fractional tempo/pitch change (|d(ln(ratio))/dt|) on percussive
	// or instrumental sections: 0.28%/sec (~4.8 cents/sec, ~0.34 BPM/sec at 120 BPM).
	MaxTempoSlewPerSec = 0.0028

	// MelodyTempoSlewPerSec tightens tempo/pitch slew whenever vocals or prominent melody are
	// audible: 0.16%/sec (~2.8 cents/sec, ~0.19 BPM/sec at 120 BPM), imperceptible to audience ears.
	MelodyTempoSlewPerSec = 0.0016

	// MaxPreRampLogShift caps solo pre-transition tempo glide to ~±5.5% (~±0.95 semitone)
	// so the outgoing track never sounds noticeably pitched before the mix begins.
	MaxPreRampLogShift = 0.055

	// PreRampPlanRatePerSec is the conservative average slew rate used to schedule pre-ramp start
	// ahead of TriggerTime so tempo alignment finishes smoothly before the transition fires.
	PreRampPlanRatePerSec = 0.0020
)

// PreRampTargetRatio computes the outgoing deck's pre-transition target tempo ratio ahead of a mix
// into inBPM under harmonic ratio (ratioIn : ratioOut). Large BPM gaps are capped to ±MaxPreRampLogShift
// so neither deck suffers noticeable pitch distortion while keeping the transition itself drift-free.
func PreRampTargetRatio(outBPM, inBPM float64, ratioIn, ratioOut int) float64 {
	if outBPM <= 0 || inBPM <= 0 {
		return 1.0
	}
	if ratioIn <= 0 || ratioOut <= 0 {
		ratioIn, ratioOut = 1, 1
	}
	beatRatio := float64(ratioIn) / float64(ratioOut)
	idealRatio := (inBPM / beatRatio) / outBPM
	if idealRatio <= 0 || math.IsNaN(idealRatio) || math.IsInf(idealRatio, 0) {
		return 1.0
	}
	logShift := math.Log(idealRatio)
	if logShift > MaxPreRampLogShift {
		logShift = MaxPreRampLogShift
	} else if logShift < -MaxPreRampLogShift {
		logShift = -MaxPreRampLogShift
	}
	return math.Exp(logShift)
}

// PreRampLeadDuration returns how long before TriggerTime the outgoing deck should begin its
// imperceptible tempo glide to reach PreRampTargetRatio smoothly ahead of the mix.
func PreRampLeadDuration(outBPM, inBPM float64, ratioIn, ratioOut int) time.Duration {
	target := PreRampTargetRatio(outBPM, inBPM, ratioIn, ratioOut)
	logDist := math.Abs(math.Log(target))
	if logDist < 1e-4 {
		return 0
	}
	sec := (logDist/PreRampPlanRatePerSec)*1.25 + 1.0
	return time.Duration(sec * float64(time.Second))
}

// BuildMixPlanWithStrategy computes a bar-aligned, element-aware party DJ transition plan:
//   - StrategyParty (default): analyzes BPM, 4/4 bar phrases, key compatibility, and beat/rhythm/vocal
//     elements to choose the ideal club transition style (StyleBassSwap, StyleDropCut, StyleVocalOverlay,
//     StyleFilterSweep, or StyleSmoothFade strictly when both tracks are beatless & harmonically matched).
//   - StrategyKeepTheBeat: strictly cues in/out on sustained rhythmic beat bars (never beatless sections)
//     using non-fade groove bass swaps, drop cuts, or filter sweeps.
//   - StrategyMashup: layers incoming voice/melody over outgoing's driving beat and drops incoming's beat
//     sharply on the aligned bar downbeat (StyleVocalOverlay).
//   - StrategyConservative: classic energy-threshold cueing with non-fade EQ bass swap (or smooth_fade on
//     beatless/ambient tracks).
func BuildMixPlanWithStrategy(outDeck DeckID, outgoing, incoming TrackMetadata, strategy CueStrategy) MixPlan {
	strategy = ParseCueStrategy(string(strategy))

	outBPM := outgoing.BPM
	if outBPM <= 0 {
		outBPM = 124.0
	}
	inBPM := incoming.BPM
	if inBPM <= 0 {
		inBPM = outBPM
	}
	ratioIn, ratioOut := SelectHarmonicBeatRatio(outBPM, inBPM)
	ratio := float64(ratioIn) / float64(ratioOut)

	outBeatSec := 60.0 / outBPM
	inBeatSec := 60.0 / inBPM

	outStart := outgoing.CueInForStrategy(strategy)
	exitPoint := outgoing.CueOutForStrategy(strategy)
	if exitPoint <= 0 || exitPoint > outgoing.Duration {
		exitPoint = outgoing.Duration - 4*time.Second
	}

	inBeatStart := incoming.CueInForStrategy(StrategyKeepTheBeat)
	availLeadBeats := 0.0
	if inBeatStart > incoming.MelodyCueIn {
		availLeadBeats = (inBeatStart - incoming.MelodyCueIn).Seconds() / inBeatSec
	}

	// When rich structural/spectral element curves are present, actively search across bar-aligned
	// exits, entries, phrase lengths, and party DJ transition styles.
	if hasStructuralData(outgoing) || hasStructuralData(incoming) {
		if opt, ok := findOptimalMixPoint(outDeck, outgoing, incoming, strategy, outBPM, inBPM, ratioIn, ratioOut, outStart, exitPoint, inBeatStart, availLeadBeats); ok {
			return opt
		}
	}

	// Deterministic baseline path when structural curves are absent (e.g. lightweight metadata).
	keyDist := CamelotDistance(outgoing.Key, incoming.Key)
	bpmStretch := math.Abs(math.Log((inBPM / ratio) / outBPM))

	useVocalOverlay := strategy == StrategyMashup ||
		(strategy == StrategyParty && incoming.HasBeat && availLeadBeats >= 7.0*ratio && keyDist <= 1)

	bars := 4
	switch {
	case useVocalOverlay:
		if ratioOut == 3 {
			if availLeadBeats >= 10.5*ratio && availLeadBeats < 22.5*ratio {
				bars = 3
			} else {
				bars = 6
			}
		} else if outgoing.Duration >= 90*time.Second && incoming.Duration >= 90*time.Second && availLeadBeats >= 28.0*ratio && strategy == StrategyMashup {
			bars = 8
		} else {
			bars = 4
		}
		if ratioOut != 3 && availLeadBeats >= 7.0*ratio && availLeadBeats < 14.5*ratio {
			bars = 2
		}
		playable := exitPoint - outStart - 6*time.Second
		minBars := 2
		if ratioOut == 3 {
			minBars = 3
		}
		for bars > minBars {
			candDur := time.Duration(float64(bars*4) * outBeatSec * float64(time.Second))
			if candDur <= playable {
				break
			}
			if ratioOut == 3 {
				if bars > 6 {
					bars = 6
				} else {
					bars = 3
				}
			} else {
				if bars > 4 {
					bars = 4
				} else {
					bars = 2
				}
			}
		}

	case strategy == StrategyParty:
		// Party DJ prefers punchy 4-bar phrase swaps (or 8 bars when harmonically matched on full-length tracks,
		// or 6/3 bars for 3-bar harmonic metric modulations).
		switch {
		case ratioOut == 3:
			bars = 6
		case outgoing.Duration >= 120*time.Second && incoming.Duration >= 120*time.Second && keyDist <= 1 && bpmStretch <= 0.04:
			bars = 8
		default:
			bars = 4
		}

	default:
		if outgoing.Duration >= 90*time.Second && incoming.Duration >= 90*time.Second {
			if ratioOut == 3 {
				bars = 9
			} else {
				bars = 8
			}
		} else if ratioOut == 3 {
			bars = 6
		}
	}

	transDur := time.Duration(float64(bars*4) * outBeatSec * float64(time.Second))
	trigger := exitPoint - transDur
	minTrigger := outStart + 6*time.Second
	if trigger < minTrigger {
		if outgoing.Duration > minTrigger+4*time.Second {
			trigger = minTrigger
		} else {
			trigger = outStart + (outgoing.Duration-outStart)/2
		}
	}
	trigger = outgoing.SnapToBar(trigger, outStart, outgoing.Duration-2*time.Second)

	inStart := incoming.CueInForStrategy(strategy)
	beatSwapProgress := 0.50
	style := StyleBassSwap

	switch {
	case useVocalOverlay:
		style = StyleVocalOverlay
		inStart = inBeatStart
		inMashupBeats := float64(bars*4) * ratio
		if availLeadBeats >= inMashupBeats-1.5 && inMashupBeats >= 4.0 {
			leadDur := time.Duration(inMashupBeats * inBeatSec * float64(time.Second))
			candStart := inBeatStart - leadDur
			if candStart < 0 {
				candStart = 0
			}
			inStart = candStart
		}
		beatSwapProgress = mashupBeatSwapProgress(bars)

	case !outgoing.HasBeat && !incoming.HasBeat && outgoing.Analyzed && incoming.Analyzed && keyDist <= 1 && strategy != StrategyKeepTheBeat:
		// Fade-in-out is reserved strictly for beatless, harmonically compatible ambient/acoustic tracks.
		style = StyleSmoothFade

	case strategy == StrategyParty && (keyDist >= 2 || bpmStretch >= 0.055):
		style = StyleFilterSweep
	}

	return MixPlan{
		OutgoingTrackID:  outgoing.ID,
		IncomingTrackID:  incoming.ID,
		OutgoingDeck:     outDeck,
		IncomingDeck:     outDeck.Other(),
		Strategy:         strategy,
		Style:            style,
		TriggerTime:      trigger,
		IncomingStart:    inStart,
		TargetBPM:        math.Round(outBPM*10) / 10,
		TransitionBars:   bars,
		BeatSwapProgress: beatSwapProgress,
		BeatRatioIn:      ratioIn,
		BeatRatioOut:     ratioOut,
	}
}

func mashupBeatSwapProgress(bars int) float64 {
	// Short 2-beat post-drop lock tail (1.5 beats on ultra-snappy 2-bar drops) in [0.84, 0.94].
	mashupBeats := float64(bars * 4)
	tailBeats := 2.0
	if bars <= 2 {
		tailBeats = 1.5
	}
	p := mashupBeats / (mashupBeats + tailBeats)
	if p < 0.84 {
		p = 0.84
	} else if p > 0.94 {
		p = 0.94
	}
	return math.Round(p*1000) / 1000
}

func snapTimeToBeat(ts, offset, beatDur, minAllowed, maxAllowed time.Duration) time.Duration {
	if beatDur <= 0 {
		return ts
	}
	n := math.Round(float64(ts-offset) / float64(beatDur))
	if n < 0 {
		n = 0
	}
	snapped := offset + time.Duration(n)*beatDur
	if snapped >= minAllowed && snapped < maxAllowed {
		return snapped
	}
	return ts
}

func hasStructuralData(m TrackMetadata) bool {
	return m.Duration > 0 && (len(m.EnergyCurve) > 0 || len(m.BeatCurve) > 0 || len(m.RhythmCurve) > 0 || len(m.VocalCurve) > 0 || len(m.MelodyCurve) > 0 || len(m.Segments) > 0)
}

func curveSampleAt(curve []float64, dur, ts time.Duration) float64 {
	if len(curve) == 0 || dur <= 0 {
		return -1
	}
	frac := ts.Seconds() / dur.Seconds()
	if frac <= 0 {
		return curve[0]
	}
	if frac >= 1 {
		return curve[len(curve)-1]
	}
	fIdx := frac * float64(len(curve)-1)
	i0 := int(math.Floor(fIdx))
	i1 := i0 + 1
	if i1 >= len(curve) {
		return curve[len(curve)-1]
	}
	t := fIdx - float64(i0)
	return curve[i0]*(1.0-t) + curve[i1]*t
}

func curveRangeStats(curve []float64, dur, start, end time.Duration) (avg, minVal float64, ok bool) {
	if len(curve) == 0 || dur <= 0 {
		return -1, -1, false
	}
	if end <= start {
		v := curveSampleAt(curve, dur, start)
		return v, v, v >= 0
	}
	if start < 0 {
		start = 0
	}
	if end > dur {
		end = dur
	}
	if end <= start {
		v := curveSampleAt(curve, dur, start)
		return v, v, v >= 0
	}
	const samples = 8
	var sum float64
	minVal = math.MaxFloat64
	for i := 0; i < samples; i++ {
		f := (float64(i) + 0.5) / float64(samples)
		ts := start + time.Duration(f*float64(end-start))
		v := curveSampleAt(curve, dur, ts)
		sum += v
		if v < minVal {
			minVal = v
		}
	}
	return sum / float64(samples), minVal, true
}

type incomingMixCandidate struct {
	start         time.Duration
	dropPoint     time.Duration
	alignedToDrop bool
	isVocalLeadIn bool
	isGrooveIntro bool
	skipPenalty   float64
}

func findOptimalMixPoint(
	outDeck DeckID,
	outgoing, incoming TrackMetadata,
	strategy CueStrategy,
	outBPM, inBPM float64,
	ratioIn, ratioOut int,
	outStart, exitPoint, inBeatStart time.Duration,
	availLeadBeats float64,
) (MixPlan, bool) {
	if outgoing.Duration <= 0 || incoming.Duration <= 0 || exitPoint <= outStart+4*time.Second {
		return MixPlan{}, false
	}

	ratio := float64(ratioIn) / float64(ratioOut)
	outBeatSec := 60.0 / outBPM
	outBeatDur := time.Duration(outBeatSec * float64(time.Second))
	inBeatSec := 60.0 / inBPM
	inBeatDur := time.Duration(inBeatSec * float64(time.Second))
	outBarDur := outBeatDur * 4
	inBarDur := inBeatDur * 4

	var rawBars []int
	if ratioOut == 3 {
		if strategy == StrategyMashup {
			rawBars = []int{3, 6}
		} else {
			rawBars = []int{3, 6, 9}
		}
	} else {
		rawBars = []int{2, 4, 8}
	}

	playableBody := exitPoint - outStart
	var candBars []int
	for _, b := range rawBars {
		dur := time.Duration(float64(b*4) * outBeatSec * float64(time.Second))
		if dur <= playableBody-4*time.Second && time.Duration(float64(b*4)*ratio*inBeatSec*float64(time.Second)) < incoming.Duration-4*time.Second {
			candBars = append(candBars, b)
		}
	}
	if len(candBars) == 0 {
		if ratioOut == 3 {
			candBars = []int{3}
		} else {
			candBars = []int{2}
		}
	}

	// Define search window for outgoing exit points in the late playable region of the track.
	maxBack := time.Duration(float64(playableBody) * 0.38)
	if outgoing.Duration >= 90*time.Second {
		if maxBack > 52*time.Second {
			maxBack = 52 * time.Second
		}
	} else if maxBack > 18*time.Second {
		maxBack = 18 * time.Second
	}
	earliestExit := exitPoint - maxBack
	minPlaythroughExit := outStart + time.Duration(float64(playableBody)*0.52)
	if earliestExit < minPlaythroughExit {
		earliestExit = minPlaythroughExit
	}
	if earliestExit > exitPoint {
		earliestExit = exitPoint
	}

	candExits := collectOutgoingExitCandidates(outgoing, exitPoint, earliestExit, outStart, outBeatDur, outBarDur, ratioOut)
	keyDist := CamelotDistance(outgoing.Key, incoming.Key)
	bpmStretch := math.Abs(math.Log((inBPM / ratio) / outBPM))
	preLeadDur := PreRampLeadDuration(outBPM, inBPM, ratioIn, ratioOut)
	minTrigger := outStart + 6*time.Second
	maxExitAllowed := outgoing.Duration - 1*time.Second
	if strategy == StrategyParty || strategy == StrategyKeepTheBeat || strategy == StrategyMashup {
		if (outgoing.HasBeat || outgoing.BeatCueOut > 0) && exitPoint+outBeatDur < maxExitAllowed {
			maxExitAllowed = exitPoint + outBeatDur
		}
	}

	outVocCurve := outgoing.EffectiveVocalCurve()
	inVocCurve := incoming.EffectiveVocalCurve()
	outRhyCurve := outgoing.EffectiveRhythmCurve()
	inRhyCurve := incoming.EffectiveRhythmCurve()

	outPhraseAnchor := outStart
	if outgoing.BarOffset > 0 {
		outPhraseAnchor = outgoing.SnapToBarCeil(outStart, 0, outgoing.Duration)
	}

	bestScore := -math.MaxFloat64
	var bestPlan MixPlan
	found := false

	for _, bars := range candBars {
		outTransDur := time.Duration(float64(bars*4) * outBeatSec * float64(time.Second))
		inTransDur := time.Duration(float64(bars*4) * ratio * inBeatSec * float64(time.Second))
		inCandidates := collectIncomingCandidates(incoming, strategy, inBeatStart, availLeadBeats, bars, ratio, inBeatDur, inBarDur, inTransDur)

		for _, candExit := range candExits {
			trigger := candExit - outTransDur
			if trigger < minTrigger {
				continue
			}
			trigger = outgoing.SnapToBar(trigger, minTrigger, outgoing.Duration-2*time.Second)
			actualExit := trigger + outTransDur
			if actualExit > maxExitAllowed || trigger < minTrigger {
				continue
			}

			// Evaluate outgoing elements & phrase structure across [trigger .. actualExit].
			outVoc, _, hasOutVoc := curveRangeStats(outVocCurve, outgoing.Duration, trigger, actualExit)
			outBeat, minOutBeat, hasOutBeat := curveRangeStats(outgoing.BeatCurve, outgoing.Duration, trigger, actualExit)
			outRhy, _, hasOutRhy := curveRangeStats(outRhyCurve, outgoing.Duration, trigger, actualExit)
			outVocBefore, _, hasOutVocBefore := curveRangeStats(outVocCurve, outgoing.Duration, trigger-4*time.Second, trigger)
			outEnergyBefore, _, hasOutEnergy := curveRangeStats(outgoing.EnergyCurve, outgoing.Duration, actualExit-4*time.Second, actualExit)
			outEnergyAfter, _, _ := curveRangeStats(outgoing.EnergyCurve, outgoing.Duration, actualExit, actualExit+4*time.Second)

			isPeakExit := isPeakSegmentEnd(outgoing.Segments, actualExit, 1500*time.Millisecond)
			isEnergyDropExit := hasOutEnergy && outEnergyBefore-outEnergyAfter >= 0.15

			outBoundaryScore := 0.0
			if isPeakExit {
				outBoundaryScore += 2.1
			}
			if isEnergyDropExit {
				outBoundaryScore += 1.45
			}
			if hasOutVoc && hasOutVocBefore && outVocBefore-outVoc >= 0.18 {
				outBoundaryScore += 1.35 // Entering an instrumental pocket right after a vocal phrase finishes!
			}

			// 4/4 Bar, 4-Bar Phrase (16 beats), and 8-Bar Major Phrase (32 beats) alignment bonus!
			if outBeatDur > 0 {
				_, _, trigBib, _ := outgoing.BeatAndBarPhaseAt(trigger)
				if trigBib == 0 {
					outBoundaryScore += 0.45
				}
				relBeats := float64(trigger-outPhraseAnchor) / float64(outBeatDur)
				phrase8Dist := math.Abs(relBeats/32.0 - math.Round(relBeats/32.0))
				phrase4Dist := math.Abs(relBeats/16.0 - math.Round(relBeats/16.0))
				barDist := math.Abs(relBeats/4.0 - math.Round(relBeats/4.0))
				switch {
				case phrase8Dist <= 0.08:
					outBoundaryScore += 0.85
				case phrase4Dist <= 0.08:
					outBoundaryScore += 0.65
				case barDist <= 0.08:
					outBoundaryScore += 0.35
				}
			}

			for _, candIn := range inCandidates {
				if candIn.start < 0 || candIn.start+inTransDur > incoming.Duration-1*time.Second {
					continue
				}

				inVoc, _, hasInVoc := curveRangeStats(inVocCurve, incoming.Duration, candIn.start, candIn.start+inTransDur)
				inBeatEntry, _, hasInBeatEntry := curveRangeStats(incoming.BeatCurve, incoming.Duration, candIn.start, candIn.start+inTransDur)
				inRhyEntry, _, hasInRhyEntry := curveRangeStats(inRhyCurve, incoming.Duration, candIn.start, candIn.start+inTransDur)
				inBeatDrop, _, hasInBeatDrop := curveRangeStats(incoming.BeatCurve, incoming.Duration, candIn.dropPoint, candIn.dropPoint+4*time.Second)
				inBeatBefore, _, _ := curveRangeStats(incoming.BeatCurve, incoming.Duration, candIn.dropPoint-3*time.Second, candIn.dropPoint)
				inEnergyAfter, _, hasInEnergy := curveRangeStats(incoming.EnergyCurve, incoming.Duration, candIn.dropPoint, candIn.dropPoint+4*time.Second)
				inEnergyBefore, _, _ := curveRangeStats(incoming.EnergyCurve, incoming.Duration, candIn.dropPoint-3*time.Second, candIn.dropPoint)

				score := outBoundaryScore
				boundaryScore := outBoundaryScore

				isInPeakDrop := isPeakSegmentStart(incoming.Segments, candIn.dropPoint, 1500*time.Millisecond)
				isInPunchyDrop := (hasInBeatDrop && candIn.dropPoint >= 2*time.Second && inBeatDrop-inBeatBefore >= 0.25) ||
					(hasInEnergy && candIn.dropPoint >= 2*time.Second && inEnergyAfter-inEnergyBefore >= 0.18)

				if isInPeakDrop {
					score += 1.35
					boundaryScore += 1.35
				}
				if isInPunchyDrop {
					score += 1.35
					boundaryScore += 1.35
				}
				if candIn.isGrooveIntro {
					score += 0.75
				}

				// Incoming 4/4 Bar Downbeat alignment bonus.
				if len(incoming.BeatGrid) >= 4 || incoming.BarOffset > 0 {
					_, _, inBib, _ := incoming.BeatAndBarPhaseAt(candIn.start)
					if inBib == 0 {
						score += 0.45
					}
				}

				effOutVoc := 0.40
				if hasOutVoc {
					effOutVoc = outVoc
				}
				effInVoc := 0.40
				if hasInVoc {
					effInVoc = inVoc
				}

				// Choose the best Party DJ TransitionStyle for this exact (outgoing window, incoming window, bars) pair!
				style, swapProg := chooseCandidateTransitionStyle(
					strategy, bars, keyDist, bpmStretch,
					candIn, isPeakExit || isEnergyDropExit, isInPeakDrop || isInPunchyDrop,
					effOutVoc, effInVoc,
					hasOutBeat, outBeat, minOutBeat,
					hasInBeatEntry, inBeatEntry, hasInBeatDrop, inBeatDrop,
					hasOutRhy, outRhy, hasInRhyEntry, inRhyEntry,
				)

				// 2. Vocal cleanliness & harmonic clash avoidance tailored to the chosen DJ technique.
				clashWeight := 3.4
				if keyDist >= 2 {
					clashWeight = 4.8
				} else if keyDist == 0 {
					clashWeight = 2.4
				}

				switch style {
				case StyleVocalOverlay:
					if hasOutVoc {
						score += 2.6 * (1.0 - outVoc)
					}
					if hasOutVoc && hasInVoc {
						score -= clashWeight * 1.15 * outVoc * inVoc
					}
					if candIn.alignedToDrop {
						score += 2.3
						if hasInVoc {
							score += 1.45 * inVoc
						}
					}

				case StyleDropCut:
					// Drop cuts keep outgoing strong until the final-bar HPF riser and slam on Beat 1,
					// so they tolerate incoming post-drop vocals/key changes cleanly!
					if hasOutVoc {
						score += 1.2 * (1.0 - outVoc)
					}
					if candIn.alignedToDrop && (isInPeakDrop || isInPunchyDrop) {
						score += 1.9
					}
					if hasOutVoc && hasInVoc && candIn.alignedToDrop {
						score -= 0.45 * clashWeight * outVoc * inVoc
					}

				case StyleFilterSweep:
					// Resonant HPF + Dub Echo on outgoing + LPF reveal on incoming separates frequency bands,
					// reducing midrange collision when outgoing has lingering vocals/chords.
					if hasOutVoc {
						score += 1.35 * (1.0 - outVoc)
					}
					if hasInVoc {
						score += 0.95 * (1.0 - inVoc)
					}
					if hasOutVoc && hasInVoc {
						score -= 0.65 * clashWeight * outVoc * inVoc
					}

				default: // StyleBassSwap & StyleSmoothFade
					if hasOutVoc {
						score += 2.0 * (1.0 - outVoc)
					}
					if hasInVoc {
						score += 1.35 * (1.0 - inVoc)
					}
					if hasOutVoc && hasInVoc {
						score -= clashWeight * outVoc * inVoc
					}
				}

				// 3. Rhythmic beat & percussive groove continuity.
				if strategy == StrategyParty || strategy == StrategyKeepTheBeat || strategy == StrategyMashup {
					if hasOutBeat {
						score += 1.65 * outBeat
						if outBeat < 0.28 {
							score -= 4.8
						}
						if minOutBeat < 0.20 {
							score -= 3.2
						}
					} else if hasOutRhy {
						score += 1.1 * outRhy
					}

					if hasInBeatDrop {
						score += 1.45 * inBeatDrop
						if inBeatDrop < 0.28 && (strategy == StrategyKeepTheBeat || incoming.HasBeat) {
							score -= 4.5
						}
					}
					// Reward rich percussive hi-hat/snare rhythm during groove-layer overlaps.
					if style == StyleBassSwap && hasInRhyEntry {
						score += 0.65 * inRhyEntry
					}
				} else {
					if hasOutBeat {
						score += 0.8 * outBeat
					}
					if hasInBeatDrop {
						score += 0.8 * inBeatDrop
					}
				}

				// 4. Phrase length suitability for the active musical context.
				cleanPoint := boundaryScore >= 1.5 || (hasOutVoc && outVoc <= 0.32)
				clashing := keyDist >= 2 || (effOutVoc >= 0.48 && effInVoc >= 0.48)

				switch style {
				case StyleVocalOverlay:
					switch {
					case bars <= 3:
						if candIn.alignedToDrop || cleanPoint || clashing {
							score += 1.15
						} else {
							score += 0.50
						}
					case bars <= 6:
						score += 1.10
					default:
						score += 0.30
					}

				case StyleDropCut:
					switch {
					case bars <= 3:
						score += 1.55
					case bars <= 6:
						score += 1.25
					default:
						score -= 0.60 // Drop slams should stay tight & punchy (2-4 bars)!
					}

				case StyleFilterSweep:
					switch {
					case bars <= 3:
						if clashing || bpmStretch >= 0.05 {
							score += 1.35
						} else {
							score += 0.90
						}
					case bars <= 6:
						score += 1.25
					default:
						score -= 0.35
					}

				default: // StyleBassSwap / StyleSmoothFade
					switch {
					case bars <= 3:
						if cleanPoint && (clashing || boundaryScore >= 2.2) {
							score += 1.45
						} else if cleanPoint {
							score += 0.95
						} else {
							score -= 0.40
						}
					case bars <= 6:
						score += 1.25
					default:
						if !clashing && (!hasOutVoc || outVoc <= 0.28) && (!hasInVoc || inVoc <= 0.28) {
							score += 1.05
						} else {
							score -= 0.65
						}
					}
				}

				// 5. Pre-ramp runway readiness so tempo alignment finishes imperceptibly ahead of trigger.
				if preLeadDur > 0 {
					availRunway := trigger - outStart
					if availRunway >= preLeadDur {
						score += 0.80
					} else if availRunway > 0 {
						score -= 1.20 * (1.0 - availRunway.Seconds()/preLeadDur.Seconds())
					} else {
						score -= 1.50
					}
				}

				// 6. Gentle preference for playing full track body near exitPoint & low incoming skip.
				if maxBack > 0 && exitPoint > actualExit {
					fracBack := math.Min(1.0, (exitPoint-actualExit).Seconds()/maxBack.Seconds())
					score -= 0.55 * fracBack
				}
				score -= candIn.skipPenalty

				if !found || score > bestScore {
					found = true
					bestScore = score
					bestPlan = MixPlan{
						OutgoingTrackID:  outgoing.ID,
						IncomingTrackID:  incoming.ID,
						OutgoingDeck:     outDeck,
						IncomingDeck:     outDeck.Other(),
						Strategy:         strategy,
						Style:            style,
						TriggerTime:      trigger,
						IncomingStart:    candIn.start,
						TargetBPM:        math.Round(outBPM*10) / 10,
						TransitionBars:   bars,
						BeatSwapProgress: swapProg,
						BeatRatioIn:      ratioIn,
						BeatRatioOut:     ratioOut,
					}
				}
			}
		}
	}

	return bestPlan, found
}

// chooseCandidateTransitionStyle selects the optimal DJ transition technique and bar-aligned swap point
// based on both tracks' beat, rhythm, vocal presence, structural drop alignment, BPM gap, and key distance.
// Fade-in-out (StyleSmoothFade) is strictly avoided unless both passages are beatless & harmonically compatible.
func chooseCandidateTransitionStyle(
	strategy CueStrategy,
	bars int,
	keyDist int,
	bpmStretch float64,
	candIn incomingMixCandidate,
	outIsSharpBoundary bool,
	inIsSharpDrop bool,
	outVoc, inVoc float64,
	hasOutBeat bool, outBeat, minOutBeat float64,
	hasInBeatEntry bool, inBeatEntry float64,
	hasInBeatDrop bool, inBeatDrop float64,
	hasOutRhy bool, outRhy float64,
	hasInRhyEntry bool, inRhyEntry float64,
) (TransitionStyle, float64) {
	if strategy == StrategyMashup {
		return StyleVocalOverlay, mashupBeatSwapProgress(bars)
	}

	// 1. Check if BOTH passages are truly beatless / ambient — the ONLY case where SmoothFade fits!
	outBeatless := hasOutBeat && outBeat < 0.20 && (!hasOutRhy || outRhy < 0.25)
	inBeatless := hasInBeatEntry && inBeatEntry < 0.20 && (!hasInBeatDrop || inBeatDrop < 0.24) && (!hasInRhyEntry || inRhyEntry < 0.25)
	if strategy != StrategyKeepTheBeat && outBeatless && inBeatless && keyDist <= 1 && !(outVoc >= 0.45 && inVoc >= 0.45) {
		return StyleSmoothFade, 0.50
	}

	// 2. Smart Party DJ automatic Vocal Overlay when incoming has a clean beatless vocal tease before its beat drop
	// and outgoing has a solid low-vocal drum groove in a compatible key!
	if strategy == StrategyParty && candIn.alignedToDrop && candIn.isVocalLeadIn &&
		inVoc >= 0.24 && (!hasInBeatEntry || inBeatEntry < 0.34) &&
		(!hasOutBeat || (outBeat >= 0.45 && minOutBeat >= 0.25)) &&
		outVoc <= 0.34 && keyDist <= 1 {
		return StyleVocalOverlay, mashupBeatSwapProgress(bars)
	}

	// 3. High-energy Build-to-Drop Slam (StyleDropCut) when incoming is cued right ahead of a big drop
	// so Beat 1 of incoming's drop lands synchronously with outgoing's HPF riser + dub echo cut!
	if candIn.alignedToDrop && bars <= 4 && (inIsSharpDrop || (hasInBeatDrop && inBeatDrop >= 0.50)) {
		return StyleDropCut, mashupBeatSwapProgress(bars)
	}

	// 4. Pioneer-style Dual Resonant Filter Sweep + Beat-Synced Dub Echo when outgoing still carries vocals,
	// keys are harmonically distant, or the tempo stretch is wide (> ~5%).
	if strategy == StrategyParty || strategy == StrategyKeepTheBeat {
		if outVoc >= 0.46 || (keyDist >= 2 && (outVoc >= 0.28 || inVoc >= 0.28)) || bpmStretch >= 0.048 {
			return StyleFilterSweep, 0.50
		}
		if bars <= 2 && outIsSharpBoundary && inIsSharpDrop && keyDist >= 2 {
			return StyleFilterSweep, 0.50
		}
	}

	// 5. Default club workhorse: Phrase-Locked Groove Layer & Bar-Downbeat Bass Swap (zero fade-in-out sag!).
	return StyleBassSwap, 0.50
}

func collectOutgoingExitCandidates(
	outgoing TrackMetadata,
	exitPoint, earliestExit, outStart, outBeatDur, outBarDur time.Duration,
	ratioOut int,
) []time.Duration {
	var raw []time.Duration
	maxBound := exitPoint + outBeatDur
	if maxBound > outgoing.Duration-1*time.Second {
		maxBound = outgoing.Duration - 1*time.Second
	}
	add := func(ts time.Duration) {
		if ts < earliestExit || ts > exitPoint+outBeatDur {
			return
		}
		if ts > outgoing.Duration-1*time.Second {
			ts = outgoing.Duration - 1*time.Second
		}
		for _, existing := range raw {
			diff := ts - existing
			if diff < 0 {
				diff = -diff
			}
			if diff < 750*time.Millisecond {
				return
			}
		}
		raw = append(raw, ts)
	}

	// 1. Default exit point (bar-snapped when bar grid is available).
	add(outgoing.SnapToBar(exitPoint, earliestExit, maxBound))
	add(exitPoint)

	// 2. Structural segment boundaries (end of peak, start of outro/low_energy).
	for _, seg := range outgoing.Segments {
		segEnd := seg.Start + seg.Duration
		if seg.Type == "peak" {
			add(outgoing.SnapToBar(segEnd, earliestExit, maxBound))
		}
		if seg.Type == "outro" || seg.Type == "low_energy" {
			add(outgoing.SnapToBar(seg.Start, earliestExit, maxBound))
		}
	}

	// 3. Phrase / bar grid stepping backward from exitPoint.
	stepBars := 2
	if ratioOut == 3 {
		stepBars = 3
	}
	stepDur := outBarDur * time.Duration(stepBars)
	if stepDur > 0 {
		for ts := exitPoint - stepDur; ts >= earliestExit; ts -= stepDur {
			add(outgoing.SnapToBar(ts, earliestExit, maxBound))
		}
	}

	// 4. Local vocal drop-offs (checking dedicated VocalCurve / MelodyCurve): if outgoing vocals finish
	// into an instrumental drum pocket, evaluate 2, 4, and 8 bar exits inside that clean pocket!
	vocCurve := outgoing.EffectiveVocalCurve()
	if len(vocCurve) >= 4 && outgoing.Duration > 0 {
		n := len(vocCurve)
		for i := 1; i < n-1; i++ {
			if vocCurve[i-1] >= 0.45 && vocCurve[i] <= 0.32 {
				dropTS := time.Duration(float64(i) / float64(n-1) * float64(outgoing.Duration))
				add(outgoing.SnapToBar(dropTS+2*outBarDur, earliestExit, maxBound))
				add(outgoing.SnapToBar(dropTS+4*outBarDur, earliestExit, maxBound))
				add(outgoing.SnapToBar(dropTS+8*outBarDur, earliestExit, maxBound))
			}
		}
	}

	// 5. Local steep energy drop-offs.
	if len(outgoing.EnergyCurve) >= 4 && outgoing.Duration > 0 {
		n := len(outgoing.EnergyCurve)
		for i := 1; i < n-1; i++ {
			if outgoing.EnergyCurve[i-1]-outgoing.EnergyCurve[i+1] >= 0.18 {
				dropTS := time.Duration(float64(i) / float64(n-1) * float64(outgoing.Duration))
				add(outgoing.SnapToBar(dropTS, earliestExit, maxBound))
			}
		}
	}

	// 6. True 4-bar / 8-bar musical phrase grid anchored at outgoing's Bar 1 entry.
	phraseBars := 4
	if ratioOut == 3 {
		phraseBars = 3
	}
	phraseAnchor := outStart
	if outgoing.BarOffset > 0 {
		phraseAnchor = outgoing.SnapToBarCeil(outStart, 0, maxBound)
	}
	phraseDur := outBarDur * time.Duration(phraseBars)
	if phraseDur > 0 && exitPoint > phraseAnchor {
		firstK := int(math.Ceil(float64(earliestExit-phraseAnchor) / float64(phraseDur)))
		if firstK < 1 {
			firstK = 1
		}
		for k := firstK; ; k++ {
			ts := phraseAnchor + time.Duration(k)*phraseDur
			if ts > exitPoint+outBeatDur {
				break
			}
			add(outgoing.SnapToBar(ts, earliestExit, maxBound))
		}
	}

	return raw
}

func collectIncomingCandidates(
	incoming TrackMetadata,
	strategy CueStrategy,
	inBeatStart time.Duration,
	availLeadBeats float64,
	bars int,
	ratio float64,
	inBeatDur, inBarDur, inTransDur time.Duration,
) []incomingMixCandidate {
	var out []incomingMixCandidate
	add := func(c incomingMixCandidate) {
		if c.start < 0 {
			c.start = 0
		}
		for _, ex := range out {
			diff := c.start - ex.start
			if diff < 0 {
				diff = -diff
			}
			if diff < 500*time.Millisecond && ex.alignedToDrop == c.alignedToDrop {
				return
			}
		}
		out = append(out, c)
	}

	maxEarlySearch := time.Duration(float64(incoming.Duration) * 0.32)
	if maxEarlySearch > 48*time.Second {
		maxEarlySearch = 48 * time.Second
	}
	inMaxSnap := incoming.Duration - 4*time.Second
	if inMaxSnap < 0 {
		inMaxSnap = incoming.Duration
	}
	inVocCurve := incoming.EffectiveVocalCurve()
	inRhyCurve := incoming.EffectiveRhythmCurve()

	switch strategy {
	case StrategyParty:
		// 1. Percussive groove intro (hi-hats / claps / drums before heavy sub-kick drops) — classic club mix-in!
		if incoming.HasBeat && incoming.RhythmCueIn > 0 && incoming.RhythmCueIn+inBarDur <= inBeatStart && inBeatStart-incoming.RhythmCueIn <= 16*time.Second {
			grooveStart := incoming.SnapToBarCeil(incoming.RhythmCueIn, incoming.RhythmCueIn, inBeatStart)
			rhyAvg, _, hasRhy := curveRangeStats(inRhyCurve, incoming.Duration, grooveStart, grooveStart+4*time.Second)
			if !hasRhy || rhyAvg >= 0.32 {
				add(incomingMixCandidate{
					start:         grooveStart,
					dropPoint:     inBeatStart,
					isGrooveIntro: true,
					skipPenalty:   0,
				})
			}
		}

		// 2. Primary sustained beat bar-downbeat (BeatCueIn).
		beatBarStart := incoming.SnapToBarCeil(inBeatStart, inBeatStart, inMaxSnap)
		add(incomingMixCandidate{
			start:       beatBarStart,
			dropPoint:   beatBarStart,
			skipPenalty: 0,
		})

		// 3. Pre-drop vocal overlay OR build-to-drop riser aligned so incoming's BeatCueIn slams right on the phrase boundary!
		inPhraseBeats := float64(bars*4) * ratio
		if incoming.HasBeat && inBeatStart >= inTransDur && inPhraseBeats >= 4.0 {
			preStart := inBeatStart - inTransDur
			preBeat, _, hasPreB := curveRangeStats(incoming.BeatCurve, incoming.Duration, preStart, inBeatStart)
			preVoc, _, hasPreV := curveRangeStats(inVocCurve, incoming.Duration, preStart, inBeatStart)
			preEnergy, _, hasPreE := curveRangeStats(incoming.EnergyCurve, incoming.Duration, preStart, inBeatStart)

			isVocalLead := availLeadBeats >= inPhraseBeats-1.5 && (!hasPreB || preBeat < 0.35) && (!hasPreV || preVoc >= 0.22)
			isBuildRiser := bars <= 4 && hasPreE && preEnergy >= 0.32
			if isVocalLead || isBuildRiser {
				add(incomingMixCandidate{
					start:         preStart,
					dropPoint:     inBeatStart,
					alignedToDrop: true,
					isVocalLeadIn: isVocalLead,
					skipPenalty:   0.05,
				})
			}
		}

		// 4. Early peak drop sections (both direct bar-downbeat entry and aligned pre-drop riser/vocal tease!).
		for _, seg := range incoming.Segments {
			if seg.Type != "peak" || seg.Start <= inBeatStart+time.Second || seg.Start > maxEarlySearch {
				continue
			}
			dropB, _, hasDropB := curveRangeStats(incoming.BeatCurve, incoming.Duration, seg.Start, seg.Start+4*time.Second)
			if hasDropB && incoming.HasBeat && dropB < 0.35 {
				continue
			}
			snappedDrop := incoming.SnapToBar(seg.Start, inBeatStart, inMaxSnap)
			add(incomingMixCandidate{
				start:       snappedDrop,
				dropPoint:   snappedDrop,
				skipPenalty: 0.35,
			})
			if bars <= 4 && snappedDrop >= inTransDur {
				preStart := snappedDrop - inTransDur
				preBeat, _, hasPreB := curveRangeStats(incoming.BeatCurve, incoming.Duration, preStart, snappedDrop)
				preVoc, _, hasPreV := curveRangeStats(inVocCurve, incoming.Duration, preStart, snappedDrop)
				isVocalBreak := (!hasPreB || preBeat < 0.35) && hasPreV && preVoc >= 0.25
				add(incomingMixCandidate{
					start:         preStart,
					dropPoint:     snappedDrop,
					alignedToDrop: true,
					isVocalLeadIn: isVocalBreak,
					skipPenalty:   0.30,
				})
			}
			break
		}

		// 5. Bar-stepped instrumental pockets 2..8 bars after BeatCueIn to dodge immediate Bar-1 vocal clashes.
		if inBarDur > 0 {
			for _, offBars := range []int{2, 4, 6, 8} {
				cand := incoming.SnapToBar(beatBarStart+time.Duration(offBars)*inBarDur, beatBarStart, inMaxSnap)
				if cand > beatBarStart+22*time.Second || cand > maxEarlySearch {
					break
				}
				b, minB, hasB := curveRangeStats(incoming.BeatCurve, incoming.Duration, cand, cand+4*time.Second)
				if !hasB || (b >= 0.35 && minB >= 0.25) {
					add(incomingMixCandidate{
						start:       cand,
						dropPoint:   cand,
						skipPenalty: 0.30 + 0.07*float64(offBars),
					})
				}
			}
		}

	case StrategyMashup:
		inMashupBeats := float64(bars*4) * ratio
		if availLeadBeats >= inMashupBeats-1.5 && inMashupBeats >= 4.0 {
			start := inBeatStart - inTransDur
			if start < 0 {
				start = 0
			}
			add(incomingMixCandidate{
				start:         start,
				dropPoint:     inBeatStart,
				alignedToDrop: true,
				isVocalLeadIn: true,
				skipPenalty:   0,
			})
		}
		add(incomingMixCandidate{
			start:         inBeatStart,
			dropPoint:     inBeatStart + inTransDur,
			alignedToDrop: false,
			skipPenalty:   0.25,
		})
		for _, seg := range incoming.Segments {
			if seg.Type != "peak" || seg.Start <= inBeatStart+2*time.Second || seg.Start > maxEarlySearch {
				continue
			}
			candStart := seg.Start - inTransDur
			if candStart < 0 {
				continue
			}
			preBeat, _, hasBeat := curveRangeStats(incoming.BeatCurve, incoming.Duration, candStart, seg.Start)
			dropBeat, _, _ := curveRangeStats(incoming.BeatCurve, incoming.Duration, seg.Start, seg.Start+4*time.Second)
			preVoc, _, hasVoc := curveRangeStats(inVocCurve, incoming.Duration, candStart, seg.Start)
			if (!hasBeat || (preBeat < 0.35 && dropBeat >= 0.45)) && (!hasVoc || preVoc >= 0.22) {
				add(incomingMixCandidate{
					start:         candStart,
					dropPoint:     seg.Start,
					alignedToDrop: true,
					isVocalLeadIn: true,
					skipPenalty:   0.45,
				})
			}
		}

	case StrategyKeepTheBeat:
		beatBarStart := incoming.SnapToBarCeil(inBeatStart, inBeatStart, inMaxSnap)
		add(incomingMixCandidate{
			start:       beatBarStart,
			dropPoint:   beatBarStart,
			skipPenalty: 0,
		})
		for _, seg := range incoming.Segments {
			if seg.Type == "peak" && seg.Start > inBeatStart+time.Second && seg.Start <= inBeatStart+24*time.Second && seg.Start <= maxEarlySearch {
				b, _, hasB := curveRangeStats(incoming.BeatCurve, incoming.Duration, seg.Start, seg.Start+4*time.Second)
				if !hasB || b >= 0.35 {
					snapped := incoming.SnapToBarCeil(seg.Start, inBeatStart, inMaxSnap)
					add(incomingMixCandidate{
						start:       snapped,
						dropPoint:   snapped,
						skipPenalty: 0.45,
					})
				}
				break
			}
		}
		if inBarDur > 0 {
			for _, offBars := range []int{2, 4, 6, 8} {
				cand := incoming.SnapToBarCeil(beatBarStart+time.Duration(offBars)*inBarDur, beatBarStart, inMaxSnap)
				if cand > beatBarStart+20*time.Second || cand > maxEarlySearch {
					break
				}
				b, minB, hasB := curveRangeStats(incoming.BeatCurve, incoming.Duration, cand, cand+4*time.Second)
				if hasB && b >= 0.35 && minB >= 0.25 {
					add(incomingMixCandidate{
						start:       cand,
						dropPoint:   cand,
						skipPenalty: 0.35 + 0.08*float64(offBars),
					})
				}
			}
		}

	default: // StrategyConservative
		inDefault := incoming.CueInForStrategy(strategy)
		add(incomingMixCandidate{
			start:       inDefault,
			dropPoint:   inDefault,
			skipPenalty: 0,
		})
		if incoming.HasBeat && inBeatStart > 0 && inBeatStart <= maxEarlySearch {
			diff := inBeatStart - inDefault
			if diff < 0 {
				diff = -diff
			}
			if diff >= time.Second && diff <= 16*time.Second {
				add(incomingMixCandidate{
					start:       inBeatStart,
					dropPoint:   inBeatStart,
					skipPenalty: 0.25,
				})
			}
		}
		for _, seg := range incoming.Segments {
			if seg.Type == "peak" && seg.Start > inDefault+time.Second && seg.Start <= inDefault+20*time.Second && seg.Start <= maxEarlySearch {
				snapped := incoming.SnapToBar(seg.Start, 0, inMaxSnap)
				add(incomingMixCandidate{
					start:       snapped,
					dropPoint:   snapped,
					skipPenalty: 0.4,
				})
				break
			}
		}
	}

	return out
}

func isPeakSegmentEnd(segments []AudioSegment, ts, tol time.Duration) bool {
	for i, seg := range segments {
		if seg.Type != "peak" {
			continue
		}
		end := seg.Start + seg.Duration
		diff := ts - end
		if diff < 0 {
			diff = -diff
		}
		if diff <= tol {
			if i+1 >= len(segments) || segments[i+1].Type != "peak" {
				return true
			}
		}
	}
	return false
}

func isPeakSegmentStart(segments []AudioSegment, ts, tol time.Duration) bool {
	for _, seg := range segments {
		if seg.Type != "peak" {
			continue
		}
		diff := ts - seg.Start
		if diff < 0 {
			diff = -diff
		}
		if diff <= tol {
			return true
		}
	}
	return false
}

// CamelotDistance returns the harmonic compatibility distance between two Camelot keys
// (0 = exact match, 1 = adjacent wheel step or relative major/minor, higher = further apart).
func CamelotDistance(a, b string) int {
	numA, letterA, okA := parseCamelot(a)
	numB, letterB, okB := parseCamelot(b)
	if !okA || !okB {
		return 3
	}
	if numA == numB && letterA == letterB {
		return 0
	}
	diff := absInt(numA - numB)
	if diff > 6 {
		diff = 12 - diff
	}
	if letterA != letterB {
		diff++
	}
	return diff
}

func parseCamelot(k string) (int, byte, bool) {
	k = strings.TrimSpace(strings.ToUpper(k))
	if len(k) < 2 || len(k) > 3 {
		return 0, 0, false
	}
	letter := k[len(k)-1]
	if letter != 'A' && letter != 'B' {
		return 0, 0, false
	}
	num, err := strconv.Atoi(k[:len(k)-1])
	if err != nil || num < 1 || num > 12 {
		return 0, 0, false
	}
	return num, letter, true
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// SelectNextTrackIndex picks the index in queue of the next unplayed track according to PlaybackMode.
// Returns -1 when all tracks in the playlist have been played.
func SelectNextTrackIndex(queue []PlaylistTrack, currentIdx int, mode PlaybackMode, currentMeta *TrackMetadata, rng *rand.Rand) int {
	var unplayed []int
	for i, t := range queue {
		if !t.Played && i != currentIdx {
			unplayed = append(unplayed, i)
		}
	}
	if len(unplayed) == 0 {
		return -1
	}

	switch mode {
	case ModeRandom:
		if rng == nil {
			rng = rand.New(rand.NewSource(time.Now().UnixNano()))
		}
		return unplayed[rng.Intn(len(unplayed))]

	case ModeEnergySort:
		// Prefer smooth party energy progression + minimal harmonic-ratio BPM stretch + Camelot key lock.
		if currentMeta == nil {
			sort.Slice(unplayed, func(i, j int) bool {
				ti, tj := queue[unplayed[i]], queue[unplayed[j]]
				if ti.Energy != tj.Energy {
					return ti.Energy < tj.Energy
				}
				return ti.BPM < tj.BPM
			})
			return unplayed[0]
		}
		bestIdx := unplayed[0]
		bestScore := math.MaxFloat64
		for _, idx := range unplayed {
			cand := queue[idx]
			score := 0.0
			if cand.BPM > 0 && currentMeta.BPM > 0 {
				rIn, rOut := SelectHarmonicBeatRatio(currentMeta.BPM, cand.BPM)
				ratio := float64(rIn) / float64(rOut)
				effCandBPM := cand.BPM / ratio
				score += math.Abs(effCandBPM-currentMeta.BPM) * 0.6
				if rIn != rOut {
					score += 1.8 // Gentle preference for 1:1 when stretch is similar, while welcoming clean half/double/3:4 locks
				}
			}
			if cand.Key != "" && currentMeta.Key != "" {
				score += float64(CamelotDistance(currentMeta.Key, cand.Key)) * 2.5
			}
			if cand.Energy > 0 && currentMeta.AvgEnergy > 0 {
				delta := cand.Energy - currentMeta.AvgEnergy
				if delta < -0.1 {
					score += math.Abs(delta) * 12.0
				} else {
					score += math.Abs(delta-0.05) * 6.0
				}
			}
			if score < bestScore {
				bestScore = score
				bestIdx = idx
			}
		}
		return bestIdx

	default: // ModeSequential
		for _, idx := range unplayed {
			if idx > currentIdx {
				return idx
			}
		}
		return unplayed[0]
	}
}
