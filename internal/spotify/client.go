package spotifyclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	spotify "github.com/zmb3/spotify/v2"
	spotifyauth "github.com/zmb3/spotify/v2/auth"
	"golang.org/x/oauth2"

	"rakdan-automati/internal/dj"
)

var defaultScopes = []string{
	spotifyauth.ScopePlaylistReadPrivate,
	spotifyauth.ScopePlaylistReadCollaborative,
	spotifyauth.ScopeUserReadPlaybackState,
	spotifyauth.ScopeUserModifyPlaybackState,
	spotifyauth.ScopeUserReadCurrentlyPlaying,
}

type persistedState struct {
	ClientID     string        `json:"client_id,omitempty"`
	ClientSecret string        `json:"client_secret,omitempty"`
	RedirectURL  string        `json:"redirect_url,omitempty"`
	Method       string        `json:"method,omitempty"`
	UserDisplay  string        `json:"user_display,omitempty"`
	Token        *oauth2.Token `json:"token,omitempty"`
}

// Manager manages runtime Spotify authentication (OAuth2 flow or direct token injection),
// optional local JSON token persistence, and playlist loading via zmb3/spotify/v2.
type Manager struct {
	mu           sync.RWMutex
	tokenFile    string
	clientID     string
	clientSecret string
	redirectURL  string
	oauthState   string
	method       string
	userDisplay  string
	auth         *spotifyauth.Authenticator
	token        *oauth2.Token
	client       *spotify.Client
}

// NewManager creates a runtime Spotify credential manager. If tokenFile exists on disk,
// previously persisted credentials/tokens are restored automatically.
func NewManager(tokenFile string) *Manager {
	m := &Manager{tokenFile: tokenFile}
	if tokenFile != "" {
		_ = m.loadFromDisk()
	}
	return m
}

// Status returns a sanitized snapshot of current Spotify authentication state.
func (m *Manager) Status() dj.AuthStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	st := dj.AuthStatus{
		Authenticated: m.client != nil && m.token != nil && m.token.AccessToken != "",
		Method:        m.method,
		UserDisplay:   m.userDisplay,
		HasClientCred: m.clientID != "" && m.clientSecret != "",
	}
	if m.token != nil && !m.token.Expiry.IsZero() {
		st.TokenExpiry = m.token.Expiry.Format(time.RFC3339)
	}
	return st
}

// StartOAuthFlow configures runtime Client ID/Secret + redirect URL and returns the
// Spotify authorization URL for the browser to navigate to.
func (m *Manager) StartOAuthFlow(clientID, clientSecret, redirectURL string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	redirectURL = strings.TrimSpace(redirectURL)
	if clientID == "" || clientSecret == "" {
		return "", errors.New("client_id and client_secret are required")
	}
	if redirectURL == "" {
		return "", errors.New("redirect_url is required")
	}

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	state := hex.EncodeToString(stateBytes)

	auth := spotifyauth.New(
		spotifyauth.WithClientID(clientID),
		spotifyauth.WithClientSecret(clientSecret),
		spotifyauth.WithRedirectURL(redirectURL),
		spotifyauth.WithScopes(defaultScopes...),
	)

	m.mu.Lock()
	m.clientID = clientID
	m.clientSecret = clientSecret
	m.redirectURL = redirectURL
	m.oauthState = state
	m.auth = auth
	_ = m.persistLocked()
	m.mu.Unlock()

	return auth.AuthURL(state), nil
}

// HandleCallback completes the Spotify OAuth2 redirect callback and initializes the API client.
func (m *Manager) HandleCallback(r *http.Request) error {
	m.mu.Lock()
	auth := m.auth
	expectedState := m.oauthState
	m.mu.Unlock()

	if auth == nil || expectedState == "" {
		return errors.New("no OAuth flow in progress; submit Client ID & Secret first")
	}

	tok, err := auth.Token(r.Context(), expectedState, r)
	if err != nil {
		return fmt.Errorf("spotify oauth token exchange: %w", err)
	}

	httpClient := auth.Client(context.Background(), tok)
	client := spotify.New(httpClient, spotify.WithRetry(true))

	display := ""
	if user, err := client.CurrentUser(r.Context()); err == nil && user != nil {
		if user.DisplayName != "" {
			display = user.DisplayName
		} else {
			display = user.ID
		}
	}

	m.mu.Lock()
	m.token = tok
	m.client = client
	m.method = "oauth"
	m.userDisplay = display
	m.oauthState = ""
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

// InjectToken directly configures an OAuth access token (and optional refresh token) at runtime.
func (m *Manager) InjectToken(ctx context.Context, accessToken, refreshToken string, expiresInSec int) error {
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	if accessToken == "" {
		return errors.New("access_token is required")
	}

	tok := &oauth2.Token{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
	}
	if expiresInSec > 0 {
		tok.Expiry = time.Now().Add(time.Duration(expiresInSec) * time.Second)
	}

	m.mu.Lock()
	var httpClient *http.Client
	if m.auth != nil {
		httpClient = m.auth.Client(context.Background(), tok)
	} else {
		httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(tok))
	}
	client := spotify.New(httpClient, spotify.WithRetry(true))
	m.mu.Unlock()

	display := "Direct Token"
	if user, err := client.CurrentUser(ctx); err == nil && user != nil {
		if user.DisplayName != "" {
			display = user.DisplayName
		} else if user.ID != "" {
			display = user.ID
		}
	}

	m.mu.Lock()
	m.token = tok
	m.client = client
	m.method = "token"
	m.userDisplay = display
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

// Clear removes stored Spotify tokens from memory (and persistence file if present).
func (m *Manager) Clear() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.token = nil
	m.client = nil
	m.method = ""
	m.userDisplay = ""
	m.oauthState = ""
	if m.tokenFile != "" {
		_ = os.Remove(m.tokenFile)
	}
	return nil
}

