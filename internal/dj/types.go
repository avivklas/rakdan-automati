package dj

import (
	"strings"
	"time"
)

// CueStrategy determines how auto cue-in, cue-out, and transition phasing behave.
type CueStrategy string

const (
	StrategyConservative CueStrategy = "conservative"
	StrategyKeepTheBeat  CueStrategy = "keep_the_beat"
	StrategyMashup       CueStrategy = "mashup"
)

// ParseCueStrategy normalizes a string into a valid CueStrategy.
func ParseCueStrategy(s string) CueStrategy {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(StrategyKeepTheBeat), "keep-the-beat", "beat":
		return StrategyKeepTheBeat
	case string(StrategyMashup):
		return StrategyMashup
	default:
		return StrategyConservative
	}
}

// TrackMetadata holds the analyzed musical properties of a track.
type TrackMetadata struct {
	ID              string         `json:"id"`
	URI             string         `json:"uri,omitempty"`
	Title           string         `json:"title"`
	Artist          string         `json:"artist"`
	Duration        time.Duration  `json:"duration"`
	BPM             float64        `json:"bpm"`
	Key             string         `json:"key"`                    // e.g., "8A" (Camelot)
	EnergyCurve     []float64      `json:"energy_curve"`           // Normalized 0.0 - 1.0 over time windows
	BeatCurve       []float64      `json:"beat_curve,omitempty"`   // Normalized 0.0 - 1.0 rhythmic beat/kick presence
	MelodyCurve     []float64      `json:"melody_curve,omitempty"` // Normalized 0.0 - 1.0 vocal/melody mid-band presence
	Segments        []AudioSegment `json:"segments"`
	OptimalCueIn    time.Duration  `json:"optimal_cue_in"`          // First high-energy downbeat (conservative)
	OptimalCueOut   time.Duration  `json:"optimal_cue_out"`         // Best exit point before outro drop-off (conservative)
	BeatCueIn       time.Duration  `json:"beat_cue_in,omitempty"`   // First sustained beat downbeat (never no-beat)
	BeatCueOut      time.Duration  `json:"beat_cue_out,omitempty"`  // Last sustained beat exit before beat drops out
	MelodyCueIn     time.Duration  `json:"melody_cue_in,omitempty"` // Earliest vocal/melodic lead-in before BeatCueIn
	HasBeat         bool           `json:"has_beat,omitempty"`      // True when sustained rhythmic beat was detected
	FirstBeatOffset time.Duration  `json:"first_beat_offset,omitempty"`
	AvgEnergy       float64        `json:"avg_energy,omitempty"`
	PeakRMS         float64        `json:"peak_rms,omitempty"`
	Analyzed        bool           `json:"analyzed"`
}

// CueInForStrategy returns the standalone cue-in point for the requested CueStrategy.
// For standalone starts/skips, both keep_the_beat and mashup land on BeatCueIn when a
// beat is detected so playback never starts in a beatless phase; during mashup transitions,
// BuildMixPlanWithStrategy computes the melodic lead-in IncomingStart.
func (m TrackMetadata) CueInForStrategy(strategy CueStrategy) time.Duration {
	switch strategy {
	case StrategyKeepTheBeat, StrategyMashup:
		if m.HasBeat || m.BeatCueIn > 0 {
			return m.BeatCueIn
		}
		return m.OptimalCueIn
	default:
		return m.OptimalCueIn
	}
}

// CueOutForStrategy returns the optimal exit timestamp for the requested CueStrategy.
func (m TrackMetadata) CueOutForStrategy(strategy CueStrategy) time.Duration {
	switch strategy {
	case StrategyKeepTheBeat, StrategyMashup:
		if (m.HasBeat || m.BeatCueOut > 0) && m.BeatCueOut > 0 {
			return m.BeatCueOut
		}
		return m.OptimalCueOut
	default:
		return m.OptimalCueOut
	}
}

// AudioSegment represents a structural section of a track (Intro, Build, Drop, Outro).
type AudioSegment struct {
	Start    time.Duration `json:"start"`
	Duration time.Duration `json:"duration"`
	RMS      float64       `json:"rms"`      // Root Mean Square energy
	Loudness float64       `json:"loudness"` // dBFS
	Type     string        `json:"type"`     // "low_energy", "build", "peak", "outro"
}

