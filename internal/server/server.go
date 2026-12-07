package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"rakdan-automati/internal/audio"
	"rakdan-automati/internal/dj"
	spotifyclient "rakdan-automati/internal/spotify"
	"rakdan-automati/web"
)

// Server hosts the embedded Web Remote UI, REST control APIs, Spotify OAuth callback,
// WebSocket live telemetry stream, and optional live WAV audio monitor.
type Server struct {
	controller *dj.Controller
	spotify    *spotifyclient.Manager
	monitor    *audio.MonitorHub
	sysVol     audio.SystemVolumeController
	publicURL  string
	mux        *http.ServeMux
	upgrader   websocket.Upgrader
}

// New constructs the HTTP/WebSocket server for the Autonomous Party DJ system.
func New(controller *dj.Controller, sp *spotifyclient.Manager, monitor *audio.MonitorHub) *Server {
	s := &Server{
		controller: controller,
		spotify:    sp,
		monitor:    monitor,
		mux:        http.NewServeMux(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 8192,
			// LAN-only appliance remote — accept local network origins cleanly.
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}
	s.registerRoutes()
	return s
}

// SetSystemVolume attaches the Raspberry Pi / host OS hardware mixer volume controller.
func (s *Server) SetSystemVolume(sv audio.SystemVolumeController) {
	s.sysVol = sv
}

// SetPublicURL records the optional public HTTPS URL (e.g. via swii.sh) for status/UI reporting.
func (s *Server) SetPublicURL(publicURL string) {
	s.publicURL = strings.TrimSpace(publicURL)
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	// Embedded static Web Remote UI.
	staticFS := http.FileServer(http.FS(web.Assets))
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			data, err := fs.ReadFile(web.Assets, "index.html")
			if err != nil {
				http.Error(w, "embedded UI missing", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(data)
			return
		}
		staticFS.ServeHTTP(w, r)
	})

	// Spotify OAuth2 callback & runtime auth API.
	s.mux.HandleFunc("/callback", s.handleSpotifyCallback)
	s.mux.HandleFunc("/api/auth/spotify", s.handleSpotifyAuth)
	s.mux.HandleFunc("/api/auth/spotify/refresh", s.handleSpotifyRefresh)
	s.mux.HandleFunc("/api/auth/spotify/reconnect", s.handleSpotifyReconnect)
	s.mux.HandleFunc("/api/auth/spotify/disconnect", s.handleSpotifyLogout)
	s.mux.HandleFunc("/api/auth/spotify/logout", s.handleSpotifyLogout)

	// Engine status, Spotify Connect speakers & playlist management.
	s.mux.HandleFunc("/api/status", s.handleStatus)
	s.mux.HandleFunc("/api/ingress", s.handleIngress)
	s.mux.HandleFunc("/api/spotify/devices", s.handleListDevices)
	s.mux.HandleFunc("/api/spotify/device", s.handleSelectDevice)
	s.mux.HandleFunc("/api/playlists", s.handleListPlaylists)
	s.mux.HandleFunc("/api/playlist/load", s.handleLoadPlaylist)
	s.mux.HandleFunc("/api/playlist/play-track", s.handlePlayTrack)
	s.mux.HandleFunc("/api/playlist/queue-next", s.handleQueueNext)
	s.mux.HandleFunc("/api/mode", s.handleSetMode)
	s.mux.HandleFunc("/api/strategy", s.handleSetStrategy)

	// Immediate DJ transport controls & Raspberry Pi system hardware volume.
	s.mux.HandleFunc("/api/control/play", s.handleControl(dj.CmdPlay))
	s.mux.HandleFunc("/api/control/pause", s.handleControl(dj.CmdPause))
	s.mux.HandleFunc("/api/control/skip", s.handleControl(dj.CmdSkip))
	s.mux.HandleFunc("/api/control/mix-now", s.handleControl(dj.CmdMixNow))
	s.mux.HandleFunc("/api/control/stop", s.handleControl(dj.CmdStop))
	s.mux.HandleFunc("/api/control/volume", s.handleSetVolume)
	s.mux.HandleFunc("/api/system/volume", s.handleSystemVolume)

	// Live telemetry WebSocket & live WAV audio monitor.
	s.mux.HandleFunc("/ws/telemetry", s.handleTelemetryWS)
	s.mux.HandleFunc("/api/audio/monitor", s.handleAudioMonitor)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.controller.Snapshot())
}

