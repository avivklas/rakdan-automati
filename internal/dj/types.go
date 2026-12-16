package dj

import (
	"math"
	"sort"
	"strings"
	"time"
)

// CueStrategy determines how auto cue-in, cue-out, and transition phasing behave.
type CueStrategy string

const (
	StrategyParty        CueStrategy = "party"
	StrategyConservative CueStrategy = "conservative"
	StrategyKeepTheBeat  CueStrategy = "keep_the_beat"
	StrategyMashup       CueStrategy = "mashup"
)

// ParseCueStrategy normalizes a string into a valid CueStrategy.
func ParseCueStrategy(s string) CueStrategy {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(StrategyParty), "party_dj", "party-dj", "auto", "smart":
		return StrategyParty
	case string(StrategyKeepTheBeat), "keep-the-beat", "beat":
		return StrategyKeepTheBeat
	case string(StrategyMashup):
		return StrategyMashup
	case string(StrategyConservative), "classic":
		return StrategyConservative
	default:
		return StrategyParty
	}
}

// TransitionStyle identifies the concrete DJ mixing technique chosen for a transition.
type TransitionStyle string

const (
	// StyleBassSwap layers incoming percussion/groove on a bar downbeat with bass cut,
	// executes a crisp 1-beat bass swap on a phrase downbeat, and exits outgoing on a bar boundary.
	StyleBassSwap TransitionStyle = "bass_swap"
	// StyleDropCut builds pre-drop high-pass tension on outgoing and slams incoming's full drop on Beat 1
	// with a subtle tempo-synced dub echo tail.
	StyleDropCut TransitionStyle = "drop_cut"
	// StyleVocalOverlay rides incoming's beatless/light vocal or melodic hook over outgoing's driving beat
	// before dropping incoming's drums on the phrase downbeat.
	StyleVocalOverlay TransitionStyle = "vocal_overlay"
	// StyleFilterSweep sweeps outgoing upward with a resonant HPF + beat-synced dub echo while opening
	// incoming through a complementary LPF -> full-spectrum reveal, avoiding vocal/harmonic clashes.
	StyleFilterSweep TransitionStyle = "filter_sweep"
	// StyleSmoothFade performs a loudness-compensated harmonic S-curve blend — reserved strictly for
	// beatless/ambient bridges or compatible atmospheric passages where a fade genuinely fits.
	StyleSmoothFade TransitionStyle = "smooth_fade"
)

// TrackMetadata holds the analyzed musical properties of a track.
type TrackMetadata struct {
	ID              string          `json:"id"`
	URI             string          `json:"uri,omitempty"`
	Title           string          `json:"title"`
	Artist          string          `json:"artist"`
	Duration        time.Duration   `json:"duration"`
	BPM             float64         `json:"bpm"`
	Key             string          `json:"key"`                      // e.g., "8A" (Camelot)
	EnergyCurve     []float64       `json:"energy_curve"`             // Normalized 0.0 - 1.0 over time windows
	BeatCurve       []float64       `json:"beat_curve,omitempty"`     // Normalized 0.0 - 1.0 repeating kick/sub-bass pulse
	RhythmCurve     []float64       `json:"rhythm_curve,omitempty"`   // Normalized 0.0 - 1.0 percussive groove (hats/snares/kicks)
	VocalCurve      []float64       `json:"vocal_curve,omitempty"`    // Normalized 0.0 - 1.0 sustained tonal vocal/lead presence
	MelodyCurve     []float64       `json:"melody_curve,omitempty"`   // Normalized 0.0 - 1.0 vocal/melody mid-band presence
	Segments        []AudioSegment  `json:"segments"`
	BeatGrid        []time.Duration `json:"-"`                        // Sample-accurate tracked beat timestamps (omitted from WS JSON bloat)
	DownbeatIndex   int             `json:"downbeat_index,omitempty"` // Index (0..3) in BeatGrid corresponding to Beat 1 of 4/4 bars
	BarOffset       time.Duration   `json:"bar_offset,omitempty"`     // Timestamp of first 4/4 bar downbeat ("The One")
	OptimalCueIn    time.Duration   `json:"optimal_cue_in"`           // First high-energy downbeat (conservative)
	OptimalCueOut   time.Duration   `json:"optimal_cue_out"`          // Best exit point before outro drop-off (conservative)
	BeatCueIn       time.Duration   `json:"beat_cue_in,omitempty"`    // First sustained beat bar-downbeat (never no-beat)
	BeatCueOut      time.Duration   `json:"beat_cue_out,omitempty"`   // Last sustained beat bar exit before beat drops out
	RhythmCueIn     time.Duration   `json:"rhythm_cue_in,omitempty"`  // First sustained rhythmic groove bar-downbeat (hats/drums)
	MelodyCueIn     time.Duration   `json:"melody_cue_in,omitempty"`  // Earliest vocal/melodic lead-in before BeatCueIn
	HasBeat         bool            `json:"has_beat,omitempty"`       // True when sustained rhythmic beat was detected
	FirstBeatOffset time.Duration   `json:"first_beat_offset,omitempty"`
	AvgEnergy       float64         `json:"avg_energy,omitempty"`
	PeakRMS         float64         `json:"peak_rms,omitempty"`
	LoudnessDB      float64         `json:"loudness_db,omitempty"`    // Gated active perceptual loudness (dBFS) for auto-gain matching
	Analyzed        bool            `json:"analyzed"`
}

