package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type fakeServerWorkspaceBridge struct {
	mu           sync.Mutex
	projects     []circuit.ProjectSummary
	noProjects   bool
	launches     []circuit.WorkspaceLaunchInput
	destroyedIDs []string
	statuses     map[string]circuit.WorkspaceLiveStatus
}

func (b *fakeServerWorkspaceBridge) ListProjects(_ context.Context) ([]circuit.ProjectSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.noProjects {
		return []circuit.ProjectSummary{}, nil
	}
	if len(b.projects) > 0 {
		return append([]circuit.ProjectSummary(nil), b.projects...), nil
	}
	return []circuit.ProjectSummary{
		{
			ID:      "proj_core",
			Slug:    "litchi-core",
			Name:    "Open Litchi Core",
			RepoURL: "https://github.com/prometeucorp/open-litchi.git",
		},
	}, nil
}

func (b *fakeServerWorkspaceBridge) DestroyWorkspace(_ context.Context, environmentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.TrimSpace(environmentID) != "" {
		b.destroyedIDs = append(b.destroyedIDs, strings.TrimSpace(environmentID))
	}
	for tid, st := range b.statuses {
		if st.EnvironmentID == strings.TrimSpace(environmentID) {
			delete(b.statuses, tid)
		}
	}
	return nil
}

func (b *fakeServerWorkspaceBridge) InspectWorkspaces(_ context.Context, links []circuit.WorkspaceLinkRef) (map[string]circuit.WorkspaceLiveStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]circuit.WorkspaceLiveStatus, len(links))
	for _, l := range links {
		if b.statuses != nil {
			if st, ok := b.statuses[l.ThreadID]; ok && (st.EnvironmentID == "" || st.EnvironmentID == l.EnvironmentID) {
				if st.ThreadID == "" {
					st.ThreadID = l.ThreadID
				}
				out[l.ThreadID] = st
				continue
			}
		}
		slug := l.ProjectSlug
		if slug == "" || slug == "auto" {
			slug = "litchi-core"
		}
		phase := "running"
		runState := "running"
		if l.RunID == "" {
			phase = "environment_ready"
			runState = ""
		}
		out[l.ThreadID] = circuit.WorkspaceLiveStatus{
			ThreadID:         l.ThreadID,
			ProjectID:        firstNonEmptyTest(l.ProjectID, "proj_core"),
			ProjectSlug:      slug,
			EnvironmentID:    l.EnvironmentID,
			EnvironmentState: "running",
			RunID:            l.RunID,
			RunState:         runState,
			CLIAdapter:       "claude-code",
			Phase:            phase,
			IsActive:         true,
			IsWorking:        phase == "running",
		}
	}
	return out, nil
}

