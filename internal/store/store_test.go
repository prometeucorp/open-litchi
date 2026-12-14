package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestStoreL1LifecycleAndEnvironments(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Nodes (self-hosted + cloud)
	if err := st.UpsertNode(ctx, Node{
		ID:             "node-1",
		Name:           "dell-vps",
		Tags:           []string{"homelab", "kvm"},
		Status:         "online",
		Provider:       "incus",
		ProviderKind:   "self_hosted",
		ConnectionMode: "tunnel",
		Capabilities: protocol.NodeCapabilities{
			Driver:              "incus",
			Provider:            "incus",
			ProviderKind:        "self_hosted",
			AutonomousSupported: true,
			CPUCores:            8,
			MemoryTotalMB:       32768,
			MemoryFreeMB:        24000,
			ActiveEnvironments:  1,
		},
	}); err != nil {
		t.Fatalf("UpsertNode incus: %v", err)
	}
	if err := st.UpsertNode(ctx, Node{
		ID:             "cloud-fly-gru",
		Name:           "Fly.io São Paulo",
		Tags:           []string{"cloud", "fly"},
		Status:         "online",
		Provider:       "fly",
		ProviderKind:   "cloud",
		ConnectionMode: "direct",
		Region:         "gru",
		Capabilities: protocol.NodeCapabilities{
			Driver:          "fly",
			Provider:        "fly",
			ProviderKind:    "cloud",
			ElasticCapacity: true,
			SupportedTypes:  []string{"microvm"},
		},
	}); err != nil {
		t.Fatalf("UpsertNode fly: %v", err)
	}

	nodes, err := st.ListNodes(ctx)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("ListNodes: err=%v len=%d", err, len(nodes))
	}
	// MarkAllNodesOffline only affects tunnel nodes, leaving direct cloud nodes online.
	if err := st.MarkAllNodesOffline(ctx); err != nil {
		t.Fatalf("MarkAllNodesOffline: %v", err)
	}
	n1, _ := st.GetNode(ctx, "node-1")
	nCloud, _ := st.GetNode(ctx, "cloud-fly-gru")
	if n1.Status != "offline" || nCloud.Status != "online" {
		t.Fatalf("unexpected statuses after MarkAllNodesOffline: tunnel=%s direct=%s", n1.Status, nCloud.Status)
	}

	// Multi-repo Project + slug lookup
	if err := st.CreateProject(ctx, Project{
		ID:            "proj-1",
		Name:          "Platform Stack",
		Slug:          "platform-stack",
		BlueprintYAML: "version: 2\n",
		BlueprintHash: "sha256:abc123",
		Repos: []ProjectRepo{
			{Name: "api", URL: "https://github.com/org/api.git", DefaultBranch: "main", Path: "/workspace/api", Primary: true},
			{Name: "web", URL: "https://github.com/org/web.git", DefaultBranch: "main", Path: "/workspace/web"},
		},
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	proj, err := st.GetProjectByIDOrSlug(ctx, "platform-stack")
	if err != nil || proj.ID != "proj-1" || len(proj.Repos) != 2 || proj.RepoURL != "https://github.com/org/api.git" {
		t.Fatalf("GetProjectByIDOrSlug: err=%v proj=%+v", err, proj)
	}

	// Snapshots (multi-repo commits + driver_snapshot_ref)
	if err := st.CreateSnapshot(ctx, Snapshot{
		ID:            "snap-1",
		ProjectID:     "proj-1",
		NodeID:        "node-1",
		Driver:        "incus",
		BlueprintHash: "sha256:abc123",
		Status:        "building",
	}); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := st.UpdateSnapshotStatus(
		ctx, "snap-1", "ready", "litchi-tpl-proj-1/snap-1", "aaa111",
		map[string]string{"api": "aaa111", "web": "bbb222"},
		1024*1024, "",
	); err != nil {
		t.Fatalf("UpdateSnapshotStatus: %v", err)
	}
	snap, err := st.FindReadySnapshot(ctx, "proj-1", "node-1")
	if err != nil || snap.DriverSnapshotRef != "litchi-tpl-proj-1/snap-1" || snap.RepoCommits["web"] != "bbb222" || snap.BuiltAt == nil {
		t.Fatalf("FindReadySnapshot: err=%v snap=%+v", err, snap)
	}

	// Secrets (global + project override ordering)
	if _, err := st.UpsertSecret(ctx, Secret{
		ID: "sec-1", Scope: "global", Key: "GITHUB_TOKEN", Ciphertext: []byte("ct1"), Nonce: []byte("n1"),
	}); err != nil {
		t.Fatalf("UpsertSecret global: %v", err)
	}
	if _, err := st.UpsertSecret(ctx, Secret{
		ID: "sec-2", Scope: "project", ProjectID: "proj-1", Key: "GITHUB_TOKEN", Ciphertext: []byte("ct2"), Nonce: []byte("n2"),
	}); err != nil {
		t.Fatalf("UpsertSecret project: %v", err)
	}
	secs, err := st.ListSecretsForEnv(ctx, "proj-1")
	if err != nil || len(secs) != 2 || secs[0].Scope != "global" || secs[1].Scope != "project" {
		t.Fatalf("ListSecretsForEnv ordering: err=%v secs=%+v", err, secs)
	}

	// First-class L1 Environment (ZERO prompt/cli_adapter!)
	if err := st.CreateEnvironment(ctx, Environment{
		ID:             "env-1",
		ProjectID:      "proj-1",
		NodeID:         "node-1",
		SnapshotID:     "snap-1",
		ExternalID:     "client-inst-1",
		Name:           "payments-fix",
		Slug:           "payments-fix",
		Provider:       "incus",
		RuntimeType:    "vm",
		VCPU:           4,
		MemoryMB:       8192,
		DiskGB:         40,
		State:          protocol.EnvStateCreating,
		IdleTimeoutSec: 1800,
		SSHEnabled:     true,
		Repos: []EnvironmentRepo{
			{Name: "api", URL: "https://github.com/org/api.git", Branch: "feat/pay", DefaultBranch: "main", Path: "/workspace/api", Primary: true},
		},
	}); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}

	// Duplicate external_id on active env returns ErrDuplicateExternalID
	if err := st.CreateEnvironment(ctx, Environment{
		ID:         "env-dup-ext",
		ExternalID: "client-inst-1",
		Slug:       "other-slug",
		State:      protocol.EnvStateCreating,
	}); !errors.Is(err, ErrDuplicateExternalID) {
		t.Fatalf("expected ErrDuplicateExternalID, got %v", err)
	}

	// Duplicate slug on active env returns ErrDuplicateSlug
	if err := st.CreateEnvironment(ctx, Environment{
		ID:    "env-dup-slug",
		Slug:  "payments-fix",
		State: protocol.EnvStateCreating,
	}); !errors.Is(err, ErrDuplicateSlug) {
		t.Fatalf("expected ErrDuplicateSlug, got %v", err)
	}

	// Update state -> running with ssh_host_public_key and public_previews opt-in
	if err := st.UpdateEnvironmentState(ctx, "env-1", protocol.EnvStateRunning, "", "litchi-env-1", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest"); err != nil {
		t.Fatalf("UpdateEnvironmentState running: %v", err)
	}
	if err := st.UpdateEnvironmentPublicPreviews(ctx, "env-1", true); err != nil {
		t.Fatalf("UpdateEnvironmentPublicPreviews: %v", err)
	}

	env, err := st.GetEnvironmentByExternalID(ctx, "client-inst-1")
	if err != nil {
		t.Fatalf("GetEnvironmentByExternalID: %v", err)
	}
	if env.State != protocol.EnvStateRunning || env.VMInstanceName != "litchi-env-1" ||
		env.SSHHostPublicKey != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest" || !env.PublicPreviews || env.StartedAt == nil {
		t.Fatalf("unexpected environment state: %+v", env)
	}

	// Environment Previews & Events
	prev, err := st.UpsertEnvironmentPreview(ctx, EnvironmentPreview{
		ID: "prev-1", EnvironmentID: "env-1", Name: "web", VMPort: 3000, Healthy: true,
	})
	if err != nil || prev.Path != "/preview/env-1/3000/" {
		t.Fatalf("UpsertEnvironmentPreview: err=%v prev=%+v", err, prev)
	}
	ev1, err := st.AppendEnvironmentEvent(ctx, "env-1", protocol.EnvEventLog, json.RawMessage(`{"text":"booted"}`))
	if err != nil || ev1.Seq != 1 {
		t.Fatalf("AppendEnvironmentEvent 1: err=%v ev=%+v", err, ev1)
	}
	ev2, err := st.AppendEnvironmentEvent(ctx, "env-1", protocol.EnvEventService, json.RawMessage(`{"service":"web","ready":true}`))
	if err != nil || ev2.Seq != 2 {
		t.Fatalf("AppendEnvironmentEvent 2: err=%v ev=%+v", err, ev2)
	}
	evs, err := st.ListEnvironmentEvents(ctx, "env-1", 1)
	if err != nil || len(evs) != 1 || evs[0].Seq != 2 {
		t.Fatalf("ListEnvironmentEvents: err=%v evs=%+v", err, evs)
	}

	// Active counts
	nodeCnt, err := st.CountActiveEnvironmentsByNode(ctx, "node-1")
	if err != nil || nodeCnt != 1 {
		t.Fatalf("CountActiveEnvironmentsByNode = (%d, %v), want 1", nodeCnt, err)
	}
	projCnt, err := st.CountActiveEnvironmentsByProject(ctx, "proj-1")
	if err != nil || projCnt != 1 {
		t.Fatalf("CountActiveEnvironmentsByProject = (%d, %v), want 1", projCnt, err)
	}

	// Destroying frees slug & external_id for reuse
	if err := st.UpdateEnvironmentState(ctx, "env-1", protocol.EnvStateDestroyed, "", "", ""); err != nil {
		t.Fatalf("UpdateEnvironmentState destroyed: %v", err)
	}
	if err := st.CreateEnvironment(ctx, Environment{
		ID:         "env-2",
		ExternalID: "client-inst-1",
		Slug:       "payments-fix",
		State:      protocol.EnvStateCreating,
	}); err != nil {
		t.Fatalf("expected destroyed slug/external_id to be reusable, got: %v", err)
	}
}