// EffectiveVocalCurve returns VocalCurve when analyzed, falling back to MelodyCurve.
func (m TrackMetadata) EffectiveVocalCurve() []float64 {
	if len(m.VocalCurve) > 0 {
		return m.VocalCurve
	}
	return m.MelodyCurve
}

// EffectiveRhythmCurve returns RhythmCurve when analyzed, falling back to BeatCurve.
func (m TrackMetadata) EffectiveRhythmCurve() []float64 {
	if len(m.RhythmCurve) > 0 {
		return m.RhythmCurve
	}
	return m.BeatCurve
}

// CueInForStrategy returns the standalone cue-in point for the requested CueStrategy.
// For standalone starts/skips, party, keep_the_beat, and mashup land on BeatCueIn (or RhythmCueIn
// for party when an energetic percussive groove precedes the sub-kick) so playback starts cleanly on a bar.
func (m TrackMetadata) CueInForStrategy(strategy CueStrategy) time.Duration {
	switch strategy {
	case StrategyParty:
		if m.HasBeat || m.BeatCueIn > 0 {
			if m.RhythmCueIn > 0 && m.RhythmCueIn < m.BeatCueIn && m.BeatCueIn-m.RhythmCueIn <= 16*time.Second {
				return m.RhythmCueIn
			}
			return m.BeatCueIn
		}
		return m.OptimalCueIn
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
	case StrategyParty, StrategyKeepTheBeat, StrategyMashup:
		if (m.HasBeat || m.BeatCueOut > 0) && m.BeatCueOut > 0 {
			return m.BeatCueOut
		}
		return m.OptimalCueOut
	default:
		return m.OptimalCueOut
	}
}

// BeatDuration returns the nominal duration of 1 beat (falling back to 124 BPM if unset).
func (m TrackMetadata) BeatDuration() time.Duration {
	bpm := m.BPM
	if bpm <= 0 {
		bpm = 124.0
	}
	return time.Duration((60.0 / bpm) * float64(time.Second))
}

// BarDuration returns the nominal duration of a 4-beat (4/4) musical bar.
func (m TrackMetadata) BarDuration() time.Duration {
	return m.BeatDuration() * 4
}

