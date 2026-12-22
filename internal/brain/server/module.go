package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	"github.com/prometeucorp/open-litchi/internal/brain/jev"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/harness"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

// Config configures the Layer 3 Brain Core Server attached to a Layer 1 *hub.Hub.
type Config struct {
	BrainDir        string
	WorkspaceBridge circuit.WorkspaceBridge
	SlackClient     *brainslack.Client
	GitHubClient    *braingithub.Client
	JevClient       *jev.Client
	AgentRunner     *agents.Runner
	ChatProvider    chat.Provider
	DialWS          brainslack.WSDialFunc
}

// LoginJobStatus tracks an asynchronous `slackcli auth login-auto` browser sign-in flow.
type LoginJobStatus struct {
	Running      bool       `json:"running"`
	WorkspaceURL string     `json:"workspace_url,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Error        string     `json:"error,omitempty"`
}

type liveThreadJob struct {
	dirty      bool
	latestTh   brainstore.IncomingThread
	latestMsgs []brainstore.ThreadMessage
}

// Module implements Layer 3 Brain Core (multi-workspace Slack & GitHub integration, disk-synced
// cognitive circuits, Jev/Agent triage, Oversee queue, and 1:1 workspace dispatch) on top of *hub.Hub.
type Module struct {
	hub             *hub.Hub
	cfg             Config
	brainDir        string
	store           *brainstore.Store
	workspace       *workspace.Manager
	workspaceBridge circuit.WorkspaceBridge
	engine          *circuit.Engine
	agentRunner     *agents.Runner
	chatMgr         *chat.Manager
	broker          *BrainBroker
	slackMgr        *brainslack.Manager
	githubMgr       *braingithub.Manager

	statusSignalCh chan struct{}

	loginMu  sync.Mutex
	loginJob LoginJobStatus

	ghDetectMu          sync.Mutex
	ghDetectedUser      *braingithub.GitHubUser
	ghDetectedAuth      string
	ghDetectedAt        time.Time
	ghDetectedVaultFlag bool
	ghDetectedCLIFlag   bool

	liveMu          sync.Mutex
	liveThreads     map[string]*liveThreadJob
	threadFlowMu    sync.Mutex
	threadFlowLocks map[string]*sync.Mutex
}

func (m *Module) lockThreadFlow(threadID string) func() {
	m.threadFlowMu.Lock()
	mu, ok := m.threadFlowLocks[threadID]
	if !ok {
		mu = &sync.Mutex{}
		m.threadFlowLocks[threadID] = mu
	}
	m.threadFlowMu.Unlock()

	mu.Lock()
	return mu.Unlock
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
	if n, rErr := bs.RecoverInterruptedActions(h.Context(), "interrupted by server restart"); rErr == nil && n > 0 {
		log.Printf("[brain] recovered %d interrupted action item(s) to failed state", n)
	}
	if n, rErr := bs.RecoverInterruptedChatSessions(h.Context()); rErr == nil && n > 0 {
		log.Printf("[brain] recovered %d interrupted chat session(s) to idle state", n)
	}

	brainDir := strings.TrimSpace(cfg.BrainDir)
	var cleanupTempDir string
	if brainDir == "" {
		if dataDir := strings.TrimSpace(h.Config().DataDir); dataDir != "" {
			brainDir = filepath.Join(dataDir, "brain")
		} else {
			tmpDir, tErr := os.MkdirTemp("", "open-litchi-brain-*")
			if tErr != nil {
				return nil, tErr
			}
			brainDir = tmpDir
			cleanupTempDir = tmpDir
		}
	}

	wsMgr := workspace.NewManager(brainDir)
	if err := wsMgr.EnsureBootstrapped(); err != nil {
		if cleanupTempDir != "" {
			_ = os.RemoveAll(cleanupTempDir)
		}
		return nil, err
	}
	if cleanupTempDir != "" {
		h.RegisterCloseHook(func() {
			_ = os.RemoveAll(cleanupTempDir)
		})
	}

	cli := cfg.SlackClient
	if cli == nil {
		cli = brainslack.NewClient()
	}

	lookupSecretCtx := func(ctx context.Context, key string) (string, bool) {
		if h.Vault() == nil {
			return "", false
		}
		return h.Vault().LookupKey(ctx, "", key)
	}
	lookupSecretSync := func(key string) (string, bool) {
		return lookupSecretCtx(h.Context(), key)
	}

	ghCli := cfg.GitHubClient
	if ghCli == nil {
		ghCli = braingithub.NewClient(braingithub.ClientOptions{
			LookupSecret: lookupSecretCtx,
		})
	}

	runner := cfg.AgentRunner
	if runner == nil {
		runner = agents.NewRunner(lookupSecretSync)
	}

	eng := circuit.NewEngine(circuit.EngineConfig{
		Workspace:       wsMgr,
		Store:           bs,
		JevClient:       cfg.JevClient,
		AgentRunner:     runner,
		SlackClient:     cli,
		GitHubClient:    ghCli,
		WorkspaceBridge: cfg.WorkspaceBridge,
		LookupSecret:    lookupSecretCtx,
	})

	m := &Module{
		hub:             h,
		cfg:             cfg,
		brainDir:        wsMgr.Dir(),
		store:           bs,
		workspace:       wsMgr,
		workspaceBridge: cfg.WorkspaceBridge,
		engine:          eng,
		agentRunner:     runner,
		broker:          NewBrainBroker(),
		statusSignalCh:  make(chan struct{}, 1),
		liveThreads:     make(map[string]*liveThreadJob),
		threadFlowLocks: make(map[string]*sync.Mutex),
	}

	chatProv := cfg.ChatProvider
	if chatProv == nil {
		if cfg.AgentRunner != nil {
			chatProv = chat.NewRunnerFallbackProvider(runner)
		} else {
			chatProv = chat.NewHarnessProvider(harness.NewRegistry(lookupSecretSync))
		}
	}
	chatMgr, err := chat.NewManager(chat.ManagerConfig{
		Store:           bs,
		Workspace:       wsMgr,
		Engine:          eng,
		WorkspaceBridge: cfg.WorkspaceBridge,
		Provider:        chatProv,
		LookupSecret:    lookupSecretSync,
		OnStreamEvent:   m.publishChatStreamEvent,
	})
	if err != nil {
		return nil, err
	}
	m.chatMgr = chatMgr
	h.RegisterCloseHook(m.chatMgr.Close)

	mgr, err := brainslack.NewManager(h.Context(), brainslack.ManagerOptions{
		Store:  bs,
		Client: cli,
		DialWS: cfg.DialWS,
		OnStatusChange: func() {
			m.requestStatusBroadcast()
		},
		OnThreadUpsert: m.onIncomingThreadUpsert,
	})
	if err != nil {
		return nil, err
	}
	m.slackMgr = mgr
	h.RegisterCloseHook(m.slackMgr.Close)

	var listProjectRepos func(ctx context.Context) ([]string, error)
	if cfg.WorkspaceBridge != nil {
		listProjectRepos = func(ctx context.Context) ([]string, error) {
			projects, pErr := cfg.WorkspaceBridge.ListProjects(ctx)
			if pErr != nil {
				return nil, pErr
			}
			seen := make(map[string]struct{})
			repos := make([]string, 0, len(projects))
			add := func(raw string) {
				norm := normalizeProjectRepoRef(raw)
				if norm == "" {
					return
				}
				key := strings.ToLower(norm)
				if _, dup := seen[key]; dup {
					return
				}
				seen[key] = struct{}{}
				repos = append(repos, norm)
			}
			for _, p := range projects {
				add(p.RepoURL)
				for _, u := range p.RepoURLs {
					add(u)
				}
			}
			return repos, nil
		}
	}

	ghMgr, err := braingithub.NewManager(h.Context(), braingithub.ManagerOptions{
		Store:            bs,
		Client:           ghCli,
		ListProjectRepos: listProjectRepos,
		OnStatusChange: func() {
			m.requestStatusBroadcast()
		},
		OnThreadUpsert: m.onIncomingThreadUpsert,
	})
	if err != nil {
		return nil, err
	}
	m.githubMgr = ghMgr
	h.RegisterCloseHook(m.githubMgr.Close)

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

	h.SpawnBackground(func() {
		rCtx, cancel := context.WithTimeout(h.Context(), 10*time.Second)
		defer cancel()
		if err := m.githubMgr.Reconcile(rCtx); err != nil && h.Context().Err() == nil {
			log.Printf("[brain] initial github account reconcile failed: %v", err)
		}
	})

	return m, nil
}

func (m *Module) onIncomingThreadUpsert(
	thread *brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
	removedThreadIDs []string,
	stage string,
) {
	if thread == nil {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(stage), "sync") && latestThreadMessageIsSelf(messages) {
		m.supersedePendingRepliesOnSelfMessage(m.hub.Context(), thread.ID)
	}
	tv := m.enrichSingleThread(m.hub.Context(), *thread)
	var removedCopy []string
	if len(removedThreadIDs) > 0 {
		removedCopy = append([]string(nil), removedThreadIDs...)
	}
	unread, _ := m.store.TotalUnreadCount(m.hub.Context())
	pending, _ := m.store.PendingOverseeCount(m.hub.Context())
	activeTotal := m.countActiveWorkspaces(m.hub.Context(), "", "")
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                  "thread_upsert",
		Thread:                &tv,
		Messages:              messages,
		RemovedThreadIDs:      removedCopy,
		Stage:                 stage,
		UnreadTotal:           unread,
		PendingOverseeTotal:   &pending,
		ActiveWorkspacesTotal: &activeTotal,
	})

	m.maybeTriggerLiveBrain(*thread, messages, stage)
}

func normalizeProjectRepoRef(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")

	if strings.HasPrefix(s, "git@") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			pathPart := strings.Trim(s[idx+1:], "/")
			parts := strings.Split(pathPart, "/")
			if len(parts) >= 2 && parts[len(parts)-2] != "" && parts[len(parts)-1] != "" {
				return parts[len(parts)-2] + "/" + parts[len(parts)-1]
			}
		}
	}

	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			pathPart := strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
			parts := strings.Split(pathPart, "/")
			if len(parts) >= 2 && parts[len(parts)-2] != "" && parts[len(parts)-1] != "" {
				return parts[len(parts)-2] + "/" + parts[len(parts)-1]
			}
		}
	}

	return strings.Trim(s, "/")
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

	// GitHub Setup, Account Polling & Recent Sync.
	h.RegisterProtectedRoute("GET /api/v1/brain/github/status", http.HandlerFunc(m.handleGitHubStatus))
	h.RegisterProtectedRoute("PATCH /api/v1/brain/github/accounts/{profile}", http.HandlerFunc(m.handleUpdateGitHubAccount))
	h.RegisterProtectedRoute("POST /api/v1/brain/github/accounts/{profile}/verify", http.HandlerFunc(m.handleVerifyGitHubAccount))
	h.RegisterProtectedRoute("POST /api/v1/brain/github/accounts/{profile}/sync", http.HandlerFunc(m.handleSyncGitHubAccount))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/github/accounts/{profile}", http.HandlerFunc(m.handleDeleteGitHubAccount))
	h.RegisterProtectedRoute("POST /api/v1/brain/github/sync-recent", http.HandlerFunc(m.handleGitHubSyncRecent))

	// Brain Incoming Threads Feed.
	h.RegisterProtectedRoute("GET /api/v1/brain/threads", http.HandlerFunc(m.handleListThreads))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/threads", http.HandlerFunc(m.handleClearThreads))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/read-all", http.HandlerFunc(m.handleMarkAllThreadsRead))
	h.RegisterProtectedRoute("GET /api/v1/brain/threads/{id}", http.HandlerFunc(m.handleGetThread))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/threads/{id}", http.HandlerFunc(m.handleDeleteThread))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/hydrate", http.HandlerFunc(m.handleHydrateThread))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/read", http.HandlerFunc(m.handleMarkThreadRead))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/process", http.HandlerFunc(m.handleProcessThread))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/workspace/followup", http.HandlerFunc(m.handleWorkspaceFollowup))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/threads/{id}/workspace", http.HandlerFunc(m.handleDeleteThreadWorkspace))
	h.RegisterProtectedRoute("POST /api/v1/brain/threads/{id}/github/comment", http.HandlerFunc(m.handlePostGitHubThreadComment))

	// Brain Circuit Engine, Config, Context Docs, Agents, Oversee Actions & Calibration Cases.
	h.RegisterProtectedRoute("GET /api/v1/brain/config", http.HandlerFunc(m.handleGetBrainConfig))
	h.RegisterProtectedRoute("PATCH /api/v1/brain/config", http.HandlerFunc(m.handleUpdateBrainConfig))

	h.RegisterProtectedRoute("GET /api/v1/brain/flows", http.HandlerFunc(m.handleListFlows))
	h.RegisterProtectedRoute("POST /api/v1/brain/flows", http.HandlerFunc(m.handleCreateFlow))
	h.RegisterProtectedRoute("PUT /api/v1/brain/flows/{id}", http.HandlerFunc(m.handleUpdateFlow))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/flows/{id}", http.HandlerFunc(m.handleDeleteFlow))
	h.RegisterProtectedRoute("POST /api/v1/brain/flows/simulate", http.HandlerFunc(m.handleSimulateFlow))

	h.RegisterProtectedRoute("GET /api/v1/brain/runs", http.HandlerFunc(m.handleListFlowRuns))
	h.RegisterProtectedRoute("GET /api/v1/brain/runs/{id}", http.HandlerFunc(m.handleGetFlowRun))

	h.RegisterProtectedRoute("GET /api/v1/brain/context", http.HandlerFunc(m.handleListContextDocs))
	h.RegisterProtectedRoute("PUT /api/v1/brain/context/{filename}", http.HandlerFunc(m.handlePutContextDoc))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/context/{filename}", http.HandlerFunc(m.handleDeleteContextDoc))

	h.RegisterProtectedRoute("GET /api/v1/brain/agents", http.HandlerFunc(m.handleListAgents))
	h.RegisterProtectedRoute("POST /api/v1/brain/agents", http.HandlerFunc(m.handleCreateAgent))
	h.RegisterProtectedRoute("PUT /api/v1/brain/agents/{id}", http.HandlerFunc(m.handlePutAgent))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/agents/{id}", http.HandlerFunc(m.handleDeleteAgent))

	h.RegisterProtectedRoute("GET /api/v1/brain/actions", http.HandlerFunc(m.handleListActions))
	h.RegisterProtectedRoute("POST /api/v1/brain/actions/{id}/approve", http.HandlerFunc(m.handleApproveAction))
	h.RegisterProtectedRoute("POST /api/v1/brain/actions/{id}/reject", http.HandlerFunc(m.handleRejectAction))

	h.RegisterProtectedRoute("GET /api/v1/brain/calibration-cases", http.HandlerFunc(m.handleListCalibrationCases))
	h.RegisterProtectedRoute("POST /api/v1/brain/calibration-cases", http.HandlerFunc(m.handleCreateCalibrationCase))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/calibration-cases/{id}", http.HandlerFunc(m.handleDeleteCalibrationCase))

	// Brain Workflow Copilot Chat Sessions.
	h.RegisterProtectedRoute("GET /api/v1/brain/chat/sessions", http.HandlerFunc(m.handleListChatSessions))
	h.RegisterProtectedRoute("POST /api/v1/brain/chat/sessions", http.HandlerFunc(m.handleCreateChatSession))
	h.RegisterProtectedRoute("GET /api/v1/brain/chat/sessions/{id}", http.HandlerFunc(m.handleGetChatSession))
	h.RegisterProtectedRoute("DELETE /api/v1/brain/chat/sessions/{id}", http.HandlerFunc(m.handleDeleteChatSession))
	h.RegisterProtectedRoute("POST /api/v1/brain/chat/sessions/{id}/messages", http.HandlerFunc(m.handleSendChatMessage))
	h.RegisterProtectedRoute("POST /api/v1/brain/chat/sessions/{id}/stop", http.HandlerFunc(m.handleStopChatSession))
	h.RegisterProtectedRoute("POST /api/v1/brain/chat/sessions/{id}/revert-mutation", http.HandlerFunc(m.handleRevertChatMutation))

	// Real-time Brain WebSocket stream.
	h.RegisterProtectedRoute("GET /ws/v1/brain/events", http.HandlerFunc(m.handleBrainEventsWS))
}

func (m *Module) Store() *brainstore.Store            { return m.store }
func (m *Module) Workspace() *workspace.Manager       { return m.workspace }
func (m *Module) Engine() *circuit.Engine             { return m.engine }
func (m *Module) ChatManager() *chat.Manager          { return m.chatMgr }
func (m *Module) Broker() *BrainBroker                { return m.broker }
func (m *Module) SlackManager() *brainslack.Manager   { return m.slackMgr }
func (m *Module) GitHubManager() *braingithub.Manager { return m.githubMgr }
