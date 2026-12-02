package dj

import "time"

// TrackMetadata holds the analyzed musical properties of a track.
type TrackMetadata struct {
	ID              string         `json:"id"`
	URI             string         `json:"uri,omitempty"`
	Title           string         `json:"title"`
	Artist          string         `json:"artist"`
	Duration        time.Duration  `json:"duration"`
	BPM             float64        `json:"bpm"`
	Key             string         `json:"key"`            // e.g., "8A" (Camelot)
	EnergyCurve     []float64      `json:"energy_curve"`   // Normalized 0.0 - 1.0 over time windows
	Segments        []AudioSegment `json:"segments"`
	OptimalCueIn    time.Duration  `json:"optimal_cue_in"`  // First high-energy downbeat
	OptimalCueOut   time.Duration  `json:"optimal_cue_out"` // Best exit point before outro drop-off
	FirstBeatOffset time.Duration  `json:"first_beat_offset,omitempty"`
	AvgEnergy       float64        `json:"avg_energy,omitempty"`
	PeakRMS         float64        `json:"peak_rms,omitempty"`
	Analyzed        bool           `json:"analyzed"`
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
	OutgoingTrackID string        `json:"outgoing_track_id"`
	IncomingTrackID string        `json:"incoming_track_id"`
	OutgoingDeck    DeckID        `json:"outgoing_deck,omitempty"`
	IncomingDeck    DeckID        `json:"incoming_deck,omitempty"`
	TriggerTime     time.Duration `json:"trigger_time"`    // Timestamp in outgoing track to start mix
	IncomingStart   time.Duration `json:"incoming_start"`  // Cue-in timestamp in incoming track (skips quiet intros)
	TargetBPM       float64       `json:"target_bpm"`      // Aligned tempo during transition
	TransitionBars  int           `json:"transition_bars"` // e.g., 8 or 16 bars (32 or 64 beats)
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
	ID       string        `json:"id"`
	URI      string        `json:"uri,omitempty"`
	Title    string        `json:"title"`
	Artist   string        `json:"artist"`
	Duration time.Duration `json:"duration"`
	BPM      float64       `json:"bpm,omitempty"`
	Key      string        `json:"key,omitempty"`
	Energy   float64       `json:"energy,omitempty"`
	Analyzed bool          `json:"analyzed"`
	Played   bool          `json:"played"`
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
	Authenticated  bool   `json:"authenticated"`
	CanListLibrary bool   `json:"can_list_library"`
	Method         string `json:"method,omitempty"` // "client_credentials", "oauth_pkce", "token", or ""
	UserDisplay    string `json:"user_display,omitempty"`
	ClientID       string `json:"client_id,omitempty"` // Public OAuth Client ID (never contains secret)
	HasClientCred  bool   `json:"has_client_credentials"`
	TokenExpiry    string `json:"token_expiry,omitempty"`
}

// TelemetrySnapshot is pushed over WebSocket to all connected Web Remote clients.
type TelemetrySnapshot struct {
	Timestamp     time.Time       `json:"timestamp"`
	State         EngineState     `json:"state"`
	ActiveDeck    DeckID          `json:"active_deck"`
	Crossfader    float64         `json:"crossfader"` // 0.0 = full Deck A, 1.0 = full Deck B
	MixProgress   float64         `json:"mix_progress"`
	PlaybackMode  PlaybackMode    `json:"playback_mode"`
	PlaylistName  string          `json:"playlist_name"`
	PlaylistURI   string          `json:"playlist_uri"`
	DeckA         DeckSnapshot    `json:"deck_a"`
	DeckB         DeckSnapshot    `json:"deck_b"`
	CurrentPlan   *MixPlan        `json:"current_plan,omitempty"`
	Queue         []PlaylistTrack `json:"queue"`
	MasterRMS     float64         `json:"master_rms"`
	MasterVolume  float64         `json:"master_volume"`
	Muted         bool            `json:"muted"`
	Auth          AuthStatus      `json:"auth"`
	StatusMessage string          `json:"status_message,omitempty"`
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
	CmdSetVolume    CommandType = "set_volume"
	CmdStop         CommandType = "stop"
)

// Command is sent over the command channel to mutate DJController state safely.
type Command struct {
	Type         CommandType
	PlaylistName string
	PlaylistURI  string
	Tracks       []PlaylistTrack
	Mode         PlaybackMode
	Volume       *float64
	Muted        *bool
	Reply        chan error
}
