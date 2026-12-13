package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/cli"
	"github.com/prometeucorp/open-litchi/internal/version"
)

func TestCLIEntrypointVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"--version"}, cli.Runtime{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != version.String() {
		t.Fatalf("version output = %q, want %q", got, version.String())
	}
}
