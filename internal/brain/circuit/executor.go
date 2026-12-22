package circuit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	"github.com/prometeucorp/open-litchi/internal/brain/jev"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

// EngineConfig wires the cognitive engines, persistence stores, and external effectors
// used by the Layer 3 Brain Circuit DAG Executor.
type EngineConfig struct {
	Workspace       *workspace.Manager
	Store           *brainstore.Store
	JevClient       *jev.Client
	AgentRunner     *agents.Runner
	SlackClient     *brainslack.Client
	GitHubClient    *braingithub.Client
	WorkspaceBridge WorkspaceBridge
	LookupSecret    func(ctx context.Context, key string) (string, bool)
}

const defaultActionPersistTimeout = 15 * time.Second

// Engine executes circuit DAGs in dry-run or live mode and dispatches approved effectors.
type Engine struct {
	workspace      *workspace.Manager
	store          *brainstore.Store
	jevClient      *jev.Client
	agentRunner    *agents.Runner
	slackClient    *brainslack.Client
	githubClient   *braingithub.Client
	bridge         WorkspaceBridge
	lookupSecret   func(ctx context.Context, key string) (string, bool)
	persistTimeout time.Duration
	threadWSMu     sync.Mutex
	threadWSLocks  map[string]*sync.Mutex
}

func (e *Engine) effectivePersistTimeout() time.Duration {
	if e != nil && e.persistTimeout > 0 {
		return e.persistTimeout
	}
	return defaultActionPersistTimeout
}

// NewEngine constructs a Brain Circuit Engine.
func NewEngine(cfg EngineConfig) *Engine {
	jevCli := cfg.JevClient
	if jevCli == nil {
		jevCli = jev.NewClient(jev.DefaultBaseURL, "")
	}
	runner := cfg.AgentRunner
	if runner == nil {
		var syncLookup func(string) (string, bool)
		if cfg.LookupSecret != nil {
			syncLookup = func(key string) (string, bool) {
				return cfg.LookupSecret(context.Background(), key)
			}
		}
		runner = agents.NewRunner(syncLookup)
	}
	return &Engine{
		workspace:     cfg.Workspace,
		store:         cfg.Store,
		jevClient:     jevCli,
		agentRunner:   runner,
		slackClient:   cfg.SlackClient,
		githubClient:  cfg.GitHubClient,
		bridge:        cfg.WorkspaceBridge,
		lookupSecret:  cfg.LookupSecret,
		threadWSLocks: make(map[string]*sync.Mutex),
	}
}

// RunInput specifies a single circuit DAG execution against a thread or replay snapshot.
type RunInput struct {
	Flow          workspace.FlowSpec
	Thread        brainstore.IncomingThread
	Messages      []brainstore.ThreadMessage
	Mode          string // "live" | "dry_run"
	TriggerSource string // "ws" | "manual" | "simulate" | "calibration_replay"
	JevBaseURL    string
	RunAgents     bool // When false in dry_run (default), skip host CLI/API agent subprocesses.
}

// RunResult contains the persisted FlowRun trace, proposed or persisted ActionItems,
// superseded prior pending ActionItems, and any 1:1 linked Open Litchi ThreadWorkspace.
type RunResult struct {
	Run             *brainstore.FlowRun         `json:"run"`
	ProposedActions []brainstore.ActionItem     `json:"proposed_actions"`
	PersistedItems  []brainstore.ActionItem     `json:"actions,omitempty"`
	SupersededItems []brainstore.ActionItem     `json:"superseded_actions,omitempty"`
	Workspace       *brainstore.ThreadWorkspace `json:"workspace,omitempty"`
}

type outboxRule struct {
	nodeID         string
	defaultPolicy  string
	minConfidence  float64
	maxBlastRadius float64
}

type resolvedDraft struct {
	draft        ProposedDraft
	policy       string
	outboxNodeID string
}

type waveNodeOutcome struct {
	nodeID          string
	status          string
	trace           brainstore.NodeTrace
	signals         map[string]any
	contextSection  string
	loadedProjects  []ProjectSummary
	hasProjects     bool
	maxMessages     int
	drafts          []ProposedDraft
	outbox          *outboxRule
}

