package dj

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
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

// SystemVolumeProvider supplies cached Raspberry Pi / host machine hardware volume state.
type SystemVolumeProvider interface {
	Status() SystemVolumeStatus
}

// SpotifyPlayer controls real full-length Spotify Premium playback via Spotify Connect
// (e.g. Raspotify/librespot on the Raspberry Pi or any active Spotify Connect speaker).
type SpotifyPlayer interface {
	ListDevices(ctx context.Context) ([]SpotifyDevice, error)
	PlaybackState(ctx context.Context) (*SpotifyPlaybackState, error)
	StartPlayback(ctx context.Context, deviceID string, contextURI string, trackURIs []string, offsetURI string, positionMS int) error
	PausePlayback(ctx context.Context, deviceID string) error
	ResumePlayback(ctx context.Context, deviceID string) error
	NextTrack(ctx context.Context, deviceID string) error
	AddToQueue(ctx context.Context, deviceID string, trackURI string) error
	SetVolume(ctx context.Context, deviceID string, volumePercent int) error
	SetShuffle(ctx context.Context, deviceID string, shuffle bool) error
	TransferPlayback(ctx context.Context, deviceID string, play bool) error
}

type preparedTrack struct {
	queueIdx int
	meta     TrackMetadata
	pcm      PCMData
}

type spotifyPollResult struct {
	state *SpotifyPlaybackState
	err   error
}

type spotifyQueueResult struct {
	uri string
	err error
}

// Controller is the central DJController goroutine owning the state machine, active playlist,
// background pre-fetch orchestration, MixPlan creation, Spotify Connect full-song playback,
// and WebSocket telemetry fan-out.
type Controller struct {
	mixer    MixerEngine
	analyzer AnalysisScheduler
	auth     AuthStatusProvider
	spPlayer SpotifyPlayer
	sysVol   SystemVolumeProvider

	// preferLocalSource is true when the user explicitly configured -local-dir or librespot PCM capture.
	preferLocalSource bool

	cmdCh          chan Command
	analysisDoneCh chan AnalyzedTrack
	spPollCh       chan spotifyPollResult
	spQueueResCh   chan spotifyQueueResult
	rng            *rand.Rand

	// State owned exclusively by Run() goroutine.
	backend        PlaybackBackend
	playlistName   string
	playlistURI    string
	mode           PlaybackMode
	strategy       CueStrategy
	queue          []PlaylistTrack
	activeDeck     DeckID
	activeIdx      int
	activeMeta     *TrackMetadata
	standbyIdx     int
	standbyTrack   *preparedTrack
	pendingNextIdx int // User-requested next track waiting to be loaded onto standby (-1 if none)
	inflightIdx    int
	inflightTarget DeckID
	statusMessage  string
	pendingAuto    bool // True when first track of a newly loaded playlist should auto-start

	// Spotify Connect playback state (used when backend == BackendSpotifyConnect).
	selectedDeviceID   string
	selectedDeviceName string
	spPlaying          bool
	spPosition         time.Duration
	spDuration         time.Duration
	spTrackID          string
	spTrackURI         string
	spTrackTitle       string
	spTrackArtist      string
	spLastPollAt       time.Time
	spVolume           float64
	spMuted            bool
	spPollInflight     bool
	spQueuedURI        string // Track URI confirmed added to Spotify's native queue for the current track
	spQueueAttemptURI  string // Track URI for which AddToQueue was already dispatched for the current track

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
		spPollCh:       make(chan spotifyPollResult, 4),
		spQueueResCh:   make(chan spotifyQueueResult, 4),
		rng:            rand.New(rand.NewSource(time.Now().UnixNano())),
		backend:        BackendLocalMixer,
		mode:           ModeSequential,
		strategy:       StrategyParty,
		activeDeck:     DeckA,
		activeIdx:      -1,
		standbyIdx:     -1,
		pendingNextIdx: -1,
		inflightIdx:    -1,
		spVolume:       0.85,
		statusMessage:  "Ready — load a Spotify playlist or Demo Party Set",
		subscribers:    make(map[chan TelemetrySnapshot]struct{}),
	}
	c.lastSnapshot = c.buildSnapshot()
	return c
}

// SetStrategy configures the initial auto cue-in/out & transition strategy before Run starts.
func (c *Controller) SetStrategy(s CueStrategy) {
	c.strategy = ParseCueStrategy(string(s))
	c.subMu.Lock()
	c.lastSnapshot = c.buildSnapshot()
	c.subMu.Unlock()
}

// SetSpotifyPlayer attaches a Spotify Connect Player implementation for real full-length
// Spotify Premium playback on Raspberry Pi (Raspotify/librespot) or any Spotify Connect speaker.
func (c *Controller) SetSpotifyPlayer(p SpotifyPlayer, preferLocalSource bool) {
	c.spPlayer = p
	c.preferLocalSource = preferLocalSource
}

// SetSystemVolumeProvider attaches a cached host OS hardware volume provider for telemetry.
func (c *Controller) SetSystemVolumeProvider(p SystemVolumeProvider) {
	c.sysVol = p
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

	spotifyPollTicker := time.NewTicker(1500 * time.Millisecond)
	defer spotifyPollTicker.Stop()

	engineEvents := c.mixer.EngineEvents()

	for {
		select {
		case <-ctx.Done():
			c.mixer.Stop()
			return

		case cmd := <-c.cmdCh:
			err := c.handleCommand(ctx, cmd)
			c.broadcastTelemetry()
			if cmd.Reply != nil {
				cmd.Reply <- err
			}

		case res := <-c.analysisDoneCh:
			c.handleAnalysisResult(res)
			c.broadcastTelemetry()

		case ev := <-engineEvents:
			c.handleEngineEvent(ev)
			c.broadcastTelemetry()

		case poll := <-c.spPollCh:
			c.spPollInflight = false
			c.handleSpotifyPoll(ctx, poll)
			c.broadcastTelemetry()

		case qres := <-c.spQueueResCh:
			if qres.err == nil && c.spQueueAttemptURI == qres.uri {
				c.spQueuedURI = qres.uri
			}

		case <-spotifyPollTicker.C:
			if c.backend == BackendSpotifyConnect && c.spPlayer != nil && !c.spPollInflight {
				c.triggerSpotifyPoll(ctx)
			}

		case <-telemetryTicker.C:
			c.broadcastTelemetry()
		}
	}
}

