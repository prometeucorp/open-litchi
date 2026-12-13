package hub

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

func TestServerInfoCapabilitiesAndDisabledL2Stubs(t *testing.T) {
	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "op-secret"
		c.PreviewDomain = "preview.litchi.dev"
		c.PreviewScheme = "https"
		c.AutonomousEnabled = false
	})
	env.connectFakeNode("node-incus", "homelab", []string{"homelab"}, protocol.NodeCapabilities{
		Driver:       "incus",
		Provider:     "incus",
		ProviderKind: "self_hosted",
		MemoryFreeMB: 8192,
	}, "")

	auth := map[string]string{"Authorization": "Bearer op-secret"}

	hResp := env.doJSON(http.MethodGet, "/api/v1/health", nil, nil)
	if hResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/health, got %d", hResp.StatusCode)
	}
	var health map[string]any
	decodeRespJSON(t, hResp, &health)
	if health["ok"] != true || health["status"] != "ok" {
		t.Fatalf("unexpected /api/v1/health payload: %+v", health)
	}

	resp := env.doJSON(http.MethodGet, "/api/v1/server/info", nil, auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/server/info, got %d", resp.StatusCode)
	}
	var info ServerInfo
	decodeRespJSON(t, resp, &info)

	if info.AutonomousEnabled {
		t.Fatalf("expected autonomous_enabled=false")
	}
	if info.Capabilities == nil {
		t.Fatalf("expected capabilities block")
	}
	if info.Capabilities.AutonomousEnabled {
		t.Fatalf("expected capabilities.autonomous_enabled=false")
	}
	if !info.Capabilities.SSHTunnelEnabled {
		t.Fatalf("expected ssh_tunnel_enabled=true")
	}
	if info.Capabilities.PreviewWildcardDomain != "preview.litchi.dev" || info.Capabilities.PreviewScheme != "https" {
		t.Fatalf("unexpected preview caps: %+v", info.Capabilities)
	}

	// Verify disabled L2 stubs return 501 with code="autonomous_disabled".
	for _, path := range []string{
		"/api/v1/runs",
		"/api/v1/runs/run_123",
		"/api/v1/automations",
		"/api/v1/notifications",
		"/ws/v1/runs/run_123/events",
	} {
		r := env.doJSON(http.MethodGet, path, nil, auth)
		if r.StatusCode != http.StatusNotImplemented {
			t.Fatalf("GET %s expected 501, got %d", path, r.StatusCode)
		}
		var errBody APIErrorBody
		decodeRespJSON(t, r, &errBody)
		if errBody.Code != "autonomous_disabled" {
			t.Fatalf("GET %s expected code=autonomous_disabled, got %q", path, errBody.Code)
		}
	}
}

