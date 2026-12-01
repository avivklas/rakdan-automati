package spotifyclient

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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
	"golang.org/x/oauth2/clientcredentials"

	"rakdan-automati/internal/dj"
)

// DefaultHTTPSCallbackURL is the static GitHub Pages HTTPS OAuth callback relay that
// receives Spotify's authorization code over trusted HTTPS and forwards it back to the
// user's local Raspberry Pi instance automatically.
const DefaultHTTPSCallbackURL = "https://avivklas.github.io/rakdan-automati/callback.html"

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

// Manager manages runtime Spotify authentication supporting:
//   - Client Credentials (Client ID + Secret, zero callback/redirect URI needed; public playlists)
//   - OAuth2 Authorization Code with PKCE S256 (works with http://127.0.0.1:<port>/callback + paste-back or HTTPS; optional Client Secret)
//   - Direct OAuth Access / Refresh Token injection
//
// Tokens are kept in memory and optionally persisted to a local JSON file (0600).
type Manager struct {
	mu           sync.RWMutex
	tokenFile    string
	clientID     string
	clientSecret string
	redirectURL  string
	oauthState   string
	pkceVerifier string
	method       string
	userDisplay  string
	auth         *spotifyauth.Authenticator
	oauthCfg     *oauth2.Config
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

	authOK := m.client != nil && (m.method == "client_credentials" || (m.token != nil && m.token.AccessToken != ""))
	canList := authOK && m.method != "client_credentials"
	st := dj.AuthStatus{
		Authenticated:  authOK,
		CanListLibrary: canList,
		Method:         m.method,
		UserDisplay:    m.userDisplay,
		ClientID:       m.clientID,
		HasClientCred:  m.clientID != "" && m.clientSecret != "",
	}
	if m.token != nil && !m.token.Expiry.IsZero() {
		st.TokenExpiry = m.token.Expiry.Format(time.RFC3339)
	}
	return st
}

// AuthenticateClientCredentials authenticates using Spotify's 2-legged OAuth2 Client
// Credentials flow (no redirect URI, no browser login, no HTTPS required). Ideal for
// headless Raspberry Pi setups loading public/shareable playlists.
func (m *Manager) AuthenticateClientCredentials(ctx context.Context, clientID, clientSecret string) error {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return errors.New("client_id and client_secret are required")
	}

	cfg := &clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     spotifyauth.TokenURL,
	}

	tok, err := cfg.Token(ctx)
	if err != nil {
		return fmt.Errorf("spotify client credentials auth failed: %w", err)
	}

	httpClient := cfg.Client(context.Background())
	client := spotify.New(httpClient, spotify.WithRetry(true))

	m.mu.Lock()
	m.clientID = clientID
	m.clientSecret = clientSecret
	m.token = tok
	m.client = client
	m.method = "client_credentials"
	m.userDisplay = "App Key (Public Only)"
	m.oauthState = ""
	m.pkceVerifier = ""
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

// StartOAuthFlow configures runtime OAuth2 Authorization Code + PKCE (S256) flow without
// a separate relay return origin.
func (m *Manager) StartOAuthFlow(clientID, clientSecret, redirectURL string) (string, error) {
	return m.StartOAuthFlowWithReturn(clientID, clientSecret, redirectURL, "")
}

