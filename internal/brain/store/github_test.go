package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestGitHubAccountConfigCRUDAndNormalization(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	def := brainstore.DefaultGitHubAccountConfig("", "GusDev", "Gustavo")
	if def.Profile != "github:gusdev" || def.PollIntervalSec != brainstore.DefaultGitHubPollSec || def.APIBase != brainstore.DefaultGitHubAPIBase {
		t.Fatalf("unexpected default github account config: %+v", def)
	}
	if !def.CaptureNotifications || !def.CaptureAuthoredPRs || !def.CaptureReviewRequests || !def.CaptureCIEvents || !def.CaptureBranches {
		t.Fatalf("expected all capture flags enabled by default: %+v", def)
	}

	// Clamp poll interval (<10 -> 10), normalize auth_source, and deduplicate repo lists.
	def.Enabled = true
	def.PollIntervalSec = 3
	def.AuthSource = "VAULT"
	def.WatchedRepos = []string{"  acme/backend/ ", "ACME/backend.git", "acme/web"}
	def.IgnoredRepos = []string{"acme/legacy.git", "ACME/LEGACY"}

	saved, err := bs.UpsertGitHubAccountConfig(ctx, def)
	if err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}
	if saved.PollIntervalSec != brainstore.MinGitHubPollIntervalSec {
		t.Fatalf("expected PollIntervalSec clamped to %d, got %d", brainstore.MinGitHubPollIntervalSec, saved.PollIntervalSec)
	}
	if saved.AuthSource != "vault" {
		t.Fatalf("expected auth_source='vault', got %q", saved.AuthSource)
	}
	if len(saved.WatchedRepos) != 2 || saved.WatchedRepos[0] != "acme/backend" || saved.WatchedRepos[1] != "acme/web" {
		t.Fatalf("unexpected normalized WatchedRepos: %+v", saved.WatchedRepos)
	}
	if len(saved.IgnoredRepos) != 1 || saved.IgnoredRepos[0] != "acme/legacy" {
		t.Fatalf("unexpected normalized IgnoredRepos: %+v", saved.IgnoredRepos)
	}

	// Updating without Login/Name preserves previously discovered Login and Name.
	update := *saved
	update.Login = ""
	update.Name = ""
	update.PollIntervalSec = 99999
	update.AuthSource = "unknown_mode"
	updated, err := bs.UpsertGitHubAccountConfig(ctx, update)
	if err != nil {
		t.Fatalf("update github account config: %v", err)
	}
	if updated.Login != "GusDev" || updated.Name != "Gustavo" {
		t.Fatalf("expected existing Login & Name preserved, got login=%q name=%q", updated.Login, updated.Name)
	}
	if updated.PollIntervalSec != brainstore.MaxGitHubPollIntervalSec {
		t.Fatalf("expected PollIntervalSec clamped to %d, got %d", brainstore.MaxGitHubPollIntervalSec, updated.PollIntervalSec)
	}
	if updated.AuthSource != "auto" {
		t.Fatalf("expected unknown auth_source normalized to 'auto', got %q", updated.AuthSource)
	}

	list, err := bs.ListGitHubAccountConfigs(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListGitHubAccountConfigs: len=%d err=%v", len(list), err)
	}

	if err := bs.DeleteGitHubAccountConfig(ctx, saved.Profile); err != nil {
		t.Fatalf("DeleteGitHubAccountConfig: %v", err)
	}
	if _, err := bs.GetGitHubAccountConfig(ctx, saved.Profile); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestFormatGitHubEventTSDeterminismAndOrdering(t *testing.T) {
	t1 := time.Date(2026, 5, 10, 14, 20, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)

	tsA1 := brainstore.FormatGitHubEventTS(t1, "gh:issue_comment:101")
	tsA2 := brainstore.FormatGitHubEventTS(t1, "gh:issue_comment:101")
	if tsA1 != tsA2 {
		t.Fatalf("expected deterministic timestamp, got %q vs %q", tsA1, tsA2)
	}

	tsSameSecDifferentKey := brainstore.FormatGitHubEventTS(t1, "gh:review_comment:202")
	if tsA1 == tsSameSecDifferentKey {
		t.Fatalf("expected distinct sub-second hash for different event keys, both got %q", tsA1)
	}

	tsLater := brainstore.FormatGitHubEventTS(t2, "gh:ci:abc1234:failure:unit")
	if brainstore.CompareSlackTS(tsA1, tsLater) >= 0 {
		t.Fatalf("expected %q < %q", tsA1, tsLater)
	}
}

