package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	maxJSONBodyBytes = 1 << 20 // 1 MiB
	nodeCallTimeout  = 30 * time.Second
	startCallTimeout = 5 * time.Minute
)

type createProjectRequest struct {
	Name          string `json:"name"`
	RepoURL       string `json:"repo_url"`
	DefaultBranch string `json:"default_branch"`
	BlueprintYAML string `json:"blueprint_yaml"`
}

type createSessionRequest struct {
	ProjectID      string            `json:"project_id"`
	NodeID         string            `json:"node_id"`
	Title          string            `json:"title"`
	Prompt         string            `json:"prompt"`
	RepoURL        string            `json:"repo_url"`
	DefaultBranch  string            `json:"default_branch"`
	CLIAdapter     string            `json:"cli_adapter"`
	RuntimeType    string            `json:"runtime_type"`
	VCPU           int               `json:"vcpu"`
	MemoryMB       int               `json:"memory_mb"`
	DiskGB         int               `json:"disk_gb"`
	BlueprintYAML  string            `json:"blueprint_yaml"`
	Env            map[string]string `json:"env"`
	Persistent     bool              `json:"persistent"`
	BudgetUSD      float64           `json:"budget_usd"`
	IdleTimeoutSec int               `json:"idle_timeout_sec"`
	TriggerType    string            `json:"trigger_type"`
	TriggerRef     string            `json:"trigger_ref"`
	UseLLMProxy    bool              `json:"use_llm_proxy"`
}

type sessionMessageRequest struct {
	Message   string `json:"message"`
	Reply     string `json:"reply"`
	RequestID string `json:"request_id"`
}

type sessionTakeoverRequest struct {
	Active bool `json:"active"`
}

type sessionStopRequest struct {
	Force bool `json:"force"`
}

type sessionDetailResponse struct {
	Session   *store.Session   `json:"session"`
	Artifacts []store.Artifact `json:"artifacts"`
	Previews  []store.Preview  `json:"previews"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": version.Version,
		"commit":  version.Commit,
	})
}

func (s *Server) handleAPINotFound(w http.ResponseWriter, r *http.Request) {
	writeJSONError(w, http.StatusNotFound, "not found")
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.store.ListNodes(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, projects)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req createProjectRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	req.RepoURL = strings.TrimSpace(req.RepoURL)
	req.DefaultBranch = strings.TrimSpace(req.DefaultBranch)
	if req.Name == "" || req.RepoURL == "" {
		writeJSONError(w, http.StatusBadRequest, "name and repo_url are required")
		return
	}
	if req.DefaultBranch == "" {
		req.DefaultBranch = "main"
	}
	if strings.TrimSpace(req.BlueprintYAML) != "" {
		if _, err := blueprint.Parse([]byte(req.BlueprintYAML)); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	proj := store.Project{
		ID:            uuid.NewString(),
		Name:          req.Name,
		RepoURL:       req.RepoURL,
		DefaultBranch: req.DefaultBranch,
		BlueprintYAML: req.BlueprintYAML,
	}
	if err := s.store.CreateProject(r.Context(), proj); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := s.store.GetProject(r.Context(), proj.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, stored)
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetProject(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req struct {
		Name          *string `json:"name"`
		RepoURL       *string `json:"repo_url"`
		DefaultBranch *string `json:"default_branch"`
		BlueprintYAML *string `json:"blueprint_yaml"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name != nil {
		if n := strings.TrimSpace(*req.Name); n != "" {
			existing.Name = n
		}
	}
	if req.RepoURL != nil {
		if u := strings.TrimSpace(*req.RepoURL); u != "" {
			existing.RepoURL = u
		}
	}
	if req.DefaultBranch != nil {
		if b := strings.TrimSpace(*req.DefaultBranch); b != "" {
			existing.DefaultBranch = b
		}
	}
	if req.BlueprintYAML != nil {
		if strings.TrimSpace(*req.BlueprintYAML) != "" {
			if _, err := blueprint.Parse([]byte(*req.BlueprintYAML)); err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		existing.BlueprintYAML = *req.BlueprintYAML
	}

	if err := s.store.UpdateProject(r.Context(), *existing); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	stored, status, err := s.createAndStartSession(r.Context(), req)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, stored)
}

