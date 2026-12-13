package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// allowedOrcaSSHTargetKeys mirrors stablyai/orca Zod .strict() EphemeralVmRecipeSshTargetSchema.
var allowedOrcaSSHTargetKeys = map[string]bool{
	"label":                   true,
	"host":                    true,
	"port":                    true,
	"username":                true,
	"identityFile":            true,
	"identityAgent":           true,
	"identitiesOnly":          true,
	"proxyCommand":            true,
	"jumpHost":                true,
	"configHost":              true,
	"relayGracePeriodSeconds": true,
	"portForwards":            true,
}

func assertStrictOrcaJSON(t *testing.T, stdout []byte, wantSchemaVersion int) OrcaRecipeResult {
	t.Helper()
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		t.Fatalf("expected single JSON object on stdout, got empty stdout")
	}

	// Ensure stdout contains strictly ONE JSON object with zero trailing noise.
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var rawMap map[string]json.RawMessage
	if err := dec.Decode(&rawMap); err != nil {
		t.Fatalf("stdout is not valid JSON (%v):\n%s", err, string(stdout))
	}
	if dec.More() {
		t.Fatalf("stdout contains extra trailing tokens after first JSON object:\n%s", string(stdout))
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		t.Fatalf("stdout contained second JSON value:\n%s", string(stdout))
	}

	// Verify strict keys on connection.target.
	var connRaw struct {
		Type        string                     `json:"type"`
		ProjectRoot string                     `json:"projectRoot"`
		Target      map[string]json.RawMessage `json:"target"`
	}
	if err := json.Unmarshal(rawMap["connection"], &connRaw); err != nil {
		t.Fatalf("unmarshal connection: %v", err)
	}
	for k := range connRaw.Target {
		if !allowedOrcaSSHTargetKeys[k] {
			t.Fatalf("FORBIDDEN unknown key %q in strict Orca connection.target (Zod .strict() violation!)", k)
		}
	}
	if _, hasProxy := connRaw.Target["proxyCommand"]; hasProxy {
		if _, hasJump := connRaw.Target["jumpHost"]; hasJump {
			t.Fatalf("connection.target must NEVER set both jumpHost and proxyCommand")
		}
	}

	if wantSchemaVersion == 1 {
		if _, hasCheckout := rawMap["checkoutMode"]; hasCheckout {
			t.Fatalf("schemaVersion=1 must NOT include checkoutMode:\n%s", string(stdout))
		}
	}

	var res OrcaRecipeResult
	if err := json.Unmarshal(trimmed, &res); err != nil {
		t.Fatalf("unmarshal OrcaRecipeResult: %v", err)
	}
	if res.SchemaVersion != wantSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", res.SchemaVersion, wantSchemaVersion)
	}
	if wantSchemaVersion == 2 && res.CheckoutMode != "provisioned-root" {
		t.Fatalf("checkoutMode = %q, want provisioned-root", res.CheckoutMode)
	}
	if res.Connection.Target.RelayGracePeriodSeconds < 60 || res.Connection.Target.RelayGracePeriodSeconds > 604800 {
		t.Fatalf("relayGracePeriodSeconds = %d out of [60,604800]", res.Connection.Target.RelayGracePeriodSeconds)
	}
	return res
}

