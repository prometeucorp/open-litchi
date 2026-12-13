package hub

import (
	"context"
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
