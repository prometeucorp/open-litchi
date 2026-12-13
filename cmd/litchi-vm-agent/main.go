package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/prometeucorp/open-litchi/internal/version"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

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

func runDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	sockPath := fs.String("sock", envOrDefault("LITCHI_VM_SOCK", vmagent.DefaultSockPath), "Unix socket path for yamux bridge connections")
	internalAddr := fs.String("internal-addr", envOrDefault("LITCHI_INTERNAL_ADDR", vmagent.DefaultInternalAddr), "Loopback HTTP listen address for internal MCP API")
	llmProxyAddr := fs.String("llm-proxy-addr", envOrDefault("LITCHI_LLM_PROXY_ADDR", vmagent.DefaultLLMProxyAddr), "Loopback HTTP listen address for zero-host-exposure LLM proxy relay")
	workspace := fs.String("workspace", envOrDefault("LITCHI_WORKSPACE", vmagent.DefaultWorkspace), "Workspace directory inside the VM")
	mcpPath := fs.String("mcp-path", os.Getenv("LITCHI_MCP_PATH"), "Path to litchi-mcp dist/index.js entrypoint")
	claudeBin := fs.String("claude-bin", os.Getenv("LITCHI_CLAUDE_BIN"), "Override path to Claude Code CLI binary")
	codexBin := fs.String("codex-bin", os.Getenv("LITCHI_CODEX_BIN"), "Override path to Codex CLI binary")
	opencodeBin := fs.String("opencode-bin", os.Getenv("LITCHI_OPENCODE_BIN"), "Override path to OpenCode CLI binary")
	agyBin := fs.String("agy-bin", os.Getenv("LITCHI_AGY_BIN"), "Override path to Antigravity CLI (agy) binary")
	internalToken := fs.String("internal-token", os.Getenv("LITCHI_INTERNAL_TOKEN"), "Bearer token for internal loopback HTTP API (auto-generated if empty)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	d := vmagent.New(vmagent.Config{
		SockPath:      *sockPath,
		InternalAddr:  *internalAddr,
		InternalToken: *internalToken,
		LLMProxyAddr:  *llmProxyAddr,
		Workspace:     *workspace,
		MCPPath:       *mcpPath,
		ClaudeBin:     *claudeBin,
		CodexBin:      *codexBin,
		OpenCodeBin:   *opencodeBin,
		AgyBin:        *agyBin,
	})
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

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage:
  litchi-vm-agent daemon [--sock PATH] [--internal-addr ADDR] [--workspace DIR] [--mcp-path PATH] [--claude-bin BIN] [--agy-bin BIN]
  litchi-vm-agent bridge [--sock PATH]
  litchi-vm-agent --version
`)
}
