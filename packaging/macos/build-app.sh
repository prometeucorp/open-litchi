#!/usr/bin/env bash
# Build, sign (Developer ID + Hardened Runtime), notarize/staple, package (.dmg),
# and optionally install Open Litchi.app on macOS.
#
# Uses the same Apple Developer ID credentials as prometeu.co by default when
# present in Keychain:
#   Identity: "Developer ID Application: Gustavo Brancaglione (6MQT6A482B)"
#   Team ID:  6MQT6A482B
set -euo pipefail

export COPYFILE_DISABLE=1

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

VERSION="${VERSION:-$(git -C "$REPO_ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
COMMIT="${COMMIT:-$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo none)}"
BUILD_DATE="${BUILD_DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
OUT_DIR="${OUT_DIR:-${REPO_ROOT}/dist/macos}"
INSTALL_DIR="${INSTALL_DIR:-}"

PROMETEU_DEFAULT_IDENTITY="Developer ID Application: Gustavo Brancaglione (6MQT6A482B)"
APPLE_TEAM_ID="${APPLE_TEAM_ID:-6MQT6A482B}"
CODESIGN_IDENTITY="${CODESIGN_IDENTITY:-${APPLE_SIGNING_IDENTITY:-}}"
APPLE_NOTARY_PROFILE="${APPLE_NOTARY_PROFILE:-}"

SKIP_WEB="${SKIP_WEB:-0}"
BUILD_DMG=0
DO_NOTARIZE="${NOTARIZE:-0}"
FORCE_ADHOC=0
DO_INSTALL=0
NO_OPEN=0
TARGET_ARCH=""

VERSION_PKG="github.com/prometeucorp/open-litchi/internal/version"
WEBUI_EMBED="${REPO_ROOT}/internal/hub/webui/dist"
APP_NAME="Open Litchi.app"
ENTITLEMENTS_PLIST="${SCRIPT_DIR}/Entitlements.plist"

usage() {
  cat <<'EOF'
Usage: build-app.sh [OPTIONS]

Build the native macOS Open Litchi.app bundle (with embedded litchi-server,
Web UI, litchi CLI, Menu Bar supervision, and AppIcon.icns), automatically
signing with Developer ID Application (6MQT6A482B) + Hardened Runtime when
available in Keychain.

Options:
  --version <ver>       Version string for Go ldflags and Info.plist
  --commit <sha>        Git commit SHA for Go ldflags
  --build-date <iso>    UTC RFC3339 build timestamp
  --arch <arm64|amd64>  Target macOS CPU architecture (default: host uname -m)
  --out-dir <dir>       Output directory (default: dist/macos)
  --identity <name|->   Explicit codesign identity (default: auto-detect Prometeu Developer ID)
  --adhoc               Force ad-hoc signing ('-') instead of Developer ID certificate
  --skip-web            Skip rebuilding packages/web (expects embedded dist present)
  --dmg                 Also package (and sign) a compressed .dmg disk image in --out-dir
  --notarize            Submit the .dmg to Apple Notary Service and staple the ticket
                        (uses APPLE_NOTARY_PROFILE, or APPLE_ID + APPLE_PASSWORD + APPLE_TEAM_ID)
  --install             Install Open Litchi.app into /Applications (or ~/Applications)
  --install-dir <dir>   Override target Applications directory for --install
  --no-open             Do not automatically launch Open Litchi.app after --install
  -h, --help            Show this help message
EOF
}

log() {
  printf '[macos-app] %s\n' "$*"
}

warn() {
  printf '[macos-app] WARN: %s\n' "$*" >&2
}

