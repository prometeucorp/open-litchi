#!/bin/sh
# Open Litchi Control Tower installer for macOS (Apple Silicon / Intel) and Linux.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --launch-agent
set -eu

REPO="prometeucorp/open-litchi"
VERSION="latest"
INSTALL_DIR=""
WITH_NODE=0
CLI_ONLY=0
LAUNCH_AGENT=0
NO_OPEN=0
LOCAL_ONLY=0
TMP_DIR=""

usage() {
  cat <<'EOF'
Usage: install.sh [OPTIONS]

Installs the Open Litchi Control Tower (`litchi-server`) and thin CLI (`litchi`)
from GitHub Releases, verifies SHA-256 checksums, and initializes
~/.open-litchi/server.env.

Options:
  --version <v|latest|edge>  Release tag to install (default: latest; falls back
                             to latest pre-release if no stable release exists)
  --install-dir <dir>        Binary install directory (default: /usr/local/bin
                             if writable, else ~/.local/bin)
  --cli-only                 Install ONLY the thin `litchi` CLI (ideal for
                             laptops connecting to a remote Control Tower via SSH)
  --with-node                Also install the `litchi-node` binary
  --launch-agent             (macOS) Install & load ~/Library/LaunchAgents/io.openlitchi.server.plist
  --local-only               Configure LITCHI_LISTEN=127.0.0.1:8090 without an auth token
  --no-open                  Do not automatically open the Control Tower URL in the browser
  --repo <owner/repo>        GitHub repository (default: prometeucorp/open-litchi)
  -h, --help                 Show this help message
EOF
}

log() {
  printf '[open-litchi] %s\n' "$*"
}

warn() {
  printf '[open-litchi] WARN: %s\n' "$*" >&2
}

die() {
  printf '[open-litchi] ERROR: %s\n' "$*" >&2
  exit 1
}

cleanup() {
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}

parse_args() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version)
        [ $# -ge 2 ] || die "--version requires an argument"
        VERSION="$2"
        shift 2
        ;;
      --install-dir)
        [ $# -ge 2 ] || die "--install-dir requires an argument"
        INSTALL_DIR="$2"
        shift 2
        ;;
      --with-node)
        WITH_NODE=1
        shift
        ;;
      --cli-only)
        CLI_ONLY=1
        shift
        ;;
      --launch-agent)
        LAUNCH_AGENT=1
        shift
        ;;
      --local-only)
        LOCAL_ONLY=1
        shift
        ;;
      --no-open)
        NO_OPEN=1
        shift
        ;;
      --repo)
        [ $# -ge 2 ] || die "--repo requires an argument"
        REPO="$2"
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

detect_platform() {
  _uname_s="$(uname -s)"
  case "$_uname_s" in
    Darwin) OS="darwin" ;;
    Linux)  OS="linux" ;;
    *)      die "Unsupported operating system: ${_uname_s} (supported: macOS, Linux)" ;;
  esac

  _uname_m="$(uname -m)"
  case "$_uname_m" in
    x86_64|amd64)  ARCH="amd64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *)             die "Unsupported CPU architecture: ${_uname_m} (supported: amd64, arm64)" ;;
  esac
}

require_tools() {
  command -v curl >/dev/null 2>&1 || die "'curl' is required but not found in PATH"
  command -v tar >/dev/null 2>&1 || die "'tar' is required but not found in PATH"
  if command -v sha256sum >/dev/null 2>&1; then
    SHA256_TOOL="sha256sum"
  elif command -v shasum >/dev/null 2>&1; then
    SHA256_TOOL="shasum"
  else
    die "Neither 'sha256sum' nor 'shasum' found; cannot verify release checksums"
  fi
}

github_curl() {
  _url="$1"
  _out="$2"
  if [ -n "${GITHUB_TOKEN:-}" ]; then
    curl -fsSL \
      -H "Accept: application/vnd.github+json" \
      -H "Authorization: Bearer ${GITHUB_TOKEN}" \
      -H "User-Agent: open-litchi-installer" \
      "$_url" -o "$_out"
  else
    curl -fsSL \
      -H "Accept: application/vnd.github+json" \
      -H "User-Agent: open-litchi-installer" \
      "$_url" -o "$_out"
  fi
}

