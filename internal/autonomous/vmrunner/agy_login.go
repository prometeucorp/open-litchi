package vmrunner

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/autonomous/vmrunner/adapters"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
)

const (
	agyAuthRequestPrefix = "agy-auth-"

	agyAuthQuestion = "Sign in with your Google account to authenticate Antigravity."
	agyAuthReason   = "1. Open the Google sign-in link above.\n2. Complete sign-in and copy the authorization code (or full callback URL).\n3. Paste it below and click Complete sign-in."

	maxAgyLoginCaptureBytes = 16 * 1024
)

var (
	agyLoginStatusTimeout = 5 * time.Second
	agyLoginURLTimeout    = 10 * time.Second
	agyLoginReplyTimeout  = 15 * time.Minute
	agyLoginSubmitTimeout = 30 * time.Second

	agyGoogleOAuthURLRe = regexp.MustCompile(`https://accounts\.google\.com/[^\s"'<>]+`)
	agyAnyHTTPSURLRe    = regexp.MustCompile(`https?://[^\s"'<>]+`)
)

func isAgyCLIAdapter(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "antigravity", "agy":
		return true
	default:
		return false
	}
}

func agyHasDirectAuth(env map[string]string) bool {
	if strings.TrimSpace(env["GEMINI_API_KEY"]) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(env["AGY_ADC_AUTH"]), "true") {
		return true
	}
	if strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS"]) != "" {
		return true
	}
	if strings.TrimSpace(env["GOOGLE_APPLICATION_CREDENTIALS_JSON"]) != "" {
		return true
	}
	return false
}

func stripLinuxDBusEnv(envMap map[string]string, goos string) {
	if goos == "linux" {
		delete(envMap, "DBUS_SESSION_BUS_ADDRESS")
	}
}

func buildAgyLoginEnv(sessionEnv map[string]string) (map[string]string, []string) {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range sessionEnv {
		envMap[k] = v
	}
	envMap["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	stripLinuxDBusEnv(envMap, runtime.GOOS)

	envList := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envList = append(envList, k+"="+v)
	}
	return envMap, envList
}

func (r *Runner) resolveAgyBin() string {
	if bin := strings.TrimSpace(r.cfg.AgyBin); bin != "" {
		return bin
	}
	if bin := strings.TrimSpace(os.Getenv("LITCHI_AGY_BIN")); bin != "" {
		return bin
	}
	return "agy"
}

func (r *Runner) ctxOrBackground() context.Context {
	return r.daemon.Context()
}

func (r *Runner) checkAgyLoginStatus(ctx context.Context, envList []string) error {
	statusCtx, cancel := context.WithTimeout(ctx, agyLoginStatusTimeout)
	defer cancel()

	cmd := exec.CommandContext(statusCtx, r.resolveAgyBin(), "login", "--status")
	if ws := r.daemon.Workspace(); ws != "" {
		cmd.Dir = ws
	}
	cmd.Env = envList
	return cmd.Run()
}

type agyLoginProc struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdinMu   sync.Mutex
	stdinOnce sync.Once
	done      chan struct{}

	mu        sync.Mutex
	waitErr   error
	stderrBuf bytes.Buffer
	stdoutBuf bytes.Buffer
}

func (p *agyLoginProc) closeStdin() {
	if p == nil || p.stdin == nil {
		return
	}
	p.stdinOnce.Do(func() {
		p.stdinMu.Lock()
		_ = p.stdin.Close()
		p.stdinMu.Unlock()
	})
}

func (p *agyLoginProc) submitCode(code string) error {
	if p == nil || p.stdin == nil {
		return errors.New("agy login stdin is not available")
	}
	p.stdinMu.Lock()
	_, err := io.WriteString(p.stdin, strings.TrimSpace(code)+"\n")
	p.stdinMu.Unlock()
	p.closeStdin()
	return err
}

