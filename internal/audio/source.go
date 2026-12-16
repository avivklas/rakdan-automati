package audio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"rakdan-automati/internal/dj"
)

// TrackSource fetches raw stereo PCM audio for a queued track so the AnalysisWorker
// and AudioMixer can analyze and mix it in real time.
type TrackSource interface {
	FetchPCM(ctx context.Context, track dj.PlaylistTrack) (*Buffer, error)
}

// LibrespotCaptureSource captures full-length raw 44.1 kHz 16-bit stereo PCM from a
// headless librespot instance (via named FIFO pipe with --backend pipe, or ALSA loopback).
// When Player is attached, FetchPCM automatically triggers single-track playback on the
// local Raspberry Pi librespot pipe device, streaming the entire song faster-than-realtime
// directly into Go RAM for FFT BPM/Key/RMS energy analysis and dual-deck beatmatched mixing.
type LibrespotCaptureSource struct {
	PipePath        string           // e.g. /run/rakdan-automati/librespot.pcm
	ALSALoopDevice  string           // e.g. hw:Loopback,1,0 (captured via arecord)
	Player          dj.SpotifyPlayer // Optional Spotify Connect player used to trigger each track URI on librespot
	DeviceHint      string           // Preferred device substring (default: "rakdan")
	CaptureDuration time.Duration    // Default buffer window if track duration is unknown
	StartupTimeout  time.Duration    // Max wait for first PCM byte after StartPlayback (default: 15s)
	IdleTimeout     time.Duration    // Idle gap indicating end-of-track on pipe (default: 1.8s)
	SampleRate      int
	Channels        int

	mu          sync.Mutex
	volInit     bool
	capturing   bool
	keeperFile  *os.File
	keeperStat  os.FileInfo
	keeperStop  chan struct{}
}

func (s *LibrespotCaptureSource) Configured() bool {
	return s.PipePath != "" || s.ALSALoopDevice != ""
}

// StartPipeKeeper keeps the librespot FIFO open for reading and drains idle bytes
// whenever FetchPCM is not actively capturing a track. Without an active reader on
// the FIFO, librespot's pipe backend blocks inside open(O_WRONLY) when a user selects
// the device in Spotify Connect, causing it to freeze or disappear from Spotify.
func (s *LibrespotCaptureSource) StartPipeKeeper(ctx context.Context) {
	if s.PipePath == "" {
		return
	}
	drain := make([]byte, 32768)
	lastStatCheck := time.Time{}

	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			if s.keeperFile != nil {
				_ = s.keeperFile.Close()
				s.keeperFile = nil
				s.keeperStat = nil
			}
			s.mu.Unlock()
			return
		default:
		}

		s.mu.Lock()
		if s.capturing {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}

		// Periodically verify FIFO still exists and has the same inode (e.g. after service restart).
		if s.keeperFile == nil || time.Since(lastStatCheck) >= 2*time.Second {
			lastStatCheck = time.Now()
			st, err := os.Stat(s.PipePath)
			if err != nil {
				if s.keeperFile != nil {
					_ = s.keeperFile.Close()
					s.keeperFile = nil
					s.keeperStat = nil
				}
				s.mu.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
				}
				continue
			}
			if s.keeperFile == nil || s.keeperStat == nil || !os.SameFile(s.keeperStat, st) {
				if s.keeperFile != nil {
					_ = s.keeperFile.Close()
					s.keeperFile = nil
				}
				if f, oerr := os.OpenFile(s.PipePath, os.O_RDWR|syscall.O_NONBLOCK, 0); oerr == nil {
					s.keeperFile = f
					s.keeperStat = st
				}
			}
		}

		f := s.keeperFile
		if f == nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}

		// Drain any unexpected idle audio bytes while holding the lock briefly.
		_ = f.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
		_, _ = f.Read(drain)
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *LibrespotCaptureSource) pickPipeDevice(devices []dj.SpotifyDevice) *dj.SpotifyDevice {
	var avail []dj.SpotifyDevice
	for _, d := range devices {
		if !d.IsRestricted {
			avail = append(avail, d)
		}
	}
	if len(avail) == 0 {
		return nil
	}
	hint := strings.ToLower(strings.TrimSpace(s.DeviceHint))
	if hint != "" {
		for i := range avail {
			if strings.Contains(strings.ToLower(avail[i].Name), hint) {
				return &avail[i]
			}
		}
	}
	for i := range avail {
		name := strings.ToLower(avail[i].Name)
		if strings.Contains(name, "rakdan") || strings.Contains(name, "raspotify") || strings.Contains(name, "librespot") || strings.Contains(name, "raspberry") {
			return &avail[i]
		}
	}
	for i := range avail {
		if avail[i].IsActive {
			return &avail[i]
		}
	}
	return &avail[0]
}