extract_first_tag_from_json() {
  _file="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_file" <<'PY' 2>/dev/null || true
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

  tr ',' '\n' < "$_file" \
    | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
    | head -n 1
}

extract_asset_urls() {
  _file="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_file" <<'PY' 2>/dev/null || true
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

  tr ',' '\n' < "$_file" \
    | sed -n 's/.*"browser_download_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

resolve_release() {
  RELEASE_JSON="${TMP_DIR}/release.json"
  API_BASE="https://api.github.com/repos/${REPO}"
  RELEASE_TAG=""

  if [ "$VERSION" = "latest" ]; then
    if github_curl "${API_BASE}/releases/latest" "$RELEASE_JSON" 2>/dev/null; then
      RELEASE_TAG="$(extract_first_tag_from_json "$RELEASE_JSON")"
    fi
    if [ -z "$RELEASE_TAG" ]; then
      log "No stable GitHub Release found yet; checking pre-releases..."
      _list_json="${TMP_DIR}/releases.json"
      if github_curl "${API_BASE}/releases?per_page=10" "$_list_json" 2>/dev/null; then
        RELEASE_TAG="$(extract_first_tag_from_json "$_list_json")"
      fi
      if [ -n "$RELEASE_TAG" ]; then
        github_curl "${API_BASE}/releases/tags/${RELEASE_TAG}" "$RELEASE_JSON" 2>/dev/null || rm -f "$RELEASE_JSON"
      fi
    fi
    [ -n "$RELEASE_TAG" ] || die "Could not find any published release in github.com/${REPO}. Specify --version <tag> or publish a release first."
  elif [ "$VERSION" = "edge" ]; then
    RELEASE_TAG="edge"
    github_curl "${API_BASE}/releases/tags/edge" "$RELEASE_JSON" 2>/dev/null || rm -f "$RELEASE_JSON"
  else
    RELEASE_TAG="$VERSION"
    if ! github_curl "${API_BASE}/releases/tags/${RELEASE_TAG}" "$RELEASE_JSON" 2>/dev/null; then
      case "$RELEASE_TAG" in
        v*) rm -f "$RELEASE_JSON" ;;
        *)
          if github_curl "${API_BASE}/releases/tags/v${RELEASE_TAG}" "$RELEASE_JSON" 2>/dev/null; then
            RELEASE_TAG="v${RELEASE_TAG}"
          else
            rm -f "$RELEASE_JSON"
          fi
          ;;
      esac
    fi
  fi

  VER_CLEAN="${RELEASE_TAG#v}"
  ASSET_URLS_FILE="${TMP_DIR}/asset_urls.txt"
  : > "$ASSET_URLS_FILE"
  if [ -s "$RELEASE_JSON" ]; then
    extract_asset_urls "$RELEASE_JSON" > "$ASSET_URLS_FILE"
  fi
}

find_asset_url() {
  _exact_name="$1"
  _regex_fallback="$2"
  _found=""

  if [ -s "$ASSET_URLS_FILE" ]; then
    _found="$(awk -v suf="/${_exact_name}" 'length($0) >= length(suf) && substr($0, length($0) - length(suf) + 1) == suf {print; exit}' "$ASSET_URLS_FILE" || true)"
    if [ -z "$_found" ] && [ -n "$_regex_fallback" ]; then
      _found="$(awk -v pat="$_regex_fallback" '$0 ~ pat {print; exit}' "$ASSET_URLS_FILE" || true)"
    fi
  fi

  if [ -z "$_found" ]; then
    _found="https://github.com/${REPO}/releases/download/${RELEASE_TAG}/${_exact_name}"
  fi
  printf '%s\n' "$_found"
}

compute_sha256() {
  _file="$1"
  if [ "$SHA256_TOOL" = "sha256sum" ]; then
    sha256sum "$_file" | awk '{print $1}'
  else
    shasum -a 256 "$_file" | awk '{print $1}'
  fi
}

