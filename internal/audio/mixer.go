package audio

import (
	"context"
	"math"
	"sync"
	"time"

	"rakdan-automati/internal/dj"
)

const mixerBlockFrames = 512

// MixerEventType describes lifecycle events emitted by AudioMixer to DJController.
type MixerEventType string

const (
	EventMixStarted   MixerEventType = "mix_started"
	EventMixCompleted MixerEventType = "mix_completed"
	EventTrackEnded   MixerEventType = "track_ended"
)

// MixerEvent is sent asynchronously from the real-time AudioMixer goroutine to DJController.
type MixerEvent struct {
	Type            MixerEventType
	ActiveDeck      dj.DeckID
	FinishedTrackID string
	IncomingTrackID string
}

type deckRuntime struct {
	id         dj.DeckID
	buffer     *Buffer
	meta       *dj.TrackMetadata
	cueStart   time.Duration
	pos        float64
	playing    bool
	tempoRatio float64
	autoGain   float64
	volume     float64
	eq         dj.EQBandLevels
	filterPos  float64
	eqFilter   *ThreeBandEQ
	djFilter   *StereoDJFilter
	liveRMS    float64
	analyzing  bool
}

func newDeckRuntime(id dj.DeckID, sampleRate int) *deckRuntime {
	return &deckRuntime{
		id:         id,
		tempoRatio: 1.0,
		autoGain:   1.0,
		volume:     1.0,
		eq:         dj.EQBandLevels{Low: 1, Mid: 1, High: 1},
		eqFilter:   NewThreeBandEQ(sampleRate),
		djFilter:   NewStereoDJFilter(sampleRate),
	}
}

func (d *deckRuntime) resetUnity() {
	d.tempoRatio = 1.0
	d.volume = 1.0
	d.filterPos = 0.0
	d.eq = dj.EQBandLevels{Low: 1, Mid: 1, High: 1}
}

func (d *deckRuntime) beatAndBarState() (beatPhase float64, beatInBar int) {
	if d.buffer == nil || d.meta == nil || d.meta.BPM <= 0 {
		return 0, 0
	}
	posDur := d.buffer.DurationForFrame(d.pos)
	if len(d.meta.BeatGrid) >= 2 || d.meta.BarOffset > 0 {
		_, bp, bib, _ := d.meta.BeatAndBarPhaseAt(posDur)
		return bp, bib + 1
	}
	beatSec := 60.0 / d.meta.BPM
	posSec := d.pos / float64(d.buffer.SampleRate)
	rel := (posSec - d.meta.FirstBeatOffset.Seconds()) / beatSec
	whole := int(math.Floor(rel))
	frac := rel - float64(whole)
	if frac < 0 {
		frac += 1.0
	}
	bib := ((whole % 4) + 4) % 4
	return frac, bib + 1
}

func (d *deckRuntime) beatPhase() float64 {
	bp, _ := d.beatAndBarState()
	return bp
}

func (d *deckRuntime) snapshot() dj.DeckSnapshot {
	bp, bib := d.beatAndBarState()
	snap := dj.DeckSnapshot{
		ID:         d.id,
		Playing:    d.playing,
		TempoRatio: math.Round(d.tempoRatio*1000) / 1000,
		Volume:     math.Round(d.volume*1000) / 1000,
		EQ: dj.EQBandLevels{
			Low:  math.Round(d.eq.Low*1000) / 1000,
			Mid:  math.Round(d.eq.Mid*1000) / 1000,
			High: math.Round(d.eq.High*1000) / 1000,
		},
		FilterPos: math.Round(d.filterPos*1000) / 1000,
		LiveRMS:   math.Round(d.liveRMS*1000) / 1000,
		BeatPhase: math.Round(bp*1000) / 1000,
		BeatInBar: bib,
		Analyzing: d.analyzing,
	}
	if d.meta != nil {
		mCopy := *d.meta
		snap.Track = &mCopy
		snap.EffectiveBPM = math.Round(d.meta.BPM*d.tempoRatio*10) / 10
		snap.Duration = d.meta.Duration
	}
	if d.buffer != nil {
		snap.Position = d.buffer.DurationForFrame(d.pos)
		if snap.Duration == 0 {
			snap.Duration = d.buffer.Duration()
		}
	}
	return snap
}

type activeTransition struct {
	plan          dj.MixPlan
	style         dj.TransitionStyle
	outDeck       dj.DeckID
	inDeck        dj.DeckID
	outNaturalBPM float64
	inNaturalBPM  float64
	beatRatio     float64 // Harmonic ratio inBeats/outBeats (e.g., 1.0, 0.75 for 3:4, 0.5 for 1:2)
	curOutBPM     float64 // Live rate-limited outgoing effective BPM during transition
	phaseTrim     float64 // Subtle BeatGrid PLL phase-lock trim in [0.9965, 1.0035]
	echoSend      float64 // Live outgoing dub echo send [0..1]
	totalBeats    float64 // Total musical outgoing beats spanning the transition
	elapsedBeats  float64 // Elapsed musical outgoing beats so far
}

// MixerTelemetry holds a point-in-time snapshot of the real-time audio engine.
type MixerTelemetry struct {
	State        dj.EngineState
	ActiveDeck   dj.DeckID
	Crossfader   float64
	MixProgress  float64
	DeckA        dj.DeckSnapshot
	DeckB        dj.DeckSnapshot
	ArmedPlan    *dj.MixPlan
	MasterRMS    float64
	MasterVolume float64
	Muted        bool
}

