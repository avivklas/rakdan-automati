package dj

import (
	"context"
	"sync"
	"testing"
	"time"
)

type loadRecord struct {
	deck     DeckID
	trackID  string
	cueStart time.Duration
	autoPlay bool
}

type recordingMixer struct {
	mu         sync.Mutex
	state      EngineState
	activeDeck DeckID
	deckA      DeckSnapshot
	deckB      DeckSnapshot
	armedPlan  *MixPlan
	events     chan EngineEvent
	loads      []loadRecord
}

func newRecordingMixer() *recordingMixer {
	return &recordingMixer{
		state:      StateIdle,
		activeDeck: DeckA,
		deckA:      DeckSnapshot{ID: DeckA},
		deckB:      DeckSnapshot{ID: DeckB},
		events:     make(chan EngineEvent, 8),
	}
}

func (m *recordingMixer) deckPtr(id DeckID) *DeckSnapshot {
	if id == DeckB {
		return &m.deckB
	}
	return &m.deckA
}

func (m *recordingMixer) LoadDeck(id DeckID, meta TrackMetadata, pcm PCMData, cueStart time.Duration, autoPlay bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := meta
	d := m.deckPtr(id)
	d.Track = &cp
	d.Duration = meta.Duration
	if pcm != nil {
		d.Position = cueStart
	} else {
		d.Position = 0
	}
	d.Playing = autoPlay
	d.Analyzing = false
	m.loads = append(m.loads, loadRecord{
		deck:     id,
		trackID:  meta.ID,
		cueStart: cueStart,
		autoPlay: autoPlay,
	})
	if autoPlay {
		m.activeDeck = id
		m.state = StatePlaying
	}
}

func (m *recordingMixer) SetDeckAnalyzing(id DeckID, analyzing bool) {
	m.mu.Lock()
	m.deckPtr(id).Analyzing = analyzing
	m.mu.Unlock()
}

func (m *recordingMixer) ArmMixPlan(plan *MixPlan) {
	m.mu.Lock()
	if plan == nil {
		m.armedPlan = nil
	} else {
		cp := *plan
		m.armedPlan = &cp
	}
	m.mu.Unlock()
}

func (m *recordingMixer) Play() {
	m.mu.Lock()
	m.state = StatePlaying
	m.deckPtr(m.activeDeck).Playing = true
	m.mu.Unlock()
}

func (m *recordingMixer) Pause() {
	m.mu.Lock()
	m.state = StatePaused
	m.mu.Unlock()
}

func (m *recordingMixer) Stop() {
	m.mu.Lock()
	m.state = StateIdle
	m.armedPlan = nil
	m.deckA.Playing = false
	m.deckB.Playing = false
	m.mu.Unlock()
}

func (m *recordingMixer) SetMasterVolume(vol float64) {}
func (m *recordingMixer) SetMuted(muted bool)         {}

func (m *recordingMixer) TriggerMixNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.armedPlan == nil {
		return false
	}
	m.state = StateMixing
	m.deckA.Playing = true
	m.deckB.Playing = true
	return true
}

func (m *recordingMixer) ForceSwapToStandby() (DeckID, string, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.deckPtr(m.activeDeck)
	inID := m.activeDeck.Other()
	in := m.deckPtr(inID)
	if in.Track == nil {
		return m.activeDeck, "", "", false
	}
	var finishedID string
	if out.Track != nil {
		finishedID = out.Track.ID
	}
	out.Playing = false
	in.Playing = true
	m.activeDeck = inID
	m.armedPlan = nil
	m.state = StatePlaying
	return inID, finishedID, in.Track.ID, true
}

func (m *recordingMixer) Telemetry() EngineTelemetry {
	m.mu.Lock()
	defer m.mu.Unlock()
	var planCopy *MixPlan
	if m.armedPlan != nil {
		cp := *m.armedPlan
		planCopy = &cp
	}
	return EngineTelemetry{
		State:      m.state,
		ActiveDeck: m.activeDeck,
		DeckA:      m.deckA,
		DeckB:      m.deckB,
		ArmedPlan:  planCopy,
	}
}