func (s *LibrespotCaptureSource) FetchPCM(ctx context.Context, track dj.PlaylistTrack) (*Buffer, error) {
	sr := s.SampleRate
	if sr <= 0 {
		sr = DefaultSampleRate
	}
	ch := s.Channels
	if ch <= 0 {
		ch = DefaultChannels
	}

	const maxTrackDur = 12 * time.Minute
	dur := track.Duration
	if dur <= 0 {
		dur = s.CaptureDuration
		if dur <= 0 {
			dur = 4 * time.Minute
		}
	}
	if dur > maxTrackDur {
		dur = maxTrackDur
	}
	targetFrames := int(math.Ceil(dur.Seconds() * float64(sr)))

	if s.PipePath != "" {
		return s.fetchFromPipe(ctx, track, targetFrames, sr, ch)
	}

	if s.ALSALoopDevice != "" {
		cmd := exec.CommandContext(
			ctx,
			"arecord",
			"-q",
			"-D", s.ALSALoopDevice,
			"-t", "raw",
			"-f", "S16_LE",
			"-c", fmt.Sprintf("%d", ch),
			"-r", fmt.Sprintf("%d", sr),
		)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, fmt.Errorf("arecord stdout pipe: %w", err)
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start arecord on %q: %w", s.ALSALoopDevice, err)
		}
		buf, readErr := readRawPCMWithContext(ctx, stdout, targetFrames*ch*2, sr, ch)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return buf, readErr
	}

	return nil, errors.New("librespot capture source is not configured")
}

