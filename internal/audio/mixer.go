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
	volume     float64
	eq         dj.EQBandLevels
	eqFilter   *ThreeBandEQ
	liveRMS    float64
	analyzing  bool
}

func newDeckRuntime(id dj.DeckID, sampleRate int) *deckRuntime {
	return &deckRuntime{
		id:         id,
		tempoRatio: 1.0,
		volume:     1.0,
		eq:         dj.EQBandLevels{Low: 1, Mid: 1, High: 1},
		eqFilter:   NewThreeBandEQ(sampleRate),
	}
}

func (d *deckRuntime) resetUnity() {
	d.tempoRatio = 1.0
	d.volume = 1.0
	d.eq = dj.EQBandLevels{Low: 1, Mid: 1, High: 1}
}

func (d *deckRuntime) beatPhase() float64 {
	if d.buffer == nil || d.meta == nil || d.meta.BPM <= 0 {
		return 0
	}
	beatSec := 60.0 / d.meta.BPM
	posSec := d.pos / float64(d.buffer.SampleRate)
	rel := (posSec - d.meta.FirstBeatOffset.Seconds()) / beatSec
	frac := math.Mod(rel, 1.0)
	if frac < 0 {
		frac += 1.0
	}
	return frac
}

func (d *deckRuntime) snapshot() dj.DeckSnapshot {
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
		LiveRMS:   math.Round(d.liveRMS*1000) / 1000,
		BeatPhase: math.Round(d.beatPhase()*1000) / 1000,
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
	outDeck       dj.DeckID
	inDeck        dj.DeckID
	outNaturalBPM float64
	inNaturalBPM  float64
	beatRatio     float64 // Harmonic ratio inBeats/outBeats (e.g., 1.0, 0.75 for 3:4, 0.5 for 1:2)
	totalFrames   float64
	elapsedFrames float64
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
// cue triggering, downbeat phase alignment, tempo-matching, and EQ bass-swap crossfades.
type AudioMixer struct {
	mu                sync.RWMutex
	sampleRate        int
	sink              OutputSink
	events            chan MixerEvent
	deckA             *deckRuntime
	deckB             *deckRuntime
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
	d.eqFilter.Reset()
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
// on the next audio block, aligned downbeat-to-downbeat.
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

	inDeck.eqFilter.Reset()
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

	// Determine harmonic beat alignment ratio (p incoming beats : q outgoing beats).
	ratioIn, ratioOut := plan.BeatRatioIn, plan.BeatRatioOut
	if ratioIn <= 0 || ratioOut <= 0 {
		ratioIn, ratioOut = dj.SelectHarmonicBeatRatio(outBPM, inBPM)
		plan.BeatRatioIn = ratioIn
		plan.BeatRatioOut = ratioOut
	}
	beatRatio := float64(ratioIn) / float64(ratioOut)

	// Align incoming cue start to match outgoing deck's exact harmonic beat cycle phase
	// so both tracks hit shared cycle downbeats together to the exact sample.
	inBeatSec := 60.0 / inBPM
	baseStartSec := plan.IncomingStart.Seconds()
	inOffset := inDeck.meta.FirstBeatOffset.Seconds()
	baseBeats := (baseStartSec - inOffset) / inBeatSec

	var alignedBeats float64
	if ratioIn == 1 && ratioOut == 1 {
		outPhase := outDeck.beatPhase()
		var nearestBeat float64
		if plan.Strategy == dj.StrategyKeepTheBeat {
			// Never round backward before BeatCueIn into a no-beat phase.
			nearestBeat = math.Ceil(baseBeats - 1e-6)
		} else {
			nearestBeat = math.Round(baseBeats)
		}
		if nearestBeat < 0 {
			nearestBeat = 0
		}
		alignedBeats = nearestBeat + outPhase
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
		if plan.Strategy == dj.StrategyKeepTheBeat {
			cycleIdx = math.Ceil((baseBeats-targetInPhase)/float64(ratioIn) - 1e-6)
		} else {
			cycleIdx = math.Round((baseBeats - targetInPhase) / float64(ratioIn))
		}
		if cycleIdx < 0 {
			cycleIdx = 0
		}
		alignedBeats = cycleIdx*float64(ratioIn) + targetInPhase
	}
	alignedStartSec := inOffset + alignedBeats*inBeatSec
	if alignedStartSec < 0 {
		alignedStartSec = 0
	}

	// Compute transition duration in output frames from TransitionBars (4 outgoing beats per bar)
	// using the harmonic outgoing tempo ramp: outBPM -> inBPM / beatRatio.
	bars := plan.TransitionBars
	if bars <= 0 {
		bars = 4
	}
	outEndBPM := inBPM / beatRatio
	avgOutBPM := 0.5 * (outBPM + outEndBPM)
	plannedTransSec := float64(bars*4) * (60.0 / avgOutBPM)
	if plan.Strategy == dj.StrategyMashup {
		swap := plan.BeatSwapProgress
		if swap <= 0 {
			swap = 0.88
			plan.BeatSwapProgress = swap
		}
		if swap >= 0.40 && swap <= 0.96 {
			// [0 .. swap] spans the exact mashup phrase (bars*4 outgoing beats), followed by the brief post-drop lock.
			plannedTransSec = plannedTransSec / swap
		}
	}
	transSec := plannedTransSec

	// Clamp transition duration to remaining audio on outgoing deck so we never run dry mid-fade.
	outRemainSec := float64(outDeck.buffer.NumFrames()-int(outDeck.pos)) / float64(outDeck.buffer.SampleRate)
	if outRemainSec > 1.5 && transSec > outRemainSec-0.5 {
		transSec = math.Max(2.0, outRemainSec-0.5)
	}
	inRemainSec := float64(inDeck.buffer.NumFrames())/float64(inDeck.buffer.SampleRate) - alignedStartSec
	if inRemainSec > 1.5 && transSec > inRemainSec-1.0 {
		transSec = math.Max(2.0, inRemainSec-1.0)
	}

	// If transition was shortened (e.g. late Mix Now), keep mashup sharp drop inside safe bounds.
	if plan.Strategy == dj.StrategyMashup && transSec < plannedTransSec*0.85 {
		if plan.BeatSwapProgress > 0.88 || plan.BeatSwapProgress <= 0 {
			plan.BeatSwapProgress = 0.84
		}
	}

	inDeck.eqFilter.Reset()
	inDeck.pos = inDeck.buffer.FrameForDuration(time.Duration(alignedStartSec * float64(time.Second)))
	inDeck.playing = true
	inDeck.tempoRatio = clampTempoRatio((outBPM * beatRatio) / inBPM)
	inDeck.volume = 1.0
	outEQ, inEQ := ComputeTransitionEQ(plan.Strategy, 0, plan.BeatSwapProgress)
	outDeck.eq = outEQ
	inDeck.eq = inEQ

	m.transition = &activeTransition{
		plan:          plan,
		outDeck:       outID,
		inDeck:        inID,
		outNaturalBPM: outBPM,
		inNaturalBPM:  inBPM,
		beatRatio:     beatRatio,
		totalFrames:   math.Max(1, transSec*float64(m.sampleRate)),
		elapsedFrames: 0,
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
	if m.transition != nil && m.transition.totalFrames > 0 {
		mixProg = math.Min(1.0, m.transition.elapsedFrames/m.transition.totalFrames)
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

// RenderBlock synthesizes a single interleaved stereo block (frames * 2 samples)
// and advances deck playheads, transitions, and telemetry. Exported for deterministic unit testing.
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

	targetGain := volumeToGain(m.masterVolume, m.muted)
	var sumSqA, sumSqB, sumSqM float64

	for i := 0; i < frames; i++ {
		// Smoothly slew master gain per sample (~6ms time constant) to avoid zipper noise or clicks.
		m.currentMasterGain += (targetGain - m.currentMasterGain) * 0.004
		if math.Abs(targetGain-m.currentMasterGain) < 1e-5 {
			m.currentMasterGain = targetGain
		}

		// Update dynamic tempo-matching and EQ bass-swap gains during active transition.
		if tr := m.transition; tr != nil {
			prog := tr.elapsedFrames / tr.totalFrames
			if prog >= 1.0 {
				m.finishTransitionLocked()
			} else {
				// Smoothly ramp outgoing tempo from outNaturalBPM -> inNaturalBPM/beatRatio while
				// keeping incoming tempo locked at exact harmonic ratio (inEffectiveBPM / outEffectiveBPM == beatRatio).
				r := tr.beatRatio
				if r <= 0 {
					r = 1.0
				}
				outEndBPM := tr.inNaturalBPM / r
				tempoProg := prog
				xfadePos := prog
				if tr.plan.Strategy == dj.StrategyMashup {
					swap := tr.plan.BeatSwapProgress
					if swap <= 0 {
						swap = 0.88
					}
					if swap > 0.15 {
						tempoProg = math.Min(1.0, prog/swap)
					}
					// Mirror the snappy DJ switch visually on the crossfader.
					const hw = 0.015
					switch {
					case prog < swap-hw:
						xfadePos = 0.45 * math.Min(1.0, prog/0.14)
					case prog <= swap+hw:
						t := (prog - (swap - hw)) / (2.0 * hw)
						xfadePos = 0.45 + 0.55*t
					default:
						xfadePos = 1.0
					}
				}
				curOutBPM := tr.outNaturalBPM + (outEndBPM-tr.outNaturalBPM)*tempoProg
				outDeck := m.deckLocked(tr.outDeck)
				inDeck := m.deckLocked(tr.inDeck)
				outDeck.tempoRatio = clampTempoRatio(curOutBPM / tr.outNaturalBPM)
				inDeck.tempoRatio = clampTempoRatio((curOutBPM * r) / tr.inNaturalBPM)

				outEQ, inEQ := ComputeTransitionEQ(tr.plan.Strategy, prog, tr.plan.BeatSwapProgress)
				outDeck.eq = outEQ
				inDeck.eq = inEQ

				if tr.outDeck == dj.DeckA {
					m.crossfader = xfadePos
				} else {
					m.crossfader = 1.0 - xfadePos
				}
				tr.elapsedFrames++
			}
		}

		var aL, aR, bL, bR float32
		if m.deckA.playing && m.deckA.buffer != nil {
			if m.deckA.pos < float64(m.deckA.buffer.NumFrames()) {
				rawL, rawR := m.deckA.buffer.SampleStereoInterpolated(m.deckA.pos)
				aL, aR = m.deckA.eqFilter.Process(rawL, rawR, m.deckA.eq)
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
				bL, bR = m.deckB.eqFilter.Process(rawL, rawR, m.deckB.eq)
				bL *= float32(m.deckB.volume)
				bR *= float32(m.deckB.volume)
				m.deckB.pos += m.deckB.tempoRatio * (float64(m.deckB.buffer.SampleRate) / float64(m.sampleRate))
				sumSqB += float64(bL*bL+bR*bR) * 0.5
			} else {
				m.handleDeckEOFLocked(dj.DeckB)
			}
		}

		// Soft-clipping master bus limiter followed by smoothed master volume fader.
		mixL := float32(math.Tanh(float64(aL+bL)) * m.currentMasterGain)
		mixR := float32(math.Tanh(float64(aR+bR)) * m.currentMasterGain)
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

	inDeck.resetUnity()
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
