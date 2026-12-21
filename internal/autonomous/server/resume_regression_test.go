package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
)

func waitForRunStartCount(t *testing.T, fn *fakeAutoNode, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fn.mu.Lock()
		n := len(fn.runStarts)
		fn.mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	fn.mu.Lock()
	got := len(fn.runStarts)
	fn.mu.Unlock()
	t.Fatalf("timed out waiting for %d node.run.start calls (got %d)", want, got)
}

// TestPostLayer1ResumeDispatchesRunStartWithClaudeAdapterAndUnredactedGitIdentity verifies:
//  1. When an environment is resumed to running via Layer-1 ResumeEnvironment BEFORE
//     deliverMessageToRun runs, sending a follow-up message to a claude-code run dispatches
//     RPCNodeRunStart with CLIAdapter="claude-code" (NOT RPCNodeRunSendMessage) and
//     preserves GIT_AUTHOR_NAME / GIT_AUTHOR_EMAIL unredacted in runEnv (and unredacted
//     if RPCNodeRunStart returns an error while Vault secrets ARE redacted).
//  2. Across simulated litchi-server restarts (when in-memory envInitializedRuns starts empty),
//     deliverMessageToRun still detects the Layer-1 resume via SQLite boot events and
//     dispatches RPCNodeRunStart, while subsequent messages in the same boot cycle use
//     RPCNodeRunSendMessage with CLIAdapter="claude-code".
func TestPostLayer1ResumeDispatchesRunStartWithClaudeAdapterAndUnredactedGitIdentity(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-l1-resume")
	ctx := context.Background()

	const (
		gitName     = "Gustavo Brancaglione"
		gitEmail    = "45099000+gbrancaglione@users.noreply.github.com"
		vaultSecret = "sk-ant-super-secret-token-99999"
	)

	gitResp := s.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  gitName,
		"email": gitEmail,
	}, nil)
	if gitResp.StatusCode != http.StatusOK {
		t.Fatalf("put git-identity status=%d", gitResp.StatusCode)
	}
	gitResp.Body.Close()

	secResp := s.doJSON(http.MethodPost, "/api/v1/secrets", map[string]any{
		"key":   "CUSTOM_API_SECRET",
		"value": vaultSecret,
	}, nil)
	if secResp.StatusCode != http.StatusCreated && secResp.StatusCode != http.StatusOK {
		t.Fatalf("create secret status=%d", secResp.StatusCode)
	}
	secResp.Body.Close()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":          "Claude Run Over Antigravity Default Blueprint",
		"prompt":         "Initial implementation task",
		"cli_adapter":    "claude-code",
		"blueprint_yaml": "version: 1\nagent:\n  default_cli: antigravity\n  browser: false\n",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)

	waitForRunStartCount(t, fn, 1)

	// Transition run to ready_for_review so environment can hibernate cleanly.
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("RPCServerRunState ready_for_review: %v", err)
	}

	hibResp := s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate", nil, nil)
	if hibResp.StatusCode != http.StatusOK {
		t.Fatalf("hibernate env status=%d", hibResp.StatusCode)
	}
	hibResp.Body.Close()

	// Layer-1 ResumeEnvironment wakes the VM BEFORE deliverMessageToRun (e.g. opening Run/Browser view).
	resResp := s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/resume", map[string]any{
		"wait_ready": true,
	}, nil)
	if resResp.StatusCode != http.StatusOK {
		t.Fatalf("L1 resume env status=%d", resResp.StatusCode)
	}
	resResp.Body.Close()

	envAfterL1Resume, err := s.hub.GetEnvironment(ctx, run.EnvironmentID)
	if err != nil || envAfterL1Resume.State != l1proto.EnvStateRunning {
		t.Fatalf("expected env state=running after L1 resume, got %+v err=%v", envAfterL1Resume, err)
	}

	// Verify git identity is NOT redacted when RPCNodeRunStart returns an error, while Vault secrets ARE redacted.
	failNextStart := true
	fn.rpc.Handle(autoproto.RPCNodeRunStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		shouldFail := failNextStart
		failNextStart = false
		if !shouldFail {
			fn.runStarts = append(fn.runStarts, p)
		}
		fn.mu.Unlock()
		if shouldFail {
			return nil, &l1proto.RPCError{
				Code:    -32000,
				Message: "simulated failure for author " + gitName + " <" + gitEmail + "> with token " + vaultSecret,
			}
		}
		return map[string]bool{"ok": true}, nil
	})

	_, failErr := s.mod.deliverMessageToRun(ctx, run.ID, "Attempt with transient start failure", "", false)
	if failErr == nil {
		t.Fatalf("expected error from simulated RPCNodeRunStart failure")
	}
	if strings.Contains(failErr.Error(), vaultSecret) {
		t.Fatalf("expected vault secret to be redacted from error, got: %s", failErr.Error())
	}
	if !strings.Contains(failErr.Error(), gitName) || !strings.Contains(failErr.Error(), gitEmail) {
		t.Fatalf("expected GIT_AUTHOR_NAME and GIT_AUTHOR_EMAIL NOT to be redacted from error, got: %s", failErr.Error())
	}

	// Now send follow-up message on the already-running post-L1-resume environment -> MUST dispatch RPCNodeRunStart!
	msgResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Follow-up after L1 resume",
	}, nil)
	if msgResp.StatusCode != http.StatusOK {
		t.Fatalf("send message after L1 resume status=%d", msgResp.StatusCode)
	}
	msgResp.Body.Close()

	fn.mu.Lock()
	startsCount := len(fn.runStarts)
	msgsCount := len(fn.runMsgs)
	var latestStart autoproto.RunStartParams
	if startsCount >= 2 {
		latestStart = fn.runStarts[startsCount-1]
	}
	fn.mu.Unlock()

	if startsCount != 2 || msgsCount != 0 {
		t.Fatalf("expected RPCNodeRunStart (starts=2, send_message=0) after L1 resume, got starts=%d send_message=%d", startsCount, msgsCount)
	}
	if latestStart.CLIAdapter != "claude-code" {
		t.Fatalf("expected CLIAdapter=claude-code on post-L1-resume RPCNodeRunStart, got %q", latestStart.CLIAdapter)
	}
	if !strings.Contains(latestStart.Prompt, "Initial implementation task") ||
		!strings.Contains(latestStart.Prompt, "Follow-up after L1 resume") {
		t.Fatalf("expected Prompt to combine original run prompt and follow-up message, got %q", latestStart.Prompt)
	}
	if latestStart.Env["GIT_AUTHOR_NAME"] != gitName ||
		latestStart.Env["GIT_AUTHOR_EMAIL"] != gitEmail ||
		latestStart.Env["GIT_COMMITTER_NAME"] != gitName ||
		latestStart.Env["GIT_COMMITTER_EMAIL"] != gitEmail {
		t.Fatalf("expected unredacted GIT_AUTHOR_*/GIT_COMMITTER_* in runEnv, got %+v", latestStart.Env)
	}
	if latestStart.Env["CUSTOM_API_SECRET"] != vaultSecret {
		t.Fatalf("expected Vault secret propagated in runEnv")
	}

	// Second message in the SAME VM boot cycle uses RPCNodeRunSendMessage with CLIAdapter="claude-code".
	msgResp2 := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Second turn in same boot",
	}, nil)
	if msgResp2.StatusCode != http.StatusOK {
		t.Fatalf("second message status=%d", msgResp2.StatusCode)
	}
	msgResp2.Body.Close()

	fn.mu.Lock()
	if len(fn.runStarts) != 2 || len(fn.runMsgs) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected second message in same boot to use RPCNodeRunSendMessage (starts=%d msgs=%d)", len(fn.runStarts), len(fn.runMsgs))
	}
	sentMsg := fn.runMsgs[0]
	fn.mu.Unlock()
	if sentMsg.CLIAdapter != "claude-code" {
		t.Fatalf("expected RunMessageParams.CLIAdapter=claude-code, got %q", sentMsg.CLIAdapter)
	}

	// Simulate hibernate -> L1 resume -> litchi-server restart (clearing in-memory maps):
	// deliverMessageToRun must STILL detect the uninitialized post-resume boot via SQLite!
	_ = fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate", nil, nil).Body.Close()
	time.Sleep(5 * time.Millisecond)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/resume", map[string]any{"wait_ready": true}, nil).Body.Close()

	// Wipe in-memory tracking maps to simulate a fresh litchi-server process restart.
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	msgResp3 := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Follow-up after L1 resume + server restart",
	}, nil)
	if msgResp3.StatusCode != http.StatusOK {
		t.Fatalf("message after simulated server restart status=%d", msgResp3.StatusCode)
	}
	msgResp3.Body.Close()

	fn.mu.Lock()
	finalStarts := len(fn.runStarts)
	finalMsgs := len(fn.runMsgs)
	lastStart := fn.runStarts[finalStarts-1]
	fn.mu.Unlock()
	if finalStarts != 3 || finalMsgs != 1 || lastStart.CLIAdapter != "claude-code" {
		t.Fatalf("expected RPCNodeRunStart after simulated server restart (starts=%d msgs=%d adapter=%q)", finalStarts, finalMsgs, lastStart.CLIAdapter)
	}
}

