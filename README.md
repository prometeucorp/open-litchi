# Open Litchi

> Self-hosted, open-source platform for autonomous coding environments — one isolated Linux VM per task, real Playwright browser & terminal takeover, orchestrated from a single web Control Tower.

Instead of sharing host OS state, ports, databases, and credentials across git worktrees, Open Litchi provisions a dedicated **Incus KVM virtual machine** (or system container) per task, runs your preferred coding CLI (**Claude Code**, with Codex/OpenCode planned) over an MCP browser/orchestration bus, and streams everything back over zero-NAT outbound tunnels.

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
- **Strict Sandbox Isolation:** VMs run on a dedicated Incus bridge (`litchi-br0`) with strict egress ACLs + `DOCKER-USER` coexistence rules blocking RFC1918 LANs, Tailscale CGNAT, Docker bridges, link-local metadata, and host ports — permitting public WAN egress only.
- **Zero Secrets in Base Images:** Base images contain only OS/toolchains (`Docker`, `Node 24`, `Xvfb`, `Chromium/Playwright`, `Claude Code`, `litchi-vm-agent`, `litchi-mcp`). Credentials are injected strictly at runtime.

---

## Quickstart (Local Mac / Linux with Mock Driver)

Prerequisites: **Go 1.24+** and **Node.js 20+ / 24+**.

```bash
# 1. Install frontend and MCP dependencies (first run)
(cd packages/web && npm install)
(cd packages/litchi-mcp && npm install)

# 2. Build the embedded Web UI, Go binaries, and boot server + local mock node
make dev-mock
```

Open the Control Tower UI at:

```text
http://127.0.0.1:8090
```

### Common Make Targets

| Command | Description |
|---|---|
| `make dev-mock` | Build embedded UI + binaries and run `litchi-server` + mock `litchi-node` on `127.0.0.1:8090` |
| `make web` | Build React Control Tower (`packages/web`) and embed into `litchi-server` |
| `make mcp` | Build the TypeScript Playwright MCP server (`packages/litchi-mcp`) |
| `make build` | Compile native binaries into `bin/` |
| `make build-linux` | Cross-compile static `linux/amd64` binaries into `dist/linux-amd64/` |
| `make test` | Run Go test suite (`-race`), `litchi-mcp` tests, and `packages/web` typecheck + build |

---

## Repository Layout

| Path | Description |
|---|---|
| `cmd/litchi-server`, `internal/controlplane` | Control Plane API, SQLite store, node hub, PTY/noVNC/HTTP proxies, embedded Web UI |
| `cmd/litchi-node`, `internal/node`, `internal/sandbox` | Node daemon, runtime auth injection, Incus & mock `SandboxDriver` implementations |
| `cmd/litchi-vm-agent`, `internal/vmagent` | In-VM daemon/bridge, PTY & loopback dialer, Claude Code CLI stream-json adapter |
| `packages/litchi-mcp` | MCP server exposing Playwright browser tools (`Xvfb :99`) and human-in-the-loop orchestration |
| `packages/web` | Control Tower web UI (React + Vite + Tailwind + `xterm.js` + `noVNC`) |
| `vm-image/` | Reproducible secret-free Incus base image builder (`build-base.sh`) and VM `systemd` units |
| `deploy/dell/` | Production Dell OptiPlex runbook, bounded storage & strict network isolation scripts, host `systemd` units |
| `examples/smoke-app/` | Zero-dependency Node.js smoke-test app, `litchi.yaml`, and backend blueprint template |

---

## Documentation

- **Product & Architecture Specification:** [`docs/SPEC.md`](docs/SPEC.md)
- **Dell OptiPlex Production Deployment & Network Isolation Runbook:** [`deploy/dell/README.md`](deploy/dell/README.md)
- **Smoke Test App & Backend Blueprint Template:** [`examples/smoke-app/README.md`](examples/smoke-app/README.md)