func (c *Controller) triggerSpotifyPoll(ctx context.Context) {
	if c.spPlayer == nil || c.spPollInflight {
		return
	}
	c.spPollInflight = true
	player := c.spPlayer
	go func() {
		pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		st, err := player.PlaybackState(pctx)
		select {
		case c.spPollCh <- spotifyPollResult{state: st, err: err}:
		default:
		}
	}()
}

func (c *Controller) triggerSpotifyPollDelayed(ctx context.Context, delay time.Duration) {
	if c.spPlayer == nil {
		return
	}
	player := c.spPlayer
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		st, err := player.PlaybackState(pctx)
		select {
		case c.spPollCh <- spotifyPollResult{state: st, err: err}:
		default:
		}
	}()
}

func (c *Controller) spotifyPlayArgs(trackIdx int) (deviceID, contextURI string, uris []string, offsetURI string) {
	tr := c.queue[trackIdx]
	deviceID = c.selectedDeviceID
	contextURI = normalizeSpotifyContextURI(c.playlistURI)
	if contextURI == "" {
		contextURI = tr.AlbumURI
	}
	if contextURI != "" && tr.URI != "" {
		offsetURI = tr.URI
		return deviceID, contextURI, nil, offsetURI
	}
	for i := trackIdx; i < len(c.queue); i++ {
		if c.queue[i].URI != "" {
			uris = append(uris, c.queue[i].URI)
		}
	}
	return deviceID, "", uris, ""
}

func (c *Controller) startSpotifyTrack(ctx context.Context, trackIdx int) error {
	deviceID, contextURI, uris, offsetURI := c.spotifyPlayArgs(trackIdx)
	return c.spPlayer.StartPlayback(ctx, deviceID, contextURI, uris, offsetURI, 0)
}

func (c *Controller) maybeQueueSpotifyStandby(ctx context.Context) {
	if c.backend != BackendSpotifyConnect || c.spPlayer == nil || !c.spPlaying {
		return
	}
	if c.standbyIdx < 0 || c.standbyIdx >= len(c.queue) || c.standbyIdx == c.activeIdx {
		return
	}
	if c.spQueuedURI != "" || c.spQueueAttemptURI != "" || c.spDuration <= 0 {
		return
	}
	pos := c.spPosition
	if !c.spLastPollAt.IsZero() {
		pos += time.Since(c.spLastPollAt)
	}
	remaining := c.spDuration - pos
	if remaining <= 0 || remaining > 6*time.Second {
		return
	}
	uri := strings.TrimSpace(c.queue[c.standbyIdx].URI)
	if uri == "" {
		return
	}
	c.spQueueAttemptURI = uri
	player := c.spPlayer
	devID := c.selectedDeviceID
	go func() {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := player.AddToQueue(qctx, devID, uri)
		select {
		case c.spQueueResCh <- spotifyQueueResult{uri: uri, err: err}:
		default:
		}
	}()
}

func (c *Controller) handleSpotifyPoll(ctx context.Context, res spotifyPollResult) {
	if c.backend != BackendSpotifyConnect {
		return
	}
	if res.err != nil || res.state == nil {
		return
	}
	st := res.state
	prevTrackID := c.spTrackID
	prevTrackURI := c.spTrackURI

	c.spPlaying = st.IsPlaying
	c.spPosition = time.Duration(st.ProgressMS) * time.Millisecond
	if st.DurationMS > 0 {
		c.spDuration = time.Duration(st.DurationMS) * time.Millisecond
	}
	c.spLastPollAt = time.Now()

	if st.Device != nil {
		if st.Device.ID != "" {
			c.selectedDeviceID = st.Device.ID
		}
		if st.Device.Name != "" {
			c.selectedDeviceName = st.Device.Name
		}
		if st.Device.SupportsVolume {
			if st.Device.VolumePercent == 0 {
				c.spMuted = true
			} else {
				c.spMuted = false
				c.spVolume = float64(st.Device.VolumePercent) / 100.0
			}
		}
	}

	if st.TrackTitle != "" {
		trackChanged := (st.TrackID != "" && prevTrackID != "" && st.TrackID != prevTrackID) ||
			(st.TrackURI != "" && prevTrackURI != "" && st.TrackURI != prevTrackURI)

		// If the user explicitly queued a track on Deck B, verify or enforce it on natural track change.
		if c.standbyIdx >= 0 && c.standbyIdx < len(c.queue) {
			wanted := c.queue[c.standbyIdx]
			matchesWanted := (st.TrackID != "" && wanted.ID != "" && st.TrackID == wanted.ID) ||
				(st.TrackURI != "" && wanted.URI != "" && st.TrackURI == wanted.URI)
			if matchesWanted {
				c.standbyIdx = -1
				c.spQueuedURI = ""
				c.spQueueAttemptURI = ""
			} else if trackChanged && c.spPlayer != nil {
				// Spotify moved to a different track than the user's Deck B choice (e.g. changed mind
				// right before track end or AddToQueue hadn't run). Switch immediately to the chosen track.
				if c.activeIdx >= 0 && c.activeIdx < len(c.queue) {
					c.queue[c.activeIdx].Played = true
				}
				targetIdx := c.standbyIdx
				c.activeIdx = targetIdx
				c.standbyIdx = -1
				c.spQueuedURI = ""
				c.spQueueAttemptURI = ""
				c.spTrackID = wanted.ID
				c.spTrackURI = wanted.URI
				c.spTrackTitle = wanted.Title
				c.spTrackArtist = wanted.Artist
				c.spDuration = wanted.Duration
				c.spPosition = 0
				c.spPlaying = true
				c.spLastPollAt = time.Now()
				c.statusMessage = fmt.Sprintf("Playing queued track on %s: %s — %s", c.selectedDeviceName, wanted.Title, wanted.Artist)

				devID, contextURI, uris, offsetURI := c.spotifyPlayArgs(targetIdx)
				player := c.spPlayer
				go func() {
					pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
					defer cancel()
					_ = player.StartPlayback(pctx, devID, contextURI, uris, offsetURI, 0)
					c.triggerSpotifyPollDelayed(ctx, 600*time.Millisecond)
				}()
				return
			}
		} else if trackChanged {
			c.spQueuedURI = ""
			c.spQueueAttemptURI = ""
		}

		c.spTrackID = st.TrackID
		c.spTrackURI = st.TrackURI
		c.spTrackTitle = st.TrackTitle
		c.spTrackArtist = st.TrackArtist

		// Match live playing track against our playlist queue so UI highlights current & up-next cleanly.
		for i := range c.queue {
			if (st.TrackID != "" && c.queue[i].ID == st.TrackID) ||
				(st.TrackURI != "" && c.queue[i].URI == st.TrackURI) {
				if c.activeIdx >= 0 && c.activeIdx < len(c.queue) && c.activeIdx != i {
					c.queue[c.activeIdx].Played = true
				}
				c.activeIdx = i
				if st.DurationMS > 0 {
					c.queue[i].Duration = time.Duration(st.DurationMS) * time.Millisecond
				}
				break
			}
		}

		c.maybeQueueSpotifyStandby(ctx)

		upNextSuffix := ""
		if c.standbyIdx >= 0 && c.standbyIdx < len(c.queue) && c.standbyIdx != c.activeIdx {
			upNextSuffix = fmt.Sprintf(" · Up Next: %s", c.queue[c.standbyIdx].Title)
		}
		if c.spPlaying {
			devLabel := c.selectedDeviceName
			if devLabel == "" {
				devLabel = "Spotify Connect"
			}
			c.statusMessage = fmt.Sprintf("Playing full song on %s: %s — %s%s", devLabel, st.TrackTitle, st.TrackArtist, upNextSuffix)
		} else {
			c.statusMessage = fmt.Sprintf("Paused on %s: %s%s", c.selectedDeviceName, st.TrackTitle, upNextSuffix)
		}
	}
}

