package slack

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// ManagerOptions configures the multi-workspace Slack Realtime Manager.
type ManagerOptions struct {
	Store          *brainstore.Store
	Client         *Client
	DialWS         WSDialFunc
	OnStatusChange func()
	OnThreadUpsert func(thread *brainstore.IncomingThread, messages []brainstore.ThreadMessage, removedThreadIDs []string, stage string)
}

// Manager supervises concurrent Slack WebSocket listeners across all enabled
// workspaces and coordinates thread hydration & manual recent-activity syncs.
type Manager struct {
	store          *brainstore.Store
	client         *Client
	dialWS         WSDialFunc
	onStatusChange func()
	onThreadUpsert func(thread *brainstore.IncomingThread, messages []brainstore.ThreadMessage, removedThreadIDs []string, stage string)

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.RWMutex
	workers map[string]*workspaceWorker
	closed  bool
}

// NewManager constructs a multi-workspace Slack Manager tied to parentCtx.
func NewManager(parentCtx context.Context, opts ManagerOptions) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("slack manager: store is required")
	}
	cli := opts.Client
	if cli == nil {
		cli = NewClient()
	}
	dialFn := opts.DialWS
	if dialFn == nil {
		dialFn = defaultWSDial
	}
	ctx, cancel := context.WithCancel(parentCtx)
	return &Manager{
		store:          opts.Store,
		client:         cli,
		dialWS:         dialFn,
		onStatusChange: opts.OnStatusChange,
		onThreadUpsert: opts.OnThreadUpsert,
		ctx:            ctx,
		cancel:         cancel,
		workers:        make(map[string]*workspaceWorker),
	}, nil
}

// Client returns the underlying slackcli Client.
func (m *Manager) Client() *Client {
	return m.client
}

// Close stops all active workspace WebSocket listeners cleanly.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.cancel()
	toStop := make([]*workspaceWorker, 0, len(m.workers))
	for k, w := range m.workers {
		toStop = append(toStop, w)
		delete(m.workers, k)
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
}

// Reconcile starts, updates, or stops per-workspace WebSocket listeners to match
// the current `brain_slack_workspaces` configuration in SQLite.
func (m *Manager) Reconcile(ctx context.Context) error {
	configs, err := m.store.ListWorkspaceConfigs(ctx)
	if err != nil {
		return err
	}

	desired := make(map[string]brainstore.WorkspaceConfig)
	for _, cfg := range configs {
		if cfg.Enabled && cfg.RealtimeEnabled {
			desired[cfg.Profile] = cfg
		}
	}

	var toStop []*workspaceWorker
	var toStart []*workspaceWorker

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}

	for prof, worker := range m.workers {
		cfg, keep := desired[prof]
		if !keep {
			toStop = append(toStop, worker)
			delete(m.workers, prof)
		} else {
			worker.updateConfig(cfg)
		}
	}

	for prof, cfg := range desired {
		if _, exists := m.workers[prof]; !exists {
			w := newWorkspaceWorker(m.ctx, m, cfg)
			m.workers[prof] = w
			toStart = append(toStart, w)
		}
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
	for _, w := range toStart {
		w.start()
	}
	if len(toStop) > 0 || len(toStart) > 0 {
		m.notifyStatusChange()
	}
	return nil
}

// ForceReconnect restarts the WebSocket worker for profile (e.g. after re-authenticating).
func (m *Manager) ForceReconnect(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	m.client.ResetRefreshFailures(profile)
	m.mu.Lock()
	existing := m.workers[profile]
	if existing != nil {
		delete(m.workers, profile)
	}
	m.mu.Unlock()

	if existing != nil {
		existing.stop()
	}
	return m.Reconcile(ctx)
}

