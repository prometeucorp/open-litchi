package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
)

const (
	defaultAnthropicUpstream = "https://api.anthropic.com"
	defaultOpenAIUpstream    = "https://api.openai.com"
	defaultGeminiUpstream    = "https://generativelanguage.googleapis.com"
)

type proxyTokenEntry struct {
	RunID     string
	EnvID     string
	ProjectID string
	Providers autoproto.LLMProxyProviders
}

// LLMProxy forwards Anthropic, OpenAI & Gemini API requests using ephemeral
// per-run or per-environment tokens, injects real keys from Vault/env, accounts
// token spend onto agent_runs.spent_usd, and enforces budget_usd.
type LLMProxy struct {
	mod               *Module
	anthropicUpstream string
	openaiUpstream    string
	geminiUpstream    string
	client            *http.Client

	mu        sync.RWMutex
	tokens    map[string]proxyTokenEntry
	runTokens map[string]string
	envTokens map[string]string
	tripped   map[string]bool
}

func NewLLMProxy(m *Module, anthropicUpstream, openaiUpstream, geminiUpstream string) *LLMProxy {
	if strings.TrimSpace(anthropicUpstream) == "" {
		anthropicUpstream = defaultAnthropicUpstream
	}
	if strings.TrimSpace(openaiUpstream) == "" {
		openaiUpstream = defaultOpenAIUpstream
	}
	if strings.TrimSpace(geminiUpstream) == "" {
		geminiUpstream = defaultGeminiUpstream
	}
	return &LLMProxy{
		mod:               m,
		anthropicUpstream: strings.TrimRight(anthropicUpstream, "/"),
		openaiUpstream:    strings.TrimRight(openaiUpstream, "/"),
		geminiUpstream:    strings.TrimRight(geminiUpstream, "/"),
		client:            &http.Client{Timeout: 0},
		tokens:            make(map[string]proxyTokenEntry),
		runTokens:         make(map[string]string),
		envTokens:         make(map[string]string),
		tripped:           make(map[string]bool),
	}
}

// IssueRunToken creates or rotates an ephemeral LLM proxy token bound to an AgentRun.
func (p *LLMProxy) IssueRunToken(runID, envID, projectID string, providers autoproto.LLMProxyProviders) string {
	b := make([]byte, 24)
	_, _ = io.ReadFull(rand.Reader, b)
	tok := "litchi-llm-" + hex.EncodeToString(b)

	p.mu.Lock()
	if old, ok := p.runTokens[runID]; ok {
		delete(p.tokens, old)
	}
	p.tokens[tok] = proxyTokenEntry{
		RunID:     runID,
		EnvID:     envID,
		ProjectID: projectID,
		Providers: providers,
	}
	p.runTokens[runID] = tok
	delete(p.tripped, runID)
	p.mu.Unlock()

	return tok
}

// IssueEnvToken creates or rotates an ephemeral LLM proxy token bound to an L1
// Environment (for interactive SSH/Orca sessions without an active AgentRun).
func (p *LLMProxy) IssueEnvToken(envID, projectID string, providers autoproto.LLMProxyProviders) string {
	b := make([]byte, 24)
	_, _ = io.ReadFull(rand.Reader, b)
	tok := "litchi-llm-" + hex.EncodeToString(b)

	p.mu.Lock()
	if old, ok := p.envTokens[envID]; ok {
		delete(p.tokens, old)
	}
	p.tokens[tok] = proxyTokenEntry{
		EnvID:     envID,
		ProjectID: projectID,
		Providers: providers,
	}
	p.envTokens[envID] = tok
	p.mu.Unlock()

	return tok
}

// RevokeRun invalidates any ephemeral LLM proxy token issued for runID.
func (p *LLMProxy) RevokeRun(runID string) {
	p.mu.Lock()
	if old, ok := p.runTokens[runID]; ok {
		delete(p.tokens, old)
		delete(p.runTokens, runID)
	}
	delete(p.tripped, runID)
	p.mu.Unlock()
}

// RevokeEnv invalidates any environment-scoped LLM proxy token issued for envID.
func (p *LLMProxy) RevokeEnv(envID string) {
	p.mu.Lock()
	if old, ok := p.envTokens[envID]; ok {
		delete(p.tokens, old)
		delete(p.envTokens, envID)
	}
	p.mu.Unlock()
}

