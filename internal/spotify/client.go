package spotifyclient

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	spotifyauth.ScopeUserReadPrivate,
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
	httpClient   *http.Client
	apiBaseURL   string
	tokenURL     string
	client       *spotify.Client
	tokenExpired bool
	authError    string
}

type persistingTokenSource struct {
	mgr  *Manager
	base oauth2.TokenSource
}

func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	tok, err := p.base.Token()
	if err != nil {
		p.mgr.markAuthError(err.Error(), true)
		return nil, err
	}
	p.mgr.recordRefreshedToken(tok)
	return tok, nil
}

func (m *Manager) effectiveTokenURLLocked() string {
	if m.tokenURL == "" {
		return spotifyauth.TokenURL
	}
	return m.tokenURL
}

func (m *Manager) effectiveTokenURL() string {
	m.mu.RLock()
	u := m.effectiveTokenURLLocked()
	m.mu.RUnlock()
	return u
}

func (m *Manager) buildOAuthConfigLocked(clientID, clientSecret, redirectURL string) *oauth2.Config {
	return m.buildOAuthConfigWithTokenURL(clientID, clientSecret, redirectURL, m.effectiveTokenURLLocked())
}

func (m *Manager) buildOAuthConfig(clientID, clientSecret, redirectURL string) *oauth2.Config {
	return m.buildOAuthConfigWithTokenURL(clientID, clientSecret, redirectURL, m.effectiveTokenURL())
}

func (m *Manager) buildOAuthConfigWithTokenURL(clientID, clientSecret, redirectURL, tokenURL string) *oauth2.Config {
	if redirectURL == "" {
		redirectURL = DefaultHTTPSCallbackURL
	}
	endpoint := oauth2.Endpoint{
		AuthURL:  spotifyauth.AuthURL,
		TokenURL: tokenURL,
	}
	if clientSecret == "" {
		// Public PKCE clients authenticate in the form body instead of empty Basic Auth headers.
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		Scopes:       defaultScopes,
		Endpoint:     endpoint,
	}
}

func (m *Manager) newSpotifyClient(httpClient *http.Client) *spotify.Client {
	opts := []spotify.ClientOption{spotify.WithRetry(true)}
	if base := m.baseURL(); base != "" && base != "https://api.spotify.com/v1" {
		opts = append(opts, spotify.WithBaseURL(base+"/"))
	}
	return spotify.New(httpClient, opts...)
}

func (m *Manager) newOAuthHTTPClient(cfg *oauth2.Config, tok *oauth2.Token) *http.Client {
	src := &persistingTokenSource{
		mgr:  m,
		base: cfg.TokenSource(context.Background(), tok),
	}
	return oauth2.NewClient(context.Background(), src)
}

func (m *Manager) recordRefreshedToken(tok *oauth2.Token) {
	if tok == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	changed := m.token == nil ||
		m.token.AccessToken != tok.AccessToken ||
		(tok.RefreshToken != "" && m.token.RefreshToken != tok.RefreshToken) ||
		!m.token.Expiry.Equal(tok.Expiry)

	m.tokenExpired = false
	m.authError = ""
	if changed {
		cp := *tok
		if cp.RefreshToken == "" && m.token != nil && m.token.RefreshToken != "" {
			cp.RefreshToken = m.token.RefreshToken
		}
		m.token = &cp
		_ = m.persistLocked()
	}
}

func (m *Manager) markAuthError(msg string, expired bool) {
	m.mu.Lock()
	if expired {
		m.tokenExpired = true
	}
	if msg != "" {
		m.authError = msg
	}
	m.mu.Unlock()
}

func (m *Manager) clearAuthError() {
	m.mu.RLock()
	hasErr := m.tokenExpired || m.authError != ""
	m.mu.RUnlock()
	if !hasErr {
		return
	}
	m.mu.Lock()
	m.tokenExpired = false
	m.authError = ""
	m.mu.Unlock()
}