// AudioMixer runs the real-time dual-deck mixing loop, handling sample-accurate
// cue triggering, bar-downbeat phase alignment, tempo-matching, resonant DJ filtering,
// tempo-synced dub echo tails, and party EQ transitions.
type AudioMixer struct {
	mu                sync.RWMutex
	sampleRate        int
	sink              OutputSink
	events            chan MixerEvent
	deckA             *deckRuntime
	deckB             *deckRuntime
	dubEcho           *StereoDubEcho
	activeDeck        dj.DeckID
	paused            bool
	crossfader        float64 // 0.0 = Deck A, 1.0 = Deck B
	masterVolume      float64 // 0.0 to 1.0 UI volume
	muted             bool
	currentMasterGain float64 // Smoothed linear gain applied per sample
	masterRMS         float64
	armedPlan         *dj.MixPlan
	transition        *activeTransition
}

func volumeToGain(vol float64, muted bool) float64 {
	if muted || vol <= 0 {
		return 0
	}
	if vol >= 1 {
		return 1
	}
	// Smooth perceptual audio taper so 50% feels naturally half-loud on speakers.
	return math.Pow(vol, 1.8)
}

func clampTempoRatio(r float64) float64 {
	if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
		return 1.0
	}
	if r < 0.84 {
		return 0.84
	}
	if r > 1.18 {
		return 1.18
	}
	return r
}

func sampleNormalizedCurve(curve []float64, dur time.Duration, posSec float64, fallback float64) float64 {
	if len(curve) == 0 || dur <= 0 {
		return fallback
	}
	durSec := dur.Seconds()
	if durSec <= 0 {
		return fallback
	}
	frac := posSec / durSec
	if frac <= 0 {
		return clamp01(curve[0])
	}
	if frac >= 1 {
		return clamp01(curve[len(curve)-1])
	}
	fIdx := frac * float64(len(curve)-1)
	i0 := int(math.Floor(fIdx))
	i1 := i0 + 1
	if i1 >= len(curve) {
		return clamp01(curve[len(curve)-1])
	}
	t := fIdx - float64(i0)
	return clamp01(curve[i0]*(1.0-t) + curve[i1]*t)
}

// melodyLevelAt samples the track's normalized vocal/melody curve at posSec in [0, 1] for pitch-slew protection.
func melodyLevelAt(meta *dj.TrackMetadata, posSec float64) float64 {
	if meta == nil {
		return 0.5
	}
	if len(meta.MelodyCurve) > 0 {
		m := sampleNormalizedCurve(meta.MelodyCurve, meta.Duration, posSec, 0.5)
		if len(meta.VocalCurve) > 0 {
			v := sampleNormalizedCurve(meta.VocalCurve, meta.Duration, posSec, 0.0)
			if v > m {
				return v
			}
		}
		return m
	}
	if len(meta.VocalCurve) > 0 {
		return sampleNormalizedCurve(meta.VocalCurve, meta.Duration, posSec, 0.5)
	}
	return 0.5
}

// vocalLevelAt samples the track's dedicated sustained tonal vocal presence at posSec in [0, 1] for EQ vocal-pocket carving.
func vocalLevelAt(meta *dj.TrackMetadata, posSec float64) float64 {
	if meta == nil {
		return 0.25
	}
	return sampleNormalizedCurve(meta.EffectiveVocalCurve(), meta.Duration, posSec, 0.25)
}

// tempoSlewRatePerSec returns the maximum fractional tempo/pitch change rate (|d(ln(ratio))/dt|)
// allowed for the current audible melody/vocal presence so pitch drift never distracts listeners.
func tempoSlewRatePerSec(melodyPresence float64) float64 {
	if melodyPresence <= 0.15 {
		return dj.MaxTempoSlewPerSec
	}
	if melodyPresence >= 0.70 {
		return dj.MelodyTempoSlewPerSec
	}
	t := (melodyPresence - 0.15) / (0.70 - 0.15)
	return dj.MaxTempoSlewPerSec + (dj.MelodyTempoSlewPerSec-dj.MaxTempoSlewPerSec)*t
}

// slewByFactor advances current multiplicatively toward target by at most maxFactor (> 1),
// guaranteeing a strict constant-cents-per-second pitch/tempo rate limit.
func slewByFactor(current, target, maxFactor float64) float64 {
	if current <= 0 || target <= 0 || maxFactor <= 1.0 {
		return target
	}
	if target > current {
		next := current * maxFactor
		if next > target {
			return target
		}
		return next
	}
	if target < current {
		next := current / maxFactor
		if next < target {
			return target
		}
		return next
	}
	return target
}

// NewAudioMixer constructs a dual-deck AudioMixer targeting the provided OutputSink.
func NewAudioMixer(sampleRate int, sink OutputSink) *AudioMixer {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if sink == nil {
		sink = NewClockedNullSink(sampleRate, DefaultChannels, false)
	}
	const defaultMasterVol = 0.85
	return &AudioMixer{
		sampleRate:        sampleRate,
		sink:              sink,
		events:            make(chan MixerEvent, 16),
		deckA:             newDeckRuntime(dj.DeckA, sampleRate),
		deckB:             newDeckRuntime(dj.DeckB, sampleRate),
		dubEcho:           NewStereoDubEcho(sampleRate),
		activeDeck:        dj.DeckA,
		paused:            true,
		crossfader:        0.0,
		masterVolume:      defaultMasterVol,
		currentMasterGain: volumeToGain(defaultMasterVol, false),
	}
}