// TestDeliverMessageSelfHealsStrayAntigravityLoginOnClaudeCodeRun verifies that if
// RPCNodeRunSendMessage returns "google antigravity login is in progress" on a
// claude-code run (e.g. an already-wedged v0.4.3 VM), deliverMessageToRun immediately
// self-heals by dispatching RPCNodeRunStart with CLIAdapter="claude-code".
func TestDeliverMessageSelfHealsStrayAntigravityLoginOnClaudeCodeRun(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-self-heal")

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":       "Wedged v0.4.3 Claude Run",
		"prompt":      "Initial prompt",
		"cli_adapter": "claude-code",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)

	waitForRunStartCount(t, fn, 1)
	waitFor(t, 3*time.Second, func() bool {
		cur, gErr := s.mod.Store().GetRun(context.Background(), run.ID)
		return gErr == nil && cur != nil && cur.State == autoproto.RunStateRunning
	}, "initial run transitioned to running")

	fn.rpc.Handle(autoproto.RPCNodeRunSendMessage, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		fn.mu.Unlock()
		return nil, &l1proto.RPCError{
			Code:    -32000,
			Message: "google antigravity login is in progress; reply to the pending login request with the authorization code, 'retry', or 'cancel'",
		}
	})

	msgResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Try it now. Push",
	}, nil)
	if msgResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK via self-healing RPCNodeRunStart fallback, got status=%d", msgResp.StatusCode)
	}
	msgResp.Body.Close()

	fn.mu.Lock()
	starts := len(fn.runStarts)
	msgs := len(fn.runMsgs)
	var healed autoproto.RunStartParams
	if starts >= 2 {
		healed = fn.runStarts[starts-1]
	}
	fn.mu.Unlock()

	if msgs != 1 || starts != 2 {
		t.Fatalf("expected 1 failed send_message followed by 1 self-healing node.run.start (got msgs=%d starts=%d)", msgs, starts)
	}
	if healed.CLIAdapter != "claude-code" ||
		!strings.Contains(healed.Prompt, "Initial prompt") ||
		!strings.Contains(healed.Prompt, "Try it now. Push") {
		t.Fatalf("unexpected self-healed RunStartParams: %+v", healed)
	}
}

