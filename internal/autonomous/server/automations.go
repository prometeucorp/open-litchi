package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type createAutomationRequest struct {
	ProjectID      string          `json:"project_id"`
	EnvironmentID  string          `json:"environment_id"`
	Name           string          `json:"name"`
	Kind           string          `json:"kind"` // "cron" | "github_issue" | "github_pr_comment" | "webhook"
	Config         json.RawMessage `json:"config"`
	PromptTemplate string          `json:"prompt_template"`
	CLIAdapter     string          `json:"cli_adapter"`
	RuntimeType    string          `json:"runtime_type"`
	Persistent     bool            `json:"persistent"`
	Enabled        *bool           `json:"enabled"`
}

type updateAutomationRequest struct {
	ProjectID      *string          `json:"project_id"`
	EnvironmentID  *string          `json:"environment_id"`
	Name           *string          `json:"name"`
	Kind           *string          `json:"kind"`
	Config         *json.RawMessage `json:"config"`
	PromptTemplate *string          `json:"prompt_template"`
	CLIAdapter     *string          `json:"cli_adapter"`
	RuntimeType    *string          `json:"runtime_type"`
	Persistent     *bool            `json:"persistent"`
	Enabled        *bool            `json:"enabled"`
}

type automationConfig struct {
	Schedule string `json:"schedule"` // 5-field cron expression
	Cron     string `json:"cron"`     // alias for schedule
	Secret   string `json:"secret"`   // optional HMAC secret for webhook
	Label    string `json:"label"`    // github_issue label filter
	Repo     string `json:"repo"`     // optional owner/repo filter
}

func parseAutomationConfig(raw json.RawMessage) automationConfig {
	var cfg automationConfig
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &cfg)
	}
	if cfg.Schedule == "" && cfg.Cron != "" {
		cfg.Schedule = cfg.Cron
	}
	return cfg
}

func (m *Module) handleListAutomations(w http.ResponseWriter, r *http.Request) {
	list, err := m.store.ListAutomations(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, list)
}

func (m *Module) handleCreateAutomation(w http.ResponseWriter, r *http.Request) {
	var req createAutomationRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	promptTpl := strings.TrimSpace(req.PromptTemplate)
	if name == "" || promptTpl == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "name and prompt_template are required")
		return
	}
	if !isValidAutomationKind(kind) {
		hub.WriteJSONError(w, http.StatusBadRequest, "kind must be cron, github_issue, github_pr_comment, or webhook")
		return
	}

	cfgRaw := req.Config
	if len(cfgRaw) == 0 {
		cfgRaw = json.RawMessage("{}")
	} else if !json.Valid(cfgRaw) {
		hub.WriteJSONError(w, http.StatusBadRequest, "config must be valid JSON")
		return
	}
	if kind == "cron" {
		cfg := parseAutomationConfig(cfgRaw)
		if strings.TrimSpace(cfg.Schedule) == "" {
			hub.WriteJSONError(w, http.StatusBadRequest, "cron automation requires config.schedule")
			return
		}
		if _, err := MatchCron(cfg.Schedule, time.Now().UTC()); err != nil {
			hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cron schedule: %v", err))
			return
		}
	}

	projectID := strings.TrimSpace(req.ProjectID)
	if projectID != "" {
		proj, err := m.hub.Store().GetProjectByIDOrSlug(r.Context(), projectID)
		if errors.Is(err, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "project not found")
			return
		}
		if err != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		projectID = proj.ID
	}

	envID := strings.TrimSpace(req.EnvironmentID)
	if envID != "" {
		env, err := m.hub.GetEnvironment(r.Context(), envID)
		if errors.Is(err, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "environment not found")
			return
		}
		if err != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		envID = env.ID
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	auto := autostore.Automation{
		ID:             uuid.NewString(),
		ProjectID:      projectID,
		EnvironmentID:  envID,
		Name:           name,
		Kind:           kind,
		Config:         cfgRaw,
		PromptTemplate: promptTpl,
		CLIAdapter:     strings.TrimSpace(req.CLIAdapter),
		RuntimeType:    strings.TrimSpace(req.RuntimeType),
		Persistent:     req.Persistent,
		Enabled:        enabled,
	}
	if err := m.store.CreateAutomation(r.Context(), auto); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := m.store.GetAutomation(r.Context(), auto.ID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusCreated, stored)
}

