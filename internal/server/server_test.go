package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"rakdan-automati/internal/audio"
	"rakdan-automati/internal/dj"
	spotifyclient "rakdan-automati/internal/spotify"
)

func TestServerEndToEndTelemetryAndControls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	src := &audio.CompositeSource{
		Synth:               audio.NewSynthDemoSource(),
		EnableSynthFallback: true,
	}
	worker := audio.NewAnalysisWorker(src, audio.NewAnalyzer())
	monitor := audio.NewMonitorHub()
	sink := &audio.TeeSink{
		Primary: audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, false),
		Monitor: monitor,
	}
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	sp := spotifyclient.NewManager("")

	ctrl := dj.NewController(audio.NewMixerAdapter(ctx, mixer), audio.NewAnalysisAdapter(worker), sp)
	go worker.Run(ctx)
	go mixer.Run(ctx)
	go ctrl.Run(ctx)

	srv := New(ctrl, sp, monitor)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Verify embedded Web Remote HTML is served at GET /
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "RAKDAN AUTOMATI") {
		t.Fatalf("unexpected GET / response: status=%d", resp.StatusCode)
	}

	// 2. Connect WebSocket telemetry client
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/telemetry"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket dial failed: %v", err)
	}
	defer conn.Close()

	// 3. Load built-in Demo Party Set via POST /api/playlist/load
	post := func(path string, payload any) *http.Response {
		b, _ := json.Marshal(payload)
		r, err := http.Post(ts.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		return r
	}

	loadRes := post("/api/playlist/load", map[string]string{"uri": "demo:party", "mode": "sequential"})
	loadRes.Body.Close()
	if loadRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/playlist/load returned %d", loadRes.StatusCode)
	}

	// Wait until telemetry shows Deck A live AND MixPlan armed (Deck B pre-analyzed).
	var armedSnap dj.TelemetrySnapshot
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		var snap dj.TelemetrySnapshot
		if err := conn.ReadJSON(&snap); err != nil {
			t.Fatalf("ReadJSON failed: %v", err)
		}
		if snap.State == dj.StatePlaying && snap.DeckA.Track != nil && snap.DeckB.Track != nil && snap.CurrentPlan != nil {
			armedSnap = snap
			break
		}
	}
	if armedSnap.CurrentPlan == nil {
		t.Fatalf("timed out waiting for Deck A + Deck B analysis & MixPlan arming")
	}
	if armedSnap.DeckA.Track.BPM < 115 || armedSnap.DeckA.Track.BPM > 140 {
		t.Errorf("unexpected analyzed Deck A BPM: %.1f", armedSnap.DeckA.Track.BPM)
	}

	// 4. Trigger immediate beatmatched transition via POST /api/control/mix-now
	mixRes := post("/api/control/mix-now", map[string]any{})
	mixRes.Body.Close()
	if mixRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/control/mix-now returned %d", mixRes.StatusCode)
	}

	sawMixing := false
	mixDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(mixDeadline) {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var snap dj.TelemetrySnapshot
		if err := conn.ReadJSON(&snap); err != nil {
			t.Fatalf("ReadJSON during mix failed: %v", err)
		}
		if snap.State == dj.StateMixing && snap.DeckA.Playing && snap.DeckB.Playing {
			sawMixing = true
			break
		}
	}
	if !sawMixing {
		t.Fatalf("expected telemetry to report StateMixing with both decks playing")
	}

	// 5. Verify Pause & Mode endpoints
	pauseRes := post("/api/control/pause", map[string]any{})
	pauseRes.Body.Close()
	if pauseRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/control/pause returned %d", pauseRes.StatusCode)
	}

	modeRes := post("/api/mode", map[string]string{"mode": "energy_sort"})
	modeRes.Body.Close()
	if modeRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/mode returned %d", modeRes.StatusCode)
	}

	stratRes := post("/api/strategy", map[string]string{"strategy": "mashup"})
	var stratBody map[string]any
	_ = json.NewDecoder(stratRes.Body).Decode(&stratBody)
	stratRes.Body.Close()
	if stratRes.StatusCode != http.StatusOK || stratBody["strategy"] != "mashup" {
		t.Fatalf("unexpected POST /api/strategy response: status=%d body=%+v", stratRes.StatusCode, stratBody)
	}
	if gotStrat := ctrl.Snapshot().CueStrategy; gotStrat != dj.StrategyMashup {
		t.Fatalf("expected snapshot CueStrategy=mashup, got %q", gotStrat)
	}

	stratRes2 := post("/api/strategy", map[string]string{"strategy": "keep-the-beat"})
	var stratBody2 map[string]any
	_ = json.NewDecoder(stratRes2.Body).Decode(&stratBody2)
	stratRes2.Body.Close()
	if stratRes2.StatusCode != http.StatusOK || stratBody2["strategy"] != "keep_the_beat" {
		t.Fatalf("unexpected POST /api/strategy(keep-the-beat) response: status=%d body=%+v", stratRes2.StatusCode, stratBody2)
	}

	volRes := post("/api/control/volume", map[string]any{"volume": 0.42, "muted": true})
	var volBody map[string]any
	_ = json.NewDecoder(volRes.Body).Decode(&volBody)
	volRes.Body.Close()
	if volRes.StatusCode != http.StatusOK || volBody["master_volume"] != 0.42 || volBody["muted"] != true {
		t.Fatalf("unexpected POST /api/control/volume response: status=%d body=%+v", volRes.StatusCode, volBody)
	}

	// 6. Verify GET /api/playlists gracefully reports requires_user_auth when unauthenticated
	plRes, err := http.Get(ts.URL + "/api/playlists")
	if err != nil {
		t.Fatalf("GET /api/playlists failed: %v", err)
	}
	var plBody map[string]any
	_ = json.NewDecoder(plRes.Body).Decode(&plBody)
	plRes.Body.Close()
	if plRes.StatusCode != http.StatusOK || plBody["requires_user_auth"] != true {
		t.Fatalf("unexpected GET /api/playlists response: status=%d body=%+v", plRes.StatusCode, plBody)
	}

	// 7. Verify runtime Spotify OAuth endpoint defaults to trusted GitHub Pages HTTPS callback + PKCE S256
	authRes := post("/api/auth/spotify", map[string]string{
		"mode":      "oauth",
		"client_id": "test-client-id",
	})
	var authBody map[string]any
	_ = json.NewDecoder(authRes.Body).Decode(&authBody)
	authRes.Body.Close()
	authURL, _ := authBody["auth_url"].(string)
	redirectURL, _ := authBody["redirect_url"].(string)
	if authRes.StatusCode != http.StatusOK ||
		!strings.Contains(authURL, "accounts.spotify.com") ||
		!strings.Contains(authURL, "code_challenge_method=S256") ||
		redirectURL != spotifyclient.DefaultHTTPSCallbackURL {
		t.Fatalf("unexpected /api/auth/spotify response: status=%d body=%+v", authRes.StatusCode, authBody)
	}
}

