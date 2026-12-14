# Open Litchi v2 Architecture

Open Litchi v2 separates **isolated dev-environment infrastructure (Layer 1)** from **autonomous coding agent orchestration (Layer 2)** so both can evolve cleanly, deploy independently, and serve **Zero-NAT SSH, remote IDE, and CLI workflows** with zero autonomous overhead.

---

## 1. Strict Layer 1 vs Layer 2 Boundaries

```text
Layer 1: Environment Hub Core (always compiled; usable standalone via -tags coreonly)
├── cmd/litchi, internal/cli              Thin CLI (login, env lifecycle, ssh, ssh-proxy, urls)
├── internal/protocol                     L1 RPC & yamux stream wire types (rpc, pty, tcp_dial)
├── internal/blueprint                    litchi.yaml v1 & v2 parser (opaque yaml.Node for `agent:`)
├── internal/sanitize                     Shared log/base64 truncation & token redaction (stdlib only)
├── internal/store                        SQLite schema: nodes, projects (`repos_json`), snapshots,
│                                         environments (`lease_mode`/`lease_owner_*`), environment_previews,
│                                         environment_events, secrets
├── internal/sandbox/{incus,mock}         Cloud-ready Driver + optional Snapshotter & ImageManager
├── internal/hub (+ webui/)               L1 Control Plane HTTP/WS API, NodeHub, Scheduler, Vault,
│                                         Wildcard/Path Preview Proxy + Ticket Auth, IoC Hook Registry
├── internal/node                         L1 Node Daemon (env lifecycle, snapshot builds, TCP/PTY bridge)
└── internal/vmagent                      L1 In-VM Daemon (multi-repo git, tmpfs env/SSH, services, PTY/TCP)

Layer 2: Autonomous Agent Runner (enabled by default; toggle --autonomous=false or strip via -tags coreonly)
├── internal/autonomous/protocol          L2 RunState, EventType, StreamLLMProxy, node.run.*/vm.agent.* RPCs
├── internal/autonomous/blueprint         Decodes opaque L1 Blueprint.AgentRaw into AgentSpec
├── internal/autonomous/store             SQLite store for agent_runs, run_events, artifacts, automations
├── internal/autonomous/server            Attaches to *hub.Hub (runs API, VNC WS, LLMProxy, GitHub, Cron, Notifier)
├── internal/autonomous/nodeplugin        Attaches to *node.Daemon (run RPC forwarding, StreamLLMProxy, turn watchdog)
└── internal/autonomous/vmrunner          Attaches to *vmagent.Daemon (:9101 MCP API, :9102 LLM relay, CLI adapters,
                                          lazy-start Xvfb/Openbox/x11vnc/Chromium)
```

### Mechanical Enforcement
- **Go packages (`internal/arch_test.go`):** Automated CI tests run `go list -json` to assert:
  1. Zero packages outside `internal/autonomous/...` import `internal/autonomous/...` directly or transitively.
  2. `-tags coreonly` builds of `cmd/litchi-server`, `cmd/litchi-node`, and `cmd/litchi-vm-agent` have zero transitive dependencies on `internal/autonomous/...`.
  3. `cmd/litchi` has zero transitive dependencies on `internal/autonomous/...`.
- **Runtime toggle:** Standard builds default to `--autonomous=true` (`LITCHI_AUTONOMOUS=true`). Passing `--autonomous=false` (or `LITCHI_AUTONOMOUS=false`) boots pure Layer 1, sets `autonomous_enabled: false` in `GET /api/v1/server/info`, and returns `501 { "code": "autonomous_disabled" }` on `/api/v1/runs*` and `/api/v1/automations*`.
- **Web UI (`packages/web`):** Split into `src/shared/`, `src/hub/`, and lazy-loaded `src/autonomous/`. `tsconfig.hub.json` + `scripts/check-boundaries.mjs --check-dist` guarantee the Hub bundle never statically imports Layer 2 code.

---

## 2. Inversion-of-Control (IoC) Extension Hooks

Layer 2 attaches onto Layer 1 daemons without Layer 1 ever importing Layer 2:

