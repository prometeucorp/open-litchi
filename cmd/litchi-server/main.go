package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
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

type serverConfig struct {
	ShowVersion         bool
	ShowLoginURL        bool
	ListenAddr          string
	DataDir             string
	NodeToken           string
	AuthToken           string
	MasterKey           string
	PublicURL           string
	GitHubWebhookSecret string
	AnthropicUpstream   string
	OpenAIUpstream      string
	GeminiUpstream      string
	EnableLLMProxy      bool
	OpenBrowser         bool
}

func main() {
	cfg, err := parseServerConfig(os.Args[1:], os.Stderr, os.LookupEnv, os.Setenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "litchi-server: %v\n", err)
		os.Exit(2)
	}

	if cfg.ShowVersion {
		fmt.Println(version.String())
		os.Exit(0)
	}

	if cfg.ShowLoginURL {
		printLoginURL(os.Stdout, os.Stderr, cfg)
		os.Exit(0)
	}

	dbPath := filepath.Join(cfg.DataDir, "litchi.db")
	artifactDir := filepath.Join(cfg.DataDir, "artifacts")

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
		DataDir:             cfg.DataDir,
		ListenAddr:          cfg.ListenAddr,
		NodeToken:           cfg.NodeToken,
		AuthToken:           cfg.AuthToken,
		MasterKey:           cfg.MasterKey,
		PublicURL:           cfg.PublicURL,
		GitHubWebhookSecret: cfg.GitHubWebhookSecret,
		AnthropicUpstream:   cfg.AnthropicUpstream,
		OpenAIUpstream:      cfg.OpenAIUpstream,
		GeminiUpstream:      cfg.GeminiUpstream,
		EnableLLMProxy:      cfg.EnableLLMProxy,
	})
	defer cp.Close()

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.ListenAddr, err)
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           cp.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	localURL := browserOpenURL(cfg.ListenAddr)
	log.Printf(
		"litchi-server %s listening on http://%s (data-dir=%s node-token=%v operator-auth=%v public-url=%v llm-proxy=%v)",
		version.Version,
		cfg.ListenAddr,
		cfg.DataDir,
		cfg.NodeToken != "",
		cfg.AuthToken != "",
		cfg.PublicURL != "",
		cfg.EnableLLMProxy,
	)
	if cfg.AuthToken != "" {
		log.Printf("hint: run 'litchi-server --login-url' for a one-click auto-login link")
		if isTerminal(os.Stderr) {
			fmt.Fprintf(os.Stderr, "Open: %s\n", autoLoginURL(localURL, cfg.AuthToken))
			if pub := strings.TrimSpace(cfg.PublicURL); pub != "" {
				fmt.Fprintf(os.Stderr, "Public: %s\n", autoLoginURL(pub, cfg.AuthToken))
			}
		}
	} else if isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "Open: %s\n", localURL)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	if cfg.OpenBrowser {
		targetURL := autoLoginURL(localURL, cfg.AuthToken)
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

func parseServerConfig(
	args []string,
	flagOutput io.Writer,
	lookupEnv func(string) (string, bool),
	setEnv func(string, string) error,
) (serverConfig, error) {
	fs := flag.NewFlagSet("litchi-server", flag.ContinueOnError)
	if flagOutput != nil {
		fs.SetOutput(flagOutput)
	}

	showVersion := fs.Bool("version", false, "Print version information and exit")
	showLoginURL := fs.Bool("login-url", false, "Print a one-click auto-login Control Tower URL and exit")
	listenAddr := fs.String("listen", "127.0.0.1:8090", "HTTP listen address")
	dataDir := fs.String("data-dir", "", "Directory for SQLite database, master key, server.env, and artifacts (default ~/.open-litchi)")
	nodeToken := fs.String("node-token", "", "Shared bearer token required by litchi-node tunnels")
	authToken := fs.String("auth-token", "", "Optional bearer/cookie token protecting operator API and proxies")
	masterKey := fs.String("master-key", "", "Optional 32-byte AES-256-GCM master key (hex or base64; auto-generated in <data-dir>/master.key if omitted)")
	publicURL := fs.String("public-url", "", "Optional public base URL for notification deep links (e.g. https://vps.tailnet.ts.net:8448)")
	githubWebhookSecret := fs.String("github-webhook-secret", "", "Optional HMAC-SHA256 secret for POST /api/v1/webhooks/github")
	anthropicUpstream := fs.String("anthropic-upstream", "", "Optional Anthropic API upstream base URL for the LLM proxy")
	openaiUpstream := fs.String("openai-upstream", "", "Optional OpenAI API upstream base URL for the LLM proxy")
	geminiUpstream := fs.String("gemini-upstream", "", "Optional Gemini API upstream base URL for the LLM proxy")
	enableLLMProxy := fs.Bool("enable-llm-proxy", false, "Enable the built-in LLM API proxy for all sessions")
	openBrowser := fs.Bool("open", false, "Open Control Tower URL in the default browser on startup")

	if err := fs.Parse(args); err != nil {
		return serverConfig{}, err
	}

	if *showVersion {
		return serverConfig{ShowVersion: true}, nil
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	resolvedDataDir := defaultDataDirWith(lookupEnv)
	if visited["data-dir"] {
		resolvedDataDir = *dataDir
	}

	if resolvedDataDir != "" {
		envPath := filepath.Join(resolvedDataDir, "server.env")
		if _, err := loadEnvFileWith(envPath, lookupEnv, setEnv); err != nil {
			return serverConfig{}, fmt.Errorf("load %s: %w", envPath, err)
		}
	}

	finalDataDir := resolvedDataDir
	if !visited["data-dir"] {
		finalDataDir = defaultDataDirWith(lookupEnv)
	}

	cfg := serverConfig{
		ShowVersion:         *showVersion,
		ShowLoginURL:        *showLoginURL,
		ListenAddr:          envOrDefaultWith(lookupEnv, "LITCHI_LISTEN", "127.0.0.1:8090"),
		DataDir:             finalDataDir,
		NodeToken:           getEnvWith(lookupEnv, "LITCHI_NODE_TOKEN"),
		AuthToken:           getEnvWith(lookupEnv, "LITCHI_AUTH_TOKEN"),
		MasterKey:           getEnvWith(lookupEnv, "LITCHI_MASTER_KEY"),
		PublicURL:           getEnvWith(lookupEnv, "LITCHI_PUBLIC_URL"),
		GitHubWebhookSecret: getEnvWith(lookupEnv, "LITCHI_GITHUB_WEBHOOK_SECRET"),
		AnthropicUpstream:   getEnvWith(lookupEnv, "LITCHI_ANTHROPIC_UPSTREAM"),
		OpenAIUpstream:      getEnvWith(lookupEnv, "LITCHI_OPENAI_UPSTREAM"),
		GeminiUpstream:      getEnvWith(lookupEnv, "LITCHI_GEMINI_UPSTREAM"),
		EnableLLMProxy:      envBoolWith(lookupEnv, "LITCHI_ENABLE_LLM_PROXY"),
		OpenBrowser:         envBoolWith(lookupEnv, "LITCHI_OPEN"),
	}

	if visited["listen"] {
		cfg.ListenAddr = *listenAddr
	}
	if visited["node-token"] {
		cfg.NodeToken = *nodeToken
	}
	if visited["auth-token"] {
		cfg.AuthToken = *authToken
	}
	if visited["master-key"] {
		cfg.MasterKey = *masterKey
	}
	if visited["public-url"] {
		cfg.PublicURL = *publicURL
	}
	if visited["github-webhook-secret"] {
		cfg.GitHubWebhookSecret = *githubWebhookSecret
	}
	if visited["anthropic-upstream"] {
		cfg.AnthropicUpstream = *anthropicUpstream
	}
	if visited["openai-upstream"] {
		cfg.OpenAIUpstream = *openaiUpstream
	}
	if visited["gemini-upstream"] {
		cfg.GeminiUpstream = *geminiUpstream
	}
	if visited["enable-llm-proxy"] {
		cfg.EnableLLMProxy = *enableLLMProxy
	}
	if visited["open"] {
		cfg.OpenBrowser = *openBrowser
	}

	return cfg, nil
}

func loadEnvFile(path string) (int, error) {
	return loadEnvFileWith(path, os.LookupEnv, os.Setenv)
}

func loadEnvFileWith(
	path string,
	lookup func(string) (string, bool),
	set func(string, string) error,
) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()

	pairs, err := parseEnvReader(f)
	if err != nil {
		return 0, err
	}

	loaded := 0
	for k, v := range pairs {
		if _, exists := lookup(k); exists {
			continue
		}
		if err := set(k, v); err != nil {
			return loaded, err
		}
		loaded++
	}
	return loaded, nil
}

func parseEnvReader(r io.Reader) (map[string]string, error) {
	out := make(map[string]string)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := sc.Text()
		if lineNum == 1 {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export") &&
			len(trimmed) > len("export") &&
			(trimmed[len("export")] == ' ' || trimmed[len("export")] == '\t') {
			trimmed = strings.TrimSpace(trimmed[len("export"):])
		}

		rawKey, rawVal, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(rawKey)
		if !isValidEnvKey(key) {
			continue
		}
		out[key] = parseEnvValue(rawVal)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if i > 0 && !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func parseEnvValue(raw string) string {
	s := strings.TrimLeft(raw, " \t")
	if s == "" {
		return ""
	}
	switch s[0] {
	case '\'':
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end]
		}
		return strings.TrimRight(s[1:], " \t")
	case '"':
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				next := s[i+1]
				switch next {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\', '$':
					b.WriteByte(next)
				default:
					b.WriteByte('\\')
					b.WriteByte(next)
				}
				i++
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		return b.String()
	default:
		if s[0] == '#' {
			return ""
		}
		for i := 1; i < len(s); i++ {
			if s[i] == '#' && (s[i-1] == ' ' || s[i-1] == '\t') {
				s = s[:i]
				break
			}
		}
		return strings.TrimRight(s, " \t")
	}
}

func defaultDataDir() string {
	return defaultDataDirWith(os.LookupEnv)
}

func defaultDataDirWith(lookup func(string) (string, bool)) string {
	if v, ok := lookup("LITCHI_DATA_DIR"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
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
	if port == "" {
		port = "8090"
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "localhost" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s", net.JoinHostPort(host, port))
}

func autoLoginURL(baseURL, authToken string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if authToken == "" {
		return base
	}
	escaped := strings.ReplaceAll(url.QueryEscape(authToken), "+", "%20")
	return fmt.Sprintf("%s/#token=%s", base, escaped)
}

func printLoginURL(stdout, stderr io.Writer, cfg serverConfig) {
	localURL := autoLoginURL(browserOpenURL(cfg.ListenAddr), cfg.AuthToken)
	fmt.Fprintln(stdout, localURL)
	if pub := strings.TrimSpace(cfg.PublicURL); pub != "" {
		fmt.Fprintf(stderr, "Public: %s\n", autoLoginURL(pub, cfg.AuthToken))
	}
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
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

func getEnvWith(lookup func(string) (string, bool), key string) string {
	v, _ := lookup(key)
	return v
}

func envOrDefault(key, fallback string) string {
	return envOrDefaultWith(os.LookupEnv, key, fallback)
}

func envOrDefaultWith(lookup func(string) (string, bool), key, fallback string) string {
	if v, ok := lookup(key); ok && v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	return envBoolWith(os.LookupEnv, key)
}

func envBoolWith(lookup func(string) (string, bool), key string) bool {
	v, _ := lookup(key)
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "1" || v == "true" || v == "yes"
}