// RecoverUnhealthyWorkers restarts any active workspace worker currently stuck in
// auth_expired or error state after credentials are updated via interactive login,
// parse-curl, or browser token import.
func (m *Manager) RecoverUnhealthyWorkers(ctx context.Context) error {
	m.client.ResetRefreshFailures("")

	var toStop []*workspaceWorker
	m.mu.Lock()
	for prof, w := range m.workers {
		st := w.snapshotStatus().State
		if st == WSStateAuthExpired || st == WSStateError {
			toStop = append(toStop, w)
			delete(m.workers, prof)
		}
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
	return m.Reconcile(ctx)
}

// RuntimeStatus returns the live WebSocket telemetry for profile.
func (m *Manager) RuntimeStatus(profile string) WorkspaceRuntimeStatus {
	m.mu.RLock()
	w := m.workers[strings.TrimSpace(profile)]
	m.mu.RUnlock()
	if w == nil {
		return WorkspaceRuntimeStatus{State: WSStateDisabled}
	}
	return w.snapshotStatus()
}

func (m *Manager) notifyStatusChange() {
	if m.onStatusChange != nil {
		m.onStatusChange()
	}
}

func (m *Manager) notifyThreadUpsert(th *brainstore.IncomingThread, msgs []brainstore.ThreadMessage, removedIDs []string, stage string) {
	if m.onThreadUpsert != nil && th != nil {
		m.onThreadUpsert(th, msgs, removedIDs, stage)
	}
}

func (m *Manager) resolveUserName(ctx context.Context, profile, userID string) string {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return ""
	}
	if u, err := m.store.GetUser(ctx, profile, uid); err == nil && u != nil {
		return u.BestLabel()
	}
	return uid
}

func (m *Manager) profileSelfUserID(profile string) string {
	m.mu.RLock()
	w := m.workers[profile]
	m.mu.RUnlock()
	if w != nil {
		if st := w.snapshotStatus(); st.SelfUserID != "" {
			return st.SelfUserID
		}
	}
	if creds, err := m.client.LoadBrowserCreds(profile); err == nil && creds.UserID != "" {
		return creds.UserID
	}
	return ""
}

// HydrateThread fetches the full conversation context of an existing thread via
// `slackcli conversations read --workspace <profile>` and merges all messages & users.
func (m *Manager) HydrateThread(ctx context.Context, threadID string) (*brainstore.IncomingThread, []brainstore.ThreadMessage, error) {
	res, err := m.HydrateThreadEx(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}
	if res == nil || res.Thread == nil {
		return nil, nil, l1store.ErrNotFound
	}
	return res.Thread, res.Messages, nil
}