// TestDeliverMessageDoesNotClobberSynchronousNeedsHumanTransition verifies that when
// a node synchronously emits server.run.state(needs_human, pendingReqID) during either
// RPCNodeRunStart or RPCNodeRunSendMessage, deliverMessageToRun never overwrites state
// back to running or clears pending_human_request_id — and also verifies recovery of
// previously clobbered Antigravity auth_login states.
func TestDeliverMessageDoesNotClobberSynchronousNeedsHumanTransition(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-sync-needs-human")
	ctx := context.Background()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":          "Antigravity OAuth Run",
		"prompt":         "Start Antigravity task",
		"cli_adapter":    "antigravity",
		"blueprint_yaml": "version: 1\nagent:\n  default_cli: antigravity\n  browser: false\n",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)

	waitForRunStartCount(t, fn, 1)

	// 1. Test synchronous needs_human emitted inside RPCNodeRunSendMessage (when run was ready_for_review).
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("set ready_for_review: %v", err)
	}

	const syncReqID1 = "agy-auth-sync-send-1"
	fn.rpc.Handle(autoproto.RPCNodeRunSendMessage, func(callCtx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		fn.mu.Unlock()

		evPayload, _ := json.Marshal(map[string]any{
			"request_id": syncReqID1,
			"kind":       "auth_login",
			"provider":   "antigravity",
			"auth_url":   "https://accounts.google.com/o/oauth2/v2/auth?client_id=test1",
			"question":   "Sign in with Google",
		})
		_ = fn.rpc.Call(callCtx, autoproto.RPCServerRunEvent, autoproto.RunEventNotification{
			RunID:     p.RunID,
			EnvID:     p.EnvID,
			Type:      autoproto.EventHumanRequest,
			Payload:   evPayload,
			Timestamp: time.Now().UTC(),
		}, nil)
		_ = fn.rpc.Call(callCtx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
			RunID:                 p.RunID,
			EnvID:                 p.EnvID,
			State:                 autoproto.RunStateNeedsHuman,
			Reason:                "Waiting for Google Antigravity sign-in",
			PendingHumanRequestID: syncReqID1,
		}, nil)
		return map[string]bool{"ok": true}, nil
	})

	resp1 := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Trigger OAuth during send_message",
	}, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("send_message status=%d", resp1.StatusCode)
	}
	resp1.Body.Close()

	afterSend, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun after send_message: %v", err)
	}
	if afterSend.State != autoproto.RunStateNeedsHuman || afterSend.PendingHumanRequestID != syncReqID1 {
		t.Fatalf("RPCNodeRunSendMessage clobbered synchronous needs_human! state=%q pending_human_request_id=%q",
			afterSend.State, afterSend.PendingHumanRequestID)
	}

	// 2. Test recovery guard when an older bug clobbered state="running" & pending_human_request_id=""
	//    while an unanswered auth_login human_request event exists in run_events!
	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateRunning, ""); err != nil {
		t.Fatalf("simulate legacy clobber: %v", err)
	}
	replyResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "4/super-secret-recovery-oauth-code",
	}, nil)
	if replyResp.StatusCode != http.StatusOK {
		t.Fatalf("expected recovery guard to route unanswered auth_login via human_reply, got status=%d", replyResp.StatusCode)
	}
	replyResp.Body.Close()

	fn.mu.Lock()
	reps := append([]autoproto.RunHumanReplyParams(nil), fn.humanReps...)
	fn.mu.Unlock()
	if len(reps) != 1 || reps[0].RequestID != syncReqID1 || reps[0].Reply != "4/super-secret-recovery-oauth-code" {
		t.Fatalf("expected recovered human_reply for %q, got %+v", syncReqID1, reps)
	}

	// 3. Test synchronous needs_human emitted inside RPCNodeRunStart (post-hibernation resume).
	_ = fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate", nil, nil).Body.Close()

	const syncReqID2 = "agy-auth-sync-start-2"
	fn.rpc.Handle(autoproto.RPCNodeRunStart, func(callCtx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStarts = append(fn.runStarts, p)
		fn.mu.Unlock()

		evPayload, _ := json.Marshal(map[string]any{
			"request_id": syncReqID2,
			"kind":       "auth_login",
			"provider":   "antigravity",
			"auth_url":   "https://accounts.google.com/o/oauth2/v2/auth?client_id=test2",
			"question":   "Sign in with Google",
		})
		_ = fn.rpc.Call(callCtx, autoproto.RPCServerRunEvent, autoproto.RunEventNotification{
			RunID:     p.RunID,
			EnvID:     p.EnvID,
			Type:      autoproto.EventHumanRequest,
			Payload:   evPayload,
			Timestamp: time.Now().UTC(),
		}, nil)
		_ = fn.rpc.Call(callCtx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
			RunID:                 p.RunID,
			EnvID:                 p.EnvID,
			State:                 autoproto.RunStateNeedsHuman,
			Reason:                "Waiting for Google Antigravity sign-in",
			PendingHumanRequestID: syncReqID2,
		}, nil)
		return map[string]bool{"ok": true}, nil
	})

	resp2 := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Wake hibernated Antigravity run",
	}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("resume message status=%d", resp2.StatusCode)
	}
	resp2.Body.Close()

	afterStart, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun after start: %v", err)
	}
	if afterStart.State != autoproto.RunStateNeedsHuman || afterStart.PendingHumanRequestID != syncReqID2 {
		t.Fatalf("RPCNodeRunStart clobbered synchronous needs_human! state=%q pending_human_request_id=%q",
			afterStart.State, afterStart.PendingHumanRequestID)
	}

	// 4. Simulate litchi-server restart WHILE the post-resume Antigravity run is waiting
	//    in needs_human(syncReqID2): pasting the OAuth code must route to RPCNodeRunHumanReply
	//    (redacted!) and MUST NOT re-trigger RPCNodeRunStart!
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envStartingRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	const rawOAuthCode = "4/0AanRRrt-post-restart-secret-oauth-code"
	resp3 := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": rawOAuthCode,
	}, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("post-restart OAuth reply status=%d", resp3.StatusCode)
	}
	resp3.Body.Close()

	fn.mu.Lock()
	startsAfterOAuth := len(fn.runStarts)
	repsAfterOAuth := append([]autoproto.RunHumanReplyParams(nil), fn.humanReps...)
	fn.mu.Unlock()
	if startsAfterOAuth != 2 {
		t.Fatalf("expected OAuth reply after server restart NOT to re-trigger RPCNodeRunStart (starts=%d, want 2)", startsAfterOAuth)
	}
	if len(repsAfterOAuth) != 2 || repsAfterOAuth[1].RequestID != syncReqID2 || repsAfterOAuth[1].Reply != rawOAuthCode {
		t.Fatalf("expected OAuth reply routed to RPCNodeRunHumanReply for %q, got %+v", syncReqID2, repsAfterOAuth)
	}
	allEvents, err := s.mod.Store().ListRunEvents(ctx, run.ID, 0)
	if err != nil {
		t.Fatalf("ListRunEvents: %v", err)
	}
	for _, ev := range allEvents {
		if strings.Contains(string(ev.Payload), rawOAuthCode) {
			t.Fatalf("SECRET LEAK: raw OAuth code leaked into run_event seq=%d type=%s payload=%s", ev.Seq, ev.Type, string(ev.Payload))
		}
	}
}

