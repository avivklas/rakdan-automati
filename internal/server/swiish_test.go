package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	swiish "github.com/swii-sh/swii.sh-sdk-go"
	"github.com/swii-sh/swii.sh-proto/pb"

	"rakdan-automati/internal/audio"
	"rakdan-automati/internal/dj"
	spotifyclient "rakdan-automati/internal/spotify"
)

func clearSwiishEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"RAKDAN_SWIISH", "AUTODJ_SWIISH",
		"SWIISH_GATEWAY", "SWIISH_NETWORK_ID", "SWIISH_AUTH_TOKEN",
		"SWIISH_AUTH_CERT", "SWIISH_AUTH_KEY", "SWIISH_AUTH_CA",
		"SWIISH_SCHEME", "SWIISH_PORTAL_NAME",
		"SWIISH_PORTAL_TLS_ENABLED", "SWIISH_PORTAL_SNI",
		"SWIISH_INSECURE_SKIP_VERIFY",
		"SWIISH_OIDC_ISSUER", "SWIISH_OIDC_CLIENT_ID", "SWIISH_OIDC_CLIENT_SECRET",
		"SWIISH_OIDC_SCOPES", "SWIISH_OIDC_REDIRECT_URL", "SWIISH_OIDC_IDP",
		"SWIISH_AUTHPOLE_URL", "SWIISH_AUTHPOLE_ORG", "SWIISH_AUTHPOLE_ADMIN_TOKEN",
		"SWIISH_AUTHPOLE_ACCESS_TOKEN", "SWIISH_AUTHPOLE_CLIENT_ID",
		"SWIISH_AUTHPOLE_CLIENT_SECRET", "SWIISH_AUTHPOLE_IDP", "SWIISH_AUTHPOLE_ALLOWED_IDPS",
	} {
		t.Setenv(k, "")
	}
}

func TestBuildSwiishClientConfigDisabledAndAutoEnable(t *testing.T) {
	clearSwiishEnv(t)

	// Disabled when nothing is set.
	_, enabled, err := BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || enabled {
		t.Fatalf("expected disabled with nil err, got enabled=%v err=%v", enabled, err)
	}

	// Auto-enabled when portal name + token + network are set in SWIISH_* env vars.
	t.Setenv("SWIISH_NETWORK_ID", "party-net")
	t.Setenv("SWIISH_PORTAL_NAME", "my-dj")
	t.Setenv("SWIISH_AUTH_TOKEN", "swt1.secret")

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("expected auto-enabled, got enabled=%v err=%v", enabled, err)
	}
	if cfg.GatewayAddr != DefaultSwiishGateway || cfg.Scheme != "http" || cfg.Name != "my-dj" || cfg.NetworkID != "party-net" {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}

	// Explicit Enabled=false overrides auto-enable.
	_, enabled, err = BuildSwiishClientConfig(SwiishOptions{Enabled: false, EnabledExplicit: true})
	if err != nil || enabled {
		t.Fatalf("expected explicit disable to override env, got enabled=%v err=%v", enabled, err)
	}
}

func TestBuildSwiishClientConfigValidationAndOIDC(t *testing.T) {
	clearSwiishEnv(t)

	if _, _, err := BuildSwiishClientConfig(SwiishOptions{Enabled: true, EnabledExplicit: true}); err == nil {
		t.Fatal("expected error when NetworkID is missing")
	}
	if _, _, err := BuildSwiishClientConfig(SwiishOptions{Enabled: true, EnabledExplicit: true, NetworkID: "net"}); err == nil {
		t.Fatal("expected error when Name is missing")
	}
	if _, _, err := BuildSwiishClientConfig(SwiishOptions{Enabled: true, EnabledExplicit: true, NetworkID: "net", Name: "dj"}); err == nil {
		t.Fatal("expected error when credentials are missing")
	}

	t.Setenv("SWIISH_GATEWAY", "env.gw:5858")
	t.Setenv("SWIISH_OIDC_ISSUER", "https://authpole.swii.sh/organizations/env")
	t.Setenv("SWIISH_OIDC_SCOPES", "openid, email, profile")

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{
		Enabled:         true,
		EnabledExplicit: true,
		GatewayAddr:     "custom.swii.sh:5858",
		NetworkID:       "dj-net",
		AuthToken:       "swt1.tok",
		Name:            "rakdan",
		TLSEnabled:      true,
		SNI:             "dj.example.com",
		OIDCClientID:    "rakdan-client",
	})
	if err != nil || !enabled {
		t.Fatalf("unexpected error: enabled=%v err=%v", enabled, err)
	}
	if cfg.GatewayAddr != "custom.swii.sh:5858" {
		t.Fatalf("expected explicit GatewayAddr to win over env, got %q", cfg.GatewayAddr)
	}
	if cfg.PortalTLS == nil || !cfg.PortalTLS.Enabled || cfg.PortalTLS.SNI != "dj.example.com" {
		t.Fatalf("unexpected PortalTLS: %+v", cfg.PortalTLS)
	}
	if cfg.OIDC == nil || cfg.OIDC.Issuer != "https://authpole.swii.sh/organizations/env" || cfg.OIDC.ClientID != "rakdan-client" {
		t.Fatalf("unexpected OIDC config: %+v", cfg.OIDC)
	}
	if len(cfg.OIDC.Scopes) != 3 || cfg.OIDC.Scopes[1] != "email" {
		t.Fatalf("unexpected OIDC scopes: %+v", cfg.OIDC.Scopes)
	}
}

