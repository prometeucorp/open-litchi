package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/prometeucorp/open-litchi/internal/version"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

const (
	defaultInternalAddr    = "127.0.0.1:9101"
	defaultLLMProxyAddr    = "127.0.0.1:9102"
	defaultDisplayStartBin = "/usr/local/bin/litchi-display-start"
)

type autonomousConfig struct {
	InternalAddr    string
	InternalToken   string
	LLMProxyAddr    string
	MCPPath         string
	ClaudeBin       string
	CodexBin        string
	OpenCodeBin     string
	AgyBin          string
	DisplayStartBin string
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "daemon":
		err = runDaemon(ctx, os.Args[2:])
	case "bridge":
		err = runBridge(ctx, os.Args[2:])
	case "--version", "-version", "version":
		fmt.Println(version.String())
		return
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "litchi-vm-agent %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func buildDaemon(args []string, errOut io.Writer) (*vmagent.Daemon, error) {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	if errOut != nil {
		fs.SetOutput(errOut)
	}

	// Layer 1 Environment Hub flags.
	// Leave run-dir / ssh-host-pubkey / ssh-addr empty when unset so vmagent.New
	// applies VM defaults (/run/litchi, /run/litchi-ssh/...) for the standard VM
	// socket while deriving writable isolated paths for local mock sandboxes.
	sockPath := fs.String("sock", envOrDefault("LITCHI_VM_SOCK", vmagent.DefaultSockPath), "Unix socket path for yamux bridge connections")
	workspace := fs.String("workspace", envOrDefault("LITCHI_WORKSPACE", vmagent.DefaultWorkspace), "Workspace directory inside the VM")
	runDir := fs.String("run-dir", os.Getenv("LITCHI_RUN_DIR"), "RAM-only tmpfs runtime directory (default: /run/litchi on VM socket, isolated dir for mock)")
	sshHostPubKey := fs.String("ssh-host-pubkey", os.Getenv("LITCHI_SSH_HOST_PUBKEY"), "Path to ephemeral SSH Ed25519 host public key (default: /run/litchi-ssh/ssh_host_ed25519_key.pub on VM socket)")
	sshAddr := fs.String("ssh-addr", os.Getenv("LITCHI_SSH_ADDR"), "Loopback OpenSSH listen address inside the VM (default: 127.0.0.1:22 when ssh-host-pubkey is set)")

	// Layer 2 Autonomous Agent Runner flags.
	autonomous := fs.Bool("autonomous", envBoolOrDefault("LITCHI_AUTONOMOUS", defaultAutonomousEnabled), "Enable Layer 2 autonomous agent runner (MCP HTTP API, LLM proxy relay, coding CLI adapters)")
	internalAddr := fs.String("internal-addr", envOrDefault("LITCHI_INTERNAL_ADDR", defaultInternalAddr), "Loopback HTTP listen address for internal MCP API")
	llmProxyAddr := fs.String("llm-proxy-addr", envOrDefault("LITCHI_LLM_PROXY_ADDR", defaultLLMProxyAddr), "Loopback HTTP listen address for zero-host-exposure LLM proxy relay")
	mcpPath := fs.String("mcp-path", os.Getenv("LITCHI_MCP_PATH"), "Path to litchi-mcp dist/index.js entrypoint")
	claudeBin := fs.String("claude-bin", os.Getenv("LITCHI_CLAUDE_BIN"), "Override path to Claude Code CLI binary")
	codexBin := fs.String("codex-bin", os.Getenv("LITCHI_CODEX_BIN"), "Override path to Codex CLI binary")
	opencodeBin := fs.String("opencode-bin", os.Getenv("LITCHI_OPENCODE_BIN"), "Override path to OpenCode CLI binary")
	agyBin := fs.String("agy-bin", os.Getenv("LITCHI_AGY_BIN"), "Override path to Antigravity CLI (agy) binary")
	displayStartBin := fs.String("display-start-bin", envOrDefault("LITCHI_DISPLAY_START_BIN", defaultDisplayStartBin), "Path to lazy-start Xvfb/Openbox/x11vnc display helper")
	internalToken := fs.String("internal-token", os.Getenv("LITCHI_INTERNAL_TOKEN"), "Bearer token for internal loopback HTTP API (auto-generated if empty)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	d := vmagent.New(vmagent.Config{
		SockPath:      *sockPath,
		Workspace:     *workspace,
		RunDir:        *runDir,
		SSHHostPubKey: *sshHostPubKey,
		SSHAddr:       *sshAddr,
	})

	if *autonomous {
		if err := attachAutonomous(d, autonomousConfig{
			InternalAddr:    *internalAddr,
			InternalToken:   *internalToken,
			LLMProxyAddr:    *llmProxyAddr,
			MCPPath:         *mcpPath,
			ClaudeBin:       *claudeBin,
			CodexBin:        *codexBin,
			OpenCodeBin:     *opencodeBin,
			AgyBin:          *agyBin,
			DisplayStartBin: *displayStartBin,
		}); err != nil {
			return nil, err
		}
	}

	return d, nil
}

func runDaemon(ctx context.Context, args []string) error {
	d, err := buildDaemon(args, os.Stderr)
	if err != nil {
		return err
	}
	return d.Run(ctx)
}

func runBridge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bridge", flag.ExitOnError)
	sockPath := fs.String("sock", envOrDefault("LITCHI_VM_SOCK", vmagent.DefaultSockPath), "Unix socket path of the running litchi-vm-agent daemon")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return vmagent.RunBridge(ctx, *sockPath, os.Stdin, os.Stdout)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return b
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage:
  litchi-vm-agent daemon [--autonomous=true|false] [--sock PATH] [--workspace DIR] [--run-dir DIR] [--ssh-host-pubkey PATH] [--ssh-addr ADDR] [--internal-addr ADDR] [--llm-proxy-addr ADDR] [--mcp-path PATH] [--claude-bin BIN] [--codex-bin BIN] [--opencode-bin BIN] [--agy-bin BIN] [--display-start-bin BIN]
  litchi-vm-agent bridge [--sock PATH]
  litchi-vm-agent --version
`)
}
