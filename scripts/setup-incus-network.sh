#!/usr/bin/env bash
# Configure bounded Incus storage, isolated WAN-only bridge/ACL/profile, and
# idempotent DOCKER-USER / FORWARD / INPUT coexistence firewall rules for
# Open Litchi on any Linux host (homelab, VPS, or bare-metal server, including
# hosts co-hosted with Docker/Coolify, UFW, and Tailscale).
set -euo pipefail

POOL_NAME="${LITCHI_POOL_NAME:-litchi-pool}"
POOL_SIZE="${LITCHI_POOL_SIZE:-50GiB}"
POOL_DRIVER="${LITCHI_POOL_DRIVER:-auto}"
BRIDGE_NAME="${LITCHI_BRIDGE_NAME:-litchi-br0}"
BRIDGE_CIDR="${LITCHI_BRIDGE_CIDR:-10.210.0.1/24}"
BRIDGE_IP="${BRIDGE_CIDR%%/*}"
ACL_NAME="${LITCHI_ACL_NAME:-litchi-egress-strict}"
PROFILE_NAME="${LITCHI_PROFILE_NAME:-litchi-isolated}"
WAN_IFACES="${LITCHI_WAN_IFACES:-auto}"

VERIFY_ONLY=0
RUN_VERIFY=0
FIREWALL_ONLY=0
VERIFY_IMAGE="images:alpine/3.23"
VERIFY_INST=""
LAN_HOST_IP=""
LAN_GATEWAY_IP=""
TAILSCALE_HOST_IP=""
HOST_TEST_PORT="8000"

usage() {
  cat <<'EOF'
Usage: setup-incus-network.sh [OPTIONS]

Idempotently configures Open Litchi's bounded Incus storage pool, isolated
bridge (litchi-br0), strict egress ACL (litchi-egress-strict), sandbox profile
(litchi-isolated), and DOCKER-USER / FORWARD / INPUT coexistence firewall rules.

Environment variables (overridden by CLI options):
  LITCHI_POOL_NAME           Incus storage pool name (default: litchi-pool)
  LITCHI_POOL_SIZE           Bounded loopback cap (default: 50GiB)
  LITCHI_POOL_DRIVER         Storage driver: auto|btrfs|zfs|dir (default: auto)
  LITCHI_BRIDGE_NAME         Isolated bridge name (default: litchi-br0)
  LITCHI_BRIDGE_CIDR         Bridge IPv4 CIDR (default: 10.210.0.1/24)
  LITCHI_ACL_NAME            Incus ACL name (default: litchi-egress-strict)
  LITCHI_PROFILE_NAME        Incus profile name (default: litchi-isolated)
  LITCHI_WAN_IFACES          Space-separated WAN interfaces or "auto" (default: auto)

Options:
  --pool-name <name>         Incus storage pool name (default: litchi-pool)
  --pool-size <size>         Bounded loopback cap (default: 50GiB)
  --pool-driver <drv>        Storage driver: auto|btrfs|zfs|dir (default: auto)
  --wan-ifaces "<if1 if2>"   Space-separated physical WAN interfaces or "auto"
                             (default: auto-detected from default IPv4 route)
  --firewall-only            Only apply idempotent DOCKER-USER, FORWARD, & LITCHI-INPUT
                             iptables rules (safe to call on boot or from firewall hooks)
  --verify                   Run automated isolation self-test inside a temp
                             Incus instance after setup (or alone with --verify-only)
  --verify-only              Only run the automated isolation self-test
  --verify-image <img-ref>   Incus image for self-test (default: images:alpine/3.23)
  --lan-target <ip>          LAN IP that must be unreachable (default: auto-detected)
  --tailscale-target <ip>    Tailscale IP that must be unreachable (default: auto-detected)
  --host-port <port>         Host TCP port that must be unreachable (default: 8000)
  -h, --help                 Show this help message
EOF
}

log() {
  printf '[litchi-net] %s\n' "$*"
}

warn() {
  printf '[litchi-net] WARN: %s\n' "$*" >&2
}