func (s *Server) createAndStartSession(ctx context.Context, req createSessionRequest) (*store.Session, int, error) {
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		return nil, http.StatusBadRequest, errors.New("prompt is required")
	}

	repoURL := strings.TrimSpace(req.RepoURL)
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	blueprintYAML := req.BlueprintYAML

	if req.ProjectID != "" {
		proj, err := s.store.GetProject(ctx, req.ProjectID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("project not found")
		}
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		if repoURL == "" {
			repoURL = proj.RepoURL
		}
		if defaultBranch == "" {
			defaultBranch = proj.DefaultBranch
		}
		if strings.TrimSpace(blueprintYAML) == "" {
			blueprintYAML = proj.BlueprintYAML
		}
	}

	bp, err := blueprint.Parse([]byte(blueprintYAML))
	if err != nil {
		return nil, http.StatusBadRequest, err
	}

	cliAdapter := strings.TrimSpace(req.CLIAdapter)
	if cliAdapter == "" {
		cliAdapter = bp.Agent.DefaultCLI
	}
	cliAdapter = normalizeCLIAdapter(cliAdapter)

	runtimeType := strings.TrimSpace(req.RuntimeType)
	if runtimeType == "" {
		runtimeType = bp.Runtime.Type
	}
	if runtimeType != "vm" && runtimeType != "container" {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid runtime_type %q (expected vm or container)", runtimeType)
	}

	decision, err := s.SelectNode(ctx, ScheduleRequest{
		PreferredNodeID: strings.TrimSpace(req.NodeID),
		ProjectID:       req.ProjectID,
		NodeTags:        bp.Runtime.NodeTags,
		RuntimeType:     runtimeType,
	})
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}

	vcpu := req.VCPU
	if vcpu <= 0 {
		vcpu = bp.Runtime.VCPU
	}
	memoryMB := req.MemoryMB
	if memoryMB <= 0 {
		memoryMB = bp.MemoryMB()
	}
	diskGB := req.DiskGB
	if diskGB <= 0 {
		diskGB = bp.DiskGB()
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	budgetUSD := req.BudgetUSD
	if budgetUSD <= 0 && bp.Agent.MaxBudgetUSD > 0 {
		budgetUSD = bp.Agent.MaxBudgetUSD
	}
	triggerType := strings.TrimSpace(req.TriggerType)
	if triggerType == "" {
		triggerType = "ui"
	}

	sessionID := uuid.NewString()
	shortID := sessionID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = deriveSessionTitle(req.Prompt)
	}

	sess := store.Session{
		ID:             sessionID,
		ProjectID:      req.ProjectID,
		NodeID:         decision.NodeID,
		SnapshotID:     decision.SnapshotID,
		TriggerType:    triggerType,
		TriggerRef:     strings.TrimSpace(req.TriggerRef),
		Title:          title,
		Prompt:         req.Prompt,
		RepoURL:        repoURL,
		DefaultBranch:  defaultBranch,
		BranchName:     fmt.Sprintf("litchi/%s", shortID),
		CLIAdapter:     cliAdapter,
		RuntimeType:    runtimeType,
		VCPU:           vcpu,
		MemoryMB:       memoryMB,
		DiskGB:         diskGB,
		State:          protocol.StateQueued,
		BlueprintYAML:  blueprintYAML,
		Persistent:     req.Persistent,
		BudgetUSD:      budgetUSD,
		IdleTimeoutSec: req.IdleTimeoutSec,
	}

	if err := s.store.CreateSession(ctx, sess); err != nil {
		return nil, http.StatusInternalServerError, err
	}

	statePayload, _ := json.Marshal(map[string]any{"state": protocol.StateQueued})
	if ev, err := s.store.AppendEvent(ctx, sessionID, protocol.EventStateChange, statePayload); err == nil {
		s.broker.PublishEvent(sessionID, ev)
	}

	stored, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	s.broker.PublishSession(stored)

	timeoutSec := int(bp.TimeoutDuration().Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 3600
	}

	runtimeEnv, llmCfg, gitToken := s.buildRuntimeInjection(ctx, stored, req.Env, req.UseLLMProxy)
	snapSource := decision.SnapshotSourceName

	s.spawnBackground(func() {
		s.startSessionAsync(*stored, timeoutSec, runtimeEnv, snapSource, llmCfg, gitToken)
	})

	return stored, http.StatusCreated, nil
}

