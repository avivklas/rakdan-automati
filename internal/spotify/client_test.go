package spotifyclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	spotify "github.com/zmb3/spotify/v2"
)

func TestParsePlaylistID(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"spotify:playlist:37i9dQZF1DXcBWIGoYBM5M", "37i9dQZF1DXcBWIGoYBM5M", false},
		{"spotify:user:alice:playlist:37i9dQZF1DXcBWIGoYBM5M", "37i9dQZF1DXcBWIGoYBM5M", false},
		{"https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M?si=abc123", "37i9dQZF1DXcBWIGoYBM5M", false},
		{"37i9dQZF1DXcBWIGoYBM5M", "37i9dQZF1DXcBWIGoYBM5M", false},
		{"", "", true},
		{"spotify:track:12345", "", true},
		{"https://open.spotify.com/album/12345", "", true},
	}

	for _, tc := range cases {
		got, err := ParsePlaylistID(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParsePlaylistID(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParsePlaylistID(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("ParsePlaylistID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRuntimeAuthAndPersistence(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "spotify_token.json")
	mgr := NewManager(tokenPath)

	if mgr.Status().Authenticated {
		t.Fatalf("expected initial state to be unauthenticated")
	}

	authURL, err := mgr.StartOAuthFlow("my-client-id", "", "http://127.0.0.1:8080/callback")
	if err != nil {
		t.Fatalf("StartOAuthFlow failed: %v", err)
	}
	if !strings.Contains(authURL, "accounts.spotify.com/authorize") ||
		!strings.Contains(authURL, "my-client-id") ||
		!strings.Contains(authURL, "code_challenge_method=S256") ||
		!strings.Contains(authURL, "127.0.0.1") {
		t.Errorf("unexpected PKCE OAuth URL: %s", authURL)
	}

	// Verify state mismatch is rejected when pasting a tampered callback URL.
	if err := mgr.CompleteCallbackURL(context.Background(), "http://127.0.0.1:8080/callback?code=abc&state=wrong"); err == nil {
		t.Errorf("expected error on mismatched OAuth state")
	}

	if err := mgr.InjectToken(context.Background(), "fake-access-token", "fake-refresh-token", 3600); err != nil {
		t.Fatalf("InjectToken failed: %v", err)
	}
	st := mgr.Status()
	if !st.Authenticated || st.Method != "token" {
		t.Fatalf("unexpected auth status after token injection: %+v", st)
	}

	// Reload from disk into a fresh Manager instance.
	reloaded := NewManager(tokenPath)
	rst := reloaded.Status()
	if !rst.Authenticated || rst.Method != "token" {
		t.Fatalf("expected persisted token to reload, got %+v", rst)
	}

	if err := reloaded.Clear(); err != nil {
		t.Fatalf("Clear failed: %v", err)
	}
	if reloaded.Status().Authenticated {
		t.Fatalf("expected unauthenticated after Clear")
	}
}

func TestListUserPlaylistsPrivateAndPublic(t *testing.T) {
	mgr := NewManager("")

	// 1. Unauthenticated returns ErrUserAuthRequired.
	if _, err := mgr.ListUserPlaylists(context.Background()); !errors.Is(err, ErrUserAuthRequired) {
		t.Fatalf("expected ErrUserAuthRequired when unauthenticated, got %v", err)
	}

	// 2. Client Credentials (app-only) also returns ErrUserAuthRequired.
	mgr.method = "client_credentials"
	mgr.httpClient = http.DefaultClient
	mgr.client = spotify.New(http.DefaultClient)
	if _, err := mgr.ListUserPlaylists(context.Background()); !errors.Is(err, ErrUserAuthRequired) {
		t.Fatalf("expected ErrUserAuthRequired for client_credentials, got %v", err)
	}

	// 3. Authenticated user via OAuth PKCE handles BOTH Feb 2026 `items` field and legacy `tracks` field.
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/me/playlists") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total":  2,
			"limit":  50,
			"offset": 0,
			"items": []map[string]any{
				{
					// Spotify Feb 2026+ schema uses "items" instead of "tracks".
					"id":            "priv123",
					"uri":           "spotify:playlist:priv123",
					"name":          "Secret Rooftop Set",
					"public":        false,
					"collaborative": false,
					"owner":         map[string]any{"id": "aviv", "display_name": "Aviv"},
					"items":         map[string]any{"href": "https://api.spotify.com/v1/playlists/priv123/items", "total": 34},
					"images":        []map[string]any{{"url": "https://i.scdn.co/image/priv", "width": 300, "height": 300}},
				},
				{
					// Legacy schema uses "tracks", and omit "uri" to test URI fallback synthesis.
					"id":            "pub456",
					"name":          "Friday Collab Club",
					"public":        true,
					"collaborative": true,
					"owner":         map[string]any{"id": "friends", "display_name": "Crew"},
					"tracks":        map[string]any{"total": 52},
					"images":        []map[string]any{},
				},
			},
		})
	}))
	defer mockAPI.Close()

	mgr.method = "oauth_pkce"
	mgr.httpClient = mockAPI.Client()
	mgr.apiBaseURL = mockAPI.URL
	mgr.client = spotify.New(mockAPI.Client(), spotify.WithBaseURL(mockAPI.URL+"/"))

	list, err := mgr.ListUserPlaylists(context.Background())
	if err != nil {
		t.Fatalf("ListUserPlaylists failed: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 playlists, got %d", len(list))
	}
	if list[0].ID != "priv123" || list[0].Public || list[0].TrackCount != 34 || list[0].Owner != "Aviv" || list[0].ImageURL != "https://i.scdn.co/image/priv" {
		t.Errorf("unexpected Feb 2026 private playlist entry: %+v", list[0])
	}
	if list[1].ID != "pub456" || list[1].URI != "spotify:playlist:pub456" || !list[1].Public || !list[1].Collaborative || list[1].TrackCount != 52 {
		t.Errorf("unexpected legacy collaborative playlist entry: %+v", list[1])
	}
}

