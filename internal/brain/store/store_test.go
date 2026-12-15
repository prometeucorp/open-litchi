package store_test

import (
	"context"
	"testing"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func openTestBrainStore(t *testing.T) *brainstore.Store {
	t.Helper()
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })

	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("new brain store: %v", err)
	}
	return bs
}

func TestCompareSlackTSPrecision(t *testing.T) {
	if got := brainstore.CompareSlackTS("1734123456.000100", "1734123456.000200"); got >= 0 {
		t.Fatalf("expected .000100 < .000200, got %d", got)
	}
	if got := brainstore.CompareSlackTS("1734123456.000200", "1734123456.000200"); got != 0 {
		t.Fatalf("expected equal timestamps, got %d", got)
	}
}

func TestWorkspacesChannelsAndThreadDeduplication(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// 1. Multi-workspace configuration persistence.
	cfg1 := brainstore.DefaultWorkspaceConfig("T_CAPIM", "T_CAPIM", "Capim", "https://capim.slack.com")
	cfg1.Enabled = true
	if _, err := bs.UpsertWorkspaceConfig(ctx, cfg1); err != nil {
		t.Fatalf("upsert workspace 1: %v", err)
	}

	cfg2 := brainstore.DefaultWorkspaceConfig("T_PROM", "T_PROM", "Prometeu", "https://prometeu.slack.com")
	cfg2.Enabled = true
	if _, err := bs.UpsertWorkspaceConfig(ctx, cfg2); err != nil {
		t.Fatalf("upsert workspace 2: %v", err)
	}

	configs, err := bs.ListWorkspaceConfigs(ctx)
	if err != nil {
		t.Fatalf("list workspaces: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("expected 2 workspaces, got %d", len(configs))
	}

	// 2. Catalog sync preserves explicit operator follow overrides.
	tVal := true
	if _, err := bs.SetChannelFollowed(ctx, "T_CAPIM", "C_ENG", &tVal, &brainstore.Channel{
		Name:        "eng",
		DisplayName: "eng",
		Kind:        brainstore.ChannelKindPublic,
	}); err != nil {
		t.Fatalf("set channel followed: %v", err)
	}

	if err := bs.ReplaceWorkspaceCatalog(ctx, "T_CAPIM", []brainstore.Channel{
		{
			ChannelID:      "C_ENG",
			WorkspaceID:    "T_CAPIM",
			Name:           "eng-backend",
			DisplayName:    "eng-backend",
			Kind:           brainstore.ChannelKindPublic,
			LastActivityAt: 1734123000,
		},
		{
			ChannelID:   "C_RANDOM",
			WorkspaceID: "T_CAPIM",
			Name:        "random",
			DisplayName: "random",
			Kind:        brainstore.ChannelKindPublic,
		},
	}); err != nil {
		t.Fatalf("replace catalog: %v", err)
	}

	chEng, err := bs.GetChannel(ctx, "T_CAPIM", "C_ENG")
	if err != nil {
		t.Fatalf("get C_ENG: %v", err)
	}
	if chEng.Followed == nil || !*chEng.Followed || chEng.DisplayName != "eng-backend" {
		t.Fatalf("expected C_ENG followed=true with updated name eng-backend, got %+v", chEng)
	}

	// 3. Upsert incoming thread + backfill earlier parent via hydration without duplicating messages.
	uRes1, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_CAPIM",
		WorkspaceID:     "T_CAPIM",
		WorkspaceName:   "Capim",
		ChannelID:       "C_ENG",
		ChannelName:     "eng-backend",
		ChannelKind:     brainstore.ChannelKindPublic,
		ThreadTS:        "1734123400.000100",
		IsActualThread:  true,
		CaptureReason:   "followed_channel",
		IncrementUnread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734123450.000200",
				ThreadTS:     "1734123400.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RawText:      "Second reply arriving via WS",
				RenderedText: "Second reply arriving via WS",
				Source:       "ws",
			},
		},
	})
	if err != nil {
		t.Fatalf("initial upsert thread: %v", err)
	}
	th, msgs, added := uRes1.Thread, uRes1.Messages, uRes1.AddedCount
	if added != 1 || th.UnreadCount != 1 || len(msgs) != 1 {
		t.Fatalf("unexpected initial thread state: added=%d unread=%d msgs=%d", added, th.UnreadCount, len(msgs))
	}

	// Hydrate parent + existing reply: should sort chronologically and NOT double-increment unread.
	uRes2, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_CAPIM",
		WorkspaceID:     "T_CAPIM",
		WorkspaceName:   "Capim",
		ChannelID:       "C_ENG",
		ChannelName:     "eng-backend",
		ChannelKind:     brainstore.ChannelKindPublic,
		ThreadTS:        "1734123400.000100",
		IsActualThread:  true,
		CaptureReason:   "followed_channel",
		MarkHydrated:    true,
		IncrementUnread: false,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734123400.000100",
				ThreadTS:     "1734123400.000100",
				AuthorID:     "U_BOB",
				AuthorName:   "Bob",
				RawText:      "Root thread question",
				RenderedText: "Root thread question",
				Source:       "hydrated",
			},
			{
				MessageTS:    "1734123450.000200",
				ThreadTS:     "1734123400.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice Silva",
				RawText:      "Second reply arriving via WS",
				RenderedText: "Second reply arriving via WS",
				Source:       "hydrated",
			},
		},
	})
	if err != nil {
		t.Fatalf("hydrated upsert thread: %v", err)
	}
	th2, msgs2 := uRes2.Thread, uRes2.Messages
	if th2.ID != th.ID || th2.MessageCount != 2 || th2.UnreadCount != 1 || th2.HydratedAt == nil {
		t.Fatalf("unexpected hydrated thread summary: %+v", th2)
	}
	if msgs2[0].AuthorName != "Bob" || msgs2[1].AuthorName != "Alice Silva" {
		t.Fatalf("expected chronological Bob -> Alice Silva, got %+v", msgs2)
	}

	// 4. DM 30-minute conversation window lookup.
	_, err = bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_PROM",
		WorkspaceID:     "T_PROM",
		WorkspaceName:   "Prometeu",
		ChannelID:       "D_MARIA",
		ChannelName:     "DM: Maria",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1734200000.000100",
		IsActualThread:  false,
		CaptureReason:   "dm",
		IncrementUnread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734200000.000100",
				AuthorID:     "U_MARIA",
				AuthorName:   "Maria",
				RawText:      "Oi Gus!",
				RenderedText: "Oi Gus!",
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert DM: %v", err)
	}

	activeDM, err := bs.FindActiveDMThread(ctx, "T_PROM", "D_MARIA", "1734200600.000100", 30*time.Minute)
	if err != nil || activeDM == nil {
		t.Fatalf("expected active DM within 10m window, got %v (err=%v)", activeDM, err)
	}
	expiredDM, err := bs.FindActiveDMThread(ctx, "T_PROM", "D_MARIA", "1734205000.000100", 30*time.Minute)
	if err != nil || expiredDM != nil {
		t.Fatalf("expected nil DM outside 30m window, got %+v (err=%v)", expiredDM, err)
	}
}

