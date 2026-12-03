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

// BuildMixPlanWithStrategy computes a beatmatched transition plan tailored to the selected CueStrategy:
//   - StrategyConservative: classic energy-threshold cue-in/out & midpoint bass swap.
//   - StrategyKeepTheBeat: always cues in/out on sustained rhythmic beat sections (never no-beat phases).
//   - StrategyMashup: keeps outgoing track's beat while layering incoming track's voice/melody,
//     aligning incoming BeatCueIn to BeatSwapProgress to phase the beat in at the right section.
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

	// Outgoing grid ramps smoothly from outBPM -> inBPM/ratio while incoming stays locked at ratio * curOutBPM.
	outEndBPM := inBPM / ratio
	avgOutBPM := 0.5 * (outBPM + outEndBPM)
	inBeatSec := 60.0 / inBPM

	outStart := outgoing.CueInForStrategy(strategy)
	exitPoint := outgoing.CueOutForStrategy(strategy)
	if exitPoint <= 0 || exitPoint > outgoing.Duration {
		exitPoint = outgoing.Duration - 4*time.Second
	}

	// Select transition phrase length based on strategy, track durations, and harmonic bar cycle.
	bars := 4
	switch strategy {
	case StrategyMashup:
		if outgoing.Duration >= 90*time.Second && incoming.Duration >= 90*time.Second {
			bars = 12
		} else if ratioOut == 3 {
			bars = 6
		} else {
			bars = 8
		}
		// Ensure the mashup transition fits comfortably inside the outgoing track's beat window.
		playable := exitPoint - outStart - 6*time.Second
		minBars := 4
		if ratioOut == 3 {
			minBars = 3
		}
		for bars > minBars {
			candDur := time.Duration(float64(bars*4) * (60.0 / avgOutBPM) * float64(time.Second))
			if candDur <= playable {
				break
			}
			if ratioOut == 3 {
				if bars > 9 {
					bars = 9
				} else if bars > 6 {
					bars = 6
				} else {
					bars = 3
				}
			} else {
				if bars > 8 {
					bars = 8
				} else if bars > 6 {
					bars = 6
				} else {
					bars = 4
				}
			}
		}
	default:
		// Use 8 bars (32 beats) on full-length club tracks, 4 bars (16 beats) on shorter tracks.
		// For 3-bar harmonic cycles (4:3 or 2:3), align to 6 or 9 bars so both decks land on shared bar downbeats.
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

	transDur := time.Duration(float64(bars*4) * (60.0 / avgOutBPM) * float64(time.Second))

	// Trigger mix so the crossfade completes right as the outgoing track hits exitPoint.
	trigger := exitPoint - transDur
	minTrigger := outStart + 6*time.Second
	if trigger < minTrigger {
		if outgoing.Duration > minTrigger+4*time.Second {
			trigger = minTrigger
		} else {
			trigger = outStart + (outgoing.Duration-outStart)/2
		}
	}

	// Snap TriggerTime to outgoing track's beat grid for crisp phrase alignment.
	beatDur := time.Duration(60.0 / outBPM * float64(time.Second))
	if beatDur > 0 {
		n := math.Round(float64(trigger-outgoing.FirstBeatOffset) / float64(beatDur))
		if n < 0 {
			n = 0
		}
		snapped := outgoing.FirstBeatOffset + time.Duration(n)*beatDur
		if snapped >= outStart && snapped < outgoing.Duration-2*time.Second {
			trigger = snapped
		}
	}

	// Determine incoming cue-in timestamp and beat-swap progress.
	inStart := incoming.CueInForStrategy(strategy)
	beatSwapProgress := 0.50

	if strategy == StrategyMashup {
		inBeatStart := incoming.CueInForStrategy(StrategyKeepTheBeat)
		inStart = inBeatStart
		beatSwapProgress = 0.65

		if inBeatStart > incoming.MelodyCueIn {
			availLeadSec := (inBeatStart - incoming.MelodyCueIn).Seconds()
			rawLeadBeats := math.Round(availLeadSec / inBeatSec)
			// Total incoming beats elapsed during the transition accounts for harmonic beat ratio.
			inTotalBeats := float64(bars*4) * ratio
			maxLeadBeats := math.Floor(inTotalBeats * 0.75)
			if maxLeadBeats >= 4 {
				maxLeadBeats = math.Floor(maxLeadBeats/4.0) * 4.0
			}
			if rawLeadBeats >= 2 && maxLeadBeats >= 2 {
				leadBeats := math.Min(rawLeadBeats, maxLeadBeats)
				if leadBeats >= 4 {
					leadBeats = math.Floor(leadBeats/4.0) * 4.0
				}
				leadDur := time.Duration(leadBeats * inBeatSec * float64(time.Second))
				candStart := inBeatStart - leadDur
				if candStart < 0 {
					candStart = 0
				}
				inStart = candStart
				p := progressForBeatFraction(leadBeats/inTotalBeats, outBPM, outEndBPM)
				if p < 0.40 {
					p = 0.40
				} else if p > 0.80 {
					p = 0.80
				}
				beatSwapProgress = math.Round(p*1000) / 1000
			}
		}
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

// progressForBeatFraction solves for wall-clock transition progress p in [0, 1] at which
// targetFrac of the transition's total beats have elapsed under a linear BPM ramp from outBPM to inBPM.
func progressForBeatFraction(targetFrac, outBPM, inBPM float64) float64 {
	if targetFrac <= 0 {
		return 0
	}
	if targetFrac >= 1 {
		return 1
	}
	d := inBPM - outBPM
	avg := 0.5 * (outBPM + inBPM)
	if math.Abs(d) < 1e-6 || avg <= 0 {
		return targetFrac
	}
	disc := outBPM*outBPM + 2.0*d*targetFrac*avg
	if disc < 0 {
		return targetFrac
	}
	p := (-outBPM + math.Sqrt(disc)) / d
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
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