func (s *Server) buildRuntimeInjection(ctx context.Context, sess *store.Session, extraEnv map[string]string, forceLLMProxy bool) (map[string]string, *protocol.LLMProxyRuntimeConfig, string) {
	env := make(map[string]string)
	if s.vault != nil {
		if vaultEnv, err := s.vault.SessionEnv(ctx, sess.ProjectID); err == nil {
			for k, v := range vaultEnv {
				env[k] = v
			}
		}
	}
	for k, v := range extraEnv {
		env[k] = sanitizeSecretValue(k, v)
	}

	gitToken := sanitizeSecretValue("GITHUB_TOKEN", extraEnv["GITHUB_TOKEN"])
	if gitToken == "" {
		gitToken = sanitizeSecretValue("GIT_TOKEN", extraEnv["GIT_TOKEN"])
	}
	if gitToken == "" {
		gitToken = s.vault.LookupGitToken(ctx, sess.ProjectID)
	}

	hasClaudeOAuthToken := strings.TrimSpace(env["CLAUDE_CODE_OAUTH_TOKEN"]) != ""
	hasAgyADCAuth := strings.EqualFold(strings.TrimSpace(env["AGY_ADC_AUTH"]), "true") ||
		strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS_JSON"]) != "" ||
		strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS"]) != ""
	hasVaultAnthropicKey := false
	hasVaultOpenAIKey := false
	hasVaultGeminiKey := false
	if s.vault != nil {
		if _, ok := s.vault.LookupVaultKey(ctx, sess.ProjectID, "ANTHROPIC_API_KEY"); ok {
			hasVaultAnthropicKey = true
		}
		if _, ok := s.vault.LookupVaultKey(ctx, sess.ProjectID, "OPENAI_API_KEY"); ok {
			hasVaultOpenAIKey = true
		}
		if _, ok := s.vault.LookupVaultKey(ctx, sess.ProjectID, "GEMINI_API_KEY"); ok {
			hasVaultGeminiKey = true
		}
	}

	cliAdapter := strings.ToLower(normalizeCLIAdapter(sess.CLIAdapter))
	isClaudeSession := cliAdapter == "" || cliAdapter == "claude-code" || cliAdapter == "claude"
	isCodexSession := cliAdapter == "codex"
	isAntigravitySession := cliAdapter == "antigravity"

	// Adapter-aware auto-proxy selection:
	// - Claude Code with CLAUDE_CODE_OAUTH_TOKEN uses subscription auth (zero per-token
	//   API cost) unless LLMProxy is explicitly requested or a budget cap is configured.
	// - Antigravity with ADC (AGY_ADC_AUTH=true or GOOGLE_APPLICATION_CREDENTIALS_JSON)
	//   bypasses the Gemini Developer API LLMProxy unless explicitly forced or a budget cap
	//   is configured alongside a Vault GEMINI_API_KEY.
	// - Otherwise Claude Code activates LLMProxy for ANTHROPIC_API_KEY, Codex for
	//   OPENAI_API_KEY, Antigravity for GEMINI_API_KEY, and other adapters when any
	//   provider key exists in Vault.
	var hasVaultLLMKey bool
	switch {
	case isClaudeSession:
		if !hasClaudeOAuthToken {
			hasVaultLLMKey = hasVaultAnthropicKey
		}
	case isCodexSession:
		hasVaultLLMKey = hasVaultOpenAIKey
	case isAntigravitySession:
		if !hasAgyADCAuth {
			hasVaultLLMKey = hasVaultGeminiKey
		}
	default:
		hasVaultLLMKey = hasVaultAnthropicKey || hasVaultOpenAIKey || hasVaultGeminiKey
	}

	useProxy := forceLLMProxy ||
		sess.BudgetUSD > 0 ||
		s.cfg.EnableLLMProxy ||
		s.cfg.AnthropicUpstream != "" ||
		s.cfg.OpenAIUpstream != "" ||
		s.cfg.GeminiUpstream != "" ||
		hasVaultLLMKey

	if isAntigravitySession && hasAgyADCAuth {
		useProxy = forceLLMProxy || (sess.BudgetUSD > 0 && hasVaultGeminiKey)
	} else if isAntigravitySession && !hasAgyADCAuth && !hasVaultGeminiKey &&
		strings.TrimSpace(env["GEMINI_API_KEY"]) == "" &&
		s.cfg.GeminiUpstream == "" && !forceLLMProxy {
		// Personal Google OAuth Antigravity session without a Gemini API key:
		// never let global EnableLLMProxy (or non-Gemini upstreams configured
		// for Claude/Codex) inject a bogus ephemeral GEMINI_API_KEY that would
		// force modelProvider="gemini" and block personal OAuth login.
		useProxy = false
	}

	var llmCfg *protocol.LLMProxyRuntimeConfig
	if useProxy && s.llmProxy != nil {
		tok := s.llmProxy.IssueToken(sess.ID, sess.ProjectID)
		llmCfg = &protocol.LLMProxyRuntimeConfig{
			Enabled:                  true,
			Token:                    tok,
			ProviderBaseURLAnthropic: "http://127.0.0.1:9102/llm-proxy/anthropic",
			ProviderBaseURLOpenAI:    "http://127.0.0.1:9102/llm-proxy/openai",
			ProviderBaseURLGemini:    "http://127.0.0.1:9102/llm-proxy/gemini",
		}
		// Never expose raw LLM provider keys inside the VM when the LLM proxy is active.
		delete(env, "ANTHROPIC_API_KEY")
		delete(env, "OPENAI_API_KEY")
		delete(env, "GEMINI_API_KEY")
		// When LLMProxy is active with an Anthropic API key (e.g. budget_usd > 0),
		// prevent CLAUDE_CODE_OAUTH_TOKEN from conflicting with proxied API key billing.
		if isClaudeSession && hasVaultAnthropicKey {
			delete(env, "CLAUDE_CODE_OAUTH_TOKEN")
		}
		// When LLMProxy is active for Antigravity with a Vault GEMINI_API_KEY (e.g. budget_usd > 0),
		// prevent ADC env vars from overriding proxied Gemini Developer API billing.
		if isAntigravitySession && hasVaultGeminiKey {
			delete(env, "GOOGLE_APPLICATION_CREDENTIALS_JSON")
			delete(env, "AGY_ADC_AUTH")
		}
	} else if isClaudeSession && hasClaudeOAuthToken {
		// Subscription OAuth token is active for Claude Code: strip raw ANTHROPIC_API_KEY
		// so Claude Code cleanly authenticates via subscription without auth conflict.
		delete(env, "ANTHROPIC_API_KEY")
	} else if isAntigravitySession && hasAgyADCAuth {
		// Enterprise/Vertex ADC is active for Antigravity: strip raw GEMINI_API_KEY so
		// agy cleanly authenticates via ADC without Gemini API key conflict.
		delete(env, "GEMINI_API_KEY")
	}

	return env, llmCfg, gitToken
}

