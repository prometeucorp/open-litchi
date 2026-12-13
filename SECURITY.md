# Security Policy

Open Litchi provisions isolated Linux virtual machines and optionally executes autonomous coding agents on self-hosted infrastructure. We take security vulnerabilities in the Control Plane (`litchi-server`), Node Daemon (`litchi-node`), VM Agent (`litchi-vm-agent`), CLI (`litchi`), sandbox containment rules, preview proxy, and release tooling seriously.

## Supported Versions

| Version | Supported |
| --- | --- |
| Latest stable release (`v0.x` / v2 architecture) | Yes |
| `main` / rolling `edge` pre-release | Best effort |
| Older releases | No |

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues, discussions, or pull requests.

Instead, report vulnerabilities privately through **GitHub Security Advisories**:

- https://github.com/prometeucorp/open-litchi/security/advisories/new

If you are unable to use GitHub Security Advisories, contact the maintainers privately via the organization profile at https://github.com/prometeucorp.

### What to Include

To help us reproduce and resolve the issue quickly, please include:

- Affected component(s) (`litchi-server`, `litchi-node`, `litchi-vm-agent`, `litchi`, `litchi-mcp`, `packages/web`, installer scripts, or Incus/iptables isolation scripts)
- Version or commit SHA (`litchi-server --version` / `litchi-node --version` / `litchi --version`)
- Step-by-step reproduction instructions or a minimal proof of concept
- Security impact assessment (e.g., VM escape, host/LAN egress bypass, SSH/TCP tunnel bypass, preview cookie/token leakage, credential exposure, unauthorized control-plane access)
- Any suggested remediation or mitigation

### Response Timeline

- **Acknowledgment:** Within 72 hours of submission.
- **Triage & Assessment:** Within 7 days, including severity confirmation and remediation plan.
- **Coordinated Disclosure:** We aim to publish a fix and advisory promptly and credit reporters (if desired) once a patched release is available.

---

## Security Model & Architecture (v2)

Open Litchi is designed for **self-hosted, single-operator** fleets (one operator managing personal or team homelabs, VPSs, and VMs). It is **not** designed as a multi-tenant SaaS for mutually untrusted tenants.

### 1. Sandbox VM Isolation & Network Containment

- **Hardware-Isolated VMs by Default:** Environments run in dedicated Incus KVM virtual machines (`type: vm`) rather than sharing host OS state, ports, or worktrees. System containers (`type: container`) are available only as an explicit fallback when KVM is unavailable.
- **Zero Host-Network Access from VMs:** `litchi-node` communicates with `litchi-vm-agent` inside each VM via the Incus exec bridge (`incus exec` + `yamux`), so sandbox VMs do not need network access to the host or Control Tower.
- **Strict Public-WAN-Only Egress:** `scripts/setup-incus-network.sh` provisions a dedicated IPv4-only bridge (`litchi-br0`, IPv6 disabled) enforced by both an Incus Network ACL (`litchi-egress-strict`) and host `iptables` chains (`LITCHI-ISOLATE` / `LITCHI-INPUT`, safely coexisting with `DOCKER-USER`). Egress to RFC1918 LANs (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), Tailscale CGNAT (`100.64.0.0/10`), Docker bridges, link-local metadata (`169.254.0.0/16`), and host ports is blocked.
- **Bounded Resources:** The Incus storage pool (`litchi-pool`) is size-capped, VMs enforce CPU/memory/root-disk limits, and `boot.autostart` is disabled to prevent boot storms on host restarts.

### 2. Zero-NAT Loopback OpenSSH & TCP Tunnel Hardening

- **Loopback-Only `sshd` (`127.0.0.1:22`):** `vm-image/build-base.sh` configures `openssh-server` strictly via `ListenAddress 127.0.0.1` (`Port 22`, `AddressFamily inet`, `PasswordAuthentication no`, `PermitRootLogin no`, `AllowUsers litchi`), masks Ubuntu's `ssh.socket`, disables cloud-init SSH overrides, and verifies live `ss` + `sshd -T` output before sealing the base image. Port 22 is **never** exposed on `litchi-br0` or LAN interfaces.
- **Ephemeral RAM-Only Host & Authorized Keys:**
  - `vm-image/systemd/ssh-10-litchi.conf` generates a fresh Ed25519 host key on every VM boot in RAM-only tmpfs (`/run/litchi-ssh/ssh_host_ed25519_key`), ensuring cloned Golden Snapshot VMs never share SSH host keys.
  - `litchi-vm-agent` parses every injected public key via `golang.org/x/crypto/ssh.ParseAuthorizedKey`, rejecting multi-line payloads, trailing data, and all `authorized_keys` options (`command=`, `environment=`, `permitopen=`), and writes `/run/litchi/authorized_keys` atomically (`0600`) in tmpfs.
  - The `litchi` CLI pins each environment's ephemeral host key for `<slug>.litchi.internal` in `~/.ssh/known_hosts` (advisory-locked and automatically pruned on `litchi env destroy`) with `StrictHostKeyChecking=yes`.