func TestIoCExtensionHooksForLayer2(t *testing.T) {
	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "op-secret"
		c.AutonomousEnabled = true
	})

	// Register L2 capability, route, custom RPC handler, and custom stream handler.
	env.hub.SetAutonomousCapabilities(true, true)
	env.hub.RegisterCapability("custom_plugin", "v2")
	env.hub.RegisterProtectedRoute("GET /api/v1/runs", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"plugin": "autonomous"})
	}))

	rpcCalled := make(chan string, 1)
	env.hub.NodeHub().RegisterRPCHandler("server.run.event", func(ctx context.Context, params json.RawMessage) (any, error) {
		rpcCalled <- string(params)
		return map[string]bool{"ok": true}, nil
	})

	streamGot := make(chan string, 1)
	env.hub.NodeHub().RegisterStreamHandler(protocol.StreamKind("llm_proxy"), func(ctx context.Context, nodeID string, hdr protocol.StreamHeader, conn net.Conn) {
		defer conn.Close()
		b, _ := io.ReadAll(conn)
		streamGot <- nodeID + ":" + hdr.EnvID + ":" + string(b)
	})

	fn := env.connectFakeNode("node-auto", "auto-box", nil, protocol.NodeCapabilities{
		Driver:              "incus",
		AutonomousSupported: true,
		MemoryFreeMB:        8192,
	}, "")

	auth := map[string]string{"Authorization": "Bearer op-secret"}

	// Verify /api/v1/server/info reflects L2 capabilities.
	resp := env.doJSON(http.MethodGet, "/api/v1/server/info", nil, auth)
	var info ServerInfo
	decodeRespJSON(t, resp, &info)
	if !info.AutonomousEnabled || !info.Capabilities.AutonomousEnabled || !info.Capabilities.LLMProxyEnabled {
		t.Fatalf("expected autonomous & llm_proxy enabled, got %+v", info.Capabilities)
	}
	if info.Capabilities.Extensions["custom_plugin"] != "v2" {
		t.Fatalf("expected custom_plugin=v2, got %+v", info.Capabilities.Extensions)
	}

	// Verify L2 route works and requires auth.
	unauth := env.doJSON(http.MethodGet, "/api/v1/runs", nil, nil)
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on L2 protected route, got %d", unauth.StatusCode)
	}
	unauth.Body.Close()
	okResp := env.doJSON(http.MethodGet, "/api/v1/runs", nil, auth)
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on L2 route, got %d", okResp.StatusCode)
	}
	okResp.Body.Close()

	// Verify custom Node->Server RPC handler works.
	var rpcOut map[string]bool
	if err := fn.rpc.Call(context.Background(), "server.run.event", map[string]string{"run_id": "r1"}, &rpcOut); err != nil {
		t.Fatalf("call server.run.event: %v", err)
	}
	select {
	case got := <-rpcCalled:
		if got == "" {
			t.Fatalf("empty rpc params")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for server.run.event")
	}

	// Verify custom node-initiated stream handler works.
	st, err := fn.ymx.OpenStream()
	if err != nil {
		t.Fatalf("open custom stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(st, protocol.StreamHeader{
		Kind:  protocol.StreamKind("llm_proxy"),
		EnvID: "env_42",
	}); err != nil {
		t.Fatalf("write stream header: %v", err)
	}
	_, _ = st.Write([]byte("hello-llm"))
	_ = st.Close()

	select {
	case got := <-streamGot:
		if got != "node-auto:env_42:hello-llm" {
			t.Fatalf("unexpected custom stream payload: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for custom stream")
	}
}

func TestProjectsMultiRepoAndSnapshotStaleness(t *testing.T) {
	env := newTestHub(t, nil)
	fn := env.connectFakeNode("node-snap", "snap-host", nil, protocol.NodeCapabilities{
		Driver:            "incus",
		Provider:          "incus",
		SupportsSnapshots: true,
		MemoryFreeMB:      16384,
	}, "")

	// Seed a runtime secret and a Git token in Vault.
	ct1, n1, _ := env.hub.Vault().Encrypt([]byte("super-runtime-secret"))
	_, _ = env.store.UpsertSecret(context.Background(), store.Secret{
		ID: "sec-1", Scope: "global", Key: "DATABASE_URL", Ciphertext: ct1, Nonce: n1,
	})
	ct2, n2, _ := env.hub.Vault().Encrypt([]byte("ghp_transient_git_token"))
	_, _ = env.store.UpsertSecret(context.Background(), store.Secret{
		ID: "sec-2", Scope: "global", Key: "GITHUB_TOKEN", Ciphertext: ct2, Nonce: n2,
	})

	// Create multi-repo project with v2 blueprint.
	bpV1 := `version: 2
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
repos:
  - name: api
    url: https://github.com/acme/api.git
    branch: main
    path: api
    primary: true
  - name: web
    url: https://github.com/acme/web.git
    branch: main
    path: web
build:
  commands:
    - cmd: make deps
      workdir: api
`
	resp := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Acme Stack",
		"blueprint_yaml": bpV1,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status=%d", resp.StatusCode)
	}
	var proj ProjectResponse
	decodeRespJSON(t, resp, &proj)
	if proj.Slug != "acme-stack" || len(proj.Repos) != 2 || proj.BlueprintHash == "" {
		t.Fatalf("unexpected project: %+v", proj)
	}
	origHash := proj.BlueprintHash

	// Build Golden Snapshot and wait until ready.
	buildResp := env.doJSON(http.MethodPost, "/api/v1/projects/"+proj.ID+"/snapshots/build", map[string]any{}, nil)
	if buildResp.StatusCode != http.StatusCreated {
		t.Fatalf("build snapshot status=%d", buildResp.StatusCode)
	}
	var snap SnapshotResponse
	decodeRespJSON(t, buildResp, &snap)

	waitUntil(t, 3*time.Second, func() bool {
		cur, err := env.store.GetSnapshot(context.Background(), snap.ID)
		return err == nil && cur.Status == "ready"
	}, "snapshot ready")

	// Verify SnapshotBuildParams carried multi-repo Repos + transient GitToken, and zero Vault runtime secrets.
	fn.mu.Lock()
	if len(fn.snaps) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 snapshot RPC, got %d", len(fn.snaps))
	}
	sent := fn.snaps[0]
	fn.mu.Unlock()
	if len(sent.Repos) != 2 || sent.GitToken != "ghp_transient_git_token" {
		t.Fatalf("unexpected snapshot build params: repos=%d gitToken=%q", len(sent.Repos), sent.GitToken)
	}

	// Verify snapshot is NOT stale yet.
	listResp := env.doJSON(http.MethodGet, "/api/v1/projects/"+proj.ID+"/snapshots", nil, nil)
	var snaps []SnapshotResponse
	decodeRespJSON(t, listResp, &snaps)
	if len(snaps) != 1 || snaps[0].Stale || snaps[0].BlueprintHash != origHash {
		t.Fatalf("expected fresh snapshot, got %+v", snaps)
	}

	// Update project blueprint build commands -> blueprint_hash changes -> snapshot becomes stale.
	bpV2 := bpV1 + "    - cmd: pnpm install\n      workdir: web\n"
	patchResp := env.doJSON(http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"blueprint_yaml": bpV2,
	}, nil)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("patch project status=%d", patchResp.StatusCode)
	}
	var updatedProj ProjectResponse
	decodeRespJSON(t, patchResp, &updatedProj)
	if updatedProj.BlueprintHash == origHash {
		t.Fatalf("expected blueprint_hash to change after build command update")
	}
	if updatedProj.LatestSnapshotStatus != "stale" {
		t.Fatalf("expected latest_snapshot_status=stale, got %q", updatedProj.LatestSnapshotStatus)
	}

	listResp2 := env.doJSON(http.MethodGet, "/api/v1/projects/"+proj.ID+"/snapshots", nil, nil)
	var snaps2 []SnapshotResponse
	decodeRespJSON(t, listResp2, &snaps2)
	if !snaps2[0].Stale {
		t.Fatalf("expected snapshot to be marked stale=true")
	}

	// Create an active environment under this project -> DELETE project must return 409 unless ?force=true.
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"project_id": proj.ID,
		"wait_ready": true,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	cResp.Body.Close()

	delBlocked := env.doJSON(http.MethodDelete, "/api/v1/projects/"+proj.ID, nil, nil)
	if delBlocked.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting project with active env, got %d", delBlocked.StatusCode)
	}
	delBlocked.Body.Close()

	delForce := env.doJSON(http.MethodDelete, "/api/v1/projects/"+proj.ID+"?force=true", nil, nil)
	if delForce.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 force-deleting project, got %d", delForce.StatusCode)
	}
	delForce.Body.Close()
}

