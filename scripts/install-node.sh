#!/usr/bin/env bash
# Open Litchi Linux Homelab / VPS Node Installer (`litchi-node` + Incus + isolation + base VM).
#
# Idempotent installer supporting both:
#   curl -fsSL <control-tower>/install/node.sh | sudo bash -s -- --server <url> --join-token <token>
# and streaming over SSH stdin from litchi-server's SSH Provisioner.
set -euo pipefail

SERVER_RAW=""
SERVER_HTTP_URL=""
SERVER_WS_URL=""
JOIN_TOKEN=""
NODE_TOKEN=""
NODE_NAME=""
TAGS="homelab,kvm"
POOL_SIZE="50GiB"
VERSION=""
REPO="prometeucorp/open-litchi"
SKIP_BASE_IMAGE=0
BUILD_BASE_LOCALLY=0
FORCE_BASE_IMAGE=0
BUNDLE_URL=""
BINARY_URL=""
CHECKSUMS_URL=""

ARCH=""
HAS_KVM=1
INCUS_GROUP="incus-admin"
TMP_DIR=""
RELEASE_TAG=""
VER_CLEAN=""
ASSET_URLS_FILE=""
CHECKSUMS_FILE=""

usage() {
  cat <<'EOF'
Usage: install-node.sh [OPTIONS]

Idempotently installs and enrolls an Open Litchi Linux node (Incus, bounded
storage pool, isolated WAN-only bridge/ACL/firewall, litchi-node systemd daemon,
and litchi-base-vm sandbox image).

Options:
  --server <http(s)://...>   Control Tower base URL (required; derives ws(s)://.../ws/node)
  --join-token <token>       One-time enrollment token from Control Tower (preferred)
  --node-token <token>       Legacy shared node token (alternative to --join-token)
  --name <node-name>         Node display name (default: hostname -s)
  --tags <csv>               Comma-separated node tags (default: homelab,kvm)
  --pool-size <size>         Bounded Incus storage pool cap (default: 50GiB)
  --version <vX.Y.Z|latest>  Release version to install (default: Control Tower version,
                             falling back to latest GitHub Release / pre-release)
  --repo <owner/repo>        GitHub repository (default: prometeucorp/open-litchi)
  --skip-base-image          Skip importing/building litchi-base-vm
  --build-base-locally       Skip prebuilt VM image download and build locally
  --force-base-image         Re-import/rebuild litchi-base-vm even if already present
  --bundle-url <url>         Override litchi-vm-bundle tarball URL (airgapped/local test)
  --binary-url <url>         Override litchi-node tarball or binary URL (airgapped/local test)
  --checksums-url <url>      Override checksums.txt URL for custom URLs
  -h, --help                 Show this help message
EOF
}

step() {
  local name="$1"
  shift
  printf '==> [step:%s] %s\n' "$name" "$*"
}

log() {
  printf '[litchi-install] %s\n' "$*"
}

warn() {
  printf '[litchi-install] WARN: %s\n' "$*" >&2
}

die() {
  printf '[litchi-install] ERROR: %s\n' "$*" >&2
  exit 1
}