func (p *LLMProxy) lookupToken(r *http.Request) (proxyTokenEntry, bool) {
	var candidates []string
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		candidates = append(candidates, k)
	}
	if k := strings.TrimSpace(r.Header.Get("x-goog-api-key")); k != "" {
		candidates = append(candidates, k)
	}
	if tok, ok := hub.ParseBearerToken(r.Header.Get("Authorization")); ok {
		candidates = append(candidates, tok)
	}
	if k := strings.TrimSpace(r.URL.Query().Get("key")); k != "" {
		candidates = append(candidates, k)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, c := range candidates {
		if entry, ok := p.tokens[c]; ok {
			return entry, true
		}
	}
	return proxyTokenEntry{}, false
}

// HandleStream serves HTTP/1.1 LLM proxy requests arriving over a Node-forwarded
// yamux StreamLLMProxy stream.
func (p *LLMProxy) HandleStream(ctx context.Context, nodeID string, hdr l1proto.StreamHeader, conn net.Conn) {
	ln := newSingleConnListener(ctx, conn)
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 30 * time.Second,
	}
	_ = srv.Serve(ln)
	_ = conn.Close()
}

// ServeHTTP handles /llm-proxy/anthropic/*, /llm-proxy/openai/*, and /llm-proxy/gemini/*.
func (p *LLMProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var provider, upstreamBase, strippedPath string
	switch {
	case strings.HasPrefix(r.URL.Path, "/llm-proxy/anthropic"):
		provider = "anthropic"
		upstreamBase = p.anthropicUpstream
		strippedPath = strings.TrimPrefix(r.URL.Path, "/llm-proxy/anthropic")
	case strings.HasPrefix(r.URL.Path, "/llm-proxy/openai"):
		provider = "openai"
		upstreamBase = p.openaiUpstream
		strippedPath = strings.TrimPrefix(r.URL.Path, "/llm-proxy/openai")
	case r.URL.Path == "/llm-proxy/gemini" || strings.HasPrefix(r.URL.Path, "/llm-proxy/gemini/"):
		provider = "gemini"
		upstreamBase = p.geminiUpstream
		strippedPath = strings.TrimPrefix(r.URL.Path, "/llm-proxy/gemini")
	default:
		hub.WriteJSONError(w, http.StatusNotFound, "unknown llm-proxy provider")
		return
	}
	if strippedPath == "" {
		strippedPath = "/"
	}

	entry, ok := p.lookupToken(r)
	if !ok {
		hub.WriteJSONError(w, http.StatusUnauthorized, "invalid llm proxy token")
		return
	}

	// Enforce per-provider scope if providers were explicitly scoped on the token.
	if entry.Providers.Any() {
		allowed := (provider == "anthropic" && entry.Providers.Anthropic) ||
			(provider == "openai" && entry.Providers.OpenAI) ||
			(provider == "gemini" && entry.Providers.Gemini)
		if !allowed {
			hub.WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("llm proxy provider %q is not enabled for this token", provider))
			return
		}
	}

	var run *autostore.AgentRun
	projectID := entry.ProjectID
	if entry.RunID != "" {
		var err error
		run, err = p.mod.store.GetRun(r.Context(), entry.RunID)
		if err != nil {
			hub.WriteJSONError(w, http.StatusUnauthorized, "run not found")
			return
		}
		if run.ProjectID != "" {
			projectID = run.ProjectID
		}
		// Enforce budget cap BEFORE forwarding to upstream provider.
		if run.BudgetUSD > 0 && run.SpentUSD >= run.BudgetUSD {
			p.tripBudgetExceeded(run)
			writeBudgetExceeded(w, run.SpentUSD, run.BudgetUSD)
			return
		}
	}

	// Read request body (capped at 16 MiB) to extract model hint and forward cleanly.
	var reqBody []byte
	if r.Body != nil {
		var rErr error
		reqBody, rErr = io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if rErr != nil {
			hub.WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
	}
	reqModel := extractModelFromJSON(reqBody)
	if reqModel == "" && provider == "gemini" {
		reqModel = extractGeminiModelFromPath(strippedPath)
	}

	targetURL, err := url.Parse(upstreamBase + strippedPath)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, "invalid upstream url")
		return
	}
	if r.URL.RawQuery != "" {
		q := r.URL.Query()
		if q.Has("key") {
			q.Del("key")
			targetURL.RawQuery = q.Encode()
		} else {
			targetURL.RawQuery = r.URL.RawQuery
		}
	}

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), bytes.NewReader(reqBody))
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	copyHeadersExcludingAuth(upReq.Header, r.Header)

	vault := p.mod.hub.Vault()
	switch provider {
	case "anthropic":
		realKey, hasKey := vault.LookupKey(r.Context(), projectID, "ANTHROPIC_API_KEY")
		if !hasKey {
			hub.WriteJSONError(w, http.StatusBadGateway, "ANTHROPIC_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("x-api-key", realKey)
	case "gemini":
		realKey, hasKey := vault.LookupKey(r.Context(), projectID, "GEMINI_API_KEY")
		if !hasKey {
			hub.WriteJSONError(w, http.StatusBadGateway, "GEMINI_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("x-goog-api-key", realKey)
	default:
		realKey, hasKey := vault.LookupKey(r.Context(), projectID, "OPENAI_API_KEY")
		if !hasKey {
			hub.WriteJSONError(w, http.StatusBadGateway, "OPENAI_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("Authorization", "Bearer "+realKey)
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream %s request failed: %v", provider, err))
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		if isHopByHopHeader(k) {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isSSE := strings.Contains(contentType, "text/event-stream")

	var capture bytes.Buffer
	const maxCapture = 4 << 20
	buf := make([]byte, 16*1024)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = w.Write(chunk)
			if canFlush {
				flusher.Flush()
			}
			if capture.Len() < maxCapture {
				rem := maxCapture - capture.Len()
				if len(chunk) > rem {
					capture.Write(chunk[:rem])
				} else {
					capture.Write(chunk)
				}
			}
		}
		if rErr != nil {
			break
		}
	}

	if run != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		usage := parseLLMUsage(provider, isSSE, capture.Bytes(), reqModel)
		if cost := estimateCostUSD(provider, usage); cost > 0 {
			p.recordSpend(run.ID, run.BudgetUSD, cost)
		}
	}
}

func (p *LLMProxy) recordSpend(runID string, budgetUSD, deltaUSD float64) {
	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	newSpent, err := p.mod.store.AddRunSpentUSD(bgCtx, runID, deltaUSD)
	if err != nil {
		log.Printf("[autonomous] failed updating spent_usd for run %s: %v", runID, err)
		return
	}
	updated, err := p.mod.store.GetRun(bgCtx, runID)
	if err != nil {
		return
	}
	p.mod.broker.PublishRun(updated)

	if budgetUSD > 0 && newSpent >= budgetUSD {
		p.tripBudgetExceeded(updated)
	}
}

func (p *LLMProxy) tripBudgetExceeded(run *autostore.AgentRun) {
	p.mu.Lock()
	if p.tripped[run.ID] {
		p.mu.Unlock()
		return
	}
	p.tripped[run.ID] = true
	p.mu.Unlock()

	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	msg := fmt.Sprintf("Run budget exceeded ($%.4f / $%.2f USD)", run.SpentUSD, run.BudgetUSD)
	errPayload, _ := json.Marshal(map[string]any{
		"code":       "budget_exceeded",
		"message":    msg,
		"spent_usd":  run.SpentUSD,
		"budget_usd": run.BudgetUSD,
	})
	if ev, err := p.mod.store.AppendRunEvent(bgCtx, run.ID, autoproto.EventError, errPayload); err == nil {
		p.mod.broker.PublishEvent(run.ID, ev)
	}

	reqID := "budget-" + uuid.NewString()[:8]
	_ = p.mod.store.UpdateRunState(bgCtx, run.ID, autoproto.RunStateNeedsHuman, reqID)

	statePayload, _ := json.Marshal(map[string]any{
		"state":                    autoproto.RunStateNeedsHuman,
		"reason":                   "budget_exceeded",
		"pending_human_request_id": reqID,
	})
	if ev, err := p.mod.store.AppendRunEvent(bgCtx, run.ID, autoproto.EventStateChange, statePayload); err == nil {
		p.mod.broker.PublishEvent(run.ID, ev)
	}

	if updated, err := p.mod.store.GetRun(bgCtx, run.ID); err == nil {
		p.mod.broker.PublishRun(updated)
		if p.mod.notifier != nil {
			p.mod.notifier.NotifyAsync("budget_exceeded", updated, msg)
		}
	}
}

// buildLLMProxyConfig computes selective per-provider LLMProxyRuntimeConfig
// so subscription OAuth / Vertex ADC providers are NEVER clobbered by proxying
// an unrelated provider.
func (m *Module) buildLLMProxyConfig(
	ctx context.Context,
	runID, envID, projectID, cliAdapter string,
	budgetUSD float64,
	env map[string]string,
	forceLLMProxy bool,
) *autoproto.LLMProxyRuntimeConfig {
	if m.llmProxy == nil {
		return nil
	}

	vault := m.hub.Vault()
	hasVaultAnthropic := false
	hasVaultOpenAI := false
	hasVaultGemini := false
	if vault != nil {
		_, hasVaultAnthropic = vault.LookupVaultKey(ctx, projectID, "ANTHROPIC_API_KEY")
		_, hasVaultOpenAI = vault.LookupVaultKey(ctx, projectID, "OPENAI_API_KEY")
		_, hasVaultGemini = vault.LookupVaultKey(ctx, projectID, "GEMINI_API_KEY")
	}

	hasClaudeOAuth := strings.TrimSpace(env["CLAUDE_CODE_OAUTH_TOKEN"]) != ""
	hasAgyADC := strings.EqualFold(strings.TrimSpace(env["AGY_ADC_AUTH"]), "true") ||
		strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS_JSON"]) != "" ||
		strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS"]) != ""

	adapter := strings.ToLower(strings.TrimSpace(cliAdapter))
	isClaude := adapter == "" || adapter == "claude-code" || adapter == "claude"
	isCodex := adapter == "codex"
	isAgy := adapter == "antigravity" || adapter == "agy"

	var providers autoproto.LLMProxyProviders

	// Anthropic provider selection
	if forceLLMProxy || m.cfg.AnthropicUpstream != "" || (budgetUSD > 0 && isClaude && hasVaultAnthropic) {
		providers.Anthropic = true
	} else if !hasClaudeOAuth && hasVaultAnthropic && (m.cfg.EnableLLMProxy || isClaude || (!isCodex && !isAgy)) {
		providers.Anthropic = true
	}

	// OpenAI provider selection
	if forceLLMProxy || m.cfg.OpenAIUpstream != "" || (budgetUSD > 0 && isCodex && hasVaultOpenAI) {
		providers.OpenAI = true
	} else if hasVaultOpenAI && (m.cfg.EnableLLMProxy || isCodex || (!isClaude && !isAgy)) {
		providers.OpenAI = true
	}

	// Gemini provider selection (never clobber personal Google OAuth or Vertex ADC
	// unless explicitly forced or a budget cap is configured alongside a Vault GEMINI_API_KEY).
	if forceLLMProxy || m.cfg.GeminiUpstream != "" || (budgetUSD > 0 && isAgy && hasVaultGemini) {
		providers.Gemini = true
	} else if !hasAgyADC && hasVaultGemini && (m.cfg.EnableLLMProxy || isAgy || (!isClaude && !isCodex)) {
		providers.Gemini = true
	}

	// When a budget cap is set with no Vault keys (e.g. host env keys or test upstreams),
	// activate the adapter's primary provider.
	if budgetUSD > 0 && !providers.Any() {
		switch {
		case isCodex:
			providers.OpenAI = true
		case isAgy:
			if !hasAgyADC {
				providers.Gemini = true
			}
		default:
			providers.Anthropic = true
		}
	}

	if !providers.Any() {
		// Clean up conflicting raw API keys when subscription OAuth / ADC is active.
		if isClaude && hasClaudeOAuth {
			delete(env, "ANTHROPIC_API_KEY")
		}
		if isAgy && hasAgyADC {
			delete(env, "GEMINI_API_KEY")
		}
		return nil
	}

	var tok string
	if runID != "" {
		tok = m.llmProxy.IssueRunToken(runID, envID, projectID, providers)
	} else {
		tok = m.llmProxy.IssueEnvToken(envID, projectID, providers)
	}

	cfg := &autoproto.LLMProxyRuntimeConfig{
		Enabled:   true,
		Token:     tok,
		Providers: providers,
	}
	if providers.Anthropic {
		cfg.ProviderBaseURLAnthropic = "http://127.0.0.1:9102/llm-proxy/anthropic"
		delete(env, "ANTHROPIC_API_KEY")
		if isClaude && (hasVaultAnthropic || budgetUSD > 0 || forceLLMProxy) {
			delete(env, "CLAUDE_CODE_OAUTH_TOKEN")
		}
	} else if isClaude && hasClaudeOAuth {
		delete(env, "ANTHROPIC_API_KEY")
	}

	if providers.OpenAI {
		cfg.ProviderBaseURLOpenAI = "http://127.0.0.1:9102/llm-proxy/openai"
		delete(env, "OPENAI_API_KEY")
	}

	if providers.Gemini {
		cfg.ProviderBaseURLGemini = "http://127.0.0.1:9102/llm-proxy/gemini"
		delete(env, "GEMINI_API_KEY")
		if isAgy && hasVaultGemini {
			delete(env, "GOOGLE_APPLICATION_CREDENTIALS_JSON")
			delete(env, "AGY_ADC_AUTH")
		}
	} else if isAgy && hasAgyADC {
		delete(env, "GEMINI_API_KEY")
	}

	return cfg
}

type llmUsage struct {
	Model         string
	InputTokens   int64
	OutputTokens  int64
	CacheRead     int64
	CacheCreation int64
}

func parseLLMUsage(provider string, isSSE bool, body []byte, fallbackModel string) llmUsage {
	u := llmUsage{Model: fallbackModel}
	if len(body) == 0 {
		return u
	}

	if isSSE {
		scanner := bufio.NewScanner(bytes.NewReader(body))
		scanner.Buffer(make([]byte, 32*1024), 2*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if raw == "" || raw == "[DONE]" {
				continue
			}
			mergeUsageJSON(&u, []byte(raw))
		}
		return u
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) == nil {
			for _, item := range items {
				mergeUsageJSON(&u, item)
			}
			return u
		}
	}

	mergeUsageJSON(&u, body)
	return u
}

func mergeUsageJSON(u *llmUsage, raw []byte) {
	var doc struct {
		Model        string `json:"model"`
		ModelVersion string `json:"modelVersion"`
		Usage        *struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			PromptTokens             int64 `json:"prompt_tokens"`
			CompletionTokens         int64 `json:"completion_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
		UsageMetadata *struct {
			PromptTokenCount        int64 `json:"promptTokenCount"`
			CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
			ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
			CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		} `json:"usageMetadata"`
		Message *struct {
			Model string `json:"model"`
			Usage *struct {
				InputTokens              int64 `json:"input_tokens"`
				OutputTokens             int64 `json:"output_tokens"`
				CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Response *struct {
			Model string `json:"model"`
			Usage *struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	if doc.Model != "" {
		u.Model = doc.Model
	} else if doc.ModelVersion != "" {
		u.Model = doc.ModelVersion
	}
	if doc.UsageMetadata != nil {
		um := doc.UsageMetadata
		cached := um.CachedContentTokenCount
		if cached < 0 {
			cached = 0
		}
		promptTotal := um.PromptTokenCount
		if promptTotal < 0 {
			promptTotal = 0
		}
		if promptTotal > 0 && promptTotal >= u.InputTokens+u.CacheRead {
			nonCached := promptTotal - cached
			if nonCached < 0 {
				nonCached = 0
			}
			u.InputTokens = nonCached
			if cached > u.CacheRead {
				u.CacheRead = cached
			}
		} else if cached > u.CacheRead {
			delta := cached - u.CacheRead
			if u.InputTokens >= delta {
				u.InputTokens -= delta
			}
			u.CacheRead = cached
		}
		outTok := um.CandidatesTokenCount + um.ThoughtsTokenCount
		if outTok > u.OutputTokens {
			u.OutputTokens = outTok
		}
	}
	if doc.Usage != nil {
		inTok := doc.Usage.InputTokens
		if inTok == 0 {
			inTok = doc.Usage.PromptTokens
		}
		outTok := doc.Usage.OutputTokens
		if outTok == 0 {
			outTok = doc.Usage.CompletionTokens
		}
		if inTok > u.InputTokens {
			u.InputTokens = inTok
		}
		if outTok > u.OutputTokens {
			u.OutputTokens = outTok
		}
		if doc.Usage.CacheReadInputTokens > u.CacheRead {
			u.CacheRead = doc.Usage.CacheReadInputTokens
		}
		if doc.Usage.CacheCreationInputTokens > u.CacheCreation {
			u.CacheCreation = doc.Usage.CacheCreationInputTokens
		}
	}
	if doc.Message != nil {
		if doc.Message.Model != "" {
			u.Model = doc.Message.Model
		}
		if doc.Message.Usage != nil {
			if doc.Message.Usage.InputTokens > u.InputTokens {
				u.InputTokens = doc.Message.Usage.InputTokens
			}
			if doc.Message.Usage.OutputTokens > u.OutputTokens {
				u.OutputTokens = doc.Message.Usage.OutputTokens
			}
			if doc.Message.Usage.CacheReadInputTokens > u.CacheRead {
				u.CacheRead = doc.Message.Usage.CacheReadInputTokens
			}
			if doc.Message.Usage.CacheCreationInputTokens > u.CacheCreation {
				u.CacheCreation = doc.Message.Usage.CacheCreationInputTokens
			}
		}
	}
	if doc.Response != nil {
		if doc.Response.Model != "" {
			u.Model = doc.Response.Model
		}
		if doc.Response.Usage != nil {
			if doc.Response.Usage.InputTokens > u.InputTokens {
				u.InputTokens = doc.Response.Usage.InputTokens
			}
			if doc.Response.Usage.OutputTokens > u.OutputTokens {
				u.OutputTokens = doc.Response.Usage.OutputTokens
			}
		}
	}
}

func estimateCostUSD(provider string, u llmUsage) float64 {
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheRead == 0 && u.CacheCreation == 0 {
		return 0
	}
	m := strings.ToLower(u.Model)
	inPerM, outPerM := 3.0, 15.0
	switch {
	case strings.Contains(m, "opus"):
		inPerM, outPerM = 15.0, 75.0
	case strings.Contains(m, "haiku"):
		inPerM, outPerM = 0.80, 4.0
	case strings.Contains(m, "sonnet"):
		inPerM, outPerM = 3.0, 15.0
	case strings.Contains(m, "gpt-4o-mini"), strings.Contains(m, "o3-mini"), strings.Contains(m, "o4-mini"):
		inPerM, outPerM = 0.60, 2.40
	case strings.Contains(m, "gpt-4o"), strings.Contains(m, "codex"), strings.Contains(m, "gpt-5"):
		inPerM, outPerM = 2.50, 10.0
	case provider == "gemini" || strings.Contains(m, "gemini"):
		switch {
		case strings.Contains(m, "flash-lite"), strings.Contains(m, "hydrogen"):
			inPerM, outPerM = 0.10, 0.40
		case strings.Contains(m, "flash"), strings.Contains(m, "carbon"):
			inPerM, outPerM = 0.50, 3.0
		default:
			inPerM, outPerM = 2.0, 12.0
		}
	case provider == "openai":
		inPerM, outPerM = 2.50, 10.0
	}

	return (float64(u.InputTokens) * inPerM / 1_000_000.0) +
		(float64(u.OutputTokens) * outPerM / 1_000_000.0) +
		(float64(u.CacheCreation) * inPerM * 1.25 / 1_000_000.0) +
		(float64(u.CacheRead) * inPerM * 0.10 / 1_000_000.0)
}

func extractModelFromJSON(raw []byte) string {
	var m struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(raw, &m) == nil {
		return m.Model
	}
	return ""
}

func extractGeminiModelFromPath(path string) string {
	const marker = "/models/"
	idx := strings.Index(path, marker)
	if idx < 0 {
		return ""
	}
	rest := path[idx+len(marker):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	return strings.TrimSpace(rest)
}

func writeBudgetExceeded(w http.ResponseWriter, spent, budget float64) {
	hub.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": map[string]any{
			"type":       "budget_exceeded",
			"message":    fmt.Sprintf("run budget exceeded ($%.4f / $%.2f USD)", spent, budget),
			"spent_usd":  spent,
			"budget_usd": budget,
		},
	})
}

func copyHeadersExcludingAuth(dst, src http.Header) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "x-api-key" || lk == "x-goog-api-key" || isHopByHopHeader(k) {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func isHopByHopHeader(k string) bool {
	switch strings.ToLower(k) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailers", "transfer-encoding", "upgrade", "host", "content-length":
		return true
	default:
		return false
	}
}

type singleConnListener struct {
	conn   net.Conn
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newSingleConnListener(ctx context.Context, conn net.Conn) *singleConnListener {
	ln := &singleConnListener{
		conn:   conn,
		ch:     make(chan net.Conn, 1),
		closed: make(chan struct{}),
	}
	wrapped := &notifyCloseConn{Conn: conn, onClose: ln.Close}
	ln.ch <- wrapped
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
		case <-ln.closed:
		}
	}()
	return ln
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
	})
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	if l.conn != nil && l.conn.LocalAddr() != nil {
		return l.conn.LocalAddr()
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

type notifyCloseConn struct {
	net.Conn
	onClose func() error
	once    sync.Once
}

func (c *notifyCloseConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		if c.onClose != nil {
			_ = c.onClose()
		}
	})
	return err
}