func TestTLSAndBasicAuth(t *testing.T) {
	dir := t.TempDir()
	certPath := dir + "/tls.crt"
	keyPath := dir + "/tls.key"
	if err := EnsureSelfSignedCert(certPath, keyPath); err != nil {
		t.Fatalf("EnsureSelfSignedCert failed: %v", err)
	}
	// Idempotent second call should succeed without regenerating.
	if err := EnsureSelfSignedCert(certPath, keyPath); err != nil {
		t.Fatalf("EnsureSelfSignedCert second call failed: %v", err)
	}

	protected := WrapBasicAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), "dj", "supersecret")

	// Missing credentials -> 401
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Basic Auth, got %d", rec.Code)
	}

	// Wrong password -> 401
	reqBad := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBad.SetBasicAuth("dj", "wrong")
	recBad := httptest.NewRecorder()
	protected.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong password, got %d", recBad.Code)
	}

	// Valid username + password -> 200
	reqOK := httptest.NewRequest(http.MethodGet, "/", nil)
	reqOK.SetBasicAuth("dj", "supersecret")
	recOK := httptest.NewRecorder()
	protected.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid credentials, got %d", recOK.Code)
	}
}

type stubSystemVolume struct {
	st dj.SystemVolumeStatus
}

func (s *stubSystemVolume) Status() dj.SystemVolumeStatus                  { return s.st }
func (s *stubSystemVolume) Refresh(ctx context.Context) dj.SystemVolumeStatus { return s.st }
func (s *stubSystemVolume) SetVolume(ctx context.Context, pct int) (dj.SystemVolumeStatus, error) {
	s.st.VolumePercent = pct
	s.st.Muted = pct == 0
	return s.st, nil
}
func (s *stubSystemVolume) SetMuted(ctx context.Context, muted bool) (dj.SystemVolumeStatus, error) {
	s.st.Muted = muted
	return s.st, nil
}

