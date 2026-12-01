# Rakdan Automati

An autonomous, headless party DJ system written in Go for Raspberry Pi (and Linux). It fetches Spotify playlists, analyzes upcoming tracks on the fly using pure-Go FFT & RMS DSP (zero reliance on Spotify's deprecated Audio Features API), skips quiet intros/outros, and executes beatmatched, EQ bass-swap transitions while serving a mobile-friendly LAN Web Remote embedded directly into the Go binary (`//go:embed`).

## 1-Click Installation on Raspberry Pi (`systemd` Service)

Run this single command on your Raspberry Pi (supports Pi 5 / 4 / 3 / Zero 2 W / Zero on 64-bit or 32-bit OS, plus Linux x86_64):

```bash
curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash
```

To boot straight into the built-in Demo Electronic Party Set (no Spotify credentials required to test):

```bash
curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash -s -- --demo
```

The installer automatically:
1. Detects your Pi's CPU architecture (`arm64`, `armv7`, `armv6`, or `amd64`).
2. Downloads the matching static binary from the latest GitHub Release and verifies its SHA-256 checksum.
3. Creates a dedicated `rakdan` system user in the `audio` group and writes `/etc/rakdan-automati/rakdan-automati.env`.
4. Installs, enables, and starts `rakdan-automati.service` via `systemd` so it launches automatically on boot.

### Managing the Service on the Pi

```bash
sudo systemctl status rakdan-automati               # Check service status
sudo journalctl -u rakdan-automati -f               # Stream live logs
sudo nano /etc/rakdan-automati/rakdan-automati.env  # Edit port, ALSA device, or librespot pipe
sudo systemctl restart rakdan-automati              # Apply config changes

# Upgrade to the latest release (preserves config & Spotify tokens):
curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash

# Uninstall:
curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash -s -- --uninstall
```

Once installed, open `http://<raspberry-pi-ip>:8080` from any phone or laptop on your Wi-Fi network.

---

## Architecture

```text
[Web Remote UI] <──(HTTP / WebSocket / Live WAV)──> [Go HTTP Server]
                                                           │
                                                   (Command Channel)
                                                           ▼
                                                [Central DJ Controller]
                                                  /        │        \
                                                 /         │         \
                                   [Audio Engine]   [Analysis Worker]  [Spotify Client]
                                  (PCM Mixer/EQ)    (FFT / BPM / RMS)   (OAuth / Playlists)
```

### Project Layout

- `cmd/server/main.go` — Entrypoint wiring `AnalysisWorker`, `AudioMixer`, `DJController`, `SpotifyManager`, and the embedded HTTP/WebSocket server.
- `internal/dj/` — Core domain types (`TrackMetadata`, `AudioSegment`, `MixPlan`, `PlaybackMode`), `BuildMixPlan`, Camelot harmonic distance, queue traversal (`sequential`, `random`, `energy_sort`), and the central `Controller` goroutine.
- `internal/audio/` —
  - `fft.go` & `analyzer.go`: Pure-Go Radix-2 FFT, spectral flux onset detection, autocorrelation BPM locking (90–160 BPM), downbeat phase estimation, Krumhansl-Schmuckler Camelot key estimation, windowed RMS energy curves, structural segmentation (`low_energy`, `build`, `peak`, `outro`), and `OptimalCueIn`/`OptimalCueOut` discovery.
  - `eq.go`: Real-time 3-band stereo DJ isolator EQ (`<250 Hz`, `250 Hz–2.5 kHz`, `>2.5 kHz`) and midpoint bass-swap crossfade curves.
  - `mixer.go`: Real-time dual-deck `AudioMixer` with sample-accurate `MixPlan` triggering, downbeat-to-downbeat phase alignment, cubic Hermite tempo-matching ramp, EQ bass-swap crossfade, and soft-clipping master bus limiter.
  - `source.go`: `LibrespotCaptureSource` (named pipe or ALSA loopback), `LocalFileSource` (WAV + ffmpeg), and `SynthDemoSource` (built-in 6-track electronic party set for immediate zero-hardware demo & testing).
  - `output.go`: Zero-CGo `ALSAOutput` (`aplay`), `WAVFileOutput` recorder, `ClockedNullSink`, and non-blocking `MonitorHub` for live browser audio monitoring (`/api/audio/monitor`).
- `internal/spotify/` — Runtime Spotify OAuth2 flow + direct Access/Refresh Token injection + optional JSON persistence + playlist fetching via `github.com/zmb3/spotify/v2`.
- `internal/server/` — REST & WebSocket server (`/`, `/callback`, `/api/auth/spotify`, `/api/playlist/load`, `/api/mode`, `/api/control/*`, `/ws/telemetry`, `/api/audio/monitor`).
- `web/` — Vanilla HTML5/CSS/JS tactile DJ remote embedded via `//go:embed`.
- `install.sh` & `deploy/` — 1-click Raspberry Pi installer, `systemd` unit, and `asound.conf` ALSA loopback guide.

## Connect Spotify at Runtime (Works Without Plain HTTP Callbacks)

Spotify blocks plain `http://` LAN callback URLs (`http://<pi-ip>:8080/callback`) and does not support direct username/password login against the Spotify Web API. Rakdan Automati supports **4 working methods** out of the box—open **Spotify Setup** in the Web Remote:

1. **Quick Connect — Public Playlists (Zero Callback Needed, Recommended)**:
   - Uses OAuth2 **Client Credentials** (`Client ID` + `Client Secret` only).
   - No Redirect URI, no HTTPS, and no browser redirect required—works immediately for any public/shareable Spotify playlist.
2. **Full Account — OAuth2 PKCE (`http://127.0.0.1:8080/callback` + Paste-Back)**:
   - Register `http://127.0.0.1:8080/callback` in your Spotify Developer Dashboard (Spotify explicitly permits HTTP on the `127.0.0.1` loopback literal).
   - Client Secret is optional with PKCE `S256`. Click **Open Spotify Login**, approve in the new tab, then copy the `http://127.0.0.1:8080/callback?code=...` URL from your browser's address bar and paste it into Step 2 in the Web Remote.
3. **Built-in HTTPS (`--tls` / `RAKDAN_TLS=true`)**:
   - Install with `curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash -s -- --tls` (or set `RAKDAN_TLS=true` in `/etc/rakdan-automati/rakdan-automati.env`).
   - Auto-generates a self-signed ECDSA TLS certificate for your Pi's LAN IP so you can register `https://<pi-ip>:8443/callback` directly in Spotify.
4. **Direct Token Injection**:
   - Paste an existing OAuth Access Token (+ optional Refresh Token) directly.

### Optional Web Remote Username & Password

To lock the Web Remote UI behind HTTP Basic Auth on a shared Wi-Fi network, uncomment these lines in `/etc/rakdan-automati/rakdan-automati.env` and restart the service:

```bash
RAKDAN_AUTH_USER=dj
RAKDAN_AUTH_PASS=your-password
```

## Local Development & Building

```bash
make run-demo           # Run locally with built-in Demo Electronic Party Set
make test-race          # Run full unit & integration test suite with race detector
make release-artifacts  # Build static arm64, armv7, armv6, amd64 binaries + checksums.txt
```