die() {
  printf '[macos-app] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      [[ $# -ge 2 ]] || die "--version requires an argument"
      VERSION="$2"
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
    --arch)
      [[ $# -ge 2 ]] || die "--arch requires an argument"
      TARGET_ARCH="$2"
      shift 2
      ;;
    --out-dir)
      [[ $# -ge 2 ]] || die "--out-dir requires an argument"
      OUT_DIR="$2"
      shift 2
      ;;
    --identity)
      [[ $# -ge 2 ]] || die "--identity requires an argument"
      CODESIGN_IDENTITY="$2"
      shift 2
      ;;
    --adhoc)
      FORCE_ADHOC=1
      CODESIGN_IDENTITY="-"
      shift
      ;;
    --skip-web)
      SKIP_WEB=1
      shift
      ;;
    --dmg)
      BUILD_DMG=1
      shift
      ;;
    --notarize)
      DO_NOTARIZE=1
      BUILD_DMG=1
      shift
      ;;
    --install)
      DO_INSTALL=1
      shift
      ;;
    --install-dir)
      [[ $# -ge 2 ]] || die "--install-dir requires an argument"
      INSTALL_DIR="$2"
      shift 2
      ;;
    --no-open)
      NO_OPEN=1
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

[[ "$(uname -s)" == "Darwin" ]] || die "Open Litchi.app can only be built on macOS (Darwin)."

for tool in go swift swiftc iconutil codesign plutil ditto security; do
  command -v "$tool" >/dev/null 2>&1 || die "Required macOS build tool '$tool' not found in PATH"
done
if [[ "$BUILD_DMG" -eq 1 ]]; then
  command -v hdiutil >/dev/null 2>&1 || die "'hdiutil' is required for --dmg"
fi
if [[ "$DO_NOTARIZE" -eq 1 ]]; then
  command -v xcrun >/dev/null 2>&1 || die "'xcrun' is required for --notarize"
fi

resolve_signing_identity() {
  if [[ "$FORCE_ADHOC" -eq 1 ]]; then
    CODESIGN_IDENTITY="-"
    return 0
  fi
  if [[ -n "$CODESIGN_IDENTITY" ]]; then
    return 0
  fi

  local identities
  identities="$(security find-identity -v -p codesigning 2>/dev/null || true)"
  if printf '%s\n' "$identities" | grep -F "\"${PROMETEU_DEFAULT_IDENTITY}\"" >/dev/null 2>&1; then
    CODESIGN_IDENTITY="$PROMETEU_DEFAULT_IDENTITY"
    return 0
  fi

  local any_dev_id
  any_dev_id="$(printf '%s\n' "$identities" | sed -n 's/.*"\(Developer ID Application:[^"]*\)".*/\1/p' | head -n 1)"
  if [[ -n "$any_dev_id" ]]; then
    CODESIGN_IDENTITY="$any_dev_id"
    return 0
  fi

  warn "No 'Developer ID Application' certificate found in Keychain; falling back to ad-hoc signing ('-')."
  CODESIGN_IDENTITY="-"
}

resolve_signing_identity

if [[ "$DO_NOTARIZE" -eq 1 && "$CODESIGN_IDENTITY" == "-" ]]; then
  die "--notarize requires a valid 'Developer ID Application' signing certificate (got ad-hoc '-')."
fi

if [[ -z "$TARGET_ARCH" ]]; then
  case "$(uname -m)" in
    arm64|aarch64) TARGET_ARCH="arm64" ;;
    x86_64|amd64)  TARGET_ARCH="amd64" ;;
    *)             die "Unsupported host CPU architecture: $(uname -m)" ;;
  esac
fi

case "$TARGET_ARCH" in
  arm64)
    GOARCH="arm64"
    SWIFT_ARCH="arm64"
    ;;
  amd64|x86_64)
    GOARCH="amd64"
    SWIFT_ARCH="x86_64"
    ;;
  *)
    die "Unsupported --arch '${TARGET_ARCH}' (expected arm64 or amd64)"
    ;;
esac

# Normalize version strings for Info.plist and filenames
CLEAN_VER="${VERSION#v}"
SHORT_VER="$(printf '%s' "$CLEAN_VER" | sed -E 's/[^0-9.].*$//')"
if [[ -z "$SHORT_VER" ]]; then
  SHORT_VER="$(git -C "$REPO_ROOT" describe --tags --abbrev=0 2>/dev/null | sed -E 's/^v//; s/[^0-9.].*$//' || true)"
fi
if [[ -z "$SHORT_VER" ]]; then
  SHORT_VER="0.0.0"
fi
BUILD_VER="${SHORT_VER}"

# 1. Build embedded React Web UI
if [[ "$SKIP_WEB" -eq 0 ]]; then
  command -v npm >/dev/null 2>&1 || die "'npm' is required to build packages/web"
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

