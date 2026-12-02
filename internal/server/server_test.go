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
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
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
	mixDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(mixDeadline) {
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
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