verify_checksum() {
  _file="$1"
  _asset_name="$2"
  _checksums_file="$3"

  _expected="$(awk -v f="$_asset_name" '
    {
      name = $2
      sub(/^\*/, "", name)
      sub(/^\.\//, "", name)
      if (name == f) { print $1; exit }
    }
  ' "$_checksums_file")"

  [ -n "$_expected" ] || die "Asset '${_asset_name}' not found in checksums.txt; refusing unverified binary."

  _actual="$(compute_sha256 "$_file")"
  if [ "$_actual" != "$_expected" ]; then
    die "SHA-256 mismatch for ${_asset_name}! Expected ${_expected}, got ${_actual}."
  fi
  log "SHA-256 verified for ${_asset_name}"
}

download_and_install_binary() {
  _bin_name="$1"
  _expected_asset="${_bin_name}_${VER_CLEAN}_${OS}_${ARCH}.tar.gz"
  _fallback_re="/${_bin_name}_[^/]*_${OS}_${ARCH}[.]tar[.]gz\$"
  _asset_url="$(find_asset_url "$_expected_asset" "$_fallback_re")"
  _asset_basename="$(basename "$_asset_url")"
  _tarball="${TMP_DIR}/${_asset_basename}"

  log "Downloading ${_asset_basename} (${RELEASE_TAG})..."
  curl -fsSL "$_asset_url" -o "$_tarball" || die "Failed to download ${_asset_url}"
  verify_checksum "$_tarball" "$_asset_basename" "$CHECKSUMS_FILE"

  _extract_dir="${TMP_DIR}/extract-${_bin_name}"
  mkdir -p "$_extract_dir"
  tar -xzf "$_tarball" -C "$_extract_dir"

  _bin_src=""
  if [ -f "${_extract_dir}/${_bin_name}" ]; then
    _bin_src="${_extract_dir}/${_bin_name}"
  else
    _bin_src="$(find "$_extract_dir" -maxdepth 3 -type f -name "$_bin_name" | head -n 1 || true)"
  fi
  [ -n "$_bin_src" ] || die "Archive ${_asset_basename} did not contain '${_bin_name}'"

  _tmp_target="${INSTALL_DIR}/.${_bin_name}.tmp.$$"
  cp "$_bin_src" "$_tmp_target"
  chmod 0755 "$_tmp_target"
  mv -f "$_tmp_target" "${INSTALL_DIR}/${_bin_name}"
  log "Installed ${INSTALL_DIR}/${_bin_name}"
}

choose_install_dir() {
  if [ -n "$INSTALL_DIR" ]; then
    mkdir -p "$INSTALL_DIR"
    return 0
  fi

  if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="${HOME}/.local/bin"
    mkdir -p "$INSTALL_DIR"
  fi
}

generate_hex32() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 16
  elif [ -r /dev/urandom ]; then
    od -An -tx1 -N16 /dev/urandom | tr -d ' \n\r\t'
    printf '\n'
  else
    die "Cannot generate random LITCHI_AUTH_TOKEN (install openssl or ensure /dev/urandom is readable)"
  fi
}

detect_tailscale() {
  TS_BIN=""
  TS_IP=""
  TS_DNS=""

  if command -v tailscale >/dev/null 2>&1; then
    TS_BIN="$(command -v tailscale)"
  elif [ "$OS" = "darwin" ] && [ -x "/Applications/Tailscale.app/Contents/MacOS/Tailscale" ]; then
    TS_BIN="/Applications/Tailscale.app/Contents/MacOS/Tailscale"
  fi

  [ -n "$TS_BIN" ] || return 0

  TS_IP="$("$TS_BIN" ip -4 2>/dev/null | head -n 1 | tr -d ' \r\n' || true)"
  _ts_status="$("$TS_BIN" status --json 2>/dev/null || true)"
  if [ -n "$_ts_status" ]; then
    if command -v python3 >/dev/null 2>&1; then
      TS_DNS="$(printf '%s' "$_ts_status" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
    dns = ((d.get("Self") or {}).get("DNSName") or "").rstrip(".")
    if dns:
        print(dns)
except Exception:
    pass
' 2>/dev/null || true)"
    else
      TS_DNS="$(printf '%s' "$_ts_status" | tr ',' '\n' | sed -n 's/.*"DNSName"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 | sed 's/\.$//' || true)"
    fi
  fi
}