func (m *recordingMixer) EngineEvents() <-chan EngineEvent { return m.events }

type immediateAnalyzer struct{}

func (immediateAnalyzer) Enqueue(track PlaylistTrack, resultCh chan AnalyzedTrack) {
	go func() {
		resultCh <- AnalyzedTrack{
			TrackID: track.ID,
			Meta: TrackMetadata{
				ID:            track.ID,
				URI:           track.URI,
				Title:         track.Title,
				Artist:        track.Artist,
				Duration:      180 * time.Second,
				BPM:           126.0,
				Key:           "8A",
				OptimalCueIn:  16 * time.Second,
				OptimalCueOut: 160 * time.Second,
				Analyzed:      true,
			},
			PCM: struct{}{},
		}
	}()
}

type manualAnalyzer struct {
	mu      sync.Mutex
	pending []struct {
		track    PlaylistTrack
		resultCh chan AnalyzedTrack
	}
	notify chan struct{}
}

func newManualAnalyzer() *manualAnalyzer {
	return &manualAnalyzer{notify: make(chan struct{}, 16)}
}

func (a *manualAnalyzer) Enqueue(track PlaylistTrack, resultCh chan AnalyzedTrack) {
	a.mu.Lock()
	a.pending = append(a.pending, struct {
		track    PlaylistTrack
		resultCh chan AnalyzedTrack
	}{track: track, resultCh: resultCh})
	a.mu.Unlock()
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

func (a *manualAnalyzer) completeNext(t *testing.T) PlaylistTrack {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		a.mu.Lock()
		if len(a.pending) > 0 {
			job := a.pending[0]
			a.pending = a.pending[1:]
			a.mu.Unlock()
			job.resultCh <- AnalyzedTrack{
				TrackID: job.track.ID,
				Meta: TrackMetadata{
					ID:            job.track.ID,
					URI:           job.track.URI,
					Title:         job.track.Title,
					Artist:        job.track.Artist,
					Duration:      180 * time.Second,
					BPM:           128.0,
					Key:           "9A",
					OptimalCueIn:  12 * time.Second,
					OptimalCueOut: 162 * time.Second,
					Analyzed:      true,
				},
				PCM: struct{}{},
			}
			return job.track
		}
		a.mu.Unlock()
		select {
		case <-a.notify:
		case <-deadline:
			t.Fatal("timed out waiting for analyzer job")
		}
	}
}

func waitSnapshot(t *testing.T, ctrl *Controller, cond func(TelemetrySnapshot) bool) TelemetrySnapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := ctrl.Snapshot()
		if cond(snap) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for controller snapshot condition; last=%+v", ctrl.Snapshot())
	return TelemetrySnapshot{}
}