func (p *agyLoginProc) kill() {
	if p == nil {
		return
	}
	p.closeStdin()
	if p.cmd != nil && p.cmd.Process != nil {
		pid := p.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = p.cmd.Process.Signal(syscall.SIGTERM)

		timer := time.NewTimer(1500 * time.Millisecond)
		select {
		case <-p.done:
			timer.Stop()
			return
		case <-timer.C:
		}

		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

func (p *agyLoginProc) getWaitErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *agyLoginProc) stderrString() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.TrimSpace(p.stderrBuf.String())
}

func (p *agyLoginProc) diagnosticError() string {
	p.mu.Lock()
	stderr := strings.TrimSpace(p.stderrBuf.String())
	stdout := strings.TrimSpace(p.stdoutBuf.String())
	waitErr := p.waitErr
	p.mu.Unlock()

	if stderr != "" {
		return sanitize.SanitizeString(stderr)
	}
	if stdout != "" {
		return sanitize.SanitizeString(stdout)
	}
	if waitErr != nil {
		return waitErr.Error()
	}
	return "unknown error"
}

func appendCapped(buf *bytes.Buffer, s string, maxBytes int) {
	if maxBytes <= 0 || buf.Len() >= maxBytes {
		return
	}
	rem := maxBytes - buf.Len()
	if len(s) > rem {
		s = s[:rem]
	}
	_, _ = buf.WriteString(s)
}

func extractAgyOAuthURL(text string) string {
	match := agyGoogleOAuthURLRe.FindString(text)
	if match == "" {
		return ""
	}
	match = strings.TrimRight(match, ".,;)")
	u, err := url.Parse(match)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Host, "accounts.google.com") {
		return ""
	}
	return match
}

func (r *Runner) spawnAgyLoginProcess(ctx context.Context, envList []string) (*agyLoginProc, string, error) {
	bin := r.resolveAgyBin()
	cmd := exec.Command(bin, "login", "--no-browser")
	if ws := r.daemon.Workspace(); ws != "" {
		cmd.Dir = ws
	}
	cmd.Env = envList
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", fmt.Errorf("agy login stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, "", fmt.Errorf("agy login stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, "", fmt.Errorf("agy login stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, "", fmt.Errorf("start %s login --no-browser: %w", bin, err)
	}

	proc := &agyLoginProc{
		cmd:   cmd,
		stdin: stdin,
		done:  make(chan struct{}),
	}

	urlCh := make(chan string, 1)
	var urlOnce sync.Once
	reportURL := func(candidate string) {
		if u := extractAgyOAuthURL(candidate); u != "" {
			urlOnce.Do(func() {
				urlCh <- u
			})
		}
	}

	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		br := bufio.NewReaderSize(stdout, 32*1024)
		for {
			chunk, rErr := br.ReadString('\n')
			if len(chunk) > 0 {
				proc.mu.Lock()
				appendCapped(&proc.stdoutBuf, chunk, maxAgyLoginCaptureBytes)
				proc.mu.Unlock()
				reportURL(chunk)
			}
			if rErr != nil {
				return
			}
		}
	}()
	go func() {
		defer readersWG.Done()
		br := bufio.NewReaderSize(stderr, 16*1024)
		for {
			chunk, rErr := br.ReadString('\n')
			if len(chunk) > 0 {
				proc.mu.Lock()
				appendCapped(&proc.stderrBuf, chunk, maxAgyLoginCaptureBytes)
				proc.mu.Unlock()
				reportURL(chunk)
			}
			if rErr != nil {
				return
			}
		}
	}()

	go func() {
		readersWG.Wait()
		waitErr := cmd.Wait()
		proc.mu.Lock()
		proc.waitErr = waitErr
		proc.mu.Unlock()
		close(proc.done)
	}()

	urlTimer := time.NewTimer(agyLoginURLTimeout)
	defer urlTimer.Stop()

	select {
	case authURL := <-urlCh:
		return proc, authURL, nil
	case <-proc.done:
		select {
		case authURL := <-urlCh:
			return proc, authURL, nil
		default:
		}
		return nil, "", fmt.Errorf("agy login --no-browser exited before providing OAuth URL: %s", proc.diagnosticError())
	case <-urlTimer.C:
		proc.kill()
		return nil, "", errors.New("timed out waiting for Google OAuth URL from agy login --no-browser")
	case <-ctx.Done():
		proc.kill()
		return nil, "", ctx.Err()
	}
}

