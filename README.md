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
- `internal/dj/` — Core domain types (`TrackMetadata`, `AudioSegment`, `MixPlan`, `TransitionStyle`, `PlaybackMode`, `CueStrategy`), bar-locked & element-aware `BuildMixPlanWithStrategy` (`party`, `keep_the_beat`, `mashup`, `conservative`), non-fade party transition selection (`bass_swap`, `drop_cut`, `vocal_overlay`, `filter_sweep`, `smooth_fade`), Camelot harmonic distance, queue traversal (`sequential`, `random`, `energy_sort`), and the central `Controller` goroutine.
- `internal/audio/` —
  - `fft.go` & `analyzer.go`: Pure-Go Radix-2 FFT, spectral flux onset detection, sub-0.02 BPM autocorrelation locking (90–160 BPM), Ellis dynamic programming beat-grid tracking, 4/4 bar downbeat ("The One") detection, Krumhansl-Schmuckler Camelot key estimation, gated perceptual loudness (`LoudnessDB`), and dedicated element separation (`BeatCurve`, `RhythmCurve`, `VocalCurve`, `MelodyCurve`) + structural segmentation (`low_energy`, `build`, `peak`, `outro`).
  - `eq.go` & `fx.go`: Real-time 3-band stereo DJ isolator EQ (`<250 Hz`, `250 Hz–2.5 kHz`, `>2.5 kHz`), Cytomic trapezoidal 2nd-order SVF bipolar resonant DJ filter (HPF/LPF), tempo-synced band-limited stereo ping-pong dub echo, perceptual auto-gain loudness matching, transparent C1 ceiling limiter, and element-aware non-fade party transition curves (`ComputePartyTransitionCurves`).
  - `mixer.go`: Real-time dual-deck `AudioMixer` with sample-accurate `MixPlan` triggering, BeatGrid 4/4 bar-downbeat phase alignment + micro-PLL drift lock, cubic Hermite tempo-matching ramp, resonant filter & dub echo processing, and transparent C1 soft-clipping master bus.
  - `source.go`: `LibrespotCaptureSource` (named pipe or ALSA loopback), `LocalFileSource` (WAV + ffmpeg), and `SynthDemoSource` (built-in 6-track electronic party set for immediate zero-hardware demo & testing).
  - `output.go`: Zero-CGo `ALSAOutput` (`aplay`), `WAVFileOutput` recorder, `ClockedNullSink`, and non-blocking `MonitorHub` for live browser audio monitoring (`/api/audio/monitor`).
- `internal/spotify/` — Runtime Spotify OAuth2 flow + direct Access/Refresh Token injection + optional JSON persistence + playlist fetching via `github.com/zmb3/spotify/v2`.
- `internal/server/` — REST & WebSocket server (`/`, `/callback`, `/api/auth/spotify`, `/api/ingress`, `/api/playlist/load`, `/api/mode`, `/api/strategy`, `/api/control/*`, `/ws/telemetry`, `/api/audio/monitor`) plus optional `swii.sh` public HTTPS SDK ingress.
- `web/` — Vanilla HTML5/CSS/JS tactile DJ remote embedded via `//go:embed`.
- `install.sh` & `deploy/` — 1-click Raspberry Pi installer, `systemd` unit, and `asound.conf` ALSA loopback guide.

## Public HTTPS Access via swii.sh (Zero Open Ports)