func TestControllerQueueNextLocalMixerChangesNonPlayingDeck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mixer := newRecordingMixer()
	ctrl := NewController(mixer, immediateAnalyzer{}, stubAuth{canList: false})
	go ctrl.Run(ctx)

	tracks := []PlaylistTrack{
		{ID: "t1", Title: "Track One", Artist: "A1", Duration: 180 * time.Second},
		{ID: "t2", Title: "Track Two", Artist: "A2", Duration: 180 * time.Second},
		{ID: "t3", Title: "Track Three", Artist: "A3", Duration: 180 * time.Second},
		{ID: "t4", Title: "Track Four", Artist: "A4", Duration: 180 * time.Second},
	}

	if err := ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "Local Set",
		PlaylistURI:  "demo:party",
		Tracks:       tracks,
		Mode:         ModeSequential,
	}); err != nil {
		t.Fatalf("CmdLoadPlaylist failed: %v", err)
	}

	// Initially Deck A plays t1, Deck B cues t2.
	snap := waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckA.Track != nil && s.DeckA.Track.ID == "t1" &&
			s.DeckB.Track != nil && s.DeckB.Track.ID == "t2" &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == "t2"
	})
	if snap.ActiveDeck != DeckA || !snap.DeckA.Playing {
		t.Fatalf("expected Deck A playing t1, got active=%s playing=%v", snap.ActiveDeck, snap.DeckA.Playing)
	}

	// Clicking the currently playing track should be rejected and leave Deck A & B untouched.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 0}); err == nil {
		t.Fatalf("expected error when queuing currently playing track on Deck A")
	}

	// Clicking Track 4 (index 3) while Deck A is playing should replace Deck B without touching Deck A.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 3}); err != nil {
		t.Fatalf("CmdQueueNext(3) failed: %v", err)
	}

	snap = waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckB.Track != nil && s.DeckB.Track.ID == "t4" &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == "t4"
	})
	if snap.ActiveDeck != DeckA || snap.DeckA.Track == nil || snap.DeckA.Track.ID != "t1" || !snap.DeckA.Playing {
		t.Fatalf("expected Deck A to keep playing t1 uninterrupted, got %+v", snap.DeckA)
	}
	if snap.DeckB.Playing {
		t.Fatalf("expected Deck B to remain cued (not playing), got playing=true")
	}
	if snap.CurrentPlan.OutgoingTrackID != "t1" || snap.CurrentPlan.IncomingTrackID != "t4" {
		t.Fatalf("expected armed MixPlan t1 -> t4, got %+v", snap.CurrentPlan)
	}

	// Skip transitions to Deck B (now playing t4), making Deck A the non-playing deck!
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSkip}); err != nil {
		t.Fatalf("CmdSkip failed: %v", err)
	}
	waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.ActiveDeck == DeckB && s.DeckB.Track != nil && s.DeckB.Track.ID == "t4" && s.DeckB.Playing &&
			s.CurrentPlan != nil && s.CurrentPlan.OutgoingTrackID == "t4"
	})

	// Now Deck B is playing t4 -> clicking Track 3 (index 2) must replace Deck A without touching Deck B!
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 2}); err != nil {
		t.Fatalf("CmdQueueNext(2) while Deck B active failed: %v", err)
	}
	snap = waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckA.Track != nil && s.DeckA.Track.ID == "t3" &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == "t3"
	})
	if snap.ActiveDeck != DeckB || snap.DeckB.Track == nil || snap.DeckB.Track.ID != "t4" || !snap.DeckB.Playing {
		t.Fatalf("expected Deck B to keep playing t4 uninterrupted, got %+v", snap.DeckB)
	}
	if snap.DeckA.Playing {
		t.Fatalf("expected Deck A to remain cued (not playing), got playing=true")
	}
	if snap.CurrentPlan.OutgoingTrackID != "t4" || snap.CurrentPlan.IncomingTrackID != "t3" {
		t.Fatalf("expected armed MixPlan t4 -> t3, got %+v", snap.CurrentPlan)
	}
}

