package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

func TestEnvironmentPromptlessLifecycleAndEphemeralFiles(t *testing.T) {
	env := newTestHub(t, func(c *Config) {
		c.PreviewDomain = "preview.litchi.dev"
		c.PreviewScheme = "https"
	})
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		Provider:     "incus",
		MemoryFreeMB: 16384,
	}, "")

	// Register L2-style prepare and lifecycle hooks to verify IoC wiring.
	var afterResumeCalled atomic.Int32
	env.hub.RegisterEnvPrepareHook(func(ctx context.Context, in *EnvPrepareInput) error {
		in.ExtraEnv["HOOK_INJECTED"] = in.Action + "-ok"
		return nil
	})
	env.hub.RegisterEnvLifecycleHook(EnvLifecycleHook{
		AfterResume: func(ctx context.Context, e *store.Environment) {
			afterResumeCalled.Add(1)
		},
	})

	// Seed a project with 2 repos + blueprint with preview service.
	bp := `version: 2
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
workspace:
  orca_root: primary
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
services:
  - name: web
    workdir: web
    command: pnpm dev
    port: 3000
    preview: true
`
	pResp := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Mono",
		"slug":           "mono",
		"blueprint_yaml": bp,
	}, nil)
	if pResp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status=%d", pResp.StatusCode)
	}
	var proj ProjectResponse
	decodeRespJSON(t, pResp, &proj)

	const secretEphemeralContent = "sk-ephemeral-oauth-token-NEVER-PERSIST-998877"
	createResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":             "Feature Auth",
		"slug":             "feat-auth",
		"project_slug":     "mono",
		"branch_overrides": map[string]string{"*": "feat/auth", "web": "feat/auth-ui"},
		"ssh_public_keys":  []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@mac"},
		"ephemeral_runtime_files": []protocol.RuntimeFile{
			{
				Path:        "claude/credentials.json",
				Content:     secretEphemeralContent,
				Mode:        "0600",
				HomeSymlink: ".claude/.credentials.json",
			},
		},
		"wait_ready": true,
	}, nil)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", createResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, createResp, &created)

	if created.State != protocol.EnvStateRunning {
		t.Fatalf("expected running state, got %q", created.State)
	}
	if created.PublicPreviews {
		t.Fatalf("expected public_previews default false")
	}
	if created.ProjectRoot != "/workspace/api" || created.OrcaRoot != "primary" {
		t.Fatalf("unexpected roots: workspace=%q project=%q orca=%q", created.WorkspaceRoot, created.ProjectRoot, created.OrcaRoot)
	}
	if created.SSHHost != "feat-auth.litchi.internal" {
		t.Fatalf("unexpected ssh_host: %q", created.SSHHost)
	}
	if created.SSHHostPublicKey == "" {
		t.Fatalf("expected ssh_host_public_key populated from node.env.create")
	}

	// Check node.env.create received resolved branches, hook env, and transient ephemeral file.
	fn.mu.Lock()
	if len(fn.creates) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 create RPC, got %d", len(fn.creates))
	}
	cParams := fn.creates[0]
	fn.mu.Unlock()

	if cParams.Env["HOOK_INJECTED"] != "create-ok" {
		t.Fatalf("expected prepare hook env, got %v", cParams.Env)
	}
	if len(cParams.EphemeralRuntimeFiles) != 1 || cParams.EphemeralRuntimeFiles[0].Content != secretEphemeralContent {
		t.Fatalf("expected ephemeral runtime file forwarded to node")
	}
	branchByRepo := map[string]string{}
	for _, r := range cParams.Repos {
		branchByRepo[r.Name] = r.Branch
	}
	if branchByRepo["api"] != "feat/auth" || branchByRepo["web"] != "feat/auth-ui" {
		t.Fatalf("unexpected resolved branches: %+v", branchByRepo)
	}

	// SECURITY: Verify ephemeral_runtime_files secret is NEVER persisted in SQLite!
	var count int
	if err := env.store.DB().QueryRow(`
		SELECT COUNT(1) FROM environments
		WHERE blueprint_yaml LIKE ? OR error_message LIKE ? OR driver_state_json LIKE ? OR repos_json LIKE ?
	`, "%"+secretEphemeralContent+"%", "%"+secretEphemeralContent+"%", "%"+secretEphemeralContent+"%", "%"+secretEphemeralContent+"%").Scan(&count); err != nil {
		t.Fatalf("query db: %v", err)
	}
	if count != 0 {
		t.Fatalf("ephemeral runtime file secret leaked into environments table!")
	}
	if err := env.store.DB().QueryRow(`
		SELECT COUNT(1) FROM environment_events WHERE payload_json LIKE ?
	`, "%"+secretEphemeralContent+"%").Scan(&count); err != nil {
		t.Fatalf("query events: %v", err)
	}
	if count != 0 {
		t.Fatalf("ephemeral runtime file secret leaked into environment_events table!")
	}

	// GET /api/v1/environments/{slug} detail response.
	getResp := env.doJSON(http.MethodGet, "/api/v1/environments/feat-auth", nil, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get env status=%d", getResp.StatusCode)
	}
	var detail EnvironmentDetailResponse
	decodeRespJSON(t, getResp, &detail)
	if detail.Environment.ID != created.ID || len(detail.Services) == 0 || len(detail.Previews) == 0 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if detail.Previews[0].URL != "https://feat-auth-3000.preview.litchi.dev/" {
		t.Fatalf("unexpected wildcard preview url: %q", detail.Previews[0].URL)
	}

	// GET /api/v1/environments/{id}/connection (verify no orca_deep_link!).
	connResp := env.doJSON(http.MethodGet, "/api/v1/environments/"+created.ID+"/connection", nil, nil)
	if connResp.StatusCode != http.StatusOK {
		t.Fatalf("connection status=%d", connResp.StatusCode)
	}
	var rawConn map[string]any
	decodeRespJSON(t, connResp, &rawConn)
	if _, hasLegacy := rawConn["orca_deep_link"]; hasLegacy {
		t.Fatalf("connection response MUST NOT include orca_deep_link")
	}
	if rawConn["orca_init_command"] != "litchi orca init --project mono" {
		t.Fatalf("unexpected orca_init_command: %v", rawConn["orca_init_command"])
	}
	recipeYAML, _ := rawConn["orca_recipe_yaml"].(string)
	for _, mustContain := range []string{"- id: open-litchi", "create: ./.orca/litchi-create.sh", "passEnv:", "LITCHI_*", "timeoutSeconds:"} {
		if !strings.Contains(recipeYAML, mustContain) {
			t.Fatalf("orca_recipe_yaml missing %q:\n%s", mustContain, recipeYAML)
		}
	}
	if !strings.Contains(rawConn["ssh_proxy_command"].(string), created.ID) {
		t.Fatalf("unexpected ssh_proxy_command: %v", rawConn["ssh_proxy_command"])
	}

	// PATCH /api/v1/environments/{id} updates public_previews & persistent.
	patchResp := env.doJSON(http.MethodPatch, "/api/v1/environments/"+created.ID, map[string]any{
		"public_previews":  true,
		"persistent":       true,
		"idle_timeout_sec": 3600,
	}, nil)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("patch env status=%d", patchResp.StatusCode)
	}
	var patched EnvironmentResponse
	decodeRespJSON(t, patchResp, &patched)
	if !patched.PublicPreviews || !patched.Persistent || patched.IdleTimeoutSec != 3600 {
		t.Fatalf("patch did not persist: %+v", patched)
	}

	// POST /api/v1/environments/{id}/stop -> transitions directly to canonical "hibernated".
	stopResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/stop", map[string]any{"force": true}, nil)
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("stop env status=%d", stopResp.StatusCode)
	}
	var stopped EnvironmentResponse
	decodeRespJSON(t, stopResp, &stopped)
	if stopped.State != protocol.EnvStateHibernated {
		t.Fatalf("expected canonical state=hibernated after stop, got %q", stopped.State)
	}

	// POST /api/v1/environments/{id}/resume -> invokes prepare hook + AfterResume hook -> running.
	resResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{
		"ephemeral_runtime_files": []protocol.RuntimeFile{
			{Path: "codex/auth.json", Content: "fresh-ephemeral-token"},
		},
	}, nil)
	if resResp.StatusCode != http.StatusOK {
		t.Fatalf("resume env status=%d", resResp.StatusCode)
	}
	var resumed EnvironmentResponse
	decodeRespJSON(t, resResp, &resumed)
	if resumed.State != protocol.EnvStateRunning {
		t.Fatalf("expected running after resume, got %q", resumed.State)
	}
	if afterResumeCalled.Load() != 1 {
		t.Fatalf("expected AfterResume hook called once, got %d", afterResumeCalled.Load())
	}
	fn.mu.Lock()
	if len(fn.resumes) != 1 || fn.resumes[0].RuntimeEnv["HOOK_INJECTED"] != "resume-ok" || len(fn.resumes[0].EphemeralRuntimeFiles) != 1 {
		fn.mu.Unlock()
		t.Fatalf("unexpected resume RPC params: %+v", fn.resumes)
	}
	fn.mu.Unlock()
}

