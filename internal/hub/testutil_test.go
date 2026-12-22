package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

type testHubEnv struct {
	t      *testing.T
	store  *store.Store
	hub    *Hub
	server *httptest.Server
}

func newTestHub(t *testing.T, cfgMut func(*Config)) *testHubEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	cfg := Config{
		Store:             st,
		NodeToken:         "node-secret",
		AuthToken:         "",
		IdleSweepInterval: -1,
	}
	if cfgMut != nil {
		cfgMut(&cfg)
	}
	h := New(cfg)
	h.discovery = discoveryHooks{
		detectTailscale:       func(ctx context.Context) (string, string) { return "", "" },
		detectLANIPs:          func(excludeIP string) []string { return nil },
		lookPathSSH:           func() bool { return true },
		sshDir:                func() string { return "" },
		detectLocalGit:        func(ctx context.Context) (string, string) { return "", "" },
		detectLocalGitSigning: func(ctx context.Context) localGitSigningConfig { return localGitSigningConfig{} },
		detectGitHubCLI:       func(ctx context.Context) (ghUserPayload, error) { return ghUserPayload{}, io.EOF },
		fetchGitHubUser:       func(ctx context.Context, token string) (ghUserPayload, error) { return ghUserPayload{}, io.EOF },
	}
	ts := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = h.Close()
		_ = st.Close()
	})
	return &testHubEnv{
		t:      t,
		store:  st,
		hub:    h,
		server: ts,
	}
}

func (e *testHubEnv) doJSON(method, path string, body any, headers map[string]string) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.server.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func decodeRespJSON(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", string(raw), err)
	}
}

type fakeNode struct {
	t              *testing.T
	nodeID         string
	ymx            *yamux.Session
	rpc            *protocol.RPCConn
	cancel         context.CancelFunc
	done           chan struct{}
	mu             sync.Mutex
	onTCP          func(hdr protocol.StreamHeader, conn net.Conn)
	onPTY          func(hdr protocol.StreamHeader, conn net.Conn)
	creates        []protocol.EnvCreateParams
	resumes        []protocol.EnvResumeParams
	snaps          []protocol.SnapshotBuildParams
	baseImgUpdates []protocol.NodeUpdateBaseImageParams
}