func (s *LibrespotCaptureSource) fetchFromPipe(ctx context.Context, track dj.PlaylistTrack, targetFrames, sr, ch int) (*Buffer, error) {
	s.mu.Lock()
	s.capturing = true
	defer func() {
		s.capturing = false
		s.mu.Unlock()
	}()

	st, err := os.Stat(s.PipePath)
	if err != nil {
		return nil, fmt.Errorf("librespot PCM pipe %q not found: %w", s.PipePath, err)
	}

	// Reuse keeper's live FIFO descriptor if valid and same inode, else open fresh O_RDWR|O_NONBLOCK.
	var f *os.File
	closeLocal := false
	if s.keeperFile != nil && s.keeperStat != nil && os.SameFile(s.keeperStat, st) {
		f = s.keeperFile
	} else {
		opened, oerr := os.OpenFile(s.PipePath, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if oerr != nil {
			return nil, fmt.Errorf("open librespot pipe %q: %w", s.PipePath, oerr)
		}
		if s.keeperFile != nil {
			_ = s.keeperFile.Close()
			s.keeperFile = opened
			s.keeperStat = st
			f = opened
		} else {
			f = opened
			closeLocal = true
		}
	}
	if closeLocal {
		defer f.Close()
	}

	// Drain any stale leftover bytes from a previous track before triggering the new track.
	drainBuf := make([]byte, 32768)
	for {
		_ = f.SetReadDeadline(time.Now().Add(25 * time.Millisecond))
		n, derr := f.Read(drainBuf)
		if n == 0 || derr != nil {
			break
		}
	}

	var activeDevID string
	if s.Player != nil && strings.HasPrefix(track.URI, "spotify:") {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		devices, derr := s.Player.ListDevices(pctx)
		cancel()
		if derr != nil {
			return nil, fmt.Errorf("list Spotify Connect devices: %w", derr)
		}
		dev := s.pickPipeDevice(devices)
		if dev == nil {
			return nil, errors.New("Raspberry Pi Spotify decoder ('Rakdan Automati') is not active — open the Spotify app on your phone once, tap Devices -> 'Rakdan Automati', then reload your playlist")
		}
		activeDevID = dev.ID

		if !s.volInit {
			vctx, vcancel := context.WithTimeout(ctx, 4*time.Second)
			if s.Player.SetVolume(vctx, dev.ID, 100) == nil {
				s.volInit = true
			}
			vcancel()
		}

		// Trigger single-track playback on librespot --backend pipe so it decodes the full track
		// into the FIFO at full network/CPU speed without playing directly to ALSA.
		// IMPORTANT: Spotify's Web API converts bare `{"uris": [...]}` calls into a synthetic
		// `spotify:webapi` context that librespot 0.8.0 fails to resolve with 400 Bad Request.
		// Passing a real `context_uri` (preferring the track's album URI, then its playlist URI)
		// with `offset.uri = track.URI` resolves cleanly on stock librespot 0.8.0.
		var contexts []string
		if strings.HasPrefix(track.AlbumURI, "spotify:") {
			contexts = append(contexts, track.AlbumURI)
		}
		if strings.HasPrefix(track.ContextURI, "spotify:") && track.ContextURI != track.AlbumURI {
			contexts = append(contexts, track.ContextURI)
		}

		var serr error
		var usedContext string
		if len(contexts) > 0 {
			for _, ctxURI := range contexts {
				sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
				serr = s.Player.StartPlayback(sctx, dev.ID, ctxURI, nil, track.URI, 0)
				scancel()
				if serr == nil {
					usedContext = ctxURI
					break
				}
			}
		} else {
			sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
			serr = s.Player.StartPlayback(sctx, dev.ID, "", []string{track.URI}, "", 0)
			scancel()
		}
		if serr != nil {
			return nil, fmt.Errorf("trigger librespot decode for %q on %q: %w", track.Title, dev.Name, serr)
		}
		log.Printf("[spotify-pipe] buffering %q (context=%s offset=%s, target %ds) from %q...", track.Title, usedContext, track.URI, targetFrames/sr, dev.Name)
	}

	startupTimeout := s.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = 15 * time.Second
	}
	idleTimeout := s.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 1800 * time.Millisecond
	}

	buf := NewBuffer(sr, ch, targetFrames)
	frameBytes := ch * 2
	chunk := make([]byte, 32768)
	var carry [8]byte
	carryLen := 0

	framesRead := 0
	startedAt := time.Now()
	lastDataAt := time.Time{}

	for framesRead < targetFrames {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		_ = f.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, rerr := f.Read(chunk)
		if n > 0 {
			lastDataAt = time.Now()
			data := chunk[:n]
			if carryLen > 0 {
				combined := make([]byte, carryLen+len(data))
				copy(combined, carry[:carryLen])
				copy(combined[carryLen:], data)
				data = combined
				carryLen = 0
			}
			completeFrames := len(data) / frameBytes
			rem := len(data) % frameBytes
			if rem > 0 {
				copy(carry[:rem], data[completeFrames*frameBytes:])
				carryLen = rem
			}
			if completeFrames > targetFrames-framesRead {
				completeFrames = targetFrames - framesRead
			}
			baseOut := framesRead * ch
			for i := 0; i < completeFrames*ch; i++ {
				sample := int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
				buf.Samples[baseOut+i] = float32(sample) / 32768.0
			}
			framesRead += completeFrames
			continue
		}

		if rerr != nil {
			if errors.Is(rerr, os.ErrDeadlineExceeded) {
				if framesRead == 0 {
					if time.Since(startedAt) >= startupTimeout {
						return nil, fmt.Errorf("timed out waiting for Spotify audio on pipe %q — verify rakdan-librespot service is running and 'Rakdan Automati' is selected in Spotify", s.PipePath)
					}
					continue
				}
				// Once at least 1 second of audio has flowed, an idle gap means librespot finished decoding the track.
				if framesRead >= sr && time.Since(lastDataAt) >= idleTimeout {
					break
				}
				if time.Since(lastDataAt) >= startupTimeout {
					break
				}
				continue
			}
			if errors.Is(rerr, io.EOF) && framesRead > 0 {
				break
			}
			return nil, fmt.Errorf("read librespot pipe %q: %w", s.PipePath, rerr)
		}
	}

	// Synchronously pause librespot after capturing the full track so the next track in the
	// album/playlist context does not keep decoding into the pipe and race with the next capture.
	if activeDevID != "" && s.Player != nil {
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.Player.PausePlayback(pctx, activeDevID)
		cancel()

		// Drain any in-flight bytes emitted before PausePlayback took effect.
		drainEnd := time.Now().Add(120 * time.Millisecond)
		for time.Now().Before(drainEnd) {
			_ = f.SetReadDeadline(time.Now().Add(25 * time.Millisecond))
			n, derr := f.Read(drainBuf)
			if n == 0 || derr != nil {
				break
			}
		}
	}

	if framesRead < sr {
		return nil, fmt.Errorf("received insufficient Spotify PCM audio for %q (%d frames)", track.Title, framesRead)
	}
	buf.Samples = buf.Samples[:framesRead*ch]
	log.Printf("[spotify-pipe] captured %q: %.1fs PCM in %.1fs", track.Title, float64(framesRead)/float64(sr), time.Since(startedAt).Seconds())
	return buf, nil
}