// NewManager creates a runtime Spotify credential manager. If tokenFile exists on disk,
// previously persisted credentials/tokens are restored automatically.
func NewManager(tokenFile string) *Manager {
	m := &Manager{
		tokenFile:  tokenFile,
		apiBaseURL: "https://api.spotify.com/v1",
	}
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
	hasRefresh := m.token != nil && strings.TrimSpace(m.token.RefreshToken) != ""
	expired := m.tokenExpired
	if !expired && authOK && m.token != nil && !m.token.Expiry.IsZero() && time.Now().After(m.token.Expiry) {
		if m.method != "client_credentials" && (!hasRefresh || m.clientID == "") {
			expired = true
		}
	}

	st := dj.AuthStatus{
		Authenticated:   authOK,
		CanListLibrary:  canList,
		Method:          m.method,
		UserDisplay:     m.userDisplay,
		ClientID:        m.clientID,
		RedirectURL:     m.redirectURL,
		HasClientCred:   m.clientID != "" && m.clientSecret != "",
		HasRefreshToken: hasRefresh,
		TokenExpired:    expired,
		AuthError:       m.authError,
	}
	if m.token != nil && !m.token.Expiry.IsZero() {
		st.TokenExpiry = m.token.Expiry.Format(time.RFC3339)
	}
	return st
}

// AuthenticateClientCredentials authenticates using Spotify's 2-legged OAuth2 Client
// Credentials flow (no redirect URI, no browser login, no HTTPS required). Ideal for
// headless Raspberry Pi setups loading public/shareable playlists.
// If clientID or clientSecret are omitted, previously stored credentials are reused.
func (m *Manager) AuthenticateClientCredentials(ctx context.Context, clientID, clientSecret string) error {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)

	m.mu.RLock()
	if clientID == "" {
		clientID = m.clientID
	}
	if clientSecret == "" && clientID == m.clientID {
		clientSecret = m.clientSecret
	}
	m.mu.RUnlock()

	if clientID == "" || clientSecret == "" {
		return errors.New("client_id and client_secret are required")
	}

	cfg := &clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     m.effectiveTokenURL(),
	}

	tok, err := cfg.Token(ctx)
	if err != nil {
		return fmt.Errorf("spotify client credentials auth failed: %w", err)
	}

	src := &persistingTokenSource{mgr: m, base: cfg.TokenSource(context.Background())}
	httpClient := oauth2.NewClient(context.Background(), src)
	client := m.newSpotifyClient(httpClient)

	m.mu.Lock()
	m.clientID = clientID
	m.clientSecret = clientSecret
	m.token = tok
	m.httpClient = httpClient
	m.client = client
	m.method = "client_credentials"
	m.userDisplay = "App Key (Public Only)"
	m.oauthState = ""
	m.pkceVerifier = ""
	m.tokenExpired = false
	m.authError = ""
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
	return m.StartOAuthFlowWithOptions(clientID, clientSecret, redirectURL, returnOrigin, false)
}