// ExecuteFlow validates in.Flow as a DAG, executes its topological waves in parallel
// while propagating active vs inhibited synapse states, and persists the FlowRun
// (plus live ActionItems / auto effectors only when Mode == "live").
func (e *Engine) ExecuteFlow(ctx context.Context, in RunInput) (*RunResult, error) {
	startedAt := time.Now()

	plan, err := ValidateDAG(in.Flow)
	if err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != brainstore.FlowRunModeDryRun {
		mode = brainstore.FlowRunModeLive
	}
	triggerSource := strings.TrimSpace(in.TriggerSource)
	if triggerSource == "" {
		if mode == brainstore.FlowRunModeDryRun {
			triggerSource = "simulate"
		} else {
			triggerSource = "manual"
		}
	}

	nodeStatus := make(map[string]string, len(in.Flow.Nodes))
	traces := make([]brainstore.NodeTrace, 0, len(in.Flow.Nodes))
	accumulatedSignals := make(map[string]any)
	var contextSections []string
	var cachedProjects []ProjectSummary
	maxMessages := 25
	draftsByNode := make(map[string][]ProposedDraft)
	draftNodeOrder := make([]string, 0)
	outboxes := make(map[string]outboxRule)
	hasAnyTriggerNode := false
	hasAnyOutboxNode := false
	for _, n := range in.Flow.Nodes {
		if n.Type == workspace.NodeTypeTrigger {
			hasAnyTriggerNode = true
		}
		if n.Type == workspace.NodeTypeOutbox {
			hasAnyOutboxNode = true
		}
	}

	var runErrMsg string

	for _, wave := range plan.Waves {
		sigSnap := cloneAnyMap(accumulatedSignals)
		ctxSnap := strings.Join(contextSections, "\n\n")
		projSnap := append([]ProjectSummary(nil), cachedProjects...)
		maxMsgSnap := maxMessages

		outcomes := make([]waveNodeOutcome, len(wave))

		execOne := func(idx int, node workspace.NodeSpec) {
			incomingEdges := plan.Incoming[node.ID]
			if len(incomingEdges) == 0 && hasAnyTriggerNode && node.Type != workspace.NodeTypeTrigger {
				outcomes[idx] = waveNodeOutcome{
					nodeID: node.ID,
					status: brainstore.NodeStatusInhibited,
					trace: brainstore.NodeTrace{
						NodeID:     node.ID,
						NodeType:   node.Type,
						Label:      firstNonEmpty(node.Label, node.ID),
						Status:     brainstore.NodeStatusInhibited,
						DurationMs: 0,
						Summary:    "Disconnected from trigger",
						Input: map[string]any{
							"blocked_by_nodes": []string{"trigger"},
						},
						Output: map[string]any{
							"status": brainstore.NodeStatusInhibited,
						},
					},
				}
				return
			}
			if len(incomingEdges) > 0 {
				upstreamActivated := false
				blockedBy := make([]string, 0, len(incomingEdges))
				for _, edge := range incomingEdges {
					if nodeStatus[edge.From] == brainstore.NodeStatusActivated {
						upstreamActivated = true
						break
					}
					fromSpec := plan.NodesByID[edge.From]
					blockedBy = append(blockedBy, firstNonEmpty(fromSpec.Label, edge.From))
				}
				if !upstreamActivated {
					outcomes[idx] = waveNodeOutcome{
						nodeID: node.ID,
						status: brainstore.NodeStatusInhibited,
						trace: brainstore.NodeTrace{
							NodeID:     node.ID,
							NodeType:   node.Type,
							Label:      firstNonEmpty(node.Label, node.ID),
							Status:     brainstore.NodeStatusInhibited,
							DurationMs: 0,
							Summary:    "Inhibited by upstream gate",
							Input: map[string]any{
								"blocked_by_nodes": blockedBy,
							},
							Output: map[string]any{
								"status": brainstore.NodeStatusInhibited,
							},
						},
					}
					return
				}
			}
			outcomes[idx] = e.executeSingleNode(ctx, node, in, mode, sigSnap, ctxSnap, projSnap, maxMsgSnap)
		}

		if len(wave) == 1 {
			execOne(0, wave[0])
		} else {
			var wg sync.WaitGroup
			wg.Add(len(wave))
			for idx, node := range wave {
				idx, node := idx, node
				go func() {
					defer wg.Done()
					execOne(idx, node)
				}()
			}
			wg.Wait()
		}

		// Deterministic wave barrier merge.
		for _, out := range outcomes {
			nodeStatus[out.nodeID] = out.status
			traces = append(traces, out.trace)
			if out.trace.Error != "" && runErrMsg == "" {
				runErrMsg = out.trace.Error
			}
			for k, v := range out.signals {
				accumulatedSignals[k] = v
			}
			if strings.TrimSpace(out.contextSection) != "" {
				contextSections = append(contextSections, out.contextSection)
			}
			if out.hasProjects {
				cachedProjects = out.loadedProjects
			}
			if out.maxMessages > 0 {
				maxMessages = out.maxMessages
			}
			if len(out.drafts) > 0 {
				draftsByNode[out.nodeID] = out.drafts
				draftNodeOrder = append(draftNodeOrder, out.nodeID)
			}
			if out.outbox != nil && out.status == brainstore.NodeStatusActivated {
				outboxes[out.nodeID] = *out.outbox
			}
		}
	}

	// Route drafts from activated producer nodes through activated outbox nodes.
	var finalDrafts []resolvedDraft
	incomingByOutbox := make(map[string][]map[string]any)
	dispatchedByOutbox := make(map[string][]map[string]any)

	for _, srcID := range draftNodeOrder {
		drafts := draftsByNode[srcID]
		if len(drafts) == 0 {
			continue
		}
		var matchedOutbox *outboxRule
		if hasAnyOutboxNode {
			matchedOutbox = findActivatedOutbox(srcID, plan, nodeStatus, outboxes)
			if matchedOutbox == nil {
				// Disconnected from outbox or blocked before reaching an activated outbox.
				continue
			}
		}
		for _, d := range drafts {
			pol := resolveActionPolicy(d, matchedOutbox)
			outboxID := ""
			if matchedOutbox != nil {
				outboxID = matchedOutbox.nodeID
				incomingByOutbox[outboxID] = append(incomingByOutbox[outboxID], map[string]any{
					"source_node_id": d.SourceNodeID,
					"kind":           d.Kind,
					"title":          d.Title,
					"confidence":     d.Confidence,
					"blast_radius":   d.BlastRadius,
				})
			}
			finalDrafts = append(finalDrafts, resolvedDraft{
				draft:        d,
				policy:       pol,
				outboxNodeID: outboxID,
			})
		}
	}

	finalDrafts = dedupeResolvedDrafts(finalDrafts, in.Thread, in.Messages)

	for _, rd := range finalDrafts {
		if rd.outboxNodeID == "" {
			continue
		}
		dispatchedByOutbox[rd.outboxNodeID] = append(dispatchedByOutbox[rd.outboxNodeID], map[string]any{
			"source_node_id": rd.draft.SourceNodeID,
			"kind":           rd.draft.Kind,
			"policy":         rd.policy,
			"title":          rd.draft.Title,
			"rationale":      rd.draft.Rationale,
			"confidence":     rd.draft.Confidence,
			"blast_radius":   rd.draft.BlastRadius,
			"payload":        cloneAnyMap(rd.draft.Payload),
		})
	}

	// Enrich activated Outbox traces with incoming_drafts and dispatched_actions BEFORE persisting FlowRun.
	for i := range traces {
		if traces[i].NodeType != workspace.NodeTypeOutbox || traces[i].Status != brainstore.NodeStatusActivated {
			continue
		}
		if traces[i].Input == nil {
			traces[i].Input = map[string]any{}
		}
		if traces[i].Output == nil {
			traces[i].Output = map[string]any{}
		}
		inc := incomingByOutbox[traces[i].NodeID]
		if inc == nil {
			inc = []map[string]any{}
		}
		disp := dispatchedByOutbox[traces[i].NodeID]
		if disp == nil {
			disp = []map[string]any{}
		}
		traces[i].Input["incoming_drafts"] = inc
		traces[i].Output["dispatched_actions"] = disp
	}

	totalDurationMs := time.Since(startedAt).Milliseconds()
	runStatus := "completed"
	if runErrMsg != "" {
		runStatus = "failed"
	} else if !anyNodeActivatedExceptTrigger(traces) {
		runStatus = "inhibited"
	}

	msgTS := firstNonEmpty(in.Thread.LastMessageTS, in.Thread.ThreadTS)
	if len(in.Messages) > 0 {
		if lastTS := strings.TrimSpace(in.Messages[len(in.Messages)-1].MessageTS); lastTS != "" {
			msgTS = lastTS
		}
	}

	flowRun := brainstore.FlowRun{
		ThreadID:      in.Thread.ID,
		MessageTS:     msgTS,
		FlowID:        in.Flow.ID,
		FlowName:      firstNonEmpty(in.Flow.Name, in.Flow.ID),
		Mode:          mode,
		TriggerSource: triggerSource,
		Status:        runStatus,
		Signals:       accumulatedSignals,
		NodeTraces:    traces,
		DurationMs:    totalDurationMs,
		Error:         runErrMsg,
		CreatedAt:     time.Now().UTC(),
	}

	var savedRun *brainstore.FlowRun
	if e.store != nil {
		var sErr error
		savedRun, sErr = e.store.InsertFlowRun(ctx, flowRun)
		if sErr != nil {
			return nil, fmt.Errorf("persist flow run: %w", sErr)
		}
	} else {
		flowRun.ID = "fr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		cp := flowRun
		savedRun = &cp
	}

	now := time.Now().UTC()
	if mode == brainstore.FlowRunModeDryRun {
		proposed := make([]brainstore.ActionItem, 0, len(finalDrafts))
		for idx, rd := range finalDrafts {
			proposed = append(proposed, brainstore.ActionItem{
				ID:           fmt.Sprintf("sim_%d", idx+1),
				ThreadID:     in.Thread.ID,
				FlowRunID:    savedRun.ID,
				SourceNodeID: rd.draft.SourceNodeID,
				Kind:         rd.draft.Kind,
				Policy:       rd.policy,
				Status:       brainstore.ActionStatusPendingOversee,
				Title:        rd.draft.Title,
				Rationale:    rd.draft.Rationale,
				Confidence:   rd.draft.Confidence,
				BlastRadius:  rd.draft.BlastRadius,
				Payload:      cloneAnyMap(rd.draft.Payload),
				DueAt:        rd.draft.DueAt,
				CreatedAt:    now,
				UpdatedAt:    now,
			})
		}
		return &RunResult{
			Run:             savedRun,
			ProposedActions: proposed,
		}, nil
	}

	// Live mode: atomically supersede stale pending_oversee actions from prior runs on this thread
	// and persist the fresh ActionItems in a single transaction, then auto-execute policy == "auto".
	toInsertItems := make([]brainstore.ActionItem, 0, len(finalDrafts))
	for _, rd := range finalDrafts {
		initialStatus := brainstore.ActionStatusPendingOversee
		if rd.policy == brainstore.ActionPolicyAuto {
			initialStatus = brainstore.ActionStatusApproved
		}
		toInsertItems = append(toInsertItems, brainstore.ActionItem{
			ThreadID:     in.Thread.ID,
			FlowRunID:    savedRun.ID,
			SourceNodeID: rd.draft.SourceNodeID,
			Kind:         rd.draft.Kind,
			Policy:       rd.policy,
			Status:       initialStatus,
			Title:        rd.draft.Title,
			Rationale:    rd.draft.Rationale,
			Confidence:   rd.draft.Confidence,
			BlastRadius:  rd.draft.BlastRadius,
			Payload:      cloneAnyMap(rd.draft.Payload),
			DueAt:        rd.draft.DueAt,
			CreatedAt:    now,
			UpdatedAt:    now,
		})
	}

	var persisted []brainstore.ActionItem
	var superseded []brainstore.ActionItem
	if e.store != nil {
		var pErr error
		persisted, superseded, pErr = e.store.ReplacePendingActionsForThread(
			ctx,
			brainstore.ReplacePendingActionsOptions{
				ThreadID:          in.Thread.ID,
				FlowRunID:         savedRun.ID,
				SupersedePrior:    strings.TrimSpace(in.Thread.ID) != "" && runStatus == "completed",
				SupersedeReason:   "Superseded by newer flow run",
				AnalyzedMessageTS: msgTS,
			},
			toInsertItems,
		)
		if pErr != nil {
			return nil, fmt.Errorf("persist action items: %w", pErr)
		}
	} else {
		persisted = make([]brainstore.ActionItem, 0, len(toInsertItems))
		for _, item := range toInsertItems {
			item.ID = "act_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			persisted = append(persisted, item)
		}
	}

	var latestWS *brainstore.ThreadWorkspace
	for i := range persisted {
		if persisted[i].Policy == brainstore.ActionPolicyAuto {
			executed, ws, _ := e.ExecuteActionItem(ctx, persisted[i], nil)
			if executed != nil {
				persisted[i] = *executed
			}
			if ws != nil {
				latestWS = ws
			}
		}
	}

	if latestWS == nil && e.store != nil && strings.TrimSpace(in.Thread.ID) != "" {
		if ws, gErr := e.store.GetThreadWorkspace(ctx, in.Thread.ID); gErr == nil {
			latestWS = ws
		}
	}

	return &RunResult{
		Run:             savedRun,
		ProposedActions: persisted,
		PersistedItems:  persisted,
		SupersededItems: superseded,
		Workspace:       latestWS,
	}, nil
}