func readRawPCMWithContext(ctx context.Context, r io.Reader, targetBytes, sampleRate, channels int) (*Buffer, error) {
	raw := make([]byte, 0, targetBytes)
	chunk := make([]byte, 16384)
	for len(raw) < targetBytes {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		n, err := r.Read(chunk)
		if n > 0 {
			remain := targetBytes - len(raw)
			if n > remain {
				n = remain
			}
			raw = append(raw, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(raw) > 0 {
				break
			}
			return nil, err
		}
	}
	return Int16PCMToBuffer(raw, sampleRate, channels), nil
}

// LocalFileSource loads audio tracks from a local directory (supports .wav natively,
// and .mp3/.flac/.ogg/.m4a via ffmpeg if present on PATH).
type LocalFileSource struct {
	Dir string
}

func (s *LocalFileSource) FetchPCM(ctx context.Context, track dj.PlaylistTrack) (*Buffer, error) {
	if s.Dir == "" {
		return nil, errors.New("local audio directory not configured")
	}
	candidates := []string{
		filepath.Join(s.Dir, track.ID+".wav"),
		filepath.Join(s.Dir, track.ID+".mp3"),
		filepath.Join(s.Dir, track.ID+".flac"),
		filepath.Join(s.Dir, track.ID+".ogg"),
	}
	if strings.HasPrefix(track.URI, "file://") {
		candidates = append([]string{strings.TrimPrefix(track.URI, "file://")}, candidates...)
	}

	var found string
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			found = c
			break
		}
	}
	if found == "" {
		return nil, fmt.Errorf("local track file not found for %q in %q", track.ID, s.Dir)
	}

	if strings.EqualFold(filepath.Ext(found), ".wav") {
		f, err := os.Open(found)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return ReadWAV(f)
	}

	// Decode non-WAV formats via ffmpeg into raw 44.1 kHz stereo S16_LE PCM.
	cmd := exec.CommandContext(
		ctx,
		"ffmpeg",
		"-v", "error",
		"-i", found,
		"-f", "s16le",
		"-acodec", "pcm_s16le",
		"-ar", fmt.Sprintf("%d", DefaultSampleRate),
		"-ac", fmt.Sprintf("%d", DefaultChannels),
		"pipe:1",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg decode %q: %w", found, err)
	}
	return Int16PCMToBuffer(out.Bytes(), DefaultSampleRate, DefaultChannels), nil
}

// SynthTrackSpec describes a procedural electronic party track for testing and demo mode.
type SynthTrackSpec struct {
	ID           string
	Title        string
	Artist       string
	BPM          float64
	RootMIDI     int  // e.g. 45 = A2 (Camelot 8A)
	Minor        bool
	DurationSec  float64
	IntroSec     float64
	BuildSec     float64
	OutroSec     float64
	EnergyLevel  float64 // 0.65 .. 1.0
	BassPattern  int
}

