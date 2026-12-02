package dj

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"
)

// PCMData is an opaque handle to a pre-fetched raw audio buffer owned by the audio engine.
type PCMData any

// AnalyzedTrack bundles a pre-fetched PCM buffer with its computed TrackMetadata.
type AnalyzedTrack struct {
	TrackID string
	Meta    TrackMetadata
	PCM     PCMData
	Err     error
}

// EngineEventType represents asynchronous events from the AudioMixer.
type EngineEventType string

const (
	EngineEventMixStarted   EngineEventType = "mix_started"
	EngineEventMixCompleted EngineEventType = "mix_completed"
	EngineEventTrackEnded   EngineEventType = "track_ended"
)

// EngineEvent notifies DJController when transitions begin/complete or tracks finish.
type EngineEvent struct {
	Type            EngineEventType
	ActiveDeck      DeckID
	FinishedTrackID string
	IncomingTrackID string
}

// EngineTelemetry is the live snapshot pulled from the real-time AudioMixer.
type EngineTelemetry struct {
	State        EngineState
	ActiveDeck   DeckID
	Crossfader   float64
	MixProgress  float64
	DeckA        DeckSnapshot
	DeckB        DeckSnapshot
	ArmedPlan    *MixPlan
	MasterRMS    float64
	MasterVolume float64
	Muted        bool
}

// MixerEngine decouples DJController from concrete PCM audio mixing internals.
type MixerEngine interface {
	LoadDeck(id DeckID, meta TrackMetadata, pcm PCMData, cueStart time.Duration, autoPlay bool)
	SetDeckAnalyzing(id DeckID, analyzing bool)
	ArmMixPlan(plan *MixPlan)
	Play()
	Pause()
	Stop()
	SetMasterVolume(vol float64)
	SetMuted(muted bool)
	TriggerMixNow() bool
	ForceSwapToStandby() (activeDeck DeckID, finishedID string, incomingID string, ok bool)
	Telemetry() EngineTelemetry
	EngineEvents() <-chan EngineEvent
}

// AnalysisScheduler dispatches non-blocking track pre-fetch & DSP analysis jobs.
type AnalysisScheduler interface {
	Enqueue(track PlaylistTrack, resultCh chan AnalyzedTrack)
}

// AuthStatusProvider supplies current runtime Spotify auth status for telemetry snapshots.
type AuthStatusProvider interface {
	Status() AuthStatus
}

type preparedTrack struct {
	queueIdx int
	meta     TrackMetadata
	pcm      PCMData
}

// Controller is the central DJController goroutine owning the state machine, active playlist,
// background pre-fetch orchestration, MixPlan creation, and WebSocket telemetry fan-out.
type Controller struct {
	mixer    MixerEngine
	analyzer AnalysisScheduler
	auth     AuthStatusProvider

	cmdCh          chan Command
	analysisDoneCh chan AnalyzedTrack
	rng            *rand.Rand

	// State owned exclusively by Run() goroutine.
	playlistName   string
	playlistURI    string
	mode           PlaybackMode
	queue          []PlaylistTrack
	activeDeck     DeckID
	activeIdx      int
	activeMeta     *TrackMetadata
	standbyIdx     int
	standbyTrack   *preparedTrack
	inflightIdx    int
	inflightTarget DeckID
	statusMessage  string
	pendingAuto    bool // True when first track of a newly loaded playlist should auto-start

	// Thread-safe snapshot & telemetry subscribers.
	subMu        sync.RWMutex
	subscribers  map[chan TelemetrySnapshot]struct{}
	lastSnapshot TelemetrySnapshot
}

// NewController constructs a central DJController.
func NewController(mixer MixerEngine, analyzer AnalysisScheduler, auth AuthStatusProvider) *Controller {
	c := &Controller{
		mixer:          mixer,
		analyzer:       analyzer,
		auth:           auth,
		cmdCh:          make(chan Command, 32),
		analysisDoneCh: make(chan AnalyzedTrack, 8),
		rng:            rand.New(rand.NewSource(time.Now().UnixNano())),
		mode:           ModeSequential,
		activeDeck:     DeckA,
		activeIdx:      -1,
		standbyIdx:     -1,
		inflightIdx:    -1,
		statusMessage:  "Ready — load a Spotify playlist or Demo Party Set",
		subscribers:    make(map[chan TelemetrySnapshot]struct{}),
	}
	c.lastSnapshot = c.buildSnapshot()
	return c
}

