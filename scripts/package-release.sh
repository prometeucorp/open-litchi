#!/usr/bin/env bash
# Package multi-platform Open Litchi v2 release artifacts (litchi-server, litchi CLI,
# litchi-node), VM bundles, SHA-256 checksums, and rendered Homebrew formula into
# dist/release/.
set -euo pipefail

export COPYFILE_DISABLE=1

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

VERSION="${VERSION:-$(git -C "$REPO_ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
RELEASE_TAG="${RELEASE_TAG:-}"
COMMIT="${COMMIT:-$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo none)}"
BUILD_DATE="${BUILD_DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
OUT_DIR="${OUT_DIR:-${REPO_ROOT}/dist/release}"
HOMEBREW_OUT="${HOMEBREW_OUT:-${REPO_ROOT}/packaging/homebrew/open-litchi.rb}"
WRITE_REPO_HOMEBREW="${WRITE_REPO_HOMEBREW:-1}"
SKIP_WEB="${SKIP_WEB:-0}"
SKIP_MCP="${SKIP_MCP:-0}"

VERSION_PKG="github.com/prometeucorp/open-litchi/internal/version"
WEBUI_EMBED="${REPO_ROOT}/internal/hub/webui/dist"
HOMEBREW_TMPL="${REPO_ROOT}/packaging/homebrew/open-litchi.rb.tmpl"

usage() {
  cat <<'EOF'
Usage: package-release.sh [OPTIONS]

Build embedded Web UI and litchi-mcp once, cross-compile static Go binaries
(litchi-server, litchi, litchi-node, litchi-vm-agent), package tar.gz archives
and litchi-vm-bundle archives, generate checksums.txt, and render the Homebrew
formula from packaging/homebrew/open-litchi.rb.tmpl.

Options:
  --version <ver>       Release version/tag (default: git describe or dev)
  --tag <tag>           GitHub Release tag for URLs/ldflags (default: derived from --version)
  --commit <sha>        Git commit SHA for ldflags (default: git rev-parse --short HEAD)
  --build-date <iso>    UTC RFC3339 build timestamp (default: now)
  --out-dir <dir>       Output directory (default: dist/release)
  --homebrew-out <path> Path to also write rendered Homebrew formula
                        (default: packaging/homebrew/open-litchi.rb)
  --no-repo-homebrew    Only write rendered open-litchi.rb inside --out-dir
  --skip-web            Skip rebuilding packages/web (expects embedded dist present)
  --skip-mcp            Skip rebuilding packages/litchi-mcp (expects dist/index.js present)
  -h, --help            Show this help message
EOF
}

log() {
  printf '[package-release] %s\n' "$*"
}

die() {
  printf '[package-release] ERROR: %s\n' "$*" >&2
  exit 1
}

