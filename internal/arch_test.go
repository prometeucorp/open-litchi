package internal_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	modulePrefix     = "github.com/prometeucorp/open-litchi/"
	autonomousPrefix = modulePrefix + "internal/autonomous"
	brainPrefix      = modulePrefix + "internal/brain"
	e2ePkgPath       = modulePrefix + "internal/e2e"
)

type goListPackage struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
	Deps       []string `json:"Deps"`
	Error      *struct {
		Err string `json:"Err"`
	} `json:"Error"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Dir(wd)
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate go.mod at %s: %v", root, err)
	}
	return root
}

func runGoList(t *testing.T, root string, extraArgs ...string) []goListPackage {
	t.Helper()
	args := append([]string{"list", "-json"}, extraArgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}

	var pkgs []goListPackage
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	for {
		var p goListPackage
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode go list json: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func findPrefixDeps(p goListPackage, prefixes ...string) []string {
	var hits []string
	seen := make(map[string]struct{})
	check := func(list []string) {
		for _, dep := range list {
			for _, prefix := range prefixes {
				if dep == prefix || strings.HasPrefix(dep, prefix+"/") {
					if _, dup := seen[dep]; !dup {
						seen[dep] = struct{}{}
						hits = append(hits, dep)
					}
				}
			}
		}
	}
	check(p.Imports)
	check(p.Deps)
	return hits
}

func findAutonomousDeps(p goListPackage) []string {
	return findPrefixDeps(p, autonomousPrefix, brainPrefix)
}

// TestLayer1HasZeroAutonomousImports enforces the strict two-layer boundary:
// no package under internal/... outside internal/autonomous/... (excluding
// integration tests in internal/e2e) may import internal/autonomous directly or
// transitively.
func TestLayer1HasZeroAutonomousImports(t *testing.T) {
	root := repoRoot(t)
	pkgs := runGoList(t, root, "./internal/...")

	checked := 0
	for _, p := range pkgs {
		if p.ImportPath == autonomousPrefix || strings.HasPrefix(p.ImportPath, autonomousPrefix+"/") {
			if bad := findPrefixDeps(p, brainPrefix); len(bad) > 0 {
				t.Errorf("Layer 2 autonomous package %s must NOT depend on internal/brain, found: %v", p.ImportPath, bad)
			}
			continue
		}
		if p.ImportPath == brainPrefix || strings.HasPrefix(p.ImportPath, brainPrefix+"/") {
			if bad := findPrefixDeps(p, autonomousPrefix); len(bad) > 0 {
				t.Errorf("Layer 3 brain package %s must NOT depend on internal/autonomous, found: %v", p.ImportPath, bad)
			}
			continue
		}
		if p.ImportPath == e2ePkgPath || strings.HasPrefix(p.ImportPath, e2ePkgPath+"/") {
			continue
		}
		if p.Error != nil {
			t.Errorf("package %s failed to load: %s", p.ImportPath, p.Error.Err)
			continue
		}
		checked++
		if bad := findAutonomousDeps(p); len(bad) > 0 {
			t.Errorf("Layer 1 package %s must NOT depend on internal/autonomous or internal/brain, found: %v", p.ImportPath, bad)
		}
	}
	if checked == 0 {
		t.Fatalf("expected to inspect Layer 1 packages under ./internal/..., checked 0")
	}
}

// TestCoreOnlyBinariesHaveZeroAutonomousDependencies verifies that building all
// three daemons with `-tags coreonly` produces zero direct or transitive
// dependencies on internal/autonomous.
func TestCoreOnlyBinariesHaveZeroAutonomousDependencies(t *testing.T) {
	root := repoRoot(t)
	targets := []string{
		"./cmd/litchi-server",
		"./cmd/litchi-node",
		"./cmd/litchi-vm-agent",
	}
	pkgs := runGoList(t, root, append([]string{"-tags", "coreonly"}, targets...)...)
	if len(pkgs) != len(targets) {
		t.Fatalf("expected %d coreonly targets, got %d", len(targets), len(pkgs))
	}
	for _, p := range pkgs {
		if p.Error != nil {
			t.Errorf("coreonly target %s failed to load: %s", p.ImportPath, p.Error.Err)
			continue
		}
		if bad := findAutonomousDeps(p); len(bad) > 0 {
			t.Errorf("coreonly binary %s must NOT depend on internal/autonomous, found: %v", p.ImportPath, bad)
		}
	}
}

// TestCLIHasZeroAutonomousDependencies verifies that the thin operator CLI
// (`cmd/litchi`) has zero direct or transitive dependencies on internal/autonomous.
func TestCLIHasZeroAutonomousDependencies(t *testing.T) {
	root := repoRoot(t)
	pkgs := runGoList(t, root, "./cmd/litchi")
	if len(pkgs) != 1 {
		t.Fatalf("expected 1 package for ./cmd/litchi, got %d", len(pkgs))
	}
	p := pkgs[0]
	if p.Error != nil {
		t.Fatalf("./cmd/litchi failed to load: %s", p.Error.Err)
	}
	if bad := findAutonomousDeps(p); len(bad) > 0 {
		t.Fatalf("./cmd/litchi must NOT depend on internal/autonomous, found: %v", bad)
	}
}

// TestLegacyControlplaneRemoved ensures the legacy monolithic internal/controlplane
// package has been completely removed in Open Litchi v2.
func TestLegacyControlplaneRemoved(t *testing.T) {
	root := repoRoot(t)
	legacyDir := filepath.Join(root, "internal", "controlplane")
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("legacy directory %s must be removed", legacyDir)
	}
}