// DemoPartySpecs returns a curated 6-track electronic party set spanning 122-134 BPM
// with authentic quiet intros, builds, high-energy drops, and outros.
func DemoPartySpecs() []SynthTrackSpec {
	return []SynthTrackSpec{
		{
			ID: "demo-01", Title: "Midnight Pulse", Artist: "Neon Circuit",
			BPM: 122.0, RootMIDI: 45, Minor: true, // A minor (8A)
			DurationSec: 52, IntroSec: 10, BuildSec: 4, OutroSec: 10, EnergyLevel: 0.78, BassPattern: 0,
		},
		{
			ID: "demo-02", Title: "Solar Drift", Artist: "Kova & Vex",
			BPM: 126.0, RootMIDI: 52, Minor: true, // E minor (9A)
			DurationSec: 54, IntroSec: 11, BuildSec: 5, OutroSec: 10, EnergyLevel: 0.86, BassPattern: 1,
		},
		{
			ID: "demo-03", Title: "Voltage Horizon", Artist: "Subharmonic",
			BPM: 128.0, RootMIDI: 47, Minor: true, // B minor (10A)
			DurationSec: 56, IntroSec: 12, BuildSec: 4, OutroSec: 11, EnergyLevel: 0.94, BassPattern: 2,
		},
		{
			ID: "demo-04", Title: "Hyperdrive Anthem", Artist: "Aether System",
			BPM: 132.0, RootMIDI: 42, Minor: true, // F# minor (11A)
			DurationSec: 54, IntroSec: 10, BuildSec: 4, OutroSec: 10, EnergyLevel: 1.00, BassPattern: 3,
		},
		{
			ID: "demo-05", Title: "Chromatic Rush", Artist: "Lumen District",
			BPM: 130.0, RootMIDI: 50, Minor: true, // D minor (7A)
			DurationSec: 52, IntroSec: 9, BuildSec: 5, OutroSec: 10, EnergyLevel: 0.90, BassPattern: 1,
		},
		{
			ID: "demo-06", Title: "Afterglow Protocol", Artist: "Velvet Analog",
			BPM: 124.0, RootMIDI: 48, Minor: false, // C major (8B)
			DurationSec: 52, IntroSec: 10, BuildSec: 4, OutroSec: 10, EnergyLevel: 0.82, BassPattern: 0,
		},
	}
}

// DemoPartyPlaylist returns the PlaylistTrack list for the built-in electronic party set.
func DemoPartyPlaylist() []dj.PlaylistTrack {
	specs := DemoPartySpecs()
	tracks := make([]dj.PlaylistTrack, 0, len(specs))
	for _, s := range specs {
		tracks = append(tracks, dj.PlaylistTrack{
			ID:       s.ID,
			URI:      "demo:track:" + s.ID,
			Title:    s.Title,
			Artist:   s.Artist,
			Duration: time.Duration(s.DurationSec * float64(time.Second)),
		})
	}
	return tracks
}

// SynthDemoSource synthesizes real 44.1 kHz stereo electronic tracks so the FFT BPM analyzer,
// RMS energy segmentation, OptimalCueIn/Out, tempo matching, and EQ bass-swap crossfades
// execute on genuine PCM audio even without a physical Spotify/librespot stream.
type SynthDemoSource struct {
	SampleRate int
	specs      map[string]SynthTrackSpec
}

// NewSynthDemoSource initializes the procedural electronic synthesizer source.
func NewSynthDemoSource() *SynthDemoSource {
	m := make(map[string]SynthTrackSpec)
	for _, s := range DemoPartySpecs() {
		m[s.ID] = s
	}
	return &SynthDemoSource{
		SampleRate: DefaultSampleRate,
		specs:      m,
	}
}

func (s *SynthDemoSource) FetchPCM(ctx context.Context, track dj.PlaylistTrack) (*Buffer, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	spec, ok := s.specs[track.ID]
	if !ok {
		spec = deriveSpecFromTrack(track)
	}
	return SynthesizeElectronicTrack(spec, s.SampleRate), nil
}

func deriveSpecFromTrack(track dj.PlaylistTrack) SynthTrackSpec {
	h := sha256.Sum256([]byte(track.ID + "|" + track.Title + "|" + track.Artist))
	v0 := binary.LittleEndian.Uint32(h[0:4])
	v1 := binary.LittleEndian.Uint32(h[4:8])
	v2 := binary.LittleEndian.Uint32(h[8:12])

	bpms := []float64{120, 122, 124, 125, 126, 128, 130, 132, 134}
	bpm := bpms[int(v0)%len(bpms)]
	root := 40 + int(v1%12)
	minor := (v2 % 3) != 0

	durSec := 52.0
	if track.Duration >= 25*time.Second && track.Duration <= 90*time.Second {
		durSec = track.Duration.Seconds()
	}

	return SynthTrackSpec{
		ID:          track.ID,
		Title:       track.Title,
		Artist:      track.Artist,
		BPM:         bpm,
		RootMIDI:    root,
		Minor:       minor,
		DurationSec: durSec,
		IntroSec:    10,
		BuildSec:    4,
		OutroSec:    10,
		EnergyLevel: 0.78 + float64(v2%22)/100.0,
		BassPattern: int(v1 % 4),
	}
}

