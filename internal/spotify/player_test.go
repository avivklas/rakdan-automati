package spotifyclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSpotifyConnectPlayerEndpoints(t *testing.T) {
	var (
		gotPlayBody     map[string]any
		gotPlayDevice   string
		gotVolumeQuery  string
		gotShuffleQuery string
		gotTransferBody map[string]any
		gotNextCalled   bool
		gotPauseCalled  bool
		gotQueueURI     string
		gotQueueDevice  string
	)

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/me/player/devices":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"devices": []map[string]any{
					{
						"id":              "dev-pi",
						"name":            "Rakdan Automati",
						"type":            "Speaker",
						"is_active":       true,
						"is_restricted":   false,
						"volume_percent":  80,
						"supports_volume": true,
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/me/player":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"is_playing":    true,
				"progress_ms":   42000,
				"shuffle_state": false,
				"device": map[string]any{
					"id":              "dev-pi",
					"name":            "Rakdan Automati",
					"type":            "Speaker",
					"is_active":       true,
					"volume_percent":  75,
					"supports_volume": true,
				},
				"item": map[string]any{
					"id":          "trk1",
					"uri":         "spotify:track:trk1",
					"name":        "Full Length Anthem",
					"type":        "track",
					"duration_ms": 225000,
					"artists":     []map[string]any{{"name": "DJ Real"}},
				},
			})

		case r.Method == http.MethodPut && r.URL.Path == "/me/player/play":
			gotPlayDevice = r.URL.Query().Get("device_id")
			_ = json.NewDecoder(r.Body).Decode(&gotPlayBody)
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/me/player/pause":
			gotPauseCalled = true
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/me/player/next":
			gotNextCalled = true
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/me/player/queue":
			gotQueueURI = r.URL.Query().Get("uri")
			gotQueueDevice = r.URL.Query().Get("device_id")
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/me/player/volume":
			gotVolumeQuery = r.URL.Query().Get("volume_percent")
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/me/player/shuffle":
			gotShuffleQuery = r.URL.Query().Get("state")
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/me/player":
			_ = json.NewDecoder(r.Body).Decode(&gotTransferBody)
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	mgr := NewManager("")
	mgr.method = "oauth_pkce"
	mgr.httpClient = mockAPI.Client()
	mgr.apiBaseURL = mockAPI.URL

	ctx := context.Background()

	devices, err := mgr.ListDevices(ctx)
	if err != nil {
		t.Fatalf("ListDevices failed: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "dev-pi" || devices[0].Name != "Rakdan Automati" || devices[0].VolumePercent != 80 {
		t.Fatalf("unexpected devices: %+v", devices)
	}

	if err := mgr.StartPlayback(ctx, "dev-pi", "spotify:playlist:abc123", nil, "", 0); err != nil {
		t.Fatalf("StartPlayback failed: %v", err)
	}
	if gotPlayDevice != "dev-pi" || gotPlayBody["context_uri"] != "spotify:playlist:abc123" {
		t.Errorf("unexpected play request: device=%q body=%+v", gotPlayDevice, gotPlayBody)
	}

	st, err := mgr.PlaybackState(ctx)
	if err != nil || st == nil {
		t.Fatalf("PlaybackState failed: st=%+v err=%v", st, err)
	}
	if !st.IsPlaying || st.DurationMS != 225000 || st.ProgressMS != 42000 || st.TrackTitle != "Full Length Anthem" {
		t.Errorf("unexpected playback state: %+v", st)
	}

	if err := mgr.SetVolume(ctx, "dev-pi", 65); err != nil || gotVolumeQuery != "65" {
		t.Errorf("SetVolume failed: query=%q err=%v", gotVolumeQuery, err)
	}
	if err := mgr.SetShuffle(ctx, "dev-pi", true); err != nil || gotShuffleQuery != "true" {
		t.Errorf("SetShuffle failed: query=%q err=%v", gotShuffleQuery, err)
	}
	if err := mgr.PausePlayback(ctx, "dev-pi"); err != nil || !gotPauseCalled {
		t.Errorf("PausePlayback failed: called=%v err=%v", gotPauseCalled, err)
	}
	if err := mgr.NextTrack(ctx, "dev-pi"); err != nil || !gotNextCalled {
		t.Errorf("NextTrack failed: called=%v err=%v", gotNextCalled, err)
	}
	if err := mgr.AddToQueue(ctx, "dev-pi", "spotify:track:next99"); err != nil || gotQueueURI != "spotify:track:next99" || gotQueueDevice != "dev-pi" {
		t.Errorf("AddToQueue failed: uri=%q device=%q err=%v", gotQueueURI, gotQueueDevice, err)
	}
	if err := mgr.TransferPlayback(ctx, "dev-pi", true); err != nil || gotTransferBody["play"] != true {
		t.Errorf("TransferPlayback failed: body=%+v err=%v", gotTransferBody, err)
	}
}

func TestRejectUntrustedSpotifyAPIBaseURL(t *testing.T) {
	mgr := NewManager("")
	mgr.method = "oauth_pkce"
	mgr.httpClient = http.DefaultClient
	mgr.apiBaseURL = "http://169.254.169.254"

	if _, err := mgr.ListDevices(context.Background()); err == nil {
		t.Fatal("ListDevices accepted an untrusted API base URL")
	}
}

func TestRejectUntrustedSpotifyEndpoint(t *testing.T) {
	mgr := NewManager("")
	mgr.method = "oauth_pkce"
	mgr.httpClient = http.DefaultClient
	mgr.apiBaseURL = "https://api.spotify.com/v1"

	if _, err := mgr.doSpotifyJSON(context.Background(), http.MethodGet, "https://169.254.169.254/me/player", nil, nil); err == nil {
		t.Fatal("doSpotifyJSON accepted an untrusted endpoint")
	}
}

func TestSpotifyConnectPlayer401RefreshRetry(t *testing.T) {
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "renewed-connect-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": "kept-refresh-token",
			})
		case "/v1/me/player/devices":
			if r.Header.Get("Authorization") != "Bearer renewed-connect-token" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"status": 401, "message": "The access token expired"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"devices": []map[string]any{
					{"id": "pi-speaker", "name": "Rakdan Automati", "type": "Speaker"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	mgr := NewManager("")
	mgr.tokenURL = mockSrv.URL + "/api/token"
	mgr.apiBaseURL = mockSrv.URL + "/v1"

	if err := mgr.InjectTokenWithClient(context.Background(), "stale-connect-token", "kept-refresh-token", "client-123", "", 3600); err != nil {
		t.Fatalf("InjectTokenWithClient failed: %v", err)
	}

	devs, err := mgr.ListDevices(context.Background())
	if err != nil {
		t.Fatalf("ListDevices expected 401 refresh recovery, got %v", err)
	}
	if len(devs) != 1 || devs[0].Name != "Rakdan Automati" {
		t.Fatalf("unexpected devices after refresh retry: %+v", devs)
	}
}