// MixPlan defines the exact execution parameters for transitioning from Deck A to Deck B.
type MixPlan struct {
	OutgoingTrackID  string        `json:"outgoing_track_id"`
	IncomingTrackID  string        `json:"incoming_track_id"`
	OutgoingDeck     DeckID        `json:"outgoing_deck,omitempty"`
	IncomingDeck     DeckID        `json:"incoming_deck,omitempty"`
	Strategy         CueStrategy   `json:"strategy,omitempty"`
	TriggerTime      time.Duration `json:"trigger_time"`                 // Timestamp in outgoing track to start mix
	IncomingStart    time.Duration `json:"incoming_start"`               // Cue-in timestamp in incoming track
	TargetBPM        float64       `json:"target_bpm"`                   // Aligned tempo during transition
	TransitionBars   int           `json:"transition_bars"`              // e.g., 4, 6, 8, or 12 bars
	BeatSwapProgress float64       `json:"beat_swap_progress,omitempty"` // 0..1 progress where incoming beat phases in
	BeatRatioIn      int           `json:"beat_ratio_in,omitempty"`      // Harmonic beat ratio numerator (incoming beats, default 1)
	BeatRatioOut     int           `json:"beat_ratio_out,omitempty"`     // Harmonic beat ratio denominator (outgoing beats, default 1)
}

// EffectiveBeatRatio returns the harmonic beat alignment ratio (inBeats : outBeats),
// defaulting to 1:1 when unset. For example, 3:4 means 3 incoming beats align to 4 outgoing beats.
func (p MixPlan) EffectiveBeatRatio() (inBeats, outBeats int) {
	if p.BeatRatioIn > 0 && p.BeatRatioOut > 0 {
		return p.BeatRatioIn, p.BeatRatioOut
	}
	return 1, 1
}

// PlaybackMode determines how the playlist is traversed.
type PlaybackMode string

const (
	ModeSequential PlaybackMode = "sequential"
	ModeRandom     PlaybackMode = "random"
	ModeEnergySort PlaybackMode = "energy_sort"
)

// ParsePlaybackMode normalizes a string into a valid PlaybackMode.
func ParsePlaybackMode(s string) PlaybackMode {
	switch PlaybackMode(s) {
	case ModeRandom:
		return ModeRandom
	case ModeEnergySort:
		return ModeEnergySort
	default:
		return ModeSequential
	}
}

// DeckID identifies one of the two hardware-style playback decks.
type DeckID string

const (
	DeckA DeckID = "A"
	DeckB DeckID = "B"
)

// Other returns the opposite deck ID.
func (d DeckID) Other() DeckID {
	if d == DeckA {
		return DeckB
	}
	return DeckA
}

// EngineState represents the high-level finite state machine of the DJController.
type EngineState string

const (
	StateIdle    EngineState = "idle"
	StatePlaying EngineState = "playing"
	StatePaused  EngineState = "paused"
	StateMixing  EngineState = "mixing"
)

// EQBandLevels captures real-time 3-band EQ gains (0.0 to 1.0+) on a deck.
type EQBandLevels struct {
	Low  float64 `json:"low"`
	Mid  float64 `json:"mid"`
	High float64 `json:"high"`
}

// DeckSnapshot represents live telemetry for a single deck.
type DeckSnapshot struct {
	ID           DeckID         `json:"id"`
	Track        *TrackMetadata `json:"track,omitempty"`
	Position     time.Duration  `json:"position"`
	Duration     time.Duration  `json:"duration"`
	Playing      bool           `json:"playing"`
	EffectiveBPM float64        `json:"effective_bpm"`
	TempoRatio   float64        `json:"tempo_ratio"`
	Volume       float64        `json:"volume"`
	EQ           EQBandLevels   `json:"eq"`
	LiveRMS      float64        `json:"live_rms"`
	BeatPhase    float64        `json:"beat_phase"` // 0.0 to 1.0 within current beat
	Analyzing    bool           `json:"analyzing"`
}

// PlaylistTrack is a lightweight entry in the active queue.
type PlaylistTrack struct {
	ID         string        `json:"id"`
	URI        string        `json:"uri,omitempty"`
	AlbumURI   string        `json:"album_uri,omitempty"`
	ContextURI string        `json:"context_uri,omitempty"`
	Title      string        `json:"title"`
	Artist     string        `json:"artist"`
	Duration   time.Duration `json:"duration"`
	BPM        float64       `json:"bpm,omitempty"`
	Key        string        `json:"key,omitempty"`
	Energy     float64       `json:"energy,omitempty"`
	Analyzed   bool          `json:"analyzed"`
	Played     bool          `json:"played"`
}

// PlaylistSummary represents a selectable Spotify playlist (private, collaborative, or public).
type PlaylistSummary struct {
	ID            string `json:"id"`
	URI           string `json:"uri"`
	Name          string `json:"name"`
	Owner         string `json:"owner"`
	TrackCount    int    `json:"track_count"`
	ImageURL      string `json:"image_url,omitempty"`
	Public        bool   `json:"public"`
	Collaborative bool   `json:"collaborative"`
}