func TestControllerQueueNextSupersedesInflightAndDefersDuringMix(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mixer := newRecordingMixer()
	analyzer := newManualAnalyzer()
	ctrl := NewController(mixer, analyzer, stubAuth{canList: false})
	go ctrl.Run(ctx)

	tracks := []PlaylistTrack{
		{ID: "t1", Title: "Track 1", Artist: "A", Duration: 180 * time.Second},
		{ID: "t2", Title: "Track 2", Artist: "A", Duration: 180 * time.Second},
		{ID: "t3", Title: "Track 3", Artist: "A", Duration: 180 * time.Second},
		{ID: "t4", Title: "Track 4", Artist: "A", Duration: 180 * time.Second},
	}

	if err := ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "Manual Analysis Set",
		PlaylistURI:  "demo:party",
		Tracks:       tracks,
		Mode:         ModeSequential,
	}); err != nil {
		t.Fatalf("CmdLoadPlaylist failed: %v", err)
	}

	// Complete opener t1 -> Deck A starts playing t1, and t2 is automatically enqueued for Deck B.
	if tr := analyzer.completeNext(t); tr.ID != "t1" {
		t.Fatalf("expected opener t1, got %s", tr.ID)
	}
	waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckA.Track != nil && s.DeckA.Track.ID == "t1" && s.DeckB.Analyzing
	})

	// While t2 is still being analyzed for Deck B, user clicks t4 -> Deck B immediately displays t4 analyzing.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 3}); err != nil {
		t.Fatalf("CmdQueueNext(3) while t2 inflight failed: %v", err)
	}
	snap := ctrl.Snapshot()
	if snap.DeckB.Track == nil || snap.DeckB.Track.ID != "t4" || !snap.DeckB.Analyzing {
		t.Fatalf("expected Deck B placeholder for t4 analyzing, got %+v", snap.DeckB)
	}

	// Finishing stale t2 must NOT load t2 onto Deck B; it must dispatch t4 instead.
	if tr := analyzer.completeNext(t); tr.ID != "t2" {
		t.Fatalf("expected inflight t2 to complete first, got %s", tr.ID)
	}
	if tr := analyzer.completeNext(t); tr.ID != "t4" {
		t.Fatalf("expected superseded standby to dispatch t4 next, got %s", tr.ID)
	}
	waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckB.Track != nil && s.DeckB.Track.ID == "t4" && !s.DeckB.Analyzing &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == "t4"
	})

	// Start mix from Deck A (t1) -> Deck B (t4). While StateMixing, clicking t3 defers until mix completes.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdMixNow}); err != nil {
		t.Fatalf("CmdMixNow failed: %v", err)
	}
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 2}); err != nil {
		t.Fatalf("CmdQueueNext(2) during mix failed: %v", err)
	}

	// Emit MixCompleted (Deck B becomes active with t4) -> Deck A must automatically analyze deferred t3!
	mixer.mu.Lock()
	mixer.activeDeck = DeckB
	mixer.state = StatePlaying
	mixer.deckA.Playing = false
	mixer.deckB.Playing = true
	mixer.armedPlan = nil
	mixer.mu.Unlock()
	mixer.events <- EngineEvent{
		Type:            EngineEventMixCompleted,
		ActiveDeck:      DeckB,
		FinishedTrackID: "t1",
		IncomingTrackID: "t4",
	}

	if tr := analyzer.completeNext(t); tr.ID != "t3" {
		t.Fatalf("expected deferred t3 to be analyzed on newly freed Deck A, got %s", tr.ID)
	}
	snap = waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.ActiveDeck == DeckB && s.DeckA.Track != nil && s.DeckA.Track.ID == "t3" &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == "t3"
	})
	if snap.DeckB.Track == nil || snap.DeckB.Track.ID != "t4" {
		t.Fatalf("expected Deck B still playing t4, got %+v", snap.DeckB)
	}
}

