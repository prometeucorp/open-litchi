package blueprint

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestParseV1BlueprintBackwardCompat(t *testing.T) {
	raw := `
version: 1
name: smoke-app
runtime:
  type: vm
  vcpu: 4
  memory: 6GiB
  disk: 30GiB
  timeout: 45m
start:
  commands:
    - "npm ci"
resume:
  commands:
    - "docker start app_postgres"
services:
  - name: web
    command: "npm run dev"
    port: 3000
    preview: true
    ready_url: "http://127.0.0.1:3000/health"
    ready_timeout: "120s"
  - name: worker
    command: "npm run worker"
agent:
  default_cli: claude-code
  instructions: |
    Test instruction preserved in AgentRaw.
`
	bp, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if bp.Version != 1 || bp.IsMultiRepo() {
		t.Fatalf("expected v1 single-repo blueprint, got version=%d multi=%v", bp.Version, bp.IsMultiRepo())
	}
	if bp.Name != "smoke-app" || bp.Runtime.VCPU != 4 || bp.MemoryMB() != 6144 || bp.DiskGB() != 30 {
		t.Fatalf("unexpected blueprint parsed: %+v", bp)
	}
	if bp.TimeoutDuration() != 45*time.Minute {
		t.Fatalf("expected 45m, got %v", bp.TimeoutDuration())
	}
	if len(bp.Start.Commands) != 1 || bp.Start.Commands[0].Cmd != "npm ci" || bp.Start.Commands[0].Workdir != "" {
		t.Fatalf("unexpected start commands: %+v", bp.Start.Commands)
	}
	if len(bp.Resume.Commands) != 1 || bp.Resume.Commands[0].Cmd != "docker start app_postgres" {
		t.Fatalf("unexpected resume commands: %+v", bp.Resume.Commands)
	}
	if len(bp.Services) != 2 || bp.Services[0].Port != 3000 || bp.Services[0].ReadyTimeoutDuration() != 120*time.Second {
		t.Fatalf("unexpected services: %+v", bp.Services)
	}
	if bp.Services[1].ReadyTimeoutDuration() != 90*time.Second {
		t.Fatalf("expected default 90s ready_timeout on second service, got %v", bp.Services[1].ReadyTimeoutDuration())
	}
	if (ServiceSpec{}).ReadyTimeoutDuration() != 90*time.Second {
		t.Fatalf("zero ServiceSpec ReadyTimeoutDuration = %v, want 90s", (ServiceSpec{}).ReadyTimeoutDuration())
	}
	if bp.AgentRaw.Kind == 0 {
		t.Fatal("expected AgentRaw yaml.Node to capture opaque agent block")
	}
}

func TestParseEmptyUsesPureL1Defaults(t *testing.T) {
	bp, err := Parse(nil)
	if err != nil {
		t.Fatalf("Parse empty failed: %v", err)
	}
	if bp.Version != 1 || bp.Runtime.Type != "vm" || bp.MemoryMB() != 4096 || bp.DiskGB() != 25 {
		t.Fatalf("unexpected defaults: %+v", bp)
	}
	if bp.WorkspaceRoot() != "/workspace" || bp.EffectiveWorkspaceEntry() != WorkspaceEntryPrimary {
		t.Fatalf("unexpected workspace defaults: root=%q entry=%q", bp.WorkspaceRoot(), bp.EffectiveWorkspaceEntry())
	}
	if bp.AgentRaw.Kind != 0 {
		t.Fatalf("expected empty AgentRaw on L1 default blueprint, got kind=%d", bp.AgentRaw.Kind)
	}
}