func firstNonEmptyTest(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (b *fakeServerWorkspaceBridge) LaunchWorkspace(_ context.Context, in circuit.WorkspaceLaunchInput) (*circuit.WorkspaceLaunchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.launches = append(b.launches, in)
	if in.ReuseWorkspace && in.ExistingEnvironmentID != "" {
		return &circuit.WorkspaceLaunchResult{
			ProjectID:     "proj_core",
			ProjectSlug:   "litchi-core",
			EnvironmentID: in.ExistingEnvironmentID,
			RunID:         "run_reused_2",
			Reused:        true,
			Mode:          "followup_message",
		}, nil
	}
	return &circuit.WorkspaceLaunchResult{
		ProjectID:     "proj_core",
		ProjectSlug:   "litchi-core",
		EnvironmentID: "env_1to1_abc",
		RunID:         "run_1to1_1",
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func TestBrainCircuitRESTContractsOverseeCalibrationAndLiveHook(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := tmpDir + "/custom-brain"

	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{}
	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        brainDir,
		WorkspaceBridge: bridge,
		SlackClient:     slackCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	serveJSON := func(method, path string, reqBody any, wantStatus int, dst any) {
		t.Helper()
		var body *bytes.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, mErr)
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, body)
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		if dst != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("decode %s %s response (%s): %v", method, path, rec.Body.String(), err)
			}
		}
	}

	// 1. GET & PATCH /api/v1/brain/config
	var cfgResp brainserver.BrainConfigResponse
	serveJSON(http.MethodGet, "/api/v1/brain/config", nil, http.StatusOK, &cfgResp)
	if cfgResp.LiveEnabled {
		t.Fatalf("expected live_enabled=false on initial boot")
	}
	if cfgResp.BrainDir != brainDir || len(cfgResp.Harnesses) != 3 {
		t.Fatalf("unexpected initial brain config: %+v", cfgResp)
	}

	// 2. GET / PUT / DELETE Context Docs & Agents & Flows
	var ctxList struct {
		Docs []struct {
			Filename string `json:"filename"`
			Content  string `json:"content"`
		} `json:"docs"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/context", nil, http.StatusOK, &ctxList)
	if len(ctxList.Docs) < 6 {
		t.Fatalf("expected >=6 starter context docs, got %d", len(ctxList.Docs))
	}
	serveJSON(http.MethodPut, "/api/v1/brain/context/custom_notes.md", map[string]any{
		"content": "# Custom Notes\n\n- Always verify p99 latency.\n",
	}, http.StatusOK, nil)
	serveJSON(http.MethodDelete, "/api/v1/brain/context/custom_notes.md", nil, http.StatusOK, nil)

	var agentsList struct {
		Agents []struct {
			ID string `json:"id"`
		} `json:"agents"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/agents", nil, http.StatusOK, &agentsList)
	if len(agentsList.Agents) < 2 {
		t.Fatalf("expected >=2 starter agents, got %d", len(agentsList.Agents))
	}
	serveJSON(http.MethodPut, "/api/v1/brain/agents/reviewer", map[string]any{
		"raw_yaml": "id: reviewer\nname: PR Reviewer\nharness: claude\nsystem_prompt: Review PRs.\n",
	}, http.StatusOK, nil)
	serveJSON(http.MethodDelete, "/api/v1/brain/agents/reviewer", nil, http.StatusOK, nil)

	var flowsList struct {
		Flows []struct {
			ID       string `json:"id"`
			Priority int    `json:"priority"`
			RawYAML  string `json:"raw_yaml"`
		} `json:"flows"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/flows", nil, http.StatusOK, &flowsList)
	if len(flowsList.Flows) < 2 || flowsList.Flows[0].Priority > flowsList.Flows[1].Priority {
		t.Fatalf("expected prioritized starter flows, got %+v", flowsList.Flows)
	}

	// Reject cyclic flow creation with 400 Bad Request.
	serveJSON(http.MethodPost, "/api/v1/brain/flows", map[string]any{
		"raw_yaml": `id: bad-cycle
name: Cyclic
enabled: true
priority: 50
nodes:
  - id: a
    type: gate
    label: A
  - id: b
    type: gate
    label: B
edges:
  - { id: e1, from: a, to: b }
  - { id: e2, from: b, to: a }
`,
	}, http.StatusBadRequest, nil)

	// 3. POST /api/v1/brain/flows/simulate works out-of-the-box even before any threads exist,
	//    and accepts optional run_agents flag (default false).
	var emptySim struct {
		Run             brainstore.FlowRun      `json:"run"`
		ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/flows/simulate", map[string]any{
		"flow_id":    "90-default-triage",
		"run_agents": false,
	}, http.StatusOK, &emptySim)
	if emptySim.Run.Mode != "dry_run" || len(emptySim.Run.NodeTraces) == 0 {
		t.Fatalf("unexpected empty-DB dry-run simulation result: %+v", emptySim)
	}

	// 3b. POST /api/v1/brain/flows/simulate with custom free-text test_input takes precedence,
	//     sets trigger_source="simulate_custom", and evaluates the exact channel/text/mention fields.
	var customSim struct {
		Run             brainstore.FlowRun      `json:"run"`
		ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/flows/simulate", map[string]any{
		"flow_id": "10-incidents",
		"test_input": map[string]any{
			"channel_name":  "#incidents",
			"channel_kind":  "public_channel",
			"author_name":   "Marina",
			"text":          "Erro 502 no checkout em produção em litchi-core, precisamos investigar o bug no código!",
			"mentions_self": true,
		},
	}, http.StatusOK, &customSim)
	if customSim.Run.Mode != "dry_run" || customSim.Run.TriggerSource != "simulate_custom" {
		t.Fatalf("expected dry_run + trigger_source=simulate_custom, got mode=%q source=%q", customSim.Run.Mode, customSim.Run.TriggerSource)
	}
	if len(customSim.ProposedActions) == 0 {
		t.Fatalf("expected proposed_actions for custom #incidents 502 simulation, got 0")
	}

	// Verify non-matching channel in test_input inhibits 10-incidents trigger cleanly.
	var inhibitedCustomSim struct {
		Run             brainstore.FlowRun      `json:"run"`
		ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/flows/simulate", map[string]any{
		"flow_id": "10-incidents",
		"test_input": map[string]any{
			"channel_name":  "#random-watercooler",
			"channel_kind":  "public_channel",
			"text":          "Bom dia pessoal!",
			"mentions_self": false,
		},
	}, http.StatusOK, &inhibitedCustomSim)
	if inhibitedCustomSim.Run.Status != "inhibited" || len(inhibitedCustomSim.ProposedActions) != 0 {
		t.Fatalf("expected #random-watercooler to inhibit 10-incidents trigger, got run=%+v actions=%d", inhibitedCustomSim.Run, len(inhibitedCustomSim.ProposedActions))
	}

	// 4. Seed a real thread, process it live, verify Oversee approve/reject + calibration_rules.md + 1:1 workspace reuse.
	ctx := context.Background()
	upRes, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_INC",
		ChannelName:    "incidents",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734500000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734500000.000100",
				ThreadTS:     "1734500000.000100",
				AuthorID:     "U_CARLOS",
				AuthorName:   "Carlos",
				RenderedText: "Incidente P0 em litchi-core: panic e erro 500 no endpoint de webhook, precisamos debuggar e subir fix no código!",
				MessageTime:  time.Now().UTC(),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	thID := upRes.Thread.ID

	var procResp struct {
		Run     brainstore.FlowRun      `json:"run"`
		Actions []brainstore.ActionItem `json:"actions"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/threads/"+thID+"/process", map[string]any{}, http.StatusOK, &procResp)
	if procResp.Run.FlowID != "10-incidents" {
		t.Fatalf("expected priority-10 flow 10-incidents to claim #incidents thread, got %s", procResp.Run.FlowID)
	}
	if len(procResp.Actions) < 2 {
		t.Fatalf("expected oversee actions (reply + workspace), got %+v", procResp.Actions)
	}

	// Verify GET /api/v1/brain/threads carries pending_oversee_count, brain_status, and pending_oversee_total.
	var listThreadsResp struct {
		Threads []struct {
			ID                  string `json:"id"`
			PendingOverseeCount int    `json:"pending_oversee_count"`
			BrainStatus         string `json:"brain_status"`
		} `json:"threads"`
		PendingOverseeTotal int `json:"pending_oversee_total"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/threads?kind=oversee", nil, http.StatusOK, &listThreadsResp)
	if len(listThreadsResp.Threads) != 1 ||
		listThreadsResp.Threads[0].PendingOverseeCount != len(procResp.Actions) ||
		listThreadsResp.Threads[0].BrainStatus != "pending_oversee" ||
		listThreadsResp.PendingOverseeTotal != len(procResp.Actions) {
		t.Fatalf("unexpected GET /api/v1/brain/threads?kind=oversee response: %+v", listThreadsResp)
	}

	var wsActionID, otherActionID string
	for _, a := range procResp.Actions {
		if a.Kind == brainstore.ActionKindLitchiWorkspace {
			wsActionID = a.ID
		} else {
			otherActionID = a.ID
		}
	}
	if wsActionID == "" || otherActionID == "" {
		t.Fatalf("expected both litchi_workspace and companion action, got %+v", procResp.Actions)
	}

	// Approve litchi_workspace with edited prompt + calibration note + append_rule=true.
	var approveResp struct {
		Action              brainstore.ActionItem       `json:"action"`
		Workspace           *brainstore.ThreadWorkspace `json:"workspace"`
		CalibrationCase     *brainstore.CalibrationCase `json:"calibration_case"`
		PendingOverseeTotal int                         `json:"pending_oversee_total"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+wsActionID+"/approve", map[string]any{
		"payload": map[string]any{
			"project_slug": "litchi-core",
			"prompt":       "Reproduce webhook panic with nil header and add unit test",
			"cli_adapter":  "claude",
		},
		"calibration_note": "Always require a regression unit test in incident workspace prompts",
		"append_rule":      true,
	}, http.StatusOK, &approveResp)
	if approveResp.Action.Status != "executed" || approveResp.Workspace == nil || approveResp.Workspace.EnvironmentID != "env_1to1_abc" {
		t.Fatalf("unexpected approve response: %+v", approveResp)
	}
	if approveResp.CalibrationCase == nil || approveResp.CalibrationCase.Verdict != "edited" {
		t.Fatalf("expected calibration_case verdict=edited on edited approval, got %+v", approveResp.CalibrationCase)
	}

	// Re-approving an already-executed action MUST return 200 OK idempotently without re-running WorkspaceBridge!
	bridge.mu.Lock()
	launchesBeforeIdempotent := len(bridge.launches)
	bridge.mu.Unlock()
	var idempotentApprove struct {
		Action          brainstore.ActionItem       `json:"action"`
		Workspace       *brainstore.ThreadWorkspace `json:"workspace"`
		CalibrationCase *brainstore.CalibrationCase `json:"calibration_case"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+wsActionID+"/approve", map[string]any{}, http.StatusOK, &idempotentApprove)
	bridge.mu.Lock()
	launchesAfterIdempotent := len(bridge.launches)
	bridge.mu.Unlock()
	if launchesAfterIdempotent != launchesBeforeIdempotent {
		t.Fatalf("expected idempotent re-approve of executed action to run 0 effectors, launches went %d -> %d", launchesBeforeIdempotent, launchesAfterIdempotent)
	}
	if idempotentApprove.Action.Status != "executed" || idempotentApprove.Workspace == nil || idempotentApprove.CalibrationCase != nil {
		t.Fatalf("unexpected idempotent approve payload: %+v", idempotentApprove)
	}

	// Rejecting an already-executed action MUST return 409 Conflict!
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+wsActionID+"/reject", map[string]any{
		"reason": "Too late",
	}, http.StatusConflict, nil)

	// Reject companion action with append_rule=true.
	var rejectResp struct {
		Action              brainstore.ActionItem       `json:"action"`
		CalibrationCase     *brainstore.CalibrationCase `json:"calibration_case"`
		PendingOverseeTotal int                         `json:"pending_oversee_total"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+otherActionID+"/reject", map[string]any{
		"reason":      "Do not post automated reply in #incidents before confirming root cause",
		"append_rule": true,
	}, http.StatusOK, &rejectResp)
	if rejectResp.Action.Status != "rejected" || rejectResp.CalibrationCase == nil || rejectResp.PendingOverseeTotal != 0 {
		t.Fatalf("unexpected reject response: %+v", rejectResp)
	}

	// Approving or re-rejecting an already-rejected action MUST return 409 Conflict!
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+otherActionID+"/approve", map[string]any{}, http.StatusConflict, nil)
	serveJSON(http.MethodPost, "/api/v1/brain/actions/"+otherActionID+"/reject", map[string]any{"reason": "dup"}, http.StatusConflict, nil)

	// Verify calibration_rules.md received BOTH rules!
	calDoc, err := mod.Workspace().GetContextDoc("calibration_rules.md")
	if err != nil {
		t.Fatalf("read calibration_rules.md: %v", err)
	}
	if !strings.Contains(calDoc.Content, "Always require a regression unit test") ||
		!strings.Contains(calDoc.Content, "Do not post automated reply in #incidents") {
		t.Fatalf("expected calibration_rules.md to include both appended rules, got:\n%s", calDoc.Content)
	}

	// Verify GET /api/v1/brain/threads/{id} now reports active_workspace + linked_environment_id + latest_run + workspace!
	var detailResp struct {
		Thread struct {
			BrainStatus         string `json:"brain_status"`
			LinkedEnvironmentID string `json:"linked_environment_id"`
			LinkedProjectSlug   string `json:"linked_project_slug"`
		} `json:"thread"`
		LatestRun *brainstore.FlowRun         `json:"latest_run"`
		Actions   []brainstore.ActionItem     `json:"actions"`
		Workspace *brainstore.ThreadWorkspace `json:"workspace"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/threads/"+thID, nil, http.StatusOK, &detailResp)
	if detailResp.Thread.BrainStatus != "active_workspace" ||
		detailResp.Thread.LinkedEnvironmentID != "env_1to1_abc" ||
		detailResp.Thread.LinkedProjectSlug != "litchi-core" ||
		detailResp.LatestRun == nil ||
		detailResp.Workspace == nil {
		t.Fatalf("unexpected thread detail after workspace approval: %+v", detailResp)
	}

	// Replay calibration case via POST /api/v1/brain/flows/simulate, then DELETE calibration case.
	var replaySim struct {
		Run brainstore.FlowRun `json:"run"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/flows/simulate", map[string]any{
		"flow_id":             "10-incidents",
		"calibration_case_id": rejectResp.CalibrationCase.ID,
	}, http.StatusOK, &replaySim)
	if replaySim.Run.TriggerSource != "calibration_replay" {
		t.Fatalf("expected trigger_source=calibration_replay, got %q", replaySim.Run.TriggerSource)
	}
	serveJSON(http.MethodDelete, "/api/v1/brain/calibration-cases/"+rejectResp.CalibrationCase.ID, nil, http.StatusOK, nil)

	// 4b. GET /api/v1/brain/runs & GET /api/v1/brain/runs/{id} (both dry_run reconstructed actions and live persisted actions)
	var runsList struct {
		Runs []brainstore.FlowRun `json:"runs"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/runs?flow_id=10-incidents&limit=10", nil, http.StatusOK, &runsList)
	if len(runsList.Runs) < 2 {
		t.Fatalf("expected >=2 runs for flow_id=10-incidents, got %d", len(runsList.Runs))
	}

	var dryRunDetail struct {
		Run     brainstore.FlowRun      `json:"run"`
		Actions []brainstore.ActionItem `json:"actions"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/runs/"+customSim.Run.ID, nil, http.StatusOK, &dryRunDetail)
	if dryRunDetail.Run.ID != customSim.Run.ID || len(dryRunDetail.Actions) != len(customSim.ProposedActions) {
		t.Fatalf("expected GET /api/v1/brain/runs/{dry_run_id} to reconstruct %d proposed actions, got %d", len(customSim.ProposedActions), len(dryRunDetail.Actions))
	}
	// Verify rich NodeTrace.Input and Gate evaluations are returned over HTTP.
	sawGateEvaluations := false
	for _, tr := range dryRunDetail.Run.NodeTraces {
		if len(tr.Input) == 0 {
			t.Fatalf("expected non-empty NodeTrace.Input on node %s (%s)", tr.NodeID, tr.NodeType)
		}
		if tr.NodeType == "gate" {
			if evals, ok := tr.Output["evaluations"].([]any); ok && len(evals) > 0 {
				sawGateEvaluations = true
			}
		}
	}
	if !sawGateEvaluations {
		t.Fatalf("expected gate evaluations in GET /api/v1/brain/runs/{id} trace output")
	}

	var liveRunDetail struct {
		Run     brainstore.FlowRun      `json:"run"`
		Actions []brainstore.ActionItem `json:"actions"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/runs/"+procResp.Run.ID, nil, http.StatusOK, &liveRunDetail)
	if liveRunDetail.Run.ID != procResp.Run.ID || len(liveRunDetail.Actions) != len(procResp.Actions) {
		t.Fatalf("expected GET /api/v1/brain/runs/{live_run_id} to return %d persisted actions, got %d", len(procResp.Actions), len(liveRunDetail.Actions))
	}
	serveJSON(http.MethodGet, "/api/v1/brain/runs/fr_nonexistent", nil, http.StatusNotFound, nil)

	// 5. Live Brain OnThreadUpsert rules:
	//    Enable live_enabled=true via PATCH /api/v1/brain/config.
	serveJSON(http.MethodPatch, "/api/v1/brain/config", map[string]any{
		"live_enabled": true,
	}, http.StatusOK, &cfgResp)
	if !cfgResp.LiveEnabled {
		t.Fatalf("expected live_enabled=true after PATCH")
	}

	subCh, unsub := mod.Broker().Subscribe()
	defer unsub()

	// Seed a DM thread and verify stage="sync" does NOT auto-trigger Live Brain,
	// whereas stage="hydrated" DOES auto-trigger Live Brain once!
	dmUp, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "D_BOB",
		ChannelName:    "bob",
		ChannelKind:    "dm",
		ThreadTS:       "1734500500.000100",
		IsActualThread: false,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734500500.000100",
				AuthorID:     "U_BOB",
				AuthorName:   "Bob",
				RenderedText: "Consegue revisar a decisão de arquitetura do serviço de billing hoje?",
				MessageTime:  time.Now().UTC(),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed DM thread: %v", err)
	}

	// Trigger OnThreadUpsert(stage="hydrated") via POST /api/v1/brain/threads/{id}/hydrate
	// and verify Live Brain executes asynchronously and publishes flow_run over Broker!
	hydrateUp, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-backend",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734300000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734300020.000200",
				ThreadTS:     "1734300000.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RenderedText: "Hey check staging deploy error",
				MessageTime:  time.Now().UTC(),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed hydrate thread: %v", err)
	}

	serveJSON(http.MethodPost, "/api/v1/brain/threads/"+hydrateUp.Thread.ID+"/hydrate", nil, http.StatusOK, nil)

	sawLiveFlowRun := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case env := <-subCh:
			if env.Kind == "flow_run" && env.FlowRun != nil && env.FlowRun.ThreadID == hydrateUp.Thread.ID && env.FlowRun.Mode == "live" {
				sawLiveFlowRun = true
			}
		case <-time.After(25 * time.Millisecond):
		}
		if sawLiveFlowRun {
			break
		}
	}
	if !sawLiveFlowRun {
		t.Fatalf("expected Live Brain hook on stage=hydrated to publish flow_run(mode=live)")
	}
	_ = dmUp
}

func TestOverseePrePaginationFailedActionsAndRetry(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{}
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        tmpDir + "/brain",
		WorkspaceBridge: bridge,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	// Seed an older thread WITH a failed action item and 3 newer noise threads WITHOUT actions.
	// Pre-pagination SQL filtering (`?kind=oversee&limit=1`) MUST find the failed-action thread
	// on page 1 with has_more=false and failed_action_count=1!
	base := time.Now().UTC().Add(-10 * time.Minute)
	failedThRes, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734100000.000100",
		IsActualThread: true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734100000.000100",
			ThreadTS:     "1734100000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Older thread needing retry",
			MessageTime:  base,
		}},
	})
	if err != nil {
		t.Fatalf("seed failed-action thread: %v", err)
	}

	for i := 0; i < 3; i++ {
		ts := "1734200000.000" + string(rune('1'+i)) + "00"
		if _, nErr := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
			Profile:        "T_CAPIM",
			WorkspaceID:    "T_CAPIM",
			WorkspaceName:  "Capim",
			ChannelID:      "C_NOISE",
			ChannelName:    "random",
			ChannelKind:    "public_channel",
			ThreadTS:       ts,
			IsActualThread: true,
			MarkHydrated:   true,
			Messages: []brainstore.ThreadMessage{{
				MessageTS:    ts,
				ThreadTS:     ts,
				AuthorID:     "U_BOB",
				AuthorName:   "Bob",
				RenderedText: "Newer noise thread",
				MessageTime:  base.Add(time.Duration(i+1) * time.Minute),
			}},
		}); nErr != nil {
			t.Fatalf("seed noise thread %d: %v", i, nErr)
		}
	}

	failedItem, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: failedThRes.Thread.ID,
		Kind:     brainstore.ActionKindMemoryFact,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusFailed,
		Title:    "Save incident lesson",
		Payload: map[string]any{
			"fact": "Original fact",
		},
		FinalPayload: map[string]any{
			"fact": "Operator edited fact preserved on retry",
		},
		Result: map[string]any{
			"error": "transient disk error",
		},
	})
	if err != nil {
		t.Fatalf("insert failed action item: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads?kind=oversee&limit=1", nil)
	rec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/brain/threads?kind=oversee&limit=1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Threads []struct {
			ID                  string `json:"id"`
			PendingOverseeCount int    `json:"pending_oversee_count"`
			FailedActionCount   int    `json:"failed_action_count"`
			BrainStatus         string `json:"brain_status"`
		} `json:"threads"`
		HasMore bool `json:"has_more"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode oversee list: %v", err)
	}
	if len(listResp.Threads) != 1 || listResp.Threads[0].ID != failedThRes.Thread.ID {
		t.Fatalf("expected pre-pagination ?kind=oversee&limit=1 to return older failed thread, got %+v", listResp)
	}
	if listResp.HasMore {
		t.Fatalf("expected has_more=false when exactly 1 oversee thread exists, got true")
	}
	if listResp.Threads[0].FailedActionCount != 1 || listResp.Threads[0].BrainStatus != "failed" {
		t.Fatalf("expected failed_action_count=1 and brain_status=failed, got %+v", listResp.Threads[0])
	}

	// Retry the failed action via POST /api/v1/brain/actions/{id}/approve with empty body:
	// MUST transition failed -> executing -> executed and preserve FinalPayload!
	retryReq := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+failedItem.ID+"/approve", bytes.NewReader([]byte(`{}`)))
	retryReq.Header.Set("Content-Type", "application/json")
	retryRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("retry approve failed action status=%d body=%s", retryRec.Code, retryRec.Body.String())
	}
	memDoc, err := mod.Workspace().GetContextDoc("learned_memory.md")
	if err != nil {
		t.Fatalf("read learned_memory.md: %v", err)
	}
	if !strings.Contains(memDoc.Content, "Operator edited fact preserved on retry") {
		t.Fatalf("expected retry to preserve prior FinalPayload edit in learned_memory.md, got:\n%s", memDoc.Content)
	}

	// Verify DELETE /api/v1/brain/threads returns pending_oversee_total=0 after clearing threads & actions!
	_, _ = mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: failedThRes.Thread.ID,
		Kind:     brainstore.ActionKindMemoryFact,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Pending before clear",
		Payload:  map[string]any{"fact": "Temp"},
	})
	clearReq := httptest.NewRequest(http.MethodDelete, "/api/v1/brain/threads", nil)
	clearRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/brain/threads status=%d body=%s", clearRec.Code, clearRec.Body.String())
	}
	var clearBody map[string]any
	if err := json.Unmarshal(clearRec.Body.Bytes(), &clearBody); err != nil {
		t.Fatalf("decode clear threads response: %v", err)
	}
	if _, hasKey := clearBody["pending_oversee_total"]; !hasKey || clearBody["pending_oversee_total"] != float64(0) {
		t.Fatalf("expected pending_oversee_total=0 in DELETE /api/v1/brain/threads response, got %+v", clearBody)
	}
}