func normalizeCLIAdapter(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "claude-code"
	}
	switch strings.ToLower(s) {
	case "agy", "antigravity":
		return "antigravity"
	default:
		return s
	}
}

func (s *Server) startSessionAsync(
	sess store.Session,
	timeoutSec int,
	env map[string]string,
	snapshotSourceName string,
	llmCfg *protocol.LLMProxyRuntimeConfig,
	gitToken string,
) {
	ctx, cancel := context.WithTimeout(s.ctx, startCallTimeout)
	defer cancel()

	params := protocol.SessionStartParams{
		SessionID:          sess.ID,
		ProjectID:          sess.ProjectID,
		RepoURL:            sess.RepoURL,
		DefaultBranch:      sess.DefaultBranch,
		BranchName:         sess.BranchName,
		Prompt:             sess.Prompt,
		CLIAdapter:         sess.CLIAdapter,
		RuntimeType:        sess.RuntimeType,
		VCPU:               sess.VCPU,
		MemoryMB:           sess.MemoryMB,
		DiskGB:             sess.DiskGB,
		TimeoutSec:         timeoutSec,
		BlueprintYAML:      sess.BlueprintYAML,
		Env:                env,
		SnapshotSourceName: snapshotSourceName,
		Persistent:         sess.Persistent,
		BudgetUSD:          sess.BudgetUSD,
		LLMProxy:           llmCfg,
		GitToken:           gitToken,
		ProtectBranches:    defaultProtectBranches(sess.DefaultBranch),
	}

	var res protocol.SessionStartResult
	err := s.hub.CallNode(ctx, sess.NodeID, "node.session.start", params, &res)

	// If server is shutting down, do not overwrite persisted session state.
	if s.ctx.Err() != nil {
		return
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer bgCancel()

	if err != nil {
		errMsg := err.Error()
		if gitToken != "" {
			errMsg = strings.ReplaceAll(errMsg, gitToken, "[REDACTED]")
		}
		log.Printf("[controlplane] node.session.start failed for session %s on node %s: %s", sess.ID, sess.NodeID, errMsg)
		if _, getErr := s.store.GetSession(bgCtx, sess.ID); errors.Is(getErr, store.ErrNotFound) {
			return
		}
		if uErr := s.store.UpdateSessionState(bgCtx, sess.ID, protocol.StateFailed, "", ""); uErr != nil {
			log.Printf("[controlplane] failed to mark session %s failed: %v", sess.ID, uErr)
			return
		}
		errPayload, _ := json.Marshal(map[string]any{
			"message": errMsg,
			"phase":   "start",
		})
		if ev, aErr := s.store.AppendEvent(bgCtx, sess.ID, protocol.EventError, errPayload); aErr == nil {
			s.broker.PublishEvent(sess.ID, ev)
		}
		statePayload, _ := json.Marshal(map[string]any{
			"state":  protocol.StateFailed,
			"reason": errMsg,
		})
		if ev, aErr := s.store.AppendEvent(bgCtx, sess.ID, protocol.EventStateChange, statePayload); aErr == nil {
			s.broker.PublishEvent(sess.ID, ev)
		}
		if updated, gErr := s.store.GetSession(bgCtx, sess.ID); gErr == nil {
			s.broker.PublishSession(updated)
			if s.notifier != nil {
				s.notifier.NotifyAsync("failed", updated, errMsg)
			}
		}
		return
	}

	if res.InstanceName != "" {
		if uErr := s.store.UpdateSessionInstanceName(bgCtx, sess.ID, res.InstanceName); uErr == nil {
			if updated, gErr2 := s.store.GetSession(bgCtx, sess.ID); gErr2 == nil {
				s.broker.PublishSession(updated)
			}
		}
	}
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	artifacts, err := s.store.ListArtifacts(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	previews, err := s.store.ListPreviews(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sessionDetailResponse{
		Session:   sess,
		Artifacts: artifacts,
		Previews:  previews,
	})
}

func (s *Server) handleSessionMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req sessionMessageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = strings.TrimSpace(req.Reply)
	}
	if msg == "" {
		writeJSONError(w, http.StatusBadRequest, "message is required")
		return
	}

	ev, err := s.deliverMessageToSession(r.Context(), id, msg, strings.TrimSpace(req.RequestID))
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": ev})
}

