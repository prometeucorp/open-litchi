package controlplane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/installer"
)

const (
	maxProvisionJobs        = 100
	maxProvisionLogLines    = 2000
	defaultSSHOnlineTimeout = 30 * time.Second
	defaultSSHPollInterval  = 500 * time.Millisecond
	sshProvisionCmdTimeout  = 25 * time.Minute
)

var (
	validSSHHostRe = regexp.MustCompile(`^[A-Za-z0-9._:\-\[\]]+$`)
	validSSHUserRe = regexp.MustCompile(`^[A-Za-z0-9._\-]+$`)
	tokenRedactRe  = regexp.MustCompile(`litchi_(?:join|node)_[0-9a-fA-F]+`)
)

type sshProvisionRequest struct {
	Host          string   `json:"host"`
	User          string   `json:"user"`
	Port          int      `json:"port"`
	IdentityFile  string   `json:"identity_file"`
	SudoPassword  string   `json:"sudo_password"`
	NodeName      string   `json:"node_name"`
	Tags          []string `json:"tags"`
	ServerHTTPURL string   `json:"server_http_url"`
	PoolSizeGB    int      `json:"pool_size_gb"`
	SkipBaseImage bool     `json:"skip_base_image"`
}

type sshProvisionStartResponse struct {
	JobID        string `json:"job_id"`
	EnrollmentID string `json:"enrollment_id"`
	Status       string `json:"status"`
	Step         string `json:"step"`
}

type SSHProvisionJobSnapshot struct {
	JobID        string   `json:"job_id"`
	EnrollmentID string   `json:"enrollment_id,omitempty"`
	Status       string   `json:"status"` // "running" | "succeeded" | "failed"
	Step         string   `json:"step"`
	NodeID       string   `json:"node_id,omitempty"`
	Error        string   `json:"error,omitempty"`
	Logs         []string `json:"logs"`
}

type sshLogEntry struct {
	Line string `json:"line"`
	TS   string `json:"ts"`
}

type sshStatusEvent struct {
	Status string `json:"status"`
	Step   string `json:"step"`
	NodeID string `json:"node_id,omitempty"`
	Error  string `json:"error,omitempty"`
}

type sshStreamEvent struct {
	Kind   string // "log" | "status"
	Log    *sshLogEntry
	Status *sshStatusEvent
}

type sshProvisionJob struct {
	mu           sync.Mutex
	jobID        string
	enrollmentID string
	status       string
	step         string
	nodeID       string
	errMsg       string
	logs         []sshLogEntry
	secrets      []string
	done         bool
	createdAt    time.Time
	subs         map[chan sshStreamEvent]struct{}
}

func newSSHProvisionJob(jobID, enrollmentID string, secrets []string) *sshProvisionJob {
	cleanSecrets := make([]string, 0, len(secrets))
	for _, sec := range secrets {
		if sec != "" {
			cleanSecrets = append(cleanSecrets, sec)
		}
	}
	return &sshProvisionJob{
		jobID:        jobID,
		enrollmentID: enrollmentID,
		status:       "running",
		step:         "connecting",
		logs:         make([]sshLogEntry, 0, 64),
		secrets:      cleanSecrets,
		createdAt:    time.Now().UTC(),
		subs:         make(map[chan sshStreamEvent]struct{}),
	}
}

func (j *sshProvisionJob) snapshot() SSHProvisionJobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	lines := make([]string, len(j.logs))
	for i, e := range j.logs {
		lines[i] = e.Line
	}
	return SSHProvisionJobSnapshot{
		JobID:        j.jobID,
		EnrollmentID: j.enrollmentID,
		Status:       j.status,
		Step:         j.step,
		NodeID:       j.nodeID,
		Error:        j.errMsg,
		Logs:         lines,
	}
}