func TestConcurrentProcessThreadSerializesFlowAndWorkspace(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{}
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        tmpDir + "/brain",
		WorkspaceBridge: bridge,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	// Create an auto-dispatch workspace flow so concurrent live executions immediately launch/reuse workspace.
	autoFlowYAML := `id: auto-ws-serial
name: Auto Workspace Serial
enabled: true
priority: 1
nodes:
  - id: n_trg
    type: trigger
    label: Trigger
  - id: n_ws
    type: litchi_workspace
    label: Workspace
    config:
      project_slug: litchi-core
      reuse_thread_workspace: true
      execution_policy: auto
  - id: n_out
    type: outbox
    label: Outbox
    config:
      default_policy: auto
edges:
  - { id: e1, from: n_trg, to: n_ws }
  - { id: e2, from: n_ws, to: n_out }
`
	if _, err := mod.Workspace().PutFlowYAML("auto-ws-serial", autoFlowYAML); err != nil {
		t.Fatalf("put auto flow: %v", err)
	}

	upRes, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734900000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734900000.000100",
			ThreadTS:     "1734900000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Concurrent live flow execution test",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	const workers = 3
	var wg sync.WaitGroup
	codes := make([]int, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/"+upRes.Thread.ID+"/process", bytes.NewReader([]byte(`{"flow_id":"auto-ws-serial"}`)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.Handler().ServeHTTP(rec, req)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("worker %d status=%d, want 200", i, c)
		}
	}

	bridge.mu.Lock()
	launches := append([]circuit.WorkspaceLaunchInput(nil), bridge.launches...)
	bridge.mu.Unlock()
	if len(launches) != workers {
		t.Fatalf("expected %d serialized launches, got %d", workers, len(launches))
	}
	newCreates := 0
	reuses := 0
	for _, l := range launches {
		if l.ExistingEnvironmentID == "" {
			newCreates++
		} else if l.ExistingEnvironmentID == "env_1to1_abc" && l.ReuseWorkspace {
			reuses++
		}
	}
	if newCreates != 1 || reuses != workers-1 {
		t.Fatalf("expected strictly 1 initial creation and %d 1:1 reuses under lockThreadFlow, got new=%d reuses=%d", workers-1, newCreates, reuses)
	}
}