// Events returns the channel delivering transition/playback lifecycle events to DJController.
func (m *AudioMixer) Events() <-chan MixerEvent {
	return m.events
}

func (m *AudioMixer) deckLocked(id dj.DeckID) *deckRuntime {
	if id == dj.DeckB {
		return m.deckB
	}
	return m.deckA
}

// SetDeckAnalyzing marks whether the standby deck is currently being analyzed in background.
func (m *AudioMixer) SetDeckAnalyzing(id dj.DeckID, analyzing bool) {
	m.mu.Lock()
	m.deckLocked(id).analyzing = analyzing
	m.mu.Unlock()
}

// LoadDeck loads a pre-fetched PCM buffer and analyzed metadata onto the specified deck,
// positioning the playhead at cueStart (e.g. OptimalCueIn).
func (m *AudioMixer) LoadDeck(id dj.DeckID, meta dj.TrackMetadata, buf *Buffer, cueStart time.Duration, autoPlay bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	d := m.deckLocked(id)
	mCopy := meta
	d.meta = &mCopy
	d.buffer = buf
	d.cueStart = cueStart
	d.analyzing = false
	d.autoGain = ComputeAutoGain(&mCopy)
	d.eqFilter.Reset()
	d.djFilter.Reset()
	d.resetUnity()
	if buf != nil {
		d.pos = buf.FrameForDuration(cueStart)
	} else {
		d.pos = 0
	}
	d.playing = autoPlay
	if autoPlay {
		m.activeDeck = id
		m.paused = false
		if id == dj.DeckA {
			m.crossfader = 0.0
		} else {
			m.crossfader = 1.0
		}
	}
}

// ArmMixPlan registers the upcoming MixPlan so the mixer triggers it sample-accurately
// when the active deck reaches plan.TriggerTime.
func (m *AudioMixer) ArmMixPlan(plan *dj.MixPlan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if plan == nil {
		m.armedPlan = nil
		return
	}
	pCopy := *plan
	m.armedPlan = &pCopy
}

// Play resumes audio playback on the active deck (or active transition).
func (m *AudioMixer) Play() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = false
	active := m.deckLocked(m.activeDeck)
	if active.buffer != nil {
		active.playing = true
	}
	if m.transition != nil {
		m.deckLocked(m.transition.inDeck).playing = true
	}
}

// Pause suspends audio output without losing deck positions or transition state.
func (m *AudioMixer) Pause() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = true
}

// Stop halts both decks and clears any armed or running transition.
func (m *AudioMixer) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = true
	m.armedPlan = nil
	m.transition = nil
	m.dubEcho.Reset()
	m.deckA.playing = false
	m.deckB.playing = false
	m.deckA.liveRMS = 0
	m.deckB.liveRMS = 0
	m.masterRMS = 0
}

// SetMasterVolume sets the master output volume in [0.0, 1.0] (unmuting if vol > 0).
func (m *AudioMixer) SetMasterVolume(vol float64) {
	if vol < 0 {
		vol = 0
	} else if vol > 1 {
		vol = 1
	}
	m.mu.Lock()
	m.masterVolume = math.Round(vol*1000) / 1000
	if vol > 0 {
		m.muted = false
	}
	m.mu.Unlock()
}

// SetMuted toggles master output mute without losing the saved volume level.
func (m *AudioMixer) SetMuted(muted bool) {
	m.mu.Lock()
	m.muted = muted
	m.mu.Unlock()
}

// TriggerMixNow immediately begins the armed MixPlan (or transitions to the standby deck)
// on the next audio block, aligned bar-downbeat to bar-downbeat.
func (m *AudioMixer) TriggerMixNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.transition != nil {
		return false
	}
	if m.armedPlan == nil {
		return false
	}
	return m.startTransitionLocked(*m.armedPlan)
}

// ForceSwapToStandby immediately cuts to the standby deck at its OptimalCueIn (used for Skip).
func (m *AudioMixer) ForceSwapToStandby() (dj.DeckID, string, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	outDeck := m.deckLocked(m.activeDeck)
	inID := m.activeDeck.Other()
	inDeck := m.deckLocked(inID)
	if inDeck.buffer == nil || inDeck.meta == nil {
		return m.activeDeck, "", "", false
	}

	var finishedID string
	if outDeck.meta != nil {
		finishedID = outDeck.meta.ID
	}
	outDeck.playing = false
	outDeck.liveRMS = 0
	outDeck.resetUnity()

	m.dubEcho.Reset()
	inDeck.eqFilter.Reset()
	inDeck.djFilter.Reset()
	inDeck.resetUnity()
	inDeck.pos = inDeck.buffer.FrameForDuration(inDeck.cueStart)
	inDeck.playing = true

	m.transition = nil
	m.armedPlan = nil
	m.activeDeck = inID
	m.paused = false
	if inID == dj.DeckA {
		m.crossfader = 0.0
	} else {
		m.crossfader = 1.0
	}

	return inID, finishedID, inDeck.meta.ID, true
}

