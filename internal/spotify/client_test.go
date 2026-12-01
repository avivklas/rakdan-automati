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

	authURL, err := mgr.StartOAuthFlow("my-client-id", "my-client-secret", "http://raspberrypi.local:8080/callback")
	if err != nil {
		t.Fatalf("StartOAuthFlow failed: %v", err)
	}
	if !strings.Contains(authURL, "accounts.spotify.com/authorize") || !strings.Contains(authURL, "my-client-id") {
		t.Errorf("unexpected OAuth URL: %s", authURL)
	}

	if err := mgr.InjectToken(context.Background(), "fake-access-token", "fake-refresh-token", 3600); err != nil {
		t.Fatalf("InjectToken failed: %v", err)
	}
	st := mgr.Status()
	if !st.Authenticated || st.Method != "token" || !st.HasClientCred {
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