// FetchPlaylist loads a Spotify playlist by URI, web URL, or raw playlist ID using zmb3/spotify/v2.
func (m *Manager) FetchPlaylist(ctx context.Context, playlistRef string) (string, []dj.PlaylistTrack, error) {
	m.mu.RLock()
	client := m.client
	m.mu.RUnlock()

	if client == nil {
		return "", nil, errors.New("spotify is not authenticated; configure credentials in Setup panel")
	}

	playlistID, err := ParsePlaylistID(playlistRef)
	if err != nil {
		return "", nil, err
	}

	pl, err := client.GetPlaylist(ctx, playlistID)
	if err != nil {
		return "", nil, fmt.Errorf("fetch spotify playlist %q: %w", playlistID, err)
	}

	tracks := make([]dj.PlaylistTrack, 0, pl.Tracks.Total)
	const pageLimit = 100
	for offset := 0; ; offset += pageLimit {
		page, err := client.GetPlaylistItems(
			ctx,
			playlistID,
			spotify.Limit(pageLimit),
			spotify.Offset(offset),
		)
		if err != nil {
			return "", nil, fmt.Errorf("fetch playlist items offset=%d: %w", offset, err)
		}
		for _, item := range page.Items {
			if item.Track.Track == nil {
				continue
			}
			ft := item.Track.Track
			artists := make([]string, 0, len(ft.Artists))
			for _, a := range ft.Artists {
				artists = append(artists, a.Name)
			}
			artistStr := strings.Join(artists, ", ")
			if artistStr == "" {
				artistStr = "Unknown Artist"
			}
			tracks = append(tracks, dj.PlaylistTrack{
				ID:       string(ft.ID),
				URI:      string(ft.URI),
				Title:    ft.Name,
				Artist:   artistStr,
				Duration: time.Duration(ft.Duration) * time.Millisecond,
			})
		}
		if len(page.Items) < pageLimit || offset+len(page.Items) >= int(page.Total) {
			break
		}
	}

	if len(tracks) == 0 {
		return pl.Name, nil, errors.New("spotify playlist contains no playable tracks")
	}
	return pl.Name, tracks, nil
}

// ParsePlaylistID extracts a Spotify playlist ID from a URI, open.spotify.com URL, or raw ID.
func ParsePlaylistID(input string) (spotify.ID, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return "", errors.New("playlist URI is empty")
	}

	// spotify:playlist:<id> or spotify:user:<user>:playlist:<id>
	if strings.HasPrefix(raw, "spotify:") {
		parts := strings.Split(raw, ":")
		for i := 0; i < len(parts)-1; i++ {
			if parts[i] == "playlist" && parts[i+1] != "" {
				return spotify.ID(parts[i+1]), nil
			}
		}
		return "", fmt.Errorf("invalid spotify playlist URI %q", raw)
	}

	// https://open.spotify.com/playlist/<id>?si=...
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("parse playlist URL: %w", err)
		}
		segments := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i := 0; i < len(segments)-1; i++ {
			if segments[i] == "playlist" && segments[i+1] != "" {
				return spotify.ID(segments[i+1]), nil
			}
		}
		return "", fmt.Errorf("playlist ID not found in URL %q", raw)
	}

	// Raw Spotify ID
	if strings.ContainsAny(raw, " /?") {
		return "", fmt.Errorf("invalid spotify playlist identifier %q", raw)
	}
	return spotify.ID(raw), nil
}

func (m *Manager) persistLocked() error {
	if m.tokenFile == "" {
		return nil
	}
	st := persistedState{
		ClientID:     m.clientID,
		ClientSecret: m.clientSecret,
		RedirectURL:  m.redirectURL,
		Method:       m.method,
		UserDisplay:  m.userDisplay,
		Token:        m.token,
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(m.tokenFile); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	return os.WriteFile(m.tokenFile, data, 0o600)
}

func (m *Manager) loadFromDisk() error {
	data, err := os.ReadFile(m.tokenFile)
	if err != nil {
		return err
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	m.clientID = st.ClientID
	m.clientSecret = st.ClientSecret
	m.redirectURL = st.RedirectURL
	m.method = st.Method
	m.userDisplay = st.UserDisplay
	m.token = st.Token

	if m.clientID != "" && m.clientSecret != "" && m.redirectURL != "" {
		m.auth = spotifyauth.New(
			spotifyauth.WithClientID(m.clientID),
			spotifyauth.WithClientSecret(m.clientSecret),
			spotifyauth.WithRedirectURL(m.redirectURL),
			spotifyauth.WithScopes(defaultScopes...),
		)
	}
	if m.token != nil && m.token.AccessToken != "" {
		var httpClient *http.Client
		if m.auth != nil {
			httpClient = m.auth.Client(context.Background(), m.token)
		} else {
			httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(m.token))
		}
		m.client = spotify.New(httpClient, spotify.WithRetry(true))
	}
	return nil
}
