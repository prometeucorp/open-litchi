package circuit

import (
	"errors"
	"testing"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

func TestValidateDAGRejectsCyclesAndBuildsParallelWaves(t *testing.T) {
	cyclic := workspace.FlowSpec{
		ID: "cyclic-flow",
		Nodes: []workspace.NodeSpec{
			{ID: "n1", Type: workspace.NodeTypeTrigger, Label: "Trigger"},
			{ID: "n2", Type: workspace.NodeTypeGate, Label: "Gate A"},
			{ID: "n3", Type: workspace.NodeTypeGate, Label: "Gate B"},
		},
		Edges: []workspace.EdgeSpec{
			{ID: "e1", From: "n1", To: "n2"},
			{ID: "e2", From: "n2", To: "n3"},
			{ID: "e3", From: "n3", To: "n2"},
		},
	}
	if _, err := ValidateDAG(cyclic); !errors.Is(err, ErrCycleDetected) {
		t.Fatalf("expected ErrCycleDetected, got %v", err)
	}

	diamond := workspace.FlowSpec{
		ID: "diamond-flow",
		Nodes: []workspace.NodeSpec{
			{ID: "trg", Type: workspace.NodeTypeTrigger, Label: "Trigger"},
			{ID: "cls", Type: workspace.NodeTypeClassifier, Label: "Jev"},
			{ID: "g1", Type: workspace.NodeTypeGate, Label: "Branch 1"},
			{ID: "g2", Type: workspace.NodeTypeGate, Label: "Branch 2"},
			{ID: "out", Type: workspace.NodeTypeOutbox, Label: "Outbox"},
		},
		Edges: []workspace.EdgeSpec{
			{ID: "e1", From: "trg", To: "cls"},
			{ID: "e2", From: "cls", To: "g1"},
			{ID: "e3", From: "cls", To: "g2"},
			{ID: "e4", From: "g1", To: "out"},
			{ID: "e5", From: "g2", To: "out"},
		},
	}
	plan, err := ValidateDAG(diamond)
	if err != nil {
		t.Fatalf("ValidateDAG diamond: %v", err)
	}
	if len(plan.Waves) != 4 {
		t.Fatalf("expected 4 waves (trg -> cls -> [g1,g2] -> out), got %d", len(plan.Waves))
	}
	if len(plan.Waves[2]) != 2 || plan.Waves[2][0].ID != "g1" || plan.Waves[2][1].ID != "g2" {
		t.Fatalf("expected wave 2 to contain parallel branches [g1, g2], got %+v", plan.Waves[2])
	}
}

func TestEvaluateGateAllAnyAndInhibitorySynapse(t *testing.T) {
	all := []workspace.GateCondition{
		{Signal: "is_relevant", Op: ">=", Value: 0.45},
		{Signal: "needs_action", Op: ">=", Value: 0.60},
		{Signal: "action_kind", Op: "==", Value: "engineering"},
		{Signal: "resolves_open_item", Op: "<", Value: 0.65},
	}

	// Active when engineering & not resolved.
	ok, _ := EvaluateGate(all, nil, map[string]any{
		"is_relevant":        0.92,
		"needs_action":       0.88,
		"action_kind":        "engineering",
		"resolves_open_item": 0.12,
	})
	if !ok {
		t.Fatalf("expected gate to activate on engineering signals")
	}

	// Inhibited when resolves_open_item >= 0.65 (inhibitory synapse).
	ok, summary := EvaluateGate(all, nil, map[string]any{
		"is_relevant":        0.92,
		"needs_action":       0.88,
		"action_kind":        "engineering",
		"resolves_open_item": 0.85,
	})
	if ok {
		t.Fatalf("expected gate to inhibit when resolves_open_item=0.85, got summary=%s", summary)
	}

	// Test `any` disjunction.
	anyConds := []workspace.GateCondition{
		{Signal: "needs_engage", Op: ">=", Value: 0.50},
		{Signal: "extract_knowledge", Op: ">=", Value: 0.55},
	}
	if ok, _ := EvaluateGate(nil, anyConds, map[string]any{"needs_engage": 0.10, "extract_knowledge": 0.72}); !ok {
		t.Fatalf("expected gate to activate when second any-condition passes")
	}
	if ok, _ := EvaluateGate(nil, anyConds, map[string]any{"needs_engage": 0.10, "extract_knowledge": 0.20}); ok {
		t.Fatalf("expected gate to inhibit when all any-conditions fail")
	}
}

func TestEvaluateTriggerNodeFilters(t *testing.T) {
	th := brainstore.IncomingThread{
		ID:            "th_1",
		Profile:       "T_CAPIM",
		WorkspaceID:   "T_CAPIM",
		WorkspaceName: "Capim",
		ChannelID:     "C_INC",
		ChannelName:   "incidents",
		ChannelKind:   "public_channel",
		MentionsSelf:  false,
	}
	msgs := []brainstore.ThreadMessage{
		{MessageTS: "1.0", AuthorName: "Alice", IsSelf: false, RenderedText: "Prod 500 spike"},
		{MessageTS: "2.0", AuthorName: "Gustavo", IsSelf: true, RenderedText: "Looking now"},
	}

	// Matches #incidents with hash prefix.
	ok, _ := EvaluateTriggerNode(map[string]any{
		"workspaces":    []string{"Capim"},
		"channel_kinds": []string{"public_channel"},
		"channels":      []string{"#incidents"},
	}, th, msgs)
	if !ok {
		t.Fatalf("expected #incidents trigger to match")
	}

	// Inhibited when require_mention=true and MentionsSelf=false.
	if ok, _ := EvaluateTriggerNode(map[string]any{"require_mention": true}, th, msgs); ok {
		t.Fatalf("expected require_mention=true to inhibit unmentioned thread")
	}

	// Inhibited when ignore_self_last_message=true and last message IsSelf=true.
	if ok, _ := EvaluateTriggerNode(map[string]any{"ignore_self_last_message": true}, th, msgs); ok {
		t.Fatalf("expected ignore_self_last_message=true to inhibit self-replied thread")
	}
}

func TestEvaluateTriggerNodeGitHubSourcesReposAuthoredAndEvents(t *testing.T) {
	prThread := brainstore.IncomingThread{
		ID:            "th_gh_pr_42",
		Source:        brainstore.ThreadSourceGitHub,
		Profile:       "github:octocat",
		WorkspaceName: "GitHub (@octocat)",
		ChannelID:     "acme/payments-api",
		ChannelName:   "acme/payments-api#42",
		ChannelKind:   brainstore.ChannelKindGitHubPR,
		ThreadTS:      "pr:42",
		MentionsSelf:  false,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/payments-api",
			SubjectType:    "PullRequest",
			Number:         42,
			Title:          "Fix webhook retry lock",
			State:          "open",
			AuthorLogin:    "octocat",
			IsAuthoredByMe: true,
			HeadBranch:     "feat/retry-lock",
			BaseBranch:     "main",
			CIStatus:       "failure",
			ReviewDecision: "CHANGES_REQUESTED",
			Reason:         "review_requested",
		},
	}
	prMsgs := []brainstore.ThreadMessage{
		{
			MessageTS:    "1735000001.000000001",
			AuthorName:   "bob",
			IsSelf:       false,
			Source:       "gh_review_comment",
			RenderedText: "Please guard against nil transaction ID on line 88.",
		},
	}

	// 1. Existing Slack trigger configs (channel_kinds: ["dm", "mpim", "public_channel", "private_channel"]) reject GitHub threads!
	if ok, _ := EvaluateTriggerNode(map[string]any{
		"channel_kinds": []string{"dm", "mpim", "public_channel", "private_channel"},
	}, prThread, prMsgs); ok {
		t.Fatalf("expected Slack channel_kinds trigger to reject github_pr thread")
	}
	if ok, _ := EvaluateTriggerNode(map[string]any{
		"sources": []string{"slack"},
	}, prThread, prMsgs); ok {
		t.Fatalf("expected sources=['slack'] to reject github thread")
	}

	// 2. Empty thread.Source defaults to 'slack' for Slack channel kinds, and 'github' for 'github_*' channel kinds.
	legacySlack := brainstore.IncomingThread{ChannelID: "C_1", ChannelKind: "public_channel"}
	if ok, _ := EvaluateTriggerNode(map[string]any{"sources": []string{"slack"}}, legacySlack, nil); !ok {
		t.Fatalf("expected empty Source on public_channel to default to slack")
	}
	if ok, _ := EvaluateTriggerNode(map[string]any{"sources": []string{"github"}}, legacySlack, nil); ok {
		t.Fatalf("expected sources=['github'] to reject public_channel thread")
	}
	emptySrcGH := brainstore.IncomingThread{ChannelID: "acme/payments-api", ChannelKind: "github_issue"}
	if ok, _ := EvaluateTriggerNode(map[string]any{"sources": []string{"github"}, "channel_kinds": []string{"github"}}, emptySrcGH, nil); !ok {
		t.Fatalf("expected empty Source on github_issue to default to github and match shorthand channel_kinds=['github']")
	}

	// 3. Repos filter matches full 'owner/repo', short 'repo', and channels filter also matches repo on GitHub threads.
	for _, cfg := range []map[string]any{
		{"sources": []string{"github"}, "channel_kinds": []string{"github_pr"}, "repos": []string{"acme/payments-api"}},
		{"sources": []string{"github"}, "channel_kinds": []string{"github"}, "repos": []string{"payments-api"}},
		{"sources": []string{"github"}, "channels": []string{"payments-api"}},
		{"sources": []string{"github"}, "channels": []string{"acme/payments-api"}},
		{"sources": []string{"github"}, "only_authored_by_me": true},
	} {
		if ok, reason := EvaluateTriggerNode(cfg, prThread, prMsgs); !ok {
			t.Fatalf("expected config %+v to match prThread, got inhibited: %s", cfg, reason)
		}
	}
	if ok, _ := EvaluateTriggerNode(map[string]any{"repos": []string{"acme/other-repo"}}, prThread, prMsgs); ok {
		t.Fatalf("expected non-matching repo to inhibit")
	}

	notAuthored := prThread
	ghCopy := *prThread.GitHub
	ghCopy.IsAuthoredByMe = false
	notAuthored.GitHub = &ghCopy
	if ok, _ := EvaluateTriggerNode(map[string]any{"only_authored_by_me": true}, notAuthored, prMsgs); ok {
		t.Fatalf("expected only_authored_by_me=true to reject PR authored by someone else")
	}

	// 4. Verify all 9 github_events tags.
	for _, ev := range []string{"ci_failure", "changes_requested", "review_comment", "pr_comment", "review_requested"} {
		if ok, reason := EvaluateTriggerNode(map[string]any{"github_events": []string{ev}}, prThread, prMsgs); !ok {
			t.Fatalf("expected github_events=[%q] to match prThread, got: %s", ev, reason)
		}
	}
	if ok, _ := EvaluateTriggerNode(map[string]any{"github_events": []string{"ci_success", "approved", "branch_push"}}, prThread, prMsgs); ok {
		t.Fatalf("expected non-active github_events to inhibit")
	}

	// Test ci_success, approved, mention, and branch_push tags.
	branchThread := brainstore.IncomingThread{
		Source:        brainstore.ThreadSourceGitHub,
		ChannelID:     "acme/payments-api",
		ChannelKind:   brainstore.ChannelKindGitHubBranch,
		CaptureReason: "mention",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/payments-api",
			SubjectType:    "Branch",
			HeadBranch:     "feat/fast-ci",
			ReviewDecision: "APPROVED",
		},
	}
	branchMsgs := []brainstore.ThreadMessage{
		{MessageTS: "1.0", IsSelf: false, Source: "gh_ci_success", RenderedText: "All checks passed"},
		{MessageTS: "2.0", IsSelf: true, Source: "brain_oversee", RenderedText: "Self comment ignored for event source"},
	}
	for _, ev := range []string{"ci_success", "approved", "mention", "branch_push"} {
		if ok, reason := EvaluateTriggerNode(map[string]any{"github_events": []string{ev}}, branchThread, branchMsgs); !ok {
			t.Fatalf("expected github_events=[%q] to match branchThread, got: %s", ev, reason)
		}
	}
}