func (c *Controller) shouldUseSpotifyConnect(playlistURI string) bool {
	if c.spPlayer == nil || c.preferLocalSource {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(playlistURI))
	if strings.HasPrefix(lower, "demo:") || lower == "demo" || strings.HasPrefix(lower, "local:") {
		return false
	}
	if c.auth == nil || !c.auth.Status().CanListLibrary {
		return false
	}
	return true
}

func pickSpotifyDevice(devices []SpotifyDevice, preferredID string) *SpotifyDevice {
	var available []SpotifyDevice
	for _, d := range devices {
		if !d.IsRestricted {
			available = append(available, d)
		}
	}
	if len(available) == 0 {
		return nil
	}
	if preferredID != "" {
		for i := range available {
			if available[i].ID == preferredID {
				return &available[i]
			}
		}
	}
	// Auto-prefer local Raspberry Pi speaker (Rakdan Automati / Raspotify / Librespot).
	for i := range available {
		name := strings.ToLower(available[i].Name)
		if strings.Contains(name, "rakdan") || strings.Contains(name, "raspotify") || strings.Contains(name, "librespot") || strings.Contains(name, "raspberry") {
			return &available[i]
		}
	}
	for i := range available {
		if available[i].IsActive {
			return &available[i]
		}
	}
	return &available[0]
}

func normalizeSpotifyContextURI(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "spotify:playlist:") {
		return trimmed
	}
	// Convert https://open.spotify.com/playlist/<id>?... to spotify:playlist:<id>
	if idx := strings.Index(trimmed, "/playlist/"); idx >= 0 {
		rest := trimmed[idx+len("/playlist/"):]
		if q := strings.IndexAny(rest, "?/"); q >= 0 {
			rest = rest[:q]
		}
		if rest != "" {
			return "spotify:playlist:" + rest
		}
	}
	return ""
}

func (c *Controller) startSpotifyPlaylist(ctx context.Context, cmd Command) error {
	pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	// Stop the local PCM mixer first so ALSA is immediately free for Raspotify on the Pi.
	c.mixer.Stop()

	devices, err := c.spPlayer.ListDevices(pctx)
	if err != nil {
		return fmt.Errorf("failed to list Spotify Connect devices: %w", err)
	}
	dev := pickSpotifyDevice(devices, c.selectedDeviceID)
	if dev == nil {
		return errors.New("no Spotify Connect speaker found — open Spotify on your phone once and select your Raspberry Pi ('Rakdan Automati' / Raspotify) or any speaker, then try again")
	}

	mode := c.mode
	if cmd.Mode != "" {
		mode = ParsePlaybackMode(string(cmd.Mode))
	}

	queue := make([]PlaylistTrack, len(cmd.Tracks))
	copy(queue, cmd.Tracks)
	for i := range queue {
		queue[i].Played = false
	}

	var contextURI string
	var uris []string

	contextURI = normalizeSpotifyContextURI(cmd.PlaylistURI)
	if contextURI != "" {
		_ = c.spPlayer.SetShuffle(pctx, dev.ID, mode == ModeRandom)
	} else {
		if mode == ModeRandom {
			c.rng.Shuffle(len(queue), func(i, j int) { queue[i], queue[j] = queue[j], queue[i] })
		}
		for _, t := range queue {
			if t.URI != "" {
				uris = append(uris, t.URI)
			}
		}
		_ = c.spPlayer.SetShuffle(pctx, dev.ID, false)
	}

	if err := c.spPlayer.StartPlayback(pctx, dev.ID, contextURI, uris, "", 0); err != nil {
		// Fallback to explicit track URIs if context_uri failed (e.g. non-standard URI).
		if contextURI != "" {
			uris = uris[:0]
			for _, t := range queue {
				if t.URI != "" {
					uris = append(uris, t.URI)
				}
			}
			if len(uris) == 0 || c.spPlayer.StartPlayback(pctx, dev.ID, "", uris, "", 0) != nil {
				return fmt.Errorf("Spotify Connect play failed on %q: %w", dev.Name, err)
			}
		} else {
			return fmt.Errorf("Spotify Connect play failed on %q: %w", dev.Name, err)
		}
	}

	c.backend = BackendSpotifyConnect
	c.playlistName = cmd.PlaylistName
	c.playlistURI = cmd.PlaylistURI
	c.mode = mode
	c.queue = queue
	c.activeDeck = DeckA
	c.activeIdx = 0
	c.activeMeta = nil
	c.standbyIdx = -1
	c.standbyTrack = nil
	c.pendingNextIdx = -1
	c.inflightIdx = -1
	c.pendingAuto = false
	c.spQueuedURI = ""
	c.spQueueAttemptURI = ""

	c.selectedDeviceID = dev.ID
	c.selectedDeviceName = dev.Name
	c.spPlaying = true
	c.spPosition = 0
	c.spLastPollAt = time.Now()
	if dev.SupportsVolume {
		c.spVolume = float64(dev.VolumePercent) / 100.0
		c.spMuted = dev.VolumePercent == 0
	}
	if len(queue) > 0 {
		c.spTrackID = queue[0].ID
		c.spTrackURI = queue[0].URI
		c.spTrackTitle = queue[0].Title
		c.spTrackArtist = queue[0].Artist
		c.spDuration = queue[0].Duration
	}
	c.statusMessage = fmt.Sprintf("Playing full songs on %s: %s (%d tracks)", dev.Name, cmd.PlaylistName, len(queue))
	c.triggerSpotifyPollDelayed(ctx, 700*time.Millisecond)
	return nil
}

