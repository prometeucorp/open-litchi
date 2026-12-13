package controlplane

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

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/google/uuid"
)

const (
	defaultAnthropicUpstream = "https://api.anthropic.com"
	defaultOpenAIUpstream    = "https://api.openai.com"
	defaultGeminiUpstream    = "https://generativelanguage.googleapis.com"
)

type proxyTokenEntry struct {
	SessionID string
	ProjectID string
}

// LLMProxy forwards Anthropic, OpenAI & Gemini API requests using ephemeral per-session
// tokens, injects real keys from Vault/env, accounts token spend, and enforces budget_usd.
type LLMProxy struct {
	server            *Server
	anthropicUpstream string
	openaiUpstream    string
	geminiUpstream    string
	client            *http.Client

	mu            sync.RWMutex
	tokens        map[string]proxyTokenEntry
	sessionTokens map[string]string
	tripped       map[string]bool
}

func NewLLMProxy(s *Server, anthropicUpstream, openaiUpstream, geminiUpstream string) *LLMProxy {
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
		server:            s,
		anthropicUpstream: strings.TrimRight(anthropicUpstream, "/"),
		openaiUpstream:    strings.TrimRight(openaiUpstream, "/"),
		geminiUpstream:    strings.TrimRight(geminiUpstream, "/"),
		client:            &http.Client{Timeout: 0},
		tokens:            make(map[string]proxyTokenEntry),
		sessionTokens:     make(map[string]string),
		tripped:           make(map[string]bool),
	}
}

// IssueToken creates or rotates an ephemeral LLM proxy token bound to sessionID.
func (p *LLMProxy) IssueToken(sessionID, projectID string) string {
	b := make([]byte, 24)
	_, _ = io.ReadFull(rand.Reader, b)
	tok := "litchi-llm-" + hex.EncodeToString(b)

	p.mu.Lock()
	if old, ok := p.sessionTokens[sessionID]; ok {
		delete(p.tokens, old)
	}
	p.tokens[tok] = proxyTokenEntry{SessionID: sessionID, ProjectID: projectID}
	p.sessionTokens[sessionID] = tok
	delete(p.tripped, sessionID)
	p.mu.Unlock()

	return tok
}

