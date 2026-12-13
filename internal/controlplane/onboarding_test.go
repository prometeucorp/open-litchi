package controlplane_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

func TestInstallNodeScriptEndpoint(t *testing.T) {
	_, ts, _ := newCustomTestServer(t, controlplane.Config{
		AuthToken: "op-secret",
	})

	// Must be accessible WITHOUT operator auth token.
	resp := doJSONReq(t, http.MethodGet, ts.URL+"/install/node.sh", nil, nil, nil)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /install/node.sh status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/x-shellscript") {
		t.Fatalf("Content-Type = %q, want text/x-shellscript", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	if len(body) == 0 || !strings.HasPrefix(string(body), "#!") {
		t.Fatalf("expected non-empty shell script with shebang, got %q", string(body[:min(len(body), 40)]))
	}
}

func TestServerInfoDiscoveryAndLoopbackDetection(t *testing.T) {
	sshDir := t.TempDir()
	sshConfig := `
# Comment line
Host homelab-dell vps-prod
    HostName 10.0.0.5
Host *
    ServerAliveInterval 60
Host !excluded *.internal prod-?
    User root
Host homelab-dell
    Port 22
`
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(sshConfig), 0o600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}
	// Create keypair where private key is mode 0000 to verify discoverSSHKeys NEVER reads private key contents.
	privPath := filepath.Join(sshDir, "id_ed25519")
	pubPath := privPath + ".pub"
	if err := os.WriteFile(privPath, []byte("PRIVATE-KEY-DO-NOT-READ"), 0o000); err != nil {
		t.Fatalf("write priv key: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(privPath, 0o600) })
	if err := os.WriteFile(pubPath, []byte("ssh-ed25519 AAAAC3Nza test@example\n"), 0o644); err != nil {
		t.Fatalf("write pub key: %v", err)
	}
	// Orphan .pub without companion private key should be ignored.
	if err := os.WriteFile(filepath.Join(sshDir, "orphan.pub"), []byte("ssh-ed25519 AAAAC3Nza orphan\n"), 0o644); err != nil {
		t.Fatalf("write orphan pub: %v", err)
	}

	cp, ts, _ := newCustomTestServer(t, controlplane.Config{
		ListenAddr: "127.0.0.1:8090",
		PublicURL:  "https://tower.example.com/",
		AuthToken:  "op-tok",
	})
	cp.SetDiscoveryHooksForTest(
		func(ctx context.Context) (string, string) {
			return "macbook.tailnet.ts.net", "100.64.0.42"
		},
		func(excludeIP string) []string {
			return []string{"192.168.1.25"}
		},
		func() bool { return true },
		func() string { return sshDir },
	)

	// Unauthenticated request rejected.
	r401 := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/server/info", nil, nil, nil)
	r401.Body.Close()
	if r401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/server/info unauth = %d, want 401", r401.StatusCode)
	}

	resp := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/server/info", nil, map[string]string{
		"Authorization": "Bearer op-tok",
	}, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/server/info = %d, want 200", resp.StatusCode)
	}

	var info controlplane.ServerInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode ServerInfo: %v", err)
	}
	if !info.IsLoopbackOnly {
		t.Fatalf("expected is_loopback_only=true for 127.0.0.1:8090")
	}
	if info.GitHubRepo != "prometeucorp/open-litchi" {
		t.Fatalf("github_repo = %q, want prometeucorp/open-litchi", info.GitHubRepo)
	}
	if info.TailscaleDNS != "macbook.tailnet.ts.net" || info.TailscaleIP != "100.64.0.42" {
		t.Fatalf("unexpected tailscale info: dns=%q ip=%q", info.TailscaleDNS, info.TailscaleIP)
	}
	if !info.SSHAvailable {
		t.Fatal("expected ssh_available=true")
	}
	if len(info.SSHHosts) != 2 || info.SSHHosts[0] != "homelab-dell" || info.SSHHosts[1] != "vps-prod" {
		t.Fatalf("unexpected ssh_hosts: %v", info.SSHHosts)
	}
	if len(info.SSHKeys) != 1 || info.SSHKeys[0] != privPath {
		t.Fatalf("unexpected ssh_keys: %v, want [%s]", info.SSHKeys, privPath)
	}
	if len(info.RecommendedURLs) != 4 {
		t.Fatalf("expected 4 recommended URLs (Public, Tailscale DNS, Tailscale IP, LAN), got %+v", info.RecommendedURLs)
	}
	if info.RecommendedURLs[0].HTTPURL != "https://tower.example.com" || info.RecommendedURLs[0].WSURL != "wss://tower.example.com/ws/node" {
		t.Fatalf("unexpected first recommended URL: %+v", info.RecommendedURLs[0])
	}
	if info.RecommendedURLs[1].HTTPURL != "http://macbook.tailnet.ts.net:8090" || info.RecommendedURLs[1].WSURL != "ws://macbook.tailnet.ts.net:8090/ws/node" {
		t.Fatalf("unexpected second recommended URL: %+v", info.RecommendedURLs[1])
	}

	// Verify 0.0.0.0:8090 reports is_loopback_only=false.
	cp2, ts2, _ := newCustomTestServer(t, controlplane.Config{
		ListenAddr: "0.0.0.0:8090",
	})
	cp2.SetDiscoveryHooksForTest(
		func(ctx context.Context) (string, string) { return "", "" },
		func(excludeIP string) []string { return nil },
		func() bool { return false },
		func() string { return "" },
	)
	resp2 := doJSONReq(t, http.MethodGet, ts2.URL+"/api/v1/server/info", nil, nil, nil)
	defer resp2.Body.Close()
	var info2 controlplane.ServerInfo
	if err := json.NewDecoder(resp2.Body).Decode(&info2); err != nil {
		t.Fatalf("decode info2: %v", err)
	}
	if info2.IsLoopbackOnly {
		t.Fatal("expected is_loopback_only=false for 0.0.0.0:8090")
	}
	if info2.SSHAvailable {
		t.Fatal("expected ssh_available=false")
	}
}

