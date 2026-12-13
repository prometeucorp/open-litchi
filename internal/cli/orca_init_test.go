package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOrcaInitFreshAndMerge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. Fresh scaffold.
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"orca", "init",
		"--project", "acme-platform",
		"--dir", dir,
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("orca init failed (code=%d): stderr=%s", code, stderr.String())
	}

	// Verify all 4 scripts exist, have mode 0755, and POSIX shebang.
	expectedScripts := map[string]string{
		"litchi-create.sh":  "exec litchi env create --project acme-platform --orca-json \"$@\"",
		"litchi-suspend.sh": "exec litchi env suspend \"$@\"",
		"litchi-resume.sh":  "exec litchi env resume --orca-json \"$@\"",
		"litchi-destroy.sh": "exec litchi env destroy \"$@\"",
	}
	for name, wantExec := range expectedScripts {
		p := filepath.Join(dir, ".orca", name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o755 {
			t.Fatalf("%s perm = %o, want 0755", name, perm)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		text := string(raw)
		if !strings.HasPrefix(text, "#!/usr/bin/env sh\nset -eu\n") {
			t.Fatalf("%s missing POSIX header:\n%s", name, text)
		}
		if !strings.Contains(text, wantExec) {
			t.Fatalf("%s missing expected command %q:\n%s", name, wantExec, text)
		}
	}

	// Verify orca.yaml structure (environmentRecipes MUST be a YAML list).
	orcaPath := filepath.Join(dir, "orca.yaml")
	rawYAML, err := os.ReadFile(orcaPath)
	if err != nil {
		t.Fatalf("read orca.yaml: %v", err)
	}
	var parsed struct {
		EnvironmentRecipes []struct {
			ID             string         `yaml:"id"`
			Name           string         `yaml:"name"`
			Create         string         `yaml:"create"`
			Suspend        string         `yaml:"suspend"`
			Resume         string         `yaml:"resume"`
			Destroy        string         `yaml:"destroy"`
			PassEnv        []string       `yaml:"passEnv"`
			TimeoutSeconds map[string]int `yaml:"timeoutSeconds"`
		} `yaml:"environmentRecipes"`
	}
	if err := yaml.Unmarshal(rawYAML, &parsed); err != nil {
		t.Fatalf("unmarshal orca.yaml: %v\n%s", err, string(rawYAML))
	}
	if len(parsed.EnvironmentRecipes) != 1 {
		t.Fatalf("expected 1 recipe, got %d", len(parsed.EnvironmentRecipes))
	}
	r := parsed.EnvironmentRecipes[0]
	if r.ID != "open-litchi" || r.Name != "Open Litchi VM (acme-platform)" {
		t.Fatalf("unexpected recipe id/name: %+v", r)
	}
	if r.Create != "./.orca/litchi-create.sh" || r.Suspend != "./.orca/litchi-suspend.sh" ||
		r.Resume != "./.orca/litchi-resume.sh" || r.Destroy != "./.orca/litchi-destroy.sh" {
		t.Fatalf("unexpected hook paths: %+v", r)
	}
	if len(r.PassEnv) != 2 || r.PassEnv[0] != "LITCHI_*" || r.PassEnv[1] != "SSH_AUTH_SOCK" {
		t.Fatalf("unexpected passEnv: %+v", r.PassEnv)
	}
	if r.TimeoutSeconds["create"] != 300 || r.TimeoutSeconds["suspend"] != 60 ||
		r.TimeoutSeconds["resume"] != 180 || r.TimeoutSeconds["destroy"] != 60 {
		t.Fatalf("unexpected timeoutSeconds: %+v", r.TimeoutSeconds)
	}

	// 2. Merge into existing orca.yaml with unrelated top-level keys and another recipe.
	existing := `setup: ./scripts/setup.sh
environmentRecipes:
  - id: existing-other
    name: Existing Other VM
    create: ./other-create.sh
    destroy: none
  - id: open-litchi
    name: Old Litchi
    create: ./old.sh
    destroy: ./old.sh
`
	if err := os.WriteFile(orcaPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{
		"orca", "init",
		"--project", "new-proj",
		"--dir", dir,
		"--sync-local-auth",
		"--forward-ports",
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("orca init merge failed (code=%d): stderr=%s", code, stderr.String())
	}

	mergedRaw, err := os.ReadFile(orcaPath)
	if err != nil {
		t.Fatal(err)
	}
	var merged struct {
		Setup              string `yaml:"setup"`
		EnvironmentRecipes []struct {
			ID     string `yaml:"id"`
			Name   string `yaml:"name"`
			Create string `yaml:"create"`
		} `yaml:"environmentRecipes"`
	}
	if err := yaml.Unmarshal(mergedRaw, &merged); err != nil {
		t.Fatalf("unmarshal merged orca.yaml: %v\n%s", err, string(mergedRaw))
	}
	if merged.Setup != "./scripts/setup.sh" {
		t.Fatalf("expected existing setup key preserved, got %q", merged.Setup)
	}
	if len(merged.EnvironmentRecipes) != 2 {
		t.Fatalf("expected 2 merged recipes (preserved + updated in-place), got %d:\n%s", len(merged.EnvironmentRecipes), string(mergedRaw))
	}
	if merged.EnvironmentRecipes[0].ID != "existing-other" {
		t.Fatalf("first recipe should remain existing-other, got %+v", merged.EnvironmentRecipes[0])
	}
	if merged.EnvironmentRecipes[1].ID != "open-litchi" || merged.EnvironmentRecipes[1].Name != "Open Litchi VM (new-proj)" {
		t.Fatalf("second recipe should be updated open-litchi, got %+v", merged.EnvironmentRecipes[1])
	}

	createScript, _ := os.ReadFile(filepath.Join(dir, ".orca", "litchi-create.sh"))
	if !strings.Contains(string(createScript), "--sync-local-auth") || !strings.Contains(string(createScript), "--forward-ports") {
		t.Fatalf("expected --sync-local-auth and --forward-ports in litchi-create.sh:\n%s", string(createScript))
	}
}
