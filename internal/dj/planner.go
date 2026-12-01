package dj

import (
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BuildMixPlan computes a beatmatched, high-energy transition plan from outgoing to incoming track.
func BuildMixPlan(outDeck DeckID, outgoing, incoming TrackMetadata) MixPlan {
	outBPM := outgoing.BPM
	if outBPM <= 0 {
		outBPM = 124.0
	}
	inBPM := incoming.BPM
	if inBPM <= 0 {
		inBPM = outBPM
	}

	// Use 8 bars (32 beats) on full-length club tracks, 4 bars (16 beats) on shorter tracks.
	bars := 4
	if outgoing.Duration >= 90*time.Second && incoming.Duration >= 90*time.Second {
		bars = 8
	}

	avgBPM := 0.5 * (outBPM + inBPM)
	transDur := time.Duration(float64(bars*4) * (60.0 / avgBPM) * float64(time.Second))

	exitPoint := outgoing.OptimalCueOut
	if exitPoint <= 0 || exitPoint > outgoing.Duration {
		exitPoint = outgoing.Duration - 4*time.Second
	}

	// Trigger mix so the crossfade completes right as the outgoing track hits OptimalCueOut.
	trigger := exitPoint - transDur
	minTrigger := outgoing.OptimalCueIn + 6*time.Second
	if trigger < minTrigger {
		if outgoing.Duration > minTrigger+4*time.Second {
			trigger = minTrigger
		} else {
			trigger = outgoing.OptimalCueIn + (outgoing.Duration-outgoing.OptimalCueIn)/2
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
		if snapped >= outgoing.OptimalCueIn && snapped < outgoing.Duration-2*time.Second {
			trigger = snapped
		}
	}

	return MixPlan{
		OutgoingTrackID: outgoing.ID,
		IncomingTrackID: incoming.ID,
		OutgoingDeck:    outDeck,
		IncomingDeck:    outDeck.Other(),
		TriggerTime:     trigger,
		IncomingStart:   incoming.OptimalCueIn,
		TargetBPM:       math.Round(outBPM*10) / 10,
		TransitionBars:  bars,
	}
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