func TestValidateEnvSlug(t *testing.T) {
	good := []string{"a", "a1", "env-123", strings.Repeat("a", 57)}
	for _, s := range good {
		if err := ValidateEnvSlug(s); err != nil {
			t.Fatalf("expected valid slug %q, got %v", s, err)
		}
	}
	bad := []string{"", "-abc", "abc-", "ABC", "a_b", "a.b", strings.Repeat("a", 58)}
	for _, s := range bad {
		if err := ValidateEnvSlug(s); !errors.Is(err, ErrSlugInvalid) {
			t.Fatalf("expected ErrSlugInvalid for %q, got %v", s, err)
		}
	}
}

func TestEnvironmentLeasesAndIdleHibernation(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	if err := st.CreateEnvironment(ctx, Environment{
		ID:             "env-lease",
		Slug:           "env-lease",
		State:          protocol.EnvStateRunning,
		IdleTimeoutSec: 600,
	}); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}

	// Shared client lease acquired cleanly
	l1, err := st.AcquireEnvironmentLease(ctx, "env-lease", LeaseModeShared, LeaseOwnerClient, "client-1", 10*time.Minute, false)
	if err != nil || l1.Mode != LeaseModeShared || l1.OwnerType != LeaseOwnerClient {
		t.Fatalf("AcquireEnvironmentLease shared: err=%v l=%+v", err, l1)
	}

	// Exclusive autonomous lease without force MUST fail with *LeaseConflictError
	if _, err := st.AcquireEnvironmentLease(ctx, "env-lease", LeaseModeExclusive, LeaseOwnerAutonomous, "run-1", 10*time.Minute, false); !errors.Is(err, ErrEnvironmentLeased) {
		t.Fatalf("expected ErrEnvironmentLeased, got %v", err)
	} else {
		var lce *LeaseConflictError
		if !errors.As(err, &lce) || lce.Current.OwnerType != LeaseOwnerClient {
			t.Fatalf("expected LeaseConflictError with client owner, got %v", err)
		}
	}

	// Exclusive lease with force succeeds (3h TTL)
	l2, err := st.AcquireEnvironmentLease(ctx, "env-lease", LeaseModeExclusive, LeaseOwnerAutonomous, "run-1", 3*time.Hour, true)
	if err != nil || l2.Mode != LeaseModeExclusive || l2.OwnerID != "run-1" {
		t.Fatalf("AcquireEnvironmentLease force: err=%v l=%+v", err, l2)
	}

	// Active (non-expired) exclusive lease blocks idle hibernation at +2h
	future := time.Now().UTC().Add(2 * time.Hour)
	idle, err := st.ListIdleEnvironmentsForHibernation(ctx, future)
	if err != nil || len(idle) != 0 {
		t.Fatalf("expected active exclusive leased env NOT idle, got err=%v len=%d", err, len(idle))
	}
	// Once past the 3h lease TTL (+4h), expired lease no longer blocks hibernation
	pastLease := time.Now().UTC().Add(4 * time.Hour)
	idlePastLease, err := st.ListIdleEnvironmentsForHibernation(ctx, pastLease)
	if err != nil || len(idlePastLease) != 1 {
		t.Fatalf("expected expired exclusive lease env to be eligible for hibernation, got err=%v len=%d", err, len(idlePastLease))
	}

	// Releasing lease restores shared client ownership
	if err := st.ReleaseEnvironmentLease(ctx, "env-lease", "run-1", LeaseOwnerClient, "client-1"); err != nil {
		t.Fatalf("ReleaseEnvironmentLease: %v", err)
	}
	env, _ := st.GetEnvironment(ctx, "env-lease")
	if env.Lease.Mode != LeaseModeShared || env.Lease.OwnerType != LeaseOwnerClient || env.Lease.OwnerID != "client-1" {
		t.Fatalf("expected restored client shared lease, got %+v", env.Lease)
	}

	// Now after idle timeout (no exclusive lease), env IS returned for hibernation
	idleAfterRelease, err := st.ListIdleEnvironmentsForHibernation(ctx, future)
	if err != nil || len(idleAfterRelease) != 1 || idleAfterRelease[0].ID != "env-lease" {
		t.Fatalf("expected env idle after release, got err=%v idle=%+v", err, idleAfterRelease)
	}

	// Fresh event prevents immediate hibernation
	if _, err := st.AppendEnvironmentEvent(ctx, "env-lease", protocol.EnvEventLog, json.RawMessage(`{"text":"ping"}`)); err != nil {
		t.Fatalf("AppendEnvironmentEvent: %v", err)
	}
	idleNow, err := st.ListIdleEnvironmentsForHibernation(ctx, time.Now().UTC())
	if err != nil || len(idleNow) != 0 {
		t.Fatalf("expected env NOT idle immediately after event, got err=%v idle=%+v", err, idleNow)
	}

	// Expired exclusive lease is reaped cleanly
	if _, err := st.AcquireEnvironmentLease(ctx, "env-lease", LeaseModeExclusive, LeaseOwnerAutonomous, "run-stale", time.Millisecond, true); err != nil {
		t.Fatalf("AcquireEnvironmentLease stale: %v", err)
	}
	reaped, err := st.ReapExpiredLeases(ctx, time.Now().UTC().Add(time.Second))
	if err != nil || reaped != 1 {
		t.Fatalf("ReapExpiredLeases = (%d, %v), want 1", reaped, err)
	}
}

