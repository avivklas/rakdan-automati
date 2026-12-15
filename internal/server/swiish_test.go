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
		"SWIISH_GATEWAY", "SWIISH_ORG", "SWIISH_DOMAIN",
		"SWIISH_NETWORK_ID", "SWIISH_APP_KEY", "SWIISH_AUTH_TOKEN",
		"SWIISH_OIDC_TOKEN", "SWIISH_OIDC_TOKEN_FILE",
		"SWIISH_TOKEN_URL", "SWIISH_CONSOLE_URL",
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

	// Auto-enabled when portal name + swk1. app key + org are set in SWIISH_* env vars.
	t.Setenv("SWIISH_ORG", "acme")
	t.Setenv("SWIISH_PORTAL_NAME", "my-dj")
	t.Setenv("SWIISH_APP_KEY", "swk1.secret")

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("expected auto-enabled, got enabled=%v err=%v", enabled, err)
	}
	if cfg.GatewayAddr != DefaultSwiishGateway || cfg.Scheme != "http" || cfg.Name != "my-dj" || cfg.Org != "acme" || cfg.NetworkID != "acme" {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}
	if cfg.AppKey != "swk1.secret" || cfg.AuthToken != "" {
		t.Fatalf("expected AppKey=swk1.secret and empty AuthToken, got AppKey=%q AuthToken=%q", cfg.AppKey, cfg.AuthToken)
	}
	if got := swiish.ResolveTokenURL(cfg.TokenURL, cfg.GatewayAddr); got != "https://console.swii.sh/auth/token" {
		t.Fatalf("expected default token exchange URL https://console.swii.sh/auth/token, got %q", got)
	}

	// Explicit SWIISH_NETWORK_ID overrides Org fallback while preserving Org.
	t.Setenv("SWIISH_NETWORK_ID", "party-net")
	cfg, enabled, err = BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("expected auto-enabled with explicit network, got enabled=%v err=%v", enabled, err)
	}
	if cfg.Org != "acme" || cfg.NetworkID != "party-net" {
		t.Fatalf("expected Org=acme and NetworkID=party-net, got %+v", cfg)
	}

	// Explicit Enabled=false overrides auto-enable.
	_, enabled, err = BuildSwiishClientConfig(SwiishOptions{Enabled: false, EnabledExplicit: true})
	if err != nil || enabled {
		t.Fatalf("expected explicit disable to override env, got enabled=%v err=%v", enabled, err)
	}
}

func TestBuildSwiishClientConfigAppKeyPromotionAndWorkloadAuth(t *testing.T) {
	clearSwiishEnv(t)

	// Passing swk1. in SWIISH_AUTH_TOKEN auto-promotes to AppKey.
	t.Setenv("SWIISH_ORG", "acme")
	t.Setenv("SWIISH_PORTAL_NAME", "my-dj")
	t.Setenv("SWIISH_AUTH_TOKEN", "swk1.legacy-env")
	t.Setenv("SWIISH_TOKEN_URL", "https://console.example.com/auth/token")

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("expected auto-enabled via swk1. in SWIISH_AUTH_TOKEN, got enabled=%v err=%v", enabled, err)
	}
	if cfg.AppKey != "swk1.legacy-env" || cfg.AuthToken != "" {
		t.Fatalf("expected swk1. promoted to AppKey, got AppKey=%q AuthToken=%q", cfg.AppKey, cfg.AuthToken)
	}
	if cfg.TokenURL != "https://console.example.com/auth/token" {
		t.Fatalf("expected TokenURL override, got %q", cfg.TokenURL)
	}

	// Explicit AppKey option overrides env and discards any swk1. in AuthToken.
	cfg, enabled, err = BuildSwiishClientConfig(SwiishOptions{
		Org:       "acme",
		Name:      "my-dj",
		AppKey:    "swk1.explicit",
		AuthToken: "swk1.ignored",
		TokenURL:  "https://override.local/auth/token",
	})
	if err != nil || !enabled {
		t.Fatalf("unexpected error: enabled=%v err=%v", enabled, err)
	}
	if cfg.AppKey != "swk1.explicit" || cfg.AuthToken != "" || cfg.TokenURL != "https://override.local/auth/token" {
		t.Fatalf("unexpected explicit AppKey config: %+v", cfg)
	}

	// OIDC workload token file also satisfies credentials check.
	clearSwiishEnv(t)
	t.Setenv("SWIISH_ORG", "acme")
	t.Setenv("SWIISH_PORTAL_NAME", "my-dj")
	t.Setenv("SWIISH_OIDC_TOKEN_FILE", "/var/run/secrets/token")

	cfg, enabled, err = BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("expected auto-enabled via OIDC token file, got enabled=%v err=%v", enabled, err)
	}
	if cfg.OIDCTokenFile != "/var/run/secrets/token" {
		t.Fatalf("expected OIDCTokenFile=/var/run/secrets/token, got %q", cfg.OIDCTokenFile)
	}
}