// HydrateThreadEx hydrates threadID and also reports any secondary DM fragment thread IDs
// removed if hydration merged split DM fragments.
func (m *Manager) HydrateThreadEx(ctx context.Context, threadID string) (*brainstore.UpsertThreadResult, error) {
	th, existingMsgs, err := m.store.GetThreadDetail(ctx, threadID)
	if err != nil {
		return nil, err
	}

	isUnthreadedDM := !th.IsActualThread && (th.ChannelKind == brainstore.ChannelKindDM || th.ChannelKind == brainstore.ChannelKindMPIM)
	anchorFirst := firstNonEmpty(th.FirstMessageTS, th.ThreadTS)
	anchorLast := firstNonEmpty(th.LastMessageTS, anchorFirst)

	var readRes *ReadResult
	if !isUnthreadedDM {
		readRes, err = m.client.ReadThread(ctx, th.Profile, th.ChannelID, th.ThreadTS, 50)
	} else {
		// Unthreaded DM conversation: bound the read tightly around [FirstMessageTS - 30m, LastMessageTS + 30m]
		// and exclude threaded replies so refreshing an older DM never absorbs separate conversations or threads.
		windowSec := int64(dmGroupingWindow.Seconds())
		oldest := ""
		if fSec, _, ok := brainstore.ParseSlackTS(anchorFirst); ok && fSec > windowSec {
			oldest = strconv.FormatInt(fSec-windowSec, 10)
		}
		latest := ""
		if lSec, _, ok := brainstore.ParseSlackTS(anchorLast); ok && lSec > 0 {
			latest = strconv.FormatInt(lSec+windowSec+1, 10)
		}
		readRes, err = m.client.ReadChannel(ctx, th.Profile, th.ChannelID, 60, oldest, latest, true)
	}
	if err != nil {
		return nil, err
	}

	selfUID := m.profileSelfUserID(th.Profile)
	userLookup := m.cacheReadUsers(ctx, th.Profile, readRes.Users)

	rawMessages := readRes.Messages
	if isUnthreadedDM {
		otherTS, _ := m.store.OtherThreadMessageTimestamps(ctx, th.Profile, th.ChannelID, th.ID)
		candidates := make([]RawMessage, 0, len(rawMessages))
		for _, rm := range rawMessages {
			if !hasRawMessageContent(rm) {
				continue
			}
			// Exclude threaded replies from unthreaded DM conversation blocks.
			if rm.ThreadTS != "" && rm.ThreadTS != rm.TS {
				continue
			}
			if otherTS != nil {
				if _, ownedElsewhere := otherTS[strings.TrimSpace(rm.TS)]; ownedElsewhere {
					continue
				}
			}
			candidates = append(candidates, rm)
		}
		sort.Slice(candidates, func(i, j int) bool {
			return brainstore.CompareSlackTS(candidates[i].TS, candidates[j].TS) < 0
		})
		rawMessages = filterContiguousDMCluster(candidates, anchorFirst, anchorLast, dmGroupingWindow)
	}

	converted := make([]brainstore.ThreadMessage, 0, len(rawMessages))
	mentionsSelf := th.MentionsSelf
	isActual := th.IsActualThread
	for _, rm := range rawMessages {
		if !hasRawMessageContent(rm) {
			continue
		}
		if !isUnthreadedDM {
			if rm.ThreadTS != "" && rm.ThreadTS != rm.TS {
				isActual = true
			}
			if rm.ReplyCount > 0 {
				isActual = true
			}
		}
		isSelf := selfUID != "" && rm.User != "" && rm.User == selfUID
		if !isSelf && MentionsUser(rm.Text, selfUID) {
			mentionsSelf = true
		}
		converted = append(converted, m.rawToThreadMessage(th.Profile, th.ChannelID, rm, selfUID, "hydrated", userLookup))
	}

	var matchWindow time.Duration
	if isUnthreadedDM {
		matchWindow = dmGroupingWindow
	}

	if len(converted) == 0 {
		// Still mark hydrated so UI knows hydration settled cleanly.
		uRes, uErr := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
			Profile:        th.Profile,
			WorkspaceID:    th.WorkspaceID,
			WorkspaceName:  th.WorkspaceName,
			ChannelID:      th.ChannelID,
			ChannelName:    th.ChannelName,
			ChannelKind:    th.ChannelKind,
			ThreadTS:       th.ThreadTS,
			IsActualThread: isActual,
			CaptureReason:  th.CaptureReason,
			MentionsSelf:   mentionsSelf,
			Permalink:      th.Permalink,
			MarkHydrated:   true,
			MatchDMWindow:  matchWindow,
			Messages:       existingMsgs,
		})
		if uErr != nil {
			return nil, uErr
		}
		if uRes == nil || uRes.Thread == nil {
			return uRes, nil
		}
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
		return uRes, nil
	}

	uRes, err := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         th.Profile,
		WorkspaceID:     th.WorkspaceID,
		WorkspaceName:   th.WorkspaceName,
		ChannelID:       th.ChannelID,
		ChannelName:     th.ChannelName,
		ChannelKind:     th.ChannelKind,
		ThreadTS:        th.ThreadTS,
		IsActualThread:  isActual,
		CaptureReason:   th.CaptureReason,
		MentionsSelf:    mentionsSelf,
		Permalink:       th.Permalink,
		MarkHydrated:    true,
		IncrementUnread: false,
		MatchDMWindow:   matchWindow,
		Messages:        converted,
	})
	if err != nil {
		return nil, err
	}
	if uRes == nil || uRes.Thread == nil {
		return uRes, nil
	}
	m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
	return uRes, nil
}