func (m *AudioMixer) startTransitionLocked(plan dj.MixPlan) bool {
	outID := m.activeDeck
	inID := outID.Other()
	outDeck := m.deckLocked(outID)
	inDeck := m.deckLocked(inID)

	if outDeck.buffer == nil || inDeck.buffer == nil || outDeck.meta == nil || inDeck.meta == nil {
		return false
	}

	outBPM := outDeck.meta.BPM
	if outBPM <= 0 {
		outBPM = 124.0
	}
	inBPM := inDeck.meta.BPM
	if inBPM <= 0 {
		inBPM = outBPM
	}

	style := plan.EffectiveStyle()
	plan.Style = style

	// Determine harmonic beat alignment ratio (p incoming beats : q outgoing beats).
	ratioIn, ratioOut := plan.BeatRatioIn, plan.BeatRatioOut
	if ratioIn <= 0 || ratioOut <= 0 {
		ratioIn, ratioOut = dj.SelectHarmonicBeatRatio(outBPM, inBPM)
		plan.BeatRatioIn = ratioIn
		plan.BeatRatioOut = ratioOut
	}
	beatRatio := float64(ratioIn) / float64(ratioOut)

	outPosDur := outDeck.buffer.DurationForFrame(outDeck.pos)
	hasOutBars := len(outDeck.meta.BeatGrid) >= 4 || outDeck.meta.BarOffset > 0
	hasInBars := len(inDeck.meta.BeatGrid) >= 4 || inDeck.meta.BarOffset > 0
	neverBeforeBeat := plan.Strategy == dj.StrategyKeepTheBeat ||
		(plan.Strategy == dj.StrategyParty && style != dj.StyleVocalOverlay && inDeck.meta.HasBeat && plan.IncomingStart >= inDeck.meta.BeatCueIn-50*time.Millisecond)

	var alignedStartSec float64
	var outBeatInBar int
	var outBeatPhase float64

	if len(inDeck.meta.BeatGrid) >= 2 || hasInBars {
		// Sample-accurate BeatGrid & 4/4 Bar Downbeat phase alignment!
		var outBeatIdx float64
		outBeatIdx, outBeatPhase, outBeatInBar, _ = outDeck.meta.BeatAndBarPhaseAt(outPosDur)
		inBaseIdx, _, _, _ := inDeck.meta.BeatAndBarPhaseAt(plan.IncomingStart)

		var alignedInIdx float64
		if ratioIn == 1 && ratioOut == 1 {
			var nearestBeat float64
			if neverBeforeBeat {
				nearestBeat = math.Ceil(inBaseIdx - 1e-6)
			} else {
				nearestBeat = math.Round(inBaseIdx)
			}
			// Match 4/4 Bar Beat-in-Bar (1..4) when both tracks have bar grids and we're not counting
			// an exact pre-drop vocal lead-in phrase (e.g. if user tapped Mix Now mid-bar).
			if hasOutBars && hasInBars && style != dj.StyleVocalOverlay && style != dj.StyleDropCut {
				_, _, candInBib, _ := inDeck.meta.BeatAndBarPhaseAt(inDeck.meta.TimeForBeatIndex(nearestBeat))
				barShift := ((outBeatInBar - candInBib) % 4 + 4) % 4
				if barShift > 0 {
					nearestBeat += float64(barShift)
				}
			}
			alignedInIdx = nearestBeat + outBeatPhase
		} else {
			outCyclePhase := math.Mod(outBeatIdx, float64(ratioOut)) / float64(ratioOut)
			if outCyclePhase < 0 {
				outCyclePhase += 1.0
			}
			targetInPhase := outCyclePhase * float64(ratioIn)
			var cycleIdx float64
			if neverBeforeBeat {
				cycleIdx = math.Ceil((inBaseIdx-targetInPhase)/float64(ratioIn) - 1e-6)
			} else {
				cycleIdx = math.Round((inBaseIdx - targetInPhase) / float64(ratioIn))
			}
			alignedInIdx = cycleIdx*float64(ratioIn) + targetInPhase
		}
		alignedStartSec = inDeck.meta.TimeForBeatIndex(alignedInIdx).Seconds()
	} else {
		// Parametric fallback for lightweight synthetic metadata without BeatGrid.
		inBeatSec := 60.0 / inBPM
		baseStartSec := plan.IncomingStart.Seconds()
		inOffset := inDeck.meta.FirstBeatOffset.Seconds()
		baseBeats := (baseStartSec - inOffset) / inBeatSec

		var alignedBeats float64
		if ratioIn == 1 && ratioOut == 1 {
			outBeatPhase = outDeck.beatPhase()
			var nearestBeat float64
			if neverBeforeBeat {
				nearestBeat = math.Ceil(baseBeats - 1e-6)
			} else {
				nearestBeat = math.Round(baseBeats)
			}
			if nearestBeat < 0 {
				nearestBeat = 0
			}
			alignedBeats = nearestBeat + outBeatPhase
		} else {
			outBeatSec := 60.0 / outBPM
			outPosSec := outDeck.pos / float64(outDeck.buffer.SampleRate)
			outRelBeats := (outPosSec - outDeck.meta.FirstBeatOffset.Seconds()) / outBeatSec
			outCyclePhase := math.Mod(outRelBeats, float64(ratioOut)) / float64(ratioOut)
			if outCyclePhase < 0 {
				outCyclePhase += 1.0
			}
			targetInPhase := outCyclePhase * float64(ratioIn)
			var cycleIdx float64
			if neverBeforeBeat {
				cycleIdx = math.Ceil((baseBeats-targetInPhase)/float64(ratioIn) - 1e-6)
			} else {
				cycleIdx = math.Round((baseBeats - targetInPhase) / float64(ratioIn))
			}
			if cycleIdx < 0 {
				cycleIdx = 0
			}
			alignedBeats = cycleIdx*float64(ratioIn) + targetInPhase
		}
		alignedStartSec = inOffset + alignedBeats*inBeatSec
	}
	if alignedStartSec < 0 {
		alignedStartSec = 0
	}

	// Compute transition length in exact musical outgoing beats (4 outgoing beats per bar) so
	// bass swaps, drop slams, and vocal-overlay drops land on exact bar downbeats.
	bars := plan.TransitionBars
	if bars <= 0 {
		bars = 4
	}
	plannedOutBeats := float64(bars * 4)
	isPreDropPhrase := style == dj.StyleVocalOverlay || (style == dj.StyleDropCut && plan.BeatSwapProgress >= 0.65)
	if isPreDropPhrase {
		swap := plan.BeatSwapProgress
		if swap <= 0 {
			swap = 0.88
			plan.BeatSwapProgress = swap
		}
		if swap >= 0.40 && swap <= 0.96 {
			// [0 .. swap] spans the exact pre-drop phrase (bars*4 outgoing beats), followed by the brief post-drop lock.
			plannedOutBeats = plannedOutBeats / swap
		}
	} else {
		if plan.BeatSwapProgress <= 0 || plan.BeatSwapProgress >= 0.95 {
			plan.BeatSwapProgress = 0.50
		}
		// If triggered mid-bar (e.g. manual Mix Now), snap the midpoint bass swap onto the nearest upcoming Bar Downbeat!
		if ratioIn == 1 && ratioOut == 1 && hasOutBars && outBeatInBar > 0 && plannedOutBeats >= 8.0 {
			firstBarBeats := float64(4-outBeatInBar) - outBeatPhase
			if firstBarBeats < 1.0 {
				firstBarBeats += 4.0
			}
			targetMid := 0.50 * plannedOutBeats
			mBars := math.Round((targetMid - firstBarBeats) / 4.0)
			if mBars < 0 {
				mBars = 0
			}
			swapBeats := firstBarBeats + mBars*4.0
			if swapBeats >= 2.0 && swapBeats <= plannedOutBeats-2.0 {
				plan.BeatSwapProgress = math.Round((swapBeats/plannedOutBeats)*1000) / 1000
			}
		}
	}
	totalOutBeats := plannedOutBeats

	// Clamp transition beats to remaining track-native audio on both decks so we never run dry mid-transition.
	outRemainSec := float64(outDeck.buffer.NumFrames()-int(outDeck.pos)) / float64(outDeck.buffer.SampleRate)
	outRemainBeats := (outRemainSec - 0.5) * (outBPM / 60.0)
	if outRemainSec > 1.5 && totalOutBeats > outRemainBeats {
		totalOutBeats = math.Max(4.0, outRemainBeats)
	}
	inRemainSec := float64(inDeck.buffer.NumFrames())/float64(inDeck.buffer.SampleRate) - alignedStartSec
	inRemainOutBeats := (inRemainSec - 1.0) * (inBPM / 60.0) / beatRatio
	if inRemainSec > 1.5 && totalOutBeats > inRemainOutBeats {
		totalOutBeats = math.Max(4.0, inRemainOutBeats)
	}

	if isPreDropPhrase && totalOutBeats < plannedOutBeats*0.85 {
		if plan.BeatSwapProgress > 0.88 || plan.BeatSwapProgress <= 0 {
			plan.BeatSwapProgress = 0.84
		}
	}

	// Preserve outgoing deck's live (possibly pre-ramped) tempo seamlessly with zero pitch jump,
	// and lock incoming deck immediately to the exact harmonic beat ratio.
	startOutBPM := outBPM * clampTempoRatio(outDeck.tempoRatio)
	if startOutBPM <= 0 {
		startOutBPM = outBPM
	}

	inDeck.eqFilter.Reset()
	inDeck.djFilter.Reset()
	inDeck.pos = inDeck.buffer.FrameForDuration(time.Duration(alignedStartSec * float64(time.Second)))
	inDeck.playing = true
	inDeck.tempoRatio = clampTempoRatio((startOutBPM * beatRatio) / inBPM)
	inDeck.volume = 1.0

	outVoc := vocalLevelAt(outDeck.meta, outDeck.pos/float64(outDeck.buffer.SampleRate))
	inVoc := vocalLevelAt(inDeck.meta, alignedStartSec)
	initCurves := ComputePartyTransitionCurves(style, 0, math.Max(1.0, totalOutBeats), plan.BeatSwapProgress, outVoc, inVoc)
	outDeck.eq = initCurves.OutEQ
	inDeck.eq = initCurves.InEQ
	outDeck.filterPos = initCurves.OutFilter
	inDeck.filterPos = initCurves.InFilter

	m.transition = &activeTransition{
		plan:          plan,
		style:         style,
		outDeck:       outID,
		inDeck:        inID,
		outNaturalBPM: outBPM,
		inNaturalBPM:  inBPM,
		beatRatio:     beatRatio,
		curOutBPM:     startOutBPM,
		phaseTrim:     1.0,
		echoSend:      initCurves.EchoSend,
		totalBeats:    math.Max(1.0, totalOutBeats),
		elapsedBeats:  0,
	}
	m.armedPlan = nil
	m.paused = false

	m.emitEvent(MixerEvent{
		Type:            EventMixStarted,
		ActiveDeck:      outID,
		FinishedTrackID: plan.OutgoingTrackID,
		IncomingTrackID: plan.IncomingTrackID,
	})
	return true
}

