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
		showVersion   = flag.Bool("version", false, "Print version and exit")
		addr          = flag.String("addr", envOrDefault("RAKDAN_ADDR", "AUTODJ_ADDR", ":8080"), "HTTP listen address (e.g. :8080)")
		outputMode    = flag.String("output", envOrDefault("RAKDAN_OUTPUT", "AUTODJ_OUTPUT", "null"), "Audio output backend: 'alsa' (Raspberry Pi speakers) or 'null' (headless/browser monitor)")
		alsaDevice    = flag.String("alsa-device", envOrDefault("RAKDAN_ALSA_DEVICE", "AUTODJ_ALSA_DEVICE", "default"), "ALSA output device when -output=alsa")
		librespotPipe = flag.String("librespot-pipe", envOrDefault("RAKDAN_LIBRESPOT_PIPE", "AUTODJ_LIBRESPOT_PIPE", ""), "Path to librespot raw PCM FIFO pipe (librespot --backend pipe)")
		alsaLoopback  = flag.String("alsa-loopback", envOrDefault("RAKDAN_ALSA_LOOPBACK", "AUTODJ_ALSA_LOOPBACK", ""), "ALSA loopback capture device (e.g. hw:Loopback,1,0)")
		localAudioDir = flag.String("local-dir", envOrDefault("RAKDAN_LOCAL_DIR", "AUTODJ_LOCAL_DIR", ""), "Optional local folder containing .wav/.mp3/.flac tracks")
		tokenFile     = flag.String("token-file", envOrDefault("RAKDAN_TOKEN_FILE", "AUTODJ_TOKEN_FILE", ".spotify_token.json"), "Optional JSON path for persisting runtime Spotify tokens (empty disables disk write)")
		recordWAV     = flag.String("record-wav", envOrDefault("RAKDAN_RECORD_WAV", "AUTODJ_RECORD_WAV", ""), "Optional path to record live master DJ mix as a .wav file")
		synthFallback = flag.Bool("synth-fallback", true, "Fallback to procedural electronic synth PCM when librespot/local files are unavailable")
		autoDemo      = flag.Bool("demo", envBoolOrDefault("RAKDAN_DEMO", "AUTODJ_DEMO", false), "Automatically load and play the built-in Demo Electronic Party Set on startup")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("rakdan-automati %s\n", version)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. Configure PCM TrackSource pipeline (Local -> Librespot Capture -> Synth Fallback).
	source := &audio.CompositeSource{
		Local: &audio.LocalFileSource{Dir: *localAudioDir},
		Librespot: &audio.LibrespotCaptureSource{
			PipePath:       *librespotPipe,
			ALSALoopDevice: *alsaLoopback,
		},
		Synth:               audio.NewSynthDemoSource(),
		EnableSynthFallback: *synthFallback,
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

	// 3. Instantiate core concurrent goroutines: AnalysisWorker, AudioMixer, SpotifyManager, DJController.
	analyzer := audio.NewAnalyzer()
	worker := audio.NewAnalysisWorker(source, analyzer)
	mixer := audio.NewAudioMixer(audio.DefaultSampleRate, teeSink)
	spotifyMgr := spotifyclient.NewManager(*tokenFile)

	mixerAdapter := audio.NewMixerAdapter(ctx, mixer)
	analysisAdapter := audio.NewAnalysisAdapter(worker)
	controller := dj.NewController(mixerAdapter, analysisAdapter, spotifyMgr)

	go worker.Run(ctx)
	go mixer.Run(ctx)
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

	// 4. Start embedded HTTP/WebSocket Remote Server.
	srv := server.New(controller, spotifyMgr, monitorHub)
	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[server] Rakdan Automati Remote listening on http://localhost%s", *addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("[server] shutting down gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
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
