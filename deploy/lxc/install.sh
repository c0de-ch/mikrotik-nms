#!/usr/bin/env bash
#
# MikroTik NMS — LXC installer for Debian 13 (trixie)
#
# Installs Go, Node.js, Caddy, builds the backend + frontend, and registers
# them as systemd services behind a Caddy reverse proxy.
#
# Usage:
#   sudo ./install.sh [--hostname HOST] [--public-url URL] [--source DIR]
#                     [--target-cidrs CIDRS] [--no-tls] [--tls-internal]
#                     [--skip-deps]
#
# --skip-deps (re-deploys) leaves the apt packages, Node.js and Caddy alone.
# Go is never skipped: /usr/local/go is replaced whenever it is not exactly
# GO_VERSION, the toolchain backend/go.mod pins.
#
# Examples:
#   # Internal LAN, plain HTTP on the LXC IP
#   sudo ./install.sh --no-tls
#
#   # Public hostname with auto Let's Encrypt
#   sudo ./install.sh --hostname nms.example.com
#
#   # Internal hostname with self-signed TLS (Caddy "tls internal")
#   sudo ./install.sh --hostname nms.lan --tls-internal
#
#   # Devices on subnets other than the LXC's own (the polling fence)
#   sudo ./install.sh --no-tls --target-cidrs 192.0.2.0/24,198.51.100.0/24
#
# Do NOT pass --public-url unless the API genuinely lives on a different
# origin than the frontend: it bakes an absolute API URL into the JS bundle,
# and the UI then breaks under every other hostname. By default the frontend
# is same-origin (Caddy proxies /api/* to the backend), which works no matter
# how the site is reached.
#
# Re-running this script is safe; it will rebuild and restart services.

set -euo pipefail

# ---- defaults ---------------------------------------------------------------

# The Go the backend is built with: exactly the `toolchain` line of
# backend/go.mod (checked before anything is installed). Bump them together,
# with the sha256 of both archives from https://go.dev/dl/?mode=json.
GO_VERSION="1.27.4"
GO_SHA256_AMD64="7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"
GO_SHA256_ARM64="3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92"
NODE_MAJOR="22"

INSTALL_PREFIX="/opt/mikrotik-nms"
DATA_DIR="/var/lib/mikrotik-nms"
CONFIG_DIR="/etc/mikrotik-nms"
SERVICE_USER="mikrotik-nms"

HOSTNAME_ARG=""
PUBLIC_URL=""
PUBLIC_URL_EXPLICIT=0
SOURCE_DIR=""
TARGET_CIDRS=""
NO_TLS=0
TLS_INTERNAL=0
SKIP_DEPS=0

# ---- helpers ----------------------------------------------------------------

log()  { printf '\033[1;34m[+]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[!]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[x]\033[0m %s\n' "$*" >&2; exit 1; }

require_root() {
    if [[ $EUID -ne 0 ]]; then
        die "must run as root (try: sudo $0 $*)"
    fi
}

usage() {
    sed -n '2,/^$/p' "$0"
    exit "${1:-0}"
}