func (m *AudioMixer) emitEvent(ev MixerEvent) {
	select {
	case m.events <- ev:
	default:
	}
}

// Telemetry returns a thread-safe live snapshot of the mixer and both decks.
func (m *AudioMixer) Telemetry() MixerTelemetry {
	m.mu.RLock()
	defer m.mu.RUnlock()

	state := dj.StateIdle
	switch {
	case m.transition != nil && !m.paused:
		state = dj.StateMixing
	case m.paused && (m.deckA.buffer != nil || m.deckB.buffer != nil):
		state = dj.StatePaused
	case !m.paused && (m.deckA.playing || m.deckB.playing):
		state = dj.StatePlaying
	}

	var mixProg float64
	if m.transition != nil && m.transition.totalBeats > 0 {
		mixProg = math.Min(1.0, m.transition.elapsedBeats/m.transition.totalBeats)
	}

	var planCopy *dj.MixPlan
	if m.transition != nil {
		p := m.transition.plan
		planCopy = &p
	} else if m.armedPlan != nil {
		p := *m.armedPlan
		planCopy = &p
	}

	return MixerTelemetry{
		State:        state,
		ActiveDeck:   m.activeDeck,
		Crossfader:   math.Round(m.crossfader*1000) / 1000,
		MixProgress:  math.Round(mixProg*1000) / 1000,
		DeckA:        m.deckA.snapshot(),
		DeckB:        m.deckB.snapshot(),
		ArmedPlan:    planCopy,
		MasterRMS:    math.Round(m.masterRMS*1000) / 1000,
		MasterVolume: m.masterVolume,
		Muted:        m.muted,
	}
}