func TestSystemVolumeEndpoint(t *testing.T) {
	sink := audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, true)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	worker := audio.NewAnalysisWorker(audio.NewSynthDemoSource(), audio.NewAnalyzer())
	sp := spotifyclient.NewManager("")
	ctrl := dj.NewController(audio.NewMixerAdapter(context.Background(), mixer), audio.NewAnalysisAdapter(worker), sp)
	sv := &stubSystemVolume{st: dj.SystemVolumeStatus{Available: true, VolumePercent: 50, Control: "Headphone (card 2)", Backend: "alsa"}}
	ctrl.SetSystemVolumeProvider(sv)

	srv := New(ctrl, sp, audio.NewMonitorHub())
	srv.SetSystemVolume(sv)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/volume", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/system/volume status=%d", rec.Code)
	}
	var got dj.SystemVolumeStatus
	_ = json.NewDecoder(rec.Body).Decode(&got)
	if !got.Available || got.VolumePercent != 50 || got.Control != "Headphone (card 2)" {
		t.Fatalf("unexpected GET /api/system/volume: %+v", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/system/volume", strings.NewReader(`{"volume_percent":95}`))
	req.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/system/volume status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var got2 dj.SystemVolumeStatus
	_ = json.NewDecoder(rec2.Body).Decode(&got2)
	if got2.VolumePercent != 95 || got2.Muted {
		t.Fatalf("unexpected POST /api/system/volume: %+v", got2)
	}
}

type fastTestAnalyzer struct{}

func (fastTestAnalyzer) Enqueue(track dj.PlaylistTrack, resultCh chan dj.AnalyzedTrack) {
	go func() {
		buf := &audio.Buffer{
			SampleRate: audio.DefaultSampleRate,
			Channels:   audio.DefaultChannels,
			Samples:    make([]float32, audio.DefaultSampleRate*audio.DefaultChannels*60),
		}
		resultCh <- dj.AnalyzedTrack{
			TrackID: track.ID,
			Meta: dj.TrackMetadata{
				ID:            track.ID,
				URI:           track.URI,
				Title:         track.Title,
				Artist:        track.Artist,
				Duration:      60 * time.Second,
				BPM:           126.0,
				Key:           "8A",
				OptimalCueIn:  4 * time.Second,
				OptimalCueOut: 52 * time.Second,
				Analyzed:      true,
			},
			PCM: buf,
		}
	}()
}

func TestServerQueueNextChangesNonPlayingDeck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sink := audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, false)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	sp := spotifyclient.NewManager("")
	ctrl := dj.NewController(audio.NewMixerAdapter(ctx, mixer), fastTestAnalyzer{}, sp)
	go mixer.Run(ctx)
	go ctrl.Run(ctx)

	srv := New(ctrl, sp, audio.NewMonitorHub())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(path string, payload any) *http.Response {
		b, _ := json.Marshal(payload)
		r, err := http.Post(ts.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		return r
	}

	res := post("/api/playlist/load", map[string]string{"uri": "demo:party", "mode": "sequential"})
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/playlist/load returned %d", res.StatusCode)
	}

	waitFor := func(cond func(dj.TelemetrySnapshot) bool) dj.TelemetrySnapshot {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap := ctrl.Snapshot()
			if cond(snap) {
				return snap
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for snapshot condition; last=%+v", ctrl.Snapshot())
		return dj.TelemetrySnapshot{}
	}

	initial := waitFor(func(s dj.TelemetrySnapshot) bool {
		return s.State == dj.StatePlaying && s.DeckA.Track != nil && s.DeckB.Track != nil && s.CurrentPlan != nil
	})
	origDeckAID := initial.DeckA.Track.ID
	wantNextID := initial.Queue[3].ID

	// Clicking the currently playing track returns 409 Conflict.
	badRes := post("/api/playlist/queue-next", map[string]int{"index": 0})
	badRes.Body.Close()
	if badRes.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when queueing active deck track, got %d", badRes.StatusCode)
	}

	// Clicking track index 3 changes Deck B (standby) while Deck A keeps playing uninterrupted.
	qRes := post("/api/playlist/queue-next", map[string]int{"index": 3})
	qRes.Body.Close()
	if qRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/playlist/queue-next returned %d", qRes.StatusCode)
	}

	updated := waitFor(func(s dj.TelemetrySnapshot) bool {
		return s.DeckB.Track != nil && s.DeckB.Track.ID == wantNextID && !s.DeckB.Analyzing &&
			s.CurrentPlan != nil && s.CurrentPlan.IncomingTrackID == wantNextID
	})
	if updated.DeckA.Track == nil || updated.DeckA.Track.ID != origDeckAID || !updated.DeckA.Playing {
		t.Fatalf("expected Deck A to keep playing %s, got %+v", origDeckAID, updated.DeckA)
	}
	if updated.DeckB.Playing {
		t.Fatalf("expected Deck B to remain cued (not playing), got playing=true")
	}
}

