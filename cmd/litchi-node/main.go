package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/prometeucorp/open-litchi/internal/sandbox/incus"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
)

func main() {
	logger := log.New(os.Stderr, "[litchi-node] ", log.LstdFlags)

	defaultHost, _ := os.Hostname()
	if strings.TrimSpace(defaultHost) == "" {
		defaultHost = "litchi-node"
	}

	serverURL := flag.String("server-url", envOrDefault("LITCHI_SERVER_URL", "ws://127.0.0.1:8090/ws/node"), "Control plane node WebSocket URL")
	nodeID := flag.String("node-id", os.Getenv("LITCHI_NODE_ID"), "Stable node ID (defaults to sanitized node-name)")
	nodeName := flag.String("node-name", envOrDefault("LITCHI_NODE_NAME", defaultHost), "Human-readable node name")
	nodeToken := flag.String("node-token", os.Getenv("LITCHI_NODE_TOKEN"), "Bearer token authenticating this node to the control plane")
	tagsFlag := flag.String("tags", os.Getenv("LITCHI_NODE_TAGS"), "Comma-separated node tags (e.g. homelab,kvm)")
	driverName := flag.String("driver", envOrDefault("LITCHI_DRIVER", "incus"), "Sandbox driver: incus or mock")
	incusSocket := flag.String("incus-socket", os.Getenv("LITCHI_INCUS_SOCKET"), "Incus Unix socket path (empty uses Incus default)")
	baseImageVM := flag.String("base-image-vm", envOrDefault("LITCHI_BASE_IMAGE_VM", "litchi-base-vm"), "Base Incus image alias for KVM VMs")
	baseImageContainer := flag.String("base-image-container", envOrDefault("LITCHI_BASE_IMAGE_CONTAINER", "litchi-base-container"), "Base Incus image alias for system containers")
	profile := flag.String("profile", envOrDefault("LITCHI_PROFILE", "litchi-isolated"), "Incus profile applied to sandboxes")
	vmAgentBin := flag.String("vm-agent-bin", os.Getenv("LITCHI_VM_AGENT_BIN"), "Path to litchi-vm-agent binary (mock driver)")
	mockBaseDir := flag.String("mock-base-dir", os.Getenv("LITCHI_MOCK_BASE_DIR"), "Base temp directory for mock sandboxes")
	claudeBin := flag.String("claude-bin", os.Getenv("LITCHI_CLAUDE_BIN"), "Override Claude CLI binary path (mock driver)")
	mcpPath := flag.String("mcp-path", os.Getenv("LITCHI_MCP_PATH"), "Path to litchi-mcp entrypoint (mock driver)")
	claudeAuthMode := flag.String("claude-auth-mode", envOrDefault("LITCHI_CLAUDE_AUTH_MODE", node.AuthModeNone), "Runtime Claude auth injection mode: none, api_key, or oauth_copy")
	anthropicKeyFile := flag.String("anthropic-key-file", os.Getenv("LITCHI_ANTHROPIC_KEY_FILE"), "File containing Anthropic API key (for claude-auth-mode=api_key)")
	claudeHome := flag.String("claude-home", os.Getenv("LITCHI_CLAUDE_HOME"), "Host home directory containing .claude/.credentials.json (for claude-auth-mode=oauth_copy)")
	gitAuthMode := flag.String("git-auth-mode", envOrDefault("LITCHI_GIT_AUTH_MODE", node.GitAuthModeNone), "Fallback host Git HTTPS auth mode when Control Plane provides no token: none or gh_cli")
	heartbeatInterval := flag.Duration("heartbeat-interval", envDurationOrDefault("LITCHI_HEARTBEAT_INTERVAL", 15*time.Second), "Node heartbeat interval")

	flag.Parse()

	if err := node.ValidateAuthMode(*claudeAuthMode); err != nil {
		logger.Fatalf("invalid configuration: %v", err)
	}
	if err := node.ValidateGitAuthMode(*gitAuthMode); err != nil {
		logger.Fatalf("invalid configuration: %v", err)
	}

	var drv sandbox.Driver
	switch strings.ToLower(strings.TrimSpace(*driverName)) {
	case "incus":
		d, err := incus.New(*incusSocket)
		if err != nil {
			logger.Fatalf("init incus driver: %v", err)
		}
		drv = d
	case "mock":
		drv = mock.New(mock.Config{
			VMAgentBin: *vmAgentBin,
			BaseDir:    *mockBaseDir,
			ClaudeBin:  *claudeBin,
			MCPPath:    *mcpPath,
		})
	default:
		logger.Fatalf("unsupported --driver %q (expected incus or mock)", *driverName)
	}

	tags := parseCSV(*tagsFlag)

	daemon := node.New(node.Config{
		ServerURL:          *serverURL,
		NodeID:             *nodeID,
		NodeName:           *nodeName,
		NodeToken:          *nodeToken,
		Tags:               tags,
		Driver:             drv,
		BaseImageVM:        *baseImageVM,
		BaseImageContainer: *baseImageContainer,
		Profile:            *profile,
		ClaudeAuthMode:     *claudeAuthMode,
		AnthropicKeyFile:   *anthropicKeyFile,
		ClaudeHome:         *claudeHome,
		GitAuthMode:        *gitAuthMode,
		HeartbeatInterval:  *heartbeatInterval,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Printf("starting litchi-node name=%s driver=%s server=%s auth_mode=%s git_auth_mode=%s",
		*nodeName, drv.Name(), *serverURL, *claudeAuthMode, *gitAuthMode)

	if err := daemon.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Fatalf("node daemon exited with error: %v", err)
	}
	logger.Printf("litchi-node stopped cleanly")
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func parseCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