// StartOAuthFlowWithReturn configures runtime OAuth2 Authorization Code + PKCE (S256) flow
// and returns the Spotify authorization URL. ClientSecret is optional when using PKCE.
// If clientID or clientSecret are omitted, previously stored credentials are reused.
// When returnOrigin (e.g. "http://192.168.1.50:8080") is provided, it is encoded into the
// signed CSRF state parameter so the static HTTPS relay (DefaultHTTPSCallbackURL) can
// automatically redirect back to the user's Raspberry Pi /callback endpoint.
func (m *Manager) StartOAuthFlowWithReturn(clientID, clientSecret, redirectURL, returnOrigin string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	redirectURL = strings.TrimSpace(redirectURL)
	returnOrigin = strings.TrimSpace(returnOrigin)

	m.mu.RLock()
	if clientID == "" {
		clientID = m.clientID
	}
	if clientSecret == "" && clientID == m.clientID {
		clientSecret = m.clientSecret
	}
	m.mu.RUnlock()

	if clientID == "" {
		return "", errors.New("client_id is required")
	}
	if redirectURL == "" {
		redirectURL = DefaultHTTPSCallbackURL
	}

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	state := hex.EncodeToString(stateBytes)
	if normalizedOrigin := sanitizeOrigin(returnOrigin); normalizedOrigin != "" {
		state = state + "." + base64.RawURLEncoding.EncodeToString([]byte(normalizedOrigin))
	}
	verifier := oauth2.GenerateVerifier()

	oauthCfg := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		Scopes:       defaultScopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:  spotifyauth.AuthURL,
			TokenURL: spotifyauth.TokenURL,
		},
	}

	opts := []spotifyauth.AuthenticatorOption{
		spotifyauth.WithClientID(clientID),
		spotifyauth.WithRedirectURL(redirectURL),
		spotifyauth.WithScopes(defaultScopes...),
	}
	if clientSecret != "" {
		opts = append(opts, spotifyauth.WithClientSecret(clientSecret))
	}
	auth := spotifyauth.New(opts...)

	m.mu.Lock()
	m.clientID = clientID
	m.clientSecret = clientSecret
	m.redirectURL = redirectURL
	m.oauthState = state
	m.pkceVerifier = verifier
	m.oauthCfg = oauthCfg
	m.auth = auth
	_ = m.persistLocked()
	m.mu.Unlock()

	authURL := oauthCfg.AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
	)
	return authURL, nil
}

