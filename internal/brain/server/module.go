package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

// Config configures the Layer 3 Brain Core Server attached to a Layer 1 *hub.Hub.
type Config struct {
	SlackClient *brainslack.Client
	DialWS      brainslack.WSDialFunc
}

// LoginJobStatus tracks an asynchronous `slackcli auth login-auto` browser sign-in flow.
type LoginJobStatus struct {
	Running      bool       `json:"running"`
	WorkspaceURL string     `json:"workspace_url,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// Module implements Layer 3 Brain Core (multi-workspace Slack integration, setup,
// channel policies, and real-time incoming thread observation) on top of *hub.Hub.
type Module struct {
	hub      *hub.Hub
	cfg      Config
	store    *brainstore.Store
	broker   *BrainBroker
	slackMgr *brainslack.Manager

	statusSignalCh chan struct{}

	loginMu  sync.Mutex
	loginJob LoginJobStatus
}

// Attach wires the Layer 3 Brain Core Server onto h.
func Attach(h *hub.Hub, cfg Config) (*Module, error) {
	if h == nil {
		return nil, errors.New("brain server: hub is required")
	}

	bs, err := brainstore.New(h.Store())
	if err != nil {
		return nil, err
	}

	cli := cfg.SlackClient
	if cli == nil {
		cli = brainslack.NewClient()
	}

	m := &Module{
		hub:            h,
		cfg:            cfg,
		store:          bs,
		broker:         NewBrainBroker(),
		statusSignalCh: make(chan struct{}, 1),
	}

	mgr, err := brainslack.NewManager(h.Context(), brainslack.ManagerOptions{
		Store:  bs,
		Client: cli,
		DialWS: cfg.DialWS,
		OnStatusChange: func() {
			m.requestStatusBroadcast()
		},
		OnThreadUpsert: func(thread *brainstore.IncomingThread, messages []brainstore.ThreadMessage, removedThreadIDs []string, stage string) {
			if thread == nil {
				return
			}
			cp := *thread
			var removedCopy []string
			if len(removedThreadIDs) > 0 {
				removedCopy = append([]string(nil), removedThreadIDs...)
			}
			unread, _ := m.store.TotalUnreadCount(h.Context())
			m.broker.Publish(BrainStreamEnvelope{
				Kind:             "thread_upsert",
				Thread:           &cp,
				Messages:         messages,
				RemovedThreadIDs: removedCopy,
				Stage:            stage,
				UnreadTotal:      unread,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	m.slackMgr = mgr

	h.RegisterCloseHook(m.slackMgr.Close)
	m.registerRoutes()
	h.SetBrainEnabled(true)

	h.SpawnBackground(m.runStatusBroadcastLoop)

	h.SpawnBackground(func() {
		rCtx, cancel := context.WithTimeout(h.Context(), 10*time.Second)
		defer cancel()
		if err := m.slackMgr.Reconcile(rCtx); err != nil && h.Context().Err() == nil {
			log.Printf("[brain] initial slack workspace reconcile failed: %v", err)
		}
	})

	return m, nil
}

func (m *Module) registerRoutes() {
	h := m.hub

	// Slack Setup, Multi-Workspace Selection & Channel Policies.
	h.RegisterProtectedRoute("GET /api/v1/brain/slack/status", http.HandlerFunc(m.handleSlackStatus))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/auth/login-auto", http.HandlerFunc(m.handleAuthLoginAuto))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/auth/parse-curl", http.HandlerFunc(m.handleAuthParseCurl))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/auth/login-browser", http.HandlerFunc(m.handleAuthLoginBrowser))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/auth/login-token", http.HandlerFunc(m.handleAuthLoginToken))

	h.RegisterProtectedRoute("POST /api/v1/brain/slack/workspaces/{profile}/verify", http.HandlerFunc(m.handleVerifyWorkspace))
	h.RegisterProtectedRoute("PATCH /api/v1/brain/slack/workspaces/{profile}", http.HandlerFunc(m.handleUpdateWorkspace))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/workspaces/{profile}/reconnect", http.HandlerFunc(m.handleReconnectWorkspace))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/slack/workspaces/{profile}", http.HandlerFunc(m.handleDeleteWorkspace))

	h.RegisterProtectedRoute("GET /api/v1/brain/slack/workspaces/{profile}/channels", http.HandlerFunc(m.handleListWorkspaceChannels))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/workspaces/{profile}/channels/sync", http.HandlerFunc(m.handleSyncWorkspaceChannels))
	h.RegisterProtectedRoute("PATCH /api/v1/brain/slack/workspaces/{profile}/channels/{channel_id}", http.HandlerFunc(m.handleUpdateChannelFollow))

	h.RegisterProtectedRoute("POST /api/v1/brain/slack/sync-recent", http.HandlerFunc(m.handleSyncRecent))
	h.RegisterProtectedRoute("POST /api/v1/brain/slack/open", http.HandlerFunc(m.handleOpenInSlack))

	// Brain Incoming Threads Feed.
	h.RegisterProtectedRoute("GET /api/v1/brain/threads", http.HandlerFunc(m.handleListThreads))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/threads", http.HandlerFunc(m.handleClearThreads))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/read-all", http.HandlerFunc(m.handleMarkAllThreadsRead))
	h.RegisterProtectedRoute("GET /api/v1/brain/threads/{id}", http.HandlerFunc(m.handleGetThread))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/hydrate", http.HandlerFunc(m.handleHydrateThread))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/read", http.HandlerFunc(m.handleMarkThreadRead))

	// Real-time Brain WebSocket stream.
	h.RegisterProtectedRoute("GET /ws/v1/brain/events", http.HandlerFunc(m.handleBrainEventsWS))
}

func (m *Module) Store() *brainstore.Store          { return m.store }
func (m *Module) Broker() *BrainBroker              { return m.broker }
func (m *Module) SlackManager() *brainslack.Manager { return m.slackMgr }