func (s *Server) handleIngress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"swiish_enabled": s.publicURL != "",
		"public_url":     s.publicURL,
	})
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil || contextHasPublicHTTPS(r.Context()) {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

type spotifyAuthRequest struct {
	Mode         string `json:"mode"` // "client_credentials", "oauth", "reconnect", "callback", "token", or "refresh"
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RedirectURL  string `json:"redirect_url"`
	ReturnOrigin string `json:"return_origin"`
	ShowDialog   bool   `json:"show_dialog"`
	CallbackURL  string `json:"callback_url"`
	Code         string `json:"code"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func (s *Server) resolveOAuthRedirect(r *http.Request, redirectURL, returnOrigin string) (string, string) {
	httpsReq := isHTTPSRequest(r)
	redirectURL = strings.TrimSpace(redirectURL)
	if redirectURL == "" {
		if httpsReq {
			redirectURL = fmt.Sprintf("https://%s/callback", r.Host)
		} else {
			// Use trusted static GitHub Pages HTTPS callback relay by default so Spotify
			// always sees a valid https:// redirect URI without requiring TLS on the Pi.
			redirectURL = spotifyclient.DefaultHTTPSCallbackURL
		}
	}
	returnOrigin = strings.TrimSpace(returnOrigin)
	if returnOrigin == "" && r.Host != "" {
		scheme := "http"
		if httpsReq {
			scheme = "https"
		}
		returnOrigin = fmt.Sprintf("%s://%s", scheme, r.Host)
	}
	return redirectURL, returnOrigin
}

// detachedRequestContext derives a bounded context from r that preserves context values
// (such as swii.sh identity/HTTPS markers) without canceling prematurely when a QUIC
// ingress or reverse proxy half-closes the request read side before the response is written.
func detachedRequestContext(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
}

func (s *Server) handleSpotifyAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req spotifyAuthRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		switch {
		case req.CallbackURL != "" || req.Code != "":
			mode = "callback"
		case req.AccessToken != "" || req.RefreshToken != "":
			mode = "token"
		default:
			mode = "oauth"
		}
	}

	switch mode {
	case "client_credentials":
		ctx, cancel := detachedRequestContext(r, 15*time.Second)
		defer cancel()
		if err := s.spotify.AuthenticateClientCredentials(ctx, req.ClientID, req.ClientSecret); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "authenticated",
			"auth":   s.spotify.Status(),
		})

	case "token":
		ctx, cancel := detachedRequestContext(r, 15*time.Second)
		defer cancel()
		if err := s.spotify.InjectTokenWithClient(ctx, req.AccessToken, req.RefreshToken, req.ClientID, req.ClientSecret, req.ExpiresIn); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "authenticated",
			"auth":   s.spotify.Status(),
		})

	case "refresh":
		ctx, cancel := detachedRequestContext(r, 12*time.Second)
		defer cancel()
		if err := s.spotify.RefreshToken(ctx); err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": err.Error(),
				"auth":  s.spotify.Status(),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "refreshed",
			"auth":   s.spotify.Status(),
		})

	case "callback":
		pasted := strings.TrimSpace(req.CallbackURL)
		if pasted == "" {
			pasted = strings.TrimSpace(req.Code)
		}
		ctx, cancel := detachedRequestContext(r, 20*time.Second)
		defer cancel()
		if err := s.spotify.CompleteCallbackURL(ctx, pasted); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "authenticated",
			"auth":   s.spotify.Status(),
		})

	case "oauth", "reconnect":
		showDialog := req.ShowDialog || mode == "reconnect"
		redirectURL, returnOrigin := s.resolveOAuthRedirect(r, req.RedirectURL, req.ReturnOrigin)
		authURL, err := s.spotify.StartOAuthFlowWithOptions(req.ClientID, req.ClientSecret, redirectURL, returnOrigin, showDialog)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_url":     authURL,
			"redirect_url": redirectURL,
			"uses_pkce":    true,
			"show_dialog":  showDialog,
		})

	default:
		writeError(w, http.StatusBadRequest, "mode must be 'client_credentials', 'oauth', 'reconnect', 'callback', 'token', or 'refresh'")
	}
}

func (s *Server) handleSpotifyRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, cancel := detachedRequestContext(r, 12*time.Second)
	defer cancel()
	if err := s.spotify.RefreshToken(ctx); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": err.Error(),
			"auth":  s.spotify.Status(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "refreshed",
		"auth":   s.spotify.Status(),
	})
}

type spotifyReconnectRequest struct {
	Mode         string `json:"mode"` // "oauth" (default) or "client_credentials"
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RedirectURL  string `json:"redirect_url"`
	ReturnOrigin string `json:"return_origin"`
	ShowDialog   *bool  `json:"show_dialog"`
}

func (s *Server) handleSpotifyReconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req spotifyReconnectRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "client_credentials" {
		ctx, cancel := detachedRequestContext(r, 15*time.Second)
		defer cancel()
		if err := s.spotify.AuthenticateClientCredentials(ctx, req.ClientID, req.ClientSecret); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "authenticated",
			"auth":   s.spotify.Status(),
		})
		return
	}

	showDialog := true
	if req.ShowDialog != nil {
		showDialog = *req.ShowDialog
	}
	redirectURL, returnOrigin := s.resolveOAuthRedirect(r, req.RedirectURL, req.ReturnOrigin)
	authURL, err := s.spotify.StartOAuthFlowWithOptions(req.ClientID, req.ClientSecret, redirectURL, returnOrigin, showDialog)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_url":     authURL,
		"redirect_url": redirectURL,
		"uses_pkce":    true,
		"show_dialog":  showDialog,
	})
}

func (s *Server) handleSpotifyCallback(w http.ResponseWriter, r *http.Request) {
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(errParam), http.StatusFound)
		return
	}
	if err := s.spotify.HandleCallback(r); err != nil {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(err.Error()), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/?auth=ok", http.StatusFound)
}

type spotifyDisconnectRequest struct {
	ForgetCredentials bool `json:"forget_credentials"`
}

func (s *Server) handleSpotifyLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req spotifyDisconnectRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
	}
	if err := s.spotify.Disconnect(req.ForgetCredentials); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "disconnected",
		"forget_credentials": req.ForgetCredentials,
		"auth":               s.spotify.Status(),
	})
}

func (s *Server) handleListPlaylists(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, cancel := detachedRequestContext(r, 15*time.Second)
	defer cancel()

	playlists, err := s.spotify.ListUserPlaylists(ctx)
	if err != nil {
		if errors.Is(err, spotifyclient.ErrUserAuthRequired) {
			st := s.spotify.Status()
			writeJSON(w, http.StatusOK, map[string]any{
				"playlists":          []dj.PlaylistSummary{},
				"total":              0,
				"requires_user_auth": true,
				"auth_method":        st.Method,
				"message":            err.Error(),
			})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"playlists":          playlists,
		"total":              len(playlists),
		"requires_user_auth": false,
	})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()

	snap := s.controller.Snapshot()
	devices, err := s.spotify.ListDevices(ctx)
	if err != nil {
		if errors.Is(err, spotifyclient.ErrUserAuthRequired) {
			writeJSON(w, http.StatusOK, map[string]any{
				"devices":            []dj.SpotifyDevice{},
				"requires_user_auth": true,
				"active_device_id":   snap.ActiveDeviceID,
				"playback_backend":   snap.PlaybackBackend,
			})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices":            devices,
		"requires_user_auth": false,
		"active_device_id":   snap.ActiveDeviceID,
		"active_device_name": snap.ActiveDeviceName,
		"playback_backend":   snap.PlaybackBackend,
	})
}

type selectDeviceRequest struct {
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
}

func (s *Server) handleSelectDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req selectDeviceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if strings.TrimSpace(req.DeviceID) == "" {
		writeError(w, http.StatusBadRequest, "device_id is required")
		return
	}
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{
		Type:       dj.CmdSelectDevice,
		DeviceID:   req.DeviceID,
		DeviceName: req.DeviceName,
	}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	snap := s.controller.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"active_device_id":   snap.ActiveDeviceID,
		"active_device_name": snap.ActiveDeviceName,
	})
}

type playTrackRequest struct {
	Index int `json:"index"`
}

func (s *Server) handlePlayTrack(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req playTrackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{
		Type:       dj.CmdPlayTrack,
		TrackIndex: req.Index,
	}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "index": req.Index})
}

func (s *Server) handleQueueNext(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req playTrackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{
		Type:       dj.CmdQueueNext,
		TrackIndex: req.Index,
	}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "index": req.Index})
}

type loadPlaylistRequest struct {
	URI      string `json:"uri"`
	Mode     string `json:"mode"`
	Strategy string `json:"strategy"`
}

func (s *Server) handleLoadPlaylist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req loadPlaylistRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	uri := strings.TrimSpace(req.URI)
	if uri == "" {
		writeError(w, http.StatusBadRequest, "playlist uri is required")
		return
	}
	mode := dj.ParsePlaybackMode(req.Mode)
	var strategy dj.CueStrategy
	if strings.TrimSpace(req.Strategy) != "" {
		strategy = dj.ParseCueStrategy(req.Strategy)
	}

	var (
		name   string
		tracks []dj.PlaylistTrack
		err    error
	)
	if strings.EqualFold(uri, "demo:party") || strings.EqualFold(uri, "demo") {
		name = "Demo Electronic Party Set"
		tracks = audio.DemoPartyPlaylist()
	} else {
		ctx, cancel := detachedRequestContext(r, 20*time.Second)
		defer cancel()
		name, tracks, err = s.spotify.FetchPlaylist(ctx, uri)
		if err != nil {
			log.Printf("[playlist] load %q failed: %v", uri, err)
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	log.Printf("[playlist] loaded %q (%s) with %d tracks (mode=%s)", name, uri, len(tracks), mode)
	cmdCtx, cmdCancel := detachedRequestContext(r, 10*time.Second)
	defer cmdCancel()
	err = s.controller.SendCommand(cmdCtx, dj.Command{
		Type:         dj.CmdLoadPlaylist,
		PlaylistName: name,
		PlaylistURI:  uri,
		Tracks:       tracks,
		Mode:         mode,
		Strategy:     strategy,
	})
	if err != nil {
		log.Printf("[playlist] controller rejected %q: %v", name, err)
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	snap := s.controller.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "loaded",
		"playlist_name":      name,
		"track_count":        len(tracks),
		"mode":               mode,
		"cue_strategy":       snap.CueStrategy,
		"playback_backend":   snap.PlaybackBackend,
		"active_device_name": snap.ActiveDeviceName,
	})
}

type setModeRequest struct {
	Mode string `json:"mode"`
}

func (s *Server) handleSetMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req setModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	mode := dj.ParsePlaybackMode(req.Mode)
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{Type: dj.CmdSetMode, Mode: mode}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "mode": mode})
}

type setStrategyRequest struct {
	Strategy string `json:"strategy"`
}

func (s *Server) handleSetStrategy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req setStrategyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	strategy := dj.ParseCueStrategy(req.Strategy)
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{Type: dj.CmdSetStrategy, Strategy: strategy}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "strategy": strategy})
}

type setVolumeRequest struct {
	Volume *float64 `json:"volume"`
	Muted  *bool    `json:"muted"`
}

func (s *Server) handleSetVolume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req setVolumeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if req.Volume == nil && req.Muted == nil {
		writeError(w, http.StatusBadRequest, "volume or muted is required")
		return
	}
	ctx, cancel := detachedRequestContext(r, 10*time.Second)
	defer cancel()
	if err := s.controller.SendCommand(ctx, dj.Command{
		Type:   dj.CmdSetVolume,
		Volume: req.Volume,
		Muted:  req.Muted,
	}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	snap := s.controller.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"master_volume": snap.MasterVolume,
		"muted":         snap.Muted,
	})
}

type systemVolumeRequest struct {
	VolumePercent *int  `json:"volume_percent"`
	Muted         *bool `json:"muted"`
}

func (s *Server) handleSystemVolume(w http.ResponseWriter, r *http.Request) {
	if s.sysVol == nil {
		writeJSON(w, http.StatusOK, dj.SystemVolumeStatus{Available: false})
		return
	}

	switch r.Method {
	case http.MethodGet:
		ctx, cancel := detachedRequestContext(r, 3*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, s.sysVol.Refresh(ctx))

	case http.MethodPost:
		var req systemVolumeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		if req.VolumePercent == nil && req.Muted == nil {
			writeError(w, http.StatusBadRequest, "volume_percent or muted is required")
			return
		}
		ctx, cancel := detachedRequestContext(r, 4*time.Second)
		defer cancel()

		var (
			st  dj.SystemVolumeStatus
			err error
		)
		if req.VolumePercent != nil {
			st, err = s.sysVol.SetVolume(ctx, *req.VolumePercent)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if req.Muted != nil {
			st, err = s.sysVol.SetMuted(ctx, *req.Muted)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		writeJSON(w, http.StatusOK, st)

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleControl(cmdType dj.CommandType) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		ctx, cancel := detachedRequestContext(r, 10*time.Second)
		defer cancel()
		if err := s.controller.SendCommand(ctx, dj.Command{Type: cmdType}); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "command": cmdType})
	}
}

func (s *Server) handleTelemetryWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade error: %v", err)
		return
	}
	defer conn.Close()

	ch, unsub := s.controller.Subscribe()
	defer unsub()

	// Drain client messages so control frames (close/ping/pong) are handled properly.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-done:
			return
		case <-r.Context().Done():
			return
		case snap, ok := <-ch:
			if !ok {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteJSON(snap); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleAudioMonitor(w http.ResponseWriter, r *http.Request) {
	if s.monitor == nil {
		writeError(w, http.StatusServiceUnavailable, "audio monitor disabled")
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")

	flusher, _ := w.(http.Flusher)
	if err := audio.WriteWAVHeader(w, audio.DefaultSampleRate, audio.DefaultChannels, 16, 0xFFFFFFFF); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}

	ch, unsub := s.monitor.Subscribe()
	defer unsub()

	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(chunk); err != nil {
				if !errors.Is(err, context.Canceled) {
					return
				}
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