// LocalBPM estimates the instantaneous tempo around ts from the tracked BeatGrid (over ±4 beats),
// falling back to m.BPM when BeatGrid is unavailable.
func (m TrackMetadata) LocalBPM(ts time.Duration) float64 {
	baseBPM := m.BPM
	if baseBPM <= 0 {
		baseBPM = 124.0
	}
	n := len(m.BeatGrid)
	if n < 5 {
		return baseBPM
	}
	idx := sort.Search(n, func(i int) bool { return m.BeatGrid[i] >= ts })
	lo := idx - 4
	if lo < 0 {
		lo = 0
	}
	hi := lo + 8
	if hi >= n {
		hi = n - 1
		lo = hi - 8
		if lo < 0 {
			lo = 0
		}
	}
	beats := hi - lo
	dt := (m.BeatGrid[hi] - m.BeatGrid[lo]).Seconds()
	if beats < 2 || dt <= 0.1 {
		return baseBPM
	}
	local := (float64(beats) * 60.0) / dt
	if local < baseBPM*0.85 || local > baseBPM*1.18 {
		return baseBPM
	}
	return local
}

// BeatAndBarPhaseAt returns the continuous beat index, fractional beat phase [0, 1),
// 0-indexed beat within the 4/4 bar (0 = Downbeat "The One", 1, 2, 3), and bar phase [0, 1)
// at timestamp pos, using the tracked BeatGrid when available.
func (m TrackMetadata) BeatAndBarPhaseAt(pos time.Duration) (beatIdx float64, beatPhase float64, beatInBar int, barPhase float64) {
	n := len(m.BeatGrid)
	if n >= 2 {
		downIdx := ((m.DownbeatIndex % 4) + 4) % 4
		if pos <= m.BeatGrid[0] {
			dt := (m.BeatGrid[1] - m.BeatGrid[0]).Seconds()
			if dt <= 0 {
				dt = m.BeatDuration().Seconds()
			}
			beatIdx = (pos - m.BeatGrid[0]).Seconds() / dt
		} else if pos >= m.BeatGrid[n-1] {
			dt := (m.BeatGrid[n-1] - m.BeatGrid[n-2]).Seconds()
			if dt <= 0 {
				dt = m.BeatDuration().Seconds()
			}
			beatIdx = float64(n-1) + (pos-m.BeatGrid[n-1]).Seconds()/dt
		} else {
			k := sort.Search(n, func(i int) bool { return m.BeatGrid[i] > pos }) - 1
			if k < 0 {
				k = 0
			}
			span := (m.BeatGrid[k+1] - m.BeatGrid[k]).Seconds()
			var frac float64
			if span > 1e-9 {
				frac = (pos - m.BeatGrid[k]).Seconds() / span
			}
			beatIdx = float64(k) + frac
		}
		whole := int(math.Floor(beatIdx))
		beatPhase = beatIdx - float64(whole)
		if beatPhase < 0 {
			beatPhase += 1.0
		}
		beatInBar = (((whole - downIdx) % 4) + 4) % 4
		barPhase = (float64(beatInBar) + beatPhase) / 4.0
		return beatIdx, beatPhase, beatInBar, barPhase
	}

	// Parametric fallback when BeatGrid is empty.
	beatSec := m.BeatDuration().Seconds()
	if beatSec <= 0 {
		return 0, 0, 0, 0
	}
	anchor := m.BarOffset
	if anchor == 0 {
		if m.HasBeat && m.BeatCueIn > 0 {
			anchor = m.BeatCueIn
		} else {
			anchor = m.FirstBeatOffset
		}
	}
	relBeats := (pos - anchor).Seconds() / beatSec
	whole := int(math.Floor(relBeats))
	beatPhase = relBeats - float64(whole)
	if beatPhase < 0 {
		beatPhase += 1.0
	}
	beatInBar = ((whole % 4) + 4) % 4
	barPhase = (float64(beatInBar) + beatPhase) / 4.0
	return relBeats, beatPhase, beatInBar, barPhase
}