# 2. Prepare clean bundle skeleton
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
APP_BUNDLE="${OUT_DIR}/${APP_NAME}"
CONTENTS_DIR="${APP_BUNDLE}/Contents"
MACOS_DIR="${CONTENTS_DIR}/MacOS"
RESOURCES_DIR="${CONTENTS_DIR}/Resources"
RES_BIN_DIR="${RESOURCES_DIR}/bin"

TMP_WORK="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_WORK"
}
trap cleanup EXIT

rm -rf "$APP_BUNDLE"
mkdir -p "$MACOS_DIR" "$RES_BIN_DIR"

# 3. Compile bundled Go binaries (litchi-server + thin litchi CLI)
LDFLAGS="-s -w -X ${VERSION_PKG}.Version=${VERSION} -X ${VERSION_PKG}.Commit=${COMMIT} -X ${VERSION_PKG}.BuildDate=${BUILD_DATE}"

log "Compiling bundled Go binaries (darwin/${GOARCH}, version=${VERSION})..."
(
  cd "$REPO_ROOT"
  CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH" \
    go build -trimpath -ldflags="$LDFLAGS" -o "${RES_BIN_DIR}/litchi-server" ./cmd/litchi-server
  CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH" \
    go build -trimpath -ldflags="$LDFLAGS" -o "${RES_BIN_DIR}/litchi" ./cmd/litchi
)
chmod 0755 "${RES_BIN_DIR}/litchi-server" "${RES_BIN_DIR}/litchi"

# 4. Compile native Swift AppKit + WebKit wrapper
log "Compiling native macOS wrapper (OpenLitchi, ${SWIFT_ARCH}-apple-macosx13.0)..."
swiftc \
  -swift-version 5 \
  -O \
  -target "${SWIFT_ARCH}-apple-macosx13.0" \
  -framework AppKit \
  -framework WebKit \
  -framework Security \
  "${SCRIPT_DIR}/OpenLitchiApp.swift" \
  -o "${MACOS_DIR}/OpenLitchi"
chmod 0755 "${MACOS_DIR}/OpenLitchi"

# 5. Generate Retina AppIcon.icns
log "Rendering AppIcon.icns..."
ICONSET_DIR="${TMP_WORK}/AppIcon.iconset"
swift "${SCRIPT_DIR}/generate-icon.swift" "$ICONSET_DIR"
iconutil -c icns "$ICONSET_DIR" -o "${RESOURCES_DIR}/AppIcon.icns"

# 6. Render and validate Info.plist
sed \
  -e "s|__SHORT_VERSION__|${SHORT_VER}|g" \
  -e "s|__BUILD_VERSION__|${BUILD_VER}|g" \
  "${SCRIPT_DIR}/Info.plist.tmpl" > "${CONTENTS_DIR}/Info.plist"
plutil -lint "${CONTENTS_DIR}/Info.plist" >/dev/null
plutil -lint "$ENTITLEMENTS_PLIST" >/dev/null

# 7. Sign binaries and app bundle inside-out
if [[ "$CODESIGN_IDENTITY" == "-" ]]; then
  log "Signing Open Litchi.app with ad-hoc signature ('-')..."
  codesign --force --sign "-" "${RES_BIN_DIR}/litchi"
  codesign --force --sign "-" "${RES_BIN_DIR}/litchi-server"
  codesign --force --sign "-" "${MACOS_DIR}/OpenLitchi"
  codesign --force --sign "-" "$APP_BUNDLE"
else
  log "Signing Open Litchi.app with Hardened Runtime + Timestamp (identity='${CODESIGN_IDENTITY}')..."
  codesign --force --options runtime --timestamp --sign "$CODESIGN_IDENTITY" "${RES_BIN_DIR}/litchi"
  codesign --force --options runtime --timestamp --sign "$CODESIGN_IDENTITY" "${RES_BIN_DIR}/litchi-server"
  codesign --force --options runtime --timestamp --entitlements "$ENTITLEMENTS_PLIST" --sign "$CODESIGN_IDENTITY" "${MACOS_DIR}/OpenLitchi"
  codesign --force --options runtime --timestamp --entitlements "$ENTITLEMENTS_PLIST" --sign "$CODESIGN_IDENTITY" "$APP_BUNDLE"
fi
codesign --verify --deep --strict --verbose=2 "$APP_BUNDLE"