// SyncRecent fetches recent threads from followed channels (or one explicit channelID)
// via slackcli so operators can immediately inspect real incoming threads after setup.
func (m *Manager) SyncRecent(ctx context.Context, profile, channelID string, limitPerChannel int) (int, error) {
	if limitPerChannel <= 0 {
		limitPerChannel = 12
	} else if limitPerChannel > 40 {
		limitPerChannel = 40
	}

	var workspaces []brainstore.WorkspaceConfig
	if p := strings.TrimSpace(profile); p != "" && p != "all" {
		cfg, err := m.store.GetWorkspaceConfig(ctx, p)
		if err != nil {
			cfg = &brainstore.WorkspaceConfig{Profile: p, WorkspaceName: p, Enabled: true}
		}
		workspaces = append(workspaces, *cfg)
	} else {
		all, err := m.store.ListWorkspaceConfigs(ctx)
		if err != nil {
			return 0, err
		}
		for _, c := range all {
			if c.Enabled {
				workspaces = append(workspaces, c)
			}
		}
	}

	touched := 0
	for _, ws := range workspaces {
		var targets []brainstore.Channel
		if cid := strings.TrimSpace(channelID); cid != "" {
			ch, err := m.store.GetChannel(ctx, ws.Profile, cid)
			if err != nil || ch == nil {
				kind := brainstore.ChannelKindPublic
				if strings.HasPrefix(cid, "D") {
					kind = brainstore.ChannelKindDM
				}
				targets = append(targets, brainstore.Channel{
					Profile:     ws.Profile,
					ChannelID:   cid,
					WorkspaceID: ws.WorkspaceID,
					Name:        cid,
					DisplayName: cid,
					Kind:        kind,
				})
			} else {
				targets = append(targets, *ch)
			}
		} else {
			chans, err := m.store.ListChannels(ctx, ws.Profile)
			if err != nil {
				continue
			}
			for _, ch := range chans {
				if ch.Followed != nil && *ch.Followed {
					targets = append(targets, ch)
				}
			}
		}

		selfUID := m.profileSelfUserID(ws.Profile)
		for _, ch := range targets {
			n, err := m.syncChannelRecent(ctx, ws, ch, selfUID, limitPerChannel)
			if err != nil {
				if strings.TrimSpace(channelID) != "" {
					return touched, err
				}
				continue
			}
			touched += n
		}
	}
	return touched, nil
}

func filterContiguousDMCluster(sorted []RawMessage, anchorFirstTS, anchorLastTS string, window time.Duration) []RawMessage {
	if len(sorted) == 0 {
		return sorted
	}
	var before, inside, after []RawMessage
	for _, rm := range sorted {
		if anchorFirstTS != "" && brainstore.CompareSlackTS(rm.TS, anchorFirstTS) < 0 {
			before = append(before, rm)
		} else if anchorLastTS != "" && brainstore.CompareSlackTS(rm.TS, anchorLastTS) > 0 {
			after = append(after, rm)
		} else {
			inside = append(inside, rm)
		}
	}

	now := time.Now().UTC()
	curFirst := brainstore.SlackTSToTime(anchorFirstTS, now)
	curLast := brainstore.SlackTSToTime(anchorLastTS, curFirst)
	if len(inside) > 0 {
		if t0 := brainstore.SlackTSToTime(inside[0].TS, curFirst); t0.Before(curFirst) {
			curFirst = t0
		}
		if tN := brainstore.SlackTSToTime(inside[len(inside)-1].TS, curLast); tN.After(curLast) {
			curLast = tN
		}
	}

	keptBeforeStart := len(before)
	for i := len(before) - 1; i >= 0; i-- {
		t := brainstore.SlackTSToTime(before[i].TS, curFirst)
		if curFirst.Sub(t) > window {
			break
		}
		keptBeforeStart = i
		curFirst = t
	}

	keptAfterEnd := 0
	for i := 0; i < len(after); i++ {
		t := brainstore.SlackTSToTime(after[i].TS, curLast)
		if t.Sub(curLast) > window {
			break
		}
		keptAfterEnd = i + 1
		curLast = t
	}

	out := make([]RawMessage, 0, (len(before)-keptBeforeStart)+len(inside)+keptAfterEnd)
	out = append(out, before[keptBeforeStart:]...)
	out = append(out, inside...)
	out = append(out, after[:keptAfterEnd]...)
	return out
}

