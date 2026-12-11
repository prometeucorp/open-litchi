package controlplane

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

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/google/uuid"
)

type createAutomationRequest struct {
	ProjectID      string          `json:"project_id"`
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

func (s *Server) handleListAutomations(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListAutomations(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateAutomation(w http.ResponseWriter, r *http.Request) {
	var req createAutomationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	promptTpl := strings.TrimSpace(req.PromptTemplate)
	if name == "" || promptTpl == "" {
		writeJSONError(w, http.StatusBadRequest, "name and prompt_template are required")
		return
	}
	if !isValidAutomationKind(kind) {
		writeJSONError(w, http.StatusBadRequest, "kind must be cron, github_issue, github_pr_comment, or webhook")
		return
	}

	cfgRaw := req.Config
	if len(cfgRaw) == 0 {
		cfgRaw = json.RawMessage("{}")
	} else if !json.Valid(cfgRaw) {
		writeJSONError(w, http.StatusBadRequest, "config must be valid JSON")
		return
	}
	if kind == "cron" {
		cfg := parseAutomationConfig(cfgRaw)
		if strings.TrimSpace(cfg.Schedule) == "" {
			writeJSONError(w, http.StatusBadRequest, "cron automation requires config.schedule")
			return
		}
		if _, err := MatchCron(cfg.Schedule, time.Now().UTC()); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cron schedule: %v", err))
			return
		}
	}

	if req.ProjectID != "" {
		if _, err := s.store.GetProject(r.Context(), req.ProjectID); errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "project not found")
			return
		} else if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	auto := store.Automation{
		ID:             uuid.NewString(),
		ProjectID:      strings.TrimSpace(req.ProjectID),
		Name:           name,
		Kind:           kind,
		Config:         cfgRaw,
		PromptTemplate: promptTpl,
		CLIAdapter:     strings.TrimSpace(req.CLIAdapter),
		RuntimeType:    strings.TrimSpace(req.RuntimeType),
		Persistent:     req.Persistent,
		Enabled:        enabled,
	}
	if err := s.store.CreateAutomation(r.Context(), auto); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := s.store.GetAutomation(r.Context(), auto.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, stored)
}

func (s *Server) handleUpdateAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetAutomation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req updateAutomationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.ProjectID != nil {
		existing.ProjectID = strings.TrimSpace(*req.ProjectID)
	}
	if req.Name != nil {
		if n := strings.TrimSpace(*req.Name); n != "" {
			existing.Name = n
		}
	}
	if req.Kind != nil {
		k := strings.ToLower(strings.TrimSpace(*req.Kind))
		if !isValidAutomationKind(k) {
			writeJSONError(w, http.StatusBadRequest, "invalid automation kind")
			return
		}
		existing.Kind = k
	}
	if req.Config != nil {
		if !json.Valid(*req.Config) {
			writeJSONError(w, http.StatusBadRequest, "config must be valid JSON")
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
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cron schedule: %v", err))
			return
		}
	}

	if err := s.store.UpdateAutomation(r.Context(), *existing); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, err := s.store.GetAutomation(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.DeleteAutomation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTriggerAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	auto, err := s.store.GetAutomation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var extra map[string]any
	_ = decodeJSONOptional(r, &extra)
	vars := map[string]string{"event": "manual"}
	if len(extra) > 0 {
		raw, _ := json.Marshal(extra)
		vars["payload"] = string(raw)
		for k, v := range extra {
			vars[k] = fmt.Sprint(v)
		}
	}

	sess, reused, status, err := s.triggerAutomation(r.Context(), auto, auto.Kind, vars, "")
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	respStatus := http.StatusCreated
	if reused {
		respStatus = http.StatusOK
	}
	writeJSON(w, respStatus, sess)
}

func (s *Server) handleAutomationWebhook(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("automation_id")
	auto, err := s.store.GetAutomation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "automation not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !auto.Enabled {
		writeJSONError(w, http.StatusForbidden, "automation is disabled")
		return
	}
	if auto.Kind != "webhook" {
		writeJSONError(w, http.StatusBadRequest, "automation is not a webhook trigger")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read webhook body")
		return
	}

	cfg := parseAutomationConfig(auto.Config)
	if strings.TrimSpace(cfg.Secret) != "" {
		sig := r.Header.Get("X-Litchi-Signature-256")
		if sig == "" {
			sig = r.Header.Get("X-Hub-Signature-256")
		}
		if !verifyHMACSHA256(rawBody, cfg.Secret, sig) {
			writeJSONError(w, http.StatusUnauthorized, "invalid webhook signature")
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

	sess, reused, status, err := s.triggerAutomation(r.Context(), auto, "webhook", vars, "")
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	respStatus := http.StatusCreated
	if reused {
		respStatus = http.StatusOK
	}
	writeJSON(w, respStatus, sess)
}

func (s *Server) triggerAutomation(ctx context.Context, auto *store.Automation, triggerType string, vars map[string]string, overrideRepoURL string) (*store.Session, bool, int, error) {
	prompt := renderPromptTemplate(auto.PromptTemplate, vars)
	if strings.TrimSpace(prompt) == "" {
		prompt = auto.Name
	}
	_ = s.store.UpdateAutomationLastRun(ctx, auto.ID, time.Now().UTC())

	triggerRef := "automation:" + auto.ID

	// Persistent automations reuse their existing non-destroyed session across runs.
	if auto.Persistent {
		if existing, err := s.store.FindReusablePersistentSession(ctx, triggerRef); err == nil && existing != nil {
			if existing.State == protocol.StateHibernated {
				if _, rErr := s.resumeSession(ctx, existing.ID); rErr != nil {
					return nil, false, http.StatusBadGateway, fmt.Errorf("resume persistent session %s: %w", existing.ID, rErr)
				}
			}
			if _, mErr := s.deliverMessageToSession(ctx, existing.ID, prompt, ""); mErr != nil {
				return nil, false, http.StatusBadGateway, fmt.Errorf("deliver prompt to persistent session %s: %w", existing.ID, mErr)
			}
			fresh, _ := s.store.GetSession(ctx, existing.ID)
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

	sess, status, err := s.createAndStartSession(ctx, createSessionRequest{
		ProjectID:   auto.ProjectID,
		Title:       title,
		Prompt:      prompt,
		RepoURL:     overrideRepoURL,
		CLIAdapter:  auto.CLIAdapter,
		RuntimeType: auto.RuntimeType,
		Persistent:  auto.Persistent,
		TriggerType: triggerType,
		TriggerRef:  triggerRef,
	})
	return sess, false, status, err
}

// runCronLoop evaluates enabled cron automations on a periodic ticker (default 30s).
func (s *Server) runCronLoop(interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.runCronTick(now.UTC())
		}
	}
}

func (s *Server) runCronTick(now time.Time) {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()

	autos, err := s.store.ListAutomations(ctx)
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
		if _, _, _, err := s.triggerAutomation(ctx, auto, "cron", map[string]string{
			"event": "cron",
			"time":  nowMin.Format(time.RFC3339),
		}, ""); err != nil {
			log.Printf("[controlplane] cron automation %s (%s) failed: %v", auto.ID, auto.Name, err)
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