# detect_target_cidrs prints the networks of this host's global addresses as a
# comma-separated CIDR list — an NMS normally sits on the management subnet,
# so that is the default fence for MIKROTIK_NMS_ALLOWED_TARGET_CIDRS.
# Container bridges (docker0, br-*, virbr*, veth*, lxc*, cni*, podman*) are
# skipped: their subnets never hold a router. IPv4 network math is done here;
# IPv6 prefixes are passed through as reported (the backend masks them).
# Prints nothing when no address is found.
detect_target_cidrs() {
    local out=() cidr ip pfx a b c d n mask net
    local skip='^(docker|br-|virbr|veth|lxc|cni|flannel|podman)'
    while read -r cidr; do
        ip=${cidr%/*}; pfx=${cidr#*/}
        IFS=. read -r a b c d <<<"$ip"
        [[ "$pfx" =~ ^[0-9]+$ && "$d" =~ ^[0-9]+$ ]] || continue
        n=$(( (a << 24) | (b << 16) | (c << 8) | d ))
        mask=$(( pfx == 0 ? 0 : (0xFFFFFFFF << (32 - pfx)) & 0xFFFFFFFF ))
        net=$(( n & mask ))
        out+=("$(( (net >> 24) & 255 )).$(( (net >> 16) & 255 )).$(( (net >> 8) & 255 )).$(( net & 255 ))/$pfx")
    done < <(ip -4 -o addr show scope global 2>/dev/null | awk -v skip="$skip" '$2 !~ skip {print $4}')
    while read -r cidr; do
        [[ -n "$cidr" ]] && out+=("$cidr")
    done < <(ip -6 -o addr show scope global 2>/dev/null | awk -v skip="$skip" '$2 !~ skip {print $4}')
    [[ ${#out[@]} -gt 0 ]] || return 0
    printf '%s\n' "${out[@]}" | sort -u | paste -sd, -
}

# ---- arg parsing ------------------------------------------------------------

while [[ $# -gt 0 ]]; do
    case "$1" in
        --hostname)   HOSTNAME_ARG="$2"; shift 2 ;;
        --public-url) PUBLIC_URL="$2"; PUBLIC_URL_EXPLICIT=1; shift 2 ;;
        --source)     SOURCE_DIR="$2";   shift 2 ;;
        --target-cidrs) TARGET_CIDRS="$2"; shift 2 ;;
        --no-tls)        NO_TLS=1;       shift   ;;
        --tls-internal)  TLS_INTERNAL=1; shift   ;;
        --skip-deps)     SKIP_DEPS=1;    shift   ;;
        -h|--help)    usage 0 ;;
        *)            warn "unknown flag: $1"; usage 1 ;;
    esac
done

require_root

if [[ $TLS_INTERNAL -eq 1 && $NO_TLS -eq 1 ]]; then
    die "--tls-internal and --no-tls are mutually exclusive"
fi
if [[ $TLS_INTERNAL -eq 1 && -z "$HOSTNAME_ARG" ]]; then
    die "--tls-internal requires --hostname"
fi

# Determine repo root: explicit --source or the parent of this script.
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
if [[ -z "$SOURCE_DIR" ]]; then
    SOURCE_DIR="$(cd -- "$SCRIPT_DIR/../.." &>/dev/null && pwd)"
fi

if [[ ! -f "$SOURCE_DIR/backend/go.mod" || ! -f "$SOURCE_DIR/frontend/package.json" ]]; then
    die "could not find backend/ and frontend/ under '$SOURCE_DIR' (use --source)"
fi

log "source dir: $SOURCE_DIR"

# Default public URL if not given.
if [[ -z "$PUBLIC_URL" ]]; then
    if [[ -n "$HOSTNAME_ARG" ]]; then
        PUBLIC_URL=$([[ $NO_TLS -eq 1 ]] && printf 'http://%s' "$HOSTNAME_ARG" || printf 'https://%s' "$HOSTNAME_ARG")
    else
        # Fall back to the LXC's primary IPv4 address.
        ip4="$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n1)"
        [[ -z "$ip4" ]] && die "could not detect an IPv4 address; pass --public-url"
        PUBLIC_URL="http://$ip4"
        NO_TLS=1
    fi
fi

log "public URL: $PUBLIC_URL"

# Derive WS URL from public URL.
case "$PUBLIC_URL" in
    https://*) PUBLIC_WS_URL="wss://${PUBLIC_URL#https://}" ;;
    http://*)  PUBLIC_WS_URL="ws://${PUBLIC_URL#http://}" ;;
    *)         die "--public-url must start with http:// or https://" ;;
esac