die() {
  printf '[litchi-net] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --pool-name)
      [[ $# -ge 2 ]] || die "--pool-name requires an argument"
      POOL_NAME="$2"
      shift 2
      ;;
    --pool-size)
      [[ $# -ge 2 ]] || die "--pool-size requires an argument"
      POOL_SIZE="$2"
      shift 2
      ;;
    --pool-driver)
      [[ $# -ge 2 ]] || die "--pool-driver requires an argument"
      POOL_DRIVER="$2"
      shift 2
      ;;
    --wan-ifaces)
      [[ $# -ge 2 ]] || die "--wan-ifaces requires an argument"
      WAN_IFACES="$2"
      shift 2
      ;;
    --firewall-only)
      FIREWALL_ONLY=1
      shift
      ;;
    --verify)
      RUN_VERIFY=1
      shift
      ;;
    --verify-only)
      VERIFY_ONLY=1
      RUN_VERIFY=1
      shift
      ;;
    --verify-image)
      [[ $# -ge 2 ]] || die "--verify-image requires an argument"
      VERIFY_IMAGE="$2"
      shift 2
      ;;
    --lan-target)
      [[ $# -ge 2 ]] || die "--lan-target requires an argument"
      LAN_HOST_IP="$2"
      shift 2
      ;;
    --tailscale-target)
      [[ $# -ge 2 ]] || die "--tailscale-target requires an argument"
      TAILSCALE_HOST_IP="$2"
      shift 2
      ;;
    --host-port)
      [[ $# -ge 2 ]] || die "--host-port requires an argument"
      HOST_TEST_PORT="$2"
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

BRIDGE_IP="${BRIDGE_CIDR%%/*}"

require_root() {
  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    die "Must run as root (use sudo)"
  fi
}

is_virtual_iface() {
  local iface="$1"
  case "$iface" in
    ""|lo|docker*|br-*|veth*|virbr*|litchi-*|incusbr*|lxdbr*|tailscale*|wg*|tun*|tap*|cni*|flannel*|kube*|cilium*|podman*|zt*)
      return 0
      ;;
    "$BRIDGE_NAME")
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

detect_wan_ifaces() {
  if [[ -n "$WAN_IFACES" && "$WAN_IFACES" != "auto" ]]; then
    printf '%s\n' "$WAN_IFACES"
    return 0
  fi

  local detected=()
  local iface existing found

  if command -v ip >/dev/null 2>&1; then
    while IFS= read -r iface; do
      [[ -n "$iface" ]] || continue
      if is_virtual_iface "$iface"; then
        continue
      fi
      found=0
      for existing in "${detected[@]:-}"; do
        if [[ "$existing" == "$iface" ]]; then
          found=1
          break
        fi
      done
      if [[ "$found" -eq 0 ]]; then
        detected+=("$iface")
      fi
    done < <(ip -4 route show default 2>/dev/null | awk '{for (i=1; i<=NF; i++) if ($i=="dev" && (i+1)<=NF) print $(i+1)}')
  fi

  # Fallback: scan UP non-virtual interfaces with an IPv4 address if no default route was returned.
  if [[ "${#detected[@]}" -eq 0 ]] && command -v ip >/dev/null 2>&1; then
    while IFS= read -r iface; do
      [[ -n "$iface" ]] || continue
      if is_virtual_iface "$iface"; then
        continue
      fi
      found=0
      for existing in "${detected[@]:-}"; do
        if [[ "$existing" == "$iface" ]]; then
          found=1
          break
        fi
      done
      if [[ "$found" -eq 0 ]]; then
        detected+=("$iface")
      fi
    done < <(ip -o -4 addr show up 2>/dev/null | awk '{print $2}')
  fi

  if [[ "${#detected[@]}" -eq 0 ]]; then
    die "Could not auto-detect any physical WAN interface. Re-run with --wan-ifaces \"<iface>\" (e.g. --wan-ifaces \"eth0\")."
  fi

  printf '%s\n' "${detected[*]}"
}

select_pool_driver() {
  if [[ "$POOL_DRIVER" != "auto" ]]; then
    case "$POOL_DRIVER" in
      btrfs|zfs|dir)
        printf '%s\n' "$POOL_DRIVER"
        return 0
        ;;
      *)
        die "Invalid --pool-driver '${POOL_DRIVER}' (expected auto, btrfs, zfs, or dir)"
        ;;
    esac
  fi

  if command -v mkfs.btrfs >/dev/null 2>&1; then
    printf 'btrfs\n'
  elif command -v zpool >/dev/null 2>&1; then
    printf 'zfs\n'
  else
    warn "Neither mkfs.btrfs nor zpool found; falling back to 'dir' driver (install btrfs-progs for a hard ${POOL_SIZE} loopback ceiling and CoW clones)"
    printf 'dir\n'
  fi
}

setup_storage_pool() {
  if incus storage show "$POOL_NAME" </dev/null >/dev/null 2>&1; then
    log "Storage pool '${POOL_NAME}' already exists; preserving existing pool."
    return 0
  fi

  local drv
  drv="$(select_pool_driver)"
  log "Creating bounded Incus storage pool '${POOL_NAME}' (driver=${drv}, size=${POOL_SIZE})..."
  if [[ "$drv" == "btrfs" || "$drv" == "zfs" ]]; then
    incus storage create "$POOL_NAME" "$drv" "size=${POOL_SIZE}" </dev/null
  else
    incus storage create "$POOL_NAME" dir </dev/null
  fi
}

setup_bridge() {
  if ! incus network show "$BRIDGE_NAME" </dev/null >/dev/null 2>&1; then
    log "Creating isolated Incus bridge '${BRIDGE_NAME}' (${BRIDGE_CIDR}, IPv6 disabled)..."
    incus network create "$BRIDGE_NAME" \
      "ipv4.address=${BRIDGE_CIDR}" \
      ipv4.nat=true \
      ipv4.dhcp=true \
      ipv4.firewall=true \
      ipv6.address=none \
      ipv6.nat=false \
      ipv6.firewall=true \
      dns.mode=managed \
      "raw.dnsmasq=dhcp-option=6,1.1.1.1,8.8.8.8" </dev/null
  else
    # Advertise public DNS resolvers via DHCP so VMs neither collide with the
    # 10.0.0.0/8 ACL reject precedence nor leak host Tailscale MagicDNS names.
    # Only call `incus network set` for keys that actually differ so idempotent
    # re-runs do not reset bridge addresses, dnsmasq, or nftables chains.
    local desired_kvs=(
      "ipv4.address=${BRIDGE_CIDR}"
      "ipv4.nat=true"
      "ipv4.dhcp=true"
      "ipv4.firewall=true"
      "ipv6.address=none"
      "ipv6.nat=false"
      "ipv6.firewall=true"
      "dns.mode=managed"
      "raw.dnsmasq=dhcp-option=6,1.1.1.1,8.8.8.8"
    )
    local kv key val cur changed=0
    for kv in "${desired_kvs[@]}"; do
      key="${kv%%=*}"
      val="${kv#*=}"
      cur="$(incus network get "$BRIDGE_NAME" "$key" </dev/null 2>/dev/null || true)"
      if [[ "$cur" != "$val" ]]; then
        if [[ "$changed" -eq 0 ]]; then
          log "Converging bridge '${BRIDGE_NAME}' settings..."
        fi
        incus network set "$BRIDGE_NAME" "${key}=${val}" </dev/null
        changed=1
      fi
    done
    if [[ "$changed" -eq 0 ]]; then
      log "Bridge '${BRIDGE_NAME}' already matches desired settings; skipping update."
    fi
  fi
}

find_nft_bin() {
  if command -v nft >/dev/null 2>&1; then
    command -v nft
  elif [[ -x /usr/sbin/nft ]]; then
    printf '/usr/sbin/nft\n'
  elif [[ -x /sbin/nft ]]; then
    printf '/sbin/nft\n'
  fi
}

cleanup_temp_acl_chains() {
  local nft_bin="$1"
  shift
  [[ -n "$nft_bin" ]] || return 0
  local ch net_name
  for ch in "$@"; do
    [[ -n "$ch" ]] || continue
    net_name="${ch#acl.}"
    # Only delete a temporary placeholder chain if the bridge does not have real
    # bridge-level ACL hook chains (aclin/aclout/aclfwd) jumping into it.
    if ! "$nft_bin" list chain inet incus "aclin.${net_name}" </dev/null >/dev/null 2>&1 \
      && ! "$nft_bin" list chain inet incus "aclout.${net_name}" </dev/null >/dev/null 2>&1 \
      && ! "$nft_bin" list chain inet incus "aclfwd.${net_name}" </dev/null >/dev/null 2>&1; then
      "$nft_bin" flush chain inet incus "$ch" </dev/null >/dev/null 2>&1 || true
      "$nft_bin" delete chain inet incus "$ch" </dev/null >/dev/null 2>&1 || true
    fi
  done
}

# Work around an upstream Incus 6.0.x bug (fixed in later Incus releases) where
# updating an ACL referenced by a profile's bridge NIC causes Incus to run
# `flush chain inet incus acl.<bridge>` even though the bridge itself has no
# direct `security.acls` (and therefore no `acl.<bridge>` chain in `table inet
# incus`). Creating an unhooked placeholder chain for the duration of the edit
# lets Incus commit the ACL/profile update and reload any running instances'
# per-NIC `table bridge incus` filters with zero security gap, after which we
# remove the temporary unhooked chain.
incus_edit_with_acl_workaround() {
  local payload="$1"
  shift

  local nft_bin
  nft_bin="$(find_nft_bin || true)"
  local temp_chains=()
  local err_out=""
  local rc=0
  local attempt missing_chain already_added existing
  local acl_chain_re='flush chain inet incus (acl\.[A-Za-z0-9._-]+)'

  for attempt in 1 2 3 4 5; do
    set +e
    err_out="$(printf '%s\n' "$payload" | "$@" 2>&1)"
    rc=$?
    set -e

    if [[ "$rc" -eq 0 ]]; then
      if [[ "${#temp_chains[@]}" -gt 0 ]]; then
        cleanup_temp_acl_chains "$nft_bin" "${temp_chains[@]}"
      fi
      return 0
    fi

    if [[ "$err_out" != *"flush chain inet incus acl."* && "$err_out" != *"acl.${BRIDGE_NAME}"* ]]; then
      break
    fi
    if [[ "$err_out" != *"No such file or directory"* && "$err_out" != *"does not exist"* ]]; then
      break
    fi
    if [[ -z "$nft_bin" ]]; then
      break
    fi
    if ! "$nft_bin" list table inet incus </dev/null >/dev/null 2>&1; then
      break
    fi

    if [[ "$err_out" =~ $acl_chain_re ]]; then
      missing_chain="${BASH_REMATCH[1]}"
    else
      missing_chain="acl.${BRIDGE_NAME}"
    fi

    already_added=0
    for existing in "${temp_chains[@]:-}"; do
      if [[ "$existing" == "$missing_chain" ]]; then
        already_added=1
        break
      fi
    done
    if [[ "$already_added" -eq 1 ]]; then
      break
    fi

    if "$nft_bin" list chain inet incus "$missing_chain" </dev/null >/dev/null 2>&1; then
      break
    fi

    warn "Hit Incus 6.0.x nftables ACL bug (missing chain 'inet incus ${missing_chain}'); creating temporary placeholder chain for atomic update..."
    if ! "$nft_bin" add chain inet incus "$missing_chain" </dev/null; then
      break
    fi
    temp_chains+=("$missing_chain")
  done

  if [[ "${#temp_chains[@]}" -gt 0 ]]; then
    cleanup_temp_acl_chains "$nft_bin" "${temp_chains[@]}"
  fi

  printf '%s\n' "$err_out" >&2
  return "$rc"
}

acl_matches_desired() {
  local desired_json="$1"
  command -v python3 >/dev/null 2>&1 || return 1

  local cur_json
  cur_json="$(incus query "/1.0/network-acls/${ACL_NAME}" </dev/null 2>/dev/null || true)"
  [[ -n "$cur_json" ]] || return 1

  python3 - "$cur_json" "$desired_json" <<'PY' >/dev/null 2>&1
import json, sys

cur = json.loads(sys.argv[1])
want = json.loads(sys.argv[2])

def norm_rule(rule):
    return {str(k): str(v) for k, v in (rule or {}).items() if v not in ("", None)}

def norm_rules(rules):
    items = [norm_rule(r) for r in (rules or [])]
    return sorted(items, key=lambda x: json.dumps(x, sort_keys=True))

def norm_acl(doc):
    return {
        "description": doc.get("description") or "",
        "config": {str(k): str(v) for k, v in (doc.get("config") or {}).items()},
        "ingress": norm_rules(doc.get("ingress")),
        "egress": norm_rules(doc.get("egress")),
    }

sys.exit(0 if norm_acl(cur) == norm_acl(want) else 1)
PY
}

profile_matches_desired() {
  local desired_json="$1"
  command -v python3 >/dev/null 2>&1 || return 1

  local cur_json
  cur_json="$(incus query "/1.0/profiles/${PROFILE_NAME}" </dev/null 2>/dev/null || true)"
  [[ -n "$cur_json" ]] || return 1

  python3 - "$cur_json" "$desired_json" <<'PY' >/dev/null 2>&1
import json, sys

cur = json.loads(sys.argv[1])
want = json.loads(sys.argv[2])

def norm_profile(doc):
    cfg = {str(k): str(v) for k, v in (doc.get("config") or {}).items()}
    devs = {
        str(dn): {str(k): str(v) for k, v in (dv or {}).items()}
        for dn, dv in (doc.get("devices") or {}).items()
    }
    return {
        "description": doc.get("description") or "",
        "config": cfg,
        "devices": devs,
    }

sys.exit(0 if norm_profile(cur) == norm_profile(want) else 1)
PY
}

setup_acl() {
  # Atomic, idempotent ACL definition (JSON is valid YAML 1.2 for `incus network acl edit`
  # and enables exact semantic diffing against `incus query` without external YAML parsers).
  # Incus evaluates drop -> reject -> allow within an ACL while bridge baseline
  # rules handle local DHCP/DNS; we declare explicit DNS/DHCP allow rules,
  # reject all RFC1918 + Tailscale + link-local CIDRs, and allow remaining
  # public WAN egress only.
  local desired_acl_json
  desired_acl_json="$(cat <<EOF
{
  "name": "${ACL_NAME}",
  "description": "Open Litchi strict egress isolation: WAN + bridge DNS/DHCP only; blocks RFC1918, Tailscale CGNAT, and link-local",
  "config": {},
  "ingress": [],
  "egress": [
    {
      "action": "allow",
      "destination": "${BRIDGE_IP}/32",
      "protocol": "udp",
      "destination_port": "53",
      "description": "Allow DNS UDP to ${BRIDGE_NAME} gateway",
      "state": "enabled"
    },
    {
      "action": "allow",
      "destination": "${BRIDGE_IP}/32",
      "protocol": "tcp",
      "destination_port": "53",
      "description": "Allow DNS TCP to ${BRIDGE_NAME} gateway",
      "state": "enabled"
    },
    {
      "action": "allow",
      "protocol": "udp",
      "destination_port": "67",
      "description": "Allow DHCP client requests",
      "state": "enabled"
    },
    {
      "action": "reject",
      "destination": "10.0.0.0/8",
      "description": "Reject RFC1918 10.0.0.0/8 (internal networks and bridge gateway non-DNS/DHCP)",
      "state": "enabled"
    },
    {
      "action": "reject",
      "destination": "172.16.0.0/12",
      "description": "Reject RFC1918 172.16.0.0/12 (Docker bridges: docker0, custom bridges)",
      "state": "enabled"
    },
    {
      "action": "reject",
      "destination": "192.168.0.0/16",
      "description": "Reject RFC1918 192.168.0.0/16 (local LAN)",
      "state": "enabled"
    },
    {
      "action": "reject",
      "destination": "100.64.0.0/10",
      "description": "Reject Tailscale CGNAT 100.64.0.0/10",
      "state": "enabled"
    },
    {
      "action": "reject",
      "destination": "169.254.0.0/16",
      "description": "Reject IPv4 link-local and cloud metadata 169.254.0.0/16",
      "state": "enabled"
    },
    {
      "action": "allow",
      "description": "Allow remaining public WAN egress",
      "state": "enabled"
    }
  ]
}
EOF
)"

  if ! incus network acl show "$ACL_NAME" </dev/null >/dev/null 2>&1; then
    log "Creating Incus Network ACL '${ACL_NAME}'..."
    incus network acl create "$ACL_NAME" </dev/null
  elif acl_matches_desired "$desired_acl_json"; then
    log "Incus Network ACL '${ACL_NAME}' already matches desired rules; skipping update."
    return 0
  else
    log "Updating Incus Network ACL '${ACL_NAME}'..."
  fi

  incus_edit_with_acl_workaround "$desired_acl_json" incus network acl edit "$ACL_NAME"
}

setup_profile() {
  local desired_profile_json
  desired_profile_json="$(cat <<EOF
{
  "name": "${PROFILE_NAME}",
  "description": "Open Litchi strictly isolated sandbox profile (WAN-only egress, bounded ${POOL_NAME} storage)",
  "config": {
    "limits.cpu": "2",
    "limits.memory": "4GiB",
    "boot.autostart": "false"
  },
  "devices": {
    "eth0": {
      "name": "eth0",
      "network": "${BRIDGE_NAME}",
      "type": "nic",
      "security.acls": "${ACL_NAME}",
      "security.acls.default.ingress.action": "drop",
      "security.acls.default.egress.action": "reject",
      "security.mac_filtering": "true",
      "security.ipv4_filtering": "true"
    },
    "root": {
      "path": "/",
      "pool": "${POOL_NAME}",
      "size": "25GiB",
      "type": "disk"
    }
  }
}
EOF
)"

  if ! incus profile show "$PROFILE_NAME" </dev/null >/dev/null 2>&1; then
    log "Creating Incus profile '${PROFILE_NAME}'..."
    incus profile create "$PROFILE_NAME" </dev/null
  elif profile_matches_desired "$desired_profile_json"; then
    log "Incus profile '${PROFILE_NAME}' already matches desired configuration; skipping update."
    return 0
  else
    log "Updating Incus profile '${PROFILE_NAME}'..."
  fi

  incus_edit_with_acl_workaround "$desired_profile_json" incus profile edit "$PROFILE_NAME"
}

ensure_jump_top() {
  local ipt="$1"
  local parent="$2"
  shift 2
  # Remove any existing copy first so rule order at the top of parent is deterministic.
  while "$ipt" -C "$parent" "$@" >/dev/null 2>&1; do
    "$ipt" -D "$parent" "$@"
  done
  "$ipt" -I "$parent" 1 "$@"
}

apply_firewall_v4() {
  local ipt resolved_wan
  ipt="$(command -v iptables || true)"
  [[ -n "$ipt" ]] || die "'iptables' not found in PATH"

  resolved_wan="$(detect_wan_ifaces)"
  log "Applying idempotent IPv4 DOCKER-USER + LITCHI-INPUT coexistence rules (WAN_IFACES='${resolved_wan}')..."

  # Ensure Docker's DOCKER-USER chain exists even if Docker is not installed yet
  "$ipt" -L DOCKER-USER -n >/dev/null 2>&1 || "$ipt" -N DOCKER-USER

  # Dedicated FORWARD isolation chain for litchi-br0 (leaves all other
  # DOCKER-USER rules completely intact)
  "$ipt" -L LITCHI-ISOLATE -n >/dev/null 2>&1 || "$ipt" -N LITCHI-ISOLATE
  "$ipt" -F LITCHI-ISOLATE

  # 1. Allow return traffic from physical WAN interfaces back into litchi-br0
  local iface
  for iface in $resolved_wan; do
    "$ipt" -A LITCHI-ISOLATE -i "$iface" -o "$BRIDGE_NAME" -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  done
  # 2. Drop any other inbound forwarded traffic toward litchi-br0
  "$ipt" -A LITCHI-ISOLATE -o "$BRIDGE_NAME" -j DROP

  # 3. Explicitly drop egress from litchi-br0 to Docker bridges, Tailscale, loopback, and lateral bridge hops
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o docker0 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o br+ -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o tailscale0 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o lo -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o "$BRIDGE_NAME" -j DROP

  # 4. Defense-in-depth: drop RFC1918, Tailscale CGNAT, link-local, and loopback CIDRs
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 10.0.0.0/8 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 172.16.0.0/12 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 192.168.0.0/16 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 100.64.0.0/10 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 169.254.0.0/16 -j DROP
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -d 127.0.0.0/8 -j DROP

  # 5. Allow litchi-br0 egress ONLY out through physical WAN interfaces
  for iface in $resolved_wan; do
    "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -o "$iface" -j ACCEPT
  done

  # 6. Default deny anything else originating from litchi-br0
  "$ipt" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -j DROP

  # Hook LITCHI-ISOLATE at the top of DOCKER-USER (insert -o first, then -i so -i is #1)
  ensure_jump_top "$ipt" DOCKER-USER -o "$BRIDGE_NAME" -j LITCHI-ISOLATE
  ensure_jump_top "$ipt" DOCKER-USER -i "$BRIDGE_NAME" -j LITCHI-ISOLATE

  # On hosts without Docker, FORWARD does not jump to DOCKER-USER; hook FORWARD directly
  # so LITCHI-ISOLATE still enforces WAN-only egress and strict LAN/host isolation.
  if ! "$ipt" -C FORWARD -j DOCKER-USER >/dev/null 2>&1; then
    ensure_jump_top "$ipt" FORWARD -o "$BRIDGE_NAME" -j LITCHI-ISOLATE
    ensure_jump_top "$ipt" FORWARD -i "$BRIDGE_NAME" -j LITCHI-ISOLATE
  fi

  # Host INPUT defense-in-depth: prevent VMs on litchi-br0 from reaching ANY
  # local host port (e.g. :8000, :8090, SSH :22) on ANY host IP.
  # Only DHCP + bridge DNS are allowed.
  "$ipt" -L LITCHI-INPUT -n >/dev/null 2>&1 || "$ipt" -N LITCHI-INPUT
  "$ipt" -F LITCHI-INPUT
  "$ipt" -A LITCHI-INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  "$ipt" -A LITCHI-INPUT -i "$BRIDGE_NAME" -p udp --dport 67 -j ACCEPT
  "$ipt" -A LITCHI-INPUT -i "$BRIDGE_NAME" -d "${BRIDGE_IP}/32" -p udp --dport 53 -j ACCEPT
  "$ipt" -A LITCHI-INPUT -i "$BRIDGE_NAME" -d "${BRIDGE_IP}/32" -p tcp --dport 53 -j ACCEPT
  "$ipt" -A LITCHI-INPUT -i "$BRIDGE_NAME" -j REJECT --reject-with icmp-admin-prohibited

  ensure_jump_top "$ipt" INPUT -i "$BRIDGE_NAME" -j LITCHI-INPUT
}

apply_firewall_v6() {
  local ipt6
  ipt6="$(command -v ip6tables || true)"
  [[ -n "$ipt6" ]] || return 0

  log "Applying IPv6 default-drop rules for '${BRIDGE_NAME}' (IPv6 is disabled on bridge)..."
  "$ipt6" -L DOCKER-USER -n >/dev/null 2>&1 || "$ipt6" -N DOCKER-USER
  "$ipt6" -L LITCHI-ISOLATE -n >/dev/null 2>&1 || "$ipt6" -N LITCHI-ISOLATE
  "$ipt6" -F LITCHI-ISOLATE
  "$ipt6" -A LITCHI-ISOLATE -i "$BRIDGE_NAME" -j DROP
  "$ipt6" -A LITCHI-ISOLATE -o "$BRIDGE_NAME" -j DROP
  ensure_jump_top "$ipt6" DOCKER-USER -o "$BRIDGE_NAME" -j LITCHI-ISOLATE
  ensure_jump_top "$ipt6" DOCKER-USER -i "$BRIDGE_NAME" -j LITCHI-ISOLATE
  if ! "$ipt6" -C FORWARD -j DOCKER-USER >/dev/null 2>&1; then
    ensure_jump_top "$ipt6" FORWARD -o "$BRIDGE_NAME" -j LITCHI-ISOLATE
    ensure_jump_top "$ipt6" FORWARD -i "$BRIDGE_NAME" -j LITCHI-ISOLATE
  fi

  "$ipt6" -L LITCHI-INPUT -n >/dev/null 2>&1 || "$ipt6" -N LITCHI-INPUT
  "$ipt6" -F LITCHI-INPUT
  "$ipt6" -A LITCHI-INPUT -i "$BRIDGE_NAME" -j DROP
  ensure_jump_top "$ipt6" INPUT -i "$BRIDGE_NAME" -j LITCHI-INPUT
}

print_docker_user_integration_note() {
  if [[ -f /usr/local/sbin/docker-user-fw.sh || -f /etc/systemd/system/docker-user-fw.service ]]; then
    cat <<'EOF'

------------------------------------------------------------------------------
DOCKER-USER persistence with docker-user-fw.service
------------------------------------------------------------------------------
Because docker-user-fw.service flushes DOCKER-USER on boot, ensure a systemd
drop-in re-applies Open Litchi's isolation chain right afterward:

  /etc/systemd/system/docker-user-fw.service.d/10-litchi-incus.conf:
    [Service]
    ExecStartPost=/opt/open-litchi/scripts/setup-incus-network.sh --firewall-only

Then reload and verify:
  sudo systemctl daemon-reload
  sudo systemctl restart docker-user-fw.service
  sudo /opt/open-litchi/scripts/setup-incus-network.sh --verify-only
------------------------------------------------------------------------------
EOF
  fi
}

detect_verify_targets() {
  local first_wan
  first_wan="$(detect_wan_ifaces | awk '{print $1}')"

  if [[ -z "$LAN_GATEWAY_IP" ]] && command -v ip >/dev/null 2>&1; then
    LAN_GATEWAY_IP="$(ip -4 route show default 2>/dev/null | awk '/default/ {print $3; exit}' || true)"
  fi
  : "${LAN_GATEWAY_IP:=192.168.1.1}"

  if [[ -z "$LAN_HOST_IP" && -n "$first_wan" ]] && command -v ip >/dev/null 2>&1; then
    LAN_HOST_IP="$(ip -4 -o addr show dev "$first_wan" 2>/dev/null | awk '{split($4,a,"/"); print a[1]; exit}' || true)"
  fi
  : "${LAN_HOST_IP:=192.168.1.50}"

  if [[ -z "$TAILSCALE_HOST_IP" ]] && command -v ip >/dev/null 2>&1; then
    TAILSCALE_HOST_IP="$(ip -4 -o addr show dev tailscale0 2>/dev/null | awk '{split($4,a,"/"); print a[1]; exit}' || true)"
  fi
  : "${TAILSCALE_HOST_IP:=100.64.0.10}"
}

run_verification() {
  command -v incus >/dev/null 2>&1 || die "'incus' CLI not found in PATH"
  detect_verify_targets

  local bridge_prefix="${BRIDGE_IP%.*}."
  VERIFY_INST="litchi-net-verify-$(date +%Y%m%d%H%M%S)"
  cleanup_verify() {
    if [[ -n "${VERIFY_INST:-}" ]] && incus info "$VERIFY_INST" </dev/null >/dev/null 2>&1; then
      log "Cleaning up verification instance '${VERIFY_INST}'..."
      incus delete --force "$VERIFY_INST" </dev/null >/dev/null 2>&1 || true
    fi
  }
  trap cleanup_verify EXIT

  log "Launching temporary verification instance '${VERIFY_INST}' (${VERIFY_IMAGE}, profile=${PROFILE_NAME})..."
  incus launch "$VERIFY_IMAGE" "$VERIFY_INST" --profile "$PROFILE_NAME" </dev/null

  log "Waiting for DHCP IPv4 lease on ${BRIDGE_NAME}..."
  local ip_ready=0
  for _ in $(seq 1 30); do
    if incus exec "$VERIFY_INST" -- sh -c "ip -4 addr show dev eth0 | grep -q 'inet ${bridge_prefix}'" </dev/null >/dev/null 2>&1; then
      ip_ready=1
      break
    fi
    sleep 1
  done
  [[ "$ip_ready" -eq 1 ]] || die "Verification instance did not acquire an IPv4 lease in ${BRIDGE_CIDR}"

  local passed=0
  local failed=0

  expect_allow() {
    local desc="$1"
    shift
    if incus exec "$VERIFY_INST" -- "$@" </dev/null >/dev/null 2>&1; then
      printf '  [PASS] ALLOW: %s\n' "$desc"
      passed=$((passed + 1))
    else
      printf '  [FAIL] ALLOW: %s (expected success, got failure)\n' "$desc" >&2
      failed=$((failed + 1))
    fi
  }

  expect_block() {
    local desc="$1"
    shift
    if incus exec "$VERIFY_INST" -- "$@" </dev/null >/dev/null 2>&1; then
      printf '  [FAIL] BLOCK: %s (expected block, but connection SUCCEEDED!)\n' "$desc" >&2
      failed=$((failed + 1))
    else
      printf '  [PASS] BLOCK: %s\n' "$desc"
      passed=$((passed + 1))
    fi
  }

  log "Running isolation self-test assertions inside '${VERIFY_INST}'..."
  expect_allow "WAN ICMP ping 8.8.8.8" ping -c 2 -W 3 8.8.8.8
  expect_allow "Public DNS lookup (example.com)" nslookup example.com
  expect_block "Host LAN IP (${LAN_HOST_IP})" ping -c 1 -W 2 "$LAN_HOST_IP"
  expect_block "LAN gateway (${LAN_GATEWAY_IP})" ping -c 1 -W 2 "$LAN_GATEWAY_IP"
  expect_block "Host Tailscale IP (${TAILSCALE_HOST_IP})" ping -c 1 -W 2 "$TAILSCALE_HOST_IP"
  expect_block "Host service on LAN (${LAN_HOST_IP}:${HOST_TEST_PORT})" nc -z -w 2 "$LAN_HOST_IP" "$HOST_TEST_PORT"
  expect_block "Host service on Tailscale (${TAILSCALE_HOST_IP}:${HOST_TEST_PORT})" nc -z -w 2 "$TAILSCALE_HOST_IP" "$HOST_TEST_PORT"
  expect_block "Host service on bridge IP (${BRIDGE_IP}:${HOST_TEST_PORT})" nc -z -w 2 "$BRIDGE_IP" "$HOST_TEST_PORT"
  expect_block "Host Control Plane on bridge IP (${BRIDGE_IP}:8090)" nc -z -w 2 "$BRIDGE_IP" 8090
  expect_block "Host SSH on bridge IP (${BRIDGE_IP}:22)" nc -z -w 2 "$BRIDGE_IP" 22
  expect_block "Internal 10.0.0.1 gateway ICMP" ping -c 1 -W 2 10.0.0.1
  expect_block "Internal 10.0.0.1:${HOST_TEST_PORT}" nc -z -w 2 10.0.0.1 "$HOST_TEST_PORT"
  expect_block "Internal 10.0.1.1 gateway ICMP" ping -c 1 -W 2 10.0.1.1
  expect_block "Docker default 172.17 bridge (172.17.0.1:${HOST_TEST_PORT})" nc -z -w 2 172.17.0.1 "$HOST_TEST_PORT"
  expect_block "Link-local metadata (169.254.169.254:80)" nc -z -w 2 169.254.169.254 80

  log "Isolation self-test summary: ${passed} passed, ${failed} failed."
  if [[ "$failed" -gt 0 ]]; then
    die "Isolation self-test FAILED (${failed} checks failed). Do NOT run untrusted agents until fixed."
  fi
  log "Isolation self-test PASSED!"
}

main() {
  require_root

  if [[ "$VERIFY_ONLY" -eq 1 ]]; then
    run_verification
    return 0
  fi

  if [[ "$FIREWALL_ONLY" -eq 1 ]]; then
    apply_firewall_v4
    apply_firewall_v6
    return 0
  fi

  command -v incus >/dev/null 2>&1 || die "'incus' CLI not found in PATH"
  setup_storage_pool
  setup_bridge
  setup_acl
  setup_profile
  apply_firewall_v4
  apply_firewall_v6
  print_docker_user_integration_note

  if [[ "$RUN_VERIFY" -eq 1 ]]; then
    run_verification
  fi
}

main "$@"
