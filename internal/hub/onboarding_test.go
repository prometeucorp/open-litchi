package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestNodeEnrollmentAndActiveEnvDeleteGuard(t *testing.T) {
	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "op-secret"
		c.NodeToken = "" // Require per-node credentials only.
	})
	auth := map[string]string{"Authorization": "Bearer op-secret"}

	// 1. Create single-use enrollment.
	enrResp := env.doJSON(http.MethodPost, "/api/v1/nodes/enrollments", map[string]any{
		"node_name":       "homelab-1",
		"tags":            []string{"gpu", "incus"},
		"server_http_url": env.server.URL,
	}, auth)
	if enrResp.StatusCode != http.StatusCreated {
		t.Fatalf("create enrollment status=%d", enrResp.StatusCode)
	}
	var createdEnr createEnrollmentResponse
	decodeRespJSON(t, enrResp, &createdEnr)
	if !strings.HasPrefix(createdEnr.Token, "litchi_join_") {
		t.Fatalf("unexpected join token: %q", createdEnr.Token)
	}

	// 2. Redeem join token once -> receives per-node credential.
	redeemResp := env.doJSON(http.MethodPost, "/api/v1/nodes/enroll", map[string]any{
		"join_token": createdEnr.Token,
		"hostname":   "homelab-box",
	}, nil)
	if redeemResp.StatusCode != http.StatusOK {
		t.Fatalf("enroll node status=%d", redeemResp.StatusCode)
	}
	var enrolled enrollNodeResponse
	decodeRespJSON(t, redeemResp, &enrolled)
	if enrolled.NodeID != "homelab-1" || !strings.HasPrefix(enrolled.NodeToken, "litchi_node_") {
		t.Fatalf("unexpected enroll response: %+v", enrolled)
	}

	// 3. Replaying the same join token MUST fail with 401.
	replayResp := env.doJSON(http.MethodPost, "/api/v1/nodes/enroll", map[string]any{
		"join_token": createdEnr.Token,
	}, nil)
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on join token replay, got %d", replayResp.StatusCode)
	}
	replayResp.Body.Close()

	// 4. Connect node over /ws/node using its enrolled per-node credential.
	env.connectFakeNode(enrolled.NodeID, enrolled.NodeName, enrolled.Tags, protocol.NodeCapabilities{
		Driver:       "incus",
		Provider:     "incus",
		MemoryFreeMB: 8192,
	}, enrolled.NodeToken)

	// 5. Create an active environment on homelab-1 -> DELETE /api/v1/nodes/{id} MUST return 409!
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Node Guard Env",
		"node_id":    enrolled.NodeID,
		"wait_ready": true,
	}, auth)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	cResp.Body.Close()

	delBlocked := env.doJSON(http.MethodDelete, "/api/v1/nodes/"+enrolled.NodeID, nil, auth)
	if delBlocked.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting node with active env, got %d", delBlocked.StatusCode)
	}
	delBlocked.Body.Close()

	// 6. Force delete revokes credential and disconnects the node tunnel.
	delForce := env.doJSON(http.MethodDelete, "/api/v1/nodes/"+enrolled.NodeID+"?force=true", nil, auth)
	if delForce.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 force deleting node, got %d", delForce.StatusCode)
	}
	delForce.Body.Close()

	waitUntil(t, 2*time.Second, func() bool {
		return !env.hub.NodeHub().IsNodeOnline(enrolled.NodeID)
	}, "node disconnected after force delete")

	// Revoked per-node credential MUST fail to reconnect on /ws/node.
	wsURL := "ws" + strings.TrimPrefix(env.server.URL, "http") + "/ws/node"
	_, resp, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + enrolled.NodeToken}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 reconnecting with revoked node token, err=%v resp=%v", err, resp)
	}
}