func TestGitHubBranchToPRMergeAndFilters(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// 1. Insert a Slack thread first to verify source isolation in ThreadFilter.
	if _, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceSlack,
		Profile:        "T_ACME",
		WorkspaceID:    "T_ACME",
		WorkspaceName:  "Acme Slack",
		ChannelID:      "C_ENG",
		ChannelName:    "eng",
		ChannelKind:    brainstore.ChannelKindPublic,
		ThreadTS:       "1748772000.000100",
		IsActualThread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1748772000.000100",
				ThreadTS:     "1748772000.000100",
				AuthorID:     "U_1",
				AuthorName:   "Ana",
				RawText:      "Deploying service",
				RenderedText: "Deploying service",
			},
		},
	}); err != nil {
		t.Fatalf("upsert slack thread: %v", err)
	}

	// 2. Create an active GitHub Branch thread ("branch:feat/oauth") with a CI failure,
	// linked 1:1 Workspace, FlowRun, and pending ActionItem.
	branchPushTS := brainstore.FormatGitHubEventTS(t0, "gh:branch:acme/core@feat/oauth:111aaaa")
	branchCITS := brainstore.FormatGitHubEventTS(t0.Add(10*time.Second), "gh:ci:111aaaa:failure:lint")

	branchRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		WorkspaceID:     "gusdev",
		WorkspaceName:   "@gusdev",
		ChannelID:       "acme/core",
		ChannelName:     "core@feat/oauth",
		ChannelKind:     brainstore.ChannelKindGitHubBranch,
		ThreadTS:        "branch:feat/oauth",
		IsActualThread:  true,
		CaptureReason:   "branch_activity",
		Permalink:       "https://github.com/acme/core/tree/feat/oauth",
		MarkHydrated:    true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/core",
			SubjectType:    "Branch",
			Title:          "feat/oauth",
			State:          "active",
			AuthorLogin:    "gusdev",
			IsAuthoredByMe: true,
			HeadBranch:     "feat/oauth",
			HeadSHA:        "111aaaa2222bbbb",
			CIStatus:       "failure",
			Reason:         "branch_activity",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    branchPushTS,
				ThreadTS:     "branch:feat/oauth",
				AuthorID:     "gusdev",
				AuthorName:   "Gustavo",
				IsSelf:       true,
				RawText:      "[Branch feat/oauth · 111aaaa] Add OAuth callback handler",
				RenderedText: "[Branch feat/oauth · 111aaaa] Add OAuth callback handler",
				Source:       "gh_branch_push",
				MessageTime:  t0,
			},
			{
				MessageTS:    branchCITS,
				ThreadTS:     "branch:feat/oauth",
				AuthorID:     "github-actions",
				AuthorName:   "GitHub CI",
				IsSelf:       false,
				IsBot:        true,
				RawText:      "❌ CI failed on commit 111aaaa (1 failed of 2 checks)\n- **lint** (`failure`)",
				RenderedText: "❌ CI failed on commit 111aaaa (1 failed of 2 checks)\n- **lint** (`failure`)",
				Source:       "gh_ci_failure",
				MessageTime:  t0.Add(10 * time.Second),
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert branch thread: %v", err)
	}
	branchThreadID := branchRes.Thread.ID
	if branchRes.Thread.UnreadCount != 1 {
		t.Fatalf("expected 1 unread from non-self CI failure on branch, got %d", branchRes.Thread.UnreadCount)
	}

	// Bind 1:1 workspace, flow run, and oversee action to the branch thread.
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      branchThreadID,
		ProjectID:     "proj_core",
		ProjectSlug:   "core",
		EnvironmentID: "env_oauth_1",
		LastRunID:     "run_oauth_1",
	}); err != nil {
		t.Fatalf("UpsertThreadWorkspace on branch: %v", err)
	}
	flowRun, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  branchThreadID,
		MessageTS: branchCITS,
		FlowID:    "35-github-prs",
		FlowName:  "GitHub PR Reviews & CI Auto-Resolver",
		Mode:      brainstore.FlowRunModeLive,
		Status:    "completed",
	})
	if err != nil {
		t.Fatalf("InsertFlowRun on branch: %v", err)
	}
	actionItem, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  branchThreadID,
		FlowRunID: flowRun.ID,
		Kind:      brainstore.ActionKindLitchiWorkspace,
		Policy:    brainstore.ActionPolicyAuto,
		Status:    brainstore.ActionStatusExecuted,
		Title:     "Fix lint failure on feat/oauth",
		Payload:   map[string]any{"branch": "feat/oauth"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem on branch: %v", err)
	}

	// Verify `branches` and `ci` filters match the branch thread before PR creation.
	ciThreads, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "ci"})
	if err != nil || len(ciThreads) != 1 || ciThreads[0].ID != branchThreadID {
		t.Fatalf("expected Kind='ci' to match failing branch thread, got %+v (err=%v)", ciThreads, err)
	}
	branchThreads, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "branches"})
	if err != nil || len(branchThreads) != 1 || branchThreads[0].ID != branchThreadID {
		t.Fatalf("expected Kind='branches' to match branch thread, got %+v (err=%v)", branchThreads, err)
	}

	// 3. Open Pull Request #42 for `feat/oauth` -> must absorb `branch:feat/oauth` atomically!
	tPR := t0.Add(2 * time.Minute)
	prOpenedTS := brainstore.FormatGitHubEventTS(tPR, "gh:pr:acme/core#42:opened")
	prReviewTS := brainstore.FormatGitHubEventTS(tPR.Add(30*time.Second), "gh:review:9001:changes_requested")

	prRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		WorkspaceID:     "gusdev",
		WorkspaceName:   "@gusdev",
		ChannelID:       "acme/core",
		ChannelName:     "core#42 · Add OAuth login flow",
		ChannelKind:     brainstore.ChannelKindGitHubPR,
		ThreadTS:        "pr:42",
		IsActualThread:  true,
		CaptureReason:   "author",
		Permalink:       "https://github.com/acme/core/pull/42",
		MarkHydrated:    true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/core",
			SubjectType:    "PullRequest",
			Number:         42,
			Title:          "Add OAuth login flow",
			State:          "open",
			AuthorLogin:    "gusdev",
			IsAuthoredByMe: true,
			HeadBranch:     "feat/oauth",
			BaseBranch:     "main",
			HeadSHA:        "333cccc4444dddd",
			CIStatus:       "failure",
			ReviewDecision: "CHANGES_REQUESTED",
			Reason:         "author",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    prOpenedTS,
				ThreadTS:     "pr:42",
				AuthorID:     "gusdev",
				AuthorName:   "Gustavo",
				IsSelf:       true,
				RawText:      "[PR #42 · feat/oauth → main] Add OAuth login flow",
				RenderedText: "[PR #42 · feat/oauth → main] Add OAuth login flow",
				Source:       "gh_pr_opened",
				MessageTime:  tPR,
			},
			{
				MessageTS:    prReviewTS,
				ThreadTS:     "pr:42",
				AuthorID:     "reviewer1",
				AuthorName:   "Reviewer One",
				IsSelf:       false,
				RawText:      "⚠️ Changes requested\n\nPlease validate state parameter.",
				RenderedText: "⚠️ Changes requested\n\nPlease validate state parameter.",
				Source:       "gh_review_changes_requested",
				MessageTime:  tPR.Add(30 * time.Second),
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert PR thread: %v", err)
	}

	if len(prRes.RemovedThreadIDs) != 1 || prRes.RemovedThreadIDs[0] != branchThreadID {
		t.Fatalf("expected RemovedThreadIDs=[%s], got %+v", branchThreadID, prRes.RemovedThreadIDs)
	}
	if _, err := bs.GetThread(ctx, branchThreadID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected old branch thread deleted after merge, got err=%v", err)
	}
	if len(prRes.Messages) != 4 {
		t.Fatalf("expected 4 combined chronological messages (2 branch + 2 PR), got %d", len(prRes.Messages))
	}
	if prRes.Thread.UnreadCount != 2 {
		t.Fatalf("expected merged unread count 2 (1 from branch CI + 1 from PR review), got %d", prRes.Thread.UnreadCount)
	}

	// Verify 1:1 workspace, flow run, and action item migrated to prRes.Thread.ID!
	migratedWS, err := bs.GetThreadWorkspace(ctx, prRes.Thread.ID)
	if err != nil || migratedWS.EnvironmentID != "env_oauth_1" {
		t.Fatalf("expected 1:1 workspace migrated to PR thread, got %+v (err=%v)", migratedWS, err)
	}
	migratedRuns, err := bs.ListFlowRunsForThread(ctx, prRes.Thread.ID)
	if err != nil || len(migratedRuns) != 1 || migratedRuns[0].ID != flowRun.ID {
		t.Fatalf("expected flow run migrated to PR thread, got %+v (err=%v)", migratedRuns, err)
	}
	migratedAct, err := bs.GetActionItem(ctx, actionItem.ID)
	if err != nil || migratedAct.ThreadID != prRes.Thread.ID {
		t.Fatalf("expected action item migrated to PR thread, got %+v (err=%v)", migratedAct, err)
	}

	// 4. Late out-of-order branch push arriving AFTER the open PR exists must route into PR #42.
	latePushTS := brainstore.FormatGitHubEventTS(tPR.Add(2*time.Minute), "gh:branch:acme/core@feat/oauth:555eeee")
	lateRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core@feat/oauth",
		ChannelKind:    brainstore.ChannelKindGitHubBranch,
		ThreadTS:       "branch:feat/oauth",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/core",
			SubjectType:  "Branch",
			HeadBranch:   "feat/oauth",
			State:        "active",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    latePushTS,
				ThreadTS:     "branch:feat/oauth",
				AuthorID:     "gusdev",
				AuthorName:   "Gustavo",
				IsSelf:       true,
				RawText:      "[Branch feat/oauth · 555eeee] Validate OAuth state",
				RenderedText: "[Branch feat/oauth · 555eeee] Validate OAuth state",
				Source:       "gh_branch_push",
			},
		},
	})
	if err != nil {
		t.Fatalf("late branch event upsert: %v", err)
	}
	if lateRes.Thread.ID != prRes.Thread.ID || lateRes.Thread.ChannelKind != brainstore.ChannelKindGitHubPR || lateRes.Thread.GitHub.Number != 42 {
		t.Fatalf("expected late branch event routed into PR #42 preserving PR metadata, got %+v (gh=%+v)", lateRes.Thread, lateRes.Thread.GitHub)
	}
	if len(lateRes.Messages) != 5 {
		t.Fatalf("expected 5 messages on PR thread after late push, got %d", len(lateRes.Messages))
	}

	// 5. Add a GitHub Issue thread and verify Source / Kind / Query filters.
	if _, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core#19 · Production memory spike",
		ChannelKind:    brainstore.ChannelKindGitHubIssue,
		ThreadTS:       "issue:19",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/core",
			SubjectType:  "Issue",
			Number:       19,
			Title:        "Production memory spike",
			State:        "open",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(tPR.Add(3*time.Minute), "gh:issue:acme/core#19:opened"),
				ThreadTS:     "issue:19",
				AuthorID:     "ops",
				AuthorName:   "Ops",
				RawText:      "[Issue #19] Production memory spike",
				RenderedText: "[Issue #19] Production memory spike",
				Source:       "gh_issue_opened",
			},
		},
	}); err != nil {
		t.Fatalf("upsert issue thread: %v", err)
	}

	ghAll, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Source: "github"})
	if err != nil || len(ghAll) != 2 {
		t.Fatalf("expected 2 github threads (PR #42 + Issue #19), got %d (err=%v)", len(ghAll), err)
	}
	slackOnly, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Source: "slack"})
	if err != nil || len(slackOnly) != 1 {
		t.Fatalf("expected 1 slack thread, got %d (err=%v)", len(slackOnly), err)
	}
	prsOnly, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "prs"})
	if err != nil || len(prsOnly) != 1 || prsOnly[0].ID != prRes.Thread.ID {
		t.Fatalf("expected 1 PR thread, got %+v (err=%v)", prsOnly, err)
	}
	issuesOnly, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "issues"})
	if err != nil || len(issuesOnly) != 1 || issuesOnly[0].ThreadTS != "issue:19" {
		t.Fatalf("expected 1 Issue thread, got %+v (err=%v)", issuesOnly, err)
	}
	metaSearch, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Query: "CHANGES_REQUESTED"})
	if err != nil || len(metaSearch) != 1 || metaSearch[0].ID != prRes.Thread.ID {
		t.Fatalf("expected Query against github_meta_json to find PR #42, got %+v (err=%v)", metaSearch, err)
	}
}