func TestFetchPlaylistFeb2026AndLegacy(t *testing.T) {
	// Feb 2026+ schema: GET /playlists/{id} + GET /playlists/{id}/items with `item` wrapper,
	// boolean `track: true` marker, and strict max limit=50.
	mock2026 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/playlists/pl2026":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "pl2026",
				"name": "chill",
				"items": map[string]any{
					"total": 2,
					"items": []map[string]any{
						{
							"track": true,
							"item": map[string]any{
								"id":          "trk1",
								"uri":         "spotify:track:trk1",
								"name":        "Sunset Groove",
								"type":        "track",
								"duration_ms": 210000,
								"album":       map[string]any{"id": "alb1", "uri": "spotify:album:alb1"},
								"artists":     []map[string]any{{"name": "Artist One"}},
							},
						},
					},
				},
			})
		case "/playlists/pl2026/items":
			if gotLimit := r.URL.Query().Get("limit"); gotLimit != "50" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"status": 400, "message": "Invalid limit, max 50"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  2,
				"offset": 1,
				"limit":  50,
				"items": []map[string]any{
					{
						"track": true,
						"item": map[string]any{
							"id":          "trk2",
							"uri":         "spotify:track:trk2",
							"name":        "Night Pulse",
							"type":        "track",
							"duration_ms": 195000,
							"album":       map[string]any{"id": "alb2"},
							"artists":     []map[string]any{{"name": "Artist Two"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock2026.Close()

	mgr := NewManager("")
	mgr.method = "oauth_pkce"
	mgr.httpClient = mock2026.Client()
	mgr.apiBaseURL = mock2026.URL

	name, tracks, err := mgr.FetchPlaylist(context.Background(), "spotify:playlist:pl2026")
	if err != nil {
		t.Fatalf("FetchPlaylist (2026 schema) failed: %v", err)
	}
	if name != "chill" || len(tracks) != 2 {
		t.Fatalf("expected chill with 2 tracks, got %q with %d tracks", name, len(tracks))
	}
	if tracks[0].Title != "Sunset Groove" || tracks[0].AlbumURI != "spotify:album:alb1" || tracks[0].ContextURI != "spotify:playlist:pl2026" {
		t.Errorf("unexpected parsed track[0]: %+v", tracks[0])
	}
	if tracks[1].Title != "Night Pulse" || tracks[1].AlbumURI != "spotify:album:alb2" || tracks[1].ContextURI != "spotify:playlist:pl2026" {
		t.Errorf("unexpected parsed track[1]: %+v", tracks[1])
	}
}

func TestRefreshTokenAndPersistence(t *testing.T) {
	var failRefresh bool
	var refreshCount int

	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Form.Get("grant_type") != "refresh_token" {
				http.Error(w, "unexpected grant_type", http.StatusBadRequest)
				return
			}
			if failRefresh {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "Refresh token revoked",
				})
				return
			}
			refreshCount++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-access-token-" + string(rune('0'+refreshCount)),
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": "rotated-refresh-token",
			})
		case "/v1/me":
			if r.Header.Get("Authorization") == "Bearer expired-access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "dj-aviv", "display_name": "Aviv"})
		case "/v1/me/playlists":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer fresh-access-token-") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"status": 401, "message": "The access token expired"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"items": []map[string]any{
					{"id": "pl1", "name": "Afterparty", "public": false},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockOAuth.Close()

	tokenPath := filepath.Join(t.TempDir(), "spotify_token.json")
	mgr := NewManager(tokenPath)
	mgr.tokenURL = mockOAuth.URL + "/api/token"
	mgr.apiBaseURL = mockOAuth.URL + "/v1"

	// Inject a token with refresh_token + client_id, then force expiry and verify RefreshToken persists.
	if err := mgr.InjectTokenWithClient(context.Background(), "expired-access-token", "initial-refresh-token", "test-client-id", "", 3600); err != nil {
		t.Fatalf("InjectTokenWithClient failed: %v", err)
	}

	// Simulate an API 401 on expired token -> ListUserPlaylists should auto-refresh and retry once.
	playlists, err := mgr.ListUserPlaylists(context.Background())
	if err != nil {
		t.Fatalf("ListUserPlaylists expected auto-refresh recovery, got %v", err)
	}
	if len(playlists) != 1 || playlists[0].Name != "Afterparty" {
		t.Fatalf("unexpected playlists after 401 refresh: %+v", playlists)
	}
	if refreshCount != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCount)
	}

	// Verify rotated refresh token & fresh access token were persisted to disk.
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read persisted token file: %v", err)
	}
	if !strings.Contains(string(raw), "fresh-access-token-1") || !strings.Contains(string(raw), "rotated-refresh-token") {
		t.Fatalf("expected refreshed tokens persisted to disk, got: %s", string(raw))
	}

	// Explicit manual RefreshToken also works and updates expiry.
	mgr.mu.Lock()
	mgr.token.Expiry = time.Now().Add(-time.Minute)
	mgr.mu.Unlock()
	if !mgr.NeedsRefresh() {
		t.Fatalf("expected NeedsRefresh=true when token is expired")
	}
	if err := mgr.RefreshToken(context.Background()); err != nil {
		t.Fatalf("RefreshToken failed: %v", err)
	}
	if st := mgr.Status(); st.TokenExpired || !st.HasRefreshToken || st.AuthError != "" {
		t.Fatalf("unexpected status after RefreshToken: %+v", st)
	}

	// When refresh token is rejected, Status reports TokenExpired + AuthError.
	failRefresh = true
	if err := mgr.RefreshToken(context.Background()); err == nil {
		t.Fatalf("expected RefreshToken to fail when invalid_grant returned")
	}
	st := mgr.Status()
	if !st.TokenExpired || st.AuthError == "" {
		t.Fatalf("expected TokenExpired=true and AuthError set after failed refresh, got %+v", st)
	}
}