log "Built and verified app bundle: ${APP_BUNDLE}"

# 8. Optional DMG packaging (+ signing & Apple notarization)
if [[ "$BUILD_DMG" -eq 1 ]]; then
  DMG_STAGE="${TMP_WORK}/dmg-root"
  mkdir -p "$DMG_STAGE"
  ditto "$APP_BUNDLE" "${DMG_STAGE}/${APP_NAME}"
  ln -s /Applications "${DMG_STAGE}/Applications"

  VERSIONED_DMG="${OUT_DIR}/Open-Litchi-${CLEAN_VER}-darwin-${GOARCH}.dmg"
  LATEST_DMG="${OUT_DIR}/Open-Litchi.dmg"
  rm -f "$VERSIONED_DMG" "$LATEST_DMG"

  log "Creating disk image ${VERSIONED_DMG}..."
  hdiutil create \
    -volname "Open Litchi" \
    -srcfolder "$DMG_STAGE" \
    -ov \
    -format UDZO \
    "$VERSIONED_DMG" >/dev/null

  if [[ "$CODESIGN_IDENTITY" != "-" ]]; then
    log "Signing DMG with '${CODESIGN_IDENTITY}'..."
    codesign --force --timestamp --sign "$CODESIGN_IDENTITY" "$VERSIONED_DMG"
    codesign --verify --verbose=2 "$VERSIONED_DMG"
  fi

  if [[ "$DO_NOTARIZE" -eq 1 ]]; then
    if [[ -n "$APPLE_NOTARY_PROFILE" ]]; then
      log "Submitting ${VERSIONED_DMG} for Apple notarization (keychain profile '${APPLE_NOTARY_PROFILE}')..."
      xcrun notarytool submit "$VERSIONED_DMG" \
        --keychain-profile "$APPLE_NOTARY_PROFILE" \
        --wait --timeout 30m
    elif [[ -n "${APPLE_ID:-}" && -n "${APPLE_PASSWORD:-}" ]]; then
      log "Submitting ${VERSIONED_DMG} for Apple notarization (Team '${APPLE_TEAM_ID}')..."
      xcrun notarytool submit "$VERSIONED_DMG" \
        --apple-id "$APPLE_ID" \
        --password "$APPLE_PASSWORD" \
        --team-id "$APPLE_TEAM_ID" \
        --wait --timeout 30m
    else
      die "--notarize requires either APPLE_NOTARY_PROFILE or APPLE_ID + APPLE_PASSWORD environment variables."
    fi

    log "Stapling and validating notarization ticket..."
    xcrun stapler staple "$VERSIONED_DMG"
    xcrun stapler validate "$VERSIONED_DMG"
    spctl -a -t open --context context:primary-signature -v "$VERSIONED_DMG"
  fi

  cp -f "$VERSIONED_DMG" "$LATEST_DMG"
  log "Created DMG installer: ${VERSIONED_DMG}"
  log "Convenience DMG path:  ${LATEST_DMG}"
fi

