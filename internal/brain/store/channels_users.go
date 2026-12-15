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
	ChannelKindPublic  = "public_channel"
	ChannelKindPrivate = "private_channel"
	ChannelKindDM      = "dm"
	ChannelKindMPIM    = "mpim"
)

// Channel represents a cached Slack channel, DM, or group DM for a workspace profile,
// along with optional explicit operator follow/mute override (Followed == nil inherits policy).
type Channel struct {
	Profile        string    `json:"profile"`
	ChannelID      string    `json:"channel_id"`
	WorkspaceID    string    `json:"workspace_id"`
	Name           string    `json:"name"`
	DisplayName    string    `json:"display_name"`
	Kind           string    `json:"kind"` // public_channel | private_channel | dm | mpim
	IsPrivate      bool      `json:"is_private"`
	IsMember       bool      `json:"is_member"`
	IsBot          bool      `json:"is_bot"`
	IsMuted        bool      `json:"is_muted"`
	NumMembers     int       `json:"num_members"`
	Topic          string    `json:"topic"`
	Purpose        string    `json:"purpose"`
	UserID         string    `json:"user_id,omitempty"`
	Followed       *bool     `json:"followed"` // nil = inherit, true = followed, false = muted/opted-out
	LastActivityAt float64   `json:"last_activity_at"`
	SyncedAt       time.Time `json:"synced_at"`
}

// IsDMLike reports whether the conversation is a 1:1 DM or multi-person DM.
func (c Channel) IsDMLike() bool {
	return c.Kind == ChannelKindDM || c.Kind == ChannelKindMPIM || strings.HasPrefix(c.ChannelID, "D")
}