// StartOAuthFlowWithOptions starts an OAuth2 PKCE flow with optional show_dialog=true
// so users can force Spotify to display the approval / account-switch dialog on reconnect.
func (m *Manager) StartOAuthFlowWithOptions(clientID, clientSecret, redirectURL, returnOrigin string, showDialog bool) (string, error) {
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
	if redirectURL == "" {
		redirectURL = m.redirectURL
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

	oauthCfg := m.buildOAuthConfig(clientID, clientSecret, redirectURL)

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

	authURLOpts := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(verifier),
	}
	if showDialog {
		authURLOpts = append(authURLOpts, oauth2.SetAuthURLParam("show_dialog", "true"))
	}
	authURL := oauthCfg.AuthCodeURL(state, authURLOpts...)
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	return m.exchangeAuthorizationCode(ctx, code, state, true)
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

	httpClient := m.newOAuthHTTPClient(oauthCfg, tok)
	client := m.newSpotifyClient(httpClient)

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
	m.httpClient = httpClient
	m.client = client
	m.method = "oauth_pkce"
	m.userDisplay = display
	m.oauthState = ""
	m.pkceVerifier = ""
	m.tokenExpired = false
	m.authError = ""
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

// InjectToken directly configures an OAuth access token (and optional refresh token) at runtime.
func (m *Manager) InjectToken(ctx context.Context, accessToken, refreshToken string, expiresInSec int) error {
	return m.InjectTokenWithClient(ctx, accessToken, refreshToken, "", "", expiresInSec)
}

// InjectTokenWithClient configures an OAuth access token (and optional refresh token + client ID/secret)
// at runtime so injected tokens with a refresh token can automatically refresh on expiry.
func (m *Manager) InjectTokenWithClient(ctx context.Context, accessToken, refreshToken, clientID, clientSecret string, expiresInSec int) error {
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if accessToken == "" && refreshToken == "" {
		return errors.New("access_token is required")
	}

	m.mu.Lock()
	if clientID != "" {
		m.clientID = clientID
	}
	if clientSecret != "" {
		m.clientSecret = clientSecret
	}
	effClientID := m.clientID
	effClientSecret := m.clientSecret
	effRedirect := m.redirectURL
	if m.oauthCfg == nil && effClientID != "" {
		m.oauthCfg = m.buildOAuthConfigLocked(effClientID, effClientSecret, effRedirect)
	}
	oauthCfg := m.oauthCfg
	m.mu.Unlock()

	if accessToken == "" {
		if refreshToken == "" || oauthCfg == nil {
			return errors.New("access_token is required (or provide refresh_token together with client_id)")
		}
		m.mu.Lock()
		m.token = &oauth2.Token{RefreshToken: refreshToken, TokenType: "Bearer"}
		m.method = "token"
		m.mu.Unlock()
		return m.RefreshToken(ctx)
	}

	tok := &oauth2.Token{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
	}
	if expiresInSec > 0 {
		tok.Expiry = time.Now().Add(time.Duration(expiresInSec) * time.Second)
	} else if refreshToken != "" {
		// Default to 55 minutes when unknown so golang.org/x/oauth2 will auto-refresh
		// instead of treating zero Expiry as never-expiring.
		tok.Expiry = time.Now().Add(55 * time.Minute)
	}

	var httpClient *http.Client
	if oauthCfg != nil && refreshToken != "" {
		httpClient = m.newOAuthHTTPClient(oauthCfg, tok)
	} else {
		httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(tok))
	}
	client := m.newSpotifyClient(httpClient)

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
	m.httpClient = httpClient
	m.client = client
	m.method = "token"
	m.userDisplay = display
	m.tokenExpired = false
	m.authError = ""
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

func (m *Manager) canRefresh() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.method == "client_credentials" {
		return m.clientID != "" && m.clientSecret != ""
	}
	return m.token != nil && strings.TrimSpace(m.token.RefreshToken) != "" && m.clientID != ""
}

// NeedsRefresh reports whether the active Spotify token is expired (or within 60s of expiry)
// and has stored credentials capable of refreshing it.
func (m *Manager) NeedsRefresh() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.token == nil {
		return false
	}
	if !m.tokenExpired && (m.token.Expiry.IsZero() || time.Now().Before(m.token.Expiry.Add(-60*time.Second))) {
		return false
	}
	if m.method == "client_credentials" {
		return m.clientID != "" && m.clientSecret != ""
	}
	return strings.TrimSpace(m.token.RefreshToken) != "" && m.clientID != ""
}