func TestServerInfoExcludesWellKnownGitSSHHosts(t *testing.T) {
	sshDir := t.TempDir()
	sshConfig := `
Host github.com GitHub.com ssh.github.com gist.github.com
    User git
Host gitlab.com GITLAB.COM.
    User git
Host bitbucket.org codeberg.org sr.ht git.sr.ht
    User git
Host vps homelab-dell
    User ubuntu
`
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(sshConfig), 0o600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}

	cp, ts, _ := newCustomTestServer(t, controlplane.Config{
		ListenAddr: "0.0.0.0:8090",
	})
	cp.SetDiscoveryHooksForTest(
		func(ctx context.Context) (string, string) { return "", "" },
		func(excludeIP string) []string { return nil },
		func() bool { return true },
		func() string { return sshDir },
	)

	resp := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/server/info", nil, nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/server/info = %d, want 200", resp.StatusCode)
	}

	var info controlplane.ServerInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode ServerInfo: %v", err)
	}
	if len(info.SSHHosts) != 2 || info.SSHHosts[0] != "vps" || info.SSHHosts[1] != "homelab-dell" {
		t.Fatalf("ssh_hosts = %v, want [vps homelab-dell] (all well-known git hosts must be excluded)", info.SSHHosts)
	}
}

func TestNodeEnrollmentPerNodeAuthAndRevocation(t *testing.T) {
	cp, ts, st := newCustomTestServer(t, controlplane.Config{
		NodeToken: "", // Zero static shared node token — rely strictly on per-node enrolled credentials!
		AuthToken: "op-secret",
	})
	opHeaders := map[string]string{"Authorization": "Bearer op-secret"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Unauthenticated /ws/node must be rejected with 401 when no AllowUnauthNodes.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/node"
	if _, respBad, err := websocket.Dial(ctx, wsURL, nil); err == nil {
		t.Fatal("expected unauthenticated /ws/node to be rejected")
	} else if respBad != nil && respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /ws/node status = %d, want 401", respBad.StatusCode)
	}

	// 2. Operator creates an enrollment token.
	rCreate := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/enrollments", map[string]any{
		"node_name":       "Homelab Dell",
		"tags":            []string{"homelab", "kvm"},
		"server_http_url": ts.URL,
		"pool_size_gb":    80,
		"skip_base_image": true,
	}, opHeaders, nil)
	if rCreate.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(rCreate.Body)
		rCreate.Body.Close()
		t.Fatalf("POST /api/v1/nodes/enrollments = %d: %s", rCreate.StatusCode, body)
	}
	var enrResp struct {
		ID             string    `json:"id"`
		Token          string    `json:"token"`
		NodeName       string    `json:"node_name"`
		Tags           []string  `json:"tags"`
		ServerHTTPURL  string    `json:"server_http_url"`
		ServerWSURL    string    `json:"server_ws_url"`
		ExpiresAt      time.Time `json:"expires_at"`
		InstallCommand string    `json:"install_command"`
	}
	if err := json.NewDecoder(rCreate.Body).Decode(&enrResp); err != nil {
		t.Fatalf("decode enrollment response: %v", err)
	}
	rCreate.Body.Close()

	if !strings.HasPrefix(enrResp.Token, "litchi_join_") || len(enrResp.Token) != len("litchi_join_")+32 {
		t.Fatalf("unexpected join token format: %q", enrResp.Token)
	}
	if !strings.HasSuffix(enrResp.ServerWSURL, "/ws/node") {
		t.Fatalf("unexpected server_ws_url: %q", enrResp.ServerWSURL)
	}
	for _, want := range []string{
		"curl -fsSL " + ts.URL + "/install/node.sh | sudo bash -s --",
		"--server " + ts.URL,
		"--join-token " + enrResp.Token,
		"--name 'Homelab Dell'",
		"--tags homelab,kvm",
		"--pool-size 80GiB",
		"--skip-base-image",
	} {
		if !strings.Contains(enrResp.InstallCommand, want) {
			t.Fatalf("install_command missing %q: %s", want, enrResp.InstallCommand)
		}
	}

	// 3. GET /api/v1/nodes/enrollments MUST NOT leak raw token or token_hash.
	rList := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes/enrollments", nil, opHeaders, nil)
	listRaw, _ := io.ReadAll(rList.Body)
	rList.Body.Close()
	if rList.StatusCode != http.StatusOK {
		t.Fatalf("GET /enrollments = %d", rList.StatusCode)
	}
	if strings.Contains(string(listRaw), enrResp.Token) || strings.Contains(string(listRaw), "token_hash") {
		t.Fatalf("SECURITY VIOLATION: enrollment list leaked token or token_hash: %s", string(listRaw))
	}

	// 4. Unauthenticated POST /api/v1/nodes/enroll consumes join_token and mints per-node token.
	rEnroll := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/enroll", map[string]any{
		"join_token": enrResp.Token,
		"hostname":   "dell-box",
	}, nil, nil)
	if rEnroll.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(rEnroll.Body)
		rEnroll.Body.Close()
		t.Fatalf("POST /api/v1/nodes/enroll = %d: %s", rEnroll.StatusCode, body)
	}
	var enrolled struct {
		NodeID    string   `json:"node_id"`
		NodeName  string   `json:"node_name"`
		NodeToken string   `json:"node_token"`
		Tags      []string `json:"tags"`
	}
	if err := json.NewDecoder(rEnroll.Body).Decode(&enrolled); err != nil {
		t.Fatalf("decode enroll response: %v", err)
	}
	rEnroll.Body.Close()

	if enrolled.NodeID != "homelab-dell" || enrolled.NodeName != "Homelab Dell" {
		t.Fatalf("unexpected enrolled node identity: %+v", enrolled)
	}
	if !strings.HasPrefix(enrolled.NodeToken, "litchi_node_") || len(enrolled.NodeToken) != len("litchi_node_")+48 {
		t.Fatalf("unexpected node token format: %q", enrolled.NodeToken)
	}

	// 5. Replaying the same join_token must fail with 401.
	rReplay := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/enroll", map[string]any{
		"join_token": enrResp.Token,
		"hostname":   "attacker",
	}, nil, nil)
	rReplay.Body.Close()
	if rReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed join token status = %d, want 401", rReplay.StatusCode)
	}

	// 6. Connect node over /ws/node with its per-node token.
	sn := connectSimNode(t, ts.URL, enrolled.NodeToken, nil)

	// Spoofing another node_id must be rejected.
	var spoofRes protocol.NodeRegisterResult
	if err := sn.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "some-other-node",
		Name:   "Spoofed",
	}, &spoofRes); err == nil {
		t.Fatal("expected node_id impersonation to fail")
	}

	// Registering with its own node_id succeeds.
	var regRes protocol.NodeRegisterResult
	if err := sn.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: enrolled.NodeID,
		Name:   enrolled.NodeName,
		Tags:   enrolled.Tags,
		Capabilities: protocol.NodeCapabilities{
			Driver:         "incus",
			Arch:           "amd64",
			Version:        "v0.1.0",
			BaseImageReady: true,
			BaseImageName:  "litchi-base-vm",
		},
	}, &regRes); err != nil {
		t.Fatalf("register enrolled node: %v", err)
	}
	if !regRes.Accepted || !cp.Hub().IsNodeOnline(enrolled.NodeID) {
		t.Fatalf("expected node %s to be online", enrolled.NodeID)
	}

	// 7. Create an active session on this node -> DELETE without ?force=true must return 409 and NOT disconnect!
	if err := st.CreateSession(ctx, store.Session{
		ID:            "sess-block-del",
		NodeID:        enrolled.NodeID,
		Prompt:        "running job",
		DefaultBranch: "main",
		BranchName:    "litchi/blk",
		CLIAdapter:    "claude-code",
		RuntimeType:   "vm",
		State:         protocol.StateRunning,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rDelConflict := doJSONReq(t, http.MethodDelete, ts.URL+"/api/v1/nodes/"+enrolled.NodeID, nil, opHeaders, nil)
	rDelConflict.Body.Close()
	if rDelConflict.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE node with active session = %d, want 409", rDelConflict.StatusCode)
	}
	if !cp.Hub().IsNodeOnline(enrolled.NodeID) {
		t.Fatal("node should still be online after 409 rejection")
	}

	// 8. DELETE with ?force=true revokes credential, disconnects active tunnel, and removes node.
	rDelForce := doJSONReq(t, http.MethodDelete, ts.URL+"/api/v1/nodes/"+enrolled.NodeID+"?force=true", nil, opHeaders, nil)
	rDelForce.Body.Close()
	if rDelForce.StatusCode != http.StatusOK {
		t.Fatalf("DELETE node ?force=true = %d, want 200", rDelForce.StatusCode)
	}
	if cp.Hub().IsNodeOnline(enrolled.NodeID) {
		t.Fatal("expected node to be disconnected immediately on DELETE")
	}

	// Active simNode loop should exit promptly because server closed yamux.
	select {
	case <-sn.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revoked node tunnel to close")
	}
	sn.Close()

	// Reconnecting with the revoked per-node token must be rejected with 401!
	_, respRevoked, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + enrolled.NodeToken}},
	})
	if err == nil {
		t.Fatal("expected revoked node token to fail /ws/node dial")
	}
	if respRevoked != nil && respRevoked.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked node token status = %d, want 401", respRevoked.StatusCode)
	}
}

