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

	// 6. Verify runtime Spotify OAuth endpoint returns auth_url
	authRes := post("/api/auth/spotify", map[string]string{
		"mode":          "oauth",
		"client_id":     "test-client-id",
		"client_secret": "test-client-secret",
	})
	var authBody map[string]string
	_ = json.NewDecoder(authRes.Body).Decode(&authBody)
	authRes.Body.Close()
	if authRes.StatusCode != http.StatusOK || !strings.Contains(authBody["auth_url"], "accounts.spotify.com") {
		t.Fatalf("unexpected /api/auth/spotify response: status=%d body=%+v", authRes.StatusCode, authBody)
	}
}
