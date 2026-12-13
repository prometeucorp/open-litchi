package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestNodeEnrollmentLifecycleAndSingleUse(t *testing.T) {
	st, err := Open(":memory:")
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

	list, err := st.ListNodeEnrollments(ctx)
	if err != nil {
		t.Fatalf("ListNodeEnrollments: %v", err)
	}
	if len(list) != 1 || list[0].ID != "enr-1" || list[0].NodeName != "Homelab Dell" || len(list[0].Tags) != 2 {
		t.Fatalf("unexpected enrollments list: %+v", list)
	}

	if _, err := st.ConsumeNodeEnrollment(ctx, "wrong-hash", "", "host-a", now); !errors.Is(err, ErrEnrollmentInvalid) {
		t.Fatalf("expected ErrEnrollmentInvalid, got %v", err)
	}
	if _, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "", "host-a", now.Add(15*time.Minute)); !errors.Is(err, ErrEnrollmentExpired) {
		t.Fatalf("expected ErrEnrollmentExpired, got %v", err)
	}

	consumed, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "", "host-fallback", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ConsumeNodeEnrollment: %v", err)
	}
	if consumed.UsedAt == nil || consumed.UsedByNodeID != "homelab-dell" {
		t.Fatalf("unexpected consumed enrollment: %+v", consumed)
	}

	if _, err := st.ConsumeNodeEnrollment(ctx, "hash-join-1", "other", "other", now.Add(2*time.Minute)); !errors.Is(err, ErrEnrollmentUsed) {
		t.Fatalf("expected ErrEnrollmentUsed on replay, got %v", err)
	}

	fetched, err := st.GetNodeEnrollment(ctx, "enr-1")
	if err != nil {
		t.Fatalf("GetNodeEnrollment: %v", err)
	}
	if fetched.UsedByNodeID != "homelab-dell" || fetched.UsedAt == nil {
		t.Fatalf("unexpected fetched enrollment: %+v", fetched)
	}
}

func TestNodeCredentialsUpsertValidateRevokeAndDeleteNode(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	if err := st.UpsertNodeCredential(ctx, "node-lab-1", "Lab 1", "cred-hash-1"); err != nil {
		t.Fatalf("UpsertNodeCredential: %v", err)
	}
	nodeID, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-1")
	if err != nil || !ok || nodeID != "node-lab-1" {
		t.Fatalf("ValidateNodeCredential = (%q, %v, %v), want (node-lab-1, true, nil)", nodeID, ok, err)
	}

	if id, ok, err := st.ValidateNodeCredential(ctx, "nonexistent"); err != nil || ok || id != "" {
		t.Fatalf("expected unknown hash to fail validation, got (%q, %v, %v)", id, ok, err)
	}

	if err := st.RevokeNodeCredential(ctx, "node-lab-1"); err != nil {
		t.Fatalf("RevokeNodeCredential: %v", err)
	}
	if id, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-1"); err != nil || ok || id != "" {
		t.Fatalf("expected revoked credential to be rejected, got (%q, %v, %v)", id, ok, err)
	}

	if err := st.UpsertNodeCredential(ctx, "node-lab-1", "Lab 1 Rotated", "cred-hash-2"); err != nil {
		t.Fatalf("UpsertNodeCredential rotate: %v", err)
	}
	if id, ok, err := st.ValidateNodeCredential(ctx, "cred-hash-2"); err != nil || !ok || id != "node-lab-1" {
		t.Fatalf("expected rotated credential to be valid, got (%q, %v, %v)", id, ok, err)
	}

	if err := st.UpsertNode(ctx, Node{
		ID:           "node-lab-1",
		Name:         "Lab 1",
		Tags:         []string{"homelab"},
		Status:       "online",
		Capabilities: protocol.NodeCapabilities{Driver: "incus", Version: "v0.2.0", BaseImageReady: true},
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	if err := st.CreateEnvironment(ctx, Environment{
		ID:          "env-active-1",
		NodeID:      "node-lab-1",
		Slug:        "env-active-1",
		RuntimeType: "vm",
		State:       protocol.EnvStateRunning,
	}); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}
	cnt, err := st.CountActiveEnvironmentsByNode(ctx, "node-lab-1")
	if err != nil || cnt != 1 {
		t.Fatalf("CountActiveEnvironmentsByNode = (%d, %v), want (1, nil)", cnt, err)
	}

	if err := st.DeleteNode(ctx, "node-lab-1"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	if err := st.DeleteNode(ctx, "node-lab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second DeleteNode, got %v", err)
	}

	// Environment node_id was set to NULL via ON DELETE SET NULL.
	env, err := st.GetEnvironment(ctx, "env-active-1")
	if err != nil {
		t.Fatalf("GetEnvironment after DeleteNode: %v", err)
	}
	if env.NodeID != "" {
		t.Fatalf("expected env.NodeID to be cleared on DeleteNode, got %q", env.NodeID)
	}
}