func TestNodeRemoteUpdateRPCs(t *testing.T) {
	_, ts, _ := newCustomTestServer(t, controlplane.Config{
		NodeToken: "upd-tok",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sn := connectSimNode(t, ts.URL, "upd-tok", nil)
	defer sn.Close()

	var (
		mu              sync.Mutex
		gotSelfUpdate   protocol.NodeSelfUpdateParams
		gotBaseImgParam protocol.NodeUpdateBaseImageParams
	)
	sn.rpc.Handle("node.self_update", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.NodeSelfUpdateParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		gotSelfUpdate = p
		mu.Unlock()
		return protocol.NodeActionResponse{OK: true, Message: "Updated to " + p.Version + ", restarting"}, nil
	})
	sn.rpc.Handle("node.update_base_image", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.NodeUpdateBaseImageParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		gotBaseImgParam = p
		mu.Unlock()
		return protocol.NodeActionResponse{OK: true, Message: "Base image update started"}, nil
	})

	if err := sn.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "upd-node",
		Name:   "Upd Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rUpd := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/upd-node/update", map[string]any{
		"version": "v0.2.0",
	}, nil, nil)
	var updRes protocol.NodeActionResponse
	if err := json.NewDecoder(rUpd.Body).Decode(&updRes); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	rUpd.Body.Close()
	if rUpd.StatusCode != http.StatusOK || !updRes.OK || !strings.Contains(updRes.Message, "v0.2.0") {
		t.Fatalf("unexpected update response: status=%d res=%+v", rUpd.StatusCode, updRes)
	}

	rImg := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/upd-node/update-base-image", map[string]any{
		"rebuild_locally": true,
		"version":         "v0.2.0",
	}, nil, nil)
	var imgRes protocol.NodeActionResponse
	if err := json.NewDecoder(rImg.Body).Decode(&imgRes); err != nil {
		t.Fatalf("decode update-base-image response: %v", err)
	}
	rImg.Body.Close()
	if rImg.StatusCode != http.StatusOK || !imgRes.OK {
		t.Fatalf("unexpected update-base-image response: status=%d res=%+v", rImg.StatusCode, imgRes)
	}

	mu.Lock()
	if gotSelfUpdate.Version != "v0.2.0" || !gotBaseImgParam.RebuildLocally || gotBaseImgParam.Version != "v0.2.0" {
		mu.Unlock()
		t.Fatalf("unexpected RPC params: self=%+v base=%+v", gotSelfUpdate, gotBaseImgParam)
	}
	mu.Unlock()

	// Offline node returns 503.
	rOff := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/missing-node/update", map[string]any{}, nil, nil)
	rOff.Body.Close()
	if rOff.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("offline node update status = %d, want 503", rOff.StatusCode)
	}
}

