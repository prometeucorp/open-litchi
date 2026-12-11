package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/prometeucorp/open-litchi/internal/version"
)

func main() {
	showVersion := flag.Bool("version", false, "Print version information and exit")
	listenAddr := flag.String("listen", envOrDefault("LITCHI_LISTEN", "127.0.0.1:8090"), "HTTP listen address")
	dataDir := flag.String("data-dir", defaultDataDir(), "Directory for SQLite database, master key, and artifacts")
	nodeToken := flag.String("node-token", os.Getenv("LITCHI_NODE_TOKEN"), "Shared bearer token required by litchi-node tunnels")
	authToken := flag.String("auth-token", os.Getenv("LITCHI_AUTH_TOKEN"), "Optional bearer/cookie token protecting operator API and proxies")
	masterKey := flag.String("master-key", os.Getenv("LITCHI_MASTER_KEY"), "Optional 32-byte AES-256-GCM master key (hex or base64; auto-generated in <data-dir>/master.key if omitted)")
	publicURL := flag.String("public-url", os.Getenv("LITCHI_PUBLIC_URL"), "Optional public base URL for notification deep links (e.g. https://vps.tailnet.ts.net:8448)")
	githubWebhookSecret := flag.String("github-webhook-secret", os.Getenv("LITCHI_GITHUB_WEBHOOK_SECRET"), "Optional HMAC-SHA256 secret for POST /api/v1/webhooks/github")
	anthropicUpstream := flag.String("anthropic-upstream", os.Getenv("LITCHI_ANTHROPIC_UPSTREAM"), "Optional Anthropic API upstream base URL for the LLM proxy")
	openaiUpstream := flag.String("openai-upstream", os.Getenv("LITCHI_OPENAI_UPSTREAM"), "Optional OpenAI API upstream base URL for the LLM proxy")
	enableLLMProxy := flag.Bool("enable-llm-proxy", envBool("LITCHI_ENABLE_LLM_PROXY"), "Enable the built-in LLM API proxy for all sessions")
	openBrowser := flag.Bool("open", envBool("LITCHI_OPEN"), "Open Control Tower URL in the default browser on startup")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		os.Exit(0)
	}

	dbPath := filepath.Join(*dataDir, "litchi.db")
	artifactDir := filepath.Join(*dataDir, "artifacts")

	st, err := store.Open(dbPath, artifactDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := st.MarkAllNodesOffline(initCtx); err != nil {
		initCancel()
		log.Fatalf("mark nodes offline on startup: %v", err)
	}
	initCancel()

	cp := controlplane.New(controlplane.Config{
		Store:               st,
		DataDir:             *dataDir,
		ListenAddr:          *listenAddr,
		NodeToken:           *nodeToken,
		AuthToken:           *authToken,
		MasterKey:           *masterKey,
		PublicURL:           *publicURL,
		GitHubWebhookSecret: *githubWebhookSecret,
		AnthropicUpstream:   *anthropicUpstream,
		OpenAIUpstream:      *openaiUpstream,
		EnableLLMProxy:      *enableLLMProxy,
	})
	defer cp.Close()

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *listenAddr, err)
	}

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           cp.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf(
			"litchi-server %s listening on http://%s (data-dir=%s node-token=%v operator-auth=%v public-url=%v llm-proxy=%v)",
			version.Version,
			*listenAddr,
			*dataDir,
			*nodeToken != "",
			*authToken != "",
			*publicURL != "",
			*enableLLMProxy,
		)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	if *openBrowser {
		targetURL := browserOpenURL(*listenAddr)
		go func() {
			time.Sleep(200 * time.Millisecond)
			openURLInBrowser(targetURL)
		}()
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("http server failed: %v", err)
		}
	case <-sigCtx.Done():
		log.Printf("litchi-server shutting down...")
		_ = cp.Close()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			log.Printf("http shutdown error: %v", err)
		}
	}
}

func defaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("LITCHI_DATA_DIR")); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".open-litchi")
	}
	return "./data"
}

func browserOpenURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "http://127.0.0.1:8090"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s", net.JoinHostPort(host, port))
}

func openURLInBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		return
	}
	_ = cmd.Start()
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes"
}