func (e *testHubEnv) connectFakeNode(
	nodeID, name string,
	tags []string,
	caps protocol.NodeCapabilities,
	token string,
) *fakeNode {
	e.t.Helper()
	if token == "" {
		token = e.hub.cfg.NodeToken
	}

	ctx, cancel := context.WithCancel(context.Background())
	wsURL := "ws" + strings.TrimPrefix(e.server.URL, "http") + "/ws/node"
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		cancel()
		e.t.Fatalf("dial /ws/node: %v", err)
	}
	netConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	ymx, err := yamux.Client(netConn, protocol.YamuxConfig())
	if err != nil {
		cancel()
		_ = netConn.Close()
		e.t.Fatalf("yamux client: %v", err)
	}
	rpcStream, err := ymx.OpenStream()
	if err != nil {
		cancel()
		_ = ymx.Close()
		e.t.Fatalf("open rpc stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		cancel()
		_ = ymx.Close()
		e.t.Fatalf("write rpc header: %v", err)
	}

	rpc := protocol.NewRPCConn(rpcStream)
	fn := &fakeNode{
		t:      e.t,
		nodeID: nodeID,
		ymx:    ymx,
		rpc:    rpc,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	// Default L1 RPC handlers on fake node.
	rpc.Handle(protocol.RPCNodeEnvCreate, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.EnvCreateParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		fn.mu.Lock()
		fn.creates = append(fn.creates, p)
		fn.mu.Unlock()
		return protocol.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeHostKey_" + p.EnvID,
			Services: []protocol.VMServiceStatus{
				{Name: "web", Port: 3000, Preview: true, Status: "healthy", Ready: true},
			},
		}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvHibernate, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvStop, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.EnvResumeParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		fn.mu.Lock()
		fn.resumes = append(fn.resumes, p)
		fn.mu.Unlock()
		return protocol.EnvResumeResult{
			OK:               true,
			InstanceName:     p.InstanceName,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeHostKey_" + p.EnvID,
		}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvDestroy, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvServices, func(ctx context.Context, params json.RawMessage) (any, error) {
		return protocol.EnvServicesResult{
			Services: []protocol.VMServiceStatus{
				{Name: "web", Port: 3000, Preview: true, Status: "healthy", Ready: true},
			},
		}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvServiceRestart, func(ctx context.Context, params json.RawMessage) (any, error) {
		return protocol.EnvServicesResult{
			Services: []protocol.VMServiceStatus{
				{Name: "web", Port: 3000, Preview: true, Status: "healthy", Ready: true},
			},
		}, nil
	})
	rpc.Handle(protocol.RPCNodeEnvSSHKeys, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.EnvSSHKeysParams
		_ = json.Unmarshal(params, &p)
		return protocol.EnvSSHKeysResult{
			OK:               true,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeHostKey_" + p.EnvID,
			Count:            len(p.AuthorizedKeys),
		}, nil
	})
	rpc.Handle(protocol.RPCNodeSnapshotBuild, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.SnapshotBuildParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		fn.mu.Lock()
		fn.snaps = append(fn.snaps, p)
		fn.mu.Unlock()
		return protocol.SnapshotBuildResult{
			DriverSnapshotRef: "litchi-snap-" + p.SnapshotID[:8],
			IncusSourceName:   "litchi-snap-" + p.SnapshotID[:8],
			BaseCommitSHA:     "abc123def",
			RepoCommits:       map[string]string{"api": "111aaa", "web": "222bbb"},
			SizeBytes:         4096,
		}, nil
	})
	rpc.Handle(protocol.RPCNodeSnapshotDelete, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(protocol.RPCNodeUpdateBaseImage, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.NodeUpdateBaseImageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.baseImgUpdates = append(fn.baseImgUpdates, p)
		fn.mu.Unlock()
		return protocol.NodeActionResponse{OK: true, Message: "Base image update started"}, nil
	})

	go func() {
		defer close(fn.done)
		_ = rpc.Serve()
	}()

	// Accept inbound server->node streams (StreamTCPDial / StreamPTY).
	go func() {
		for {
			st, aErr := ymx.AcceptStream()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				sh, rErr := protocol.ReadStreamHeader(conn)
				if rErr != nil {
					_ = conn.Close()
					return
				}
				fn.mu.Lock()
				tcpHandler := fn.onTCP
				ptyHandler := fn.onPTY
				fn.mu.Unlock()
				switch sh.Kind {
				case protocol.StreamTCPDial:
					if tcpHandler != nil {
						tcpHandler(sh, conn)
						return
					}
				case protocol.StreamPTY:
					if ptyHandler != nil {
						ptyHandler(sh, conn)
						return
					}
				}
				_ = conn.Close()
			}(st)
		}
	}()

	regCtx, regCancel := context.WithTimeout(ctx, 5*time.Second)
	defer regCancel()
	var regRes protocol.NodeRegisterResult
	if err := rpc.Call(regCtx, protocol.RPCServerNodeRegister, protocol.NodeRegisterParams{
		NodeID:       nodeID,
		Name:         name,
		Tags:         tags,
		Capabilities: caps,
	}, &regRes); err != nil {
		cancel()
		_ = ymx.Close()
		e.t.Fatalf("register node %s: %v", nodeID, err)
	}
	if !regRes.Accepted {
		e.t.Fatalf("node %s register not accepted", nodeID)
	}

	e.t.Cleanup(func() {
		fn.close()
	})
	return fn
}

func (f *fakeNode) close() {
	f.cancel()
	_ = f.rpc.Close()
	_ = f.ymx.Close()
	<-f.done
}

func waitUntil(t *testing.T, timeout time.Duration, check func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}