# 9. Optional direct installation into /Applications (or ~/Applications)
if [[ "$DO_INSTALL" -eq 1 ]]; then
  if [[ -z "$INSTALL_DIR" ]]; then
    if [[ -d "/Applications" && -w "/Applications" ]]; then
      INSTALL_DIR="/Applications"
    else
      INSTALL_DIR="${HOME}/Applications"
      mkdir -p "$INSTALL_DIR"
    fi
  else
    mkdir -p "$INSTALL_DIR"
  fi

  DEST_APP="${INSTALL_DIR}/${APP_NAME}"
  log "Installing into ${DEST_APP}..."

  # Gracefully quit any running Open Litchi GUI instance before replacing the bundle
  if pgrep -x "OpenLitchi" >/dev/null 2>&1; then
    log "Stopping running Open Litchi instance..."
    osascript -e 'tell application id "co.prometeu.open-litchi" to quit' >/dev/null 2>&1 \
      || osascript -e 'tell application id "io.openlitchi.app" to quit' >/dev/null 2>&1 \
      || true
    for _ in 1 2 3 4 5 6 7 8 9 10; do
      pgrep -x "OpenLitchi" >/dev/null 2>&1 || break
      sleep 0.2
    done
    pkill -x "OpenLitchi" >/dev/null 2>&1 || true
  fi

  # Also terminate any orphaned litchi-server running from the old bundle path
  if pgrep -f "${DEST_APP}/Contents/Resources/bin/litchi-server" >/dev/null 2>&1; then
    log "Stopping previous bundled litchi-server instance..."
    pkill -TERM -f "${DEST_APP}/Contents/Resources/bin/litchi-server" >/dev/null 2>&1 || true
    for _ in 1 2 3 4 5 6 7 8 9 10; do
      pgrep -f "${DEST_APP}/Contents/Resources/bin/litchi-server" >/dev/null 2>&1 || break
      sleep 0.2
    done
  fi

  rm -rf "$DEST_APP"
  ditto "$APP_BUNDLE" "$DEST_APP"
  xattr -cr "$DEST_APP" >/dev/null 2>&1 || true

  BUNDLED_SERVER="${DEST_APP}/Contents/Resources/bin/litchi-server"
  BUNDLED_CLI="${DEST_APP}/Contents/Resources/bin/litchi"

  # Keep existing CLI symlinks/binaries in ~/.local/bin or /usr/local/bin synced
  for candidate_dir in "${HOME}/.local/bin" "/usr/local/bin"; do
    if [[ -d "$candidate_dir" && -w "$candidate_dir" ]]; then
      if [[ -e "${candidate_dir}/litchi" || -L "${candidate_dir}/litchi" ]]; then
        ln -sf "$BUNDLED_CLI" "${candidate_dir}/litchi"
        log "Synced CLI symlink: ${candidate_dir}/litchi -> ${BUNDLED_CLI}"
      fi
      if [[ -e "${candidate_dir}/litchi-server" || -L "${candidate_dir}/litchi-server" ]]; then
        ln -sf "$BUNDLED_SERVER" "${candidate_dir}/litchi-server"
        log "Synced server symlink: ${candidate_dir}/litchi-server -> ${BUNDLED_SERVER}"
      fi
    fi
  done

  if ! command -v litchi >/dev/null 2>&1; then
    mkdir -p "${HOME}/.local/bin"
    ln -sf "$BUNDLED_CLI" "${HOME}/.local/bin/litchi"
    log "Linked CLI: ${HOME}/.local/bin/litchi -> ${BUNDLED_CLI}"
  fi

  # Update existing LaunchAgent if present so background server matches the installed app
  PLIST_PATH="${HOME}/Library/LaunchAgents/io.openlitchi.server.plist"
  if [[ -f "$PLIST_PATH" ]]; then
    DATA_DIR="${LITCHI_DATA_DIR:-${HOME}/.open-litchi}"
    LOG_FILE="${DATA_DIR}/server.log"
    UID_NUM="$(id -u)"
    cat > "$PLIST_PATH" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.openlitchi.server</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string>
    <string>-c</string>
    <string>set -a; [ -f "\$HOME/.open-litchi/server.env" ] &amp;&amp; . "\$HOME/.open-litchi/server.env"; set +a; exec "${BUNDLED_SERVER}"</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>${HOME}</string>
    <key>PATH</key>
    <string>${DEST_APP}/Contents/Resources/bin:${HOME}/.local/bin:${HOME}/.homebrew/bin:${HOME}/homebrew/bin:${HOME}/.bun/bin:${HOME}/.cargo/bin:${HOME}/go/bin:/opt/homebrew/bin:/usr/local/bin:/Applications/Tailscale.app/Contents/MacOS:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>${DATA_DIR}</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${LOG_FILE}</string>
  <key>StandardErrorPath</key>
  <string>${LOG_FILE}</string>
</dict>
</plist>
EOF
    launchctl bootout "gui/${UID_NUM}" "$PLIST_PATH" >/dev/null 2>&1 || launchctl unload "$PLIST_PATH" >/dev/null 2>&1 || true
    if ! launchctl bootstrap "gui/${UID_NUM}" "$PLIST_PATH" >/dev/null 2>&1; then
      launchctl load -w "$PLIST_PATH"
    fi
    log "Updated and restarted LaunchAgent: ${PLIST_PATH}"
  fi

  log "Installed ${DEST_APP}"

  if [[ "$NO_OPEN" -eq 0 ]]; then
    log "Launching ${DEST_APP}..."
    open "$DEST_APP"
  fi
fi
