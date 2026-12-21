package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// ErrInvalidCursor is returned when a pagination cursor cannot be parsed.
var ErrInvalidCursor = errors.New("invalid thread pagination cursor")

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

// IncomingThread represents a Slack or GitHub thread observed by Brain Core.
type IncomingThread struct {
	ID               string            `json:"id"`
	Source           string            `json:"source"`
	Profile          string            `json:"profile"`
	WorkspaceID      string            `json:"workspace_id"`
	WorkspaceName    string            `json:"workspace_name"`
	ChannelID        string            `json:"channel_id"`
	ChannelName      string            `json:"channel_name"`
	ChannelKind      string            `json:"channel_kind"`
	ThreadTS         string            `json:"thread_ts"`
	IsActualThread   bool              `json:"is_actual_thread"`
	CaptureReason    string            `json:"capture_reason"`
	MentionsSelf     bool              `json:"mentions_self"`
	ParticipantNames []string          `json:"participant_names"`
	LastAuthorID     string            `json:"last_author_id"`
	LastAuthorName   string            `json:"last_author_name"`
	FirstMessageTS   string            `json:"first_message_ts"`
	LastMessageTS    string            `json:"last_message_ts"`
	PreviewText      string            `json:"preview_text"`
	MessageCount     int               `json:"message_count"`
	UnreadCount      int               `json:"unread_count"`
	Permalink        string            `json:"permalink"`
	GitHub           *GitHubThreadMeta `json:"github,omitempty"`
	FirstSeenAt      time.Time         `json:"first_seen_at"`
	LastEventAt      time.Time         `json:"last_event_at"`
	LastEventUnixNs  int64             `json:"-"`
	Cursor           string            `json:"cursor,omitempty"`
	HydratedAt       *time.Time        `json:"hydrated_at,omitempty"`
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
	Source          string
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
	GitHub          *GitHubThreadMeta
	MarkHydrated    bool
	IncrementUnread bool
	LastMessageTS   string
	Stage           string
	// MatchDMWindow, when > 0 for an unthreaded DM conversation (!IsActualThread),
	// matches and merges into any existing unthreaded DM conversation in
	// (Profile, ChannelID) that shares a message_ts or overlaps within this window,
	// preventing duplicate DM cards when backfilling or hydrating mid-conversation.
	MatchDMWindow time.Duration
	Messages      []ThreadMessage
}

// UpsertThreadResult reports the surviving thread, full message list, any secondary
// DM fragment thread IDs deleted during a merge, newly added non-self message count,
// and whether insertion was suppressed by a persistent dismissal tombstone.
type UpsertThreadResult struct {
	Thread           *IncomingThread
	Messages         []ThreadMessage
	RemovedThreadIDs []string
	AddedCount       int
	Suppressed       bool
}

// DismissedThread records a persistent tombstone for a deleted or cleared thread so
// background pollers and manual syncs do not re-ingest it unless newer activity arrives.
type DismissedThread struct {
	Profile          string    `json:"profile"`
	ChannelID        string    `json:"channel_id"`
	ThreadTS         string    `json:"thread_ts"`
	Source           string    `json:"source"`
	DismissedLastTS  string    `json:"dismissed_last_ts"`
	DismissedEventNs int64     `json:"dismissed_event_ns"`
	GHHeadSHA        string    `json:"gh_head_sha,omitempty"`
	GHCIStatus       string    `json:"gh_ci_status,omitempty"`
	GHState          string    `json:"gh_state,omitempty"`
	GHReason         string    `json:"gh_reason,omitempty"`
	MentionsSelf     bool      `json:"mentions_self,omitempty"`
	DismissedAt      time.Time `json:"dismissed_at"`
}

// ThreadFilter filters ListThreads queries.
type ThreadFilter struct {
	Source            string // "" | "all" | "slack" | "github"
	Profile           string
	Kind              string // "" | "all" | "channel" | "dm" | "mentions" | "github" | "prs" | "issues" | "branches" | "ci" | "oversee" | "active"
	UnreadOnly        bool
	OverseeOnly       bool
	FilterByThreadIDs bool
	ActiveThreadIDs   []string
	Query             string
	Cursor            string // "<last_event_unix_ns>:<thread_id>" keyset cursor
	Limit             int
	Offset            int
}

// ThreadPageResult holds one page of threads along with keyset pagination metadata.
type ThreadPageResult struct {
	Threads    []IncomingThread
	HasMore    bool
	NextCursor string
}

const threadSelectCols = `
	id, source, profile, workspace_id, workspace_name, channel_id, channel_name, channel_kind,
	thread_ts, is_actual_thread, capture_reason, mentions_self, participant_names_json,
	last_author_id, last_author_name, first_message_ts, last_message_ts,
	preview_text, message_count, unread_count, permalink, github_meta_json,
	first_seen_at, last_event_at, last_event_unix_ns, hydrated_at
`