func TestDMBackfillMergeAndThreadPagination(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// 1. Live listening starts mid-conversation and captures message #2.
	liveRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_CAPIM",
		WorkspaceID:     "T_CAPIM",
		WorkspaceName:   "Capim",
		ChannelID:       "D_PEDRO",
		ChannelName:     "DM: Pedro",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1734400120.000200",
		IsActualThread:  false,
		CaptureReason:   "dm",
		IncrementUnread: true,
		MatchDMWindow:   30 * time.Minute,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734400120.000200",
				AuthorID:     "U_PEDRO",
				AuthorName:   "Pedro",
				RawText:      "Can you check 100% of the rollout?",
				RenderedText: "Can you check 100% of the rollout?",
				Source:       "ws",
			},
		},
	})
	if err != nil {
		t.Fatalf("live DM insert: %v", err)
	}
	liveDM := liveRes.Thread

	// 2. Backfill pulls message #1 (2 minutes earlier) + message #2 with ThreadTS = message #1.
	// MatchDMWindow must merge into liveDM instead of creating a duplicate card!
	mergedRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_CAPIM",
		WorkspaceID:     "T_CAPIM",
		WorkspaceName:   "Capim",
		ChannelID:       "D_PEDRO",
		ChannelName:     "DM: Pedro",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1734400000.000100",
		IsActualThread:  false,
		CaptureReason:   "manual_sync",
		MarkHydrated:    true,
		IncrementUnread: false,
		MatchDMWindow:   30 * time.Minute,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734400000.000100",
				AuthorID:     "U_PEDRO",
				AuthorName:   "Pedro",
				RawText:      "Hey Gus, quick question",
				RenderedText: "Hey Gus, quick question",
				Source:       "sync",
			},
			{
				MessageTS:    "1734400120.000200",
				AuthorID:     "U_PEDRO",
				AuthorName:   "Pedro",
				RawText:      "Can you check 100% of the rollout?",
				RenderedText: "Can you check 100% of the rollout?",
				Source:       "sync",
			},
		},
	})
	if err != nil {
		t.Fatalf("backfill DM merge: %v", err)
	}
	mergedDM, msgs := mergedRes.Thread, mergedRes.Messages
	if mergedDM.ID != liveDM.ID || len(msgs) != 2 || mergedDM.UnreadCount != 1 {
		t.Fatalf("expected backfill to merge into single DM card (id=%s->%s, msgs=%d, unread=%d)", liveDM.ID, mergedDM.ID, len(msgs), mergedDM.UnreadCount)
	}

	// 3. Separate DM conversation 2 hours later must create a distinct card.
	laterRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:         "T_CAPIM",
		WorkspaceID:     "T_CAPIM",
		WorkspaceName:   "Capim",
		ChannelID:       "D_PEDRO",
		ChannelName:     "DM: Pedro",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1734408000.000100",
		IsActualThread:  false,
		CaptureReason:   "dm",
		IncrementUnread: true,
		MatchDMWindow:   30 * time.Minute,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734408000.000100",
				AuthorID:     "U_PEDRO",
				AuthorName:   "Pedro",
				RawText:      "1000 items processed cleanly",
				RenderedText: "1000 items processed cleanly",
				Source:       "ws",
			},
		},
	})
	if err != nil {
		t.Fatalf("later DM insert: %v", err)
	}
	laterDM := laterRes.Thread
	if laterDM.ID == liveDM.ID {
		t.Fatalf("expected separate DM 2h later to create a distinct thread card")
	}

	// 4. Verify ListThreadsPage offset/has_more pagination and SQL LIKE % escaping.
	page1, hasMore1, err := bs.ListThreadsPage(ctx, brainstore.ThreadFilter{Limit: 1, Offset: 0})
	if err != nil || len(page1) != 1 || !hasMore1 || page1[0].ID != laterDM.ID {
		t.Fatalf("unexpected page 1: len=%d hasMore=%v err=%v", len(page1), hasMore1, err)
	}
	page2, hasMore2, err := bs.ListThreadsPage(ctx, brainstore.ThreadFilter{Limit: 1, Offset: 1})
	if err != nil || len(page2) != 1 || hasMore2 || page2[0].ID != liveDM.ID {
		t.Fatalf("unexpected page 2: len=%d hasMore=%v err=%v", len(page2), hasMore2, err)
	}

	escapedMatches, _, err := bs.ListThreadsPage(ctx, brainstore.ThreadFilter{Query: "100%"})
	if err != nil || len(escapedMatches) != 1 || escapedMatches[0].ID != liveDM.ID {
		t.Fatalf("expected literal '100%%' search to match only liveDM, got %+v (err=%v)", escapedMatches, err)
	}

	// 5. Keyset cursor pagination must not skip or duplicate rows even when newer threads arrive mid-page.
	curPage1, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{Limit: 1})
	if err != nil || len(curPage1.Threads) != 1 || !curPage1.HasMore || curPage1.NextCursor == "" {
		t.Fatalf("unexpected cursor page 1: %+v (err=%v)", curPage1, err)
	}
	// Insert a brand-new thread AFTER page 1 was fetched.
	if _, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_NEW",
		ChannelName:    "announcements",
		ChannelKind:    brainstore.ChannelKindPublic,
		ThreadTS:       "1734499000.000100",
		IsActualThread: true,
		CaptureReason:  "followed_channel",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734499000.000100", AuthorID: "U_A", AuthorName: "Ana", RawText: "New arrival"},
		},
	}); err != nil {
		t.Fatalf("insert new thread mid-pagination: %v", err)
	}
	curPage2, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{Limit: 1, Cursor: curPage1.NextCursor})
	if err != nil || len(curPage2.Threads) != 1 || curPage2.Threads[0].ID != liveDM.ID {
		t.Fatalf("expected keyset cursor page 2 to return liveDM without skipping, got %+v (err=%v)", curPage2, err)
	}

	// 6. Bridging two split DM fragments reports the deleted secondary thread ID in RemovedThreadIDs.
	frag1, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:       "T_PROM",
		WorkspaceID:   "T_PROM",
		WorkspaceName: "Prometeu",
		ChannelID:     "D_BRIDGE",
		ChannelName:   "DM: Bridge",
		ChannelKind:   brainstore.ChannelKindDM,
		ThreadTS:      "1734500000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734500000.000100", AuthorID: "U_1", AuthorName: "Leo", RawText: "Part 1"},
		},
	})
	if err != nil {
		t.Fatalf("frag1: %v", err)
	}
	frag2, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:       "T_PROM",
		WorkspaceID:   "T_PROM",
		WorkspaceName: "Prometeu",
		ChannelID:     "D_BRIDGE",
		ChannelName:   "DM: Bridge",
		ChannelKind:   brainstore.ChannelKindDM,
		ThreadTS:      "1734502400.000100", // 40m later (>30m gap initially)
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734502400.000100", AuthorID: "U_1", AuthorName: "Leo", RawText: "Part 3"},
		},
	})
	if err != nil {
		t.Fatalf("frag2: %v", err)
	}
	bridged, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:       "T_PROM",
		WorkspaceID:   "T_PROM",
		WorkspaceName: "Prometeu",
		ChannelID:     "D_BRIDGE",
		ChannelName:   "DM: Bridge",
		ChannelKind:   brainstore.ChannelKindDM,
		ThreadTS:      "1734501200.000100", // 20m between frag1 and frag2, bridging both!
		MatchDMWindow: 30 * time.Minute,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734501200.000100", AuthorID: "U_1", AuthorName: "Leo", RawText: "Part 2"},
		},
	})
	if err != nil {
		t.Fatalf("bridged: %v", err)
	}
	if bridged.Thread.ID != frag1.Thread.ID || len(bridged.RemovedThreadIDs) != 1 || bridged.RemovedThreadIDs[0] != frag2.Thread.ID {
		t.Fatalf("expected frag2 (%s) in RemovedThreadIDs after merge into frag1 (%s), got %+v", frag2.Thread.ID, frag1.Thread.ID, bridged)
	}

	// 7. Every IncomingThread exposes its exact keyset Cursor so client-side trimming can roll nextCursor back cleanly.
	allPage, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListThreadsCursor all: %v", err)
	}
	if len(allPage.Threads) < 2 {
		t.Fatalf("expected at least 2 threads in store, got %d", len(allPage.Threads))
	}
	if allPage.Threads[0].Cursor == "" {
		t.Fatalf("expected non-empty per-thread Cursor on %+v", allPage.Threads[0])
	}
	resumed, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{
		Cursor: allPage.Threads[0].Cursor,
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("ListThreadsCursor from row[0].Cursor: %v", err)
	}
	if len(resumed.Threads) == 0 || resumed.Threads[0].ID != allPage.Threads[1].ID {
		t.Fatalf("expected row[0].Cursor continuation to start at row[1] (%s), got %+v", allPage.Threads[1].ID, resumed.Threads)
	}
}