func TestDisconnectAndReconnectPersistence(t *testing.T) {
	mockToken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "cc-reconnected-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer mockToken.Close()

	tokenPath := filepath.Join(t.TempDir(), "spotify_token.json")
	mgr := NewManager(tokenPath)
	mgr.tokenURL = mockToken.URL

	if _, err := mgr.StartOAuthFlowWithOptions("my-client-id", "my-client-secret", "https://example.com/callback", "", false); err != nil {
		t.Fatalf("StartOAuthFlowWithOptions failed: %v", err)
	}
	if err := mgr.InjectToken(context.Background(), "active-access-token", "active-refresh-token", 3600); err != nil {
		t.Fatalf("InjectToken failed: %v", err)
	}
	if !mgr.Status().Authenticated {
		t.Fatalf("expected authenticated before disconnect")
	}

	// Disconnect(false) clears active session/tokens but preserves Client ID/Secret/RedirectURL on disk.
	if err := mgr.Disconnect(false); err != nil {
		t.Fatalf("Disconnect(false) failed: %v", err)
	}
	st := mgr.Status()
	if st.Authenticated || st.HasRefreshToken || st.ClientID != "my-client-id" || !st.HasClientCred || st.RedirectURL != "https://example.com/callback" {
		t.Fatalf("unexpected status after Disconnect(false): %+v", st)
	}

	// Reload from disk: still disconnected, yet saved credentials remain ready for 1-click reconnect.
	reloaded := NewManager(tokenPath)
	reloaded.tokenURL = mockToken.URL
	rst := reloaded.Status()
	if rst.Authenticated || rst.ClientID != "my-client-id" || !rst.HasClientCred || rst.RedirectURL != "https://example.com/callback" {
		t.Fatalf("unexpected status after reload from disk: %+v", rst)
	}

	// OAuth reconnect with show_dialog=true reuses saved client ID & redirect URL.
	reconnectURL, err := reloaded.StartOAuthFlowWithOptions("", "", "", "http://192.168.1.50:8080", true)
	if err != nil {
		t.Fatalf("StartOAuthFlowWithOptions reconnect failed: %v", err)
	}
	if !strings.Contains(reconnectURL, "client_id=my-client-id") ||
		!strings.Contains(reconnectURL, "show_dialog=true") ||
		!strings.Contains(reconnectURL, "code_challenge_method=S256") {
		t.Fatalf("unexpected reconnect OAuth URL: %s", reconnectURL)
	}

	// Client Credentials reconnect also reuses saved client ID & secret when omitted.
	if err := reloaded.AuthenticateClientCredentials(context.Background(), "", ""); err != nil {
		t.Fatalf("AuthenticateClientCredentials reconnect failed: %v", err)
	}
	if !reloaded.Status().Authenticated || reloaded.Status().Method != "client_credentials" {
		t.Fatalf("expected authenticated via client_credentials after reconnect, got %+v", reloaded.Status())
	}

	// Disconnect(true) forgets saved credentials and removes the token file from disk.
	if err := reloaded.Disconnect(true); err != nil {
		t.Fatalf("Disconnect(true) failed: %v", err)
	}
	fst := reloaded.Status()
	if fst.Authenticated || fst.ClientID != "" || fst.HasClientCred || fst.RedirectURL != "" {
		t.Fatalf("expected all credentials cleared after Disconnect(true), got %+v", fst)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("expected token file removed after Disconnect(true), stat err=%v", err)
	}
}

