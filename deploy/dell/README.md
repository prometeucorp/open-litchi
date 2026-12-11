# Deploying Open Litchi on the Dell OptiPlex 3070 Micro

Safe, isolated production runbook for running Open Litchi (`litchi-server` + `litchi-node` + KVM Incus sandboxes) on a Dell OptiPlex 3070 Micro (`vps.tailnet.ts.net`) co-hosted with Docker/Coolify and other self-hosted services — **zero public inbound ports** and **strict sandbox network containment**.

---

## 1. Host Resource Budget & Safety Guardrails

Target host profile:
- **CPU:** Intel i5-8400T (6c/6t, hardware KVM supported)
- **RAM:** 20 GB (`18 GiB` usable, ~10 GiB free)
- **Storage:** 231 GB SSD (~115–120 GB free)
- **Power:** No UPS; `unattended-upgrades` auto-reboots at `04:00`
- **Network:** LAN `192.168.1.50` (`enp1s0`/`wlo1`), Tailscale `100.64.0.10` (`tailscale0`), Docker/Coolify (`docker0`/`br+`, `:8000`)

Guardrails enforced by these scripts and units:
- **Bounded Incus storage pool:** `litchi-pool` is capped at **`50GiB`** (Btrfs/ZFS loopback file) so agent workloads can never fill the 231 GB host SSD.
- **No boot storm after power loss:** `litchi-isolated` sets `boot.autostart: "false"` so ephemeral VMs never compete with co-hosted production services after a `04:00` reboot or power blip.
- **Per-VM resource caps:** Default `limits.cpu=2`, `limits.memory=4GiB`, `root.size=25GiB` (override per-project in `litchi.yaml`; stay within 1–2 concurrent 4 GiB VMs until legacy services are retired).
- **Zero-secret VM images:** `vm-image/build-base.sh` never bakes Anthropic API keys, Claude OAuth files, or SSH keys. Auth is injected strictly at runtime by `litchi-node` over the VM bridge.
- **Strict network containment:** VMs on `litchi-br0` (`10.210.0.1/24`, IPv6 disabled) have **public WAN egress only**. RFC1918 (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), Tailscale (`100.64.0.0/10`), link-local (`169.254.0.0/16`), Docker bridges (`docker0`, `br+`), and host services (`:8000`, `:8090`, `:22`) are blocked in **both** Incus Network ACL (`litchi-egress-strict`) and host iptables (`LITCHI-ISOLATE` + `LITCHI-INPUT`).

---

## 2. Host Prerequisites (Run on Dell)

1. Verify KVM virtualization is enabled:
   ```bash
   ls -la /dev/kvm
   ```
2. Install Incus and KVM virtualization packages (`btrfs-progs` is already installed on Dell Ubuntu 26.04.1 LTS; standard Ubuntu repos provide `incus 6.0.5` LTS):
   ```bash
   sudo apt-get update
   sudo apt-get install -y incus incus-client qemu-system-x86 ovmf swtpm btrfs-progs
   sudo systemctl enable --now incus.socket incus.service
   ```
3. Initialize Incus minimally (do **not** let `incus admin init` create an unbounded storage pool or default bridge; `setup-incus-network.sh` creates `litchi-pool`, `litchi-br0`, `litchi-egress-strict`, and `litchi-isolated` cleanly):
   ```bash
   incus info | head -n 20
   ```
4. Create the unprivileged `litchi` service user (no `sudo`, no `docker` group; only `incus-admin` for `litchi-node`):
   ```bash
   sudo useradd --system --home-dir /var/lib/litchi --shell /usr/sbin/nologin litchi
   sudo usermod -aG incus-admin litchi
   sudo install -d -m 0750 -o root -g litchi /etc/litchi
   sudo install -d -m 0700 -o litchi -g litchi /var/lib/litchi
   ```

---

## 3. Build & Copy Linux Binaries (From Mac)

From `~/dev/open-litchi` on your workstation, cross-compile static `linux/amd64` binaries (this also builds the embedded Web UI and `packages/litchi-mcp`):

```bash
make build-linux
```

This produces:
- `dist/linux-amd64/litchi-server`
- `dist/linux-amd64/litchi-node`
- `dist/linux-amd64/litchi-vm-agent`
- `packages/litchi-mcp/dist/index.js`

Sync the release bundle to `/opt/open-litchi` on the Dell:

```bash
rsync -avz --delete \
  dist/linux-amd64/ \
  vps:/tmp/open-litchi-bin/

rsync -avz --delete --exclude='node_modules' --exclude='.git' \
  vm-image deploy packages/litchi-mcp \
  vps:/tmp/open-litchi-bundle/
```