func (j *sshProvisionJob) subscribe() ([]sshLogEntry, sshStatusEvent, bool, chan sshStreamEvent, func()) {
	j.mu.Lock()
	defer j.mu.Unlock()

	logsCopy := append([]sshLogEntry(nil), j.logs...)
	st := sshStatusEvent{
		Status: j.status,
		Step:   j.step,
		NodeID: j.nodeID,
		Error:  j.errMsg,
	}
	if j.done {
		return logsCopy, st, true, nil, func() {}
	}

	ch := make(chan sshStreamEvent, 256)
	j.subs[ch] = struct{}{}
	unsub := func() {
		j.mu.Lock()
		if _, ok := j.subs[ch]; ok {
			delete(j.subs, ch)
			close(ch)
		}
		j.mu.Unlock()
	}
	return logsCopy, st, false, ch, unsub
}

func (j *sshProvisionJob) appendLog(rawLine string) string {
	line := scrubProvisionSecrets(rawLine, j.secrets)
	entry := sshLogEntry{
		Line: line,
		TS:   time.Now().UTC().Format(time.RFC3339),
	}

	j.mu.Lock()
	if len(j.logs) < maxProvisionLogLines {
		j.logs = append(j.logs, entry)
	}
	j.broadcastLocked(sshStreamEvent{Kind: "log", Log: &entry})
	j.mu.Unlock()
	return line
}

func (j *sshProvisionJob) setStep(step string) {
	j.mu.Lock()
	if j.done || j.step == step {
		j.mu.Unlock()
		return
	}
	j.step = step
	st := sshStatusEvent{
		Status: j.status,
		Step:   j.step,
		NodeID: j.nodeID,
		Error:  j.errMsg,
	}
	j.broadcastLocked(sshStreamEvent{Kind: "status", Status: &st})
	j.mu.Unlock()
}

func (j *sshProvisionJob) setNodeID(nodeID string) {
	if nodeID == "" {
		return
	}
	j.mu.Lock()
	if j.done || j.nodeID == nodeID {
		j.mu.Unlock()
		return
	}
	j.nodeID = nodeID
	st := sshStatusEvent{
		Status: j.status,
		Step:   j.step,
		NodeID: j.nodeID,
		Error:  j.errMsg,
	}
	j.broadcastLocked(sshStreamEvent{Kind: "status", Status: &st})
	j.mu.Unlock()
}

func (j *sshProvisionJob) finish(status, step, nodeID, rawErr string) {
	errMsg := ""
	if rawErr != "" {
		errMsg = scrubProvisionSecrets(rawErr, j.secrets)
	}

	j.mu.Lock()
	if j.done {
		j.mu.Unlock()
		return
	}
	j.status = status
	j.step = step
	if nodeID != "" {
		j.nodeID = nodeID
	}
	j.errMsg = errMsg
	j.done = true
	st := sshStatusEvent{
		Status: j.status,
		Step:   j.step,
		NodeID: j.nodeID,
		Error:  j.errMsg,
	}
	j.broadcastLocked(sshStreamEvent{Kind: "status", Status: &st})
	for ch := range j.subs {
		delete(j.subs, ch)
		close(ch)
	}
	j.mu.Unlock()
}

func (j *sshProvisionJob) broadcastLocked(ev sshStreamEvent) {
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
			// Drop slow consumer frames rather than blocking the provisioner.
		}
	}
}

// sshCmdRunner runs the SSH command and streams combined output to outWriter.
// Overridable in tests for deterministic provisioning simulations.
type sshCmdRunner func(ctx context.Context, args []string, stdin io.Reader, outWriter io.Writer) error

type SSHProvisioner struct {
	server            *Server
	sshBin            string
	waitOnlineTimeout time.Duration
	pollInterval      time.Duration
	runSSH            sshCmdRunner

	mu    sync.RWMutex
	jobs  map[string]*sshProvisionJob
	order []string
}