func dedupeResolvedDrafts(
	drafts []resolvedDraft,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
) []resolvedDraft {
	if len(drafts) <= 1 {
		return drafts
	}
	out := make([]resolvedDraft, 0, len(drafts))
	seen := make(map[string]int, len(drafts))
	for _, rd := range drafts {
		key := resolvedDraftDedupeKey(rd.draft, thread, messages)
		if idx, exists := seen[key]; exists {
			if rd.draft.Confidence >= out[idx].draft.Confidence {
				out[idx] = rd
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, rd)
	}
	return out
}

func resolvedDraftDedupeKey(
	d ProposedDraft,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
) string {
	norm := func(s string) string {
		return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
	}
	switch d.Kind {
	case brainstore.ActionKindSlackReply:
		return brainstore.ActionKindSlackReply
	case brainstore.ActionKindGitHubComment:
		return brainstore.ActionKindGitHubComment
	case brainstore.ActionKindResolveItems:
		return brainstore.ActionKindResolveItems
	case brainstore.ActionKindLitchiWorkspace:
		slug := norm(firstNonEmpty(cfgString(d.Payload, "project_slug", ""), cfgString(d.Payload, "repo_url", ""), "auto"))
		return brainstore.ActionKindLitchiWorkspace + ":" + slug
	case brainstore.ActionKindSlackReaction:
		emoji := norm(firstNonEmpty(cfgString(d.Payload, "emoji", ""), cfgString(d.Payload, "reaction", "")))
		ch := norm(firstNonEmpty(cfgString(d.Payload, "channel_id", ""), cfgString(d.Payload, "channel", ""), thread.ChannelID))
		ts := norm(firstNonEmpty(cfgString(d.Payload, "timestamp", ""), cfgString(d.Payload, "message_ts", ""), effectiveReactionTS(thread, messages)))
		return brainstore.ActionKindSlackReaction + ":" + ch + ":" + ts + ":" + emoji
	case brainstore.ActionKindMemoryFact:
		fact := norm(firstNonEmpty(cfgString(d.Payload, "fact", ""), cfgString(d.Payload, "text", ""), d.Title))
		return brainstore.ActionKindMemoryFact + ":" + fact
	case brainstore.ActionKindSlackOutreach:
		ch := norm(firstNonEmpty(cfgString(d.Payload, "channel", ""), cfgString(d.Payload, "channel_id", "")))
		txt := norm(firstNonEmpty(cfgString(d.Payload, "text", ""), d.Title))
		return brainstore.ActionKindSlackOutreach + ":" + ch + ":" + txt
	default:
		txt := norm(firstNonEmpty(cfgString(d.Payload, "summary", ""), cfgString(d.Payload, "text", ""), d.Title))
		return d.Kind + ":" + txt
	}
}

func (e *Engine) executeSingleNode(
	ctx context.Context,
	node workspace.NodeSpec,
	in RunInput,
	mode string,
	signalsSnap map[string]any,
	contextSnap string,
	projectsSnap []ProjectSummary,
	maxMessagesSnap int,
) waveNodeOutcome {
	nodeStart := time.Now()
	label := firstNonEmpty(node.Label, node.ID)

	switch node.Type {
	case workspace.NodeTypeTrigger:
		matched, summary := EvaluateTriggerNode(node.Config, in.Thread, in.Messages)
		dur := time.Since(nodeStart).Milliseconds()
		status := brainstore.NodeStatusActivated
		if !matched {
			status = brainstore.NodeStatusInhibited
		}
		msgSlice := in.Messages
		if len(msgSlice) > 15 {
			msgSlice = msgSlice[len(msgSlice)-15:]
		}
		msgSummaries := make([]map[string]any, 0, len(msgSlice))
		for _, m := range msgSlice {
			msgSummaries = append(msgSummaries, map[string]any{
				"author": firstNonEmpty(m.AuthorName, m.AuthorID, "unknown"),
				"text":   strings.TrimSpace(firstNonEmpty(m.RenderedText, m.RawText)),
				"ts":     m.MessageTS,
			})
		}
		previewText := strings.TrimSpace(in.Thread.PreviewText)
		lastAuthor := strings.TrimSpace(in.Thread.LastAuthorName)
		if len(in.Messages) > 0 {
			lastMsg := in.Messages[len(in.Messages)-1]
			if previewText == "" {
				previewText = strings.TrimSpace(firstNonEmpty(lastMsg.RenderedText, lastMsg.RawText))
			}
			if lastAuthor == "" {
				lastAuthor = firstNonEmpty(lastMsg.AuthorName, lastMsg.AuthorID)
			}
		}
		trgIn := map[string]any{
			"source":        effectiveThreadSource(in.Thread),
			"workspace":     firstNonEmpty(in.Thread.WorkspaceName, in.Thread.Profile),
			"channel":       firstNonEmpty(in.Thread.ChannelName, in.Thread.ChannelID),
			"channel_kind":  in.Thread.ChannelKind,
			"mentions_self": in.Thread.MentionsSelf,
			"author":        lastAuthor,
			"message_count": len(in.Messages),
			"text":          previewText,
			"messages":      msgSummaries,
		}
		trgOut := map[string]any{
			"matched":       matched,
			"summary":       summary,
			"source":        effectiveThreadSource(in.Thread),
			"channel":       firstNonEmpty(in.Thread.ChannelName, in.Thread.ChannelID),
			"channel_kind":  in.Thread.ChannelKind,
			"workspace":     firstNonEmpty(in.Thread.WorkspaceName, in.Thread.Profile),
			"mentions_self": in.Thread.MentionsSelf,
		}
		if in.Thread.GitHub != nil {
			trgIn["github"] = in.Thread.GitHub
			trgOut["github"] = in.Thread.GitHub
		}
		return waveNodeOutcome{
			nodeID: node.ID,
			status: status,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     status,
				DurationMs: dur,
				Summary:    summary,
				Input:      trgIn,
				Output:     trgOut,
			},
		}

	case workspace.NodeTypeContext:
		files := cfgStringSlice(node.Config, "files")
		if len(files) == 0 {
			files = []string{"identity.md", "okrs.md", "team.md", "calibration_rules.md", "learned_memory.md"}
		}
		includeOpen := cfgBool(node.Config, "include_open_actions", true)
		includeProjects := cfgBool(node.Config, "include_litchi_projects", true)
		maxMsg := cfgInt(node.Config, "max_messages", 25)

		var sb strings.Builder
		loadedFiles := make([]string, 0, len(files))
		docSummaries := make([]map[string]any, 0, len(files))
		if e.workspace != nil {
			for _, f := range files {
				if doc, err := e.workspace.GetContextDoc(f); err == nil && doc != nil && strings.TrimSpace(doc.Content) != "" {
					trimmedDoc := strings.TrimSpace(doc.Content)
					loadedFiles = append(loadedFiles, doc.Filename)
					docSummaries = append(docSummaries, map[string]any{
						"filename": doc.Filename,
						"chars":    len([]rune(trimmedDoc)),
						"preview":  truncateRunes(trimmedDoc, 400),
					})
					sb.WriteString(fmt.Sprintf("### %s\n%s\n\n", doc.Filename, trimmedDoc))
				}
			}
		}

		openActionsCount := 0
		if includeOpen && e.store != nil && strings.TrimSpace(in.Thread.ID) != "" {
			if items, err := e.store.ListActionItems(ctx, brainstore.ActionItemFilter{
				ThreadID: in.Thread.ID,
				Limit:    25,
			}); err == nil && len(items) > 0 {
				var openLines []string
				for _, it := range items {
					if it.Status == brainstore.ActionStatusPendingOversee ||
						it.Status == brainstore.ActionStatusWatching ||
						(it.Kind == brainstore.ActionKindFollowupWatch && it.Status == brainstore.ActionStatusExecuted) {
						openActionsCount++
						openLines = append(openLines, fmt.Sprintf("- [%s · %s] %s", it.Kind, it.Status, it.Title))
					}
				}
				if len(openLines) > 0 {
					sb.WriteString("### Open Thread Action Items\n")
					sb.WriteString(strings.Join(openLines, "\n"))
					sb.WriteString("\n\n")
				}
			}
		}

		var projects []ProjectSummary
		projList := make([]map[string]any, 0)
		hasProj := false
		if includeProjects && e.bridge != nil {
			if list, err := e.bridge.ListProjects(ctx); err == nil {
				projects = list
				hasProj = true
				if len(projects) > 0 {
					sb.WriteString("### Registered Open Litchi Projects\n")
					for _, p := range projects {
						projList = append(projList, map[string]any{
							"id":       p.ID,
							"slug":     p.Slug,
							"name":     p.Name,
							"repo_url": p.RepoURL,
						})
						sb.WriteString(fmt.Sprintf("- %s (%s)", p.Slug, p.Name))
						if p.RepoURL != "" {
							sb.WriteString(": " + p.RepoURL)
						}
						sb.WriteString("\n")
					}
					sb.WriteString("\n")
				}
			}
		}

		fullContextMarkdown := strings.TrimSpace(sb.String())
		dur := time.Since(nodeStart).Milliseconds()
		summary := fmt.Sprintf("Loaded %d context doc(s), %d open item(s), %d project(s)", len(loadedFiles), openActionsCount, len(projects))
		return waveNodeOutcome{
			nodeID:         node.ID,
			status:         brainstore.NodeStatusActivated,
			contextSection: fullContextMarkdown,
			loadedProjects: projects,
			hasProjects:    hasProj,
			maxMessages:    maxMsg,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     brainstore.NodeStatusActivated,
				DurationMs: dur,
				Summary:    summary,
				Input: map[string]any{
					"requested_files":         files,
					"max_messages":            maxMsg,
					"include_open_actions":    includeOpen,
					"include_litchi_projects": includeProjects,
					"thread_id":               in.Thread.ID,
				},
				Output: map[string]any{
					"files":            loadedFiles,
					"docs":             docSummaries,
					"open_actions":     openActionsCount,
					"project_count":    len(projects),
					"projects":         projList,
					"max_messages":     maxMsg,
					"context_markdown": truncateRunes(fullContextMarkdown, 6000),
				},
			},
		}

	case workspace.NodeTypeClassifier:
		qSpecs := node.Questions()
		qInputs := make(map[string]jev.QuestionInput, len(qSpecs))
		questionMetaMap := make(map[string]any, len(qSpecs))
		for k, qs := range qSpecs {
			qi := jev.QuestionInput{
				Type:         qs.Type,
				Instructions: qs.Instructions,
				Criteria:     qs.Criteria,
			}
			if cc, ok := qs.ChoiceCriteria(); ok {
				qi.ChoiceCriteria = cc
			}
			if sc, ok := qs.ScoreCriteria(); ok {
				qi.ScoreCriteria = sc
			}
			qInputs[k] = qi
			questionMetaMap[k] = map[string]any{
				"type":         qs.Type,
				"instructions": qs.Instructions,
				"criteria":     qs.Criteria,
			}
		}

		transcript := formatThreadTranscript(in.Thread, in.Messages, maxMessagesSnap)
		var stateBuilder strings.Builder
		if strings.TrimSpace(contextSnap) != "" {
			stateBuilder.WriteString("## Operator Context\n")
			stateBuilder.WriteString(strings.TrimSpace(contextSnap))
			stateBuilder.WriteString("\n\n")
		}
		stateBuilder.WriteString(transcript)
		state := stateBuilder.String()

		clsInput := map[string]any{
			"provider":         cfgString(node.Config, "provider", jev.ProviderJev),
			"model":            cfgString(node.Config, "model", jev.DefaultModel),
			"question_count":   len(qSpecs),
			"questions":        questionMetaMap,
			"transcript":       transcript,
			"context_included": strings.TrimSpace(contextSnap) != "",
			"state_preview":    truncateRunes(state, 4000),
		}

		isDM := in.Thread.ChannelKind == "dm" || in.Thread.ChannelKind == "im"
		if len(qInputs) == 0 {
			dur := time.Since(nodeStart).Milliseconds()
			return waveNodeOutcome{
				nodeID: node.ID,
				status: brainstore.NodeStatusActivated,
				trace: brainstore.NodeTrace{
					NodeID:     node.ID,
					NodeType:   node.Type,
					Label:      label,
					Status:     brainstore.NodeStatusActivated,
					DurationMs: dur,
					Summary:    "No questions configured",
					Input:      clsInput,
					Signals:    map[string]any{},
					Output: map[string]any{
						"signals": map[string]any{},
					},
				},
			}
		}

		cfgProvider := strings.ToLower(cfgString(node.Config, "provider", jev.ProviderJev))
		res := e.runClassifier(ctx, node, in, mode, state, isDM, qInputs)
		dur := time.Since(nodeStart).Milliseconds()
		clsFallbackOnly := res.Provider == jev.ProviderHeuristic && cfgProvider == jev.ProviderAgentFallback
		summary := fmt.Sprintf("%s (%s) · conf %.2f", res.Provider, res.Model, res.Confidence)
		if clsFallbackOnly && mode == brainstore.FlowRunModeDryRun && !in.RunAgents {
			summary += " (saved agent skipped in fast dry-run; enable run_agents to test)"
		}
		return waveNodeOutcome{
			nodeID:  node.ID,
			status:  brainstore.NodeStatusActivated,
			signals: res.Signals,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     brainstore.NodeStatusActivated,
				DurationMs: dur,
				Summary:    summary,
				Input:      clsInput,
				Signals:    cloneAnyMap(res.Signals),
				Output: map[string]any{
					"provider":      res.Provider,
					"model":         res.Model,
					"fallback_only": clsFallbackOnly,
					"confidence":    res.Confidence,
					"probabilities": res.Probabilities,
					"input_tokens":  res.InputTokens,
					"output_tokens": res.OutputTokens,
					"signals":       cloneAnyMap(res.Signals),
				},
			},
		}

	case workspace.NodeTypeGate:
		allConds, anyConds := node.GateConditions()
		passed, summary, evals := EvaluateGateDetailed(allConds, anyConds, signalsSnap)
		dur := time.Since(nodeStart).Milliseconds()
		status := brainstore.NodeStatusActivated
		if !passed {
			status = brainstore.NodeStatusInhibited
		}
		return waveNodeOutcome{
			nodeID: node.ID,
			status: status,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     status,
				DurationMs: dur,
				Summary:    summary,
				Input: map[string]any{
					"signals":   cloneAnyMap(signalsSnap),
					"all_count": len(allConds),
					"any_count": len(anyConds),
				},
				Signals: extractGateReferencedSignals(allConds, anyConds, signalsSnap),
				Output: map[string]any{
					"passed":      passed,
					"evaluations": evals,
				},
			},
		}

	case workspace.NodeTypeAgent:
		agentID := cfgString(node.Config, "agent_id", "slack-twin")
		outputMode := normalizeAgentOutputMode(cfgString(node.Config, "output_mode", "structured_actions"))
		extraFiles := cfgStringSlice(node.Config, "extra_context_files")
		if extraFiles == nil {
			extraFiles = []string{}
		}
		transcript := formatThreadTranscript(in.Thread, in.Messages, maxMessagesSnap)

		var drafts []ProposedDraft
		hasParsedAgentOutput := false
		providerUsed := "heuristic_fallback"
		agentErrMsg := ""
		allowAgents := mode != brainstore.FlowRunModeDryRun || in.RunAgents

		if allowAgents && e.agentRunner != nil && e.workspace != nil && agentID != "" {
			agentSpec, err := e.workspace.GetAgent(agentID)
			if err != nil {
				agentErrMsg = fmt.Sprintf("load agent %q: %v", agentID, err)
				log.Printf("[brain-circuit] agent %s fallback: %s", agentID, agentErrMsg)
			} else if agentSpec != nil {
				sysPrompt := buildSystemPromptWithAgentDocs(e.workspace, *agentSpec, extraFiles)
				userPrompt := buildAgentSynthesisPrompt(contextSnap, transcript, signalsSnap, in.Thread, outputMode)
				rawJSON, execErr := e.agentRunner.ExecuteJSON(ctx, agents.ExecuteRequest{
					Harness:      agentSpec.Harness,
					Model:        agentSpec.Model,
					Workdir:      effectiveAgentWorkdir(agentSpec.Workdir),
					MaxTurns:     maxInt(agentSpec.MaxTurns, 1),
					Timeout:      time.Duration(maxInt(agentSpec.TimeoutSec, 90)) * time.Second,
					SystemPrompt: sysPrompt,
					UserPrompt:   userPrompt,
				}, nil)
				if execErr != nil {
					agentErrMsg = execErr.Error()
					log.Printf("[brain-circuit] agent %s (%s) execution failed, using fallback: %v", agentSpec.ID, agents.NormalizeHarness(agentSpec.Harness), execErr)
				} else {
					parsed, pErr := parseSynthesizedActions(node.ID, rawJSON, signalsSnap, in.Thread, in.Messages, outputMode)
					if pErr != nil {
						agentErrMsg = fmt.Sprintf("parse agent output: %v", pErr)
						log.Printf("[brain-circuit] agent %s (%s) JSON parse failed, using fallback: %v", agentSpec.ID, agents.NormalizeHarness(agentSpec.Harness), pErr)
					} else {
						drafts = parsed
						hasParsedAgentOutput = true
						providerUsed = agentSpec.ID + ":" + agents.NormalizeHarness(agentSpec.Harness)
					}
				}
			}
		}

		if !hasParsedAgentOutput {
			drafts = fallbackSynthesizeActions(node.ID, signalsSnap, in.Thread, in.Messages, outputMode)
		}

		kinds := make([]string, 0, len(drafts))
		for _, d := range drafts {
			kinds = append(kinds, d.Kind)
		}
		isFallbackOnly := providerUsed == "heuristic_fallback"
		summary := fmt.Sprintf("Synthesized %d action(s) [%s] via %s", len(drafts), strings.Join(kinds, ", "), providerUsed)
		if mode == brainstore.FlowRunModeDryRun && !in.RunAgents {
			summary += " (saved agent skipped in fast dry-run; enable run_agents to test)"
		} else if agentErrMsg != "" {
			summary += fmt.Sprintf(" (agent error: %s)", summarizeSnippet(agentErrMsg, 120))
		}
		dur := time.Since(nodeStart).Milliseconds()
		nodeOut := map[string]any{
			"agent_id":      agentID,
			"output_mode":   outputMode,
			"provider":      providerUsed,
			"fallback_only": isFallbackOnly,
			"draft_count":   len(drafts),
			"kinds":         kinds,
			"drafts":        serializeDraftsForTrace(drafts),
		}
		if agentErrMsg != "" {
			nodeOut["agent_error"] = agentErrMsg
		}
		return waveNodeOutcome{
			nodeID: node.ID,
			status: brainstore.NodeStatusActivated,
			drafts: drafts,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     brainstore.NodeStatusActivated,
				DurationMs: dur,
				Summary:    summary,
				Input: map[string]any{
					"agent_id":            agentID,
					"output_mode":         outputMode,
					"extra_context_files": extraFiles,
					"signals":             cloneAnyMap(signalsSnap),
					"transcript":          transcript,
				},
				Output: nodeOut,
			},
		}

	case workspace.NodeTypeLitchiWorkspace:
		projects := projectsSnap
		if len(projects) == 0 && e.bridge != nil {
			if list, err := e.bridge.ListProjects(ctx); err == nil {
				projects = list
			}
		}
		var existingWS *brainstore.ThreadWorkspace
		existingEnvID := ""
		if e.store != nil && strings.TrimSpace(in.Thread.ID) != "" {
			if ws, err := e.store.GetThreadWorkspace(ctx, in.Thread.ID); err == nil && ws != nil {
				existingWS = ws
				existingEnvID = ws.EnvironmentID
			}
		}
		transcript := formatThreadTranscript(in.Thread, in.Messages, maxMessagesSnap)
		wsInput := map[string]any{
			"project_slug":            cfgString(node.Config, "project_slug", "auto"),
			"run_mode":                cfgString(node.Config, "run_mode", "agent_run"),
			"cli_adapter":             cfgString(node.Config, "cli_adapter", "claude"),
			"reuse_thread_workspace":  cfgBool(node.Config, "reuse_thread_workspace", true),
			"existing_environment_id": existingEnvID,
			"signals":                 cloneAnyMap(signalsSnap),
			"transcript":              transcript,
		}
		var activeRunner *agents.Runner
		if mode != brainstore.FlowRunModeDryRun || in.RunAgents {
			activeRunner = e.agentRunner
		}
		draft, providerUsed, err := synthesizeWorkspaceDraft(
			ctx, node, e.workspace, activeRunner, projects, existingWS,
			contextSnap, transcript, signalsSnap, in.Thread, in.Messages,
		)
		dur := time.Since(nodeStart).Milliseconds()
		if err != nil {
			return waveNodeOutcome{
				nodeID: node.ID,
				status: brainstore.NodeStatusError,
				trace: brainstore.NodeTrace{
					NodeID:     node.ID,
					NodeType:   node.Type,
					Label:      label,
					Status:     brainstore.NodeStatusError,
					DurationMs: dur,
					Summary:    "Failed to prepare workspace plan",
					Input:      wsInput,
					Error:      err.Error(),
				},
			}
		}
		isFallbackOnly := providerUsed == "heuristic_planner" || providerUsed == "heuristic_fallback" || providerUsed == "fallback_after_error"
		wsTarget := firstNonEmpty(cfgString(draft.Payload, "project_slug", ""), cfgString(draft.Payload, "repo_url", ""), "auto")
		wsSummary := fmt.Sprintf("Workspace %s (%v) via %s", wsTarget, draft.Payload["run_mode"], providerUsed)
		if mode == brainstore.FlowRunModeDryRun && !in.RunAgents {
			wsSummary += " (saved agent skipped in fast dry-run; enable run_agents to test)"
		}
		return waveNodeOutcome{
			nodeID: node.ID,
			status: brainstore.NodeStatusActivated,
			drafts: []ProposedDraft{draft},
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     brainstore.NodeStatusActivated,
				DurationMs: dur,
				Summary:    wsSummary,
				Input:      wsInput,
				Output: map[string]any{
					"provider":               providerUsed,
					"fallback_only":          isFallbackOnly,
					"project_slug":           draft.Payload["project_slug"],
					"run_mode":               draft.Payload["run_mode"],
					"cli_adapter":            draft.Payload["cli_adapter"],
					"reuse_thread_workspace": draft.Payload["reuse_thread_workspace"],
					"draft":                  serializeDraftForTrace(draft),
				},
			},
		}

	case workspace.NodeTypeOutbox:
		defaultPolicy := strings.ToLower(cfgString(node.Config, "default_policy", brainstore.ActionPolicyOversee))
		autoRule := cfgMap(node.Config, "auto_rule")
		minConf := cfgFloat(autoRule, "min_confidence", cfgFloat(node.Config, "min_confidence", 0.90))
		maxBlast := cfgFloat(autoRule, "max_blast_radius", cfgFloat(node.Config, "max_blast_radius", 1.0))
		rule := &outboxRule{
			nodeID:         node.ID,
			defaultPolicy:  defaultPolicy,
			minConfidence:  minConf,
			maxBlastRadius: maxBlast,
		}
		dur := time.Since(nodeStart).Milliseconds()
		return waveNodeOutcome{
			nodeID: node.ID,
			status: brainstore.NodeStatusActivated,
			outbox: rule,
			trace: brainstore.NodeTrace{
				NodeID:     node.ID,
				NodeType:   node.Type,
				Label:      label,
				Status:     brainstore.NodeStatusActivated,
				DurationMs: dur,
				Summary:    fmt.Sprintf("Policy %s (min_conf=%.2f, max_blast=%.1f)", defaultPolicy, minConf, maxBlast),
				Input: map[string]any{
					"default_policy":   defaultPolicy,
					"min_confidence":   minConf,
					"max_blast_radius": maxBlast,
					"incoming_drafts":  []map[string]any{},
				},
				Output: map[string]any{
					"default_policy":     defaultPolicy,
					"min_confidence":     minConf,
					"max_blast_radius":   maxBlast,
					"dispatched_actions": []map[string]any{},
				},
			},
		}

	default:
		return waveNodeOutcome{
			nodeID: node.ID,
			status: brainstore.NodeStatusSkipped,
			trace: brainstore.NodeTrace{
				NodeID:   node.ID,
				NodeType: node.Type,
				Label:    label,
				Status:   brainstore.NodeStatusSkipped,
				Summary:  "Unsupported node type",
			},
		}
	}
}

