package hub

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestEnvTCPTunnelSecurityAndSplice(t *testing.T) {
	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "bearer-secret"
	})
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	// Echo TCP stream handler simulating sshd on 127.0.0.1:22 inside the VM.
	fn.mu.Lock()
	fn.onTCP = func(hdr protocol.StreamHeader, conn net.Conn) {
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}
	fn.mu.Unlock()

	auth := map[string]string{"Authorization": "Bearer bearer-secret"}
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "SSH Box",
		"slug":       "ssh-box",
		"wait_ready": true,
	}, auth)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	wsBase := "ws" + strings.TrimPrefix(env.server.URL, "http")
	tcpURL := wsBase + "/ws/v1/environments/" + created.ID + "/tcp?port=22"

	// 1. Cookie-based auth MUST be rejected (401) on /tcp.
	_, resp, err := websocket.Dial(context.Background(), tcpURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{"litchi_token=bearer-secret"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 rejecting cookie auth on /tcp, err=%v resp=%v", err, resp)
	}

	// 2. Query ?token= auth MUST be rejected (401) on /tcp.
	_, resp, err = websocket.Dial(context.Background(), tcpURL+"&token=bearer-secret", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 rejecting query token auth on /tcp, err=%v resp=%v", err, resp)
	}

	// 3. Cross-origin browser Origin MUST be rejected (403 CSWSH protection) even with Bearer!
	_, resp, err = websocket.Dial(context.Background(), tcpURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer bearer-secret"},
			"Origin":        []string{"https://evil.example.com"},
		},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 rejecting cross-origin CSWSH on /tcp, err=%v resp=%v", err, resp)
	}

	// 4. Blocked internal ports (9101, 9102, 9222) MUST be rejected with 403 Forbidden.
	for _, blocked := range []int{9101, 9102, 9222} {
		u := fmt.Sprintf("%s/ws/v1/environments/%s/tcp?port=%d", wsBase, created.ID, blocked)
		_, resp, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer bearer-secret"}},
		})
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for blocked TCP port %d, err=%v resp=%v", blocked, err, resp)
		}
	}

	// 5. Valid CLI client (Bearer, no Origin) connects to port 22, splices binary bytes, tracks active stream!
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, tcpURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer bearer-secret"}},
	})
	if err != nil {
		t.Fatalf("dial valid /tcp: %v", err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return env.hub.ActiveStreamCount(created.ID) == 1
	}, "active stream count == 1")

	if err := ws.Write(ctx, websocket.MessageBinary, []byte("SSH-2.0-OpenSSH_test\r\n")); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	mt, echoed, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if mt != websocket.MessageBinary || string(echoed) != "SSH-2.0-OpenSSH_test\r\n" {
		t.Fatalf("unexpected echoed payload: type=%v data=%q", mt, string(echoed))
	}
	_ = ws.Close(websocket.StatusNormalClosure, "done")

	waitUntil(t, 2*time.Second, func() bool {
		return env.hub.ActiveStreamCount(created.ID) == 0
	}, "active stream count decremented to 0")

	// 6. Hibernated environment MUST return 409 Conflict with code="environment_hibernated".
	hibResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, auth)
	if hibResp.StatusCode != http.StatusOK {
		t.Fatalf("hibernate status=%d", hibResp.StatusCode)
	}
	hibResp.Body.Close()

	_, resp, err = websocket.Dial(context.Background(), tcpURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer bearer-secret"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on hibernated env /tcp, err=%v resp=%v", err, resp)
	}
	var errBody APIErrorBody
	decodeRespJSON(t, resp, &errBody)
	if errBody.Code != "environment_hibernated" || errBody.State != "hibernated" {
		t.Fatalf("unexpected hibernated error body: %+v", errBody)
	}
}

