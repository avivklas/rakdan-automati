package audio

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"rakdan-automati/internal/dj"
)

type mockPipeSpotifyPlayer struct {
	mu             sync.Mutex
	fifoPath       string
	pcmBytes       []byte
	startedContext string
	startedOffset  string
	startedURI     string
	startedDev     string
	pausedCount    int
	volSet         int
}

func (m *mockPipeSpotifyPlayer) ListDevices(ctx context.Context) ([]dj.SpotifyDevice, error) {
	return []dj.SpotifyDevice{
		{ID: "pi-pipe", Name: "Rakdan Automati", Type: "Speaker", IsActive: true, VolumePercent: 100, SupportsVolume: true},
	}, nil
}
func (m *mockPipeSpotifyPlayer) PlaybackState(ctx context.Context) (*dj.SpotifyPlaybackState, error) {
	return nil, nil
}
func (m *mockPipeSpotifyPlayer) StartPlayback(ctx context.Context, deviceID, contextURI string, trackURIs []string, offsetURI string, positionMS int) error {
	m.mu.Lock()
	m.startedDev = deviceID
	m.startedContext = contextURI
	m.startedOffset = offsetURI
	if len(trackURIs) > 0 {
		m.startedURI = trackURIs[0]
	}
	fifo := m.fifoPath
	data := m.pcmBytes
	m.mu.Unlock()

	// Simulate librespot --backend pipe streaming raw 44.1 kHz S16_LE stereo PCM faster than real-time.
	go func() {
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer f.Close()
		const step = 32768
		for off := 0; off < len(data); off += step {
			end := off + step
			if end > len(data) {
				end = len(data)
			}
			_, _ = f.Write(data[off:end])
		}
	}()
	return nil
}
func (m *mockPipeSpotifyPlayer) PausePlayback(ctx context.Context, deviceID string) error {
	m.mu.Lock()
	m.pausedCount++
	m.mu.Unlock()
	return nil
}
func (m *mockPipeSpotifyPlayer) ResumePlayback(ctx context.Context, deviceID string) error { return nil }
func (m *mockPipeSpotifyPlayer) NextTrack(ctx context.Context, deviceID string) error      { return nil }
func (m *mockPipeSpotifyPlayer) AddToQueue(ctx context.Context, deviceID string, trackURI string) error {
	return nil
}
func (m *mockPipeSpotifyPlayer) SetVolume(ctx context.Context, deviceID string, volumePercent int) error {
	m.mu.Lock()
	m.volSet = volumePercent
	m.mu.Unlock()
	return nil
}
func (m *mockPipeSpotifyPlayer) SetShuffle(ctx context.Context, deviceID string, shuffle bool) error {
	return nil
}
func (m *mockPipeSpotifyPlayer) TransferPlayback(ctx context.Context, deviceID string, play bool) error {
	return nil
}

func TestLibrespotPipeSourceFetchAndAnalyze(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "librespot.pcm")
	if err := syscall.Mkfifo(fifo, 0o660); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}

	// Synthesize a realistic 30s 128 BPM track with 8s quiet intro and 6s quiet outro.
	synthBuf := SynthesizeElectronicTrack(SynthTrackSpec{
		ID:          "sp-track-1",
		Title:       "Scanner (Test)",
		Artist:      "Younger Brother",
		BPM:         128.0,
		RootMIDI:    45,
		Minor:       true,
		DurationSec: 30,
		IntroSec:    8,
		BuildSec:    2,
		OutroSec:    6,
		EnergyLevel: 0.92,
	}, DefaultSampleRate)
	rawPCM := Float32ToInt16Bytes(synthBuf.Samples, nil)

	player := &mockPipeSpotifyPlayer{
		fifoPath: fifo,
		pcmBytes: rawPCM,
	}

	src := &LibrespotCaptureSource{
		PipePath:       fifo,
		Player:         player,
		DeviceHint:     "rakdan",
		StartupTimeout: 3 * time.Second,
		IdleTimeout:    400 * time.Millisecond,
	}

	track := dj.PlaylistTrack{
		ID:         "sp-track-1",
		URI:        "spotify:track:sp-track-1",
		AlbumURI:   "spotify:album:sp-album-1",
		ContextURI: "spotify:playlist:sp-playlist-1",
		Title:      "Scanner (Test)",
		Artist:     "Younger Brother",
		Duration:   30 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Start the background FIFO keeper and verify an idle writer (like librespot waking up
	// from the Spotify app) can open O_WRONLY|O_CREAT|O_TRUNC and write without deadlocking.
	go src.StartPipeKeeper(ctx)
	time.Sleep(120 * time.Millisecond)

	idleDone := make(chan error, 1)
	go func() {
		wf, err := os.OpenFile(fifo, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o660)
		if err != nil {
			idleDone <- err
			return
		}
		_, err = wf.Write(make([]byte, 4096))
		_ = wf.Close()
		idleDone <- err
	}()
	select {
	case err := <-idleDone:
		if err != nil {
			t.Fatalf("idle FIFO write failed: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("idle FIFO writer deadlocked — StartPipeKeeper did not keep FIFO open")
	}

	gotBuf, err := src.FetchPCM(ctx, track)
	if err != nil {
		t.Fatalf("FetchPCM over FIFO failed: %v", err)
	}
	if player.startedDev != "pi-pipe" || player.startedContext != track.AlbumURI || player.startedOffset != track.URI || player.startedURI != "" || player.volSet != 100 || player.pausedCount != 1 {
		t.Fatalf("unexpected player triggers: dev=%q context=%q offset=%q bareURI=%q vol=%d paused=%d",
			player.startedDev, player.startedContext, player.startedOffset, player.startedURI, player.volSet, player.pausedCount)
	}
	if math.Abs(gotBuf.Duration().Seconds()-30.0) > 0.2 {
		t.Fatalf("expected ~30s captured PCM, got %v", gotBuf.Duration())
	}

	// Verify full FFT BPM + sustained-energy OptimalCueIn/OptimalCueOut skip quiet intro & outro!
	meta := NewAnalyzer().Analyze(track, gotBuf)
	if math.Abs(meta.BPM-128.0) > 1.0 {
		t.Errorf("expected ~128 BPM from captured pipe audio, got %.2f", meta.BPM)
	}
	if meta.OptimalCueIn < 7*time.Second || meta.OptimalCueIn > 12*time.Second {
		t.Errorf("expected OptimalCueIn to skip quiet 8s intro (7-12s), got %v", meta.OptimalCueIn)
	}
	if meta.OptimalCueOut < 21*time.Second || meta.OptimalCueOut > 26*time.Second {
		t.Errorf("expected OptimalCueOut before quiet 6s outro (21-26s), got %v", meta.OptimalCueOut)
	}
}