cleanup() {
  if [[ -n "${TMP_DIR:-}" && -d "$TMP_DIR" ]]; then
    rm -rf "$TMP_DIR"
  fi
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --server)
        [[ $# -ge 2 ]] || die "--server requires an argument"
        SERVER_RAW="$2"
        shift 2
        ;;
      --join-token)
        [[ $# -ge 2 ]] || die "--join-token requires an argument"
        JOIN_TOKEN="$2"
        shift 2
        ;;
      --node-token)
        [[ $# -ge 2 ]] || die "--node-token requires an argument"
        NODE_TOKEN="$2"
        shift 2
        ;;
      --name)
        [[ $# -ge 2 ]] || die "--name requires an argument"
        NODE_NAME="$2"
        shift 2
        ;;
      --tags)
        [[ $# -ge 2 ]] || die "--tags requires an argument"
        TAGS="$2"
        shift 2
        ;;
      --pool-size)
        [[ $# -ge 2 ]] || die "--pool-size requires an argument"
        POOL_SIZE="$2"
        shift 2
        ;;
      --version)
        [[ $# -ge 2 ]] || die "--version requires an argument"
        VERSION="$2"
        shift 2
        ;;
      --repo)
        [[ $# -ge 2 ]] || die "--repo requires an argument"
        REPO="$2"
        shift 2
        ;;
      --skip-base-image)
        SKIP_BASE_IMAGE=1
        shift
        ;;
      --build-base-locally)
        BUILD_BASE_LOCALLY=1
        shift
        ;;
      --force-base-image)
        FORCE_BASE_IMAGE=1
        shift
        ;;
      --bundle-url)
        [[ $# -ge 2 ]] || die "--bundle-url requires an argument"
        BUNDLE_URL="$2"
        shift 2
        ;;
      --binary-url)
        [[ $# -ge 2 ]] || die "--binary-url requires an argument"
        BINARY_URL="$2"
        shift 2
        ;;
      --checksums-url)
        [[ $# -ge 2 ]] || die "--checksums-url requires an argument"
        CHECKSUMS_URL="$2"
        shift 2
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "Unknown argument: $1 (use --help)"
        ;;
    esac
  done
}

normalize_server_urls() {
  [[ -n "$SERVER_RAW" ]] || die "--server <http(s)://...> is required"
  local cleaned="${SERVER_RAW%/}"

  case "$cleaned" in
    http://*)
      SERVER_HTTP_URL="$cleaned"
      SERVER_WS_URL="ws://${cleaned#http://}/ws/node"
      ;;
    https://*)
      SERVER_HTTP_URL="$cleaned"
      SERVER_WS_URL="wss://${cleaned#https://}/ws/node"
      ;;
    ws://*)
      if [[ "$cleaned" == */ws/node ]]; then
        SERVER_WS_URL="$cleaned"
        SERVER_HTTP_URL="http://${cleaned#ws://}"
        SERVER_HTTP_URL="${SERVER_HTTP_URL%/ws/node}"
      else
        SERVER_WS_URL="${cleaned}/ws/node"
        SERVER_HTTP_URL="http://${cleaned#ws://}"
      fi
      ;;
    wss://*)
      if [[ "$cleaned" == */ws/node ]]; then
        SERVER_WS_URL="$cleaned"
        SERVER_HTTP_URL="https://${cleaned#wss://}"
        SERVER_HTTP_URL="${SERVER_HTTP_URL%/ws/node}"
      else
        SERVER_WS_URL="${cleaned}/ws/node"
        SERVER_HTTP_URL="https://${cleaned#wss://}"
      fi
      ;;
    *)
      die "--server must start with http://, https://, ws://, or wss:// (got: ${SERVER_RAW})"
      ;;
  esac
}

run_preflight() {
  step preflight "Checking Linux host prerequisites..."

  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    die "Must run as root (use sudo)"
  fi

  local os_name
  os_name="$(uname -s)"
  [[ "$os_name" == "Linux" ]] || die "litchi-node installer supports Linux only (detected: ${os_name})"

  local machine
  machine="$(uname -m)"
  case "$machine" in
    x86_64|amd64)  ARCH="amd64" ;;
    aarch64|arm64) ARCH="arm64" ;;
    *)             die "Unsupported architecture: ${machine} (supported: x86_64/amd64, aarch64/arm64)" ;;
  esac

  normalize_server_urls

  if [[ -z "$NODE_NAME" ]]; then
    NODE_NAME="$(hostname -s 2>/dev/null || hostname 2>/dev/null || echo 'litchi-node')"
  fi

  # Normalize bare numeric pool sizes (e.g. "50" -> "50GiB")
  if [[ "$POOL_SIZE" =~ ^[0-9]+$ ]]; then
    POOL_SIZE="${POOL_SIZE}GiB"
  fi

  if [[ -z "$JOIN_TOKEN" && -z "$NODE_TOKEN" && ! -f /etc/litchi/node.env ]]; then
    die "Either --join-token or --node-token is required for first-time node enrollment."
  fi

  local distro_pretty="Linux"
  local distro_id=""
  local distro_like=""
  if [[ -r /etc/os-release ]]; then
    # shellcheck disable=SC1091
    distro_pretty="$(. /etc/os-release && echo "${PRETTY_NAME:-Linux}")"
    # shellcheck disable=SC1091
    distro_id="$(. /etc/os-release && echo "${ID:-}")"
    # shellcheck disable=SC1091
    distro_like="$(. /etc/os-release && echo "${ID_LIKE:-}")"
  fi
  log "Host: ${distro_pretty} (${ARCH}), node name: ${NODE_NAME}, pool cap: ${POOL_SIZE}"

  case "${distro_id} ${distro_like}" in
    *ubuntu*|*debian*)
      ;;
    *)
      if ! command -v apt-get >/dev/null 2>&1; then
        if ! command -v incus >/dev/null 2>&1; then
          die "Automatic Incus installation requires Ubuntu/Debian (apt-get). Install Incus manually on ${distro_pretty} and re-run."
        fi
        warn "Non-Debian/Ubuntu distro detected (${distro_pretty}); using pre-installed Incus."
      fi
      ;;
  esac

  if [[ -e /dev/kvm ]]; then
    HAS_KVM=1
    log "KVM hardware virtualization: available (/dev/kvm)"
  else
    HAS_KVM=0
    warn "/dev/kvm not detected — KVM VMs require hardware virtualization; Incus system container fallback remains available."
  fi

  if [[ -r /proc/meminfo ]]; then
    local mem_total_kb mem_avail_kb mem_total_gb mem_avail_gb
    mem_total_kb="$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo || echo 0)"
    mem_avail_kb="$(awk '/^MemAvailable:/ {print $2; exit}' /proc/meminfo || echo 0)"
    mem_total_gb=$(( mem_total_kb / 1024 / 1024 ))
    mem_avail_gb=$(( mem_avail_kb / 1024 / 1024 ))
    log "Memory: ${mem_total_gb} GiB total, ${mem_avail_gb} GiB available"
    if [[ "$mem_total_gb" -lt 4 ]]; then
      warn "Host has less than 4 GiB RAM; sandbox VMs default to 4 GiB (tune limits.memory per project in litchi.yaml)."
    fi
  fi

  local disk_avail_gb
  disk_avail_gb="$(df -BG --output=avail / 2>/dev/null | awk 'NR==2 {gsub(/[^0-9]/, "", $1); print $1}' || echo 0)"
  if [[ "$disk_avail_gb" -gt 0 ]]; then
    log "Disk free on /: ${disk_avail_gb} GiB"
    if [[ "$disk_avail_gb" -lt 20 ]]; then
      warn "Less than 20 GiB free on /; ensure enough space for pool (${POOL_SIZE}) and base VM image."
    fi
  fi
}

install_incus_and_user() {
  step incus "Installing Incus, KVM packages, and preparing litchi service user..."

  if command -v apt-get >/dev/null 2>&1; then
    local pkgs=(
      incus
      incus-client
      dnsmasq-base
      qemu-utils
      swtpm
      btrfs-progs
      squashfs-tools
      uidmap
      iptables
      curl
      tar
      ca-certificates
    )
    local optional_pkgs=(incus-agent zstd)
    if [[ "$ARCH" == "amd64" ]]; then
      pkgs+=(qemu-system-x86 ovmf)
      optional_pkgs+=(ipxe-qemu-256k-compat-efi-roms)
    else
      pkgs+=(qemu-system-arm qemu-efi-aarch64)
    fi

    local missing=()
    local missing_optional=()
    local pkg
    for pkg in "${pkgs[@]}"; do
      if ! dpkg-query -W -f='${Status}\n' "$pkg" 2>/dev/null | grep -q '^install ok installed$'; then
        missing+=("$pkg")
      fi
    done
    for pkg in "${optional_pkgs[@]}"; do
      if ! dpkg-query -W -f='${Status}\n' "$pkg" 2>/dev/null | grep -q '^install ok installed$'; then
        missing_optional+=("$pkg")
      fi
    done

    if [[ "${#missing[@]}" -gt 0 || "${#missing_optional[@]}" -gt 0 ]]; then
      export DEBIAN_FRONTEND=noninteractive
      log "Updating apt package index..."
      apt-get update -qq </dev/null

      for pkg in "${missing_optional[@]}"; do
        if apt-cache show "$pkg" </dev/null >/dev/null 2>&1; then
          missing+=("$pkg")
        fi
      done

      if [[ "${#missing[@]}" -gt 0 ]]; then
        if ! command -v incus >/dev/null 2>&1 && ! apt-cache show incus </dev/null >/dev/null 2>&1; then
          die "Package 'incus' is not available in configured apt repositories. Use Ubuntu 24.04+ or add the Zabbly Incus repository (https://pkgs.zabbly.com/) and re-run."
        fi
        log "Installing packages: ${missing[*]}"
        apt-get install -y "${missing[@]}" </dev/null
      fi
    else
      log "All required Incus and KVM packages are already installed."
    fi
  fi

  command -v incus >/dev/null 2>&1 || die "'incus' CLI not found after package installation"
  command -v curl >/dev/null 2>&1 || die "'curl' not found in PATH"
  command -v tar >/dev/null 2>&1 || die "'tar' not found in PATH"

  log "Enabling and starting incus.socket and incus.service..."
  systemctl enable --now incus.socket </dev/null || true
  systemctl enable --now incus.service </dev/null

  local incus_ready=0
  local i
  for i in $(seq 1 30); do
    if incus info </dev/null >/dev/null 2>&1; then
      incus_ready=1
      break
    fi
    sleep 1
  done
  [[ "$incus_ready" -eq 1 ]] || die "Incus daemon did not become ready within 30s"

  if [[ -S /var/lib/incus/unix.socket ]]; then
    local sock_group
    sock_group="$(stat -c '%G' /var/lib/incus/unix.socket 2>/dev/null || true)"
    if [[ -n "$sock_group" && "$sock_group" != "root" && "$sock_group" != "UNKNOWN" ]]; then
      INCUS_GROUP="$sock_group"
    fi
  fi

  if ! id -u litchi >/dev/null 2>&1; then
    log "Creating unprivileged 'litchi' system user..."
    useradd --system --user-group --home-dir /var/lib/litchi --shell /usr/sbin/nologin litchi </dev/null
  fi

  if getent group "$INCUS_GROUP" >/dev/null 2>&1; then
    usermod -aG "$INCUS_GROUP" litchi </dev/null
  else
    warn "Group '${INCUS_GROUP}' does not exist; ensure user 'litchi' can access Incus Unix socket."
  fi

  install -d -m 0750 -o root -g litchi /etc/litchi
  install -d -m 0700 -o litchi -g litchi /var/lib/litchi
  install -d -m 0755 -o root -g root /opt/open-litchi

  if [[ -x /opt/open-litchi/scripts/setup-incus-network.sh ]]; then
    log "Applying Incus storage pool (${POOL_SIZE}), isolated bridge, ACL, and firewall rules..."
    LITCHI_POOL_SIZE="$POOL_SIZE" bash /opt/open-litchi/scripts/setup-incus-network.sh </dev/null
  else
    log "Incus daemon ready; isolated storage pool and firewall will be configured from verified bundle."
  fi
}

github_curl() {
  local url="$1"
  local out="$2"
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    curl -fsSL \
      -H "Accept: application/vnd.github+json" \
      -H "Authorization: Bearer ${GITHUB_TOKEN}" \
      -H "User-Agent: open-litchi-node-installer" \
      "$url" -o "$out" </dev/null
  else
    curl -fsSL \
      -H "Accept: application/vnd.github+json" \
      -H "User-Agent: open-litchi-node-installer" \
      "$url" -o "$out" </dev/null
  fi
}

extract_first_tag_from_json() {
  local file="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$file" <<'PY' 2>/dev/null || true
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    data = json.load(f)
if isinstance(data, dict):
    tag = data.get("tag_name") or ""
    if tag and not data.get("draft"):
        print(tag)
elif isinstance(data, list):
    for rel in data:
        if isinstance(rel, dict) and not rel.get("draft") and rel.get("tag_name"):
            print(rel["tag_name"])
            break
PY
    return 0
  fi

  tr ',' '\n' < "$file" \
    | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
    | awk 'NR==1 {print}'
}

extract_asset_urls() {
  local file="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$file" <<'PY' 2>/dev/null || true
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    data = json.load(f)
for asset in data.get("assets", []) if isinstance(data, dict) else []:
    url = asset.get("browser_download_url")
    if url:
        print(url)
PY
    return 0
  fi

  tr ',' '\n' < "$file" \
    | sed -n 's/.*"browser_download_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

query_server_version() {
  local health_json="${TMP_DIR}/health.json"
  if ! curl -fsSL --connect-timeout 5 --max-time 10 "${SERVER_HTTP_URL}/api/v1/health" -o "$health_json" </dev/null 2>/dev/null; then
    return 0
  fi

  local ver=""
  if command -v python3 >/dev/null 2>&1; then
    ver="$(python3 - "$health_json" <<'PY' 2>/dev/null || true
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    d = json.load(f)
v = (d.get("version") or "").strip()
if v:
    print(v)
PY
)"
  else
    ver="$(tr ',' '\n' < "$health_json" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | awk 'NR==1 {print}')"
  fi

  case "$ver" in
    ""|"dev"|"unknown"|"none")
      return 0
      ;;
    *)
      printf '%s\n' "$ver"
      ;;
  esac
}