| Daemon | Key IoC Hooks Used by Layer 2 |
|---|---|
| `*hub.Hub` (`internal/hub`) | `RegisterProtectedRoute`, `RegisterCapability`, `SetAutonomousCapabilities`, `RegisterIdleVeto`, `RegisterEnvPrepareHook`, `RegisterEnvLifecycleHook` (`BeforeHibernate`/`AfterResume`/`BeforeDestroy`/`OnStateChange`), `OpenEnvTCP`, `NodeHub().RegisterRPCHandler`, `NodeHub().RegisterStreamHandler` |
| `*node.Daemon` (`internal/node`) | `RegisterServerRPCHandler`, `RegisterVMForwarder`, `RegisterVMStreamHandler`, `RegisterEnvBeforeHibernateHook`, `RegisterEnvBeforeStopHook`, `RegisterEnvBeforeDestroyHook`, `SetAutonomousSupported` |
| `*vmagent.Daemon` (`internal/vmagent`) | `RegisterRPCHandler`, `RegisterPostSetupHook`, `RegisterPostResumeHook`, `RegisterBeforeStopHook`, `OpenUpstreamStream`, `CallUpstream`, `NotifyUpstream`, `RegisterPreview`, `UpdateRuntimeEnv`, `SetAutonomousEnabled` |

---

## 3. Environment vs AgentRun Lifecycle & Leases

Layer 1 **Environments** (`creating → running ⇄ hibernating/hibernated/resuming → destroying/destroyed`) exist independently of Layer 2 **AgentRuns** (`queued → provisioning → running ⇄ needs_human → verifying → ready_for_review → completed/failed/cancelled`):

- An Environment can be created directly (via Control Tower UI, REST API, or `litchi env create`) with **no prompt and no autonomous agent running**.
- **Leases (`environments.lease_mode` / `lease_owner_*`):**
  - Interactive SSH / external client sessions acquire shared or exclusive leases (`POST /api/v1/environments/{id}/lease`).
  - Autonomous runs atomically acquire an exclusive lease (`CreateRunWithLease`). Conflicting runs return `409 { "code": "environment_leased", "lease": ... }` unless `force_acquire_lease: true` preempts a shared client/SSH lease (another active autonomous run is never preempted).
- **Idle Hibernation:** The Layer 1 idle sweeper respects active WS/PTY/TCP streams (`ActiveStreamCount`) and consults Layer 2's `IdleVeto` hook so VMs never hibernate while an operator is connected over SSH or an autonomous run is in progress.
- **Stop Isolation:** Stopping a Layer 2 run (`vm.agent.stop`) stops only the coding CLI process and never terminates Layer 1 blueprint services.

---

## 4. Cloud-Ready Sandbox Abstraction & Scheduling

`internal/sandbox/driver.go` decouples compute backends from Incus-specific types:

- **`Driver`** (required): `Create`, `Start`, `Stop`, `Hibernate`, `Resume`, `Destroy`, `OpenBridge`, `Inspect`, `ListManaged`, `Capabilities` (`Provider`, `ProviderKind: "self_hosted"|"cloud"`, `Region`, `ElasticCapacity`, `SupportsSnapshots`, `SupportsHibernate`, `SupportedTypes: ["vm"|"container"|"microvm"]`).
- **`Snapshotter`** (optional): `CreateSnapshot`, `DeleteSnapshot` (implemented by `incus` and `mock`).
- **`ImageManager`** (optional): `CheckBaseImage`, `ImportBaseImage` (encapsulates base image lifecycle inside `sandbox/incus`, eliminating direct `incus` CLI execs from `internal/node`).
- **Scheduler (`internal/hub/scheduler.go`):** Filters nodes by runtime type, tags, provider/region, and autonomous capability; prefers self-hosted nodes with fresh `blueprint_hash` Golden Snapshot affinity and overflows cleanly to `ElasticCapacity` cloud nodes when self-hosted capacity is saturated.

---

## 5. Multi-Repo `litchi.yaml` v2 & Golden Snapshot Hashing

- v1 single-repo blueprints remain 100% supported (repository cloned at `/workspace`).
- v2 blueprints declare `repos: []` cloned under `/workspace/<path>` (umbrella `path: "."` ordered first; nested non-dot paths rejected) with per-repo `branch`, `ref`, `depth`, `primary`, and `protect_branches`, plus polymorphic `{ cmd, workdir }` steps in `build`/`start`/`resume`/`verify` and per-service `workdir`, `env`, and `preserve_host`.
- `Blueprint.BlueprintHash(baseImageVersion)` computes a deterministic SHA-256 digest strictly over snapshot-affecting fields (`base_image_version`, `runtime.type`, `repos[].{name,url,path}`, `build.packages`, `build.commands`). Editing runtime-only fields (`start`, `resume`, `services`, `workspace.env_files`, `agent`) never unnecessarily invalidates a Golden Snapshot.