func (m *Module) handleUpdateAutomation(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := m.store.GetAutomation(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req updateAutomationRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.ProjectID != nil {
		existing.ProjectID = strings.TrimSpace(*req.ProjectID)
	}
	if req.EnvironmentID != nil {
		existing.EnvironmentID = strings.TrimSpace(*req.EnvironmentID)
	}
	if req.Name != nil {
		if n := strings.TrimSpace(*req.Name); n != "" {
			existing.Name = n
		}
	}
	if req.Kind != nil {
		k := strings.ToLower(strings.TrimSpace(*req.Kind))
		if !isValidAutomationKind(k) {
			hub.WriteJSONError(w, http.StatusBadRequest, "invalid automation kind")
			return
		}
		existing.Kind = k
	}
	if req.Config != nil {
		if !json.Valid(*req.Config) {
			hub.WriteJSONError(w, http.StatusBadRequest, "config must be valid JSON")
			return
		}
		existing.Config = *req.Config
	}
	if req.PromptTemplate != nil {
		existing.PromptTemplate = strings.TrimSpace(*req.PromptTemplate)
	}
	if req.CLIAdapter != nil {
		existing.CLIAdapter = strings.TrimSpace(*req.CLIAdapter)
	}
	if req.RuntimeType != nil {
		existing.RuntimeType = strings.TrimSpace(*req.RuntimeType)
	}
	if req.Persistent != nil {
		existing.Persistent = *req.Persistent
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}

	if existing.Kind == "cron" {
		cfg := parseAutomationConfig(existing.Config)
		if _, err := MatchCron(cfg.Schedule, time.Now().UTC()); err != nil {
			hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cron schedule: %v", err))
			return
		}
	}

	if err := m.store.UpdateAutomation(r.Context(), *existing); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, err := m.store.GetAutomation(r.Context(), id)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, updated)
}