func (m *Manager) syncChannelRecent(ctx context.Context, ws brainstore.WorkspaceConfig, ch brainstore.Channel, selfUID string, limit int) (int, error) {
	isDM := ch.IsDMLike()
	// Always exclude threaded replies from top-level channel/DM listing so unthreaded DM
	// conversation blocks only group top-level messages (threaded replies in channels are
	// expanded via ReadThread below).
	res, err := m.client.ReadChannel(ctx, ws.Profile, ch.ChannelID, limit, "", "", true)
	if err != nil {
		return 0, err
	}
	userLookup := m.cacheReadUsers(ctx, ws.Profile, res.Users)

	contentMsgs := make([]RawMessage, 0, len(res.Messages))
	for _, rm := range res.Messages {
		if isDM && rm.ThreadTS != "" && rm.ThreadTS != rm.TS {
			continue
		}
		if hasRawMessageContent(rm) {
			contentMsgs = append(contentMsgs, rm)
		}
	}
	if len(contentMsgs) == 0 {
		return 0, nil
	}

	sort.Slice(contentMsgs, func(i, j int) bool {
		return brainstore.CompareSlackTS(contentMsgs[i].TS, contentMsgs[j].TS) < 0
	})

	wsID := firstNonEmpty(ws.WorkspaceID, ch.WorkspaceID)
	wsName := firstNonEmpty(ws.WorkspaceName, ws.Profile)
	chanName := firstNonEmpty(ch.DisplayName, ch.Name, ch.ChannelID)

	if isDM {
		// Group consecutive DM messages within 30m into conversation blocks.
		type dmGroup struct {
			firstTS string
			lastTS  string
			msgs    []RawMessage
		}
		var groups []dmGroup
		for _, rm := range contentMsgs {
			tCur := brainstore.SlackTSToTime(rm.TS, time.Now().UTC())
			if len(groups) > 0 {
				prev := &groups[len(groups)-1]
				tPrev := brainstore.SlackTSToTime(prev.lastTS, tCur)
				if tCur.Sub(tPrev) <= dmGroupingWindow && len(prev.msgs) < 30 {
					prev.msgs = append(prev.msgs, rm)
					prev.lastTS = rm.TS
					continue
				}
			}
			groups = append(groups, dmGroup{
				firstTS: rm.TS,
				lastTS:  rm.TS,
				msgs:    []RawMessage{rm},
			})
		}

		touched := 0
		for _, g := range groups {
			tMsgs := make([]brainstore.ThreadMessage, 0, len(g.msgs))
			mentionsSelf := false
			for _, rm := range g.msgs {
				if selfUID != "" && rm.User != selfUID && MentionsUser(rm.Text, selfUID) {
					mentionsSelf = true
				}
				tMsgs = append(tMsgs, m.rawToThreadMessage(ws.Profile, ch.ChannelID, rm, selfUID, "sync", userLookup))
			}
			uRes, uErr := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
				Profile:        ws.Profile,
				WorkspaceID:    wsID,
				WorkspaceName:  wsName,
				ChannelID:      ch.ChannelID,
				ChannelName:    chanName,
				ChannelKind:    ch.Kind,
				ThreadTS:       g.firstTS,
				IsActualThread: false,
				CaptureReason:  "manual_sync",
				MentionsSelf:   mentionsSelf,
				Permalink:      BuildSlackDeepLink(wsID, ch.ChannelID, g.firstTS, g.lastTS),
				MarkHydrated:   true,
				MatchDMWindow:  dmGroupingWindow,
				Messages:       tMsgs,
			})
			if uErr == nil && uRes != nil && uRes.Thread != nil {
				touched++
				m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "sync")
			}
		}
		return touched, nil
	}

	// Channel messages: expand active threads (`reply_count > 0`) via ReadThread.
	touched := 0
	for _, root := range contentMsgs {
		threadTS := firstNonEmpty(root.ThreadTS, root.TS)
		rawList := []RawMessage{root}
		localLookup := userLookup
		isActual := root.ReplyCount > 0 || (root.ThreadTS != "" && root.ThreadTS != root.TS)

		if root.ReplyCount > 0 {
			if tRes, tErr := m.client.ReadThread(ctx, ws.Profile, ch.ChannelID, threadTS, 40); tErr == nil && len(tRes.Messages) > 0 {
				rawList = tRes.Messages
				localLookup = m.cacheReadUsers(ctx, ws.Profile, tRes.Users)
				isActual = true
			}
		}

		tMsgs := make([]brainstore.ThreadMessage, 0, len(rawList))
		mentionsSelf := false
		for _, rm := range rawList {
			if !hasRawMessageContent(rm) {
				continue
			}
			if selfUID != "" && rm.User != selfUID && MentionsUser(rm.Text, selfUID) {
				mentionsSelf = true
			}
			tMsgs = append(tMsgs, m.rawToThreadMessage(ws.Profile, ch.ChannelID, rm, selfUID, "sync", localLookup))
		}
		if len(tMsgs) == 0 {
			continue
		}

		reason := "followed_channel"
		if mentionsSelf {
			reason = "mention"
		}
		lastTS := tMsgs[len(tMsgs)-1].MessageTS
		uRes, uErr := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
			Profile:        ws.Profile,
			WorkspaceID:    wsID,
			WorkspaceName:  wsName,
			ChannelID:      ch.ChannelID,
			ChannelName:    chanName,
			ChannelKind:    firstNonEmpty(ch.Kind, brainstore.ChannelKindPublic),
			ThreadTS:       threadTS,
			IsActualThread: isActual,
			CaptureReason:  reason,
			MentionsSelf:   mentionsSelf,
			Permalink:      BuildSlackDeepLink(wsID, ch.ChannelID, threadTS, lastTS),
			MarkHydrated:   true,
			Messages:       tMsgs,
		})
		if uErr == nil && uRes != nil && uRes.Thread != nil {
			touched++
			m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "sync")
		}
	}
	return touched, nil
}