func NewSSHProvisioner(s *Server) *SSHProvisioner {
	p := &SSHProvisioner{
		server:            s,
		sshBin:            "ssh",
		waitOnlineTimeout: defaultSSHOnlineTimeout,
		pollInterval:      defaultSSHPollInterval,
		jobs:              make(map[string]*sshProvisionJob),
	}
	p.runSSH = p.defaultRunSSH
	return p
}

func (p *SSHProvisioner) defaultRunSSH(ctx context.Context, args []string, stdin io.Reader, outWriter io.Writer) error {
	cmd := exec.CommandContext(ctx, p.sshBin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = outWriter
	cmd.Stderr = outWriter
	return cmd.Run()
}

func (p *SSHProvisioner) addJob(job *sshProvisionJob) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs[job.jobID] = job
	p.order = append(p.order, job.jobID)
	for len(p.order) > maxProvisionJobs {
		oldestID := p.order[0]
		if oldest, ok := p.jobs[oldestID]; ok {
			oldest.mu.Lock()
			isDone := oldest.done
			oldest.mu.Unlock()
			if !isDone {
				break
			}
		}
		delete(p.jobs, oldestID)
		p.order = p.order[1:]
	}
}

func (p *SSHProvisioner) getJob(jobID string) (*sshProvisionJob, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	job, ok := p.jobs[jobID]
	return job, ok
}

func (s *Server) handleStartSSHProvision(w http.ResponseWriter, r *http.Request) {
	var req sshProvisionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	validated, identityFile, err := validateSSHProvisionRequest(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if s.sshProv.runSSH == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "ssh provisioner not configured")
		return
	}
	// When using default SSH binary, fail fast if ssh is not installed.
	if s.sshProv.sshBin == "ssh" && !s.discovery.lookPathSSH() {
		writeJSONError(w, http.StatusServiceUnavailable, "ssh CLI is not available on this host")
		return
	}

	enrRes, err := s.createEnrollmentInternal(r.Context(), createEnrollmentRequest{
		NodeName:      validated.NodeName,
		Tags:          validated.Tags,
		ServerHTTPURL: validated.ServerHTTPURL,
		PoolSizeGB:    validated.PoolSizeGB,
		SkipBaseImage: validated.SkipBaseImage,
	}, requestBaseURL(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	jobID := "prov_" + uuid.NewString()
	job := newSSHProvisionJob(jobID, enrRes.ID, []string{enrRes.Token, validated.SudoPassword})
	s.sshProv.addJob(job)

	args, stdinData := buildSSHProvisionCommand(validated, identityFile, enrRes, installer.NodeInstallScript)

	log.Printf("[controlplane] starting SSH provision job=%s host=%s enrollment=%s", jobID, validated.Host, enrRes.ID)

	s.spawnBackground(func() {
		s.sshProv.executeJob(s.ctx, job, args, stdinData)
	})

	writeJSON(w, http.StatusAccepted, sshProvisionStartResponse{
		JobID:        jobID,
		EnrollmentID: enrRes.ID,
		Status:       "running",
		Step:         "connecting",
	})
}

func (s *Server) handleGetSSHProvisionJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("job_id"))
	job, ok := s.sshProv.getJob(jobID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "provisioning job not found")
		return
	}
	writeJSON(w, http.StatusOK, job.snapshot())
}

func (s *Server) handleStreamSSHProvisionJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("job_id"))
	job, ok := s.sshProv.getJob(jobID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "provisioning job not found")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeSSE := func(event string, payload any) error {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	bufferedLogs, curStatus, done, ch, unsub := job.subscribe()
	defer unsub()

	for i := range bufferedLogs {
		if err := writeSSE("log", bufferedLogs[i]); err != nil {
			return
		}
	}
	if err := writeSSE("status", curStatus); err != nil {
		return
	}
	if done {
		return
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			switch ev.Kind {
			case "log":
				if ev.Log != nil {
					if err := writeSSE("log", ev.Log); err != nil {
						return
					}
				}
			case "status":
				if ev.Status != nil {
					if err := writeSSE("status", ev.Status); err != nil {
						return
					}
					if ev.Status.Status == "succeeded" || ev.Status.Status == "failed" {
						return
					}
				}
			}
		}
	}
}

