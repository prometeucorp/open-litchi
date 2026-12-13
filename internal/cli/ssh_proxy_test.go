package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSSHProxyFullDuplexBinarySpliceAndKeepalive(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		gotAuth    string
		gotCookie  string
		gotQuery   string
		gotPort    string
		wsAccepted atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/v1/environments/env-ssh-1/tcp" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotQuery = r.URL.RawQuery
		gotPort = r.URL.Query().Get("port")
		mu.Unlock()

		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		wsAccepted.Store(true)
		defer ws.Close(websocket.StatusNormalClosure, "")

		// Echo every binary frame verbatim back to client.
		for {
			msgType, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			if msgType != websocket.MessageBinary {
				t.Errorf("expected binary websocket frame, got %v", msgType)
				return
			}
			if err := ws.Write(r.Context(), websocket.MessageBinary, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	var stderr bytes.Buffer
	rt := Runtime{
		Stdin:          stdinR,
		Stdout:         stdoutW,
		Stderr:         &stderr,
		HomeDir:        func() (string, error) { return t.TempDir(), nil },
		Getenv: func(k string) string {
			switch k {
			case EnvServerURL:
				return srv.URL
			case EnvAuthToken:
				return "bearer-secret-token"
			default:
				return ""
			}
		},
		HTTPClient:     srv.Client(),
		PingInterval:   25 * time.Millisecond,
		HalfCloseGrace: 100 * time.Millisecond,
	}

	done := make(chan int, 1)
	go func() {
		defer stdinR.Close()
		defer stdoutW.Close()
		code := Run(context.Background(), []string{"env", "ssh-proxy", "--env", "env-ssh-1", "--port", "22"}, rt)
		done <- code
	}()

	// Send arbitrary binary payload containing NULs, high bytes, and SSH banner bytes across multiple chunks.
	chunk1 := []byte("SSH-2.0-OpenSSH_9.9\r\n\x00\x01\x02\xfe\xff")
	chunk2 := bytes.Repeat([]byte{0x00, 0x7f, 0x80, 0xff, 'A'}, 4096)

	if _, err := stdinW.Write(chunk1); err != nil {
		t.Fatalf("write chunk1: %v", err)
	}
	got1 := make([]byte, len(chunk1))
	if _, err := io.ReadFull(stdoutR, got1); err != nil {
		t.Fatalf("read chunk1 echo: %v", err)
	}
	if !bytes.Equal(got1, chunk1) {
		t.Fatalf("chunk1 mismatch: got %x, want %x", got1, chunk1)
	}

	// Let keepalive ping tick at least once while connection stays healthy.
	time.Sleep(70 * time.Millisecond)

	// Stream chunk2 concurrently while reading to avoid pipe backpressure deadlock.
	writeErr := make(chan error, 1)
	go func() {
		_, err := stdinW.Write(chunk2)
		_ = stdinW.Close()
		writeErr <- err
	}()

	got2, err := io.ReadAll(stdoutR)
	if err != nil {
		t.Fatalf("read remaining stdout: %v", err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write chunk2: %v", err)
	}
	if !bytes.Equal(got2, chunk2) {
		t.Fatalf("chunk2 mismatch: len(got)=%d len(want)=%d", len(got2), len(chunk2))
	}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("ssh-proxy exited with code %d (stderr=%q)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ssh-proxy hung after stdin EOF")
	}

	if !wsAccepted.Load() {
		t.Fatalf("websocket was not accepted")
	}
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer bearer-secret-token" {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	if gotCookie != "" {
		t.Fatalf("ssh-proxy must NOT send Cookie header, got %q", gotCookie)
	}
	if strings.Contains(gotQuery, "token") {
		t.Fatalf("ssh-proxy must NEVER put token in query string: %q", gotQuery)
	}
	if gotPort != "22" {
		t.Fatalf("port query = %q, want 22", gotPort)
	}
}

func TestSSHProxyAutoResumeOn409Hibernated(t *testing.T) {
	t.Parallel()
	refreshedHostKey := mustGenerateTestHostPubKey(t)

	const envID = "env-hib-1"
	const slug = "hib-demo"

	var (
		mu             sync.Mutex
		hibernated     = true
		resumeCalled   bool
		resumeGotKeys  []string
		tcpDialCount   int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isHib := hibernated
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ws/v1/environments/"+envID+"/tcp":
			mu.Lock()
			tcpDialCount++
			mu.Unlock()
			if isHib {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code":  "environment_hibernated",
					"state": "hibernated",
					"error": "environment is hibernated",
				})
				return
			}
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close(websocket.StatusNormalClosure, "")
			msgType, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			_ = ws.Write(r.Context(), msgType, data)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/"+envID:
			_ = json.NewEncoder(w).Encode(EnvironmentDetail{
				Environment: Environment{ID: envID, Slug: slug, State: "hibernated"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments/"+envID+"/resume":
			var req ResumeEnvironmentRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			hibernated = false
			resumeCalled = true
			resumeGotKeys = req.SSHPublicKeys
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(Environment{
				ID:               envID,
				Slug:             slug,
				State:            "running",
				SSHHostPublicKey: refreshedHostKey,
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	// Pre-create a managed keypair so auto-resume re-attaches it!
	kp, err := GenerateEd25519Keypair(DefaultKeysDir(homeDir), slug)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Without --auto-resume: must fail cleanly with zero stdout output.
	var stdout, stderr bytes.Buffer
	rt := Runtime{
		Stdin:          bytes.NewBufferString("ping"),
		Stdout:         &stdout,
		Stderr:         &stderr,
		HomeDir:        func() (string, error) { return homeDir, nil },
		Getenv:         func(k string) string {
			if k == EnvServerURL {
				return srv.URL
			}
			return ""
		},
		HTTPClient:     srv.Client(),
		HalfCloseGrace: 100 * time.Millisecond,
	}
	code := Run(context.Background(), []string{"env", "ssh-proxy", "--env", envID}, rt)
	if code == 0 {
		t.Fatalf("expected non-zero exit when hibernated without --auto-resume")
	}
	if stdout.Len() != 0 {
		t.Fatalf("ssh-proxy must NEVER write logs to stdout on error, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--auto-resume") {
		t.Fatalf("expected --auto-resume guidance on stderr, got %q", stderr.String())
	}

	// 2. With --auto-resume: resumes, updates known_hosts, retries WS dial, echoes exact binary payload.
	stdout.Reset()
	stderr.Reset()
	payload := []byte("hello-after-auto-resume\x00\xff")
	rt.Stdin = bytes.NewReader(payload)

	code = Run(context.Background(), []string{"env", "ssh-proxy", "--env", envID, "--auto-resume"}, rt)
	if code != 0 {
		t.Fatalf("ssh-proxy --auto-resume failed (code=%d): stderr=%s", code, stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), payload) {
		t.Fatalf("stdout mismatch: got %x, want %x (zero log noise allowed on stdout!)", stdout.Bytes(), payload)
	}

	mu.Lock()
	if !resumeCalled || tcpDialCount != 3 {
		t.Fatalf("expected resumeCalled=true and 3 total tcp dials (1 fail + 1 fail + 1 success), got resume=%v dials=%d", resumeCalled, tcpDialCount)
	}
	if len(resumeGotKeys) != 1 || resumeGotKeys[0] != kp.PublicKeyAuthorized {
		t.Fatalf("expected existing managed pubkey re-sent on auto-resume, got %+v", resumeGotKeys)
	}
	mu.Unlock()

	khBytes, err := os.ReadFile(DefaultKnownHostsPath(homeDir))
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if !strings.Contains(string(khBytes), slug+".litchi.internal "+refreshedHostKey) {
		t.Fatalf("expected known_hosts refreshed during auto-resume:\n%s", string(khBytes))
	}
}

func TestInteractiveSSHAliasCommand(t *testing.T) {
	t.Parallel()
	hostPubKey := mustGenerateTestHostPubKey(t)

	var (
		mu             sync.Mutex
		registeredKeys []string
		execBin        string
		execArgs       []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/my-env":
			_ = json.NewEncoder(w).Encode(EnvironmentDetail{
				Environment: Environment{
					ID:               "env-uuid-42",
					Slug:             "my-env",
					State:            "running",
					SSHUser:          "litchi",
					SSHPort:          22,
					SSHHostPublicKey: hostPubKey,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/environments/env-uuid-42/connection":
			_ = json.NewEncoder(w).Encode(EnvironmentConnectionInfo{
				EnvironmentID:    "env-uuid-42",
				SSHAvailable:     true,
				SSHUser:          "litchi",
				SSHPort:          22,
				SSHHost:          "my-env.litchi.internal",
				SSHHostPublicKey: hostPubKey,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/environments/env-uuid-42/ssh-keys":
			var req AddSSHKeysRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			registeredKeys = req.SSHPublicKeys
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	rt := Runtime{
		Stdout:         &stdout,
		Stderr:         &stderr,
		HomeDir:        func() (string, error) { return homeDir, nil },
		Getenv:         func(k string) string {
			if k == EnvServerURL {
				return srv.URL
			}
			return ""
		},
		ExecutablePath: func() (string, error) { return "/usr/local/bin/litchi", nil },
		HTTPClient:     srv.Client(),
		ExecSSH: func(ctx context.Context, binary string, args []string) error {
			execBin = binary
			execArgs = append([]string(nil), args...)
			return nil
		},
	}

	code := Run(context.Background(), []string{"ssh", "my-env", "--auto-resume", "--", "ls", "-la"}, rt)
	if code != 0 {
		t.Fatalf("litchi ssh failed (code=%d): stderr=%s", code, stderr.String())
	}

	mu.Lock()
	if len(registeredKeys) != 1 || !strings.HasPrefix(registeredKeys[0], "ssh-ed25519 ") {
		t.Fatalf("expected newly generated SSH pubkey registered via /ssh-keys, got %+v", registeredKeys)
	}
	mu.Unlock()

	if execBin != "ssh" {
		t.Fatalf("execBin = %q, want ssh", execBin)
	}
	joined := strings.Join(execArgs, " ")
	for _, want := range []string{
		"-o IdentitiesOnly=yes",
		"-o StrictHostKeyChecking=yes",
		"-o ProxyCommand=/usr/local/bin/litchi env ssh-proxy --env env-uuid-42 --auto-resume",
		"-p 22",
		"litchi@my-env.litchi.internal",
		"ls -la",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ssh args missing %q:\n%s", want, joined)
		}
	}
}