func TestDeleteThreadTombstoneSuppressionResurrectionAndClearThreads(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// Deleting unknown thread ID returns ErrNotFound.
	if _, err := bs.DeleteThread(ctx, "thr_nonexistent"); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown thread ID, got %v", err)
	}

	// 1. Create a Slack thread with 2 non-self messages, oversee action, flow run, workspace, and calibration case.
	slackInput := brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceSlack,
		Profile:         "T_ACME",
		WorkspaceID:     "T_ACME",
		WorkspaceName:   "Acme Slack",
		ChannelID:       "C_OPS",
		ChannelName:     "ops",
		ChannelKind:     brainstore.ChannelKindPublic,
		ThreadTS:        "1750000100.000100",
		IsActualThread:  true,
		IncrementUnread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1750000100.000100",
				ThreadTS:     "1750000100.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RawText:      "Alert: latency elevated in us-east",
				RenderedText: "Alert: latency elevated in us-east",
			},
			{
				MessageTS:    "1750000120.000200",
				ThreadTS:     "1750000100.000100",
				AuthorID:     "U_BOB",
				AuthorName:   "Bob",
				RawText:      "Investigating DB pool",
				RenderedText: "Investigating DB pool",
			},
		},
	}
	slackRes, err := bs.UpsertThreadWithMessages(ctx, slackInput)
	if err != nil || slackRes.Thread == nil {
		t.Fatalf("upsert slack thread: %v", err)
	}
	slackID := slackRes.Thread.ID
	if slackRes.Thread.UnreadCount != 2 {
		t.Fatalf("expected initial Slack UnreadCount=2, got %d", slackRes.Thread.UnreadCount)
	}

	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      slackID,
		ProjectID:     "proj_ops",
		ProjectSlug:   "ops",
		EnvironmentID: "env_ops_1",
	}); err != nil {
		t.Fatalf("UpsertThreadWorkspace: %v", err)
	}
	run, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  slackID,
		MessageTS: "1750000120.000200",
		FlowID:    "10-triage",
		Mode:      brainstore.FlowRunModeLive,
		Status:    "completed",
	})
	if err != nil {
		t.Fatalf("InsertFlowRun: %v", err)
	}
	act, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  slackID,
		FlowRunID: run.ID,
		Kind:      brainstore.ActionKindSlackReply,
		Policy:    brainstore.ActionPolicyOversee,
		Status:    brainstore.ActionStatusPendingOversee,
		Title:     "Draft incident reply",
	})
	if err != nil {
		t.Fatalf("InsertActionItem: %v", err)
	}
	cal, err := bs.InsertCalibrationCase(ctx, brainstore.CalibrationCase{
		ThreadID:         slackID,
		MessageTS:        "1750000120.000200",
		FlowID:           "10-triage",
		ActionItemID:     act.ID,
		Verdict:          "rejected",
		ExpectedBehavior: "Wait for Bob's root cause first",
	})
	if err != nil {
		t.Fatalf("InsertCalibrationCase: %v", err)
	}

	if unread, _ := bs.TotalUnreadCount(ctx); unread != 2 {
		t.Fatalf("expected TotalUnreadCount=2 before delete, got %d", unread)
	}
	if pending, _ := bs.PendingOverseeCount(ctx); pending != 1 {
		t.Fatalf("expected PendingOverseeCount=1 before delete, got %d", pending)
	}

	// Delete the Slack thread and verify cascading/child cleanup + tombstone + calibration retention.
	deletedSlack, err := bs.DeleteThread(ctx, slackID)
	if err != nil || deletedSlack == nil || deletedSlack.ID != slackID {
		t.Fatalf("DeleteThread(slack): deleted=%+v err=%v", deletedSlack, err)
	}
	if _, err := bs.GetThread(ctx, slackID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected deleted thread ErrNotFound, got %v", err)
	}
	if _, err := bs.GetActionItem(ctx, act.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected linked action item deleted, got %v", err)
	}
	if _, err := bs.GetThreadWorkspace(ctx, slackID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected linked workspace deleted, got %v", err)
	}
	if runs, err := bs.ListFlowRunsForThread(ctx, slackID); err != nil || len(runs) != 0 {
		t.Fatalf("expected linked flow runs deleted, got %+v (err=%v)", runs, err)
	}
	if keptCal, err := bs.GetCalibrationCase(ctx, cal.ID); err != nil || keptCal == nil {
		t.Fatalf("expected calibration case preserved across DeleteThread, got %+v (err=%v)", keptCal, err)
	}
	var msgCount int
	if err := bs.Base().DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM brain_slack_messages WHERE thread_id = ?`, slackID).Scan(&msgCount); err != nil || msgCount != 0 {
		t.Fatalf("expected 0 remaining messages for deleted thread, got %d (err=%v)", msgCount, err)
	}
	if unread, _ := bs.TotalUnreadCount(ctx); unread != 0 {
		t.Fatalf("expected TotalUnreadCount=0 after delete, got %d", unread)
	}
	if pending, _ := bs.PendingOverseeCount(ctx); pending != 0 {
		t.Fatalf("expected PendingOverseeCount=0 after delete, got %d", pending)
	}

	dSlack, err := bs.GetDismissedThread(ctx, "T_ACME", "C_OPS", "1750000100.000100")
	if err != nil || dSlack == nil || dSlack.DismissedLastTS != "1750000120.000200" {
		t.Fatalf("expected Slack tombstone with DismissedLastTS=1750000120.000200, got %+v (err=%v)", dSlack, err)
	}

	// Re-upserting the Slack thread with identical/older messages MUST be suppressed.
	supSlack, err := bs.UpsertThreadWithMessages(ctx, slackInput)
	if err != nil {
		t.Fatalf("re-upsert suppressed slack thread: %v", err)
	}
	if !supSlack.Suppressed || supSlack.Thread != nil {
		t.Fatalf("expected Slack re-upsert to be suppressed with Thread=nil, got %+v", supSlack)
	}

	// Re-upserting the Slack thread when a NEW message (ts > 1750000120.000200) arrives resurrects it
	// with UnreadCount=1 (only counting the 1 post-dismissal message, not the 2 historical ones).
	resurrectSlackInput := slackInput
	resurrectSlackInput.Messages = append(append([]brainstore.ThreadMessage(nil), slackInput.Messages...), brainstore.ThreadMessage{
		MessageTS:    "1750000180.000300",
		ThreadTS:     "1750000100.000100",
		AuthorID:     "U_CAROL",
		AuthorName:   "Carol",
		RawText:      "Pool exhausted on replica-2, scaling up",
		RenderedText: "Pool exhausted on replica-2, scaling up",
	})
	resSlack, err := bs.UpsertThreadWithMessages(ctx, resurrectSlackInput)
	if err != nil || resSlack.Suppressed || resSlack.Thread == nil {
		t.Fatalf("expected Slack thread resurrection on newer message, got %+v (err=%v)", resSlack, err)
	}
	if resSlack.Thread.UnreadCount != 1 || resSlack.AddedCount != 1 || len(resSlack.Messages) != 3 {
		t.Fatalf("expected resurrected Slack thread UnreadCount=1 AddedCount=1 Messages=3, got th=%+v added=%d msgs=%d",
			resSlack.Thread, resSlack.AddedCount, len(resSlack.Messages))
	}
	if dAfter, err := bs.GetDismissedThread(ctx, "T_ACME", "C_OPS", "1750000100.000100"); err != nil || dAfter != nil {
		t.Fatalf("expected tombstone cleared upon resurrection, got %+v (err=%v)", dAfter, err)
	}

	// 2. GitHub PR tombstone tests: suppression on same SHA + pending CI, resurrection on CI pending->failure,
	// resurrection on new HeadSHA, resurrection on new comment, and newly opened PR after branch dismissal.
	t0 := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	prOpenTS := brainstore.FormatGitHubEventTS(t0, "gh:pr:acme/api#77:opened")
	prComment1TS := brainstore.FormatGitHubEventTS(t0.Add(2*time.Minute), "gh:issue_comment:7701")

	makePRInput := func(sha, ci string, extraMsgs ...brainstore.ThreadMessage) brainstore.UpsertThreadInput {
		msgs := []brainstore.ThreadMessage{
			{
				MessageTS:    prOpenTS,
				ThreadTS:     "pr:77",
				AuthorID:     "gusdev",
				AuthorName:   "Gustavo",
				IsSelf:       true,
				RawText:      "[PR #77 · feat/cache → main] Distributed cache invalidation",
				RenderedText: "[PR #77 · feat/cache → main] Distributed cache invalidation",
				Source:       "gh_pr_opened",
				MessageTime:  t0,
			},
			{
				MessageTS:    prComment1TS,
				ThreadTS:     "pr:77",
				AuthorID:     "alice",
				AuthorName:   "Alice",
				IsSelf:       false,
				RawText:      "Check TTL eviction under contention",
				RenderedText: "Check TTL eviction under contention",
				Source:       "gh_issue_comment",
				MessageTime:  t0.Add(2 * time.Minute),
			},
		}
		msgs = append(msgs, extraMsgs...)
		return brainstore.UpsertThreadInput{
			Source:          brainstore.ThreadSourceGitHub,
			Profile:         "github:gusdev",
			WorkspaceID:     "gusdev",
			WorkspaceName:   "@gusdev",
			ChannelID:       "acme/api",
			ChannelName:     "api#77 · Distributed cache invalidation",
			ChannelKind:     brainstore.ChannelKindGitHubPR,
			ThreadTS:        "pr:77",
			IsActualThread:  true,
			MarkHydrated:    true,
			IncrementUnread: true,
			Stage:           "hydrated",
			GitHub: &brainstore.GitHubThreadMeta{
				RepoFullName:   "acme/api",
				SubjectType:    "PullRequest",
				Number:         77,
				Title:          "Distributed cache invalidation",
				State:          "open",
				AuthorLogin:    "gusdev",
				IsAuthoredByMe: true,
				HeadBranch:     "feat/cache",
				BaseBranch:     "main",
				HeadSHA:        sha,
				CIStatus:       ci,
			},
			Messages: msgs,
		}
	}

	// Create PR #77 with HeadSHA="sha_v1" and CIStatus="pending", then delete it.
	pr1, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v1", "pending"))
	if err != nil || pr1.Thread == nil {
		t.Fatalf("create PR #77: %v", err)
	}
	if _, err := bs.DeleteThread(ctx, pr1.Thread.ID); err != nil {
		t.Fatalf("delete PR #77: %v", err)
	}
	dPR, err := bs.GetDismissedThread(ctx, "github:gusdev", "acme/api", "pr:77")
	if err != nil || dPR == nil || dPR.GHHeadSHA != "sha_v1" || dPR.GHCIStatus != "pending" {
		t.Fatalf("unexpected PR tombstone: %+v (err=%v)", dPR, err)
	}

	// Same messages + same SHA + CI still "pending" -> suppressed!
	supPR, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v1", "pending"))
	if err != nil || !supPR.Suppressed || supPR.Thread != nil {
		t.Fatalf("expected same SHA + pending CI to stay suppressed, got %+v (err=%v)", supPR, err)
	}

	// Terminal CI transition `pending -> failure` on same SHA (even without a newer comment TS) -> resurrects with UnreadCount=1!
	wakeCIPR, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v1", "failure"))
	if err != nil || wakeCIPR.Suppressed || wakeCIPR.Thread == nil {
		t.Fatalf("expected pending->failure CI transition to resurrect PR, got %+v (err=%v)", wakeCIPR, err)
	}
	if wakeCIPR.Thread.UnreadCount != 1 {
		t.Fatalf("expected UnreadCount=1 on CI wakeup (ignoring old comment), got %d", wakeCIPR.Thread.UnreadCount)
	}

	// Delete again (now tombstone has HeadSHA="sha_v1", CIStatus="failure").
	if _, err := bs.DeleteThread(ctx, wakeCIPR.Thread.ID); err != nil {
		t.Fatalf("second delete PR #77: %v", err)
	}
	// Same SHA + CI="failure" or CI="pending" -> suppressed!
	if supSameFail, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v1", "failure")); err != nil || !supSameFail.Suppressed {
		t.Fatalf("expected same failure CI suppressed, got %+v (err=%v)", supSameFail, err)
	}
	if supBackToPending, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v1", "pending")); err != nil || !supBackToPending.Suppressed {
		t.Fatalf("expected non-terminal pending CI on same SHA suppressed, got %+v (err=%v)", supBackToPending, err)
	}

	// Push NEW HeadSHA ("sha_v2", CI="pending", no new non-self comment) -> resurrects with UnreadCount=1!
	wakeSHAPR, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v2", "pending"))
	if err != nil || wakeSHAPR.Suppressed || wakeSHAPR.Thread == nil {
		t.Fatalf("expected new HeadSHA to resurrect PR, got %+v (err=%v)", wakeSHAPR, err)
	}
	if wakeSHAPR.Thread.UnreadCount != 1 {
		t.Fatalf("expected UnreadCount=1 on SHA wakeup, got %d", wakeSHAPR.Thread.UnreadCount)
	}

	// 3. ClearThreads records tombstones for all cleared threads so bulk-cleared threads do NOT resurrect,
	// while a newly opened PR for a previously dismissed branch IS allowed as new activity!
	brRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/api",
		ChannelName:    "api@feat/new-endpoint",
		ChannelKind:    brainstore.ChannelKindGitHubBranch,
		ThreadTS:       "branch:feat/new-endpoint",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/api",
			SubjectType:  "Branch",
			HeadBranch:   "feat/new-endpoint",
			HeadSHA:      "br_sha_1",
			CIStatus:     "success",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(5*time.Minute), "gh:branch:acme/api@feat/new-endpoint:br_sha_1"),
				ThreadTS:     "branch:feat/new-endpoint",
				AuthorID:     "gusdev",
				IsSelf:       true,
				RawText:      "[Branch feat/new-endpoint] Initial push",
				RenderedText: "[Branch feat/new-endpoint] Initial push",
			},
		},
	})
	if err != nil || brRes.Thread == nil {
		t.Fatalf("upsert branch: %v", err)
	}

	if err := bs.ClearThreads(ctx, "github:gusdev"); err != nil {
		t.Fatalf("ClearThreads(github:gusdev): %v", err)
	}

	// Re-upserting bulk-cleared PR #77 with same state is suppressed!
	supClearedPR, err := bs.UpsertThreadWithMessages(ctx, makePRInput("sha_v2", "pending"))
	if err != nil || !supClearedPR.Suppressed || supClearedPR.Thread != nil {
		t.Fatalf("expected bulk-cleared PR #77 to remain suppressed, got %+v (err=%v)", supClearedPR, err)
	}

	// Opening PR #88 for dismissed `branch:feat/new-endpoint` (even at same commit SHA) is NEW activity and NOT suppressed!
	newPRForDismissedBranch, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		ChannelID:       "acme/api",
		ChannelName:     "api#88 · New endpoint",
		ChannelKind:     brainstore.ChannelKindGitHubPR,
		ThreadTS:        "pr:88",
		IsActualThread:  true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/api",
			SubjectType:  "PullRequest",
			Number:       88,
			Title:        "New endpoint",
			State:        "open",
			HeadBranch:   "feat/new-endpoint",
			HeadSHA:      "br_sha_1",
			CIStatus:     "success",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(6*time.Minute), "gh:pr:acme/api#88:opened"),
				ThreadTS:     "pr:88",
				AuthorID:     "gusdev",
				IsSelf:       true,
				RawText:      "[PR #88] New endpoint",
				RenderedText: "[PR #88] New endpoint",
			},
		},
	})
	if err != nil || newPRForDismissedBranch.Suppressed || newPRForDismissedBranch.Thread == nil {
		t.Fatalf("expected newly opened PR #88 on dismissed branch not to be suppressed, got %+v (err=%v)", newPRForDismissedBranch, err)
	}
}

func TestCombinedOverseeTypeFiltersAndSourceScoping(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// 1. Slack DM thread with pending Oversee action + unread
	slackDM, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceSlack,
		Profile:         "T_ACME",
		ChannelID:       "D_ALICE",
		ChannelName:     "Alice",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1750000100.000100",
		MentionsSelf:    true,
		IncrementUnread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1750000100.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RawText:      "Can you check prod deploy?",
				RenderedText: "Can you check prod deploy?",
			},
		},
	})
	if err != nil || slackDM.Thread == nil {
		t.Fatalf("upsert slackDM: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: slackDM.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Reply to Alice",
	}); err != nil {
		t.Fatalf("insert slackDM action: %v", err)
	}

	// 2. GitHub PR thread with pending Oversee action + failing CI + read (unread=0)
	t0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	ghPROversee, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		ChannelID:       "acme/api",
		ChannelName:     "api#101",
		ChannelKind:     brainstore.ChannelKindGitHubPR,
		ThreadTS:        "pr:101",
		IsActualThread:  true,
		IncrementUnread: false,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/api",
			SubjectType:  "PullRequest",
			Number:       101,
			CIStatus:     "failure",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(t0, "gh:pr:101"),
				ThreadTS:     "pr:101",
				AuthorID:     "alice",
				RenderedText: "PR #101 failing check",
			},
		},
	})
	if err != nil || ghPROversee.Thread == nil {
		t.Fatalf("upsert ghPROversee: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: ghPROversee.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Comment on PR #101",
	}); err != nil {
		t.Fatalf("insert ghPROversee action: %v", err)
	}

	// 3. GitHub PR thread WITHOUT Oversee action, WITH unread
	ghPRNoOversee, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		ChannelID:       "acme/api",
		ChannelName:     "api#102",
		ChannelKind:     brainstore.ChannelKindGitHubPR,
		ThreadTS:        "pr:102",
		IsActualThread:  true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/api",
			SubjectType:  "PullRequest",
			Number:       102,
			CIStatus:     "success",
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(time.Minute), "gh:pr:102"),
				ThreadTS:     "pr:102",
				AuthorID:     "bob",
				RenderedText: "PR #102 passing",
			},
		},
	})
	if err != nil || ghPRNoOversee.Thread == nil {
		t.Fatalf("upsert ghPRNoOversee: %v", err)
	}

	// 4. GitHub Issue thread with failed action (counts as Oversee) + unread
	ghIssueFailed, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:gusdev",
		ChannelID:       "acme/api",
		ChannelName:     "api#103",
		ChannelKind:     brainstore.ChannelKindGitHubIssue,
		ThreadTS:        "issue:103",
		IsActualThread:  true,
		MentionsSelf:    true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/api",
			SubjectType:  "Issue",
			Number:       103,
		},
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(2*time.Minute), "gh:issue:103"),
				ThreadTS:     "issue:103",
				AuthorID:     "carol",
				RenderedText: "@gusdev bug report",
			},
		},
	})
	if err != nil || ghIssueFailed.Thread == nil {
		t.Fatalf("upsert ghIssueFailed: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: ghIssueFailed.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Status:   brainstore.ActionStatusFailed,
		Title:    "Failed comment on Issue #103",
	}); err != nil {
		t.Fatalf("insert ghIssueFailed action: %v", err)
	}

	// Verify combined OverseeOnly + Kind="prs": must return ONLY ghPROversee (excluding slackDM, ghPRNoOversee, ghIssueFailed).
	overseePRs, err := bs.ListThreads(ctx, brainstore.ThreadFilter{
		OverseeOnly: true,
		Kind:        "prs",
	})
	if err != nil || len(overseePRs) != 1 || overseePRs[0].ID != ghPROversee.Thread.ID {
		t.Fatalf("expected OverseeOnly+Kind=prs -> [ghPROversee], got %+v (err=%v)", overseePRs, err)
	}

	// Verify combined OverseeOnly + Kind="issues" + UnreadOnly: must return ONLY ghIssueFailed.
	overseeUnreadIssues, err := bs.ListThreads(ctx, brainstore.ThreadFilter{
		Source:      "github",
		OverseeOnly: true,
		UnreadOnly:  true,
		Kind:        "issues",
	})
	if err != nil || len(overseeUnreadIssues) != 1 || overseeUnreadIssues[0].ID != ghIssueFailed.Thread.ID {
		t.Fatalf("expected OverseeOnly+UnreadOnly+Kind=issues -> [ghIssueFailed], got %+v (err=%v)", overseeUnreadIssues, err)
	}

	// Verify combined OverseeOnly + Source="github" + Kind="mentions": must return ONLY ghIssueFailed.
	overseeGHMentions, err := bs.ListThreads(ctx, brainstore.ThreadFilter{
		Source:      "github",
		OverseeOnly: true,
		Kind:        "mentions",
	})
	if err != nil || len(overseeGHMentions) != 1 || overseeGHMentions[0].ID != ghIssueFailed.Thread.ID {
		t.Fatalf("expected OverseeOnly+Source=github+Kind=mentions -> [ghIssueFailed], got %+v (err=%v)", overseeGHMentions, err)
	}

	// Verify legacy Kind="oversee" still returns all 3 oversee threads (slackDM, ghPROversee, ghIssueFailed).
	allOversee, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "oversee"})
	if err != nil || len(allOversee) != 3 {
		t.Fatalf("expected Kind=oversee -> 3 threads, got %d (err=%v)", len(allOversee), err)
	}

	// Verify source-scoped MarkAllThreadsRead("source:slack") marks Slack read while leaving GitHub unreads intact!
	if err := bs.MarkAllThreadsRead(ctx, "source:slack"); err != nil {
		t.Fatalf("MarkAllThreadsRead(source:slack): %v", err)
	}
	slackAfterRead, err := bs.GetThread(ctx, slackDM.Thread.ID)
	if err != nil || slackAfterRead.UnreadCount != 0 {
		t.Fatalf("expected slackDM unread=0, got %+v (err=%v)", slackAfterRead, err)
	}
	ghAfterSlackRead, err := bs.GetThread(ctx, ghPRNoOversee.Thread.ID)
	if err != nil || ghAfterSlackRead.UnreadCount != 1 {
		t.Fatalf("expected ghPRNoOversee unread=1 preserved, got %+v (err=%v)", ghAfterSlackRead, err)
	}

	// Verify source-scoped ClearThreads("source:slack") deletes only Slack threads while preserving all 3 GitHub threads!
	if err := bs.ClearThreads(ctx, "source:slack"); err != nil {
		t.Fatalf("ClearThreads(source:slack): %v", err)
	}
	remaining, err := bs.ListThreads(ctx, brainstore.ThreadFilter{})
	if err != nil || len(remaining) != 3 {
		t.Fatalf("expected 3 GitHub threads preserved after ClearThreads(source:slack), got %d (err=%v)", len(remaining), err)
	}
	for _, r := range remaining {
		if r.Source != brainstore.ThreadSourceGitHub {
			t.Fatalf("expected only GitHub threads remaining, found %+v", r)
		}
	}
}

func TestGitHubForkMetaPersistenceAndBranchToPRWorkspacePreservation(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)
	t0 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	// 1. Verify HeadRepoFullName, HeadRepoCloneURL, and IsFork round-trip cleanly in GitHubThreadMeta.
	forkPR, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core#71 · Fork fix",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:71",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:     "acme/core",
			SubjectType:      "PullRequest",
			Number:           71,
			Title:            "Fork fix",
			State:            "open",
			HeadBranch:       "fix/fork-panic",
			BaseBranch:       "main",
			HeadSHA:          "forksha123",
			HeadRepoFullName: "contributor/core",
			HeadRepoCloneURL: "https://github.com/contributor/core.git",
			IsFork:           true,
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    brainstore.FormatGitHubEventTS(t0, "gh:pr:acme/core#71:opened"),
			ThreadTS:     "pr:71",
			AuthorID:     "contributor",
			RenderedText: "Fork PR body",
		}},
	})
	if err != nil || forkPR.Thread == nil || forkPR.Thread.GitHub == nil {
		t.Fatalf("upsert fork PR: %v", err)
	}
	loadedFork, err := bs.GetThread(ctx, forkPR.Thread.ID)
	if err != nil || loadedFork.GitHub == nil {
		t.Fatalf("GetThread fork PR: %v", err)
	}
	if !loadedFork.GitHub.IsFork ||
		loadedFork.GitHub.HeadRepoFullName != "contributor/core" ||
		loadedFork.GitHub.HeadRepoCloneURL != "https://github.com/contributor/core.git" {
		t.Fatalf("unexpected fork metadata round-trip: %+v", loadedFork.GitHub)
	}

	// 2. Verify branch:<head> -> pr:<num> migration when PR ALREADY has a brain_thread_workspaces row:
	//    the PR's existing workspace binding MUST be preserved (not overwritten), the deleted branch's
	//    workspace row cleaned up, and open action items from the branch migrated to the PR thread_id.
	existingPR, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core#90 · Existing PR",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:90",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/core",
			SubjectType:  "PullRequest",
			Number:       90,
			State:        "closed", // temporarily closed so standalone branch row can also exist before PR reopens
			HeadBranch:   "feat/reopen-merge",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(time.Minute), "gh:pr:acme/core#90:opened"),
			ThreadTS:     "pr:90",
			AuthorID:     "gusdev",
			RenderedText: "Initial PR #90",
		}},
	})
	if err != nil {
		t.Fatalf("seed PR #90: %v", err)
	}
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      existingPR.Thread.ID,
		ProjectID:     "proj_core",
		ProjectSlug:   "core",
		EnvironmentID: "env_pr_existing",
		LastRunID:     "run_pr_existing",
	}); err != nil {
		t.Fatalf("bind workspace to PR #90: %v", err)
	}

	branchThread, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core@feat/reopen-merge",
		ChannelKind:    brainstore.ChannelKindGitHubBranch,
		ThreadTS:       "branch:feat/reopen-merge",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/core",
			SubjectType:  "Branch",
			State:        "active",
			HeadBranch:   "feat/reopen-merge",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    brainstore.FormatGitHubEventTS(t0.Add(2*time.Minute), "gh:branch:reopen-merge"),
			ThreadTS:     "branch:feat/reopen-merge",
			AuthorID:     "gusdev",
			RenderedText: "Branch push while PR closed",
		}},
	})
	if err != nil {
		t.Fatalf("seed branch thread: %v", err)
	}
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      branchThread.Thread.ID,
		ProjectID:     "proj_core",
		ProjectSlug:   "core",
		EnvironmentID: "env_branch_secondary",
		LastRunID:     "run_branch_secondary",
	}); err != nil {
		t.Fatalf("bind workspace to branch: %v", err)
	}
	pendingBranchAct, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: branchThread.Thread.ID,
		Kind:     brainstore.ActionKindOrganize,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Pending branch task",
	})
	if err != nil {
		t.Fatalf("insert pending action on branch: %v", err)
	}

	// Reopen/update PR #90 -> absorbs branchThread, preserves env_pr_existing, and migrates pendingBranchAct!
	reopened, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:gusdev",
		ChannelID:      "acme/core",
		ChannelName:    "core#90 · Existing PR",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:90",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/core",
			SubjectType:  "PullRequest",
			Number:       90,
			State:        "open",
			HeadBranch:   "feat/reopen-merge",
		},
	})
	if err != nil {
		t.Fatalf("reopen PR #90: %v", err)
	}
	if len(reopened.RemovedThreadIDs) != 1 || reopened.RemovedThreadIDs[0] != branchThread.Thread.ID {
		t.Fatalf("expected branch thread %s removed on merge, got %+v", branchThread.Thread.ID, reopened.RemovedThreadIDs)
	}
	survivingWS, err := bs.GetThreadWorkspace(ctx, existingPR.Thread.ID)
	if err != nil || survivingWS.EnvironmentID != "env_pr_existing" {
		t.Fatalf("expected PR's existing workspace env_pr_existing preserved, got %+v (err=%v)", survivingWS, err)
	}
	if _, err := bs.GetThreadWorkspace(ctx, branchThread.Thread.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected old branch workspace row deleted, got err=%v", err)
	}
	migratedAct, err := bs.GetActionItem(ctx, pendingBranchAct.ID)
	if err != nil || migratedAct.ThreadID != existingPR.Thread.ID {
		t.Fatalf("expected pending action migrated to PR thread %s, got %+v (err=%v)", existingPR.Thread.ID, migratedAct, err)
	}
}

func TestDismissedGitHubNonCommentWakeupsBenignWatermarkAndNotificationIDPreservation(t *testing.T) {
	ctx := context.Background()

	// Verify additive ALTER TABLE migration on a legacy brain_dismissed_threads table lacking gh_state/gh_reason/mentions_self.
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })
	if _, err := base.DB().ExecContext(ctx, `
		CREATE TABLE brain_dismissed_threads (
			profile TEXT NOT NULL,
			channel_id TEXT NOT NULL,
			thread_ts TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'slack',
			dismissed_last_ts TEXT NOT NULL DEFAULT '',
			dismissed_event_ns INTEGER NOT NULL DEFAULT 0,
			gh_head_sha TEXT NOT NULL DEFAULT '',
			gh_ci_status TEXT NOT NULL DEFAULT '',
			dismissed_at DATETIME NOT NULL,
			PRIMARY KEY (profile, channel_id, thread_ts)
		)
	`); err != nil {
		t.Fatalf("seed legacy brain_dismissed_threads: %v", err)
	}

	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("brainstore.New migration on legacy table: %v", err)
	}

	t0 := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	prOpenTS := brainstore.FormatGitHubEventTS(t0, "gh:pr:acme/api#301:opened")

	makePR := func(state, reason, title, notifID string, mentionsSelf bool, updatedAt time.Time) brainstore.UpsertThreadInput {
		u := updatedAt.UTC()
		capReason := reason
		if mentionsSelf {
			capReason = "mention"
		}
		return brainstore.UpsertThreadInput{
			Source:          brainstore.ThreadSourceGitHub,
			Profile:         "github:gusdev",
			WorkspaceID:     "gusdev",
			WorkspaceName:   "@gusdev",
			ChannelID:       "acme/api",
			ChannelName:     "api#301 · " + title,
			ChannelKind:     brainstore.ChannelKindGitHubPR,
			ThreadTS:        "pr:301",
			IsActualThread:  true,
			CaptureReason:   capReason,
			MentionsSelf:    mentionsSelf,
			MarkHydrated:    true,
			IncrementUnread: true,
			Stage:           "hydrated",
			GitHub: &brainstore.GitHubThreadMeta{
				RepoFullName:   "acme/api",
				SubjectType:    "PullRequest",
				Number:         301,
				Title:          title,
				State:          state,
				AuthorLogin:    "teammate",
				HeadBranch:     "feat/tombstone",
				BaseBranch:     "main",
				HeadSHA:        "sha_const_1",
				CIStatus:       "success",
				Reason:         reason,
				NotificationID: notifID,
				UpdatedAt:      &u,
			},
			Messages: []brainstore.ThreadMessage{{
				MessageTS:    prOpenTS,
				ThreadTS:     "pr:301",
				AuthorID:     "teammate",
				AuthorName:   "Teammate",
				IsSelf:       false,
				RawText:      "[PR #301] " + title,
				RenderedText: "[PR #301] " + title,
				Source:       "gh_pr_opened",
				MessageTime:  t0,
			}},
		}
	}

	// 1. NotificationID preservation across Search-driven updates (empty incoming NotificationID).
	created, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "comment", "Initial title", "notif_301_orig", false, t0))
	if err != nil || created.Thread == nil || created.Thread.GitHub == nil {
		t.Fatalf("create PR #301: %v", err)
	}
	if created.Thread.GitHub.NotificationID != "notif_301_orig" {
		t.Fatalf("expected notif_301_orig, got %q", created.Thread.GitHub.NotificationID)
	}

	// Search poll updates PR #301 with NotificationID="" -> stored NotificationID MUST survive in SQLite!
	searchUpd, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "author", "Edited title via search", "", false, t0.Add(2*time.Minute)))
	if err != nil || searchUpd.Thread == nil || searchUpd.Thread.GitHub == nil {
		t.Fatalf("search update PR #301: %v", err)
	}
	if searchUpd.Thread.GitHub.NotificationID != "notif_301_orig" {
		t.Fatalf("expected NotificationID notif_301_orig preserved on search update, got %q", searchUpd.Thread.GitHub.NotificationID)
	}
	reloaded, err := bs.GetThread(ctx, created.Thread.ID)
	if err != nil || reloaded.GitHub == nil || reloaded.GitHub.NotificationID != "notif_301_orig" {
		t.Fatalf("expected reloaded SQLite row to retain notif_301_orig, got %+v (err=%v)", reloaded, err)
	}

	// 2. Dismiss PR #301 -> verify tombstone records gh_state & gh_reason, and benign title/label bump advances DismissedEventNs.
	if _, err := bs.DeleteThread(ctx, created.Thread.ID); err != nil {
		t.Fatalf("delete PR #301: %v", err)
	}
	d0, err := bs.GetDismissedThread(ctx, "github:gusdev", "acme/api", "pr:301")
	if err != nil || d0 == nil || d0.GHState != "open" || d0.GHReason != "author" || d0.MentionsSelf {
		t.Fatalf("unexpected initial tombstone: %+v (err=%v)", d0, err)
	}

	benignBumpAt := t0.Add(10 * time.Minute)
	benignRes, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "author", "Benign label/title edit", "", false, benignBumpAt))
	if err != nil || !benignRes.Suppressed || benignRes.Thread != nil {
		t.Fatalf("expected benign title/label edit to stay suppressed, got %+v (err=%v)", benignRes, err)
	}
	dAfterBenign, err := bs.GetDismissedThread(ctx, "github:gusdev", "acme/api", "pr:301")
	if err != nil || dAfterBenign == nil || dAfterBenign.DismissedEventNs != benignBumpAt.UnixNano() {
		t.Fatalf("expected DismissedEventNs advanced to %d, got %+v (err=%v)", benignBumpAt.UnixNano(), dAfterBenign, err)
	}

	// 3. Wakeup A: review_requested on dismissed PR (without new comment or SHA/CI change).
	wakeReview, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "review_requested", "Benign label/title edit", "", false, t0.Add(12*time.Minute)))
	if err != nil || wakeReview.Suppressed || wakeReview.Thread == nil {
		t.Fatalf("expected dismissed PR to wake on review_requested, got %+v (err=%v)", wakeReview, err)
	}
	if wakeReview.Thread.UnreadCount != 1 {
		t.Fatalf("expected UnreadCount=1 on review_requested wakeup, got %d", wakeReview.Thread.UnreadCount)
	}

	// Dismiss while review_requested -> benign bump while STILL review_requested must stay suppressed.
	if _, err := bs.DeleteThread(ctx, wakeReview.Thread.ID); err != nil {
		t.Fatalf("delete after review_requested: %v", err)
	}
	stillReqSup, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "review_requested", "Title tweak while still requested", "", false, t0.Add(14*time.Minute)))
	if err != nil || !stillReqSup.Suppressed {
		t.Fatalf("expected benign edit while already review_requested to stay suppressed, got %+v (err=%v)", stillReqSup, err)
	}

	// 4. Wakeup B: @mention edited into PR body (MentionsSelf false -> true, no new comment).
	wakeMention, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "review_requested", "Title tweak", "", true, t0.Add(16*time.Minute)))
	if err != nil || wakeMention.Suppressed || wakeMention.Thread == nil || !wakeMention.Thread.MentionsSelf {
		t.Fatalf("expected dismissed PR to wake on new @mention, got %+v (err=%v)", wakeMention, err)
	}
	if wakeMention.Thread.UnreadCount != 1 {
		t.Fatalf("expected UnreadCount=1 on @mention wakeup, got %d", wakeMention.Thread.UnreadCount)
	}

	// 5. Wakeup C: closed -> open reopen (both when dismissed while already closed AND when closed while dismissed then reopened).
	// Close PR while dismissed: stays suppressed and updates tombstone gh_state="closed".
	if _, err := bs.DeleteThread(ctx, wakeMention.Thread.ID); err != nil {
		t.Fatalf("delete before close->reopen: %v", err)
	}
	closedWhileDismissed, err := bs.UpsertThreadWithMessages(ctx, makePR("closed", "review_requested", "Closed PR", "", true, t0.Add(18*time.Minute)))
	if err != nil || !closedWhileDismissed.Suppressed {
		t.Fatalf("expected closing a dismissed PR to stay suppressed, got %+v (err=%v)", closedWhileDismissed, err)
	}
	dClosed, err := bs.GetDismissedThread(ctx, "github:gusdev", "acme/api", "pr:301")
	if err != nil || dClosed == nil || dClosed.GHState != "closed" {
		t.Fatalf("expected tombstone gh_state updated to 'closed', got %+v (err=%v)", dClosed, err)
	}

	// Reopening the closed PR (closed -> open) wakes it immediately!
	wakeReopen, err := bs.UpsertThreadWithMessages(ctx, makePR("open", "review_requested", "Reopened PR", "", true, t0.Add(20*time.Minute)))
	if err != nil || wakeReopen.Suppressed || wakeReopen.Thread == nil {
		t.Fatalf("expected dismissed closed PR to wake when reopened, got %+v (err=%v)", wakeReopen, err)
	}
	if wakeReopen.Thread.UnreadCount != 1 {
		t.Fatalf("expected UnreadCount=1 on reopen wakeup, got %d", wakeReopen.Thread.UnreadCount)
	}
}