// TimeForBeatIndex maps a continuous beat index (in the same coordinate system as BeatAndBarPhaseAt)
// back to a sample-accurate timestamp using BeatGrid interpolation when available.
func (m TrackMetadata) TimeForBeatIndex(beatIdx float64) time.Duration {
	n := len(m.BeatGrid)
	if n >= 2 {
		if beatIdx <= 0 {
			dt := (m.BeatGrid[1] - m.BeatGrid[0]).Seconds()
			if dt <= 0 {
				dt = m.BeatDuration().Seconds()
			}
			return m.BeatGrid[0] + time.Duration(beatIdx*dt*float64(time.Second))
		}
		if beatIdx >= float64(n-1) {
			dt := (m.BeatGrid[n-1] - m.BeatGrid[n-2]).Seconds()
			if dt <= 0 {
				dt = m.BeatDuration().Seconds()
			}
			return m.BeatGrid[n-1] + time.Duration((beatIdx-float64(n-1))*dt*float64(time.Second))
		}
		k := int(math.Floor(beatIdx))
		frac := beatIdx - float64(k)
		span := float64(m.BeatGrid[k+1] - m.BeatGrid[k])
		return m.BeatGrid[k] + time.Duration(frac*span)
	}

	anchor := m.BarOffset
	if anchor == 0 {
		if m.HasBeat && m.BeatCueIn > 0 {
			anchor = m.BeatCueIn
		} else {
			anchor = m.FirstBeatOffset
		}
	}
	return anchor + time.Duration(beatIdx*float64(m.BeatDuration()))
}

// SnapToBeat snaps ts to the nearest tracked beat in [minAllowed, maxAllowed].
func (m TrackMetadata) SnapToBeat(ts, minAllowed, maxAllowed time.Duration) time.Duration {
	if len(m.BeatGrid) >= 2 {
		idx, _, _, _ := m.BeatAndBarPhaseAt(ts)
		cand := m.TimeForBeatIndex(math.Round(idx))
		if cand >= minAllowed && cand <= maxAllowed {
			return cand
		}
		if cand < minAllowed {
			candUp := m.TimeForBeatIndex(math.Ceil(idx))
			if candUp >= minAllowed && candUp <= maxAllowed {
				return candUp
			}
		} else {
			candDn := m.TimeForBeatIndex(math.Floor(idx))
			if candDn >= minAllowed && candDn <= maxAllowed {
				return candDn
			}
		}
		return ts
	}
	beatDur := m.BeatDuration()
	if beatDur <= 0 {
		return ts
	}
	n := math.Round(float64(ts-m.FirstBeatOffset) / float64(beatDur))
	if n < 0 {
		n = 0
	}
	snapped := m.FirstBeatOffset + time.Duration(n)*beatDur
	if snapped >= minAllowed && snapped <= maxAllowed {
		return snapped
	}
	return ts
}

// SnapToBar snaps ts to the nearest 4/4 bar downbeat ("Beat 1") within [minAllowed, maxAllowed],
// falling back to SnapToBeat only if no bar downbeat fits inside the allowed window.
func (m TrackMetadata) SnapToBar(ts, minAllowed, maxAllowed time.Duration) time.Duration {
	if len(m.BeatGrid) >= 4 {
		downIdx := ((m.DownbeatIndex % 4) + 4) % 4
		idx, _, _, _ := m.BeatAndBarPhaseAt(ts)
		barK := math.Round((idx - float64(downIdx)) / 4.0)
		for _, delta := range []float64{0, 1, -1} {
			cand := m.TimeForBeatIndex(float64(downIdx) + (barK+delta)*4.0)
			if cand >= minAllowed && cand <= maxAllowed {
				return cand
			}
		}
		return m.SnapToBeat(ts, minAllowed, maxAllowed)
	}

	barDur := m.BarDuration()
	if barDur <= 0 {
		return ts
	}
	// Only enforce parametric 4-beat bar snapping when an explicit BarOffset was detected;
	// otherwise fall back to beat snapping so lightweight metadata without bar analysis isn't shifted arbitrarily.
	if m.BarOffset == 0 {
		return m.SnapToBeat(ts, minAllowed, maxAllowed)
	}
	k := math.Round(float64(ts-m.BarOffset) / float64(barDur))
	for _, delta := range []float64{0, 1, -1} {
		cand := m.BarOffset + time.Duration(k+delta)*barDur
		if cand >= minAllowed && cand <= maxAllowed {
			return cand
		}
	}
	return m.SnapToBeat(ts, minAllowed, maxAllowed)
}

