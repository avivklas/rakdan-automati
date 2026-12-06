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

// BuildMixPlanWithStrategy computes a beatmatched transition plan tailored to the selected CueStrategy:
//   - StrategyConservative: classic energy-threshold cue-in/out & midpoint bass swap.
//   - StrategyKeepTheBeat: always cues in/out on sustained rhythmic beat sections (never no-beat phases).
//   - StrategyMashup: keeps outgoing track's beat while layering incoming track's voice/melody,
//     aligning incoming BeatCueIn to BeatSwapProgress to phase the beat in at the right section.
//
// When analyzed energy/beat/melody curves or structural segments are available, it searches candidate
// outgoing exit points, incoming entry points, and bar lengths to find the cleanest, least vocal-clashing,
// phrase-aligned mix point where a snappy transition can land cleanly after imperceptible tempo pre-ramping.
//
// When the BPM gap exceeds ±11%, it automatically selects a harmonic beat ratio (e.g. 3:4, 4:3,
// 2:3, 3:2, 1:2, 2:1) so bars lock cleanly without chipmunk or slow-motion tempo distortion.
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
	outBeatDur := time.Duration(outBeatSec * float64(time.Second))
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

	// When rich structural/spectral curves are present, actively search for the cleanest,
	// snappiest, lowest-vocal-clash mix point across candidate exits, entries, and bar counts.
	if hasStructuralData(outgoing) || hasStructuralData(incoming) {
		if opt, ok := findOptimalMixPoint(outDeck, outgoing, incoming, strategy, outBPM, inBPM, ratioIn, ratioOut, outStart, exitPoint, inBeatStart, availLeadBeats); ok {
			return opt
		}
	}

	// Deterministic baseline path when structural curves are absent (e.g. lightweight metadata).
	bars := 4
	switch strategy {
	case StrategyMashup:
		if ratioOut == 3 {
			if availLeadBeats >= 10.5*ratio && availLeadBeats < 22.5*ratio {
				bars = 3
			} else {
				bars = 6
			}
		} else if outgoing.Duration >= 90*time.Second && incoming.Duration >= 90*time.Second && availLeadBeats >= 28.0*ratio {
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
	trigger = snapTimeToBeat(trigger, outgoing.FirstBeatOffset, outBeatDur, outStart, outgoing.Duration-2*time.Second)

	inStart := incoming.CueInForStrategy(strategy)
	beatSwapProgress := 0.50

	if strategy == StrategyMashup {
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
	}

	return MixPlan{
		OutgoingTrackID:  outgoing.ID,
		IncomingTrackID:  incoming.ID,
		OutgoingDeck:     outDeck,
		IncomingDeck:     outDeck.Other(),
		Strategy:         strategy,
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
	return m.Duration > 0 && (len(m.EnergyCurve) > 0 || len(m.BeatCurve) > 0 || len(m.MelodyCurve) > 0 || len(m.Segments) > 0)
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

	// Candidate transition lengths (multiples of 3 for 3-bar harmonic ratios).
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

	// Define search window for outgoing exit points: late playable region of the track.
	maxBack := time.Duration(float64(playableBody) * 0.35)
	if outgoing.Duration >= 90*time.Second {
		if maxBack > 48*time.Second {
			maxBack = 48 * time.Second
		}
	} else if maxBack > 16*time.Second {
		maxBack = 16 * time.Second
	}
	earliestExit := exitPoint - maxBack
	minPlaythroughExit := outStart + time.Duration(float64(playableBody)*0.55)
	if earliestExit < minPlaythroughExit {
		earliestExit = minPlaythroughExit
	}
	if earliestExit > exitPoint {
		earliestExit = exitPoint
	}

	candExits := collectOutgoingExitCandidates(outgoing, exitPoint, earliestExit, outStart, outBeatDur, outBarDur, ratioOut)
	keyDist := CamelotDistance(outgoing.Key, incoming.Key)
	preLeadDur := PreRampLeadDuration(outBPM, inBPM, ratioIn, ratioOut)
	minTrigger := outStart + 6*time.Second
	maxExitAllowed := outgoing.Duration - 1*time.Second
	if strategy == StrategyKeepTheBeat || strategy == StrategyMashup {
		if exitPoint+outBeatDur < maxExitAllowed {
			maxExitAllowed = exitPoint + outBeatDur
		}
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
			trigger = snapTimeToBeat(trigger, outgoing.FirstBeatOffset, outBeatDur, minTrigger, outgoing.Duration-2*time.Second)
			actualExit := trigger + outTransDur
			if actualExit > maxExitAllowed || trigger < minTrigger {
				continue
			}

			// Evaluate outgoing spectral & structural features once per (bars, candExit).
			outMel, _, hasOutMel := curveRangeStats(outgoing.MelodyCurve, outgoing.Duration, trigger, actualExit)
			outBeat, minOutBeat, hasOutBeat := curveRangeStats(outgoing.BeatCurve, outgoing.Duration, trigger, actualExit)
			outMelBefore, _, hasOutMelBefore := curveRangeStats(outgoing.MelodyCurve, outgoing.Duration, trigger-4*time.Second, trigger)
			outEnergyBefore, _, hasOutEnergy := curveRangeStats(outgoing.EnergyCurve, outgoing.Duration, actualExit-4*time.Second, actualExit)
			outEnergyAfter, _, _ := curveRangeStats(outgoing.EnergyCurve, outgoing.Duration, actualExit, actualExit+4*time.Second)

			outBoundaryScore := 0.0
			if isPeakSegmentEnd(outgoing.Segments, actualExit, 1500*time.Millisecond) {
				outBoundaryScore += 2.0
			}
			if hasOutEnergy && outEnergyBefore-outEnergyAfter >= 0.15 {
				outBoundaryScore += 1.4
			}
			if hasOutMel && hasOutMelBefore && outMelBefore-outMel >= 0.18 {
				outBoundaryScore += 1.2
			}
			// Bonus for aligning trigger to a bar or 4-bar phrase relative to outgoing cue-in.
			if outBeatDur > 0 {
				relBeats := float64(trigger-outStart) / float64(outBeatDur)
				barDist := math.Abs(relBeats/4.0 - math.Round(relBeats/4.0))
				phraseDist := math.Abs(relBeats/16.0 - math.Round(relBeats/16.0))
				if phraseDist <= 0.08 {
					outBoundaryScore += 0.55
				} else if barDist <= 0.08 {
					outBoundaryScore += 0.35
				}
			}

			for _, candIn := range inCandidates {
				if candIn.start < 0 || candIn.start+inTransDur > incoming.Duration-1*time.Second {
					continue
				}

				inMel, _, hasInMel := curveRangeStats(incoming.MelodyCurve, incoming.Duration, candIn.start, candIn.start+inTransDur)
				inBeat, _, hasInBeat := curveRangeStats(incoming.BeatCurve, incoming.Duration, candIn.dropPoint, candIn.dropPoint+4*time.Second)
				inBeatBefore, _, _ := curveRangeStats(incoming.BeatCurve, incoming.Duration, candIn.dropPoint-3*time.Second, candIn.dropPoint)
				inEnergyAfter, _, hasInEnergy := curveRangeStats(incoming.EnergyCurve, incoming.Duration, candIn.dropPoint, candIn.dropPoint+4*time.Second)
				inEnergyBefore, _, _ := curveRangeStats(incoming.EnergyCurve, incoming.Duration, candIn.dropPoint-3*time.Second, candIn.dropPoint)

				score := outBoundaryScore
				boundaryScore := outBoundaryScore

				// 1. Incoming drop / section start alignment.
				if isPeakSegmentStart(incoming.Segments, candIn.dropPoint, 1500*time.Millisecond) {
					score += 1.3
					boundaryScore += 1.3
				}
				if (hasInBeat && candIn.dropPoint >= 2*time.Second && inBeat-inBeatBefore >= 0.25) ||
					(hasInEnergy && candIn.dropPoint >= 2*time.Second && inEnergyAfter-inEnergyBefore >= 0.18) {
					score += 1.3
					boundaryScore += 1.3
				}

				// 2. Vocal/melody cleanliness & harmonic clash avoidance.
				clashWeight := 3.0
				if keyDist >= 2 {
					clashWeight = 4.2
				} else if keyDist == 0 {
					clashWeight = 2.2
				}
				effOutMel := 0.45
				if hasOutMel {
					effOutMel = outMel
				}
				effInMel := 0.45
				if hasInMel {
					effInMel = inMel
				}

				if strategy == StrategyMashup {
					if hasOutMel {
						score += 2.4 * (1.0 - outMel)
					}
					if hasOutMel && hasInMel {
						score -= clashWeight * outMel * inMel
					}
					if candIn.alignedToDrop {
						score += 2.2
						if hasInMel {
							score += 1.4 * inMel
						}
					}
				} else {
					if hasOutMel {
						score += 1.8 * (1.0 - outMel)
					}
					if hasInMel {
						score += 1.2 * (1.0 - inMel)
					}
					if hasOutMel && hasInMel {
						score -= clashWeight * outMel * inMel
					}
				}

				// 3. Rhythmic beat continuity.
				if strategy == StrategyKeepTheBeat || strategy == StrategyMashup {
					if hasOutBeat {
						score += 1.6 * outBeat
						if outBeat < 0.28 {
							score -= 4.5
						}
						if minOutBeat < 0.20 {
							score -= 3.0
						}
					}
					if hasInBeat {
						score += 1.4 * inBeat
						if inBeat < 0.28 {
							score -= 4.5
						}
					}
				} else {
					if hasOutBeat {
						score += 0.8 * outBeat
					}
					if hasInBeat {
						score += 0.8 * inBeat
					}
				}

				// 4. Snappy transition best-effort preference.
				cleanPoint := boundaryScore >= 1.5 || (hasOutMel && outMel <= 0.35)
				clashing := keyDist >= 2 || (effOutMel >= 0.50 && effInMel >= 0.50)

				if strategy == StrategyMashup {
					switch {
					case bars <= 3:
						if candIn.alignedToDrop || cleanPoint || clashing {
							score += 1.15
						} else {
							score += 0.5
						}
					case bars <= 6:
						score += 1.0
					default:
						score += 0.25
					}
				} else {
					switch {
					case bars <= 3:
						if cleanPoint && (clashing || boundaryScore >= 2.2) {
							score += 1.45
						} else if cleanPoint {
							score += 0.95
						} else {
							score -= 0.4
						}
					case bars <= 6:
						score += 1.1
					default:
						if !clashing && (!hasOutMel || outMel <= 0.30) && (!hasInMel || inMel <= 0.30) {
							score += 0.85
						} else {
							score -= 0.55
						}
					}
				}

				// 5. Pre-ramp runway readiness so tempo alignment completes imperceptibly before trigger.
				if preLeadDur > 0 {
					availRunway := trigger - outStart
					if availRunway >= preLeadDur {
						score += 0.8
					} else if availRunway > 0 {
						score -= 1.2 * (1.0 - availRunway.Seconds()/preLeadDur.Seconds())
					} else {
						score -= 1.5
					}
				}

				// 6. Gentle preference for playing near exitPoint and not skipping far into incoming.
				if maxBack > 0 && exitPoint > actualExit {
					fracBack := math.Min(1.0, (exitPoint-actualExit).Seconds()/maxBack.Seconds())
					score -= 0.55 * fracBack
				}
				score -= candIn.skipPenalty

				if !found || score > bestScore {
					found = true
					bestScore = score
					swapProg := 0.50
					if strategy == StrategyMashup {
						swapProg = mashupBeatSwapProgress(bars)
					}
					bestPlan = MixPlan{
						OutgoingTrackID:  outgoing.ID,
						IncomingTrackID:  incoming.ID,
						OutgoingDeck:     outDeck,
						IncomingDeck:     outDeck.Other(),
						Strategy:         strategy,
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

func collectOutgoingExitCandidates(
	outgoing TrackMetadata,
	exitPoint, earliestExit, outStart, outBeatDur, outBarDur time.Duration,
	ratioOut int,
) []time.Duration {
	var raw []time.Duration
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

	// 1. Default exit point is always candidate #1.
	add(exitPoint)

	// 2. Structural segment boundaries (end of peak, start of outro/low_energy).
	for _, seg := range outgoing.Segments {
		segEnd := seg.Start + seg.Duration
		if seg.Type == "peak" {
			add(snapTimeToBeat(segEnd, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
		}
		if seg.Type == "outro" || seg.Type == "low_energy" {
			add(snapTimeToBeat(seg.Start, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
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
			add(snapTimeToBeat(ts, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
		}
	}

	// 4. Local vocal/melody drop-offs: if outgoing vocals drop into an instrumental pocket,
	// add exit points 2 and 4 bars after the drop so a snappy mix fits inside the clean pocket.
	if len(outgoing.MelodyCurve) >= 4 && outgoing.Duration > 0 {
		n := len(outgoing.MelodyCurve)
		for i := 1; i < n-1; i++ {
			if outgoing.MelodyCurve[i-1] >= 0.50 && outgoing.MelodyCurve[i] <= 0.35 {
				dropTS := time.Duration(float64(i) / float64(n-1) * float64(outgoing.Duration))
				add(snapTimeToBeat(dropTS+2*outBarDur, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
				add(snapTimeToBeat(dropTS+4*outBarDur, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
			}
		}
	}

	// 5. Local steep energy drop-offs.
	if len(outgoing.EnergyCurve) >= 4 && outgoing.Duration > 0 {
		n := len(outgoing.EnergyCurve)
		for i := 1; i < n-1; i++ {
			if outgoing.EnergyCurve[i-1]-outgoing.EnergyCurve[i+1] >= 0.18 {
				dropTS := time.Duration(float64(i) / float64(n-1) * float64(outgoing.Duration))
				add(snapTimeToBeat(dropTS, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
			}
		}
	}

	// 6. Musical phrase grid anchored at outStart (4-bar phrases, or 3-bar for 3-bar harmonic ratios)
	// so even if exitPoint is mid-phrase, true phrase boundaries are evaluated as mix exits.
	phraseBars := 4
	if ratioOut == 3 {
		phraseBars = 3
	}
	phraseDur := outBarDur * time.Duration(phraseBars)
	if phraseDur > 0 && exitPoint > outStart {
		firstK := int(math.Ceil(float64(earliestExit-outStart) / float64(phraseDur)))
		if firstK < 1 {
			firstK = 1
		}
		for k := firstK; ; k++ {
			ts := outStart + time.Duration(k)*phraseDur
			if ts > exitPoint+outBeatDur {
				break
			}
			add(snapTimeToBeat(ts, outgoing.FirstBeatOffset, outBeatDur, earliestExit, exitPoint+outBeatDur))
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

	maxEarlySearch := time.Duration(float64(incoming.Duration) * 0.30)
	if maxEarlySearch > 45*time.Second {
		maxEarlySearch = 45 * time.Second
	}

	switch strategy {
	case StrategyMashup:
		inMashupBeats := float64(bars*4) * ratio
		// 1. Primary vocal lead-in aligned so incoming beat hits right on the sharp drop.
		if availLeadBeats >= inMashupBeats-1.5 && inMashupBeats >= 4.0 {
			start := inBeatStart - inTransDur
			if start < 0 {
				start = 0
			}
			add(incomingMixCandidate{
				start:         start,
				dropPoint:     inBeatStart,
				alignedToDrop: true,
				skipPenalty:   0,
			})
		}
		// 2. Direct BeatCueIn entry fallback.
		add(incomingMixCandidate{
			start:         inBeatStart,
			dropPoint:     inBeatStart + inTransDur,
			alignedToDrop: false,
			skipPenalty:   0.25,
		})
		// 3. Early breakdown -> peak drop inside the first 30% of the track.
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
			preMel, _, hasMel := curveRangeStats(incoming.MelodyCurve, incoming.Duration, candStart, seg.Start)
			if (!hasBeat || (preBeat < 0.35 && dropBeat >= 0.45)) && (!hasMel || preMel >= 0.22) {
				add(incomingMixCandidate{
					start:         candStart,
					dropPoint:     seg.Start,
					alignedToDrop: true,
					skipPenalty:   0.45,
				})
			}
		}

	case StrategyKeepTheBeat:
		// 1. Primary BeatCueIn (strictly maintains beat).
		add(incomingMixCandidate{
			start:       inBeatStart,
			dropPoint:   inBeatStart,
			skipPenalty: 0,
		})
		// 2. First peak segment after BeatCueIn (only if beat is sustained there).
		for _, seg := range incoming.Segments {
			if seg.Type == "peak" && seg.Start > inBeatStart+time.Second && seg.Start <= inBeatStart+24*time.Second && seg.Start <= maxEarlySearch {
				b, _, hasB := curveRangeStats(incoming.BeatCurve, incoming.Duration, seg.Start, seg.Start+4*time.Second)
				if !hasB || b >= 0.35 {
					snapped := snapTimeToBeat(seg.Start, incoming.FirstBeatOffset, inBeatDur, inBeatStart, incoming.Duration-4*time.Second)
					add(incomingMixCandidate{
						start:       snapped,
						dropPoint:   snapped,
						skipPenalty: 0.45,
					})
				}
				break
			}
		}
		// 3. Bar-aligned pockets 2..8 bars after BeatCueIn where beat stays solid (to avoid immediate vocal clash).
		if inBarDur > 0 {
			for _, offBars := range []int{2, 4, 6, 8} {
				cand := inBeatStart + time.Duration(offBars)*inBarDur
				if cand > inBeatStart+20*time.Second || cand > maxEarlySearch {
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
				snapped := snapTimeToBeat(seg.Start, incoming.FirstBeatOffset, inBeatDur, 0, incoming.Duration-4*time.Second)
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
			// Extra clean if followed by outro, low_energy, build, or end of track.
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
		// Prefer smooth energy progression + close BPM + Camelot harmonic compatibility.
		if currentMeta == nil {
			// Start with lowest energy/BPM analyzed track to build up the party arc.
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
				score += math.Abs(cand.BPM-currentMeta.BPM) * 0.6
			}
			if cand.Key != "" && currentMeta.Key != "" {
				score += float64(CamelotDistance(currentMeta.Key, cand.Key)) * 2.5
			}
			if cand.Energy > 0 && currentMeta.AvgEnergy > 0 {
				// Slight preference for maintaining or gently raising energy.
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
		// Pick first unplayed track after currentIdx, wrapping around if needed.
		for _, idx := range unplayed {
			if idx > currentIdx {
				return idx
			}
		}
		return unplayed[0]
	}
}