On the Dell, install binaries and operational scripts:

```bash
sudo install -m 0755 /tmp/open-litchi-bin/litchi-server /usr/local/bin/litchi-server
sudo install -m 0755 /tmp/open-litchi-bin/litchi-node /usr/local/bin/litchi-node
sudo install -m 0755 /tmp/open-litchi-bin/litchi-vm-agent /usr/local/bin/litchi-vm-agent

sudo mkdir -p /opt/open-litchi
sudo rsync -a /tmp/open-litchi-bundle/ /opt/open-litchi/
sudo install -m 0755 /opt/open-litchi/deploy/dell/setup-incus-network.sh /usr/local/sbin/litchi-incus-network.sh
```

---

## 4. Storage, Isolated Network & `DOCKER-USER` Coexistence

1. Provision `litchi-pool` (`50GiB` btrfs), `litchi-br0` (`10.210.0.1/24`), `litchi-egress-strict`, `litchi-isolated`, and host iptables chains:
   ```bash
   sudo /usr/local/sbin/litchi-incus-network.sh
   ```
2. **Persist across `docker-user-fw.service` reboots (zero edits to `/usr/local/sbin/docker-user-fw.sh`):**
   If your host runs a firewall service such as `docker-user-fw.service` (`/usr/local/sbin/docker-user-fw.sh`) that flushes `DOCKER-USER` on boot, install a clean systemd drop-in so `LITCHI-ISOLATE` + `LITCHI-INPUT` are re-applied right after it:
   ```bash
   sudo mkdir -p /etc/systemd/system/docker-user-fw.service.d
   sudo tee /etc/systemd/system/docker-user-fw.service.d/10-litchi-incus.conf >/dev/null <<'EOF'
   [Service]
   ExecStartPost=/usr/local/sbin/litchi-incus-network.sh --firewall-only
   EOF
   sudo systemctl daemon-reload
   ```
   Verify that restarting `docker-user-fw.service` preserves both Coolify/Docker rules **and** `LITCHI-ISOLATE`:
   ```bash
   sudo systemctl restart docker-user-fw.service
   sudo iptables -L DOCKER-USER -n -v
   sudo iptables -L LITCHI-ISOLATE -n -v
   sudo iptables -L LITCHI-INPUT -n -v
   ```
3. **Run the automated isolation self-test (REQUIRED before running any agent):**
   ```bash
   sudo /usr/local/sbin/litchi-incus-network.sh --verify-only
   ```
   Expected result:
   - `[PASS] ALLOW`: `ping 8.8.8.8` and `nslookup example.com` succeed.
   - `[PASS] BLOCK`: `192.168.1.50`, `192.168.1.1`, `100.64.0.10`, host Docker/Coolify `:8000`, `10.210.0.1:8090`, `10.210.0.1:22`, host Docker bridges `10.0.0.1`/`10.0.1.1`, `172.17.0.1:8000`, and `169.254.169.254:80` all fail.

---

## 5. Build the Open Litchi Base Images

Build the default KVM VM base image (`litchi-base-vm`) using the isolated profile so even the temporary builder has zero LAN/Tailscale reachability:

```bash
sudo /opt/open-litchi/vm-image/build-base.sh \
  --mode vm \
  --alias litchi-base-vm \
  --vm-agent-bin /usr/local/bin/litchi-vm-agent \
  --mcp-dir /opt/open-litchi/litchi-mcp \
  --profile litchi-isolated \
  --storage litchi-pool
```

Optional: also build the system-container fallback image (`litchi-base-container`) for lighter workloads:

```bash
sudo /opt/open-litchi/vm-image/build-base.sh \
  --mode container \
  --alias litchi-base-container \
  --vm-agent-bin /usr/local/bin/litchi-vm-agent \
  --mcp-dir /opt/open-litchi/litchi-mcp \
  --profile litchi-isolated \
  --storage litchi-pool
```

Confirm published images:

```bash
incus image list litchi-base
```

---

## 6. Configure Secrets & Enable Systemd Services

