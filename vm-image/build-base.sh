#!/usr/bin/env bash
# Build and publish a clean, secret-free Open Litchi base image for Incus
# (KVM VM by default, or Incus system container with --mode container).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
SYSTEMD_DIR="${SCRIPT_DIR}/systemd"

MODE="vm"
ALIAS=""
SOURCE_IMAGE="images:ubuntu/24.04/cloud"
VM_AGENT_BIN="${REPO_ROOT}/dist/linux-amd64/litchi-vm-agent"
MCP_DIR="${REPO_ROOT}/packages/litchi-mcp"
PROFILE=""
STORAGE_POOL=""
EXPORT_DIR=""
KEEP_BUILDER=0

usage() {
  cat <<'EOF'
Usage: build-base.sh [OPTIONS]

Build and publish an Open Litchi base image in Incus (Ubuntu 24.04 + Docker CE +
Node.js 24 + Xvfb/Openbox/x11vnc + Playwright/Chromium + Claude Code CLI +
Google Antigravity CLI (agy) + litchi-vm-agent + litchi-mcp). Never bakes
secrets, API keys, or OAuth tokens.

Options:
  --mode vm|container        Instance runtime mode (default: vm)
  --alias <name>             Published Incus image alias
                             (default: litchi-base-vm or litchi-base-container)
  --vm-agent-bin <path>      Path to Linux amd64 litchi-vm-agent binary
                             (default: dist/linux-amd64/litchi-vm-agent)
  --mcp-dir <path>           Path to built packages/litchi-mcp directory
                             (default: packages/litchi-mcp)
  --source-image <image>     Source Incus image (default: images:ubuntu/24.04/cloud)
  --profile <name>           Optional Incus profile for the temporary builder
  --storage <pool>           Optional Incus storage pool for the temporary builder
  --export-dir <dir>         Optional directory to export the published Incus image
                             (alias: --export) for release packaging
  --keep-builder             Keep builder instance on failure for debugging
  -h, --help                 Show this help message
EOF
}

log() {
  printf '[litchi-build-base] %s\n' "$*"
}

