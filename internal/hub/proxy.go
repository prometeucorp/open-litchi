package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const tcpActivityTouchInterval = 30 * time.Second

// OpenEnvTCP opens a raw TCP loopback stream to 127.0.0.1:<port> inside envID
// over its node yamux tunnel. Used internally by Layer 1 and exposed to Layer 2
// plugins (such as VNC browser takeover on port 5900). Active streams are
// refcounted so the idle hibernation sweeper never hibernates an environment
// while a stream is open.
func (h *Hub) OpenEnvTCP(ctx context.Context, envID string, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d", port)
	}
	if protocol.IsBlockedTCPDialPort(port) {
		return nil, fmt.Errorf("port %d is blocked", port)
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.State == protocol.EnvStateHibernated {
		return nil, &envOpError{
			status: http.StatusConflict,
			body: APIErrorBody{
				Error: "environment is hibernated",
				Code:  "environment_hibernated",
				State: string(env.State),
			},
		}
	}
	if env.State != protocol.EnvStateRunning {
		return nil, &envOpError{
			status: http.StatusConflict,
			body: APIErrorBody{
				Error: fmt.Sprintf("environment is not running (state=%s)", env.State),
				Code:  "environment_not_running",
				State: string(env.State),
			},
		}
	}
	if env.NodeID == "" {
		return nil, fmt.Errorf("%w: environment has no assigned node", ErrNodeOffline)
	}

	stream, err := h.nodeHub.OpenNodeStream(env.NodeID, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		EnvID:  env.ID,
		Target: fmt.Sprintf("127.0.0.1:%d", port),
	})
	if err != nil {
		return nil, err
	}

	h.incActiveStream(env.ID)
	return &trackedEnvConn{
		Conn:  stream,
		hub:   h,
		envID: env.ID,
	}, nil
}

type trackedEnvConn struct {
	net.Conn
	hub   *Hub
	envID string
	once  sync.Once
}

func (c *trackedEnvConn) Close() error {
	c.once.Do(func() {
		c.hub.decActiveStream(c.envID)
	})
	return c.Conn.Close()
}

// handleEnvironmentEventsWS streams real-time L1 environment snapshots, previews,
// services, and logs over GET /ws/v1/environments/{id}/events?after_seq=N.
func (h *Hub) handleEnvironmentEventsWS(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	wsCtx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	// Subscribe BEFORE loading initial state so no live updates are missed.
	ch, unsub := h.broker.Subscribe(env.ID)
	defer unsub()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, rErr := ws.Read(wsCtx); rErr != nil {
				cancel()
				return
			}
		}
	}()

	writeEnvelope := func(msg EnvStreamEnvelope) error {
		b, mErr := json.Marshal(msg)
		if mErr != nil {
			return mErr
		}
		wCtx, wCancel := context.WithTimeout(wsCtx, 10*time.Second)
		defer wCancel()
		return ws.Write(wCtx, websocket.MessageText, b)
	}

	// Send initial environment snapshot.
	if fresh, gErr := h.store.GetEnvironment(wsCtx, env.ID); gErr == nil {
		envResp := h.buildEnvironmentResponse(wsCtx, fresh, r)
		if err := writeEnvelope(EnvStreamEnvelope{Kind: "environment", Environment: &envResp}); err != nil {
			return
		}
		if afterSeq == 0 {
			for i := range envResp.Previews {
				pv := envResp.Previews[i]
				if err := writeEnvelope(EnvStreamEnvelope{Kind: "preview", Preview: &pv}); err != nil {
					return
				}
			}
		}
	}

	seenSeqs := make(map[int64]struct{})
	if events, lErr := h.store.ListEnvironmentEvents(wsCtx, env.ID, afterSeq); lErr == nil {
		for i := range events {
			ev := events[i]
			seenSeqs[ev.Seq] = struct{}{}
			kind := "event"
			if ev.Type == protocol.EnvEventLog {
				kind = "log"
			}
			if err := writeEnvelope(EnvStreamEnvelope{Kind: kind, Event: &ev}); err != nil {
				return
			}
		}
	}

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-wsCtx.Done():
			return
		case <-readDone:
			return
		case <-pingTicker.C:
			pCtx, pCancel := context.WithTimeout(wsCtx, 5*time.Second)
			pErr := ws.Ping(pCtx)
			pCancel()
			if pErr != nil {
				return
			}
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if msg.Event != nil {
				if msg.Event.Seq <= afterSeq {
					continue
				}
				if _, dup := seenSeqs[msg.Event.Seq]; dup {
					continue
				}
				seenSeqs[msg.Event.Seq] = struct{}{}
			}
			if err := writeEnvelope(msg); err != nil {
				return
			}
		}
	}
}