init_config() {
  DATA_DIR="${HOME}/.open-litchi"
  ENV_FILE="${DATA_DIR}/server.env"
  CREATED_ENV=0

  mkdir -p "$DATA_DIR"
  chmod 0700 "$DATA_DIR"

  detect_tailscale

  if [ -f "$ENV_FILE" ]; then
    log "Preserving existing ${ENV_FILE}"
    return 0
  fi

  CREATED_ENV=1
  _old_umask="$(umask)"
  umask 077

  if [ "$LOCAL_ONLY" -eq 1 ]; then
    cat > "$ENV_FILE" <<EOF
# Open Litchi Control Tower configuration (loopback-only mode)
LITCHI_LISTEN=127.0.0.1:8090
LITCHI_DATA_DIR=${DATA_DIR}
EOF
  else
    _auth_token="$(generate_hex32)"
    {
      printf '# Open Litchi Control Tower configuration\n'
      printf '# Listens on all interfaces so remote homelabs can connect over Tailscale/LAN,\n'
      printf '# protected by an operator auth token for safety on untrusted Wi-Fi.\n'
      printf 'LITCHI_LISTEN=0.0.0.0:8090\n'
      printf 'LITCHI_DATA_DIR=%s\n' "$DATA_DIR"
      printf 'LITCHI_AUTH_TOKEN=%s\n' "$_auth_token"
      if [ -n "$TS_DNS" ]; then
        printf '# Detected Tailscale MagicDNS: http://%s:8090\n' "$TS_DNS"
        printf '# LITCHI_PUBLIC_URL=https://%s:8448\n' "$TS_DNS"
      elif [ -n "$TS_IP" ]; then
        printf '# Detected Tailscale IP: http://%s:8090\n' "$TS_IP"
      fi
    } > "$ENV_FILE"
  fi

  chmod 0600 "$ENV_FILE"
  umask "$_old_umask"
  log "Initialized ${ENV_FILE} (mode 0600)"
}

read_env_value() {
  _key="$1"
  _file="${2:-$ENV_FILE}"
  [ -f "$_file" ] || return 0
  awk -v key="$_key" -v sq="'" '
    {
      line = $0
      sub(/\r$/, "", line)
      sub(/^[[:space:]]+/, "", line)
      if (line == "" || substr(line, 1, 1) == "#") next
      if (line ~ /^export[[:space:]]+/) {
        sub(/^export[[:space:]]+/, "", line)
      }
      eq = index(line, "=")
      if (eq == 0) next
      k = substr(line, 1, eq - 1)
      sub(/[[:space:]]+$/, "", k)
      if (k != key) next
      v = substr(line, eq + 1)
      sub(/^[[:space:]]+/, "", v)
      q = substr(v, 1, 1)
      if (q == "\"" || q == sq) {
        rest = substr(v, 2)
        out = ""
        n = length(rest)
        for (i = 1; i <= n; i++) {
          c = substr(rest, i, 1)
          if (q == "\"" && c == "\\" && i < n) {
            i++
            out = out substr(rest, i, 1)
            continue
          }
          if (c == q) break
          out = out c
        }
        val = out
      } else if (q == "#") {
        val = ""
      } else {
        sub(/[[:space:]]+#.*$/, "", v)
        sub(/[[:space:]]+$/, "", v)
        val = v
      }
      found = 1
    }
    END {
      if (found) print val
    }
  ' "$_file"
}

extract_listen_port() {
  _listen="${1:-}"
  _port=""
  case "$_listen" in
    *:*) _port="${_listen##*:}" ;;
  esac
  case "$_port" in
    ''|*[!0-9]*) _port="8090" ;;
  esac
  printf '%s\n' "$_port"
}

url_encode() {
  _raw="$1"
  case "$_raw" in
    *[!A-Za-z0-9._~-]*)
      if command -v python3 >/dev/null 2>&1; then
        python3 -c 'import sys, urllib.parse; print(urllib.parse.quote(sys.argv[1], safe="-_.~"))' "$_raw"
        return 0
      fi
      ;;
    *)
      printf '%s\n' "$_raw"
      return 0
      ;;
  esac
  printf '%s' "$_raw" | sed \
    -e 's/%/%25/g' \
    -e 's/ /%20/g' \
    -e 's/#/%23/g' \
    -e 's/&/%26/g' \
    -e 's/+/%2B/g' \
    -e 's/\//%2F/g' \
    -e 's/=/%3D/g' \
    -e 's/?/%3F/g'
  printf '\n'
}