resolve_release() {
  local release_json="${TMP_DIR}/release.json"
  local api_base="https://api.github.com/repos/${REPO}"
  ASSET_URLS_FILE="${TMP_DIR}/asset_urls.txt"
  : > "$ASSET_URLS_FILE"

  if [[ -z "$VERSION" ]]; then
    local server_ver
    server_ver="$(query_server_version || true)"
    if [[ -n "$server_ver" ]]; then
      log "Control Tower reports version '${server_ver}'; matching release."
      VERSION="$server_ver"
    else
      VERSION="latest"
    fi
  fi

  RELEASE_TAG=""
  if [[ "$VERSION" == "latest" ]]; then
    if github_curl "${api_base}/releases/latest" "$release_json" 2>/dev/null; then
      RELEASE_TAG="$(extract_first_tag_from_json "$release_json")"
    fi
    if [[ -z "$RELEASE_TAG" ]]; then
      log "No stable GitHub Release found yet; checking pre-releases..."
      local list_json="${TMP_DIR}/releases.json"
      if github_curl "${api_base}/releases?per_page=10" "$list_json" 2>/dev/null; then
        RELEASE_TAG="$(extract_first_tag_from_json "$list_json")"
      fi
      if [[ -n "$RELEASE_TAG" ]]; then
        github_curl "${api_base}/releases/tags/${RELEASE_TAG}" "$release_json" 2>/dev/null || rm -f "$release_json"
      fi
    fi
    [[ -n "$RELEASE_TAG" ]] || die "Could not resolve any GitHub Release for ${REPO}. Pass --version <tag> or --binary-url/--bundle-url."
  elif [[ "$VERSION" == "edge" ]]; then
    RELEASE_TAG="edge"
    github_curl "${api_base}/releases/tags/edge" "$release_json" 2>/dev/null || rm -f "$release_json"
  else
    RELEASE_TAG="$VERSION"
    if ! github_curl "${api_base}/releases/tags/${RELEASE_TAG}" "$release_json" 2>/dev/null; then
      if [[ "$RELEASE_TAG" != v* ]] && github_curl "${api_base}/releases/tags/v${RELEASE_TAG}" "$release_json" 2>/dev/null; then
        RELEASE_TAG="v${RELEASE_TAG}"
      else
        rm -f "$release_json"
      fi
    fi
  fi

  VER_CLEAN="${RELEASE_TAG#v}"
  if [[ -s "$release_json" ]]; then
    extract_asset_urls "$release_json" > "$ASSET_URLS_FILE"
  fi
  log "Resolved release tag: ${RELEASE_TAG}"
}