// handleTerminalWS proxies an interactive PTY session over WebSocket at
// GET /ws/v1/environments/{id}/terminal?cols=120&rows=36.
func (h *Hub) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.State == protocol.EnvStateHibernated {
		WriteAPIError(w, http.StatusConflict, APIErrorBody{
			Error: "environment is hibernated",
			Code:  "environment_hibernated",
			State: string(env.State),
		})
		return
	}
	if env.NodeID == "" {
		WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
		return
	}

	cols := parseUint16Query(r, "cols", 120)
	rows := parseUint16Query(r, "rows", 36)

	stream, err := h.nodeHub.OpenNodeStream(env.NodeID, protocol.StreamHeader{
		Kind:  protocol.StreamPTY,
		EnvID: env.ID,
		Cols:  cols,
		Rows:  rows,
	})
	if err != nil {
		WriteNodeRPCError(w, err)
		return
	}
	defer stream.Close()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	defer ws.Close(websocket.StatusNormalClosure, "")

	h.incActiveStream(env.ID)
	defer h.decActiveStream(env.ID)

	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	// PTY stream -> WebSocket binary frames.
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stream.Read(buf)
			if n > 0 {
				wCtx, wCancel := context.WithTimeout(ctx, 10*time.Second)
				wErr := ws.Write(wCtx, websocket.MessageBinary, buf[:n])
				wCancel()
				if wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	// WebSocket -> PTY stream (binary input + JSON text resize control frames).
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			msgType, data, rErr := ws.Read(ctx)
			if rErr != nil {
				return
			}
			if msgType == websocket.MessageText {
				var ctrl protocol.PTYControlMessage
				if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" && ctrl.Cols > 0 && ctrl.Rows > 0 {
					go func(c, rw uint16) {
						rpcCtx, rpcCancel := context.WithTimeout(h.ctx, 5*time.Second)
						defer rpcCancel()
						_ = h.nodeHub.CallNode(rpcCtx, env.NodeID, protocol.RPCNodeEnvPTYResize, protocol.PTYResizeParams{
							EnvID: env.ID,
							Cols:  c,
							Rows:  rw,
						}, nil)
					}(ctrl.Cols, ctrl.Rows)
					continue
				}
			}
			if len(data) > 0 {
				h.TouchEnvironmentActivity(env.ID)
				if _, wErr := stream.Write(data); wErr != nil {
					return
				}
			}
		}
	}()

	<-ctx.Done()
	_ = stream.Close()
	_ = ws.Close(websocket.StatusNormalClosure, "")
	wg.Wait()
}

// handleEnvTCPWS bridges a binary WebSocket at GET /ws/v1/environments/{id}/tcp?port=<p>
// to 127.0.0.1:<port> inside the environment VM (used by Zero-NAT SSH ProxyCommand
// and port forwarding).
//
// SECURITY:
//   - Registered strictly behind RequireBearerOnlyAuth (rejects cookie & ?token=).
//   - Accepts WebSocket with default same-origin verification (NO InsecureSkipVerify)
//     to block cross-site WebSocket hijacking while allowing CLI clients without Origin.
//   - Rejects reserved internal VM ports (9101, 9102, 9222) with 403 Forbidden.
//   - Returns 409 Conflict (code: "environment_hibernated") when hibernated so CLI
//     --auto-resume can wake the environment cleanly.
func (h *Hub) handleEnvTCPWS(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	portStr := strings.TrimSpace(r.URL.Query().Get("port"))
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		WriteJSONError(w, http.StatusBadRequest, "port query parameter must be between 1 and 65535")
		return
	}
	if protocol.IsBlockedTCPDialPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("tcp tunnel port %d is blocked", port))
		return
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.State == protocol.EnvStateHibernated {
		WriteAPIError(w, http.StatusConflict, APIErrorBody{
			Error: "environment is hibernated",
			Code:  "environment_hibernated",
			State: string(env.State),
		})
		return
	}
	if env.State != protocol.EnvStateRunning {
		WriteAPIError(w, http.StatusConflict, APIErrorBody{
			Error: fmt.Sprintf("environment is not running (state=%s)", env.State),
			Code:  "environment_not_running",
			State: string(env.State),
		})
		return
	}
	if env.NodeID == "" {
		WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
		return
	}

	// Open the node TCP stream before upgrading HTTP->WS so offline/dial errors
	// return clean HTTP status codes.
	stream, err := h.nodeHub.OpenNodeStream(env.NodeID, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		EnvID:  env.ID,
		Target: fmt.Sprintf("127.0.0.1:%d", port),
	})
	if err != nil {
		WriteNodeRPCError(w, err)
		return
	}
	defer stream.Close()

	// SECURITY: Default AcceptOptions enforces strict same-origin check when Origin
	// is present (blocking browser CSWSH) while permitting non-browser CLI clients
	// that omit Origin.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20) // 16 MiB

	h.incActiveStream(env.ID)
	defer h.decActiveStream(env.ID)

	touchDB := func() {
		h.TouchEnvironmentActivity(env.ID)
		tCtx, tCancel := context.WithTimeout(h.ctx, 3*time.Second)
		_ = h.store.TouchEnvironmentActivity(tCtx, env.ID, time.Now().UTC())
		tCancel()
	}
	touchDB()

	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	// Keep last_activity_at fresh while long-lived SSH/TCP tunnels are open.
	go func() {
		ticker := time.NewTicker(tcpActivityTouchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				touchDB()
			}
		}
	}()

	wsConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer wsConn.Close()

	spliceBidirectional(ctx, cancel, wsConn, stream)
}