build_auto_login_url() {
  _base="$1"
  _tok="$2"
  if [ -n "$_tok" ]; then
    _enc="$(url_encode "$_tok")"
    printf '%s/#token=%s\n' "$_base" "$_enc"
  else
    printf '%s\n' "$_base"
  fi
}

install_macos_launch_agent() {
  if [ "$OS" != "darwin" ]; then
    warn "--launch-agent is only supported on macOS; on Linux, use systemd to supervise litchi-server."
    return 0
  fi

  _agents_dir="${HOME}/Library/LaunchAgents"
  PLIST_PATH="${_agents_dir}/io.openlitchi.server.plist"
  _log_file="${DATA_DIR}/server.log"
  _uid="$(id -u)"

  mkdir -p "$_agents_dir"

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
    <string>set -a; [ -f "\$HOME/.open-litchi/server.env" ] &amp;&amp; . "\$HOME/.open-litchi/server.env"; set +a; exec "${INSTALL_DIR}/litchi-server"</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>${HOME}</string>
    <key>PATH</key>
    <string>${INSTALL_DIR}:${HOME}/.local/bin:${HOME}/.homebrew/bin:${HOME}/homebrew/bin:${HOME}/.bun/bin:${HOME}/.cargo/bin:${HOME}/go/bin:/opt/homebrew/bin:/usr/local/bin:/Applications/Tailscale.app/Contents/MacOS:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>${DATA_DIR}</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${_log_file}</string>
  <key>StandardErrorPath</key>
  <string>${_log_file}</string>
</dict>
</plist>
EOF

  launchctl bootout "gui/${_uid}" "$PLIST_PATH" >/dev/null 2>&1 || launchctl unload "$PLIST_PATH" >/dev/null 2>&1 || true
  if ! launchctl bootstrap "gui/${_uid}" "$PLIST_PATH" >/dev/null 2>&1; then
    launchctl load -w "$PLIST_PATH"
  fi
  log "Loaded macOS LaunchAgent: ${PLIST_PATH}"

  if [ "$NO_OPEN" -eq 0 ] && command -v open >/dev/null 2>&1; then
    _listen="$(read_env_value "LITCHI_LISTEN" "$ENV_FILE")"
    _port="$(extract_listen_port "$_listen")"
    _token="$(read_env_value "LITCHI_AUTH_TOKEN" "$ENV_FILE")"
    _open_url="$(build_auto_login_url "http://127.0.0.1:${_port}" "$_token")"
    _i=0
    while [ "$_i" -lt 10 ]; do
      if curl -fsS "http://127.0.0.1:${_port}/api/v1/health" >/dev/null 2>&1; then
        open "$_open_url" >/dev/null 2>&1 || true
        break
      fi
      sleep 1
      _i=$((_i + 1))
    done
  fi
}

path_contains_dir() {
  case ":${PATH}:" in
    *":${1}:"*) return 0 ;;
    *)          return 1 ;;
  esac
}

