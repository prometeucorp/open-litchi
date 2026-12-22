package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
)

const (
	wsConnectTimeout = 15 * time.Second
	wsPingInterval   = 25 * time.Second
	wsPongTimeout    = 15 * time.Second
	wsReadLimitBytes = 4 * 1024 * 1024
	dmGroupingWindow = 30 * time.Minute
)

var wsBackoffSchedule = []time.Duration{
	2 * time.Second,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

var ignoredMessageSubtypes = map[string]struct{}{
	"message_deleted": {},
	"message_changed": {},
	"channel_join":    {},
	"channel_leave":   {},
	"message_replied": {},
	"channel_topic":   {},
	"channel_purpose": {},
}

// WSState describes the connection lifecycle of a single workspace's WebSocket listener.
type WSState string

const (
	WSStateDisabled     WSState = "disabled"
	WSStateConnecting   WSState = "connecting"
	WSStateConnected    WSState = "connected"
	WSStateReconnecting WSState = "reconnecting"
	WSStateAuthExpired  WSState = "auth_expired"
	WSStateError        WSState = "error"
)

// WorkspaceRuntimeStatus reports live WebSocket telemetry for one workspace profile.
type WorkspaceRuntimeStatus struct {
	State             WSState    `json:"state"`
	EndpointSource    string     `json:"endpoint_source,omitempty"`
	SelfUserID        string     `json:"self_user_id,omitempty"`
	EventsReceived    int64      `json:"events_received"`
	LastEventAt       *time.Time `json:"last_event_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	PendingHydrations int        `json:"pending_hydrations"`
}

// WSDialFunc abstracts WebSocket dialing so unit tests can inject mock Slack RTM servers.
type WSDialFunc func(ctx context.Context, wsURL string, headers http.Header) (*websocket.Conn, *http.Response, error)

func defaultWSDial(ctx context.Context, wsURL string, headers http.Header) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
}

type pendingHydration struct {
	threadID  string
	startedAt time.Time
	timer     *time.Timer
}

type workspaceWorker struct {
	manager *Manager
	profile string

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	cfgMu sync.RWMutex
	cfg   brainstore.WorkspaceConfig

	statusMu       sync.RWMutex
	state          WSState
	endpointSource string
	selfUserID     string
	eventsReceived int64
	lastEventAt    *time.Time
	lastError      string
	preferFallback bool

	hydMu       sync.Mutex
	hydrations  map[string]*pendingHydration
	pingCounter atomic.Int64
}

func newWorkspaceWorker(parentCtx context.Context, mgr *Manager, cfg brainstore.WorkspaceConfig) *workspaceWorker {
	ctx, cancel := context.WithCancel(parentCtx)
	return &workspaceWorker{
		manager:    mgr,
		profile:    cfg.Profile,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		cfg:        cfg,
		state:      WSStateConnecting,
		hydrations: make(map[string]*pendingHydration),
	}
}

func (w *workspaceWorker) start() {
	go func() {
		defer close(w.done)
		w.runLoop()
	}()
}

func (w *workspaceWorker) stop() {
	w.cancel()
	w.clearHydrations()
	<-w.done
}

func (w *workspaceWorker) updateConfig(cfg brainstore.WorkspaceConfig) {
	w.cfgMu.Lock()
	w.cfg = cfg
	w.cfgMu.Unlock()
}

func (w *workspaceWorker) getConfig() brainstore.WorkspaceConfig {
	w.cfgMu.RLock()
	defer w.cfgMu.RUnlock()
	return w.cfg
}

func (w *workspaceWorker) snapshotStatus() WorkspaceRuntimeStatus {
	w.hydMu.Lock()
	pending := len(w.hydrations)
	w.hydMu.Unlock()

	w.statusMu.RLock()
	defer w.statusMu.RUnlock()
	var lastEv *time.Time
	if w.lastEventAt != nil {
		cp := *w.lastEventAt
		lastEv = &cp
	}
	return WorkspaceRuntimeStatus{
		State:             w.state,
		EndpointSource:    w.endpointSource,
		SelfUserID:        w.selfUserID,
		EventsReceived:    w.eventsReceived,
		LastEventAt:       lastEv,
		LastError:         w.lastError,
		PendingHydrations: pending,
	}
}

func (w *workspaceWorker) setState(state WSState, errMsg string) {
	safeErr := RedactSecrets(strings.TrimSpace(errMsg))
	w.statusMu.Lock()
	changed := w.state != state || w.lastError != safeErr
	w.state = state
	w.lastError = safeErr
	w.statusMu.Unlock()
	if changed {
		w.manager.notifyStatusChange()
	}
}

func (w *workspaceWorker) clearHydrations() {
	w.hydMu.Lock()
	for k, h := range w.hydrations {
		if h.timer != nil {
			h.timer.Stop()
		}
		delete(w.hydrations, k)
	}
	w.hydMu.Unlock()
}

func (w *workspaceWorker) scheduleHydration(threadID string) {
	cfg := w.getConfig()
	debounce := time.Duration(cfg.DebounceMs) * time.Millisecond
	if debounce < 250*time.Millisecond {
		debounce = 250 * time.Millisecond
	}
	maxWait := time.Duration(cfg.MaxWaitMs) * time.Millisecond
	if maxWait < debounce {
		maxWait = debounce
	}

	now := time.Now()
	w.hydMu.Lock()
	existing, ok := w.hydrations[threadID]
	if !ok {
		ph := &pendingHydration{
			threadID:  threadID,
			startedAt: now,
		}
		ph.timer = time.AfterFunc(debounce, func() {
			w.flushHydration(threadID)
		})
		w.hydrations[threadID] = ph
		w.hydMu.Unlock()
		w.manager.notifyStatusChange()
		return
	}

	if existing.timer != nil {
		existing.timer.Stop()
	}
	remaining := maxWait - now.Sub(existing.startedAt)
	if remaining <= 0 {
		delete(w.hydrations, threadID)
		w.hydMu.Unlock()
		w.manager.notifyStatusChange()
		go w.executeHydration(threadID)
		return
	}
	delay := debounce
	if remaining < delay {
		delay = remaining
	}
	existing.timer = time.AfterFunc(delay, func() {
		w.flushHydration(threadID)
	})
	w.hydMu.Unlock()
}

func (w *workspaceWorker) flushHydration(threadID string) {
	w.hydMu.Lock()
	ph, ok := w.hydrations[threadID]
	if ok {
		if ph.timer != nil {
			ph.timer.Stop()
		}
		delete(w.hydrations, threadID)
	}
	w.hydMu.Unlock()
	if !ok || w.ctx.Err() != nil {
		return
	}
	w.manager.notifyStatusChange()
	w.executeHydration(threadID)
}

func (w *workspaceWorker) executeHydration(threadID string) {
	if w.ctx.Err() != nil {
		return
	}
	hCtx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	defer cancel()
	if _, _, err := w.manager.HydrateThread(hCtx, threadID); err != nil && w.ctx.Err() == nil {
		log.Printf("[brain-slack] thread hydration skipped for %s (%s): %s", threadID, w.profile, RedactSecrets(err.Error()))
	}
}

func (w *workspaceWorker) runLoop() {
	backoffIdx := 0
	hasConnectedOnce := false

	for {
		if w.ctx.Err() != nil {
			w.setState(WSStateDisabled, "")
			return
		}

		if hasConnectedOnce {
			w.setState(WSStateReconnecting, w.snapshotStatus().LastError)
		} else {
			w.setState(WSStateConnecting, "")
		}

		connected, retryDelay, err := w.connectAndServeOnce()
		if w.ctx.Err() != nil {
			w.setState(WSStateDisabled, "")
			return
		}
		if connected {
			hasConnectedOnce = true
			backoffIdx = 0
		}

		errText := ""
		if err != nil {
			errText = RedactSecrets(err.Error())
		}

		if errors.Is(err, ErrAuthExpired) {
			w.setState(WSStateReconnecting, "Refreshing Slack browser session…")
			// A nil refresh error falls through to the backoff below: tokens may be accepted by
			// auth.test yet still rejected by the WS handshake, and backoffIdx only resets after
			// a real connection, so that case cannot hot-loop.
			rErr := w.manager.client.RefreshSessionHeadlessForProfile(w.ctx, w.profile)
			if rErr != nil && errors.Is(rErr, ErrAuthExpired) {
				expiredFP := ""
				if curCreds, cErr := w.manager.client.LoadBrowserCreds(w.profile); cErr == nil {
					expiredFP = curCreds.Fingerprint()
				}
				w.setState(WSStateAuthExpired, "Browser session expired — click Re-authenticate to sign in again.")
				if !w.waitForCredentialChange(expiredFP) {
					w.setState(WSStateDisabled, "")
					return
				}
				w.manager.client.ResetRefreshFailures(w.profile)
				backoffIdx = 0
				continue
			}
			if rErr != nil {
				// Transient failure while verifying (network, rate limit): retry with backoff
				// instead of parking the worker until the user re-authenticates.
				w.setState(WSStateReconnecting, RedactSecrets(rErr.Error()))
			}
		} else if errors.Is(err, ErrBrowserAuthRequired) || errors.Is(err, ErrProfileNotFound) {
			w.setState(WSStateError, errText)
		} else {
			w.setState(WSStateReconnecting, errText)
		}

		delay := wsBackoffSchedule[backoffIdx]
		if backoffIdx+1 < len(wsBackoffSchedule) {
			backoffIdx++
		}
		if retryDelay > delay {
			delay = retryDelay
		}

		select {
		case <-time.After(delay):
		case <-w.ctx.Done():
			w.setState(WSStateDisabled, "")
			return
		}
	}
}

// waitForCredentialChange pauses background WS dialing while a workspace's browser
// session is expired, polling local disk every 4s (zero network or Chrome spawns)
// until workspaces.json receives updated credentials or the worker stops.
func (w *workspaceWorker) waitForCredentialChange(expiredFP string) bool {
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return false
		case <-ticker.C:
			creds, err := w.manager.client.LoadBrowserCreds(w.profile)
			if err == nil {
				fp := creds.Fingerprint()
				if fp != "" && fp != expiredFP {
					return true
				}
			}
		}
	}
}

func (w *workspaceWorker) resolveWSEndpoint(ctx context.Context, creds *BrowserWorkspaceCreds) (wsURL, source, selfUserID string, err error) {
	selfUserID = creds.UserID

	// 1. Primary: POST <workspace_url>/api/rtm.connect
	rtmBody, rtmStatus, rtmErr := w.manager.client.BrowserAPIPost(ctx, creds, "rtm.connect", nil)
	if rtmErr != nil {
		var rl *RateLimitError
		if errors.As(rtmErr, &rl) {
			return "", "", "", rl
		}
	} else {
		if rtmStatus == http.StatusUnauthorized || rtmStatus == http.StatusForbidden {
			return "", "", "", fmt.Errorf("%w: rtm.connect HTTP %d", ErrAuthExpired, rtmStatus)
		}
		var rtmResp struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
			URL   string `json:"url"`
			Self  struct {
				ID string `json:"id"`
			} `json:"self"`
		}
		if json.Unmarshal(rtmBody, &rtmResp) == nil {
			if rtmResp.Self.ID != "" {
				selfUserID = rtmResp.Self.ID
			}
			if isAuthErrorCode(rtmResp.Error) {
				return "", "", "", fmt.Errorf("%w: rtm.connect %s", ErrAuthExpired, rtmResp.Error)
			}
			if rtmResp.OK && strings.TrimSpace(rtmResp.URL) != "" {
				return strings.TrimSpace(rtmResp.URL), "rtm.connect", selfUserID, nil
			}
		}
	}

	// 2. Fallback: POST <workspace_url>/api/client.getWebSocketURL
	fbBody, fbStatus, fbErr := w.manager.client.BrowserAPIPost(ctx, creds, "client.getWebSocketURL", nil)
	if fbErr != nil {
		return "", "", "", fbErr
	}
	if fbStatus == http.StatusUnauthorized || fbStatus == http.StatusForbidden {
		return "", "", "", fmt.Errorf("%w: client.getWebSocketURL HTTP %d", ErrAuthExpired, fbStatus)
	}
	var fbResp struct {
		OK          bool   `json:"ok"`
		Error       string `json:"error"`
		PrimaryURL  string `json:"primary_websocket_url"`
		FallbackURL string `json:"fallback_websocket_url"`
	}
	if err := json.Unmarshal(fbBody, &fbResp); err != nil {
		return "", "", "", fmt.Errorf("client.getWebSocketURL invalid JSON (HTTP %d)", fbStatus)
	}
	if isAuthErrorCode(fbResp.Error) {
		return "", "", "", fmt.Errorf("%w: client.getWebSocketURL %s", ErrAuthExpired, fbResp.Error)
	}

	w.statusMu.Lock()
	preferFallback := w.preferFallback
	if fbResp.PrimaryURL != "" && fbResp.FallbackURL != "" {
		w.preferFallback = !w.preferFallback
	}
	w.statusMu.Unlock()

	chosen := strings.TrimSpace(fbResp.PrimaryURL)
	if preferFallback && strings.TrimSpace(fbResp.FallbackURL) != "" {
		chosen = strings.TrimSpace(fbResp.FallbackURL)
	} else if chosen == "" {
		chosen = strings.TrimSpace(fbResp.FallbackURL)
	}
	if !fbResp.OK || chosen == "" {
		return "", "", "", fmt.Errorf("client.getWebSocketURL failed: %s", firstNonEmpty(fbResp.Error, "missing_url"))
	}

	sep := "?"
	if strings.Contains(chosen, "?") {
		sep = "&"
	}
	fullURL := fmt.Sprintf("%s%stoken=%s&slack_client=desktop&batch_presence_aware=1", chosen, sep, url.QueryEscape(creds.XoxcToken))
	return fullURL, "client.getWebSocketURL", selfUserID, nil
}

func (w *workspaceWorker) connectAndServeOnce() (connected bool, retryAfter time.Duration, err error) {
	creds, err := w.manager.client.LoadBrowserCreds(w.profile)
	if err != nil {
		return false, 0, err
	}

	epCtx, epCancel := context.WithTimeout(w.ctx, wsConnectTimeout)
	wsURL, source, selfUserID, err := w.resolveWSEndpoint(epCtx, creds)
	epCancel()
	if err != nil {
		var rl *RateLimitError
		if errors.As(err, &rl) {
			return false, rl.RetryAfter, err
		}
		return false, 0, err
	}

	w.statusMu.Lock()
	w.endpointSource = source
	if selfUserID != "" {
		w.selfUserID = selfUserID
	}
	w.statusMu.Unlock()

	headers := make(http.Header)
	headers.Set("Cookie", creds.CookieHeader())
	headers.Set("Origin", slackAppOriginHeader)
	if creds.UserAgent != "" {
		headers.Set("User-Agent", creds.UserAgent)
	}

	log.Printf("[brain-slack] connecting WS for profile=%s workspace=%s via %s (%s)", w.profile, creds.WorkspaceID, source, SanitizeWSURL(wsURL))

	dialCtx, dialCancel := context.WithTimeout(w.ctx, wsConnectTimeout)
	ws, resp, dialErr := w.manager.dialWS(dialCtx, wsURL, headers)
	dialCancel()
	if dialErr != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return false, 0, fmt.Errorf("%w: websocket handshake HTTP %d", ErrAuthExpired, resp.StatusCode)
		}
		if isAuthExpiredMessage(dialErr.Error()) {
			return false, 0, fmt.Errorf("%w: %v", ErrAuthExpired, dialErr)
		}
		return false, 0, dialErr
	}
	defer ws.Close(websocket.StatusNormalClosure, "closing")
	ws.SetReadLimit(wsReadLimitBytes)

	connCtx, connCancel := context.WithCancel(w.ctx)
	defer connCancel()

	var (
		helloCh   = make(chan struct{})
		helloOnce sync.Once
		lastPong  atomic.Int64
	)
	lastPong.Store(time.Now().UnixNano())
	markHello := func() {
		helloOnce.Do(func() {
			connected = true
			w.statusMu.Lock()
			w.preferFallback = false
			w.statusMu.Unlock()
			w.setState(WSStateConnected, "")
			log.Printf("[brain-slack] WS connected for profile=%s (%s)", w.profile, creds.WorkspaceName)
			close(helloCh)
		})
	}

	// Handshake watchdog: must receive `hello` within wsConnectTimeout.
	go func() {
		select {
		case <-helloCh:
		case <-time.After(wsConnectTimeout):
			_ = ws.Close(websocket.StatusPolicyViolation, "hello timeout")
			connCancel()
		case <-connCtx.Done():
		}
	}()

	// JSON keepalive loop (`{"id": N, "type": "ping"}` -> `{"type": "pong"}`).
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				sentAt := time.Now()
				pingID := w.pingCounter.Add(1)
				payload, _ := json.Marshal(map[string]any{
					"id":   pingID,
					"type": "ping",
				})
				pCtx, pCancel := context.WithTimeout(connCtx, 8*time.Second)
				wErr := ws.Write(pCtx, websocket.MessageText, payload)
				pCancel()
				if wErr != nil {
					connCancel()
					return
				}

				select {
				case <-connCtx.Done():
					return
				case <-time.After(wsPongTimeout):
					if lastPong.Load() < sentAt.UnixNano() {
						log.Printf("[brain-slack] pong timeout on profile=%s; reconnecting", w.profile)
						_ = ws.Close(websocket.StatusGoingAway, "pong timeout")
						connCancel()
						return
					}
				}
			}
		}
	}()

	for {
		_, data, rErr := ws.Read(connCtx)
		if rErr != nil {
			if w.ctx.Err() != nil {
				return connected, 0, nil
			}
			return connected, 0, rErr
		}

		var baseFrame struct {
			Type  string `json:"type"`
			Error *struct {
				Code any    `json:"code"`
				Msg  string `json:"msg"`
			} `json:"error,omitempty"`
		}
		if json.Unmarshal(data, &baseFrame) != nil || baseFrame.Type == "" {
			continue
		}

		switch baseFrame.Type {
		case "pong":
			lastPong.Store(time.Now().UnixNano())
		case "hello":
			lastPong.Store(time.Now().UnixNano())
			markHello()
		case "goodbye":
			log.Printf("[brain-slack] received goodbye from Slack for profile=%s; reconnecting", w.profile)
			return connected, 0, errors.New("slack server requested reconnect (goodbye)")
		case "error":
			msg := "slack websocket error"
			if baseFrame.Error != nil {
				msg = fmt.Sprintf("%v %s", baseFrame.Error.Code, baseFrame.Error.Msg)
			}
			if isAuthExpiredMessage(msg) {
				return connected, 0, fmt.Errorf("%w: %s", ErrAuthExpired, msg)
			}
			return connected, 0, errors.New(RedactSecrets(msg))
		case "message":
			lastPong.Store(time.Now().UnixNano())
			markHello()
			w.handleMessageFrame(creds, data)
		}
	}
}

type wsMessageEvent struct {
	Type        string `json:"type"`
	SubType     string `json:"subtype"`
	Hidden      bool   `json:"hidden"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	User        string `json:"user"`
	Username    string `json:"username"`
	BotID       string `json:"bot_id"`
	AppID       string `json:"app_id"`
	BotProfile  *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"bot_profile,omitempty"`
	TS          string          `json:"ts"`
	ThreadTS    string          `json:"thread_ts"`
	Text        string          `json:"text"`
	Files       []RawFile       `json:"files"`
	Attachments []RawAttachment `json:"attachments"`
}

func (w *workspaceWorker) handleMessageFrame(creds *BrowserWorkspaceCreds, raw []byte) {
	var ev wsMessageEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	if ev.Hidden {
		return
	}
	if ev.SubType != "" {
		if _, skip := ignoredMessageSubtypes[ev.SubType]; skip {
			return
		}
	}
	channelID := strings.TrimSpace(ev.Channel)
	ts := strings.TrimSpace(ev.TS)
	if channelID == "" || ts == "" {
		return
	}

	ctx := w.ctx
	cfg := w.getConfig()

	w.statusMu.RLock()
	selfUserID := w.selfUserID
	w.statusMu.RUnlock()
	if selfUserID == "" {
		selfUserID = creds.UserID
	}

	// Check channel catalog entry and explicit operator override.
	ch, _ := w.manager.store.GetChannel(ctx, w.profile, channelID)
	if ch != nil && ch.Followed != nil && !*ch.Followed {
		// Explicit opt-out always wins.
		return
	}

	isDirectDM := strings.HasPrefix(channelID, "D") || ev.ChannelType == "im" || (ch != nil && ch.Kind == brainstore.ChannelKindDM)
	isMPIM := ev.ChannelType == "mpim" || (ch != nil && ch.Kind == brainstore.ChannelKindMPIM)
	isDM := isDirectDM || isMPIM
	isFollowedChannel := ch != nil && ch.Followed != nil && *ch.Followed

	userID := strings.TrimSpace(ev.User)
	isSelf := selfUserID != "" && userID != "" && userID == selfUserID
	mentionsSelf := !isSelf && MentionsUser(ev.Text, selfUserID)

	hasBotMarker := ev.BotID != "" || ev.AppID != "" || ev.BotProfile != nil || ev.SubType == "bot_message" || userID == "USLACKBOT"
	var cachedUser *brainstore.SlackUser
	if userID != "" {
		cachedUser, _ = w.manager.store.GetUser(ctx, w.profile, userID)
	}
	isBotAuthor := hasBotMarker || (cachedUser != nil && cachedUser.IsBot) || (ch != nil && isDirectDM && ch.IsBot)

	// Determine grouping key (thread_ts for threads/channels; 30m conversation window for unthreaded DMs).
	rawThreadTS := strings.TrimSpace(ev.ThreadTS)
	threadKey := ts
	isActualThread := false
	if rawThreadTS != "" {
		threadKey = rawThreadTS
		isActualThread = true
	} else if isDM {
		if activeDM, _ := w.manager.store.FindActiveDMThread(ctx, w.profile, channelID, ts, dmGroupingWindow); activeDM != nil {
			threadKey = activeDM.ThreadTS
		}
	}

	alreadyTracked, _ := w.manager.store.HasTrackedThread(ctx, w.profile, channelID, threadKey)

	// Evaluate capture policy.
	captureReason := ""
	if isSelf {
		if alreadyTracked {
			captureReason = "tracked_thread"
		} else if isFollowedChannel {
			captureReason = "followed_channel"
		} else {
			return
		}
	} else {
		switch {
		case mentionsSelf && cfg.CaptureMentions:
			captureReason = "mention"
		case isFollowedChannel:
			captureReason = "followed_channel"
		case alreadyTracked:
			captureReason = "tracked_thread"
		case isDM && cfg.CaptureAllDMs:
			if isDirectDM && !isFollowedChannel && cfg.IgnoreBotDMs && isBotAuthor {
				return
			}
			captureReason = "dm"
		default:
			return
		}
	}

	// Update telemetry counters.
	now := time.Now().UTC()
	w.statusMu.Lock()
	w.eventsReceived++
	w.lastEventAt = &now
	w.statusMu.Unlock()
	w.manager.notifyStatusChange()

	if sec, _, ok := brainstore.ParseSlackTS(ts); ok && sec > 0 {
		_ = w.manager.store.TouchChannelActivity(ctx, w.profile, channelID, float64(sec))
	}

	// Build channel metadata & resolve author/mentions from local SQLite user cache.
	chanKind := brainstore.ChannelKindPublic
	switch {
	case isDirectDM:
		chanKind = brainstore.ChannelKindDM
	case isMPIM:
		chanKind = brainstore.ChannelKindMPIM
	case strings.HasPrefix(channelID, "G") || ev.ChannelType == "group":
		chanKind = brainstore.ChannelKindPrivate
	}
	if ch != nil && ch.Kind != "" {
		chanKind = ch.Kind
	}

	chanName := channelID
	if ch != nil && strings.TrimSpace(ch.DisplayName) != "" {
		chanName = ch.DisplayName
	} else if isDirectDM && cachedUser != nil {
		chanName = "DM: " + cachedUser.BestLabel()
	}

	authorID := userID
	if authorID == "" && ev.BotID != "" {
		authorID = "bot:" + ev.BotID
	}
	authorName := w.manager.resolveUserName(ctx, w.profile, userID)
	if authorName == "" || authorName == userID {
		if ev.BotProfile != nil && strings.TrimSpace(ev.BotProfile.Name) != "" {
			authorName = strings.TrimSpace(ev.BotProfile.Name)
		} else if strings.TrimSpace(ev.Username) != "" {
			authorName = strings.TrimSpace(ev.Username)
		} else if authorID != "" {
			authorName = authorID
		} else {
			authorName = "unknown"
		}
	}

	rendered := FormatSlackText(ev.Text, func(uid string) string {
		return w.manager.resolveUserName(ctx, w.profile, uid)
	})

	wsID := firstNonEmpty(cfg.WorkspaceID, creds.WorkspaceID)
	wsName := firstNonEmpty(cfg.WorkspaceName, creds.WorkspaceName, w.profile)
	permalink := BuildSlackDeepLink(wsID, channelID, threadKey, ts)

	msg := brainstore.ThreadMessage{
		Profile:      w.profile,
		ChannelID:    channelID,
		MessageTS:    ts,
		ThreadTS:     rawThreadTS,
		AuthorID:     authorID,
		AuthorName:   authorName,
		IsSelf:       isSelf,
		IsBot:        isBotAuthor,
		RawText:      ev.Text,
		RenderedText: rendered,
		Files:        convertRawFiles(ev.Files),
		Attachments:  convertRawAttachments(ev.Attachments, func(uid string) string { return w.manager.resolveUserName(ctx, w.profile, uid) }),
		Reactions:    []brainstore.SlackReaction{},
		Source:       "ws",
		MessageTime:  brainstore.SlackTSToTime(ts, now),
	}

	var matchWindow time.Duration
	if isDM && !isActualThread {
		matchWindow = dmGroupingWindow
	}

	uRes, uErr := w.manager.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         w.profile,
		WorkspaceID:     wsID,
		WorkspaceName:   wsName,
		ChannelID:       channelID,
		ChannelName:     chanName,
		ChannelKind:     chanKind,
		ThreadTS:        threadKey,
		IsActualThread:  isActualThread,
		CaptureReason:   captureReason,
		MentionsSelf:    mentionsSelf,
		Permalink:       permalink,
		MarkHydrated:    false,
		IncrementUnread: !isSelf,
		MatchDMWindow:   matchWindow,
		Messages:        []brainstore.ThreadMessage{msg},
	})
	if uErr != nil {
		log.Printf("[brain-slack] upsert incoming message failed (%s/%s): %v", w.profile, channelID, uErr)
		return
	}
	if uRes == nil || uRes.Thread == nil {
		return
	}

	w.manager.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "ws")
	w.scheduleHydration(uRes.Thread.ID)
}
