package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rakdan-automati/internal/audio"
	"rakdan-automati/internal/dj"
	"rakdan-automati/internal/server"
	spotifyclient "rakdan-automati/internal/spotify"
)

var version = "dev"

func main() {
	var (
		showVersion         = flag.Bool("version", false, "Print version and exit")
		addr                = flag.String("addr", envOrDefault("RAKDAN_ADDR", "AUTODJ_ADDR", ":8080"), "HTTP listen address (e.g. :8080)")
		outputMode          = flag.String("output", envOrDefault("RAKDAN_OUTPUT", "AUTODJ_OUTPUT", "null"), "Audio output backend: 'alsa' (Raspberry Pi speakers) or 'null' (headless/browser monitor)")
		alsaDevice          = flag.String("alsa-device", envOrDefault("RAKDAN_ALSA_DEVICE", "AUTODJ_ALSA_DEVICE", "default"), "ALSA output device when -output=alsa")
		alsaCard            = flag.String("alsa-card", envOrDefault("RAKDAN_ALSA_CARD", "AUTODJ_ALSA_CARD", ""), "Optional ALSA card index/name for Raspberry Pi system volume (empty auto-detects)")
		alsaControl         = flag.String("alsa-control", envOrDefault("RAKDAN_ALSA_CONTROL", "AUTODJ_ALSA_CONTROL", ""), "Optional ALSA mixer control name for system volume (e.g. Headphone, PCM, Master)")
		librespotPipe       = flag.String("librespot-pipe", envOrDefault("RAKDAN_LIBRESPOT_PIPE", "AUTODJ_LIBRESPOT_PIPE", ""), "Path to librespot raw PCM FIFO pipe (librespot --backend pipe)")
		alsaLoopback        = flag.String("alsa-loopback", envOrDefault("RAKDAN_ALSA_LOOPBACK", "AUTODJ_ALSA_LOOPBACK", ""), "ALSA loopback capture device (e.g. hw:Loopback,1,0)")
		localAudioDir       = flag.String("local-dir", envOrDefault("RAKDAN_LOCAL_DIR", "AUTODJ_LOCAL_DIR", ""), "Optional local folder containing .wav/.mp3/.flac tracks")
		tokenFile           = flag.String("token-file", envOrDefault("RAKDAN_TOKEN_FILE", "AUTODJ_TOKEN_FILE", ".spotify_token.json"), "Optional JSON path for persisting runtime Spotify tokens (empty disables disk write)")
		recordWAV           = flag.String("record-wav", envOrDefault("RAKDAN_RECORD_WAV", "AUTODJ_RECORD_WAV", ""), "Optional path to record live master DJ mix as a .wav file")
		synthFallback       = flag.Bool("synth-fallback", envBoolOrDefault("RAKDAN_SYNTH_FALLBACK", "AUTODJ_SYNTH_FALLBACK", true), "Fallback to procedural electronic synth PCM when librespot/local files are unavailable")
		autoDemo            = flag.Bool("demo", envBoolOrDefault("RAKDAN_DEMO", "AUTODJ_DEMO", false), "Automatically load and play the built-in Demo Electronic Party Set on startup")
		enableTLS           = flag.Bool("tls", envBoolOrDefault("RAKDAN_TLS", "AUTODJ_TLS", false), "Enable HTTPS with auto-generated self-signed TLS cert (allows https://<pi-ip>/callback in Spotify)")
		tlsCert             = flag.String("tls-cert", envOrDefault("RAKDAN_TLS_CERT", "AUTODJ_TLS_CERT", "tls.crt"), "TLS certificate path when -tls is enabled")
		tlsKey              = flag.String("tls-key", envOrDefault("RAKDAN_TLS_KEY", "AUTODJ_TLS_KEY", "tls.key"), "TLS private key path when -tls is enabled")
		authUser            = flag.String("auth-user", envOrDefault("RAKDAN_AUTH_USER", "AUTODJ_AUTH_USER", ""), "Optional HTTP Basic Auth username to protect the Web Remote UI")
		authPass            = flag.String("auth-pass", envOrDefault("RAKDAN_AUTH_PASS", "AUTODJ_AUTH_PASS", ""), "Optional HTTP Basic Auth password to protect the Web Remote UI")
		cueStrategy         = flag.String("strategy", envOrDefault("RAKDAN_STRATEGY", "AUTODJ_STRATEGY", "party"), "Auto cue-in/out & mix strategy: 'party' (BPM/bar/element-aware club DJ), 'keep_the_beat', 'mashup', or 'conservative'")
		swiishEnabled       = flag.Bool("swiish", envBoolOrDefault("RAKDAN_SWIISH", "AUTODJ_SWIISH", false), "Expose the Web Remote publicly over HTTPS via swii.sh alongside the LAN server")
		swiishGateway       = flag.String("swiish-gateway", "", "swii.sh gateway QUIC address (env: SWIISH_GATEWAY, default: edge.swii.sh:5858)")
		swiishOrg           = flag.String("swiish-org", "", "swii.sh multitenant organization slug, e.g. 'acme' for <name>.acme.swii.sh (env: SWIISH_ORG)")
		swiishDomain        = flag.String("swiish-domain", "", "swii.sh verified organization custom domain, e.g. 'acme.com' for <name>.acme.com (env: SWIISH_DOMAIN)")
		swiishNetwork       = flag.String("swiish-network", "", "swii.sh overlay network / organization realm ID (env: SWIISH_NETWORK_ID, defaults to SWIISH_ORG)")
		swiishAppKey        = flag.String("swiish-app-key", "", "swii.sh revocable swk1. app key exchanged automatically for short-lived swt1. tokens (env: SWIISH_APP_KEY)")
		swiishToken         = flag.String("swiish-token", "", "swii.sh swk1. app key or legacy/short-lived swt1. capability token (env: SWIISH_AUTH_TOKEN)")
		swiishTokenURL      = flag.String("swiish-token-url", "", "swii.sh token exchange URL override for swk1. / OIDC workload auth (env: SWIISH_TOKEN_URL)")
		swiishOIDCToken     = flag.String("swiish-oidc-token", "", "OIDC workload JWT for swii.sh token exchange (env: SWIISH_OIDC_TOKEN)")
		swiishOIDCTokenFile = flag.String("swiish-oidc-token-file", "", "Path to rotating OIDC workload JWT file for swii.sh token exchange (env: SWIISH_OIDC_TOKEN_FILE)")
		swiishCert          = flag.String("swiish-cert", "", "swii.sh client mTLS certificate path (env: SWIISH_AUTH_CERT)")
		swiishKey           = flag.String("swiish-key", "", "swii.sh client mTLS private key path (env: SWIISH_AUTH_KEY)")
		swiishCA            = flag.String("swiish-ca", "", "swii.sh CA certificate bundle path (env: SWIISH_AUTH_CA)")
		swiishScheme        = flag.String("swiish-scheme", "", "swii.sh portal scheme (default: http, env: SWIISH_SCHEME)")
		swiishName          = flag.String("swiish-name", "", "swii.sh public portal name (env: SWIISH_PORTAL_NAME)")
		swiishTLS           = flag.Bool("swiish-tls", false, "Request an automatic ACME certificate on swii.sh (env: SWIISH_PORTAL_TLS_ENABLED)")
		swiishSNI           = flag.String("swiish-sni", "", "Explicit custom public hostname / SNI for swii.sh, overrides -swiish-domain (env: SWIISH_PORTAL_SNI)")
		swiishInsecure      = flag.Bool("swiish-insecure", false, "Skip swii.sh gateway TLS verification (env: SWIISH_INSECURE_SKIP_VERIFY)")
		swiishOIDCIssuer    = flag.String("swiish-oidc-issuer", "", "OIDC issuer URL to require login on the public swii.sh portal (env: SWIISH_OIDC_ISSUER)")
		swiishOIDCClientID  = flag.String("swiish-oidc-client-id", "", "OIDC client ID for swii.sh (env: SWIISH_OIDC_CLIENT_ID)")
		swiishOIDCSecret    = flag.String("swiish-oidc-client-secret", "", "OIDC client secret for swii.sh (env: SWIISH_OIDC_CLIENT_SECRET)")
		swiishOIDCScopes    = flag.String("swiish-oidc-scopes", "", "Comma-separated OIDC scopes for swii.sh (env: SWIISH_OIDC_SCOPES)")
		swiishOIDCRedirect  = flag.String("swiish-oidc-redirect-url", "", "OIDC redirect URL override for swii.sh (env: SWIISH_OIDC_REDIRECT_URL)")
		swiishOIDCIDP       = flag.String("swiish-oidc-idp", "", "Optional upstream IDP hint for swii.sh OIDC (env: SWIISH_OIDC_IDP)")
		swiishAPURL         = flag.String("swiish-authpole-url", "", "Auth Pole base URL for swii.sh OIDC provisioning (env: SWIISH_AUTHPOLE_URL)")
		swiishAPOrg         = flag.String("swiish-authpole-org", "", "Auth Pole organization ID (env: SWIISH_AUTHPOLE_ORG)")
		swiishAPAdminToken  = flag.String("swiish-authpole-admin-token", "", "Auth Pole admin token (env: SWIISH_AUTHPOLE_ADMIN_TOKEN)")
		swiishAPAccessToken = flag.String("swiish-authpole-access-token", "", "Auth Pole access token (env: SWIISH_AUTHPOLE_ACCESS_TOKEN)")
		swiishAPClientID    = flag.String("swiish-authpole-client-id", "", "Pre-provisioned Auth Pole client ID (env: SWIISH_AUTHPOLE_CLIENT_ID)")
		swiishAPClientSec   = flag.String("swiish-authpole-client-secret", "", "Pre-provisioned Auth Pole client secret (env: SWIISH_AUTHPOLE_CLIENT_SECRET)")
		swiishAPIDP         = flag.String("swiish-authpole-idp", "", "Auth Pole IDP hint (env: SWIISH_AUTHPOLE_IDP)")
		swiishAPAllowedIDPs = flag.String("swiish-authpole-allowed-idps", "", "Comma-separated allowed IDPs for Auth Pole (env: SWIISH_AUTHPOLE_ALLOWED_IDPS)")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("rakdan-automati %s\n", version)
		return
	}

	explicitFlags := map[string]bool{}
	flag.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	_, hasEnvSwiish := os.LookupEnv("RAKDAN_SWIISH")
	_, hasEnvLegacySwiish := os.LookupEnv("AUTODJ_SWIISH")
	_, hasEnvSwiishTLS := os.LookupEnv("SWIISH_PORTAL_TLS_ENABLED")
	_, hasEnvSwiishInsecure := os.LookupEnv("SWIISH_INSECURE_SKIP_VERIFY")

	swiishCfg, useSwiish, err := server.BuildSwiishClientConfig(server.SwiishOptions{
		Enabled:              *swiishEnabled,
		EnabledExplicit:      explicitFlags["swiish"] || hasEnvSwiish || hasEnvLegacySwiish,
		GatewayAddr:          *swiishGateway,
		Org:                  *swiishOrg,
		Domain:               *swiishDomain,
		NetworkID:            *swiishNetwork,
		AppKey:               *swiishAppKey,
		AuthToken:            *swiishToken,
		OIDCToken:            *swiishOIDCToken,
		OIDCTokenFile:        *swiishOIDCTokenFile,
		TokenURL:             *swiishTokenURL,
		AuthCert:             *swiishCert,
		AuthKey:              *swiishKey,
		AuthCA:               *swiishCA,
		Scheme:               *swiishScheme,
		Name:                 *swiishName,
		TLSEnabled:           *swiishTLS,
		TLSEnabledExplicit:   explicitFlags["swiish-tls"] || hasEnvSwiishTLS,
		SNI:                  *swiishSNI,
		InsecureSkipVerify:   *swiishInsecure,
		InsecureExplicit:     explicitFlags["swiish-insecure"] || hasEnvSwiishInsecure,
		OIDCIssuer:           *swiishOIDCIssuer,
		OIDCClientID:         *swiishOIDCClientID,
		OIDCClientSecret:     *swiishOIDCSecret,
		OIDCScopes:           *swiishOIDCScopes,
		OIDCRedirectURL:      *swiishOIDCRedirect,
		OIDCIDP:              *swiishOIDCIDP,
		AuthPoleURL:          *swiishAPURL,
		AuthPoleOrg:          *swiishAPOrg,
		AuthPoleAdminToken:   *swiishAPAdminToken,
		AuthPoleAccessToken:  *swiishAPAccessToken,
		AuthPoleClientID:     *swiishAPClientID,
		AuthPoleClientSecret: *swiishAPClientSec,
		AuthPoleIDP:          *swiishAPIDP,
		AuthPoleAllowedIDPs:  *swiishAPAllowedIDPs,
	})
	if err != nil {
		log.Fatalf("swiish configuration error: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	spotifyMgr := spotifyclient.NewManager(*tokenFile)
	go spotifyMgr.RunAutoRefresh(ctx)

	// 1. Configure PCM TrackSource pipeline (Local -> Librespot Pipe/Loopback Spotify Decoder -> Synth Fallback).
	source := &audio.CompositeSource{
		Local: &audio.LocalFileSource{Dir: *localAudioDir},
		Librespot: &audio.LibrespotCaptureSource{
			PipePath:       *librespotPipe,
			ALSALoopDevice: *alsaLoopback,
			Player:         spotifyMgr,
			DeviceHint:     "rakdan",
		},
		Synth:               audio.NewSynthDemoSource(),
		EnableSynthFallback: *synthFallback,
	}
	if *librespotPipe != "" {
		log.Printf("[audio] Spotify DSP pipe decoder enabled on %s (full FFT analysis + beatmatched mixing)", *librespotPipe)
		go source.Librespot.StartPipeKeeper(ctx)
	}

	// 2. Configure OutputSink (ALSA hardware or ClockedNull + Live Browser Monitor Hub + optional WAV recorder).
	var primarySink audio.OutputSink
	switch *outputMode {
	case "alsa":
		log.Printf("[audio] using ALSA speaker output on device %q", *alsaDevice)
		primarySink = audio.NewALSAOutput(*alsaDevice, audio.DefaultSampleRate, audio.DefaultChannels)
	default:
		log.Printf("[audio] using real-time virtual output (attach speakers with -output=alsa or listen via Live Monitor)")
		primarySink = audio.NewClockedNullSink(audio.DefaultSampleRate, audio.DefaultChannels, false)
	}

	monitorHub := audio.NewMonitorHub()
	var recorder audio.OutputSink
	if *recordWAV != "" {
		rec, err := audio.NewWAVFileOutput(*recordWAV, audio.DefaultSampleRate, audio.DefaultChannels)
		if err != nil {
			log.Fatalf("failed to open -record-wav %q: %v", *recordWAV, err)
		}
		log.Printf("[audio] recording master mix to %s", *recordWAV)
		recorder = rec
	}

	teeSink := &audio.TeeSink{
		Primary:  primarySink,
		Monitor:  monitorHub,
		Recorder: recorder,
	}

	// 3. Instantiate core concurrent goroutines: AnalysisWorker, AudioMixer, SpotifyManager, SystemVolume, DJController.
	analyzer := audio.NewAnalyzer()
	worker := audio.NewAnalysisWorker(source, analyzer)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, teeSink)
	sysVol := audio.NewLinuxSystemVolume(*alsaCard, *alsaControl)
	if svSt := sysVol.Status(); svSt.Available {
		log.Printf("[audio] Raspberry Pi system mixer detected: %s (%s) @ %d%%", svSt.Control, svSt.Backend, svSt.VolumePercent)
	}

	mixerAdapter := audio.NewMixerAdapter(ctx, mixer)
	analysisAdapter := audio.NewAnalysisAdapter(worker)
	controller := dj.NewController(mixerAdapter, analysisAdapter, spotifyMgr)
	controller.SetStrategy(dj.ParseCueStrategy(*cueStrategy))
	preferLocalSource := *localAudioDir != "" || *librespotPipe != "" || *alsaLoopback != ""
	controller.SetSpotifyPlayer(spotifyMgr, preferLocalSource)
	controller.SetSystemVolumeProvider(sysVol)

	go worker.Run(ctx)
	go mixer.Run(ctx)
	go sysVol.RunRefreshLoop(ctx, 3*time.Second)
	go controller.Run(ctx)

	if *autoDemo {
		go func() {
			if err := controller.SendCommand(ctx, dj.Command{
				Type:         dj.CmdLoadPlaylist,
				PlaylistName: "Demo Electronic Party Set",
				PlaylistURI:  "demo:party",
				Tracks:       audio.DemoPartyPlaylist(),
				Mode:         dj.ModeSequential,
			}); err != nil {
				log.Printf("[demo] failed to auto-load demo set: %v", err)
			}
		}()
	}

	// 4. Start embedded HTTP/HTTPS + WebSocket Remote Server (LAN + optional swii.sh public ingress).
	srv := server.New(controller, spotifyMgr, monitorHub)
	srv.SetSystemVolume(sysVol)
	if useSwiish {
		srv.SetPublicURL(server.FormatSwiishPublicURL(swiishCfg))
	}

	handler := server.WrapBasicAuth(srv.Handler(), *authUser, *authPass)
	if *authUser != "" && *authPass != "" {
		log.Printf("[server] Web Remote Basic Auth enabled for user %q", *authUser)
	}

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if *enableTLS {
			if err := server.EnsureSelfSignedCert(*tlsCert, *tlsKey); err != nil {
				log.Fatalf("tls setup error: %v", err)
			}
			log.Printf("[server] Rakdan Automati Remote listening on https://localhost%s (cert=%s)", *addr, *tlsCert)
			if err := httpServer.ListenAndServeTLS(*tlsCert, *tlsKey); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("https server error: %v", err)
			}
			return
		}
		log.Printf("[server] Rakdan Automati Remote listening on http://localhost%s", *addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	var swiishDone chan struct{}
	if useSwiish {
		swiishDone = make(chan struct{})
		publicURL := server.FormatSwiishPublicURL(swiishCfg)
		authMode := server.SwiishAuthMode(swiishCfg, *authUser, *authPass)
		if swiishCfg.Org != "" {
			log.Printf("[swiish] exposing Web Remote publicly at %s (gateway=%s, org=%s, network=%s, auth=%s)",
				publicURL, swiishCfg.GatewayAddr, swiishCfg.Org, swiishCfg.NetworkID, authMode)
		} else {
			log.Printf("[swiish] exposing Web Remote publicly at %s (gateway=%s, network=%s, auth=%s)",
				publicURL, swiishCfg.GatewayAddr, swiishCfg.NetworkID, authMode)
		}
		if authMode == "open" {
			log.Printf("[swiish] WARNING: public portal has no OIDC or Basic Auth configured; consider setting SWIISH_OIDC_ISSUER / SWIISH_AUTHPOLE_* or RAKDAN_AUTH_USER/PASS")
		}
		swiishHandler := server.WrapSwiishHandler(srv.Handler(), swiishCfg, *authUser, *authPass)
		go func() {
			defer close(swiishDone)
			_ = server.RunSwiishWithRetry(ctx, swiishCfg, swiishHandler, nil)
		}()
	}

	<-ctx.Done()
	log.Printf("[server] shutting down gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	if swiishDone != nil {
		select {
		case <-swiishDone:
		case <-shutdownCtx.Done():
		}
	}
}

func envOrDefault(key, legacyKey, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	if v := os.Getenv(legacyKey); v != "" {
		return v
	}
	return fallback
}

func envBoolOrDefault(key, legacyKey string, fallback bool) bool {
	raw := os.Getenv(key)
	if raw == "" {
		raw = os.Getenv(legacyKey)
	}
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