func scanThread(scanner interface{ Scan(dest ...any) error }) (*IncomingThread, error) {
	var t IncomingThread
	var isActual, mentionsSelf int
	var participantsJSON, ghMetaJSON string
	var firstSeenRaw, lastEventRaw, hydratedRaw any
	if err := scanner.Scan(
		&t.ID,
		&t.Source,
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
		&ghMetaJSON,
		&firstSeenRaw,
		&lastEventRaw,
		&t.LastEventUnixNs,
		&hydratedRaw,
	); err != nil {
		return nil, err
	}
	t.Source = strings.TrimSpace(t.Source)
	if t.Source == "" {
		if strings.HasPrefix(t.ChannelKind, "github_") || strings.HasPrefix(t.Profile, "github") {
			t.Source = ThreadSourceGitHub
		} else {
			t.Source = ThreadSourceSlack
		}
	}
	if trimmedGH := strings.TrimSpace(ghMetaJSON); trimmedGH != "" && trimmedGH != "{}" && trimmedGH != "null" {
		var meta GitHubThreadMeta
		if err := json.Unmarshal([]byte(trimmedGH), &meta); err == nil {
			t.GitHub = &meta
		}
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
	if t.LastEventUnixNs <= 0 && !t.LastEventAt.IsZero() {
		t.LastEventUnixNs = t.LastEventAt.UnixNano()
	}
	if t.LastEventUnixNs > 0 && t.ID != "" {
		t.Cursor = FormatThreadCursor(t.LastEventUnixNs, t.ID)
	}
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

// OtherThreadMessageTimestamps returns the set of message_ts values already stored under
// any OTHER thread row in (profile, channelID) excluding excludeThreadID.
func (s *Store) OtherThreadMessageTimestamps(ctx context.Context, profile, channelID, excludeThreadID string) (map[string]struct{}, error) {
	rows, err := s.base.DB().QueryContext(ctx, `
		SELECT message_ts
		FROM brain_slack_messages
		WHERE profile = ? AND channel_id = ? AND thread_id != ?
	`, strings.TrimSpace(profile), strings.TrimSpace(channelID), strings.TrimSpace(excludeThreadID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var ts string
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(ts); trimmed != "" {
			out[trimmed] = struct{}{}
		}
	}
	return out, rows.Err()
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
// its messages (deduplicated by message_ts), recomputing summary fields and reporting
// any secondary DM fragment IDs removed during a conversation merge.
func (s *Store) UpsertThreadWithMessages(ctx context.Context, in UpsertThreadInput) (*UpsertThreadResult, error) {
	profile := strings.TrimSpace(in.Profile)
	channelID := strings.TrimSpace(in.ChannelID)
	threadTS := strings.TrimSpace(in.ThreadTS)
	if profile == "" || channelID == "" || threadTS == "" {
		return nil, errors.New("profile, channel_id, and thread_ts are required")
	}

	sourceType := strings.ToLower(strings.TrimSpace(in.Source))
	if sourceType == "" {
		if in.GitHub != nil || strings.HasPrefix(strings.TrimSpace(in.ChannelKind), "github_") || strings.HasPrefix(profile, "github") {
			sourceType = ThreadSourceGitHub
		} else {
			sourceType = ThreadSourceSlack
		}
	}
	ghMetaJSON := "{}"
	if in.GitHub != nil {
		if b, mErr := json.Marshal(in.GitHub); mErr == nil && len(b) > 0 {
			ghMetaJSON = string(b)
		}
	}

	var threadID string
	actualThreadTS := threadTS
	addedCount := 0
	mergedUnread := 0
	mergedMentionsSelf := in.MentionsSelf
	mergedCaptureReason := strings.TrimSpace(in.CaptureReason)
	var removedThreadIDs []string
	suppressed := false
	now := time.Now().UTC()

	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var resurrectedFrom *DismissedThread
		wokeByGitHubState := false

		var existingGHMetaJSON string
		err := tx.QueryRowContext(ctx, `
			SELECT id, thread_ts, github_meta_json FROM brain_slack_threads
			WHERE profile = ? AND channel_id = ? AND thread_ts = ?
		`, profile, channelID, threadTS).Scan(&threadID, &actualThreadTS, &existingGHMetaJSON)
		if err == nil && in.GitHub != nil && strings.TrimSpace(in.GitHub.NotificationID) == "" {
			if trimmedPrev := strings.TrimSpace(existingGHMetaJSON); trimmedPrev != "" && trimmedPrev != "{}" && trimmedPrev != "null" {
				var prevMeta GitHubThreadMeta
				if json.Unmarshal([]byte(trimmedPrev), &prevMeta) == nil && strings.TrimSpace(prevMeta.NotificationID) != "" {
					in.GitHub.NotificationID = strings.TrimSpace(prevMeta.NotificationID)
					if b, mErr := json.Marshal(in.GitHub); mErr == nil && len(b) > 0 {
						ghMetaJSON = string(b)
					}
				}
			}
		}

		// If a GitHub Branch event arrives after an open PR thread for that same head_branch
		// already exists in (profile, channel_id), route the event directly into the PR thread.
		if errors.Is(err, sql.ErrNoRows) && sourceType == ThreadSourceGitHub && strings.TrimSpace(in.ChannelKind) == ChannelKindGitHubBranch {
			headBranch := strings.TrimPrefix(threadTS, "branch:")
			if in.GitHub != nil && strings.TrimSpace(in.GitHub.HeadBranch) != "" {
				headBranch = strings.TrimSpace(in.GitHub.HeadBranch)
			}
			if headBranch != "" {
				prID, prTS, prMeta, fErr := findOpenPRThreadForBranchTx(ctx, tx, profile, channelID, headBranch)
				if fErr != nil {
					return fErr
				}
				if prID != "" {
					threadID = prID
					actualThreadTS = prTS
					err = nil
					// Preserve PR metadata rather than overwriting it with branch-only header fields.
					if prMeta != "" && prMeta != "{}" {
						ghMetaJSON = prMeta
					}
					in.ChannelName = ""
					in.ChannelKind = ChannelKindGitHubPR
					in.Permalink = ""
				}
			}
		}

		if !in.IsActualThread && in.MatchDMWindow > 0 {
			matched, mErr := findMatchingUnthreadedDMThreadsTx(ctx, tx, profile, channelID, threadTS, in.Messages, in.MatchDMWindow)
			if mErr != nil {
				return mErr
			}
			if len(matched) > 0 {
				primary := matched[0]
				if threadID != "" {
					for _, cand := range matched {
						if cand.id == threadID {
							primary = cand
							break
						}
					}
				}
				threadID = primary.id
				actualThreadTS = primary.threadTS
				err = nil

				// If a backfill bridged multiple partial DM fragments, merge secondary fragments into primary.
				for _, sec := range matched {
					if sec.id == primary.id {
						continue
					}
					if sec.mentionsSelf {
						mergedMentionsSelf = true
					}
					if sec.captureReason == "mention" {
						mergedCaptureReason = "mention"
					}
					mergedUnread += sec.unreadCount
					if _, uErr := tx.ExecContext(ctx, `
						UPDATE OR IGNORE brain_slack_messages
						SET thread_id = ?
						WHERE thread_id = ?
					`, primary.id, sec.id); uErr != nil {
						return uErr
					}
					if _, dMsgErr := tx.ExecContext(ctx, `DELETE FROM brain_slack_messages WHERE thread_id = ?`, sec.id); dMsgErr != nil {
						return dMsgErr
					}
					if _, uActErr := tx.ExecContext(ctx, `UPDATE brain_action_items SET thread_id = ? WHERE thread_id = ?`, primary.id, sec.id); uActErr != nil {
						return uActErr
					}
					if _, uRunErr := tx.ExecContext(ctx, `UPDATE brain_flow_runs SET thread_id = ? WHERE thread_id = ?`, primary.id, sec.id); uRunErr != nil {
						return uRunErr
					}
					if _, uWsErr := tx.ExecContext(ctx, `UPDATE OR IGNORE brain_thread_workspaces SET thread_id = ? WHERE thread_id = ?`, primary.id, sec.id); uWsErr != nil {
						return uWsErr
					}
					if _, dWsErr := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id = ?`, sec.id); dWsErr != nil {
						return dWsErr
					}
					if _, dThrErr := tx.ExecContext(ctx, `DELETE FROM brain_slack_threads WHERE id = ?`, sec.id); dThrErr != nil {
						return dThrErr
					}
					removedThreadIDs = append(removedThreadIDs, sec.id)
				}
			}
		}

		if errors.Is(err, sql.ErrNoRows) {
			incomingMaxTS, incomingEventNs := computeIncomingActivityWatermark(in, actualThreadTS)
			d, dErr := getDismissedThreadForUpsertTx(ctx, tx, profile, channelID, actualThreadTS, incomingMaxTS, !in.IsActualThread, in.MatchDMWindow)
			if dErr != nil {
				return dErr
			}
			if d != nil {
				hasNewerMsg := false
				if incomingMaxTS != "" {
					if d.DismissedLastTS != "" {
						hasNewerMsg = CompareSlackTS(incomingMaxTS, d.DismissedLastTS) > 0
					} else if incomingEventNs > 0 {
						hasNewerMsg = incomingEventNs > d.DismissedEventNs
					}
				} else if d.DismissedLastTS == "" && incomingEventNs > 0 {
					hasNewerMsg = incomingEventNs > d.DismissedEventNs
				}

				inMentions := in.MentionsSelf || strings.EqualFold(strings.TrimSpace(in.CaptureReason), "mention")
				var inState, inReason string
				if in.GitHub != nil {
					inState = strings.ToLower(strings.TrimSpace(in.GitHub.State))
					inReason = strings.ToLower(strings.TrimSpace(in.GitHub.Reason))
					if inReason == "" {
						inReason = strings.ToLower(strings.TrimSpace(in.CaptureReason))
					}
					if inReason == "mention" || inReason == "team_mention" {
						inMentions = true
					}
				}
				hasNewerMention := inMentions && !d.MentionsSelf
				if sourceType != ThreadSourceGitHub && in.GitHub == nil && hasNewerMention {
					hasNewerMsg = true
				}

				hasNewerGH := false
				if sourceType == ThreadSourceGitHub || in.GitHub != nil {
					if hasNewerMention {
						hasNewerGH = true
					}
					if in.GitHub != nil {
						inSHA := strings.TrimSpace(in.GitHub.HeadSHA)
						inCI := strings.ToLower(strings.TrimSpace(in.GitHub.CIStatus))
						dSHA := strings.TrimSpace(d.GHHeadSHA)
						dCI := strings.ToLower(strings.TrimSpace(d.GHCIStatus))
						dState := strings.ToLower(strings.TrimSpace(d.GHState))
						dReason := strings.ToLower(strings.TrimSpace(d.GHReason))
						if inSHA != "" && !strings.EqualFold(inSHA, dSHA) {
							hasNewerGH = true
						}
						if inCI != "" && inCI != "pending" && !strings.EqualFold(inCI, dCI) {
							hasNewerGH = true
						}
						if (inReason == "mention" || inReason == "team_mention") && dReason != "mention" && dReason != "team_mention" {
							hasNewerGH = true
						}
						if inReason == "review_requested" && dReason != "review_requested" {
							hasNewerGH = true
						}
						if inState == "open" && (dState == "closed" || dState == "merged") {
							hasNewerGH = true
						}
					}
				}

				if !hasNewerMsg && !hasNewerGH {
					nextEventNs := d.DismissedEventNs
					if incomingEventNs > nextEventNs {
						nextEventNs = incomingEventNs
					}
					if in.GitHub != nil && in.GitHub.UpdatedAt != nil && !in.GitHub.UpdatedAt.IsZero() {
						if uNs := in.GitHub.UpdatedAt.UTC().UnixNano(); uNs > nextEventNs {
							nextEventNs = uNs
						}
					}
					nextState := d.GHState
					if inState != "" {
						nextState = inState
					}
					nextReason := d.GHReason
					if inReason != "" {
						nextReason = inReason
					}
					nextMentions := d.MentionsSelf || inMentions
					if nextEventNs != d.DismissedEventNs || nextState != d.GHState || nextReason != d.GHReason || nextMentions != d.MentionsSelf {
						if _, uErr := tx.ExecContext(ctx, `
							UPDATE brain_dismissed_threads
							SET dismissed_event_ns = ?,
							    gh_state = ?,
							    gh_reason = ?,
							    mentions_self = ?
							WHERE profile = ? AND channel_id = ? AND thread_ts = ?
						`, nextEventNs, nextState, nextReason, boolToInt(nextMentions), d.Profile, d.ChannelID, d.ThreadTS); uErr != nil {
							return uErr
						}
					}
					suppressed = true
					return nil
				}

				if _, delErr := tx.ExecContext(ctx, `
					DELETE FROM brain_dismissed_threads
					WHERE profile = ? AND channel_id = ? AND thread_ts = ?
				`, d.Profile, d.ChannelID, d.ThreadTS); delErr != nil {
					return delErr
				}
				resurrectedFrom = d
				wokeByGitHubState = hasNewerGH
			}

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
					id, source, profile, workspace_id, workspace_name, channel_id, channel_name, channel_kind,
					thread_ts, is_actual_thread, capture_reason, mentions_self,
					permalink, github_meta_json, first_seen_at, last_event_at, last_event_unix_ns, hydrated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				threadID,
				sourceType,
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
				ghMetaJSON,
				now,
				now,
				now.UnixNano(),
				hydratedAt,
			); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		// When a GitHub Pull Request thread is created or updated, atomically absorb any prior
		// standalone branch thread ("branch:<head_branch>") in the same repo so branch commits,
		// CI history, and 1:1 linked workspaces carry seamlessly into the PR thread.
		if sourceType == ThreadSourceGitHub && strings.TrimSpace(in.ChannelKind) == ChannelKindGitHubPR && in.GitHub != nil {
			if hb := strings.TrimSpace(in.GitHub.HeadBranch); hb != "" {
				var branchThreadID string
				var branchUnread, branchMentions int
				var branchReason string
				bErr := tx.QueryRowContext(ctx, `
					SELECT id, unread_count, mentions_self, capture_reason
					FROM brain_slack_threads
					WHERE profile = ? AND channel_id = ? AND thread_ts = ? AND id != ?
				`, profile, channelID, "branch:"+hb, threadID).Scan(&branchThreadID, &branchUnread, &branchMentions, &branchReason)
				if bErr == nil && branchThreadID != "" {
					if branchMentions != 0 {
						mergedMentionsSelf = true
					}
					if branchReason == "mention" {
						mergedCaptureReason = "mention"
					}
					mergedUnread += branchUnread
					if _, uErr := tx.ExecContext(ctx, `
						UPDATE OR IGNORE brain_slack_messages SET thread_id = ? WHERE thread_id = ?
					`, threadID, branchThreadID); uErr != nil {
						return uErr
					}
					if _, dMsgErr := tx.ExecContext(ctx, `DELETE FROM brain_slack_messages WHERE thread_id = ?`, branchThreadID); dMsgErr != nil {
						return dMsgErr
					}
					if _, uActErr := tx.ExecContext(ctx, `UPDATE brain_action_items SET thread_id = ? WHERE thread_id = ?`, threadID, branchThreadID); uActErr != nil {
						return uActErr
					}
					if _, uRunErr := tx.ExecContext(ctx, `UPDATE brain_flow_runs SET thread_id = ? WHERE thread_id = ?`, threadID, branchThreadID); uRunErr != nil {
						return uRunErr
					}
					if _, uWsErr := tx.ExecContext(ctx, `UPDATE OR IGNORE brain_thread_workspaces SET thread_id = ? WHERE thread_id = ?`, threadID, branchThreadID); uWsErr != nil {
						return uWsErr
					}
					if _, dWsErr := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id = ?`, branchThreadID); dWsErr != nil {
						return dWsErr
					}
					if _, dThrErr := tx.ExecContext(ctx, `DELETE FROM brain_slack_threads WHERE id = ?`, branchThreadID); dThrErr != nil {
						return dThrErr
					}
					removedThreadIDs = append(removedThreadIDs, branchThreadID)
				} else if bErr != nil && !errors.Is(bErr, sql.ErrNoRows) {
					return bErr
				}
			}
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
				isSyntheticCI := source == "gh_ci_success" || source == "gh_ci_failure"
				if !m.IsSelf {
					if resurrectedFrom == nil {
						addedCount++
					} else if isSyntheticCI {
						if wokeByGitHubState {
							addedCount++
						}
					} else if resurrectedFrom.DismissedLastTS == "" || CompareSlackTS(mts, resurrectedFrom.DismissedLastTS) > 0 {
						addedCount++
					}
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
				if m.ThreadTS != "" && m.ThreadTS != m.MessageTS && m.ThreadTS == actualThreadTS {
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
		if len(allMsgs) == 0 && strings.TrimSpace(in.LastMessageTS) != "" {
			lastTS = strings.TrimSpace(in.LastMessageTS)
			lastEventAt = SlackTSToTime(lastTS, now)
		}

		isHydratedWake := strings.EqualFold(strings.TrimSpace(in.Stage), "hydrated")
		if resurrectedFrom != nil && wokeByGitHubState && addedCount == 0 && (in.IncrementUnread || isHydratedWake) {
			addedCount = 1
		}

		unreadDelta := mergedUnread
		if (in.IncrementUnread || (resurrectedFrom != nil && wokeByGitHubState && isHydratedWake)) && addedCount > 0 {
			unreadDelta += addedCount
		}
		unreadCap := len(allMsgs)
		if unreadCap < 1 && resurrectedFrom != nil && wokeByGitHubState && unreadDelta > 0 {
			unreadCap = 1
		}

		var hydratedParam any
		if in.MarkHydrated {
			hydratedParam = now
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE brain_slack_threads
			SET source = CASE WHEN ? != '' THEN ? ELSE source END,
			    workspace_id = CASE WHEN ? != '' THEN ? ELSE workspace_id END,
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
			    unread_count = MIN(?, unread_count + ?),
			    permalink = CASE WHEN ? != '' THEN ? ELSE permalink END,
			    github_meta_json = CASE WHEN ? != '{}' THEN ? ELSE github_meta_json END,
			    last_event_at = ?,
			    last_event_unix_ns = ?,
			    hydrated_at = COALESCE(?, hydrated_at)
			WHERE id = ?
		`,
			sourceType, sourceType,
			strings.TrimSpace(in.WorkspaceID), strings.TrimSpace(in.WorkspaceID),
			strings.TrimSpace(in.WorkspaceName), strings.TrimSpace(in.WorkspaceName),
			strings.TrimSpace(in.ChannelName), strings.TrimSpace(in.ChannelName), strings.TrimSpace(in.ChannelName),
			strings.TrimSpace(in.ChannelKind), strings.TrimSpace(in.ChannelKind),
			boolToInt(isActual),
			mergedCaptureReason, mergedCaptureReason,
			boolToInt(mergedMentionsSelf),
			string(partJSON),
			lastAuthorID,
			lastAuthorName,
			firstTS,
			lastTS,
			previewText, previewText,
			len(allMsgs),
			unreadCap, unreadDelta,
			strings.TrimSpace(in.Permalink), strings.TrimSpace(in.Permalink),
			ghMetaJSON, ghMetaJSON,
			lastEventAt,
			lastEventAt.UnixNano(),
			hydratedParam,
			threadID,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	if suppressed {
		return &UpsertThreadResult{
			Thread:     nil,
			Suppressed: true,
		}, nil
	}

	th, msgs, err := s.GetThreadDetail(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return &UpsertThreadResult{
		Thread:           th,
		Messages:         msgs,
		RemovedThreadIDs: removedThreadIDs,
		AddedCount:       addedCount,
	}, nil
}

func findOpenPRThreadForBranchTx(
	ctx context.Context,
	tx *sql.Tx,
	profile string,
	channelID string,
	headBranch string,
) (id string, threadTS string, ghMetaJSON string, err error) {
	rows, qErr := tx.QueryContext(ctx, `
		SELECT id, thread_ts, github_meta_json
		FROM brain_slack_threads
		WHERE profile = ? AND channel_id = ? AND channel_kind = ?
		ORDER BY last_event_unix_ns DESC
	`, profile, channelID, ChannelKindGitHubPR)
	if qErr != nil {
		return "", "", "", qErr
	}
	defer rows.Close()

	for rows.Next() {
		var rID, rTS, rMeta string
		if sErr := rows.Scan(&rID, &rTS, &rMeta); sErr != nil {
			return "", "", "", sErr
		}
		var meta GitHubThreadMeta
		if json.Unmarshal([]byte(rMeta), &meta) == nil {
			if strings.EqualFold(strings.TrimSpace(meta.HeadBranch), headBranch) &&
				!strings.EqualFold(strings.TrimSpace(meta.State), "closed") &&
				!strings.EqualFold(strings.TrimSpace(meta.State), "merged") {
				return rID, rTS, rMeta, nil
			}
		}
	}
	return "", "", "", rows.Err()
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

type dmThreadCandidate struct {
	id            string
	threadTS      string
	firstTS       string
	lastTS        string
	unreadCount   int
	mentionsSelf  bool
	captureReason string
}

func findMatchingUnthreadedDMThreadsTx(
	ctx context.Context,
	tx *sql.Tx,
	profile string,
	channelID string,
	threadTS string,
	msgs []ThreadMessage,
	window time.Duration,
) ([]dmThreadCandidate, error) {
	minTS := threadTS
	maxTS := threadTS
	msgSet := make(map[string]struct{}, len(msgs))
	for _, m := range msgs {
		ts := strings.TrimSpace(m.MessageTS)
		if ts == "" {
			continue
		}
		msgSet[ts] = struct{}{}
		if minTS == "" || CompareSlackTS(ts, minTS) < 0 {
			minTS = ts
		}
		if maxTS == "" || CompareSlackTS(ts, maxTS) > 0 {
			maxTS = ts
		}
	}

	// Find any unthreaded DM thread IDs in this channel that already store one of msgs' timestamps.
	msgMatchedIDs := make(map[string]struct{})
	if len(msgSet) > 0 {
		mRows, err := tx.QueryContext(ctx, `
			SELECT m.thread_id, m.message_ts
			FROM brain_slack_messages m
			JOIN brain_slack_threads t ON t.id = m.thread_id
			WHERE t.profile = ? AND t.channel_id = ? AND t.is_actual_thread = 0
		`, profile, channelID)
		if err != nil {
			return nil, err
		}
		for mRows.Next() {
			var tid, mts string
			if err := mRows.Scan(&tid, &mts); err != nil {
				_ = mRows.Close()
				return nil, err
			}
			if _, ok := msgSet[strings.TrimSpace(mts)]; ok {
				msgMatchedIDs[tid] = struct{}{}
			}
		}
		_ = mRows.Close()
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, thread_ts, first_message_ts, last_message_ts, unread_count, mentions_self, capture_reason
		FROM brain_slack_threads
		WHERE profile = ? AND channel_id = ? AND is_actual_thread = 0
		ORDER BY first_seen_at ASC, id ASC
	`, profile, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now().UTC()
	batchStart := SlackTSToTime(minTS, now)
	batchEnd := SlackTSToTime(maxTS, batchStart)
	if batchEnd.Before(batchStart) {
		batchStart, batchEnd = batchEnd, batchStart
	}

	var matched []dmThreadCandidate
	for rows.Next() {
		var c dmThreadCandidate
		var mentionsInt int
		if err := rows.Scan(&c.id, &c.threadTS, &c.firstTS, &c.lastTS, &c.unreadCount, &mentionsInt, &c.captureReason); err != nil {
			return nil, err
		}
		c.mentionsSelf = mentionsInt != 0

		if c.threadTS == threadTS {
			matched = append(matched, c)
			continue
		}
		if _, byMsg := msgMatchedIDs[c.id]; byMsg {
			matched = append(matched, c)
			continue
		}

		cStartTS := c.firstTS
		if cStartTS == "" {
			cStartTS = c.threadTS
		}
		cEndTS := c.lastTS
		if cEndTS == "" {
			cEndTS = cStartTS
		}
		cStart := SlackTSToTime(cStartTS, time.Time{})
		cEnd := SlackTSToTime(cEndTS, cStart)
		if cStart.IsZero() {
			continue
		}
		if cEnd.Before(cStart) {
			cStart, cEnd = cEnd, cStart
		}
		if !batchStart.After(cEnd.Add(window)) && !cStart.After(batchEnd.Add(window)) {
			matched = append(matched, c)
		}
	}
	return matched, rows.Err()
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// FormatThreadCursor encodes a stable keyset cursor for (last_event_unix_ns, id).
func FormatThreadCursor(lastEventUnixNs int64, id string) string {
	if lastEventUnixNs <= 0 || strings.TrimSpace(id) == "" {
		return ""
	}
	return strconv.FormatInt(lastEventUnixNs, 10) + ":" + strings.TrimSpace(id)
}

// ParseThreadCursor parses a "<last_event_unix_ns>:<id>" keyset cursor.
func ParseThreadCursor(raw string) (int64, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, "", false
	}
	nsPart, idPart, ok := strings.Cut(raw, ":")
	if !ok || strings.TrimSpace(idPart) == "" {
		return 0, "", false
	}
	ns, err := strconv.ParseInt(strings.TrimSpace(nsPart), 10, 64)
	if err != nil || ns <= 0 {
		return 0, "", false
	}
	return ns, strings.TrimSpace(idPart), true
}

func (s *Store) ListThreads(ctx context.Context, f ThreadFilter) ([]IncomingThread, error) {
	res, err := s.ListThreadsCursor(ctx, f)
	if err != nil {
		return nil, err
	}
	return res.Threads, nil
}

// ListThreadsPage returns one filtered page of threads ordered newest-first and reports
// whether additional older rows match the filter.
func (s *Store) ListThreadsPage(ctx context.Context, f ThreadFilter) ([]IncomingThread, bool, error) {
	res, err := s.ListThreadsCursor(ctx, f)
	if err != nil {
		return nil, false, err
	}
	return res.Threads, res.HasMore, nil
}

// ListThreadsCursor returns one filtered page of threads ordered by
// (last_event_unix_ns DESC, id DESC), supporting stable keyset cursor pagination
// so newly arriving or direct-linked threads never shift or skip older rows.
func (s *Store) ListThreadsCursor(ctx context.Context, f ThreadFilter) (ThreadPageResult, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	} else if limit > 500 {
		limit = 500
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var clauses []string
	var args []any

	if f.FilterByThreadIDs {
		seenIDs := make(map[string]struct{}, len(f.ActiveThreadIDs))
		cleanIDs := make([]string, 0, len(f.ActiveThreadIDs))
		for _, rawID := range f.ActiveThreadIDs {
			tid := strings.TrimSpace(rawID)
			if tid == "" {
				continue
			}
			if _, dup := seenIDs[tid]; dup {
				continue
			}
			seenIDs[tid] = struct{}{}
			cleanIDs = append(cleanIDs, tid)
		}
		if len(cleanIDs) == 0 {
			return ThreadPageResult{
				Threads:    []IncomingThread{},
				HasMore:    false,
				NextCursor: "",
			}, nil
		}
		ph := make([]string, len(cleanIDs))
		for i, tid := range cleanIDs {
			ph[i] = "?"
			args = append(args, tid)
		}
		clauses = append(clauses, "id IN ("+strings.Join(ph, ",")+")")
	}

	if rawCursor := strings.TrimSpace(f.Cursor); rawCursor != "" {
		cNs, cID, ok := ParseThreadCursor(rawCursor)
		if !ok {
			return ThreadPageResult{}, ErrInvalidCursor
		}
		clauses = append(clauses, "(last_event_unix_ns < ? OR (last_event_unix_ns = ? AND id < ?))")
		args = append(args, cNs, cNs, cID)
		offset = 0
	}

	if src := strings.ToLower(strings.TrimSpace(f.Source)); src != "" && src != "all" {
		clauses = append(clauses, "source = ?")
		args = append(args, src)
	}
	if p := strings.TrimSpace(f.Profile); p != "" && p != "all" {
		clauses = append(clauses, "profile = ?")
		args = append(args, p)
	}
	rawKind := strings.ToLower(strings.TrimSpace(f.Kind))
	switch rawKind {
	case "dm", "dms":
		clauses = append(clauses, "channel_kind IN ('dm', 'mpim')")
	case "channel", "channels":
		clauses = append(clauses, "channel_kind IN ('public_channel', 'private_channel')")
	case "github":
		clauses = append(clauses, "source = 'github'")
	case "slack":
		clauses = append(clauses, "source = 'slack'")
	case "pr", "prs", "github_pr":
		clauses = append(clauses, "channel_kind = 'github_pr'")
	case "issue", "issues", "github_issue":
		clauses = append(clauses, "channel_kind = 'github_issue'")
	case "branch", "branches", "github_branch":
		clauses = append(clauses, "channel_kind = 'github_branch'")
	case "ci", "ci_failed", "ci_failure":
		clauses = append(clauses, `(source = 'github' AND LOWER(github_meta_json) LIKE '%"ci_status":"failure"%')`)
	case "mention", "mentions":
		clauses = append(clauses, "(mentions_self = 1 OR capture_reason = 'mention')")
	}
	if f.OverseeOnly || rawKind == "oversee" {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM brain_action_items ai WHERE ai.thread_id = brain_slack_threads.id AND ai.status IN ('pending_oversee', 'failed'))")
	}
	if f.UnreadOnly || rawKind == "unread" {
		clauses = append(clauses, "unread_count > 0")
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + escapeLikePattern(strings.ToLower(q)) + "%"
		clauses = append(clauses, `(
			LOWER(channel_name) LIKE ? ESCAPE '\' OR
			LOWER(channel_id) LIKE ? ESCAPE '\' OR
			LOWER(workspace_name) LIKE ? ESCAPE '\' OR
			LOWER(preview_text) LIKE ? ESCAPE '\' OR
			LOWER(last_author_name) LIKE ? ESCAPE '\' OR
			LOWER(participant_names_json) LIKE ? ESCAPE '\' OR
			LOWER(github_meta_json) LIKE ? ESCAPE '\' OR
			EXISTS (
				SELECT 1 FROM brain_slack_messages m
				WHERE m.thread_id = brain_slack_threads.id
				  AND LOWER(m.rendered_text) LIKE ? ESCAPE '\'
			)
		)`)
		args = append(args, like, like, like, like, like, like, like, like)
	}

	query := `SELECT ` + threadSelectCols + ` FROM brain_slack_threads`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY last_event_unix_ns DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit+1, offset)

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return ThreadPageResult{}, err
	}
	defer rows.Close()

	out := make([]IncomingThread, 0, limit)
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			return ThreadPageResult{}, err
		}
		out = append(out, *th)
	}
	if err := rows.Err(); err != nil {
		return ThreadPageResult{}, err
	}
	hasMore := false
	nextCursor := ""
	if len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	if hasMore && len(out) > 0 {
		last := out[len(out)-1]
		nextCursor = FormatThreadCursor(last.LastEventUnixNs, last.ID)
	}
	return ThreadPageResult{
		Threads:    out,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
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

func parseThreadScopeFilter(scope string) (col string, val string) {
	s := strings.TrimSpace(scope)
	if s == "" || s == "all" {
		return "", ""
	}
	if strings.HasPrefix(strings.ToLower(s), "source:") {
		src := strings.ToLower(strings.TrimSpace(s[len("source:"):]))
		if src == ThreadSourceSlack || src == ThreadSourceGitHub {
			return "source", src
		}
		return "", ""
	}
	return "profile", s
}

func (s *Store) MarkAllThreadsRead(ctx context.Context, profile string) error {
	col, val := parseThreadScopeFilter(profile)
	return s.base.WithWriteLock(func() error {
		if col != "" && val != "" {
			_, err := s.base.DB().ExecContext(ctx, `UPDATE brain_slack_threads SET unread_count = 0 WHERE `+col+` = ?`, val)
			return err
		}
		_, err := s.base.DB().ExecContext(ctx, `UPDATE brain_slack_threads SET unread_count = 0`)
		return err
	})
}

const dismissedThreadSelectCols = `
	profile, channel_id, thread_ts, source, dismissed_last_ts, dismissed_event_ns,
	gh_head_sha, gh_ci_status, gh_state, gh_reason, mentions_self, dismissed_at
`

// GetDismissedThread returns the persistent dismissal tombstone for (profile, channelID, threadTS),
// or (nil, nil) if the thread has not been dismissed.
func (s *Store) GetDismissedThread(ctx context.Context, profile, channelID, threadTS string) (*DismissedThread, error) {
	profile = strings.TrimSpace(profile)
	channelID = strings.TrimSpace(channelID)
	threadTS = strings.TrimSpace(threadTS)
	if profile == "" || channelID == "" || threadTS == "" {
		return nil, nil
	}
	row := s.base.DB().QueryRowContext(ctx, `
		SELECT `+dismissedThreadSelectCols+`
		FROM brain_dismissed_threads
		WHERE profile = ? AND channel_id = ? AND thread_ts = ?
	`, profile, channelID, threadTS)
	d, err := scanDismissedThread(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func scanDismissedThread(scanner interface{ Scan(dest ...any) error }) (*DismissedThread, error) {
	var d DismissedThread
	var mentionsInt int
	var dismissedAtRaw any
	if err := scanner.Scan(
		&d.Profile,
		&d.ChannelID,
		&d.ThreadTS,
		&d.Source,
		&d.DismissedLastTS,
		&d.DismissedEventNs,
		&d.GHHeadSHA,
		&d.GHCIStatus,
		&d.GHState,
		&d.GHReason,
		&mentionsInt,
		&dismissedAtRaw,
	); err != nil {
		return nil, err
	}
	d.MentionsSelf = mentionsInt != 0
	d.DismissedAt = l1store.ParseSQLiteTime(dismissedAtRaw, time.Now().UTC())
	return &d, nil
}

func isSyntheticGitHubCIMessageSource(src string) bool {
	switch strings.TrimSpace(src) {
	case "gh_ci_success", "gh_ci_failure":
		return true
	default:
		return false
	}
}

func computeIncomingActivityWatermark(in UpsertThreadInput, actualThreadTS string) (maxTS string, maxEventNs int64) {
	for _, m := range in.Messages {
		if in.GitHub != nil && isSyntheticGitHubCIMessageSource(m.Source) {
			continue
		}
		mts := strings.TrimSpace(m.MessageTS)
		if mts != "" && (maxTS == "" || CompareSlackTS(mts, maxTS) > 0) {
			maxTS = mts
		}
		mt := m.MessageTime
		if mt.IsZero() && mts != "" {
			mt = SlackTSToTime(mts, time.Time{})
		}
		if !mt.IsZero() {
			if ns := mt.UTC().UnixNano(); ns > maxEventNs {
				maxEventNs = ns
			}
		}
	}
	if maxTS == "" {
		if lm := strings.TrimSpace(in.LastMessageTS); lm != "" {
			maxTS = lm
		} else if _, _, ok := ParseSlackTS(actualThreadTS); ok {
			maxTS = actualThreadTS
		}
	}
	if maxEventNs <= 0 && maxTS != "" {
		if t := SlackTSToTime(maxTS, time.Time{}); !t.IsZero() {
			maxEventNs = t.UTC().UnixNano()
		}
	}
	return maxTS, maxEventNs
}

func getDismissedThreadForUpsertTx(
	ctx context.Context,
	tx *sql.Tx,
	profile string,
	channelID string,
	actualThreadTS string,
	incomingMaxTS string,
	isUnthreadedDM bool,
	matchDMWindow time.Duration,
) (*DismissedThread, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT `+dismissedThreadSelectCols+`
		FROM brain_dismissed_threads
		WHERE profile = ? AND channel_id = ? AND thread_ts = ?
	`, profile, channelID, actualThreadTS)
	d, err := scanDismissedThread(row)
	if err == nil {
		return d, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if isUnthreadedDM && matchDMWindow > 0 && incomingMaxTS != "" {
		inTime := SlackTSToTime(incomingMaxTS, time.Time{})
		if !inTime.IsZero() {
			rows, qErr := tx.QueryContext(ctx, `
				SELECT `+dismissedThreadSelectCols+`
				FROM brain_dismissed_threads
				WHERE profile = ? AND channel_id = ?
				ORDER BY dismissed_event_ns DESC
			`, profile, channelID)
			if qErr != nil {
				return nil, qErr
			}
			defer rows.Close()

			for rows.Next() {
				cand, sErr := scanDismissedThread(rows)
				if sErr != nil {
					return nil, sErr
				}
				startTS := cand.ThreadTS
				endTS := cand.DismissedLastTS
				if endTS == "" {
					endTS = startTS
				}
				cStart := SlackTSToTime(startTS, time.Time{})
				cEnd := SlackTSToTime(endTS, cStart)
				if cStart.IsZero() {
					continue
				}
				if cEnd.Before(cStart) {
					cStart, cEnd = cEnd, cStart
				}
				if !inTime.Before(cStart.Add(-matchDMWindow)) && !inTime.After(cEnd.Add(matchDMWindow)) {
					return cand, nil
				}
			}
			if rErr := rows.Err(); rErr != nil {
				return nil, rErr
			}
		}
	}
	return nil, nil
}

func upsertDismissedThreadTx(ctx context.Context, tx *sql.Tx, th *IncomingThread, now time.Time) error {
	if th == nil {
		return nil
	}
	src := strings.TrimSpace(th.Source)
	if src == "" {
		src = ThreadSourceSlack
	}
	lastTS := strings.TrimSpace(th.LastMessageTS)
	if src == ThreadSourceGitHub && strings.TrimSpace(th.ID) != "" {
		mRows, mErr := tx.QueryContext(ctx, `
			SELECT message_ts, source FROM brain_slack_messages WHERE thread_id = ?
		`, strings.TrimSpace(th.ID))
		if mErr == nil {
			maxNonCITS := ""
			for mRows.Next() {
				var mts, msrc string
				if mRows.Scan(&mts, &msrc) == nil && !isSyntheticGitHubCIMessageSource(msrc) {
					mts = strings.TrimSpace(mts)
					if mts != "" && (maxNonCITS == "" || CompareSlackTS(mts, maxNonCITS) > 0) {
						maxNonCITS = mts
					}
				}
			}
			_ = mRows.Close()
			if maxNonCITS != "" {
				lastTS = maxNonCITS
			}
		}
	}
	eventNs := th.LastEventUnixNs
	if eventNs <= 0 && !th.LastEventAt.IsZero() {
		eventNs = th.LastEventAt.UnixNano()
	}
	var ghSHA, ghCI, ghState, ghReason string
	mentionsSelf := th.MentionsSelf || strings.EqualFold(strings.TrimSpace(th.CaptureReason), "mention")
	if th.GitHub != nil {
		ghSHA = strings.TrimSpace(th.GitHub.HeadSHA)
		ghCI = strings.ToLower(strings.TrimSpace(th.GitHub.CIStatus))
		ghState = strings.ToLower(strings.TrimSpace(th.GitHub.State))
		ghReason = strings.ToLower(strings.TrimSpace(th.GitHub.Reason))
		if ghReason == "" {
			ghReason = strings.ToLower(strings.TrimSpace(th.CaptureReason))
		}
		if ghReason == "mention" || ghReason == "team_mention" {
			mentionsSelf = true
		}
		if th.GitHub.UpdatedAt != nil && !th.GitHub.UpdatedAt.IsZero() {
			if uNs := th.GitHub.UpdatedAt.UTC().UnixNano(); uNs > eventNs {
				eventNs = uNs
			}
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO brain_dismissed_threads (
			profile, channel_id, thread_ts, source,
			dismissed_last_ts, dismissed_event_ns, gh_head_sha, gh_ci_status,
			gh_state, gh_reason, mentions_self, dismissed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(profile, channel_id, thread_ts) DO UPDATE SET
			source = excluded.source,
			dismissed_last_ts = excluded.dismissed_last_ts,
			dismissed_event_ns = excluded.dismissed_event_ns,
			gh_head_sha = excluded.gh_head_sha,
			gh_ci_status = excluded.gh_ci_status,
			gh_state = excluded.gh_state,
			gh_reason = excluded.gh_reason,
			mentions_self = excluded.mentions_self,
			dismissed_at = excluded.dismissed_at
	`,
		strings.TrimSpace(th.Profile),
		strings.TrimSpace(th.ChannelID),
		strings.TrimSpace(th.ThreadTS),
		src,
		lastTS,
		eventNs,
		ghSHA,
		ghCI,
		ghState,
		ghReason,
		boolToInt(mentionsSelf),
		now,
	)
	return err
}

// DeleteThread deletes a single thread and its linked messages, oversee actions, flow runs,
// and workspace binding (leaving calibration cases intact), while recording a persistent
// tombstone in brain_dismissed_threads so background pollers/syncs do not re-ingest stale state.
func (s *Store) DeleteThread(ctx context.Context, threadID string) (*IncomingThread, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, l1store.ErrNotFound
	}
	var deleted *IncomingThread
	now := time.Now().UTC()
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+threadSelectCols+` FROM brain_slack_threads WHERE id = ?`, threadID)
		th, err := scanThread(row)
		if errors.Is(err, sql.ErrNoRows) {
			return l1store.ErrNotFound
		}
		if err != nil {
			return err
		}

		if err := upsertDismissedThreadTx(ctx, tx, th, now); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_action_items WHERE thread_id = ?`, threadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id = ?`, threadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_flow_runs WHERE thread_id = ?`, threadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_slack_threads WHERE id = ?`, threadID); err != nil {
			return err
		}
		deleted = th
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

func (s *Store) ClearThreads(ctx context.Context, profile string) error {
	col, val := parseThreadScopeFilter(profile)
	now := time.Now().UTC()
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			qErr error
		)
		if col != "" && val != "" {
			rows, qErr = tx.QueryContext(ctx, `SELECT `+threadSelectCols+` FROM brain_slack_threads WHERE `+col+` = ?`, val)
		} else {
			rows, qErr = tx.QueryContext(ctx, `SELECT `+threadSelectCols+` FROM brain_slack_threads`)
		}
		if qErr != nil {
			return qErr
		}
		var toDismiss []*IncomingThread
		for rows.Next() {
			th, sErr := scanThread(rows)
			if sErr != nil {
				_ = rows.Close()
				return sErr
			}
			toDismiss = append(toDismiss, th)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		for _, th := range toDismiss {
			if err := upsertDismissedThreadTx(ctx, tx, th, now); err != nil {
				return err
			}
		}

		if col != "" && val != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_action_items WHERE thread_id IN (SELECT id FROM brain_slack_threads WHERE `+col+` = ?)`, val); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id IN (SELECT id FROM brain_slack_threads WHERE `+col+` = ?)`, val); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_flow_runs WHERE thread_id IN (SELECT id FROM brain_slack_threads WHERE `+col+` = ?)`, val); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_slack_threads WHERE `+col+` = ?`, val); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_action_items WHERE thread_id != '' AND NOT EXISTS (SELECT 1 FROM brain_slack_threads t WHERE t.id = brain_action_items.thread_id)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id != '' AND NOT EXISTS (SELECT 1 FROM brain_slack_threads t WHERE t.id = brain_thread_workspaces.thread_id)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_flow_runs WHERE thread_id != '' AND NOT EXISTS (SELECT 1 FROM brain_slack_threads t WHERE t.id = brain_flow_runs.thread_id)`); err != nil {
				return err
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_action_items WHERE thread_id != ''`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_thread_workspaces WHERE thread_id != ''`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM brain_flow_runs WHERE thread_id != ''`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM brain_slack_threads`)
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