1. Generate strong shared secrets and write root-only `0600` environment files:
   ```bash
   NODE_TOKEN="$(openssl rand -hex 32)"
   AUTH_TOKEN="$(openssl rand -hex 24)"

   sudo tee /etc/litchi/server.env >/dev/null <<EOF
   LITCHI_NODE_TOKEN=${NODE_TOKEN}
   # Optional: protect the Web UI/API in addition to Tailscale tailnet ACLs
   LITCHI_AUTH_TOKEN=${AUTH_TOKEN}
   EOF
   sudo chown root:root /etc/litchi/server.env
   sudo chmod 0600 /etc/litchi/server.env

   sudo tee /etc/litchi/node.env >/dev/null <<EOF
   LITCHI_NODE_TOKEN=${NODE_TOKEN}
   # Choose ONE runtime Claude auth mode (injected per-VM at startup, never baked):
   # Option A — Anthropic API key (recommended for clean cost isolation):
   LITCHI_CLAUDE_AUTH_MODE=api_key
   ANTHROPIC_API_KEY=sk-ant-REPLACE_ME
   #
   # Option B — OAuth credentials copied into a dedicated litchi-readable dir:
   # LITCHI_CLAUDE_AUTH_MODE=oauth_copy
   # LITCHI_CLAUDE_HOME=/etc/litchi/claude-oauth
   EOF
   sudo chown root:root /etc/litchi/node.env
   sudo chmod 0600 /etc/litchi/node.env
   ```
   > **Note on `oauth_copy`:** Instead of opening `/home/operator` to the `litchi` user, copy only `.claude/.credentials.json` (and `.claude.json` if needed) into `/etc/litchi/claude-oauth/.claude/` owned by `litchi:litchi` mode `0700`/`0600`.

2. Install and enable the systemd units:
   ```bash
   sudo install -m 0644 /opt/open-litchi/deploy/dell/systemd/litchi-server.service /etc/systemd/system/
   sudo install -m 0644 /opt/open-litchi/deploy/dell/systemd/litchi-node.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now litchi-server.service litchi-node.service
   ```

3. Verify both services and node registration:
   ```bash
   sudo systemctl status litchi-server.service litchi-node.service --no-pager
   curl -fsS http://127.0.0.1:8090/api/v1/health
   # Expected: {"ok":true}
   ```

---

## 7. Expose Control Tower via Tailscale Serve (Zero Public Inbound)

Following the loopback + Tailscale Serve convention (`127.0.0.1:<port>` + `tailscale serve`):

```bash
sudo tailscale serve --bg --https=8448 http://127.0.0.1:8090
tailscale serve status
```

From your workstation on the tailnet, open:

```text
https://vps.tailnet.ts.net:8448
```

Verify in the Control Tower UI:
- `/nodes` shows **`dell-optiplex`** (`online`, driver `incus`, tags `homelab, dell, kvm`).
- Create a smoke-test session using [`examples/smoke-app`](../../examples/smoke-app/README.md) and confirm Timeline streaming, Live Browser (`noVNC`), Browser Takeover, Terminal (`xterm.js`), and HTTP Preview all work end-to-end.

> **Housekeeping:** Record `litchi-server.service`, `litchi-node.service`, `tailscale serve :8448`, and `/var/lib/litchi` backups in your host operations runbook once deployed.

---

## 8. Operations & Troubleshooting

```bash
# Live logs
sudo journalctl -u litchi-server.service -f
sudo journalctl -u litchi-node.service -f

# Inspect active sandbox VMs and bounded pool usage
incus list
incus storage info litchi-pool

# Re-run isolation audit anytime
sudo /usr/local/sbin/litchi-incus-network.sh --verify-only

# Quick SQLite backup of Control Plane state
sqlite3 /var/lib/litchi/litchi.db ".backup '/var/backups/litchi-$(date +%Y%m%dT%H%M%SZ).db'"
```

---

## 9. Migrating Off Legacy Host-Level Agent Daemons

Once Open Litchi is validated end-to-end (including your target production repository benchmark from `docs/SPEC.md` Section 13), you can decommission any legacy host-level agent services to reclaim RAM/CPU and eliminate direct host-level `operator` (`sudo NOPASSWD`) agent execution:

1. **Take a final verified backup** of host state before stopping legacy services.
2. **Stop legacy agent containers and host services** (avoid `docker compose down -v` until archives are verified):
   ```bash
   # Example: stop legacy agent compose stacks and host daemons
   sudo docker compose -f /opt/<legacy-agent>/compose.yaml stop
   sudo systemctl disable --now <legacy-agent>.service
   ```
3. **Remove legacy Tailscale Serve listeners** that are no longer needed:
   ```bash
   sudo tailscale serve --https=<legacy-port> off
   tailscale serve status
   ```
4. **Verify co-hosted production services remain healthy** (Docker/Coolify, reverse proxies, tunnels, and CI runners) after decommissioning.
5. **Update your host operations inventory** to mark legacy host-level agents as retired and Open Litchi (`:8448`) as the active autonomous agent platform.