func TestSchedulerElasticOverflowAndSnapshotAffinity(t *testing.T) {
	env := newTestHub(t, nil)

	// Connect 2 self-hosted nodes and 1 elastic cloud node.
	env.connectFakeNode("local-small", "local-small", []string{"homelab"}, protocol.NodeCapabilities{
		Driver:              "incus",
		Provider:            "incus",
		ProviderKind:        "self_hosted",
		SupportsSnapshots:   true,
		AutonomousSupported: false,
		MemoryFreeMB:        2048,
	}, "")
	env.connectFakeNode("local-big", "local-big", []string{"homelab"}, protocol.NodeCapabilities{
		Driver:              "incus",
		Provider:            "incus",
		ProviderKind:        "self_hosted",
		SupportsSnapshots:   true,
		AutonomousSupported: true,
		MemoryFreeMB:        16384,
	}, "")
	env.connectFakeNode("cloud-fly", "fly-iad", []string{"cloud"}, protocol.NodeCapabilities{
		Driver:              "fly",
		Provider:            "fly",
		ProviderKind:        "cloud",
		Region:              "iad",
		Regions:             []string{"iad", "gru"},
		ElasticCapacity:     true,
		AutonomousSupported: true,
		MemoryFreeMB:        0,
	}, "")

	// 1. Default scheduling prefers self-hosted over elastic cloud when memory fits.
	dec, err := env.hub.SelectNode(context.Background(), ScheduleRequest{MemoryMB: 4096})
	if err != nil {
		t.Fatalf("select node: %v", err)
	}
	if dec.NodeID != "local-big" {
		t.Fatalf("expected local-big (self-hosted with capacity), got %+v", dec)
	}

	// 2. When no self-hosted node has enough free RAM, overflow to elastic cloud node.
	decOverflow, err := env.hub.SelectNode(context.Background(), ScheduleRequest{MemoryMB: 32768})
	if err != nil {
		t.Fatalf("select overflow node: %v", err)
	}
	if decOverflow.NodeID != "cloud-fly" || decOverflow.Provider != "fly" {
		t.Fatalf("expected overflow to cloud-fly, got %+v", decOverflow)
	}

	// 3. Explicit provider & region picks cloud-fly with requested region.
	decFly, err := env.hub.SelectNode(context.Background(), ScheduleRequest{Provider: "fly", Region: "gru"})
	if err != nil {
		t.Fatalf("select fly node: %v", err)
	}
	if decFly.NodeID != "cloud-fly" || decFly.Region != "gru" {
		t.Fatalf("expected cloud-fly gru, got %+v", decFly)
	}

	// 4. Fresh blueprint_hash snapshot affinity beats higher-RAM node with stale snapshot.
	_ = env.store.CreateProject(context.Background(), store.Project{
		ID: "p-aff", Name: "Aff", Slug: "aff", RepoURL: "https://github.com/a/b.git", BlueprintHash: "hash-new",
	})
	_ = env.store.CreateSnapshot(context.Background(), store.Snapshot{
		ID: "s-stale", ProjectID: "p-aff", NodeID: "local-big", Driver: "incus",
		DriverSnapshotRef: "snap-stale", BlueprintHash: "hash-old", Status: "ready",
	})
	_ = env.store.CreateSnapshot(context.Background(), store.Snapshot{
		ID: "s-fresh", ProjectID: "p-aff", NodeID: "local-small", Driver: "incus",
		DriverSnapshotRef: "snap-fresh", BlueprintHash: "hash-new", Status: "ready",
	})

	decSnap, err := env.hub.SelectNode(context.Background(), ScheduleRequest{
		ProjectID:     "p-aff",
		BlueprintHash: "hash-new",
		MemoryMB:      1024,
	})
	if err != nil {
		t.Fatalf("select snapshot affinity node: %v", err)
	}
	if decSnap.NodeID != "local-small" || decSnap.SnapshotID != "s-fresh" || decSnap.SnapshotStale {
		t.Fatalf("expected fresh snapshot on local-small, got %+v", decSnap)
	}

	// 5. RequireAutonomous filters out local-small (AutonomousSupported=false).
	decAuto, err := env.hub.SelectNode(context.Background(), ScheduleRequest{
		ProjectID:         "p-aff",
		BlueprintHash:     "hash-new",
		MemoryMB:          1024,
		RequireAutonomous: true,
	})
	if err != nil {
		t.Fatalf("select autonomous node: %v", err)
	}
	if decAuto.NodeID != "local-big" {
		t.Fatalf("expected local-big for RequireAutonomous, got %+v", decAuto)
	}
}