find_asset_url() {
  local exact_name="$1"
  local regex_fallback="$2"
  local found=""

  if [[ -s "$ASSET_URLS_FILE" ]]; then
    found="$(awk -v suf="/${exact_name}" 'length($0) >= length(suf) && substr($0, length($0) - length(suf) + 1) == suf {print; exit}' "$ASSET_URLS_FILE" || true)"
    if [[ -z "$found" && -n "$regex_fallback" ]]; then
      found="$(awk -v pat="$regex_fallback" '$0 ~ pat {print; exit}' "$ASSET_URLS_FILE" || true)"
    fi
  fi

  if [[ -z "$found" ]]; then
    found="https://github.com/${REPO}/releases/download/${RELEASE_TAG}/${exact_name}"
  fi
  printf '%s\n' "$found"
}

compute_sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    die "Neither 'sha256sum' nor 'shasum' found; cannot verify SHA-256 checksums"
  fi
}

verify_checksum() {
  local file="$1"
  local asset_name="$2"
  local checksums_file="$3"

  local expected
  expected="$(awk -v f="$asset_name" '
    {
      name = $2
      sub(/^\*/, "", name)
      sub(/^\.\//, "", name)
      if (name == f) { print $1; exit }
    }
  ' "$checksums_file")"

  [[ -n "$expected" ]] || die "Asset '${asset_name}' not found in checksums file; refusing unverified download."

  local actual
  actual="$(compute_sha256 "$file")"
  if [[ "$actual" != "$expected" ]]; then
    die "SHA-256 mismatch for ${asset_name}! Expected ${expected}, got ${actual}."
  fi
  log "SHA-256 verified for ${asset_name}"
}

install_firewall_persistence() {
  cat >/etc/systemd/system/litchi-incus-firewall.service <<'EOF'
[Unit]
Description=Open Litchi Incus Sandbox Firewall Rules
Documentation=https://github.com/prometeucorp/open-litchi
After=network-online.target incus.service docker.service
Wants=network-online.target incus.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/opt/open-litchi/scripts/setup-incus-network.sh --firewall-only

[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 /etc/systemd/system/litchi-incus-firewall.service
  systemctl daemon-reload </dev/null
  systemctl enable litchi-incus-firewall.service </dev/null >/dev/null 2>&1 || true

  if [[ -f /etc/systemd/system/docker-user-fw.service || -f /usr/local/sbin/docker-user-fw.sh ]]; then
    mkdir -p /etc/systemd/system/docker-user-fw.service.d
    cat >/etc/systemd/system/docker-user-fw.service.d/10-litchi-incus.conf <<'EOF'
[Service]
ExecStartPost=/opt/open-litchi/scripts/setup-incus-network.sh --firewall-only
EOF
    chmod 0644 /etc/systemd/system/docker-user-fw.service.d/10-litchi-incus.conf
    systemctl daemon-reload </dev/null
  fi
}

install_binaries_and_bundle() {
  step binaries "Downloading and verifying Open Litchi node binaries and VM bundle..."

  local need_release_meta=0
  if [[ -z "$BINARY_URL" || -z "$BUNDLE_URL" ]]; then
    need_release_meta=1
  elif [[ "$SKIP_BASE_IMAGE" -eq 0 && "$BUILD_BASE_LOCALLY" -eq 0 ]]; then
    need_release_meta=1
  fi

  if [[ "$need_release_meta" -eq 1 ]]; then
    resolve_release
  fi

  CHECKSUMS_FILE="${TMP_DIR}/checksums.txt"
  if [[ -n "$CHECKSUMS_URL" ]]; then
    log "Downloading checksums from ${CHECKSUMS_URL}..."
    curl -fsSL "$CHECKSUMS_URL" -o "$CHECKSUMS_FILE" </dev/null || die "Failed to download ${CHECKSUMS_URL}"
  elif [[ -z "$BINARY_URL" || -z "$BUNDLE_URL" ]]; then
    local csum_url
    csum_url="$(find_asset_url "checksums.txt" '/checksums[.]txt$')"
    log "Downloading checksums.txt (${RELEASE_TAG})..."
    curl -fsSL "$csum_url" -o "$CHECKSUMS_FILE" </dev/null || die "Failed to download ${csum_url}"
  else
    rm -f "$CHECKSUMS_FILE"
  fi

  # 1. Install litchi-node binary
  local node_url node_basename node_download
  if [[ -n "$BINARY_URL" ]]; then
    node_url="$BINARY_URL"
    node_basename="$(basename "${node_url%%\?*}")"
    node_download="${TMP_DIR}/${node_basename}"
    log "Downloading litchi-node from custom URL..."
    curl -fsSL "$node_url" -o "$node_download" </dev/null || die "Failed to download ${node_url}"
    if [[ -s "$CHECKSUMS_FILE" ]]; then
      verify_checksum "$node_download" "$node_basename" "$CHECKSUMS_FILE"
    else
      warn "Skipping SHA-256 check for custom --binary-url (pass --checksums-url to verify)."
    fi
  else
    local expected_node_asset="litchi-node_${VER_CLEAN}_linux_${ARCH}.tar.gz"
    node_url="$(find_asset_url "$expected_node_asset" "/litchi-node_[^/]*_linux_${ARCH}[.]tar[.]gz$")"
    node_basename="$(basename "$node_url")"
    node_download="${TMP_DIR}/${node_basename}"
    log "Downloading ${node_basename}..."
    curl -fsSL "$node_url" -o "$node_download" </dev/null || die "Failed to download ${node_url}"
    verify_checksum "$node_download" "$node_basename" "$CHECKSUMS_FILE"
  fi

  local node_src=""
  case "$node_basename" in
    *.tar.gz|*.tgz)
      local node_extract="${TMP_DIR}/node-extract"
      mkdir -p "$node_extract"
      tar -xzf "$node_download" -C "$node_extract" </dev/null
      if [[ -f "${node_extract}/litchi-node" ]]; then
        node_src="${node_extract}/litchi-node"
      else
        node_src="$(find "$node_extract" -maxdepth 3 -type f -name 'litchi-node' | awk 'NR==1 {print}')"
      fi
      [[ -n "$node_src" ]] || die "Archive ${node_basename} did not contain 'litchi-node'"
      ;;
    *)
      node_src="$node_download"
      ;;
  esac

  install -d -m 0755 -o litchi -g litchi /opt/open-litchi/bin
  install -m 0755 -o litchi -g litchi "$node_src" /opt/open-litchi/bin/.litchi-node.new
  mv -f /opt/open-litchi/bin/.litchi-node.new /opt/open-litchi/bin/litchi-node
  ln -sf /opt/open-litchi/bin/litchi-node "/usr/local/bin/.litchi-node.link.$$"
  mv -f "/usr/local/bin/.litchi-node.link.$$" /usr/local/bin/litchi-node
  log "Installed /usr/local/bin/litchi-node (-> /opt/open-litchi/bin/litchi-node)"

  # 2. Download & unpack litchi-vm-bundle into /opt/open-litchi/
  local bundle_url bundle_basename bundle_download
  if [[ -n "$BUNDLE_URL" ]]; then
    bundle_url="$BUNDLE_URL"
    bundle_basename="$(basename "${bundle_url%%\?*}")"
    bundle_download="${TMP_DIR}/${bundle_basename}"
    log "Downloading litchi-vm-bundle from custom URL..."
    curl -fsSL "$bundle_url" -o "$bundle_download" </dev/null || die "Failed to download ${bundle_url}"
    if [[ -s "$CHECKSUMS_FILE" ]]; then
      verify_checksum "$bundle_download" "$bundle_basename" "$CHECKSUMS_FILE"
    else
      warn "Skipping SHA-256 check for custom --bundle-url (pass --checksums-url to verify)."
    fi
  else
    local expected_bundle_asset="litchi-vm-bundle_${VER_CLEAN}_linux_${ARCH}.tar.gz"
    bundle_url="$(find_asset_url "$expected_bundle_asset" "/litchi-vm-bundle_[^/]*_linux_${ARCH}[.]tar[.]gz$")"
    bundle_basename="$(basename "$bundle_url")"
    bundle_download="${TMP_DIR}/${bundle_basename}"
    log "Downloading ${bundle_basename}..."
    curl -fsSL "$bundle_url" -o "$bundle_download" </dev/null || die "Failed to download ${bundle_url}"
    verify_checksum "$bundle_download" "$bundle_basename" "$CHECKSUMS_FILE"
  fi

  local bundle_stage="${TMP_DIR}/bundle-stage"
  mkdir -p "$bundle_stage"
  tar -xzf "$bundle_download" -C "$bundle_stage" </dev/null

  # Handle either flat bundle layout or single top-level directory
  local bundle_root="$bundle_stage"
  if [[ ! -d "${bundle_root}/vm-image" && ! -f "${bundle_root}/litchi-vm-agent" ]]; then
    local sub
    sub="$(find "$bundle_stage" -mindepth 1 -maxdepth 1 -type d | awk 'NR==1 {print}')"
    if [[ -n "$sub" && ( -d "${sub}/vm-image" || -f "${sub}/litchi-vm-agent" ) ]]; then
      bundle_root="$sub"
    fi
  fi

  install -d -m 0755 -o root -g root /opt/open-litchi
  if [[ -f "${bundle_root}/litchi-vm-agent" ]]; then
    install -m 0755 -o root -g root "${bundle_root}/litchi-vm-agent" /opt/open-litchi/litchi-vm-agent
  fi
  local dir_name
  for dir_name in vm-image litchi-mcp scripts; do
    if [[ -d "${bundle_root}/${dir_name}" ]]; then
      rm -rf "/opt/open-litchi/${dir_name}.new"
      cp -a "${bundle_root}/${dir_name}" "/opt/open-litchi/${dir_name}.new"
      rm -rf "/opt/open-litchi/${dir_name}"
      mv "/opt/open-litchi/${dir_name}.new" "/opt/open-litchi/${dir_name}"
    fi
  done

  [[ -f /opt/open-litchi/vm-image/build-base.sh ]] && chmod 0755 /opt/open-litchi/vm-image/build-base.sh
  [[ -f /opt/open-litchi/scripts/setup-incus-network.sh ]] && chmod 0755 /opt/open-litchi/scripts/setup-incus-network.sh
  log "Unpacked VM bundle into /opt/open-litchi/"

  # Converge Incus storage pool, isolated bridge/ACL/profile, and host iptables firewall
  if [[ -x /opt/open-litchi/scripts/setup-incus-network.sh ]]; then
    log "Configuring Incus storage pool (${POOL_SIZE}), isolated bridge, ACL, and firewall..."
    LITCHI_POOL_SIZE="$POOL_SIZE" bash /opt/open-litchi/scripts/setup-incus-network.sh </dev/null
    install_firewall_persistence
  else
    warn "/opt/open-litchi/scripts/setup-incus-network.sh missing from bundle; skipping network setup."
  fi
}

