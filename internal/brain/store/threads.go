package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// SlackFileMeta stores lightweight metadata for files attached to a Slack message.
type SlackFileMeta struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Title     string `json:"title,omitempty"`
	MimeType  string `json:"mimetype,omitempty"`
	FileType  string `json:"filetype,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Permalink string `json:"permalink,omitempty"`
	Preview   string `json:"preview,omitempty"`
}

// SlackAttachmentMeta stores unfurl / shared-message summaries on a Slack message.
type SlackAttachmentMeta struct {
	AuthorName      string `json:"author_name,omitempty"`
	Title           string `json:"title,omitempty"`
	Text            string `json:"text,omitempty"`
	FromURL         string `json:"from_url,omitempty"`
	ChannelName     string `json:"channel_name,omitempty"`
	IsSharedMessage bool   `json:"is_shared_message,omitempty"`
}

// SlackReaction stores an emoji reaction summary on a Slack message.
type SlackReaction struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// IncomingThread represents a Slack thread or DM conversation observed by Brain Core.
type IncomingThread struct {
	ID               string     `json:"id"`
	Profile          string     `json:"profile"`
	WorkspaceID      string     `json:"workspace_id"`
	WorkspaceName    string     `json:"workspace_name"`
	ChannelID        string     `json:"channel_id"`
	ChannelName      string     `json:"channel_name"`
	ChannelKind      string     `json:"channel_kind"`
	ThreadTS         string     `json:"thread_ts"`
	IsActualThread   bool       `json:"is_actual_thread"`
	CaptureReason    string     `json:"capture_reason"`
	MentionsSelf     bool       `json:"mentions_self"`
	ParticipantNames []string   `json:"participant_names"`
	LastAuthorID     string     `json:"last_author_id"`
	LastAuthorName   string     `json:"last_author_name"`
	FirstMessageTS   string     `json:"first_message_ts"`
	LastMessageTS    string     `json:"last_message_ts"`
	PreviewText      string     `json:"preview_text"`
	MessageCount     int        `json:"message_count"`
	UnreadCount      int        `json:"unread_count"`
	Permalink        string     `json:"permalink"`
	FirstSeenAt      time.Time  `json:"first_seen_at"`
	LastEventAt      time.Time  `json:"last_event_at"`
	HydratedAt       *time.Time `json:"hydrated_at,omitempty"`
}

// ThreadMessage represents one chronological message bubble inside an IncomingThread.
type ThreadMessage struct {
	ID           int64                 `json:"id"`
	ThreadID     string                `json:"thread_id"`
	Profile      string                `json:"profile"`
	ChannelID    string                `json:"channel_id"`
	MessageTS    string                `json:"message_ts"`
	ThreadTS     string                `json:"thread_ts"`
	AuthorID     string                `json:"author_id"`
	AuthorName   string                `json:"author_name"`
	IsSelf       bool                  `json:"is_self"`
	IsBot        bool                  `json:"is_bot"`
	RawText      string                `json:"raw_text"`
	RenderedText string                `json:"rendered_text"`
	Files        []SlackFileMeta       `json:"files"`
	Attachments  []SlackAttachmentMeta `json:"attachments"`
	Reactions    []SlackReaction       `json:"reactions"`
	Source       string                `json:"source"`
	MessageTime  time.Time             `json:"message_time"`
	CreatedAt    time.Time             `json:"created_at"`
}

// UpsertThreadInput carries a thread header and one or more messages to merge atomically.
type UpsertThreadInput struct {
	Profile         string
	WorkspaceID     string
	WorkspaceName   string
	ChannelID       string
	ChannelName     string
	ChannelKind     string
	ThreadTS        string
	IsActualThread  bool
	CaptureReason   string
	MentionsSelf    bool
	Permalink       string
	MarkHydrated    bool
	IncrementUnread bool
	Messages        []ThreadMessage
}

// ThreadFilter filters ListThreads queries.
type ThreadFilter struct {
	Profile    string
	Kind       string // "" | "all" | "channel" | "dm" | "mentions"
	UnreadOnly bool
	Query      string
	Limit      int
}

const threadSelectCols = `
	id, profile, workspace_id, workspace_name, channel_id, channel_name, channel_kind,
	thread_ts, is_actual_thread, capture_reason, mentions_self, participant_names_json,
	last_author_id, last_author_name, first_message_ts, last_message_ts,
	preview_text, message_count, unread_count, permalink,
	first_seen_at, last_event_at, hydrated_at