// soloTempoTargetLocked determines the active deck's target tempo ratio and melody-aware slew rate
// outside of an active transition.
func (m *AudioMixer) soloTempoTargetLocked(active *deckRuntime) (targetRatio float64, slewRate float64) {
	curPosSec := active.pos / float64(active.buffer.SampleRate)
	mel := melodyLevelAt(active.meta, curPosSec)
	slewRate = tempoSlewRatePerSec(mel)
	targetRatio = 1.0

	if m.armedPlan != nil && active.meta != nil && active.meta.ID == m.armedPlan.OutgoingTrackID {
		inDeck := m.deckLocked(m.activeDeck.Other())
		if inDeck.meta != nil && inDeck.meta.ID == m.armedPlan.IncomingTrackID &&
			active.meta.BPM > 0 && inDeck.meta.BPM > 0 {
			rIn, rOut := m.armedPlan.EffectiveBeatRatio()
			preTarget := clampTempoRatio(dj.PreRampTargetRatio(active.meta.BPM, inDeck.meta.BPM, rIn, rOut))
			leadDur := dj.PreRampLeadDuration(active.meta.BPM, inDeck.meta.BPM, rIn, rOut)
			curPos := active.buffer.DurationForFrame(active.pos)
			if leadDur > 0 && curPos >= m.armedPlan.TriggerTime-leadDur {
				targetRatio = preTarget
			}
		}
	}
	return targetRatio, slewRate
}