type cancellableServerBridge struct {
	mu          sync.Mutex
	blockOnCtx  bool
	enteredCh   chan struct{}
	launchCount int
}

func (b *cancellableServerBridge) ListProjects(_ context.Context) ([]circuit.ProjectSummary, error) {
	return []circuit.ProjectSummary{{ID: "proj_core", Slug: "litchi-core", Name: "Open Litchi Core"}}, nil
}

func (b *cancellableServerBridge) InspectWorkspaces(_ context.Context, links []circuit.WorkspaceLinkRef) (map[string]circuit.WorkspaceLiveStatus, error) {
	out := make(map[string]circuit.WorkspaceLiveStatus, len(links))
	for _, l := range links {
		out[l.ThreadID] = circuit.WorkspaceLiveStatus{
			ThreadID:         l.ThreadID,
			ProjectID:        "proj_core",
			ProjectSlug:      "litchi-core",
			EnvironmentID:    l.EnvironmentID,
			EnvironmentState: "running",
			RunID:            l.RunID,
			RunState:         "running",
			Phase:            "running",
			IsActive:         true,
			IsWorking:        true,
		}
	}
	return out, nil
}

func (b *cancellableServerBridge) DestroyWorkspace(_ context.Context, _ string) error {
	return nil
}

func (b *cancellableServerBridge) LaunchWorkspace(ctx context.Context, _ circuit.WorkspaceLaunchInput) (*circuit.WorkspaceLaunchResult, error) {
	b.mu.Lock()
	block := b.blockOnCtx
	b.launchCount++
	b.mu.Unlock()
	if block {
		select {
		case b.enteredCh <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &circuit.WorkspaceLaunchResult{
		ProjectID:     "proj_core",
		ProjectSlug:   "litchi-core",
		EnvironmentID: "env_retry_ok",
		RunID:         "run_retry_ok",
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func TestCanceledApprovalDoesNotStayStuckAndStartupRecoversInterruptedActions(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	// Pre-seed a leftover 'executing' row before Attach to verify startup recovery!
	preBS, err := brainstore.New(st)
	if err != nil {
		t.Fatalf("new pre-attach brainstore: %v", err)
	}
	stuckBootItem, err := preBS.InsertActionItem(context.Background(), brainstore.ActionItem{
		Kind:    brainstore.ActionKindMemoryFact,
		Policy:  brainstore.ActionPolicyOversee,
		Status:  brainstore.ActionStatusExecuting,
		Title:   "Leftover executing from crash",
		Payload: map[string]any{"fact": "Crash recovery test"},
	})
	if err != nil {
		t.Fatalf("insert leftover executing item: %v", err)
	}

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &cancellableServerBridge{
		blockOnCtx: true,
		enteredCh:  make(chan struct{}, 2),
	}
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        tmpDir + "/brain",
		WorkspaceBridge: bridge,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	// 1. Verify startup Attach automatically recovered stuckBootItem from 'executing' -> 'failed'!
	recoveredBoot, err := mod.Store().GetActionItem(ctx, stuckBootItem.ID)
	if err != nil {
		t.Fatalf("get recovered boot item: %v", err)
	}
	if recoveredBoot.Status != brainstore.ActionStatusFailed || recoveredBoot.Result["interrupted"] != true {
		t.Fatalf("expected Attach to recover leftover executing item to failed(interrupted=true), got %+v", recoveredBoot)
	}

	// 2. Seed 2 pending workspace actions, cancel both HTTP approvals mid-flight,
	//    and verify neither stays stuck in 'executing': item1 retries to 'executed', item2 rejects to 'rejected'!
	item1, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		Kind:    brainstore.ActionKindLitchiWorkspace,
		Policy:  brainstore.ActionPolicyOversee,
		Status:  brainstore.ActionStatusPendingOversee,
		Title:   "Cancel then retry",
		Payload: map[string]any{"project_slug": "litchi-core", "prompt": "Task 1"},
	})
	if err != nil {
		t.Fatalf("insert item1: %v", err)
	}
	item2, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		Kind:    brainstore.ActionKindLitchiWorkspace,
		Policy:  brainstore.ActionPolicyOversee,
		Status:  brainstore.ActionStatusPendingOversee,
		Title:   "Cancel then reject",
		Payload: map[string]any{"project_slug": "litchi-core", "prompt": "Task 2"},
	})
	if err != nil {
		t.Fatalf("insert item2: %v", err)
	}

	cancelApprove := func(actionID string) {
		t.Helper()
		reqCtx, reqCancel := context.WithCancel(ctx)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+actionID+"/approve", bytes.NewReader([]byte(`{}`))).WithContext(reqCtx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.Handler().ServeHTTP(rec, req)
		}()
		select {
		case <-bridge.enteredCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for LaunchWorkspace entry on %s", actionID)
		}
		reqCancel()
		<-done

		cur, gErr := mod.Store().GetActionItem(ctx, actionID)
		if gErr != nil {
			t.Fatalf("get action %s after canceled request: %v", actionID, gErr)
		}
		if cur.Status != brainstore.ActionStatusFailed {
			t.Fatalf("expected action %s to transition to failed after client cancel (not stuck in executing), got %s", actionID, cur.Status)
		}
	}

	cancelApprove(item1.ID)
	cancelApprove(item2.ID)

	// Unblock bridge and retry item1 -> MUST succeed (200 OK, status="executed")!
	bridge.mu.Lock()
	bridge.blockOnCtx = false
	bridge.mu.Unlock()

	retryReq := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+item1.ID+"/approve", bytes.NewReader([]byte(`{}`)))
	retryReq.Header.Set("Content-Type", "application/json")
	retryRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("retry after canceled approval failed: status=%d body=%s", retryRec.Code, retryRec.Body.String())
	}
	afterRetry, _ := mod.Store().GetActionItem(ctx, item1.ID)
	if afterRetry.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected item1 status=executed after retry, got %s", afterRetry.Status)
	}

	// Reject item2 after canceled approval -> MUST succeed (200 OK, status="rejected")!
	rejReq := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+item2.ID+"/reject", bytes.NewReader([]byte(`{"reason":"No longer needed"}`)))
	rejReq.Header.Set("Content-Type", "application/json")
	rejRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rejRec, rejReq)
	if rejRec.Code != http.StatusOK {
		t.Fatalf("reject after canceled approval failed: status=%d body=%s", rejRec.Code, rejRec.Body.String())
	}
	afterRej, _ := mod.Store().GetActionItem(ctx, item2.ID)
	if afterRej.Status != brainstore.ActionStatusRejected {
		t.Fatalf("expected item2 status=rejected, got %s", afterRej.Status)
	}
}

