package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestChatSessionAndMessageCRUDAndCascade(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	draft := &workspace.FlowSpec{
		ID:       "10-incidents",
		Name:     "Incidents Flow",
		Enabled:  true,
		Priority: 10,
		Nodes: []workspace.NodeSpec{
			{
				ID:       "n_trig",
				Type:     workspace.NodeTypeTrigger,
				Label:    "Trigger",
				Position: workspace.Position{X: 80, Y: 180},
				Config:   map[string]any{"channels": []any{"#incidents"}},
			},
		},
		Edges: []workspace.EdgeSpec{},
	}

	sess1, err := bs.CreateChatSession(ctx, brainstore.ChatSession{
		FlowID:            "10-incidents",
		FlowRunID:         "fr_abc",
		Title:             "Ajustar triagem de incidentes",
		Harness:           "claude",
		Model:             "claude-sonnet-4-20250514",
		Status:            brainstore.ChatSessionStatusRunning,
		ExternalSessionID: "ext_sess_1",
		DraftFlow:         draft,
		DraftRev:          2,
	})
	if err != nil {
		t.Fatalf("CreateChatSession: %v", err)
	}
	if sess1.ID == "" || sess1.DraftFlow == nil || len(sess1.DraftFlow.Nodes) != 1 || sess1.DraftRev != 2 {
		t.Fatalf("unexpected created session: %+v", sess1)
	}

	sess2, err := bs.CreateChatSession(ctx, brainstore.ChatSession{
		FlowID:  "90-default-triage",
		Harness: "codex",
	})
	if err != nil {
		t.Fatalf("CreateChatSession #2: %v", err)
	}
	if sess2.Title != "Nova conversa" || sess2.Status != brainstore.ChatSessionStatusIdle {
		t.Fatalf("expected default title and idle status, got %+v", sess2)
	}

	// Filter by flow_id and limit.
	filtered, err := bs.ListChatSessions(ctx, brainstore.ChatSessionFilter{FlowID: "10-incidents"})
	if err != nil {
		t.Fatalf("ListChatSessions filtered: %v", err)
	}
	if len(filtered) != 1 || filtered[0].ID != sess1.ID {
		t.Fatalf("expected 1 filtered session (%s), got %+v", sess1.ID, filtered)
	}

	limited, err := bs.ListChatSessions(ctx, brainstore.ChatSessionFilter{Limit: 1})
	if err != nil {
		t.Fatalf("ListChatSessions limit=1: %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("expected 1 session with limit=1, got %d", len(limited))
	}

	// RecoverInterruptedChatSessions resets running -> idle.
	recovered, err := bs.RecoverInterruptedChatSessions(ctx)
	if err != nil {
		t.Fatalf("RecoverInterruptedChatSessions: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered session, got %d", recovered)
	}
	reloaded1, err := bs.GetChatSession(ctx, sess1.ID)
	if err != nil {
		t.Fatalf("GetChatSession: %v", err)
	}
	if reloaded1.Status != brainstore.ChatSessionStatusIdle {
		t.Fatalf("expected status idle after recovery, got %q", reloaded1.Status)
	}

	// UpdateChatSession.
	reloaded1.Harness = "agy"
	reloaded1.Model = "gemini-2.5-pro"
	reloaded1.DraftRev = 5
	updated1, err := bs.UpdateChatSession(ctx, *reloaded1)
	if err != nil {
		t.Fatalf("UpdateChatSession: %v", err)
	}
	if updated1.Harness != "agy" || updated1.Model != "gemini-2.5-pro" || updated1.DraftRev != 5 {
		t.Fatalf("unexpected updated session: %+v", updated1)
	}

	// Insert user & assistant messages with tool calls, draft diff, and workspace mutations.
	uMsg, err := bs.InsertChatMessage(ctx, brainstore.ChatMessage{
		SessionID: sess1.ID,
		Role:      brainstore.ChatRoleUser,
		Content:   "Adicione um gate de urgência e crie um agente especialista.",
	})
	if err != nil {
		t.Fatalf("InsertChatMessage user: %v", err)
	}
	if len(uMsg.ToolCalls) != 0 || len(uMsg.WorkspaceMutations) != 0 {
		t.Fatalf("expected empty non-nil slices on user message: %+v", uMsg)
	}

	aMsg, err := bs.InsertChatMessage(ctx, brainstore.ChatMessage{
		SessionID: sess1.ID,
		Role:      brainstore.ChatRoleAssistant,
		Content:   "Pronto! Atualizei o fluxo e criei o agente.",
		Thought:   "Analisando o DAG atual antes de adicionar o gate.",
		ToolCalls: []brainstore.ChatToolCall{
			{
				CallID:   "call_1",
				ToolName: "workflow_apply_draft",
				Status:   brainstore.ToolCallStatusRunning,
				Input:    map[string]any{"raw_yaml": "id: 10-incidents"},
			},
		},
	})
	if err != nil {
		t.Fatalf("InsertChatMessage assistant: %v", err)
	}
	if aMsg.ToolCalls[0].ID != "call_1" || aMsg.ToolCalls[0].Name != "workflow_apply_draft" {
		t.Fatalf("expected normalized tool call ID/Name, got %+v", aMsg.ToolCalls[0])
	}

	// UpdateChatMessage with completed tool call, DraftDiff, and WorkspaceMutation.
	aMsg.ToolCalls[0].Status = brainstore.ToolCallStatusCompleted
	aMsg.ToolCalls[0].Output = map[string]any{"ok": true}
	aMsg.DraftDiff = &brainstore.DraftDiff{
		AddedNodeIDs: []string{"n_gate_urgency"},
		Summary:      "+1 nó",
	}
	aMsg.WorkspaceMutations = []brainstore.WorkspaceMutation{
		{
			Kind:            brainstore.MutationKindAgent,
			TargetID:        "sre-specialist",
			Action:          brainstore.MutationActionCreated,
			Summary:         "Agente sre-specialist criado",
			PreviousContent: "",
			Agent: &workspace.AgentSpec{
				ID:      "sre-specialist",
				Name:    "SRE Specialist",
				Harness: "claude",
			},
		},
	}
	updatedMsg, err := bs.UpdateChatMessage(ctx, *aMsg)
	if err != nil {
		t.Fatalf("UpdateChatMessage: %v", err)
	}
	if updatedMsg.DraftDiff == nil || len(updatedMsg.DraftDiff.AddedNodeIDs) != 1 || updatedMsg.DraftDiff.UpdatedNodeIDs == nil {
		t.Fatalf("unexpected draft_diff roundtrip: %+v", updatedMsg.DraftDiff)
	}
	if len(updatedMsg.WorkspaceMutations) != 1 || updatedMsg.WorkspaceMutations[0].Agent == nil || updatedMsg.WorkspaceMutations[0].Agent.ID != "sre-specialist" {
		t.Fatalf("unexpected workspace_mutations roundtrip: %+v", updatedMsg.WorkspaceMutations)
	}

	msgs, err := bs.ListChatMessages(ctx, sess1.ID)
	if err != nil {
		t.Fatalf("ListChatMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].ID != uMsg.ID || msgs[1].ID != aMsg.ID {
		t.Fatalf("unexpected message list ordering: %+v", msgs)
	}

	// DeleteChatSession cascades to brain_chat_messages.
	if err := bs.DeleteChatSession(ctx, sess1.ID); err != nil {
		t.Fatalf("DeleteChatSession: %v", err)
	}
	if _, err := bs.GetChatSession(ctx, sess1.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete session, got %v", err)
	}
	if _, err := bs.GetChatMessage(ctx, aMsg.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected cascaded ErrNotFound on message after session delete, got %v", err)
	}
}

func TestChatStoreConcurrentReadWriteSafety(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	sess, err := bs.CreateChatSession(ctx, brainstore.ChatSession{
		FlowID:  "10-incidents",
		Harness: "claude",
	})
	if err != nil {
		t.Fatalf("CreateChatSession: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg, iErr := bs.InsertChatMessage(ctx, brainstore.ChatMessage{
				SessionID: sess.ID,
				Role:      brainstore.ChatRoleAssistant,
				Content:   fmt.Sprintf("chunk-%d", i),
			})
			if iErr != nil {
				t.Errorf("InsertChatMessage %d: %v", i, iErr)
				return
			}
			msg.Content += "-done"
			if _, uErr := bs.UpdateChatMessage(ctx, *msg); uErr != nil {
				t.Errorf("UpdateChatMessage %d: %v", i, uErr)
			}
			if _, lErr := bs.ListChatMessages(ctx, sess.ID); lErr != nil {
				t.Errorf("ListChatMessages %d: %v", i, lErr)
			}
		}()
	}
	wg.Wait()

	msgs, err := bs.ListChatMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListChatMessages final: %v", err)
	}
	if len(msgs) != 12 {
		t.Fatalf("expected 12 persisted messages, got %d", len(msgs))
	}

	// Verify targeted column updaters never clobber concurrent draft/status/external_session_id fields.
	draftFlow := &workspace.FlowSpec{
		ID:       "10-incidents",
		Name:     "Updated Concurrent Draft",
		Enabled:  true,
		Priority: 10,
		Nodes: []workspace.NodeSpec{
			{ID: "n1", Type: workspace.NodeTypeTrigger, Label: "T"},
		},
		Edges: []workspace.EdgeSpec{},
	}
	var colWG sync.WaitGroup
	colWG.Add(3)
	go func() {
		defer colWG.Done()
		if _, uErr := bs.UpdateChatSessionDraft(ctx, sess.ID, "10-incidents", draftFlow); uErr != nil {
			t.Errorf("UpdateChatSessionDraft: %v", uErr)
		}
	}()
	go func() {
		defer colWG.Done()
		if _, uErr := bs.UpdateChatSessionExternalID(ctx, sess.ID, "ext_concurrent_99"); uErr != nil {
			t.Errorf("UpdateChatSessionExternalID: %v", uErr)
		}
	}()
	go func() {
		defer colWG.Done()
		if _, uErr := bs.UpdateChatSessionStatus(ctx, sess.ID, brainstore.ChatSessionStatusRunning); uErr != nil {
			t.Errorf("UpdateChatSessionStatus: %v", uErr)
		}
	}()
	colWG.Wait()

	finalSess, err := bs.GetChatSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetChatSession after concurrent column updates: %v", err)
	}
	if finalSess.DraftFlow == nil || finalSess.DraftFlow.Name != "Updated Concurrent Draft" || finalSess.DraftRev != 1 {
		t.Fatalf("expected concurrent draft update preserved, got %+v", finalSess)
	}
	if finalSess.ExternalSessionID != "ext_concurrent_99" {
		t.Fatalf("expected external_session_id preserved, got %q", finalSess.ExternalSessionID)
	}
	if finalSess.Status != brainstore.ChatSessionStatusRunning {
		t.Fatalf("expected status=running preserved, got %q", finalSess.Status)
	}
}
