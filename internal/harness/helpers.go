package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/sanitize"
)

const (
	maxStreamLineBytes  = 16 * 1024 * 1024
	maxAPIResponseBytes = 8 * 1024 * 1024
)

var (
	safeOSRuntimeEnvKeys = map[string]struct{}{
		"PATH":            {},
		"USER":            {},
		"LOGNAME":         {},
		"TMPDIR":          {},
		"TEMP":            {},
		"TMP":             {},
		"LANG":            {},
		"LC_ALL":          {},
		"LC_CTYPE":        {},
		"SSL_CERT_FILE":   {},
		"SSL_CERT_DIR":    {},
		"XDG_CONFIG_HOME": {},
		"XDG_DATA_HOME":   {},
		"XDG_STATE_HOME":  {},
		"SYSTEMROOT":      {},
		"COMSPEC":         {},
		"PATHEXT":         {},
		"WINDIR":          {},
		"HTTP_PROXY":      {},
		"HTTPS_PROXY":     {},
		"NO_PROXY":        {},
		"http_proxy":      {},
		"https_proxy":     {},
		"no_proxy":        {},
	}

	claudeAllowedEnvKeys = []string{
		"ANTHROPIC_API_KEY",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL",
	}

	codexAllowedEnvKeys = []string{
		"OPENAI_API_KEY",
		"OPENAI_BASE_URL",
		"CODEX_HOME",
	}

	agyAllowedEnvKeys = []string{
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_GEMINI_BASE_URL",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"AGY_ADC_AUTH",
		"AGY_CLI_DISABLE_AUTO_UPDATE",
	}

	opencodeAllowedEnvKeys = []string{
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"OPENROUTER_API_KEY",
		"OPENCODE_API_KEY",
		"OPENCODE_CONFIG",
	}

	acpAllowedEnvKeys = []string{
		"ANTHROPIC_API_KEY",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"AGY_CLI_DISABLE_AUTO_UPDATE",
	}
)

// prepareWorkdir returns an absolute directory path for a session's local files.
// When requested is empty, an isolated 0700 temporary directory is created and
// owned=true is returned so Session.Close cleans it up.
func prepareWorkdir(requested string) (absDir string, owned bool, err error) {
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		tmp, mkErr := os.MkdirTemp("", "litchi-harness-cwd-*")
		if mkErr != nil {
			return "", false, fmt.Errorf("create session workdir: %w", mkErr)
		}
		if chErr := os.Chmod(tmp, 0o700); chErr != nil {
			_ = os.RemoveAll(tmp)
			return "", false, fmt.Errorf("chmod session workdir: %w", chErr)
		}
		abs, absErr := filepath.Abs(tmp)
		if absErr != nil {
			abs = tmp
		}
		_ = ensureGitRepoBoundary(abs)
		return abs, true, nil
	}
	if err := os.MkdirAll(trimmed, 0o700); err != nil {
		return "", false, fmt.Errorf("ensure session workdir %s: %w", trimmed, err)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return trimmed, false, nil
	}
	return abs, false, nil
}

// hasAncestorGitRepo reports whether dir or any ancestor directory already contains
// a .git repository marker.
func hasAncestorGitRepo(dir string) bool {
	abs, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil || abs == "" {
		return false
	}
	cur := filepath.Clean(abs)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// ensureGitRepoBoundary creates a minimal, inert .git directory inside workdir when
// workdir is not already inside a Git repository, preventing CLI agents (agy, claude,
// codex) from walking up parent directories outside the isolated session workdir.
func ensureGitRepoBoundary(workdir string) error {
	if strings.TrimSpace(workdir) == "" || hasAncestorGitRepo(workdir) {
		return nil
	}
	gitDir := filepath.Join(workdir, ".git")
	for _, sub := range []string{
		gitDir,
		filepath.Join(gitDir, "objects"),
		filepath.Join(gitDir, "refs", "heads"),
	} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return err
	}
	gitCfg := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n"
	return os.WriteFile(filepath.Join(gitDir, "config"), []byte(gitCfg), 0o600)
}

func writeSecretTempFile(dir, pattern, content string) (string, error) {
	if strings.TrimSpace(dir) != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	p := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(p)
		return "", err
	}
	return p, nil
}

func emitEvent(cb func(Event), ev Event, redactTokens ...string) {
	if cb == nil {
		return
	}
	if ev.Text != "" {
		ev.Text = sanitize.SanitizeString(sanitize.RedactTokens(ev.Text, redactTokens...))
	}
	if ev.Input != nil {
		ev.Input = sanitize.SanitizeValue(ev.Input)
	}
	if ev.Content != nil {
		ev.Content = sanitize.SanitizeValue(ev.Content)
	}
	cb(ev)
}

