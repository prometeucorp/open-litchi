package vmagent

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

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/vmagent/adapters"
)

const (
	agyAuthRequestPrefix = "agy-auth-"

	agyAuthQuestion = "Faça login na sua conta Google para autenticar o Antigravity CLI (agy)."
	agyAuthReason   = "1. Abra o link do Google acima.\n2. Conclua o login e copie o código de autorização (ou a URL completa de callback).\n3. Cole abaixo e clique em Concluir login."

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

func (d *Daemon) resolveAgyBin() string {
	if bin := strings.TrimSpace(d.cfg.AgyBin); bin != "" {
		return bin
	}
	if bin := strings.TrimSpace(os.Getenv("LITCHI_AGY_BIN")); bin != "" {
		return bin
	}
	return "agy"
}

func (d *Daemon) ctxOrBackground() context.Context {
	if d.ctx != nil {
		return d.ctx
	}
	return context.Background()
}

func (d *Daemon) checkAgyLoginStatus(ctx context.Context, envList []string) error {
	statusCtx, cancel := context.WithTimeout(ctx, agyLoginStatusTimeout)
	defer cancel()

	cmd := exec.CommandContext(statusCtx, d.resolveAgyBin(), "login", "--status")
	if d.cfg.Workspace != "" {
		cmd.Dir = d.cfg.Workspace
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
		return adapters.SanitizeString(stderr)
	}
	if stdout != "" {
		return adapters.SanitizeString(stdout)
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

func (d *Daemon) spawnAgyLoginProcess(ctx context.Context, envList []string) (*agyLoginProc, string, error) {
	bin := d.resolveAgyBin()
	cmd := exec.Command(bin, "login", "--no-browser")
	if d.cfg.Workspace != "" {
		cmd.Dir = d.cfg.Workspace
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

func (d *Daemon) emitAgyLoginHumanRequest(reqID, authURL string, attempt int, previousError string) {
	d.emitEvent(protocol.EventHumanRequest, map[string]any{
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

func (d *Daemon) unregisterPendingHuman(reqID string) {
	if reqID == "" {
		return
	}
	d.mu.Lock()
	delete(d.pendingHuman, reqID)
	if d.lastHumanReqID == reqID {
		d.lastHumanReqID = ""
	}
	d.mu.Unlock()
}

func (d *Daemon) cancelAgyLogin() {
	d.mu.Lock()
	cancel := d.agyLoginCancel
	done := d.agyLoginDone
	d.agyLoginCancel = nil
	d.agyLoginActive = false
	d.agyLoginDone = nil

	var authChans []chan string
	for id, ch := range d.pendingHuman {
		if strings.HasPrefix(id, agyAuthRequestPrefix) {
			delete(d.pendingHuman, id)
			if d.lastHumanReqID == id {
				d.lastHumanReqID = ""
			}
			authChans = append(authChans, ch)
		}
	}
	d.mu.Unlock()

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

func (d *Daemon) startAgyLoginFlow(ctx context.Context, spec agyLoginFlowSpec) error {
	d.cancelAgyLogin()

	parentCtx := d.ctxOrBackground()
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}

	proc, authURL, err := d.spawnAgyLoginProcess(ctx, spec.agyEnvList)
	if err != nil {
		return err
	}

	loginCtx, loginCancel := context.WithCancel(parentCtx)
	reqID := agyAuthRequestPrefix + uuid.NewString()
	replyCh := make(chan string, 1)
	done := make(chan struct{})

	d.mu.Lock()
	if parentCtx.Err() != nil || d.agentGen != spec.gen {
		d.mu.Unlock()
		loginCancel()
		proc.kill()
		return context.Canceled
	}
	d.adapter = nil
	d.agyLoginActive = true
	d.agyLoginCancel = loginCancel
	d.agyLoginDone = done
	d.pendingHuman[reqID] = replyCh
	d.lastHumanReqID = reqID
	d.mu.Unlock()

	d.emitAgyLoginHumanRequest(reqID, authURL, 1, spec.initialError)
	d.emitStateSync(ctx, protocol.StateNeedsHuman, "Aguardando login do Google Antigravity", reqID, nil)

	go d.runAgyLoginLoop(loginCtx, loginCancel, done, spec, proc, reqID, replyCh, 1)
	return nil
}

func (d *Daemon) runAgyLoginLoop(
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

	defer func() {
		if currentProc != nil {
			currentProc.kill()
		}
		d.unregisterPendingHuman(currentReqID)
		loginCancel()
		d.mu.Lock()
		if d.agyLoginDone == done {
			d.agyLoginActive = false
			d.agyLoginCancel = nil
			d.agyLoginDone = nil
		}
		d.mu.Unlock()
		close(done)
	}()

	respawnForNextAttempt := func(nextAttempt int, prevErr string) bool {
		if currentProc != nil {
			currentProc.kill()
			currentProc = nil
		}
		d.unregisterPendingHuman(currentReqID)
		currentReqID = ""

		if loginCtx.Err() != nil {
			return false
		}

		nextProc, nextURL, err := d.spawnAgyLoginProcess(loginCtx, spec.agyEnvList)
		if err != nil {
			if loginCtx.Err() != nil {
				return false
			}
			errMsg := fmt.Sprintf("Falha ao gerar novo link de login do Antigravity: %v", err)
			d.emitEvent(protocol.EventError, map[string]any{"message": errMsg})
			d.emitStateSync(loginCtx, protocol.StateFailed, errMsg, "", nil)
			return false
		}

		nextReqID := agyAuthRequestPrefix + uuid.NewString()
		nextReplyCh := make(chan string, 1)

		d.mu.Lock()
		if loginCtx.Err() != nil || d.agyLoginDone != done {
			d.mu.Unlock()
			nextProc.kill()
			return false
		}
		d.pendingHuman[nextReqID] = nextReplyCh
		d.lastHumanReqID = nextReqID
		d.mu.Unlock()

		currentProc = nextProc
		currentReqID = nextReqID
		currentReplyCh = nextReplyCh
		attempt = nextAttempt

		d.emitAgyLoginHumanRequest(nextReqID, nextURL, nextAttempt, prevErr)
		d.emitStateSync(loginCtx, protocol.StateNeedsHuman, "Aguardando login do Google Antigravity", nextReqID, nil)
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
			d.unregisterPendingHuman(currentReqID)
			currentReqID = ""
			d.emitEvent(protocol.EventProgress, map[string]any{
				"phase":   "auth",
				"summary": "O link de login do Google Antigravity expirou por inatividade. Envie uma nova mensagem para gerar um novo link.",
			})
			d.emitEvent(protocol.EventLog, map[string]any{
				"source": "agy.login",
				"text":   "Google Antigravity OAuth login link expired after inactivity; send a new message to generate a fresh link.",
			})
			d.emitStateSync(loginCtx, protocol.StateReadyForReview, "Link de login do Google Antigravity expirou. Envie uma mensagem para gerar um novo link.", "", nil)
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
			d.unregisterPendingHuman(currentReqID)
			currentReqID = ""
			const cancelMsg = "Login do Google Antigravity cancelado pelo operador."
			d.emitEvent(protocol.EventError, map[string]any{
				"message": cancelMsg,
			})
			d.emitStateSync(loginCtx, protocol.StateFailed, cancelMsg, "", nil)
			return

		case "retry", "novo link", "gerar novo link":
			if !respawnForNextAttempt(attempt, "") {
				return
			}
			continue
		}

		if trimmed == "" {
			if !respawnForNextAttempt(attempt+1, "Nenhum código de autorização foi informado. Um novo link foi gerado — abra-o e cole o código exibido pelo Google.") {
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
			if !respawnForNextAttempt(attempt+1, "Tempo esgotado ao validar o código de autorização com o Google. Um novo link foi gerado — tente novamente.") {
				return
			}
			continue
		}

		waitErr := currentProc.getWaitErr()
		stderrText := currentProc.stderrString()
		currentProc = nil
		d.unregisterPendingHuman(currentReqID)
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

		if statusErr := d.checkAgyLoginStatus(loginCtx, spec.agyEnvList); statusErr != nil {
			if loginCtx.Err() != nil {
				return
			}
			prevErr := sanitizeAgyLoginError(stderrText, trimmed, statusErr)
			if !respawnForNextAttempt(attempt+1, prevErr) {
				return
			}
			continue
		}

		// Login succeeded and credentials are verified by `agy login --status`.
		d.emitEvent(protocol.EventProgress, map[string]any{
			"phase":   "auth",
			"summary": "Login concluído! Iniciando Antigravity...",
		})
		d.emitStateSync(loginCtx, protocol.StateRunning, "Login concluído! Iniciando Antigravity...", "", nil)

		d.mu.Lock()
		canceled := loginCtx.Err() != nil || d.agyLoginDone != done || d.agentGen != spec.gen
		if !canceled {
			d.agyLoginActive = false
			d.agyLoginCancel = nil
			d.agyLoginDone = nil
		}
		d.mu.Unlock()
		if canceled {
			return
		}

		adapter, err := d.startAgyAdapter(d.ctxOrBackground(), spec.gen, spec.startCfg)
		if err != nil {
			d.mu.Lock()
			superseded := d.agentGen != spec.gen || d.ctxOrBackground().Err() != nil
			d.mu.Unlock()
			if !superseded {
				d.emitEvent(protocol.EventError, map[string]any{"message": err.Error()})
				d.emitStateSync(d.ctxOrBackground(), protocol.StateFailed, err.Error(), "", nil)
			}
			return
		}

		adapterDone := false
		select {
		case <-adapter.Done():
			adapterDone = true
		default:
		}

		d.mu.Lock()
		superseded := d.agentGen != spec.gen
		if !superseded && !d.agyLoginActive && !adapterDone {
			d.adapter = adapter
		}
		d.mu.Unlock()

		if superseded {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adapter.Stop(stopCtx)
			stopCancel()
		}
		return
	}
}

func (d *Daemon) handleAgyAuthRequired(gen uint64, staleAdapter adapters.Adapter, reason string) {
	parentCtx := d.ctxOrBackground()
	if parentCtx.Err() != nil {
		return
	}

	d.mu.Lock()
	if d.agentGen != gen || d.agyLoginActive {
		d.mu.Unlock()
		return
	}
	if d.adapter == staleAdapter {
		d.adapter = nil
	}
	sessionID, internalURL, envCopy, authCopy := d.snapshotAgentRuntimeLocked()
	prompt := d.lastPrompt
	d.mu.Unlock()

	agyEnvMap, agyEnvList := buildAgyLoginEnv(envCopy)
	if agyHasDirectAuth(agyEnvMap) {
		msg := strings.TrimSpace(reason)
		if msg == "" {
			msg = "Antigravity authentication required"
		}
		d.emitEvent(protocol.EventError, map[string]any{"message": msg})
		d.emitState(protocol.StateFailed, msg, "", nil)
		return
	}

	startCfg := d.newAgyStartConfig(sessionID, internalURL, prompt, envCopy, authCopy)
	spec := agyLoginFlowSpec{
		gen:          gen,
		startCfg:     startCfg,
		agyEnvList:   agyEnvList,
		initialError: formatMidSessionAuthReason(reason),
	}

	if err := d.startAgyLoginFlow(parentCtx, spec); err != nil {
		if parentCtx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		d.emitEvent(protocol.EventError, map[string]any{"message": err.Error()})
		d.emitState(protocol.StateFailed, err.Error(), "", nil)
	}
}

func formatMidSessionAuthReason(reason string) string {
	lower := strings.ToLower(reason)
	if strings.Contains(lower, "expired") {
		return "Sua sessão do Google Antigravity expirou. Faça login novamente para continuar."
	}
	return "O Google Antigravity solicitou nova autenticação. Faça login novamente para continuar."
}

func sanitizeAgyLoginError(stderr, submittedCode string, waitErr error) string {
	cleaned := redactSubmittedCode(stderr, submittedCode)
	cleaned = adapters.SanitizeString(cleaned)
	lower := strings.ToLower(cleaned)

	switch {
	case strings.Contains(lower, "state mismatch") || strings.Contains(lower, "invalid_state"):
		return "O código não corresponde ao link atual (state inválido). Um novo link foi gerado — use o novo link acima."
	case strings.Contains(lower, "invalid_grant") || strings.Contains(lower, "invalid code") ||
		strings.Contains(lower, "malformed") || strings.Contains(lower, "expired") ||
		strings.Contains(lower, "bad request"):
		return "Código de autorização inválido ou expirado. Um novo link foi gerado — abra-o novamente e cole o novo código."
	case strings.Contains(lower, "access_denied"):
		return "Autorização negada no Google. Um novo link foi gerado caso queira tentar novamente."
	case strings.Contains(lower, "empty") || strings.Contains(lower, "eof") ||
		strings.Contains(lower, "no code") || strings.Contains(lower, "missing code"):
		return "Código de autorização ausente ou incompleto. Um novo link foi gerado — cole o código completo ou a URL de callback."
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "tls") || strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "network"):
		return "Erro de rede ao validar o login com o Google. Um novo link foi gerado — tente novamente."
	}

	if snippet := compactSafeDiagnostic(cleaned); snippet != "" {
		return fmt.Sprintf("Não foi possível validar o login com o Google (%s). Um novo link foi gerado — tente novamente.", snippet)
	}
	if waitErr != nil {
		return "Não foi possível validar o código de autorização com o Google. Um novo link foi gerado — tente novamente."
	}
	return "O login não pôde ser confirmado pelo Antigravity CLI. Um novo link foi gerado — tente novamente."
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
	// Strip any echoed callback URLs so query parameters never leak.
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