func (m *Module) handleDeleteAutomation(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := m.store.DeleteAutomation(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (m *Module) handleTriggerAutomation(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	auto, err := m.store.GetAutomation(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var extra map[string]any
	_ = hub.DecodeJSONOptional(r, &extra)
	vars := map[string]string{"event": "manual"}
	if len(extra) > 0 {
		raw, _ := json.Marshal(extra)
		vars["payload"] = string(raw)
		for k, v := range extra {
			vars[k] = fmt.Sprint(v)
		}
	}

	run, reused, status, err := m.triggerAutomation(r.Context(), auto, auto.Kind, vars, "")
	if err != nil {
		hub.WriteJSONError(w, status, err.Error())
		return
	}
	respStatus := http.StatusCreated
	if reused {
		respStatus = http.StatusOK
	}
	hub.WriteJSON(w, respStatus, map[string]any{
		"ok":     true,
		"reused": reused,
		"run":    run,
	})
}

func (m *Module) handleAutomationWebhook(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("automation_id"))
	auto, err := m.store.GetAutomation(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !auto.Enabled {
		hub.WriteJSONError(w, http.StatusForbidden, "automation is disabled")
		return
	}
	if auto.Kind != "webhook" {
		hub.WriteJSONError(w, http.StatusBadRequest, "automation is not a webhook trigger")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, "failed to read webhook body")
		return
	}

	cfg := parseAutomationConfig(auto.Config)
	if strings.TrimSpace(cfg.Secret) != "" {
		sig := r.Header.Get("X-Litchi-Signature-256")
		if sig == "" {
			sig = r.Header.Get("X-Hub-Signature-256")
		}
		if !verifyHMACSHA256(rawBody, cfg.Secret, sig) {
			hub.WriteJSONError(w, http.StatusUnauthorized, "invalid webhook signature")
			return
		}
	}

	vars := map[string]string{
		"event":   "webhook",
		"payload": string(rawBody),
	}
	var parsed map[string]any
	if len(rawBody) > 0 && json.Unmarshal(rawBody, &parsed) == nil {
		for k, v := range parsed {
			vars[k] = fmt.Sprint(v)
		}
	}

	run, reused, status, err := m.triggerAutomation(r.Context(), auto, "webhook", vars, "")
	if err != nil {
		hub.WriteJSONError(w, status, err.Error())
		return
	}
	respStatus := http.StatusCreated
	if reused {
		respStatus = http.StatusOK
	}
	hub.WriteJSON(w, respStatus, map[string]any{
		"ok":     true,
		"reused": reused,
		"run":    run,
	})
}

func (m *Module) triggerAutomation(
	ctx context.Context,
	auto *autostore.Automation,
	triggerType string,
	vars map[string]string,
	overrideRepoURL string,
) (*autostore.AgentRun, bool, int, error) {
	prompt := renderPromptTemplate(auto.PromptTemplate, vars)
	if strings.TrimSpace(prompt) == "" {
		prompt = auto.Name
	}
	_ = m.store.UpdateAutomationLastRun(ctx, auto.ID, time.Now().UTC())

	triggerRef := "automation:" + auto.ID

	// Persistent automations reuse their existing non-destroyed run & environment across triggers.
	if auto.Persistent {
		if existing, err := m.store.FindReusablePersistentRun(ctx, triggerRef); err == nil && existing != nil {
			if _, mErr := m.deliverMessageToRun(ctx, existing.ID, prompt, "", false); mErr != nil {
				return nil, false, http.StatusBadGateway, fmt.Errorf("deliver prompt to persistent run %s: %w", existing.ID, mErr)
			}
			fresh, _ := m.store.GetRun(ctx, existing.ID)
			if fresh != nil {
				return fresh, true, http.StatusOK, nil
			}
			return existing, true, http.StatusOK, nil
		}
	}

	title := auto.Name
	if t := strings.TrimSpace(vars["title"]); t != "" {
		title = fmt.Sprintf("%s: %s", auto.Name, t)
	}

	run, status, _, _, err := m.createAndStartRun(ctx, CreateRunRequest{
		EnvironmentID: auto.EnvironmentID,
		ProjectID:     auto.ProjectID,
		AutomationID:  auto.ID,
		Title:         title,
		Prompt:        prompt,
		RepoURL:       overrideRepoURL,
		CLIAdapter:    auto.CLIAdapter,
		RuntimeType:   auto.RuntimeType,
		Persistent:    auto.Persistent,
		TriggerType:   triggerType,
		TriggerRef:    triggerRef,
	})
	return run, false, status, err
}

func (m *Module) runCronLoop(interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.hub.Context().Done():
			return
		case now := <-ticker.C:
			m.RunCronTick(now.UTC())
		}
	}
}

// RunCronTick evaluates enabled cron automations for now (exported for deterministic tests).
func (m *Module) RunCronTick(now time.Time) {
	ctx, cancel := context.WithTimeout(m.hub.Context(), 30*time.Second)
	defer cancel()

	autos, err := m.store.ListAutomations(ctx)
	if err != nil {
		return
	}
	nowMin := now.UTC().Truncate(time.Minute)

	for i := range autos {
		auto := &autos[i]
		if !auto.Enabled || auto.Kind != "cron" {
			continue
		}
		if auto.LastRunAt != nil && !auto.LastRunAt.UTC().Truncate(time.Minute).Before(nowMin) {
			continue
		}
		cfg := parseAutomationConfig(auto.Config)
		matched, err := MatchCron(cfg.Schedule, nowMin)
		if err != nil || !matched {
			continue
		}
		if _, _, _, err := m.triggerAutomation(ctx, auto, "cron", map[string]string{
			"event": "cron",
			"time":  nowMin.Format(time.RFC3339),
		}, ""); err != nil {
			log.Printf("[autonomous] cron automation %s (%s) failed: %v", auto.ID, auto.Name, err)
		}
	}
}