sha256_file() {
  local target="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$target" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$target" | awk '{print $1}'
  else
    die "Neither sha256sum nor shasum found in PATH"
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      [[ $# -ge 2 ]] || die "--version requires an argument"
      VERSION="$2"
      shift 2
      ;;
    --tag)
      [[ $# -ge 2 ]] || die "--tag requires an argument"
      RELEASE_TAG="$2"
      shift 2
      ;;
    --commit)
      [[ $# -ge 2 ]] || die "--commit requires an argument"
      COMMIT="$2"
      shift 2
      ;;
    --build-date)
      [[ $# -ge 2 ]] || die "--build-date requires an argument"
      BUILD_DATE="$2"
      shift 2
      ;;
    --out-dir)
      [[ $# -ge 2 ]] || die "--out-dir requires an argument"
      OUT_DIR="$2"
      shift 2
      ;;
    --homebrew-out)
      [[ $# -ge 2 ]] || die "--homebrew-out requires an argument"
      HOMEBREW_OUT="$2"
      shift 2
      ;;
    --no-repo-homebrew)
      WRITE_REPO_HOMEBREW=0
      shift
      ;;
    --skip-web)
      SKIP_WEB=1
      shift
      ;;
    --skip-mcp)
      SKIP_MCP=1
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

# Derive RELEASE_TAG (e.g. v0.3.0 or edge) and ARCHIVE_VER (e.g. 0.3.0 or edge)
if [[ -z "$RELEASE_TAG" ]]; then
  if [[ "$VERSION" == v* ]]; then
    RELEASE_TAG="$VERSION"
  elif [[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$ ]]; then
    RELEASE_TAG="v${VERSION}"
  else
    RELEASE_TAG="$VERSION"
  fi
fi

ARCHIVE_VER="${VERSION#v}"
if [[ -z "$ARCHIVE_VER" ]]; then
  die "Resolved archive version is empty (VERSION='${VERSION}')"
fi

VERSION_LDFLAG="$RELEASE_TAG"

# Verify required tools
command -v go >/dev/null 2>&1 || die "'go' not found in PATH"
command -v tar >/dev/null 2>&1 || die "'tar' not found in PATH"
if [[ "$SKIP_WEB" -eq 0 || "$SKIP_MCP" -eq 0 ]]; then
  command -v npm >/dev/null 2>&1 || die "'npm' not found in PATH"
fi

# Fail clearly if required repository files are missing
required_files=(
  "${REPO_ROOT}/LICENSE"
  "${REPO_ROOT}/README.md"
  "${REPO_ROOT}/vm-image/build-base.sh"
  "${REPO_ROOT}/vm-image/systemd/litchi-xvfb.service"
  "${REPO_ROOT}/vm-image/systemd/litchi-vnc.service"
  "${REPO_ROOT}/vm-image/systemd/litchi-browser.service"
  "${REPO_ROOT}/vm-image/systemd/litchi-vm-agent.service"
  "${REPO_ROOT}/vm-image/systemd/ssh-10-litchi.conf"
  "${REPO_ROOT}/scripts/setup-incus-network.sh"
  "${REPO_ROOT}/scripts/litchi-node.service.tmpl"
  "${REPO_ROOT}/packages/litchi-mcp/package.json"
  "${REPO_ROOT}/packages/litchi-mcp/package-lock.json"
  "${HOMEBREW_TMPL}"
)
for req in "${required_files[@]}"; do
  [[ -f "$req" ]] || die "Required file missing: ${req#${REPO_ROOT}/}"
done

log "Packaging Open Litchi version=${VERSION_LDFLAG} (archive=${ARCHIVE_VER}, commit=${COMMIT}, date=${BUILD_DATE})"

# 1. Build embedded Web UI once (with L1/L2 boundary checks)
if [[ "$SKIP_WEB" -eq 0 ]]; then
  log "Building embedded Web UI (packages/web)..."
  (
    cd "${REPO_ROOT}/packages/web"
    if [[ ! -d node_modules ]]; then
      npm ci
    fi
    npx tsc -p tsconfig.hub.json --noEmit
    npm run build
    npm run check:boundaries -- --check-dist
  )
  mkdir -p "$WEBUI_EMBED"
  rm -rf "${WEBUI_EMBED:?}"/*
  cp -R "${REPO_ROOT}/packages/web/dist/"* "${WEBUI_EMBED}/"
  touch "${WEBUI_EMBED}/.gitkeep"
else
  log "Skipping Web UI build (--skip-web)"
  mkdir -p "$WEBUI_EMBED"
  touch "${WEBUI_EMBED}/.gitkeep"
fi

# 2. Build litchi-mcp once
if [[ "$SKIP_MCP" -eq 0 ]]; then
  log "Building packages/litchi-mcp..."
  (
    cd "${REPO_ROOT}/packages/litchi-mcp"
    if [[ ! -d node_modules ]]; then
      npm ci
    fi
    npm run build
  )
else
  log "Skipping litchi-mcp build (--skip-mcp)"
fi
[[ -f "${REPO_ROOT}/packages/litchi-mcp/dist/index.js" ]] || die "packages/litchi-mcp/dist/index.js missing after build"

# 3. Prepare clean output and temp staging directories
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
rm -f "${OUT_DIR}/"*.tar.gz "${OUT_DIR}/checksums.txt" "${OUT_DIR}/open-litchi.rb"

STAGE_ROOT="$(mktemp -d)"
cleanup() {
  rm -rf "$STAGE_ROOT"
}
trap cleanup EXIT

LDFLAGS="-s -w -X ${VERSION_PKG}.Version=${VERSION_LDFLAG} -X ${VERSION_PKG}.Commit=${COMMIT} -X ${VERSION_PKG}.BuildDate=${BUILD_DATE}"

build_go_binary() {
  local pkg="$1"
  local goos="$2"
  local goarch="$3"
  local out_path="$4"
  log "Building ${pkg} for ${goos}/${goarch}..."
  (
    cd "$REPO_ROOT"
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
      go build -trimpath -ldflags="$LDFLAGS" -o "$out_path" "$pkg"
  )
  chmod 0755 "$out_path"
}

package_binary_archive() {
  local bin_name="$1"
  local pkg="$2"
  local goos="$3"
  local goarch="$4"
  local stage_dir="${STAGE_ROOT}/${bin_name}_${goos}_${goarch}"
  local archive_name="${bin_name}_${ARCHIVE_VER}_${goos}_${goarch}.tar.gz"

  mkdir -p "$stage_dir"
  build_go_binary "$pkg" "$goos" "$goarch" "${stage_dir}/${bin_name}"
  cp "${REPO_ROOT}/LICENSE" "${stage_dir}/LICENSE"
  cp "${REPO_ROOT}/README.md" "${stage_dir}/README.md"

  tar -C "$stage_dir" -czf "${OUT_DIR}/${archive_name}" \
    "$bin_name" LICENSE README.md
  log "Created ${OUT_DIR}/${archive_name}"
}

# 4. Cross-compile and archive thin `litchi` CLI (also bundled into litchi-server archives for Homebrew)
for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  goos="${target%/*}"
  goarch="${target#*/}"
  package_binary_archive "litchi" "./cmd/litchi" "$goos" "$goarch"
done

# 5. Cross-compile and archive litchi-server (bundled alongside matching `litchi` CLI binary)
for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  goos="${target%/*}"
  goarch="${target#*/}"
  stage_dir="${STAGE_ROOT}/litchi-server_${goos}_${goarch}"
  archive_name="litchi-server_${ARCHIVE_VER}_${goos}_${goarch}.tar.gz"

  mkdir -p "$stage_dir"
  build_go_binary "./cmd/litchi-server" "$goos" "$goarch" "${stage_dir}/litchi-server"
  cp "${STAGE_ROOT}/litchi_${goos}_${goarch}/litchi" "${stage_dir}/litchi"
  chmod 0755 "${stage_dir}/litchi"
  cp "${REPO_ROOT}/LICENSE" "${stage_dir}/LICENSE"
  cp "${REPO_ROOT}/README.md" "${stage_dir}/README.md"

  tar -C "$stage_dir" -czf "${OUT_DIR}/${archive_name}" \
    litchi-server litchi LICENSE README.md
  log "Created ${OUT_DIR}/${archive_name}"
done

# 6. Cross-compile and archive litchi-node
for target in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
  goos="${target%/*}"
  goarch="${target#*/}"
  package_binary_archive "litchi-node" "./cmd/litchi-node" "$goos" "$goarch"
done

# 7. Cross-compile litchi-vm-agent (linux/amd64, linux/arm64) and package litchi-vm-bundle
for goarch in amd64 arm64; do
  bundle_stage="${STAGE_ROOT}/litchi-vm-bundle_linux_${goarch}"
  archive_name="litchi-vm-bundle_${ARCHIVE_VER}_linux_${goarch}.tar.gz"

  mkdir -p \
    "${bundle_stage}/litchi-mcp" \
    "${bundle_stage}/vm-image/systemd" \
    "${bundle_stage}/scripts"

  build_go_binary "./cmd/litchi-vm-agent" "linux" "$goarch" "${bundle_stage}/litchi-vm-agent"

  # litchi-mcp runtime artifacts only (no node_modules bloat; build-base.sh runs npm ci --omit=dev)
  cp -R "${REPO_ROOT}/packages/litchi-mcp/dist" "${bundle_stage}/litchi-mcp/dist"
  cp "${REPO_ROOT}/packages/litchi-mcp/package.json" "${bundle_stage}/litchi-mcp/package.json"
  cp "${REPO_ROOT}/packages/litchi-mcp/package-lock.json" "${bundle_stage}/litchi-mcp/package-lock.json"
  chmod 0755 "${bundle_stage}/litchi-mcp/dist/index.js"

  # vm-image builder, systemd units, and loopback OpenSSH drop-in
  cp "${REPO_ROOT}/vm-image/build-base.sh" "${bundle_stage}/vm-image/build-base.sh"
  chmod 0755 "${bundle_stage}/vm-image/build-base.sh"
  cp "${REPO_ROOT}/vm-image/systemd/"*.service "${bundle_stage}/vm-image/systemd/"
  cp "${REPO_ROOT}/vm-image/systemd/"*.conf "${bundle_stage}/vm-image/systemd/"

  # host network isolation script & systemd unit template
  cp "${REPO_ROOT}/scripts/setup-incus-network.sh" "${bundle_stage}/scripts/setup-incus-network.sh"
  chmod 0755 "${bundle_stage}/scripts/setup-incus-network.sh"
  cp "${REPO_ROOT}/scripts/litchi-node.service.tmpl" "${bundle_stage}/scripts/litchi-node.service.tmpl"

  tar -C "$bundle_stage" -czf "${OUT_DIR}/${archive_name}" \
    litchi-vm-agent \
    litchi-mcp \
    vm-image \
    scripts
  log "Created ${OUT_DIR}/${archive_name}"
done

# 8. Generate SHA-256 checksums.txt
log "Generating checksums.txt..."
CHECKSUMS_FILE="${OUT_DIR}/checksums.txt"
: > "$CHECKSUMS_FILE"
(
  cd "$OUT_DIR"
  shopt -s nullglob
  LC_ALL=C
  for f in *.tar.gz; do
    hash="$(sha256_file "$f")"
    printf '%s  %s\n' "$hash" "$f" >> "$CHECKSUMS_FILE"
  done
)

# 9. Render Homebrew formula from packaging/homebrew/open-litchi.rb.tmpl
log "Rendering Homebrew formula..."
SHA_DARWIN_ARM64="$(sha256_file "${OUT_DIR}/litchi-server_${ARCHIVE_VER}_darwin_arm64.tar.gz")"
SHA_DARWIN_AMD64="$(sha256_file "${OUT_DIR}/litchi-server_${ARCHIVE_VER}_darwin_amd64.tar.gz")"
SHA_LINUX_AMD64="$(sha256_file "${OUT_DIR}/litchi-server_${ARCHIVE_VER}_linux_amd64.tar.gz")"
SHA_LINUX_ARM64="$(sha256_file "${OUT_DIR}/litchi-server_${ARCHIVE_VER}_linux_arm64.tar.gz")"

RENDERED_FORMULA="${OUT_DIR}/open-litchi.rb"
sed \
  -e "s|__VERSION__|${ARCHIVE_VER}|g" \
  -e "s|__TAG__|${RELEASE_TAG}|g" \
  -e "s|__SHA256_DARWIN_ARM64__|${SHA_DARWIN_ARM64}|g" \
  -e "s|__SHA256_DARWIN_AMD64__|${SHA_DARWIN_AMD64}|g" \
  -e "s|__SHA256_LINUX_AMD64__|${SHA_LINUX_AMD64}|g" \
  -e "s|__SHA256_LINUX_ARM64__|${SHA_LINUX_ARM64}|g" \
  "$HOMEBREW_TMPL" > "$RENDERED_FORMULA"

if grep -q '__[A-Z0-9_]*__' "$RENDERED_FORMULA"; then
  die "Rendered Homebrew formula still contains unreplaced template placeholders"
fi

if [[ "$WRITE_REPO_HOMEBREW" -eq 1 && -n "$HOMEBREW_OUT" ]]; then
  mkdir -p "$(dirname "$HOMEBREW_OUT")"
  cp "$RENDERED_FORMULA" "$HOMEBREW_OUT"
  log "Wrote ${HOMEBREW_OUT}"
fi

log "Release packaging complete in ${OUT_DIR}:"
ls -lh "$OUT_DIR"
