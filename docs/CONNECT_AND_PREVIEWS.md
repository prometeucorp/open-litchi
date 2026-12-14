# Zero-NAT SSH, Runtime Agent Auth & Review App Previews

This guide covers provisioning and connecting to Open Litchi v2 environments over zero-NAT SSH from any terminal, Remote-SSH IDE, or automation script, authenticating coding CLIs inside those VMs with zero secrets in snapshots, and configuring Heroku-style **Review App wildcard previews**.

---

## 1. Zero-NAT SSH & CLI Lifecycle

### Install & Authenticate `litchi` CLI

```bash
# Install Control Tower + CLI (or pass --cli-only on a developer laptop)
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --cli-only

# Save Control Tower URL + operator token to ~/.config/litchi/config.json (mode 0600)
litchi login --server https://litchi.example.com --token-stdin
```

### Provision, Connect & Automate with `--json`

```bash
# Create (or idempotently attach/resume via --external-id) and emit structured JSON
litchi env create --project <project-slug> --external-id my-worktree-1 --json

# Open an interactive SSH session directly
litchi ssh <env-slug-or-id>

# Suspend, resume, or destroy
litchi env suspend --external-id my-worktree-1
litchi env resume --external-id my-worktree-1 --json
litchi env destroy --external-id my-worktree-1
```

### How the Zero-NAT SSH Handshake Works

1. **Idempotency:** Pass `--external-id <key>` to `litchi env create`. Retries attach cleanly (or auto-resume if hibernated) without spawning duplicate VMs.
2. **Ephemeral Keys:** `litchi` generates a per-environment Ed25519 keypair under `~/.config/litchi/keys/<slug-or-env-id>_ed25519` (`0600`), injects the public key into VM tmpfs (`/run/litchi/authorized_keys`), and pins the VM's ephemeral host key for `<slug>.litchi.internal` in `~/.ssh/known_hosts` (advisory-locked and pruned automatically on `destroy`).
3. **Zero-NAT `ProxyCommand`:** `litchi env create --json` returns structured JSON containing:
   - `host`, `port`, `user`, `identity_file`, `proxy_command` (`litchi env ssh-proxy --env <env-id>`)
   - `workspace_root` (`/workspace`) and `project_root` (`/workspace/<primary-repo>` when `workspace.entry: primary`, or `/workspace` when `workspace.entry: workspace`, where `vm-agent` initializes a clean local umbrella `/workspace/.git` root)
   - `previews` and optional `port_forwards` (when `--forward-ports` is passed)
4. **Tunnel Path:** `litchi env ssh-proxy` dials `wss://<control-tower>/ws/v1/environments/<env-id>/tcp?port=22` with `Authorization: Bearer <token>`, which multiplexes over the outbound `litchi-node` yamux tunnel to `127.0.0.1:22` inside the VM.

---

## 2. Runtime Agent Auth Inside VMs (Zero Secrets in Snapshots)

Because `openssh-server` sets `BASH_ENV=/run/litchi/env.sh` and login profiles source `/run/litchi/env.sh`, any coding CLI launched over SSH (`claude`, `codex`, `opencode`, `agy`) immediately inherits runtime auth without baking credentials into disk images. Choose whichever strategy fits your subscription or team billing model:

### Option A — Local Subscription Forwarding (`--sync-local-auth`)

Ideal for personal **Claude Pro/Max** or **ChatGPT/Codex** subscriptions on your laptop:

```bash
litchi env create --project <project-slug> --sync-local-auth
```

On `create` and `resume`, `litchi` reads existing local credentials (`~/.claude/.credentials.json`, `~/.claude.json`, `~/.codex/auth.json`, `~/.config/opencode/auth.json`) and sends them in `ephemeral_runtime_files`. The Control Plane forwards them directly in memory (**never saved to SQLite, Vault, or snapshots**) into VM RAM-only tmpfs (`/run/litchi/runtime/`) symlinked into `/home/litchi/`.

### Option B — Vault OAuth & API Secrets (Team / Headless)

Store credentials encrypted at rest in the Control Tower AES-256-GCM Vault (**Settings → Credentials / Secrets** or project secrets):

