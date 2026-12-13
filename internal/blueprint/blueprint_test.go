package blueprint

import (
	"testing"
	"time"
)

func TestParseBlueprint(t *testing.T) {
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
services:
  - name: web
    command: "npm run dev"
    port: 3000
    preview: true
agent:
  default_cli: claude-code
`
	bp, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if bp.Name != "smoke-app" || bp.Runtime.VCPU != 4 || bp.MemoryMB() != 6144 || bp.DiskGB() != 30 {
		t.Fatalf("unexpected blueprint parsed: %+v", bp)
	}
	if bp.TimeoutDuration() != 45*time.Minute {
		t.Fatalf("expected 45m, got %v", bp.TimeoutDuration())
	}
	if len(bp.Services) != 1 || bp.Services[0].Port != 3000 {
		t.Fatalf("unexpected services: %+v", bp.Services)
	}
	if bp.Services[0].ReadyTimeoutDuration() != 90*time.Second {
		t.Fatalf("expected default service ready_timeout 90s, got %v", bp.Services[0].ReadyTimeoutDuration())
	}
}

func TestParseEmptyUsesDefaults(t *testing.T) {
	bp, err := Parse(nil)
	if err != nil {
		t.Fatalf("Parse empty failed: %v", err)
	}
	if bp.Runtime.Type != "vm" || bp.MemoryMB() != 4096 || bp.DiskGB() != 25 {
		t.Fatalf("unexpected defaults: %+v", bp)
	}
}

func TestParseResumeReadinessAndInstructions(t *testing.T) {
	raw := `
version: 1
name: example-backend
start:
  commands:
    - "docker start app_postgres"
resume:
  commands:
    - "docker start app_postgres app_redis"
    - "pg_isready -h 127.0.0.1"
services:
  - name: web
    command: "bundle exec rails s -p 3000"
    port: 3000
    preview: true
    ready_url: "http://127.0.0.1:3000/health"
    ready_timeout: "120s"
  - name: worker
    command: "bundle exec sidekiq"
agent:
  default_cli: claude-code
  instructions: |
    Local Rails app is at http://127.0.0.1:3000.
    NEVER browse production URLs.
`
	bp, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(bp.Resume.Commands) != 2 || bp.Resume.Commands[0] != "docker start app_postgres app_redis" {
		t.Fatalf("unexpected resume commands: %+v", bp.Resume.Commands)
	}
	if len(bp.Services) != 2 {
		t.Fatalf("expected 2 services, got %d", len(bp.Services))
	}
	if bp.Services[0].ReadyURL != "http://127.0.0.1:3000/health" {
		t.Fatalf("unexpected ready_url: %q", bp.Services[0].ReadyURL)
	}
	if bp.Services[0].ReadyTimeoutDuration() != 120*time.Second {
		t.Fatalf("expected 120s ready_timeout, got %v", bp.Services[0].ReadyTimeoutDuration())
	}
	if bp.Services[1].ReadyTimeoutDuration() != 90*time.Second {
		t.Fatalf("expected default 90s ready_timeout on second service, got %v", bp.Services[1].ReadyTimeoutDuration())
	}
	if bp.Agent.Instructions == "" {
		t.Fatal("expected agent.instructions to be parsed")
	}

	// Zero-value ServiceSpec should also default ReadyTimeoutDuration to 90s.
	if (ServiceSpec{}).ReadyTimeoutDuration() != 90*time.Second {
		t.Fatalf("zero ServiceSpec ReadyTimeoutDuration = %v, want 90s", (ServiceSpec{}).ReadyTimeoutDuration())
	}
}

func TestBlueprintValidationRejectsInvalidReadinessFields(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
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

func TestParseBlueprintAntigravityDefaultCLIAndAlias(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "canonical", raw: "agent:\n  default_cli: antigravity\n", want: "antigravity"},
		{name: "alias agy", raw: "agent:\n  default_cli: agy\n", want: "antigravity"},
		{name: "alias AGY uppercase", raw: "agent:\n  default_cli: \"  AGY  \"\n", want: "antigravity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp, err := Parse([]byte(tc.raw))
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if bp.Agent.DefaultCLI != tc.want {
				t.Fatalf("Agent.DefaultCLI = %q, want %q", bp.Agent.DefaultCLI, tc.want)
			}
		})
	}
}
