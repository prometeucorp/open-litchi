# Open Litchi

> Self-hosted, open-source **Environment Hub** for isolated Linux dev VMs — built for **Zero-NAT SSH**, remote editors/IDEs, multi-repo `litchi.yaml` v2 workspaces, and Heroku-style Review App previews, with an optional **Autonomous Agent Runner** built in.

Instead of sharing host OS state, ports, databases, and credentials across local checkouts or git worktrees, Open Litchi v2 provisions dedicated **Incus KVM virtual machines** (with cloud-ready sandbox drivers) from pre-warmed **Golden Snapshots**, tunnels SSH and remote editors over zero-NAT outbound connections, exposes running services via **wildcard Review App URLs**, and optionally orchestrates autonomous coding runs (**Claude Code**, **Codex**, **OpenCode**, **Antigravity**) with Playwright browser takeover.

---

## Two-Layer Modular Architecture

Open Litchi v2 enforces a strict compile-time and runtime boundary between its two layers:

| Layer | Purpose | Modes |
|---|---|---|
| **Layer 1 — Environment Hub Core** (`internal/hub`, `internal/node`, `internal/vmagent`, `cmd/litchi`) | Prompt-less isolated Linux VMs, multi-repo `litchi.yaml` v2 workspaces, Golden Snapshots, hibernation/resume, exclusive/shared leases, encrypted Vault secrets, loopback-only zero-NAT SSH tunnel, `litchi` CLI, and wildcard Review App preview proxy | Always included; run pure Hub via `--autonomous=false` (`LITCHI_AUTONOMOUS=false`) or compile without L2 using `-tags coreonly` |
| **Layer 2 — Autonomous Agent Runner** (`internal/autonomous/*`) | Coding CLI adapters (Claude Code, Codex, OpenCode, Antigravity), lazy-start Xvfb/VNC/Chromium Playwright browser + Human Takeover, per-provider selective LLM Proxy with spend caps, GitHub webhooks, and scheduled automations | Enabled by default (`--autonomous=true`); attaches cleanly via IoC hooks and hides completely in the Web UI when disabled |

See [`docs/V2_ARCHITECTURE.md`](docs/V2_ARCHITECTURE.md) for full module boundaries and extension hooks.

---

## Quickstart & Installation

### 1. Install Control Tower & `litchi` CLI (macOS / Linux)

#### Option A — One-line installer (recommended)

Installs SHA-256-verified `litchi-server` (with embedded Web UI) and the thin `litchi` CLI, and initializes `~/.open-litchi/server.env` (`0600`) with an auto-generated operator auth token so remote homelabs can connect safely over Tailscale or LAN.

On **macOS** (installs, starts the background `LaunchAgent`, and opens the Control Tower already logged in):

```bash
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --launch-agent
```

On **Linux / macOS** without a LaunchAgent:

```bash
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh
litchi-server --open
```

On a **developer laptop** connecting to an existing remote Control Tower (installs only the thin `litchi` CLI for Zero-NAT SSH):

```bash
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --cli-only
```

Need a one-click login link for another browser or phone anytime later?

```bash
litchi-server --login-url
# Or open directly on macOS:
open "$(litchi-server --login-url)"
```

Useful installer flags:
- `--version <vX.Y.Z|latest|edge>` — pin a specific release tag or rolling `edge` build
- `--cli-only` — install only the thin `litchi` CLI (skip server, `server.env`, and LaunchAgent)
- `--local-only` — bind to `127.0.0.1:8090` without an operator auth token
- `--with-node` — also install the `litchi-node` binary
- `--install-dir <dir>` — override install directory (defaults to `/usr/local/bin` if writable, else `~/.local/bin`)
- `--no-open` — do not auto-open the Control Tower URL in your browser

#### Option B — Homebrew (macOS / Linux)

Installs both `litchi-server` and `litchi`:

```bash
brew install prometeucorp/tap/open-litchi
brew services start open-litchi
```

#### Option C — Native macOS Desktop App (`Open Litchi.app` + Menu Bar)

