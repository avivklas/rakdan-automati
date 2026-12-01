package spotifyclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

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
	mgr.client = spotify.New(http.DefaultClient)
	if _, err := mgr.ListUserPlaylists(context.Background()); !errors.Is(err, ErrUserAuthRequired) {
		t.Fatalf("expected ErrUserAuthRequired for client_credentials, got %v", err)
	}

	// 3. Authenticated user via OAuth PKCE returns private + collaborative + public playlists.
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
					"id":            "priv123",
					"uri":           "spotify:playlist:priv123",
					"name":          "Secret Rooftop Set",
					"public":        false,
					"collaborative": false,
					"owner":         map[string]any{"id": "aviv", "display_name": "Aviv"},
					"tracks":        map[string]any{"total": 34},
					"images":        []map[string]any{{"url": "https://i.scdn.co/image/priv", "width": 300, "height": 300}},
				},
				{
					"id":            "pub456",
					"uri":           "spotify:playlist:pub456",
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
	mgr.client = spotify.New(mockAPI.Client(), spotify.WithBaseURL(mockAPI.URL+"/"))

	list, err := mgr.ListUserPlaylists(context.Background())
	if err != nil {
		t.Fatalf("ListUserPlaylists failed: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 playlists, got %d", len(list))
	}
	if list[0].ID != "priv123" || list[0].Public || list[0].TrackCount != 34 || list[0].Owner != "Aviv" || list[0].ImageURL != "https://i.scdn.co/image/priv" {
		t.Errorf("unexpected private playlist entry: %+v", list[0])
	}
	if list[1].ID != "pub456" || !list[1].Public || !list[1].Collaborative || list[1].TrackCount != 52 {
		t.Errorf("unexpected collaborative playlist entry: %+v", list[1])
	}
}