type agyLoginFlowSpec struct {
	gen          uint64
	startCfg     adapters.StartConfig
	agyEnvList   []string
	initialError string
}

func (r *Runner) emitAgyLoginHumanRequest(reqID, authURL string, attempt int, previousError string) {
	r.emitEvent(aprotocol.EventHumanRequest, map[string]any{
		"request_id":             reqID,
		"kind":                   "auth_login",
		"provider":               "antigravity",
		"auth_url":               authURL,
		"question":               agyAuthQuestion,
		"reason":                 agyAuthReason,
		"needs_browser_takeover": false,
		"attempt":                attempt,
		"previous_error":         previousError,
	})
}

func (r *Runner) unregisterPendingHuman(reqID string) {
	if reqID == "" {
		return
	}
	r.mu.Lock()
	delete(r.pendingHuman, reqID)
	if r.lastHumanReqID == reqID {
		r.lastHumanReqID = ""
	}
	r.mu.Unlock()
}

func (r *Runner) cancelAgyLogin() {
	r.mu.Lock()
	cancel := r.agyLoginCancel
	done := r.agyLoginDone
	r.agyLoginCancel = nil
	r.agyLoginActive = false
	r.agyLoginDone = nil

	var authChans []chan string
	for id, ch := range r.pendingHuman {
		if strings.HasPrefix(id, agyAuthRequestPrefix) {
			delete(r.pendingHuman, id)
			if r.lastHumanReqID == id {
				r.lastHumanReqID = ""
			}
			authChans = append(authChans, ch)
		}
	}
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, ch := range authChans {
		close(ch)
	}
	if done != nil {
		<-done
	}
}

func (r *Runner) startAgyLoginFlow(ctx context.Context, spec agyLoginFlowSpec) error {
	r.cancelAgyLogin()

	parentCtx := r.ctxOrBackground()
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}

	proc, authURL, err := r.spawnAgyLoginProcess(ctx, spec.agyEnvList)
	if err != nil {
		return err
	}

	loginCtx, loginCancel := context.WithCancel(parentCtx)
	reqID := agyAuthRequestPrefix + uuid.NewString()
	replyCh := make(chan string, 1)
	done := make(chan struct{})

	r.mu.Lock()
	if parentCtx.Err() != nil || r.agentGen != spec.gen {
		r.mu.Unlock()
		loginCancel()
		proc.kill()
		return context.Canceled
	}
	r.adapter = nil
	r.agyLoginActive = true
	r.agyLoginCancel = loginCancel
	r.agyLoginDone = done
	r.pendingHuman[reqID] = replyCh
	r.lastHumanReqID = reqID
	r.mu.Unlock()

	r.emitAgyLoginHumanRequest(reqID, authURL, 1, spec.initialError)
	r.emitStateSync(ctx, aprotocol.RunStateNeedsHuman, "Waiting for Google Antigravity sign-in", reqID, nil)

	go r.runAgyLoginLoop(loginCtx, loginCancel, done, spec, proc, reqID, replyCh, 1)
	return nil
}