func TestControllerSpotifyConnectQueueNextChangesDeckBWithoutInterruptingDeckA(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mixer := newStubMixer()
	ctrl := NewController(mixer, stubAnalyzer{}, stubAuth{canList: true})
	player := &fakeSpotifyPlayer{
		devices: []SpotifyDevice{
			{ID: "pi-1", Name: "Rakdan Automati", Type: "Speaker", IsActive: true, VolumePercent: 85, SupportsVolume: true},
		},
	}
	ctrl.SetSpotifyPlayer(player, false)
	go ctrl.Run(ctx)

	tracks := []PlaylistTrack{
		{ID: "t1", URI: "spotify:track:t1", Title: "Song 1", Artist: "A1", Duration: 200 * time.Second},
		{ID: "t2", URI: "spotify:track:t2", Title: "Song 2", Artist: "A2", Duration: 210 * time.Second},
		{ID: "t3", URI: "spotify:track:t3", Title: "Song 3", Artist: "A3", Duration: 220 * time.Second},
		{ID: "t4", URI: "spotify:track:t4", Title: "Song 4", Artist: "A4", Duration: 230 * time.Second},
	}

	if err := ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "Spotify Set",
		PlaylistURI:  "spotify:playlist:set1",
		Tracks:       tracks,
		Mode:         ModeSequential,
	}); err != nil {
		t.Fatalf("CmdLoadPlaylist failed: %v", err)
	}

	player.mu.Lock()
	initialStarts := player.startCalls
	player.mu.Unlock()

	// Clicking Song 4 (index 3) must update Deck B ("Up Next") WITHOUT interrupting Deck A.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 3}); err != nil {
		t.Fatalf("CmdQueueNext(3) failed: %v", err)
	}

	snap := ctrl.Snapshot()
	if snap.DeckA.Track == nil || snap.DeckA.Track.ID != "t1" {
		t.Fatalf("expected Deck A still playing t1, got %+v", snap.DeckA)
	}
	if snap.DeckB.Track == nil || snap.DeckB.Track.ID != "t4" {
		t.Fatalf("expected Deck B Up Next to change to t4, got %+v", snap.DeckB)
	}
	player.mu.Lock()
	if player.startCalls != initialStarts {
		t.Fatalf("expected StartPlayback NOT called when queueing next track (got %d calls, want %d)", player.startCalls, initialStarts)
	}
	player.mu.Unlock()

	// Clicking the currently playing track (index 0) returns an error.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 0}); err == nil {
		t.Fatalf("expected error when queueing currently playing Spotify track")
	}

	// Clicking Skip while t4 is queued on Deck B starts t4 on Spotify Connect and clears override.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSkip}); err != nil {
		t.Fatalf("CmdSkip failed: %v", err)
	}
	player.mu.Lock()
	gotOffset := player.lastOffset
	player.mu.Unlock()
	if gotOffset != "spotify:track:t4" {
		t.Fatalf("expected Skip to start queued track spotify:track:t4, got offset %q", gotOffset)
	}
	snap = ctrl.Snapshot()
	if snap.DeckA.Track == nil || snap.DeckA.Track.ID != "t4" {
		t.Fatalf("expected Deck A now playing t4, got %+v", snap.DeckA)
	}
	// After playing t4 (index 3), default next wraps to t1 (index 0).
	if snap.DeckB.Track == nil || snap.DeckB.Track.ID != "t1" {
		t.Fatalf("expected Deck B default next t1, got %+v", snap.DeckB)
	}

	// Queue Song 3 (index 2) and simulate poll near end of t4 (<= 6s left) -> AddToQueue is called.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdQueueNext, TrackIndex: 2}); err != nil {
		t.Fatalf("CmdQueueNext(2) failed: %v", err)
	}
	ctrl.spPollCh <- spotifyPollResult{
		state: &SpotifyPlaybackState{
			IsPlaying:   true,
			ProgressMS:  226000, // 4 seconds left out of 230s
			DurationMS:  230000,
			TrackID:     "t4",
			TrackURI:    "spotify:track:t4",
			TrackTitle:  "Song 4",
			TrackArtist: "A4",
		},
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		player.mu.Lock()
		n := len(player.queuedURIs)
		var first string
		if n > 0 {
			first = player.queuedURIs[0]
		}
		player.mu.Unlock()
		if n > 0 {
			if first != "spotify:track:t3" {
				t.Fatalf("expected AddToQueue(spotify:track:t3), got %q", first)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for AddToQueue to be called near track end")
}

type richBeatAnalyzer struct{}

func (richBeatAnalyzer) Enqueue(track PlaylistTrack, resultCh chan AnalyzedTrack) {
	go func() {
		resultCh <- AnalyzedTrack{
			TrackID: track.ID,
			Meta: TrackMetadata{
				ID:            track.ID,
				URI:           track.URI,
				Title:         track.Title,
				Artist:        track.Artist,
				Duration:      180 * time.Second,
				BPM:           120.0,
				Key:           "8A",
				OptimalCueIn:  2 * time.Second,
				OptimalCueOut: 170 * time.Second,
				BeatCueIn:     14 * time.Second,
				BeatCueOut:    152 * time.Second,
				MelodyCueIn:   2 * time.Second,
				HasBeat:       true,
				Analyzed:      true,
			},
			PCM: struct{}{},
		}
	}()
}

func TestControllerSetStrategyLiveRearmsStandby(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mixer := newRecordingMixer()
	ctrl := NewController(mixer, richBeatAnalyzer{}, stubAuth{canList: false})
	go ctrl.Run(ctx)

	tracks := []PlaylistTrack{
		{ID: "s1", Title: "Song 1", Artist: "A", Duration: 180 * time.Second},
		{ID: "s2", Title: "Song 2", Artist: "B", Duration: 180 * time.Second},
	}

	if err := ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "Strategy Test Set",
		PlaylistURI:  "demo:party",
		Tracks:       tracks,
		Mode:         ModeSequential,
	}); err != nil {
		t.Fatalf("CmdLoadPlaylist failed: %v", err)
	}

	// Default strategy is party -> Smart Party DJ plans bar-locked vocal overlay / groove transition.
	snap := waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
		return s.DeckA.Track != nil && s.DeckB.Track != nil && s.CurrentPlan != nil
	})
	if snap.CueStrategy != StrategyParty || snap.CurrentPlan.Strategy != StrategyParty {
		t.Fatalf("expected default party strategy, got snap=%q plan=%+v", snap.CueStrategy, snap.CurrentPlan)
	}
	if snap.CurrentPlan.EffectiveStyle() == StyleSmoothFade {
		t.Fatalf("expected default party strategy not to rely on smooth_fade on rhythmic tracks: %+v", snap.CurrentPlan)
	}

	// Switch live to conservative -> re-arms with OptimalCueIn (2s).
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSetStrategy, Strategy: StrategyConservative}); err != nil {
		t.Fatalf("CmdSetStrategy(conservative) failed: %v", err)
	}
	snap = ctrl.Snapshot()
	if snap.CueStrategy != StrategyConservative || snap.CurrentPlan == nil || snap.CurrentPlan.IncomingStart != 2*time.Second {
		t.Fatalf("expected re-armed conservative plan with IncomingStart=2s, got snap=%q plan=%+v", snap.CueStrategy, snap.CurrentPlan)
	}

	// Switch live to keep_the_beat -> Deck A stays playing, Deck B plan re-arms with BeatCueIn (14s).
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSetStrategy, Strategy: StrategyKeepTheBeat}); err != nil {
		t.Fatalf("CmdSetStrategy(keep_the_beat) failed: %v", err)
	}
	snap = ctrl.Snapshot()
	if snap.CueStrategy != StrategyKeepTheBeat {
		t.Fatalf("expected CueStrategy=keep_the_beat, got %q", snap.CueStrategy)
	}
	if !snap.DeckA.Playing || snap.DeckA.Track.ID != "s1" {
		t.Fatalf("expected Deck A to stay playing s1 uninterrupted, got %+v", snap.DeckA)
	}
	if snap.CurrentPlan == nil || snap.CurrentPlan.Strategy != StrategyKeepTheBeat || snap.CurrentPlan.IncomingStart != 14*time.Second {
		t.Fatalf("expected re-armed KeepTheBeat plan with IncomingStart=14s, got %+v", snap.CurrentPlan)
	}

	// Switch live to mashup -> re-arms with melody lead-in before BeatCueIn and BeatSwapProgress.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSetStrategy, Strategy: StrategyMashup}); err != nil {
		t.Fatalf("CmdSetStrategy(mashup) failed: %v", err)
	}
	snap = ctrl.Snapshot()
	if snap.CueStrategy != StrategyMashup {
		t.Fatalf("expected CueStrategy=mashup, got %q", snap.CueStrategy)
	}
	if snap.CurrentPlan == nil || snap.CurrentPlan.Strategy != StrategyMashup {
		t.Fatalf("expected re-armed Mashup plan, got %+v", snap.CurrentPlan)
	}
	if snap.CurrentPlan.IncomingStart >= 14*time.Second {
		t.Fatalf("expected Mashup IncomingStart < BeatCueIn(14s), got %v", snap.CurrentPlan.IncomingStart)
	}
	if snap.CurrentPlan.BeatSwapProgress < 0.84 || snap.CurrentPlan.BeatSwapProgress > 0.94 {
		t.Fatalf("expected Mashup BeatSwapProgress in [0.84, 0.94], got %.3f", snap.CurrentPlan.BeatSwapProgress)
	}
}