func TestDismissOnlyRejectDoesNotPolluteCalibrationRules(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:    tmpDir + "/brain",
		AgentRunner: &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	ctx := context.Background()
	up, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_DIS",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735000900.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735000900.000100", AuthorName: "Mariana", RenderedText: "Oi!"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	item, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: up.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Draft to dismiss",
		Payload:  map[string]any{"text": "Oi!"},
	})
	if err != nil {
		t.Fatalf("insert action item: %v", err)
	}

	beforeDoc, _ := mod.Workspace().GetContextDoc("calibration_rules.md")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+item.ID+"/reject", bytes.NewReader([]byte(`{"dismiss_only":true}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss_only reject failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Action              brainstore.ActionItem       `json:"action"`
		CalibrationCase     *brainstore.CalibrationCase `json:"calibration_case"`
		PendingOverseeTotal int                         `json:"pending_oversee_total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode reject response: %v", err)
	}
	if resp.Action.Status != brainstore.ActionStatusRejected || resp.Action.Result["dismissed"] != true {
		t.Fatalf("expected dismissed rejected action, got %+v", resp.Action)
	}
	if resp.CalibrationCase != nil {
		t.Fatalf("expected nil calibration_case on dismiss_only, got %+v", resp.CalibrationCase)
	}
	if resp.PendingOverseeTotal != 0 {
		t.Fatalf("expected pending_oversee_total=0, got %d", resp.PendingOverseeTotal)
	}

	afterDoc, _ := mod.Workspace().GetContextDoc("calibration_rules.md")
	if beforeDoc != nil && afterDoc != nil && beforeDoc.Content != afterDoc.Content {
		t.Fatalf("expected calibration_rules.md unchanged on dismiss_only, got diff:\n%s", afterDoc.Content)
	}
}