install_node_service() {
  local svc_dst="/etc/systemd/system/litchi-node.service"
  if [[ -f /opt/open-litchi/scripts/litchi-node.service.tmpl ]]; then
    cp /opt/open-litchi/scripts/litchi-node.service.tmpl "$svc_dst"
  else
    cat >"$svc_dst" <<'EOF'
[Unit]
Description=Open Litchi Node Daemon (litchi-node)
Documentation=https://github.com/prometeucorp/open-litchi
After=network-online.target incus.service docker.service litchi-incus-firewall.service
Wants=network-online.target incus.service

[Service]
Type=simple
User=litchi
Group=litchi
SupplementaryGroups=incus-admin
EnvironmentFile=/etc/litchi/node.env
WorkingDirectory=/var/lib/litchi
ExecStart=/usr/local/bin/litchi-node
Restart=always
RestartSec=5
TimeoutStopSec=30

NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ReadWritePaths=/opt/open-litchi/bin /var/lib/litchi
ProtectKernelTunables=true
ProtectControlGroups=true

[Install]
WantedBy=multi-user.target
EOF
  fi

  if [[ "$INCUS_GROUP" != "incus-admin" ]]; then
    sed -i "s/^SupplementaryGroups=.*/SupplementaryGroups=${INCUS_GROUP}/" "$svc_dst"
  fi
  chmod 0644 "$svc_dst"
}

