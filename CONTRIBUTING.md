# Contributing to Open Litchi

Thank you for your interest in contributing to **Open Litchi**! This guide covers local development, testing, coding standards, and the pull request workflow.

## Prerequisites

- **Go:** Version matching [`go.mod`](go.mod) (Go 1.26+)
- **Node.js & npm:** Node.js 24 LTS (or 22+)
- **Bash:** For shell scripts (`scripts/`, `vm-image/`)
- **Optional (Linux KVM integration testing):** Incus 6+, QEMU/OVMF, and `/dev/kvm`

> You do **not** need Linux or Incus to develop and test Open Litchi locally. The built-in `mock` sandbox driver lets you run the full Control Tower UI, API, PTY, and node tunnel locally on macOS or Linux.

## Repository Layout

| Path | Responsibility |
| --- | --- |
| `cmd/litchi-server`, `internal/controlplane`, `internal/store` | Control Plane HTTP/WS API, SQLite store, Vault, LLM proxy, Node Hub, SSH provisioner, embedded Web UI |
| `cmd/litchi-node`, `internal/node`, `internal/sandbox` | Node daemon, Incus & mock `SandboxDriver`, runtime auth injection, remote self-update |
| `cmd/litchi-vm-agent`, `internal/vmagent` | In-VM daemon, PTY/TCP loopback bridge, CLI adapters |
| `internal/installer` | Embedded `install-node.sh` served by `litchi-server` (must stay byte-for-byte identical to `scripts/install-node.sh`) |
| `internal/version` | Build version metadata injected via Go `-ldflags` |
| `packages/litchi-mcp` | TypeScript MCP server + Playwright browser controller |
| `packages/web` | React + Vite + Tailwind Control Tower Web UI |
| `scripts/` | End-user installers (`install.sh`, `install-node.sh`), Incus isolation setup, release packaging (`package-release.sh`) |
| `vm-image/` | Reproducible secret-free Incus VM base image builder and VM `systemd` units |
| `packaging/homebrew/` | Homebrew formula template rendered during release packaging |

## Local Development Setup

1. Fork and clone the repository:

   ```bash
   git clone https://github.com/prometeucorp/open-litchi.git
   cd open-litchi
   ```

2. Install JavaScript dependencies:

   ```bash
   (cd packages/web && npm ci)
   (cd packages/litchi-mcp && npm ci)
   ```

3. Boot the Control Tower + local mock node on `http://127.0.0.1:8090`:

   ```bash
   make dev-mock
   ```

4. For rapid frontend iteration with Vite HMR, keep `litchi-server` running on `:8090` and run `cd packages/web && npm run dev` in a second terminal.

### Common `make` Targets

| Target | Purpose |
| --- | --- |
| `make dev-mock` | Build embedded UI + native binaries and run `litchi-server` + mock `litchi-node` locally |
| `make web` | Build `packages/web` and sync output into `internal/controlplane/webui/dist/` |
| `make mcp` | Compile `packages/litchi-mcp` TypeScript sources |
| `make build` | Build native binaries (`bin/litchi-server`, `bin/litchi-node`, `bin/litchi-vm-agent`) with version ldflags |
| `make build-linux` | Cross-compile static `linux/amd64` binaries into `dist/linux-amd64/` |
| `make build-release` | Package multi-platform release tarballs, `litchi-vm-bundle`, `checksums.txt`, and Homebrew formula into `dist/release/` |
| `make test` | Run Go race tests, `litchi-mcp` tests + build, and `packages/web` typecheck + build |
| `make clean` | Remove build outputs (`bin/`, `dist/linux-amd64/`, `dist/release/`) |

## Running Tests & Verification

Before opening a pull request, run the full local validation suite:

```bash
# 1. Go static checks & race-detector tests
go vet ./...
make test

# 2. Validate shell script syntax
for f in $(git ls-files '*.sh'); do bash -n "$f"; done

# 3. Verify embedded node installer sync (if you modified install-node.sh)
cmp -s scripts/install-node.sh internal/installer/install-node.sh
```

## Coding Standards & Security Hygiene

- **Go:** Format with `gofmt`, keep packages cohesive, prefer table-driven unit tests, and ensure all tests pass with `-race -count=1`.
- **TypeScript / React:** Pass `npm run typecheck` and `npm run build` with zero errors.
- **Shell Scripts:** Use `#!/usr/bin/env bash` (or POSIX `sh` where intended for `curl | sh`), `set -euo pipefail`, quote variable expansions, and verify with `bash -n`.
- **Keep Embedded Scripts in Sync:** Whenever `scripts/install-node.sh` changes, update `internal/installer/install-node.sh` identically. CI and `internal/installer/embed_test.go` enforce byte-for-byte parity.
- **Zero Secrets & Zero PII:** Never commit API keys, OAuth tokens, private keys, `.env` files, SQLite databases, personal usernames, or private hostnames/IPs/tailnets. Use generic placeholders (`vps.tailnet.ts.net`, `100.64.0.10`, `192.168.1.50`, `example-app`) in docs and tests.
- **No Sensitive Logging:** Never log decrypted vault values, join tokens, node tokens, or sudo passwords.

## Pull Request Process

1. Create a focused branch from `main` (e.g. `feat/node-enrollment` or `fix/incus-acl`).
2. Write clear commits and include unit tests covering new behavior or bug fixes.
3. Confirm all local checks (`make test`, `go vet ./...`, shell syntax checks) pass.
4. Open a pull request against `main` describing **what** changed, **why**, and **how you tested it**.
5. Ensure all GitHub Actions CI checks (`go-test`, `mcp-test`, `web-build`, `scripts-and-hygiene`) are green before requesting review.

## Release Flow (Maintainers)

- **Rolling `edge` pre-release:** Every successful CI run on `main` automatically publishes/updates the `edge` pre-release via `.github/workflows/release.yml`.
- **Stable SemVer release:** Pushing a tag `vX.Y.Z` (or triggering the Release workflow manually with a `vX.Y.Z` tag) runs full verification before building and publishing multi-platform archives, `litchi-vm-bundle`, `checksums.txt`, and `open-litchi.rb`.
- **Prebuilt Base VM Image:** `.github/workflows/build-base-image.yml` builds and attaches `litchi-base-vm-linux-amd64.tar.zst` (or split chunks + `.sha256`) to a release so homelab nodes can import the base VM image in ~1 minute.

## License

By contributing to Open Litchi, you agree that your contributions will be licensed under the [MIT License](LICENSE).
