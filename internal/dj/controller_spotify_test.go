package dj

import (
	"context"
	"sync"
	"testing"
	"time"
)

type stubMixer struct {
	mu      sync.Mutex
	vol     float64
	muted   bool
	stopped bool
	events  chan EngineEvent
}

func newStubMixer() *stubMixer {
	return &stubMixer{vol: 0.85, events: make(chan EngineEvent, 4)}
}

func (m *stubMixer) LoadDeck(id DeckID, meta TrackMetadata, pcm PCMData, cueStart time.Duration, autoPlay bool) {
}
func (m *stubMixer) SetDeckAnalyzing(id DeckID, analyzing bool) {}
func (m *stubMixer) ArmMixPlan(plan *MixPlan)                   {}
func (m *stubMixer) Play()                                      {}
func (m *stubMixer) Pause()                                     {}
func (m *stubMixer) Stop() {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
}
func (m *stubMixer) SetMasterVolume(vol float64) {
	m.mu.Lock()
	m.vol = vol
	m.mu.Unlock()
}
func (m *stubMixer) SetMuted(muted bool) {
	m.mu.Lock()
	m.muted = muted
	m.mu.Unlock()
}
func (m *stubMixer) TriggerMixNow() bool { return false }
func (m *stubMixer) ForceSwapToStandby() (DeckID, string, string, bool) {
	return DeckA, "", "", false
}
func (m *stubMixer) Telemetry() EngineTelemetry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return EngineTelemetry{State: StateIdle, ActiveDeck: DeckA, MasterVolume: m.vol, Muted: m.muted}
}
func (m *stubMixer) EngineEvents() <-chan EngineEvent { return m.events }

type stubAnalyzer struct{}

func (stubAnalyzer) Enqueue(track PlaylistTrack, resultCh chan AnalyzedTrack) {}

type stubAuth struct{ canList bool }

func (a stubAuth) Status() AuthStatus {
	return AuthStatus{Authenticated: a.canList, CanListLibrary: a.canList, Method: "oauth_pkce"}
}

type fakeSpotifyPlayer struct {
	mu          sync.Mutex
	devices     []SpotifyDevice
	pollState   *SpotifyPlaybackState
	lastDevID   string
	lastContext string
	lastOffset  string
	lastVol     int
	paused      bool
	startCalls  int
	nextCalls   int
	queuedURIs  []string
}

func (f *fakeSpotifyPlayer) ListDevices(ctx context.Context) ([]SpotifyDevice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]SpotifyDevice, len(f.devices))
	copy(out, f.devices)
	return out, nil
}
func (f *fakeSpotifyPlayer) PlaybackState(ctx context.Context) (*SpotifyPlaybackState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pollState == nil {
		return nil, nil
	}
	cp := *f.pollState
	return &cp, nil
}
func (f *fakeSpotifyPlayer) StartPlayback(ctx context.Context, deviceID, contextURI string, trackURIs []string, offsetURI string, positionMS int) error {
	f.mu.Lock()
	f.startCalls++
	f.lastDevID = deviceID
	f.lastContext = contextURI
	f.lastOffset = offsetURI
	f.paused = false
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) PausePlayback(ctx context.Context, deviceID string) error {
	f.mu.Lock()
	f.paused = true
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) ResumePlayback(ctx context.Context, deviceID string) error {
	f.mu.Lock()
	f.paused = false
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) NextTrack(ctx context.Context, deviceID string) error {
	f.mu.Lock()
	f.nextCalls++
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) AddToQueue(ctx context.Context, deviceID string, trackURI string) error {
	f.mu.Lock()
	f.queuedURIs = append(f.queuedURIs, trackURI)
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) SetVolume(ctx context.Context, deviceID string, volumePercent int) error {
	f.mu.Lock()
	f.lastVol = volumePercent
	f.mu.Unlock()
	return nil
}
func (f *fakeSpotifyPlayer) SetShuffle(ctx context.Context, deviceID string, shuffle bool) error {
	return nil
}
func (f *fakeSpotifyPlayer) TransferPlayback(ctx context.Context, deviceID string, play bool) error {
	f.mu.Lock()
	f.lastDevID = deviceID
	f.mu.Unlock()
	return nil
}

func TestControllerSpotifyConnectFullSongs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mixer := newStubMixer()
	ctrl := NewController(mixer, stubAnalyzer{}, stubAuth{canList: true})
	player := &fakeSpotifyPlayer{
		devices: []SpotifyDevice{
			{ID: "phone-1", Name: "Pixel 9", Type: "Smartphone", IsActive: true, VolumePercent: 70, SupportsVolume: true},
			{ID: "pi-1", Name: "Rakdan Automati", Type: "Speaker", IsActive: false, VolumePercent: 85, SupportsVolume: true},
		},
	}
	ctrl.SetSpotifyPlayer(player, false)
	go ctrl.Run(ctx)

	tracks := []PlaylistTrack{
		{ID: "t1", URI: "spotify:track:t1", Title: "Full Song One", Artist: "Artist A", Duration: 225 * time.Second},
		{ID: "t2", URI: "spotify:track:t2", Title: "Full Song Two", Artist: "Artist B", Duration: 252 * time.Second},
	}

	err := ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "My Party Mix",
		PlaylistURI:  "spotify:playlist:my123",
		Tracks:       tracks,
		Mode:         ModeSequential,
	})
	if err != nil {
		t.Fatalf("CmdLoadPlaylist failed: %v", err)
	}

	snap := ctrl.Snapshot()
	if snap.PlaybackBackend != BackendSpotifyConnect {
		t.Fatalf("expected BackendSpotifyConnect, got %q", snap.PlaybackBackend)
	}
	if snap.ActiveDeviceID != "pi-1" || snap.ActiveDeviceName != "Rakdan Automati" {
		t.Fatalf("expected auto-selection of Pi speaker 'Rakdan Automati', got %q (%q)", snap.ActiveDeviceName, snap.ActiveDeviceID)
	}
	if snap.DeckA.Duration != 225*time.Second {
		t.Fatalf("expected full song duration 225s, got %v", snap.DeckA.Duration)
	}
	if snap.DeckB.Track == nil || snap.DeckB.Track.Title != "Full Song Two" || snap.DeckB.Duration != 252*time.Second {
		t.Fatalf("expected Deck B Up Next to show Full Song Two (252s), got %+v", snap.DeckB)
	}

	// Master volume forwards directly to Spotify Connect speaker.
	vol := 0.60
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSetVolume, Volume: &vol}); err != nil {
		t.Fatalf("CmdSetVolume failed: %v", err)
	}
	if player.lastVol != 60 {
		t.Errorf("expected Spotify speaker volume 60, got %d", player.lastVol)
	}

	// Skip advances via Spotify Connect NextTrack.
	if err := ctrl.SendCommand(ctx, Command{Type: CmdSkip}); err != nil {
		t.Fatalf("CmdSkip failed: %v", err)
	}
	if player.nextCalls != 1 {
		t.Errorf("expected NextTrack called once, got %d", player.nextCalls)
	}

	// When no speaker is available, fail loudly instead of silently playing 52s synth.
	player.mu.Lock()
	player.devices = nil
	player.mu.Unlock()
	err = ctrl.SendCommand(ctx, Command{
		Type:         CmdLoadPlaylist,
		PlaylistName: "No Speaker Test",
		PlaylistURI:  "spotify:playlist:nospeaker",
		Tracks:       tracks,
		Mode:         ModeSequential,
	})
	if err == nil {
		t.Fatalf("expected error when no Spotify Connect speaker is available")
	}
}