die() {
  printf '[litchi-build-base] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)
      [[ $# -ge 2 ]] || die "--mode requires an argument"
      MODE="$2"
      shift 2
      ;;
    --alias)
      [[ $# -ge 2 ]] || die "--alias requires an argument"
      ALIAS="$2"
      shift 2
      ;;
    --vm-agent-bin)
      [[ $# -ge 2 ]] || die "--vm-agent-bin requires an argument"
      VM_AGENT_BIN="$2"
      shift 2
      ;;
    --mcp-dir)
      [[ $# -ge 2 ]] || die "--mcp-dir requires an argument"
      MCP_DIR="$2"
      shift 2
      ;;
    --source-image)
      [[ $# -ge 2 ]] || die "--source-image requires an argument"
      SOURCE_IMAGE="$2"
      shift 2
      ;;
    --profile)
      [[ $# -ge 2 ]] || die "--profile requires an argument"
      PROFILE="$2"
      shift 2
      ;;
    --storage)
      [[ $# -ge 2 ]] || die "--storage requires an argument"
      STORAGE_POOL="$2"
      shift 2
      ;;
    --export-dir|--export)
      [[ $# -ge 2 ]] || die "$1 requires an argument"
      EXPORT_DIR="$2"
      shift 2
      ;;
    --keep-builder)
      KEEP_BUILDER=1
      shift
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

case "$MODE" in
  vm)
    : "${ALIAS:=litchi-base-vm}"
    ;;
  container)
    : "${ALIAS:=litchi-base-container}"
    ;;
  *)
    die "Invalid --mode '${MODE}' (expected 'vm' or 'container')"
    ;;
esac

command -v incus >/dev/null 2>&1 || die "'incus' CLI not found in PATH"
[[ -f "$VM_AGENT_BIN" ]] || die "litchi-vm-agent binary not found at '${VM_AGENT_BIN}' (run 'make build-linux' first)"
[[ -d "$MCP_DIR" ]] || die "litchi-mcp directory not found at '${MCP_DIR}'"
[[ -f "${MCP_DIR}/package.json" ]] || die "${MCP_DIR}/package.json not found"
[[ -f "${MCP_DIR}/dist/index.js" ]] || die "${MCP_DIR}/dist/index.js not found (run 'make mcp' first)"

for unit in litchi-xvfb.service litchi-vnc.service litchi-browser.service litchi-vm-agent.service; do
  [[ -f "${SYSTEMD_DIR}/${unit}" ]] || die "Missing systemd unit: ${SYSTEMD_DIR}/${unit}"
done

if command -v file >/dev/null 2>&1; then
  bin_desc="$(file -b "$VM_AGENT_BIN" || true)"
  if [[ "$bin_desc" != *"ELF"* ]]; then
    die "Expected Linux ELF binary for --vm-agent-bin, got: ${bin_desc}"
  fi
fi

BUILDER="litchi-builder-${MODE}-$(date +%Y%m%d%H%M%S)"
TMPDIR_LOCAL="$(mktemp -d)"
BUILD_SUCCEEDED=0

cleanup() {
  rm -rf "$TMPDIR_LOCAL"
  if incus info "$BUILDER" >/dev/null 2>&1; then
    if [[ "$BUILD_SUCCEEDED" -eq 1 || "$KEEP_BUILDER" -eq 0 ]]; then
      log "Removing temporary builder instance '${BUILDER}'..."
      incus delete --force "$BUILDER" >/dev/null 2>&1 || true
    else
      log "Keeping failed builder instance '${BUILDER}' (--keep-builder set)"
    fi
  fi
}
trap cleanup EXIT

launch_args=("$SOURCE_IMAGE" "$BUILDER")
if [[ "$MODE" == "vm" ]]; then
  launch_args+=(--vm -c limits.cpu=4 -c limits.memory=4GiB -d root,size=25GiB)
else
  launch_args+=(-c security.nesting=true -c limits.cpu=4 -c limits.memory=4GiB)
fi
if [[ -n "$PROFILE" ]]; then
  launch_args+=(--profile "$PROFILE")
fi
if [[ -n "$STORAGE_POOL" ]]; then
  launch_args+=(--storage "$STORAGE_POOL")
fi

log "Launching ${MODE} builder '${BUILDER}' from '${SOURCE_IMAGE}' (target alias: '${ALIAS}')..."
incus launch "${launch_args[@]}" </dev/null

log "Waiting for incus-agent / exec readiness..."
ready=0
for _ in $(seq 1 90); do
  if incus exec "$BUILDER" -- true </dev/null >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 2
done
[[ "$ready" -eq 1 ]] || die "Timed out waiting for builder '${BUILDER}' to become reachable via incus exec"

log "Waiting for cloud-init and network readiness..."
incus exec "$BUILDER" -- bash -euo pipefail <<'EOF'
if command -v cloud-init >/dev/null 2>&1; then
  rc=0
  cloud-init status --wait || rc=$?
  if [[ "$rc" -ne 0 && "$rc" -ne 2 ]]; then
    echo "cloud-init failed with exit code $rc" >&2
    exit "$rc"
  fi
fi

net_ok=0
for _ in $(seq 1 30); do
  if getent hosts archive.ubuntu.com >/dev/null 2>&1; then
    net_ok=1
    break
  fi
  sleep 2
done
[[ "$net_ok" -eq 1 ]] || { echo "Builder has no DNS/WAN connectivity" >&2; exit 1; }
EOF

log "Installing base tools, Docker CE + Compose, Node.js 24, Xvfb/Openbox/x11vnc, Claude Code CLI, and Antigravity CLI (agy)..."
incus exec "$BUILDER" -- bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive

apt-get update
apt-get install -y --no-install-recommends \
  ca-certificates \
  curl \
  gnupg \
  lsb-release \
  git \
  jq \
  ripgrep \
  unzip \
  openssh-client \
  build-essential \
  python3 \
  python3-pip \
  xvfb \
  openbox \
  x11vnc \
  x11-utils \
  dbus-x11 \
  fonts-liberation \
  fonts-noto-color-emoji \
  locales

locale-gen en_US.UTF-8

install -m 0755 -d /etc/apt/keyrings

# Docker CE + Compose plugin (official repository)
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
ARCH="$(dpkg --print-architecture)"
CODENAME="$(. /etc/os-release && echo "${VERSION_CODENAME}")"
cat >/etc/apt/sources.list.d/docker.list <<DOCKER_REPO
deb [arch=${ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${CODENAME} stable
DOCKER_REPO

# Node.js 24 LTS (official NodeSource keyring + apt repo)
curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key \
  | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg
chmod a+r /etc/apt/keyrings/nodesource.gpg
cat >/etc/apt/sources.list.d/nodesource.list <<NODE_REPO
deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_24.x nodistro main
NODE_REPO

apt-get update
apt-get install -y --no-install-recommends \
  docker-ce \
  docker-ce-cli \
  containerd.io \
  docker-buildx-plugin \
  docker-compose-plugin \
  nodejs

node_ver="$(node -v)"
echo "Installed Node.js ${node_ver}"
[[ "$node_ver" == v24.* ]] || { echo "Expected Node.js 24.x, got ${node_ver}" >&2; exit 1; }

# Unprivileged litchi user (member of docker group, NO sudo)
if ! id -u litchi >/dev/null 2>&1; then
  useradd -m -s /bin/bash -G docker litchi
else
  usermod -aG docker litchi
fi

mkdir -p /workspace /opt/litchi/litchi-mcp /opt/litchi/ms-playwright
chown -R litchi:litchi /workspace /opt/litchi
chmod 0755 /workspace /opt/litchi

cat >/etc/profile.d/litchi.sh <<'PROFILE'
export DISPLAY=:99
export PLAYWRIGHT_BROWSERS_PATH=/opt/litchi/ms-playwright
export LITCHI_BROWSER_CDP_URL=http://127.0.0.1:9222
export AGY_CLI_DISABLE_AUTO_UPDATE=true
export PATH="/home/litchi/.local/bin:$PATH"
PROFILE
chmod 0644 /etc/profile.d/litchi.sh

# Configure Openbox for borderless-maximized Chromium at 1280x800 while preserving default bindings
mkdir -p /home/litchi/.config/openbox
if [[ -f /etc/xdg/openbox/rc.xml && ! -f /home/litchi/.config/openbox/rc.xml ]]; then
  cp /etc/xdg/openbox/rc.xml /home/litchi/.config/openbox/rc.xml
fi
if [[ -f /home/litchi/.config/openbox/rc.xml ]]; then
  python3 - /home/litchi/.config/openbox/rc.xml <<'PY'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
s = p.read_text()
marker = "litchi-borderless-maximized"
if marker not in s:
    rule = (
        "\n  <!-- litchi-borderless-maximized -->\n"
        '  <application class="*"><decor>no</decor><maximized>yes</maximized></application>\n'
    )
    idx = s.rfind("</applications>")
    if idx != -1:
        s = s[:idx] + rule + s[idx:]
    elif "<applications/>" in s:
        s = s.replace("<applications/>", "<applications>" + rule + "</applications>", 1)
    elif "</openbox_config>" in s:
        idx = s.rfind("</openbox_config>")
        s = s[:idx] + "<applications>" + rule + "</applications>\n" + s[idx:]
    p.write_text(s)
PY
fi
chown -R litchi:litchi /home/litchi/.config

# Claude Code CLI (required) + optional multi-CLI adapters (Codex, OpenCode, Antigravity); zero credentials baked
npm install -g @anthropic-ai/claude-code
claude --version

if npm install -g @openai/codex; then
  codex --version || true
else
  echo "WARN: optional @openai/codex install failed; continuing" >&2
fi

if npm install -g opencode-ai; then
  opencode --version || true
else
  echo "WARN: optional opencode-ai install failed; continuing" >&2
fi

if curl -fsSL https://antigravity.google/cli/install.sh | AGY_CLI_DISABLE_AUTO_UPDATE=true bash -s -- --dir /usr/local/bin; then
  chmod 0755 /usr/local/bin/agy
  AGY_CLI_DISABLE_AUTO_UPDATE=true agy --version || true
else
  echo "WARN: optional Google Antigravity CLI (agy) install failed; continuing" >&2
fi
EOF

log "Pushing litchi-vm-agent binary and packages/litchi-mcp..."
incus file push --mode 0755 --uid 0 --gid 0 "$VM_AGENT_BIN" "${BUILDER}/usr/local/bin/litchi-vm-agent"

MCP_TARBALL="${TMPDIR_LOCAL}/litchi-mcp.tar.gz"
tar -C "$MCP_DIR" \
  --exclude='node_modules' \
  --exclude='.git' \
  --exclude='test' \
  --exclude='.env' \
  --exclude='.env.*' \
  -czf "$MCP_TARBALL" .
incus file push --mode 0644 "$MCP_TARBALL" "${BUILDER}/tmp/litchi-mcp.tar.gz"

log "Installing litchi-mcp dependencies and Playwright Chromium + system deps..."
incus exec "$BUILDER" -- bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive
export PLAYWRIGHT_BROWSERS_PATH=/opt/litchi/ms-playwright

rm -rf /opt/litchi/litchi-mcp/*
tar -xzf /tmp/litchi-mcp.tar.gz -C /opt/litchi/litchi-mcp
rm -f /tmp/litchi-mcp.tar.gz

cd /opt/litchi/litchi-mcp
if [[ -f package-lock.json ]]; then
  npm ci --omit=dev
else
  npm install --omit=dev
fi
chmod 0755 /opt/litchi/litchi-mcp/dist/index.js

# Install Playwright Chromium browser and OS shared libraries into shared path
npx --prefix /opt/litchi/litchi-mcp playwright install --with-deps chromium

chown -R litchi:litchi /opt/litchi /workspace
EOF

log "Installing and enabling systemd services..."
for unit in litchi-xvfb.service litchi-vnc.service litchi-browser.service litchi-vm-agent.service; do
  incus file push --mode 0644 --uid 0 --gid 0 "${SYSTEMD_DIR}/${unit}" "${BUILDER}/etc/systemd/system/${unit}"
done

incus exec "$BUILDER" -- bash -euo pipefail <<'EOF'
systemctl daemon-reload
systemctl enable docker.service litchi-xvfb.service litchi-vnc.service litchi-browser.service litchi-vm-agent.service
EOF

log "Cleaning caches, resetting machine-id, and verifying zero secrets are baked..."
incus exec "$BUILDER" -- bash -euo pipefail <<'EOF'
export DEBIAN_FRONTEND=noninteractive

# Stop runtime services cleanly before sealing
systemctl stop litchi-vm-agent.service litchi-browser.service litchi-vnc.service litchi-xvfb.service docker.service docker.socket 2>/dev/null || true

# Clean apt, npm, and temp caches
apt-get autoremove -y
apt-get clean
rm -rf /var/lib/apt/lists/*
rm -rf /root/.npm /home/litchi/.npm /root/.cache /home/litchi/.cache
find /tmp /var/tmp -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +

# Scrub any auth, credentials, SSH keys, browser profile, or shell history (NEVER bake secrets!)
rm -rf \
  /root/.claude /root/.claude.json \
  /home/litchi/.claude /home/litchi/.claude.json \
  /root/.codex /home/litchi/.codex \
  /root/.config/opencode /home/litchi/.config/opencode \
  /root/.local/share/opencode /home/litchi/.local/share/opencode \
  /root/.gemini /home/litchi/.gemini \
  /root/.config/antigravity /home/litchi/.config/antigravity \
  /root/.config/gcloud /home/litchi/.config/gcloud \
  /root/.cache/antigravity /home/litchi/.cache/antigravity \
  /root/.litchi-chrome-profile /home/litchi/.litchi-chrome-profile \
  /root/.ssh /home/litchi/.ssh /etc/ssh/ssh_host_* \
  /root/.aws /home/litchi/.aws \
  /root/.config/gh /home/litchi/.config/gh \
  /root/.netrc /home/litchi/.netrc \
  /root/.bash_history /home/litchi/.bash_history \
  /workspace/.env /workspace/.env.*

# Guard: verify zero CLI/SSH/cloud/browser secret artifacts remain
for forbidden in \
  /root/.claude /root/.claude.json \
  /home/litchi/.claude /home/litchi/.claude.json \
  /root/.codex /home/litchi/.codex \
  /root/.gemini /home/litchi/.gemini \
  /root/.config/antigravity /home/litchi/.config/antigravity \
  /root/.config/gcloud /home/litchi/.config/gcloud \
  /home/litchi/.litchi-chrome-profile \
  /root/.netrc /home/litchi/.netrc; do
  if [[ -e "$forbidden" ]]; then
    echo "Refusing to publish: forbidden secret path still exists: ${forbidden}" >&2
    exit 1
  fi
done

# Reset machine-id and cloud-init so every cloned VM gets a unique identity
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
ln -sf /etc/machine-id /var/lib/dbus/machine-id
if command -v cloud-init >/dev/null 2>&1; then
  cloud-init clean --logs --seed || true
fi

# Clear logs
journalctl --rotate 2>/dev/null || true
journalctl --vacuum-time=1s 2>/dev/null || true
rm -rf /var/log/journal/* /var/log/apt/* /var/log/dpkg.log /var/log/cloud-init*.log

sync
EOF

log "Stopping builder instance '${BUILDER}'..."
incus stop "$BUILDER" --timeout 60

log "Publishing image as alias '${ALIAS}'..."
incus publish "$BUILDER" \
  --alias "$ALIAS" \
  --reuse \
  description="Open Litchi base image (${MODE}, Ubuntu 24.04 + Docker + Node 24 + Playwright/Xvfb + Claude Code + Antigravity CLI (agy) + litchi-vm-agent)"

BUILD_SUCCEEDED=1
log "Deleting temporary builder instance '${BUILDER}'..."
incus delete "$BUILDER"

log "Published image successfully:"
incus image list "$ALIAS"

if [[ -n "$EXPORT_DIR" ]]; then
  mkdir -p "$EXPORT_DIR"
  export_prefix="${EXPORT_DIR%/}/${ALIAS}"
  log "Exporting published image '${ALIAS}' to '${EXPORT_DIR}'..."
  rm -f "${export_prefix}"* 2>/dev/null || true
  incus image export "$ALIAS" "$export_prefix" </dev/null
  log "Exported image artifact(s):"
  ls -lh "${export_prefix}"*
fi