// TestExactRun7454ProductionStateTriggersRunStartWithClaudeCode reproduces the exact live
// SQLite + v0.4.3 node state of run_7454edb0c6cb (state="running", cli_adapter="claude-code",
// pending_human_request_id="", env.state="running" after L1 resume, post-boot stray
// auth_login human_request + needs_human + user_message events from pre-v0.6.1-beta.5,
// and v0.4.3 node holding agyLoginActive=true) and verifies that upgrading litchi-server
// and sending the next message immediately dispatches RPCNodeRunStart(CLIAdapter="claude-code"),
// cancelling agyLoginActive and preserving subsequent turns across server restarts.
func TestExactRun7454ProductionStateTriggersRunStartWithClaudeCode(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("vps-v0.4.3")
	ctx := context.Background()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":          "run_7454edb0c6cb repro",
		"prompt":         "Initial Claude task",
		"cli_adapter":    "claude-code",
		"blueprint_yaml": "version: 1\nagent:\n  default_cli: antigravity\n  browser: false\n",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)
	waitForRunStartCount(t, fn, 1)

	// Complete initial turn -> hibernate -> Layer-1 resume.
	_ = fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate", nil, nil).Body.Close()
	time.Sleep(5 * time.Millisecond)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/resume", map[string]any{"wait_ready": true}, nil).Body.Close()

	// Simulate what happened on pre-v0.6.1-beta.5 + vps v0.4.3 right after L1 resume:
	// v0.4.3 fell back to default_cli=antigravity, set agyLoginActive=true, emitted
	// auth_login human_request + needs_human, and old server clobbered state="running",
	// pending_human_request_id="" and appended user_message.
	agyLoginActive := true
	evPayload, _ := json.Marshal(map[string]any{
		"request_id": "agy-auth-wedged-7454",
		"kind":       "auth_login",
		"provider":   "antigravity",
		"auth_url":   "https://accounts.google.com/o/oauth2/v2/auth?client_id=wedged",
		"question":   "Sign in with your Google account to authenticate Antigravity.",
	})
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventHumanRequest, evPayload)
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventStateChange, json.RawMessage(`{"state":"needs_human","reason":"Waiting for Google Antigravity sign-in","pending_human_request_id":"agy-auth-wedged-7454"}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventUserMessage, json.RawMessage(`{"message":"Previous wedged message"}`))
	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateRunning, ""); err != nil {
		t.Fatalf("simulate clobbered running state: %v", err)
	}

	// Simulate vps v0.4.3 RPC behavior: send_message fails while agyLoginActive==true,
	// whereas node.run.start calls cancelAgyLogin() and emits synchronous running("agent starting").
	fn.rpc.Handle(autoproto.RPCNodeRunSendMessage, func(callCtx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		active := agyLoginActive
		fn.mu.Unlock()
		if active {
			return nil, &l1proto.RPCError{
				Code:    -32000,
				Message: "google antigravity login is in progress; reply to the pending login request with the authorization code, 'retry', or 'cancel'",
			}
		}
		return map[string]bool{"ok": true}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunStart, func(callCtx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		agyLoginActive = false // v0.4.3 rpcAgentStart calls r.cancelAgyLogin()
		fn.runStarts = append(fn.runStarts, p)
		fn.mu.Unlock()
		_ = fn.rpc.Call(callCtx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
			RunID:  p.RunID,
			EnvID:  p.EnvID,
			State:  autoproto.RunStateRunning,
			Reason: "agent starting",
		}, nil)
		return map[string]bool{"ok": true}, nil
	})

	// Simulate upgrading & restarting litchi-server on v0.6.1-beta.5 (empty in-memory maps).
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envStartingRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	// Send the very next message -> MUST dispatch RPCNodeRunStart(CLIAdapter="claude-code") directly!
	nextResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Continue with Claude right now",
	}, nil)
	if nextResp.StatusCode != http.StatusOK {
		t.Fatalf("next message on run_7454 repro status=%d", nextResp.StatusCode)
	}
	nextResp.Body.Close()

	fn.mu.Lock()
	starts := len(fn.runStarts)
	msgs := len(fn.runMsgs)
	stillLogin := agyLoginActive
	lastStart := fn.runStarts[starts-1]
	fn.mu.Unlock()

	if starts != 2 || msgs != 0 {
		t.Fatalf("expected direct RPCNodeRunStart without hitting RPCNodeRunSendMessage (starts=%d msgs=%d)", starts, msgs)
	}
	if stillLogin || lastStart.CLIAdapter != "claude-code" ||
		!strings.Contains(lastStart.Prompt, "Initial Claude task") ||
		!strings.Contains(lastStart.Prompt, "Previous wedged message") ||
		!strings.Contains(lastStart.Prompt, "Continue with Claude right now") {
		t.Fatalf("expected agyLoginActive=false, CLIAdapter=claude-code, and continuity prompt, got agyLoginActive=%v start=%+v", stillLogin, lastStart)
	}

	// Simulate ANOTHER litchi-server restart in the SAME boot cycle after synchronous
	// RPCServerRunState("agent starting") -> next message must use RPCNodeRunSendMessage!
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envStartingRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	followResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Follow-up in same initialized boot after restart",
	}, nil)
	if followResp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up after second restart status=%d", followResp.StatusCode)
	}
	followResp.Body.Close()

	fn.mu.Lock()
	finalStarts := len(fn.runStarts)
	finalMsgs := len(fn.runMsgs)
	fn.mu.Unlock()
	if finalStarts != 2 || finalMsgs != 1 {
		t.Fatalf("expected RPCNodeRunSendMessage after already-initialized boot restart (starts=%d msgs=%d)", finalStarts, finalMsgs)
	}
}

// TestRun7454Seq204AdapterDriftAndSessionContinuityPrompt reproduces the exact
// run_7454edb0c6cb seq 204 failure mode end-to-end:
//  1. run.CLIAdapter == "claude-code" completes earlier work in boot 1 creating
//     commits a15ac6b93 and 43a27ece1.
//  2. Environment hibernates and resumes at T1 (new boot cycle, e.g. boot 33).
//  3. At T2 > T1, an idle agy login link expires and emits progress(phase:"auth",
//     "Sign-in link expired...") + state_change(ready_for_review, "Sign-in link expired...").
//     needsRunStartOnRunningEnv MUST still return true (auth expiry is not Claude execution!).
//  4. Even after T3 > T1 where Antigravity initialized (log with conversation_id) and
//     emitted tool_call + assistant_message (plus a legacy user_message checkpoint lacking
//     cli_adapter), needsRunStartOnRunningEnv MUST still return true because the active
//     adapter in the current boot ("antigravity") != canonicalCLIAdapter(run.CLIAdapter) ("claude-code").
//  5. Sending "Push the 2 commits now" dispatches RPCNodeRunStart(CLIAdapter="claude-code")
//     with a Session Continuity Prompt containing commits a15ac6b93 and 43a27ece1 + the
//     current user message, while EventUserMessage in SQLite records ONLY the raw message
//     "Push the 2 commits now" (with env_boot_seq + cli_adapter="claude-code").
//  6. A subsequent turn in the SAME boot takes the fast in-session RPCNodeRunSendMessage
//     path (needsRunStartOnRunningEnv == false), both in-memory and across server restarts.
func TestRun7454Seq204AdapterDriftAndSessionContinuityPrompt(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("vps-v0.4.3-seq204")
	ctx := context.Background()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":          "Fix payment webhook idempotency & push branch",
		"prompt":         "Implement idempotency guard and unit tests on the feature branch.",
		"cli_adapter":    "claude-code",
		"blueprint_yaml": "version: 1\nagent:\n  default_cli: antigravity\n  browser: false\n",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)
	waitForRunStartCount(t, fn, 1)

	// Record rich multi-turn Claude Code execution history in the initial boot:
	// commits a15ac6b93 and 43a27ece1.
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventLog,
		json.RawMessage(`{"subtype":"init","model":"claude-sonnet-4-5","session_id":"claude-sess-boot1"}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventToolCall,
		json.RawMessage(`{"id":"tu_git_1","name":"Bash","input":{"command":"git commit -m 'feat: add idempotency key' && git rev-parse --short HEAD"}}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventAssistantMessage,
		json.RawMessage(`{"text":"Implemented the idempotency guard and tests across commits a15ac6b93 and 43a27ece1 on branch litchi/fix-idempotency."}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventUserMessage,
		json.RawMessage(`{"message":"Great, run the test suite once more before pushing."}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventAssistantMessage,
		json.RawMessage(`{"text":"All 48 unit tests pass cleanly on HEAD (43a27ece1). Ready to push whenever you confirm."}`))

	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("ready_for_review before hibernate: %v", err)
	}

	// Hibernate and resume at T1 (simulating boot 33).
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate", nil, nil).Body.Close()
	time.Sleep(10 * time.Millisecond)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/resume", map[string]any{"wait_ready": true}, nil).Body.Close()

	envBoot33, err := s.hub.GetEnvironment(ctx, run.EnvironmentID)
	if err != nil {
		t.Fatalf("GetEnvironment: %v", err)
	}
	curBootSeq, bootAt, _, _ := s.mod.inspectEnvBootHistory(ctx, envBoot33)
	if curBootSeq <= 0 || bootAt.IsZero() {
		t.Fatalf("expected positive curBootSeq and non-zero bootAt after resume, got seq=%d bootAt=%v", curBootSeq, bootAt)
	}

	// Simulate litchi-server restart (empty in-memory maps) before T2 auth-expiry events.
	time.Sleep(10 * time.Millisecond)
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envStartingRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	// T2 > T1 (08:50:39): idle agy login link expires and emits auth progress + ready_for_review.
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventProgress,
		json.RawMessage(`{"phase":"auth","summary":"Sign-in link expired after 10m; send a message to retry."}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventStateChange,
		json.RawMessage(`{"state":"ready_for_review","reason":"Sign-in link expired after 10m; send a message to retry."}`))

	curRun, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if !s.mod.needsRunStartOnRunningEnv(ctx, envBoot33, curRun) {
		t.Fatalf("Bug A regression (08:50:39): needsRunStartOnRunningEnv returned false after auth-expiry progress + ready_for_review!")
	}

	// T3 > T1 (09:16:30 / seq 191..204): Antigravity actually initialized and replied in this boot,
	// plus a redacted auth_login human_reply and even a legacy user_message with env_boot_seq (no cli_adapter).
	time.Sleep(10 * time.Millisecond)
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventHumanReply,
		json.RawMessage(`{"request_id":"agy-auth-1","reply":"Authorization code submitted (redacted)","message":"Authorization code submitted (redacted)","redacted":true,"kind":"auth_login"}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventLog,
		json.RawMessage(`{"subtype":"init","conversation_id":"0f71e297-aaaa-bbbb-cccc-1234567890ab","model":"gemini-2.5-pro"}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventToolCall,
		json.RawMessage(`{"id":"step-1","name":"run_command","input":{"command":"pwd"}}`))
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventAssistantMessage,
		json.RawMessage(`{"text":"I am Antigravity starting fresh; what would you like me to do?"}`))
	legacyBootCheckpoint, _ := json.Marshal(map[string]any{
		"message":      "Wait why did you lose context?",
		"env_boot_seq": curBootSeq,
	})
	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventUserMessage, legacyBootCheckpoint)

	if !s.mod.needsRunStartOnRunningEnv(ctx, envBoot33, curRun) {
		t.Fatalf("Bug A regression (seq 204): needsRunStartOnRunningEnv returned false despite Antigravity init log on a claude-code run!")
	}

	// Now user sends "Push the 2 commits now" -> MUST dispatch RPCNodeRunStart(CLIAdapter="claude-code")
	// with full prior context in RunStartParams.Prompt, and record ONLY raw msg in EventUserMessage!
	const pushMsg = "Push the 2 commits now"
	pushResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": pushMsg,
	}, nil)
	if pushResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /messages status=%d", pushResp.StatusCode)
	}
	var pushBody struct {
		OK    bool               `json:"ok"`
		Event autostore.RunEvent `json:"event"`
	}
	decodeJSON(t, pushResp, &pushBody)

	fn.mu.Lock()
	startsAfterPush := len(fn.runStarts)
	msgsAfterPush := len(fn.runMsgs)
	var healedStart autoproto.RunStartParams
	if startsAfterPush >= 2 {
		healedStart = fn.runStarts[startsAfterPush-1]
	}
	fn.mu.Unlock()

	if startsAfterPush != 2 || msgsAfterPush != 0 {
		t.Fatalf("expected RPCNodeRunStart (starts=2, send_message=0), got starts=%d send_message=%d", startsAfterPush, msgsAfterPush)
	}
	if healedStart.CLIAdapter != "claude-code" {
		t.Fatalf("expected CLIAdapter=claude-code, got %q", healedStart.CLIAdapter)
	}
	for _, wantSubstr := range []string{
		"Fix payment webhook idempotency & push branch",
		"Implement idempotency guard and unit tests on the feature branch.",
		"commits a15ac6b93 and 43a27ece1",
		"All 48 unit tests pass cleanly on HEAD (43a27ece1).",
		pushMsg,
	} {
		if !strings.Contains(healedStart.Prompt, wantSubstr) {
			t.Fatalf("expected RunStartParams.Prompt to contain %q, got:\n%s", wantSubstr, healedStart.Prompt)
		}
	}
	for _, forbiddenSubstr := range []string{
		"Authorization code submitted (redacted)",
		"Sign-in link expired",
		"0f71e297-aaaa-bbbb-cccc-1234567890ab",
	} {
		if strings.Contains(healedStart.Prompt, forbiddenSubstr) {
			t.Fatalf("expected RunStartParams.Prompt NOT to include auth/log noise %q, got:\n%s", forbiddenSubstr, healedStart.Prompt)
		}
	}

	// Verify EventUserMessage in SQLite stores ONLY raw "Push the 2 commits now" + env_boot_seq + cli_adapter="claude-code"!
	var storedUserPayload struct {
		Message    string `json:"message"`
		EnvBootSeq int64  `json:"env_boot_seq"`
		CLIAdapter string `json:"cli_adapter"`
	}
	if err := json.Unmarshal(pushBody.Event.Payload, &storedUserPayload); err != nil {
		t.Fatalf("unmarshal EventUserMessage payload: %v", err)
	}
	if storedUserPayload.Message != pushMsg {
		t.Fatalf("expected EventUserMessage.message == %q (zero prompt bloat), got %q", pushMsg, storedUserPayload.Message)
	}
	if storedUserPayload.EnvBootSeq != curBootSeq || storedUserPayload.CLIAdapter != "claude-code" {
		t.Fatalf("expected EventUserMessage env_boot_seq=%d cli_adapter=claude-code, got %+v", curBootSeq, storedUserPayload)
	}

	// Subsequent turn in the SAME boot after claude-code initialized:
	// 1. First verify fast in-memory path (needsRunStartOnRunningEnv == false).
	curRun, _ = s.mod.Store().GetRun(ctx, run.ID)
	if s.mod.needsRunStartOnRunningEnv(ctx, envBoot33, curRun) {
		t.Fatalf("expected needsRunStartOnRunningEnv == false in same boot after claude-code re-init (in-memory)")
	}
	// 2. Also simulate a litchi-server restart (clearing in-memory maps) AND claude-code init log:
	//    needsRunStartOnRunningEnv MUST STILL return false and route via fast RPCNodeRunSendMessage!
	s.mod.envInitMu.Lock()
	s.mod.envInitializedRuns = make(map[string]envRunInitRecord)
	s.mod.envStartingRuns = make(map[string]envRunInitRecord)
	s.mod.envNeedsReinit = make(map[string]bool)
	s.mod.envInitMu.Unlock()

	if s.mod.needsRunStartOnRunningEnv(ctx, envBoot33, curRun) {
		t.Fatalf("expected needsRunStartOnRunningEnv == false across server restart after env_boot_seq=%d cli_adapter=claude-code checkpoint", curBootSeq)
	}

	_, _ = s.mod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventLog,
		json.RawMessage(`{"subtype":"init","cli_adapter":"claude-code","model":"claude-sonnet-4-5","session_id":"claude-sess-boot33"}`))

	followResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Now open the pull request",
	}, nil)
	if followResp.StatusCode != http.StatusOK {
		t.Fatalf("subsequent turn POST /messages status=%d", followResp.StatusCode)
	}
	followResp.Body.Close()

	fn.mu.Lock()
	finalStarts := len(fn.runStarts)
	finalMsgs := len(fn.runMsgs)
	var sentStdinMsg autoproto.RunMessageParams
	if finalMsgs == 1 {
		sentStdinMsg = fn.runMsgs[0]
	}
	fn.mu.Unlock()

	if finalStarts != 2 || finalMsgs != 1 {
		t.Fatalf("expected fast in-session RPCNodeRunSendMessage on subsequent turn (starts=%d, send_message=%d)", finalStarts, finalMsgs)
	}
	if sentStdinMsg.CLIAdapter != "claude-code" || sentStdinMsg.Message != "Now open the pull request" {
		t.Fatalf("unexpected RunMessageParams on subsequent turn: %+v", sentStdinMsg)
	}
}