Rakdan Automati integrates directly with the [swii.sh](https://swii.sh) Go SDK ([`github.com/swii-sh/swii.sh-sdk-go`](https://github.com/swii-sh/swii.sh-sdk-go)) so your Raspberry Pi dials out over QUIC and exposes the Web Remote publicly at `https://<portal>.<org>.swii.sh` (or `https://<portal>.<domain>` on a verified custom domain) alongside your local LAN server (`:8080`).

### Quick Start (CLI / Environment Variables)

```bash
export RAKDAN_SWIISH=true
export SWIISH_GATEWAY=edge.swii.sh:5858     # default when RAKDAN_SWIISH=true
export SWIISH_ORG=my-org                   # serves https://rakdan.my-org.swii.sh
export SWIISH_APP_KEY=swk1....             # revocable swk1. app key (exchanged for short-lived swt1. tokens)
export SWIISH_PORTAL_NAME=rakdan

# Optional: protect the public portal with OIDC (or Auth Pole) at the swii.sh gateway
export SWIISH_OIDC_ISSUER=https://authpole.swii.sh/organizations/my-org
export SWIISH_OIDC_CLIENT_ID=rakdan

./bin/rakdan-automati -demo
```

Or pass flags to the 1-click Raspberry Pi installer (or edit `/etc/rakdan-automati/rakdan-automati.env` and restart `rakdan-automati`):

```bash
curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash -s -- \
  --swiish \
  --swiish-org my-org \
  --swiish-name rakdan \
  --swiish-app-key swk1....
```

- **App Keys (`swk1.`) & Token Exchange**: Set `SWIISH_APP_KEY=swk1....` (`-swiish-app-key` / `--swiish-app-key`). The SDK automatically exchanges the revocable `swk1.` app key at `POST /auth/token` (override with `SWIISH_TOKEN_URL` / `-swiish-token-url`) for short-lived `swt1.` session tokens on connect and reconnect. Passing a `swk1.` key in `SWIISH_AUTH_TOKEN` (`-swiish-token` / `--swiish-token`) is also auto-promoted to `AppKey`. OIDC workload tokens (`SWIISH_OIDC_TOKEN`, `SWIISH_OIDC_TOKEN_FILE`) and mTLS client certs (`SWIISH_AUTH_CERT` / `SWIISH_AUTH_KEY`) are also supported.
- **Organizations & Network ID**: `SWIISH_ORG` (`-swiish-org` / `--swiish-org`) scopes your portal to a multitenant organization (`https://<portal>.<org>.swii.sh`) and acts as the default for `SWIISH_NETWORK_ID` when `SWIISH_NETWORK_ID` is unset.
- **Authentication**: When `SWIISH_OIDC_ISSUER` (or `SWIISH_AUTHPOLE_*`) is configured, the `swii.sh` gateway enforces OIDC login and Rakdan Automati verifies the signed `swiish.RequestIdentity(r)` proof on every request without double-prompting for HTTP Basic Auth. When OIDC is not configured, the public listener falls back to `RAKDAN_AUTH_USER` / `RAKDAN_AUTH_PASS` Basic Auth if set.
- **Custom Domains**: Set `SWIISH_DOMAIN=example.com` (or `-swiish-domain example.com` / `--swiish-domain example.com`) to expose `https://<portal>.<domain>` (without the org slug, deriving `SNI` automatically), or set explicit `SWIISH_PORTAL_SNI=dj.example.com` (`-swiish-sni` / `--swiish-sni`). Add `SWIISH_PORTAL_TLS_ENABLED=true` (`-swiish-tls` / `--swiish-tls`) for automatic ACME TLS.
- **Direct Spotify OAuth Callback**: When opened over `https://<portal>.<org>.swii.sh` (or your custom domain), Spotify Setup automatically uses `https://<your-public-host>/callback` directly.

## Connect Spotify at Runtime (Trusted HTTPS Callback, Zero Pi TLS Needed)

Spotify requires `https://` redirect URIs and does not support direct username/password login against the Spotify Web API. Rakdan Automati supports **4 working methods** out of the box—open **Spotify Setup** in the Web Remote:

1. **Full Account — OAuth2 PKCE via Trusted GitHub Pages HTTPS Relay (Recommended)**:
   - Add `https://avivklas.github.io/rakdan-automati/callback.html` (or `https://<your-swiish-host>/callback` when using `swii.sh`) in your Spotify Developer Dashboard → **Redirect URIs**.
   - Paste your Spotify **Client ID** (Client Secret is optional with PKCE `S256`) and click **Authorize with Spotify**.
   - After you approve, the static GitHub Pages callback runs 100% locally in your browser and automatically redirects straight back to your Raspberry Pi `/callback`—giving you full access to browse and select all your **private**, collaborative, and public playlists!
2. **Quick Connect — Public Playlists (App Key Only)**:
   - Uses OAuth2 **Client Credentials** (`Client ID` + `Client Secret`). No browser login needed, but can only load public playlists by URI.
3. **Built-in HTTPS (`--tls` / `RAKDAN_TLS=true`)**:
   - Install with `curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash -s -- --tls` to auto-generate a self-signed TLS cert on `:8443` and use `https://<pi-ip>:8443/callback` directly.
4. **Direct Token Injection**:
   - Paste an existing OAuth Access Token (+ optional Refresh Token) directly.

### Optional Web Remote Username & Password

To lock the Web Remote UI behind HTTP Basic Auth on a shared Wi-Fi network, uncomment these lines in `/etc/rakdan-automati/rakdan-automati.env` and restart the service:

```bash
RAKDAN_AUTH_USER=dj
RAKDAN_AUTH_PASS=your-password
```

### Spotify Speaker Visibility & Privacy (`Rakdan Automati` in Spotify App)

By default (`RAKDAN_LIBRESPOT_DISCOVERY=true`), `rakdan-librespot` keeps LAN/mDNS Zeroconf discovery enabled (and ensures `avahi-daemon` is active) so `"Rakdan Automati"` reliably appears in your Spotify app's **Devices** menu on the same Wi-Fi network.

- **Re-pair a different Spotify account:**
  Tap `"Rakdan Automati"` in the Spotify app on the desired account, or clear cached credentials and restart:
  ```bash
  sudo rm -f /var/lib/rakdan-automati/librespot-cache/credentials.json
  sudo systemctl restart rakdan-librespot
  ```
- **Optional private mode (hide speaker from LAN discovery after pairing):** pass `--private-speaker` to `install.sh` or set `RAKDAN_LIBRESPOT_DISCOVERY=false` in `/etc/rakdan-automati/rakdan-automati.env` and run `sudo systemctl restart rakdan-librespot`. Note that disabling LAN discovery (`--disable-discovery`) can hide the speaker from idle Spotify Connect discovery on some networks/accounts; set it back to `true` if `"Rakdan Automati"` disappears from the Spotify app.

## Local Development & Building

```bash
make run-demo           # Run locally with built-in Demo Electronic Party Set
make test-race          # Run full unit & integration test suite with race detector
make release-artifacts  # Build static arm64, armv7, armv6, amd64 binaries + checksums.txt
```
