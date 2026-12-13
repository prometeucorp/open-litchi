package server

import (
	"bytes"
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
	"strings"
	"time"

	"github.com/google/uuid"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

var defaultNotificationEvents = []string{"needs_human", "ready_for_review", "failed", "budget_exceeded"}

// Notifier dispatches Layer 2 push alerts to configured Telegram, Discord, Slack, and Webhook channels.
type Notifier struct {
	mod    *Module
	client *http.Client
}

func NewNotifier(m *Module) *Notifier {
	return &Notifier{
		mod:    m,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

type createNotificationRequest struct {
	Name    string          `json:"name"`
	Kind    string          `json:"kind"` // "telegram" | "discord" | "slack" | "webhook"
	Config  json.RawMessage `json:"config"`
	Events  []string        `json:"events"`
	Enabled *bool           `json:"enabled"`
}

type notificationPayload struct {
	Event         string `json:"event"`
	RunID         string `json:"run_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	Title         string `json:"title,omitempty"`
	State         string `json:"state,omitempty"`
	Message       string `json:"message"`
	URL           string `json:"url,omitempty"`
	Timestamp     string `json:"timestamp"`
}

func (n *Notifier) NotifyAsync(eventName string, run *autostore.AgentRun, detail string) {
	if n == nil || run == nil {
		return
	}
	cp := *run
	n.mod.hub.SpawnBackground(func() {
		ctx, cancel := context.WithTimeout(n.mod.hub.Context(), 15*time.Second)
		defer cancel()
		n.Notify(ctx, eventName, &cp, detail)
	})
}

func (n *Notifier) Notify(ctx context.Context, eventName string, run *autostore.AgentRun, detail string) {
	channels, err := n.mod.store.ListNotificationChannels(ctx)
	if err != nil || len(channels) == 0 {
		return
	}

	payload := n.buildPayload(eventName, run, detail)
	for _, ch := range channels {
		if !ch.Enabled || !channelMatchesEvent(ch.Events, eventName) {
			continue
		}
		if err := n.sendToChannel(ctx, ch, payload); err != nil {
			log.Printf("[autonomous] notification delivery failed (channel=%s kind=%s event=%s): %v", ch.ID, ch.Kind, eventName, err)
		}
	}
}

func (n *Notifier) buildPayload(eventName string, run *autostore.AgentRun, detail string) notificationPayload {
	var link string
	if base := strings.TrimRight(strings.TrimSpace(n.mod.hub.Config().PublicURL), "/"); base != "" && run != nil && run.ID != "" {
		link = base + "/runs/" + run.ID
	}
	p := notificationPayload{
		Event:     eventName,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		URL:       link,
	}
	if run != nil {
		p.RunID = run.ID
		p.EnvironmentID = run.EnvironmentID
		p.Title = run.Title
		p.State = string(run.State)
	}
	if detail != "" {
		p.Message = detail
	} else if run != nil {
		p.Message = fmt.Sprintf("Run %q transitioned to %s", run.Title, eventName)
	} else {
		p.Message = fmt.Sprintf("Open Litchi event: %s", eventName)
	}
	return p
}

func (n *Notifier) sendToChannel(ctx context.Context, ch autostore.NotificationChannel, payload notificationPayload) error {
	plain, err := n.mod.hub.Vault().Decrypt(ch.ConfigCiphertext, ch.ConfigNonce)
	if err != nil {
		return fmt.Errorf("decrypt channel config: %w", err)
	}

	cfg, err := parseNotificationConfigMap(plain)
	if err != nil {
		return fmt.Errorf("parse channel config: %w", err)
	}

	text := formatNotificationText(payload)
	switch ch.Kind {
	case "telegram":
		botToken := strings.TrimSpace(cfg["bot_token"])
		chatID := strings.TrimSpace(cfg["chat_id"])
		if botToken == "" || chatID == "" {
			return errors.New("telegram config requires bot_token and chat_id")
		}
		apiBase := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/")
		if apiBase == "" {
			apiBase = "https://api.telegram.org"
		}
		endpoint := fmt.Sprintf("%s/bot%s/sendMessage", apiBase, botToken)
		return n.postJSON(ctx, endpoint, map[string]any{
			"chat_id": chatID,
			"text":    text,
		}, "")

	case "discord":
		whURL := strings.TrimSpace(cfg["webhook_url"])
		if whURL == "" {
			whURL = strings.TrimSpace(cfg["url"])
		}
		if whURL == "" {
			return errors.New("discord config requires webhook_url")
		}
		return n.postJSON(ctx, whURL, map[string]any{"content": text}, "")

	case "slack":
		whURL := strings.TrimSpace(cfg["webhook_url"])
		if whURL == "" {
			whURL = strings.TrimSpace(cfg["url"])
		}
		if whURL == "" {
			return errors.New("slack config requires webhook_url")
		}
		return n.postJSON(ctx, whURL, map[string]any{"text": text}, "")

	case "webhook":
		whURL := strings.TrimSpace(cfg["url"])
		if whURL == "" {
			whURL = strings.TrimSpace(cfg["webhook_url"])
		}
		if whURL == "" {
			return errors.New("webhook config requires url")
		}
		return n.postJSON(ctx, whURL, payload, strings.TrimSpace(cfg["secret"]))

	default:
		return fmt.Errorf("unsupported notification kind %q", ch.Kind)
	}
}

func (n *Notifier) postJSON(ctx context.Context, endpoint string, body any, hmacSecret string) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if hmacSecret != "" {
		mac := hmac.New(sha256.New, []byte(hmacSecret))
		mac.Write(raw)
		req.Header.Set("X-Litchi-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from notification endpoint", resp.StatusCode)
	}
	return nil
}

func formatNotificationText(p notificationPayload) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Open Litchi] %s", p.Event)
	if p.Title != "" {
		fmt.Fprintf(&b, " — %s", p.Title)
	}
	if p.Message != "" {
		fmt.Fprintf(&b, "\n%s", p.Message)
	}
	if p.URL != "" {
		fmt.Fprintf(&b, "\n%s", p.URL)
	}
	return b.String()
}

func channelMatchesEvent(events []string, target string) bool {
	if len(events) == 0 {
		return true
	}
	for _, ev := range events {
		if ev == "*" || strings.EqualFold(strings.TrimSpace(ev), target) {
			return true
		}
	}
	return false
}

// --- REST Handlers ---

func (m *Module) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	channels, err := m.store.ListNotificationChannels(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, channels)
}

func (m *Module) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	var req createNotificationRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if name == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "name is required")
		return
	}
	switch kind {
	case "telegram", "discord", "slack", "webhook":
	default:
		hub.WriteJSONError(w, http.StatusBadRequest, "kind must be telegram, discord, slack, or webhook")
		return
	}
	if len(req.Config) == 0 || !json.Valid(req.Config) {
		hub.WriteJSONError(w, http.StatusBadRequest, "valid JSON config object is required")
		return
	}
	cfgCheck, err := parseNotificationConfigMap(req.Config)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, "config must be a JSON object")
		return
	}
	if err := validateNotificationConfig(kind, cfgCheck); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ct, nonce, err := m.hub.Vault().Encrypt(req.Config)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, "failed to encrypt notification config")
		return
	}

	events := req.Events
	if len(events) == 0 {
		events = append([]string(nil), defaultNotificationEvents...)
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	ch := autostore.NotificationChannel{
		ID:               uuid.NewString(),
		Name:             name,
		Kind:             kind,
		ConfigCiphertext: ct,
		ConfigNonce:      nonce,
		Events:           events,
		Enabled:          enabled,
	}
	if err := m.store.CreateNotificationChannel(r.Context(), ch); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := m.store.GetNotificationChannel(r.Context(), ch.ID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusCreated, stored)
}

func (m *Module) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := m.store.DeleteNotificationChannel(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "notification channel not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (m *Module) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ch, err := m.store.GetNotificationChannel(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "notification channel not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	payload := m.notifier.buildPayload("test", nil, fmt.Sprintf("Test notification from Open Litchi (%s)", ch.Name))
	if err := m.notifier.sendToChannel(r.Context(), *ch, payload); err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func validateNotificationConfig(kind string, cfg map[string]string) error {
	switch kind {
	case "telegram":
		if strings.TrimSpace(cfg["bot_token"]) == "" || strings.TrimSpace(cfg["chat_id"]) == "" {
			return errors.New("telegram requires config.bot_token and config.chat_id")
		}
	case "discord", "slack":
		if strings.TrimSpace(cfg["webhook_url"]) == "" && strings.TrimSpace(cfg["url"]) == "" {
			return fmt.Errorf("%s requires config.webhook_url", kind)
		}
	case "webhook":
		if strings.TrimSpace(cfg["url"]) == "" && strings.TrimSpace(cfg["webhook_url"]) == "" {
			return errors.New("webhook requires config.url")
		}
	}
	return nil
}

func parseNotificationConfigMap(raw []byte) (map[string]string, error) {
	var anyMap map[string]any
	if err := json.Unmarshal(raw, &anyMap); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(anyMap))
	for k, v := range anyMap {
		if v == nil {
			continue
		}
		out[k] = fmt.Sprint(v)
	}
	return out, nil
}