print_summary() {
  if [ "$CLI_ONLY" -eq 1 ]; then
    _cli_cmd="litchi"
    if ! path_contains_dir "$INSTALL_DIR"; then
      _cli_cmd="${INSTALL_DIR}/litchi"
    fi
    printf '\n'
    printf '==============================================================================\n'
    printf '  Open Litchi CLI installed (%s, %s/%s)\n' "$RELEASE_TAG" "$OS" "$ARCH"
    printf '==============================================================================\n'
    printf '  CLI bin:  %s/litchi\n' "$INSTALL_DIR"
    printf '\n'
    if ! path_contains_dir "$INSTALL_DIR"; then
      printf '  Add %s to your PATH:\n' "$INSTALL_DIR"
      printf '    export PATH="%s:$PATH"\n\n' "$INSTALL_DIR"
    fi
    printf '  Next steps:\n'
    printf '    %s login --server https://<your-control-tower> --token-stdin\n' "$_cli_cmd"
    printf '    %s env create --project <project-slug>\n' "$_cli_cmd"
    printf '==============================================================================\n'
    return 0
  fi

  _listen="$(read_env_value "LITCHI_LISTEN" "$ENV_FILE")"
  _port="$(extract_listen_port "$_listen")"
  _token="$(read_env_value "LITCHI_AUTH_TOKEN" "$ENV_FILE")"
  _local_base="http://127.0.0.1:${_port}"
  _local_login_url="$(build_auto_login_url "$_local_base" "$_token")"

  _ts_login_url=""
  if [ -n "$TS_DNS" ]; then
    _ts_login_url="$(build_auto_login_url "http://${TS_DNS}:${_port}" "$_token")"
  elif [ -n "$TS_IP" ]; then
    _ts_login_url="$(build_auto_login_url "http://${TS_IP}:${_port}" "$_token")"
  fi

  _server_cmd="litchi-server"
  _cli_cmd="litchi"
  if ! path_contains_dir "$INSTALL_DIR"; then
    _server_cmd="${INSTALL_DIR}/litchi-server"
    _cli_cmd="${INSTALL_DIR}/litchi"
  fi

  printf '\n'
  printf '==============================================================================\n'
  printf '  Open Litchi Control Tower installed (%s, %s/%s)\n' "$RELEASE_TAG" "$OS" "$ARCH"
  printf '==============================================================================\n'
  printf '  Server:   %s/litchi-server\n' "$INSTALL_DIR"
  printf '  CLI bin:  %s/litchi\n' "$INSTALL_DIR"
  if [ "$WITH_NODE" -eq 1 ]; then
    printf '  Node bin: %s/litchi-node\n' "$INSTALL_DIR"
  fi
  printf '  Config:   %s\n' "$ENV_FILE"
  printf '  Data dir: %s\n' "$DATA_DIR"
  printf '\n'

  if ! path_contains_dir "$INSTALL_DIR"; then
    printf '  Add %s to your PATH:\n' "$INSTALL_DIR"
    printf '    export PATH="%s:$PATH"\n\n' "$INSTALL_DIR"
  fi

  if [ "$LAUNCH_AGENT" -eq 1 ] && [ "$OS" = "darwin" ]; then
    printf '  LaunchAgent is running (logs: %s/server.log):\n' "$DATA_DIR"
    printf '    tail -f "%s/server.log"\n\n' "$DATA_DIR"
  else
    printf '  Start the Control Tower:\n'
    printf '    %s --open\n\n' "$_server_cmd"
  fi

  if [ -n "$_token" ]; then
    printf '  Auto-login URL: %s\n' "$_local_login_url"
    if [ -n "$_ts_login_url" ]; then
      printf '  Tailscale URL:  %s\n' "$_ts_login_url"
    fi
    printf '  Login link:     %s --login-url\n' "$_server_cmd"
  else
    printf '  Control Tower:  %s\n' "$_local_base"
    if [ -n "$_ts_login_url" ]; then
      printf '  Tailscale URL:  %s\n' "$_ts_login_url"
    fi
    printf '  Auth mode:      loopback-only (no operator token configured in %s)\n' "$ENV_FILE"
  fi

  printf '\n'
  printf '  CLI quickstart:\n'
  printf '    %s login --server %s\n' "$_cli_cmd" "$_local_base"
  printf '    %s env create --project <project-slug>\n' "$_cli_cmd"
  printf '  Add a Linux KVM node from the Control Tower -> Nodes -> + Add Node.\n'
  printf '==============================================================================\n'
}

main() {
  parse_args "$@"
  detect_platform
  require_tools

  TMP_DIR="$(mktemp -d)"
  trap cleanup EXIT INT TERM

  resolve_release
  choose_install_dir

  CHECKSUMS_URL="$(find_asset_url "checksums.txt" '/checksums[.]txt$')"
  CHECKSUMS_FILE="${TMP_DIR}/checksums.txt"
  log "Downloading checksums.txt (${RELEASE_TAG})..."
  curl -fsSL "$CHECKSUMS_URL" -o "$CHECKSUMS_FILE" || die "Failed to download ${CHECKSUMS_URL}"

  if [ "$CLI_ONLY" -eq 1 ]; then
    download_and_install_binary "litchi"
    print_summary
    return 0
  fi

  download_and_install_binary "litchi-server"
  download_and_install_binary "litchi"
  if [ "$WITH_NODE" -eq 1 ]; then
    download_and_install_binary "litchi-node"
  fi

  init_config

  if [ "$LAUNCH_AGENT" -eq 1 ]; then
    install_macos_launch_agent
  fi

  print_summary
}

main "$@"