- **Bearer-Only, Anti-CSWSH `/ws/v1/environments/{id}/tcp` Endpoint:**
  - Accepts `Authorization: Bearer <token>` **only** — session cookies and `?token=` query parameters are rejected so cross-site WebSocket hijacking (CSWSH) from malicious web pages cannot open raw TCP/SSH tunnels into VMs.
  - Enforces strict same-origin checks when an `Origin` header is present (no `InsecureSkipVerify`).
- **Defense-in-Depth Loopback Port Denylists:**
  - Both Control Plane (`internal/hub`), Node (`internal/node`), and VM Agent (`internal/vmagent`) confine `StreamTCPDial` strictly to `127.0.0.1:<port>` and reject reserved internal ports:
    - `9101` — Layer 2 internal `litchi-mcp` loopback HTTP API
    - `9102` — Layer 2 ephemeral LLM Proxy loopback relay
    - `9222` — Chromium DevTools Protocol (CDP)
  - The Review App HTTP Preview Proxy additionally blocks `22` (SSH) and `5900` (VNC), rejecting all five ports (`22, 5900, 9101, 9102, 9222`) with `403 Forbidden`.

### 3. Review App Preview Proxy & Per-Origin Cookie Isolation

- **Private by Default (`public_previews: false`):** Preview subdomains and path proxies require operator authorization unless `public_previews: true` is explicitly opted in on an environment.
- **Per-Origin Single-Use Ticket Auth:**
  - Wildcard previews (`https://<slug>-<port>.<preview-domain>`) never receive the Control Tower's master `AuthToken` or cookies.
  - Instead, `/api/v1/previews/authorize` (and `POST /api/v1/environments/{id}/previews/{preview_id}/auth-url`) mints a single-use, 60-second HMAC-SHA256 ticket bound strictly to `(env_id, port)` and sets `Referrer-Policy: no-referrer` + `Cache-Control: no-store`.
  - Unauthenticated requests to `/api/v1/previews/authorize` cannot probe environment slug/ID existence; `next` redirect targets are validated to prevent open redirects.
  - Redeeming `/_litchi_auth?ticket=...` sets a host-only preview cookie (`__Host-litchi_preview` over HTTPS, `litchi_preview_session` over local HTTP) scoped exclusively to that single `<slug>-<port>.<preview-domain>` origin.
- **Credential Stripping Before Upstream Proxy:**
  - `servePreviewReverseProxy` parses incoming `Cookie` headers per RFC 6265 and strips all Litchi auth cookies (`litchi_token`, `__Host-litchi_preview`, `litchi_preview_session`) while preserving application cookies.
  - Whenever an incoming `Authorization: Bearer ...` header matches the Hub master `AuthToken`, it is stripped before forwarding to the VM (preserving distinct application-level `Authorization` headers).
- **Sibling Domain Recommendation:** Configure `LITCHI_PREVIEW_DOMAIN` on a **sibling** registrable domain (e.g. `litchi.example.com` + `*.litchi-preview.example.com`, not a subdomain under the Control Tower) so untrusted app JS running inside a preview cannot share site cookies or storage with the Control Tower.

### 4. RAM-Only Tmpfs Runtime Secrets & Clean Golden Snapshots

- **Zero Secrets in Base Images & Golden Snapshots:**
  - `vm-image/build-base.sh` scrubs CLI auth directories, SSH host/user keys, `~/.orca-remote`, shell history, and caches before sealing.
  - `vm.snapshot.build_steps` never stores transient `GitToken` on daemon state, strips secret env vars before `build.commands`, scrubs CLI auth directories, and fails snapshotting if any `.env*` secret file (templates `.env.example`/`.sample`/`.template` exempted), `/run/litchi` symlink, `~/.orca-remote`, `~/.ssh/authorized_keys`, `~/.git-credentials`, embedded `.git/config` credential, or runtime secret file in `/run/litchi/` is present.
