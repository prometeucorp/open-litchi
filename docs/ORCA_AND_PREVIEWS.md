# Orca Desktop Integration, Runtime Agent Auth & Review App Previews

This guide covers connecting **Orca Desktop** (`github.com/stablyai/orca`) to Open Litchi v2 environments over zero-NAT SSH, authenticating coding agents inside those VMs with zero secrets in snapshots, and configuring Heroku-style **Review App wildcard previews**.

---

## 1. Orca Desktop `environmentRecipes` Setup

Open Litchi integrates natively with Orca Desktop's `environmentRecipes` lifecycle without baking anything Orca-specific into base images or Golden Snapshots (`~/.orca-remote` is auto-installed by Orca over SSH on connect).

### Install & Authenticate `litchi` CLI

```bash
# Install Control Tower + CLI (or pass --cli-only on a developer laptop)
curl -fsSL https://raw.githubusercontent.com/prometeucorp/open-litchi/main/scripts/install.sh | sh -s -- --cli-only

# Save Control Tower URL + operator token to ~/.config/litchi/config.json (mode 0600)
litchi login --server https://litchi.example.com --token-stdin
```

### Scaffold `orca.yaml` & Wrapper Scripts

From your local repository root:

```bash
litchi orca init --project <project-slug>
```

This creates (or idempotently merges into) `orca.yaml` and writes four executable POSIX scripts under `.orca/`:

- `.orca/litchi-create.sh` → `exec litchi env create --project <slug> --orca-json "$@"`
- `.orca/litchi-suspend.sh` → `exec litchi env suspend "$@"`
- `.orca/litchi-resume.sh` → `exec litchi env resume --orca-json "$@"`
- `.orca/litchi-destroy.sh` → `exec litchi env destroy "$@"`

Resulting `orca.yaml` entry:

```yaml
environmentRecipes:
  - id: open-litchi
    name: Open Litchi VM (<project-slug>)
    create: ./.orca/litchi-create.sh
    suspend: ./.orca/litchi-suspend.sh
    resume: ./.orca/litchi-resume.sh
    destroy: ./.orca/litchi-destroy.sh
    passEnv:
      - LITCHI_*
      - SSH_AUTH_SOCK
    timeoutSeconds:
      create: 300
      suspend: 60
      resume: 180
      destroy: 60
```

### How the Zero-NAT SSH Handshake Works

1. **Idempotency:** Orca passes `ORCA_VM_INSTANCE_ID` (and branch/worktree env vars) to `create`. `litchi env create` sends `ORCA_VM_INSTANCE_ID` verbatim as `external_id` with `auto_resume: true` so retries attach cleanly without spawning duplicate VMs.
2. **Ephemeral Keys:** `litchi` generates a per-environment Ed25519 keypair under `~/.config/litchi/keys/<slug-or-env-id>_ed25519` (`0600`), injects the public key into VM tmpfs (`/run/litchi/authorized_keys`), and pins the VM's ephemeral host key for `<slug>.litchi.internal` in `~/.ssh/known_hosts` (advisory-locked and pruned automatically on `destroy`).
3. **Zero-NAT `ProxyCommand`:** `litchi env create --orca-json` returns Orca's SSH connection payload with:
   - `proxyCommand`: `litchi env ssh-proxy --env <env-id>` (defaults to port `22`)
   - `projectRoot`: `/workspace/<primary-repo>` (when `workspace.orca_root: primary`) or `/workspace` (when `workspace.orca_root: workspace`, where `vm-agent` initializes a clean local umbrella `/workspace/.git` root)
4. **Tunnel Path:** `litchi env ssh-proxy` dials `wss://<control-tower>/ws/v1/environments/<env-id>/tcp?port=22` with `Authorization: Bearer <token>`, which multiplexes over the outbound `litchi-node` yamux tunnel to `127.0.0.1:22` inside the VM.

### Local Port Forwarding (`--forward-ports`)

If you prefer accessing VM services on `http://127.0.0.1:<port>` locally (or alongside wildcard previews), initialize Orca with `--forward-ports`:

```bash
litchi orca init --project <project-slug> --forward-ports
```

`litchi` probes local loopback ports to avoid collisions and includes `ssh -L` port forwards in Orca's connection configuration.

---

## 2. Runtime Agent Auth Inside Orca SSH VMs (Zero Secrets in Snapshots)

Because `openssh-server` sets `BASH_ENV=/run/litchi/env.sh` and login profiles source `/run/litchi/env.sh`, any coding CLI launched by Orca over SSH (`claude`, `codex`, `opencode`, `agy`) immediately inherits runtime auth without baking credentials into disk images. Choose whichever strategy fits your subscription or team billing model:

### Option A — Local Subscription Forwarding (`--sync-local-auth`)

Ideal for personal **Claude Pro/Max** or **ChatGPT/Codex** subscriptions on your laptop:

```bash
litchi orca init --project <project-slug> --sync-local-auth
```

On `create` and `resume`, `litchi` reads existing local credentials (`~/.claude/.credentials.json`, `~/.claude.json`, `~/.codex/auth.json`, `~/.config/opencode/auth.json`) and sends them in `ephemeral_runtime_files`. The Control Plane forwards them directly in memory (**never saved to SQLite, Vault, or snapshots**) into VM RAM-only tmpfs (`/run/litchi/runtime/`) symlinked into `/home/litchi/`.

### Option B — Vault OAuth & API Secrets (Team / Headless)

Store credentials encrypted at rest in the Control Tower AES-256-GCM Vault (**Settings → Secrets** or project secrets):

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

1. **Wildcard Subdomain (recommended for Next.js / Vite / SPAs & Orca's embedded browser / Design Mode):**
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

Paste the `--auth` URL into Orca Desktop's embedded browser (or any browser) to authenticate that origin once and use Design Mode / live HMR immediately.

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

Previews resolve immediately to `http://<env-slug>-<port>.127.0.0.1.nip.io:8090/` (or combine with `litchi orca init --forward-ports` for direct `http://127.0.0.1:<port>` access).