func TestRejectActionRuleAppendFailureDoesNotMarkRuleSaved(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	brainDir := filepath.Join(tmpDir, "brain")
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:    brainDir,
		AgentRunner: &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	ctx := context.Background()
	up, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_ERR",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735009900.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735009900.000100", AuthorName: "Mariana", RenderedText: "Oi"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	item, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: up.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Draft with failing rule write",
		Payload:  map[string]any{"text": "Oi"},
	})
	if err != nil {
		t.Fatalf("insert action item: %v", err)
	}

	// Replace calibration_rules.md with a directory so AppendMarkdownBullet fails deterministically.
	rulesPath := filepath.Join(brainDir, "context", "calibration_rules.md")
	if err := os.Remove(rulesPath); err != nil {
		t.Fatalf("remove calibration_rules.md: %v", err)
	}
	if err := os.Mkdir(rulesPath, 0o755); err != nil {
		t.Fatalf("mkdir at calibration_rules.md: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/brain/actions/"+item.ID+"/reject", bytes.NewReader([]byte(`{"reason":"Never reply automatically","append_rule":true}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when calibration_rules.md append fails, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	reloaded, err := mod.Store().GetActionItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("reload action: %v", err)
	}
	if reloaded.Status != brainstore.ActionStatusRejected {
		t.Fatalf("expected rejected status, got %s", reloaded.Status)
	}
	if reloaded.Result["rule_saved"] == true {
		t.Fatalf("expected rule_saved NOT to be true when AppendMarkdownBullet failed, got %+v", reloaded.Result)
	}

	cases, err := mod.Store().ListCalibrationCases(ctx, 10)
	if err != nil || len(cases) == 0 {
		t.Fatalf("expected calibration case recorded, got err=%v len=%d", err, len(cases))
	}
	if cases[0].RuleAdded != "" {
		t.Fatalf("expected RuleAdded empty when append failed, got %q", cases[0].RuleAdded)
	}
}

func TestBrainLiveWorkspaceStatusActiveOnlyFilterAndFollowupBroadcast(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{
		statuses: make(map[string]circuit.WorkspaceLiveStatus),
	}
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        filepath.Join(tmpDir, "brain"),
		WorkspaceBridge: bridge,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	ctx := context.Background()
	seedSlackThread := func(ts, channel, text string) string {
		res, sErr := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
			Profile:     "T_LIVE",
			ChannelID:   "C_" + channel,
			ChannelName: channel,
			ChannelKind: "public_channel",
			ThreadTS:    ts,
			Messages: []brainstore.ThreadMessage{{
				MessageTS:    ts,
				ThreadTS:     ts,
				AuthorID:     "U_DEV",
				AuthorName:   "Dev",
				RenderedText: text,
			}},
		})
		if sErr != nil {
			t.Fatalf("seed thread %s: %v", ts, sErr)
		}
		return res.Thread.ID
	}

	thWorking := seedSlackThread("1736000100.000100", "prs", "Fixing specs on capim-backend")
	thReview := seedSlackThread("1736000200.000100", "prs", "Ready for review PR")
	thCompleted := seedSlackThread("1736000300.000100", "prs", "Completed historical run")
	thDestroyed := seedSlackThread("1736000400.000100", "prs", "Destroyed VM thread")
	thPlain := seedSlackThread("1736000500.000100", "general", "Plain thread without workspace")

	// Also seed a GitHub PR thread with no pre-existing workspace link to test repo-based follow-up.
	ghRes, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:default",
		WorkspaceID:    "prometeucorp/open-litchi",
		WorkspaceName:  "GitHub",
		ChannelID:      "prometeucorp/open-litchi",
		ChannelName:    "open-litchi#77",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:77",
		IsActualThread: true,
		Permalink:      "https://github.com/prometeucorp/open-litchi/pull/77",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "prometeucorp/open-litchi",
			SubjectType:  "PullRequest",
			Number:       77,
			Title:        "Fix live workspace header pill",
			State:        "open",
			HeadBranch:   "fix/header-pill",
			BaseBranch:   "main",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1736000600.000100",
			ThreadTS:     "pr:77",
			AuthorID:     "reviewer",
			AuthorName:   "Reviewer",
			RenderedText: "Please add unit tests",
			Source:       "gh_review_comment",
		}},
	})
	if err != nil {
		t.Fatalf("seed github PR thread: %v", err)
	}
	thGitHub := ghRes.Thread.ID

	// Verify active_only=true returns [] cleanly when 0 active workspaces exist.
	reqEmpty := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads?active_only=true", nil)
	recEmpty := httptest.NewRecorder()
	h.Handler().ServeHTTP(recEmpty, reqEmpty)
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET threads?active_only=true (empty): %d %s", recEmpty.Code, recEmpty.Body.String())
	}
	var emptyPage struct {
		Threads               []brainserver.ThreadView `json:"threads"`
		ActiveWorkspacesTotal int                      `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &emptyPage); err != nil {
		t.Fatalf("decode empty active_only response: %v", err)
	}
	if len(emptyPage.Threads) != 0 || emptyPage.ActiveWorkspacesTotal != 0 {
		t.Fatalf("expected 0 active threads & active_workspaces_total=0, got %+v", emptyPage)
	}

	// Link the 4 workspace threads and configure their live statuses.
	for _, link := range []brainstore.ThreadWorkspace{
		{ThreadID: thWorking, ProjectSlug: "capim-backend", EnvironmentID: "env_work", LastRunID: "run_work"},
		{ThreadID: thReview, ProjectSlug: "capim-backend", EnvironmentID: "env_rev", LastRunID: "run_rev"},
		{ThreadID: thCompleted, ProjectSlug: "capim-backend", EnvironmentID: "env_done", LastRunID: "run_done"},
		{ThreadID: thDestroyed, ProjectSlug: "capim-backend", EnvironmentID: "env_dead", LastRunID: "run_dead"},
	} {
		if _, uErr := mod.Store().UpsertThreadWorkspace(ctx, link); uErr != nil {
			t.Fatalf("UpsertThreadWorkspace %s: %v", link.ThreadID, uErr)
		}
	}

	bridge.mu.Lock()
	bridge.statuses[thWorking] = circuit.WorkspaceLiveStatus{
		ThreadID:         thWorking,
		ProjectSlug:      "capim-backend",
		EnvironmentID:    "env_work",
		EnvironmentState: "running",
		Branch:           "fix/specs",
		RunID:            "run_work",
		RunState:         "running",
		CLIAdapter:       "claude-code",
		Phase:            "running",
		IsActive:         true,
		IsWorking:        true,
		ActivitySummary:  "Bash: bundle exec rspec",
	}
	bridge.statuses[thReview] = circuit.WorkspaceLiveStatus{
		ThreadID:         thReview,
		ProjectSlug:      "capim-backend",
		EnvironmentID:    "env_rev",
		EnvironmentState: "running",
		RunID:            "run_rev",
		RunState:         "ready_for_review",
		Phase:            "ready_for_review",
		IsActive:         true,
		IsWorking:        false,
		ActivitySummary:  "All checks passed",
	}
	bridge.statuses[thCompleted] = circuit.WorkspaceLiveStatus{
		ThreadID:         thCompleted,
		ProjectSlug:      "capim-backend",
		EnvironmentID:    "env_done",
		EnvironmentState: "hibernated",
		RunID:            "run_done",
		RunState:         "completed",
		Phase:            "completed",
		IsActive:         false,
		IsWorking:        false,
	}
	bridge.statuses[thDestroyed] = circuit.WorkspaceLiveStatus{
		ThreadID:         thDestroyed,
		ProjectSlug:      "capim-backend",
		EnvironmentID:    "env_dead",
		EnvironmentState: "destroyed",
		RunID:            "run_dead",
		RunState:         "cancelled",
		Phase:            "inactive",
		IsActive:         false,
		IsWorking:        false,
	}
	bridge.mu.Unlock()

	// 1. GET /api/v1/brain/threads: verify active_workspaces_total=2 and accurate BrainStatus / WorkspaceStatus.
	reqAll := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads", nil)
	recAll := httptest.NewRecorder()
	h.Handler().ServeHTTP(recAll, reqAll)
	if recAll.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/brain/threads: %d %s", recAll.Code, recAll.Body.String())
	}
	var allPage struct {
		Threads               []brainserver.ThreadView `json:"threads"`
		ActiveWorkspacesTotal int                      `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recAll.Body.Bytes(), &allPage); err != nil {
		t.Fatalf("decode all threads: %v", err)
	}
	if allPage.ActiveWorkspacesTotal != 2 {
		t.Fatalf("expected active_workspaces_total=2, got %d", allPage.ActiveWorkspacesTotal)
	}
	viewByID := make(map[string]brainserver.ThreadView, len(allPage.Threads))
	for _, tv := range allPage.Threads {
		viewByID[tv.ID] = tv
	}
	if viewByID[thWorking].BrainStatus != "active_workspace" || viewByID[thWorking].LinkedRunID != "run_work" ||
		viewByID[thWorking].WorkspaceStatus == nil || viewByID[thWorking].WorkspaceStatus.Phase != "running" {
		t.Fatalf("unexpected thWorking view: %+v", viewByID[thWorking])
	}
	if viewByID[thReview].BrainStatus != "active_workspace" || viewByID[thReview].WorkspaceStatus == nil ||
		viewByID[thReview].WorkspaceStatus.Phase != "ready_for_review" {
		t.Fatalf("unexpected thReview view: %+v", viewByID[thReview])
	}
	if viewByID[thCompleted].BrainStatus == "active_workspace" || viewByID[thCompleted].WorkspaceStatus == nil ||
		viewByID[thCompleted].WorkspaceStatus.Phase != "completed" {
		t.Fatalf("completed workspace must NOT keep brain_status=active_workspace, got %+v", viewByID[thCompleted])
	}
	if viewByID[thDestroyed].BrainStatus != "" || viewByID[thDestroyed].LinkedEnvironmentID != "" ||
		viewByID[thDestroyed].WorkspaceStatus == nil || viewByID[thDestroyed].WorkspaceStatus.Phase != "inactive" {
		t.Fatalf("destroyed workspace must clear brain_status & linked_environment_id and report phase=inactive, got %+v", viewByID[thDestroyed])
	}

	// 2. GET /api/v1/brain/threads?active_only=true with cursor pagination (limit=1).
	reqAct1 := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads?active_only=true&limit=1", nil)
	recAct1 := httptest.NewRecorder()
	h.Handler().ServeHTTP(recAct1, reqAct1)
	if recAct1.Code != http.StatusOK {
		t.Fatalf("GET active_only page 1: %d %s", recAct1.Code, recAct1.Body.String())
	}
	var actPage1 struct {
		Threads               []brainserver.ThreadView `json:"threads"`
		HasMore               bool                     `json:"has_more"`
		NextCursor            string                   `json:"next_cursor"`
		ActiveWorkspacesTotal int                      `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recAct1.Body.Bytes(), &actPage1); err != nil {
		t.Fatalf("decode active_only page 1: %v", err)
	}
	if len(actPage1.Threads) != 1 || !actPage1.HasMore || actPage1.NextCursor == "" || actPage1.Threads[0].ID != thReview {
		t.Fatalf("unexpected active_only page 1: %+v", actPage1)
	}

	reqAct2 := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads?active_only=true&limit=1&cursor="+actPage1.NextCursor, nil)
	recAct2 := httptest.NewRecorder()
	h.Handler().ServeHTTP(recAct2, reqAct2)
	var actPage2 struct {
		Threads []brainserver.ThreadView `json:"threads"`
		HasMore bool                     `json:"has_more"`
	}
	if err := json.Unmarshal(recAct2.Body.Bytes(), &actPage2); err != nil {
		t.Fatalf("decode active_only page 2: %v", err)
	}
	if len(actPage2.Threads) != 1 || actPage2.HasMore || actPage2.Threads[0].ID != thWorking {
		t.Fatalf("unexpected active_only page 2: %+v", actPage2)
	}

	// 3. GET /api/v1/brain/threads/{id} returns top-level workspace_status.
	reqDetail := httptest.NewRequest(http.MethodGet, "/api/v1/brain/threads/"+thWorking, nil)
	recDetail := httptest.NewRecorder()
	h.Handler().ServeHTTP(recDetail, reqDetail)
	if recDetail.Code != http.StatusOK {
		t.Fatalf("GET thread detail: %d %s", recDetail.Code, recDetail.Body.String())
	}
	var detailPayload struct {
		Thread          brainserver.ThreadView       `json:"thread"`
		WorkspaceStatus *circuit.WorkspaceLiveStatus `json:"workspace_status"`
	}
	if err := json.Unmarshal(recDetail.Body.Bytes(), &detailPayload); err != nil {
		t.Fatalf("decode thread detail: %v", err)
	}
	if detailPayload.WorkspaceStatus == nil || detailPayload.WorkspaceStatus.ActivitySummary != "Bash: bundle exec rspec" {
		t.Fatalf("expected workspace_status in thread detail, got %+v", detailPayload.WorkspaceStatus)
	}

	// 4. Subscribe to BrainBroker and test POST /api/v1/brain/threads/{id}/workspace/followup!
	subCh, unsub := mod.Broker().Subscribe()
	defer unsub()

	// 4a. Blank prompt -> 400 Bad Request.
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/"+thWorking+"/workspace/followup", bytes.NewReader([]byte(`{"prompt":"   "}`)))
	reqBad.Header.Set("Content-Type", "application/json")
	recBad := httptest.NewRecorder()
	h.Handler().ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on blank prompt, got %d (%s)", recBad.Code, recBad.Body.String())
	}

	// 4b. Unlinked Slack thread when zero L1 projects exist -> 404 Not Found;
	// once L1 projects exist, POST /workspace/followup with {"message": ...} auto-launches 1:1 workspace (mode="launched"),
	// and DELETE /workspace destroys the L1 environment, clears the link, broadcasts workspace_updated (nil), and is idempotent!
	bridge.mu.Lock()
	bridge.noProjects = true
	bridge.mu.Unlock()

	reqUnlinkedNoProj := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/"+thPlain+"/workspace/followup", bytes.NewReader([]byte(`{"message":"run tests"}`)))
	reqUnlinkedNoProj.Header.Set("Content-Type", "application/json")
	recUnlinkedNoProj := httptest.NewRecorder()
	h.Handler().ServeHTTP(recUnlinkedNoProj, reqUnlinkedNoProj)
	if recUnlinkedNoProj.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unlinked Slack thread when 0 projects exist, got %d (%s)", recUnlinkedNoProj.Code, recUnlinkedNoProj.Body.String())
	}

	bridge.mu.Lock()
	bridge.noProjects = false
	bridge.mu.Unlock()

	// Auto-launch on thDestroyed (linked env_dead was destroyed -> must launch a brand new workspace instead of reusing env_dead!)
	reqAutoDestroyed := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+thDestroyed+"/workspace/followup",
		bytes.NewReader([]byte(`{"message":"Reopen fresh workspace and rerun specs","project_id":"proj_core","cli_adapter":"codex"}`)),
	)
	reqAutoDestroyed.Header.Set("Content-Type", "application/json")
	recAutoDestroyed := httptest.NewRecorder()
	h.Handler().ServeHTTP(recAutoDestroyed, reqAutoDestroyed)
	if recAutoDestroyed.Code != http.StatusOK {
		t.Fatalf("expected 200 auto-launch on destroyed workspace link, got %d (%s)", recAutoDestroyed.Code, recAutoDestroyed.Body.String())
	}
	var autoLaunchResp struct {
		OK                    bool                         `json:"ok"`
		Mode                  string                       `json:"mode"`
		EnvironmentID         string                       `json:"environment_id"`
		RunID                 string                       `json:"run_id"`
		Workspace             *brainstore.ThreadWorkspace  `json:"workspace"`
		WorkspaceStatus       *circuit.WorkspaceLiveStatus `json:"workspace_status"`
		ActiveWorkspacesTotal int                          `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recAutoDestroyed.Body.Bytes(), &autoLaunchResp); err != nil {
		t.Fatalf("decode autoLaunchResp: %v", err)
	}
	if !autoLaunchResp.OK || autoLaunchResp.Mode != "launched" ||
		autoLaunchResp.EnvironmentID != "env_1to1_abc" || autoLaunchResp.RunID != "run_1to1_1" ||
		autoLaunchResp.Workspace == nil || autoLaunchResp.Workspace.EnvironmentID != "env_1to1_abc" ||
		autoLaunchResp.WorkspaceStatus == nil || autoLaunchResp.ActiveWorkspacesTotal != 3 {
		t.Fatalf("unexpected autoLaunchResp on destroyed link: %+v", autoLaunchResp)
	}

	// Now DELETE /api/v1/brain/threads/{id}/workspace on thDestroyed ("Excluir Espaço de Trabalho")!
	reqDelWS := httptest.NewRequest(http.MethodDelete, "/api/v1/brain/threads/"+thDestroyed+"/workspace", nil)
	recDelWS := httptest.NewRecorder()
	h.Handler().ServeHTTP(recDelWS, reqDelWS)
	if recDelWS.Code != http.StatusOK {
		t.Fatalf("DELETE /workspace failed: %d (%s)", recDelWS.Code, recDelWS.Body.String())
	}
	var delWSResp struct {
		OK                    bool   `json:"ok"`
		DeletedEnvironmentID  string `json:"deleted_environment_id"`
		ActiveWorkspacesTotal int    `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recDelWS.Body.Bytes(), &delWSResp); err != nil {
		t.Fatalf("decode delWSResp: %v", err)
	}
	if !delWSResp.OK || delWSResp.DeletedEnvironmentID != "env_1to1_abc" || delWSResp.ActiveWorkspacesTotal != 2 {
		t.Fatalf("unexpected DELETE /workspace response: %+v", delWSResp)
	}
	bridge.mu.Lock()
	destroyedSnap := append([]string(nil), bridge.destroyedIDs...)
	bridge.launches = nil // reset launch counter for 4c/4d assertions below
	bridge.mu.Unlock()
	if len(destroyedSnap) != 1 || destroyedSnap[0] != "env_1to1_abc" {
		t.Fatalf("expected DestroyWorkspace(env_1to1_abc), got %+v", destroyedSnap)
	}
	if _, gErr := mod.Store().GetThreadWorkspace(ctx, thDestroyed); gErr == nil {
		t.Fatalf("expected brain_thread_workspaces row deleted for %s", thDestroyed)
	}

	// Verify WS workspace_updated frame with WorkspaceStatus == nil was broadcast on DELETE!
	var gotDelWSFrame *brainserver.BrainStreamEnvelope
	delDrain := time.After(2 * time.Second)
	for gotDelWSFrame == nil {
		select {
		case env := <-subCh:
			if env.Kind == "workspace_updated" && env.ThreadID == thDestroyed && env.WorkspaceStatus == nil {
				cp := env
				gotDelWSFrame = &cp
			}
		case <-delDrain:
			t.Fatalf("timed out waiting for workspace_updated (nil) after DELETE /workspace")
		}
	}
	if gotDelWSFrame.ActiveWorkspacesTotal == nil || *gotDelWSFrame.ActiveWorkspacesTotal != 2 {
		t.Fatalf("expected active_workspaces_total=2 on deleted workspace frame, got %+v", gotDelWSFrame)
	}

	// Repeat DELETE /workspace on already-unlinked thread -> idempotent 200 OK!
	reqDelWS2 := httptest.NewRequest(http.MethodDelete, "/api/v1/brain/threads/"+thDestroyed+"/workspace", nil)
	recDelWS2 := httptest.NewRecorder()
	h.Handler().ServeHTTP(recDelWS2, reqDelWS2)
	if recDelWS2.Code != http.StatusOK {
		t.Fatalf("expected idempotent 200 on repeat DELETE /workspace, got %d (%s)", recDelWS2.Code, recDelWS2.Body.String())
	}

	// 4c. Follow-up on existing linked thread -> reuses workspace, updates run_id, broadcasts workspace_updated!
	reqFollow := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+thWorking+"/workspace/followup",
		bytes.NewReader([]byte(`{"prompt":"faz commit e push na branch","cli_adapter":"claude"}`)),
	)
	reqFollow.Header.Set("Content-Type", "application/json")
	recFollow := httptest.NewRecorder()
	h.Handler().ServeHTTP(recFollow, reqFollow)
	if recFollow.Code != http.StatusOK {
		t.Fatalf("POST workspace/followup failed: %d %s", recFollow.Code, recFollow.Body.String())
	}
	var followResp struct {
		OK              bool                         `json:"ok"`
		Mode            string                       `json:"mode"`
		EnvironmentID   string                       `json:"environment_id"`
		RunID           string                       `json:"run_id"`
		WorkspaceStatus *circuit.WorkspaceLiveStatus `json:"workspace_status"`
	}
	if err := json.Unmarshal(recFollow.Body.Bytes(), &followResp); err != nil {
		t.Fatalf("decode followup response: %v", err)
	}
	if !followResp.OK || followResp.Mode != "followup_message" || followResp.EnvironmentID != "env_work" ||
		followResp.RunID != "run_reused_2" || followResp.WorkspaceStatus == nil {
		t.Fatalf("unexpected followup response: %+v", followResp)
	}

	// Verify WS workspace_updated frame was broadcast with thread_id, workspace_status, and active_workspaces_total.
	var gotWSUpdate *brainserver.BrainStreamEnvelope
	drainTimeout := time.After(2 * time.Second)
	for gotWSUpdate == nil {
		select {
		case env := <-subCh:
			if env.Kind == "workspace_updated" && env.ThreadID == thWorking {
				cp := env
				gotWSUpdate = &cp
			}
		case <-drainTimeout:
			t.Fatalf("timed out waiting for workspace_updated WS broadcast")
		}
	}
	if gotWSUpdate.WorkspaceStatus == nil || gotWSUpdate.ActiveWorkspacesTotal == nil || *gotWSUpdate.ActiveWorkspacesTotal != 2 {
		t.Fatalf("unexpected workspace_updated envelope: %+v", gotWSUpdate)
	}

	// 4d. Follow-up on GitHub PR thread with no prior workspace link resolves L1 project by owner/repo,
	// checks out HeadBranch, and returns mode="launched" + workspace!
	reqGHFollow := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+thGitHub+"/workspace/followup",
		bytes.NewReader([]byte(`{"message":"Please add unit tests for PR #77"}`)),
	)
	reqGHFollow.Header.Set("Content-Type", "application/json")
	recGHFollow := httptest.NewRecorder()
	h.Handler().ServeHTTP(recGHFollow, reqGHFollow)
	if recGHFollow.Code != http.StatusOK {
		t.Fatalf("POST workspace/followup on GitHub PR thread failed: %d %s", recGHFollow.Code, recGHFollow.Body.String())
	}
	var ghFollowResp struct {
		OK            bool                        `json:"ok"`
		Mode          string                      `json:"mode"`
		EnvironmentID string                      `json:"environment_id"`
		RunID         string                      `json:"run_id"`
		Workspace     *brainstore.ThreadWorkspace `json:"workspace"`
	}
	if err := json.Unmarshal(recGHFollow.Body.Bytes(), &ghFollowResp); err != nil {
		t.Fatalf("decode ghFollowResp: %v", err)
	}
	if !ghFollowResp.OK || ghFollowResp.Mode != "launched" || ghFollowResp.Workspace == nil {
		t.Fatalf("expected mode='launched' and non-nil workspace on unlinked GitHub PR auto-launch, got %+v", ghFollowResp)
	}

	bridge.mu.Lock()
	if len(bridge.launches) != 2 {
		bridge.mu.Unlock()
		t.Fatalf("expected 2 LaunchWorkspace calls, got %d", len(bridge.launches))
	}
	ghLaunch := bridge.launches[1]
	bridge.mu.Unlock()
	if ghLaunch.ProjectSlug != "litchi-core" ||
		ghLaunch.RepoURL != "https://github.com/prometeucorp/open-litchi.git" ||
		ghLaunch.Branch != "fix/header-pill" ||
		ghLaunch.PRURL != "https://github.com/prometeucorp/open-litchi/pull/77" ||
		ghLaunch.ReuseWorkspace {
		t.Fatalf("expected GitHub project/repo/branch/pr_url forwarded on auto-launch, got %+v", ghLaunch)
	}

	// 4e. Approving a pending litchi_workspace action ("Subir workspace") immediately returns
	// workspace_status (is_active=true, is_working=true), decrements pending_oversee_total to 0,
	// increments active_workspaces_total (3 -> 4), and broadcasts workspace_updated!
	pendingAct, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: thPlain,
		Kind:     brainstore.ActionKindLitchiWorkspace,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Investigate incident in litchi-core",
		Payload: map[string]any{
			"project_slug": "litchi-core",
			"cli_adapter":  "claude",
			"prompt":       "Investigate webhook timeout and add retry test",
		},
	})
	if err != nil {
		t.Fatalf("InsertActionItem pending litchi_workspace: %v", err)
	}

	reqApprove := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/actions/"+pendingAct.ID+"/approve",
		bytes.NewReader([]byte(`{}`)),
	)
	reqApprove.Header.Set("Content-Type", "application/json")
	recApprove := httptest.NewRecorder()
	h.Handler().ServeHTTP(recApprove, reqApprove)
	if recApprove.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/brain/actions/%s/approve failed: %d %s", pendingAct.ID, recApprove.Code, recApprove.Body.String())
	}
	var approveResp struct {
		Action                brainstore.ActionItem        `json:"action"`
		Workspace             *brainstore.ThreadWorkspace  `json:"workspace"`
		WorkspaceStatus       *circuit.WorkspaceLiveStatus `json:"workspace_status"`
		PendingOverseeTotal   int                          `json:"pending_oversee_total"`
		ActiveWorkspacesTotal int                          `json:"active_workspaces_total"`
	}
	if err := json.Unmarshal(recApprove.Body.Bytes(), &approveResp); err != nil {
		t.Fatalf("decode approve response: %v", err)
	}
	if approveResp.Action.Status != brainstore.ActionStatusExecuted ||
		approveResp.Workspace == nil ||
		approveResp.WorkspaceStatus == nil ||
		!approveResp.WorkspaceStatus.IsActive ||
		!approveResp.WorkspaceStatus.IsWorking ||
		approveResp.PendingOverseeTotal != 0 ||
		approveResp.ActiveWorkspacesTotal != 4 {
		t.Fatalf("unexpected approve litchi_workspace response: %+v (ws_status=%+v)", approveResp, approveResp.WorkspaceStatus)
	}

	var gotApproveWSUpdate *brainserver.BrainStreamEnvelope
	approveDrainTimeout := time.After(2 * time.Second)
	for gotApproveWSUpdate == nil {
		select {
		case env := <-subCh:
			if env.Kind == "workspace_updated" && env.ThreadID == thPlain {
				cp := env
				gotApproveWSUpdate = &cp
			}
		case <-approveDrainTimeout:
			t.Fatalf("timed out waiting for workspace_updated WS broadcast after approveAction")
		}
	}
	if gotApproveWSUpdate.WorkspaceStatus == nil ||
		!gotApproveWSUpdate.WorkspaceStatus.IsActive ||
		gotApproveWSUpdate.PendingOverseeTotal == nil || *gotApproveWSUpdate.PendingOverseeTotal != 0 ||
		gotApproveWSUpdate.ActiveWorkspacesTotal == nil || *gotApproveWSUpdate.ActiveWorkspacesTotal != 4 {
		t.Fatalf("unexpected workspace_updated envelope after approveAction: %+v", gotApproveWSUpdate)
	}
}