// SnapToBarCeil snaps ts forward to the first 4/4 bar downbeat >= ts within [minAllowed, maxAllowed].
func (m TrackMetadata) SnapToBarCeil(ts, minAllowed, maxAllowed time.Duration) time.Duration {
	if ts < minAllowed {
		ts = minAllowed
	}
	if len(m.BeatGrid) >= 4 {
		downIdx := ((m.DownbeatIndex % 4) + 4) % 4
		idx, _, _, _ := m.BeatAndBarPhaseAt(ts)
		barK := math.Ceil((idx-float64(downIdx))/4.0 - 1e-6)
		cand := m.TimeForBeatIndex(float64(downIdx) + barK*4.0)
		if cand >= minAllowed && cand <= maxAllowed {
			return cand
		}
		return m.SnapToBeat(ts, minAllowed, maxAllowed)
	}
	if m.BarOffset > 0 {
		barDur := m.BarDuration()
		k := math.Ceil(float64(ts-m.BarOffset)/float64(barDur) - 1e-6)
		cand := m.BarOffset + time.Duration(k)*barDur
		if cand >= minAllowed && cand <= maxAllowed {
			return cand
		}
	}
	return m.SnapToBeat(ts, minAllowed, maxAllowed)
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
	OutgoingTrackID  string          `json:"outgoing_track_id"`
	IncomingTrackID  string          `json:"incoming_track_id"`
	OutgoingDeck     DeckID          `json:"outgoing_deck,omitempty"`
	IncomingDeck     DeckID          `json:"incoming_deck,omitempty"`
	Strategy         CueStrategy     `json:"strategy,omitempty"`
	Style            TransitionStyle `json:"style,omitempty"`              // Concrete DJ technique (bass_swap, drop_cut, vocal_overlay, filter_sweep, smooth_fade)
	TriggerTime      time.Duration   `json:"trigger_time"`                 // Bar-aligned timestamp in outgoing track to start mix
	IncomingStart    time.Duration   `json:"incoming_start"`               // Bar-aligned cue-in timestamp in incoming track
	TargetBPM        float64         `json:"target_bpm"`                   // Aligned tempo during transition
	TransitionBars   int             `json:"transition_bars"`              // Phrase-aligned bar count (e.g., 2, 4, 8)
	BeatSwapProgress float64         `json:"beat_swap_progress,omitempty"` // 0..1 bar-aligned progress where bass/drop swaps
	BeatRatioIn      int             `json:"beat_ratio_in,omitempty"`      // Harmonic beat ratio numerator (incoming beats, default 1)
	BeatRatioOut     int             `json:"beat_ratio_out,omitempty"`     // Harmonic beat ratio denominator (outgoing beats, default 1)
}

// EffectiveStyle resolves the concrete TransitionStyle for a MixPlan, inferring sensible non-fade
// defaults for legacy plans constructed without an explicit Style field.
func (p MixPlan) EffectiveStyle() TransitionStyle {
	switch p.Style {
	case StyleBassSwap, StyleDropCut, StyleVocalOverlay, StyleFilterSweep, StyleSmoothFade:
		return p.Style
	}
	if p.Strategy == StrategyMashup {
		return StyleVocalOverlay
	}
	return StyleBassSwap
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
	FilterPos    float64        `json:"filter_pos,omitempty"` // -1.0 (LPF) .. 0.0 (open) .. +1.0 (HPF)
	LiveRMS      float64        `json:"live_rms"`
	BeatPhase    float64        `json:"beat_phase"`            // 0.0 to 1.0 within current beat
	BeatInBar    int            `json:"beat_in_bar,omitempty"` // 1..4 within current 4/4 bar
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