func (p *SSHProvisioner) executeJob(parentCtx context.Context, job *sshProvisionJob, sshArgs []string, stdinData []byte) {
	ctx, cancel := context.WithTimeout(parentCtx, sshProvisionCmdTimeout)
	defer cancel()

	job.appendLog("Connecting via SSH and starting Open Litchi node installer...")

	pr, pw := io.Pipe()
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 64*1024), 512*1024)
		for scanner.Scan() {
			line := job.appendLog(scanner.Text())
			if step, ok := parseProvisionStep(line); ok {
				if step == "done" {
					job.setStep("waiting_online")
				} else {
					job.setStep(step)
				}
			}
		}
	}()

	runErr := p.runSSH(ctx, sshArgs, bytes.NewReader(stdinData), pw)
	_ = pw.Close()
	<-scanDone

	if runErr != nil {
		msg := fmt.Sprintf("ssh provisioning failed: %v", runErr)
		job.appendLog(msg)
		job.finish("failed", "error", "", msg)
		return
	}

	job.setStep("waiting_online")
	job.appendLog("Installer finished cleanly; waiting for node tunnel to connect to Control Tower...")

	waitTimeout := p.waitOnlineTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultSSHOnlineTimeout
	}
	pollInterval := p.pollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSSHPollInterval
	}

	deadline := time.Now().Add(waitTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var lastNodeID string
	checkOnline := func() (string, bool) {
		lookupCtx, lookupCancel := context.WithTimeout(parentCtx, 3*time.Second)
		enr, err := p.server.store.GetNodeEnrollment(lookupCtx, job.enrollmentID)
		lookupCancel()
		if err == nil && enr != nil && enr.UsedByNodeID != "" {
			lastNodeID = enr.UsedByNodeID
			job.setNodeID(lastNodeID)
			if p.server.hub.IsNodeOnline(lastNodeID) {
				return lastNodeID, true
			}
		}
		return lastNodeID, false
	}

	if nodeID, online := checkOnline(); online {
		job.appendLog(fmt.Sprintf("Node %s connected and online!", nodeID))
		job.finish("succeeded", "done", nodeID, "")
		return
	}

	for {
		select {
		case <-parentCtx.Done():
			job.finish("failed", "error", lastNodeID, "server shutting down")
			return
		case <-ticker.C:
			if nodeID, online := checkOnline(); online {
				job.appendLog(fmt.Sprintf("Node %s connected and online!", nodeID))
				job.finish("succeeded", "done", nodeID, "")
				return
			}
			if time.Now().After(deadline) {
				msg := fmt.Sprintf("install completed, but node did not come online within %s (verify Control Tower reachability and firewall)", waitTimeout.Round(time.Second))
				job.appendLog(msg)
				job.finish("failed", "error", lastNodeID, msg)
				return
			}
		}
	}
}

