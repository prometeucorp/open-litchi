package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeEnrollServerURLs(t *testing.T) {
	cases := []struct {
		in       string
		wantHTTP string
		wantWS   string
		wantErr  bool
	}{
		{"http://100.64.0.10:8090", "http://100.64.0.10:8090", "ws://100.64.0.10:8090/ws/node", false},
		{"https://tower.example.com/", "https://tower.example.com", "wss://tower.example.com/ws/node", false},
		{"ws://100.64.0.10:8090/ws/node", "http://100.64.0.10:8090", "ws://100.64.0.10:8090/ws/node", false},
		{"wss://tower.example.com/ws/node/", "https://tower.example.com", "wss://tower.example.com/ws/node", false},
		{"ftp://bad.example.com", "", "", true},
		{"", "", "", true},
	}
	for _, tc := range cases {
		h, w, err := normalizeEnrollServerURLs(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("normalizeEnrollServerURLs(%q) succeeded (%q, %q), want error", tc.in, h, w)
			}
			continue
		}
		if err != nil {
			t.Fatalf("normalizeEnrollServerURLs(%q) unexpected err: %v", tc.in, err)
		}
		if h != tc.wantHTTP || w != tc.wantWS {
			t.Fatalf("normalizeEnrollServerURLs(%q) = (%q, %q), want (%q, %q)", tc.in, h, w, tc.wantHTTP, tc.wantWS)
		}
	}
}

func TestEnrollWritesEnvFileAtomicallyWith0600(t *testing.T) {
	const (
		joinTok = "litchi_join_0123456789abcdef0123456789abcdef"
		nodeTok = "litchi_node_fedcba9876543210fedcba9876543210fedcba9876543210"
	)

	var gotReq struct {
		JoinToken string   `json:"join_token"`
		NodeName  string   `json:"node_name"`
		Hostname  string   `json:"hostname"`
		Tags      []string `json:"tags"`
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes/enroll" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if gotReq.JoinToken != joinTok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid enrollment token"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id":    "homelab-1",
			"node_name":  "Homelab 1",
			"node_token": nodeTok,
			"tags":       []string{"homelab", "kvm"},
		})
	}))
	defer ts.Close()

	envPath := filepath.Join(t.TempDir(), "etc-litchi", "node.env")

	// Rejected token must NOT create the env file or leak the join token in the error.
	if _, err := Enroll(context.Background(), EnrollConfig{
		ServerURL:  ts.URL,
		JoinToken:  "litchi_join_wrongtoken",
		EnvOutPath: envPath,
	}); err == nil {
		t.Fatal("expected invalid join token to fail")
	} else if strings.Contains(err.Error(), "litchi_join_wrongtoken") {
		t.Fatalf("error leaked raw join token: %v", err)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("env file should not exist after failed enrollment")
	}

	// Valid enrollment using ws:// URL succeeds and writes 0600 env file.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/node"
	res, err := Enroll(context.Background(), EnrollConfig{
		ServerURL:   wsURL,
		JoinToken:   joinTok,
		NodeName:    "Homelab 1",
		Tags:        []string{"homelab", "kvm"},
		Driver:      "incus",
		Profile:     "litchi-isolated",
		BaseImageVM: "litchi-base-vm",
		EnvOutPath:  envPath,
	})
	if err != nil {
		t.Fatalf("Enroll failed: %v", err)
	}
	if res.NodeID != "homelab-1" || res.NodeName != "Homelab 1" || res.ServerWS != wsURL {
		t.Fatalf("unexpected EnrollResult: %+v", res)
	}

	fi, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("env file mode = %o, want 0600", perm)
	}

	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	content := string(raw)
	for _, wantLine := range []string{
		"LITCHI_SERVER_URL=" + wsURL,
		"LITCHI_NODE_ID=homelab-1",
		"LITCHI_NODE_NAME=Homelab 1",
		"LITCHI_NODE_TOKEN=" + nodeTok,
		"LITCHI_NODE_TAGS=homelab,kvm",
		"LITCHI_DRIVER=incus",
		"LITCHI_PROFILE=litchi-isolated",
		"LITCHI_BASE_IMAGE_VM=litchi-base-vm",
	} {
		if !strings.Contains(content, wantLine) {
			t.Fatalf("env file missing %q:\n%s", wantLine, content)
		}
	}
}