func TestWildcardAndPathPreviewProxySecurity(t *testing.T) {
	// Start an in-process mock VM HTTP server that echoes Host, Cookie, and handles /redir.
	vmApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "http://127.0.0.1:3000/after-login?ok=1", http.StatusFound)
			return
		}
		w.Header().Set("X-Upstream-Host", r.Host)
		w.Header().Set("X-Upstream-Cookie", r.Header.Get("Cookie"))
		w.Header().Set("X-Upstream-Auth", r.Header.Get("Authorization"))
		w.Header().Set("X-Upstream-Path", r.URL.RequestURI())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("preview-ok"))
	}))
	defer vmApp.Close()
	vmAddr := strings.TrimPrefix(vmApp.URL, "http://")

	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "op-secret"
		c.PublicURL = "https://hub.litchi.dev"
		c.PreviewDomain = "preview.litchi.dev"
		c.PreviewScheme = "https"
	})
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	// Bridge node StreamTCPDial straight to vmApp.
	fn.mu.Lock()
	fn.onTCP = func(hdr protocol.StreamHeader, conn net.Conn) {
		defer conn.Close()
		up, err := net.DialTimeout("tcp", vmAddr, 2*time.Second)
		if err != nil {
			return
		}
		defer up.Close()
		ctx, cancel := context.WithCancel(context.Background())
		spliceBidirectional(ctx, cancel, conn, up)
	}
	fn.mu.Unlock()

	auth := map[string]string{"Authorization": "Bearer op-secret"}
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Web App",
		"slug":       "my-app",
		"wait_ready": true,
	}, auth)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	// Helper to send a request with a custom Host header (for wildcard routing).
	doWithHost := func(method, host, path string, headers map[string]string) *http.Response {
		req, err := http.NewRequest(method, env.server.URL+path, nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if host != "" {
			req.Host = host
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
			t.Fatalf("%s %s (Host=%s): %v", method, path, host, err)
		}
		return resp
	}

	// 1. Blocked preview ports (22, 5900, 9101, 9102, 9222) MUST return 403 on BOTH wildcard and path proxies.
	for _, blocked := range []int{22, 5900, 9101, 9102, 9222} {
		rWild := doWithHost(http.MethodGet, fmt.Sprintf("my-app-%d.preview.litchi.dev", blocked), "/", auth)
		if rWild.StatusCode != http.StatusForbidden {
			t.Fatalf("wildcard blocked port %d expected 403, got %d", blocked, rWild.StatusCode)
		}
		rWild.Body.Close()

		rPath := env.doJSON(http.MethodGet, fmt.Sprintf("/preview/%s/%d/", created.ID, blocked), nil, auth)
		if rPath.StatusCode != http.StatusForbidden {
			t.Fatalf("path blocked port %d expected 403, got %d", blocked, rPath.StatusCode)
		}
		rPath.Body.Close()
	}

	// 2. /api/v1/previews/authorize open-redirect hardening.
	for _, badNext := range []string{"//evil.com", `/\evil.com`, "https://evil.com/x", "/ok\r\nInjected: 1"} {
		q := url.Values{"env": {"my-app"}, "port": {"3000"}, "next": {badNext}}
		r := env.doJSON(http.MethodGet, "/api/v1/previews/authorize?"+q.Encode(), nil, auth)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for open-redirect next=%q, got %d", badNext, r.StatusCode)
		}
		r.Body.Close()
	}

	// 3. Unauthenticated browser navigation on wildcard host redirects to /api/v1/previews/authorize -> /?return_to=...
	rUnauthWild := doWithHost(http.MethodGet, "my-app-3000.preview.litchi.dev", "/dashboard?tab=1", map[string]string{
		"Accept": "text/html",
	})
	if rUnauthWild.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from unauth wildcard nav, got %d", rUnauthWild.StatusCode)
	}
	authzLoc := rUnauthWild.Header.Get("Location")
	rUnauthWild.Body.Close()
	if !strings.HasPrefix(authzLoc, "https://hub.litchi.dev/api/v1/previews/authorize?") {
		t.Fatalf("unexpected authorize redirect: %q", authzLoc)
	}

	// Hit /api/v1/previews/authorize unauthenticated as browser nav -> 302 to /?return_to=...
	parsedAuthz, _ := url.Parse(authzLoc)
	rBounce := env.doJSON(http.MethodGet, parsedAuthz.RequestURI(), nil, map[string]string{"Accept": "text/html"})
	if rBounce.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 login bounce, got %d", rBounce.StatusCode)
	}
	if !strings.HasPrefix(rBounce.Header.Get("Location"), "/?return_to=") {
		t.Fatalf("expected /?return_to= redirect, got %q", rBounce.Header.Get("Location"))
	}
	if rBounce.Header.Get("Cache-Control") != "no-store" || rBounce.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected Cache-Control: no-store and Referrer-Policy: no-referrer, got cc=%q rp=%q", rBounce.Header.Get("Cache-Control"), rBounce.Header.Get("Referrer-Policy"))
	}
	rBounce.Body.Close()

	// Unauthenticated authorize on nonexistent slug MUST NOT return 404 (no slug existence oracle).
	rGhostNav := env.doJSON(http.MethodGet, "/api/v1/previews/authorize?env=does-not-exist&port=3000&next=/", nil, map[string]string{"Accept": "text/html"})
	if rGhostNav.StatusCode != http.StatusFound || !strings.HasPrefix(rGhostNav.Header.Get("Location"), "/?return_to=") {
		t.Fatalf("expected 302 bounce (no 404 oracle) for unauth unknown env nav, got status=%d loc=%q", rGhostNav.StatusCode, rGhostNav.Header.Get("Location"))
	}
	rGhostNav.Body.Close()

	rGhostAPI := env.doJSON(http.MethodGet, "/api/v1/previews/authorize?env=does-not-exist&port=3000&next=/", nil, map[string]string{"Accept": "application/json"})
	if rGhostAPI.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 (no 404 oracle) for unauth unknown env non-nav, got %d", rGhostAPI.StatusCode)
	}
	rGhostAPI.Body.Close()

	// 4. Authenticated /api/v1/previews/authorize mints 60s single-use ticket -> /_litchi_auth sets host-only cookie.
	rAuthz := env.doJSON(http.MethodGet, parsedAuthz.RequestURI(), nil, auth)
	if rAuthz.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 ticket redirect, got %d", rAuthz.StatusCode)
	}
	if rAuthz.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected Referrer-Policy: no-referrer on authorize redirect")
	}
	cbLoc := rAuthz.Header.Get("Location")
	rAuthz.Body.Close()
	cbURL, err := url.Parse(cbLoc)
	if err != nil || cbURL.Host != "my-app-3000.preview.litchi.dev" || cbURL.Path != "/_litchi_auth" {
		t.Fatalf("unexpected callback URL: %q", cbLoc)
	}

	// First use of ticket succeeds and issues host-only __Host-litchi_preview cookie (NO Domain=).
	rCB := doWithHost(http.MethodGet, cbURL.Host, cbURL.RequestURI(), nil)
	if rCB.StatusCode != http.StatusFound || rCB.Header.Get("Location") != "/dashboard?tab=1" {
		t.Fatalf("unexpected callback response: status=%d loc=%q", rCB.StatusCode, rCB.Header.Get("Location"))
	}
	if rCB.Header.Get("Referrer-Policy") != "no-referrer" || rCB.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-referrer + no-store on /_litchi_auth callback")
	}
	setCookies := rCB.Cookies()
	rCB.Body.Close()
	var previewCookie *http.Cookie
	for _, c := range setCookies {
		if c.Name == previewCookieNameHTTPS {
			previewCookie = c
		}
	}
	if previewCookie == nil {
		t.Fatalf("expected %s cookie, got %+v", previewCookieNameHTTPS, setCookies)
	}
	if previewCookie.Domain != "" || !previewCookie.HttpOnly || !previewCookie.Secure || previewCookie.Path != "/" {
		t.Fatalf("preview cookie must be host-only Secure HttpOnly Path=/, got %+v", previewCookie)
	}

	// Ticket replay MUST be rejected (401).
	rReplay := doWithHost(http.MethodGet, cbURL.Host, cbURL.RequestURI(), nil)
	if rReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on single-use ticket replay, got %d", rReplay.StatusCode)
	}
	rReplay.Body.Close()

	// 5. Proxy request using preview cookie + app cookie + litchi_token + distinct app Authorization:
	//    Litchi auth cookies MUST be stripped while app_session=ok and distinct app Authorization are preserved!
	rProxied := doWithHost(http.MethodGet, "my-app-3000.preview.litchi.dev", "/hello?a=1", map[string]string{
		"Cookie":        fmt.Sprintf("%s=%s; litchi_token=op-secret; app_session=ok", previewCookie.Name, previewCookie.Value),
		"Authorization": "Bearer app-user-jwt-42",
	})
	if rProxied.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 proxied wildcard response, got %d", rProxied.StatusCode)
	}
	upCookie := rProxied.Header.Get("X-Upstream-Cookie")
	upHost := rProxied.Header.Get("X-Upstream-Host")
	upAuth := rProxied.Header.Get("X-Upstream-Auth")
	rProxied.Body.Close()
	if strings.Contains(upCookie, "litchi") || upCookie != "app_session=ok" {
		t.Fatalf("expected litchi cookies stripped and app_session preserved, got %q", upCookie)
	}
	if upAuth != "Bearer app-user-jwt-42" {
		t.Fatalf("expected distinct app Authorization preserved, got %q", upAuth)
	}
	if upHost != "127.0.0.1:3000" {
		t.Fatalf("expected rewritten upstream Host 127.0.0.1:3000, got %q", upHost)
	}

	// 5b. SECURITY: Hub master Bearer AuthToken MUST be stripped before forwarding to VM (both wildcard and path)!
	rBearerWild := doWithHost(http.MethodGet, "my-app-3000.preview.litchi.dev", "/bearer-check", auth)
	if rBearerWild.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 wildcard bearer preview, got %d", rBearerWild.StatusCode)
	}
	if leaked := rBearerWild.Header.Get("X-Upstream-Auth"); leaked != "" {
		t.Fatalf("master AuthToken leaked to wildcard preview VM: %q", leaked)
	}
	rBearerWild.Body.Close()

	rBearerPath := env.doJSON(http.MethodGet, fmt.Sprintf("/preview/%s/3000/bearer-check", created.ID), nil, auth)
	if rBearerPath.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 path bearer preview, got %d", rBearerPath.StatusCode)
	}
	if leaked := rBearerPath.Header.Get("X-Upstream-Auth"); leaked != "" {
		t.Fatalf("master AuthToken leaked to path preview VM: %q", leaked)
	}
	rBearerPath.Body.Close()

	// 6. Upstream Location redirect pointing to http://127.0.0.1:3000/... MUST be rewritten to wildcard origin.
	rRedir := doWithHost(http.MethodGet, "my-app-3000.preview.litchi.dev", "/redir", map[string]string{
		"Cookie": fmt.Sprintf("%s=%s", previewCookie.Name, previewCookie.Value),
	})
	if rRedir.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from upstream redir, got %d", rRedir.StatusCode)
	}
	gotLoc := rRedir.Header.Get("Location")
	rRedir.Body.Close()
	if gotLoc != "https://my-app-3000.preview.litchi.dev/after-login?ok=1" {
		t.Fatalf("expected rewritten wildcard Location, got %q", gotLoc)
	}

	// 7. Path proxy Location rewrite & public_previews opt-in toggle.
	rPathUnauth := env.doJSON(http.MethodGet, fmt.Sprintf("/preview/%s/3000/hello", created.ID), nil, nil)
	if rPathUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on path preview when public_previews=false, got %d", rPathUnauth.StatusCode)
	}
	rPathUnauth.Body.Close()

	// Toggle public_previews=true via PATCH -> unauthenticated requests succeed on both wildcard & path!
	pToggle := env.doJSON(http.MethodPatch, "/api/v1/environments/"+created.ID, map[string]any{"public_previews": true}, auth)
	if pToggle.StatusCode != http.StatusOK {
		t.Fatalf("patch public_previews status=%d", pToggle.StatusCode)
	}
	pToggle.Body.Close()

	rPublicWild := doWithHost(http.MethodGet, "my-app-3000.preview.litchi.dev", "/public-check", nil)
	if rPublicWild.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on public wildcard preview, got %d", rPublicWild.StatusCode)
	}
	rPublicWild.Body.Close()

	rPublicPathRedir := env.doJSON(http.MethodGet, fmt.Sprintf("/preview/%s/3000/redir", created.ID), nil, nil)
	if rPublicPathRedir.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 on public path preview redir, got %d", rPublicPathRedir.StatusCode)
	}
	gotPathLoc := rPublicPathRedir.Header.Get("Location")
	rPublicPathRedir.Body.Close()
	expectedPathLoc := fmt.Sprintf("/preview/%s/3000/after-login?ok=1", created.ID)
	if gotPathLoc != expectedPathLoc {
		t.Fatalf("expected rewritten path Location %q, got %q", expectedPathLoc, gotPathLoc)
	}

	// 8. Mint auth-url endpoint works when public_previews=false.
	env.doJSON(http.MethodPatch, "/api/v1/environments/"+created.ID, map[string]any{"public_previews": false}, auth).Body.Close()
	prevsResp := env.doJSON(http.MethodGet, "/api/v1/environments/"+created.ID+"/previews", nil, auth)
	var prevs []PreviewResponse
	decodeRespJSON(t, prevsResp, &prevs)
	if len(prevs) == 0 {
		t.Fatalf("expected at least 1 preview")
	}
	mintResp := env.doJSON(http.MethodPost, fmt.Sprintf("/api/v1/environments/%s/previews/%s/auth-url", created.ID, prevs[0].ID), nil, auth)
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("mint auth-url status=%d", mintResp.StatusCode)
	}
	var minted previewAuthURLResponse
	decodeRespJSON(t, mintResp, &minted)
	if !strings.Contains(minted.URL, "/_litchi_auth?next=%2F&ticket=") && !strings.Contains(minted.URL, "/_litchi_auth?ticket=") {
		t.Fatalf("unexpected minted auth URL: %q", minted.URL)
	}
	if minted.ExpiresAt == nil {
		t.Fatalf("expected expires_at on minted auth url")
	}
}