enroll_and_start_node() {
  step enroll "Enrolling node '${NODE_NAME}' with Control Tower..."

  install -d -m 0750 -o root -g litchi /etc/litchi

  if [[ -n "$JOIN_TOKEN" ]]; then
    log "Exchanging join token for per-node credential..."
    /usr/local/bin/litchi-node \
      --enroll \
      --server-url "$SERVER_HTTP_URL" \
      --join-token "$JOIN_TOKEN" \
      --node-name "$NODE_NAME" \
      --tags "$TAGS" \
      --env-out /etc/litchi/node.env </dev/null
    JOIN_TOKEN=""
  elif [[ -n "$NODE_TOKEN" ]]; then
    log "Writing static node configuration to /etc/litchi/node.env..."
    local old_umask
    old_umask="$(umask)"
    umask 077
    cat >/etc/litchi/.node.env.tmp <<EOF
LITCHI_SERVER_URL=${SERVER_WS_URL}
LITCHI_NODE_NAME=${NODE_NAME}
LITCHI_NODE_TOKEN=${NODE_TOKEN}
LITCHI_NODE_TAGS=${TAGS}
LITCHI_DRIVER=incus
LITCHI_PROFILE=litchi-isolated
LITCHI_BASE_IMAGE_VM=litchi-base-vm
EOF
    mv -f /etc/litchi/.node.env.tmp /etc/litchi/node.env
    umask "$old_umask"
    NODE_TOKEN=""
  else
    log "Reusing existing node credentials in /etc/litchi/node.env"
  fi

  chown root:litchi /etc/litchi/node.env
  chmod 0640 /etc/litchi/node.env

  install_node_service

  log "Enabling and starting litchi-node.service..."
  systemctl daemon-reload </dev/null
  systemctl enable litchi-node.service </dev/null
  systemctl restart litchi-node.service </dev/null

  local active=0
  local i
  for i in $(seq 1 10); do
    if systemctl is-active --quiet litchi-node.service; then
      active=1
      break
    fi
    sleep 1
  done

  if [[ "$active" -ne 1 ]]; then
    journalctl -u litchi-node.service -n 20 --no-pager >&2 || true
    die "litchi-node.service failed to start (check journalctl -u litchi-node.service)"
  fi
  log "litchi-node.service is active and running."
}