func TestBuildSwiishClientConfigAuthPole(t *testing.T) {
	clearSwiishEnv(t)

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{
		Enabled:             true,
		EnabledExplicit:     true,
		NetworkID:           "dj-net",
		AuthToken:           "swt1.tok",
		Name:                "rakdan",
		AuthPoleOrg:         "acme",
		AuthPoleAdminToken:  "ap-admin",
		AuthPoleAllowedIDPs: "google, github",
	})
	if err != nil || !enabled {
		t.Fatalf("unexpected error: enabled=%v err=%v", enabled, err)
	}
	if cfg.AuthPole == nil || cfg.AuthPole.Organization != "acme" || cfg.AuthPole.AdminToken != "ap-admin" {
		t.Fatalf("unexpected AuthPole config: %+v", cfg.AuthPole)
	}
	if len(cfg.AuthPole.AllowedIDPs) != 2 || cfg.AuthPole.AllowedIDPs[0] != "google" || cfg.AuthPole.AllowedIDPs[1] != "github" {
		t.Fatalf("unexpected AuthPole AllowedIDPs: %+v", cfg.AuthPole.AllowedIDPs)
	}
}

func TestFormatSwiishPublicURL(t *testing.T) {
	cases := []struct {
		name string
		cfg  swiish.Config
		want string
	}{
		{
			name: "edge_subdomain",
			cfg:  swiish.Config{GatewayAddr: "edge.swii.sh:5858", Name: "party-dj", Scheme: "http"},
			want: "https://party-dj.swii.sh",
		},
		{
			name: "subdomain",
			cfg:  swiish.Config{GatewayAddr: "swii.sh:5858", Name: "party-dj", Scheme: "http"},
			want: "https://party-dj.swii.sh",
		},
		{
			name: "custom_sni",
			cfg:  swiish.Config{GatewayAddr: "swii.sh:5858", Name: "party-dj", PortalTLS: &swiish.PortalTLSConfig{Enabled: true, SNI: "dj.example.com"}},
			want: "https://dj.example.com",
		},
		{
			name: "fqdn_name",
			cfg:  swiish.Config{GatewayAddr: "127.0.0.1:5858", Name: "dj.local.test"},
			want: "https://dj.local.test",
		},
	}
	for _, tc := range cases {
		if got := FormatSwiishPublicURL(tc.cfg); got != tc.want {
			t.Errorf("%s: FormatSwiishPublicURL() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWrapSwiishHandlerOIDCAndBasicFallback(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isHTTPSRequest(r) {
			t.Error("expected isHTTPSRequest(r) to be true inside swiish handler")
		}
		w.WriteHeader(http.StatusOK)
	})

	// 1. OIDC configured: rejects missing identity proof with 401, allows verified proof without Basic Auth prompt.
	oidcCfg := swiish.Config{
		Scheme: "http",
		OIDC:   &swiish.OIDCConfig{Issuer: "https://authpole.swii.sh/organizations/acme", ClientID: "dj"},
	}
	if mode := SwiishAuthMode(oidcCfg, "dj", "secret"); mode != "oidc" {
		t.Fatalf("expected auth mode oidc, got %q", mode)
	}
	oidcHandler := WrapSwiishHandler(inner, oidcCfg, "dj", "secret")

	recNoProof := httptest.NewRecorder()
	oidcHandler.ServeHTTP(recNoProof, httptest.NewRequest(http.MethodGet, "/", nil))
	if recNoProof.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when OIDC identity proof is missing, got %d", recNoProof.Code)
	}

	reqWithProof := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWithProof = reqWithProof.WithContext(swiish.ContextWithProof(reqWithProof.Context(), &pb.StreamAuthorizationProof{
		SessionId:    "sess-1",
		TargetPortal: "http://party-dj",
		Client: &pb.ClientIdentity{
			UserId: "user-123",
			Realm:  "oidc",
			Claims: map[string]string{"email": "dj@example.com"},
		},
	}))
	recWithProof := httptest.NewRecorder()
	oidcHandler.ServeHTTP(recWithProof, reqWithProof)
	if recWithProof.Code != http.StatusOK {
		t.Fatalf("expected 200 with verified OIDC proof (no Basic Auth double prompt), got %d", recWithProof.Code)
	}

	// 2. No OIDC: falls back to HTTP Basic Auth when RAKDAN_AUTH_USER/PASS are set.
	noOIDCCfg := swiish.Config{Scheme: "http"}
	if mode := SwiishAuthMode(noOIDCCfg, "dj", "secret"); mode != "basic_auth" {
		t.Fatalf("expected auth mode basic_auth, got %q", mode)
	}
	basicHandler := WrapSwiishHandler(inner, noOIDCCfg, "dj", "secret")

	recUnauth := httptest.NewRecorder()
	basicHandler.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Basic Auth credentials, got %d", recUnauth.Code)
	}

	reqBasic := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBasic.SetBasicAuth("dj", "secret")
	recBasic := httptest.NewRecorder()
	basicHandler.ServeHTTP(recBasic, reqBasic)
	if recBasic.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Basic Auth credentials, got %d", recBasic.Code)
	}
}