func TestUnifiedNodeUpdateChainsDaemonAndBaseImage(t *testing.T) {
	env := newTestHub(t, nil)

	// 1. Both daemon and VM base image are on v0.3.0; target is v0.3.2.
	fn1 := env.connectFakeNode("vps-1", "vps", []string{"homelab"}, protocol.NodeCapabilities{
		Driver:           "incus",
		Provider:         "incus",
		ProviderKind:     "self_hosted",
		Version:          "v0.3.0",
		BaseImageReady:   true,
		BaseImageVersion: "v0.3.0",
		MemoryFreeMB:     8192,
	}, "")

	selfUpdateCh := make(chan protocol.NodeSelfUpdateParams, 1)
	fn1.rpc.Handle(protocol.RPCNodeSelfUpdate, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.NodeSelfUpdateParams
		_ = json.Unmarshal(raw, &p)
		selfUpdateCh <- p
		return protocol.NodeActionResponse{OK: true, Message: "Updated to " + p.Version + ", restarting"}, nil
	})

	uResp := env.doJSON(http.MethodPost, "/api/v1/nodes/vps-1/update", map[string]any{
		"version": "v0.3.2",
	}, nil)
	if uResp.StatusCode != http.StatusOK {
		t.Fatalf("unified update status=%d", uResp.StatusCode)
	}
	var res nodeUpdateResponse
	decodeRespJSON(t, uResp, &res)
	if !res.OK || !res.DaemonRestarting || !res.BaseImageQueued || res.BaseImageStarted {
		t.Fatalf("expected daemon_restarting=true base_image_queued=true, got %+v", res)
	}
	select {
	case p := <-selfUpdateCh:
		if p.Version != "v0.3.2" {
			t.Fatalf("expected self_update version v0.3.2, got %q", p.Version)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for node.self_update RPC")
	}

	// Simulate daemon restart and reconnect on v0.3.2 with base image still on v0.3.0.
	fn1.close()
	waitUntil(t, 2*time.Second, func() bool {
		return !env.hub.NodeHub().IsNodeOnline("vps-1")
	}, "vps-1 disconnect before restart")

	fn2 := env.connectFakeNode("vps-1", "vps", []string{"homelab"}, protocol.NodeCapabilities{
		Driver:           "incus",
		Provider:         "incus",
		ProviderKind:     "self_hosted",
		Version:          "v0.3.2",
		BaseImageReady:   true,
		BaseImageVersion: "v0.3.0",
		MemoryFreeMB:     8192,
	}, "")

	// Hub MUST automatically trigger node.update_base_image upon reconnect!
	waitUntil(t, 2*time.Second, func() bool {
		fn2.mu.Lock()
		defer fn2.mu.Unlock()
		return len(fn2.baseImgUpdates) == 1
	}, "chained node.update_base_image after daemon reconnect")

	fn2.mu.Lock()
	chained := fn2.baseImgUpdates[0]
	fn2.mu.Unlock()
	if chained.Version != "v0.3.2" || chained.RebuildLocally {
		t.Fatalf("unexpected chained base image update params: %+v", chained)
	}

	// 2. Daemon already on v0.3.2, only VM image outdated -> skips daemon restart & starts base image directly.
	directImgCh := make(chan protocol.NodeUpdateBaseImageParams, 1)
	selfCalled := false
	fn2.rpc.Handle(protocol.RPCNodeSelfUpdate, func(ctx context.Context, raw json.RawMessage) (any, error) {
		selfCalled = true
		return protocol.NodeActionResponse{OK: true, Message: "restarting"}, nil
	})
	fn2.rpc.Handle(protocol.RPCNodeUpdateBaseImage, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.NodeUpdateBaseImageParams
		_ = json.Unmarshal(raw, &p)
		directImgCh <- p
		return protocol.NodeActionResponse{OK: true, Message: "Base image update started"}, nil
	})

	u2Resp := env.doJSON(http.MethodPost, "/api/v1/nodes/vps-1/update", map[string]any{
		"version": "v0.3.2",
	}, nil)
	if u2Resp.StatusCode != http.StatusOK {
		t.Fatalf("image-only unified update status=%d", u2Resp.StatusCode)
	}
	var res2 nodeUpdateResponse
	decodeRespJSON(t, u2Resp, &res2)
	if !res2.OK || res2.DaemonRestarting || !res2.BaseImageStarted {
		t.Fatalf("expected base_image_started=true daemon_restarting=false, got %+v", res2)
	}
	if selfCalled {
		t.Fatal("daemon self_update must NOT be called when daemon already matches target version")
	}
	select {
	case p := <-directImgCh:
		if p.Version != "v0.3.2" || p.RebuildLocally {
			t.Fatalf("unexpected direct base image params: %+v", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for direct node.update_base_image RPC")
	}
}