// SynthesizeElectronicTrack renders a stereo 4-on-the-floor electronic club track with
// distinct ambient intro, rising build, high-energy drop (kick + sub bass + off-beat hat + arp/chords),
// and low-energy outro.
func SynthesizeElectronicTrack(spec SynthTrackSpec, sampleRate int) *Buffer {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if spec.DurationSec <= 0 {
		spec.DurationSec = 48
	}
	if spec.BPM < 90 || spec.BPM > 160 {
		spec.BPM = 126
	}
	if spec.EnergyLevel <= 0 {
		spec.EnergyLevel = 0.85
	}

	totalFrames := int(math.Round(spec.DurationSec * float64(sampleRate)))
	buf := NewBuffer(sampleRate, 2, totalFrames)
	sr := float64(sampleRate)
	beatSec := 60.0 / spec.BPM

	rootHz := midiToHz(spec.RootMIDI)
	thirdOffset := 4
	if spec.Minor {
		thirdOffset = 3
	}
	chordHz := [3]float64{
		midiToHz(spec.RootMIDI + 12),
		midiToHz(spec.RootMIDI + 12 + thirdOffset),
		midiToHz(spec.RootMIDI + 12 + 7),
	}
	arpNotes := [4]float64{
		midiToHz(spec.RootMIDI + 24),
		midiToHz(spec.RootMIDI + 24 + thirdOffset),
		midiToHz(spec.RootMIDI + 24 + 7),
		midiToHz(spec.RootMIDI + 24 + 12),
	}

	peakStart := spec.IntroSec + spec.BuildSec
	outroStart := spec.DurationSec - spec.OutroSec
	if outroStart <= peakStart+8 {
		outroStart = spec.DurationSec - 6
	}

	var noiseState uint32 = 0x12345678
	nextNoise := func() float64 {
		// Fast deterministic xorshift32 PRNG for crisp hi-hat/snare noise.
		noiseState ^= noiseState << 13
		noiseState ^= noiseState >> 17
		noiseState ^= noiseState << 5
		return (float64(noiseState)/float64(math.MaxUint32))*2.0 - 1.0
	}

	for i := 0; i < totalFrames; i++ {
		t := float64(i) / sr
		beatPos := t / beatSec
		beatIdx := int(math.Floor(beatPos))
		beatFrac := beatPos - float64(beatIdx)
		tInBeat := beatFrac * beatSec

		// Determine structural section gains: quiet intro -> rising build -> high-energy peak -> low outro.
		var kickGain, bassGain, hatGain, padGain, arpGain float64
		switch {
		case t < spec.IntroSec:
			// Quiet ambient intro (~22% RMS) so OptimalCueIn skips it cleanly.
			fade := math.Min(1.0, t/2.0)
			padGain = 0.20 * fade
			hatGain = 0.04 * fade
		case t < peakStart:
			// Energetic riser/build from 30% -> 75% RMS.
			p := (t - spec.IntroSec) / math.Max(spec.BuildSec, 0.1)
			padGain = 0.22 + 0.18*p
			kickGain = 0.30 + 0.35*p
			hatGain = 0.10 + 0.12*p
			arpGain = 0.10 + 0.16*p
		case t < outroStart:
			// Full high-energy club drop (100% RMS).
			kickGain = 0.92
			bassGain = 0.56
			hatGain = 0.22
			padGain = 0.22
			arpGain = 0.20
		default:
			// Outro drop-off (~24% -> 5% RMS) so OptimalCueOut exits right before this!
			p := (t - outroStart) / math.Max(spec.OutroSec, 0.1)
			if p > 1 {
				p = 1
			}
			fadeOut := 1.0 - 0.85*p
			padGain = 0.20 * fadeOut
			hatGain = 0.08 * fadeOut
			kickGain = 0.14 * (1.0 - p)
		}

		// 1. Punchy 4-on-the-floor kick drum (pitch sweep 150 Hz -> 48 Hz).
		var kick float64
		if kickGain > 0 && tInBeat < 0.18 {
			env := math.Exp(-tInBeat * 22.0)
			// Analytical integral of (48 + 110*exp(-38*tau)) dtau for click-free pitch sweep.
			phase := 2.0 * math.Pi * (48.0*tInBeat + (110.0/38.0)*(1.0-math.Exp(-38.0*tInBeat)))
			kick = math.Sin(phase) * env * kickGain
		}

		// 2. Sidechained rhythmic bassline locked to the root key.
		var bass float64
		if bassGain > 0 {
			step := (beatIdx + spec.BassPattern) % 4
			bassFreq := rootHz
			if step == 3 {
				bassFreq = rootHz * 1.12246 // whole step turn-around
			}
			// Pumping sidechain ducking on the kick transient.
			sidechain := math.Min(1.0, tInBeat/0.09)
			// Warm saw-ish fundamental + 2nd/3rd harmonic.
			w := 2.0 * math.Pi * bassFreq * t
			bass = (0.70*math.Sin(w) + 0.22*math.Sin(2*w) + 0.08*math.Sin(3*w)) * sidechain * bassGain
		}

		// 3. Crisp off-beat hi-hat on 8th-note upbeats (beatFrac >= 0.5).
		var hat float64
		if hatGain > 0 && beatFrac >= 0.5 {
			tHat := (beatFrac - 0.5) * beatSec
			if tHat < 0.07 {
				hat = nextNoise() * math.Exp(-tHat*55.0) * hatGain
			}
		}

		// 3b. Crisp 4/4 backbeat clap on Beats 2 & 4 during full drop for authentic club bar phrasing.
		var clap float64
		if bassGain > 0 && (beatIdx%2 == 1) && tInBeat < 0.055 {
			clapEnv := math.Exp(-tInBeat * 48.0)
			clap = (0.65*nextNoise() + 0.35*math.Sin(2.0*math.Pi*1150.0*tInBeat)) * clapEnv * 0.16
		}

		// 4. Stereo lush chord pad with subtle slow chorus detuning.
		var padL, padR float64
		if padGain > 0 {
			for idx, f := range chordHz {
				detune := 1.0 + 0.0025*float64(idx-1)
				padL += math.Sin(2.0*math.Pi*f*t) * 0.33
				padR += math.Sin(2.0*math.Pi*f*detune*t+0.4) * 0.33
			}
			padL *= padGain
			padR *= padGain
		}

		// 5. Rhythmic 16th-note melodic synth arp (stereo panned gently).
		var arpL, arpR float64
		if arpGain > 0 {
			sixteenth := int(math.Floor(beatPos*4.0)) % 4
			subT := math.Mod(beatPos*4.0, 1.0) * (beatSec / 4.0)
			env := math.Exp(-subT * 18.0)
			f := arpNotes[(sixteenth+spec.BassPattern)%4]
			s := (0.75*math.Sin(2.0*math.Pi*f*t) + 0.25*math.Sin(4.0*math.Pi*f*t)) * env * arpGain
			pan := 0.5 + 0.30*math.Sin(float64(beatIdx)*0.7)
			arpL = s * (1.0 - pan*0.5)
			arpR = s * (0.5 + pan*0.5)
		}

		scale := 0.55 * spec.EnergyLevel
		left := math.Tanh((kick + bass + clap + hat*0.8 + padL + arpL) * scale)
		right := math.Tanh((kick + bass + clap + hat*1.0 + padR + arpR) * scale)

		buf.Samples[i*2] = float32(left)
		buf.Samples[i*2+1] = float32(right)
	}

	return buf
}