func TestBuildResumedRunPromptTokenBoundedAndTrimsOldestMiddle(t *testing.T) {
	run := &autostore.AgentRun{
		ID:         "run_long_ctx",
		Title:      "Multi-stage migration with UTF-8 accents (Revisão de Produção 🚀)",
		Prompt:     "Migrate all billing endpoints and preserve backwards compatibility. " + strings.Repeat(" Detailed spec line.", 200),
		CLIAdapter: "claude-code",
	}

	var events []autostore.RunEvent
	seq := int64(1)
	appendEv := func(typ autoproto.EventType, payload any) {
		b, _ := json.Marshal(payload)
		events = append(events, autostore.RunEvent{
			Seq:       seq,
			RunID:     run.ID,
			Type:      typ,
			Payload:   b,
			CreatedAt: time.Now().UTC(),
		})
		seq++
	}

	// 25 turns of ~1,600 chars each (~40,000+ chars total) + noisy logs + redacted secrets.
	for turn := 1; turn <= 25; turn++ {
		appendEv(autoproto.EventUserMessage, map[string]any{
			"message": fmt.Sprintf("Turn-%02d user instruction: validação completa %s", turn, strings.Repeat("x", 650)),
		})
		appendEv(autoproto.EventLog, map[string]any{
			"stream": "stderr",
			"text":   fmt.Sprintf("NOISY_RAW_STDERR_DUMP_%02d_%s", turn, strings.Repeat("Z", 500)),
		})
		for tc := 1; tc <= 8; tc++ {
			appendEv(autoproto.EventToolCall, map[string]any{
				"id":    fmt.Sprintf("tc_%d_%d", turn, tc),
				"name":  "Bash",
				"input": map[string]any{"command": fmt.Sprintf("go test ./pkg/turn%02d/step%d", turn, tc)},
			})
		}
		appendEv(autoproto.EventAssistantMessage, map[string]any{
			"text": fmt.Sprintf("Turn-%02d assistant summary: completed milestone-%02d %s", turn, turn, strings.Repeat("y", 750)),
		})
	}
	appendEv(autoproto.EventHumanReply, map[string]any{
		"request_id": "agy-auth-secret",
		"reply":      "Authorization code submitted (redacted)",
		"redacted":   true,
		"kind":       "auth_login",
	})

	const currentMsg = "Final turn: push milestone-25 and open PR!"
	prompt := buildResumedRunPrompt(run, events, currentMsg)

	if !utf8.ValidString(prompt) {
		t.Fatalf("buildResumedRunPrompt produced invalid UTF-8!")
	}
	if runeCount := utf8.RuneCountInString(prompt); runeCount > maxResumedPromptTotalRunes {
		t.Fatalf("expected resumed prompt <= %d runes, got %d", maxResumedPromptTotalRunes, runeCount)
	}
	// Must preserve Original Run Goal, latest turns (Turn-24, Turn-25), and Current User Message,
	// while trimming middle turns and omitting raw logs & redacted auth replies.
	for _, mustContain := range []string{
		"Revisão de Produção 🚀",
		"Migrate all billing endpoints",
		"Turn-25 user instruction",
		"completed milestone-25",
		"Turn-24 assistant summary",
		currentMsg,
		"omitted for brevity",
	} {
		if !strings.Contains(prompt, mustContain) {
			t.Fatalf("expected bounded prompt to contain %q, got len=%d", mustContain, len(prompt))
		}
	}
	if strings.Contains(prompt, "NOISY_RAW_STDERR_DUMP_") {
		t.Fatalf("expected raw EventLog dumps to be excluded from continuity prompt")
	}
	if strings.Contains(prompt, "Authorization code submitted (redacted)") {
		t.Fatalf("expected redacted auth_login human_reply to be excluded from continuity prompt")
	}
}