func TestSSHProvisionerValidationRedactionStreamingAndOnlinePoll(t *testing.T) {
	cp, ts, _ := newCustomTestServer(t, controlplane.Config{
		AuthToken: "op-ssh-tok",
	})
	opHeaders := map[string]string{"Authorization": "Bearer op-ssh-tok"}

	// 1. Validate dangerous host/user/port inputs are rejected with 400.
	for _, bad := range []map[string]any{
		{"host": "", "server_http_url": ts.URL},
		{"host": "-oProxyCommand=id", "server_http_url": ts.URL},
		{"host": "box;rm -rf /", "server_http_url": ts.URL},
		{"host": "box with space", "server_http_url": ts.URL},
		{"host": "good-host", "user": "-evil", "server_http_url": ts.URL},
		{"host": "good-host", "port": 70000, "server_http_url": ts.URL},
		{"host": "good-host", "sudo_password": "pw\ninjected", "server_http_url": ts.URL},
	} {
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/provision-ssh", bad, opHeaders, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad request %+v, got %d", bad, r.StatusCode)
		}
	}

	const sudoSecret = "UltraSecretSudoPass!99"
	joinTokRe := regexp.MustCompile(`litchi_join_[0-9a-f]+`)

	var (
		capturedMu    sync.Mutex
		capturedArgs  []string
		capturedStdin string
		capturedToken string
		simNodesMu    sync.Mutex
		simNodes      []*simNode
	)
	t.Cleanup(func() {
		simNodesMu.Lock()
		for _, n := range simNodes {
			n.Close()
		}
		simNodesMu.Unlock()
	})

	cp.SetSSHProvisionerForTest(func(ctx context.Context, args []string, stdin io.Reader, outWriter io.Writer) error {
		rawIn, _ := io.ReadAll(stdin)
		joinedArgs := strings.Join(args, " ")
		tok := joinTokRe.FindString(joinedArgs)

		capturedMu.Lock()
		capturedArgs = append([]string(nil), args...)
		capturedStdin = string(rawIn)
		capturedToken = tok
		capturedMu.Unlock()

		_, _ = io.WriteString(outWriter, "==> [step:preflight] Checking Linux host\n")
		_, _ = io.WriteString(outWriter, "==> [step:incus] Configuring Incus pool\n")
		// Simulate accidental echoing of secrets to prove scrubber catches BOTH!
		_, _ = io.WriteString(outWriter, "debug leak: pw="+sudoSecret+" token="+tok+"\n")
		_, _ = io.WriteString(outWriter, "==> [step:binaries] Installing litchi-node\n")
		_, _ = io.WriteString(outWriter, "==> [step:enroll] Enrolling node\n")

		// Perform real POST /api/v1/nodes/enroll + connect simNode just like the real host!
		rEnr := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/enroll", map[string]any{
			"join_token": tok,
			"node_name":  "Homelab SSH",
			"hostname":   "homelab-ssh",
			"tags":       []string{"homelab", "kvm"},
		}, nil, nil)
		var enrolled struct {
			NodeID    string   `json:"node_id"`
			NodeName  string   `json:"node_name"`
			NodeToken string   `json:"node_token"`
			Tags      []string `json:"tags"`
		}
		_ = json.NewDecoder(rEnr.Body).Decode(&enrolled)
		rEnr.Body.Close()

		// Also simulate accidental node token echo to verify regex redaction.
		_, _ = io.WriteString(outWriter, "node credential check "+enrolled.NodeToken+"\n")

		sn := connectSimNode(t, ts.URL, enrolled.NodeToken, nil)
		simNodesMu.Lock()
		simNodes = append(simNodes, sn)
		simNodesMu.Unlock()

		regCtx, regCancel := context.WithTimeout(ctx, 5*time.Second)
		defer regCancel()
		if err := sn.rpc.Call(regCtx, "server.node.register", protocol.NodeRegisterParams{
			NodeID: enrolled.NodeID,
			Name:   enrolled.NodeName,
			Tags:   enrolled.Tags,
		}, nil); err != nil {
			return err
		}

		_, _ = io.WriteString(outWriter, "==> [step:done] Node installed and connected.\n")
		return nil
	}, 5*time.Second, 50*time.Millisecond)

	// 2. Start SSH provisioning job.
	rStart := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/nodes/provision-ssh", map[string]any{
		"host":            "homelab.local",
		"user":            "admin",
		"port":            2222,
		"identity_file":   "/tmp/test_id_ed25519",
		"sudo_password":   sudoSecret,
		"node_name":       "Homelab SSH",
		"tags":            []string{"homelab", "kvm"},
		"server_http_url": ts.URL,
		"pool_size_gb":    60,
		"skip_base_image": true,
	}, opHeaders, nil)
	if rStart.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(rStart.Body)
		rStart.Body.Close()
		t.Fatalf("POST /provision-ssh = %d: %s", rStart.StatusCode, body)
	}
	var startRes struct {
		JobID        string `json:"job_id"`
		EnrollmentID string `json:"enrollment_id"`
		Status       string `json:"status"`
		Step         string `json:"step"`
	}
	if err := json.NewDecoder(rStart.Body).Decode(&startRes); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	rStart.Body.Close()
	if !strings.HasPrefix(startRes.JobID, "prov_") || startRes.EnrollmentID == "" {
		t.Fatalf("unexpected start response: %+v", startRes)
	}

	// 3. Stream SSE using ?token= query param (verifying EventSource auth support).
	rUnauthStream := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes/provision-ssh/"+startRes.JobID+"/stream", nil, nil, nil)
	rUnauthStream.Body.Close()
	if rUnauthStream.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth SSE stream = %d, want 401", rUnauthStream.StatusCode)
	}

	sseResp := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes/provision-ssh/"+startRes.JobID+"/stream?token=op-ssh-tok", nil, nil, nil)
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE stream status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	var sseBody strings.Builder
	scanner := bufio.NewScanner(sseResp.Body)
	for scanner.Scan() {
		sseBody.WriteString(scanner.Text())
		sseBody.WriteByte('\n')
	}
	sseText := sseBody.String()

	// 4. Inspect snapshot endpoint after completion.
	rSnap := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes/provision-ssh/"+startRes.JobID, nil, opHeaders, nil)
	defer rSnap.Body.Close()
	var snap controlplane.SSHProvisionJobSnapshot
	if err := json.NewDecoder(rSnap.Body).Decode(&snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}

	if snap.Status != "succeeded" || snap.Step != "done" || snap.NodeID != "homelab-ssh" {
		t.Fatalf("unexpected final job snapshot: %+v", snap)
	}

	// 5. Verify SSH command safety & stdin format.
	capturedMu.Lock()
	argsStr := strings.Join(capturedArgs, " ")
	stdinStr := capturedStdin
	rawJoinTok := capturedToken
	capturedMu.Unlock()

	if strings.Contains(argsStr, sudoSecret) {
		t.Fatalf("SECURITY VIOLATION: sudo_password placed in SSH argv: %s", argsStr)
	}
	if !strings.Contains(argsStr, "StrictHostKeyChecking=accept-new") || !strings.Contains(argsStr, "-p 2222") || !strings.Contains(argsStr, "-i /tmp/test_id_ed25519") || !strings.Contains(argsStr, "-- admin@homelab.local") || !strings.Contains(argsStr, "sudo -S") {
		t.Fatalf("unexpected SSH args: %s", argsStr)
	}
	if !strings.HasPrefix(stdinStr, sudoSecret+"\n#!") {
		t.Fatalf("expected stdin to start with sudo password line followed by install script, got prefix %q", stdinStr[:min(len(stdinStr), 40)])
	}

	// 6. Verify ZERO secret leakage in BOTH SSE stream and snapshot logs!
	allLogs := strings.Join(snap.Logs, "\n")
	for _, corpus := range []struct {
		name string
		text string
	}{
		{"snapshot logs", allLogs},
		{"SSE stream", sseText},
	} {
		if strings.Contains(corpus.text, sudoSecret) {
			t.Fatalf("SECURITY VIOLATION: sudo password leaked into %s", corpus.name)
		}
		if rawJoinTok != "" && strings.Contains(corpus.text, rawJoinTok) {
			t.Fatalf("SECURITY VIOLATION: join token leaked into %s", corpus.name)
		}
		if strings.Contains(corpus.text, "litchi_node_") {
			t.Fatalf("SECURITY VIOLATION: node token leaked into %s", corpus.name)
		}
		if !strings.Contains(corpus.text, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in %s", corpus.name)
		}
	}
	if !strings.Contains(sseText, "event: log") || !strings.Contains(sseText, "event: status") {
		t.Fatalf("expected SSE log and status events, got:\n%s", sseText)
	}
}