// SlackUser represents a cached Slack workspace user for mention and DM resolution.
type SlackUser struct {
	Profile     string    `json:"profile"`
	UserID      string    `json:"user_id"`
	Name        string    `json:"name"`
	RealName    string    `json:"real_name"`
	DisplayName string    `json:"display_name"`
	Email       string    `json:"email"`
	IsBot       bool      `json:"is_bot"`
	IsDeleted   bool      `json:"is_deleted"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// BestLabel returns the cleanest human-readable display name for u.
func (u SlackUser) BestLabel() string {
	for _, s := range []string{u.RealName, u.DisplayName, u.Name, u.UserID} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return u.UserID
}

const channelSelectCols = `
	profile, channel_id, workspace_id, name, display_name, kind,
	is_private, is_member, is_bot, is_muted, num_members,
	topic, purpose, user_id, followed, last_activity_at, synced_at
`

func scanChannel(scanner interface{ Scan(dest ...any) error }) (*Channel, error) {
	var c Channel
	var isPrivate, isMember, isBot, isMuted int
	var followed sql.NullInt64
	var syncedRaw any
	if err := scanner.Scan(
		&c.Profile,
		&c.ChannelID,
		&c.WorkspaceID,
		&c.Name,
		&c.DisplayName,
		&c.Kind,
		&isPrivate,
		&isMember,
		&isBot,
		&isMuted,
		&c.NumMembers,
		&c.Topic,
		&c.Purpose,
		&c.UserID,
		&followed,
		&c.LastActivityAt,
		&syncedRaw,
	); err != nil {
		return nil, err
	}
	c.IsPrivate = isPrivate != 0
	c.IsMember = isMember != 0
	c.IsBot = isBot != 0
	c.IsMuted = isMuted != 0
	if followed.Valid {
		v := followed.Int64 != 0
		c.Followed = &v
	}
	c.SyncedAt = l1store.ParseSQLiteTime(syncedRaw, time.Now().UTC())
	return &c, nil
}

func (s *Store) ListChannels(ctx context.Context, profile string) ([]Channel, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return []Channel{}, nil
	}
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+channelSelectCols+`
		 FROM brain_slack_channels
		 WHERE profile = ?
		 ORDER BY
		   CASE WHEN followed = 1 THEN 0 ELSE 1 END,
		   last_activity_at DESC,
		   display_name COLLATE NOCASE ASC`,
		profile,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Channel, 0)
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	return out, rows.Err()
}

func (s *Store) GetChannel(ctx context.Context, profile, channelID string) (*Channel, error) {
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+channelSelectCols+` FROM brain_slack_channels WHERE profile = ? AND channel_id = ?`,
		strings.TrimSpace(profile),
		strings.TrimSpace(channelID),
	)
	ch, err := scanChannel(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return ch, err
}

// ReplaceWorkspaceCatalog refreshes the cached channel catalog for profile while
// preserving any explicit operator followed/muted overrides (`followed IS NOT NULL`).
func (s *Store) ReplaceWorkspaceCatalog(ctx context.Context, profile string, items []Channel) error {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return errors.New("profile is required")
	}
	now := time.Now().UTC()
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO brain_slack_channels (
				profile, channel_id, workspace_id, name, display_name, kind,
				is_private, is_member, is_bot, is_muted, num_members,
				topic, purpose, user_id, followed, last_activity_at, synced_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
			ON CONFLICT(profile, channel_id) DO UPDATE SET
				workspace_id = CASE WHEN excluded.workspace_id != '' THEN excluded.workspace_id ELSE brain_slack_channels.workspace_id END,
				name = excluded.name,
				display_name = excluded.display_name,
				kind = excluded.kind,
				is_private = excluded.is_private,
				is_member = excluded.is_member,
				is_bot = excluded.is_bot,
				is_muted = excluded.is_muted,
				num_members = excluded.num_members,
				topic = excluded.topic,
				purpose = excluded.purpose,
				user_id = excluded.user_id,
				last_activity_at = CASE
					WHEN excluded.last_activity_at > brain_slack_channels.last_activity_at THEN excluded.last_activity_at
					ELSE brain_slack_channels.last_activity_at
				END,
				synced_at = excluded.synced_at
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		seen := make(map[string]struct{}, len(items))
		for _, ch := range items {
			cid := strings.TrimSpace(ch.ChannelID)
			if cid == "" {
				continue
			}
			seen[cid] = struct{}{}
			name := strings.TrimSpace(ch.Name)
			if name == "" {
				name = cid
			}
			disp := strings.TrimSpace(ch.DisplayName)
			if disp == "" {
				disp = name
			}
			kind := strings.TrimSpace(ch.Kind)
			if kind == "" {
				if strings.HasPrefix(cid, "D") {
					kind = ChannelKindDM
				} else {
					kind = ChannelKindPublic
				}
			}
			if _, err := stmt.ExecContext(
				ctx,
				profile,
				cid,
				strings.TrimSpace(ch.WorkspaceID),
				name,
				disp,
				kind,
				boolToInt(ch.IsPrivate),
				boolToInt(ch.IsMember),
				boolToInt(ch.IsBot),
				boolToInt(ch.IsMuted),
				ch.NumMembers,
				strings.TrimSpace(ch.Topic),
				strings.TrimSpace(ch.Purpose),
				strings.TrimSpace(ch.UserID),
				ch.LastActivityAt,
				now,
			); err != nil {
				return err
			}
		}

		// Prune stale unconfigured rows that disappeared from the workspace catalog.
		rows, err := tx.QueryContext(ctx, `SELECT channel_id FROM brain_slack_channels WHERE profile = ? AND followed IS NULL`, profile)
		if err != nil {
			return err
		}
		var stale []string
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				_ = rows.Close()
				return err
			}
			if _, ok := seen[cid]; !ok {
				stale = append(stale, cid)
			}
		}
		_ = rows.Close()

		for _, cid := range stale {
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_slack_channels WHERE profile = ? AND channel_id = ? AND followed IS NULL`, profile, cid); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetChannelFollowed sets or clears the explicit followed state for (profile, channelID).
// If the channel is not yet in the local catalog, fallback is inserted seamlessly.
func (s *Store) SetChannelFollowed(ctx context.Context, profile, channelID string, followed *bool, fallback *Channel) (*Channel, error) {
	profile = strings.TrimSpace(profile)
	channelID = strings.TrimSpace(channelID)
	if profile == "" || channelID == "" {
		return nil, errors.New("profile and channel_id are required")
	}

	var followedParam any
	if followed != nil {
		followedParam = boolToInt(*followed)
	}

	name := channelID
	displayName := channelID
	kind := ChannelKindPublic
	if strings.HasPrefix(channelID, "D") {
		kind = ChannelKindDM
	}
	workspaceID := ""
	isPrivate := kind == ChannelKindDM || kind == ChannelKindMPIM || strings.HasPrefix(channelID, "G")
	if fallback != nil {
		if n := strings.TrimSpace(fallback.Name); n != "" {
			name = n
		}
		if d := strings.TrimSpace(fallback.DisplayName); d != "" {
			displayName = d
		} else {
			displayName = name
		}
		if k := strings.TrimSpace(fallback.Kind); k != "" {
			kind = k
		}
		if w := strings.TrimSpace(fallback.WorkspaceID); w != "" {
			workspaceID = w
		}
		if fallback.IsPrivate {
			isPrivate = true
		}
	}

	now := time.Now().UTC()
	err := s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_slack_channels (
				profile, channel_id, workspace_id, name, display_name, kind,
				is_private, is_member, followed, synced_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT(profile, channel_id) DO UPDATE SET
				followed = excluded.followed,
				name = CASE
					WHEN brain_slack_channels.name = '' OR brain_slack_channels.name = brain_slack_channels.channel_id
					THEN excluded.name
					ELSE brain_slack_channels.name
				END,
				display_name = CASE
					WHEN brain_slack_channels.display_name = '' OR brain_slack_channels.display_name = brain_slack_channels.channel_id
					THEN excluded.display_name
					ELSE brain_slack_channels.display_name
				END
		`,
			profile,
			channelID,
			workspaceID,
			name,
			displayName,
			kind,
			boolToInt(isPrivate),
			followedParam,
			now,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetChannel(ctx, profile, channelID)
}

func (s *Store) TouchChannelActivity(ctx context.Context, profile, channelID string, tsSec float64) error {
	if tsSec <= 0 {
		tsSec = float64(time.Now().Unix())
	}
	return s.base.WithWriteLock(func() error {
		_, err := s.base.DB().ExecContext(ctx, `
			UPDATE brain_slack_channels
			SET last_activity_at = CASE WHEN ? > last_activity_at THEN ? ELSE last_activity_at END
			WHERE profile = ? AND channel_id = ?
		`, tsSec, tsSec, strings.TrimSpace(profile), strings.TrimSpace(channelID))
		return err
	})
}

// --- Users Cache ---

func (s *Store) UpsertUsers(ctx context.Context, profile string, users []SlackUser) error {
	profile = strings.TrimSpace(profile)
	if profile == "" || len(users) == 0 {
		return nil
	}
	now := time.Now().UTC()
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO brain_slack_users (
				profile, user_id, name, real_name, display_name, email, is_bot, is_deleted, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(profile, user_id) DO UPDATE SET
				name = CASE WHEN excluded.name != '' THEN excluded.name ELSE brain_slack_users.name END,
				real_name = CASE WHEN excluded.real_name != '' THEN excluded.real_name ELSE brain_slack_users.real_name END,
				display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE brain_slack_users.display_name END,
				email = CASE WHEN excluded.email != '' THEN excluded.email ELSE brain_slack_users.email END,
				is_bot = excluded.is_bot,
				is_deleted = excluded.is_deleted,
				updated_at = excluded.updated_at
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, u := range users {
			uid := strings.TrimSpace(u.UserID)
			if uid == "" {
				continue
			}
			if _, err := stmt.ExecContext(
				ctx,
				profile,
				uid,
				strings.TrimSpace(u.Name),
				strings.TrimSpace(u.RealName),
				strings.TrimSpace(u.DisplayName),
				strings.TrimSpace(u.Email),
				boolToInt(u.IsBot),
				boolToInt(u.IsDeleted),
				now,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ListUsers(ctx context.Context, profile string) ([]SlackUser, error) {
	rows, err := s.base.DB().QueryContext(ctx, `
		SELECT profile, user_id, name, real_name, display_name, email, is_bot, is_deleted, updated_at
		FROM brain_slack_users
		WHERE profile = ?
	`, strings.TrimSpace(profile))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SlackUser, 0)
	for rows.Next() {
		var u SlackUser
		var isBot, isDel int
		var updRaw any
		if err := rows.Scan(
			&u.Profile,
			&u.UserID,
			&u.Name,
			&u.RealName,
			&u.DisplayName,
			&u.Email,
			&isBot,
			&isDel,
			&updRaw,
		); err != nil {
			return nil, err
		}
		u.IsBot = isBot != 0
		u.IsDeleted = isDel != 0
		u.UpdatedAt = l1store.ParseSQLiteTime(updRaw, time.Now().UTC())
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) GetUser(ctx context.Context, profile, userID string) (*SlackUser, error) {
	var u SlackUser
	var isBot, isDel int
	var updRaw any
	err := s.base.DB().QueryRowContext(ctx, `
		SELECT profile, user_id, name, real_name, display_name, email, is_bot, is_deleted, updated_at
		FROM brain_slack_users
		WHERE profile = ? AND user_id = ?
	`, strings.TrimSpace(profile), strings.TrimSpace(userID)).Scan(
		&u.Profile,
		&u.UserID,
		&u.Name,
		&u.RealName,
		&u.DisplayName,
		&u.Email,
		&isBot,
		&isDel,
		&updRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.IsBot = isBot != 0
	u.IsDeleted = isDel != 0
	u.UpdatedAt = l1store.ParseSQLiteTime(updRaw, time.Now().UTC())
	return &u, nil
}