func TestPreviewPreserveHostHTTPSchemeAndOpenEnvTCP(t *testing.T) {
	vmApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Host", r.Host)
		w.Header().Set("X-Upstream-XFH", r.Header.Get("X-Forwarded-Host"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer vmApp.Close()
	vmAddr := strings.TrimPrefix(vmApp.URL, "http://")

	env := newTestHub(t, func(c *Config) {
		c.AuthToken = "op-secret"
		c.PreviewDomain = "lvh.me"
		c.PreviewScheme = "http"
	})
	fn := env.connectFakeNode("node-1", "devbox", nil, protocol.NodeCapabilities{
		Driver:       "incus",
		MemoryFreeMB: 8192,
	}, "")

	fn.mu.Lock()
	fn.onTCP = func(hdr protocol.StreamHeader, conn net.Conn) {
		defer conn.Close()
		if hdr.Target == "127.0.0.1:5900" {
			_, _ = conn.Write([]byte("RFB 003.008\n"))
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		up, err := net.DialTimeout("tcp", vmAddr, 2*time.Second)
		if err != nil {
			return
		}
		defer up.Close()
		ctx, cancel := context.WithCancel(context.Background())
		spliceBidirectional(ctx, cancel, conn, up)
	}
	fn.mu.Unlock()

	auth := map[string]string{"Authorization": "Bearer op-secret"}
	bp := `version: 2
services:
  - name: app
    command: rails s
    port: 3000
    preview: true
    preserve_host: true
`
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":           "PreserveHost App",
		"slug":           "rails-app",
		"blueprint_yaml": bp,
		"wait_ready":     true,
	}, auth)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	// Mint ticket via /api/v1/previews/authorize on HTTP scheme -> uses litchi_preview_session (non-Secure).
	q := url.Values{"env": {"rails-app"}, "port": {"3000"}, "next": {"/"}}
	rAuthz := env.doJSON(http.MethodGet, "/api/v1/previews/authorize?"+q.Encode(), nil, auth)
	if rAuthz.StatusCode != http.StatusFound {
		t.Fatalf("authorize status=%d", rAuthz.StatusCode)
	}
	cbURL, _ := url.Parse(rAuthz.Header.Get("Location"))
	rAuthz.Body.Close()

	// Attempting to redeem ticket on a different port (4000) MUST fail with 401.
	reqWrongPort, _ := http.NewRequest(http.MethodGet, env.server.URL+cbURL.RequestURI(), nil)
	reqWrongPort.Host = "rails-app-4000.lvh.me"
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	rWrong, err := client.Do(reqWrongPort)
	if err != nil {
		t.Fatalf("wrong port req: %v", err)
	}
	if rWrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 redeeming ticket on wrong port, got %d", rWrong.StatusCode)
	}
	rWrong.Body.Close()

	// Redeem ticket on matching host -> receives litchi_preview_session host-only cookie.
	reqCB, _ := http.NewRequest(http.MethodGet, env.server.URL+cbURL.RequestURI(), nil)
	reqCB.Host = "rails-app-3000.lvh.me"
	rCB, err := client.Do(reqCB)
	if err != nil {
		t.Fatalf("cb req: %v", err)
	}
	if rCB.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 callback, got %d", rCB.StatusCode)
	}
	var httpCookie *http.Cookie
	for _, c := range rCB.Cookies() {
		if c.Name == previewCookieNameHTTP {
			httpCookie = c
		}
	}
	rCB.Body.Close()
	if httpCookie == nil || httpCookie.Domain != "" || httpCookie.Secure || !httpCookie.HttpOnly {
		t.Fatalf("expected non-Secure HttpOnly host-only %s cookie, got %+v", previewCookieNameHTTP, httpCookie)
	}

	// Proxied request with preserve_host=true keeps original Host and sets X-Forwarded-Host!
	reqProxy, _ := http.NewRequest(http.MethodGet, env.server.URL+"/check", nil)
	reqProxy.Host = "rails-app-3000.lvh.me"
	reqProxy.Header.Set("Cookie", httpCookie.Name+"="+httpCookie.Value)
	rProxy, err := client.Do(reqProxy)
	if err != nil {
		t.Fatalf("proxy req: %v", err)
	}
	if rProxy.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 proxied, got %d", rProxy.StatusCode)
	}
	if rProxy.Header.Get("X-Upstream-Host") != "rails-app-3000.lvh.me" || rProxy.Header.Get("X-Upstream-XFH") != "rails-app-3000.lvh.me" {
		t.Fatalf("expected preserved Host & X-Forwarded-Host, got host=%q xfh=%q", rProxy.Header.Get("X-Upstream-Host"), rProxy.Header.Get("X-Upstream-XFH"))
	}
	rProxy.Body.Close()

	// Verify OpenEnvTCP (L2 IoC helper): blocks 9102, allows 5900 (VNC) and tracks active stream count!
	if _, err := env.hub.OpenEnvTCP(context.Background(), created.ID, 9102); err == nil {
		t.Fatalf("expected OpenEnvTCP to reject blocked port 9102")
	}
	vncConn, err := env.hub.OpenEnvTCP(context.Background(), created.ID, 5900)
	if err != nil {
		t.Fatalf("OpenEnvTCP(5900): %v", err)
	}
	if env.hub.ActiveStreamCount(created.ID) != 1 {
		t.Fatalf("expected ActiveStreamCount=1 while OpenEnvTCP open")
	}
	buf := make([]byte, 32)
	n, err := vncConn.Read(buf)
	if err != nil || string(buf[:n]) != "RFB 003.008\n" {
		t.Fatalf("unexpected VNC banner: n=%d err=%v data=%q", n, err, string(buf[:n]))
	}
	_ = vncConn.Close()
	if env.hub.ActiveStreamCount(created.ID) != 0 {
		t.Fatalf("expected ActiveStreamCount=0 after OpenEnvTCP close")
	}
}