# Bake absolute API/WS URLs into the JS bundle only when the operator
# explicitly passed --public-url. The frontend defaults to same-origin via
# the reverse proxy, which keeps the site working under every hostname it
# is reached on (IP, internal DNS name, public name). A baked URL silently
# breaks all of them the day that one hostname moves or dies.
if [[ $PUBLIC_URL_EXPLICIT -eq 1 ]]; then
    BAKED_API_URL="$PUBLIC_URL"
    BAKED_WS_URL="$PUBLIC_WS_URL"
else
    BAKED_API_URL=""
    BAKED_WS_URL=""
fi

# ---- 1. system packages -----------------------------------------------------

if [[ $SKIP_DEPS -eq 0 ]]; then
    log "installing system packages"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq \
        ca-certificates curl gnupg debian-keyring debian-archive-keyring \
        apt-transport-https git build-essential pkg-config \
        sqlite3
fi

# ---- 2. Go ------------------------------------------------------------------

# Not skipped by --skip-deps: every deploy builds with exactly GO_VERSION.
# The build runs with GOTOOLCHAIN=local, so a Go that cannot build go.mod is
# an error there, never a toolchain download.

# go_pin prints the toolchain backend/go.mod pins ("go1.27.4"): its toolchain
# line, else the one its go line implies.
go_pin() {
    local gomod="$SOURCE_DIR/backend/go.mod" pin
    pin="$(awk '$1 == "toolchain" {print $2; exit}' "$gomod")"
    [[ -n "$pin" ]] || pin="$(awk '$1 == "go" {print "go" $2; exit}' "$gomod")"
    printf '%s\n' "$pin"
}

# installed_go prints the version of /usr/local/go ("go1.27.4"), or nothing.
# GOTOOLCHAIN=local: inside a module, `go version` would otherwise report the
# toolchain that module asks for — after downloading it.
installed_go() {
    [[ -x /usr/local/go/bin/go ]] || return 0
    GOTOOLCHAIN=local /usr/local/go/bin/go version 2>/dev/null | awk '{print $3}' || true
}

install_go() {
    local current
    current="$(installed_go)"
    if [[ "$current" == "go${GO_VERSION}" ]]; then
        log "go ${GO_VERSION} already installed"
        return
    fi

    log "installing go ${GO_VERSION} (installed: ${current:-none})"
    local arch sum
    case "$(uname -m)" in
        x86_64)  arch="amd64"; sum="$GO_SHA256_AMD64" ;;
        aarch64) arch="arm64"; sum="$GO_SHA256_ARM64" ;;
        *)       die "unsupported arch: $(uname -m)" ;;
    esac

    local tmp got
    tmp="$(mktemp -d)"
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz" -o "$tmp/go.tgz"
    got="$(sha256sum "$tmp/go.tgz" | awk '{print $1}')"
    if [[ "$got" != "$sum" ]]; then
        rm -rf "$tmp"
        die "go${GO_VERSION}.linux-${arch}.tar.gz: sha256 $got, expected $sum (/usr/local/go left as it was)"
    fi
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "$tmp/go.tgz"
    rm -rf "$tmp"

    current="$(installed_go)"
    [[ "$current" == "go${GO_VERSION}" ]] \
        || die "/usr/local/go reports '${current:-nothing}' after the install, expected go${GO_VERSION}"
}

GO_PIN="$(go_pin)"
[[ "$GO_PIN" == "go${GO_VERSION}" ]] \
    || die "backend/go.mod pins ${GO_PIN:-no toolchain} but this installer installs go${GO_VERSION}: bump GO_VERSION and the GO_SHA256_* sums with go.mod"
install_go
export PATH="/usr/local/go/bin:$PATH"

# ---- 3. Node.js -------------------------------------------------------------

install_node() {
    if command -v node &>/dev/null; then
        local v
        v="$(node -v | sed 's/^v//;s/\..*//')"
        if [[ "$v" -ge "$NODE_MAJOR" ]]; then
            log "node $(node -v) already installed"
            return
        fi
    fi
    log "installing node ${NODE_MAJOR}.x via NodeSource"
    install -d -m 0755 /etc/apt/keyrings
    curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key \
        | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg
    chmod a+r /etc/apt/keyrings/nodesource.gpg
    echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_${NODE_MAJOR}.x nodistro main" \
        > /etc/apt/sources.list.d/nodesource.list
    apt-get update -qq
    apt-get install -y -qq nodejs
}