func (m *Manager) cacheReadUsers(ctx context.Context, profile string, rawUsers []RawCLIUser) func(string) string {
	localMap := make(map[string]string, len(rawUsers))
	toSave := make([]brainstore.SlackUser, 0, len(rawUsers))
	for _, u := range rawUsers {
		uid := strings.TrimSpace(u.ID)
		if uid == "" {
			continue
		}
		su := brainstore.SlackUser{
			Profile:   profile,
			UserID:    uid,
			Name:      strings.TrimSpace(u.Name),
			RealName:  strings.TrimSpace(u.RealName),
			Email:     strings.TrimSpace(u.Email),
			IsBot:     uid == "USLACKBOT" || strings.EqualFold(strings.TrimSpace(u.Status), "bot"),
			IsDeleted: u.Deleted,
		}
		localMap[uid] = su.BestLabel()
		toSave = append(toSave, su)
	}
	if len(toSave) > 0 {
		_ = m.store.UpsertUsers(ctx, profile, toSave)
	}
	return func(uid string) string {
		if name, ok := localMap[uid]; ok && name != "" {
			return name
		}
		return m.resolveUserName(ctx, profile, uid)
	}
}

func (m *Manager) rawToThreadMessage(
	profile string,
	channelID string,
	rm RawMessage,
	selfUID string,
	source string,
	resolveUser func(string) string,
) brainstore.ThreadMessage {
	authorID := strings.TrimSpace(rm.User)
	if authorID == "" && rm.BotID != "" {
		authorID = "bot:" + strings.TrimSpace(rm.BotID)
	}
	authorName := ""
	if rm.User != "" && resolveUser != nil {
		authorName = resolveUser(rm.User)
	}
	if authorName == "" {
		authorName = firstNonEmpty(authorID, "unknown")
	}
	isSelf := selfUID != "" && rm.User != "" && rm.User == selfUID
	isBot := rm.BotID != "" || rm.SubType == "bot_message" || rm.User == "USLACKBOT"

	rendered := FormatSlackText(rm.Text, resolveUser)
	reactions := make([]brainstore.SlackReaction, 0, len(rm.Reactions))
	for _, r := range rm.Reactions {
		if strings.TrimSpace(r.Name) != "" && r.Count > 0 {
			reactions = append(reactions, brainstore.SlackReaction{
				Name:  strings.TrimSpace(r.Name),
				Count: r.Count,
			})
		}
	}

	return brainstore.ThreadMessage{
		Profile:      profile,
		ChannelID:    channelID,
		MessageTS:    strings.TrimSpace(rm.TS),
		ThreadTS:     strings.TrimSpace(rm.ThreadTS),
		AuthorID:     authorID,
		AuthorName:   authorName,
		IsSelf:       isSelf,
		IsBot:        isBot,
		RawText:      rm.Text,
		RenderedText: rendered,
		Files:        convertRawFiles(rm.Files),
		Attachments:  convertRawAttachments(rm.Attachments, resolveUser),
		Reactions:    reactions,
		Source:       source,
		MessageTime:  brainstore.SlackTSToTime(rm.TS, time.Now().UTC()),
	}
}