func TestWorkspaceFollowupUnregisteredForkPRAndAmbiguousProjects(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{
		projects: []circuit.ProjectSummary{
			{ID: "p1", Slug: "alpha-service", Name: "Alpha Service", RepoURL: "https://github.com/acme/alpha-service.git"},
			{ID: "p2", Slug: "beta-service", Name: "Beta Service", RepoURL: "https://github.com/acme/beta-service.git"},
		},
	}
	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        tmpDir + "/brain",
		WorkspaceBridge: bridge,
		SlackClient:     slackCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	// 1. Generic Slack thread with NO repo hint when 2 unrelated projects exist -> MUST 404 rather than pick alpha-service!
	ambiguousSlack, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceSlack,
		Profile:        "T_ACME",
		ChannelID:      "C_GEN",
		ChannelName:    "random",
		ChannelKind:    "public_channel",
		ThreadTS:       "1751000000.000100",
		IsActualThread: true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1751000000.000100",
			AuthorName:   "Alice",
			RenderedText: "Can someone look into latency spikes?",
		}},
	})
	if err != nil {
		t.Fatalf("seed ambiguous Slack thread: %v", err)
	}
	reqAmbig := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+ambiguousSlack.Thread.ID+"/workspace/followup",
		bytes.NewReader([]byte(`{"message":"investigate"}`)),
	)
	reqAmbig.Header.Set("Content-Type", "application/json")
	recAmbig := httptest.NewRecorder()
	h.Handler().ServeHTTP(recAmbig, reqAmbig)
	if recAmbig.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when multiple projects exist and Slack thread has no repo/project match, got %d (%s)",
			recAmbig.Code, recAmbig.Body.String())
	}

	// 2. Unregistered Fork GitHub PR -> MUST launch with ProjectSlug == "" (NOT alpha-service!),
	//    RepoURL == base repo, HeadRepoURL == fork repo, FetchRef == "refs/pull/19/head", HeadSHA == "19deadbeef"!
	unregForkPR, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		ChannelID:      "otherorg/unregistered",
		ChannelName:    "unregistered#19 · Alpha fix",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:19",
		IsActualThread: true,
		Permalink:      "https://github.com/otherorg/unregistered/pull/19",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:     "otherorg/unregistered",
			SubjectType:      "PullRequest",
			Number:           19,
			Title:            "Alpha fix from contributor fork",
			State:            "open",
			HeadBranch:       "feat/fork-patch",
			BaseBranch:       "main",
			HeadSHA:          "19deadbeef",
			HeadRepoFullName: "forker/unregistered",
			HeadRepoCloneURL: "https://github.com/forker/unregistered.git",
			IsFork:           true,
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1751000100.000000001",
			ThreadTS:     "pr:19",
			AuthorName:   "forker",
			RenderedText: "Opened fork PR mentioning alpha",
		}},
	})
	if err != nil {
		t.Fatalf("seed unregistered fork PR: %v", err)
	}

	reqFork := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+unregForkPR.Thread.ID+"/workspace/followup",
		bytes.NewReader([]byte(`{"message":"Checkout fork PR and run tests"}`)),
	)
	reqFork.Header.Set("Content-Type", "application/json")
	recFork := httptest.NewRecorder()
	h.Handler().ServeHTTP(recFork, reqFork)
	if recFork.Code != http.StatusOK {
		t.Fatalf("POST workspace/followup on unregistered fork PR failed: %d %s", recFork.Code, recFork.Body.String())
	}

	bridge.mu.Lock()
	if len(bridge.launches) != 1 {
		bridge.mu.Unlock()
		t.Fatalf("expected 1 workspace launch, got %d", len(bridge.launches))
	}
	gotLaunch := bridge.launches[0]
	bridge.mu.Unlock()

	if gotLaunch.ProjectSlug != "" ||
		gotLaunch.RepoURL != "https://github.com/otherorg/unregistered.git" ||
		gotLaunch.Branch != "feat/fork-patch" ||
		gotLaunch.FetchRef != "refs/pull/19/head" ||
		gotLaunch.HeadRepoURL != "https://github.com/forker/unregistered.git" ||
		gotLaunch.HeadSHA != "19deadbeef" {
		t.Fatalf("unexpected LaunchWorkspace input for unregistered fork PR: %+v", gotLaunch)
	}
}