// RenderBlock synthesizes a single interleaved stereo block (frames * 2 samples)
// and advances deck playheads, transitions, DJ filters, dub echo, and telemetry.
func (m *AudioMixer) RenderBlock(frames int) []float32 {
	out := make([]float32, frames*DefaultChannels)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.paused {
		m.deckA.liveRMS *= 0.8
		m.deckB.liveRMS *= 0.8
		m.masterRMS *= 0.8
		return out
	}

	// Check if armed MixPlan trigger timestamp has been reached by the active deck.
	if m.transition == nil && m.armedPlan != nil {
		active := m.deckLocked(m.activeDeck)
		if active.playing && active.buffer != nil && active.meta != nil &&
			active.meta.ID == m.armedPlan.OutgoingTrackID {
			curPos := active.buffer.DurationForFrame(active.pos)
			if curPos >= m.armedPlan.TriggerTime {
				m.startTransitionLocked(*m.armedPlan)
			}
		}
	}

	dt := 1.0 / float64(m.sampleRate)

	var (
		trMaxFactor   float64
		trOutVoc      float64
		trInVoc       float64
		soloTarget    float64
		soloMaxFactor float64
		soloReady     bool
	)
	updateSoloTempo := func() {
		active := m.deckLocked(m.activeDeck)
		if active.playing && active.buffer != nil && active.meta != nil {
			var rate float64
			soloTarget, rate = m.soloTempoTargetLocked(active)
			soloMaxFactor = math.Exp(rate * dt)
			soloReady = true
		} else {
			soloReady = false
		}
	}
	if tr := m.transition; tr != nil {
		outDeck := m.deckLocked(tr.outDeck)
		inDeck := m.deckLocked(tr.inDeck)
		var outMel, inMel float64
		if outDeck.buffer != nil {
			outPosSec := outDeck.pos / float64(outDeck.buffer.SampleRate)
			outMel = melodyLevelAt(outDeck.meta, outPosSec)
			trOutVoc = vocalLevelAt(outDeck.meta, outPosSec)
		}
		if inDeck.buffer != nil {
			inPosSec := inDeck.pos / float64(inDeck.buffer.SampleRate)
			inMel = melodyLevelAt(inDeck.meta, inPosSec)
			trInVoc = vocalLevelAt(inDeck.meta, inPosSec)
		}
		outMidW := math.Min(1.0, outDeck.eq.Mid)
		inMidW := math.Min(1.0, inDeck.eq.Mid)
		if tr.style == dj.StyleVocalOverlay {
			inMidW = math.Max(inMidW, 0.85)
		}
		activeMel := clamp01(math.Hypot(outMel*outMidW, inMel*inMidW))
		trMaxFactor = math.Exp(tempoSlewRatePerSec(activeMel) * dt)

		// Subtle BeatGrid phase-lock servo (PLL) for 1:1 rhythmic transitions when both tracks have
		// tracked BeatGrids: corrects micro-drift within ±0.25% (~4 cents) while strictly honoring slew caps.
		targetTrim := 1.0
		if tr.beatRatio == 1.0 && outDeck.buffer != nil && inDeck.buffer != nil &&
			outDeck.meta != nil && inDeck.meta != nil &&
			len(outDeck.meta.BeatGrid) >= 8 && len(inDeck.meta.BeatGrid) >= 8 {
			_, outBP, _, _ := outDeck.meta.BeatAndBarPhaseAt(outDeck.buffer.DurationForFrame(outDeck.pos))
			_, inBP, _, _ := inDeck.meta.BeatAndBarPhaseAt(inDeck.buffer.DurationForFrame(inDeck.pos))
			errPhase := outBP - inBP
			if errPhase > 0.5 {
				errPhase -= 1.0
			} else if errPhase < -0.5 {
				errPhase += 1.0
			}
			if math.Abs(errPhase) > 0.004 && math.Abs(errPhase) < 0.35 {
				adj := errPhase * 0.012
				if adj > 0.0025 {
					adj = 0.0025
				} else if adj < -0.0025 {
					adj = -0.0025
				}
				targetTrim = 1.0 + adj
			}
		}
		blockTrimStep := math.Exp(0.0004 * float64(frames) * dt)
		tr.phaseTrim = slewByFactor(tr.phaseTrim, targetTrim, blockTrimStep)
	} else {
		updateSoloTempo()
	}

	targetGain := volumeToGain(m.masterVolume, m.muted)
	var sumSqA, sumSqB, sumSqM float64

	for i := 0; i < frames; i++ {
		// Smoothly slew master gain per sample (~6ms time constant) to avoid zipper noise or clicks.
		m.currentMasterGain += (targetGain - m.currentMasterGain) * 0.004
		if math.Abs(targetGain-m.currentMasterGain) < 1e-5 {
			m.currentMasterGain = targetGain
		}

		var curEchoSend float64
		var echoDeck dj.DeckID
		liveBPM := 124.0
		if act := m.deckLocked(m.activeDeck); act.meta != nil && act.meta.BPM > 0 {
			liveBPM = act.meta.BPM * act.tempoRatio
		}

		if tr := m.transition; tr != nil {
			prog := tr.elapsedBeats / tr.totalBeats
			if prog >= 1.0 {
				m.finishTransitionLocked()
				updateSoloTempo()
			} else {
				r := tr.beatRatio
				if r <= 0 {
					r = 1.0
				}
				outEndBPM := tr.inNaturalBPM / r
				tr.curOutBPM = slewByFactor(tr.curOutBPM, outEndBPM, trMaxFactor)

				outDeck := m.deckLocked(tr.outDeck)
				inDeck := m.deckLocked(tr.inDeck)
				outDeck.tempoRatio = clampTempoRatio(tr.curOutBPM / tr.outNaturalBPM)
				targetInRatio := clampTempoRatio(((tr.curOutBPM * r) / tr.inNaturalBPM) * tr.phaseTrim)
				inDeck.tempoRatio = clampTempoRatio(slewByFactor(inDeck.tempoRatio, targetInRatio, trMaxFactor))

				curves := ComputePartyTransitionCurves(tr.style, prog, tr.totalBeats, tr.plan.BeatSwapProgress, trOutVoc, trInVoc)
				outDeck.eq = curves.OutEQ
				inDeck.eq = curves.InEQ
				outDeck.filterPos = curves.OutFilter
				inDeck.filterPos = curves.InFilter
				tr.echoSend = curves.EchoSend
				curEchoSend = curves.EchoSend
				echoDeck = tr.outDeck
				liveBPM = tr.curOutBPM

				if tr.outDeck == dj.DeckA {
					m.crossfader = curves.Crossfader
				} else {
					m.crossfader = 1.0 - curves.Crossfader
				}
				tr.elapsedBeats += (outDeck.tempoRatio * tr.outNaturalBPM / 60.0) * dt
			}
		} else if soloReady {
			active := m.deckLocked(m.activeDeck)
			if active.tempoRatio != soloTarget {
				active.tempoRatio = clampTempoRatio(slewByFactor(active.tempoRatio, soloTarget, soloMaxFactor))
				if math.Abs(active.tempoRatio-soloTarget) < 1e-6 {
					active.tempoRatio = soloTarget
				}
			}
		}

		var aL, aR, bL, bR float32
		if m.deckA.playing && m.deckA.buffer != nil {
			if m.deckA.pos < float64(m.deckA.buffer.NumFrames()) {
				rawL, rawR := m.deckA.buffer.SampleStereoInterpolated(m.deckA.pos)
				rawL *= float32(m.deckA.autoGain)
				rawR *= float32(m.deckA.autoGain)
				eqL, eqR := m.deckA.eqFilter.Process(rawL, rawR, m.deckA.eq)
				aL, aR = m.deckA.djFilter.Process(eqL, eqR, m.deckA.filterPos)
				aL *= float32(m.deckA.volume)
				aR *= float32(m.deckA.volume)
				m.deckA.pos += m.deckA.tempoRatio * (float64(m.deckA.buffer.SampleRate) / float64(m.sampleRate))
				sumSqA += float64(aL*aL+aR*aR) * 0.5
			} else {
				m.handleDeckEOFLocked(dj.DeckA)
			}
		}

		if m.deckB.playing && m.deckB.buffer != nil {
			if m.deckB.pos < float64(m.deckB.buffer.NumFrames()) {
				rawL, rawR := m.deckB.buffer.SampleStereoInterpolated(m.deckB.pos)
				rawL *= float32(m.deckB.autoGain)
				rawR *= float32(m.deckB.autoGain)
				eqL, eqR := m.deckB.eqFilter.Process(rawL, rawR, m.deckB.eq)
				bL, bR = m.deckB.djFilter.Process(eqL, eqR, m.deckB.filterPos)
				bL *= float32(m.deckB.volume)
				bR *= float32(m.deckB.volume)
				m.deckB.pos += m.deckB.tempoRatio * (float64(m.deckB.buffer.SampleRate) / float64(m.sampleRate))
				sumSqB += float64(bL*bL+bR*bR) * 0.5
			} else {
				m.handleDeckEOFLocked(dj.DeckB)
			}
		}

		var echoInL, echoInR float32
		if curEchoSend > 0 {
			if echoDeck == dj.DeckA {
				echoInL, echoInR = aL, aR
			} else {
				echoInL, echoInR = bL, bR
			}
		}
		echoL, echoR := m.dubEcho.Process(echoInL, echoInR, curEchoSend, liveBPM)

		// Transparent C1 ceiling limiter (zero distortion below -1.1 dBFS) + smoothed master volume fader.
		mixL := float32(TransparentSoftClip(float64(aL+bL+echoL)) * m.currentMasterGain)
		mixR := float32(TransparentSoftClip(float64(aR+bR+echoR)) * m.currentMasterGain)
		out[i*2] = mixL
		out[i*2+1] = mixR
		sumSqM += float64(mixL*mixL+mixR*mixR) * 0.5
	}

	invN := 1.0 / float64(frames)
	m.deckA.liveRMS = math.Sqrt(sumSqA * invN)
	m.deckB.liveRMS = math.Sqrt(sumSqB * invN)
	m.masterRMS = math.Sqrt(sumSqM * invN)

	return out
}

