package store

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestStoreLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := Open(":memory:", tmpDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	if err := st.UpsertNode(ctx, Node{
		ID:     "node-1",
		Name:   "dell-vps",
		Tags:   []string{"homelab"},
		Status: "online",
		Capabilities: protocol.NodeCapabilities{
			Driver:   "incus",
			CPUCores: 6,
		},
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	nodes, err := st.ListNodes(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].Name != "dell-vps" {
		t.Fatalf("ListNodes: %v, %+v", err, nodes)
	}

	if err := st.CreateProject(ctx, Project{
		ID:      "proj-1",
		Name:    "smoke-app",
		RepoURL: "https://example.com/smoke.git",
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	if err := st.CreateSession(ctx, Session{
		ID:          "sess-1",
		ProjectID:   "proj-1",
		NodeID:      "node-1",
		Title:       "Test session",
		Prompt:      "Build feature",
		RepoURL:     "https://example.com/smoke.git",
		CLIAdapter:  "claude-code",
		RuntimeType: "vm",
		VCPU:        2,
		MemoryMB:    4096,
		DiskGB:      25,
		State:       protocol.StateQueued,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if err := st.UpdateSessionState(ctx, "sess-1", protocol.StateRunning, "", "litchi-sess-1"); err != nil {
		t.Fatalf("UpdateSessionState: %v", err)
	}
	if err := st.UpdateSessionTakeover(ctx, "sess-1", true); err != nil {
		t.Fatalf("UpdateSessionTakeover: %v", err)
	}

	sess, err := st.GetSession(ctx, "sess-1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.State != protocol.StateRunning || !sess.TakeoverActive || sess.VMInstanceName != "litchi-sess-1" || sess.StartedAt == nil {
		t.Fatalf("unexpected session: %+v", sess)
	}

	ev1, err := st.AppendEvent(ctx, "sess-1", protocol.EventProgress, json.RawMessage(`{"phase":"boot"}`))
	if err != nil || ev1.Seq != 1 {
		t.Fatalf("AppendEvent 1: %v %+v", err, ev1)
	}
	ev2, err := st.AppendEvent(ctx, "sess-1", protocol.EventAssistantMessage, json.RawMessage(`{"text":"hi"}`))
	if err != nil || ev2.Seq != 2 {
		t.Fatalf("AppendEvent 2: %v %+v", err, ev2)
	}

	events, err := st.ListEvents(ctx, "sess-1", 1)
	if err != nil || len(events) != 1 || events[0].Seq != 2 {
		t.Fatalf("ListEvents afterSeq=1: %v %+v", err, events)
	}

	art, err := st.SaveArtifact(ctx, Artifact{
		ID:        "art-1",
		SessionID: "sess-1",
		Name:      "screen.png",
		Kind:      "screenshot",
		MimeType:  "image/png",
	}, []byte("fakepng"))
	if err != nil {
		t.Fatalf("SaveArtifact: %v", err)
	}
	b, err := os.ReadFile(art.StoragePath)
	if err != nil || string(b) != "fakepng" {
		t.Fatalf("artifact file mismatch: %v %q", err, string(b))
	}

	if _, err := st.UpsertPreview(ctx, Preview{ID: "prev-1", SessionID: "sess-1", Name: "web", VMPort: 3000}); err != nil {
		t.Fatalf("UpsertPreview: %v", err)
	}
	previews, err := st.ListPreviews(ctx, "sess-1")
	if err != nil || len(previews) != 1 || previews[0].Path != "/preview/sess-1/3000/" {
		t.Fatalf("ListPreviews: %v %+v", err, previews)
	}
}