[[ $SKIP_DEPS -eq 0 ]] && install_node

# ---- 4. Caddy ---------------------------------------------------------------

install_caddy() {
    if command -v caddy &>/dev/null; then
        log "caddy $(caddy version | awk '{print $1}') already installed"
        return
    fi
    log "installing caddy from official apt repo"
    curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/gpg.key \
        | gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
    curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt \
        > /etc/apt/sources.list.d/caddy-stable.list
    apt-get update -qq
    apt-get install -y -qq caddy
}

[[ $SKIP_DEPS -eq 0 ]] && install_caddy

# ---- 5. service user + dirs -------------------------------------------------

if ! id "$SERVICE_USER" &>/dev/null; then
    log "creating system user '$SERVICE_USER'"
    useradd --system --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi

install -d -m 0755 -o "$SERVICE_USER" -g "$SERVICE_USER" "$INSTALL_PREFIX" "$INSTALL_PREFIX/bin"
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$DATA_DIR"
install -d -m 0750 -o root           -g "$SERVICE_USER" "$CONFIG_DIR"

# ---- 5b. ping sockets for the service's group --------------------------------
# Host pings (client watches, plain internet targets) use unprivileged ICMP
# ping sockets: net.ipv4.ping_group_range must include the service's group.
# Never narrows the range; a failure warns and the install goes on.
if [[ -f "$SCRIPT_DIR/ping-sockets.sh" ]]; then
    # shellcheck source=ping-sockets.sh
    . "$SCRIPT_DIR/ping-sockets.sh"
    allow_ping_sockets "$SERVICE_USER" || true
else
    warn "ping sockets: $SCRIPT_DIR/ping-sockets.sh is missing — host pings may report 'not permitted' (see docs/DEPLOYMENT.md)"
fi

# ---- 6. env file ------------------------------------------------------------

# The device polling fence: the backend dials only inside
# MIKROTIK_NMS_ALLOWED_TARGET_CIDRS and refuses to start with polling on while
# the list is empty. Default: the networks of this host's own addresses; pass
# --target-cidrs when the devices live elsewhere.
if [[ -z "$TARGET_CIDRS" ]]; then
    TARGET_CIDRS="$(detect_target_cidrs)"
    if [[ -n "$TARGET_CIDRS" ]]; then
        log "device polling fence (this host's subnets): $TARGET_CIDRS"
    else
        warn "could not detect this host's subnets: set MIKROTIK_NMS_ALLOWED_TARGET_CIDRS in $CONFIG_DIR/env"
        warn "  (or pass --target-cidrs); the backend refuses to start while it is empty"
    fi
else
    log "device polling fence: $TARGET_CIDRS"
fi

ENV_FILE="$CONFIG_DIR/env"
if [[ ! -f "$ENV_FILE" ]]; then
    log "generating $ENV_FILE"
    JWT_SECRET="$(openssl rand -hex 32 2>/dev/null || head -c32 /dev/urandom | xxd -p -c64)"
    ENC_KEY="$(openssl rand -hex 32 2>/dev/null || head -c32 /dev/urandom | xxd -p -c64)"
    cat >"$ENV_FILE" <<EOF
# MikroTik NMS — runtime configuration
# Generated by install.sh on $(date -Iseconds)
# Edit and re-run install.sh (or 'systemctl restart mikrotik-nms-*') to apply.

# --- backend (required) ---
MIKROTIK_NMS_JWT_SECRET=${JWT_SECRET}
MIKROTIK_NMS_ENCRYPTION_KEY=${ENC_KEY}
MIKROTIK_NMS_LISTEN=127.0.0.1:8080
MIKROTIK_NMS_DB_PATH=${DATA_DIR}/mikrotik-nms.db