func TestEnvCreateOrcaV2StrictSchema202EventsAndKnownHosts(t *testing.T) {
	t.Parallel()
	hostPubKey := mustGenerateTestHostPubKey(t)

	var (
		mu         sync.Mutex
		gotCreate  CreateEnvironmentRequest
		wsStreamed bool
	)

	envID := "0194f1a2-0000-7000-8000-000000000001"
	slug := "env-0194f1a2"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments":
			var req CreateEnvironmentRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotCreate = req
			mu.Unlock()

			// Return 202 Accepted so CLI exercises /ws/v1/environments/{id}/events streaming.
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(Environment{
				ID:         envID,
				Slug:       slug,
				ProjectID:  "proj-1",
				ExternalID: req.ExternalID,
				State:      "creating",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/ws/v1/environments/"+envID+"/events":
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close(websocket.StatusNormalClosure, "")
			mu.Lock()
			wsStreamed = true
			mu.Unlock()

			events := []EnvEventEnvelope{
				{Kind: "log", Message: "Cloning repositories..."},
				{Kind: "service", Service: &ServiceStatus{Name: "web", Port: 3000, Status: "healthy", Ready: true}},
				{
					Kind: "environment",
					Environment: &Environment{
						ID:               envID,
						Slug:             slug,
						ProjectID:        "proj-1",
						State:            "running",
						SSHUser:          "litchi",
						SSHPort:          22,
						SSHHostPublicKey: hostPubKey,
						Repos: []EnvironmentRepo{
							{Name: "web", URL: "https://github.com/acme/web.git", Path: "web", Primary: true},
							{Name: "api", URL: "https://github.com/acme/api.git", Path: "api"},
						},
					},
				},
			}
			for _, ev := range events {
				raw, _ := json.Marshal(ev)
				_ = ws.Write(r.Context(), websocket.MessageText, raw)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/"+envID:
			_ = json.NewEncoder(w).Encode(EnvironmentDetail{
				Environment: Environment{
					ID:               envID,
					Slug:             slug,
					ProjectID:        "proj-1",
					State:            "running",
					SSHUser:          "litchi",
					SSHPort:          22,
					SSHHostPublicKey: hostPubKey,
					Repos: []EnvironmentRepo{
						{Name: "web", URL: "https://github.com/acme/web.git", Path: "web", Primary: true},
						{Name: "api", URL: "https://github.com/acme/api.git", Path: "api"},
					},
				},
				Previews: []Preview{
					{ID: "prev-1", Name: "web", VMPort: 3000, URL: "https://env-0194f1a2-3000.preview.example.com/"},
					{ID: "prev-reserved", Name: "cdp", VMPort: 9222, URL: "http://blocked"},
				},
				Services: []ServiceStatus{
					{Name: "api", Port: 8080, State: "running"},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/"+envID+"/connection":
			_ = json.NewEncoder(w).Encode(EnvironmentConnectionInfo{
				EnvironmentID:    envID,
				SSHAvailable:     true,
				SSHUser:          "litchi",
				SSHPort:          22,
				SSHHost:          slug + ".litchi.internal",
				SSHHostPublicKey: hostPubKey,
				WorkspaceRoot:    "/workspace",
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	// Seed a local Claude auth file for --sync-local-auth.
	claudeDir := filepath.Join(homeDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"token":"local-oauth"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	envVars := map[string]string{
		EnvServerURL:          srv.URL,
		EnvAuthToken:          "test-tok",
		"ORCA_VM_INSTANCE_ID": "orca-inst-1234",
		"ORCA_WORKSPACE_NAME": "feat-api",
		"ORCA_REPO_URL":       "git@github.com:acme/api.git",
		"ORCA_REPO_BRANCH":    "feat/payments",
	}

	var stdout, stderr bytes.Buffer
	rt := Runtime{
		Stdin:          strings.NewReader(""),
		Stdout:         &stdout,
		Stderr:         &stderr,
		HomeDir:        func() (string, error) { return homeDir, nil },
		Getenv:         func(k string) string { return envVars[k] },
		ExecutablePath: func() (string, error) { return "/opt/homebrew/bin/litchi", nil },
		HTTPClient:     srv.Client(),
		PortProber: func(preferred int, used map[int]bool) (int, error) {
			p := preferred + 10000
			for used[p] {
				p++
			}
			return p, nil
		},
	}

	code := Run(context.Background(), []string{
		"env", "create",
		"--project", "acme-platform",
		"--orca-json",
		"--forward-ports",
		"--sync-local-auth",
		"--branch", "web=develop",
	}, rt)
	if code != 0 {
		t.Fatalf("env create failed (code=%d): stderr=%s\nstdout=%s", code, stderr.String(), stdout.String())
	}

	res := assertStrictOrcaJSON(t, stdout.Bytes(), 2)

	// Verify WS streaming occurred and logged to stderr (not stdout!).
	mu.Lock()
	streamed := wsStreamed
	req := gotCreate
	mu.Unlock()
	if !streamed {
		t.Fatalf("expected /ws/v1/environments/{id}/events to be consumed on 202 Accepted")
	}
	if !strings.Contains(stderr.String(), "Cloning repositories...") {
		t.Fatalf("expected WS progress logs on stderr, got: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "service web status=healthy") {
		t.Fatalf("expected service status=healthy log on stderr, got: %q", stderr.String())
	}

	// Verify create request payload invariants.
	if req.ProjectSlug != "acme-platform" || req.ExternalID != "orca-inst-1234" {
		t.Fatalf("unexpected project/external_id: %+v", req)
	}
	if req.PublicPreviews {
		t.Fatalf("public_previews must default to false")
	}
	if req.LeaseOwnerType != "orca" || req.LeaseMode != "shared" {
		t.Fatalf("unexpected lease fields: owner=%q mode=%q", req.LeaseOwnerType, req.LeaseMode)
	}
	if len(req.SSHPublicKeys) != 1 || !strings.HasPrefix(req.SSHPublicKeys[0], "ssh-ed25519 ") {
		t.Fatalf("expected 1 local Ed25519 public key sent to server, got %+v", req.SSHPublicKeys)
	}
	if len(req.EphemeralRuntimeFiles) != 1 || req.EphemeralRuntimeFiles[0].HomeSymlink != ".claude/.credentials.json" {
		t.Fatalf("expected synced local claude auth file, got %+v", req.EphemeralRuntimeFiles)
	}
	if req.BranchOverrides["web"] != "develop" || req.BranchOverrides["api"] != "feat/payments" {
		t.Fatalf("unexpected branch_overrides: %+v", req.BranchOverrides)
	}

	// Verify Orca v2 JSON details.
	if res.Connection.ProjectRoot != "/workspace/api" {
		t.Fatalf("expected ORCA_REPO_URL SSH->HTTPS match to /workspace/api, got %q", res.Connection.ProjectRoot)
	}
	if res.Connection.Target.Host != "env-0194f1a2.litchi.internal" {
		t.Fatalf("target.host = %q", res.Connection.Target.Host)
	}
	wantProxy := "/opt/homebrew/bin/litchi env ssh-proxy --env " + envID
	if res.Connection.Target.ProxyCommand != wantProxy {
		t.Fatalf("target.proxyCommand = %q, want %q", res.Connection.Target.ProxyCommand, wantProxy)
	}
	if !res.Connection.Target.IdentitiesOnly {
		t.Fatalf("expected identitiesOnly=true")
	}
	if len(res.Connection.Target.PortForwards) != 2 {
		t.Fatalf("expected 2 portForwards (3000 & 8080, excluding reserved 9222), got %+v", res.Connection.Target.PortForwards)
	}
	if res.Connection.Target.PortForwards[0].RemotePort != 3000 || res.Connection.Target.PortForwards[1].RemotePort != 8080 {
		t.Fatalf("unexpected portForwards: %+v", res.Connection.Target.PortForwards)
	}

	// Verify local private key exists with mode 0600 at identityFile.
	keyInfo, err := os.Stat(res.Connection.Target.IdentityFile)
	if err != nil {
		t.Fatalf("stat identityFile %s: %v", res.Connection.Target.IdentityFile, err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("identityFile perm = %o, want 0600", keyInfo.Mode().Perm())
	}

	// Verify known_hosts pinned env-0194f1a2.litchi.internal.
	khBytes, err := os.ReadFile(DefaultKnownHostsPath(homeDir))
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if !strings.Contains(string(khBytes), "env-0194f1a2.litchi.internal "+hostPubKey) {
		t.Fatalf("known_hosts missing pinned key:\n%s", string(khBytes))
	}
}

func TestEnvCreateSchemaV1FallbackAndPublicPreviewsOptIn(t *testing.T) {
	t.Parallel()
	hostPubKey := mustGenerateTestHostPubKey(t)
	var gotReq CreateEnvironmentRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments" {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			// 200 OK idempotent response.
			_ = json.NewEncoder(w).Encode(Environment{
				ID:               "env-v1-id",
				Slug:             "env-v1",
				State:            "running",
				SSHHostPublicKey: hostPubKey,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	envVars := map[string]string{
		EnvServerURL:                       srv.URL,
		"ORCA_RECIPE_RESULT_SCHEMA_VERSION": "1",
	}

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"env", "create",
		"--external-id", "ext-idempotent-1",
		"--orca-json",
		"--public-previews",
	}, Runtime{
		Stdout:         &stdout,
		Stderr:         &stderr,
		HomeDir:        func() (string, error) { return homeDir, nil },
		Getenv:         func(k string) string { return envVars[k] },
		ExecutablePath: func() (string, error) { return "/usr/local/bin/litchi", nil },
		HTTPClient:     srv.Client(),
	})
	if code != 0 {
		t.Fatalf("env create v1 failed (code=%d): stderr=%s", code, stderr.String())
	}
	if !gotReq.PublicPreviews {
		t.Fatalf("expected public_previews=true when --public-previews passed")
	}
	if gotReq.ExternalID != "ext-idempotent-1" {
		t.Fatalf("external_id = %q", gotReq.ExternalID)
	}
	res := assertStrictOrcaJSON(t, stdout.Bytes(), 1)
	if res.Connection.ProjectRoot != "/workspace" {
		t.Fatalf("single-repo projectRoot = %q, want /workspace", res.Connection.ProjectRoot)
	}
}

func TestEnvSuspendResumeAndIdempotentDestroyLifecycle(t *testing.T) {
	t.Parallel()
	oldHostKey := mustGenerateTestHostPubKey(t)
	newHostKey := mustGenerateTestHostPubKey(t)

	const envID = "env-life-1"
	const slug = "env-life"

	var (
		mu             sync.Mutex
		hibernateCalls int
		hibernateForce bool
		resumeReq      ResumeEnvironmentRequest
		deleteCalls    int
		envDeleted     bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments/"+envID+"/hibernate":
			hibernateCalls++
			if r.URL.Query().Get("force") == "true" {
				hibernateForce = true
				_ = json.NewEncoder(w).Encode(Environment{ID: envID, Slug: slug, State: "hibernated"})
				return
			}
			if hibernateCalls == 1 {
				// Simulate 409 exclusive lease conflict on first attempt.
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(APIError{
					Message: "environment holds active autonomous run",
					Code:    "environment_leased",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(Environment{ID: envID, Slug: slug, State: "hibernated"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments/"+envID+"/resume":
			_ = json.NewDecoder(r.Body).Decode(&resumeReq)
			_ = json.NewEncoder(w).Encode(Environment{
				ID:               envID,
				Slug:             slug,
				State:            "running",
				SSHHostPublicKey: newHostKey,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/orca-ext-99" && r.URL.Query().Get("by") == "external_id":
			if envDeleted {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(EnvironmentDetail{
				Environment: Environment{ID: envID, Slug: slug, State: "running"},
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/environments/"+envID:
			deleteCalls++
			if envDeleted {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
				return
			}
			envDeleted = true
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	keysDir := DefaultKeysDir(homeDir)
	knownHostsPath := DefaultKnownHostsPath(homeDir)

	// Seed local keypair, known_hosts, and local codex auth.
	kp, err := GenerateEd25519Keypair(keysDir, slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := PinKnownHost(knownHostsPath, slug+".litchi.internal", oldHostKey); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(homeDir, ".codex")
	_ = os.MkdirAll(codexDir, 0o700)
	_ = os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"codex-sub"}`), 0o600)

	stdinLifecycle := `{"instanceId":"orca-ext-99","recipeResult":{"schemaVersion":2,"connection":{"type":"ssh","projectRoot":"/workspace","target":{"host":"env-life.litchi.internal","username":"litchi","identityFile":"` + filepath.ToSlash(kp.PrivateKeyPath) + `"}},"userData":{"environmentId":"` + envID + `","slug":"` + slug + `","sshHost":"env-life.litchi.internal"}}}`

	baseRT := func(stdin string) (Runtime, *bytes.Buffer, *bytes.Buffer) {
		var out, errBuf bytes.Buffer
		return Runtime{
			Stdin:          strings.NewReader(stdin),
			Stdout:         &out,
			Stderr:         &errBuf,
			HomeDir:        func() (string, error) { return homeDir, nil },
			Getenv:         func(k string) string {
				if k == EnvServerURL {
					return srv.URL
				}
				return ""
			},
			ExecutablePath: func() (string, error) { return "/usr/local/bin/litchi", nil },
			HTTPClient:     srv.Client(),
		}, &out, &errBuf
	}

	// 1. Suspend hits 409 leased -> fails with --force hint on stderr.
	rt, out, errBuf := baseRT(stdinLifecycle)
	if code := Run(context.Background(), []string{"env", "suspend"}, rt); code == 0 {
		t.Fatalf("expected non-zero on 409 lease conflict")
	}
	if !strings.Contains(errBuf.String(), "--force") {
		t.Fatalf("expected --force hint on stderr, got: %q", errBuf.String())
	}

	// 2. Suspend with --force succeeds and emits {} on stdout.
	rt, out, errBuf = baseRT(stdinLifecycle)
	if code := Run(context.Background(), []string{"env", "suspend", "--force"}, rt); code != 0 {
		t.Fatalf("suspend --force failed: %s", errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("suspend stdout = %q, want {}", out.String())
	}
	mu.Lock()
	if !hibernateForce {
		t.Fatalf("expected force=true sent to /hibernate")
	}
	mu.Unlock()

	// 3. Resume rotates key, re-sends local auth, updates known_hosts, emits strict Orca v2 JSON.
	rt, out, errBuf = baseRT(stdinLifecycle)
	if code := Run(context.Background(), []string{"env", "resume", "--orca-json", "--sync-local-auth"}, rt); code != 0 {
		t.Fatalf("resume failed: %s", errBuf.String())
	}
	resumed := assertStrictOrcaJSON(t, out.Bytes(), 2)
	if resumed.UserData == nil || resumed.UserData.EnvironmentID != envID {
		t.Fatalf("unexpected resumed userData: %+v", resumed.UserData)
	}
	mu.Lock()
	if len(resumeReq.SSHPublicKeys) != 1 || !strings.HasPrefix(resumeReq.SSHPublicKeys[0], "ssh-ed25519 ") {
		t.Fatalf("expected pubkey sent on resume: %+v", resumeReq)
	}
	if len(resumeReq.EphemeralRuntimeFiles) != 1 || resumeReq.EphemeralRuntimeFiles[0].HomeSymlink != ".codex/auth.json" {
		t.Fatalf("expected local codex auth re-sent on resume: %+v", resumeReq.EphemeralRuntimeFiles)
	}
	mu.Unlock()

	khAfterResume, err := os.ReadFile(knownHostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(khAfterResume), slug+".litchi.internal "+newHostKey) || strings.Contains(string(khAfterResume), oldHostKey) {
		t.Fatalf("expected known_hosts updated with rotated host key:\n%s", string(khAfterResume))
	}

	// 4. Destroy with missing recipeResult (failed-create case) resolves via instanceId -> external_id.
	failedCreateStdin := `{"instanceId":"orca-ext-99"}`
	rt, out, errBuf = baseRT(failedCreateStdin)
	if code := Run(context.Background(), []string{"env", "destroy"}, rt); code != 0 {
		t.Fatalf("destroy failed: %s", errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("destroy stdout = %q, want {}", out.String())
	}

	// Local keypair and known_hosts entry must be cleaned up.
	if _, err := os.Stat(filepath.Join(keysDir, slug+"_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("managed private key should be deleted on destroy")
	}
	khAfterDestroy, _ := os.ReadFile(knownHostsPath)
	if strings.Contains(string(khAfterDestroy), slug+".litchi.internal") {
		t.Fatalf("known_hosts entry should be removed on destroy:\n%s", string(khAfterDestroy))
	}

	// 5. Second destroy against 404 (both external_id and direct --env) succeeds idempotently.
	rt, out, errBuf = baseRT(failedCreateStdin)
	if code := Run(context.Background(), []string{"env", "destroy"}, rt); code != 0 {
		t.Fatalf("idempotent external_id 404 destroy failed: %s", errBuf.String())
	}
	rt, out, errBuf = baseRT("")
	if code := Run(context.Background(), []string{"env", "destroy", "--env", envID}, rt); code != 0 {
		t.Fatalf("idempotent DELETE 404 destroy failed: %s", errBuf.String())
	}
}

func TestEnvURLsAndEnvList(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/env-1/previews":
			_ = json.NewEncoder(w).Encode([]Preview{
				{
					ID:          "prev-web",
					Name:        "web",
					VMPort:      3000,
					URL:         "https://demo-3000.preview.example.com/",
					FallbackURL: "https://litchi.example.com/preview/env-1/3000/",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments/env-1/previews/prev-web/auth-url":
			_ = json.NewEncoder(w).Encode(PreviewAuthURLResponse{
				URL: "https://demo-3000.preview.example.com/_litchi_auth?ticket=signed-ticket-123",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments":
			_ = json.NewEncoder(w).Encode([]Environment{
				{ID: "env-1", Slug: "demo", Name: "Demo Env", State: "running", NodeID: "node-1", CreatedAt: &now},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	newRT := func() (Runtime, *bytes.Buffer, *bytes.Buffer) {
		var out, errBuf bytes.Buffer
		return Runtime{
			Stdout:     &out,
			Stderr:     &errBuf,
			HomeDir:    func() (string, error) { return homeDir, nil },
			Getenv:     func(k string) string {
				if k == EnvServerURL {
					return srv.URL
				}
				return ""
			},
			HTTPClient: srv.Client(),
		}, &out, &errBuf
	}

	// env urls --auth --json
	rt, out, errBuf := newRT()
	if code := Run(context.Background(), []string{"env", "urls", "--env", "env-1", "--auth", "--json"}, rt); code != 0 {
		t.Fatalf("env urls failed: %s", errBuf.String())
	}
	var previews []Preview
	if err := json.Unmarshal(out.Bytes(), &previews); err != nil {
		t.Fatalf("decode urls JSON: %v\n%s", err, out.String())
	}
	if len(previews) != 1 || previews[0].AuthURL != "https://demo-3000.preview.example.com/_litchi_auth?ticket=signed-ticket-123" {
		t.Fatalf("unexpected previews with auth-url: %+v", previews)
	}

	// env urls text table with positional env ID before flags
	rt, out, errBuf = newRT()
	if code := Run(context.Background(), []string{"env", "urls", "env-1", "--auth"}, rt); code != 0 {
		t.Fatalf("env urls text failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "ticket=signed-ticket-123") {
		t.Fatalf("expected signed auth URL in table output:\n%s", out.String())
	}

	// env list table & json
	rt, out, errBuf = newRT()
	if code := Run(context.Background(), []string{"env", "list"}, rt); code != 0 {
		t.Fatalf("env list failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "env-1") || !strings.Contains(out.String(), "demo") {
		t.Fatalf("unexpected env list table:\n%s", out.String())
	}

	rt, out, errBuf = newRT()
	if code := Run(context.Background(), []string{"env", "list", "--json"}, rt); code != 0 {
		t.Fatalf("env list --json failed: %s", errBuf.String())
	}
	var envs []Environment
	if err := json.Unmarshal(out.Bytes(), &envs); err != nil || len(envs) != 1 || envs[0].Slug != "demo" {
		t.Fatalf("unexpected env list json: err=%v envs=%+v", err, envs)
	}
}

func TestResolveProjectRootRepoPaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		env         Environment
		conn        *EnvironmentConnectionInfo
		orcaRepoURL string
		want        string
	}{
		{
			name: "absolute single-repo /workspace",
			env: Environment{
				Repos: []EnvironmentRepo{
					{Name: "app", URL: "https://github.com/acme/app.git", Path: "/workspace", Primary: true},
				},
			},
			orcaRepoURL: "https://github.com/acme/app.git",
			want:        "/workspace",
		},
		{
			name: "absolute multi-repo /workspace/api",
			env: Environment{
				Repos: []EnvironmentRepo{
					{Name: "web", URL: "https://github.com/acme/web.git", Path: "/workspace/web", Primary: true},
					{Name: "api", URL: "https://github.com/acme/api.git", Path: "/workspace/api"},
				},
			},
			orcaRepoURL: "git@github.com:acme/api.git",
			want:        "/workspace/api",
		},
		{
			name: "umbrella dot path",
			env: Environment{
				Repos: []EnvironmentRepo{
					{Name: "umbrella", URL: "https://github.com/acme/umbrella.git", Path: ".", Primary: true},
					{Name: "api", URL: "https://github.com/acme/api.git", Path: "api"},
				},
			},
			orcaRepoURL: "https://github.com/acme/umbrella",
			want:        "/workspace",
		},
		{
			name: "relative subpath api",
			env: Environment{
				Repos: []EnvironmentRepo{
					{Name: "web", URL: "https://github.com/acme/web.git", Path: "web", Primary: true},
					{Name: "api", URL: "https://github.com/acme/api.git", Path: "api"},
				},
			},
			orcaRepoURL: "https://github.com/acme/api.git",
			want:        "/workspace/api",
		},
		{
			name: "workspace orca_root overrides repo matching",
			env: Environment{
				OrcaRoot: "workspace",
				Repos: []EnvironmentRepo{
					{Name: "api", URL: "https://github.com/acme/api.git", Path: "/workspace/api", Primary: true},
				},
			},
			orcaRepoURL: "https://github.com/acme/api.git",
			want:        "/workspace",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveProjectRoot(tc.env, tc.conn, tc.orcaRepoURL); got != tc.want {
				t.Fatalf("ResolveProjectRoot() = %q, want %q", got, tc.want)
			}
		})
	}
}