func (e *Engine) runClassifier(
	ctx context.Context,
	node workspace.NodeSpec,
	in RunInput,
	mode string,
	state string,
	isDM bool,
	qInputs map[string]jev.QuestionInput,
) jev.ClassifyResult {
	provider := strings.ToLower(cfgString(node.Config, "provider", jev.ProviderJev))
	model := cfgString(node.Config, "model", jev.DefaultModel)
	fallbackAgentID := cfgString(node.Config, "fallback_agent_id", "planner")

	var apiKey string
	var hasKey bool
	if e.lookupSecret != nil {
		apiKey, hasKey = e.lookupSecret(ctx, "TYPESAFE_API_KEY")
	}
	if !hasKey && e.jevClient != nil && strings.TrimSpace(e.jevClient.APIKey) != "" {
		apiKey = strings.TrimSpace(e.jevClient.APIKey)
		hasKey = true
	}

	if provider != jev.ProviderAgentFallback && hasKey && e.jevClient != nil {
		res, err := e.jevClient.Classify(ctx, jev.ClassifyRequest{
			Model:     model,
			State:     state,
			Questions: qInputs,
			APIKey:    apiKey,
			BaseURL:   in.JevBaseURL,
		})
		if err == nil {
			return res
		}
	}

	// Try CLI/API Agent fallback if explicitly requested (`provider == "agent_fallback"`)
	// or if running live without a TypeSafe key when a ready harness exists.
	// Skip host CLI subprocesses in dry_run unless in.RunAgents is explicitly enabled.
	allowAgents := mode != brainstore.FlowRunModeDryRun || in.RunAgents
	if allowAgents && (provider == jev.ProviderAgentFallback || mode == brainstore.FlowRunModeLive) &&
		e.agentRunner != nil && e.workspace != nil && fallbackAgentID != "" {
		if agentSpec, err := e.workspace.GetAgent(fallbackAgentID); err == nil && agentSpec != nil {
			prompt := jev.JSONPromptForQuestions(state, qInputs)
			raw, execErr := e.agentRunner.Execute(ctx, agents.ExecuteRequest{
				Harness:      agentSpec.Harness,
				Model:        agentSpec.Model,
				Workdir:      effectiveAgentWorkdir(agentSpec.Workdir),
				MaxTurns:     1,
				Timeout:      time.Duration(maxInt(agentSpec.TimeoutSec, 45)) * time.Second,
				SystemPrompt: "Respond ONLY with valid JSON matching the requested classification schema.",
				UserPrompt:   prompt,
			})
			if execErr == nil {
				if parsed, pErr := jev.ParseClassifyJSON(raw, qInputs); pErr == nil {
					return parsed
				}
			}
		}
	}

	// Always fall back cleanly to deterministic HeuristicClassify so dry-run simulations
	// and unconfigured environments work out of the box with zero API keys.
	return jev.HeuristicClassify(state, in.Thread.MentionsSelf, isDM, qInputs)
}