# --- backend (optional defaults for new devices) ---
MIKROTIK_NMS_DEFAULT_ROS_PORT=8728
MIKROTIK_NMS_DEFAULT_ROS_TLS=false

# --- flow collector (NetFlow v5/v9, IPFIX, sFlow over UDP) ---
# Uncomment to accept flow exports (exporters must reach this host on udp/2055):
# MIKROTIK_NMS_FLOW_LISTEN=:2055

# --- device polling ---
# local = this backend polls the devices (production); off = no device or UDP
# I/O at all (a dev/staging copy of the database). Restart to apply.
MIKROTIK_NMS_POLLERS=local
# Comma-separated CIDRs the backend may contact: the management subnet(s) the
# devices live in. Required with POLLERS=local — the backend refuses to start
# while it is empty and refuses to dial any address outside it. Pre-filled
# with this host's own subnets; adjust if the devices live elsewhere.
MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=${TARGET_CIDRS}

# --- host pings (client watches, plain internet targets) ---
# Where this host's own ICMP pings may go, checked after name resolution
# (not the device fence above). Default everything; narrow it if wanted:
# MIKROTIK_NMS_PROBE_CIDRS=0.0.0.0/0,::/0

# --- frontend (Next.js standalone) ---
PORT=3000
HOSTNAME=127.0.0.1
NODE_ENV=production

# --- frontend build-time vars (baked into the JS bundle) ---
# These are read by install.sh during 'npm run build'.
# Leave EMPTY for same-origin (recommended): the browser calls /api/* on
# whatever hostname the site was loaded from and Caddy proxies it to the
# backend. Only set an absolute URL if the API lives on a different origin
# than the frontend; a wrong value here makes every page fail with
# "Failed to fetch" after the next rebuild.
NEXT_PUBLIC_API_URL=${BAKED_API_URL}
NEXT_PUBLIC_WS_URL=${BAKED_WS_URL}

# --- caddy ---
NMS_HOSTNAME=${HOSTNAME_ARG:-:80}
EOF
    chmod 0640 "$ENV_FILE"
    chown root:"$SERVICE_USER" "$ENV_FILE"
else
    log "$ENV_FILE already exists, leaving it untouched"
    log "  (delete it if you want install.sh to regenerate)"
fi

# Make the flow-collector key discoverable on EXISTING installs too, but never
# enable it: UDP flow input is unauthenticated, so the operator opts in by
# uncommenting the line. Any existing line (active, empty or commented) is
# left exactly as it is.
if ! grep -Eq '^[#[:space:]]*MIKROTIK_NMS_FLOW_LISTEN=' "$ENV_FILE"; then
    printf '\n# --- flow collector (NetFlow v5/v9, IPFIX, sFlow over UDP) ---\n# Uncomment to accept flow exports (exporters must reach this host on udp/2055):\n# MIKROTIK_NMS_FLOW_LISTEN=:2055\n' >> "$ENV_FILE"
    log "added commented MIKROTIK_NMS_FLOW_LISTEN to $ENV_FILE (flow collector stays off until uncommented)"
fi

# The host pings' allow-list, discoverable on existing installs too; the
# default (commented) lets them go anywhere. An existing line is left as is.
if ! grep -Eq '^[#[:space:]]*MIKROTIK_NMS_PROBE_CIDRS=' "$ENV_FILE"; then
    printf '\n# --- host pings (client watches, plain internet targets) ---\n# Where this host'"'"'s own ICMP pings may go (default everything); narrow it if wanted:\n# MIKROTIK_NMS_PROBE_CIDRS=0.0.0.0/0,::/0\n' >> "$ENV_FILE"
    log "added commented MIKROTIK_NMS_PROBE_CIDRS to $ENV_FILE (host pings may go anywhere until narrowed)"
fi