func (r *Runner) runAgyLoginLoop(
	loginCtx context.Context,
	loginCancel context.CancelFunc,
	done chan struct{},
	spec agyLoginFlowSpec,
	proc *agyLoginProc,
	reqID string,
	replyCh chan string,
	attempt int,
) {
	currentProc := proc
	currentReqID := reqID
	currentReplyCh := replyCh

	clearLoginState := func() {
		r.mu.Lock()
		if r.agyLoginDone == done {
			r.agyLoginActive = false
			r.agyLoginCancel = nil
			r.agyLoginDone = nil
		}
		r.mu.Unlock()
	}

	defer func() {
		if currentProc != nil {
			currentProc.kill()
		}
		r.unregisterPendingHuman(currentReqID)
		loginCancel()
		clearLoginState()
		close(done)
	}()

	respawnForNextAttempt := func(nextAttempt int, prevErr string) bool {
		if currentProc != nil {
			currentProc.kill()
			currentProc = nil
		}
		r.unregisterPendingHuman(currentReqID)
		currentReqID = ""

		if loginCtx.Err() != nil {
			return false
		}

		nextProc, nextURL, err := r.spawnAgyLoginProcess(loginCtx, spec.agyEnvList)
		if err != nil {
			if loginCtx.Err() != nil {
				return false
			}
			errMsg := fmt.Sprintf("Failed to generate a new Antigravity sign-in link: %v", err)
			r.emitEvent(aprotocol.EventError, map[string]any{"message": errMsg})
			r.emitStateSync(loginCtx, aprotocol.RunStateFailed, errMsg, "", nil)
			return false
		}

		nextReqID := agyAuthRequestPrefix + uuid.NewString()
		nextReplyCh := make(chan string, 1)

		r.mu.Lock()
		if loginCtx.Err() != nil || r.agyLoginDone != done {
			r.mu.Unlock()
			nextProc.kill()
			return false
		}
		r.pendingHuman[nextReqID] = nextReplyCh
		r.lastHumanReqID = nextReqID
		r.mu.Unlock()

		currentProc = nextProc
		currentReqID = nextReqID
		currentReplyCh = nextReplyCh
		attempt = nextAttempt

		r.emitAgyLoginHumanRequest(nextReqID, nextURL, nextAttempt, prevErr)
		r.emitStateSync(loginCtx, aprotocol.RunStateNeedsHuman, "Waiting for Google Antigravity sign-in", nextReqID, nil)
		return true
	}

	for {
		idleTimer := time.NewTimer(agyLoginReplyTimeout)
		var (
			reply string
			ok    bool
		)
		select {
		case reply, ok = <-currentReplyCh:
			idleTimer.Stop()
			if !ok {
				return
			}
		case <-loginCtx.Done():
			idleTimer.Stop()
			return
		case <-idleTimer.C:
			if currentProc != nil {
				currentProc.kill()
				currentProc = nil
			}
			r.unregisterPendingHuman(currentReqID)
			currentReqID = ""
			clearLoginState()
			r.emitEvent(aprotocol.EventProgress, map[string]any{
				"phase":   "auth",
				"summary": "Sign-in link expired. Send a message to generate a new link.",
			})
			r.emitEvent(aprotocol.EventLog, map[string]any{
				"source": "agy.login",
				"text":   "Google Antigravity OAuth login link expired after inactivity; send a new message to generate a fresh link.",
			})
			r.emitStateSync(loginCtx, aprotocol.RunStateReadyForReview, "Sign-in link expired. Send a message to generate a new link.", "", nil)
			return
		}

		if loginCtx.Err() != nil {
			return
		}

		trimmed := strings.TrimSpace(reply)
		lower := strings.ToLower(trimmed)

		switch lower {
		case "cancel", "cancelar":
			if currentProc != nil {
				currentProc.kill()
				currentProc = nil
			}
			r.unregisterPendingHuman(currentReqID)
			currentReqID = ""
			clearLoginState()
			const cancelMsg = "Google Antigravity sign-in cancelled."
			r.emitEvent(aprotocol.EventError, map[string]any{
				"message": cancelMsg,
			})
			r.emitStateSync(loginCtx, aprotocol.RunStateFailed, cancelMsg, "", nil)
			return

		case "retry", "new link", "generate new link", "novo link", "gerar novo link":
			if !respawnForNextAttempt(attempt, "") {
				return
			}
			continue
		}

		if trimmed == "" {
			if !respawnForNextAttempt(attempt+1, "No authorization code was provided. A new sign-in link has been generated — open it and paste the code from Google.") {
				return
			}
			continue
		}

		_ = currentProc.submitCode(trimmed)

		submitTimer := time.NewTimer(agyLoginSubmitTimeout)
		var timedOut bool
		select {
		case <-currentProc.done:
			submitTimer.Stop()
		case <-loginCtx.Done():
			submitTimer.Stop()
			return
		case <-submitTimer.C:
			timedOut = true
		}

		if timedOut {
			if !respawnForNextAttempt(attempt+1, "Timed out validating the authorization code with Google. A new sign-in link has been generated — please try again.") {
				return
			}
			continue
		}

		waitErr := currentProc.getWaitErr()
		stderrText := currentProc.stderrString()
		currentProc = nil
		r.unregisterPendingHuman(currentReqID)
		currentReqID = ""

		if loginCtx.Err() != nil {
			return
		}

		if waitErr != nil {
			prevErr := sanitizeAgyLoginError(stderrText, trimmed, waitErr)
			if !respawnForNextAttempt(attempt+1, prevErr) {
				return
			}
			continue
		}

		if statusErr := r.checkAgyLoginStatus(loginCtx, spec.agyEnvList); statusErr != nil {
			if loginCtx.Err() != nil {
				return
			}
			prevErr := sanitizeAgyLoginError(stderrText, trimmed, statusErr)
			if !respawnForNextAttempt(attempt+1, prevErr) {
				return
			}
			continue
		}

		r.emitEvent(aprotocol.EventProgress, map[string]any{
			"phase":   "auth",
			"summary": "Sign-in complete — starting Antigravity...",
		})
		r.emitStateSync(loginCtx, aprotocol.RunStateRunning, "Sign-in complete — starting Antigravity...", "", nil)

		r.mu.Lock()
		canceled := loginCtx.Err() != nil || r.agyLoginDone != done || r.agentGen != spec.gen
		if !canceled {
			r.agyLoginActive = false
			r.agyLoginCancel = nil
			r.agyLoginDone = nil
		}
		r.mu.Unlock()
		if canceled {
			return
		}

		adapter, err := r.startAgyAdapter(r.ctxOrBackground(), spec.gen, spec.startCfg)
		if err != nil {
			r.mu.Lock()
			superseded := r.agentGen != spec.gen || r.ctxOrBackground().Err() != nil
			r.mu.Unlock()
			if !superseded {
				r.emitEvent(aprotocol.EventError, map[string]any{"message": err.Error()})
				r.emitStateSync(r.ctxOrBackground(), aprotocol.RunStateFailed, err.Error(), "", nil)
			}
			return
		}

		adapterDone := false
		select {
		case <-adapter.Done():
			adapterDone = true
		default:
		}

		r.mu.Lock()
		superseded := r.agentGen != spec.gen
		if !superseded && !r.agyLoginActive && !adapterDone {
			r.adapter = adapter
		}
		r.mu.Unlock()

		if superseded {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adapter.Stop(stopCtx)
			stopCancel()
		}
		return
	}
}