func TestEnvironmentExternalIDIdempotencyAndAutoResume(t *testing.T) {
	env := newTestHub(t, nil)
	env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	r1 := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":        "Orca WT",
		"external_id": "orca:proj:wt-123",
		"wait_ready":  true,
	}, nil)
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("first create status=%d", r1.StatusCode)
	}
	var e1 EnvironmentResponse
	decodeRespJSON(t, r1, &e1)

	// Duplicate external_id returns 200 OK reusing existing env.
	r2 := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":        "Orca WT",
		"external_id": "orca:proj:wt-123",
		"wait_ready":  true,
	}, nil)
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("idempotent create expected 200, got %d", r2.StatusCode)
	}
	var e2 EnvironmentResponse
	decodeRespJSON(t, r2, &e2)
	if e2.ID != e1.ID {
		t.Fatalf("expected reused env ID %s, got %s", e1.ID, e2.ID)
	}

	// Lookup via ?by=external_id.
	extResp := env.doJSON(http.MethodGet, "/api/v1/environments/orca:proj:wt-123?by=external_id", nil, nil)
	if extResp.StatusCode != http.StatusOK {
		t.Fatalf("lookup by external_id status=%d", extResp.StatusCode)
	}
	var extDetail EnvironmentDetailResponse
	decodeRespJSON(t, extResp, &extDetail)
	if extDetail.Environment.ID != e1.ID {
		t.Fatalf("unexpected external_id lookup result: %+v", extDetail.Environment)
	}

	// Hibernate then re-create with auto_resume=true -> resumes and returns 200 OK in running state.
	hibResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+e1.ID+"/hibernate", nil, nil)
	if hibResp.StatusCode != http.StatusOK {
		t.Fatalf("hibernate status=%d", hibResp.StatusCode)
	}
	hibResp.Body.Close()

	r3 := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"external_id": "orca:proj:wt-123",
		"auto_resume": true,
	}, nil)
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("auto_resume create expected 200, got %d", r3.StatusCode)
	}
	var e3 EnvironmentResponse
	decodeRespJSON(t, r3, &e3)
	if e3.ID != e1.ID || e3.State != protocol.EnvStateRunning {
		t.Fatalf("expected auto-resumed running env %s, got id=%s state=%s", e1.ID, e3.ID, e3.State)
	}
}