func TestSpotifyRefreshEndpoint(t *testing.T) {
	sink := audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, true)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	worker := audio.NewAnalysisWorker(audio.NewSynthDemoSource(), audio.NewAnalyzer())
	sp := spotifyclient.NewManager("")
	ctrl := dj.NewController(audio.NewMixerAdapter(context.Background(), mixer), audio.NewAnalysisAdapter(worker), sp)
	srv := New(ctrl, sp, audio.NewMonitorHub())

	// GET is rejected with 405 Method Not Allowed.
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/auth/spotify/refresh", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /api/auth/spotify/refresh, got %d", getRec.Code)
	}

	// POST when unauthenticated returns 401 JSON error + auth status.
	postRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/api/auth/spotify/refresh", nil))
	if postRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unauthenticated, got %d body=%s", postRec.Code, postRec.Body.String())
	}
	var errPayload map[string]any
	if err := json.NewDecoder(postRec.Body).Decode(&errPayload); err != nil {
		t.Fatalf("decode refresh error response: %v", err)
	}
	if errPayload["error"] == "" || errPayload["auth"] == nil {
		t.Fatalf("expected error and auth in refresh failure payload, got %+v", errPayload)
	}

	// POST /api/auth/spotify with mode=refresh when authenticated without refresh token also returns 401 and flags token_expired.
	if err := sp.InjectToken(context.Background(), "access-only-tok", "", 3600); err != nil {
		t.Fatalf("InjectToken failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/spotify", strings.NewReader(`{"mode":"refresh"}`))
	req.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when no refresh token stored, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if !sp.Status().TokenExpired {
		t.Fatalf("expected Status().TokenExpired=true after refresh without refresh_token")
	}
}

func TestSpotifyDisconnectAndReconnectEndpoints(t *testing.T) {
	sink := audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, true)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	worker := audio.NewAnalysisWorker(audio.NewSynthDemoSource(), audio.NewAnalyzer())
	sp := spotifyclient.NewManager("")
	ctrl := dj.NewController(audio.NewMixerAdapter(context.Background(), mixer), audio.NewAnalysisAdapter(worker), sp)
	srv := New(ctrl, sp, audio.NewMonitorHub())

	if err := sp.InjectTokenWithClient(context.Background(), "tok-123", "ref-123", "saved-client-id", "", 3600); err != nil {
		t.Fatalf("InjectTokenWithClient failed: %v", err)
	}
	if !sp.Status().Authenticated {
		t.Fatalf("expected authenticated before disconnect")
	}

	// 1. Disconnect without forgetting credentials keeps client_id for 1-click reconnect.
	disRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(disRec, httptest.NewRequest(http.MethodPost, "/api/auth/spotify/disconnect", strings.NewReader(`{}`)))
	if disRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/spotify/disconnect returned %d body=%s", disRec.Code, disRec.Body.String())
	}
	if sp.Status().Authenticated || sp.Status().ClientID != "saved-client-id" {
		t.Fatalf("unexpected auth status after disconnect: %+v", sp.Status())
	}

	// 2. Reconnect with empty payload reuses saved client_id and sets show_dialog=true.
	reconnRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(reconnRec, httptest.NewRequest(http.MethodPost, "/api/auth/spotify/reconnect", strings.NewReader(`{}`)))
	if reconnRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/spotify/reconnect returned %d body=%s", reconnRec.Code, reconnRec.Body.String())
	}
	var reconnBody map[string]any
	if err := json.NewDecoder(reconnRec.Body).Decode(&reconnBody); err != nil {
		t.Fatalf("decode reconnect response: %v", err)
	}
	authURL, _ := reconnBody["auth_url"].(string)
	if reconnBody["show_dialog"] != true ||
		!strings.Contains(authURL, "show_dialog=true") ||
		!strings.Contains(authURL, "client_id=saved-client-id") ||
		!strings.Contains(authURL, "code_challenge_method=S256") {
		t.Fatalf("unexpected reconnect response: %+v", reconnBody)
	}

	// 3. Disconnect with forget_credentials=true clears saved client_id.
	forgetRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(forgetRec, httptest.NewRequest(http.MethodPost, "/api/auth/spotify/disconnect", strings.NewReader(`{"forget_credentials":true}`)))
	if forgetRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/spotify/disconnect(forget) returned %d body=%s", forgetRec.Code, forgetRec.Body.String())
	}
	if sp.Status().ClientID != "" {
		t.Fatalf("expected empty ClientID after forget_credentials=true, got %q", sp.Status().ClientID)
	}

	// 4. Reconnect after forgetting credentials returns 400.
	reconnErrRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(reconnErrRec, httptest.NewRequest(http.MethodPost, "/api/auth/spotify/reconnect", strings.NewReader(`{}`)))
	if reconnErrRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when reconnecting without client_id, got %d body=%s", reconnErrRec.Code, reconnErrRec.Body.String())
	}
}