func (s *Server) deliverMessageToSession(ctx context.Context, id, msg, reqID string) (*store.SessionEvent, error) {
	sess, err := s.store.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if sess.NodeID == "" {
		return nil, fmt.Errorf("%w: session has no assigned node", ErrNodeOffline)
	}

	// M2 Auto-Resume: transparently wake hibernated sessions when a message arrives.
	if sess.State == protocol.StateHibernated {
		resumed, rErr := s.resumeSession(ctx, id)
		if rErr != nil {
			return nil, rErr
		}
		sess = resumed
	}

	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	if reqID != "" || sess.PendingHumanRequestID != "" {
		if reqID == "" {
			reqID = sess.PendingHumanRequestID
		}
		if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.human_reply", protocol.SessionHumanReplyParams{
			SessionID: id,
			RequestID: reqID,
			Reply:     msg,
		}, nil); err != nil {
			return nil, err
		}

		evPayload := s.buildHumanReplyEventPayload(ctx, id, reqID, msg)
		ev, err := s.store.AppendEvent(ctx, id, protocol.EventHumanReply, evPayload)
		if err != nil {
			return nil, err
		}
		s.broker.PublishEvent(id, ev)

		// Re-read current session after RPC so we clear pending human request without
		// clobbering any newer state transition already sent by the node.
		if cur, gErr := s.store.GetSession(ctx, id); gErr == nil {
			if cur.PendingHumanRequestID == reqID || (cur.PendingHumanRequestID == "" && cur.State == protocol.StateNeedsHuman) {
				nextState := cur.State
				if nextState == protocol.StateNeedsHuman {
					nextState = protocol.StateRunning
				}
				if uErr := s.store.UpdateSessionState(ctx, id, nextState, "", ""); uErr == nil {
					if updated, gErr2 := s.store.GetSession(ctx, id); gErr2 == nil {
						s.broker.PublishSession(updated)
					}
				}
			}
		}

		return ev, nil
	}

	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.send_message", protocol.SessionMessageParams{
		SessionID: id,
		Message:   msg,
	}, nil); err != nil {
		return nil, err
	}

	evPayload, _ := json.Marshal(map[string]any{"message": msg})
	ev, err := s.store.AppendEvent(ctx, id, protocol.EventUserMessage, evPayload)
	if err != nil {
		return nil, err
	}
	s.broker.PublishEvent(id, ev)
	return ev, nil
}