func sanitizeOrigin(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// HandleCallback completes the Spotify OAuth2 redirect callback when the browser reaches /callback directly.
func (m *Manager) HandleCallback(r *http.Request) error {
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		return fmt.Errorf("spotify authorization denied: %s", errParam)
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	return m.exchangeAuthorizationCode(r.Context(), code, state, true)
}

// CompleteCallbackURL completes an in-progress OAuth2 PKCE flow when the user copies
// the redirected http://127.0.0.1:<port>/callback?code=...&state=... URL from their
// browser address bar (or pastes the raw authorization code) into the Web Remote UI.
func (m *Manager) CompleteCallbackURL(ctx context.Context, pasted string) error {
	raw := strings.TrimSpace(pasted)
	if raw == "" {
		return errors.New("callback URL or authorization code is required")
	}

	var code, state string
	var requireState bool

	if strings.Contains(raw, "://") || strings.Contains(raw, "code=") {
		toParse := raw
		if !strings.Contains(toParse, "://") {
			toParse = "http://127.0.0.1/callback?" + strings.TrimPrefix(toParse, "?")
		}
		u, err := url.Parse(toParse)
		if err != nil {
			return fmt.Errorf("parse callback URL: %w", err)
		}
		q := u.Query()
		if errParam := q.Get("error"); errParam != "" {
			return fmt.Errorf("spotify authorization denied: %s", errParam)
		}
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		requireState = state != ""
	} else {
		code = raw
		requireState = false
	}

	if code == "" {
		return errors.New("could not find 'code' parameter in pasted callback URL")
	}
	return m.exchangeAuthorizationCode(ctx, code, state, requireState)
}

func (m *Manager) exchangeAuthorizationCode(ctx context.Context, code, state string, checkState bool) error {
	m.mu.RLock()
	oauthCfg := m.oauthCfg
	expectedState := m.oauthState
	verifier := m.pkceVerifier
	m.mu.RUnlock()

	if oauthCfg == nil || expectedState == "" {
		return errors.New("no OAuth flow in progress; click 'Open Spotify Login' first")
	}
	if code == "" {
		return errors.New("missing authorization code")
	}
	if checkState && state != expectedState {
		return errors.New("OAuth state mismatch; please restart the Spotify login flow")
	}

	var exchangeOpts []oauth2.AuthCodeOption
	if verifier != "" {
		exchangeOpts = append(exchangeOpts, oauth2.VerifierOption(verifier))
	}

	tok, err := oauthCfg.Exchange(ctx, code, exchangeOpts...)
	if err != nil {
		return fmt.Errorf("spotify oauth token exchange: %w", err)
	}

	httpClient := oauthCfg.Client(context.Background(), tok)
	client := spotify.New(httpClient, spotify.WithRetry(true))

	display := "Spotify Account"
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
	m.method = "oauth_pkce"
	m.userDisplay = display
	m.oauthState = ""
	m.pkceVerifier = ""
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
	if m.oauthCfg != nil && refreshToken != "" {
		httpClient = m.oauthCfg.Client(context.Background(), tok)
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
	m.pkceVerifier = ""
	if m.tokenFile != "" {
		_ = os.Remove(m.tokenFile)
	}
	return nil
}

// ErrUserAuthRequired indicates the active Spotify credential does not represent
// a logged-in Spotify user (e.g., unauthenticated or Client Credentials app-only auth).
var ErrUserAuthRequired = errors.New("browsing your Spotify library requires Full Account (OAuth PKCE) or a user access token")

// ListUserPlaylists fetches the signed-in user's owned and followed playlists
// (including private and collaborative playlists) using zmb3/spotify/v2.
func (m *Manager) ListUserPlaylists(ctx context.Context) ([]dj.PlaylistSummary, error) {
	m.mu.RLock()
	client := m.client
	method := m.method
	m.mu.RUnlock()

	if client == nil || method == "client_credentials" {
		return nil, ErrUserAuthRequired
	}

	const (
		pageLimit   = 50
		maxReturned = 200
	)
	playlists := make([]dj.PlaylistSummary, 0, pageLimit)
	for offset := 0; len(playlists) < maxReturned; offset += pageLimit {
		page, err := client.CurrentUsersPlaylists(
			ctx,
			spotify.Limit(pageLimit),
			spotify.Offset(offset),
		)
		if err != nil {
			return nil, fmt.Errorf("list spotify playlists offset=%d: %w", offset, err)
		}
		for _, pl := range page.Playlists {
			owner := pl.Owner.DisplayName
			if owner == "" {
				owner = pl.Owner.ID
			}
			imageURL := ""
			if len(pl.Images) > 0 {
				imageURL = pl.Images[0].URL
				for _, img := range pl.Images {
					if img.Width >= 64 && img.Width <= 320 {
						imageURL = img.URL
						break
					}
				}
			}
			playlists = append(playlists, dj.PlaylistSummary{
				ID:            string(pl.ID),
				URI:           string(pl.URI),
				Name:          pl.Name,
				Owner:         owner,
				TrackCount:    int(pl.Tracks.Total),
				ImageURL:      imageURL,
				Public:        pl.IsPublic,
				Collaborative: pl.Collaborative,
			})
		}
		if len(page.Playlists) < pageLimit || offset+len(page.Playlists) >= int(page.Total) {
			break
		}
	}
	return playlists, nil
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

	if m.clientID != "" && m.redirectURL != "" {
		m.oauthCfg = &oauth2.Config{
			ClientID:     m.clientID,
			ClientSecret: m.clientSecret,
			RedirectURL:  m.redirectURL,
			Scopes:       defaultScopes,
			Endpoint: oauth2.Endpoint{
				AuthURL:  spotifyauth.AuthURL,
				TokenURL: spotifyauth.TokenURL,
			},
		}
		opts := []spotifyauth.AuthenticatorOption{
			spotifyauth.WithClientID(m.clientID),
			spotifyauth.WithRedirectURL(m.redirectURL),
			spotifyauth.WithScopes(defaultScopes...),
		}
		if m.clientSecret != "" {
			opts = append(opts, spotifyauth.WithClientSecret(m.clientSecret))
		}
		m.auth = spotifyauth.New(opts...)
	}

	if m.method == "client_credentials" && m.clientID != "" && m.clientSecret != "" {
		cfg := &clientcredentials.Config{
			ClientID:     m.clientID,
			ClientSecret: m.clientSecret,
			TokenURL:     spotifyauth.TokenURL,
		}
		m.client = spotify.New(cfg.Client(context.Background()), spotify.WithRetry(true))
		return nil
	}

	if m.token != nil && m.token.AccessToken != "" {
		var httpClient *http.Client
		if m.oauthCfg != nil && m.token.RefreshToken != "" {
			httpClient = m.oauthCfg.Client(context.Background(), m.token)
		} else {
			httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(m.token))
		}
		m.client = spotify.New(httpClient, spotify.WithRetry(true))
	}
	return nil
}
