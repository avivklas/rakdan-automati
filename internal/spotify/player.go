package spotifyclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"rakdan-automati/internal/dj"
)

func (m *Manager) userHTTPClient() (*http.Client, string, error) {
	m.mu.RLock()
	httpClient := m.httpClient
	method := m.method
	baseURL := strings.TrimRight(m.apiBaseURL, "/")
	m.mu.RUnlock()

	if httpClient == nil || method == "" || method == "client_credentials" {
		return nil, "", ErrUserAuthRequired
	}
	if baseURL == "" {
		baseURL = "https://api.spotify.com/v1"
	}
	return httpClient, baseURL, nil
}

func (m *Manager) doSpotifyJSON(ctx context.Context, method, endpoint string, payload any, out any) (int, error) {
	return m.doSpotifyJSONWithRetry(ctx, method, endpoint, payload, out, true)
}

func (m *Manager) doSpotifyJSONWithRetry(ctx context.Context, method, endpoint string, payload any, out any, allowRefreshRetry bool) (int, error) {
	httpClient, _, err := m.userHTTPClient()
	if err != nil {
		return 0, err
	}

	var raw []byte
	var bodyReader io.Reader
	if payload != nil {
		var merr error
		raw, merr = json.Marshal(payload)
		if merr != nil {
			return 0, merr
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if isOAuthTokenError(err) {
			m.markAuthError(err.Error(), true)
		}
		return 0, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}

	if resp.StatusCode == http.StatusUnauthorized {
		if allowRefreshRetry && m.canRefresh() {
			if rerr := m.RefreshToken(ctx); rerr == nil {
				return m.doSpotifyJSONWithRetry(ctx, method, endpoint, payload, out, false)
			}
		} else {
			m.markAuthError("Spotify access token expired (HTTP 401); refresh or re-authorize", true)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var env apiErrorEnvelope
		if json.Unmarshal(respBody, &env) == nil && env.Error.Message != "" {
			return resp.StatusCode, fmt.Errorf("spotify API %d: %s", resp.StatusCode, env.Error.Message)
		}
		return resp.StatusCode, fmt.Errorf("spotify API HTTP %d", resp.StatusCode)
	}

	m.clearAuthError()
	if resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(respBody)) == 0 || out == nil {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode spotify player response: %w", err)
	}
	return resp.StatusCode, nil
}

type apiDevicesResponse struct {
	Devices []struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		Type           string `json:"type"`
		IsActive       bool   `json:"is_active"`
		IsRestricted   bool   `json:"is_restricted"`
		VolumePercent  *int   `json:"volume_percent"`
		SupportsVolume bool   `json:"supports_volume"`
	} `json:"devices"`
}

// ListDevices returns all active/discoverable Spotify Connect devices for the signed-in Premium account.
func (m *Manager) ListDevices(ctx context.Context) ([]dj.SpotifyDevice, error) {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return nil, err
	}

	var resp apiDevicesResponse
	if _, err := m.doSpotifyJSON(ctx, http.MethodGet, baseURL+"/me/player/devices", nil, &resp); err != nil {
		return nil, err
	}

	out := make([]dj.SpotifyDevice, 0, len(resp.Devices))
	for _, d := range resp.Devices {
		vol := 85
		if d.VolumePercent != nil {
			vol = *d.VolumePercent
		}
		out = append(out, dj.SpotifyDevice{
			ID:             d.ID,
			Name:           d.Name,
			Type:           d.Type,
			IsActive:       d.IsActive,
			IsRestricted:   d.IsRestricted,
			VolumePercent:  vol,
			SupportsVolume: d.SupportsVolume,
		})
	}
	return out, nil
}

type apiPlaybackStateResponse struct {
	IsPlaying    bool `json:"is_playing"`
	ProgressMS   int  `json:"progress_ms"`
	ShuffleState bool `json:"shuffle_state"`
	Device       *struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		Type           string `json:"type"`
		IsActive       bool   `json:"is_active"`
		IsRestricted   bool   `json:"is_restricted"`
		VolumePercent  *int   `json:"volume_percent"`
		SupportsVolume bool   `json:"supports_volume"`
	} `json:"device"`
	Item *apiTrackObj `json:"item"`
}

// PlaybackState polls GET /v1/me/player for real-time full-track progress and active speaker state.
// Returns (nil, nil) when Spotify reports 204 No Content (no active session).
func (m *Manager) PlaybackState(ctx context.Context) (*dj.SpotifyPlaybackState, error) {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return nil, err
	}

	var raw apiPlaybackStateResponse
	status, err := m.doSpotifyJSON(ctx, http.MethodGet, baseURL+"/me/player", nil, &raw)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}

	st := &dj.SpotifyPlaybackState{
		IsPlaying:    raw.IsPlaying,
		ProgressMS:   raw.ProgressMS,
		ShuffleState: raw.ShuffleState,
	}
	if raw.Device != nil {
		vol := 85
		if raw.Device.VolumePercent != nil {
			vol = *raw.Device.VolumePercent
		}
		st.Device = &dj.SpotifyDevice{
			ID:             raw.Device.ID,
			Name:           raw.Device.Name,
			Type:           raw.Device.Type,
			IsActive:       raw.Device.IsActive,
			IsRestricted:   raw.Device.IsRestricted,
			VolumePercent:  vol,
			SupportsVolume: raw.Device.SupportsVolume,
		}
	}
	if raw.Item != nil {
		st.TrackID = raw.Item.ID
		st.TrackURI = raw.Item.URI
		st.TrackTitle = raw.Item.Name
		st.DurationMS = raw.Item.DurationMs
		artists := make([]string, 0, len(raw.Item.Artists))
		for _, a := range raw.Item.Artists {
			if a.Name != "" {
				artists = append(artists, a.Name)
			}
		}
		if len(artists) > 0 {
			st.TrackArtist = strings.Join(artists, ", ")
		} else {
			st.TrackArtist = "Unknown Artist"
		}
	}
	return st, nil
}