func TestParseSQLiteTime(t *testing.T) {
	fallback := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	want := time.Date(2026, 12, 11, 2, 8, 59, 489248378, time.UTC)
	wantSec := time.Date(2026, 12, 11, 2, 8, 59, 0, time.UTC)

	cases := []struct {
		name string
		raw  any
		want time.Time
	}{
		{name: "go time UTC", raw: "2026-12-11 02:08:59.489248378 +0000 UTC", want: want},
		{name: "go time positive monotonic", raw: "2026-12-11 02:08:59.489248378 +0000 UTC m=+123.456789", want: want},
		{name: "go time negative monotonic", raw: "  2026-12-11 02:08:59.489248378 +0000 UTC m=-0.042  ", want: want},
		{name: "RFC3339Nano", raw: "2026-12-11T02:08:59.489248378Z", want: want},
		{name: "SQLite naive", raw: "2026-12-11 02:08:59", want: wantSec},
		{name: "bytes", raw: []byte("2026-12-11 02:08:59.489248378 +0000 UTC m=+9.876"), want: want},
		{name: "invalid fallback", raw: "bad", want: fallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseSQLiteTime(tc.raw, fallback); !got.Equal(tc.want) {
				t.Fatalf("ParseSQLiteTime(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFindReadySnapshotPrefersNewestAcrossMixedTimestampFormats(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	if err := st.UpsertNode(ctx, Node{ID: "node-snap", Name: "node-snap", Status: "online", Provider: "incus"}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	projID := "proj-snap"
	if err := st.CreateProject(ctx, Project{ID: projID, Name: "proj-snap", Slug: "proj-snap", RepoURL: "https://example.com/app"}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Simulate legacy older snapshot stored with RFC3339 ('T' separator) vs a newer
	// snapshot stored with Go time.Time.String() (' ' separator + "+0000 UTC").
	// Plain lexicographical ordering would wrongly sort '2026-12-14T00:14:51Z' >
	// '2026-12-14 11:27:20.545477 +0000 UTC' because ASCII 'T' > ' '.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO snapshots (id, project_id, node_id, driver, driver_snapshot_ref, incus_snapshot_name, status, built_at, created_at)
		VALUES
			('snap-old', ?, 'node-snap', 'incus', 'tpl-old/s1', 'tpl-old/s1', 'ready', '2026-12-14T00:14:51Z', '2026-12-14 00:00:48'),
			('snap-new', ?, 'node-snap', 'incus', 'tpl-new/s2', 'tpl-new/s2', 'ready', '2026-12-14 11:27:20.545477 +0000 UTC', '2026-12-14 11:21:57')
	`, projID, projID); err != nil {
		t.Fatalf("insert mixed-timestamp snapshots: %v", err)
	}

	got, err := st.FindReadySnapshot(ctx, projID, "node-snap")
	if err != nil {
		t.Fatalf("FindReadySnapshot: %v", err)
	}
	if got.ID != "snap-new" {
		t.Fatalf("FindReadySnapshot returned %q, want snap-new", got.ID)
	}

	list, err := st.ListReadySnapshotsByProject(ctx, projID)
	if err != nil {
		t.Fatalf("ListReadySnapshotsByProject: %v", err)
	}
	if len(list) != 2 || list[0].ID != "snap-new" || list[1].ID != "snap-old" {
		t.Fatalf("ListReadySnapshotsByProject order = %+v, want [snap-new, snap-old]", list)
	}

	// Verify newly marked-ready snapshots via UpdateSnapshotStatus are stored in
	// canonical RFC3339Nano format and sort ahead of older rows.
	if err := st.CreateSnapshot(ctx, Snapshot{ID: "snap-latest", ProjectID: projID, NodeID: "node-snap", Driver: "incus", Status: "building"}); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := st.UpdateSnapshotStatus(ctx, "snap-latest", "ready", "tpl-latest/s3", "abc", nil, 1024, ""); err != nil {
		t.Fatalf("UpdateSnapshotStatus: %v", err)
	}
	gotLatest, err := st.FindReadySnapshot(ctx, projID, "node-snap")
	if err != nil {
		t.Fatalf("FindReadySnapshot latest: %v", err)
	}
	if gotLatest.ID != "snap-latest" {
		t.Fatalf("FindReadySnapshot latest returned %q, want snap-latest", gotLatest.ID)
	}
	if gotLatest.BuiltAt == nil || gotLatest.BuiltAt.IsZero() {
		t.Fatalf("expected non-zero BuiltAt after UpdateSnapshotStatus, got %+v", gotLatest.BuiltAt)
	}
}