func TestPublicHTTPSSpotifyCallbackAndIngressEndpoint(t *testing.T) {
	sink := audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, true)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, sink)
	worker := audio.NewAnalysisWorker(audio.NewSynthDemoSource(), audio.NewAnalyzer())
	sp := spotifyclient.NewManager("")
	ctrl := dj.NewController(audio.NewMixerAdapter(context.Background(), mixer), audio.NewAnalysisAdapter(worker), sp)

	srv := New(ctrl, sp, audio.NewMonitorHub())
	srv.SetPublicURL("https://party-dj.swii.sh")

	// Verify GET /api/ingress reports public URL.
	ingRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ingRec, httptest.NewRequest(http.MethodGet, "/api/ingress", nil))
	if ingRec.Code != http.StatusOK {
		t.Fatalf("GET /api/ingress status=%d", ingRec.Code)
	}
	var ingBody map[string]any
	_ = json.NewDecoder(ingRec.Body).Decode(&ingBody)
	if ingBody["swiish_enabled"] != true || ingBody["public_url"] != "https://party-dj.swii.sh" {
		t.Fatalf("unexpected /api/ingress body: %+v", ingBody)
	}

	// Verify Spotify OAuth uses https://party-dj.swii.sh/callback directly when served via swii.sh.
	swiishHandler := WrapSwiishHandler(srv.Handler(), swiish.Config{Scheme: "http"}, "", "")
	bodyBytes, _ := json.Marshal(map[string]string{
		"mode":      "oauth",
		"client_id": "test-client-id",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/spotify", bytes.NewReader(bodyBytes))
	req.Host = "party-dj.swii.sh"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	swiishHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/spotify status=%d body=%s", rec.Code, rec.Body.String())
	}
	var authBody map[string]any
	_ = json.NewDecoder(rec.Body).Decode(&authBody)
	gotRedirect, _ := authBody["redirect_url"].(string)
	gotAuthURL, _ := authBody["auth_url"].(string)
	if gotRedirect != "https://party-dj.swii.sh/callback" {
		t.Fatalf("expected direct swii.sh callback, got %q", gotRedirect)
	}
	if !strings.Contains(gotAuthURL, url.QueryEscape("https://party-dj.swii.sh/callback")) {
		t.Fatalf("expected auth_url to include swii.sh callback, got %q", gotAuthURL)
	}
}