func TestHandleCallbackWithCanceledRequestContext(t *testing.T) {
	mockSpotify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "exchanged-access-token",
				"refresh_token": "exchanged-refresh-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case "/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "aviv",
				"display_name": "Aviv",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSpotify.Close()

	mgr := NewManager("")
	mgr.tokenURL = mockSpotify.URL + "/api/token"
	mgr.apiBaseURL = mockSpotify.URL

	authURL, err := mgr.StartOAuthFlow("my-client-id", "", "https://rakdan.swii.sh/callback")
	if err != nil {
		t.Fatalf("StartOAuthFlow failed: %v", err)
	}
	u, err := http.NewRequest(http.MethodGet, authURL, nil)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	state := u.URL.Query().Get("state")

	// Simulate a half-closed QUIC/proxy request whose context is already canceled before HandleCallback runs.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cbReq := httptest.NewRequest(http.MethodGet, "/callback?code=auth-code-123&state="+state, nil).WithContext(canceledCtx)

	if err := mgr.HandleCallback(cbReq); err != nil {
		t.Fatalf("HandleCallback with canceled request context failed: %v", err)
	}
	st := mgr.Status()
	if !st.Authenticated || st.Method != "oauth_pkce" || st.UserDisplay != "Aviv" {
		t.Fatalf("unexpected auth status after HandleCallback: %+v", st)
	}
}