func TestParseV2MultiRepoBlueprintAndAliases(t *testing.T) {
	raw := `
version: 2
name: acme-platform
runtime:
  type: microvm
  vcpu: 4
  memory: 8GiB
  disk: 40GiB
  node_tags: [homelab]
  timeout: 120m
  idle_timeout: 45m
workspace:
  entry: workspace
  env_files:
    - path: api/.env.local
      keys: [DATABASE_URL, REDIS_URL]
repos:
  - name: web
    url: https://github.com/acme/web.git
    default_branch: develop
    path: web
  - name: api
    url: https://github.com/acme/api.git
    branch: main
    ref: v1.2.3
    primary: true
    protect_branches: [main, production]
build:
  packages: [postgresql-client, redis-tools]
  commands:
    - "echo global"
    - cmd: go mod download
      workdir: api
    - cmd: pnpm install --frozen-lockfile
      cwd: web
start:
  commands:
    - cmd: docker compose up -d
      workdir: api
resume:
  commands:
    - cmd: docker compose up -d
      workdir: api
services:
  - name: api
    workdir: api
    command: go run ./cmd/server
    port: 8080
    preview: true
    preserve_host: true
    ready_url: http://127.0.0.1:8080/healthz
    ready_timeout: 90s
    env:
      PORT: "8080"
  - name: web
    cwd: web
    command: pnpm dev
    port: 3000
    preview: true
verify:
  commands:
    - cmd: go test ./...
      workdir: api
`
	bp, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse v2 failed: %v", err)
	}
	if bp.Version != 2 || !bp.IsMultiRepo() {
		t.Fatalf("expected v2 multi-repo, got version=%d repos=%d", bp.Version, len(bp.Repos))
	}
	if bp.Runtime.Type != "microvm" || bp.IdleTimeoutDuration() != 45*time.Minute {
		t.Fatalf("unexpected runtime: %+v", bp.Runtime)
	}
	if bp.EffectiveWorkspaceEntry() != WorkspaceEntryWorkspace {
		t.Fatalf("expected entry=workspace, got %q", bp.EffectiveWorkspaceEntry())
	}
	if len(bp.Repos) != 2 {
		t.Fatalf("expected 2 repos, got %d", len(bp.Repos))
	}
	if bp.Repos[0].Branch != "develop" || bp.Repos[0].EffectivePath() != "web" {
		t.Fatalf("default_branch alias failed: %+v", bp.Repos[0])
	}
	primary := bp.PrimaryRepo()
	if primary == nil || primary.Name != "api" || primary.EffectivePath() != "api" || primary.Ref != "v1.2.3" {
		t.Fatalf("unexpected primary repo: %+v", primary)
	}
	if len(bp.Build.Commands) != 3 || bp.Build.Commands[0].Workdir != "" || bp.Build.Commands[1].Workdir != "api" || bp.Build.Commands[2].Workdir != "web" {
		t.Fatalf("unexpected build commands: %+v", bp.Build.Commands)
	}
	if bp.Services[0].Workdir != "api" || !bp.Services[0].PreserveHost || bp.Services[0].Env["PORT"] != "8080" {
		t.Fatalf("unexpected api service: %+v", bp.Services[0])
	}
	if bp.Services[1].Workdir != "web" {
		t.Fatalf("expected cwd alias on service to map to Workdir='web', got %q", bp.Services[1].Workdir)
	}

	// Verify CommandStep YAML round-trip preserves string vs object forms.
	marshaled, err := yaml.Marshal(bp.Build.Commands)
	if err != nil {
		t.Fatalf("marshal commands: %v", err)
	}
	var roundTrip []CommandStep
	if err := yaml.Unmarshal(marshaled, &roundTrip); err != nil {
		t.Fatalf("unmarshal commands: %v", err)
	}
	if len(roundTrip) != 3 || roundTrip[0] != bp.Build.Commands[0] || roundTrip[1] != bp.Build.Commands[1] || roundTrip[2] != bp.Build.Commands[2] {
		t.Fatalf("command round-trip mismatch: got %+v want %+v", roundTrip, bp.Build.Commands)
	}
}

func TestUmbrellaRepoOrderedFirstAndEffectiveWorkspaceEntry(t *testing.T) {
	raw := `
repos:
  - name: api
    url: https://github.com/acme/api.git
    path: api
  - name: umbrella
    url: https://github.com/acme/umbrella.git
    path: "."
    primary: true
`
	bp, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse umbrella failed: %v", err)
	}
	if bp.Version != 2 {
		t.Fatalf("expected omitted version with repos to default to 2, got %d", bp.Version)
	}
	if bp.EffectiveWorkspaceEntry() != WorkspaceEntryWorkspace {
		t.Fatalf("expected umbrella primary repo to resolve entry=workspace, got %q", bp.EffectiveWorkspaceEntry())
	}
	ordered := bp.OrderedRepos()
	if len(ordered) != 2 || ordered[0].Name != "umbrella" || ordered[1].Name != "api" {
		t.Fatalf("expected umbrella repo first, got %+v", ordered)
	}
}

func TestBlueprintHashDeterminismAndInvalidation(t *testing.T) {
	baseYAML := `
version: 2
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
repos:
  - name: api
    url: https://github.com/acme/api.git
    branch: main
  - name: web
    url: https://github.com/acme/web.git
    branch: main
build:
  packages: [jq, curl]
  commands:
    - cmd: go mod download
      workdir: api
start:
  commands:
    - cmd: echo start-1
      workdir: api
services:
  - name: api
    command: go run .
    port: 8080
agent:
  default_cli: claude-code
`
	reorderedRuntimeChanged := `
version: 2
runtime:
  type: vm
  vcpu: 8
  memory: 16GiB
  idle_timeout: 20m
workspace:
  env_files:
    - path: api/.env.local
      keys: [DATABASE_URL]
repos:
  - name: web
    url: https://github.com/acme/web.git
    branch: develop
  - name: api
    url: https://github.com/acme/api.git
    branch: feat/x
build:
  packages: [curl, jq, curl]
  commands:
    - cmd: go mod download
      workdir: api
start:
  commands:
    - cmd: echo start-2
      workdir: api
services:
  - name: api
    command: go run ./cmd/other
    port: 9090
agent:
  default_cli: codex
`
	bp1, err := Parse([]byte(baseYAML))
	if err != nil {
		t.Fatalf("parse bp1: %v", err)
	}
	bp2, err := Parse([]byte(reorderedRuntimeChanged))
	if err != nil {
		t.Fatalf("parse bp2: %v", err)
	}
	h1 := bp1.BlueprintHash("v0.2.0")
	h2 := bp2.BlueprintHash("v0.2.0")
	if h1 != h2 {
		t.Fatalf("expected identical hash across runtime-only changes and reordered repos/packages: %s != %s", h1, h2)
	}

	// Changing base image version MUST invalidate.
	if hBase := bp1.BlueprintHash("v0.2.1"); hBase == h1 {
		t.Fatalf("expected base_image_version change to alter BlueprintHash")
	}

	// Changing build.commands MUST invalidate.
	bpCmdChanged := bp1
	bpCmdChanged.Build.Commands = append([]CommandStep(nil), bp1.Build.Commands...)
	bpCmdChanged.Build.Commands = append(bpCmdChanged.Build.Commands, CommandStep{Cmd: "pnpm install", Workdir: "web"})
	if bpCmdChanged.BlueprintHash("v0.2.0") == h1 {
		t.Fatalf("expected build.commands change to alter BlueprintHash")
	}

	// Changing runtime.type MUST invalidate.
	bpTypeChanged := bp1
	bpTypeChanged.Runtime.Type = "container"
	if bpTypeChanged.BlueprintHash("v0.2.0") == h1 {
		t.Fatalf("expected runtime.type change to alter BlueprintHash")
	}
}

func TestBlueprintValidationRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "unsupported version",
			yaml: "version: 3\n",
		},
		{
			name: "invalid runtime type",
			yaml: "runtime:\n  type: baremetal\n",
		},
		{
			name: "invalid idle_timeout",
			yaml: "runtime:\n  idle_timeout: -5m\n",
		},
		{
			name: "invalid workspace root",
			yaml: "workspace:\n  root: /etc\n",
		},
		{
			name: "invalid workspace entry",
			yaml: "workspace:\n  entry: invalid\n",
		},
		{
			name: "env_files traversal",
			yaml: "workspace:\n  env_files:\n    - path: ../secret.env\n      keys: [FOO]\n",
		},
		{
			name: "env_files absolute path",
			yaml: "workspace:\n  env_files:\n    - path: /etc/passwd\n      keys: [FOO]\n",
		},
		{
			name: "env_files targeting .git",
			yaml: "workspace:\n  env_files:\n    - path: api/.git/config\n      keys: [FOO]\n",
		},
		{
			name: "env_files dot path",
			yaml: "workspace:\n  env_files:\n    - path: .\n      keys: [FOO]\n",
		},
		{
			name: "env_files invalid key",
			yaml: "workspace:\n  env_files:\n    - path: api/.env\n      keys: [1BAD]\n",
		},
		{
			name: "duplicate repo name case-insensitive",
			yaml: "repos:\n  - name: api\n    url: https://example.com/a.git\n  - name: API\n    url: https://example.com/b.git\n",
		},
		{
			name: "duplicate repo path",
			yaml: "repos:\n  - name: a\n    url: https://example.com/a.git\n    path: shared\n  - name: b\n    url: https://example.com/b.git\n    path: shared\n",
		},
		{
			name: "nested non-umbrella repo paths",
			yaml: "repos:\n  - name: api\n    url: https://example.com/a.git\n    path: api\n  - name: sub\n    url: https://example.com/b.git\n    path: api/sub\n",
		},
		{
			name: "repo path traversal",
			yaml: "repos:\n  - name: api\n    url: https://example.com/a.git\n    path: ../escape\n",
		},
		{
			name: "multiple primary repos",
			yaml: "repos:\n  - name: a\n    url: https://example.com/a.git\n    primary: true\n  - name: b\n    url: https://example.com/b.git\n    primary: true\n",
		},
		{
			name: "conflicting branch and default_branch",
			yaml: "repos:\n  - name: a\n    url: https://example.com/a.git\n    branch: main\n    default_branch: dev\n",
		},
		{
			name: "build command workdir traversal",
			yaml: "build:\n  commands:\n    - cmd: echo hi\n      workdir: ../../etc\n",
		},
		{
			name: "service workdir absolute",
			yaml: "services:\n  - name: web\n    command: echo hi\n    workdir: /tmp\n",
		},
		{
			name: "service conflicting workdir and cwd",
			yaml: "services:\n  - name: web\n    command: echo hi\n    workdir: web\n    cwd: api\n",
		},
		{
			name: "invalid ready_timeout syntax",
			yaml: "services:\n  - name: web\n    command: echo hi\n    ready_timeout: soon\n",
		},
		{
			name: "non-positive ready_timeout",
			yaml: "services:\n  - name: web\n    command: echo hi\n    ready_timeout: 0s\n",
		},
		{
			name: "negative ready_timeout",
			yaml: "services:\n  - name: web\n    command: echo hi\n    ready_timeout: -10s\n",
		},
		{
			name: "relative ready_url",
			yaml: "services:\n  - name: web\n    command: echo hi\n    ready_url: /health\n",
		},
		{
			name: "non-http ready_url",
			yaml: "services:\n  - name: web\n    command: echo hi\n    ready_url: ftp://127.0.0.1:3000/health\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