func (m *AudioMixer) finishTransitionLocked() {
	tr := m.transition
	if tr == nil {
		return
	}
	outDeck := m.deckLocked(tr.outDeck)
	inDeck := m.deckLocked(tr.inDeck)

	outDeck.playing = false
	outDeck.liveRMS = 0
	outDeck.resetUnity()

	// Reset incoming deck volume, filter, and EQ to unity, preserving its live tempoRatio so any
	// remaining pitch/tempo difference settles imperceptibly via the rate limiter (never snaps).
	// Note: dubEcho is intentionally NOT cleared here so outgoing's beat-synced echo tail rings out naturally!
	inDeck.volume = 1.0
	inDeck.filterPos = 0.0
	inDeck.eq = dj.EQBandLevels{Low: 1, Mid: 1, High: 1}
	m.activeDeck = tr.inDeck
	if tr.inDeck == dj.DeckA {
		m.crossfader = 0.0
	} else {
		m.crossfader = 1.0
	}
	m.transition = nil

	m.emitEvent(MixerEvent{
		Type:            EventMixCompleted,
		ActiveDeck:      tr.inDeck,
		FinishedTrackID: tr.plan.OutgoingTrackID,
		IncomingTrackID: tr.plan.IncomingTrackID,
	})
}

func (m *AudioMixer) handleDeckEOFLocked(id dj.DeckID) {
	if m.transition != nil && m.transition.outDeck == id {
		m.finishTransitionLocked()
		return
	}
	d := m.deckLocked(id)
	d.playing = false
	d.liveRMS = 0
	if id == m.activeDeck {
		var tid string
		if d.meta != nil {
			tid = d.meta.ID
		}
		m.emitEvent(MixerEvent{
			Type:            EventTrackEnded,
			ActiveDeck:      id,
			FinishedTrackID: tid,
		})
	}
}

func (m *AudioMixer) isIdle() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.paused || (!m.deckA.playing && !m.deckB.playing && m.transition == nil)
}

// Run executes the real-time AudioMixer loop until ctx is canceled.
func (m *AudioMixer) Run(ctx context.Context) {
	defer func() {
		if m.sink != nil {
			_ = m.sink.Close()
		}
	}()

	type releasable interface {
		Release()
	}

	released := false
	for {
		select {
		case <-ctx.Done():
			return
		default:
			if m.isIdle() {
				if !released && m.sink != nil {
					if r, ok := m.sink.(releasable); ok {
						r.Release()
					}
					released = true
				}
				m.mu.Lock()
				m.deckA.liveRMS *= 0.8
				m.deckB.liveRMS *= 0.8
				m.masterRMS *= 0.8
				m.mu.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
				continue
			}
			released = false
			block := m.RenderBlock(mixerBlockFrames)
			if m.sink != nil {
				_ = m.sink.WriteFrames(block)
			}
		}
	}
}