func (c *Controller) handleCommand(ctx context.Context, cmd Command) error {
	switch cmd.Type {
	case CmdLoadPlaylist:
		if len(cmd.Tracks) == 0 {
			return errors.New("playlist has no tracks")
		}
		if c.shouldUseSpotifyConnect(cmd.PlaylistURI) {
			return c.startSpotifyPlaylist(ctx, cmd)
		}

		// Switching to local DSP mixer (Demo Party Set or configured local audio source).
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil && c.spPlaying {
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = c.spPlayer.PausePlayback(pctx, c.selectedDeviceID)
			cancel()
			c.spPlaying = false
		}
		c.backend = BackendLocalMixer
		c.mixer.Stop()
		c.playlistName = cmd.PlaylistName
		c.playlistURI = cmd.PlaylistURI
		if cmd.Mode != "" {
			c.mode = ParsePlaybackMode(string(cmd.Mode))
		}
		if cmd.Strategy != "" {
			c.strategy = ParseCueStrategy(string(cmd.Strategy))
		}
		c.queue = make([]PlaylistTrack, len(cmd.Tracks))
		copy(c.queue, cmd.Tracks)
		normPlaylistURI := normalizeSpotifyContextURI(cmd.PlaylistURI)
		for i := range c.queue {
			c.queue[i].Played = false
			if c.queue[i].ContextURI == "" && normPlaylistURI != "" {
				c.queue[i].ContextURI = normPlaylistURI
			}
		}
		c.activeDeck = DeckA
		c.activeIdx = -1
		c.activeMeta = nil
		c.standbyIdx = -1
		c.standbyTrack = nil
		c.pendingNextIdx = -1
		c.inflightIdx = -1
		c.pendingAuto = true
		c.spQueuedURI = ""
		c.spQueueAttemptURI = ""

		firstIdx := SelectNextTrackIndex(c.queue, -1, c.mode, nil, c.rng)
		if firstIdx < 0 {
			return errors.New("unable to select initial track")
		}
		c.statusMessage = fmt.Sprintf("Analyzing opener: %s — %s", c.queue[firstIdx].Title, c.queue[firstIdx].Artist)
		c.dispatchAnalysis(firstIdx, DeckA)
		return nil

	case CmdSelectDevice:
		c.selectedDeviceID = strings.TrimSpace(cmd.DeviceID)
		c.selectedDeviceName = strings.TrimSpace(cmd.DeviceName)
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil && c.selectedDeviceID != "" {
			pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			if err := c.spPlayer.TransferPlayback(pctx, c.selectedDeviceID, c.spPlaying); err != nil {
				return fmt.Errorf("transfer playback to %q: %w", c.selectedDeviceName, err)
			}
			c.statusMessage = fmt.Sprintf("Switched speaker to %s", c.selectedDeviceName)
			c.triggerSpotifyPollDelayed(ctx, 600*time.Millisecond)
		} else if c.selectedDeviceName != "" {
			c.statusMessage = fmt.Sprintf("Selected Spotify speaker: %s", c.selectedDeviceName)
		}
		return nil

	case CmdPlayTrack:
		if cmd.TrackIndex < 0 || cmd.TrackIndex >= len(c.queue) {
			return errors.New("track index out of range")
		}
		tr := c.queue[cmd.TrackIndex]
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := c.startSpotifyTrack(pctx, cmd.TrackIndex); err != nil {
				return err
			}
			c.activeIdx = cmd.TrackIndex
			c.standbyIdx = -1
			c.spQueuedURI = ""
			c.spQueueAttemptURI = ""
			c.spPlaying = true
			c.spPosition = 0
			c.spDuration = tr.Duration
			c.spTrackID = tr.ID
			c.spTrackURI = tr.URI
			c.spTrackTitle = tr.Title
			c.spTrackArtist = tr.Artist
			c.spLastPollAt = time.Now()
			c.statusMessage = fmt.Sprintf("Playing on %s: %s — %s", c.selectedDeviceName, tr.Title, tr.Artist)
			c.triggerSpotifyPollDelayed(ctx, 600*time.Millisecond)
			return nil
		}
		c.pendingAuto = true
		c.pendingNextIdx = -1
		c.statusMessage = fmt.Sprintf("Loading %s — %s", tr.Title, tr.Artist)
		c.dispatchAnalysis(cmd.TrackIndex, c.activeDeck)
		return nil

	case CmdQueueNext:
		if cmd.TrackIndex < 0 || cmd.TrackIndex >= len(c.queue) {
			return errors.New("track index out of range")
		}
		tr := c.queue[cmd.TrackIndex]
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			if c.spTrackTitle == "" {
				// Nothing playing on Deck A yet — start playing directly.
				pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				if err := c.startSpotifyTrack(pctx, cmd.TrackIndex); err != nil {
					return err
				}
				c.activeIdx = cmd.TrackIndex
				c.standbyIdx = -1
				c.spQueuedURI = ""
				c.spQueueAttemptURI = ""
				c.spPlaying = true
				c.spPosition = 0
				c.spDuration = tr.Duration
				c.spTrackID = tr.ID
				c.spTrackURI = tr.URI
				c.spTrackTitle = tr.Title
				c.spTrackArtist = tr.Artist
				c.spLastPollAt = time.Now()
				c.statusMessage = fmt.Sprintf("Playing on %s: %s — %s", c.selectedDeviceName, tr.Title, tr.Artist)
				c.triggerSpotifyPollDelayed(ctx, 600*time.Millisecond)
				return nil
			}
			if cmd.TrackIndex == c.activeIdx {
				return errors.New("track is already playing on Deck A")
			}
			c.standbyIdx = cmd.TrackIndex
			c.queue[cmd.TrackIndex].Played = false
			c.statusMessage = fmt.Sprintf("Queued next on Deck B: %s — %s", tr.Title, tr.Artist)
			c.maybeQueueSpotifyStandby(ctx)
			return nil
		}

		// Local dual-deck DSP mixer: load the chosen song onto the non-playing (standby) deck
		// without interrupting the active deck.
		if c.activeMeta == nil {
			if c.inflightIdx < 0 {
				// Nothing playing or loading yet — start it on the active deck.
				c.pendingAuto = true
				c.pendingNextIdx = -1
				c.statusMessage = fmt.Sprintf("Loading %s — %s", tr.Title, tr.Artist)
				c.dispatchAnalysis(cmd.TrackIndex, c.activeDeck)
				return nil
			}
			if cmd.TrackIndex == c.inflightIdx {
				return fmt.Errorf("track is already loading on Deck %s", c.activeDeck)
			}
			// Opener is still being analyzed on activeDeck; queue this track for standby next.
			c.pendingNextIdx = cmd.TrackIndex
			c.queue[cmd.TrackIndex].Played = false
			c.statusMessage = fmt.Sprintf("Queued next on Deck %s: %s — %s", c.activeDeck.Other(), tr.Title, tr.Artist)
			return nil
		}

		mt := c.mixer.Telemetry()
		if mt.State == StateMixing {
			// Both decks are actively mixing; defer until the mix completes and frees a deck.
			if cmd.TrackIndex == c.standbyIdx {
				return errors.New("track is already mixing in")
			}
			c.pendingNextIdx = cmd.TrackIndex
			c.queue[cmd.TrackIndex].Played = false
			c.statusMessage = fmt.Sprintf("Queued after current mix: %s — %s", tr.Title, tr.Artist)
			return nil
		}

		if cmd.TrackIndex == c.activeIdx {
			return fmt.Errorf("track is already on Deck %s", c.activeDeck)
		}

		standbyDeck := c.activeDeck.Other()
		if cmd.TrackIndex == c.standbyIdx && c.standbyTrack != nil && c.inflightIdx < 0 {
			c.pendingNextIdx = -1
			c.statusMessage = fmt.Sprintf("Already queued on Deck %s: %s — %s", standbyDeck, tr.Title, tr.Artist)
			return nil
		}

		// Disarm any armed MixPlan for the old standby track so a transition cannot trigger
		// into it while the newly selected track is being fetched and analyzed.
		c.mixer.ArmMixPlan(nil)
		c.standbyIdx = -1
		c.standbyTrack = nil
		c.queue[cmd.TrackIndex].Played = false

		// Immediately show the clicked track on the non-playing deck while it analyzes,
		// and clear the old standby buffer so Skip cannot swap to the replaced song.
		placeholder := TrackMetadata{
			ID:       tr.ID,
			URI:      tr.URI,
			Title:    tr.Title,
			Artist:   tr.Artist,
			Duration: tr.Duration,
			BPM:      tr.BPM,
			Key:      tr.Key,
			Analyzed: false,
		}
		c.mixer.LoadDeck(standbyDeck, placeholder, nil, 0, false)
		c.mixer.SetDeckAnalyzing(standbyDeck, true)
		c.statusMessage = fmt.Sprintf("Queuing next on Deck %s: %s — %s", standbyDeck, tr.Title, tr.Artist)

		if c.inflightIdx >= 0 {
			if cmd.TrackIndex == c.inflightIdx && c.inflightTarget == standbyDeck {
				c.pendingNextIdx = -1
				return nil
			}
			// Wait for the current in-flight analysis to finish, then immediately analyze this track.
			c.pendingNextIdx = cmd.TrackIndex
			return nil
		}

		c.pendingNextIdx = -1
		c.dispatchAnalysis(cmd.TrackIndex, standbyDeck)
		return nil

	case CmdSetMode:
		c.mode = ParsePlaybackMode(string(cmd.Mode))
		c.statusMessage = fmt.Sprintf("Playback mode switched to %s", c.mode)
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			_ = c.spPlayer.SetShuffle(pctx, c.selectedDeviceID, c.mode == ModeRandom)
			cancel()
			return nil
		}
		// If no mix is running and standby isn't yet prepared, schedule next using new mode.
		if c.standbyTrack == nil && c.inflightIdx < 0 && c.activeIdx >= 0 {
			c.scheduleNextStandby()
		}
		return nil

	case CmdSetStrategy:
		c.strategy = ParseCueStrategy(string(cmd.Strategy))
		c.statusMessage = strategyStatusLabel(c.strategy)
		if c.backend == BackendLocalMixer && c.activeMeta != nil && c.standbyTrack != nil {
			mt := c.mixer.Telemetry()
			if mt.State == StateMixing {
				c.statusMessage = fmt.Sprintf("Cue strategy: %s (will apply to next transition)", strategyShortName(c.strategy))
			} else {
				standbyDeck := c.activeDeck.Other()
				cueIn := c.standbyTrack.meta.CueInForStrategy(c.strategy)
				c.mixer.LoadDeck(standbyDeck, c.standbyTrack.meta, c.standbyTrack.pcm, cueIn, false)
				plan := BuildMixPlanWithStrategy(c.activeDeck, *c.activeMeta, c.standbyTrack.meta, c.strategy)
				c.mixer.ArmMixPlan(&plan)
				c.statusMessage = fmt.Sprintf(
					"%s (%s) · Re-armed %s -> %s @ %s (%d bars%s)",
					strategyShortName(c.strategy), transitionStyleLabel(plan.EffectiveStyle()),
					c.activeMeta.Title, c.standbyTrack.meta.Title,
					plan.TriggerTime.Round(time.Second), plan.TransitionBars,
					harmonicRatioSuffix(plan),
				)
			}
		}
		return nil

	case CmdSetVolume:
		if cmd.Volume != nil {
			v := *cmd.Volume
			if v < 0 {
				v = 0
			} else if v > 1 {
				v = 1
			}
			c.mixer.SetMasterVolume(v)
			c.spVolume = v
			if v > 0 {
				c.spMuted = false
			}
		}
		if cmd.Muted != nil {
			c.mixer.SetMuted(*cmd.Muted)
			c.spMuted = *cmd.Muted
		}
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pct := int(math.Round(c.spVolume * 100))
			if c.spMuted {
				pct = 0
			}
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := c.spPlayer.SetVolume(pctx, c.selectedDeviceID, pct)
			cancel()
			if err != nil {
				return err
			}
		}
		return nil

	case CmdPlay:
		if len(c.queue) == 0 {
			return errors.New("no playlist loaded")
		}
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			err := c.spPlayer.ResumePlayback(pctx, c.selectedDeviceID)
			cancel()
			if err != nil {
				return err
			}
			c.spPlaying = true
			c.spLastPollAt = time.Now()
			c.statusMessage = fmt.Sprintf("Playing on %s", c.selectedDeviceName)
			c.triggerSpotifyPollDelayed(ctx, 500*time.Millisecond)
			return nil
		}
		c.mixer.Play()
		c.statusMessage = "Playing autonomous mix"
		return nil

	case CmdPause:
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			err := c.spPlayer.PausePlayback(pctx, c.selectedDeviceID)
			cancel()
			if err != nil {
				return err
			}
			if c.spPlaying && !c.spLastPollAt.IsZero() {
				c.spPosition += time.Since(c.spLastPollAt)
				if c.spDuration > 0 && c.spPosition > c.spDuration {
					c.spPosition = c.spDuration
				}
			}
			c.spPlaying = false
			c.spLastPollAt = time.Now()
			c.statusMessage = fmt.Sprintf("Paused on %s", c.selectedDeviceName)
			return nil
		}
		c.mixer.Pause()
		c.statusMessage = "Paused"
		return nil

	case CmdStop:
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = c.spPlayer.PausePlayback(pctx, c.selectedDeviceID)
			cancel()
			c.spPlaying = false
			c.statusMessage = "Stopped"
			return nil
		}
		c.mixer.Stop()
		c.statusMessage = "Stopped"
		return nil

	case CmdMixNow:
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			return c.advanceSpotifyToStandbyOrNext(ctx, "Transitioning to")
		}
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
		if c.backend == BackendSpotifyConnect && c.spPlayer != nil {
			return c.advanceSpotifyToStandbyOrNext(ctx, "Skipped to")
		}
		if c.standbyTrack == nil {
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
		newDeck, _, incomingID, ok := c.mixer.ForceSwapToStandby()
		if !ok {
			if c.inflightIdx >= 0 {
				return errors.New("next track is still being analyzed")
			}
			return errors.New("no standby track ready to skip to")
		}
		c.promoteStandby(newDeck, incomingID)
		c.statusMessage = "Skipped to next track at OptimalCueIn"
		return nil

	default:
		return fmt.Errorf("unknown command: %s", cmd.Type)
	}
}

