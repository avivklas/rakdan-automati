#!/usr/bin/env bash
set -euo pipefail

# Rakdan Automati (Autonomous Party DJ System) — 1-Click Raspberry Pi / Linux Installer
# Downloads the matching prebuilt binary from the latest GitHub Release,
# verifies its SHA-256 checksum, and installs it as a systemd service.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/avivklas/rakdan-automati/main/install.sh | sudo bash
#
# Options (pass after `-s --`):
#   --demo                    Start automatically in Demo Party Set mode on boot
#   --tls                     Enable built-in HTTPS (auto-generated self-signed TLS cert on :8443)
#   --swiish                  Expose Web Remote publicly over HTTPS via swii.sh
#   --swiish-org ORG          swii.sh organization slug (e.g. acme -> https://my-dj.acme.swii.sh)
#   --swiish-domain DOMAIN    Verified org custom domain (e.g. acme.com -> https://my-dj.acme.com)
#   --swiish-name NAME        swii.sh portal name (e.g. my-dj)
#   --swiish-network ID       swii.sh overlay network / realm ID (defaults to --swiish-org)
#   --swiish-app-key KEY      swii.sh revocable swk1. app key (recommended)
#   --swiish-token TOKEN      swii.sh swk1. app key or swt1. capability token
#   --swiish-token-url URL    swii.sh token exchange URL override (optional)
#   --swiish-gateway ADDR     swii.sh gateway address (default: edge.swii.sh:5858)
#   --swiish-tls              Enable automatic ACME TLS on swii.sh
#   --swiish-sni HOSTNAME     Explicit custom domain SNI (overrides --swiish-domain)
#   --swiish-oidc-issuer URL  OIDC issuer URL to protect the public portal
#   --swiish-oidc-client-id   OIDC client ID for the public portal
#   --no-raspotify            Skip automatic Raspotify (Spotify Connect speaker) installation
#   --lan-discovery           Keep Spotify Connect speaker visible on your Wi-Fi (default)
#   --private-speaker         Hide speaker from LAN discovery after pairing (--disable-discovery)
#   --version vX.Y.Z          Install a specific release tag instead of latest
#   --uninstall               Stop, disable, and remove the service & binary

REPO="${RAKDAN_REPO:-avivklas/rakdan-automati}"
VERSION="${RAKDAN_VERSION:-latest}"
DEMO_MODE="${RAKDAN_DEMO:-false}"
TLS_MODE="${RAKDAN_TLS:-false}"
SWIISH_MODE="${RAKDAN_SWIISH:-false}"
SWIISH_GATEWAY_VAL="${SWIISH_GATEWAY:-edge.swii.sh:5858}"
SWIISH_ORG_VAL="${SWIISH_ORG:-}"
SWIISH_DOMAIN_VAL="${SWIISH_DOMAIN:-}"
SWIISH_NETWORK_VAL="${SWIISH_NETWORK_ID:-}"
SWIISH_APP_KEY_VAL="${SWIISH_APP_KEY:-}"
SWIISH_TOKEN_VAL="${SWIISH_AUTH_TOKEN:-}"
SWIISH_TOKEN_URL_VAL="${SWIISH_TOKEN_URL:-}"
SWIISH_NAME_VAL="${SWIISH_PORTAL_NAME:-}"
SWIISH_SNI_VAL="${SWIISH_PORTAL_SNI:-}"
SWIISH_TLS_VAL="${SWIISH_PORTAL_TLS_ENABLED:-false}"
SWIISH_OIDC_ISSUER_VAL="${SWIISH_OIDC_ISSUER:-}"
SWIISH_OIDC_CLIENT_VAL="${SWIISH_OIDC_CLIENT_ID:-}"
INSTALL_RASPOTIFY="${RAKDAN_INSTALL_RASPOTIFY:-true}"
LIBRESPOT_DISCOVERY="${RAKDAN_LIBRESPOT_DISCOVERY:-true}"
LIBRESPOT_DISCOVERY_SET="false"
UNINSTALL="false"

INSTALL_BIN="/usr/local/bin/rakdan-automati"
LIBRESPOT_LAUNCHER="/usr/local/bin/rakdan-librespot-launch"
SERVICE_NAME="rakdan-automati"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
CONFIG_DIR="/etc/rakdan-automati"
ENV_FILE="${CONFIG_DIR}/rakdan-automati.env"
DATA_DIR="/var/lib/rakdan-automati"
SERVICE_USER="rakdan"

