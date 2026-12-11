package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestNodeEnrollmentLifecycleAndSingleUse(t *testing.T) {
	st, err := Open(":memory:", t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	enr := &NodeEnrollment{
		ID:            "enr-1",
		TokenHash:     "hash-join-1",
		NodeName:      "Homelab Dell",
		Tags:          []string{"homelab", "kvm"},
		ServerHTTPURL: "http://100.64.0.10:8090",
		CreatedAt:     now,
		ExpiresAt:     now.Add(15 * time.Minute),
	}
	if err := st.CreateNodeEnrollment(ctx, enr); err != nil {
		t.Fatalf("CreateNodeEnrollment: %v", err)
	}

	// List returns the created enrollment.
	list, err := st.ListNodeEnrollments(ctx)
	if err != nil {
		t.Fatalf("ListNodeEnrollments: %v", err)
	}
	if len(list) != 1 || list[0].ID != "enr-1" || list[0].NodeName != "Homelab Dell" || len(list[0].Tags) != 2 {
		t.Fatalf("unexpected enrollments list: %+v", list)
	}

	// Unknown token hash fails with ErrEnrollmentInvalid.
	if _, err := st.ConsumeNodeEnrollment(ctx, "wrong-hash", "", "host-a", now); !errors.Is(err, ErrEnrollmentInvalid) {
		t.Fatalf("expected ErrEnrollmentInvalid, got %v", err)
	}

	// Consuming at/after expiry fails with ErrEnrollmentExpired.
	if _, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "", "host-a", now.Add(15*time.Minute)); !errors.Is(err, ErrEnrollmentExpired) {
		t.Fatalf("expected ErrEnrollmentExpired, got %v", err)
	}

	// Valid consumption derives node_id from enrollment's configured NodeName when nodeID is empty.
	consumed, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "", "host-fallback", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ConsumeNodeEnrollment: %v", err)
	}
	if consumed.UsedAt == nil || consumed.UsedByNodeID != "homelab-dell" {
		t.Fatalf("unexpected consumed enrollment: %+v", consumed)
	}

	// Second consumption of same token fails with ErrEnrollmentUsed (single-use).
	if _, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "other", "other", now.Add(2*time.Minute)); !errors.Is(err, ErrEnrollmentUsed) {
		t.Fatalf("expected ErrEnrollmentUsed on replay, got %v", err)
	}

	// GetNodeEnrollment reflects UsedByNodeID.
	fetched, err := st.GetNodeEnrollment(ctx, "enr-1")
	if err != nil {
		t.Fatalf("GetNodeEnrollment: %v", err)
	}
	if fetched.UsedByNodeID != "homelab-dell" || fetched.UsedAt == nil {
		t.Fatalf("unexpected fetched enrollment: %+v", fetched)
	}
}

func TestNodeCredentialsUpsertValidateRevokeAndDeleteNode(t *testing.T) {
	st, err := Open(":memory:", t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Insert credential and validate.
	if err := st.UpsertNodeCredential(ctx, "node-lab-1", "Lab 1", "cred-hash-1"); err != nil {
		t.Fatalf("UpsertNodeCredential: %v", err)
	}
	nodeID, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-1")
	if err != nil || !ok || nodeID != "node-lab-1" {
		t.Fatalf("ValidateNodeCredential = (%q, %v, %v), want (node-lab-1, true, nil)", nodeID, ok, err)
	}

	// Unknown hash returns false without error.
	if id, ok, err := st.ValidateNodeCredential(ctx, "nonexistent"); err != nil || ok || id != "" {
		t.Fatalf("expected unknown hash to fail validation, got (%q, %v, %v)", id, ok, err)
	}

	// Revoke invalidates credential immediately.
	if err := st.RevokeNodeCredential(ctx, "node-lab-1"); err != nil {
		t.Fatalf("RevokeNodeCredential: %v", err)
	}
	if id, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-1"); err != nil || ok || id != "" {
		t.Fatalf("expected revoked credential to be rejected, got (%q, %v, %v)", id, ok, err)
	}

	// Re-upserting credential for same node_id rotates token and clears revoked_at.
	if err := st.UpsertNodeCredential(ctx, "node-lab-1", "Lab 1 Rotated", "cred-hash-2"); err != nil {
		t.Fatalf("UpsertNodeCredential rotate: %v", err)
	}
	if id, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-2"); err != nil || !ok || id != "node-lab-1" {
		t.Fatalf("expected rotated credential to be valid, got (%q, %v, %v)", id, ok, err)
	}

	// DeleteNode removes the node row and returns ErrNotFound on second delete.
	if err := st.UpsertNode(ctx, Node{
		ID:           "node-lab-1",
		Name:         "Lab 1",
		Tags:         []string{"homelab"},
		Status:       "online",
		Capabilities: protocol.NodeCapabilities{Driver: "incus", Version: "v0.1.0", BaseImageReady: true},
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	if err := st.CreateSession(ctx, Session{
		ID:            "sess-active-1",
		NodeID:        "node-lab-1",
		Prompt:        "active task",
		DefaultBranch: "main",
		BranchName:    "litchi/act1",
		CLIAdapter:    "claude-code",
		RuntimeType:   "vm",
		State:         protocol.StateRunning,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cnt, err := st.CountActiveSessionsByNode(ctx, "node-lab-1")
	if err != nil || cnt != 1 {
		t.Fatalf("CountActiveSessionsByNode = (%d, %v), want (1, nil)", cnt, err)
	}

	if err := st.DeleteNode(ctx, "node-lab-1"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	if err := st.DeleteNode(ctx, "node-lab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second DeleteNode, got %v", err)
	}

	// Session node_id was set to NULL via ON DELETE SET NULL.
	sess, err := st.GetSession(ctx, "sess-active-1")
	if err != nil {
		t.Fatalf("GetSession after DeleteNode: %v", err)
	}
	if sess.NodeID != "" {
		t.Fatalf("expected session.NodeID to be cleared on DeleteNode, got %q", sess.NodeID)
	}
}
