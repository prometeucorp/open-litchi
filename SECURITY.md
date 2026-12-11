# Security Policy

Open Litchi executes autonomous coding agents inside isolated virtual machines on self-hosted infrastructure. We take security vulnerabilities in the Control Plane, Node Daemon, VM Agent, sandbox containment rules, and release tooling seriously.

## Supported Versions

| Version | Supported |
| --- | --- |
| Latest stable release (`v0.x`) | Yes |
| `main` / rolling `edge` pre-release | Best effort |
| Older releases | No |

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues, discussions, or pull requests.

Instead, report vulnerabilities privately through **GitHub Security Advisories**:

- https://github.com/prometeucorp/open-litchi/security/advisories/new

If you are unable to use GitHub Security Advisories, contact the maintainers privately via the organization profile at https://github.com/prometeucorp.

### What to Include

To help us reproduce and resolve the issue quickly, please include:

- Affected component(s) (`litchi-server`, `litchi-node`, `litchi-vm-agent`, `litchi-mcp`, `packages/web`, installer scripts, or Incus/iptables isolation scripts)
- Version or commit SHA (`litchi-server --version` / `litchi-node --version`)
- Step-by-step reproduction instructions or a minimal proof of concept
- Security impact assessment (e.g., VM escape, host/LAN egress bypass, credential exposure, unauthorized control-plane access)
- Any suggested remediation or mitigation

### Response Timeline

- **Acknowledgment:** Within 72 hours of submission.
- **Triage & Assessment:** Within 7 days, including severity confirmation and remediation plan.
- **Coordinated Disclosure:** We aim to publish a fix and advisory promptly and credit reporters (if desired) once a patched release is available.

---

## Security Model & Architecture

Open Litchi is designed for **self-hosted, single-operator** fleets (one operator managing personal or team homelabs, VPSs, and VMs). It is **not** designed as a multi-tenant SaaS for mutually untrusted tenants.

### 1. Sandbox VM Isolation & Network Containment

- **Hardware-Isolated VMs by Default:** Tasks run in dedicated Incus KVM virtual machines (`--mode vm`) rather than sharing host OS state, ports, or worktrees. System containers (`--mode container`) are available only as an explicit fallback when KVM is unavailable.
- **Zero Host-Network Access from VMs:** `litchi-node` communicates with `litchi-vm-agent` inside each VM via the Incus exec bridge (`incus exec` + `yamux`), so sandbox VMs do not need network access to the host or Control Tower.
- **Strict Public-WAN-Only Egress:** `scripts/setup-incus-network.sh` provisions a dedicated IPv4-only bridge (`litchi-br0`, IPv6 disabled) enforced by both an Incus Network ACL (`litchi-egress-strict`) and host `iptables` chains (`LITCHI-ISOLATE` / `LITCHI-INPUT`, safely coexisting with `DOCKER-USER`). Egress to RFC1918 LANs (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), Tailscale CGNAT (`100.64.0.0/10`), Docker bridges, link-local metadata (`169.254.0.0/16`), and host ports is blocked.
- **Bounded Resources:** The Incus storage pool (`litchi-pool`) is size-capped, VMs enforce CPU/memory/root-disk limits, and `boot.autostart` is disabled to prevent boot storms on host restarts.

### 2. Zero Secrets in Base Images & Golden Snapshots

- `vm-image/build-base.sh` never bakes API keys, OAuth tokens, SSH keys, browser profiles, or `.env` files into base images. Before sealing an image, it scrubs CLI auth directories, shell history, SSH keys, and caches, and refuses to publish if forbidden credential paths exist.
- Project Golden Snapshots exclude runtime credentials; secrets are injected strictly at session start.

### 3. Encrypted Vault & Optional LLM API Proxy

- **AES-256-GCM Secret Vault:** Global/project secrets and notification channel credentials stored by `litchi-server` are encrypted at rest with AES-256-GCM (`internal/controlplane/vault.go`) using a 32-byte master key supplied via `LITCHI_MASTER_KEY` or auto-generated with mode `0600` at `<data-dir>/master.key`.
- **LLM API Proxy (`--enable-llm-proxy`):** When enabled, `litchi-server` issues ephemeral per-session tokens to sandbox VMs and injects real Anthropic/OpenAI credentials only at the Control Plane boundary while enforcing per-session `budget_usd` limits.

### 4. Authentication, Per-Node Enrollment & Zero-NAT Tunnels

- **Zero-NAT Outbound Tunnels:** `litchi-node` initiates outbound WebSocket + `yamux` connections to `litchi-server`, eliminating inbound firewall ports on homelabs and VPSs.
- **Per-Node Credentials & Revocation:** Nodes enroll via short-lived, single-use join tokens (`POST /api/v1/nodes/enroll`) and receive unique per-node tokens (`litchi_node_*`) stored as SHA-256 hashes in SQLite. Individual nodes can be revoked and disconnected immediately from the Control Tower UI or API.
- **Operator Auth:** Set `LITCHI_AUTH_TOKEN` (`--auth-token`) whenever `litchi-server` listens on a non-loopback address (e.g. `0.0.0.0:8090`) or is exposed via a reverse proxy / Tailscale Serve.
- **Secret Redaction:** Installers and the SSH Provisioner avoid printing raw join tokens, node tokens, or sudo passwords in logs.
- **Webhook Integrity:** GitHub webhooks are verified using HMAC-SHA256 (`LITCHI_GITHUB_WEBHOOK_SECRET`).

### 5. Supply-Chain Integrity

- Every GitHub Release publishes `checksums.txt` (SHA-256) for all binaries and VM bundles, and `litchi-base-vm-linux-<arch>.sha256` for prebuilt base VM images.
- Official installers (`scripts/install.sh`, `scripts/install-node.sh`) and `litchi-node` self-update verify SHA-256 checksums before installation.

---

## Operator Hardening Checklist

1. **Protect the Control Tower:** Bind `litchi-server` to `127.0.0.1:8090` behind Tailscale Serve or a TLS reverse proxy, or configure a strong random `LITCHI_AUTH_TOKEN` when binding to `0.0.0.0`.
2. **Verify Sandbox Isolation:** Run `sudo scripts/setup-incus-network.sh --verify-only` on every Linux KVM node before launching autonomous sessions.
3. **Prefer KVM VMs:** Use `--mode vm` (hardware KVM) over `--mode container` whenever running untrusted code or Docker-in-sandbox stacks.
4. **Lock Down Secret Files:** Keep `<data-dir>/master.key`, `server.env`, and `/etc/litchi/node.env` restricted (`0600` or `0640`).
5. **Enable the LLM Proxy:** Turn on `--enable-llm-proxy` to keep real Anthropic/OpenAI API keys out of sandbox VMs and enforce spend caps.