# Existing installs predate the polling fence: add its keys once, with
# polling ON (these are production instances that must keep polling after
# the upgrade) and the detected subnets. Lines already present are never
# touched, so an operator's own value survives re-runs.
if ! grep -Eq '^[#[:space:]]*MIKROTIK_NMS_POLLERS=' "$ENV_FILE"; then
    printf '\n# --- device polling ---\n# local = this backend polls the devices; off = no device or UDP I/O at all.\nMIKROTIK_NMS_POLLERS=local\n# Comma-separated CIDRs the backend may contact (the management subnet(s)).\n# Required with POLLERS=local: refused outside, and empty = refuses to start.\nMIKROTIK_NMS_ALLOWED_TARGET_CIDRS=%s\n' "$TARGET_CIDRS" >> "$ENV_FILE"
    log "added MIKROTIK_NMS_POLLERS=local and MIKROTIK_NMS_ALLOWED_TARGET_CIDRS=${TARGET_CIDRS:-<empty>} to $ENV_FILE"
    if [[ -z "$TARGET_CIDRS" ]]; then
        warn "MIKROTIK_NMS_ALLOWED_TARGET_CIDRS is empty: the backend will refuse to start until it is set"
    fi
fi

# A polling backend refuses to start without an encryption key (device
# passwords are never stored unencrypted). An install from before the key was
# generated gets one now, once; the backend encrypts the stored plaintext
# passwords with it on its next start.
if ! grep -Eq '^MIKROTIK_NMS_ENCRYPTION_KEY=.+' "$ENV_FILE"; then
    NEW_ENC_KEY="$(openssl rand -hex 32 2>/dev/null || head -c32 /dev/urandom | xxd -p -c64)"
    if grep -Eq '^MIKROTIK_NMS_ENCRYPTION_KEY=' "$ENV_FILE"; then
        sed -i "s|^MIKROTIK_NMS_ENCRYPTION_KEY=.*|MIKROTIK_NMS_ENCRYPTION_KEY=${NEW_ENC_KEY}|" "$ENV_FILE"
    else
        printf '\n# --- device password encryption (required while polling) ---\nMIKROTIK_NMS_ENCRYPTION_KEY=%s\n' "$NEW_ENC_KEY" >> "$ENV_FILE"
    fi
    log "generated MIKROTIK_NMS_ENCRYPTION_KEY in $ENV_FILE"
    warn "back up $ENV_FILE: without this key the stored device passwords cannot be read"
fi
# Default RouterOS credentials are no longer read: a device is added with its
# own username and password. Say so once if the file still carries a password.
if grep -Eq '^MIKROTIK_NMS_DEFAULT_ROS_PASS=.+' "$ENV_FILE"; then
    warn "MIKROTIK_NMS_DEFAULT_ROS_USER / MIKROTIK_NMS_DEFAULT_ROS_PASS in $ENV_FILE are no longer used — remove them (a device password does not belong in the environment)"
fi
# Neither is the certificate switch: every API-TLS session is verified against
# the fingerprint pinned on the device (Devices page), and a TLS device
# without one is not logged in to.
if grep -Eq '^MIKROTIK_NMS_ROS_TLS_VERIFY=' "$ENV_FILE"; then
    warn "MIKROTIK_NMS_ROS_TLS_VERIFY in $ENV_FILE is no longer used — remove it. Devices on API-TLS need their certificate fingerprint entered on the Devices page; the backend log counts the ones without"
fi

# Source the file so we can use its values during build.
set -a
# shellcheck disable=SC1090
. "$ENV_FILE"
set +a

