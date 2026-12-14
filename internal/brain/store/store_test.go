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
	th, msgs, added, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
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
	if added != 1 || th.UnreadCount != 1 || len(msgs) != 1 {
		t.Fatalf("unexpected initial thread state: added=%d unread=%d msgs=%d", added, th.UnreadCount, len(msgs))
	}

	// Hydrate parent + existing reply: should sort chronologically and NOT double-increment unread.
	th2, msgs2, _, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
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
	if th2.ID != th.ID || th2.MessageCount != 2 || th2.UnreadCount != 1 || th2.HydratedAt == nil {
		t.Fatalf("unexpected hydrated thread summary: %+v", th2)
	}
	if msgs2[0].AuthorName != "Bob" || msgs2[1].AuthorName != "Alice Silva" {
		t.Fatalf("expected chronological Bob -> Alice Silva, got %+v", msgs2)
	}

	// 4. DM 30-minute conversation window lookup.
	_, _, _, err = bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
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