func appendDeviceParam(endpoint, deviceID string) string {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return endpoint
	}
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	return endpoint + sep + "device_id=" + url.QueryEscape(deviceID)
}

// StartPlayback starts full-length real audio playback on the target Spotify Connect device.
// Pass contextURI (e.g. "spotify:playlist:...") to play an entire playlist natively, OR
// pass trackURIs to play a custom-ordered sequence (e.g. Random mode).
func (m *Manager) StartPlayback(ctx context.Context, deviceID string, contextURI string, trackURIs []string, offsetURI string, positionMS int) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}

	body := make(map[string]any)
	if contextURI != "" {
		body["context_uri"] = contextURI
		if offsetURI != "" {
			body["offset"] = map[string]string{"uri": offsetURI}
		}
	} else if len(trackURIs) > 0 {
		// Spotify Web API accepts up to 100 URIs per play request.
		if len(trackURIs) > 100 {
			trackURIs = trackURIs[:100]
		}
		body["uris"] = trackURIs
		if offsetURI != "" {
			body["offset"] = map[string]string{"uri": offsetURI}
		}
	}
	if positionMS > 0 {
		body["position_ms"] = positionMS
	}

	endpoint := appendDeviceParam(baseURL+"/me/player/play", deviceID)
	status, err := m.doSpotifyJSON(ctx, http.MethodPut, endpoint, body, nil)
	if err != nil {
		if status == http.StatusNotFound {
			return fmt.Errorf("no active Spotify Connect speaker found — select your Raspberry Pi (Rakdan Automati / Raspotify) or open Spotify on any device once (%w)", err)
		}
		return err
	}
	return nil
}

// ResumePlayback resumes paused playback on the specified (or active) Spotify Connect device.
func (m *Manager) ResumePlayback(ctx context.Context, deviceID string) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	endpoint := appendDeviceParam(baseURL+"/me/player/play", deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPut, endpoint, nil, nil)
	return err
}

// PausePlayback pauses playback on the specified (or active) Spotify Connect device.
func (m *Manager) PausePlayback(ctx context.Context, deviceID string) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	endpoint := appendDeviceParam(baseURL+"/me/player/pause", deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPut, endpoint, nil, nil)
	return err
}

// NextTrack skips to the next full song on the specified (or active) Spotify Connect device.
func (m *Manager) NextTrack(ctx context.Context, deviceID string) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	endpoint := appendDeviceParam(baseURL+"/me/player/next", deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPost, endpoint, nil, nil)
	return err
}

// AddToQueue adds a track URI to the user's Spotify Connect playback queue so it plays next.
func (m *Manager) AddToQueue(ctx context.Context, deviceID string, trackURI string) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	trackURI = strings.TrimSpace(trackURI)
	if trackURI == "" {
		return fmt.Errorf("track URI is required")
	}
	endpoint := fmt.Sprintf("%s/me/player/queue?uri=%s", baseURL, url.QueryEscape(trackURI))
	endpoint = appendDeviceParam(endpoint, deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPost, endpoint, nil, nil)
	return err
}

// SetVolume sets Spotify Connect playback volume (0-100) on the target device.
func (m *Manager) SetVolume(ctx context.Context, deviceID string, volumePercent int) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	if volumePercent < 0 {
		volumePercent = 0
	} else if volumePercent > 100 {
		volumePercent = 100
	}
	endpoint := fmt.Sprintf("%s/me/player/volume?volume_percent=%d", baseURL, volumePercent)
	endpoint = appendDeviceParam(endpoint, deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPut, endpoint, nil, nil)
	return err
}

// SetShuffle toggles Spotify shuffle mode on the target device.
func (m *Manager) SetShuffle(ctx context.Context, deviceID string, shuffle bool) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	state := "false"
	if shuffle {
		state = "true"
	}
	endpoint := fmt.Sprintf("%s/me/player/shuffle?state=%s", baseURL, state)
	endpoint = appendDeviceParam(endpoint, deviceID)
	_, err = m.doSpotifyJSON(ctx, http.MethodPut, endpoint, nil, nil)
	return err
}

// TransferPlayback switches active Spotify Connect output to the specified device ID.
func (m *Manager) TransferPlayback(ctx context.Context, deviceID string, play bool) error {
	_, baseURL, err := m.userHTTPClient()
	if err != nil {
		return err
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return fmt.Errorf("device_id is required")
	}
	payload := map[string]any{
		"device_ids": []string{deviceID},
		"play":       play,
	}
	_, err = m.doSpotifyJSON(ctx, http.MethodPut, baseURL+"/me/player", payload, nil)
	return err
}