func (c *Controller) advanceSpotifyToStandbyOrNext(ctx context.Context, statusPrefix string) error {
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	if c.standbyIdx >= 0 && c.standbyIdx < len(c.queue) {
		nextIdx := c.standbyIdx
		tr := c.queue[nextIdx]
		var err error
		if c.spQueuedURI != "" && c.spQueuedURI == tr.URI {
			err = c.spPlayer.NextTrack(pctx, c.selectedDeviceID)
		} else {
			err = c.startSpotifyTrack(pctx, nextIdx)
		}
		if err != nil {
			return err
		}
		if c.activeIdx >= 0 && c.activeIdx < len(c.queue) {
			c.queue[c.activeIdx].Played = true
		}
		c.activeIdx = nextIdx
		c.standbyIdx = -1
		c.spQueuedURI = ""
		c.spQueueAttemptURI = ""
		c.spTrackID = tr.ID
		c.spTrackURI = tr.URI
		c.spTrackTitle = tr.Title
		c.spTrackArtist = tr.Artist
		c.spDuration = tr.Duration
		c.spPosition = 0
		c.spPlaying = true
		c.spLastPollAt = time.Now()
		c.statusMessage = fmt.Sprintf("%s %s — %s on %s", statusPrefix, tr.Title, tr.Artist, c.selectedDeviceName)
		c.triggerSpotifyPollDelayed(ctx, 700*time.Millisecond)
		return nil
	}

	if err := c.spPlayer.NextTrack(pctx, c.selectedDeviceID); err != nil {
		return err
	}
	c.spQueuedURI = ""
	c.spQueueAttemptURI = ""
	c.advanceSpotifyOptimistically()
	c.statusMessage = fmt.Sprintf("%s next song on %s", statusPrefix, c.selectedDeviceName)
	c.triggerSpotifyPollDelayed(ctx, 700*time.Millisecond)
	return nil
}