func midiToHz(midi int) float64 {
	return 440.0 * math.Pow(2.0, float64(midi-69)/12.0)
}

// CompositeSource chains LocalFileSource -> LibrespotCaptureSource -> SynthDemoSource fallback.
type CompositeSource struct {
	Local               *LocalFileSource
	Librespot           *LibrespotCaptureSource
	Synth               *SynthDemoSource
	EnableSynthFallback bool
}

func (c *CompositeSource) FetchPCM(ctx context.Context, track dj.PlaylistTrack) (*Buffer, error) {
	if strings.HasPrefix(track.URI, "demo:") && c.Synth != nil {
		return c.Synth.FetchPCM(ctx, track)
	}
	var lastErr error
	if c.Local != nil && c.Local.Dir != "" {
		buf, err := c.Local.FetchPCM(ctx, track)
		if err == nil {
			return buf, nil
		}
		lastErr = err
	}
	if c.Librespot != nil && c.Librespot.Configured() {
		buf, err := c.Librespot.FetchPCM(ctx, track)
		if err == nil {
			return buf, nil
		}
		lastErr = err
	}
	if c.EnableSynthFallback && c.Synth != nil {
		return c.Synth.FetchPCM(ctx, track)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no PCM audio source available for track %q (%s)", track.Title, track.ID)
}
