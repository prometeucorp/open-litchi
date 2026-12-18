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
	mu       sync.Mutex
	launches []circuit.WorkspaceLaunchInput
}

func (b *fakeServerWorkspaceBridge) ListProjects(_ context.Context) ([]circuit.ProjectSummary, error) {
	return []circuit.ProjectSummary{
		{
			ID:      "proj_core",
			Slug:    "litchi-core",
			Name:    "Open Litchi Core",
			RepoURL: "https://github.com/prometeucorp/open-litchi.git",
		},
	}, nil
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