// --- Review App HTTP Preview Proxies (Wildcard Subdomain + Path Fallback) ---

func (h *Hub) handleWildcardPreviewRequest(w http.ResponseWriter, r *http.Request, slug string, port int) {
	if protocol.IsBlockedPreviewPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", port))
		return
	}

	env, err := h.store.GetEnvironmentBySlug(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) || (err == nil && env.State == protocol.EnvStateDestroyed) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if r.URL.Path == "/_litchi_auth" {
		h.handleWildcardAuthCallback(w, r, env, port)
		return
	}

	if h.cfg.AuthToken != "" && !env.PublicPreviews {
		authorized := h.previewAuth.verifySessionCookie(r, env.ID, port, time.Now().UTC())
		if !authorized {
			if tok, ok := ParseBearerToken(r.Header.Get("Authorization")); ok && ConstantTimeEqual(tok, h.cfg.AuthToken) {
				authorized = true
			}
		}
		if !authorized {
			if isBrowserNavigation(r) {
				base := strings.TrimRight(h.controlPlaneBaseURLForWildcard(r), "/")
				nextPath := r.URL.RequestURI()
				if _, vErr := validatePreviewNextPath(nextPath); vErr != nil {
					nextPath = "/"
				}
				q := url.Values{}
				q.Set("env", env.Slug)
				q.Set("port", strconv.Itoa(port))
				q.Set("next", nextPath)
				w.Header().Set("Cache-Control", "no-store")
				http.Redirect(w, r, base+"/api/v1/previews/authorize?"+q.Encode(), http.StatusFound)
				return
			}
			WriteJSONError(w, http.StatusUnauthorized, "preview authentication required")
			return
		}
	}

	externalOrigin := h.wildcardOrigin(env.Slug, port)
	h.servePreviewReverseProxy(w, r, env, port, "", externalOrigin)
}

func (h *Hub) handlePathPreviewRedirect(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(strings.TrimSpace(r.PathValue("port")))
	if err != nil || port < 1 || port > 65535 {
		WriteJSONError(w, http.StatusBadRequest, "invalid preview port")
		return
	}
	if protocol.IsBlockedPreviewPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", port))
		return
	}
	target := r.URL.Path + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

func (h *Hub) handlePathPreviewProxy(w http.ResponseWriter, r *http.Request) {
	envKey := strings.TrimSpace(r.PathValue("env_id"))
	portStr := strings.TrimSpace(r.PathValue("port"))
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		WriteJSONError(w, http.StatusBadRequest, "invalid preview port")
		return
	}
	if protocol.IsBlockedPreviewPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", port))
		return
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), envKey)
	if errors.Is(err, store.ErrNotFound) || (err == nil && env.State == protocol.EnvStateDestroyed) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if h.cfg.AuthToken != "" && !env.PublicPreviews && !h.IsOperatorAuthorized(r) {
		WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	prefix := fmt.Sprintf("/preview/%s/%d", envKey, port)
	externalPrefix := fmt.Sprintf("/preview/%s/%d", env.ID, port)
	h.servePreviewReverseProxy(w, r, env, port, prefix, externalPrefix)
}