Builds and installs a self-contained macOS `.app` (`AppKit` + `WKWebView`, bundled `litchi-server` & `litchi` CLI, automatic token login, Menu Bar background daemon supervision so Zero-NAT SSH and remote nodes stay online even when the window is closed, and a built-in 1-click Auto-Updater against GitHub Releases verified via SHA-256 + Apple Developer ID Team `6MQT6A482B`), plus a drag-and-drop `.dmg` installer:

```bash
make install-macos   # Builds Open Litchi.app + .dmg, installs into /Applications, and opens it
# Or build artifacts only into dist/macos/:
make macos-dmg
```

> **Pure Environment Hub Mode:** Start `litchi-server --autonomous=false` (or set `LITCHI_AUTONOMOUS=false` in `~/.open-litchi/server.env`) to disable Layer 2 autonomous runs, LLM Proxy, and automations at runtime.

---

### 2. Add Your Homelab / VPS Node from the UI

Open the Control Tower, go to **Nodes → + Add Node**, and pick either onboarding mode:

1. **1-Click SSH Provisioner (Direct from the UI):**
   - Pick a host/alias (auto-suggested from `~/.ssh/config`), optional SSH key / sudo password, and bounded Incus pool size (default `50GiB`).
   - Stream live setup progress (`Preflight → Incus & Network → Binaries → Enrollment → Base VM Image → Online`).
2. **Zero-NAT Join Command (`curl | bash`):**
   - Mint a 15-minute single-use join token and paste the one-liner on any Ubuntu/Debian Linux machine behind NAT (**zero inbound ports required**):
     ```bash
     curl -fsSL http://<your-control-tower>:8090/install/node.sh | sudo bash -s -- \
       --server http://<your-control-tower>:8090 \
       --join-token <single-use-token>
     ```

The node installer (`scripts/install-node.sh`) configures Incus + KVM, a size-capped `litchi-pool`, the isolated WAN-only bridge (`litchi-br0` + `litchi-egress-strict` ACL + `DOCKER-USER` coexistence firewall rules), SHA-256-verified binaries, per-node credentials in `/etc/litchi/node.env` (`0640`), `litchi-node.service`, and the `litchi-base-vm` image.

---

### 3. Provision & Connect via Zero-NAT SSH (`litchi` CLI)

Open Litchi v2 exposes clean, client-agnostic CLI and JSON primitives (`litchi env create --json`, `litchi ssh`, `litchi ssh-proxy`, `litchi env urls`) so any terminal, Remote-SSH IDE (VS Code, Cursor, Zed), or external script can manage isolated dev VMs with zero inbound firewall ports:

```bash
# 1. Authenticate the thin CLI against your Control Tower
litchi login --server https://litchi.example.com --token-stdin

# 2. Provision (or idempotently re-attach via --external-id) a VM from a Golden Snapshot
litchi env create --project my-project --json

# Optional: forward local Claude/Codex/OpenCode OAuth into VM RAM (tmpfs only)
# litchi env create --project my-project --sync-local-auth

# 3. Open interactive SSH or inspect live Review App URLs
litchi ssh <env-slug-or-id>
litchi env urls <env-slug-or-id> --auth
```

Full walkthrough, multi-repo `litchi.yaml` v2 reference, and wildcard Review App domain setup (Caddy, Cloudflare Tunnel, Tailscale, `nip.io`):
- [`docs/CONNECT_AND_PREVIEWS.md`](docs/CONNECT_AND_PREVIEWS.md)
- [`examples/multi-repo/`](examples/multi-repo/)

---

### 4. Local Development (`make dev-mock`)

Prerequisites: **Go 1.24+** and **Node.js 20+ / 24+**.

```bash
# 1. Install frontend and MCP dependencies (first run)
(cd packages/web && npm install)
(cd packages/litchi-mcp && npm install)

# 2. Build embedded Web UI, all v2 binaries (including `bin/litchi`), and start server + mock node
make dev-mock
```

Open the Control Tower UI at `http://127.0.0.1:8090` (or run `./bin/litchi login --server http://127.0.0.1:8090`).