func (r *Runner) handleAgyAuthRequired(gen uint64, staleAdapter adapters.Adapter, reason string) {
	parentCtx := r.ctxOrBackground()
	if parentCtx.Err() != nil {
		return
	}

	r.mu.Lock()
	if r.agentGen != gen || r.agyLoginActive {
		r.mu.Unlock()
		return
	}
	if r.adapter == staleAdapter {
		r.adapter = nil
	}
	runID, envID, internalURL, envCopy, authCopy := r.snapshotAgentRuntimeLocked()
	prompt := r.lastPrompt
	instructions := r.lastInstructions
	r.mu.Unlock()

	agyEnvMap, agyEnvList := buildAgyLoginEnv(envCopy)
	if agyHasDirectAuth(agyEnvMap) {
		msg := strings.TrimSpace(reason)
		if msg == "" {
			msg = "Antigravity authentication required"
		}
		r.emitEvent(aprotocol.EventError, map[string]any{"message": msg})
		r.emitState(aprotocol.RunStateFailed, msg, "", nil)
		return
	}

	startCfg := r.newAgyStartConfig(runID, envID, internalURL, prompt, instructions, envCopy, authCopy)
	spec := agyLoginFlowSpec{
		gen:          gen,
		startCfg:     startCfg,
		agyEnvList:   agyEnvList,
		initialError: formatMidSessionAuthReason(reason),
	}

	if err := r.startAgyLoginFlow(parentCtx, spec); err != nil {
		if parentCtx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		r.emitEvent(aprotocol.EventError, map[string]any{"message": err.Error()})
		r.emitState(aprotocol.RunStateFailed, err.Error(), "", nil)
	}
}