// RefreshToken forces a refresh of the current Spotify access token using the stored
// refresh token (or client credentials), persisting the updated token to disk.
func (m *Manager) RefreshToken(ctx context.Context) error {
	m.mu.RLock()
	method := m.method
	clientID := m.clientID
	clientSecret := m.clientSecret
	redirectURL := m.redirectURL
	oauthCfg := m.oauthCfg
	tok := m.token
	userDisplay := m.userDisplay
	tokenURL := m.effectiveTokenURLLocked()
	m.mu.RUnlock()

	if method == "" && tok == nil {
		return errors.New("spotify is not authenticated; connect an account first")
	}

	if method == "client_credentials" {
		if clientID == "" || clientSecret == "" {
			err := errors.New("client_id and client_secret are required to refresh client credentials")
			m.markAuthError(err.Error(), true)
			return err
		}
		cfg := &clientcredentials.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			TokenURL:     tokenURL,
		}
		newTok, err := cfg.Token(ctx)
		if err != nil {
			m.markAuthError(err.Error(), true)
			return fmt.Errorf("refresh spotify client credentials token: %w", err)
		}
		src := &persistingTokenSource{mgr: m, base: cfg.TokenSource(context.Background())}
		httpClient := oauth2.NewClient(context.Background(), src)
		client := m.newSpotifyClient(httpClient)

		m.mu.Lock()
		m.token = newTok
		m.httpClient = httpClient
		m.client = client
		m.tokenExpired = false
		m.authError = ""
		_ = m.persistLocked()
		m.mu.Unlock()
		return nil
	}

	refreshTok := ""
	if tok != nil {
		refreshTok = strings.TrimSpace(tok.RefreshToken)
	}
	if refreshTok == "" {
		err := errors.New("no refresh token stored; re-authorize with Full Account (OAuth PKCE) or inject a fresh token")
		m.markAuthError(err.Error(), true)
		return err
	}

	if oauthCfg == nil {
		if clientID == "" {
			err := errors.New("cannot refresh token without Spotify Client ID; re-authorize via Full Account (OAuth PKCE)")
			m.markAuthError(err.Error(), true)
			return err
		}
		oauthCfg = m.buildOAuthConfig(clientID, clientSecret, redirectURL)
	}

	// Pass an already-expired seed token so oauth2 executes a refresh_token grant immediately.
	seed := &oauth2.Token{
		RefreshToken: refreshTok,
		Expiry:       time.Now().Add(-time.Minute),
	}
	newTok, err := oauthCfg.TokenSource(ctx, seed).Token()
	if err != nil {
		m.markAuthError(err.Error(), true)
		return fmt.Errorf("refresh spotify token failed: %w", err)
	}
	if newTok.RefreshToken == "" {
		newTok.RefreshToken = refreshTok
	}

	httpClient := m.newOAuthHTTPClient(oauthCfg, newTok)
	client := m.newSpotifyClient(httpClient)

	if userDisplay == "" || userDisplay == "Direct Token" {
		if user, uerr := client.CurrentUser(ctx); uerr == nil && user != nil {
			if user.DisplayName != "" {
				userDisplay = user.DisplayName
			} else if user.ID != "" {
				userDisplay = user.ID
			}
		}
		if userDisplay == "" {
			userDisplay = "Spotify Account"
		}
	}

	m.mu.Lock()
	m.oauthCfg = oauthCfg
	m.token = newTok
	m.httpClient = httpClient
	m.client = client
	if m.method == "" {
		m.method = "oauth_pkce"
	}
	m.userDisplay = userDisplay
	m.tokenExpired = false
	m.authError = ""
	_ = m.persistLocked()
	m.mu.Unlock()
	return nil
}

// RunAutoRefresh periodically checks token expiration and proactively refreshes
// before expiry while ctx is active.
func (m *Manager) RunAutoRefresh(ctx context.Context) {
	if m.NeedsRefresh() {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = m.RefreshToken(rctx)
		cancel()
	}

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if m.NeedsRefresh() {
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_ = m.RefreshToken(rctx)
				cancel()
			}
		}
	}
}

