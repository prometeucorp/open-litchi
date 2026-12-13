package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/cli"
	"github.com/prometeucorp/open-litchi/internal/hub"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// TestPureLayer1HubE2E validates the complete standalone Open Litchi v2 Layer 1
// Environment Hub stack with ZERO Layer 2 autonomous packages attached:
//   - /api/v1/server/info (autonomous_enabled: false), 501 on /api/v1/runs, 404 on /api/v1/sessions
//   - Multi-repo Project + Golden Snapshot build (repo_commits, blueprint_hash, zero secrets/.env baked)
//   - CLI login, env create --orca-json --sync-local-auth, strict Orca v2 JSON, known_hosts pinning, external_id idempotency
//   - CLI env ssh-proxy binary full-duplex tunnel over /ws/v1/environments/{id}/tcp
//   - TCP tunnel security: Bearer-only auth, anti-CSWSH Origin check, blocked ports 9101/9102/9222
//   - Wildcard Review App proxy (<slug>-<port>.<preview_domain>), 60s single-use HMAC auth-url,
//     host-only __Host-litchi_preview cookie, RFC 6265 cookie & master litchi_token stripping,
//     blocked preview ports 22/5900/9222, public_previews opt-in via PATCH
//   - Full suspend -> 409 hibernated -> resume --orca-json / ssh-proxy --auto-resume -> destroy + local cleanup
func TestPureLayer1HubE2E(t *testing.T) {
	// Start mock SSH echo server and Ed25519 host keypair for vmagent SSH verification.
	sshEchoAddr, sshEchoPort := startTCPEchoServer(t)
	sshKeyDir := t.TempDir()
	hostPubKeyPath, hostPubKeyLine := generateEd25519HostPubKeyFile(t, sshKeyDir)
	t.Setenv("LITCHI_SSH_HOST_PUBKEY", hostPubKeyPath)
	t.Setenv("LITCHI_SSH_ADDR", sshEchoAddr)

	previewDomain := "preview.litchi.test"
	stack := startE2EStack(t, stackOptions{
		AutonomousEnabled: false,
		PreviewDomain:     previewDomain,
		PreviewScheme:     "https",
	})

	// 1. Verify /api/v1/server/info, 501 on /api/v1/runs, and 404 on legacy /api/v1/sessions.
	t.Run("server_info_and_layer1_boundaries", func(t *testing.T) {
		info := apiJSON[map[string]any](t, stack.HTTPClient, http.MethodGet, stack.Server.URL+"/api/v1/server/info", stack.AuthToken, nil, http.StatusOK)
		if autoEnabled, _ := info["autonomous_enabled"].(bool); autoEnabled {
			t.Fatalf("expected autonomous_enabled=false, got %+v", info)
		}
		caps, _ := info["capabilities"].(map[string]any)
		if caps["preview_wildcard_domain"] != previewDomain {
			t.Fatalf("expected capabilities.preview_wildcard_domain=%q, got %+v", previewDomain, caps)
		}
		if caps["preview_scheme"] != "https" {
			t.Fatalf("expected capabilities.preview_scheme=https, got %+v", caps)
		}
		if autoCap, _ := caps["autonomous_enabled"].(bool); autoCap {
			t.Fatalf("expected capabilities.autonomous_enabled=false, got %+v", caps)
		}

		// Layer 2 endpoints return 501 autonomous_disabled when Layer 2 is not attached.
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/v1/runs"},
			{http.MethodPost, "/api/v1/runs"},
			{http.MethodGet, "/api/v1/automations"},
		} {
			resp, body := apiDo(t, stack.HTTPClient, tc.method, stack.Server.URL+tc.path, stack.AuthToken, nil)
			if resp.StatusCode != http.StatusNotImplemented {
				t.Fatalf("%s %s: status = %d, want 501; body = %s", tc.method, tc.path, resp.StatusCode, string(body))
			}
			var errBody hub.APIErrorBody
			if err := json.Unmarshal(body, &errBody); err != nil || errBody.Code != "autonomous_disabled" {
				t.Fatalf("%s %s: expected code=autonomous_disabled, got %s", tc.method, tc.path, string(body))
			}
		}

		// Legacy v0.1.4/v0.2.0 /api/v1/sessions/* routes must return 404 (no shims).
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/v1/sessions"},
			{http.MethodPost, "/api/v1/sessions"},
		} {
			resp, body := apiDo(t, stack.HTTPClient, tc.method, stack.Server.URL+tc.path, stack.AuthToken, nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("legacy %s %s: status = %d, want 404; body = %s", tc.method, tc.path, resp.StatusCode, string(body))
			}
		}
	})

	// 2. Multi-repo Project + Vault secret + Golden Snapshot build (zero secret leakage).
	reposDir := t.TempDir()
	backendDir := filepath.Join(reposDir, "backend")
	webDir := filepath.Join(reposDir, "web")
	backendSHA := initLocalGitRepo(t, backendDir, map[string]string{
		"README.md": "# backend service\n",
		"main.go":   "package main\nfunc main() {}\n",
	})
	webSHA := initLocalGitRepo(t, webDir, map[string]string{
		"README.md":    "# web frontend\n",
		"package.json": `{"name":"web","version":"1.0.0"}` + "\n",
	})

	previewPort := findFreePort(t)
	helperScriptsDir := t.TempDir()
	previewScript := writeHelperScript(t, helperScriptsDir, "preview-srv.sh", "preview_http_server", map[string]string{
		"LITCHI_E2E_HTTP_PORT":   strconv.Itoa(previewPort),
		"LITCHI_E2E_HTTP_MARKER": "l1-review-app",
	})

	blueprintYAML := fmt.Sprintf(`version: 2
name: e2e-multirepo
runtime:
  type: vm
  vcpu: 2
  memory: 2GiB
  disk: 10GiB
workspace:
  root: /workspace
  orca_root: primary
  env_files:
    - path: backend/.env.local
      keys:
        - SECRET_VAULT_ONLY
repos:
  - name: backend
    url: %s
    branch: main
    path: backend
    primary: true
  - name: web
    url: %s
    branch: main
    path: web
build:
  commands:
    - cmd: "echo built-in-golden-snapshot > prepared.txt && printf '%%s' \"${SECRET_VAULT_ONLY:-}\" > build_secret_check.txt"
      workdir: backend
services:
  - name: web
    workdir: backend
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/healthz"
`, backendDir, webDir, previewScript, previewPort, previewPort)

	proj := apiJSON[hub.ProjectResponse](t, stack.HTTPClient, http.MethodPost, stack.Server.URL+"/api/v1/projects", stack.AuthToken, map[string]any{
		"name":           "E2E MultiRepo",
		"slug":           "e2e-multi",
		"blueprint_yaml": blueprintYAML,
	}, http.StatusCreated)
	if len(proj.Repos) != 2 {
		t.Fatalf("expected 2 project repos, got %+v", proj.Repos)
	}
	if proj.BlueprintHash == "" {
		t.Fatalf("expected non-empty project blueprint_hash")
	}

	// Store a project-scoped Vault secret that MUST NOT appear inside the Golden Snapshot.
	const vaultSecretVal = "ultra-secret-vault-value-999"
	apiJSON[map[string]any](t, stack.HTTPClient, http.MethodPost, stack.Server.URL+"/api/v1/secrets", stack.AuthToken, map[string]any{
		"scope":      "project",
		"project_id": proj.ID,
		"key":        "SECRET_VAULT_ONLY",
		"value":      vaultSecretVal,
	}, http.StatusCreated)

	// Build Golden Snapshot on our mock node and wait for status=ready.
	snapCreated := apiJSON[store.Snapshot](t, stack.HTTPClient, http.MethodPost,
		stack.Server.URL+"/api/v1/projects/"+proj.ID+"/snapshots/build", stack.AuthToken,
		map[string]any{"node_id": stack.NodeID}, http.StatusCreated)

	var readySnap hub.SnapshotResponse
	waitUntil(t, 30*time.Second, "golden snapshot ready", func() (bool, error) {
		snaps := apiJSON[[]hub.SnapshotResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/projects/"+proj.ID+"/snapshots", stack.AuthToken, nil, http.StatusOK)
		for _, sn := range snaps {
			if sn.ID == snapCreated.ID {
				if sn.Status == "failed" {
					return false, fmt.Errorf("snapshot build failed: %s", sn.ErrorMessage)
				}
				if sn.Status == "ready" {
					readySnap = sn
					return true, nil
				}
			}
		}
		return false, nil
	})

	if readySnap.BlueprintHash != proj.BlueprintHash {
		t.Fatalf("snapshot blueprint_hash=%q != project blueprint_hash=%q", readySnap.BlueprintHash, proj.BlueprintHash)
	}
	if readySnap.Stale {
		t.Fatalf("fresh snapshot should not be marked stale")
	}
	if readySnap.RepoCommits["backend"] != backendSHA || readySnap.RepoCommits["web"] != webSHA {
		t.Fatalf("unexpected snapshot repo_commits: got %+v, want backend=%s web=%s", readySnap.RepoCommits, backendSHA, webSHA)
	}

	// Verify Golden Snapshot directory on disk has prepared.txt and ZERO .env or Vault secrets.
	snapRoot := filepath.Join(stack.TempDir, "mock-sandboxes", "_snapshots")
	var foundPrepared bool
	err := filepath.Walk(snapRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		base := filepath.Base(path)
		if strings.HasPrefix(base, ".env") {
			t.Errorf("SECURITY: .env file %s found inside Golden Snapshot!", path)
		}
		if base == "prepared.txt" {
			foundPrepared = true
		}
		data, rErr := os.ReadFile(path)
		if rErr == nil && bytes.Contains(data, []byte(vaultSecretVal)) {
			t.Errorf("SECURITY: Vault secret leaked into Golden Snapshot file %s!", path)
		}
		if base == "build_secret_check.txt" && len(bytes.TrimSpace(data)) != 0 {
			t.Errorf("SECURITY: SECRET_VAULT_ONLY was non-empty during snapshot build: %q", string(data))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk snapshot dir %s: %v", snapRoot, err)
	}
	if !foundPrepared {
		t.Fatalf("expected build command artifact prepared.txt inside Golden Snapshot %s", snapRoot)
	}

	// 3. CLI login + env create --orca-json --sync-local-auth + known_hosts + external_id idempotency.
	cliHome := t.TempDir()
	cliConfigDir := filepath.Join(cliHome, ".config", "litchi")
	// Seed a local auth file to verify --sync-local-auth forwards it transiently to tmpfs.
	ghConfigDir := filepath.Join(cliHome, ".config", "gh")
	if err := os.MkdirAll(ghConfigDir, 0o700); err != nil {
		t.Fatalf("mkdir gh config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ghConfigDir, "hosts.yml"), []byte("github.com:\n  oauth_token: gho_e2e_local_sync_test\n"), 0o600); err != nil {
		t.Fatalf("write local gh hosts.yml: %v", err)
	}

	ctx := context.Background()
	code, stdout, stderr := runCLICommand(ctx, cliHome, cliConfigDir, nil, "",
		"login", "--server", stack.Server.URL, "--token", stack.AuthToken)
	if code != 0 {
		t.Fatalf("litchi login failed (code=%d): stderr=%s", code, stderr)
	}
	cfgInfo, err := os.Stat(filepath.Join(cliConfigDir, "config.json"))
	if err != nil || cfgInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected config.json mode 0600, err=%v mode=%v", err, cfgInfo)
	}

	const externalID = "orca-vm-inst-e2e-1"
	orcaEnv := map[string]string{
		"ORCA_VM_INSTANCE_ID": externalID,
	}
	code, stdout, stderr = runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, "",
		"env", "create",
		"--project", proj.Slug,
		"--name", "orca-feature-1",
		"--external-id", externalID,
		"--orca-json",
		"--sync-local-auth",
	)
	if code != 0 {
		t.Fatalf("litchi env create failed (code=%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	// Strict decode (DisallowUnknownFields) verifying zero stdout noise and strict Orca v2 schema.
	var orcaRes cli.OrcaRecipeResult
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&orcaRes); err != nil {
		t.Fatalf("strict decode OrcaRecipeResult failed: %v\nstdout=%q\nstderr=%q", err, stdout, stderr)
	}
	if orcaRes.SchemaVersion != 2 || orcaRes.CheckoutMode != "provisioned-root" {
		t.Fatalf("unexpected Orca schema/checkoutMode: %+v", orcaRes)
	}
	if orcaRes.Connection.Type != "ssh" || orcaRes.Connection.ProjectRoot != "/workspace/backend" {
		t.Fatalf("unexpected Orca connection: %+v", orcaRes.Connection)
	}
	if orcaRes.Connection.Target.JumpHost != "" {
		t.Fatalf("jumpHost must NEVER be set with proxyCommand: %+v", orcaRes.Connection.Target)
	}
	if orcaRes.UserData == nil || orcaRes.UserData.EnvironmentID == "" || orcaRes.UserData.Slug == "" {
		t.Fatalf("expected populated userData: %+v", orcaRes.UserData)
	}
	envID := orcaRes.UserData.EnvironmentID
	envSlug := orcaRes.UserData.Slug
	expectedSSHHost := envSlug + ".litchi.internal"
	if orcaRes.Connection.Target.Host != expectedSSHHost {
		t.Fatalf("target.host = %q, want %q", orcaRes.Connection.Target.Host, expectedSSHHost)
	}
	expectedProxyCmd := fmt.Sprintf("/usr/local/bin/litchi env ssh-proxy --env %s", envID)
	if orcaRes.Connection.Target.ProxyCommand != expectedProxyCmd {
		t.Fatalf("unexpected proxyCommand: got %q, want %q", orcaRes.Connection.Target.ProxyCommand, expectedProxyCmd)
	}

	// Verify managed Ed25519 key (0600) and ~/.ssh/known_hosts pinning.
	keyInfo, err := os.Stat(orcaRes.Connection.Target.IdentityFile)
	if err != nil || keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected private identity file %q mode 0600, err=%v", orcaRes.Connection.Target.IdentityFile, err)
	}
	knownHostsPath := filepath.Join(cliHome, ".ssh", "known_hosts")
	khBytes, err := os.ReadFile(knownHostsPath)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if !strings.Contains(string(khBytes), expectedSSHHost+" "+hostPubKeyLine) {
		t.Fatalf("known_hosts missing pinned host key %q; content:\n%s", expectedSSHHost+" "+hostPubKeyLine, string(khBytes))
	}

	// Verify idempotency via --external-id: second create returns the exact same environment ID.
	code2, stdout2, stderr2 := runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, "",
		"env", "create",
		"--project", proj.Slug,
		"--external-id", externalID,
		"--orca-json",
	)
	if code2 != 0 {
		t.Fatalf("idempotent env create failed (code=%d): stderr=%s", code2, stderr2)
	}
	var orcaRes2 cli.OrcaRecipeResult
	if err := json.Unmarshal([]byte(stdout2), &orcaRes2); err != nil {
		t.Fatalf("decode idempotent create output: %v", err)
	}
	if orcaRes2.UserData == nil || orcaRes2.UserData.EnvironmentID != envID {
		t.Fatalf("external_id idempotency broken: first=%s second=%+v", envID, orcaRes2.UserData)
	}

	// 4. Zero-NAT CLI env ssh-proxy full-duplex binary splice + /ws/v1/environments/{id}/tcp security.
	t.Run("ssh_proxy_tunnel_and_tcp_security", func(t *testing.T) {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		var stderrBuf bytes.Buffer

		proxyCtx, proxyCancel := context.WithCancel(context.Background())
		defer proxyCancel()

		proxyDone := make(chan int, 1)
		go func() {
			defer stdoutW.Close()
			defer stdinR.Close()
			rt := cli.Runtime{
				Stdin:     stdinR,
				Stdout:    stdoutW,
				Stderr:    &stderrBuf,
				ConfigDir: cliConfigDir,
				HomeDir:   func() (string, error) { return cliHome, nil },
				Getenv:    func(string) string { return "" },
			}
			proxyDone <- cli.Run(proxyCtx, []string{
				"env", "ssh-proxy",
				"--env", envID,
				"--port", strconv.Itoa(sshEchoPort),
			}, rt)
		}()

		// Send binary payload containing NUL bytes & high bytes to assert clean full-duplex binary splice.
		payload := []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 'S', 'S', 'H', '-', '2', '.', '0', '-', 'L', 'i', 't', 'c', 'h', 'i', '\r', '\n'}
		if _, err := stdinW.Write(payload); err != nil {
			t.Fatalf("write ssh-proxy stdin: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(stdoutR, got); err != nil {
			t.Fatalf("read ssh-proxy stdout: %v (stderr=%s)", err, stderrBuf.String())
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("ssh-proxy binary mismatch: got %x, want %x", got, payload)
		}
		_ = stdinW.Close()
		proxyCancel()
		<-proxyDone

		// Security check A: blocked ports 9101, 9102, 9222 rejected with 403 Forbidden.
		for _, blockedPort := range []int{9101, 9102, 9222} {
			u := fmt.Sprintf("%s/ws/v1/environments/%s/tcp?port=%d", stack.Server.URL, envID, blockedPort)
			resp, body := apiDo(t, stack.HTTPClient, http.MethodGet, u, stack.AuthToken, nil)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("tcp blocked port %d: status = %d, want 403; body = %s", blockedPort, resp.StatusCode, string(body))
			}
		}

		// Security check B: cookie auth and query-param token rejected (Bearer-only).
		tcpURL := fmt.Sprintf("%s/ws/v1/environments/%s/tcp?port=%d", stack.Server.URL, envID, sshEchoPort)
		reqCookie, _ := http.NewRequest(http.MethodGet, tcpURL, nil)
		reqCookie.AddCookie(&http.Cookie{Name: "litchi_token", Value: stack.AuthToken})
		respCookie, err := stack.HTTPClient.Do(reqCookie)
		if err != nil {
			t.Fatalf("cookie auth tcp check: %v", err)
		}
		_ = respCookie.Body.Close()
		if respCookie.StatusCode != http.StatusUnauthorized {
			t.Fatalf("tcp cookie auth: status = %d, want 401", respCookie.StatusCode)
		}

		respQuery, _ := apiDo(t, stack.HTTPClient, http.MethodGet, tcpURL+"&token="+stack.AuthToken, "", nil)
		if respQuery.StatusCode != http.StatusUnauthorized {
			t.Fatalf("tcp query token auth: status = %d, want 401", respQuery.StatusCode)
		}

		// Security check C: cross-origin WebSocket upgrade rejected (anti-CSWSH).
		wsURL := strings.Replace(tcpURL, "http://", "ws://", 1)
		wsConn, wsResp, wsErr := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + stack.AuthToken},
				"Origin":        []string{"https://evil.attacker.example"},
			},
		})
		if wsErr == nil {
			_ = wsConn.Close(websocket.StatusNormalClosure, "")
			t.Fatalf("expected cross-origin CSWSH dial to fail, but succeeded")
		}
		if wsResp != nil && wsResp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin CSWSH status = %d, want 403", wsResp.StatusCode)
		}
	})

	// 5. Wildcard Review App Proxy + HMAC 60s single-use auth-url + cookie stripping + public_previews opt-in.
	t.Run("wildcard_review_app_proxy_and_auth", func(t *testing.T) {
		noRedirectClient := &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}

		previewHost := fmt.Sprintf("%s-%d.%s", envSlug, previewPort, previewDomain)

		// 5a. Unauthenticated request rejected (public_previews defaults to false).
		unauthReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+"/hello", nil)
		unauthReq.Host = previewHost
		unauthResp, err := noRedirectClient.Do(unauthReq)
		if err != nil {
			t.Fatalf("unauth preview req: %v", err)
		}
		_ = unauthResp.Body.Close()
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated wildcard preview status = %d, want 401", unauthResp.StatusCode)
		}

		// 5b. Blocked preview ports (22, 5900, 9222) rejected with 403 Forbidden.
		for _, blockedPort := range []int{22, 5900, 9222} {
			blkReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+"/", nil)
			blkReq.Host = fmt.Sprintf("%s-%d.%s", envSlug, blockedPort, previewDomain)
			blkResp, err := noRedirectClient.Do(blkReq)
			if err != nil {
				t.Fatalf("blocked preview port %d req: %v", blockedPort, err)
			}
			_ = blkResp.Body.Close()
			if blkResp.StatusCode != http.StatusForbidden {
				t.Fatalf("blocked preview port %d status = %d, want 403", blockedPort, blkResp.StatusCode)
			}
		}

		// 5c. Mint signed single-use auth-url via CLI `litchi env urls --env <id> --auth --json`.
		uCode, uStdout, uStderr := runCLICommand(ctx, cliHome, cliConfigDir, nil, "",
			"env", "urls", "--env", envID, "--auth", "--json")
		if uCode != 0 {
			t.Fatalf("litchi env urls --auth failed (code=%d): stderr=%s", uCode, uStderr)
		}
		var previews []cli.Preview
		if err := json.Unmarshal([]byte(uStdout), &previews); err != nil || len(previews) == 0 {
			t.Fatalf("decode env urls output: err=%v previews=%+v stdout=%s", err, previews, uStdout)
		}
		authURLStr := previews[0].AuthURL
		parsedAuth, err := url.Parse(authURLStr)
		if err != nil {
			t.Fatalf("parse auth url %q: %v", authURLStr, err)
		}
		if parsedAuth.Host != previewHost || parsedAuth.Path != "/_litchi_auth" || parsedAuth.Query().Get("ticket") == "" {
			t.Fatalf("unexpected auth-url %q (want host=%s path=/_litchi_auth)", authURLStr, previewHost)
		}

		// Exchange single-use ticket on /_litchi_auth -> sets host-only __Host-litchi_preview cookie.
		authReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+parsedAuth.RequestURI(), nil)
		authReq.Host = previewHost
		authResp, err := noRedirectClient.Do(authReq)
		if err != nil {
			t.Fatalf("exchange auth ticket: %v", err)
		}
		_ = authResp.Body.Close()
		if authResp.StatusCode != http.StatusFound && authResp.StatusCode != http.StatusSeeOther {
			t.Fatalf("/_litchi_auth status = %d, want 302/303", authResp.StatusCode)
		}
		var previewCookie *http.Cookie
		for _, c := range authResp.Cookies() {
			if c.Name == "__Host-litchi_preview" {
				previewCookie = c
				break
			}
		}
		if previewCookie == nil {
			t.Fatalf("expected __Host-litchi_preview cookie, got %+v", authResp.Cookies())
		}
		if !previewCookie.Secure || !previewCookie.HttpOnly || previewCookie.Path != "/" || previewCookie.Domain != "" {
			t.Fatalf("cookie must be host-only Secure HttpOnly Path=/: %+v", previewCookie)
		}

		// Replaying the same single-use ticket MUST fail!
		replayReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+parsedAuth.RequestURI(), nil)
		replayReq.Host = previewHost
		replayResp, err := noRedirectClient.Do(replayReq)
		if err != nil {
			t.Fatalf("replay auth ticket: %v", err)
		}
		_ = replayResp.Body.Close()
		if replayResp.StatusCode != http.StatusUnauthorized && replayResp.StatusCode != http.StatusForbidden {
			t.Fatalf("replayed single-use ticket status = %d, want 401/403", replayResp.StatusCode)
		}

		// 5d. Authenticated request via __Host-litchi_preview + master litchi_token + user cookie:
		//     verify upstream receives user cookie ONLY and ALL Litchi auth cookies are stripped!
		proxiedReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+"/api/check", nil)
		proxiedReq.Host = previewHost
		proxiedReq.AddCookie(&http.Cookie{Name: "__Host-litchi_preview", Value: previewCookie.Value})
		proxiedReq.AddCookie(&http.Cookie{Name: "litchi_token", Value: stack.AuthToken})
		proxiedReq.AddCookie(&http.Cookie{Name: "app_session", Value: "keep-me-123"})
		proxiedResp, err := noRedirectClient.Do(proxiedReq)
		if err != nil {
			t.Fatalf("proxied preview request: %v", err)
		}
		proxiedBody, _ := io.ReadAll(proxiedResp.Body)
		_ = proxiedResp.Body.Close()
		if proxiedResp.StatusCode != http.StatusOK {
			t.Fatalf("authenticated preview status = %d, want 200; body=%s", proxiedResp.StatusCode, string(proxiedBody))
		}
		var echo struct {
			Marker       string            `json:"marker"`
			Path         string            `json:"path"`
			CookieHeader string            `json:"cookie_header"`
			Cookies      map[string]string `json:"cookies"`
		}
		if err := json.Unmarshal(proxiedBody, &echo); err != nil {
			t.Fatalf("decode preview upstream echo: %v; body=%s", err, string(proxiedBody))
		}
		if echo.Marker != "l1-review-app" || echo.Path != "/api/check" {
			t.Fatalf("unexpected upstream echo: %+v", echo)
		}
		if echo.Cookies["app_session"] != "keep-me-123" {
			t.Fatalf("expected user app_session cookie preserved, got %+v", echo.Cookies)
		}
		for _, forbidden := range []string{"__Host-litchi_preview", "litchi_preview_session", "litchi_token"} {
			if _, leaked := echo.Cookies[forbidden]; leaked || strings.Contains(echo.CookieHeader, forbidden) {
				t.Fatalf("SECURITY: Litchi cookie %q leaked to upstream preview server! Cookie=%q", forbidden, echo.CookieHeader)
			}
		}

		// 5e. Enable public_previews via PATCH -> unauthenticated preview request now succeeds.
		apiJSON[hub.EnvironmentResponse](t, stack.HTTPClient, http.MethodPatch,
			stack.Server.URL+"/api/v1/environments/"+envID, stack.AuthToken,
			map[string]any{"public_previews": true}, http.StatusOK)

		pubReq, _ := http.NewRequest(http.MethodGet, stack.Server.URL+"/public-ok", nil)
		pubReq.Host = previewHost
		pubResp, err := noRedirectClient.Do(pubReq)
		if err != nil {
			t.Fatalf("public preview request: %v", err)
		}
		_ = pubResp.Body.Close()
		if pubResp.StatusCode != http.StatusOK {
			t.Fatalf("public_previews=true request status = %d, want 200", pubResp.StatusCode)
		}
	})

	// 6. Suspend -> 409 hibernated -> Resume --orca-json -> ssh-proxy --auto-resume -> Destroy + local cleanup.
	lifecyclePayloadBytes, err := json.Marshal(cli.OrcaLifecyclePayload{
		InstanceID:   externalID,
		RecipeResult: &orcaRes,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle payload: %v", err)
	}
	lifecyclePayload := string(lifecyclePayloadBytes)

	// 6a. Suspend via CLI stdin lifecycle JSON.
	code, stdout, stderr = runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, lifecyclePayload, "env", "suspend")
	if code != 0 || strings.TrimSpace(stdout) != "{}" {
		t.Fatalf("litchi env suspend failed (code=%d): stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Verify /tcp returns 409 environment_hibernated while hibernated.
	hibResp, hibBody := apiDo(t, stack.HTTPClient, http.MethodGet,
		fmt.Sprintf("%s/ws/v1/environments/%s/tcp?port=%d", stack.Server.URL, envID, sshEchoPort),
		stack.AuthToken, nil)
	if hibResp.StatusCode != http.StatusConflict {
		t.Fatalf("hibernated tcp status = %d, want 409; body=%s", hibResp.StatusCode, string(hibBody))
	}
	var hibErr hub.APIErrorBody
	if err := json.Unmarshal(hibBody, &hibErr); err != nil || hibErr.Code != "environment_hibernated" {
		t.Fatalf("expected code=environment_hibernated, got %s", string(hibBody))
	}

	// 6b. Resume via CLI `env resume --orca-json --sync-local-auth` with Orca stdin JSON.
	code, stdout, stderr = runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, lifecyclePayload,
		"env", "resume", "--orca-json", "--sync-local-auth")
	if code != 0 {
		t.Fatalf("litchi env resume failed (code=%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	var resumedRes cli.OrcaRecipeResult
	resDec := json.NewDecoder(strings.NewReader(stdout))
	resDec.DisallowUnknownFields()
	if err := resDec.Decode(&resumedRes); err != nil {
		t.Fatalf("strict decode resumed OrcaRecipeResult failed: %v; stdout=%q", err, stdout)
	}
	if resumedRes.UserData == nil || resumedRes.UserData.EnvironmentID != envID {
		t.Fatalf("resumed env ID mismatch: %+v", resumedRes.UserData)
	}

	// 6c. Hibernate again and verify `litchi env ssh-proxy --auto-resume` transparently resumes & echoes!
	code, _, stderr = runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, lifecyclePayload, "env", "suspend")
	if code != 0 {
		t.Fatalf("second suspend failed (code=%d): stderr=%s", code, stderr)
	}
	{
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		var stderrBuf bytes.Buffer
		proxyCtx, proxyCancel := context.WithCancel(context.Background())
		defer proxyCancel()

		done := make(chan int, 1)
		go func() {
			defer stdoutW.Close()
			defer stdinR.Close()
			rt := cli.Runtime{
				Stdin:     stdinR,
				Stdout:    stdoutW,
				Stderr:    &stderrBuf,
				ConfigDir: cliConfigDir,
				HomeDir:   func() (string, error) { return cliHome, nil },
				Getenv:    func(string) string { return "" },
			}
			done <- cli.Run(proxyCtx, []string{
				"env", "ssh-proxy",
				"--env", envID,
				"--port", strconv.Itoa(sshEchoPort),
				"--auto-resume",
			}, rt)
		}()

		msg := []byte("auto-resume-binary-ok!\n")
		if _, err := stdinW.Write(msg); err != nil {
			t.Fatalf("write auto-resume stdin: %v", err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(stdoutR, got); err != nil {
			t.Fatalf("read auto-resume stdout: %v (stderr=%s)", err, stderrBuf.String())
		}
		if !bytes.Equal(got, msg) {
			t.Fatalf("auto-resume echo mismatch: got %q, want %q", string(got), string(msg))
		}
		_ = stdinW.Close()
		proxyCancel()
		<-done
	}

	// 6d. Destroy via CLI stdin lifecycle JSON -> verifies local key & known_hosts cleaned up.
	code, stdout, stderr = runCLICommand(ctx, cliHome, cliConfigDir, orcaEnv, lifecyclePayload, "env", "destroy")
	if code != 0 || strings.TrimSpace(stdout) != "{}" {
		t.Fatalf("litchi env destroy failed (code=%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(orcaRes.Connection.Target.IdentityFile); !os.IsNotExist(err) {
		t.Fatalf("expected managed identity file %q to be deleted after destroy", orcaRes.Connection.Target.IdentityFile)
	}
	if khAfter, err := os.ReadFile(knownHostsPath); err == nil && strings.Contains(string(khAfter), expectedSSHHost) {
		t.Fatalf("expected %q to be removed from known_hosts after destroy; content:\n%s", expectedSSHHost, string(khAfter))
	}

	envAfter := apiJSON[hub.EnvironmentDetailResponse](t, stack.HTTPClient, http.MethodGet,
		stack.Server.URL+"/api/v1/environments/"+envID, stack.AuthToken, nil, http.StatusOK)
	if envAfter.Environment.State != "destroyed" {
		t.Fatalf("expected destroyed environment state, got %q", envAfter.Environment.State)
	}
}