import_incus_archive_atomic() {
  local alias_name="$1"
  shift
  # Remaining args are passed directly to `incus image import` (either 1 unified tarball or 2 split meta+disk files).

  if incus image info "$alias_name" </dev/null >/dev/null 2>&1; then
    local staging_alias="${alias_name}-staging-$$"
    incus image alias delete "$staging_alias" </dev/null >/dev/null 2>&1 || true
    incus image import "$@" --alias "$staging_alias" </dev/null
    local new_fp
    new_fp="$(incus image info "$staging_alias" </dev/null | awk '/^Fingerprint:/ {print $2; exit}')"
    [[ -n "$new_fp" ]] || die "Failed to determine fingerprint for newly imported image"
    incus image alias delete "$alias_name" </dev/null || true
    incus image alias create "$alias_name" "$new_fp" </dev/null
    incus image alias delete "$staging_alias" </dev/null || true
  else
    incus image import "$@" --alias "$alias_name" </dev/null
  fi
}

try_import_prebuilt_base_image() {
  local base_prefix="litchi-base-vm-linux-${ARCH}"
  local single_url=""
  local part_urls=()
  local sha_url=""
  local ext=""

  if [[ ! -s "$ASSET_URLS_FILE" ]]; then
    return 1
  fi

  # 1. Check single archive (.tar.zst, .tar.gz, or .tar.xz)
  for ext in tar.zst tar.gz tar.xz; do
    local ext_re="${ext//./[.]}"
    single_url="$(awk -v pat="/${base_prefix}[.]${ext_re}$" '$0 ~ pat {print; exit}' "$ASSET_URLS_FILE" || true)"
    if [[ -n "$single_url" ]]; then
      break
    fi
  done

  # 2. Otherwise check split chunks (.tar.zst.part.aa, .part.ab, ...)
  if [[ -z "$single_url" ]]; then
    ext="tar.zst"
    while IFS= read -r u; do
      [[ -n "$u" ]] && part_urls+=("$u")
    done < <(awk -v pat="/${base_prefix}[.]tar[.]zst[.]part[.][a-z0-9]+$" '$0 ~ pat {print}' "$ASSET_URLS_FILE" | LC_ALL=C sort)
  fi

  if [[ -z "$single_url" && "${#part_urls[@]}" -eq 0 ]]; then
    return 1
  fi

  if [[ "$ext" == "tar.zst" ]] && ! command -v zstd >/dev/null 2>&1; then
    warn "Prebuilt image is zstd-compressed but 'zstd' is not installed; falling back to local build."
    return 1
  fi

  sha_url="$(awk -v pat="/${base_prefix}[.]sha256$" '$0 ~ pat {print; exit}' "$ASSET_URLS_FILE" || true)"

  local archive_name="${base_prefix}.${ext}"
  local archive_path="${TMP_DIR}/${archive_name}"
  rm -f "$archive_path"

  if [[ -n "$single_url" ]]; then
    log "Downloading prebuilt VM image ${archive_name}..."
    curl -fsSL "$single_url" -o "$archive_path" </dev/null || {
      warn "Failed to download ${single_url}; falling back to local build."
      return 1
    }
  else
    log "Downloading prebuilt VM image ${archive_name} (${#part_urls[@]} split parts)..."
    local part_url part_file idx=0
    for part_url in "${part_urls[@]}"; do
      idx=$((idx + 1))
      part_file="${TMP_DIR}/base.part.${idx}"
      log "  part ${idx}/${#part_urls[@]}: $(basename "$part_url")"
      if ! curl -fsSL "$part_url" -o "$part_file" </dev/null; then
        rm -f "$part_file" "$archive_path"
        warn "Failed to download part ${idx}; falling back to local build."
        return 1
      fi
      cat "$part_file" >> "$archive_path"
      rm -f "$part_file"
    done
  fi

  # Verify SHA-256 checksum
  if [[ -n "$sha_url" ]]; then
    local sha_file="${TMP_DIR}/${base_prefix}.sha256"
    curl -fsSL "$sha_url" -o "$sha_file" </dev/null || die "Failed to download ${sha_url}"
    local expected_hash actual_hash
    expected_hash="$(awk 'NF>=1 {print $1; exit}' "$sha_file")"
    [[ -n "$expected_hash" ]] || die "Empty checksum in ${base_prefix}.sha256"
    actual_hash="$(compute_sha256 "$archive_path")"
    if [[ "$actual_hash" != "$expected_hash" ]]; then
      rm -f "$archive_path"
      die "SHA-256 mismatch for ${archive_name}! Expected ${expected_hash}, got ${actual_hash}."
    fi
    log "SHA-256 verified for ${archive_name}"
  elif [[ -s "$CHECKSUMS_FILE" ]] && awk -v f="$archive_name" '$2 == f || $2 == ("*" f) {found=1} END{exit !found}' "$CHECKSUMS_FILE"; then
    verify_checksum "$archive_path" "$archive_name" "$CHECKSUMS_FILE"
  else
    warn "No ${base_prefix}.sha256 published with prebuilt image; refusing unverified import and falling back to local build."
    rm -f "$archive_path"
    return 1
  fi

  # Inspect archive to distinguish unified Incus tarball vs split-export wrapper tarball
  local tar_entries=""
  case "$ext" in
    tar.zst) tar_entries="$(zstd -dc "$archive_path" | tar -tf - 2>/dev/null || true)" ;;
    tar.gz)  tar_entries="$(tar -tzf "$archive_path" 2>/dev/null || true)" ;;
    tar.xz)  tar_entries="$(tar -tJf "$archive_path" 2>/dev/null || true)" ;;
  esac

  log "Importing prebuilt VM image into Incus as 'litchi-base-vm'..."
  if printf '%s\n' "$tar_entries" | grep -Eq '^(\./)?metadata\.yaml$'; then
    import_incus_archive_atomic "litchi-base-vm" "$archive_path"
  else
    local unpack_dir="${TMP_DIR}/base-image-unpack"
    mkdir -p "$unpack_dir"
    case "$ext" in
      tar.zst) zstd -dc "$archive_path" | tar -xf - -C "$unpack_dir" </dev/null ;;
      tar.gz)  tar -xzf "$archive_path" -C "$unpack_dir" </dev/null ;;
      tar.xz)  tar -xJf "$archive_path" -C "$unpack_dir" </dev/null ;;
    esac
    rm -f "$archive_path"

    local meta_file disk_file
    meta_file="$(find "$unpack_dir" -maxdepth 2 -type f \( -name '*.tar.gz' -o -name '*.tar.xz' -o -name '*.tar.zst' -o -name '*.tar' \) | awk 'NR==1 {print}')"
    disk_file="$(find "$unpack_dir" -maxdepth 2 -type f \( -name '*.img' -o -name '*.root' -o -name '*.qcow2' -o -name '*.raw' -o -name '*.squashfs' -o -name 'disk.*' \) | awk 'NR==1 {print}')"

    if [[ -n "$meta_file" && -n "$disk_file" ]]; then
      import_incus_archive_atomic "litchi-base-vm" "$meta_file" "$disk_file"
    elif [[ -n "$meta_file" ]]; then
      import_incus_archive_atomic "litchi-base-vm" "$meta_file"
    else
      die "Unrecognized prebuilt image archive layout in ${archive_name}"
    fi
  fi

  rm -f "$archive_path"
  log "Imported prebuilt 'litchi-base-vm' successfully."
  return 0
}