// AuthStatus summarizes the runtime Spotify credential state without leaking secrets.
type AuthStatus struct {
	Authenticated   bool   `json:"authenticated"`
	CanListLibrary  bool   `json:"can_list_library"`
	Method          string `json:"method,omitempty"` // "client_credentials", "oauth_pkce", "token", or ""
	UserDisplay     string `json:"user_display,omitempty"`
	ClientID        string `json:"client_id,omitempty"`    // Public OAuth Client ID (never contains secret)
	RedirectURL     string `json:"redirect_url,omitempty"` // Saved OAuth redirect URI
	HasClientCred   bool   `json:"has_client_credentials"`
	HasRefreshToken bool   `json:"has_refresh_token"`
	TokenExpired    bool   `json:"token_expired,omitempty"`
	TokenExpiry     string `json:"token_expiry,omitempty"`
	AuthError       string `json:"auth_error,omitempty"`
}

// PlaybackBackend identifies whether audio is playing via the local dual-deck DSP mixer
// or natively at full length via Spotify Connect (e.g. Raspotify/librespot on the Pi).
type PlaybackBackend string

const (
	BackendLocalMixer     PlaybackBackend = "local_mixer"
	BackendSpotifyConnect PlaybackBackend = "spotify_connect"
)

// SpotifyDevice describes an available Spotify Connect playback speaker/client.
type SpotifyDevice struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	IsActive       bool   `json:"is_active"`
	IsRestricted   bool   `json:"is_restricted"`
	VolumePercent  int    `json:"volume_percent"`
	SupportsVolume bool   `json:"supports_volume"`
}

// SpotifyPlaybackState is a live snapshot polled from GET /v1/me/player.
type SpotifyPlaybackState struct {
	IsPlaying    bool
	ProgressMS   int
	DurationMS   int
	TrackID      string
	TrackURI     string
	TrackTitle   string
	TrackArtist  string
	Device       *SpotifyDevice
	ShuffleState bool
}

// SystemVolumeStatus reports the Raspberry Pi / host OS hardware mixer volume state.
type SystemVolumeStatus struct {
	Available     bool   `json:"available"`
	VolumePercent int    `json:"volume_percent"`
	Muted         bool   `json:"muted"`
	Control       string `json:"control,omitempty"`
	Backend       string `json:"backend,omitempty"`
}

// TelemetrySnapshot is pushed over WebSocket to all connected Web Remote clients.
type TelemetrySnapshot struct {
	Timestamp        time.Time          `json:"timestamp"`
	State            EngineState        `json:"state"`
	PlaybackBackend  PlaybackBackend    `json:"playback_backend"`
	ActiveDeviceID   string             `json:"active_device_id,omitempty"`
	ActiveDeviceName string             `json:"active_device_name,omitempty"`
	ActiveDeck       DeckID             `json:"active_deck"`
	Crossfader       float64            `json:"crossfader"` // 0.0 = full Deck A, 1.0 = full Deck B
	MixProgress      float64            `json:"mix_progress"`
	PlaybackMode     PlaybackMode       `json:"playback_mode"`
	CueStrategy      CueStrategy        `json:"cue_strategy"`
	PlaylistName     string             `json:"playlist_name"`
	PlaylistURI      string             `json:"playlist_uri"`
	DeckA            DeckSnapshot       `json:"deck_a"`
	DeckB            DeckSnapshot       `json:"deck_b"`
	CurrentPlan      *MixPlan           `json:"current_plan,omitempty"`
	Queue            []PlaylistTrack    `json:"queue"`
	MasterRMS        float64            `json:"master_rms"`
	MasterVolume     float64            `json:"master_volume"`
	Muted            bool               `json:"muted"`
	SystemVolume     SystemVolumeStatus `json:"system_volume"`
	Auth             AuthStatus         `json:"auth"`
	StatusMessage    string             `json:"status_message,omitempty"`
}

// CommandType enumerates actions sent into DJController via its command channel.
type CommandType string

const (
	CmdPlay         CommandType = "play"
	CmdPause        CommandType = "pause"
	CmdSkip         CommandType = "skip"
	CmdMixNow       CommandType = "mix_now"
	CmdLoadPlaylist CommandType = "load_playlist"
	CmdSetMode      CommandType = "set_mode"
	CmdSetStrategy  CommandType = "set_strategy"
	CmdSetVolume    CommandType = "set_volume"
	CmdStop         CommandType = "stop"
	CmdSelectDevice CommandType = "select_device"
	CmdPlayTrack    CommandType = "play_track"
	CmdQueueNext    CommandType = "queue_next"
)

// Command is sent over the command channel to mutate DJController state safely.
type Command struct {
	Type         CommandType
	PlaylistName string
	PlaylistURI  string
	Tracks       []PlaylistTrack
	Mode         PlaybackMode
	Strategy     CueStrategy
	Volume       *float64
	Muted        *bool
	DeviceID     string
	DeviceName   string
	TrackIndex   int
	Reply        chan error
}