#### Common Make Targets

| Command | Description |
|---|---|
| `make dev-mock` | Build embedded UI + binaries and run v2 `litchi-server` + mock `litchi-node` on `127.0.0.1:8090` |
| `make web` | Typecheck Hub boundary (`tsconfig.hub.json`), build `packages/web`, verify chunk boundaries, and embed into `internal/hub/webui/dist/` |
| `make mcp` | Build the TypeScript Playwright MCP server (`packages/litchi-mcp`) |
| `make build` | Compile native binaries (`litchi-server`, `litchi-node`, `litchi-vm-agent`, `litchi`) into `bin/` |
| `make build-coreonly` | Compile pure Layer 1 binaries (`-tags coreonly`, zero `internal/autonomous` code linked) into `bin/coreonly/` |
| `make build-linux` | Cross-compile static `linux/amd64` binaries into `dist/linux-amd64/` |
| `make build-release` | Build multi-platform release archives (`litchi-server`, `litchi`, `litchi-node`), `litchi-vm-bundle`, `checksums.txt`, and `open-litchi.rb` |
| `make macos-app` | Build native macOS `Open Litchi.app` bundle (signed with Developer ID `6MQT6A482B` + Hardened Runtime when in Keychain) into `dist/macos/` |
| `make macos-dmg` | Build and sign `Open Litchi.app` + compressed `.dmg` installer into `dist/macos/` |
| `make macos-notarize` | Build, sign, submit `.dmg` to Apple Notary Service, and staple the ticket (`APPLE_ID` + `APPLE_PASSWORD` or `APPLE_NOTARY_PROFILE`) |
| `make install-macos` | Build `Open Litchi.app` + `.dmg`, install into `/Applications/Open Litchi.app`, sync CLI/LaunchAgent if present, and launch the app |
| `make test` | Run Go race tests (`./...`, including `internal/arch_test.go`), verify `-tags coreonly` builds, `litchi-mcp` tests, and `packages/web` full + Hub typechecks & boundary checks |

---

## Architecture

```text
SSH / Remote IDE / Laptop (`litchi` CLI)            Browser / Mobile (Control Tower UI)
   │  SSH ProxyCommand -> WSS /ws/v1/environments/{id}/tcp?port=22        │  HTTPS / WSS (REST, Events,
   │  Review App URLs  -> https://<slug>-<port>.<preview-domain>          │  PTY, Previews, optional L2 noVNC)
   └───────────────────────────────┬──────────────────────────────────────┘
                                   ▼
litchi-server  (Layer 1 `internal/hub` + optional Layer 2 `internal/autonomous/server` + SQLite + React UI)
                                   ▲  Outbound WS + yamux multiplexed tunnel (zero inbound NAT ports)
                                   │
litchi-node    (Layer 1 `internal/node` + `internal/sandbox/{incus,mock}` + optional `internal/autonomous/nodeplugin`)
                                   │  incus exec bridge + yamux (no host-network access required from VM)
                                   ▼
Incus Sandbox VM (isolated WAN-only `litchi-br0` ACL, bounded storage & CPU/RAM caps)
   ├── litchi-vm-agent  (L1: RPC, PTY, 127.0.0.1 TCP dialer w/ denylist, multi-repo git, tmpfs env/SSH, services)
   ├── openssh-server   (bound strictly to 127.0.0.1:22; tmpfs host key & authorized_keys; BASH_ENV=/run/litchi/env.sh)
   ├── Project Stack    (/workspace/<repo>, Docker Compose, health-gated preview services)
   └── [Optional L2 `vmrunner`]: :9101 litchi-mcp API, :9102 LLM Proxy relay, CLI adapters, lazy-start Xvfb/VNC/Chromium
```