func formatMidSessionAuthReason(reason string) string {
	lower := strings.ToLower(reason)
	if strings.Contains(lower, "expired") {
		return "Your Google Antigravity session has expired. Sign in again to continue."
	}
	return "Google Antigravity requires re-authentication. Sign in again to continue."
}

func sanitizeAgyLoginError(stderr, submittedCode string, waitErr error) string {
	cleaned := redactSubmittedCode(stderr, submittedCode)
	cleaned = sanitize.SanitizeString(cleaned)
	lower := strings.ToLower(cleaned)

	switch {
	case strings.Contains(lower, "state mismatch") || strings.Contains(lower, "invalid_state"):
		return "The authorization code does not match the current link (state mismatch). A new sign-in link has been generated — use the new link above."
	case strings.Contains(lower, "invalid_grant") || strings.Contains(lower, "invalid code") ||
		strings.Contains(lower, "malformed") || strings.Contains(lower, "expired") ||
		strings.Contains(lower, "bad request"):
		return "Invalid or expired authorization code. A new sign-in link has been generated."
	case strings.Contains(lower, "access_denied"):
		return "Google sign-in was denied. A new sign-in link has been generated if you would like to try again."
	case strings.Contains(lower, "empty") || strings.Contains(lower, "eof") ||
		strings.Contains(lower, "no code") || strings.Contains(lower, "missing code"):
		return "Missing or incomplete authorization code. A new sign-in link has been generated — paste the full code or callback URL."
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "tls") || strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "network"):
		return "Network error while validating Google sign-in. A new sign-in link has been generated — please try again."
	}

	if snippet := compactSafeDiagnostic(cleaned); snippet != "" {
		return fmt.Sprintf("Could not verify Google sign-in (%s). A new sign-in link has been generated — please try again.", snippet)
	}
	if waitErr != nil {
		return "Could not validate the authorization code with Google. A new sign-in link has been generated — please try again."
	}
	return "Sign-in could not be confirmed by Antigravity. A new sign-in link has been generated — please try again."
}

func redactSubmittedCode(text, submittedCode string) string {
	if text == "" {
		return ""
	}
	out := text
	code := strings.TrimSpace(submittedCode)
	if code != "" {
		out = strings.ReplaceAll(out, code, "[REDACTED]")
		if parsed, err := url.Parse(code); err == nil {
			q := parsed.Query()
			for _, param := range []string{"code", "state", "token", "access_token", "refresh_token"} {
				if v := strings.TrimSpace(q.Get(param)); v != "" {
					out = strings.ReplaceAll(out, v, "[REDACTED]")
				}
			}
		}
	}
	out = agyAnyHTTPSURLRe.ReplaceAllString(out, "[url]")
	return out
}

func compactSafeDiagnostic(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	if len(joined) > 140 {
		joined = joined[:137] + "..."
	}
	return joined
}
