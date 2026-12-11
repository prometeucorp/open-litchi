package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/store"
)

func main() {
	listenAddr := flag.String("listen", envOrDefault("LITCHI_LISTEN", "127.0.0.1:8090"), "HTTP listen address")
	dataDir := flag.String("data-dir", envOrDefault("LITCHI_DATA_DIR", "./data"), "Directory for SQLite database, master key, and artifacts")
	nodeToken := flag.String("node-token", os.Getenv("LITCHI_NODE_TOKEN"), "Shared bearer token required by litchi-node tunnels")
	authToken := flag.String("auth-token", os.Getenv("LITCHI_AUTH_TOKEN"), "Optional bearer/cookie token protecting operator API and proxies")
	masterKey := flag.String("master-key", os.Getenv("LITCHI_MASTER_KEY"), "Optional 32-byte AES-256-GCM master key (hex or base64; auto-generated in <data-dir>/master.key if omitted)")
	publicURL := flag.String("public-url", os.Getenv("LITCHI_PUBLIC_URL"), "Optional public base URL for notification deep links (e.g. https://vps.tailnet.ts.net:8448)")
	githubWebhookSecret := flag.String("github-webhook-secret", os.Getenv("LITCHI_GITHUB_WEBHOOK_SECRET"), "Optional HMAC-SHA256 secret for POST /api/v1/webhooks/github")
	anthropicUpstream := flag.String("anthropic-upstream", os.Getenv("LITCHI_ANTHROPIC_UPSTREAM"), "Optional Anthropic API upstream base URL for the LLM proxy")
	openaiUpstream := flag.String("openai-upstream", os.Getenv("LITCHI_OPENAI_UPSTREAM"), "Optional OpenAI API upstream base URL for the LLM proxy")
	enableLLMProxy := flag.Bool("enable-llm-proxy", envBool("LITCHI_ENABLE_LLM_PROXY"), "Enable the built-in LLM API proxy for all sessions")
	flag.Parse()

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

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           cp.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf(
			"litchi-server listening on http://%s (data-dir=%s node-auth=%v operator-auth=%v public-url=%v llm-proxy=%v)",
			*listenAddr,
			*dataDir,
			*nodeToken != "",
			*authToken != "",
			*publicURL != "",
			*enableLLMProxy,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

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