// ExecuteActionItem executes the concrete external effector for an approved or auto ActionItem,
// persisting FinalPayload, Result, Status ("executed" or "failed"), and any 1:1 ThreadWorkspace.
func (e *Engine) ExecuteActionItem(
	ctx context.Context,
	item brainstore.ActionItem,
	editedPayload map[string]any,
) (*brainstore.ActionItem, *brainstore.ThreadWorkspace, error) {
	wasPreClaimed := strings.TrimSpace(item.ID) != "" && item.Status == brainstore.ActionStatusExecuting
	claimUpdatedAt := item.UpdatedAt

	newPersistCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), e.effectivePersistTimeout())
	}

	finalized := false
	defer func() {
		if wasPreClaimed && !finalized && e.store != nil {
			pCtx, pCancel := newPersistCtx()
			defer pCancel()
			fallbackItem := item
			fallbackItem.Status = brainstore.ActionStatusFailed
			fallbackItem.Result = map[string]any{
				"error": "action execution interrupted",
			}
			_, _ = e.store.FinalizeActionExecution(pCtx, fallbackItem, claimUpdatedAt)
		}
	}()

	finalPayload := cloneAnyMap(item.Payload)
	for k, v := range item.FinalPayload {
		finalPayload[k] = v
	}
	for k, v := range editedPayload {
		finalPayload[k] = v
	}
	item.FinalPayload = finalPayload

	var th *brainstore.IncomingThread
	var msgs []brainstore.ThreadMessage
	if e.store != nil && strings.TrimSpace(item.ThreadID) != "" {
		pCtx, pCancel := newPersistCtx()
		loadedTh, loadedMsgs, err := e.store.GetThreadDetail(pCtx, item.ThreadID)
		pCancel()
		if err == nil {
			th = loadedTh
			msgs = loadedMsgs
		}
	}

	var profile, threadChannelID string
	if th != nil {
		profile = th.Profile
		threadChannelID = th.ChannelID
	}
	profile = firstNonEmpty(cfgString(finalPayload, "profile", ""), profile)
	channelID := firstNonEmpty(cfgString(finalPayload, "channel_id", ""), threadChannelID)
	reactTS := firstNonEmpty(cfgString(finalPayload, "timestamp", ""), effectiveReactionTSForPtr(th, msgs))

	var result map[string]any
	var updatedWS *brainstore.ThreadWorkspace
	var execErr error
	if err := ctx.Err(); err != nil {
		execErr = err
	}

	if execErr == nil {
		switch item.Kind {
	case brainstore.ActionKindSlackReply:
		text := firstNonEmpty(
			cfgString(finalPayload, "text", ""),
			cfgString(finalPayload, "draft_text", ""),
			cfgString(finalPayload, "message", ""),
		)
		if text == "" {
			execErr = errors.New("slack_reply requires non-empty text")
			break
		}
		if e.slackClient == nil {
			execErr = errors.New("slack client is not configured")
			break
		}
		threadTS := cfgString(finalPayload, "thread_ts", "")
		if threadTS == "" && th != nil {
			threadTS = effectiveReplyThreadTS(*th)
		}

		reaction := firstNonEmpty(cfgString(finalPayload, "reaction", ""), cfgString(finalPayload, "emoji", ""))
		var normalizedReaction string
		if reaction != "" && reactTS != "" && channelID != "" && profile != "" {
			if rErr := e.slackClient.AddReaction(ctx, profile, channelID, reactTS, reaction); rErr == nil {
				normalizedReaction = brainslack.NormalizeEmoji(reaction)
			}
		}

		postedTS, err := e.slackClient.PostMessage(ctx, profile, channelID, threadTS, text)
		if err != nil {
			execErr = err
			break
		}
		if postedTS == "" {
			postedTS = fmt.Sprintf("%d.000001", time.Now().UTC().Unix())
		}

		if e.store != nil && th != nil {
			pCtx, pCancel := newPersistCtx()
			_, _ = e.store.UpsertThreadWithMessages(pCtx, brainstore.UpsertThreadInput{
				Profile:         th.Profile,
				WorkspaceID:     th.WorkspaceID,
				WorkspaceName:   th.WorkspaceName,
				ChannelID:       channelID,
				ChannelName:     th.ChannelName,
				ChannelKind:     th.ChannelKind,
				ThreadTS:        th.ThreadTS,
				IsActualThread:  th.IsActualThread,
				CaptureReason:   th.CaptureReason,
				MentionsSelf:    th.MentionsSelf,
				Permalink:       th.Permalink,
				MarkHydrated:    th.HydratedAt != nil,
				IncrementUnread: false,
				Messages: []brainstore.ThreadMessage{{
					ThreadID:     th.ID,
					Profile:      th.Profile,
					ChannelID:    channelID,
					MessageTS:    postedTS,
					ThreadTS:     firstNonEmpty(threadTS, th.ThreadTS),
					AuthorID:     "self",
					AuthorName:   "You",
					IsSelf:       true,
					RawText:      text,
					RenderedText: text,
					Source:       "brain_oversee",
					MessageTime:  time.Now().UTC(),
				}},
			})
			pCancel()
		}

		result = map[string]any{
			"channel_id": channelID,
			"thread_ts":  threadTS,
			"message_ts": postedTS,
		}
		if normalizedReaction != "" {
			result["reaction"] = normalizedReaction
		}

	case brainstore.ActionKindSlackReaction:
		if e.slackClient == nil {
			execErr = errors.New("slack client is not configured")
			break
		}
		emoji := firstNonEmpty(cfgString(finalPayload, "emoji", ""), cfgString(finalPayload, "reaction", ""))
		if emoji == "" {
			execErr = errors.New("slack_reaction requires emoji")
			break
		}
		if err := e.slackClient.AddReaction(ctx, profile, channelID, reactTS, emoji); err != nil {
			execErr = err
			break
		}
		result = map[string]any{
			"channel_id": channelID,
			"timestamp":  reactTS,
			"emoji":      brainslack.NormalizeEmoji(emoji),
		}

	case brainstore.ActionKindSlackOutreach:
		if e.slackClient == nil {
			execErr = errors.New("slack client is not configured")
			break
		}
		rawTarget := firstNonEmpty(cfgString(finalPayload, "channel_id", ""), cfgString(finalPayload, "channel", ""), channelID)
		targetChan := e.resolveOutreachChannelID(ctx, profile, rawTarget)
		text := firstNonEmpty(cfgString(finalPayload, "text", ""), cfgString(finalPayload, "message", ""))
		if targetChan == "" || text == "" {
			execErr = errors.New("slack_outreach requires target channel and text")
			break
		}
		postedTS, err := e.slackClient.PostMessage(ctx, profile, targetChan, cfgString(finalPayload, "thread_ts", ""), text)
		if err != nil {
			execErr = err
			break
		}
		result = map[string]any{
			"channel_id": targetChan,
			"message_ts": postedTS,
		}

	case brainstore.ActionKindGitHubComment:
		text := firstNonEmpty(
			cfgString(finalPayload, "text", ""),
			cfgString(finalPayload, "body", ""),
			cfgString(finalPayload, "draft_text", ""),
			cfgString(finalPayload, "message", ""),
		)
		if text == "" {
			execErr = errors.New("github_comment requires non-empty text")
			break
		}
		if e.githubClient == nil {
			execErr = errors.New("github client is not configured")
			break
		}

		repoFull := firstNonEmpty(
			cfgString(finalPayload, "repo_full_name", ""),
			cfgString(finalPayload, "repo", ""),
		)
		if ownerArg := cfgString(finalPayload, "owner", ""); ownerArg != "" && repoFull != "" && !strings.Contains(repoFull, "/") {
			repoFull = ownerArg + "/" + repoFull
		}
		if repoFull == "" && th != nil {
			repoFull = githubThreadRepoFullName(*th)
		}
		owner, repo := splitOwnerRepo(repoFull)

		number := cfgInt(finalPayload, "number", 0)
		if number <= 0 {
			number = cfgInt(finalPayload, "pr_number", 0)
		}
		if number <= 0 {
			number = cfgInt(finalPayload, "issue_number", 0)
		}
		if number <= 0 && th != nil {
			number = githubThreadNumber(*th)
		}
		if owner == "" || repo == "" || number <= 0 {
			execErr = errors.New("github_comment requires owner/repo and a positive PR/Issue number")
			break
		}

		inReplyToID := cfgInt64(finalPayload, "in_reply_to_comment_id", 0)

		apiBase := ""
		authSource := "auto"
		if e.store != nil {
			pCtx, pCancel := newPersistCtx()
			if profile != "" {
				if acct, gErr := e.store.GetGitHubAccountConfig(pCtx, profile); gErr == nil && acct != nil {
					apiBase = acct.APIBase
					if strings.TrimSpace(acct.AuthSource) != "" {
						authSource = acct.AuthSource
					}
				}
			} else if accts, lErr := e.store.ListGitHubAccountConfigs(pCtx); lErr == nil && len(accts) > 0 {
				apiBase = accts[0].APIBase
				if strings.TrimSpace(accts[0].AuthSource) != "" {
					authSource = accts[0].AuthSource
				}
			}
			pCancel()
		}

		posted, err := e.githubClient.PostComment(ctx, apiBase, authSource, owner, repo, number, text, inReplyToID)
		if err != nil {
			execErr = err
			break
		}

		if e.store != nil && th != nil {
			commentTime := posted.CreatedAt.UTC()
			if commentTime.IsZero() {
				commentTime = posted.UpdatedAt.UTC()
			}
			if commentTime.IsZero() {
				commentTime = time.Now().UTC()
			}
			isReviewReply := posted.IsReviewComment || (inReplyToID > 0 && strings.Contains(posted.HTMLURL, "#discussion_r"))
			eventKey := fmt.Sprintf("gh:issue_comment:%d", posted.ID)
			renderedText := text
			var attachments []brainstore.SlackAttachmentMeta
			if isReviewReply {
				eventKey = fmt.Sprintf("gh:review_comment:%d", posted.ID)
				if p := strings.TrimSpace(posted.Path); p != "" {
					pathLine := p
					if posted.Line > 0 {
						pathLine = fmt.Sprintf("%s:%d", p, posted.Line)
					}
					renderedText = "📄 `" + pathLine + "`\n\n" + text
				}
				attachments = []brainstore.SlackAttachmentMeta{{
					Title:   fmt.Sprintf("review_comment:%d", posted.ID),
					FromURL: strings.TrimSpace(posted.HTMLURL),
				}}
			}
			msgTS := brainstore.FormatGitHubEventTS(commentTime, eventKey)
			authorLogin := strings.TrimSpace(posted.User.Login)
			authorName := firstNonEmpty(strings.TrimSpace(posted.User.Name), authorLogin, "You")
			pCtx, pCancel := newPersistCtx()
			_, _ = e.store.UpsertThreadWithMessages(pCtx, brainstore.UpsertThreadInput{
				Source:          firstNonEmpty(th.Source, brainstore.ThreadSourceGitHub),
				Profile:         th.Profile,
				WorkspaceID:     th.WorkspaceID,
				WorkspaceName:   th.WorkspaceName,
				ChannelID:       firstNonEmpty(th.ChannelID, owner+"/"+repo),
				ChannelName:     th.ChannelName,
				ChannelKind:     th.ChannelKind,
				ThreadTS:        th.ThreadTS,
				IsActualThread:  th.IsActualThread,
				CaptureReason:   th.CaptureReason,
				MentionsSelf:    th.MentionsSelf,
				Permalink:       th.Permalink,
				GitHub:          th.GitHub,
				MarkHydrated:    th.HydratedAt != nil,
				IncrementUnread: false,
				Messages: []brainstore.ThreadMessage{{
					ThreadID:     th.ID,
					Profile:      th.Profile,
					ChannelID:    firstNonEmpty(th.ChannelID, owner+"/"+repo),
					MessageTS:    msgTS,
					ThreadTS:     th.ThreadTS,
					AuthorID:     firstNonEmpty(authorLogin, "self"),
					AuthorName:   authorName,
					IsSelf:       true,
					RawText:      renderedText,
					RenderedText: renderedText,
					Attachments:  attachments,
					Source:       "brain_oversee",
					MessageTime:  commentTime,
				}},
			})
			pCancel()
		}

		result = map[string]any{
			"repo":       owner + "/" + repo,
			"number":     number,
			"comment_id": posted.ID,
			"html_url":   posted.HTMLURL,
		}

	case brainstore.ActionKindMemoryFact:
		if e.workspace == nil {
			execErr = errors.New("brain workspace manager is not configured")
			break
		}
		fact := firstNonEmpty(
			cfgString(finalPayload, "fact", ""),
			cfgString(finalPayload, "text", ""),
			cfgString(finalPayload, "content", ""),
		)
		if fact == "" {
			execErr = errors.New("memory_fact requires non-empty fact")
			break
		}
		datePrefix := "[" + time.Now().UTC().Format("2006-01-02") + "]"
		bullet := fact
		if !strings.HasPrefix(strings.TrimSpace(bullet), "[20") {
			bullet = datePrefix + " " + bullet
		}
		if th != nil && th.Permalink != "" && !strings.Contains(bullet, th.Permalink) {
			bullet += " (" + th.Permalink + ")"
		}
		if err := e.workspace.AppendMarkdownBullet("learned_memory.md", bullet); err != nil {
			execErr = err
			break
		}
		result = map[string]any{
			"filename": "learned_memory.md",
			"bullet":   bullet,
		}

	case brainstore.ActionKindLitchiWorkspace:
		if e.bridge == nil {
			execErr = errors.New("workspace bridge is not configured")
			break
		}
		func() {
			unlockWS := e.lockThreadWorkspace(item.ThreadID)
			defer unlockWS()

			reuse := cfgBool(finalPayload, "reuse_thread_workspace", true)
			existingEnvID := cfgString(finalPayload, "existing_environment_id", "")
			existingRunID := cfgString(finalPayload, "existing_run_id", "")
			var existingProjectSlug string
			if e.store != nil && strings.TrimSpace(item.ThreadID) != "" {
				if ws, gErr := e.store.GetThreadWorkspace(ctx, item.ThreadID); gErr == nil && ws != nil {
					existingProjectSlug = strings.TrimSpace(ws.ProjectSlug)
					if existingEnvID == "" {
						existingEnvID = ws.EnvironmentID
					}
					if existingRunID == "" {
						existingRunID = ws.LastRunID
					}
				}
			}

			promptText := firstNonEmpty(cfgString(finalPayload, "prompt", ""), cfgString(finalPayload, "prompt_text", ""))
			repoURL := strings.TrimSpace(cfgString(finalPayload, "repo_url", ""))
			branch := strings.TrimSpace(cfgString(finalPayload, "branch", ""))
			prURL := strings.TrimSpace(cfgString(finalPayload, "pr_url", ""))
			fetchRef := strings.TrimSpace(cfgString(finalPayload, "fetch_ref", ""))
			headRepoURL := strings.TrimSpace(cfgString(finalPayload, "head_repo_url", ""))
			headSHA := strings.TrimSpace(cfgString(finalPayload, "head_sha", ""))

			if th != nil {
				if _, hasRepo := finalPayload["repo_url"]; !hasRepo && repoURL == "" {
					if rf := ExtractExplicitRepoForThread(*th, msgs, promptText); rf != "" {
						repoURL = "https://github.com/" + rf + ".git"
					}
				}
				if th.GitHub != nil {
					if _, hasBranch := finalPayload["branch"]; !hasBranch && branch == "" {
						branch = strings.TrimSpace(th.GitHub.HeadBranch)
					}
					if isGitHubPRThread(*th) {
						if _, hasPR := finalPayload["pr_url"]; !hasPR && prURL == "" {
							prURL = firstNonEmpty(strings.TrimSpace(th.GitHub.HTMLURL), strings.TrimSpace(th.Permalink))
						}
						if _, hasFetch := finalPayload["fetch_ref"]; !hasFetch && fetchRef == "" {
							if prNum := githubThreadNumber(*th); prNum > 0 {
								fetchRef = fmt.Sprintf("refs/pull/%d/head", prNum)
							}
						}
						if _, hasHeadURL := finalPayload["head_repo_url"]; !hasHeadURL && headRepoURL == "" {
							headRepoURL = githubPRHeadRepoURL(th.GitHub)
						}
						if _, hasHeadSHA := finalPayload["head_sha"]; !hasHeadSHA && headSHA == "" {
							headSHA = strings.TrimSpace(th.GitHub.HeadSHA)
						}
					}
				}
			}

			projectSlug := strings.TrimSpace(cfgString(finalPayload, "project_slug", ""))
			if strings.EqualFold(projectSlug, "auto") {
				projectSlug = ""
			}
			if projectSlug == "" {
				if reuse && existingEnvID != "" && existingProjectSlug != "" {
					projectSlug = existingProjectSlug
				} else if projects, pErr := e.bridge.ListProjects(ctx); pErr == nil && len(projects) > 0 {
					if repoURL != "" {
						projectSlug = MatchProjectByRepo(projects, repoURL)
					} else if th != nil {
						projectSlug = ResolveProjectSlugForThread(projects, *th, msgs)
					} else if len(projects) == 1 {
						projectSlug = firstNonEmpty(projects[0].Slug, projects[0].ID)
					}
				}
			}

			launchRes, err := e.bridge.LaunchWorkspace(ctx, WorkspaceLaunchInput{
				ThreadID:              item.ThreadID,
				ProjectSlug:           projectSlug,
				Title:                 firstNonEmpty(cfgString(finalPayload, "title", ""), item.Title),
				Prompt:                promptText,
				CLIAdapter:            firstNonEmpty(cfgString(finalPayload, "cli_adapter", ""), cfgString(finalPayload, "cli_harness", ""), "claude"),
				RunMode:               cfgString(finalPayload, "run_mode", "agent_run"),
				RepoURL:               repoURL,
				Branch:                branch,
				PRURL:                 prURL,
				FetchRef:              fetchRef,
				HeadRepoURL:           headRepoURL,
				HeadSHA:               headSHA,
				ExistingEnvironmentID: existingEnvID,
				ExistingRunID:         existingRunID,
				ReuseWorkspace:        reuse,
			})
			if err != nil {
				execErr = err
				return
			}

			if e.store != nil && strings.TrimSpace(item.ThreadID) != "" && launchRes.EnvironmentID != "" {
				pCtx, pCancel := newPersistCtx()
				ws, uErr := e.store.UpsertThreadWorkspace(pCtx, brainstore.ThreadWorkspace{
					ThreadID:      item.ThreadID,
					ProjectID:     launchRes.ProjectID,
					ProjectSlug:   launchRes.ProjectSlug,
					EnvironmentID: launchRes.EnvironmentID,
					LastRunID:     launchRes.RunID,
				})
				pCancel()
				if uErr != nil {
					execErr = uErr
					return
				}
				updatedWS = ws
			}

			result = map[string]any{
				"project_id":     launchRes.ProjectID,
				"project_slug":   launchRes.ProjectSlug,
				"environment_id": launchRes.EnvironmentID,
				"run_id":         launchRes.RunID,
				"reused":         launchRes.Reused,
				"mode":           launchRes.Mode,
			}
		}()

	case brainstore.ActionKindFollowupWatch:
		due := time.Now().UTC().Add(24 * time.Hour)
		if item.DueAt != nil && !item.DueAt.IsZero() {
			due = item.DueAt.UTC()
		}
		if dueRaw := cfgString(finalPayload, "due_at", ""); dueRaw != "" {
			if parsed, pErr := time.Parse(time.RFC3339, dueRaw); pErr == nil {
				due = parsed.UTC()
			}
		}
		item.DueAt = &due

		reaction := firstNonEmpty(cfgString(finalPayload, "reaction", ""), cfgString(finalPayload, "emoji", ""))
		if reaction != "" && e.slackClient != nil && profile != "" && channelID != "" && reactTS != "" {
			_ = e.slackClient.AddReaction(ctx, profile, channelID, reactTS, reaction)
		}
		result = map[string]any{
			"watching": true,
			"due_at":   due.Format(time.RFC3339),
			"summary":  firstNonEmpty(cfgString(finalPayload, "summary", ""), cfgString(finalPayload, "text", ""), item.Title),
		}

	case brainstore.ActionKindResolveItems:
		reason := firstNonEmpty(
			cfgString(finalPayload, "reason", ""),
			cfgString(finalPayload, "summary", ""),
			cfgString(finalPayload, "text", ""),
			"Resolved by latest thread activity",
		)
		resolvedCount := 0
		if e.store != nil && strings.TrimSpace(item.ThreadID) != "" {
			pCtx, pCancel := newPersistCtx()
			// Ensure item itself isn't in pending_oversee before sweeping prior open items on the thread.
			if !wasPreClaimed && strings.TrimSpace(item.ID) != "" {
				item.Status = brainstore.ActionStatusExecuting
				_, _ = e.store.UpdateActionItem(pCtx, item)
			}
			cnt, rErr := e.store.ResolveOpenItemsForThreadExcludingRun(pCtx, item.ThreadID, item.FlowRunID, reason)
			pCancel()
			if rErr != nil {
				execErr = rErr
				break
			}
			resolvedCount = cnt
		}
		result = map[string]any{
			"resolved_count": resolvedCount,
			"reason":         reason,
		}

	default: // ActionKindOrganize or custom kind
		result = map[string]any{
			"summary": firstNonEmpty(
				cfgString(finalPayload, "summary", ""),
				cfgString(finalPayload, "text", ""),
				cfgString(finalPayload, "note", ""),
				item.Title,
			),
		}
		}
	}

	persistFinal := func(target brainstore.ActionItem) (*brainstore.ActionItem, error) {
		if e.store == nil || strings.TrimSpace(target.ID) == "" {
			finalized = true
			return &target, nil
		}
		pCtx, pCancel := newPersistCtx()
		defer pCancel()
		if wasPreClaimed {
			saved, uErr := e.store.FinalizeActionExecution(pCtx, target, claimUpdatedAt)
			if uErr == nil || errors.Is(uErr, brainstore.ErrActionStateConflict) {
				finalized = true
			}
			return saved, uErr
		}
		saved, uErr := e.store.UpdateActionItem(pCtx, target)
		if uErr == nil {
			finalized = true
		}
		return saved, uErr
	}

	if execErr != nil {
		item.Status = brainstore.ActionStatusFailed
		item.Result = map[string]any{
			"error": execErr.Error(),
		}
		saved, uErr := persistFinal(item)
		if errors.Is(uErr, brainstore.ErrActionStateConflict) && saved != nil {
			return saved, updatedWS, uErr
		}
		if uErr == nil && saved != nil {
			return saved, updatedWS, execErr
		}
		return &item, updatedWS, execErr
	}

	item.Status = brainstore.ActionStatusExecuted
	item.Result = result
	saved, uErr := persistFinal(item)
	if uErr != nil {
		if saved != nil {
			return saved, updatedWS, uErr
		}
		return &item, updatedWS, uErr
	}
	return saved, updatedWS, nil
}