Key v2 design principles:
- **Zero-NAT SSH & Preview Tunneling:** Both SSH (`127.0.0.1:22`) and Review App HTTP/WebSocket traffic flow over the existing outbound `litchi-node` WebSocket + `yamux` tunnel — zero inbound firewall rules on homelabs or VMs.
- **Multi-Repo `litchi.yaml` v2 & Golden Snapshots:** Clone multiple interconnected repositories under `/workspace/<name>` with deterministic `blueprint_hash` snapshot invalidation and zero secrets baked into disk images.
- **Lazy-Start Display Stack:** Xvfb, Openbox, x11vnc, and Chromium stay disabled at VM boot (saving ~350 MiB RAM for interactive SSH environments) and start on demand only when an autonomous browser run launches.

---

## Repository Layout

| Path | Description |
|---|---|
| `cmd/litchi`, `internal/cli` | Thin user-facing CLI (`login`, `env create/suspend/resume/destroy/ssh-proxy/urls/list`, `ssh`) |
| `cmd/litchi-server`, `internal/hub` | Layer 1 Control Plane Hub, wildcard/path Review App preview proxy + per-origin ticket auth, NodeHub, scheduler, AES-256-GCM Vault, SSH provisioner, embedded Web UI (`internal/hub/webui`) |
| `cmd/litchi-node`, `internal/node`, `internal/sandbox` | Layer 1 Node daemon, cloud-ready `Driver`/`Snapshotter`/`ImageManager` abstractions (`incus`, `mock`), enrollment & self-update |
| `cmd/litchi-vm-agent`, `internal/vmagent` | Layer 1 In-VM daemon/bridge, multi-repo git & guardrails, RAM-only tmpfs env/SSH/runtime files, health-gated services, PTY & loopback TCP dialer |
| `internal/autonomous/` | Optional Layer 2 Autonomous Agent Runner (`protocol`, `blueprint`, `store`, `server`, `nodeplugin`, `vmrunner` + CLI adapters & lazy browser) |
| `internal/blueprint`, `internal/protocol`, `internal/store`, `internal/sanitize`, `internal/arch_test.go` | Shared Layer 1 v1/v2 blueprint parser, JSON-RPC/yamux wire types, SQLite store & migrations, log/token sanitizer, and mechanical L1/L2 architecture boundary tests |
| `internal/installer` | Embedded Linux node installer served by `litchi-server` at `GET /install/node.sh` |
| `scripts/`, `packaging/homebrew/` | Control Tower + CLI installer (`install.sh`), Linux node installer (`install-node.sh`), Incus network isolation (`setup-incus-network.sh`), systemd template, multi-platform release packager, Homebrew formula template |
| `packages/litchi-mcp` | MCP server exposing Playwright browser tools (`Xvfb :99`) and human-in-the-loop orchestration |
| `packages/web` | Modular React + Vite + Tailwind UI split strictly into `src/shared/`, `src/hub/`, and lazy-loaded `src/autonomous/` |
| `vm-image/` | Reproducible secret-free Incus base image builder (`build-base.sh`), loopback OpenSSH drop-in (`ssh-10-litchi.conf`), lazy display helper, and VM `systemd` units |
| `examples/` | [`smoke-app/`](examples/smoke-app/) (v1 single-repo smoke test) and [`multi-repo/`](examples/multi-repo/) (v2 multi-repo + Zero-NAT SSH + wildcard preview reference) |

---

## Documentation

- **v2 Modular Architecture & Layer Boundaries:** [`docs/V2_ARCHITECTURE.md`](docs/V2_ARCHITECTURE.md)
- **Zero-NAT SSH, Agent Auth & Wildcard Preview Setup:** [`docs/CONNECT_AND_PREVIEWS.md`](docs/CONNECT_AND_PREVIEWS.md)
- **Security Policy & Isolation Model:** [`SECURITY.md`](SECURITY.md)
- **Original Product Specification:** [`docs/SPEC.md`](docs/SPEC.md)
- **Bare-Metal Linux Production Runbook:** [`deploy/dell/README.md`](deploy/dell/README.md)
- **Multi-Repo Reference Example:** [`examples/multi-repo/README.md`](examples/multi-repo/README.md)
- **Smoke Test App:** [`examples/smoke-app/README.md`](examples/smoke-app/README.md)

## License

MIT License — see [`LICENSE`](LICENSE).