const agyAuthRequestIDPrefix = "agy-auth-"

func (s *Server) isAuthLoginHumanRequest(ctx context.Context, sessionID, reqID string) bool {
	if strings.HasPrefix(reqID, agyAuthRequestIDPrefix) {
		return true
	}
	if reqID == "" || s.store == nil {
		return false
	}
	events, err := s.store.ListEvents(ctx, sessionID, 0)
	if err != nil {
		return false
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != protocol.EventHumanRequest {
			continue
		}
		var payload struct {
			RequestID string `json:"request_id"`
			Kind      string `json:"kind"`
		}
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			continue
		}
		if payload.RequestID == reqID {
			return payload.Kind == "auth_login"
		}
	}
	return false
}

func (s *Server) buildHumanReplyEventPayload(ctx context.Context, sessionID, reqID, msg string) json.RawMessage {
	if s.isAuthLoginHumanRequest(ctx, sessionID, reqID) {
		switch strings.ToLower(strings.TrimSpace(msg)) {
		case "retry", "new link", "generate new link", "novo link", "gerar novo link":
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Requested a new sign-in link",
				"message":    "Requested a new sign-in link",
				"kind":       "auth_login",
			})
			return b
		case "cancel", "cancelar":
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Cancelled Antigravity sign-in",
				"message":    "Cancelled Antigravity sign-in",
				"kind":       "auth_login",
			})
			return b
		default:
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Authorization code submitted (redacted)",
				"message":    "Authorization code submitted (redacted)",
				"redacted":   true,
				"kind":       "auth_login",
			})
			return b
		}
	}
	b, _ := json.Marshal(map[string]any{
		"request_id": reqID,
		"reply":      msg,
		"message":    msg,
	})
	return b
}