func collectMCPRedactTokens(servers []MCPServerConfig) []string {
	var out []string
	for _, s := range servers {
		if tok := strings.TrimSpace(s.BearerToken); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

// readLinesBounded reads newline-delimited lines from r without the 64 KiB cap of
// bufio.Scanner, bounding single-line buffering at maxBytes so runaway child output
// cannot exhaust host memory.
func readLinesBounded(r io.Reader, maxBytes int, onLine func(line string)) {
	if r == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = maxStreamLineBytes
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var lineBuf bytes.Buffer
	oversized := false

	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 && !oversized {
			if lineBuf.Len()+len(frag) > maxBytes {
				oversized = true
				lineBuf.Reset()
			} else {
				_, _ = lineBuf.Write(frag)
			}
		}
		if !isPrefix {
			if oversized {
				oversized = false
				lineBuf.Reset()
			} else if lineBuf.Len() > 0 {
				line := strings.TrimSpace(lineBuf.String())
				lineBuf.Reset()
				if line != "" && onLine != nil {
					onLine(line)
				}
			}
		}
		if err != nil {
			if lineBuf.Len() > 0 && !oversized {
				line := strings.TrimSpace(lineBuf.String())
				lineBuf.Reset()
				if line != "" && onLine != nil {
					onLine(line)
				}
			}
			return
		}
	}
}

func (r *Registry) buildChildEnv(home string, cfg SessionConfig, allowedKeys []string, extra map[string]string) []string {
	envMap := make(map[string]string, len(safeOSRuntimeEnvKeys)+len(allowedKeys)+len(cfg.EnvOverrides)+len(extra)+4)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if _, allowed := safeOSRuntimeEnvKeys[k]; allowed {
			if r != nil && r.DisableHostPath && strings.HasPrefix(k, "XDG_") {
				continue
			}
			envMap[k] = v
		}
	}
	if trimmedHome := strings.TrimSpace(home); trimmedHome != "" {
		envMap["HOME"] = trimmedHome
	}
	envMap["TERM"] = "dumb"
	envMap["NO_COLOR"] = "1"
	if runtime.GOOS == "linux" {
		delete(envMap, "DBUS_SESSION_BUS_ADDRESS")
	}

	for _, k := range allowedKeys {
		if val := r.resolveSessionSecret(cfg, k); val != "" {
			envMap[k] = val
		}
	}
	for k, v := range cfg.EnvOverrides {
		k = strings.TrimSpace(k)
		if k == "" || k == "CODEX_AUTH_JSON" || k == "GOOGLE_APPLICATION_CREDENTIALS_JSON" {
			continue
		}
		if v != "" {
			envMap[k] = v
		}
	}
	for k, v := range extra {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func isAuthRequiredMessage(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	patterns := []string{
		"authentication expired",
		"authentication required",
		"auth required",
		"not logged in",
		"login required",
		"sign in again",
		"failed to refresh token",
		"access token could not be refreshed",
		"please run `claude login`",
		"please run claude login",
		"invalid api key",
		"invalid x-api-key",
		"oauth token has expired",
		"unauthorized",
		"unauthenticated",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// evaluateToolPermission enforces host-safety rules for ACP and Codex app-server
// runtime permission prompts:
//  1. Auto-approves `litchi_workflow` and any configured MCP server tools (or tools
//     explicitly matching cfg.AllowedTools, except destructive shell commands).
//  2. Rejects shell/terminal/command executions and destructive commands.
//  3. Rejects file writes/edits/deletes/reads targeting paths outside Workdir.
func evaluateToolPermission(
	workdir string,
	mcpServers []MCPServerConfig,
	allowedTools []string,
	serverName string,
	toolName string,
	kind string,
	rawInput any,
	locations []string,
) bool {
	cleanServer := strings.ToLower(strings.TrimSpace(serverName))
	cleanTool := strings.TrimSpace(toolName)
	lowerTool := strings.ToLower(cleanTool)
	lowerKind := strings.ToLower(strings.TrimSpace(kind))

	if cleanServer == "" {
		if m, ok := rawInput.(map[string]any); ok && m != nil {
			cleanServer = strings.ToLower(firstNonEmpty(
				stringField(m, "ServerName"),
				stringField(m, "serverName"),
				stringField(m, "server_name"),
				stringField(m, "server"),
			))
		}
	}

	// Collect all configured MCP server names (+ always allow litchi_workflow).
	mcpNames := map[string]struct{}{
		"litchi_workflow": {},
		"litchi-workflow": {},
	}
	for _, srv := range mcpServers {
		if n := strings.ToLower(strings.TrimSpace(srv.Name)); n != "" {
			mcpNames[n] = struct{}{}
		}
	}

	// 1. Check if this is a configured MCP tool call (e.g. litchi_workflow).
	if cleanServer != "" {
		if _, ok := mcpNames[cleanServer]; ok {
			return true
		}
	}
	for srvName := range mcpNames {
		if lowerTool == srvName ||
			strings.HasPrefix(lowerTool, "mcp__"+srvName+"__") ||
			strings.HasPrefix(lowerTool, "mcp_"+srvName+"_") ||
			strings.HasPrefix(lowerTool, srvName+".") ||
			strings.HasPrefix(lowerTool, srvName+"/") ||
			strings.HasPrefix(lowerTool, srvName+":") {
			return true
		}
	}
	if strings.HasPrefix(lowerTool, "workflow_") && isKnownLitchiWorkflowTool(lowerTool) {
		return true
	}

	// 2. Always reject shell/command execution on host unless explicitly allowed AND safe.
	if isShellOrCommandTool(lowerKind, lowerTool, rawInput) {
		cmdStr := extractCommandString(rawInput)
		if isDestructiveShellCommand(cmdStr) {
			return false
		}
		if !matchesAllowedToolPattern(cleanTool, allowedTools) {
			return false
		}
		// Even if explicitly allowed, reject if command references paths escaping workdir.
		for _, loc := range append(locations, extractCandidatePaths(rawInput)...) {
			if !isPathWithinWorkdir(workdir, loc) {
				return false
			}
		}
		return cmdStr != ""
	}

	// 3. Extract any referenced file paths and verify every single one stays inside workdir.
	allPaths := make([]string, 0, len(locations)+4)
	for _, loc := range locations {
		if strings.TrimSpace(loc) != "" {
			allPaths = append(allPaths, loc)
		}
	}
	allPaths = append(allPaths, extractCandidatePaths(rawInput)...)

	for _, p := range allPaths {
		if !isPathWithinWorkdir(workdir, p) {
			return false
		}
		if isProtectedHarnessConfigFile(workdir, p) {
			return false
		}
	}

	// Explicit AllowedTools check when configured.
	if len(allowedTools) > 0 {
		if matchesAllowedToolPattern(cleanTool, allowedTools) {
			return true
		}
		return false
	}

	// When no explicit AllowedTools list is set, only allow file reads/edits when
	// at least one concrete target path was supplied and verified to be inside workdir.
	if len(allPaths) > 0 && (lowerKind == "read" || lowerKind == "search" || lowerKind == "edit" || lowerKind == "write" ||
		strings.Contains(lowerTool, "read") || strings.Contains(lowerTool, "write") || strings.Contains(lowerTool, "edit")) {
		return true
	}

	return false
}

func isKnownLitchiWorkflowTool(lowerName string) bool {
	switch lowerName {
	case "workflow_get_context",
		"workflow_inspect_run",
		"workflow_apply_draft",
		"workflow_simulate",
		"workflow_get_agent",
		"workflow_upsert_agent",
		"workflow_get_context_doc",
		"workflow_upsert_context_doc":
		return true
	default:
		return false
	}
}

func isShellOrCommandTool(lowerKind, lowerTool string, rawInput any) bool {
	switch lowerKind {
	case "execute", "command", "shell", "bash", "terminal", "command_execution", "commandexecution":
		return true
	}
	switch lowerTool {
	case "bash", "sh", "zsh", "shell", "terminal", "exec", "run_command", "execute_command", "command_execution", "commandexecution", "powershell", "cmd":
		return true
	}
	if strings.Contains(lowerTool, "bash") || strings.Contains(lowerTool, "shell") || strings.Contains(lowerTool, "terminal") {
		return true
	}
	if m, ok := rawInput.(map[string]any); ok {
		if _, hasCmd := m["command"]; hasCmd {
			return true
		}
		if _, hasCmd := m["cmd"]; hasCmd {
			return true
		}
	}
	return false
}

func extractCommandString(rawInput any) string {
	switch v := rawInput.(type) {
	case string:
		return v
	case map[string]any:
		if s, ok := v["command"].(string); ok {
			return s
		}
		if arr, ok := v["command"].([]any); ok {
			parts := make([]string, 0, len(arr))
			for _, elem := range arr {
				if s, ok := elem.(string); ok {
					parts = append(parts, s)
				}
			}
			return strings.Join(parts, " ")
		}
		if s, ok := v["cmd"].(string); ok {
			return s
		}
	}
	return ""
}

func isDestructiveShellCommand(cmd string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	if lower == "" {
		return true
	}
	badTokens := []string{
		"rm ", "rm\t", "/bin/rm", "sudo ", "mkfs", "dd ", "chmod ", "chown ",
		"kill ", "pkill", "killall", "shutdown", "reboot", "launchctl", "systemctl",
		"curl ", "wget ", "| sh", "| bash", "| zsh", "> /", ">> /", "~/.codex",
		"~/.gemini", "~/.claude", "$home/", "${home}",
	}
	for _, tok := range badTokens {
		if strings.Contains(lower, tok) || lower == strings.TrimSpace(tok) {
			return true
		}
	}
	return false
}

func extractCandidatePaths(rawInput any) []string {
	m, ok := rawInput.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	var out []string
	pathKeys := []string{"path", "file_path", "filePath", "filepath", "target", "target_file", "destination", "cwd", "directory", "dir"}
	for _, k := range pathKeys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	for _, listKey := range []string{"paths", "files", "locations"} {
		if arr, ok := m[listKey].([]any); ok {
			for _, item := range arr {
				switch v := item.(type) {
				case string:
					if strings.TrimSpace(v) != "" {
						out = append(out, v)
					}
				case map[string]any:
					if p := stringField(v, "path"); strings.TrimSpace(p) != "" {
						out = append(out, p)
					}
				}
			}
		}
	}
	if changes, ok := m["changes"].([]any); ok {
		for _, item := range changes {
			if cm, ok := item.(map[string]any); ok {
				if p := stringField(cm, "path"); strings.TrimSpace(p) != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func isPathWithinWorkdir(workdir, targetPath string) bool {
	wd := strings.TrimSpace(workdir)
	tp := strings.TrimSpace(targetPath)
	if wd == "" || tp == "" {
		return false
	}
	if strings.HasPrefix(tp, "~") {
		return false
	}

	absWD, err := filepath.Abs(wd)
	if err != nil {
		return false
	}
	if resolvedWD, err := filepath.EvalSymlinks(absWD); err == nil {
		absWD = resolvedWD
	}
	absWD = filepath.Clean(absWD)

	var candidate string
	if filepath.IsAbs(tp) {
		candidate = filepath.Clean(tp)
	} else {
		candidate = filepath.Clean(filepath.Join(absWD, tp))
	}

	// Resolve symlinks on the deepest existing ancestor so symlink escapes are caught.
	resolvedCandidate := resolveExistingAncestorSymlinks(candidate)

	rel, err := filepath.Rel(absWD, resolvedCandidate)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func resolveExistingAncestorSymlinks(p string) string {
	cur := filepath.Clean(p)
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isProtectedHarnessConfigFile(workdir, targetPath string) bool {
	absWD, err := filepath.Abs(workdir)
	if err != nil {
		return true
	}
	var candidate string
	if filepath.IsAbs(targetPath) {
		candidate = filepath.Clean(targetPath)
	} else {
		candidate = filepath.Clean(filepath.Join(absWD, targetPath))
	}
	rel, err := filepath.Rel(absWD, candidate)
	if err != nil {
		return true
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == ".git" || strings.HasPrefix(relSlash, ".git/") {
		return true
	}
	switch relSlash {
	case "mcp.json",
		"opencode.json",
		".agents/mcp_config.json",
		".agents/plugins/litchi-workflow/mcp_config.json",
		".agents/plugins/litchi-workflow/plugin.json":
		return true
	}
	return false
}

func matchesAllowedToolPattern(toolName string, patterns []string) bool {
	if toolName == "" || len(patterns) == 0 {
		return false
	}
	for _, rawPat := range patterns {
		pat := strings.TrimSpace(rawPat)
		if pat == "" {
			continue
		}
		if pat == "*" || strings.EqualFold(pat, toolName) {
			return true
		}
		if strings.HasSuffix(pat, "*") {
			prefix := strings.TrimSuffix(pat, "*")
			if strings.HasPrefix(strings.ToLower(toolName), strings.ToLower(prefix)) {
				return true
			}
		}
	}
	return false
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if b, ok := m[key].(bool); ok {
		return b
	}
	return false
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func jsonQuote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func fileOrNonEmptyDirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if !st.IsDir() {
		return true
	}
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}

func extractErrorMessage(raw map[string]any) string {
	if raw == nil {
		return "unknown error"
	}
	if s := stringField(raw, "message"); strings.TrimSpace(s) != "" {
		return s
	}
	switch errVal := raw["error"].(type) {
	case string:
		if strings.TrimSpace(errVal) != "" {
			return errVal
		}
	case map[string]any:
		if s := stringField(errVal, "message"); strings.TrimSpace(s) != "" {
			return s
		}
		if s := stringField(errVal, "type"); strings.TrimSpace(s) != "" {
			return s
		}
	}
	if errs, ok := raw["errors"].([]any); ok && len(errs) > 0 {
		switch first := errs[0].(type) {
		case string:
			if strings.TrimSpace(first) != "" {
				return first
			}
		case map[string]any:
			if s := stringField(first, "message"); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return "unknown error"
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func isZeroErr(err error) bool {
	return err == nil || errors.Is(err, io.EOF)
}