// RevokeSession invalidates any ephemeral LLM proxy token for sessionID.
func (p *LLMProxy) RevokeSession(sessionID string) {
	p.mu.Lock()
	if old, ok := p.sessionTokens[sessionID]; ok {
		delete(p.tokens, old)
		delete(p.sessionTokens, sessionID)
	}
	delete(p.tripped, sessionID)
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
	if tok, ok := parseBearerToken(r.Header.Get("Authorization")); ok {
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
func (p *LLMProxy) HandleStream(ctx context.Context, hdr protocol.StreamHeader, conn net.Conn) {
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
		writeJSONError(w, http.StatusNotFound, "unknown llm-proxy provider")
		return
	}
	if strippedPath == "" {
		strippedPath = "/"
	}

	entry, ok := p.lookupToken(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid llm proxy token")
		return
	}

	sess, err := p.server.store.GetSession(r.Context(), entry.SessionID)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "session not found")
		return
	}

	// Enforce budget cap BEFORE forwarding to upstream provider.
	if sess.BudgetUSD > 0 && sess.SpentUSD >= sess.BudgetUSD {
		p.tripBudgetExceeded(sess)
		writeBudgetExceeded(w, sess.SpentUSD, sess.BudgetUSD)
		return
	}

	// Read request body (capped at 16 MiB) to extract model hint and forward cleanly.
	var reqBody []byte
	if r.Body != nil {
		var rErr error
		reqBody, rErr = io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if rErr != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
	}
	reqModel := extractModelFromJSON(reqBody)
	if reqModel == "" && provider == "gemini" {
		reqModel = extractGeminiModelFromPath(strippedPath)
	}

	targetURL, err := url.Parse(upstreamBase + strippedPath)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid upstream url")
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
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	copyHeadersExcludingAuth(upReq.Header, r.Header)

	switch provider {
	case "anthropic":
		realKey, hasKey := p.server.vault.LookupKey(r.Context(), sess.ProjectID, "ANTHROPIC_API_KEY")
		if !hasKey {
			writeJSONError(w, http.StatusBadGateway, "ANTHROPIC_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("x-api-key", realKey)
	case "gemini":
		realKey, hasKey := p.server.vault.LookupKey(r.Context(), sess.ProjectID, "GEMINI_API_KEY")
		if !hasKey {
			writeJSONError(w, http.StatusBadGateway, "GEMINI_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("x-goog-api-key", realKey)
	default:
		realKey, hasKey := p.server.vault.LookupKey(r.Context(), sess.ProjectID, "OPENAI_API_KEY")
		if !hasKey {
			writeJSONError(w, http.StatusBadGateway, "OPENAI_API_KEY not configured in vault or environment")
			return
		}
		upReq.Header.Set("Authorization", "Bearer "+realKey)
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream %s request failed: %v", provider, err))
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

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		usage := parseLLMUsage(provider, isSSE, capture.Bytes(), reqModel)
		if cost := estimateCostUSD(provider, usage); cost > 0 {
			p.recordSpend(sess.ID, sess.BudgetUSD, cost)
		}
	}
}

func (p *LLMProxy) recordSpend(sessionID string, budgetUSD, deltaUSD float64) {
	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	newSpent, err := p.server.store.AddSessionSpentUSD(bgCtx, sessionID, deltaUSD)
	if err != nil {
		log.Printf("[controlplane] failed updating spent_usd for %s: %v", sessionID, err)
		return
	}
	updated, err := p.server.store.GetSession(bgCtx, sessionID)
	if err != nil {
		return
	}
	p.server.broker.PublishSession(updated)

	if budgetUSD > 0 && newSpent >= budgetUSD {
		p.tripBudgetExceeded(updated)
	}
}

func (p *LLMProxy) tripBudgetExceeded(sess *store.Session) {
	p.mu.Lock()
	if p.tripped[sess.ID] {
		p.mu.Unlock()
		return
	}
	p.tripped[sess.ID] = true
	p.mu.Unlock()

	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	msg := fmt.Sprintf("Session budget exceeded ($%.4f / $%.2f USD)", sess.SpentUSD, sess.BudgetUSD)
	errPayload, _ := json.Marshal(map[string]any{
		"code":       "budget_exceeded",
		"message":    msg,
		"spent_usd":  sess.SpentUSD,
		"budget_usd": sess.BudgetUSD,
	})
	if ev, err := p.server.store.AppendEvent(bgCtx, sess.ID, protocol.EventError, errPayload); err == nil {
		p.server.broker.PublishEvent(sess.ID, ev)
	}

	reqID := "budget-" + uuid.NewString()[:8]
	_ = p.server.store.UpdateSessionState(bgCtx, sess.ID, protocol.StateNeedsHuman, reqID, "")

	statePayload, _ := json.Marshal(map[string]any{
		"state":                    protocol.StateNeedsHuman,
		"reason":                   "budget_exceeded",
		"pending_human_request_id": reqID,
	})
	if ev, err := p.server.store.AppendEvent(bgCtx, sess.ID, protocol.EventStateChange, statePayload); err == nil {
		p.server.broker.PublishEvent(sess.ID, ev)
	}

	if updated, err := p.server.store.GetSession(bgCtx, sess.ID); err == nil {
		p.server.broker.PublishSession(updated)
		if p.server.notifier != nil {
			p.server.notifier.NotifyAsync("budget_exceeded", updated, msg)
		}
	}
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
	// USD per 1M tokens (input, output).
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

	cost := (float64(u.InputTokens) * inPerM / 1_000_000.0) +
		(float64(u.OutputTokens) * outPerM / 1_000_000.0) +
		(float64(u.CacheCreation) * inPerM * 1.25 / 1_000_000.0) +
		(float64(u.CacheRead) * inPerM * 0.10 / 1_000_000.0)
	return cost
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
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": map[string]any{
			"type":       "budget_exceeded",
			"message":    fmt.Sprintf("session budget exceeded ($%.4f / $%.2f USD)", spent, budget),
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

// singleConnListener adapts a single net.Conn (yamux stream) to net.Listener for http.Server.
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