func TestEnvironmentLeaseGuardsAndIdleHibernationVetoes(t *testing.T) {
	env := newTestHub(t, nil)
	env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":             "Leased Env",
		"idle_timeout_sec": 60,
		"wait_ready":       true,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	// Acquire an exclusive lease (TTL 120s).
	lResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/lease", map[string]any{
		"mode":       "exclusive",
		"owner_type": "autonomous",
		"owner_id":   "run_abc",
		"ttl_sec":    120,
	}, nil)
	if lResp.StatusCode != http.StatusOK {
		t.Fatalf("acquire lease status=%d", lResp.StatusCode)
	}
	lResp.Body.Close()

	// Hibernate and DELETE must return 409 code="environment_leased" without ?force=true.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/environments/" + created.ID + "/hibernate"},
		{http.MethodPost, "/api/v1/environments/" + created.ID + "/stop"},
		{http.MethodDelete, "/api/v1/environments/" + created.ID},
	} {
		r := env.doJSON(tc.method, tc.path, nil, nil)
		if r.StatusCode != http.StatusConflict {
			t.Fatalf("%s %s expected 409 while leased, got %d", tc.method, tc.path, r.StatusCode)
		}
		var errBody APIErrorBody
		decodeRespJSON(t, r, &errBody)
		if errBody.Code != "environment_leased" || errBody.Lease == nil || errBody.Lease.OwnerID != "run_abc" {
			t.Fatalf("%s %s unexpected 409 body: %+v", tc.method, tc.path, errBody)
		}
	}

	// Register L2 idle veto.
	var vetoActive atomic.Bool
	vetoActive.Store(true)
	env.hub.RegisterIdleVeto(func(ctx context.Context, e store.Environment) (bool, string) {
		if vetoActive.Load() {
			return true, "active_takeover"
		}
		return false, ""
	})

	// Simulate active SSH stream + expired lease: sweeper must NOT hibernate because of active stream & veto.
	env.hub.incActiveStream(created.ID)
	future := time.Now().UTC().Add(10 * time.Minute)
	env.hub.SweepIdleEnvironmentsOnce(future)

	cur, _ := env.store.GetEnvironment(context.Background(), created.ID)
	if cur.State != protocol.EnvStateRunning {
		t.Fatalf("expected running while active stream + veto held, got %q", cur.State)
	}
	// Lease should have been reaped since future > lease_expires_at.
	if cur.Lease.Mode != store.LeaseModeNone {
		t.Fatalf("expected expired lease reaped, got mode=%q", cur.Lease.Mode)
	}

	// Close stream, keep L2 veto active -> still NOT hibernated!
	env.hub.decActiveStream(created.ID)
	env.hub.clearEnvironmentActivity(created.ID)
	env.hub.SweepIdleEnvironmentsOnce(future)
	cur, _ = env.store.GetEnvironment(context.Background(), created.ID)
	if cur.State != protocol.EnvStateRunning {
		t.Fatalf("expected running while L2 IdleVeto active, got %q", cur.State)
	}

	// Clear L2 veto -> sweeper hibernates the idle environment!
	vetoActive.Store(false)
	env.hub.SweepIdleEnvironmentsOnce(future)
	cur, _ = env.store.GetEnvironment(context.Background(), created.ID)
	if cur.State != protocol.EnvStateHibernated {
		t.Fatalf("expected hibernated after stream closed and veto cleared, got %q", cur.State)
	}
}