setup_base_image() {
  step base-image "Preparing Open Litchi sandbox base image..."

  if [[ "$SKIP_BASE_IMAGE" -eq 1 ]]; then
    log "Skipping base image installation (--skip-base-image set)."
    return 0
  fi

  local target_alias="litchi-base-vm"
  if [[ "$HAS_KVM" -eq 0 ]]; then
    target_alias="litchi-base-container"
  fi

  if incus image info "$target_alias" </dev/null >/dev/null 2>&1 && [[ "$FORCE_BASE_IMAGE" -eq 0 ]]; then
    log "Incus image '${target_alias}' already exists; skipping (use --force-base-image to refresh)."
    return 0
  fi

  if [[ "$HAS_KVM" -eq 1 && "$BUILD_BASE_LOCALLY" -eq 0 ]]; then
    if try_import_prebuilt_base_image; then
      return 0
    fi
    log "Prebuilt image unavailable for ${ARCH}; building base image locally..."
  fi

  [[ -x /opt/open-litchi/vm-image/build-base.sh ]] || die "/opt/open-litchi/vm-image/build-base.sh not found"
  [[ -f /opt/open-litchi/litchi-vm-agent ]] || die "/opt/open-litchi/litchi-vm-agent not found"
  [[ -d /opt/open-litchi/litchi-mcp ]] || die "/opt/open-litchi/litchi-mcp not found"

  if [[ "$HAS_KVM" -eq 1 ]]; then
    log "Building 'litchi-base-vm' locally via /opt/open-litchi/vm-image/build-base.sh..."
    /opt/open-litchi/vm-image/build-base.sh \
      --mode vm \
      --alias litchi-base-vm \
      --vm-agent-bin /opt/open-litchi/litchi-vm-agent \
      --mcp-dir /opt/open-litchi/litchi-mcp \
      --profile litchi-isolated \
      --storage litchi-pool </dev/null
  else
    warn "/dev/kvm is unavailable on this host; building Incus system container base image 'litchi-base-container' instead."
    /opt/open-litchi/vm-image/build-base.sh \
      --mode container \
      --alias litchi-base-container \
      --vm-agent-bin /opt/open-litchi/litchi-vm-agent \
      --mcp-dir /opt/open-litchi/litchi-mcp \
      --profile litchi-isolated \
      --storage litchi-pool </dev/null
  fi
}

main() {
  parse_args "$@"

  TMP_DIR="$(mktemp -d)"
  trap cleanup EXIT INT TERM

  run_preflight
  install_incus_and_user
  install_binaries_and_bundle
  enroll_and_start_node
  setup_base_image

  step done "Node installed and connected."
  log "Node '${NODE_NAME}' is running under systemd (litchi-node.service) and connecting to ${SERVER_WS_URL}."
}

main "$@"
