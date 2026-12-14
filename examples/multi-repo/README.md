# Multi-Repo v2 + Zero-NAT SSH + Wildcard Review App Example

This directory provides a complete reference setup for running an interconnected multi-repository project (`web` + `api`) on **Open Litchi v2** with Zero-NAT SSH, remote editors, and Heroku-style **Review App wildcard previews**.

## Files

- [`litchi.yaml`](litchi.yaml) — v2 multi-repo blueprint declaring both repositories, snapshot-only `build` steps, runtime `start`/`resume` steps, RAM-only tmpfs `env_files`, and health-gated preview services.

## Walkthrough

### 1. Create the Project & Build a Golden Snapshot

1. Open the Control Tower UI → **Projects → + New Project** (`slug: shopstack`).
2. Paste [`litchi.yaml`](litchi.yaml) into the Blueprint editor and configure project secrets (`DATABASE_URL`, `REDIS_URL`, `STRIPE_SECRET_KEY`, `NEXT_PUBLIC_API_URL`) in the encrypted Vault.
3. Click **Build Golden Snapshot** — Open Litchi clones both repos, installs packages/dependencies, verifies zero secret leakage, and saves a fast copy-on-write snapshot.

### 2. Provision & Connect via `litchi` CLI

```bash
# Authenticate against your Control Tower
litchi login --server https://litchi.example.com --token-stdin

# Provision a VM cloned from the Golden Snapshot (add --json for machine-readable output)
litchi env create --project shopstack --name feat-checkout --json

# Open interactive SSH (or use the ~/.ssh/config snippet in the Connect drawer for VS Code / Cursor)
litchi ssh <env-slug-or-id>
```

### 3. Inspect Live Review App URLs

```bash
# List preview URLs for an environment
litchi env urls <env-slug-or-id>

# Mint a short-lived single-use authenticated preview URL
litchi env urls <env-slug-or-id> --auth
```

See [`docs/CONNECT_AND_PREVIEWS.md`](../../docs/CONNECT_AND_PREVIEWS.md) for wildcard DNS/TLS setup (Caddy, Cloudflare Tunnel, Tailscale, `nip.io`) and runtime agent auth options.