func (s *Server) handleSessionTakeover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req sessionTakeoverRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.takeover", protocol.SessionTakeoverParams{
		SessionID: id,
		Active:    req.Active,
	}, nil); err != nil {
		writeNodeRPCError(w, err)
		return
	}

	if err := s.store.UpdateSessionTakeover(r.Context(), id, req.Active); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.touchSessionActivity(id)

	evPayload, _ := json.Marshal(map[string]any{"active": req.Active})
	ev, err := s.store.AppendEvent(r.Context(), id, protocol.EventTakeoverChange, evPayload)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broker.PublishEvent(id, ev)

	updated, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broker.PublishSession(updated)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSessionStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req sessionStopRequest
	if r.Body != nil {
		if err := decodeJSONOptional(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.stop", protocol.SessionActionParams{
		SessionID: id,
		Force:     req.Force,
	}, nil); err != nil {
		writeNodeRPCError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if sess.NodeID != "" && s.hub.IsNodeOnline(sess.NodeID) {
		destroyCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		if dErr := s.hub.CallNode(destroyCtx, sess.NodeID, "node.session.destroy", protocol.SessionActionParams{
			SessionID: id,
			Force:     true,
		}, nil); dErr != nil {
			log.Printf("[controlplane] best-effort destroy for session %s on node %s failed: %v", id, sess.NodeID, dErr)
		}
		cancel()
	}

	if s.llmProxy != nil {
		s.llmProxy.RevokeSession(id)
	}
	s.clearSessionActivity(id)

	if err := s.store.DeleteSession(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleListSessionEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	events, err := s.store.ListEvents(r.Context(), id, afterSeq)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleSessionDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	var res protocol.SessionDiffResult
	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.diff", protocol.SessionActionParams{
		SessionID: id,
	}, &res); err != nil {
		writeNodeRPCError(w, err)
		return
	}
	if res.ChangedFiles == nil {
		res.ChangedFiles = []string{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := s.store.GetArtifact(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	data, err := os.ReadFile(art.StoragePath)
	if errors.Is(err, os.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, "artifact file not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	mimeType := art.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	safeName := strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(filepath.Base(art.Name))
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if safeName != "" && safeName != "." && safeName != "/" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, safeName))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleSessionEventsWS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	wsCtx, cancel := context.WithCancel(s.ctx)
	defer cancel()

	// Subscribe BEFORE loading snapshot so no events published during the snapshot read are missed.
	ch, unsub := s.broker.Subscribe(id)
	defer unsub()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, rErr := ws.Read(wsCtx); rErr != nil {
				cancel()
				return
			}
		}
	}()

	writeEnvelope := func(env StreamEnvelope) error {
		b, mErr := json.Marshal(env)
		if mErr != nil {
			return mErr
		}
		wCtx, wCancel := context.WithTimeout(wsCtx, 10*time.Second)
		defer wCancel()
		return ws.Write(wCtx, websocket.MessageText, b)
	}

	// Send initial snapshot.
	if sess, gErr := s.store.GetSession(wsCtx, id); gErr == nil {
		if err := writeEnvelope(StreamEnvelope{Kind: "session", Session: sess}); err != nil {
			return
		}
	}

	sentArtifacts := make(map[string]struct{})
	if afterSeq == 0 {
		if arts, lErr := s.store.ListArtifacts(wsCtx, id); lErr == nil {
			for i := range arts {
				art := arts[i]
				sentArtifacts[art.ID] = struct{}{}
				if err := writeEnvelope(StreamEnvelope{Kind: "artifact", Artifact: &art}); err != nil {
					return
				}
			}
		}
		if prevs, lErr := s.store.ListPreviews(wsCtx, id); lErr == nil {
			for i := range prevs {
				prev := prevs[i]
				if err := writeEnvelope(StreamEnvelope{Kind: "preview", Preview: &prev}); err != nil {
					return
				}
			}
		}
	}

	seenSeqs := make(map[int64]struct{})
	if events, lErr := s.store.ListEvents(wsCtx, id, afterSeq); lErr == nil {
		for i := range events {
			ev := events[i]
			seenSeqs[ev.Seq] = struct{}{}
			if err := writeEnvelope(StreamEnvelope{Kind: "event", Event: &ev}); err != nil {
				return
			}
		}
	}

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-wsCtx.Done():
			return
		case <-readDone:
			return
		case <-pingTicker.C:
			pCtx, pCancel := context.WithTimeout(wsCtx, 5*time.Second)
			pErr := ws.Ping(pCtx)
			pCancel()
			if pErr != nil {
				return
			}
		case env, ok := <-ch:
			if !ok {
				return
			}
			if env.Kind == "event" && env.Event != nil {
				if env.Event.Seq <= afterSeq {
					continue
				}
				if _, dup := seenSeqs[env.Event.Seq]; dup {
					continue
				}
				seenSeqs[env.Event.Seq] = struct{}{}
			}
			if env.Kind == "artifact" && env.Artifact != nil {
				if _, dup := sentArtifacts[env.Artifact.ID]; dup {
					continue
				}
				sentArtifacts[env.Artifact.ID] = struct{}{}
			}
			if err := writeEnvelope(env); err != nil {
				return
			}
		}
	}
}

func parseAfterSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid after_seq %q", raw)
	}
	return v, nil
}

func deriveSessionTitle(prompt string) string {
	line := prompt
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	const maxRunes = 80
	if utf8.RuneCountInString(line) <= maxRunes {
		return line
	}
	runes := []rune(line)
	return string(runes[:maxRunes-1]) + "…"
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty request body")
	}
	lr := io.LimitReader(r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(lr)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func decodeJSONOptional(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	lr := io.LimitReader(r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(lr)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeNodeRPCError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNodeOffline) || errors.Is(err, ErrNoOnlineNodes) {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSONError(w, http.StatusBadGateway, err.Error())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