func TestControllerFirstSongPlaysFromStartAcrossStrategies(t *testing.T) {
	strategies := []struct {
		strategy           CueStrategy
		wantStandbyCueIn   time.Duration
		wantPlanStartLT    time.Duration
		wantPlanStartExact time.Duration
	}{
		{
			strategy:         StrategyParty,
			wantStandbyCueIn: 14 * time.Second,
			wantPlanStartLT:  14 * time.Second,
		},
		{
			strategy:           StrategyConservative,
			wantStandbyCueIn:   2 * time.Second,
			wantPlanStartExact: 2 * time.Second,
		},
		{
			strategy:           StrategyKeepTheBeat,
			wantStandbyCueIn:   14 * time.Second,
			wantPlanStartExact: 14 * time.Second,
		},
		{
			strategy:         StrategyMashup,
			wantStandbyCueIn: 14 * time.Second,
			wantPlanStartLT:  14 * time.Second,
		},
	}

	for _, tc := range strategies {
		t.Run(string(tc.strategy), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			mixer := newRecordingMixer()
			ctrl := NewController(mixer, richBeatAnalyzer{}, stubAuth{canList: false})
			ctrl.SetStrategy(tc.strategy)
			go ctrl.Run(ctx)

			tracks := []PlaylistTrack{
				{ID: "first", Title: "Opener", Artist: "A", Duration: 180 * time.Second},
				{ID: "second", Title: "Followup", Artist: "B", Duration: 180 * time.Second},
				{ID: "third", Title: "Third", Artist: "C", Duration: 180 * time.Second},
			}

			if err := ctrl.SendCommand(ctx, Command{
				Type:         CmdLoadPlaylist,
				PlaylistName: "Opener Start Set",
				PlaylistURI:  "demo:party",
				Tracks:       tracks,
				Mode:         ModeSequential,
				Strategy:     tc.strategy,
			}); err != nil {
				t.Fatalf("CmdLoadPlaylist failed: %v", err)
			}

			snap := waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
				return s.DeckA.Track != nil && s.DeckA.Track.ID == "first" &&
					s.DeckB.Track != nil && s.DeckB.Track.ID == "second" &&
					s.CurrentPlan != nil
			})

			// Very first song in the playlist must start at 0:00, not at OptimalCueIn / BeatCueIn.
			if snap.DeckA.Position != 0 {
				t.Fatalf("expected opener DeckA.Position=0, got %v", snap.DeckA.Position)
			}
			// Standby track still cues at the strategy's mix cue.
			if snap.DeckB.Position != tc.wantStandbyCueIn {
				t.Fatalf("expected standby DeckB.Position=%v, got %v", tc.wantStandbyCueIn, snap.DeckB.Position)
			}
			if tc.wantPlanStartExact > 0 && snap.CurrentPlan.IncomingStart != tc.wantPlanStartExact {
				t.Fatalf("expected MixPlan.IncomingStart=%v, got %v", tc.wantPlanStartExact, snap.CurrentPlan.IncomingStart)
			}
			if tc.wantPlanStartLT > 0 && snap.CurrentPlan.IncomingStart >= tc.wantPlanStartLT {
				t.Fatalf("expected MixPlan.IncomingStart < %v, got %v", tc.wantPlanStartLT, snap.CurrentPlan.IncomingStart)
			}

			// Mid-playlist jump via CmdPlayTrack must still use the strategy's mix cue (not 0).
			if err := ctrl.SendCommand(ctx, Command{Type: CmdPlayTrack, TrackIndex: 2}); err != nil {
				t.Fatalf("CmdPlayTrack(2) failed: %v", err)
			}
			snap = waitSnapshot(t, ctrl, func(s TelemetrySnapshot) bool {
				return s.DeckA.Track != nil && s.DeckA.Track.ID == "third" && s.DeckA.Playing
			})
			if snap.DeckA.Position != tc.wantStandbyCueIn {
				t.Fatalf("expected mid-playlist track to cue at %v, got %v", tc.wantStandbyCueIn, snap.DeckA.Position)
			}

			mixer.mu.Lock()
			loads := append([]loadRecord(nil), mixer.loads...)
			mixer.mu.Unlock()
			if len(loads) < 2 {
				t.Fatalf("expected at least 2 LoadDeck calls, got %d", len(loads))
			}
			if loads[0].trackID != "first" || loads[0].cueStart != 0 || !loads[0].autoPlay {
				t.Fatalf("expected first LoadDeck call for opener with cueStart=0 autoPlay=true, got %+v", loads[0])
			}
		})
	}
}

