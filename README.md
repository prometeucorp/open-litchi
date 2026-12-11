# Open Litchi

> Self-hosted, open-source platform for autonomous coding environments — one isolated Linux VM per task, real Playwright browser & terminal takeover, orchestrated from a single web Control Tower.

Instead of sharing host OS state, ports, databases, and credentials across git worktrees, Open Litchi provisions a dedicated **Incus KVM virtual machine** (or system container) per task, runs your preferred coding CLI (**Claude Code**, with Codex/OpenCode adapters) over an MCP browser/orchestration bus, and streams everything back over zero-NAT outbound tunnels.

---

## Quickstart & Installation

### 1. Install Control Tower (macOS / Linux)

#### Option A — One-line installer (recommended)

Installs the SHA-256-verified `litchi-server` binary (with embedded Web UI) and initializes `~/.open-litchi/server.env` (`0600`) with an auto-generated operator auth token so remote homelabs can connect safely over Tailscale or LAN.

On **macOS** (installs, starts the background `LaunchAgent`, and automatically opens the Control Tower in your browser **already logged in**):

```bash
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --launch-agent
```

On **Linux / macOS** without a LaunchAgent:

```bash
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh
litchi-server --open
```

`litchi-server` automatically loads `~/.open-litchi/server.env` (while explicit environment variables and CLI flags always take precedence), and `--open` launches your browser already authenticated.

Need a one-click login link for another browser or phone anytime later?

```bash
litchi-server --login-url
# Or open directly on macOS:
open "$(litchi-server --login-url)"
```

Useful installer flags:
- `--version <vX.Y.Z|latest|edge>` — pin a specific release tag or rolling `edge` build
- `--local-only` — bind to `127.0.0.1:8090` without an operator auth token
- `--with-node` — also install the `litchi-node` binary
- `--install-dir <dir>` — override install directory (defaults to `/usr/local/bin` if writable, else `~/.local/bin`)
- `--no-open` — do not auto-open the Control Tower URL in your browser

#### Option B — Homebrew (macOS / Linux)

```bash
brew install prometeucorp/tap/open-litchi
brew services start open-litchi
```

> **Note:** The Homebrew service binds to `127.0.0.1:8090` by default. To connect remote homelab/VPS nodes, expose it over Tailscale (`tailscale serve --bg http://127.0.0.1:8090`) or run `litchi-server --listen 0.0.0.0:8090 --auth-token <random-secret>`.

---

### 2. Add Your Homelab / VPS from the UI