func TestCanonicalCLIAdapterAndLiveInitDriftInvalidation(t *testing.T) {
	cases := map[string]string{
		"":              "claude-code",
		"claude":        "claude-code",
		"CLAUDE-CODE":   "claude-code",
		"agy":           "antigravity",
		" Antigravity ": "antigravity",
		"codex":         "codex",
		"OpenCode":      "opencode",
	}
	for in, want := range cases {
		if got := canonicalCLIAdapter(in); got != want {
			t.Fatalf("canonicalCLIAdapter(%q) = %q, want %q", in, got, want)
		}
	}

	// Verify live handleRunEventRPC invalidates in-memory envInitializedRuns immediately
	// if a node ever emits a mismatched adapter init log (codex/opencode/antigravity) on a claude-code run.
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-live-drift")
	ctx := context.Background()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":       "Live Drift Guard Run",
		"prompt":      "Initial task",
		"cli_adapter": "claude-code",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)
	waitForRunStartCount(t, fn, 1)

	// Wait until startRunAsync marks the environment initialized in memory.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		env, _ := s.hub.GetEnvironment(ctx, run.EnvironmentID)
		if env != nil && !s.mod.needsRunStartOnRunningEnv(ctx, env, &run) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Node unexpectedly emits a Codex thread.started log on this claude-code run via RPCServerRunEvent.
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunEvent, autoproto.RunEventNotification{
		RunID:     run.ID,
		EnvID:     run.EnvironmentID,
		Type:      autoproto.EventLog,
		Payload:   json.RawMessage(`{"subtype":"thread.started","thread_id":"thr_unexpected_drift"}`),
		Timestamp: time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("RPCServerRunEvent: %v", err)
	}

	env, _ := s.hub.GetEnvironment(ctx, run.EnvironmentID)
	if !s.mod.needsRunStartOnRunningEnv(ctx, env, &run) {
		t.Fatalf("expected needsRunStartOnRunningEnv == true immediately after live mismatched Codex init log!")
	}
}