func renderPromptTemplate(tpl string, vars map[string]string) string {
	out := tpl
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
		out = strings.ReplaceAll(out, "{{ "+k+" }}", v)
	}
	return out
}

func isValidAutomationKind(kind string) bool {
	switch kind {
	case "cron", "github_issue", "github_pr_comment", "webhook":
		return true
	default:
		return false
	}
}

func verifyHMACSHA256(body []byte, secret, sigHeader string) bool {
	sigHeader = strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(strings.ToLower(sigHeader), "sha256=") {
		return false
	}
	hexSig := strings.TrimSpace(sigHeader[7:])
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

// MatchCron evaluates a standard 5-field cron expression ("min hour dom month dow")
// against t (UTC). Supports *, */step, N, a-b, a-b/step, and comma lists.
func MatchCron(expr string, t time.Time) (bool, error) {
	expr = strings.TrimSpace(expr)
	switch expr {
	case "@hourly":
		expr = "0 * * * *"
	case "@daily", "@midnight":
		expr = "0 0 * * *"
	case "@weekly":
		expr = "0 0 * * 0"
	case "@monthly":
		expr = "0 0 1 * *"
	}

	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return false, fmt.Errorf("expected 5 cron fields, got %d", len(fields))
	}

	utc := t.UTC()
	checks := []struct {
		field string
		val   int
		min   int
		max   int
		isDOW bool
	}{
		{fields[0], utc.Minute(), 0, 59, false},
		{fields[1], utc.Hour(), 0, 23, false},
		{fields[2], utc.Day(), 1, 31, false},
		{fields[3], int(utc.Month()), 1, 12, false},
		{fields[4], int(utc.Weekday()), 0, 7, true},
	}

	allMatched := true
	for _, c := range checks {
		ok, err := matchCronField(c.field, c.val, c.min, c.max, c.isDOW)
		if err != nil {
			return false, err
		}
		if !ok {
			allMatched = false
		}
	}
	return allMatched, nil
}

func matchCronField(field string, val, min, max int, isDOW bool) (bool, error) {
	if field == "" {
		return false, errors.New("empty cron field")
	}
	matched := false
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return false, fmt.Errorf("empty element in cron field %q", field)
		}

		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			halves := strings.SplitN(part, "/", 2)
			rangePart = halves[0]
			s, err := strconv.Atoi(halves[1])
			if err != nil || s <= 0 {
				return false, fmt.Errorf("invalid cron step %q", part)
			}
			step = s
		}

		var lo, hi int
		if rangePart == "*" {
			lo, hi = min, max
			if isDOW {
				hi = 6
			}
		} else if strings.Contains(rangePart, "-") {
			bounds := strings.SplitN(rangePart, "-", 2)
			a, err1 := strconv.Atoi(bounds[0])
			b, err2 := strconv.Atoi(bounds[1])
			if err1 != nil || err2 != nil || a < min || b > max || a > b {
				return false, fmt.Errorf("invalid cron range %q", part)
			}
			lo, hi = a, b
		} else {
			v, err := strconv.Atoi(rangePart)
			if err != nil || v < min || v > max {
				return false, fmt.Errorf("invalid cron value %q", part)
			}
			if strings.Contains(part, "/") {
				lo, hi = v, max
				if isDOW {
					hi = 6
				}
			} else {
				lo, hi = v, v
			}
		}

		for cur := lo; cur <= hi; cur += step {
			cmp := cur
			if isDOW && cmp == 7 {
				cmp = 0
			}
			if cmp == val {
				matched = true
			}
		}
	}
	return matched, nil
}
