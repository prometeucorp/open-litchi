package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// Store is the Layer 3 Brain Core repository wrapping the shared Layer 1 SQLite
// *store.Store. Layer 1 and Layer 2 never import this package.
type Store struct {
	base *l1store.Store
}

// New constructs a Layer 3 Brain Store backed by base and applies idempotent
// Brain Core SQLite schema migrations.
func New(base *l1store.Store) (*Store, error) {
	if base == nil {
		return nil, errors.New("brain store requires non-nil base store")
	}
	s := &Store{base: base}
	if err := s.migrate(context.Background()); err != nil {
		return nil, fmt.Errorf("migrate brain schema: %w", err)
	}
	return s, nil
}

// Base returns the underlying Layer 1 *store.Store.
func (s *Store) Base() *l1store.Store {
	return s.base
}

const brainSchemaSQL = `
CREATE TABLE IF NOT EXISTS brain_slack_workspaces (
	profile TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL DEFAULT '',
	workspace_name TEXT NOT NULL DEFAULT '',
	workspace_url TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 0,
	realtime_enabled INTEGER NOT NULL DEFAULT 1,
	capture_all_dms INTEGER NOT NULL DEFAULT 1,
	capture_mentions INTEGER NOT NULL DEFAULT 1,
	ignore_bot_dms INTEGER NOT NULL DEFAULT 1,
	debounce_ms INTEGER NOT NULL DEFAULT 4000,
	max_wait_ms INTEGER NOT NULL DEFAULT 20000,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS brain_slack_channels (
	profile TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	workspace_id TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'public_channel',
	is_private INTEGER NOT NULL DEFAULT 0,
	is_member INTEGER NOT NULL DEFAULT 1,
	is_bot INTEGER NOT NULL DEFAULT 0,
	is_muted INTEGER NOT NULL DEFAULT 0,
	num_members INTEGER NOT NULL DEFAULT 0,
	topic TEXT NOT NULL DEFAULT '',
	purpose TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	followed INTEGER,
	last_activity_at REAL NOT NULL DEFAULT 0,
	synced_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (profile, channel_id)
);

CREATE INDEX IF NOT EXISTS idx_brain_slack_channels_profile
	ON brain_slack_channels(profile, last_activity_at DESC);

CREATE TABLE IF NOT EXISTS brain_slack_users (
	profile TEXT NOT NULL,
	user_id TEXT NOT NULL,
	name TEXT NOT NULL DEFAULT '',
	real_name TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL DEFAULT '',
	is_bot INTEGER NOT NULL DEFAULT 0,
	is_deleted INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (profile, user_id)
);

CREATE TABLE IF NOT EXISTS brain_slack_threads (
	id TEXT PRIMARY KEY,
	profile TEXT NOT NULL,
	workspace_id TEXT NOT NULL DEFAULT '',
	workspace_name TEXT NOT NULL DEFAULT '',
	channel_id TEXT NOT NULL,
	channel_name TEXT NOT NULL DEFAULT '',
	channel_kind TEXT NOT NULL DEFAULT 'public_channel',
	thread_ts TEXT NOT NULL,
	is_actual_thread INTEGER NOT NULL DEFAULT 0,
	capture_reason TEXT NOT NULL DEFAULT '',
	mentions_self INTEGER NOT NULL DEFAULT 0,
	participant_names_json TEXT NOT NULL DEFAULT '[]',
	last_author_id TEXT NOT NULL DEFAULT '',
	last_author_name TEXT NOT NULL DEFAULT '',
	first_message_ts TEXT NOT NULL DEFAULT '',
	last_message_ts TEXT NOT NULL DEFAULT '',
	preview_text TEXT NOT NULL DEFAULT '',
	message_count INTEGER NOT NULL DEFAULT 0,
	unread_count INTEGER NOT NULL DEFAULT 0,
	permalink TEXT NOT NULL DEFAULT '',
	first_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	last_event_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	last_event_unix_ns INTEGER NOT NULL DEFAULT 0,
	hydrated_at DATETIME,
	UNIQUE(profile, channel_id, thread_ts)
);

CREATE INDEX IF NOT EXISTS idx_brain_slack_threads_last_event
	ON brain_slack_threads(last_event_at DESC);
CREATE INDEX IF NOT EXISTS idx_brain_slack_threads_profile
	ON brain_slack_threads(profile, last_event_at DESC);

CREATE TABLE IF NOT EXISTS brain_slack_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	thread_id TEXT NOT NULL REFERENCES brain_slack_threads(id) ON DELETE CASCADE,
	profile TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	message_ts TEXT NOT NULL,
	thread_ts TEXT NOT NULL DEFAULT '',
	author_id TEXT NOT NULL DEFAULT '',
	author_name TEXT NOT NULL DEFAULT '',
	is_self INTEGER NOT NULL DEFAULT 0,
	is_bot INTEGER NOT NULL DEFAULT 0,
	raw_text TEXT NOT NULL DEFAULT '',
	rendered_text TEXT NOT NULL DEFAULT '',
	files_json TEXT NOT NULL DEFAULT '[]',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	reactions_json TEXT NOT NULL DEFAULT '[]',
	source TEXT NOT NULL DEFAULT 'ws',
	message_time DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(thread_id, message_ts)
);

CREATE INDEX IF NOT EXISTS idx_brain_slack_messages_thread
	ON brain_slack_messages(thread_id, message_ts);

CREATE TABLE IF NOT EXISTS brain_settings (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS brain_flow_runs (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL DEFAULT '',
	message_ts TEXT NOT NULL DEFAULT '',
	flow_id TEXT NOT NULL DEFAULT '',
	flow_name TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL DEFAULT 'live',
	trigger_source TEXT NOT NULL DEFAULT 'manual',
	status TEXT NOT NULL DEFAULT 'completed',
	summary_json TEXT NOT NULL DEFAULT '{}',
	node_traces_json TEXT NOT NULL DEFAULT '[]',
	duration_ms INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_flow_runs_thread
	ON brain_flow_runs(thread_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_brain_flow_runs_live_dedup
	ON brain_flow_runs(thread_id, message_ts, mode);

CREATE TABLE IF NOT EXISTS brain_action_items (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL DEFAULT '',
	flow_run_id TEXT NOT NULL DEFAULT '',
	source_node_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	policy TEXT NOT NULL DEFAULT 'oversee',
	status TEXT NOT NULL DEFAULT 'pending_oversee',
	title TEXT NOT NULL DEFAULT '',
	rationale TEXT NOT NULL DEFAULT '',
	confidence REAL NOT NULL DEFAULT 0,
	blast_radius REAL NOT NULL DEFAULT 0,
	payload_json TEXT NOT NULL DEFAULT '{}',
	final_payload_json TEXT NOT NULL DEFAULT '',
	result_json TEXT NOT NULL DEFAULT '',
	due_at DATETIME,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_action_items_thread
	ON brain_action_items(thread_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_brain_action_items_status
	ON brain_action_items(status, created_at DESC);

CREATE TABLE IF NOT EXISTS brain_thread_workspaces (
	thread_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL DEFAULT '',
	project_slug TEXT NOT NULL DEFAULT '',
	environment_id TEXT NOT NULL DEFAULT '',
	last_run_id TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_thread_workspaces_env
	ON brain_thread_workspaces(environment_id);
CREATE INDEX IF NOT EXISTS idx_brain_thread_workspaces_run
	ON brain_thread_workspaces(last_run_id);

CREATE TABLE IF NOT EXISTS brain_calibration_cases (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL DEFAULT '',
	message_ts TEXT NOT NULL DEFAULT '',
	flow_id TEXT NOT NULL DEFAULT '',
	action_item_id TEXT NOT NULL DEFAULT '',
	verdict TEXT NOT NULL DEFAULT '',
	expected_behavior TEXT NOT NULL DEFAULT '',
	rule_added TEXT NOT NULL DEFAULT '',
	messages_snapshot_json TEXT NOT NULL DEFAULT '[]',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_calibration_cases_created
	ON brain_calibration_cases(created_at DESC);

CREATE TABLE IF NOT EXISTS brain_chat_sessions (
	id TEXT PRIMARY KEY,
	flow_id TEXT NOT NULL DEFAULT '',
	flow_run_id TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'idle',
	external_session_id TEXT NOT NULL DEFAULT '',
	draft_flow_json TEXT NOT NULL DEFAULT '',
	draft_rev INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_chat_sessions_flow
	ON brain_chat_sessions(flow_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_brain_chat_sessions_updated
	ON brain_chat_sessions(updated_at DESC);

CREATE TABLE IF NOT EXISTS brain_chat_messages (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES brain_chat_sessions(id) ON DELETE CASCADE,
	role TEXT NOT NULL,
	content TEXT NOT NULL DEFAULT '',
	thought TEXT NOT NULL DEFAULT '',
	tool_calls_json TEXT NOT NULL DEFAULT '[]',
	draft_diff_json TEXT NOT NULL DEFAULT '',
	workspace_mutations_json TEXT NOT NULL DEFAULT '[]',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_brain_chat_messages_session
	ON brain_chat_messages(session_id, created_at ASC);

CREATE TABLE IF NOT EXISTS brain_github_accounts (
	profile TEXT PRIMARY KEY,
	login TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	api_base TEXT NOT NULL DEFAULT 'https://api.github.com',
	auth_source TEXT NOT NULL DEFAULT 'auto',
	enabled INTEGER NOT NULL DEFAULT 0,
	poll_interval_sec INTEGER NOT NULL DEFAULT 30,
	capture_notifications INTEGER NOT NULL DEFAULT 1,
	capture_authored_prs INTEGER NOT NULL DEFAULT 1,
	capture_review_requests INTEGER NOT NULL DEFAULT 1,
	capture_ci_events INTEGER NOT NULL DEFAULT 1,
	capture_branches INTEGER NOT NULL DEFAULT 1,
	watched_repos_json TEXT NOT NULL DEFAULT '[]',
	ignored_repos_json TEXT NOT NULL DEFAULT '[]',
	mark_read_on_github INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS brain_dismissed_threads (
	profile TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	thread_ts TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT 'slack',
	dismissed_last_ts TEXT NOT NULL DEFAULT '',
	dismissed_event_ns INTEGER NOT NULL DEFAULT 0,
	gh_head_sha TEXT NOT NULL DEFAULT '',
	gh_ci_status TEXT NOT NULL DEFAULT '',
	gh_state TEXT NOT NULL DEFAULT '',
	gh_reason TEXT NOT NULL DEFAULT '',
	mentions_self INTEGER NOT NULL DEFAULT 0,
	dismissed_at DATETIME NOT NULL,
	PRIMARY KEY (profile, channel_id, thread_ts)
);
`