func validateSSHProvisionRequest(req sshProvisionRequest) (sshProvisionRequest, string, error) {
	req.Host = strings.TrimSpace(req.Host)
	if req.Host == "" {
		return req, "", errors.New("host is required")
	}
	if strings.HasPrefix(req.Host, "-") || !validSSHHostRe.MatchString(req.Host) {
		return req, "", errors.New("invalid host: must be a valid hostname, IP, or SSH alias without whitespace or shell metacharacters")
	}

	req.User = strings.TrimSpace(req.User)
	if req.User != "" {
		if strings.HasPrefix(req.User, "-") || !validSSHUserRe.MatchString(req.User) {
			return req, "", errors.New("invalid SSH user")
		}
	}

	if req.Port < 0 || req.Port > 65535 {
		return req, "", errors.New("port must be between 1 and 65535")
	}

	identityFile := strings.TrimSpace(req.IdentityFile)
	if identityFile != "" {
		if strings.HasPrefix(identityFile, "-") || strings.ContainsAny(identityFile, "\r\n\x00") {
			return req, "", errors.New("invalid identity_file path")
		}
		if strings.HasPrefix(identityFile, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				identityFile = filepath.Join(home, identityFile[2:])
			}
		}
	}

	if strings.ContainsAny(req.SudoPassword, "\r\n\x00") {
		return req, "", errors.New("sudo_password contains invalid control characters")
	}

	req.NodeName = strings.TrimSpace(req.NodeName)
	if strings.ContainsAny(req.NodeName, "\r\n\x00") {
		return req, "", errors.New("node_name contains invalid characters")
	}
	req.Tags = cleanTags(req.Tags)

	if req.PoolSizeGB < 0 {
		return req, "", errors.New("pool_size_gb must be >= 0")
	}

	return req, identityFile, nil
}

func buildSSHProvisionCommand(
	req sshProvisionRequest,
	identityFile string,
	enr *createEnrollmentResponse,
	script []byte,
) (args []string, stdinData []byte) {
	args = []string{
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15",
		"-o", "BatchMode=yes",
	}
	if req.Port > 0 {
		args = append(args, "-p", strconv.Itoa(req.Port))
	}
	if identityFile != "" {
		args = append(args, "-i", identityFile)
	}

	target := req.Host
	if req.User != "" {
		target = req.User + "@" + req.Host
	}

	flagArgs := buildInstallFlags(enr.ServerHTTPURL, enr.Token, req.NodeName, req.Tags, req.PoolSizeGB, req.SkipBaseImage, true)
	flagStr := strings.Join(flagArgs, " ")

	var remoteCmd string
	if req.SudoPassword == "" {
		remoteCmd = fmt.Sprintf(
			`if [ "$(id -u)" -eq 0 ]; then bash -s -- %s; else sudo -n bash -s -- %s; fi`,
			flagStr, flagStr,
		)
		stdinData = append([]byte(nil), script...)
	} else {
		// Feed sudo_password as the first line on stdin followed by the install script.
		// Using a temporary mode-0700 file avoids stdin collision between sudo -S and bash,
		// keeps the password off argv/disk, and cleans up on exit.
		remoteCmd = fmt.Sprintf(
			`_s=$(mktemp /tmp/litchi-install.XXXXXX) && trap 'rm -f "$_s"' EXIT && IFS= read -r _pw && cat > "$_s" && chmod 700 "$_s" && if [ "$(id -u)" -eq 0 ]; then unset _pw; bash "$_s" %s; else (printf '%%s\n' "$_pw" | sudo -S -p '' bash "$_s" %s); _rc=$?; unset _pw; exit $_rc; fi`,
			flagStr, flagStr,
		)
		var buf bytes.Buffer
		buf.WriteString(req.SudoPassword)
		buf.WriteByte('\n')
		buf.Write(script)
		stdinData = buf.Bytes()
	}

	args = append(args, "--", target, remoteCmd)
	return args, stdinData
}

func scrubProvisionSecrets(line string, secrets []string) string {
	out := line
	for _, sec := range secrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	out = tokenRedactRe.ReplaceAllString(out, "[REDACTED]")
	return out
}

func parseProvisionStep(line string) (string, bool) {
	const marker = "==> [step:"
	idx := strings.Index(line, marker)
	if idx < 0 {
		return "", false
	}
	rest := line[idx+len(marker):]
	end := strings.IndexByte(rest, ']')
	if end <= 0 {
		return "", false
	}
	step := strings.TrimSpace(rest[:end])
	switch step {
	case "preflight", "incus", "binaries", "enroll", "base-image", "waiting_online", "done", "error":
		return step, true
	default:
		return "", false
	}
}