With the Control Tower open (if it didn't open automatically, run `litchi-server --login-url` or `open "$(litchi-server --login-url)"` on macOS), go to **Frota → + Adicionar Node** and pick either onboarding mode:

1. **Instalar via SSH (1 clique — Direct from the UI):**
   - Pick a host/alias (auto-suggested from `~/.ssh/config`), optional SSH key / sudo password, and bounded Incus pool size (default `50GiB`).
   - Click **Conectar e Provisionar** to stream live progress (`Preflight → Incus & Rede → Binários → Pareamento → Imagem VM → Online!`) directly in the Control Tower.
2. **Comando Rápido (Zero-NAT / `curl | bash`):**
   - Click **Gerar Comando de Instalação** to mint a 15-minute single-use join token.
   - Paste the generated one-liner on any Ubuntu/Debian Linux machine (homelab, bare-metal server, or cloud VPS behind NAT — **zero inbound ports required**):
     ```bash
     curl -fsSL http://<your-control-tower>:8090/install/node.sh | sudo bash -s -- \
       --server http://<your-control-tower>:8090 \
       --join-token <single-use-token>
     ```

The node installer (`scripts/install-node.sh`) is fully idempotent and automatically:
- Installs and enables **Incus** + KVM/QEMU/OVMF/swtpm/btrfs-progs (and warns cleanly with container fallback if `/dev/kvm` is absent).
- Configures a bounded storage pool (`litchi-pool`), isolated bridge (`litchi-br0`), strict WAN-only egress ACL (`litchi-egress-strict`), sandbox profile (`litchi-isolated`), and `DOCKER-USER` / `FORWARD` / `INPUT` firewall rules that safely coexist with Docker, Coolify, UFW, and Tailscale.
- Verifies SHA-256 checksums for `litchi-node` and `litchi-vm-bundle`, enrolls a unique per-node credential into `/etc/litchi/node.env` (`0640`), and enables `litchi-node.service` under `systemd`.
- Imports the prebuilt `litchi-base-vm` image from GitHub Releases (~1 minute) or falls back to building it locally via `/opt/open-litchi/vm-image/build-base.sh`.

Once online, you can monitor node versions, trigger remote `litchi-node` updates, refresh base VM images, or revoke nodes directly from **Frota**.

---

### 3. Local Development (`make dev-mock`)

Prerequisites: **Go 1.24+** and **Node.js 20+ / 24+**.

```bash
# 1. Install frontend and MCP dependencies (first run)
(cd packages/web && npm install)
(cd packages/litchi-mcp && npm install)

# 2. Build the embedded Web UI, Go binaries, and boot server + local mock node
make dev-mock
```

Open the Control Tower UI at `http://127.0.0.1:8090`.

#### Common Make Targets

| Command | Description |
|---|---|
| `make dev-mock` | Build embedded UI + binaries and run `litchi-server` + mock `litchi-node` on `127.0.0.1:8090` |
| `make web` | Build React Control Tower (`packages/web`) and embed into `litchi-server` |
| `make mcp` | Build the TypeScript Playwright MCP server (`packages/litchi-mcp`) |
| `make build` | Compile native binaries into `bin/` |
| `make build-linux` | Cross-compile static `linux/amd64` binaries into `dist/linux-amd64/` |
| `make build-release` | Build multi-platform release archives, `litchi-vm-bundle`, and `checksums.txt` |
| `make test` | Run Go test suite (`-race`), `litchi-mcp` tests, and `packages/web` typecheck + build |

---

## Architecture

```text
Browser / Mobile (Control Tower UI)
   │  HTTPS / WebSocket (REST, Events, xterm.js PTY, noVNC, HTTP Preview)
   ▼
litchi-server  (Control Plane — Go + SQLite + embedded React UI)
   ▲  Outbound WS + yamux multiplexed tunnel (zero inbound NAT/firewall ports)
   │
litchi-node    (Node Daemon — Go + Incus SDK / Mock driver)
   │  incus exec bridge + yamux (no host-network access required from VM)
   ▼
Incus Sandbox VM (isolated WAN-only network, bounded storage & CPU/RAM caps)
   ├── litchi-vm-agent  (Go — RPC, PTY, 127.0.0.1 TCP dialer, internal MCP API)
   ├── litchi-mcp       (TypeScript — Playwright on Xvfb :99 + human-in-the-loop tools)
   ├── x11vnc           (127.0.0.1:5900 — live browser view & Human Takeover)
   ├── Claude Code CLI  (stream-json events + MCP tools, runtime-injected auth)
   └── Project Stack    (Docker Engine + Compose + app services)
```

Key design principles:
- **Zero-NAT Fleet Connectivity:** Every `litchi-node` dials outbound to `litchi-server` over WebSocket + `yamux`, multiplexing RPC, live PTY terminals, noVNC RFB streams, and HTTP previews over one connection.
- **Strict Sandbox Isolation:** VMs run on a dedicated Incus bridge (`litchi-br0`) with strict egress ACLs + `DOCKER-USER`/`FORWARD`/`INPUT` coexistence rules blocking RFC1918 LANs, Tailscale CGNAT, Docker bridges, link-local metadata, and host ports — permitting public WAN egress only.
- **Zero Secrets in Base Images:** Base images contain only OS/toolchains (`Docker`, `Node 24`, `Xvfb`, `Chromium/Playwright`, `Claude Code`, `litchi-vm-agent`, `litchi-mcp`). Credentials are injected strictly at runtime.

---

## Repository Layout

| Path | Description |
|---|---|
| `cmd/litchi-server`, `internal/controlplane` | Control Plane API, SQLite store, node hub, enrollment & SSH provisioner, proxies, embedded Web UI |
| `cmd/litchi-node`, `internal/node`, `internal/sandbox` | Node daemon, enrollment CLI, remote self-update, runtime auth injection, Incus & mock drivers |
| `cmd/litchi-vm-agent`, `internal/vmagent` | In-VM daemon/bridge, PTY & loopback dialer, coding CLI stream-json adapter |
| `internal/installer` | Embedded Linux node installer served by `litchi-server` at `GET /install/node.sh` |
| `scripts/` | End-user Control Tower installer (`install.sh`), Linux node installer (`install-node.sh`), generalized Incus network/firewall setup, systemd template, release packager |
| `packages/litchi-mcp` | MCP server exposing Playwright browser tools (`Xvfb :99`) and human-in-the-loop orchestration |
| `packages/web` | Control Tower web UI (React + Vite + Tailwind + `xterm.js` + `noVNC`) |
| `vm-image/` | Reproducible secret-free Incus base image builder (`build-base.sh`) and VM `systemd` units |
| `deploy/dell/` | Bare-metal Linux production runbook and reference host `systemd` units |
| `examples/smoke-app/` | Zero-dependency Node.js smoke-test app, `litchi.yaml`, and backend blueprint template |

---

## Documentation

- **Product & Architecture Specification:** [`docs/SPEC.md`](docs/SPEC.md)
- **Security Policy & Isolation Model:** [`SECURITY.md`](SECURITY.md)
- **Contributing Guide:** [`CONTRIBUTING.md`](CONTRIBUTING.md)
- **Bare-Metal Linux Production & Isolation Runbook:** [`deploy/dell/README.md`](deploy/dell/README.md)
- **Smoke Test App & Backend Blueprint Template:** [`examples/smoke-app/README.md`](examples/smoke-app/README.md)

## License

MIT License — see [`LICENSE`](LICENSE).