# Reconcile baked frontend URLs on EXISTING installs. Historic env files
# always carried an absolute NEXT_PUBLIC_API_URL (the old installer wrote one
# unconditionally), which gets re-baked into the bundle on every deploy and
# breaks the UI under any other hostname. This installer serves the API on
# the same origin via Caddy, so unless the operator explicitly asks for an
# absolute URL this run, blank the baked values — in the env file and for
# this build.
if [[ $PUBLIC_URL_EXPLICIT -eq 1 ]]; then
    NEXT_PUBLIC_API_URL="$PUBLIC_URL"
    NEXT_PUBLIC_WS_URL="$PUBLIC_WS_URL"
    sed -i \
        -e "s|^NEXT_PUBLIC_API_URL=.*|NEXT_PUBLIC_API_URL=${PUBLIC_URL}|" \
        -e "s|^NEXT_PUBLIC_WS_URL=.*|NEXT_PUBLIC_WS_URL=${PUBLIC_WS_URL}|" \
        "$ENV_FILE"
    log "baking explicit public URL into the frontend: $PUBLIC_URL (persisted to $ENV_FILE)"
elif [[ -n "${NEXT_PUBLIC_API_URL:-}${NEXT_PUBLIC_WS_URL:-}" ]]; then
    warn "migrating $ENV_FILE to same-origin: blanking baked NEXT_PUBLIC_API_URL='${NEXT_PUBLIC_API_URL:-}'"
    warn "  (a baked absolute URL only works via that exact origin; pass --public-url"
    warn "   to this script if you really need one)"
    sed -i \
        -e "s|^NEXT_PUBLIC_API_URL=.*|NEXT_PUBLIC_API_URL=|" \
        -e "s|^NEXT_PUBLIC_WS_URL=.*|NEXT_PUBLIC_WS_URL=|" \
        "$ENV_FILE"
    NEXT_PUBLIC_API_URL=""
    NEXT_PUBLIC_WS_URL=""
fi

# ---- 7. build backend -------------------------------------------------------

log "building backend"
(
    cd "$SOURCE_DIR/backend"
    GOTOOLCHAIN=local CGO_ENABLED=0 /usr/local/go/bin/go build \
        -trimpath -ldflags="-s -w" \
        -o "$INSTALL_PREFIX/bin/mikrotik-nms" \
        ./cmd/mikrotik-nms
)
chown "$SERVICE_USER":"$SERVICE_USER" "$INSTALL_PREFIX/bin/mikrotik-nms"

# ---- 8. build frontend ------------------------------------------------------

log "building frontend (this can take a few minutes on first run)"

# Version stamp for the UI footer (sidebar): nearest release tag + exact
# commit, so a running deploy is identifiable at a glance. Falls back to the
# UI defaults (dev/local) outside a git checkout. Same vars the Docker build
# passes as build args.
APP_VERSION="$(git -C "$SOURCE_DIR" describe --tags --abbrev=0 2>/dev/null || true)"
APP_VERSION="${APP_VERSION#v}"
COMMIT_SHA="$(git -C "$SOURCE_DIR" rev-parse HEAD 2>/dev/null || true)"
log "frontend version stamp: v${APP_VERSION:-dev} (${COMMIT_SHA:-local})"

(
    cd "$SOURCE_DIR/frontend"
    # --include=dev is required because the sourced env file sets
    # NODE_ENV=production (for the runtime systemd unit), which would
    # otherwise make npm skip devDependencies — including the
    # Tailwind v4 PostCSS plugin that the build needs.
    npm ci --no-audit --no-fund --include=dev
    NEXT_PUBLIC_API_URL="$NEXT_PUBLIC_API_URL" \
    NEXT_PUBLIC_WS_URL="$NEXT_PUBLIC_WS_URL" \
    NEXT_PUBLIC_APP_VERSION="${APP_VERSION:-dev}" \
    NEXT_PUBLIC_COMMIT_SHA="${COMMIT_SHA:-local}" \
        npm run build
)

log "installing frontend standalone bundle"
FRONTEND_DEST="$INSTALL_PREFIX/frontend"
rm -rf "$FRONTEND_DEST"
install -d -m 0755 "$FRONTEND_DEST"
# Next.js standalone layout: standalone/server.js + .next/static + public
cp -a "$SOURCE_DIR/frontend/.next/standalone/." "$FRONTEND_DEST/"
install -d "$FRONTEND_DEST/.next"
cp -a "$SOURCE_DIR/frontend/.next/static" "$FRONTEND_DEST/.next/static"
if [[ -d "$SOURCE_DIR/frontend/public" ]]; then
    cp -a "$SOURCE_DIR/frontend/public" "$FRONTEND_DEST/public"