func TestEnvironmentEventsWSAndTerminalPTYAndSSHKeys(t *testing.T) {
	env := newTestHub(t, nil)
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	resizeCh := make(chan protocol.PTYResizeParams, 1)
	fn.rpc.Handle(protocol.RPCNodeEnvPTYResize, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.PTYResizeParams
		_ = json.Unmarshal(params, &p)
		resizeCh <- p
		return map[string]bool{"ok": true}, nil
	})
	fn.mu.Lock()
	fn.onPTY = func(hdr protocol.StreamHeader, conn net.Conn) {
		defer conn.Close()
		_, _ = conn.Write([]byte("litchi$ "))
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		if err == nil && n > 0 {
			_, _ = conn.Write(buf[:n])
		}
	}
	fn.mu.Unlock()

	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "WS Env",
		"slug":       "ws-env",
		"wait_ready": true,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	// POST /api/v1/environments/{id}/ssh-keys
	keyResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/ssh-keys", map[string]any{
		"ssh_public_keys": []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExtraKey dev@laptop"},
	}, nil)
	if keyResp.StatusCode != http.StatusOK {
		t.Fatalf("ssh-keys status=%d", keyResp.StatusCode)
	}
	keyResp.Body.Close()

	// POST /api/v1/environments/{id}/services/{name}/restart
	rstResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/services/web/restart", nil, nil)
	if rstResp.StatusCode != http.StatusOK {
		t.Fatalf("service restart status=%d", rstResp.StatusCode)
	}
	rstResp.Body.Close()

	// Connect to /ws/v1/environments/{id}/events and receive initial snapshot + live log RPC.
	wsBase := "ws" + strings.TrimPrefix(env.server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	evWS, _, err := websocket.Dial(ctx, wsBase+"/ws/v1/environments/"+created.ID+"/events", nil)
	if err != nil {
		t.Fatalf("dial events ws: %v", err)
	}
	defer evWS.Close(websocket.StatusNormalClosure, "")

	_, firstMsg, err := evWS.Read(ctx)
	if err != nil {
		t.Fatalf("read initial ws msg: %v", err)
	}
	var envSnap EnvStreamEnvelope
	if err := json.Unmarshal(firstMsg, &envSnap); err != nil || envSnap.Kind != "environment" || envSnap.Environment == nil {
		t.Fatalf("expected initial environment envelope, got %s", string(firstMsg))
	}

	// Push server.env.log from node and verify it arrives on WS.
	if err := fn.rpc.Call(ctx, protocol.RPCServerEnvLog, protocol.EnvLogNotification{
		EnvID:   created.ID,
		Type:    protocol.EnvEventLog,
		Payload: json.RawMessage(`{"message":"boot complete"}`),
	}, nil); err != nil {
		t.Fatalf("call server.env.log: %v", err)
	}

	foundLog := false
	for i := 0; i < 6; i++ {
		_, data, rErr := evWS.Read(ctx)
		if rErr != nil {
			t.Fatalf("read ws log: %v", rErr)
		}
		var msg EnvStreamEnvelope
		if json.Unmarshal(data, &msg) == nil && msg.Kind == "log" && msg.Event != nil && strings.Contains(string(msg.Event.Payload), "boot complete") {
			foundLog = true
			break
		}
	}
	if !foundLog {
		t.Fatalf("did not receive live log envelope over /ws/v1/environments/{id}/events")
	}

	// Connect to /ws/v1/environments/{id}/terminal, test I/O + resize RPC.
	ptyWS, _, err := websocket.Dial(ctx, wsBase+"/ws/v1/environments/"+created.ID+"/terminal?cols=100&rows=30", nil)
	if err != nil {
		t.Fatalf("dial terminal ws: %v", err)
	}
	defer ptyWS.Close(websocket.StatusNormalClosure, "")

	_, promptBytes, err := ptyWS.Read(ctx)
	if err != nil || string(promptBytes) != "litchi$ " {
		t.Fatalf("unexpected prompt: err=%v data=%q", err, string(promptBytes))
	}

	if err := ptyWS.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":140,"rows":42}`)); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	select {
	case rz := <-resizeCh:
		if rz.EnvID != created.ID || rz.Cols != 140 || rz.Rows != 42 {
			t.Fatalf("unexpected resize params: %+v", rz)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for node.env.pty_resize")
	}

	if err := ptyWS.Write(ctx, websocket.MessageBinary, []byte("ls\n")); err != nil {
		t.Fatalf("write pty input: %v", err)
	}
	_, echoOut, err := ptyWS.Read(ctx)
	if err != nil || string(echoOut) != "ls\n" {
		t.Fatalf("unexpected pty echo: err=%v data=%q", err, string(echoOut))
	}
}