- **Claude Code OAuth token:** `CLAUDE_CODE_OAUTH_TOKEN` (injected into `/run/litchi/env.sh`).
- **Codex OAuth auth file:** `CODEX_AUTH_JSON` (materialized into tmpfs and symlinked to `~/.codex/auth.json`).
- **Direct API keys / app secrets:** `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `DATABASE_URL`, etc.

### Option C — Per-Provider Selective LLM Proxy (API Keys Kept Off VMs)

Enable `--enable-llm-proxy` on `litchi-server` (with `--autonomous=true`) to route selected providers (`Anthropic`, `OpenAI`, `Gemini`) through the Control Plane via VM loopback `127.0.0.1:9102` -> `StreamLLMProxy`:

- Real provider API keys never enter the VM.
- Providers are selected **independently** — e.g., enable proxy for `OpenAI` while keeping `Anthropic` unproxied so your personal Claude subscription OAuth works side by side with a team-billed OpenAI proxy key.

---

## 3. Heroku-Style Review App Wildcard Previews

Services marked `preview: true` in `litchi.yaml` are accessible in two modes:

1. **Wildcard Subdomain (recommended for Next.js / Vite / SPAs):**
   `https://<env-slug>-<port>.<preview-domain>/`
   Every service gets its own root-path origin (`/`), so SPAs, absolute asset paths, OAuth callbacks, and WebSocket HMR work without base-path rewrites.
2. **Path-Based Fallback (zero extra DNS required):**
   `https://<control-tower>/preview/<env-id>/<port>/`

### Fetching Authenticated Preview URLs

Previews are private by default (`public_previews: false`). Use the CLI or Control Tower UI to open them:

```bash
# Show raw preview URLs for an environment
litchi env urls <env-id>

# Mint a single-use 60s authenticated URL (exchanges ticket for a host-only preview cookie)
litchi env urls <env-id> --auth
```

Open the `--auth` URL in any browser to authenticate that origin once and use live HMR immediately.

---

## 4. Configuring `LITCHI_PREVIEW_DOMAIN`

Set these environment variables in `~/.open-litchi/server.env` (or pass `--preview-domain` / `--preview-scheme`):

```env
LITCHI_PUBLIC_URL=https://litchi.example.com
LITCHI_PREVIEW_DOMAIN=litchi-preview.example.com
LITCHI_PREVIEW_SCHEME=https
```

> **Security Note:** Always use a **sibling** registrable domain for `LITCHI_PREVIEW_DOMAIN` (e.g. `litchi-preview.example.com` alongside `litchi.example.com`, or separate base domains) so previewed app origins never share cookies or storage with your Control Tower.

### Setup A — Caddy (Automated Wildcard TLS)

Point DNS `A`/`AAAA` (or `CNAME`) records for `litchi.example.com` and `*.litchi-preview.example.com` to your server, then use a Caddy build with your DNS provider plugin (e.g. Cloudflare):

```caddyfile
litchi.example.com {
    reverse_proxy 127.0.0.1:8090
}

*.litchi-preview.example.com {
    tls {
        dns cloudflare {env.CLOUDFLARE_API_TOKEN}
    }
    reverse_proxy 127.0.0.1:8090 {
        header_up Host {host}
        flush_interval -1
    }
}
```

### Setup B — Cloudflare Tunnel (`cloudflared`)

In your Cloudflare Tunnel ingress config (`~/.cloudflared/config.yml`) with DNS CNAMEs for `litchi.example.com` and `*.litchi-preview.example.com`:

```yaml
tunnel: <tunnel-uuid>
credentials-file: /etc/cloudflared/<tunnel-uuid>.json

ingress:
  - hostname: litchi.example.com
    service: http://127.0.0.1:8090
  - hostname: "*.litchi-preview.example.com"
    service: http://127.0.0.1:8090
  - service: http_status:404
```

(Cloudflare Universal SSL covers single-level wildcards `*.litchi-preview.example.com` automatically when `litchi-preview.example.com` is the zone apex; for second-level wildcards enable Advanced Certificate Manager.)

### Setup C — Tailscale

- **Zero-DNS Path Fallback:** Leave `LITCHI_PREVIEW_DOMAIN` unset and run `tailscale serve --bg http://127.0.0.1:8090`. Previews serve automatically at `https://<machine>.<tailnet>.ts.net/preview/<env-id>/<port>/`.
- **Wildcard Over Tailscale:** Point a private DNS wildcard record `*.litchi-preview.internal` (via Tailscale Split DNS or your DNS provider) to your Control Tower's Tailscale IP (`100.x.y.z`), fronted by Caddy/nginx forwarding `Host` to `127.0.0.1:8090`.

### Setup D — Local Development (`nip.io`, Zero DNS Setup)

For instant local wildcard subdomains on macOS/Linux without editing `/etc/hosts`:

```bash
litchi-server \
  --listen 127.0.0.1:8090 \
  --preview-domain 127.0.0.1.nip.io \
  --preview-scheme http
```

Previews resolve immediately to `http://<env-slug>-<port>.127.0.0.1.nip.io:8090/` (or pass `--forward-ports` to `litchi env create --json` for collision-free local port-forward specs).