func (e *Engine) resolveOutreachChannelID(ctx context.Context, profile, rawTarget string) string {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return ""
	}
	cleanName := strings.TrimPrefix(target, "#")
	if !strings.HasPrefix(target, "#") && e.store == nil {
		return target
	}
	if e.store != nil && profile != "" {
		if chans, err := e.store.ListChannels(ctx, profile); err == nil {
			for _, ch := range chans {
				if strings.EqualFold(ch.ChannelID, target) {
					return ch.ChannelID
				}
				if strings.EqualFold(strings.TrimPrefix(ch.Name, "#"), cleanName) {
					return ch.ChannelID
				}
			}
		}
	}
	return cleanName
}

func findActivatedOutbox(
	srcID string,
	plan *DAGPlan,
	nodeStatus map[string]string,
	outboxes map[string]outboxRule,
) *outboxRule {
	visited := make(map[string]struct{})
	queue := []string{srcID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range plan.Outgoing[cur] {
			next := edge.To
			if _, seen := visited[next]; seen {
				continue
			}
			visited[next] = struct{}{}
			if nodeStatus[next] != brainstore.NodeStatusActivated {
				continue
			}
			if ob, ok := outboxes[next]; ok {
				cp := ob
				return &cp
			}
			queue = append(queue, next)
		}
	}
	return nil
}

