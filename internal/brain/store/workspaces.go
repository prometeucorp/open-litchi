package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const (
	DefaultDebounceMs = 4000
	DefaultMaxWaitMs  = 20000
	MinDebounceMs     = 0
	MaxDebounceMs     = 120000
	MaxMaxWaitMs      = 300000
)

// WorkspaceConfig stores Open Litchi's per-workspace follow & capture settings,
// keyed by the slackcli profile name.
type WorkspaceConfig struct {
	Profile         string    `json:"profile"`
	WorkspaceID     string    `json:"workspace_id"`
	WorkspaceName   string    `json:"workspace_name"`
	WorkspaceURL    string    `json:"workspace_url"`
	Enabled         bool      `json:"enabled"`
	RealtimeEnabled bool      `json:"realtime_enabled"`
	CaptureAllDMs   bool      `json:"capture_all_dms"`
	CaptureMentions bool      `json:"capture_mentions"`
	IgnoreBotDMs    bool      `json:"ignore_bot_dms"`
	DebounceMs      int       `json:"debounce_ms"`
	MaxWaitMs       int       `json:"max_wait_ms"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// DefaultWorkspaceConfig returns default capture policies for a newly discovered workspace.
func DefaultWorkspaceConfig(profile, workspaceID, workspaceName, workspaceURL string) WorkspaceConfig {
	now := time.Now().UTC()
	return WorkspaceConfig{
		Profile:         strings.TrimSpace(profile),
		WorkspaceID:     strings.TrimSpace(workspaceID),
		WorkspaceName:   strings.TrimSpace(workspaceName),
		WorkspaceURL:    strings.TrimSpace(workspaceURL),
		Enabled:         false,
		RealtimeEnabled: true,
		CaptureAllDMs:   true,
		CaptureMentions: true,
		IgnoreBotDMs:    true,
		DebounceMs:      DefaultDebounceMs,
		MaxWaitMs:       DefaultMaxWaitMs,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func normalizeWorkspaceConfig(cfg *WorkspaceConfig) {
	cfg.Profile = strings.TrimSpace(cfg.Profile)
	cfg.WorkspaceID = strings.TrimSpace(cfg.WorkspaceID)
	cfg.WorkspaceName = strings.TrimSpace(cfg.WorkspaceName)
	cfg.WorkspaceURL = strings.TrimRight(strings.TrimSpace(cfg.WorkspaceURL), "/")
	if cfg.DebounceMs < MinDebounceMs {
		cfg.DebounceMs = DefaultDebounceMs
	} else if cfg.DebounceMs > MaxDebounceMs {
		cfg.DebounceMs = MaxDebounceMs
	}
	if cfg.MaxWaitMs < cfg.DebounceMs {
		cfg.MaxWaitMs = cfg.DebounceMs
	}
	if cfg.MaxWaitMs <= 0 {
		cfg.MaxWaitMs = DefaultMaxWaitMs
	} else if cfg.MaxWaitMs > MaxMaxWaitMs {
		cfg.MaxWaitMs = MaxMaxWaitMs
	}
}

const workspaceSelectCols = `
	profile, workspace_id, workspace_name, workspace_url,
	enabled, realtime_enabled, capture_all_dms, capture_mentions, ignore_bot_dms,
	debounce_ms, max_wait_ms, created_at, updated_at
`

func scanWorkspaceConfig(scanner interface{ Scan(dest ...any) error }) (*WorkspaceConfig, error) {
	var c WorkspaceConfig
	var enabled, rtEnabled, capDMs, capMentions, ignoreBots int
	var createdRaw, updatedRaw any
	if err := scanner.Scan(
		&c.Profile,
		&c.WorkspaceID,
		&c.WorkspaceName,
		&c.WorkspaceURL,
		&enabled,
		&rtEnabled,
		&capDMs,
		&capMentions,
		&ignoreBots,
		&c.DebounceMs,
		&c.MaxWaitMs,
		&createdRaw,
		&updatedRaw,
	); err != nil {
		return nil, err
	}
	c.Enabled = enabled != 0
	c.RealtimeEnabled = rtEnabled != 0
	c.CaptureAllDMs = capDMs != 0
	c.CaptureMentions = capMentions != 0
	c.IgnoreBotDMs = ignoreBots != 0
	now := time.Now().UTC()
	c.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	c.UpdatedAt = l1store.ParseSQLiteTime(updatedRaw, c.CreatedAt)
	return &c, nil
}

func (s *Store) GetWorkspaceConfig(ctx context.Context, profile string) (*WorkspaceConfig, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+workspaceSelectCols+` FROM brain_slack_workspaces WHERE profile = ?`,
		profile,
	)
	cfg, err := scanWorkspaceConfig(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return cfg, err
}

func (s *Store) ListWorkspaceConfigs(ctx context.Context) ([]WorkspaceConfig, error) {
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+workspaceSelectCols+` FROM brain_slack_workspaces ORDER BY enabled DESC, workspace_name COLLATE NOCASE ASC, profile ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]WorkspaceConfig, 0)
	for rows.Next() {
		cfg, err := scanWorkspaceConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *cfg)
	}
	return out, rows.Err()
}

func (s *Store) UpsertWorkspaceConfig(ctx context.Context, cfg WorkspaceConfig) (*WorkspaceConfig, error) {
	normalizeWorkspaceConfig(&cfg)
	if cfg.Profile == "" {
		return nil, errors.New("profile is required")
	}
	now := time.Now().UTC()
	err := s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_slack_workspaces (
				profile, workspace_id, workspace_name, workspace_url,
				enabled, realtime_enabled, capture_all_dms, capture_mentions, ignore_bot_dms,
				debounce_ms, max_wait_ms, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(profile) DO UPDATE SET
				workspace_id = CASE WHEN excluded.workspace_id != '' THEN excluded.workspace_id ELSE brain_slack_workspaces.workspace_id END,
				workspace_name = CASE WHEN excluded.workspace_name != '' THEN excluded.workspace_name ELSE brain_slack_workspaces.workspace_name END,
				workspace_url = CASE WHEN excluded.workspace_url != '' THEN excluded.workspace_url ELSE brain_slack_workspaces.workspace_url END,
				enabled = excluded.enabled,
				realtime_enabled = excluded.realtime_enabled,
				capture_all_dms = excluded.capture_all_dms,
				capture_mentions = excluded.capture_mentions,
				ignore_bot_dms = excluded.ignore_bot_dms,
				debounce_ms = excluded.debounce_ms,
				max_wait_ms = excluded.max_wait_ms,
				updated_at = excluded.updated_at
		`,
			cfg.Profile,
			cfg.WorkspaceID,
			cfg.WorkspaceName,
			cfg.WorkspaceURL,
			boolToInt(cfg.Enabled),
			boolToInt(cfg.RealtimeEnabled),
			boolToInt(cfg.CaptureAllDMs),
			boolToInt(cfg.CaptureMentions),
			boolToInt(cfg.IgnoreBotDMs),
			cfg.DebounceMs,
			cfg.MaxWaitMs,
			now,
			now,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetWorkspaceConfig(ctx, cfg.Profile)
}

func (s *Store) DeleteWorkspaceConfig(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return l1store.ErrNotFound
	}
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `DELETE FROM brain_slack_channels WHERE profile = ?`, profile)
		_, _ = tx.ExecContext(ctx, `DELETE FROM brain_slack_users WHERE profile = ?`, profile)
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_slack_workspaces WHERE profile = ?`, profile); err != nil {
			return err
		}
		return nil
	})
}