func (h *Hub) servePreviewReverseProxy(
	w http.ResponseWriter,
	r *http.Request,
	env *store.Environment,
	port int,
	stripPrefix string,
	externalBase string,
) {
	if env.State == protocol.EnvStateHibernated {
		WriteAPIError(w, http.StatusConflict, APIErrorBody{
			Error: "environment is hibernated",
			Code:  "environment_hibernated",
			State: string(env.State),
		})
		return
	}
	if env.NodeID == "" || !h.nodeHub.IsNodeOnline(env.NodeID) {
		WriteJSONError(w, http.StatusServiceUnavailable, "environment node is offline")
		return
	}

	h.TouchEnvironmentActivity(env.ID)

	preserveHost := servicePreserveHost(env.BlueprintYAML, port)
	targetAddr := fmt.Sprintf("127.0.0.1:%d", port)
	origHost := r.Host

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return h.nodeHub.OpenNodeStream(env.NodeID, protocol.StreamHeader{
				Kind:   protocol.StreamTCPDial,
				EnvID:  env.ID,
				Target: targetAddr,
			})
		},
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer transport.CloseIdleConnections()

	proxy := &httputil.ReverseProxy{
		FlushInterval: -1, // Immediate flush for SSE and chunked streaming responses.
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = targetAddr

			// SECURITY: Always strip Open Litchi auth cookies and Hub master Bearer token
			// before forwarding to untrusted sandboxed dev servers (preserving distinct
			// app-level Authorization headers).
			stripLitchiAuthCookies(req)
			if h.cfg.AuthToken != "" {
				if tok, ok := ParseBearerToken(req.Header.Get("Authorization")); ok && ConstantTimeEqual(tok, h.cfg.AuthToken) {
					req.Header.Del("Authorization")
				}
			}

			if preserveHost && origHost != "" {
				req.Host = origHost
				req.Header.Set("X-Forwarded-Host", origHost)
			} else {
				req.Host = targetAddr
				req.Header.Del("X-Forwarded-Host")
				req.Header.Del("Forwarded")
			}

			// Rewrite WebSocket HMR Origin header so local dev servers accept upgrades.
			if strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket") && !preserveHost {
				req.Header.Set("Origin", "http://"+targetAddr)
			}

			if stripPrefix != "" {
				stripped := strings.TrimPrefix(req.URL.Path, stripPrefix)
				if stripped == "" {
					stripped = "/"
				} else if !strings.HasPrefix(stripped, "/") {
					stripped = "/" + stripped
				}
				req.URL.Path = stripped

				if req.URL.RawPath != "" {
					rp := strings.TrimPrefix(req.URL.RawPath, stripPrefix)
					if rp == "" {
						rp = "/"
					} else if !strings.HasPrefix(rp, "/") {
						rp = "/" + rp
					}
					req.URL.RawPath = rp
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return nil
			}
			if rewritten, changed := rewritePreviewLocationHeader(loc, port, externalBase); changed {
				resp.Header.Set("Location", rewritten)
			}
			return nil
		},
		Transport: transport,
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, pErr error) {
			if errors.Is(pErr, ErrNodeOffline) {
				WriteJSONError(rw, http.StatusServiceUnavailable, pErr.Error())
				return
			}
			WriteJSONError(rw, http.StatusBadGateway, fmt.Sprintf("preview proxy failed: %v", pErr))
		},
	}

	proxy.ServeHTTP(w, r)
}

func servicePreserveHost(blueprintYAML string, port int) bool {
	if strings.TrimSpace(blueprintYAML) == "" {
		return false
	}
	bp, err := blueprint.Parse([]byte(blueprintYAML))
	if err != nil {
		return false
	}
	for _, svc := range bp.Services {
		if svc.Port == port && svc.PreserveHost {
			return true
		}
	}
	return false
}

// rewritePreviewLocationHeader rewrites upstream redirects targeting
// http(s)://127.0.0.1:<port>/... or http(s)://localhost:<port>/... back to the
// external Review App origin (wildcard) or path prefix.
func rewritePreviewLocationHeader(loc string, port int, externalBase string) (string, bool) {
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" {
		return loc, false
	}
	host, portStr, splitErr := net.SplitHostPort(u.Host)
	if splitErr != nil {
		return loc, false
	}
	if portStr != strconv.Itoa(port) {
		return loc, false
	}
	hostLower := strings.ToLower(strings.Trim(host, "[]"))
	if hostLower != "127.0.0.1" && hostLower != "localhost" && hostLower != "::1" && hostLower != "0.0.0.0" {
		return loc, false
	}

	pathAndQuery := u.RequestURI()
	if !strings.HasPrefix(pathAndQuery, "/") {
		pathAndQuery = "/" + pathAndQuery
	}
	if u.Fragment != "" {
		pathAndQuery += "#" + u.Fragment
	}
	return strings.TrimRight(externalBase, "/") + pathAndQuery, true
}

func spliceBidirectional(ctx context.Context, cancel context.CancelFunc, a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer cancel()
		_, _ = io.Copy(b, a)
	}()

	go func() {
		defer wg.Done()
		defer cancel()
		_, _ = io.Copy(a, b)
	}()

	<-ctx.Done()
	_ = a.Close()
	_ = b.Close()
	wg.Wait()
}

func parseUint16Query(r *http.Request, key string, fallback uint16) uint16 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > 65535 {
		return fallback
	}
	return uint16(v)
}