func TestBuildSwiishClientConfigMultitenantDomainAndPrecedence(t *testing.T) {
	clearSwiishEnv(t)

	t.Setenv("SWIISH_ORG", "acme")
	t.Setenv("SWIISH_DOMAIN", "acme.com")
	t.Setenv("SWIISH_PORTAL_NAME", "rakdan")
	t.Setenv("SWIISH_AUTH_TOKEN", "swt1.tok")

	cfg, enabled, err := BuildSwiishClientConfig(SwiishOptions{})
	if err != nil || !enabled {
		t.Fatalf("unexpected error: enabled=%v err=%v", enabled, err)
	}
	if cfg.Org != "acme" || cfg.NetworkID != "acme" || cfg.Domain != "acme.com" {
		t.Fatalf("unexpected multitenant fields: %+v", cfg)
	}
	if cfg.PortalTLS == nil || cfg.PortalTLS.SNI != "rakdan.acme.com" || cfg.PortalTLS.Enabled {
		t.Fatalf("expected derived PortalTLS SNI rakdan.acme.com with Enabled=false, got %+v", cfg.PortalTLS)
	}

	// Explicit SNI takes precedence over Domain, and already-qualified Name avoids double-appending.
	explicitSNI, _, err := BuildSwiishClientConfig(SwiishOptions{
		Enabled:         true,
		EnabledExplicit: true,
		Org:             "acme",
		Domain:          "acme.com",
		AuthToken:       "swt1.tok",
		Name:            "rakdan",
		TLSEnabled:      true,
		SNI:             "custom.acme.com",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if explicitSNI.PortalTLS == nil || !explicitSNI.PortalTLS.Enabled || explicitSNI.PortalTLS.SNI != "custom.acme.com" {
		t.Fatalf("unexpected explicit SNI PortalTLS: %+v", explicitSNI.PortalTLS)
	}

	qualified, _, err := BuildSwiishClientConfig(SwiishOptions{
		Enabled:         true,
		EnabledExplicit: true,
		Org:             "acme",
		Domain:          ".ACME.com",
		AuthToken:       "swt1.tok",
		Name:            "rakdan.acme.com",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if qualified.PortalTLS == nil || qualified.PortalTLS.SNI != "rakdan.acme.com" {
		t.Fatalf("expected already-qualified SNI rakdan.acme.com, got %+v", qualified.PortalTLS)
	}
}

func TestBuildSwiishClientConfigValidationAndOIDC(t *testing.T) {
	clearSwiishEnv(t)

	if _, _, err := BuildSwiishClientConfig(SwiishOptions{Enabled: true, EnabledExplicit: true}); err == nil {
		t.Fatal("expected error when Org and NetworkID are missing")
	}
	if _, _, err := BuildSwiishClientConfig(SwiishOptions{Enabled: true, EnabledExplicit: true, Org: "acme"}); err == nil {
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
		Org:                 "acme",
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
			name: "org_platform_portal",
			cfg:  swiish.Config{GatewayAddr: "edge.swii.sh:5858", Org: "acme", Name: "party-dj", Scheme: "http"},
			want: "https://party-dj.acme.swii.sh",
		},
		{
			name: "org_custom_domain_portal",
			cfg:  swiish.Config{GatewayAddr: "edge.swii.sh:5858", Org: "acme", Domain: "acme.com", Name: "party-dj", Scheme: "http"},
			want: "https://party-dj.acme.com",
		},
		{
			name: "org_custom_domain_qualified_name",
			cfg:  swiish.Config{GatewayAddr: "edge.swii.sh:5858", Org: "acme", Domain: "acme.com", Name: "party-dj.acme.com", Scheme: "http"},
			want: "https://party-dj.acme.com",
		},
		{
			name: "edge_subdomain_legacy",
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
			cfg:  swiish.Config{GatewayAddr: "swii.sh:5858", Org: "acme", Domain: "acme.com", Name: "party-dj", PortalTLS: &swiish.PortalTLSConfig{Enabled: true, SNI: "dj.example.com"}},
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