// SendCommand sends a command to the DJController goroutine and waits for its result.
func (c *Controller) SendCommand(ctx context.Context, cmd Command) error {
	if cmd.Reply == nil {
		cmd.Reply = make(chan error, 1)
	}
	select {
	case c.cmdCh <- cmd:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-cmd.Reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Subscribe registers a WebSocket/consumer channel for live TelemetrySnapshots.
func (c *Controller) Subscribe() (<-chan TelemetrySnapshot, func()) {
	ch := make(chan TelemetrySnapshot, 16)
	c.subMu.Lock()
	c.subscribers[ch] = struct{}{}
	snap := c.lastSnapshot
	c.subMu.Unlock()

	// Immediately deliver current state.
	ch <- snap

	return ch, func() {
		c.subMu.Lock()
		if _, ok := c.subscribers[ch]; ok {
			delete(c.subscribers, ch)
			close(ch)
		}
		c.subMu.Unlock()
	}
}

// Snapshot returns the most recent TelemetrySnapshot safely from any goroutine.
func (c *Controller) Snapshot() TelemetrySnapshot {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	return c.lastSnapshot
}

// Run executes the DJController event loop until ctx is canceled.
func (c *Controller) Run(ctx context.Context) {
	telemetryTicker := time.NewTicker(120 * time.Millisecond)
	defer telemetryTicker.Stop()

	engineEvents := c.mixer.EngineEvents()

	for {
		select {
		case <-ctx.Done():
			c.mixer.Stop()
			return

		case cmd := <-c.cmdCh:
			err := c.handleCommand(cmd)
			if cmd.Reply != nil {
				cmd.Reply <- err
			}
			c.broadcastTelemetry()

		case res := <-c.analysisDoneCh:
			c.handleAnalysisResult(res)
			c.broadcastTelemetry()

		case ev := <-engineEvents:
			c.handleEngineEvent(ev)
			c.broadcastTelemetry()

		case <-telemetryTicker.C:
			c.broadcastTelemetry()
		}
	}
}

func (c *Controller) handleCommand(cmd Command) error {
	switch cmd.Type {
	case CmdLoadPlaylist:
		if len(cmd.Tracks) == 0 {
			return errors.New("playlist has no tracks")
		}
		c.mixer.Stop()
		c.playlistName = cmd.PlaylistName
		c.playlistURI = cmd.PlaylistURI
		if cmd.Mode != "" {
			c.mode = ParsePlaybackMode(string(cmd.Mode))
		}
		c.queue = make([]PlaylistTrack, len(cmd.Tracks))
		copy(c.queue, cmd.Tracks)
		for i := range c.queue {
			c.queue[i].Played = false
		}
		c.activeDeck = DeckA
		c.activeIdx = -1
		c.activeMeta = nil
		c.standbyIdx = -1
		c.standbyTrack = nil
		c.inflightIdx = -1
		c.pendingAuto = true

		firstIdx := SelectNextTrackIndex(c.queue, -1, c.mode, nil, c.rng)
		if firstIdx < 0 {
			return errors.New("unable to select initial track")
		}
		c.statusMessage = fmt.Sprintf("Analyzing opener: %s — %s", c.queue[firstIdx].Title, c.queue[firstIdx].Artist)
		c.dispatchAnalysis(firstIdx, DeckA)
		return nil

	case CmdSetMode:
		c.mode = ParsePlaybackMode(string(cmd.Mode))
		c.statusMessage = fmt.Sprintf("Playback mode switched to %s", c.mode)
		// If no mix is running and standby isn't yet prepared, schedule next using new mode.
		if c.standbyTrack == nil && c.inflightIdx < 0 && c.activeIdx >= 0 {
			c.scheduleNextStandby()
		}
		return nil

	case CmdSetVolume:
		if cmd.Volume != nil {
			c.mixer.SetMasterVolume(*cmd.Volume)
		}
		if cmd.Muted != nil {
			c.mixer.SetMuted(*cmd.Muted)
		}
		return nil

	case CmdPlay:
		if len(c.queue) == 0 {
			return errors.New("no playlist loaded")
		}
		c.mixer.Play()
		c.statusMessage = "Playing autonomous mix"
		return nil

	case CmdPause:
		c.mixer.Pause()
		c.statusMessage = "Paused"
		return nil

	case CmdStop:
		c.mixer.Stop()
		c.statusMessage = "Stopped"
		return nil

	case CmdMixNow:
		if c.mixer.TriggerMixNow() {
			c.statusMessage = "Manual Mix Now triggered — beatmatched EQ crossfade active"
			return nil
		}
		if c.inflightIdx >= 0 {
			return errors.New("next track is still being analyzed — try again in a moment")
		}
		return errors.New("no armed MixPlan available right now")

	case CmdSkip:
		if len(c.queue) == 0 {
			return errors.New("no playlist loaded")
		}
		newDeck, _, incomingID, ok := c.mixer.ForceSwapToStandby()
		if !ok {
			if c.inflightIdx >= 0 {
				return errors.New("next track is still being analyzed")
			}
			// Restart playlist loop if everything was played.
			for i := range c.queue {
				c.queue[i].Played = false
			}
			nextIdx := SelectNextTrackIndex(c.queue, c.activeIdx, c.mode, c.activeMeta, c.rng)
			if nextIdx < 0 {
				return errors.New("no tracks available to skip to")
			}
			c.pendingAuto = true
			c.dispatchAnalysis(nextIdx, c.activeDeck.Other())
			c.statusMessage = "Looping playlist — analyzing next track"
			return nil
		}
		c.promoteStandby(newDeck, incomingID)
		c.statusMessage = "Skipped to next track at OptimalCueIn"
		return nil

	default:
		return fmt.Errorf("unknown command: %s", cmd.Type)
	}
}

func (c *Controller) dispatchAnalysis(queueIdx int, targetDeck DeckID) {
	if queueIdx < 0 || queueIdx >= len(c.queue) {
		return
	}
	c.inflightIdx = queueIdx
	c.inflightTarget = targetDeck
	c.mixer.SetDeckAnalyzing(targetDeck, true)
	c.analyzer.Enqueue(c.queue[queueIdx], c.analysisDoneCh)
}

func (c *Controller) handleAnalysisResult(res AnalyzedTrack) {
	idx := c.inflightIdx
	targetDeck := c.inflightTarget

	// Ignore stale results from a previously replaced playlist.
	if idx < 0 || idx >= len(c.queue) || c.queue[idx].ID != res.TrackID {
		return
	}
	c.inflightIdx = -1
	c.mixer.SetDeckAnalyzing(targetDeck, false)

	if res.Err != nil {
		c.statusMessage = fmt.Sprintf("Audio fetch failed for %s: %v", c.queue[idx].Title, res.Err)
		c.queue[idx].Played = true
		c.scheduleNextStandby()
		return
	}

	// Update queue entry with discovered DSP features.
	c.queue[idx].BPM = res.Meta.BPM
	c.queue[idx].Key = res.Meta.Key
	c.queue[idx].Energy = res.Meta.AvgEnergy
	c.queue[idx].Duration = res.Meta.Duration
	c.queue[idx].Analyzed = true

	// Case 1: Initial opener track (or post-stop auto-start) goes straight onto active deck.
	if c.activeMeta == nil || c.pendingAuto {
		c.pendingAuto = false
		c.activeDeck = targetDeck
		c.activeIdx = idx
		mCopy := res.Meta
		c.activeMeta = &mCopy
		c.queue[idx].Played = true

		c.mixer.LoadDeck(targetDeck, res.Meta, res.PCM, res.Meta.OptimalCueIn, true)
		c.statusMessage = fmt.Sprintf(
			"Deck %s live: %s (%.1f BPM, %s) — Cue-In %s",
			targetDeck, res.Meta.Title, res.Meta.BPM, res.Meta.Key, res.Meta.OptimalCueIn.Round(time.Second),
		)

		// Immediately pre-fetch & analyze the next track for the standby deck!
		c.scheduleNextStandby()
		return
	}

	// Case 2: Standby deck pre-fetch finished -> load standby deck & arm automated MixPlan!
	c.standbyIdx = idx
	c.standbyTrack = &preparedTrack{
		queueIdx: idx,
		meta:     res.Meta,
		pcm:      res.PCM,
	}
	c.mixer.LoadDeck(targetDeck, res.Meta, res.PCM, res.Meta.OptimalCueIn, false)

	plan := BuildMixPlan(c.activeDeck, *c.activeMeta, res.Meta)
	c.mixer.ArmMixPlan(&plan)
	c.statusMessage = fmt.Sprintf(
		"MixPlan armed: %s -> %s at %s (%d bars, %.1f BPM)",
		c.activeMeta.Title, res.Meta.Title,
		plan.TriggerTime.Round(time.Second), plan.TransitionBars, plan.TargetBPM,
	)
}

func (c *Controller) scheduleNextStandby() {
	if len(c.queue) <= 1 {
		return
	}
	nextIdx := SelectNextTrackIndex(c.queue, c.activeIdx, c.mode, c.activeMeta, c.rng)
	if nextIdx < 0 {
		// Continuous party mode: reset played flags (except currently active track) so the music never stops!
		for i := range c.queue {
			if i != c.activeIdx {
				c.queue[i].Played = false
			}
		}
		nextIdx = SelectNextTrackIndex(c.queue, c.activeIdx, c.mode, c.activeMeta, c.rng)
	}
	if nextIdx >= 0 {
		c.dispatchAnalysis(nextIdx, c.activeDeck.Other())
	}
}

func (c *Controller) handleEngineEvent(ev EngineEvent) {
	switch ev.Type {
	case EngineEventMixStarted:
		c.statusMessage = fmt.Sprintf("Beatmatched EQ transition in progress -> Deck %s", c.activeDeck.Other())

	case EngineEventMixCompleted:
		c.promoteStandby(ev.ActiveDeck, ev.IncomingTrackID)

	case EngineEventTrackEnded:
		if c.standbyTrack != nil {
			newDeck, _, incomingID, ok := c.mixer.ForceSwapToStandby()
			if ok {
				c.promoteStandby(newDeck, incomingID)
				return
			}
		}
		if c.inflightIdx < 0 && len(c.queue) > 0 {
			c.pendingAuto = true
			c.scheduleNextStandby()
		}
	}
}

func (c *Controller) promoteStandby(newActiveDeck DeckID, incomingTrackID string) {
	c.activeDeck = newActiveDeck
	if c.standbyTrack != nil && c.standbyTrack.meta.ID == incomingTrackID {
		c.activeIdx = c.standbyTrack.queueIdx
		mCopy := c.standbyTrack.meta
		c.activeMeta = &mCopy
		if c.activeIdx >= 0 && c.activeIdx < len(c.queue) {
			c.queue[c.activeIdx].Played = true
		}
		c.statusMessage = fmt.Sprintf(
			"Deck %s live: %s (%.1f BPM, %s) — pre-analyzing next track",
			newActiveDeck, mCopy.Title, mCopy.BPM, mCopy.Key,
		)
	}
	c.standbyIdx = -1
	c.standbyTrack = nil

	// Background pre-fetch & analyze next upcoming track while current track plays.
	c.scheduleNextStandby()
}

func (c *Controller) buildSnapshot() TelemetrySnapshot {
	mt := c.mixer.Telemetry()

	queueCopy := make([]PlaylistTrack, len(c.queue))
	copy(queueCopy, c.queue)

	var authStatus AuthStatus
	if c.auth != nil {
		authStatus = c.auth.Status()
	}

	return TelemetrySnapshot{
		Timestamp:     time.Now().UTC(),
		State:         mt.State,
		ActiveDeck:    mt.ActiveDeck,
		Crossfader:    mt.Crossfader,
		MixProgress:   mt.MixProgress,
		PlaybackMode:  c.mode,
		PlaylistName:  c.playlistName,
		PlaylistURI:   c.playlistURI,
		DeckA:         mt.DeckA,
		DeckB:         mt.DeckB,
		CurrentPlan:   mt.ArmedPlan,
		Queue:         queueCopy,
		MasterRMS:     mt.MasterRMS,
		MasterVolume:  mt.MasterVolume,
		Muted:         mt.Muted,
		Auth:          authStatus,
		StatusMessage: c.statusMessage,
	}
}

func (c *Controller) broadcastTelemetry() {
	snap := c.buildSnapshot()

	c.subMu.Lock()
	c.lastSnapshot = snap
	for ch := range c.subscribers {
		select {
		case ch <- snap:
		default:
			// Drop oldest frame for slow WebSocket consumer.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
	c.subMu.Unlock()
}