- **Confined Runtime Files & Tmpfs Env Injection:**
  - `/run/litchi/env.sh` (`0600`, RAM-only tmpfs, sourced via OpenSSH `SetEnv BASH_ENV=/run/litchi/env.sh` and login profile) receives Vault/runtime env vars and **never** contains `LITCHI_INTERNAL_TOKEN` or `LITCHI_INTERNAL_URL`.
  - `runtime_files` and `ephemeral_runtime_files` (such as `litchi --sync-local-auth`) are strictly capped at 16 files / 64 KiB each, never written to SQLite/Vault/snapshots, written solely under `/run/litchi/runtime/` (`0600`/`0400`) with symlink-escape protection, and restricted to 5 allowlisted `/home/litchi/` symlink targets (`.claude/.credentials.json`, `.claude.json`, `.codex/auth.json`, `.config/opencode/auth.json`, `.config/gcloud/application_default_credentials.json`).
  - Blueprint `workspace.env_files` materialize as RAM-only symlinks under `/run/litchi/envfiles/` and refuse to overwrite existing regular files, non-Litchi symlinks, or git-tracked files.
- **Git Guardrails Across Every Repository:** `litchi-vm-agent` installs executable `.git/hooks/pre-push` hooks on every repository in single-repo and multi-repo workspaces, blocking direct pushes, deletions, and force-pushes to protected branches (`main`, `master`, default branch, and custom `protect_branches`).

### 5. Encrypted Vault, Per-Provider LLM Proxy & Lazy Display Isolation

- **AES-256-GCM Secret Vault:** Global/project secrets and notification credentials stored by `litchi-server` are encrypted at rest with AES-256-GCM (`internal/hub/vault.go`) using a 32-byte master key (`LITCHI_MASTER_KEY` or auto-generated `0600` at `<data-dir>/master.key`).
- **Per-Provider Selective LLM Proxy (`--enable-llm-proxy`):** Issues ephemeral per-environment/per-run proxy tokens tunneled over `StreamLLMProxy` (`127.0.0.1:9102` -> Node -> Control Plane) and enables routing independently per provider (`Anthropic`, `OpenAI`, `Gemini`) so personal subscription OAuth (e.g. Claude) coexists safely with proxied API keys without clobbering credentials or exposing real keys to VMs.
- **Lazy-Start Display Stack & Service Isolation:** `litchi-xvfb`, `litchi-vnc`, and `litchi-browser` are disabled at VM boot and start lazily via `/usr/local/bin/litchi-display-start` only when an autonomous browser run starts. Stopping an autonomous run (`vm.agent.stop`) terminates only the CLI adapter and never disrupts Layer 1 blueprint services.

### 6. Authentication, Per-Node Enrollment & Supply-Chain Integrity

- **Zero-NAT Outbound Tunnels & Per-Node Credentials:** `litchi-node` dials outbound WebSocket + `yamux` to `litchi-server`, enrolling via short-lived single-use join tokens (`POST /api/v1/nodes/enroll`) into unique per-node tokens (`litchi_node_*`) stored as SHA-256 hashes in SQLite with instant revocation.
- **Secret Redaction:** `internal/sanitize` redacts git tokens, runtime env values, and ephemeral runtime file contents from RPC errors, logs, and timeline events.
- **Webhook Integrity:** GitHub webhooks verify HMAC-SHA256 signatures (`LITCHI_GITHUB_WEBHOOK_SECRET`).
- **Release Checksums:** Every GitHub Release publishes SHA-256 `checksums.txt` for `litchi-server`, `litchi`, `litchi-node`, and `litchi-vm-bundle`, verified by `scripts/install.sh`, `scripts/install-node.sh`, and remote self-update.

---

## Operator Hardening Checklist

1. **Protect the Control Tower:** Bind `litchi-server` to `127.0.0.1:8090` behind Tailscale Serve or a TLS reverse proxy, or configure a strong random `LITCHI_AUTH_TOKEN` when binding to `0.0.0.0`.
2. **Use a Sibling Preview Domain:** Point `LITCHI_PREVIEW_DOMAIN` at a separate registrable domain (e.g. `litchi-preview.example.com`) with HTTPS enabled so `__Host-litchi_preview` cookies stay strictly isolated from the Control Tower.
3. **Verify Sandbox Isolation:** Run `sudo scripts/setup-incus-network.sh --verify-only` on every Linux KVM node before provisioning environments.
4. **Keep `public_previews` Disabled by Default:** Enable `public_previews` only on environments explicitly intended for unauthenticated sharing.
5. **Lock Down Secret Files:** Keep `<data-dir>/master.key`, `~/.open-litchi/server.env`, `~/.config/litchi/config.json`, and `/etc/litchi/node.env` restricted (`0600` or `0640`).
6. **Minimize Attack Surface When Not Using Autonomous Runs:** Run with `--autonomous=false` (`LITCHI_AUTONOMOUS=false`) or deploy `-tags coreonly` binaries so Layer 2 routes, `:9101` MCP HTTP API, and LLM Proxy are completely absent.