log()  { printf "\033[1;36m[rakdan-automati]\033[0m %s\n" "$*"; }
warn() { printf "\033[1;33m[rakdan-automati]\033[0m %s\n" "$*" >&2; }
err()  { printf "\033[1;31m[rakdan-automati]\033[0m ERROR: %s\n" "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --demo)
      DEMO_MODE="true"
      shift
      ;;
    --tls)
      TLS_MODE="true"
      shift
      ;;
    --swiish)
      SWIISH_MODE="true"
      shift
      ;;
    --swiish-org)
      [[ $# -ge 2 ]] || err "--swiish-org requires an organization slug"
      SWIISH_MODE="true"
      SWIISH_ORG_VAL="$2"
      shift 2
      ;;
    --swiish-domain)
      [[ $# -ge 2 ]] || err "--swiish-domain requires a domain name"
      SWIISH_MODE="true"
      SWIISH_DOMAIN_VAL="$2"
      shift 2
      ;;
    --swiish-name)
      [[ $# -ge 2 ]] || err "--swiish-name requires a portal name"
      SWIISH_MODE="true"
      SWIISH_NAME_VAL="$2"
      shift 2
      ;;
    --swiish-network)
      [[ $# -ge 2 ]] || err "--swiish-network requires a network ID"
      SWIISH_MODE="true"
      SWIISH_NETWORK_VAL="$2"
      shift 2
      ;;
    --swiish-app-key)
      [[ $# -ge 2 ]] || err "--swiish-app-key requires an app key (swk1....)"
      SWIISH_MODE="true"
      SWIISH_APP_KEY_VAL="$2"
      shift 2
      ;;
    --swiish-token)
      [[ $# -ge 2 ]] || err "--swiish-token requires a token"
      SWIISH_MODE="true"
      SWIISH_TOKEN_VAL="$2"
      shift 2
      ;;
    --swiish-token-url)
      [[ $# -ge 2 ]] || err "--swiish-token-url requires a URL"
      SWIISH_MODE="true"
      SWIISH_TOKEN_URL_VAL="$2"
      shift 2
      ;;
    --swiish-gateway)
      [[ $# -ge 2 ]] || err "--swiish-gateway requires host:port"
      SWIISH_MODE="true"
      SWIISH_GATEWAY_VAL="$2"
      shift 2
      ;;
    --swiish-tls)
      SWIISH_MODE="true"
      SWIISH_TLS_VAL="true"
      shift
      ;;
    --swiish-sni)
      [[ $# -ge 2 ]] || err "--swiish-sni requires a hostname"
      SWIISH_MODE="true"
      SWIISH_SNI_VAL="$2"
      SWIISH_TLS_VAL="true"
      shift 2
      ;;
    --swiish-oidc-issuer)
      [[ $# -ge 2 ]] || err "--swiish-oidc-issuer requires a URL"
      SWIISH_MODE="true"
      SWIISH_OIDC_ISSUER_VAL="$2"
      shift 2
      ;;
    --swiish-oidc-client-id)
      [[ $# -ge 2 ]] || err "--swiish-oidc-client-id requires a client ID"
      SWIISH_MODE="true"
      SWIISH_OIDC_CLIENT_VAL="$2"
      shift 2
      ;;
    --no-raspotify)
      INSTALL_RASPOTIFY="false"
      shift
      ;;
    --lan-discovery)
      LIBRESPOT_DISCOVERY="true"
      LIBRESPOT_DISCOVERY_SET="true"
      shift
      ;;
    --private-speaker)
      LIBRESPOT_DISCOVERY="false"
      LIBRESPOT_DISCOVERY_SET="true"
      shift
      ;;
    --version)
      [[ $# -ge 2 ]] || err "--version requires an argument (e.g. v0.1.0)"
      VERSION="$2"
      shift 2
      ;;
    --repo)
      [[ $# -ge 2 ]] || err "--repo requires owner/repo"
      REPO="$2"
      shift 2
      ;;
    --uninstall)
      UNINSTALL="true"
      shift
      ;;
    -h|--help)
      sed -n '4,29p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      err "Unknown option: $1"
      ;;
  esac
done

if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
  err "Please run with sudo or as root (e.g. curl -fsSL ... | sudo bash)"
fi

if [[ "$UNINSTALL" == "true" ]]; then
  log "Stopping and removing ${SERVICE_NAME} and rakdan-librespot..."
  if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now "${SERVICE_NAME}" 2>/dev/null || true
    systemctl disable --now rakdan-librespot 2>/dev/null || true
    rm -f "${SERVICE_FILE}" /etc/systemd/system/rakdan-librespot.service
    systemctl daemon-reload || true
  fi
  rm -f "${INSTALL_BIN}" "${LIBRESPOT_LAUNCHER}"
  log "Removed binary and systemd services."
  log "Config (${CONFIG_DIR}) and tokens (${DATA_DIR}) were preserved. Delete manually if desired."
  exit 0
fi

command -v curl >/dev/null 2>&1 || err "curl is required. Install it with: sudo apt-get update && sudo apt-get install -y curl"
command -v systemctl >/dev/null 2>&1 || err "systemd (systemctl) is required for service installation."

detect_artifact() {
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  [[ "$os" == "linux" ]] || err "Unsupported OS: ${os} (expected linux)"

  arch="$(uname -m)"
  case "$arch" in
    aarch64|arm64)
      echo "rakdan-automati-linux-arm64"
      ;;
    armv7l|armv7*)
      echo "rakdan-automati-linux-armv7"
      ;;
    armv6l|armv6*)
      echo "rakdan-automati-linux-armv6"
      ;;
    x86_64|amd64)
      echo "rakdan-automati-linux-amd64"
      ;;
    *)
      err "Unsupported CPU architecture: ${arch}"
      ;;
  esac
}

ARTIFACT="$(detect_artifact)"
if [[ "$VERSION" == "latest" ]]; then
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

log "Detected architecture artifact: ${ARTIFACT}"
log "Downloading ${ARTIFACT} from ${REPO} (${VERSION})..."
curl -fL --retry 3 --retry-delay 2 -o "${TMP_DIR}/${ARTIFACT}" "${BASE_URL}/${ARTIFACT}"

if curl -fsSL -o "${TMP_DIR}/checksums.txt" "${BASE_URL}/checksums.txt" 2>/dev/null; then
  if command -v sha256sum >/dev/null 2>&1; then
    log "Verifying SHA-256 checksum..."
    (
      cd "$TMP_DIR"
      grep -E "  ${ARTIFACT}$" checksums.txt | sha256sum -c - >/dev/null
    ) || err "Checksum verification failed for ${ARTIFACT}!"
    log "Checksum OK."
  fi
else
  warn "checksums.txt not found in release; skipping checksum check."
fi

chmod 0755 "${TMP_DIR}/${ARTIFACT}"

# Create dedicated unprivileged system user with access to the audio group (for ALSA output).
if ! id -u "${SERVICE_USER}" >/dev/null 2>&1; then
  log "Creating system user '${SERVICE_USER}'..."
  useradd --system --no-create-home --shell /usr/sbin/nologin "${SERVICE_USER}"
fi
if getent group audio >/dev/null 2>&1; then
  usermod -aG audio "${SERVICE_USER}" || true
fi

install -d -m 0755 "${CONFIG_DIR}"
install -d -m 0700 -o "${SERVICE_USER}" -g "${SERVICE_USER}" "${DATA_DIR}"

# Stop running service before swapping binary (idempotent upgrade).
if systemctl is-active --quiet "${SERVICE_NAME}"; then
  log "Stopping existing ${SERVICE_NAME} service for upgrade..."
  systemctl stop "${SERVICE_NAME}"
fi

log "Installing binary to ${INSTALL_BIN}..."
install -m 0755 "${TMP_DIR}/${ARTIFACT}" "${INSTALL_BIN}"

# Auto-select ALSA speaker output when aplay is installed on the Pi; fallback to null (browser monitor) otherwise.
DEFAULT_OUTPUT="null"
if command -v aplay >/dev/null 2>&1; then
  DEFAULT_OUTPUT="alsa"
else
  warn "aplay (alsa-utils) not found — defaulting RAKDAN_OUTPUT=null. Install alsa-utils for Pi speaker output."
fi

DEFAULT_ADDR=":8080"
URL_SCHEME="http"
URL_PORT="8080"
if [[ "${TLS_MODE}" == "true" ]]; then
  DEFAULT_ADDR=":8443"
  URL_SCHEME="https"
  URL_PORT="8443"
fi

if [[ ! -f "${ENV_FILE}" ]]; then
  log "Writing default configuration to ${ENV_FILE}..."
  cat > "${ENV_FILE}" <<EOF
# Rakdan Automati Configuration
# Edit and run: sudo systemctl restart ${SERVICE_NAME}

RAKDAN_ADDR=${DEFAULT_ADDR}
RAKDAN_OUTPUT=${DEFAULT_OUTPUT}
RAKDAN_ALSA_DEVICE=default
RAKDAN_TOKEN_FILE=${DATA_DIR}/spotify_token.json
RAKDAN_DEMO=${DEMO_MODE}

# Built-in HTTPS (auto-generates self-signed cert in ${DATA_DIR} for native Spotify https:// callbacks)
RAKDAN_TLS=${TLS_MODE}
RAKDAN_TLS_CERT=${DATA_DIR}/tls.crt
RAKDAN_TLS_KEY=${DATA_DIR}/tls.key

# Optional: Protect the Web Remote UI with a username & password (HTTP Basic Auth)
# RAKDAN_AUTH_USER=dj
# RAKDAN_AUTH_PASS=change-me

# Headless Spotify PCM pipe decoder (auto-configured below when librespot is installed)
# RAKDAN_LIBRESPOT_PIPE=/run/rakdan-automati/librespot.pcm
# RAKDAN_SYNTH_FALLBACK=false
EOF
  if [[ "${SWIISH_MODE}" == "true" ]]; then
    if [[ -z "${SWIISH_APP_KEY_VAL}" && "${SWIISH_TOKEN_VAL}" == swk1.* ]]; then
      SWIISH_APP_KEY_VAL="${SWIISH_TOKEN_VAL}"
      SWIISH_TOKEN_VAL=""
    fi
    cat >> "${ENV_FILE}" <<EOF

# Public HTTPS Ingress via swii.sh (runs alongside LAN HTTP/HTTPS server)
RAKDAN_SWIISH=true
SWIISH_GATEWAY=${SWIISH_GATEWAY_VAL}
SWIISH_ORG=${SWIISH_ORG_VAL}
SWIISH_PORTAL_NAME=${SWIISH_NAME_VAL}
EOF
    if [[ -n "${SWIISH_APP_KEY_VAL}" || -z "${SWIISH_TOKEN_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_APP_KEY=${SWIISH_APP_KEY_VAL}
EOF
    fi
    if [[ -n "${SWIISH_TOKEN_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_AUTH_TOKEN=${SWIISH_TOKEN_VAL}
EOF
    fi
    if [[ -n "${SWIISH_TOKEN_URL_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_TOKEN_URL=${SWIISH_TOKEN_URL_VAL}
EOF
    fi
    if [[ -n "${SWIISH_NETWORK_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_NETWORK_ID=${SWIISH_NETWORK_VAL}
EOF
    fi
    if [[ -n "${SWIISH_DOMAIN_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_DOMAIN=${SWIISH_DOMAIN_VAL}
EOF
    fi
    if [[ -n "${SWIISH_SNI_VAL}" || "${SWIISH_TLS_VAL}" == "true" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_PORTAL_TLS_ENABLED=${SWIISH_TLS_VAL}
SWIISH_PORTAL_SNI=${SWIISH_SNI_VAL}
EOF
    fi
    if [[ -n "${SWIISH_OIDC_ISSUER_VAL}" ]]; then
      cat >> "${ENV_FILE}" <<EOF
SWIISH_OIDC_ISSUER=${SWIISH_OIDC_ISSUER_VAL}
SWIISH_OIDC_CLIENT_ID=${SWIISH_OIDC_CLIENT_VAL}
EOF
    fi
  else
    cat >> "${ENV_FILE}" <<'EOF'

# Optional: Expose Web Remote publicly over HTTPS via swii.sh (https://swii.sh)
# RAKDAN_SWIISH=true
# SWIISH_GATEWAY=edge.swii.sh:5858
# SWIISH_ORG=my-org
# SWIISH_APP_KEY=swk1....
# SWIISH_PORTAL_NAME=rakdan
# Optional token exchange URL override (defaults to https://console.swii.sh/auth/token):
# SWIISH_TOKEN_URL=https://console.swii.sh/auth/token
# Optional network ID override (defaults to SWIISH_ORG):
# SWIISH_NETWORK_ID=my-org
# Optional verified org custom domain (serves https://<portal>.<domain> without org slug):
# SWIISH_DOMAIN=example.com
# SWIISH_PORTAL_TLS_ENABLED=true
# Optional explicit SNI override:
# SWIISH_PORTAL_SNI=dj.example.com
# Optional OIDC / Auth Pole login at the swii.sh gateway:
# SWIISH_OIDC_ISSUER=https://authpole.swii.sh/organizations/my-org
# SWIISH_OIDC_CLIENT_ID=rakdan
EOF
  fi
  chmod 0640 "${ENV_FILE}"
  chown root:"${SERVICE_USER}" "${ENV_FILE}" || true
else
  log "Preserving existing configuration at ${ENV_FILE}."
fi

# Install headless librespot (via Raspotify package) and run it as a dedicated
# rakdan-librespot.service piping 320 kbps raw S16 stereo PCM directly into Rakdan Automati
# so real Spotify tracks undergo full FFT BPM/Key/RMS energy analysis and dual-deck beatmatched mixing.
LIBRESPOT_PIPE_PATH="/run/rakdan-automati/librespot.pcm"
LIBRESPOT_SERVICE="rakdan-librespot"
LIBRESPOT_SERVICE_FILE="/etc/systemd/system/${LIBRESPOT_SERVICE}.service"
LIBRESPOT_CACHE_DIR="${DATA_DIR}/librespot-cache"
RASPOTIFY_STATUS="skipped"

if [[ "${INSTALL_RASPOTIFY}" == "true" ]]; then
  ARCH_NOW="$(uname -m)"
  if command -v apt-get >/dev/null 2>&1 && [[ "${ARCH_NOW}" =~ ^(aarch64|arm64|armv7l|armv7.*|x86_64|amd64)$ ]]; then
    if ! command -v librespot >/dev/null 2>&1; then
      log "Installing librespot (via Raspotify package) for real Spotify DSP mixing..."
      if curl -sL https://dtcooper.github.io/raspotify/install.sh | sh; then
        RASPOTIFY_STATUS="installed"
      else
        warn "librespot/Raspotify installation did not complete (continuing without local pipe decoder)."
        RASPOTIFY_STATUS="failed"
      fi
    else
      RASPOTIFY_STATUS="already_installed"
    fi

    LIBRESPOT_BIN="$(command -v librespot || true)"
    if [[ -n "${LIBRESPOT_BIN}" ]]; then
      # Ensure Avahi mDNS daemon is installed and running so Spotify Connect LAN discovery works reliably.
      if systemctl list-unit-files avahi-daemon.service >/dev/null 2>&1; then
        systemctl enable --now avahi-daemon >/dev/null 2>&1 || true
      elif command -v apt-get >/dev/null 2>&1; then
        log "Installing avahi-daemon for Spotify Connect LAN discovery..."
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq avahi-daemon >/dev/null 2>&1 || true
        systemctl enable --now avahi-daemon >/dev/null 2>&1 || true
      fi

      # Disable stock raspotify.service (which plays directly to ALSA bypassing our DJ mixer).
      if systemctl list-unit-files raspotify.service >/dev/null 2>&1; then
        systemctl disable --now raspotify >/dev/null 2>&1 || true
      fi

      # Preserve any existing Raspotify Spotify Connect credentials so the user doesn't have to re-pair.
      # Raspotify stores credentials.json in /var/lib/raspotify (StateDirectory) or /var/cache/raspotify.
      install -d -m 0700 -o "${SERVICE_USER}" -g "${SERVICE_USER}" "${LIBRESPOT_CACHE_DIR}"
      for OLD_CREDS in /var/lib/raspotify/credentials.json /var/cache/raspotify/credentials.json; do
        if [[ -f "${OLD_CREDS}" && ! -f "${LIBRESPOT_CACHE_DIR}/credentials.json" ]]; then
          log "Migrating existing Spotify Connect pairing from ${OLD_CREDS}..."
          cp "${OLD_CREDS}" "${LIBRESPOT_CACHE_DIR}/credentials.json"
          chown "${SERVICE_USER}:${SERVICE_USER}" "${LIBRESPOT_CACHE_DIR}/credentials.json"
          chmod 0600 "${LIBRESPOT_CACHE_DIR}/credentials.json"
          break
        fi
      done

      log "Installing headless Spotify PCM pipe decoder launcher (${LIBRESPOT_LAUNCHER})..."
      cat > "${LIBRESPOT_LAUNCHER}" <<'LAUNCHER_EOF'
#!/usr/bin/env bash
set -euo pipefail

LIBRESPOT_BIN="${RAKDAN_LIBRESPOT_BIN:-$(command -v librespot)}"
PIPE_PATH="${RAKDAN_LIBRESPOT_PIPE:-/run/rakdan-automati/librespot.pcm}"
CACHE_DIR="${RAKDAN_LIBRESPOT_CACHE_DIR:-/var/lib/rakdan-automati/librespot-cache}"
CREDS_FILE="${CACHE_DIR}/credentials.json"
ALLOW_DISCOVERY="$(printf '%s' "${RAKDAN_LIBRESPOT_DISCOVERY:-true}" | tr '[:upper:]' '[:lower:]')"
PAIR_SETTLE_SEC="${RAKDAN_LIBRESPOT_PAIR_SETTLE_SEC:-3}"
PAIR_POLL_SEC="${RAKDAN_LIBRESPOT_PAIR_POLL_SEC:-2}"

if [[ ! -p "${PIPE_PATH}" ]]; then
  mkfifo -m 0660 "${PIPE_PATH}"
fi

BASE_ARGS=(
  --name "Rakdan Automati"
  --backend pipe
  --device "${PIPE_PATH}"
  --format S16
  --bitrate 320
  --initial-volume 100
  --disable-gapless
  --system-cache "${CACHE_DIR}"
  --cache "${CACHE_DIR}"
  --cache-size-limit 512M
)

if [[ "${ALLOW_DISCOVERY}" != "false" && "${ALLOW_DISCOVERY}" != "0" && "${ALLOW_DISCOVERY}" != "no" ]]; then
  echo "[rakdan-librespot] LAN discovery enabled (RAKDAN_LIBRESPOT_DISCOVERY=${ALLOW_DISCOVERY})."
  exec "${LIBRESPOT_BIN}" "${BASE_ARGS[@]}"
fi

if [[ -s "${CREDS_FILE}" ]]; then
  echo "[rakdan-librespot] Cached credentials found; starting in private mode (--disable-discovery — hidden from other Wi-Fi devices)."
  exec "${LIBRESPOT_BIN}" "${BASE_ARGS[@]}" --disable-discovery
fi

echo "[rakdan-librespot] No cached credentials yet (${CREDS_FILE}); temporarily enabling LAN discovery for one-time Spotify pairing."
echo "[rakdan-librespot] Tap 'Rakdan Automati' in your Spotify app once — LAN discovery will disable automatically right after pairing."

"${LIBRESPOT_BIN}" "${BASE_ARGS[@]}" &
CHILD_PID=$!
SLEEP_PID=""

forward_signal() {
  if [[ -n "${SLEEP_PID}" ]]; then
    kill -TERM "${SLEEP_PID}" 2>/dev/null || true
  fi
  kill -TERM "${CHILD_PID}" 2>/dev/null || true
  wait "${CHILD_PID}" 2>/dev/null || true
  exit 0
}
trap forward_signal TERM INT

while kill -0 "${CHILD_PID}" 2>/dev/null; do
  if [[ -s "${CREDS_FILE}" ]]; then
    sleep "${PAIR_SETTLE_SEC}"
    echo "[rakdan-librespot] Pairing credentials saved (${CREDS_FILE}); switching to private mode (--disable-discovery)..."
    kill -TERM "${CHILD_PID}" 2>/dev/null || true
    for _ in 1 2 3 4 5 6 7 8 9 10; do
      kill -0 "${CHILD_PID}" 2>/dev/null || break
      sleep 0.5
    done
    if kill -0 "${CHILD_PID}" 2>/dev/null; then
      kill -KILL "${CHILD_PID}" 2>/dev/null || true
    fi
    wait "${CHILD_PID}" 2>/dev/null || true
    trap - TERM INT
    exec "${LIBRESPOT_BIN}" "${BASE_ARGS[@]}" --disable-discovery
  fi
  sleep "${PAIR_POLL_SEC}" &
  SLEEP_PID=$!
  wait "${SLEEP_PID}" 2>/dev/null || true
  SLEEP_PID=""
done

wait "${CHILD_PID}"
LAUNCHER_EOF
      chmod 0755 "${LIBRESPOT_LAUNCHER}"

      log "Installing headless Spotify PCM pipe decoder service (${LIBRESPOT_SERVICE})..."
      cat > "${LIBRESPOT_SERVICE_FILE}" <<EOF
[Unit]
Description=Rakdan Automati — Headless Spotify PCM Decoder (librespot)
After=network-online.target avahi-daemon.service dbus.service dbus-broker.service
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_USER}
RuntimeDirectory=rakdan-automati
RuntimeDirectoryMode=0755
RuntimeDirectoryPreserve=yes
Environment=RAKDAN_LIBRESPOT_BIN=${LIBRESPOT_BIN}
Environment=RAKDAN_LIBRESPOT_CACHE_DIR=${LIBRESPOT_CACHE_DIR}
EnvironmentFile=-${ENV_FILE}
ExecStartPre=/bin/sh -c 'test -p ${LIBRESPOT_PIPE_PATH} || mkfifo -m 0660 ${LIBRESPOT_PIPE_PATH}'
ExecStart=${LIBRESPOT_LAUNCHER}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

      # Automatically wire RAKDAN_LIBRESPOT_PIPE into rakdan-automati.env if not already configured.
      if ! grep -q '^RAKDAN_LIBRESPOT_PIPE=' "${ENV_FILE}" 2>/dev/null; then
        log "Enabling real Spotify DSP pipe mode in ${ENV_FILE}..."
        cat >> "${ENV_FILE}" <<EOF

# Real Spotify DSP Analysis & Dual-Deck Beatmatched Mixing (auto-configured)
RAKDAN_LIBRESPOT_PIPE=${LIBRESPOT_PIPE_PATH}
RAKDAN_SYNTH_FALLBACK=false
EOF
      fi

      # Keep LAN/mDNS Zeroconf discovery enabled by default so "Rakdan Automati" always appears in Spotify.
      # Users can opt into --private-speaker (RAKDAN_LIBRESPOT_DISCOVERY=false) if desired.
      if ! grep -q '^RAKDAN_LIBRESPOT_DISCOVERY=' "${ENV_FILE}" 2>/dev/null; then
        cat >> "${ENV_FILE}" <<EOF

# Spotify Connect LAN/mDNS discovery (keep true so "Rakdan Automati" stays visible in the Spotify app).
# Set to false only if you want --disable-discovery private mode after pairing.
RAKDAN_LIBRESPOT_DISCOVERY=${LIBRESPOT_DISCOVERY}
EOF
      elif [[ "${LIBRESPOT_DISCOVERY_SET}" == "true" ]]; then
        sed -i "s/^RAKDAN_LIBRESPOT_DISCOVERY=.*/RAKDAN_LIBRESPOT_DISCOVERY=${LIBRESPOT_DISCOVERY}/" "${ENV_FILE}"
      elif grep -q '^# Hide "Rakdan Automati" speaker from other devices on your Wi-Fi once paired' "${ENV_FILE}" 2>/dev/null && grep -q '^RAKDAN_LIBRESPOT_DISCOVERY=false' "${ENV_FILE}" 2>/dev/null; then
        log "Re-enabling Spotify Connect LAN discovery in ${ENV_FILE} so speaker appears in Spotify app..."
        sed -i "s/^RAKDAN_LIBRESPOT_DISCOVERY=false/RAKDAN_LIBRESPOT_DISCOVERY=true/" "${ENV_FILE}"
      fi
      RASPOTIFY_STATUS="pipe_active"
    fi
  fi
fi

log "Installing systemd service at ${SERVICE_FILE}..."
cat > "${SERVICE_FILE}" <<EOF
[Unit]
Description=Rakdan Automati — Autonomous Party DJ System
After=network-online.target sound.target ${LIBRESPOT_SERVICE}.service
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_USER}
SupplementaryGroups=audio
WorkingDirectory=${DATA_DIR}
EnvironmentFile=-${ENV_FILE}
ExecStart=${INSTALL_BIN}
Restart=on-failure
RestartSec=3
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF

log "Enabling and starting services..."
systemctl daemon-reload
if [[ "${RASPOTIFY_STATUS}" == "pipe_active" ]]; then
  systemctl enable "${LIBRESPOT_SERVICE}"
  systemctl restart "${LIBRESPOT_SERVICE}"
  sleep 1
  if ! systemctl is-active --quiet "${LIBRESPOT_SERVICE}"; then
    warn "${LIBRESPOT_SERVICE} failed to stay active! Recent logs:"
    journalctl -u "${LIBRESPOT_SERVICE}" -n 20 --no-pager >&2 || true
  fi
fi
systemctl enable "${SERVICE_NAME}"
systemctl restart "${SERVICE_NAME}"

sleep 1
if systemctl is-active --quiet "${SERVICE_NAME}"; then
  INSTALLED_VER="$("${INSTALL_BIN}" -version 2>/dev/null || echo "${VERSION}")"
  PI_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
  [[ -n "${PI_IP}" ]] || PI_IP="$(hostname).local"
  log "Successfully installed ${INSTALLED_VER}!"
  echo ""
  echo "  Web Remote UI  : ${URL_SCHEME}://${PI_IP}:${URL_PORT}"
  SWIISH_ACTIVE="$(grep -E '^RAKDAN_SWIISH=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- | tr '[:upper:]' '[:lower:]' || echo "false")"
  if [[ "${SWIISH_ACTIVE}" == "true" || "${SWIISH_ACTIVE}" == "1" ]]; then
    EFF_SNI="$(grep -E '^SWIISH_PORTAL_SNI=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- || true)"
    EFF_DOMAIN="$(grep -E '^SWIISH_DOMAIN=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- || true)"
    EFF_ORG="$(grep -E '^SWIISH_ORG=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- || true)"
    EFF_NAME="$(grep -E '^SWIISH_PORTAL_NAME=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- || true)"
    EFF_GW="$(grep -E '^SWIISH_GATEWAY=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- || echo "edge.swii.sh:5858")"
    EFF_GW_HOST="${EFF_GW%%:*}"
    EFF_GW_HOST="${EFF_GW_HOST#edge.}"
    [[ -n "${EFF_GW_HOST}" ]] || EFF_GW_HOST="swii.sh"
    if [[ -n "${EFF_SNI}" ]]; then
      echo "  Public URL     : https://${EFF_SNI} (via swii.sh)"
    elif [[ -n "${EFF_DOMAIN}" && -n "${EFF_NAME}" ]]; then
      EFF_DOMAIN_LC="$(printf '%s' "${EFF_DOMAIN#.}" | tr '[:upper:]' '[:lower:]')"
      EFF_NAME_LC="$(printf '%s' "${EFF_NAME}" | tr '[:upper:]' '[:lower:]')"
      if [[ "${EFF_NAME_LC}" == *".${EFF_DOMAIN_LC}" ]]; then
        echo "  Public URL     : https://${EFF_NAME} (via swii.sh)"
      else
        echo "  Public URL     : https://${EFF_NAME}.${EFF_DOMAIN_LC} (via swii.sh)"
      fi
    elif [[ -n "${EFF_NAME}" ]]; then
      if [[ "${EFF_NAME}" == *.* ]]; then
        echo "  Public URL     : https://${EFF_NAME} (via swii.sh)"
      elif [[ -n "${EFF_ORG}" ]]; then
        echo "  Public URL     : https://${EFF_NAME}.${EFF_ORG}.${EFF_GW_HOST} (via swii.sh)"
      else
        echo "  Public URL     : https://${EFF_NAME}.${EFF_GW_HOST} (via swii.sh)"
      fi
    fi
  fi
  echo "  Config File    : ${ENV_FILE}"
  if [[ "${RASPOTIFY_STATUS}" == "pipe_active" ]]; then
    echo "  Spotify DSP    : ACTIVE (rakdan-librespot -> ${LIBRESPOT_PIPE_PATH} -> FFT Analyzer + Beatmatched Mixer)"
    EFFECTIVE_DISCOVERY="$(grep -E '^RAKDAN_LIBRESPOT_DISCOVERY=' "${ENV_FILE}" 2>/dev/null | tail -n 1 | cut -d= -f2- | tr '[:upper:]' '[:lower:]' || echo "true")"
    if [[ "${EFFECTIVE_DISCOVERY}" != "false" && "${EFFECTIVE_DISCOVERY}" != "0" && "${EFFECTIVE_DISCOVERY}" != "no" ]]; then
      echo "  Speaker Status : LAN DISCOVERY ENABLED (visible as 'Rakdan Automati' in Spotify app)"
    elif [[ -s "${LIBRESPOT_CACHE_DIR}/credentials.json" ]]; then
      echo "  Speaker Status : PRIVATE (--disable-discovery active; hidden from LAN discovery)"
    else
      echo "  Speaker Status : PAIRING MODE (tap 'Rakdan Automati' in Spotify once; auto-hides after)"
    fi
  fi
  echo "  View Logs      : sudo journalctl -u ${SERVICE_NAME} -u ${LIBRESPOT_SERVICE} -f"
  echo "  Restart        : sudo systemctl restart ${LIBRESPOT_SERVICE} ${SERVICE_NAME}"
  echo "  Uninstall      : curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sudo bash -s -- --uninstall"
  echo ""
else
  warn "Service failed to start. Check logs with: sudo journalctl -u ${SERVICE_NAME} -n 50 --no-pager"
  exit 1
fi
