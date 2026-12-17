package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/store"
)

func TestAutonomousFlagAndBuildHub(t *testing.T) {
	dir := t.TempDir()

	// 1. Default autonomous flag matches build tag (!coreonly => true, coreonly => false).
	_, lookup, set := newMockEnv(nil)
	var out bytes.Buffer
	cfg, err := parseServerConfig([]string{"--data-dir", dir, "--preview-domain", "preview.litchi.dev", "--preview-scheme", "https"}, &out, lookup, set)
	if err != nil {
		t.Fatalf("parseServerConfig default: %v", err)
	}
	if cfg.Autonomous != autonomousCompiledIn {
		t.Fatalf("default cfg.Autonomous=%v, want %v", cfg.Autonomous, autonomousCompiledIn)
	}
	if cfg.Brain != brainCompiledIn {
		t.Fatalf("default cfg.Brain=%v, want %v", cfg.Brain, brainCompiledIn)
	}
	if cfg.PreviewDomain != "preview.litchi.dev" || cfg.PreviewScheme != "https" {
		t.Fatalf("unexpected preview flags: %q %q", cfg.PreviewDomain, cfg.PreviewScheme)
	}
	if cfg.BrainDir == "" {
		t.Fatalf("expected default cfg.BrainDir=<data-dir>/brain, got empty")
	}

	// Verify explicit --brain-dir flag and LITCHI_BRAIN_DIR env var.
	_, lookupBrainEnv, setBrainEnv := newMockEnv(map[string]string{"LITCHI_BRAIN_DIR": "/tmp/custom-env-brain"})
	cfgBrainEnv, err := parseServerConfig([]string{"--data-dir", dir, "--autonomous=false", "--brain=false"}, &out, lookupBrainEnv, setBrainEnv)
	if err != nil {
		t.Fatalf("parseServerConfig LITCHI_BRAIN_DIR: %v", err)
	}
	if cfgBrainEnv.BrainDir != "/tmp/custom-env-brain" {
		t.Fatalf("expected LITCHI_BRAIN_DIR=/tmp/custom-env-brain, got %q", cfgBrainEnv.BrainDir)
	}
	cfgBrainFlag, err := parseServerConfig([]string{"--data-dir", dir, "--brain-dir", "/tmp/custom-flag-brain", "--autonomous=false", "--brain=false"}, &out, lookupBrainEnv, setBrainEnv)
	if err != nil {
		t.Fatalf("parseServerConfig --brain-dir: %v", err)
	}
	if cfgBrainFlag.BrainDir != "/tmp/custom-flag-brain" {
		t.Fatalf("expected --brain-dir=/tmp/custom-flag-brain, got %q", cfgBrainFlag.BrainDir)
	}

	// 2. Explicit --autonomous=false / --brain=false always works and mounts 501 stubs.
	_, lookup2, set2 := newMockEnv(map[string]string{"LITCHI_AUTONOMOUS": "false", "LITCHI_BRAIN": "false"})
	cfgOff, err := parseServerConfig([]string{"--data-dir", dir}, &out, lookup2, set2)
	if err != nil {
		t.Fatalf("parseServerConfig LITCHI_AUTONOMOUS=false LITCHI_BRAIN=false: %v", err)
	}
	if cfgOff.Autonomous || cfgOff.Brain {
		t.Fatalf("expected cfgOff.Autonomous=false and cfgOff.Brain=false")
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	hOff, err := buildHub(st, cfgOff)
	if err != nil {
		t.Fatalf("buildHub(--autonomous=false): %v", err)
	}
	defer hOff.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	rec := httptest.NewRecorder()
	hOff.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 on /api/v1/runs when autonomous=false, got %d", rec.Code)
	}

	reqBrainOff := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads", nil)
	recBrainOff := httptest.NewRecorder()
	hOff.Handler().ServeHTTP(recBrainOff, reqBrainOff)
	if recBrainOff.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 on /api/v1/brain/threads when brain=false, got %d", recBrainOff.Code)
	}

	// 3. Behavior for --autonomous=true depends on build tag.
	_, lookup3, set3 := newMockEnv(nil)
	cfgOn, err := parseServerConfig([]string{"--data-dir", dir, "--autonomous=true"}, &out, lookup3, set3)
	if !autonomousCompiledIn {
		if err == nil {
			t.Fatalf("expected error requesting --autonomous=true in coreonly build")
		}
		return
	}
	if err != nil {
		t.Fatalf("parseServerConfig --autonomous=true in standard build: %v", err)
	}

	hOn, err := buildHub(st, cfgOn)
	if err != nil {
		t.Fatalf("buildHub(--autonomous=true): %v", err)
	}
	defer hOn.Close()

	reqRuns := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	recRuns := httptest.NewRecorder()
	hOn.Handler().ServeHTTP(recRuns, reqRuns)
	if recRuns.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/runs when autonomous=true, got %d (%s)", recRuns.Code, recRuns.Body.String())
	}

	reqInfo := httptest.NewRequest(http.MethodGet, "/api/v1/server/info", nil)
	recInfo := httptest.NewRecorder()
	hOn.Handler().ServeHTTP(recInfo, reqInfo)
	var info struct {
		AutonomousEnabled bool `json:"autonomous_enabled"`
		BrainEnabled      bool `json:"brain_enabled"`
		Capabilities      struct {
			AutonomousEnabled bool `json:"autonomous_enabled"`
			BrainEnabled      bool `json:"brain_enabled"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(recInfo.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode server/info: %v", err)
	}
	if !info.AutonomousEnabled || !info.Capabilities.AutonomousEnabled {
		t.Fatalf("expected autonomous_enabled=true in server/info, got %+v", info)
	}
	if !info.BrainEnabled || !info.Capabilities.BrainEnabled {
		t.Fatalf("expected brain_enabled=true in server/info, got %+v", info)
	}
}
