package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/version"
)

// Runtime provides injectable OS/IO hooks so every CLI command is cleanly unit-testable.
type Runtime struct {
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	Getenv         func(string) string
	HomeDir        func() (string, error)
	ConfigDir      string // optional explicit config dir override for tests
	ExecutablePath func() (string, error)
	HTTPClient     *http.Client
	ExecSSH        func(ctx context.Context, binary string, args []string) error
	PortProber     func(preferred int, used map[int]bool) (int, error)
	PingInterval   time.Duration
	HalfCloseGrace time.Duration
}

// DefaultRuntime returns a Runtime wired to real OS stdio, env, and paths.
func DefaultRuntime() Runtime {
	return Runtime{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Getenv:  os.Getenv,
		HomeDir: os.UserHomeDir,
		ExecutablePath: func() (string, error) {
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
				return resolved, nil
			}
			return exe, nil
		},
	}
}

func normalizeRuntime(rt Runtime) Runtime {
	if rt.Stdin == nil {
		rt.Stdin = strings.NewReader("")
	}
	if rt.Stdout == nil {
		rt.Stdout = io.Discard
	}
	if rt.Stderr == nil {
		rt.Stderr = io.Discard
	}
	if rt.Getenv == nil {
		rt.Getenv = func(string) string { return "" }
	}
	if rt.HomeDir == nil {
		rt.HomeDir = os.UserHomeDir
	}
	if rt.ExecutablePath == nil {
		rt.ExecutablePath = DefaultRuntime().ExecutablePath
	}
	return rt
}

// Run executes the litchi CLI with args and returns a process exit code.
// All errors are printed to rt.Stderr (never rt.Stdout).
func Run(ctx context.Context, args []string, rt Runtime) int {
	rt = normalizeRuntime(rt)
	if err := Execute(ctx, args, rt); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(rt.Stderr, "litchi: %v\n", err)
		if isUsageError(err) {
			return 2
		}
		return 1
	}
	return 0
}

// Execute parses top-level flags/subcommands and runs the selected command.
func Execute(ctx context.Context, args []string, rt Runtime) error {
	rt = normalizeRuntime(rt)

	var overrides ConfigOverrides
	showVersion := false

	fs := newFlagSet("litchi", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	fs.BoolVar(&showVersion, "version", false, "Print version information and exit")
	fs.BoolVar(&showVersion, "v", false, "Print version information and exit")
	fs.Usage = func() {
		fmt.Fprintln(rt.Stderr, rootUsageText)
	}

	if err := fs.Parse(args); err != nil {
		return err
	}

	if showVersion {
		fmt.Fprintln(rt.Stdout, version.String())
		return nil
	}

	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintln(rt.Stdout, rootUsageText)
		return nil
	}

	cmd := rest[0]
	subArgs := rest[1:]

	switch cmd {
	case "version":
		fmt.Fprintln(rt.Stdout, version.String())
		return nil
	case "help", "-h", "--help":
		fmt.Fprintln(rt.Stdout, rootUsageText)
		return nil
	case "login":
		return runLogin(ctx, rt, overrides, subArgs)
	case "orca":
		return runOrca(ctx, rt, overrides, subArgs)
	case "env":
		return runEnv(ctx, rt, overrides, subArgs)
	case "ssh":
		return runSSHCommand(ctx, rt, overrides, subArgs)
	case "ssh-proxy":
		return runEnvSSHProxy(ctx, rt, overrides, subArgs)
	default:
		return errUsage{msg: fmt.Sprintf("unknown command %q\n\n%s", cmd, rootUsageText)}
	}
}

const rootUsageText = `litchi — Open Litchi v2 CLI

Usage:
  litchi [--server <url>] [--token <tok>] [--config <path>] <command> [args]

Commands:
  login       Authenticate against a Litchi Control Plane and save credentials
  orca        Scaffold Orca Desktop environmentRecipes (litchi orca init)
  env         Manage cloud/homelab environments (create, suspend, resume, destroy, ssh-proxy, urls, list)
  ssh         Open an interactive SSH session into an environment
  ssh-proxy   Alias for ` + "`litchi env ssh-proxy`" + `
  version     Print version information

Flags:
  --version, -v   Print version information
  --server <url>  Control Plane URL (env: LITCHI_SERVER_URL)
  --token <tok>   Bearer auth token (env: LITCHI_AUTH_TOKEN)
  --config <path> Config file path (default: ~/.config/litchi/config.json)`

const orcaUsageText = `Usage:
  litchi orca init --project <slug-or-id> [--dir .] [--recipe-id open-litchi] [--name <name>] [--sync-local-auth] [--forward-ports]`

const envUsageText = `Usage:
  litchi env <subcommand> [flags]

Subcommands:
  create     Provision (or idempotently attach to) an environment
  suspend    Hibernate an environment (reads optional Orca lifecycle JSON from stdin)
  resume     Resume a hibernated environment and refresh SSH keys/known_hosts
  destroy    Destroy an environment idempotently and clean up local SSH artifacts
  ssh-proxy  OpenSSH ProxyCommand stdio<->WSS TCP tunnel
  urls       List Review App preview URLs (supports --auth and --json)
  list       List environments`