func (s *Store) migrate(ctx context.Context) error {
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, brainSchemaSQL); err != nil {
			return err
		}

		// Idempotently add last_event_unix_ns for databases created prior to keyset cursor support.
		colRows, err := tx.QueryContext(ctx, `PRAGMA table_info(brain_slack_threads)`)
		if err != nil {
			return err
		}
		hasUnixNs := false
		hasSource := false
		hasGitHubMeta := false
		for colRows.Next() {
			var (
				cid       int
				name      string
				colType   string
				notNull   int
				dfltValue any
				pk        int
			)
			if sErr := colRows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); sErr != nil {
				_ = colRows.Close()
				return sErr
			}
			switch name {
			case "last_event_unix_ns":
				hasUnixNs = true
			case "source":
				hasSource = true
			case "github_meta_json":
				hasGitHubMeta = true
			}
		}
		_ = colRows.Close()

		if !hasUnixNs {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_slack_threads ADD COLUMN last_event_unix_ns INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
		if !hasSource {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_slack_threads ADD COLUMN source TEXT NOT NULL DEFAULT 'slack'`); err != nil {
				return err
			}
		}
		if !hasGitHubMeta {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_slack_threads ADD COLUMN github_meta_json TEXT NOT NULL DEFAULT '{}'`); err != nil {
				return err
			}
		}

		// Idempotently add gh_state, gh_reason, and mentions_self to brain_dismissed_threads
		// for databases created prior to non-comment GitHub tombstone wakeup support.
		dColRows, err := tx.QueryContext(ctx, `PRAGMA table_info(brain_dismissed_threads)`)
		if err != nil {
			return err
		}
		hasDismissedGHState := false
		hasDismissedGHReason := false
		hasDismissedMentionsSelf := false
		for dColRows.Next() {
			var (
				cid       int
				name      string
				colType   string
				notNull   int
				dfltValue any
				pk        int
			)
			if sErr := dColRows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); sErr != nil {
				_ = dColRows.Close()
				return sErr
			}
			switch name {
			case "gh_state":
				hasDismissedGHState = true
			case "gh_reason":
				hasDismissedGHReason = true
			case "mentions_self":
				hasDismissedMentionsSelf = true
			}
		}
		_ = dColRows.Close()

		if !hasDismissedGHState {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_dismissed_threads ADD COLUMN gh_state TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
		if !hasDismissedGHReason {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_dismissed_threads ADD COLUMN gh_reason TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
		if !hasDismissedMentionsSelf {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE brain_dismissed_threads ADD COLUMN mentions_self INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_brain_slack_threads_cursor
				ON brain_slack_threads(last_event_unix_ns DESC, id DESC)
		`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_brain_slack_threads_source_cursor
				ON brain_slack_threads(source, last_event_unix_ns DESC, id DESC)
		`); err != nil {
			return err
		}

		// Backfill any rows with last_event_unix_ns = 0.
		bfRows, err := tx.QueryContext(ctx, `
			SELECT id, last_message_ts, thread_ts, last_event_at
			FROM brain_slack_threads
			WHERE last_event_unix_ns = 0
		`)
		if err != nil {
			return err
		}
		type bfItem struct {
			id string
			ns int64
		}
		var toBackfill []bfItem
		now := time.Now().UTC()
		for bfRows.Next() {
			var id, lastMsgTS, threadTS string
			var lastEvRaw any
			if sErr := bfRows.Scan(&id, &lastMsgTS, &threadTS, &lastEvRaw); sErr != nil {
				_ = bfRows.Close()
				return sErr
			}
			ts := strings.TrimSpace(lastMsgTS)
			if ts == "" {
				ts = strings.TrimSpace(threadTS)
			}
			t := SlackTSToTime(ts, l1store.ParseSQLiteTime(lastEvRaw, now))
			toBackfill = append(toBackfill, bfItem{id: id, ns: t.UnixNano()})
		}
		_ = bfRows.Close()

		for _, item := range toBackfill {
			if _, err := tx.ExecContext(ctx, `UPDATE brain_slack_threads SET last_event_unix_ns = ? WHERE id = ?`, item.ns, item.id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ParseSlackTS parses a Slack timestamp ("1734123456.789012") into exact seconds and nanoseconds.
func ParseSlackTS(ts string) (sec int64, nsec int64, ok bool) {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return 0, 0, false
	}
	secPart, fracPart, hasDot := strings.Cut(ts, ".")
	sVal, err := strconv.ParseInt(secPart, 10, 64)
	if err != nil || sVal < 0 {
		return 0, 0, false
	}
	if !hasDot || fracPart == "" {
		return sVal, 0, true
	}
	if len(fracPart) > 9 {
		fracPart = fracPart[:9]
	} else if len(fracPart) < 9 {
		fracPart += strings.Repeat("0", 9-len(fracPart))
	}
	nVal, err := strconv.ParseInt(fracPart, 10, 64)
	if err != nil || nVal < 0 {
		return sVal, 0, true
	}
	return sVal, nVal, true
}

// SlackTSToTime converts a Slack message timestamp into a UTC time.Time, falling
// back to fallback when ts is empty or unparseable.
func SlackTSToTime(ts string, fallback time.Time) time.Time {
	sec, nsec, ok := ParseSlackTS(ts)
	if !ok || sec <= 0 {
		return fallback
	}
	return time.Unix(sec, nsec).UTC()
}

// CompareSlackTS compares two Slack message timestamps without float64 precision loss.
func CompareSlackTS(a, b string) int {
	aSec, aNsec, aOK := ParseSlackTS(a)
	bSec, bNsec, bOK := ParseSlackTS(b)
	if aOK && bOK {
		if aSec != bSec {
			if aSec < bSec {
				return -1
			}
			return 1
		}
		if aNsec != bNsec {
			if aNsec < bNsec {
				return -1
			}
			return 1
		}
		return 0
	}
	return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
