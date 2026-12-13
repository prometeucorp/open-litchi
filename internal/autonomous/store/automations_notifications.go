package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// Automation defines a scheduled or webhook/GitHub-triggered Layer 2 agent run rule.
type Automation struct {
	ID             string          `json:"id"`
	ProjectID      string          `json:"project_id,omitempty"`
	EnvironmentID  string          `json:"environment_id,omitempty"`
	Name           string          `json:"name"`
	Kind           string          `json:"kind"` // "cron" | "github_issue" | "github_pr_comment" | "webhook"
	Config         json.RawMessage `json:"config"`
	PromptTemplate string          `json:"prompt_template"`
	CLIAdapter     string          `json:"cli_adapter,omitempty"`
	RuntimeType    string          `json:"runtime_type,omitempty"`
	Persistent     bool            `json:"persistent"`
	Enabled        bool            `json:"enabled"`
	LastRunAt      *time.Time      `json:"last_run_at,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// NotificationChannel stores an encrypted push alert destination for Layer 2 events.
type NotificationChannel struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Kind             string    `json:"kind"` // "telegram" | "discord" | "slack" | "webhook"
	ConfigCiphertext []byte    `json:"-"`
	ConfigNonce      []byte    `json:"-"`
	Events           []string  `json:"events"`
	Enabled          bool      `json:"enabled"`
	CreatedAt        time.Time `json:"created_at"`
}

// --- Automations ---

const automationSelectCols = `
	id, project_id, environment_id, name, kind, config_json, prompt_template,
	cli_adapter, runtime_type, persistent, enabled, last_run_at, created_at
`

func scanAutomation(scanner interface{ Scan(dest ...any) error }) (*Automation, error) {
	var a Automation
	var projID, envID sql.NullString
	var cfgStr string
	var persInt, enInt int
	var lastRun sql.NullTime
	if err := scanner.Scan(
		&a.ID, &projID, &envID, &a.Name, &a.Kind, &cfgStr, &a.PromptTemplate,
		&a.CLIAdapter, &a.RuntimeType, &persInt, &enInt, &lastRun, &a.CreatedAt,
	); err != nil {
		return nil, err
	}
	a.ProjectID = projID.String
	a.EnvironmentID = envID.String
	a.Config = json.RawMessage(cfgStr)
	a.Persistent = persInt != 0
	a.Enabled = enInt != 0
	if lastRun.Valid {
		t := lastRun.Time
		a.LastRunAt = &t
	}
	return &a, nil
}

func (s *Store) CreateAutomation(ctx context.Context, a Automation) error {
	return s.base.WithWriteLock(func() error {
		var projID, envID sql.NullString
		if a.ProjectID != "" {
			projID = sql.NullString{String: a.ProjectID, Valid: true}
		}
		if a.EnvironmentID != "" {
			envID = sql.NullString{String: a.EnvironmentID, Valid: true}
		}
		cfg := a.Config
		if len(cfg) == 0 {
			cfg = json.RawMessage("{}")
		}
		persInt := 0
		if a.Persistent {
			persInt = 1
		}
		enInt := 0
		if a.Enabled {
			enInt = 1
		}
		_, err := s.base.DB().ExecContext(ctx, `
			INSERT INTO automations (
				id, project_id, environment_id, name, kind, config_json, prompt_template,
				cli_adapter, runtime_type, persistent, enabled
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, a.ID, projID, envID, a.Name, a.Kind, string(cfg), a.PromptTemplate, a.CLIAdapter, a.RuntimeType, persInt, enInt)
		return err
	})
}

func (s *Store) GetAutomation(ctx context.Context, id string) (*Automation, error) {
	row := s.base.DB().QueryRowContext(ctx, `SELECT `+automationSelectCols+` FROM automations WHERE id = ?`, id)
	a, err := scanAutomation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return a, err
}