// Disconnect revokes the active Spotify session in memory and on disk.
// When forgetCredentials is false, saved app Client ID/Secret/Redirect URI are retained
// (with tokens removed) so the user can reconnect with one click even after a restart.
// When forgetCredentials is true, all saved app credentials and the token file are removed.
func (m *Manager) Disconnect(forgetCredentials bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.token = nil
	m.httpClient = nil
	m.client = nil
	m.method = ""
	m.userDisplay = ""
	m.oauthState = ""
	m.pkceVerifier = ""
	m.tokenExpired = false
	m.authError = ""
	if forgetCredentials {
		m.clientID = ""
		m.clientSecret = ""
		m.redirectURL = ""
		m.oauthCfg = nil
		m.auth = nil
	}
	if m.tokenFile != "" {
		if !forgetCredentials && m.clientID != "" {
			return m.persistLocked()
		}
		if err := os.Remove(m.tokenFile); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Clear removes active Spotify tokens while keeping saved app Client ID/Secret for reconnect.
func (m *Manager) Clear() error {
	return m.Disconnect(false)
}

// ErrUserAuthRequired indicates the active Spotify credential does not represent
// a logged-in Spotify user (e.g., unauthenticated or Client Credentials app-only auth).
var ErrUserAuthRequired = errors.New("browsing your Spotify library requires Full Account (OAuth PKCE) or a user access token")

type apiPlaylistRef struct {
	Href  string `json:"href"`
	Total int    `json:"total"`
}

type apiImage struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type apiSimplePlaylist struct {
	ID            string          `json:"id"`
	URI           string          `json:"uri"`
	Name          string          `json:"name"`
	Public        *bool           `json:"public"`
	Collaborative bool            `json:"collaborative"`
	Owner         struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"owner"`
	Images []apiImage      `json:"images"`
	Items  *apiPlaylistRef `json:"items"`  // Spotify Feb 2026+ Web API
	Tracks *apiPlaylistRef `json:"tracks"` // Legacy / Extended-quota Spotify Web API
}

type apiUserPlaylistsPage struct {
	Items  []apiSimplePlaylist `json:"items"`
	Total  int                 `json:"total"`
	Limit  int                 `json:"limit"`
	Offset int                 `json:"offset"`
	Next   string              `json:"next"`
}

type apiTrackObj struct {
	ID         string `json:"id"`
	URI        string `json:"uri"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	DurationMs int    `json:"duration_ms"`
	Album      struct {
		ID  string `json:"id"`
		URI string `json:"uri"`
	} `json:"album"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"artists"`
}

type apiPlaylistEntry struct {
	IsLocal bool            `json:"is_local"`
	Item    json.RawMessage `json:"item"`  // Spotify Feb 2026+ Web API (object or null)
	Track   json.RawMessage `json:"track"` // Legacy object OR Feb 2026 boolean flag
}

func decodeTrackObj(raw json.RawMessage) *apiTrackObj {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var tr apiTrackObj
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil
	}
	return &tr
}

type apiPlaylistItemsPage struct {
	Items  []apiPlaylistEntry `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
	Next   string             `json:"next"`
}

type apiFullPlaylist struct {
	ID     string                `json:"id"`
	Name   string                `json:"name"`
	Items  *apiPlaylistItemsPage `json:"items"`  // Spotify Feb 2026+ Web API
	Tracks *apiPlaylistItemsPage `json:"tracks"` // Legacy Spotify Web API
}

type apiErrorEnvelope struct {
	Error struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
	} `json:"error"`
}

func (m *Manager) currentHTTPClient() *http.Client {
	m.mu.RLock()
	c := m.httpClient
	m.mu.RUnlock()
	return c
}

func isOAuthTokenError(err error) bool {
	if err == nil {
		return false
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		return true
	}
	return strings.Contains(err.Error(), "oauth2:")
}

func (m *Manager) doSpotifyGET(ctx context.Context, httpClient *http.Client, endpoint string, out any) (int, error) {
	return m.doSpotifyGETWithRetry(ctx, httpClient, endpoint, out, true)
}

func (m *Manager) doSpotifyGETWithRetry(ctx context.Context, httpClient *http.Client, endpoint string, out any, allowRefreshRetry bool) (int, error) {
	if err := validateSpotifyEndpoint(m.baseURL(), endpoint); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if isOAuthTokenError(err) {
			m.markAuthError(err.Error(), true)
		}
		return 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if allowRefreshRetry && m.canRefresh() {
			if rerr := m.RefreshToken(ctx); rerr == nil {
				if nextClient := m.currentHTTPClient(); nextClient != nil {
					return m.doSpotifyGETWithRetry(ctx, nextClient, endpoint, out, false)
				}
			}
		} else {
			m.markAuthError("Spotify access token expired (HTTP 401); refresh or re-authorize", true)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var env apiErrorEnvelope
		if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
			return resp.StatusCode, fmt.Errorf("spotify API %d: %s", resp.StatusCode, env.Error.Message)
		}
		return resp.StatusCode, fmt.Errorf("spotify API HTTP %d", resp.StatusCode)
	}
	m.clearAuthError()
	if err := json.Unmarshal(body, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode spotify JSON: %w", err)
	}
	return resp.StatusCode, nil
}

func (m *Manager) baseURL() string {
	m.mu.RLock()
	base := m.apiBaseURL
	m.mu.RUnlock()
	if base == "" {
		return "https://api.spotify.com/v1"
	}
	return strings.TrimRight(base, "/")
}

// ListUserPlaylists fetches the signed-in user's owned and followed playlists
// (including private and collaborative playlists), supporting both Spotify's
// February 2026+ `items` schema and legacy `tracks` schema.
func (m *Manager) ListUserPlaylists(ctx context.Context) ([]dj.PlaylistSummary, error) {
	m.mu.RLock()
	httpClient := m.httpClient
	method := m.method
	m.mu.RUnlock()

	if httpClient == nil || method == "client_credentials" {
		return nil, ErrUserAuthRequired
	}

	const (
		pageLimit   = 50
		maxReturned = 200
	)
	base := m.baseURL()
	playlists := make([]dj.PlaylistSummary, 0, pageLimit)
	for offset := 0; len(playlists) < maxReturned; offset += pageLimit {
		endpoint := fmt.Sprintf("%s/me/playlists?limit=%d&offset=%d", base, pageLimit, offset)
		var page apiUserPlaylistsPage
		if _, err := m.doSpotifyGET(ctx, httpClient, endpoint, &page); err != nil {
			return nil, fmt.Errorf("list spotify playlists offset=%d: %w", offset, err)
		}
		for _, pl := range page.Items {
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

			// Spotify Feb 2026 renamed SimplifiedPlaylist.tracks -> items.
			trackCount := 0
			switch {
			case pl.Items != nil && (pl.Items.Total > 0 || pl.Items.Href != ""):
				trackCount = pl.Items.Total
			case pl.Tracks != nil:
				trackCount = pl.Tracks.Total
			}

			plURI := pl.URI
			if plURI == "" && pl.ID != "" {
				plURI = "spotify:playlist:" + pl.ID
			}
			isPublic := pl.Public != nil && *pl.Public
			playlists = append(playlists, dj.PlaylistSummary{
				ID:            pl.ID,
				URI:           plURI,
				Name:          pl.Name,
				Owner:         owner,
				TrackCount:    trackCount,
				ImageURL:      imageURL,
				Public:        isPublic,
				Collaborative: pl.Collaborative,
			})
		}
		if len(page.Items) < pageLimit || (page.Total > 0 && offset+len(page.Items) >= page.Total) || (page.Total == 0 && page.Next == "") {
			break
		}
	}
	return playlists, nil
}

// FetchPlaylist loads a Spotify playlist by URI, web URL, or raw playlist ID,
// supporting both Spotify's February 2026+ `/playlists/{id}/items` (`item` wrapper)
// and legacy `/playlists/{id}/tracks` (`track` wrapper).
func (m *Manager) FetchPlaylist(ctx context.Context, playlistRef string) (string, []dj.PlaylistTrack, error) {
	m.mu.RLock()
	httpClient := m.httpClient
	m.mu.RUnlock()

	if httpClient == nil {
		return "", nil, errors.New("spotify is not authenticated; configure credentials in Setup panel")
	}

	playlistID, err := ParsePlaylistID(playlistRef)
	if err != nil {
		return "", nil, err
	}

	base := m.baseURL()
	var pl apiFullPlaylist
	status, err := m.doSpotifyGET(ctx, httpClient, fmt.Sprintf("%s/playlists/%s", base, url.PathEscape(string(playlistID))), &pl)
	if err != nil {
		if status == http.StatusForbidden {
			return "", nil, errors.New("spotify blocked reading this playlist (in Dev Mode, Spotify only allows loading playlists you own or collaborate on)")
		}
		return "", nil, fmt.Errorf("fetch spotify playlist %q: %w", playlistID, err)
	}

	var tracks []dj.PlaylistTrack
	appendEntries := func(entries []apiPlaylistEntry) {
		for _, entry := range entries {
			tr := decodeTrackObj(entry.Item)
			if tr == nil {
				tr = decodeTrackObj(entry.Track)
			}
			if tr == nil || tr.ID == "" {
				continue
			}
			if tr.Type != "" && tr.Type != "track" {
				continue
			}
			artists := make([]string, 0, len(tr.Artists))
			for _, a := range tr.Artists {
				if a.Name != "" {
					artists = append(artists, a.Name)
				}
			}
			artistStr := strings.Join(artists, ", ")
			if artistStr == "" {
				artistStr = "Unknown Artist"
			}
			trackURI := tr.URI
			if trackURI == "" {
				trackURI = "spotify:track:" + tr.ID
			}
			albumURI := tr.Album.URI
			if albumURI == "" && tr.Album.ID != "" {
				albumURI = "spotify:album:" + tr.Album.ID
			}
			tracks = append(tracks, dj.PlaylistTrack{
				ID:         tr.ID,
				URI:        trackURI,
				AlbumURI:   albumURI,
				ContextURI: "spotify:playlist:" + string(playlistID),
				Title:      tr.Name,
				Artist:     artistStr,
				Duration:   time.Duration(tr.DurationMs) * time.Millisecond,
			})
		}
	}

	// Start with any items already embedded in GET /playlists/{id}.
	embeddedPage := pl.Items
	if embeddedPage == nil {
		embeddedPage = pl.Tracks
	}
	startOffset := 0
	totalExpected := 0
	if embeddedPage != nil && len(embeddedPage.Items) > 0 {
		appendEntries(embeddedPage.Items)
		startOffset = len(embeddedPage.Items)
		totalExpected = embeddedPage.Total
	}

	// Fetch remaining pages (or all pages if not embedded) using /items (Feb 2026+, max limit=50)
	// with fallback to legacy /tracks.
	if totalExpected == 0 || startOffset < totalExpected {
		const pageLimit = 50
		itemsSubpath := "items"
		for offset := startOffset; ; offset += pageLimit {
			endpoint := fmt.Sprintf("%s/playlists/%s/%s?limit=%d&offset=%d", base, url.PathEscape(string(playlistID)), itemsSubpath, pageLimit, offset)
			var page apiPlaylistItemsPage
			code, err := m.doSpotifyGET(ctx, httpClient, endpoint, &page)
			if err != nil {
				if itemsSubpath == "items" && (code == http.StatusNotFound || code == http.StatusBadRequest) {
					itemsSubpath = "tracks"
					offset -= pageLimit
					continue
				}
				if code == http.StatusForbidden {
					if len(tracks) > 0 {
						break
					}
					return pl.Name, nil, errors.New("Spotify Dev Mode only allows loading tracks from playlists you own or collaborate on — copy this playlist to your own Spotify account to mix it")
				}
				return pl.Name, nil, fmt.Errorf("fetch playlist items offset=%d: %w", offset, err)
			}
			appendEntries(page.Items)
			if len(page.Items) < pageLimit || (page.Total > 0 && offset+len(page.Items) >= page.Total) || (page.Total == 0 && page.Next == "") {
				break
			}
		}
	}

	if len(tracks) == 0 {
		return pl.Name, nil, errors.New("spotify returned 0 playable tracks for this playlist (in Dev Mode, Spotify restricts reading tracks of playlists owned by other users — try one of your own playlists)")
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

	if m.clientID != "" {
		redir := m.redirectURL
		if redir == "" {
			redir = DefaultHTTPSCallbackURL
		}
		m.oauthCfg = m.buildOAuthConfig(m.clientID, m.clientSecret, redir)
		opts := []spotifyauth.AuthenticatorOption{
			spotifyauth.WithClientID(m.clientID),
			spotifyauth.WithRedirectURL(redir),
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
			TokenURL:     m.effectiveTokenURL(),
		}
		src := &persistingTokenSource{mgr: m, base: cfg.TokenSource(context.Background())}
		httpClient := oauth2.NewClient(context.Background(), src)
		m.httpClient = httpClient
		m.client = spotify.New(httpClient, spotify.WithRetry(true))
		return nil
	}

	if m.token != nil && m.token.AccessToken != "" {
		var httpClient *http.Client
		if m.oauthCfg != nil && m.token.RefreshToken != "" {
			if m.token.Expiry.IsZero() {
				m.token.Expiry = time.Now().Add(-time.Minute)
			}
			httpClient = m.newOAuthHTTPClient(m.oauthCfg, m.token)
		} else {
			httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(m.token))
		}
		m.httpClient = httpClient
		m.client = spotify.New(httpClient, spotify.WithRetry(true))
	}
	return nil
}