func (c *Controller) advanceSpotifyOptimistically() {
	if len(c.queue) == 0 {
		return
	}
	if c.activeIdx >= 0 && c.activeIdx < len(c.queue) {
		c.queue[c.activeIdx].Played = true
	}
	next := c.activeIdx + 1
	if next >= len(c.queue) {
		next = 0
	}
	c.activeIdx = next
	tr := c.queue[next]
	c.spTrackID = tr.ID
	c.spTrackURI = tr.URI
	c.spTrackTitle = tr.Title
	c.spTrackArtist = tr.Artist
	c.spDuration = tr.Duration
	c.spPosition = 0
	c.spPlaying = true
	c.spLastPollAt = time.Now()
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
	if c.backend != BackendLocalMixer {
		return
	}
	idx := c.inflightIdx
	targetDeck := c.inflightTarget

	// Ignore stale results from a previously replaced playlist.
	if idx < 0 || idx >= len(c.queue) || c.queue[idx].ID != res.TrackID {
		return
	}
	c.inflightIdx = -1
	c.mixer.SetDeckAnalyzing(targetDeck, false)

	// If the user superseded this in-flight standby analysis with a different song,
	// cache any discovered metadata and immediately analyze the user's chosen track instead.
	if c.activeMeta != nil && !c.pendingAuto && targetDeck != c.activeDeck && c.pendingNextIdx >= 0 && c.pendingNextIdx != idx {
		if res.Err == nil {
			c.queue[idx].BPM = res.Meta.BPM
			c.queue[idx].Key = res.Meta.Key
			c.queue[idx].Energy = res.Meta.AvgEnergy
			c.queue[idx].Duration = res.Meta.Duration
			c.queue[idx].Analyzed = true
		}
		c.scheduleNextStandby()
		return
	}

	if res.Err != nil {
		c.statusMessage = fmt.Sprintf("Audio fetch failed for %s: %v", c.queue[idx].Title, res.Err)
		if c.activeMeta == nil && c.pendingAuto {
			// Opener failed (e.g. librespot speaker not yet activated in Spotify app) — stop
			// cleanly so the error stays visible instead of burning through the whole queue.
			c.pendingAuto = false
			return
		}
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

	// Case 1: Initial opener track (or post-stop/mid-set auto-start) goes straight onto active deck.
	if c.activeMeta == nil || c.pendingAuto {
		isOpener := c.activeMeta == nil
		c.pendingAuto = false
		c.activeDeck = targetDeck
		c.activeIdx = idx
		mCopy := res.Meta
		c.activeMeta = &mCopy
		c.queue[idx].Played = true

		cueIn := time.Duration(0)
		if !isOpener {
			cueIn = res.Meta.CueInForStrategy(c.strategy)
		}
		c.mixer.LoadDeck(targetDeck, res.Meta, res.PCM, cueIn, true)
		if isOpener {
			c.statusMessage = fmt.Sprintf(
				"Deck %s live: %s (%.1f BPM, %s) — Playing from start (%s)",
				targetDeck, res.Meta.Title, res.Meta.BPM, res.Meta.Key, strategyShortName(c.strategy),
			)
		} else {
			c.statusMessage = fmt.Sprintf(
				"Deck %s live: %s (%.1f BPM, %s) — Cue-In %s (%s)",
				targetDeck, res.Meta.Title, res.Meta.BPM, res.Meta.Key, cueIn.Round(time.Second), strategyShortName(c.strategy),
			)
		}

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
	standbyCueIn := res.Meta.CueInForStrategy(c.strategy)
	c.mixer.LoadDeck(targetDeck, res.Meta, res.PCM, standbyCueIn, false)

	plan := BuildMixPlanWithStrategy(c.activeDeck, *c.activeMeta, res.Meta, c.strategy)
	c.mixer.ArmMixPlan(&plan)
	c.statusMessage = fmt.Sprintf(
		"MixPlan armed (%s · %s): %s -> %s at %s (%d bars, %.1f BPM%s)",
		strategyShortName(c.strategy), transitionStyleLabel(plan.EffectiveStyle()),
		c.activeMeta.Title, res.Meta.Title,
		plan.TriggerTime.Round(time.Second), plan.TransitionBars, plan.TargetBPM,
		harmonicRatioSuffix(plan),
	)
}

func harmonicRatioSuffix(plan MixPlan) string {
	inB, outB := plan.EffectiveBeatRatio()
	if inB == outB {
		return ""
	}
	return fmt.Sprintf(", %d:%d harmonic sync", inB, outB)
}

func transitionStyleLabel(style TransitionStyle) string {
	switch style {
	case StyleDropCut:
		return "Drop Slam"
	case StyleVocalOverlay:
		return "Vocal Overlay"
	case StyleFilterSweep:
		return "Filter + Echo Sweep"
	case StyleSmoothFade:
		return "Harmonic Blend"
	default:
		return "Groove Bass Swap"
	}
}

func strategyShortName(s CueStrategy) string {
	switch s {
	case StrategyParty:
		return "Party DJ"
	case StrategyKeepTheBeat:
		return "Keep the Beat"
	case StrategyMashup:
		return "Mashup"
	default:
		return "Conservative"
	}
}

func strategyStatusLabel(s CueStrategy) string {
	switch s {
	case StrategyParty:
		return "Cue strategy: Party DJ — BPM, 4/4 bars & beat/rhythm/vocal-aware club transitions"
	case StrategyKeepTheBeat:
		return "Cue strategy: Keep the Beat — always starting where beat starts"
	case StrategyMashup:
		return "Cue strategy: Mashup — outgoing beat + incoming voice/melody with phased beat drop"
	default:
		return "Cue strategy: Conservative — classic energy-based cue-in/out"
	}
}

func (c *Controller) scheduleNextStandby() {
	if len(c.queue) <= 1 {
		return
	}
	if c.pendingNextIdx >= 0 && c.pendingNextIdx < len(c.queue) && c.pendingNextIdx != c.activeIdx {
		nextIdx := c.pendingNextIdx
		c.pendingNextIdx = -1
		c.dispatchAnalysis(nextIdx, c.activeDeck.Other())
		return
	}
	c.pendingNextIdx = -1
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
	if c.backend != BackendLocalMixer {
		return
	}
	switch ev.Type {
	case EngineEventMixStarted:
		style := StyleBassSwap
		if mt := c.mixer.Telemetry(); mt.ArmedPlan != nil {
			style = mt.ArmedPlan.EffectiveStyle()
		} else if c.strategy == StrategyMashup {
			style = StyleVocalOverlay
		}
		switch style {
		case StyleVocalOverlay:
			c.statusMessage = fmt.Sprintf("Vocal Overlay active -> Deck %s (riding incoming vocals over beat)", c.activeDeck.Other())
		case StyleDropCut:
			c.statusMessage = fmt.Sprintf("Party Drop Slam building -> Deck %s (HPF riser + dub echo into Beat 1)", c.activeDeck.Other())
		case StyleFilterSweep:
			c.statusMessage = fmt.Sprintf("Filter + Dub Echo Sweep active -> Deck %s", c.activeDeck.Other())
		case StyleSmoothFade:
			c.statusMessage = fmt.Sprintf("Harmonic atmospheric blend in progress -> Deck %s", c.activeDeck.Other())
		default:
			c.statusMessage = fmt.Sprintf("Bar-locked Groove Bass Swap active -> Deck %s", c.activeDeck.Other())
		}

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
		if c.inflightIdx >= 0 {
			// A standby track is already analyzing; auto-start it as soon as analysis completes.
			c.pendingAuto = true
			return
		}
		if len(c.queue) > 0 {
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

func visualWaveCurve(seed string, n int) []float64 {
	if n <= 0 {
		return nil
	}
	var h uint32 = 2166136261
	for i := 0; i < len(seed); i++ {
		h ^= uint32(seed[i])
		h *= 16777619
	}
	curve := make([]float64, n)
	for i := 0; i < n; i++ {
		frac := float64(i) / float64(n)
		env := 0.55 + 0.35*math.Sin(frac*math.Pi)
		h ^= h << 13
		h ^= h >> 17
		h ^= h << 5
		jitter := float64(h%1000) / 1000.0
		v := env*(0.62+0.38*jitter)
		if v > 1.0 {
			v = 1.0
		}
		curve[i] = math.Round(v*1000) / 1000
	}
	return curve
}

func (c *Controller) buildSnapshot() TelemetrySnapshot {
	queueCopy := make([]PlaylistTrack, len(c.queue))
	copy(queueCopy, c.queue)

	var authStatus AuthStatus
	if c.auth != nil {
		authStatus = c.auth.Status()
	}

	var sysVolStatus SystemVolumeStatus
	if c.sysVol != nil {
		sysVolStatus = c.sysVol.Status()
	}

	if c.backend == BackendSpotifyConnect {
		pos := c.spPosition
		if c.spPlaying && !c.spLastPollAt.IsZero() {
			pos += time.Since(c.spLastPollAt)
			if c.spDuration > 0 && pos > c.spDuration {
				pos = c.spDuration
			}
		}

		state := StatePaused
		if c.spPlaying {
			state = StatePlaying
		} else if c.spTrackTitle == "" {
			state = StateIdle
		}

		var deckA TrackMetadata
		var deckAPtr *TrackMetadata
		if c.spTrackTitle != "" {
			deckA = TrackMetadata{
				ID:            c.spTrackID,
				URI:           c.spTrackURI,
				Title:         c.spTrackTitle,
				Artist:        c.spTrackArtist,
				Duration:      c.spDuration,
				EnergyCurve:   visualWaveCurve(c.spTrackID+c.spTrackTitle, 96),
				OptimalCueIn:  0,
				OptimalCueOut: c.spDuration,
				Analyzed:      false,
			}
			deckAPtr = &deckA
		}

		var deckBPtr *TrackMetadata
		var deckBDur time.Duration
		if len(c.queue) > 1 && c.activeIdx >= 0 {
			nextIdx := (c.activeIdx + 1) % len(c.queue)
			if c.standbyIdx >= 0 && c.standbyIdx < len(c.queue) && c.standbyIdx != c.activeIdx {
				nextIdx = c.standbyIdx
			}
			nextTr := c.queue[nextIdx]
			metaB := TrackMetadata{
				ID:            nextTr.ID,
				URI:           nextTr.URI,
				Title:         nextTr.Title,
				Artist:        nextTr.Artist,
				Duration:      nextTr.Duration,
				EnergyCurve:   visualWaveCurve(nextTr.ID+nextTr.Title, 96),
				OptimalCueIn:  0,
				OptimalCueOut: nextTr.Duration,
				Analyzed:      false,
			}
			deckBPtr = &metaB
			deckBDur = nextTr.Duration
		}

		liveRMS := 0.0
		beatPhase := 0.0
		if c.spPlaying {
			sec := pos.Seconds()
			beatPhase = math.Mod(sec*2.0, 1.0) // ~120 BPM visual pulse
			liveRMS = 0.42 + 0.25*math.Abs(math.Sin(sec*4.2))
		}

		return TelemetrySnapshot{
			Timestamp:        time.Now().UTC(),
			State:            state,
			PlaybackBackend:  BackendSpotifyConnect,
			ActiveDeviceID:   c.selectedDeviceID,
			ActiveDeviceName: c.selectedDeviceName,
			ActiveDeck:       DeckA,
			Crossfader:       0.0,
			MixProgress:      0.0,
			PlaybackMode:     c.mode,
			CueStrategy:      c.strategy,
			PlaylistName:     c.playlistName,
			PlaylistURI:      c.playlistURI,
			DeckA: DeckSnapshot{
				ID:        DeckA,
				Track:     deckAPtr,
				Position:  pos,
				Duration:  c.spDuration,
				Playing:   c.spPlaying,
				Volume:    1.0,
				EQ:        EQBandLevels{Low: 1, Mid: 1, High: 1},
				LiveRMS:   math.Round(liveRMS*1000) / 1000,
				BeatPhase: math.Round(beatPhase*1000) / 1000,
			},
			DeckB: DeckSnapshot{
				ID:       DeckB,
				Track:    deckBPtr,
				Duration: deckBDur,
				Playing:  false,
				Volume:   1.0,
				EQ:       EQBandLevels{Low: 1, Mid: 1, High: 1},
			},
			Queue:         queueCopy,
			MasterRMS:     math.Round(liveRMS*1000) / 1000,
			MasterVolume:  math.Round(c.spVolume*1000) / 1000,
			Muted:         c.spMuted,
			SystemVolume:  sysVolStatus,
			Auth:          authStatus,
			StatusMessage: c.statusMessage,
		}
	}

	mt := c.mixer.Telemetry()
	return TelemetrySnapshot{
		Timestamp:        time.Now().UTC(),
		State:            mt.State,
		PlaybackBackend:  BackendLocalMixer,
		ActiveDeviceID:   c.selectedDeviceID,
		ActiveDeviceName: c.selectedDeviceName,
		ActiveDeck:       mt.ActiveDeck,
		Crossfader:       mt.Crossfader,
		MixProgress:      mt.MixProgress,
		PlaybackMode:     c.mode,
		CueStrategy:      c.strategy,
		PlaylistName:     c.playlistName,
		PlaylistURI:      c.playlistURI,
		DeckA:            mt.DeckA,
		DeckB:            mt.DeckB,
		CurrentPlan:      mt.ArmedPlan,
		Queue:            queueCopy,
		MasterRMS:        mt.MasterRMS,
		MasterVolume:     mt.MasterVolume,
		Muted:            mt.Muted,
		SystemVolume:     sysVolStatus,
		Auth:             authStatus,
		StatusMessage:    c.statusMessage,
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