fi
chown -R "$SERVICE_USER":"$SERVICE_USER" "$FRONTEND_DEST"

# ---- 9. systemd units -------------------------------------------------------

log "installing systemd units"
install -m 0644 "$SCRIPT_DIR/systemd/mikrotik-nms-backend.service"  /etc/systemd/system/
install -m 0644 "$SCRIPT_DIR/systemd/mikrotik-nms-frontend.service" /etc/systemd/system/

# ---- 10. caddy --------------------------------------------------------------

log "installing Caddyfile"
CADDY_TEMPLATE="$SCRIPT_DIR/caddy/Caddyfile.example"
[[ -f "$CADDY_TEMPLATE" ]] || die "missing $CADDY_TEMPLATE"

# Substitute the hostname; for plain HTTP/auto-IP we use ':80'.
caddy_site="${HOSTNAME_ARG:-:80}"
if [[ -n "$HOSTNAME_ARG" && $NO_TLS -eq 1 ]]; then
    caddy_site="http://$HOSTNAME_ARG"
fi

sed "s|@@SITE@@|$caddy_site|g" "$CADDY_TEMPLATE" > /etc/caddy/Caddyfile
if [[ $TLS_INTERNAL -eq 1 ]]; then
    # Inject `tls internal` right after the opening brace of the site
    # block. Caddy will then issue a self-signed cert from its local CA
    # instead of trying to reach Let's Encrypt for a hostname that has
    # no public DNS record.
    sed -i "0,/^${caddy_site//./\\.} {\$/{s||${caddy_site//./\\.} {\n\ttls internal|}" /etc/caddy/Caddyfile
fi
chmod 0644 /etc/caddy/Caddyfile

# ---- 11. start everything ---------------------------------------------------

log "reloading systemd and (re)starting services"
systemctl daemon-reload
systemctl enable mikrotik-nms-backend.service mikrotik-nms-frontend.service
# Use `restart` so re-runs of install.sh actually pick up the rebuilt
# binary / frontend bundle. `enable --now` is a no-op when the unit is
# already active and would silently keep the old process alive.
systemctl restart mikrotik-nms-backend.service
systemctl restart mikrotik-nms-frontend.service
systemctl restart caddy.service || systemctl enable --now caddy.service

sleep 1
log "service status:"
systemctl --no-pager --lines=0 status mikrotik-nms-backend.service mikrotik-nms-frontend.service caddy.service || true

cat <<EOF

============================================================================
  MikroTik NMS installed.

  Public URL : $PUBLIC_URL
  Backend    : 127.0.0.1:8080  (systemd: mikrotik-nms-backend)
  Frontend   : 127.0.0.1:3000  (systemd: mikrotik-nms-frontend)
  Reverse pr.: caddy           (config: /etc/caddy/Caddyfile)
  Flow in    : ${MIKROTIK_NMS_FLOW_LISTEN:-off} (udp, MIKROTIK_NMS_FLOW_LISTEN)
  Polling    : ${MIKROTIK_NMS_POLLERS:-off} — targets: ${MIKROTIK_NMS_ALLOWED_TARGET_CIDRS:-<none: set MIKROTIK_NMS_ALLOWED_TARGET_CIDRS>}

  Config     : $ENV_FILE
  Database   : $DATA_DIR/mikrotik-nms.db
  Binaries   : $INSTALL_PREFIX/

  First-run admin setup:
    Open $PUBLIC_URL in a browser and create the initial admin user.

  Logs:
    journalctl -u mikrotik-nms-backend  -f
    journalctl -u mikrotik-nms-frontend -f
    journalctl -u caddy                 -f
============================================================================
EOF
