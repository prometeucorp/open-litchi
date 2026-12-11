package controlplane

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
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// handleTerminalWS proxies an interactive PTY session over WebSocket at
// GET /ws/sessions/{id}/terminal?cols=120&rows=36.
func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	cols := parseUint16Query(r, "cols", 120)
	rows := parseUint16Query(r, "rows", 36)

	stream, err := s.hub.OpenNodeStream(sess.NodeID, protocol.StreamHeader{
		Kind:      protocol.StreamPTY,
		SessionID: id,
		Cols:      cols,
		Rows:      rows,
	})
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	defer stream.Close()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20) // 1 MiB
	defer ws.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(s.ctx)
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
						rpcCtx, rpcCancel := context.WithTimeout(s.ctx, 5*time.Second)
						defer rpcCancel()
						_ = s.hub.CallNode(rpcCtx, sess.NodeID, "node.session.pty_resize", protocol.PTYResizeParams{
							SessionID: id,
							Cols:      c,
							Rows:      rw,
						}, nil)
					}(ctrl.Cols, ctrl.Rows)
					continue
				}
			}
			if len(data) > 0 {
				s.touchSessionActivity(id)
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

// handleVNCWS proxies noVNC binary WebSocket frames <-> raw RFB TCP stream on
// 127.0.0.1:5900 inside the session VM at GET /ws/sessions/{id}/vnc.
func (s *Server) handleVNCWS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	stream, err := s.hub.OpenNodeStream(sess.NodeID, protocol.StreamHeader{
		Kind:      protocol.StreamTCPDial,
		SessionID: id,
		Target:    "127.0.0.1:5900",
	})
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	defer stream.Close()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{"binary"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20) // 16 MiB for large VNC/clipboard frames

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()

	wsConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer wsConn.Close()

	spliceBidirectional(ctx, cancel, wsConn, stream)
}

// handlePreviewRedirect redirects /preview/{session_id}/{port} to include a
// trailing slash so relative asset links inside previewed apps resolve cleanly.
func (s *Server) handlePreviewRedirect(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Path + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

// handlePreviewProxy reverse-proxies HTTP requests to 127.0.0.1:<port> inside
// the session VM over the node yamux tunnel at /preview/{session_id}/{port}/{path...}.
func (s *Server) handlePreviewProxy(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	portStr := r.PathValue("port")
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		writeJSONError(w, http.StatusBadRequest, "invalid preview port")
		return
	}

	sess, err := s.store.GetSession(r.Context(), sessionID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" || !s.hub.IsNodeOnline(sess.NodeID) {
		writeJSONError(w, http.StatusServiceUnavailable, "session node is offline")
		return
	}

	s.touchSessionActivity(sessionID)

	targetAddr := fmt.Sprintf("127.0.0.1:%d", port)
	targetURL := &url.URL{
		Scheme: "http",
		Host:   targetAddr,
	}
	prefix := fmt.Sprintf("/preview/%s/%d", sessionID, port)

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return s.hub.OpenNodeStream(sess.NodeID, protocol.StreamHeader{
				Kind:      protocol.StreamTCPDial,
				SessionID: sessionID,
				Target:    targetAddr,
			})
		},
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer transport.CloseIdleConnections()

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = targetURL.Scheme
			req.URL.Host = targetURL.Host
			req.Host = targetURL.Host
			// Strip outer reverse-proxy forwarded host headers (e.g. Tailscale Serve)
			// so sandboxed dev servers with host authorization (Rails, Vite, Django)
			// only see the rewritten local 127.0.0.1:<port> host.
			req.Header.Del("X-Forwarded-Host")
			req.Header.Del("Forwarded")

			stripped := strings.TrimPrefix(req.URL.Path, prefix)
			if stripped == "" {
				stripped = "/"
			} else if !strings.HasPrefix(stripped, "/") {
				stripped = "/" + stripped
			}
			req.URL.Path = stripped

			if req.URL.RawPath != "" {
				rp := strings.TrimPrefix(req.URL.RawPath, prefix)
				if rp == "" {
					rp = "/"
				} else if !strings.HasPrefix(rp, "/") {
					rp = "/" + rp
				}
				req.URL.RawPath = rp
			}
		},
		Transport: transport,
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, pErr error) {
			if errors.Is(pErr, ErrNodeOffline) {
				writeJSONError(rw, http.StatusServiceUnavailable, pErr.Error())
				return
			}
			writeJSONError(rw, http.StatusBadGateway, fmt.Sprintf("preview proxy failed: %v", pErr))
		},
	}

	proxy.ServeHTTP(w, r)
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