func resolveActionPolicy(draft ProposedDraft, outbox *outboxRule) string {
	rawPolicy := strings.ToLower(strings.TrimSpace(draft.ExplicitPolicy))
	minConf := 0.90
	maxBlast := 1.0
	if outbox != nil {
		minConf = outbox.minConfidence
		maxBlast = outbox.maxBlastRadius
		if rawPolicy == "" {
			rawPolicy = outbox.defaultPolicy
		}
	}
	switch rawPolicy {
	case brainstore.ActionPolicyAuto:
		return brainstore.ActionPolicyAuto
	case "by_confidence":
		if draft.Confidence >= minConf && draft.BlastRadius <= maxBlast {
			return brainstore.ActionPolicyAuto
		}
		return brainstore.ActionPolicyOversee
	default:
		return brainstore.ActionPolicyOversee
	}
}

func anyNodeActivatedExceptTrigger(traces []brainstore.NodeTrace) bool {
	for _, tr := range traces {
		if tr.NodeType == workspace.NodeTypeTrigger || tr.NodeType == workspace.NodeTypeContext || tr.NodeType == workspace.NodeTypeClassifier {
			continue
		}
		if tr.Status == brainstore.NodeStatusActivated {
			return true
		}
	}
	return false
}

func extractGateReferencedSignals(all, anyConds []workspace.GateCondition, signals map[string]any) map[string]any {
	if len(signals) == 0 {
		return nil
	}
	out := make(map[string]any)
	for _, c := range all {
		if v, ok := signals[c.Signal]; ok {
			out[c.Signal] = v
		}
	}
	for _, c := range anyConds {
		if v, ok := signals[c.Signal]; ok {
			out[c.Signal] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func effectiveReactionTSForPtr(th *brainstore.IncomingThread, msgs []brainstore.ThreadMessage) string {
	if th == nil {
		if len(msgs) > 0 {
			return strings.TrimSpace(msgs[len(msgs)-1].MessageTS)
		}
		return ""
	}
	return effectiveReactionTS(*th, msgs)
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func serializeDraftForTrace(d ProposedDraft) map[string]any {
	return map[string]any{
		"source_node_id": d.SourceNodeID,
		"kind":           d.Kind,
		"title":          d.Title,
		"rationale":      d.Rationale,
		"confidence":     d.Confidence,
		"blast_radius":   d.BlastRadius,
		"payload":        cloneAnyMap(d.Payload),
	}
}

func serializeDraftsForTrace(drafts []ProposedDraft) []map[string]any {
	out := make([]map[string]any, 0, len(drafts))
	for _, d := range drafts {
		out = append(out, serializeDraftForTrace(d))
	}
	return out
}

func (e *Engine) lockThreadWorkspace(threadID string) func() {
	key := strings.TrimSpace(threadID)
	if key == "" || e == nil {
		return func() {}
	}
	e.threadWSMu.Lock()
	if e.threadWSLocks == nil {
		e.threadWSLocks = make(map[string]*sync.Mutex)
	}
	lk, ok := e.threadWSLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		e.threadWSLocks[key] = lk
	}
	e.threadWSMu.Unlock()
	lk.Lock()
	return lk.Unlock
}