func TestTakeoverLifecycleStartupAttachVNCDisconnectFollowupAndHibernateSelfHeal(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-takeover-lifecycle")
	fn.mu.Lock()
	fn.onTCP = func(sh l1proto.StreamHeader, conn net.Conn) {
		defer conn.Close()
		_, _ = conn.Write([]byte("RFB 003.008\n"))
		_, _ = io.Copy(io.Discard, conn)
	}
	fn.mu.Unlock()
	ctx := context.Background()

	createResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":       "VNC Takeover Lifecycle Run",
		"prompt":      "Initial task",
		"cli_adapter": "claude-code",
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", createResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, createResp, &run)
	waitForRunStartCount(t, fn, 1)

	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("set ready_for_review: %v", err)
	}

	var publishedMu sync.Mutex
	var publishedTakeoverStates []bool
	unsubObs := s.mod.Broker().RegisterObserver(func(ev RunStreamEnvelope) {
		if ev.Run != nil && ev.Run.ID == run.ID {
			publishedMu.Lock()
			publishedTakeoverStates = append(publishedTakeoverStates, ev.Run.TakeoverActive)
			publishedMu.Unlock()
		}
	})
	defer unsubObs()

	// 1. VNC WebSocket connect + takeover=true -> closing the last VNC WS auto-clears takeover_active=false
	//    on non-needs_human runs, unblocking idle VM hibernation!
	wsBase := "ws" + strings.TrimPrefix(s.server.URL, "http")
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()

	vnc1, _, err := websocket.Dial(wsCtx, wsBase+"/ws/v1/runs/"+run.ID+"/vnc", &websocket.DialOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatalf("dial vnc1: %v", err)
	}
	_, _, _ = vnc1.Read(wsCtx)

	vnc2, _, err := websocket.Dial(wsCtx, wsBase+"/ws/v1/runs/"+run.ID+"/vnc", &websocket.DialOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatalf("dial vnc2: %v", err)
	}
	_, _, _ = vnc2.Read(wsCtx)

	tkResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/takeover", map[string]any{"active": true}, nil)
	if tkResp.StatusCode != http.StatusOK {
		t.Fatalf("enable takeover status=%d", tkResp.StatusCode)
	}
	tkResp.Body.Close()

	blocking, err := s.mod.Store().HasBlockingRunForHibernation(ctx, run.EnvironmentID)
	if err != nil || !blocking {
		t.Fatalf("expected takeover_active=true to block idle hibernation while VNC WS is open (blocking=%v err=%v)", blocking, err)
	}

	// Closing 1 of 2 VNC connections keeps takeover_active=true.
	_ = vnc1.Close(websocket.StatusNormalClosure, "")
	time.Sleep(40 * time.Millisecond)
	if cur, gErr := s.mod.Store().GetRun(ctx, run.ID); gErr != nil || !cur.TakeoverActive {
		t.Fatalf("expected takeover_active to stay true while 2nd VNC WS remains connected, got %+v", cur)
	}

	// Closing the last VNC connection drops active count to 0 -> auto-clears takeover_active=false!
	_ = vnc2.Close(websocket.StatusNormalClosure, "")
	waitFor(t, 3*time.Second, func() bool {
		cur, gErr := s.mod.Store().GetRun(ctx, run.ID)
		return gErr == nil && cur != nil && !cur.TakeoverActive
	}, "takeover auto-cleared after last VNC WS disconnect")

	blocking, err = s.mod.Store().HasBlockingRunForHibernation(ctx, run.EnvironmentID)
	if err != nil || blocking {
		t.Fatalf("expected HasBlockingRunForHibernation=false after VNC disconnect cleared takeover, got blocking=%v err=%v", blocking, err)
	}

	// 2. Follow-up message (deliverMessageToRun) with 0 VNC WS connections clears leaked takeover_active=true.
	if err := s.mod.Store().UpdateRunTakeover(ctx, run.ID, true); err != nil {
		t.Fatalf("set leaked takeover_active: %v", err)
	}
	msgResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "Run follow-up turn without VNC open",
	}, nil)
	if msgResp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up message status=%d", msgResp.StatusCode)
	}
	msgResp.Body.Close()

	curAfterFollowup, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil || curAfterFollowup.TakeoverActive {
		t.Fatalf("expected deliverMessageToRun with 0 VNC WS to clear takeover_active, got %+v err=%v", curAfterFollowup, err)
	}

	// 3. Hibernate / Resume lifecycle hooks clear leaked takeover_active on ready_for_review runs and PublishRun!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("set ready_for_review: %v", err)
	}
	if err := s.mod.Store().UpdateRunTakeover(ctx, run.ID, true); err != nil {
		t.Fatalf("seed leaked takeover before hibernate: %v", err)
	}
	publishedMu.Lock()
	pubCountBeforeHib := len(publishedTakeoverStates)
	publishedMu.Unlock()

	hibResp := s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate?force=true", nil, nil)
	if hibResp.StatusCode != http.StatusOK {
		t.Fatalf("hibernate status=%d", hibResp.StatusCode)
	}
	hibResp.Body.Close()

	curAfterHib, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil || curAfterHib.State != autoproto.RunStateReadyForReview || curAfterHib.TakeoverActive {
		t.Fatalf("expected ready_for_review preserved & takeover_active cleared on hibernate, got %+v err=%v", curAfterHib, err)
	}
	publishedMu.Lock()
	sawFalsePublishOnHib := false
	for _, st := range publishedTakeoverStates[pubCountBeforeHib:] {
		if !st {
			sawFalsePublishOnHib = true
		}
	}
	publishedMu.Unlock()
	if !sawFalsePublishOnHib {
		t.Fatalf("expected EnvLifecycleHook to PublishRun with takeover_active=false on hibernate")
	}

	// Seed takeover_active=1 while hibernated, then resume -> AfterResume clears & publishes!
	if err := s.mod.Store().UpdateRunTakeover(ctx, run.ID, true); err != nil {
		t.Fatalf("seed takeover before resume: %v", err)
	}
	resResp := s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/resume", map[string]any{"wait_ready": true}, nil)
	if resResp.StatusCode != http.StatusOK {
		t.Fatalf("resume status=%d", resResp.StatusCode)
	}
	resResp.Body.Close()

	curAfterRes, err := s.mod.Store().GetRun(ctx, run.ID)
	if err != nil || curAfterRes.TakeoverActive {
		t.Fatalf("expected AfterResume to clear takeover_active, got %+v err=%v", curAfterRes, err)
	}

	// 4. Startup recovery: persisting takeover_active=1 in SQLite and attaching a fresh Hub/Module
	//    calls ClearAllRunTakeovers(ctx) immediately on Attach!
	if err := s.mod.Store().UpdateRunTakeover(ctx, run.ID, true); err != nil {
		t.Fatalf("seed persisted stale takeover before restart: %v", err)
	}
	restartedHub := hub.New(hub.Config{
		Store:             s.store,
		DataDir:           t.TempDir(),
		NodeToken:         "restart-token",
		AutonomousEnabled: true,
		IdleSweepInterval: -1,
	})
	defer restartedHub.Close()
	restartedMod, err := Attach(restartedHub, Config{CronInterval: -1})
	if err != nil {
		t.Fatalf("Attach on simulated restart: %v", err)
	}
	curAfterAttach, err := restartedMod.Store().GetRun(ctx, run.ID)
	if err != nil || curAfterAttach.TakeoverActive {
		t.Fatalf("expected Attach startup recovery to self-heal persisted takeover_active=1 -> false, got %+v err=%v", curAfterAttach, err)
	}
}