func (s *Store) ListAutomations(ctx context.Context) ([]Automation, error) {
	rows, err := s.base.DB().QueryContext(ctx, `SELECT `+automationSelectCols+` FROM automations ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Automation
	for rows.Next() {
		a, err := scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	if out == nil {
		out = []Automation{}
	}
	return out, rows.Err()
}

func (s *Store) UpdateAutomation(ctx context.Context, a Automation) error {
	return s.base.WithWriteLock(func() error {
		var projID, envID sql.NullString
		if a.ProjectID != "" {
			projID = sql.NullString{String: a.ProjectID, Valid: true}
		}
		if a.EnvironmentID != "" {
			envID = sql.NullString{String: a.EnvironmentID, Valid: true}
		}
		cfg := a.Config
		if len(cfg) == 0 {
			cfg = json.RawMessage("{}")
		}
		persInt := 0
		if a.Persistent {
			persInt = 1
		}
		enInt := 0
		if a.Enabled {
			enInt = 1
		}
		res, err := s.base.DB().ExecContext(ctx, `
			UPDATE automations
			SET project_id = ?, environment_id = ?, name = ?, kind = ?, config_json = ?,
			    prompt_template = ?, cli_adapter = ?, runtime_type = ?, persistent = ?, enabled = ?
			WHERE id = ?
		`, projID, envID, a.Name, a.Kind, string(cfg), a.PromptTemplate, a.CLIAdapter, a.RuntimeType, persInt, enInt, a.ID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateAutomationLastRun(ctx context.Context, id string, runAt time.Time) error {
	return s.base.WithWriteLock(func() error {
		_, err := s.base.DB().ExecContext(ctx, `UPDATE automations SET last_run_at = ? WHERE id = ?`, runAt.UTC(), id)
		return err
	})
}

func (s *Store) DeleteAutomation(ctx context.Context, id string) error {
	return s.base.WithWriteLock(func() error {
		res, err := s.base.DB().ExecContext(ctx, `DELETE FROM automations WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

// --- Notification Channels ---

const notifSelectCols = `id, name, kind, config_ciphertext, config_nonce, events_json, enabled, created_at`

func scanNotificationChannel(scanner interface{ Scan(dest ...any) error }) (*NotificationChannel, error) {
	var ch NotificationChannel
	var evStr string
	var enInt int
	if err := scanner.Scan(
		&ch.ID, &ch.Name, &ch.Kind, &ch.ConfigCiphertext, &ch.ConfigNonce, &evStr, &enInt, &ch.CreatedAt,
	); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(evStr), &ch.Events)
	if ch.Events == nil {
		ch.Events = []string{}
	}
	ch.Enabled = enInt != 0
	return &ch, nil
}

func (s *Store) CreateNotificationChannel(ctx context.Context, ch NotificationChannel) error {
	return s.base.WithWriteLock(func() error {
		events := ch.Events
		if events == nil {
			events = []string{}
		}
		evJSON, _ := json.Marshal(events)
		enInt := 0
		if ch.Enabled {
			enInt = 1
		}
		_, err := s.base.DB().ExecContext(ctx, `
			INSERT INTO notification_channels (id, name, kind, config_ciphertext, config_nonce, events_json, enabled)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, ch.ID, ch.Name, ch.Kind, ch.ConfigCiphertext, ch.ConfigNonce, string(evJSON), enInt)
		return err
	})
}

func (s *Store) GetNotificationChannel(ctx context.Context, id string) (*NotificationChannel, error) {
	row := s.base.DB().QueryRowContext(ctx, `SELECT `+notifSelectCols+` FROM notification_channels WHERE id = ?`, id)
	ch, err := scanNotificationChannel(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return ch, err
}

func (s *Store) ListNotificationChannels(ctx context.Context) ([]NotificationChannel, error) {
	rows, err := s.base.DB().QueryContext(ctx, `SELECT `+notifSelectCols+` FROM notification_channels ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []NotificationChannel
	for rows.Next() {
		ch, err := scanNotificationChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	if out == nil {
		out = []NotificationChannel{}
	}
	return out, rows.Err()
}

func (s *Store) DeleteNotificationChannel(ctx context.Context, id string) error {
	return s.base.WithWriteLock(func() error {
		res, err := s.base.DB().ExecContext(ctx, `DELETE FROM notification_channels WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}
