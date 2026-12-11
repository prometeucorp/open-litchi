# Open Litchi Smoke Test App (`examples/smoke-app`)

A zero-dependency Node.js web application designed to validate the full Open Litchi vertical slice:
- `litchi.yaml` blueprint parsing & preview port registration (`:3000`)
- Live Playwright MCP browser automation (`browser_navigate`, `browser_snapshot`, `browser_click`, `browser_type`, `browser_screenshot`)
- Real-time **noVNC Browser** observation and **Human Takeover**
- Interactive **Terminal (`xterm.js`)** and **HTTP Preview Proxy**

---

## Run Locally

```bash
cd examples/smoke-app
node server.mjs
# Listening on http://0.0.0.0:3000
```

Quick checks:
```bash
curl -fsS http://127.0.0.1:3000/health
# {"ok":true,"service":"litchi-smoke-app","counter":0,"tasks_total":2,"tasks_done":1,"uptime_sec":...}
```

### Testable UI Surface & Selectors

| Element | Selector | Behavior |
|---|---|---|
| Health badge | `#health-pill` / `[data-testid="health-pill"]` | Links to `/health` |
| Counter value | `#counter-value` / `[data-testid="counter-value"]` | Displays live server counter |
| Counter buttons | `#btn-inc`, `#btn-dec`, `#btn-reset` | Mutate counter via `POST /api/counter` |
| Task form input | `#task-input` | Type a new task title |
| Submit task | `#btn-add-task` | Adds task via `POST /api/tasks` |
| Task summary | `#task-summary` / `[data-testid="task-summary"]` | Shows `<done> / <total> completed` |
| Filter buttons | `#filter-all`, `#filter-active`, `#filter-done` | Client-side checklist filtering |
| Last action log | `#activity-log` / `[data-testid="activity-log"]` | Deterministic feedback for snapshots |

### Example Open Litchi Prompt (End-to-End Verification)

```text
1. Verify the smoke app is reachable at http://127.0.0.1:3000/health and register preview port 3000.
2. Open http://127.0.0.1:3000 in the browser via Playwright MCP, click "+1" three times, add a new task called "Ship Open Litchi M1", and capture a screenshot artifact labeled "smoke-after-interaction".
3. Request human input asking me to review the screenshot and click "Reset" via Browser Takeover if desired.
4. Once I reply, confirm the final counter value and report completion.
```

---

## `example-backend` Blueprint Template (M1 Benchmark)

Below is a commented `litchi.yaml` template ready to adapt for a production backend repository (e.g. **`example-backend`**) on an Incus KVM host (see [`docs/SPEC.md`](../../docs/SPEC.md) Section 13). Copy it into the root of your repository as `litchi.yaml` and uncomment/adjust the commands to match your project's actual stack (Rails / Node / Python / Docker Compose):

```yaml
# litchi.yaml — Blueprint template for example-backend on an Incus KVM host
version: 1
name: example-backend

runtime:
  type: vm                 # Full KVM kernel isolation ("agente bem fechadinho na própria VM")
  vcpu: 4                  # Fits a 6c/6t host cleanly
  memory: 6GiB             # Keeps co-hosted services safe inside an 18GiB usable RAM host
  disk: 35GiB              # Bounded inside the 50GiB litchi-pool storage ceiling
  node_tags: ["homelab", "kvm"]
  timeout: 90m

build:
  # Optional OS packages installed during Golden Snapshot builds (M2)
  packages:
    - "postgresql-client"
    - "redis-tools"
    # - "libpq-dev"
  commands:
    # Pre-warm dependencies & container images (NEVER put runtime secrets here)
    - "docker compose pull"
    # - "bundle install"
    # - "npm ci"

start:
  # Fast per-session hooks executed inside the isolated VM after git checkout
  commands:
    - "docker compose up -d postgres redis"
    # Wait for Postgres/Redis readiness and migrate the isolated VM database:
    # - "bundle exec rails db:prepare"
    # - "npm run db:migrate"

services:
  # Background app services started inside the VM and exposed via Control Plane Preview Proxy
  - name: api
    command: "PORT=3000 echo 'Replace with example-backend start command (e.g. bin/rails server -b 0.0.0.0 -p 3000)'"
    port: 3000
    preview: true
  # - name: web
  #   command: "npm run dev -- --host 0.0.0.0 --port 5173"
  #   port: 5173
  #   preview: true

verify:
  commands:
    # Automated verification suite the agent runs before marking Ready for Review
    # - "bundle exec rspec"
    # - "npm test"
    - "curl -fsS http://127.0.0.1:3000/health"

agent:
  default_cli: "claude-code"
  browser: true            # Enables Playwright Chromium on Xvfb :99 + live noVNC takeover
  max_budget_usd: 10.0
```