func hasRawMessageContent(m RawMessage) bool {
	if strings.TrimSpace(m.Text) != "" {
		return true
	}
	if len(m.Files) > 0 {
		return true
	}
	for _, a := range m.Attachments {
		if firstNonEmpty(a.Text, a.Fallback, a.Pretext, a.Title) != "" {
			return true
		}
	}
	return false
}

func convertRawFiles(files []RawFile) []brainstore.SlackFileMeta {
	if len(files) == 0 {
		return []brainstore.SlackFileMeta{}
	}
	out := make([]brainstore.SlackFileMeta, 0, len(files))
	for _, f := range files {
		preview := firstNonEmpty(f.PlainText, f.Preview)
		if len(preview) > 600 {
			preview = preview[:600] + "…"
		}
		out = append(out, brainstore.SlackFileMeta{
			ID:        strings.TrimSpace(f.ID),
			Name:      firstNonEmpty(f.Name, f.Title, f.ID),
			Title:     strings.TrimSpace(f.Title),
			MimeType:  strings.TrimSpace(f.MimeType),
			FileType:  strings.TrimSpace(f.FileType),
			Size:      f.Size,
			Permalink: strings.TrimSpace(f.Permalink),
			Preview:   preview,
		})
	}
	return out
}

func convertRawAttachments(atts []RawAttachment, resolveUser func(string) string) []brainstore.SlackAttachmentMeta {
	if len(atts) == 0 {
		return []brainstore.SlackAttachmentMeta{}
	}
	out := make([]brainstore.SlackAttachmentMeta, 0, len(atts))
	for _, a := range atts {
		rawTxt := firstNonEmpty(a.Text, a.Fallback, a.Pretext)
		rawTitle := strings.TrimSpace(a.Title)
		if rawTxt == "" && rawTitle == "" {
			continue
		}
		out = append(out, brainstore.SlackAttachmentMeta{
			AuthorName:      firstNonEmpty(a.AuthorName, a.AuthorSub, a.ServiceName),
			Title:           FormatSlackText(rawTitle, resolveUser),
			Text:            FormatSlackText(firstNonEmpty(rawTxt, rawTitle), resolveUser),
			FromURL:         firstNonEmpty(a.FromURL, a.TitleLink, a.OriginalURL),
			ChannelName:     strings.TrimSpace(a.ChannelName),
			IsSharedMessage: a.IsMsgUnfurl || a.IsShare || strings.TrimSpace(a.ChannelName) != "",
		})
	}
	return out
}
