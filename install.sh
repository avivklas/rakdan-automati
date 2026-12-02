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
#   --demo            Start automatically in Demo Party Set mode on boot
#   --tls             Enable built-in HTTPS (auto-generated self-signed TLS cert on :8443)
#   --no-raspotify    Skip automatic Raspotify (Spotify Connect speaker) installation
#   --version vX.Y.Z  Install a specific release tag instead of latest
#   --uninstall       Stop, disable, and remove the service & binary

REPO="${RAKDAN_REPO:-avivklas/rakdan-automati}"
VERSION="${RAKDAN_VERSION:-latest}"
DEMO_MODE="${RAKDAN_DEMO:-false}"
TLS_MODE="${RAKDAN_TLS:-false}"
INSTALL_RASPOTIFY="${RAKDAN_INSTALL_RASPOTIFY:-true}"
UNINSTALL="false"

INSTALL_BIN="/usr/local/bin/rakdan-automati"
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
    --no-raspotify)
      INSTALL_RASPOTIFY="false"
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
      sed -n '3,16p' "$0" | sed 's/^# \{0,1\}//'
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
  log "Stopping and removing ${SERVICE_NAME}..."
  if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now "${SERVICE_NAME}" 2>/dev/null || true
    rm -f "${SERVICE_FILE}"
    systemctl daemon-reload || true
  fi
  rm -f "${INSTALL_BIN}"
  log "Removed binary and systemd service."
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

# Optional: Headless Spotify Connect (librespot) PCM capture
# RAKDAN_ALSA_LOOPBACK=hw:Loopback,1,0
# RAKDAN_LIBRESPOT_PIPE=/tmp/librespot.pcm
EOF
  chmod 0640 "${ENV_FILE}"
  chown root:"${SERVICE_USER}" "${ENV_FILE}" || true
else
  log "Preserving existing configuration at ${ENV_FILE}."
fi

log "Installing systemd service at ${SERVICE_FILE}..."
cat > "${SERVICE_FILE}" <<EOF
[Unit]
Description=Rakdan Automati — Autonomous Party DJ System
After=network-online.target sound.target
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

# Optional: Install Raspotify (librespot) so the Raspberry Pi acts as a native
# Spotify Connect speaker ('Rakdan Automati') for real full-length Spotify Premium playback.
RASPOTIFY_STATUS="skipped"
if [[ "${INSTALL_RASPOTIFY}" == "true" ]]; then
  ARCH_NOW="$(uname -m)"
  if command -v apt-get >/dev/null 2>&1 && [[ "${ARCH_NOW}" =~ ^(aarch64|arm64|armv7l|armv7.*|x86_64|amd64)$ ]]; then
    if ! command -v librespot >/dev/null 2>&1 && ! dpkg -s raspotify >/dev/null 2>&1; then
      log "Installing Raspotify (Spotify Connect speaker for full-length Spotify Premium audio)..."
      if curl -sL https://dtcooper.github.io/raspotify/install.sh | sh; then
        RASPOTIFY_STATUS="installed"
      else
        warn "Raspotify installation did not complete (continuing — you can still cast to any Spotify Connect speaker)."
        RASPOTIFY_STATUS="failed"
      fi
    else
      RASPOTIFY_STATUS="already_installed"
    fi

    if [[ -f /etc/raspotify/conf ]] && ! grep -q '^LIBRESPOT_NAME=' /etc/raspotify/conf 2>/dev/null; then
      log "Configuring Raspotify speaker name as 'Rakdan Automati' (320 kbps)..."
      cat >> /etc/raspotify/conf <<'RCONF'

# Configured by Rakdan Automati
LIBRESPOT_NAME="Rakdan Automati"
LIBRESPOT_BITRATE="320"
LIBRESPOT_INITIAL_VOLUME="85"
RCONF
      systemctl enable raspotify >/dev/null 2>&1 || true
      systemctl restart raspotify >/dev/null 2>&1 || true
    elif systemctl list-unit-files raspotify.service >/dev/null 2>&1; then
      systemctl enable raspotify >/dev/null 2>&1 || true
      systemctl start raspotify >/dev/null 2>&1 || true
    fi
  fi
fi

log "Enabling and starting ${SERVICE_NAME}..."
systemctl daemon-reload
systemctl enable "${SERVICE_NAME}"
systemctl restart "${SERVICE_NAME}"

sleep 1
if systemctl is-active --quiet "${SERVICE_NAME}"; then
  INSTALLED_VER="$("${INSTALL_BIN}" -version 2>/dev/null || echo "${VERSION}")"
  PI_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
  [[ -n "${PI_IP}" ]] || PI_IP="$(hostname).local"
  log "Successfully installed ${INSTALLED_VER}!"
  echo ""
  echo "  Web Remote UI : ${URL_SCHEME}://${PI_IP}:${URL_PORT}"
  echo "  Config File   : ${ENV_FILE}"
  if [[ "${RASPOTIFY_STATUS}" == "installed" || "${RASPOTIFY_STATUS}" == "already_installed" ]]; then
    echo "  Spotify Speaker: Rakdan Automati (Raspotify active — select it once in your Spotify app on the same Wi-Fi)"
  fi
  echo "  View Logs     : sudo journalctl -u ${SERVICE_NAME} -f"
  echo "  Restart       : sudo systemctl restart ${SERVICE_NAME}"
  echo "  Uninstall     : curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sudo bash -s -- --uninstall"
  echo ""
else
  warn "Service failed to start. Check logs with: sudo journalctl -u ${SERVICE_NAME} -n 50 --no-pager"
  exit 1
fi