func TestEnvironmentOrcaWorkspaceRootAndEphemeralLimitsAndResumeRedaction(t *testing.T) {
	env := newTestHub(t, nil)
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	const (
		gitSecret   = "ghp_resume_git_secret_11223344"
		envSecret   = "sk_resume_runtime_env_55667788"
		hookSecret  = "hook_runtime_file_secret_990011"
		ephemSecret = "ephem_resume_file_secret_aabbcc"
	)

	// Seed GITHUB_TOKEN in Vault.
	ct, nonce, _ := env.hub.Vault().Encrypt([]byte(gitSecret))
	_, _ = env.store.UpsertSecret(context.Background(), store.Secret{
		ID: "sec-git", Scope: "global", Key: "GITHUB_TOKEN", Ciphertext: ct, Nonce: nonce,
	})
	env.hub.RegisterEnvPrepareHook(func(ctx context.Context, in *EnvPrepareInput) error {
		in.RuntimeFiles = append(in.RuntimeFiles, protocol.RuntimeFile{
			Path:    "hook/token",
			Content: hookSecret,
		})
		return nil
	})

	// 1. workspace.orca_root: workspace sets orca_root="workspace" AND project_root="/workspace".
	bpWorkspace := `version: 2
workspace:
  orca_root: workspace
repos:
  - name: api
    url: https://github.com/acme/api.git
    path: api
    primary: true
  - name: web
    url: https://github.com/acme/web.git
    path: web
`
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":           "Umbrella WS",
		"slug":           "umbrella-ws",
		"blueprint_yaml": bpWorkspace,
		"wait_ready":     true,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)
	if created.OrcaRoot != "workspace" || created.ProjectRoot != "/workspace" || created.WorkspaceRoot != "/workspace" {
		t.Fatalf("expected orca_root=workspace & project_root=/workspace, got orca=%q project=%q workspace=%q", created.OrcaRoot, created.ProjectRoot, created.WorkspaceRoot)
	}

	// 2. Enforce max 16 ephemeral_runtime_files and max 64 KiB content at Hub edge (400).
	tooMany := make([]protocol.RuntimeFile, 17)
	for i := range tooMany {
		tooMany[i] = protocol.RuntimeFile{Path: "f" + string(rune('a'+i)), Content: "x"}
	}
	rMany := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":                    "Too Many",
		"ephemeral_runtime_files": tooMany,
	}, nil)
	if rMany.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >16 ephemeral_runtime_files, got %d", rMany.StatusCode)
	}
	rMany.Body.Close()

	rBig := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name": "Too Big",
		"ephemeral_runtime_files": []protocol.RuntimeFile{
			{Path: "big.json", Content: strings.Repeat("A", 64*1024+1)},
		},
	}, nil)
	if rBig.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >64KiB ephemeral file, got %d", rBig.StatusCode)
	}
	rBig.Body.Close()

	// 3. Hibernate, then make node.env.resume echo back all secrets -> Hub MUST redact them!
	env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, nil).Body.Close()

	fn.rpc.Handle(protocol.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		return nil, &protocol.RPCError{
			Code:    -32000,
			Message: "resume boom git=" + gitSecret + " env=" + envSecret + " hook=" + hookSecret + " ephem=" + ephemSecret,
		}
	})

	rRes := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{
		"env": map[string]string{"MY_SECRET": envSecret},
		"ephemeral_runtime_files": []protocol.RuntimeFile{
			{Path: "claude/creds.json", Content: ephemSecret},
		},
	}, nil)
	if rRes.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on resume failure, got %d", rRes.StatusCode)
	}
	var errBody APIErrorBody
	decodeRespJSON(t, rRes, &errBody)
	for _, secret := range []string{gitSecret, envSecret, hookSecret, ephemSecret} {
		if strings.Contains(errBody.Error, secret) {
			t.Fatalf("secret %q leaked unredacted in resume error: %q", secret, errBody.Error)
		}
	}
	if !strings.Contains(errBody.Error, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in resume error, got %q", errBody.Error)
	}
}
