package spotifyclient

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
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
