package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultHTTPTimeout    = 5 * time.Minute
	defaultPollInterval   = 1500 * time.Millisecond
	maxAPIErrorBodyBytes  = 64 * 1024
	wsReadLimitBytes      = 16 << 20 // 16 MiB matching control plane /tcp
)

// Client talks strictly to Open Litchi v2 REST & WebSocket APIs.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewClient constructs a v2 API client for serverBaseURL.
func NewClient(serverBaseURL, token string, httpClient *http.Client) (*Client, error) {
	norm, err := NormalizeServerURL(serverBaseURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &Client{
		baseURL:    norm,
		token:      strings.TrimSpace(token),
		httpClient: httpClient,
	}, nil
}

// BaseURL returns the normalized Control Plane HTTP base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) authHeader() http.Header {
	h := make(http.Header)
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	return h
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody any, respOut any) (int, []byte, error) {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("build request %s %s: %w", method, path, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read response from %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, rawResp, parseAPIError(resp.StatusCode, rawResp)
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return resp.StatusCode, rawResp, fmt.Errorf("decode response from %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, rawResp, nil
}

func parseAPIError(statusCode int, body []byte) *APIError {
	apiErr := &APIError{
		StatusCode: statusCode,
		RawBody:    strings.TrimSpace(string(body)),
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, apiErr)
	}
	return apiErr
}

// GetServerInfo calls GET /api/v1/server/info.
func (c *Client) GetServerInfo(ctx context.Context) (*ServerInfo, error) {
	var info ServerInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/server/info", nil, nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ListEnvironments calls GET /api/v1/environments.
func (c *Client) ListEnvironments(ctx context.Context, projectID, state string, includeDestroyed bool) ([]Environment, error) {
	q := url.Values{}
	if strings.TrimSpace(projectID) != "" {
		q.Set("project_id", strings.TrimSpace(projectID))
	}
	if strings.TrimSpace(state) != "" {
		q.Set("state", strings.TrimSpace(state))
	}
	if includeDestroyed {
		q.Set("include_destroyed", "true")
	}

	_, raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/environments", q, nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeEnvironmentList(raw)
}

func decodeEnvironmentList(raw []byte) ([]Environment, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var envs []Environment
		if err := json.Unmarshal(trimmed, &envs); err != nil {
			return nil, fmt.Errorf("decode environments list: %w", err)
		}
		return envs, nil
	}
	var wrapped struct {
		Environments []Environment `json:"environments"`
	}
	if err := json.Unmarshal(trimmed, &wrapped); err != nil {
		return nil, fmt.Errorf("decode environments wrapper: %w", err)
	}
	return wrapped.Environments, nil
}

// CreateEnvironmentResult holds the parsed response and HTTP status from POST /api/v1/environments.
type CreateEnvironmentResult struct {
	StatusCode  int
	Environment Environment
	Previews    []Preview
	Services    []ServiceStatus
}

// CreateEnvironment calls POST /api/v1/environments (handling 200, 201, and 202).
func (c *Client) CreateEnvironment(ctx context.Context, req CreateEnvironmentRequest) (*CreateEnvironmentResult, error) {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/environments", nil, req, nil)
	if err != nil {
		return nil, err
	}
	detail, err := decodeEnvironmentOrDetail(raw)
	if err != nil {
		return nil, err
	}
	return &CreateEnvironmentResult{
		StatusCode:  status,
		Environment: detail.Environment,
		Previews:    detail.Previews,
		Services:    detail.Services,
	}, nil
}

// GetEnvironment calls GET /api/v1/environments/{id}.
func (c *Client) GetEnvironment(ctx context.Context, id string) (*EnvironmentDetail, error) {
	path := "/api/v1/environments/" + url.PathEscape(id)
	_, raw, err := c.doJSON(ctx, http.MethodGet, path, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeEnvironmentOrDetail(raw)
}

// GetEnvironmentByExternalID calls GET /api/v1/environments/{external_id}?by=external_id.
func (c *Client) GetEnvironmentByExternalID(ctx context.Context, externalID string) (*EnvironmentDetail, error) {
	path := "/api/v1/environments/" + url.PathEscape(externalID)
	q := url.Values{}
	q.Set("by", "external_id")
	_, raw, err := c.doJSON(ctx, http.MethodGet, path, q, nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeEnvironmentOrDetail(raw)
}

func decodeEnvironmentOrDetail(raw []byte) (*EnvironmentDetail, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return &EnvironmentDetail{}, nil
	}
	// Check whether the JSON object wraps {"environment": {...}, "services": ..., "previews": ...}
	// or is a flat Environment object directly.
	var probe struct {
		Environment json.RawMessage `json:"environment"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return nil, fmt.Errorf("decode environment JSON: %w", err)
	}
	if len(bytes.TrimSpace(probe.Environment)) > 0 && !bytes.Equal(bytes.TrimSpace(probe.Environment), []byte("null")) {
		var detail EnvironmentDetail
		if err := json.Unmarshal(trimmed, &detail); err != nil {
			return nil, fmt.Errorf("decode environment detail: %w", err)
		}
		return &detail, nil
	}
	var env Environment
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("decode environment: %w", err)
	}
	return &EnvironmentDetail{Environment: env}, nil
}

// GetConnection calls GET /api/v1/environments/{id}/connection.
func (c *Client) GetConnection(ctx context.Context, id string) (*EnvironmentConnectionInfo, error) {
	path := "/api/v1/environments/" + url.PathEscape(id) + "/connection"
	var info EnvironmentConnectionInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// HibernateEnvironment calls POST /api/v1/environments/{id}/hibernate.
func (c *Client) HibernateEnvironment(ctx context.Context, id string, force bool) (*Environment, error) {
	path := "/api/v1/environments/" + url.PathEscape(id) + "/hibernate"
	q := url.Values{}
	var body any
	if force {
		q.Set("force", "true")
		body = map[string]bool{"force": true}
	}
	_, raw, err := c.doJSON(ctx, http.MethodPost, path, q, body, nil)
	if err != nil {
		return nil, err
	}
	detail, err := decodeEnvironmentOrDetail(raw)
	if err != nil {
		return nil, err
	}
	return &detail.Environment, nil
}

// ResumeEnvironment calls POST /api/v1/environments/{id}/resume.
func (c *Client) ResumeEnvironment(ctx context.Context, id string, req ResumeEnvironmentRequest) (*CreateEnvironmentResult, error) {
	path := "/api/v1/environments/" + url.PathEscape(id) + "/resume"
	status, raw, err := c.doJSON(ctx, http.MethodPost, path, nil, req, nil)
	if err != nil {
		return nil, err
	}
	detail, err := decodeEnvironmentOrDetail(raw)
	if err != nil {
		return nil, err
	}
	return &CreateEnvironmentResult{
		StatusCode:  status,
		Environment: detail.Environment,
		Previews:    detail.Previews,
		Services:    detail.Services,
	}, nil
}

// DeleteEnvironment calls DELETE /api/v1/environments/{id}.
func (c *Client) DeleteEnvironment(ctx context.Context, id string, force bool) error {
	path := "/api/v1/environments/" + url.PathEscape(id)
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	_, _, err := c.doJSON(ctx, http.MethodDelete, path, q, nil, nil)
	return err
}

// AddSSHKeys calls POST /api/v1/environments/{id}/ssh-keys.
func (c *Client) AddSSHKeys(ctx context.Context, id string, pubKeys []string) error {
	path := "/api/v1/environments/" + url.PathEscape(id) + "/ssh-keys"
	_, _, err := c.doJSON(ctx, http.MethodPost, path, nil, AddSSHKeysRequest{SSHPublicKeys: pubKeys}, nil)
	return err
}

// ListPreviews calls GET /api/v1/environments/{id}/previews.
func (c *Client) ListPreviews(ctx context.Context, id string) ([]Preview, error) {
	path := "/api/v1/environments/" + url.PathEscape(id) + "/previews"
	_, raw, err := c.doJSON(ctx, http.MethodGet, path, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var previews []Preview
		if err := json.Unmarshal(trimmed, &previews); err != nil {
			return nil, fmt.Errorf("decode previews list: %w", err)
		}
		return previews, nil
	}
	var wrapped struct {
		Previews []Preview `json:"previews"`
	}
	if err := json.Unmarshal(trimmed, &wrapped); err != nil {
		return nil, fmt.Errorf("decode previews wrapper: %w", err)
	}
	return wrapped.Previews, nil
}

// MintPreviewAuthURL calls POST /api/v1/environments/{id}/previews/{preview_id}/auth-url.
func (c *Client) MintPreviewAuthURL(ctx context.Context, envID, previewID string) (*PreviewAuthURLResponse, error) {
	path := "/api/v1/environments/" + url.PathEscape(envID) + "/previews/" + url.PathEscape(previewID) + "/auth-url"
	var resp PreviewAuthURLResponse
	if _, _, err := c.doJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WaitEnvironmentReady streams /ws/v1/environments/{id}/events to logOut (stderr)
// until the environment enters "running" (or fails with "error"/"destroyed").
// If the WebSocket disconnects before completion, it falls back to polling GET.
func (c *Client) WaitEnvironmentReady(ctx context.Context, envID string, logOut io.Writer) (*Environment, error) {
	wsURL, err := BuildWebSocketURL(c.baseURL, "/ws/v1/environments/"+url.PathEscape(envID)+"/events", nil)
	if err != nil {
		return nil, err
	}

	ws, resp, dialErr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: c.wsHTTPClient(),
		HTTPHeader: c.authHeader(),
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if dialErr == nil {
		defer ws.Close(websocket.StatusNormalClosure, "")
		ws.SetReadLimit(4 << 20)

		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// WS closed before terminal state; fall through to polling check.
				break
			}
			var ev EnvEventEnvelope
			if err := json.Unmarshal(data, &ev); err != nil {
				continue
			}

			logEventToStderr(logOut, &ev)

			state, errMsg := extractEnvelopeState(&ev)
			var env *Environment
			if ev.Environment != nil {
				env = ev.Environment
			}

			switch state {
			case "running":
				if env != nil && env.ID != "" {
					return env, nil
				}
				detail, err := c.GetEnvironment(ctx, envID)
				if err != nil {
					return nil, err
				}
				return &detail.Environment, nil
			case "error":
				msg := firstNonEmpty(errMsg, ev.Error)
				if msg == "" && env != nil {
					msg = env.ErrorMessage
				}
				if msg == "" {
					msg = ev.Message
				}
				if msg == "" {
					msg = "environment entered error state"
				}
				return nil, fmt.Errorf("environment %s failed: %s", envID, msg)
			case "destroyed":
				return nil, fmt.Errorf("environment %s was destroyed while starting", envID)
			}
		}
	} else if logOut != nil {
		fmt.Fprintf(logOut, "litchi: event stream unavailable (%v), polling status...\n", dialErr)
	}

	return c.pollEnvironmentReady(ctx, envID, logOut)
}

func (c *Client) pollEnvironmentReady(ctx context.Context, envID string, logOut io.Writer) (*Environment, error) {
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()

	lastState := ""
	for {
		detail, err := c.GetEnvironment(ctx, envID)
		if err != nil {
			return nil, err
		}
		env := detail.Environment
		if env.State != lastState && logOut != nil {
			fmt.Fprintf(logOut, "litchi: environment %s state=%s\n", envID, env.State)
			lastState = env.State
		}
		switch env.State {
		case "running":
			return &env, nil
		case "error":
			msg := env.ErrorMessage
			if msg == "" {
				msg = "environment entered error state"
			}
			return nil, fmt.Errorf("environment %s failed: %s", envID, msg)
		case "destroyed":
			return nil, fmt.Errorf("environment %s was destroyed while starting", envID)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func extractEnvelopeState(ev *EnvEventEnvelope) (state string, errMsg string) {
	if ev == nil {
		return "", ""
	}
	if ev.Environment != nil {
		state = ev.Environment.State
		errMsg = ev.Environment.ErrorMessage
	}
	if state == "" {
		state = ev.State
	}
	if errMsg == "" {
		errMsg = ev.Error
	}
	var payload json.RawMessage
	if ev.Event != nil && len(ev.Event.Payload) > 0 {
		payload = ev.Event.Payload
	} else if len(ev.Payload) > 0 {
		payload = ev.Payload
	}
	if len(payload) > 0 {
		var p struct {
			State string `json:"state"`
			To    string `json:"to"`
			Error string `json:"error"`
		}
		if json.Unmarshal(payload, &p) == nil {
			if state == "" {
				state = firstNonEmpty(p.State, p.To)
			}
			if errMsg == "" {
				errMsg = p.Error
			}
		}
	}
	return state, errMsg
}

func logEventToStderr(w io.Writer, ev *EnvEventEnvelope) {
	if w == nil || ev == nil {
		return
	}
	kind := firstNonEmpty(ev.Kind, ev.Type)
	if kind == "event" && ev.Event != nil && ev.Event.Type != "" {
		kind = ev.Event.Type
	}

	var payload json.RawMessage
	if ev.Event != nil && len(ev.Event.Payload) > 0 {
		payload = ev.Event.Payload
	} else {
		payload = ev.Payload
	}

	switch kind {
	case "log":
		msg := strings.TrimSpace(ev.Message)
		if msg == "" && len(payload) > 0 {
			var p struct {
				Message string `json:"message"`
				Line    string `json:"line"`
				Text    string `json:"text"`
			}
			if json.Unmarshal(payload, &p) == nil {
				msg = strings.TrimSpace(firstNonEmpty(p.Message, p.Line, p.Text))
			}
		}
		if msg != "" {
			fmt.Fprintf(w, "litchi: %s\n", msg)
		}
	case "environment", "state_change":
		state, _ := extractEnvelopeState(ev)
		if state != "" {
			fmt.Fprintf(w, "litchi: environment state=%s\n", state)
		}
	case "service":
		if ev.Service != nil && ev.Service.Name != "" {
			fmt.Fprintf(w, "litchi: service %s status=%s\n", ev.Service.Name, firstNonEmpty(ev.Service.EffectiveStatus(), "unknown"))
		}
	case "preview":
		if ev.Preview != nil && ev.Preview.URL != "" {
			fmt.Fprintf(w, "litchi: preview ready %s -> %s\n", ev.Preview.Name, ev.Preview.URL)
		}
	case "error":
		_, errMsg := extractEnvelopeState(ev)
		msg := firstNonEmpty(errMsg, ev.Error, ev.Message)
		if msg != "" {
			fmt.Fprintf(w, "litchi: error: %s\n", msg)
		}
	}
}

// DialEnvTCP opens a raw binary WebSocket to /ws/v1/environments/{id}/tcp?port=<port>.
// Auth is strictly sent via Authorization: Bearer header (never query param or cookie).
func (c *Client) DialEnvTCP(ctx context.Context, envID string, port int) (*websocket.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d (must be 1..65535)", port)
	}
	q := url.Values{}
	q.Set("port", strconv.Itoa(port))
	wsURL, err := BuildWebSocketURL(c.baseURL, "/ws/v1/environments/"+url.PathEscape(envID)+"/tcp", q)
	if err != nil {
		return nil, err
	}

	ws, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: c.wsHTTPClient(),
		HTTPHeader: c.authHeader(),
	})
	if err != nil {
		if resp != nil {
			var body []byte
			if resp.Body != nil {
				body, _ = io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBodyBytes))
				_ = resp.Body.Close()
			}
			return nil, parseAPIError(resp.StatusCode, body)
		}
		return nil, fmt.Errorf("dial tcp websocket: %w", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return ws, nil
}

// wsHTTPClient returns a shallow clone of c.httpClient with Timeout=0 so
// long-lived WebSocket streams are not killed by HTTP request timeouts.
func (c *Client) wsHTTPClient() *http.Client {
	if c.httpClient == nil {
		return &http.Client{}
	}
	clone := *c.httpClient
	clone.Timeout = 0
	return &clone
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// errUsage wraps argument/flag validation errors.
type errUsage struct {
	msg string
}

func (e errUsage) Error() string { return e.msg }

func isUsageError(err error) bool {
	var ue errUsage
	return errors.As(err, &ue)
}