`

func scanThread(scanner interface{ Scan(dest ...any) error }) (*IncomingThread, error) {
	var t IncomingThread
	var isActual, mentionsSelf int
	var participantsJSON string
	var firstSeenRaw, lastEventRaw, hydratedRaw any
	if err := scanner.Scan(
		&t.ID,
		&t.Profile,
		&t.WorkspaceID,
		&t.WorkspaceName,
		&t.ChannelID,
		&t.ChannelName,
		&t.ChannelKind,
		&t.ThreadTS,
		&isActual,
		&t.CaptureReason,
		&mentionsSelf,
		&participantsJSON,
		&t.LastAuthorID,
		&t.LastAuthorName,
		&t.FirstMessageTS,
		&t.LastMessageTS,
		&t.PreviewText,
		&t.MessageCount,
		&t.UnreadCount,
		&t.Permalink,
		&firstSeenRaw,
		&lastEventRaw,
		&hydratedRaw,
	); err != nil {
		return nil, err
	}
	t.IsActualThread = isActual != 0
	t.MentionsSelf = mentionsSelf != 0
	_ = json.Unmarshal([]byte(participantsJSON), &t.ParticipantNames)
	if t.ParticipantNames == nil {
		t.ParticipantNames = []string{}
	}
	now := time.Now().UTC()
	t.FirstSeenAt = l1store.ParseSQLiteTime(firstSeenRaw, now)
	t.LastEventAt = l1store.ParseSQLiteTime(lastEventRaw, t.FirstSeenAt)
	if hydratedRaw != nil {
		ht := l1store.ParseSQLiteTime(hydratedRaw, time.Time{})
		if !ht.IsZero() {
			t.HydratedAt = &ht
		}
	}
	return &t, nil
}

func scanThreadMessage(scanner interface{ Scan(dest ...any) error }) (*ThreadMessage, error) {
	var m ThreadMessage
	var isSelf, isBot int
	var filesJSON, attJSON, reactJSON string
	var msgTimeRaw, createdRaw any
	if err := scanner.Scan(
		&m.ID,
		&m.ThreadID,
		&m.Profile,
		&m.ChannelID,
		&m.MessageTS,
		&m.ThreadTS,
		&m.AuthorID,
		&m.AuthorName,
		&isSelf,
		&isBot,
		&m.RawText,
		&m.RenderedText,
		&filesJSON,
		&attJSON,
		&reactJSON,
		&m.Source,
		&msgTimeRaw,
		&createdRaw,
	); err != nil {
		return nil, err
	}
	m.IsSelf = isSelf != 0
	m.IsBot = isBot != 0
	_ = json.Unmarshal([]byte(filesJSON), &m.Files)
	if m.Files == nil {
		m.Files = []SlackFileMeta{}
	}
	_ = json.Unmarshal([]byte(attJSON), &m.Attachments)
	if m.Attachments == nil {
		m.Attachments = []SlackAttachmentMeta{}
	}
	_ = json.Unmarshal([]byte(reactJSON), &m.Reactions)
	if m.Reactions == nil {
		m.Reactions = []SlackReaction{}
	}
	now := time.Now().UTC()
	m.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	m.MessageTime = l1store.ParseSQLiteTime(msgTimeRaw, SlackTSToTime(m.MessageTS, m.CreatedAt))
	return &m, nil
}

// FindActiveDMThread returns the most recent non-threaded DM conversation in
// (profile, channelID) if its last message occurred within window (e.g. 30m),
// allowing consecutive DM messages to group into a coherent conversation card.
func (s *Store) FindActiveDMThread(ctx context.Context, profile, channelID, incomingTS string, window time.Duration) (*IncomingThread, error) {
	row := s.base.DB().QueryRowContext(ctx, `
		SELECT `+threadSelectCols+`
		FROM brain_slack_threads
		WHERE profile = ? AND channel_id = ? AND is_actual_thread = 0
		ORDER BY last_event_at DESC
		LIMIT 1
	`, strings.TrimSpace(profile), strings.TrimSpace(channelID))
	th, err := scanThread(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lastTime := SlackTSToTime(th.LastMessageTS, th.LastEventAt)
	inTime := SlackTSToTime(incomingTS, time.Now().UTC())
	diff := inTime.Sub(lastTime)
	if diff < 0 {
		diff = -diff
	}
	if diff <= window {
		return th, nil
	}
	return nil, nil
}

// HasTrackedThread reports whether (profile, channelID, threadTS) already exists.
func (s *Store) HasTrackedThread(ctx context.Context, profile, channelID, threadTS string) (bool, error) {
	var count int
	err := s.base.DB().QueryRowContext(ctx, `
		SELECT COUNT(1) FROM brain_slack_threads
		WHERE profile = ? AND channel_id = ? AND thread_ts = ?
	`, strings.TrimSpace(profile), strings.TrimSpace(channelID), strings.TrimSpace(threadTS)).Scan(&count)
	return count > 0, err
}

// UpsertThreadWithMessages atomically inserts or updates an IncomingThread and merges
// its messages (deduplicated by message_ts), recomputing summary fields cleanly.
func (s *Store) UpsertThreadWithMessages(ctx context.Context, in UpsertThreadInput) (*IncomingThread, []ThreadMessage, int, error) {
	profile := strings.TrimSpace(in.Profile)
	channelID := strings.TrimSpace(in.ChannelID)
	threadTS := strings.TrimSpace(in.ThreadTS)
	if profile == "" || channelID == "" || threadTS == "" {
		return nil, nil, 0, errors.New("profile, channel_id, and thread_ts are required")
	}

	var threadID string
	addedCount := 0
	now := time.Now().UTC()

	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM brain_slack_threads
			WHERE profile = ? AND channel_id = ? AND thread_ts = ?
		`, profile, channelID, threadTS).Scan(&threadID)
		if errors.Is(err, sql.ErrNoRows) {
			threadID = "thr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			chanKind := strings.TrimSpace(in.ChannelKind)
			if chanKind == "" {
				if strings.HasPrefix(channelID, "D") {
					chanKind = ChannelKindDM
				} else {
					chanKind = ChannelKindPublic
				}
			}
			chanName := strings.TrimSpace(in.ChannelName)
			if chanName == "" {
				chanName = channelID
			}
			var hydratedAt any
			if in.MarkHydrated {
				hydratedAt = now
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO brain_slack_threads (
					id, profile, workspace_id, workspace_name, channel_id, channel_name, channel_kind,
					thread_ts, is_actual_thread, capture_reason, mentions_self,
					permalink, first_seen_at, last_event_at, hydrated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				threadID,
				profile,
				strings.TrimSpace(in.WorkspaceID),
				strings.TrimSpace(in.WorkspaceName),
				channelID,
				chanName,
				chanKind,
				threadTS,
				boolToInt(in.IsActualThread),
				strings.TrimSpace(in.CaptureReason),
				boolToInt(in.MentionsSelf),
				strings.TrimSpace(in.Permalink),
				now,
				now,
				hydratedAt,
			); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		// Upsert each message in chronological order.
		for _, m := range in.Messages {
			mts := strings.TrimSpace(m.MessageTS)
			if mts == "" {
				continue
			}
			var existingID int64
			qErr := tx.QueryRowContext(ctx, `
				SELECT id FROM brain_slack_messages WHERE thread_id = ? AND message_ts = ?
			`, threadID, mts).Scan(&existingID)
			isNew := errors.Is(qErr, sql.ErrNoRows)
			if qErr != nil && !isNew {
				return qErr
			}

			filesB, _ := json.Marshal(nonNilSlice(m.Files))
			attB, _ := json.Marshal(nonNilSlice(m.Attachments))
			reactB, _ := json.Marshal(nonNilSlice(m.Reactions))
			msgTime := m.MessageTime
			if msgTime.IsZero() {
				msgTime = SlackTSToTime(mts, now)
			}
			rendered := strings.TrimSpace(m.RenderedText)
			if rendered == "" {
				rendered = strings.TrimSpace(m.RawText)
			}
			source := strings.TrimSpace(m.Source)
			if source == "" {
				source = "ws"
			}

			if isNew {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO brain_slack_messages (
						thread_id, profile, channel_id, message_ts, thread_ts,
						author_id, author_name, is_self, is_bot,
						raw_text, rendered_text, files_json, attachments_json, reactions_json,
						source, message_time, created_at
					) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				`,
					threadID,
					profile,
					channelID,
					mts,
					strings.TrimSpace(m.ThreadTS),
					strings.TrimSpace(m.AuthorID),
					strings.TrimSpace(m.AuthorName),
					boolToInt(m.IsSelf),
					boolToInt(m.IsBot),
					m.RawText,
					rendered,
					string(filesB),
					string(attB),
					string(reactB),
					source,
					msgTime,
					now,
				); err != nil {
					return err
				}
				if !m.IsSelf {
					addedCount++
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE brain_slack_messages
					SET author_id = CASE WHEN ? != '' THEN ? ELSE author_id END,
					    author_name = CASE WHEN ? != '' AND ? != author_id THEN ? ELSE author_name END,
					    is_self = CASE WHEN ? = 1 THEN 1 ELSE is_self END,
					    is_bot = CASE WHEN ? = 1 THEN 1 ELSE is_bot END,
					    raw_text = CASE WHEN ? != '' THEN ? ELSE raw_text END,
					    rendered_text = CASE WHEN ? != '' THEN ? ELSE rendered_text END,
					    files_json = CASE WHEN ? != '[]' THEN ? ELSE files_json END,
					    attachments_json = CASE WHEN ? != '[]' THEN ? ELSE attachments_json END,
					    reactions_json = CASE WHEN ? != '[]' THEN ? ELSE reactions_json END
					WHERE id = ?
				`,
					strings.TrimSpace(m.AuthorID), strings.TrimSpace(m.AuthorID),
					strings.TrimSpace(m.AuthorName), strings.TrimSpace(m.AuthorName), strings.TrimSpace(m.AuthorName),
					boolToInt(m.IsSelf),
					boolToInt(m.IsBot),
					m.RawText, m.RawText,
					rendered, rendered,
					string(filesB), string(filesB),
					string(attB), string(attB),
					string(reactB), string(reactB),
					existingID,
				); err != nil {
					return err
				}
			}
		}

		// Re-read all messages for threadID to compute deterministic summary metadata.
		rows, err := tx.QueryContext(ctx, `
			SELECT id, thread_id, profile, channel_id, message_ts, thread_ts,
			       author_id, author_name, is_self, is_bot, raw_text, rendered_text,
			       files_json, attachments_json, reactions_json, source, message_time, created_at
			FROM brain_slack_messages
			WHERE thread_id = ?
		`, threadID)
		if err != nil {
			return err
		}
		var allMsgs []ThreadMessage
		for rows.Next() {
			tm, sErr := scanThreadMessage(rows)
			if sErr != nil {
				_ = rows.Close()
				return sErr
			}
			allMsgs = append(allMsgs, *tm)
		}
		_ = rows.Close()

		sort.Slice(allMsgs, func(i, j int) bool {
			return CompareSlackTS(allMsgs[i].MessageTS, allMsgs[j].MessageTS) < 0
		})

		var (
			firstTS        = threadTS
			lastTS         = threadTS
			lastAuthorID   string
			lastAuthorName string
			previewText    string
			participants   []string
			seenPart       = make(map[string]struct{})
			isActual       = in.IsActualThread
			lastEventAt    = now
		)
		if len(allMsgs) > 0 {
			firstTS = allMsgs[0].MessageTS
			last := allMsgs[len(allMsgs)-1]
			lastTS = last.MessageTS
			lastAuthorID = last.AuthorID
			lastAuthorName = last.AuthorName
			previewText = summarizeMessagePreview(last)
			lastEventAt = SlackTSToTime(last.MessageTS, now)
			for _, m := range allMsgs {
				if m.ThreadTS != "" && m.ThreadTS != m.MessageTS {
					isActual = true
				}
				label := strings.TrimSpace(m.AuthorName)
				if label == "" {
					label = strings.TrimSpace(m.AuthorID)
				}
				if label != "" {
					key := strings.ToLower(label)
					if _, dup := seenPart[key]; !dup {
						seenPart[key] = struct{}{}
						participants = append(participants, label)
					}
				}
			}
		}

		partJSON, _ := json.Marshal(nonNilSlice(participants))
		unreadDelta := 0
		if in.IncrementUnread && addedCount > 0 {
			unreadDelta = addedCount
		}

		var hydratedParam any
		if in.MarkHydrated {
			hydratedParam = now
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE brain_slack_threads
			SET workspace_id = CASE WHEN ? != '' THEN ? ELSE workspace_id END,
			    workspace_name = CASE WHEN ? != '' THEN ? ELSE workspace_name END,
			    channel_name = CASE WHEN ? != '' AND ? != channel_id THEN ? ELSE channel_name END,
			    channel_kind = CASE WHEN ? != '' THEN ? ELSE channel_kind END,
			    is_actual_thread = CASE WHEN ? = 1 THEN 1 ELSE is_actual_thread END,
			    capture_reason = CASE
			        WHEN ? = 'mention' THEN 'mention'
			        WHEN capture_reason = '' THEN ?
			        ELSE capture_reason
			    END,
			    mentions_self = CASE WHEN ? = 1 THEN 1 ELSE mentions_self END,
			    participant_names_json = ?,
			    last_author_id = ?,
			    last_author_name = ?,
			    first_message_ts = ?,
			    last_message_ts = ?,
			    preview_text = CASE WHEN ? != '' THEN ? ELSE preview_text END,
			    message_count = ?,
			    unread_count = unread_count + ?,
			    permalink = CASE WHEN ? != '' THEN ? ELSE permalink END,
			    last_event_at = ?,
			    hydrated_at = COALESCE(?, hydrated_at)
			WHERE id = ?
		`,
			strings.TrimSpace(in.WorkspaceID), strings.TrimSpace(in.WorkspaceID),
			strings.TrimSpace(in.WorkspaceName), strings.TrimSpace(in.WorkspaceName),
			strings.TrimSpace(in.ChannelName), strings.TrimSpace(in.ChannelName), strings.TrimSpace(in.ChannelName),
			strings.TrimSpace(in.ChannelKind), strings.TrimSpace(in.ChannelKind),
			boolToInt(isActual),
			strings.TrimSpace(in.CaptureReason), strings.TrimSpace(in.CaptureReason),
			boolToInt(in.MentionsSelf),
			string(partJSON),
			lastAuthorID,
			lastAuthorName,
			firstTS,
			lastTS,
			previewText, previewText,
			len(allMsgs),
			unreadDelta,
			strings.TrimSpace(in.Permalink), strings.TrimSpace(in.Permalink),
			lastEventAt,
			hydratedParam,
			threadID,
		)
		return err
	})
	if err != nil {
		return nil, nil, 0, err
	}

	th, msgs, err := s.GetThreadDetail(ctx, threadID)
	return th, msgs, addedCount, err
}

func summarizeMessagePreview(m ThreadMessage) string {
	txt := strings.TrimSpace(m.RenderedText)
	if txt == "" {
		txt = strings.TrimSpace(m.RawText)
	}
	if txt == "" && len(m.Files) > 0 {
		name := strings.TrimSpace(m.Files[0].Title)
		if name == "" {
			name = strings.TrimSpace(m.Files[0].Name)
		}
		if name == "" {
			name = "attachment"
		}
		txt = fmt.Sprintf("[file: %s]", name)
	}
	if txt == "" && len(m.Attachments) > 0 {
		att := m.Attachments[0]
		txt = strings.TrimSpace(att.Text)
		if txt == "" {
			txt = strings.TrimSpace(att.Title)
		}
	}
	txt = strings.Join(strings.Fields(txt), " ")
	const maxRunes = 220
	if utf8.RuneCountInString(txt) <= maxRunes {
		return txt
	}
	r := []rune(txt)
	return string(r[:maxRunes-1]) + "…"
}

func nonNilSlice[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}

func (s *Store) ListThreads(ctx context.Context, f ThreadFilter) ([]IncomingThread, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	} else if limit > 500 {
		limit = 500
	}

	var clauses []string
	var args []any

	if p := strings.TrimSpace(f.Profile); p != "" && p != "all" {
		clauses = append(clauses, "profile = ?")
		args = append(args, p)
	}
	switch strings.ToLower(strings.TrimSpace(f.Kind)) {
	case "dm", "dms":
		clauses = append(clauses, "channel_kind IN ('dm', 'mpim')")
	case "channel", "channels":
		clauses = append(clauses, "channel_kind IN ('public_channel', 'private_channel')")
	case "mention", "mentions":
		clauses = append(clauses, "(mentions_self = 1 OR capture_reason = 'mention')")
	}
	if f.UnreadOnly {
		clauses = append(clauses, "unread_count > 0")
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		clauses = append(clauses, `(
			LOWER(channel_name) LIKE ? OR
			LOWER(workspace_name) LIKE ? OR
			LOWER(preview_text) LIKE ? OR
			LOWER(last_author_name) LIKE ? OR
			LOWER(participant_names_json) LIKE ?
		)`)
		args = append(args, like, like, like, like, like)
	}

	query := `SELECT ` + threadSelectCols + ` FROM brain_slack_threads`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY last_event_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]IncomingThread, 0)
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *th)
	}
	return out, rows.Err()
}

func (s *Store) GetThread(ctx context.Context, id string) (*IncomingThread, error) {
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+threadSelectCols+` FROM brain_slack_threads WHERE id = ?`,
		strings.TrimSpace(id),
	)
	th, err := scanThread(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return th, err
}

func (s *Store) GetThreadDetail(ctx context.Context, id string) (*IncomingThread, []ThreadMessage, error) {
	th, err := s.GetThread(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.base.DB().QueryContext(ctx, `
		SELECT id, thread_id, profile, channel_id, message_ts, thread_ts,
		       author_id, author_name, is_self, is_bot, raw_text, rendered_text,
		       files_json, attachments_json, reactions_json, source, message_time, created_at
		FROM brain_slack_messages
		WHERE thread_id = ?
	`, th.ID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	msgs := make([]ThreadMessage, 0)
	for rows.Next() {
		m, err := scanThreadMessage(rows)
		if err != nil {
			return nil, nil, err
		}
		msgs = append(msgs, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.Slice(msgs, func(i, j int) bool {
		return CompareSlackTS(msgs[i].MessageTS, msgs[j].MessageTS) < 0
	})
	return th, msgs, nil
}

func (s *Store) MarkThreadRead(ctx context.Context, id string) (*IncomingThread, error) {
	id = strings.TrimSpace(id)
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(ctx, `UPDATE brain_slack_threads SET unread_count = 0 WHERE id = ?`, id)
		if execErr != nil {
			return execErr
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetThread(ctx, id)
}

func (s *Store) MarkAllThreadsRead(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	return s.base.WithWriteLock(func() error {
		if profile != "" && profile != "all" {
			_, err := s.base.DB().ExecContext(ctx, `UPDATE brain_slack_threads SET unread_count = 0 WHERE profile = ?`, profile)
			return err
		}
		_, err := s.base.DB().ExecContext(ctx, `UPDATE brain_slack_threads SET unread_count = 0`)
		return err
	})
}

func (s *Store) ClearThreads(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	return s.base.WithWriteLock(func() error {
		if profile != "" && profile != "all" {
			_, err := s.base.DB().ExecContext(ctx, `DELETE FROM brain_slack_threads WHERE profile = ?`, profile)
			return err
		}
		_, err := s.base.DB().ExecContext(ctx, `DELETE FROM brain_slack_threads`)
		return err
	})
}

func (s *Store) TotalUnreadCount(ctx context.Context) (int, error) {
	var total sql.NullInt64
	err := s.base.DB().QueryRowContext(ctx, `SELECT SUM(unread_count) FROM brain_slack_threads`).Scan(&total)
	if err != nil {
		return 0, err
	}
	if !total.Valid || total.Int64 < 0 {
		return 0, nil
	}
	return int(total.Int64), nil
}
