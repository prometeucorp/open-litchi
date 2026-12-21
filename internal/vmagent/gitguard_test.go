package vmagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestGitGuardrailsPrePushHookAndSafeGitPush(t *testing.T) {
	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	workRepo := filepath.Join(tmp, "workspace")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return string(out)
	}

	if err := os.MkdirAll(bareRemote, 0o755); err != nil {
		t.Fatalf("mkdir bare remote: %v", err)
	}
	runGit(bareRemote, "init", "--bare", "-b", "main")

	runGit(tmp, "clone", bareRemote, workRepo)
	runGit(workRepo, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("# init\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(workRepo, "add", ".")
	runGit(workRepo, "commit", "-m", "initial commit")
	runGit(workRepo, "push", "-u", "origin", "main")

	// Install pre-push guardrail protecting main, master, and release.
	if err := InstallPrePushHook(workRepo, []string{"release"}); err != nil {
		t.Fatalf("InstallPrePushHook: %v", err)
	}
	hookInfo, err := os.Stat(filepath.Join(workRepo, ".git", "hooks", "pre-push"))
	if err != nil {
		t.Fatalf("stat pre-push hook: %v", err)
	}
	if hookInfo.Mode().Perm()&0o111 == 0 {
		t.Fatalf("pre-push hook is not executable: mode=%o", hookInfo.Mode().Perm())
	}

	// Make a commit on main and verify raw `git push origin main` is BLOCKED by hook!
	if err := os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("# modified on main\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	runGit(workRepo, "add", ".")
	runGit(workRepo, "commit", "-m", "illegal direct main commit")

	cmdMain := exec.Command("git", "push", "origin", "main")
	cmdMain.Dir = workRepo
	if out, err := cmdMain.CombinedOutput(); err == nil {
		t.Fatalf("expected direct push to main to be rejected by pre-push hook, but it succeeded:\n%s", string(out))
	} else if !strings.Contains(string(out), "git guardrail") {
		t.Errorf("expected guardrail message in git push error, got:\n%s", string(out))
	}

	// Verify force-push to main and push to custom protected branch 'release' are also BLOCKED!
	cmdForce := exec.Command("git", "push", "--force", "origin", "HEAD:refs/heads/main")
	cmdForce.Dir = workRepo
	if out, err := cmdForce.CombinedOutput(); err == nil {
		t.Fatalf("expected force-push to main to be rejected, succeeded:\n%s", string(out))
	}

	cmdRelease := exec.Command("git", "push", "origin", "HEAD:refs/heads/release")
	cmdRelease.Dir = workRepo
	if out, err := cmdRelease.CombinedOutput(); err == nil {
		t.Fatalf("expected push to protected branch 'release' to be rejected, succeeded:\n%s", string(out))
	}

	// Verify SafeGitPush also rejects protected branches before invoking git push.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, forbidden := range []string{"main", "master", "release", "refs/heads/main"} {
		if _, err := SafeGitPush(ctx, workRepo, GitPushOptions{
			RemoteBranch:      forbidden,
			ProtectedBranches: []string{"release"},
		}); err == nil {
			t.Errorf("expected SafeGitPush to reject %q, but it succeeded", forbidden)
		}
	}

	// Switch to task branch litchi/sess-99, make uncommitted change, and verify SafeGitPush succeeds!
	runGit(workRepo, "checkout", "-b", "litchi/sess-99")
	if err := os.WriteFile(filepath.Join(workRepo, "feature.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write feature.go: %v", err)
	}

	const secretToken = "ghp_super_secret_runtime_token_xyz"
	pushOut, err := SafeGitPush(ctx, workRepo, GitPushOptions{
		RemoteBranch:      "litchi/sess-99",
		CommitMessage:     "feat: add feature.go",
		GitToken:          secretToken,
		ProtectedBranches: []string{"release"},
	})
	if err != nil {
		t.Fatalf("SafeGitPush to litchi/sess-99 failed: %v", err)
	}
	if !pushOut.Pushed || pushOut.Branch != "litchi/sess-99" || len(pushOut.CommitSHA) < 7 {
		t.Fatalf("unexpected push result: %+v", pushOut)
	}

	// Verify remote received litchi/sess-99 at the exact commit SHA.
	remoteSHA := strings.TrimSpace(runGit(bareRemote, "rev-parse", "refs/heads/litchi/sess-99"))
	if remoteSHA != pushOut.CommitSHA {
		t.Fatalf("remote branch SHA mismatch: got %q want %q", remoteSHA, pushOut.CommitSHA)
	}

	// Security check: GitToken must NEVER appear in .git/config or hook files!
	gitCfg, err := os.ReadFile(filepath.Join(workRepo, ".git", "config"))
	if err != nil {
		t.Fatalf("read .git/config: %v", err)
	}
	if strings.Contains(string(gitCfg), secretToken) {
		t.Fatalf("SECURITY VIOLATION: GitToken leaked into .git/config")
	}
}

func startAuthGitHTTPServer(t *testing.T, repoRoot, expectedToken string) *httptest.Server {
	t.Helper()
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	httpBackend := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(httpBackend); err != nil {
		t.Skipf("git-http-backend not available at %s: %v", httpBackend, err)
	}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="litchi-private-git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if user != "x-access-token" || pass != expectedToken {
			// Intentionally echo the bad password in body to verify client-side redaction!
			http.Error(w, fmt.Sprintf("forbidden token=%s", pass), http.StatusForbidden)
			return
		}
		h := &cgi.Handler{
			Path: httpBackend,
			Dir:  repoRoot,
			Env: []string{
				"GIT_PROJECT_ROOT=" + repoRoot,
				"GIT_HTTP_EXPORT_ALL=1",
				"REMOTE_USER=" + user,
			},
		}
		h.ServeHTTP(w, r)
	}))
}

func seedPrivateBareRepo(t *testing.T, repoRoot, repoName string) (bareDir, seedDir string) {
	t.Helper()
	bareDir = filepath.Join(repoRoot, repoName)
	seedDir = filepath.Join(t.TempDir(), "seed")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	runGit(bareDir, "init", "--bare", "-b", "main")
	runGit(bareDir, "config", "http.receivepack", "true")

	runGit(t.TempDir(), "clone", bareDir, seedDir)
	runGit(seedDir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("commit-1\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(seedDir, "add", ".")
	runGit(seedDir, "commit", "-m", "initial commit")
	runGit(seedDir, "push", "-u", "origin", "main")
	return bareDir, seedDir
}

func TestSetupGitRepoAuthAskpassRedactionAndWorkspaceCleanup(t *testing.T) {
	tmp := t.TempDir()
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)
	// Even if global gitconfig sets credential.helper=store, -c credential.helper=
	// must prevent our ephemeral GIT_ASKPASS token from ever hitting ~/.git-credentials!
	if err := os.WriteFile(filepath.Join(isolatedHome, ".gitconfig"), []byte("[credential]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatalf("write .gitconfig: %v", err)
	}

	const validToken = "ghp_private_clone_secret_987654"
	const wrongToken = "ghp_wrong_secret_must_be_redacted"

	repoRoot := filepath.Join(tmp, "gitroot")
	bareDir, seedDir := seedPrivateBareRepo(t, repoRoot, "private-app.git")
	srv := startAuthGitHTTPServer(t, repoRoot, validToken)
	defer srv.Close()

	repoURL := srv.URL + "/private-app.git"
	workspace := filepath.Join(tmp, "workspace")
	d := New(Config{Workspace: workspace})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Unauthenticated clone must fail promptly (GIT_TERMINAL_PROMPT=0, no hang).
	if err := d.setupGitRepo(ctx, repoURL, "main", "", ""); err == nil {
		t.Fatal("expected unauthenticated clone of private repo to fail")
	}

	// 2. Wrong token must fail AND redact the token from error output!
	if err := d.setupGitRepo(ctx, repoURL, "main", "", wrongToken); err == nil {
		t.Fatal("expected clone with wrong token to fail")
	} else if strings.Contains(err.Error(), wrongToken) {
		t.Fatalf("SECURITY VIOLATION: wrong GitToken leaked into error: %v", err)
	} else if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker when server echoed token, got: %v", err)
	}

	// 3. Pre-populate /workspace with leftover stray files + corrupt .git;
	// setupGitRepo with validToken must clean up and clone cleanly!
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir corrupt .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "stale.txt"), []byte("leftover\n"), 0o644); err != nil {
		t.Fatalf("write stale.txt: %v", err)
	}
	if err := d.setupGitRepo(ctx, repoURL, "main", "", validToken); err != nil {
		t.Fatalf("setupGitRepo with valid token failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "stale.txt")); !os.IsNotExist(err) {
		t.Fatal("expected leftover stale.txt to be cleaned before fresh clone")
	}
	readme, err := os.ReadFile(filepath.Join(workspace, "README.md"))
	if err != nil || strings.TrimSpace(string(readme)) != "commit-1" {
		t.Fatalf("unexpected cloned README.md: content=%q err=%v", string(readme), err)
	}

	// Verify zero credentials persisted to .git/config or ~/.git-credentials!
	if err := verifyCleanGitCredentials(workspace, isolatedHome, validToken); err != nil {
		t.Fatalf("credential hygiene check failed after clone: %v", err)
	}

	// 4. Add a baked marker file + push a 2nd commit to remote; re-running setupGitRepo
	// on the existing valid repo must preserve workspace files and run authenticated git fetch --all!
	if err := os.WriteFile(filepath.Join(workspace, ".snapshot-baked"), []byte("cached-deps\n"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	runSeedGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = seedDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("seed git %v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("commit-2\n"), 0o644); err != nil {
		t.Fatalf("update seed README: %v", err)
	}
	runSeedGit("add", "README.md")
	runSeedGit("commit", "-m", "second commit")
	runSeedGit("push", "origin", "main")

	if err := d.setupGitRepo(ctx, repoURL, "main", "litchi/auth-fetch", validToken); err != nil {
		t.Fatalf("authenticated fetch setupGitRepo failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".snapshot-baked")); err != nil {
		t.Fatalf("expected existing snapshot marker preserved during fetch: %v", err)
	}
	originLog, err := runGitInDir(ctx, workspace, os.Environ(), "log", "-1", "--pretty=%s", "origin/main")
	if err != nil || strings.TrimSpace(originLog) != "second commit" {
		t.Fatalf("expected authenticated fetch to retrieve second commit on origin/main, got %q (err=%v)", originLog, err)
	}

	// 5. Authenticated SafeGitPush back over HTTP with ephemeral GIT_ASKPASS!
	if err := os.WriteFile(filepath.Join(workspace, "pushed.txt"), []byte("hello-private-push\n"), 0o644); err != nil {
		t.Fatalf("write pushed.txt: %v", err)
	}
	pushRes, err := SafeGitPush(ctx, workspace, GitPushOptions{
		RemoteBranch:      "litchi/auth-fetch",
		CommitMessage:     "feat: push via askpass",
		GitToken:          validToken,
		ProtectedBranches: []string{"main", "master"},
	})
	if err != nil {
		t.Fatalf("SafeGitPush over authenticated HTTP failed: %v", err)
	}
	if !pushRes.Pushed {
		t.Fatalf("expected Pushed=true, got %+v", pushRes)
	}
	remoteBranchOut, err := exec.Command("git", "--git-dir="+bareDir, "rev-parse", "refs/heads/litchi/auth-fetch").Output()
	if err != nil || strings.TrimSpace(string(remoteBranchOut)) != pushRes.CommitSHA {
		t.Fatalf("expected pushed branch on bare remote matching %s, got %q (err=%v)", pushRes.CommitSHA, string(remoteBranchOut), err)
	}
	if err := verifyCleanGitCredentials(workspace, isolatedHome, validToken); err != nil {
		t.Fatalf("credential hygiene check failed after push: %v", err)
	}
}

func TestSnapshotBuildStepsPrivateRepoAuthAndCredentialHygiene(t *testing.T) {
	tmp := t.TempDir()
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)
	// Even if parent process has secrets in env, snapshot build.commands must strip them.
	t.Setenv("GITHUB_TOKEN", "host-env-must-be-stripped")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-host-must-be-stripped")

	const validToken = "ghp_snapshot_transient_only_456"
	repoRoot := filepath.Join(tmp, "gitroot")
	seedPrivateBareRepo(t, repoRoot, "snap-private.git")
	srv := startAuthGitHTTPServer(t, repoRoot, validToken)
	defer srv.Close()

	workspace := filepath.Join(tmp, "ws")
	d := New(Config{Workspace: workspace})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Snapshot build clones private repo with transient GitToken while exposing ZERO
	// tokens/secrets to build.commands and leaving zero persisted credentials.
	paramsRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{
		RepoURL:       srv.URL + "/snap-private.git",
		DefaultBranch: "main",
		GitToken:      validToken,
		BlueprintYAML: `version: 1
build:
  commands:
    - "if [ -n \"$GITHUB_TOKEN\" ] || [ -n \"$GIT_TOKEN\" ] || [ -n \"$LITCHI_GIT_ASKPASS_TOKEN\" ] || [ -n \"$GIT_ASKPASS\" ] || [ -n \"$ANTHROPIC_API_KEY\" ]; then echo LEAKED >&2; exit 42; fi"
    - "echo built-ok > .snap-built"
`,
	})
	resAny, err := d.rpcSnapshotBuildSteps(ctx, paramsRaw)
	if err != nil {
		t.Fatalf("rpcSnapshotBuildSteps failed: %v", err)
	}
	res := resAny.(protocol.VMSnapshotBuildStepsResult)
	if len(res.BaseCommitSHA) < 7 {
		t.Fatalf("expected BaseCommitSHA, got %+v", res)
	}
	if d.gitToken != "" {
		t.Fatal("SECURITY VIOLATION: snapshot build stored transient GitToken on daemon state")
	}
	if err := verifyCleanGitCredentials(workspace, isolatedHome, validToken); err != nil {
		t.Fatalf("credential hygiene failed: %v", err)
	}

	// 2. Negative check: if a build command creates ~/.git-credentials, snapshot build MUST fail!
	badCredsRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{
		BlueprintYAML: "version: 1\nbuild:\n  commands:\n    - \"echo https://u:p@github.com > $HOME/.git-credentials\"\n",
	})
	if _, err := d.rpcSnapshotBuildSteps(ctx, badCredsRaw); err == nil || !strings.Contains(err.Error(), ".git-credentials") {
		t.Fatalf("expected security check error for ~/.git-credentials, got: %v", err)
	}
	_ = os.Remove(filepath.Join(isolatedHome, ".git-credentials"))

	// 3. Negative check: if a build command embeds credentials into .git/config, snapshot build MUST fail!
	badCfgRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{
		BlueprintYAML: "version: 1\nbuild:\n  commands:\n    - \"git remote set-url origin https://x-access-token:leaked@github.com/org/repo.git\"\n",
	})
	if _, err := d.rpcSnapshotBuildSteps(ctx, badCfgRaw); err == nil || !strings.Contains(err.Error(), ".git/config") {
		t.Fatalf("expected security check error for embedded credentials in .git/config, got: %v", err)
	}
}

func TestPrePushHookAndSafeGitPushForkRemoteGuardrails(t *testing.T) {
	tmp := t.TempDir()
	bareOrigin := filepath.Join(tmp, "origin.git")
	bareFork := filepath.Join(tmp, "fork.git")
	workRepo := filepath.Join(tmp, "workspace")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	if err := os.MkdirAll(bareOrigin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(bareOrigin, "init", "--bare", "-b", "main")
	runGit(tmp, "clone", bareOrigin, workRepo)
	runGit(workRepo, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workRepo, "add", ".")
	runGit(workRepo, "commit", "-m", "initial")
	runGit(workRepo, "push", "-u", "origin", "main")
	originMainSHA := runGit(bareOrigin, "rev-parse", "refs/heads/main")

	runGit(tmp, "clone", "--bare", bareOrigin, bareFork)
	runGit(workRepo, "remote", "add", "fork", bareFork)
	runGit(workRepo, "config", "branch.main.remote", "fork")
	runGit(workRepo, "config", "branch.main.pushRemote", "fork")
	runGit(workRepo, "config", "branch.main.merge", "refs/heads/main")

	if err := InstallPrePushHook(workRepo, []string{"main", "master"}); err != nil {
		t.Fatalf("InstallPrePushHook: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. SafeGitPush with branch.main.pushRemote=fork defaults Remote to "fork" and allows fast-forward push on fork's main!
	if err := os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("v2-fork\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pushOut, err := SafeGitPush(ctx, workRepo, GitPushOptions{
		CommitMessage:     "feat: push to fork main",
		ProtectedBranches: []string{"main", "master"},
	})
	if err != nil {
		t.Fatalf("SafeGitPush to distinct fork main failed: %v", err)
	}
	if gotFork := runGit(bareFork, "rev-parse", "refs/heads/main"); gotFork != pushOut.CommitSHA {
		t.Fatalf("expected fork main at %s, got %s", pushOut.CommitSHA, gotFork)
	}
	if gotOrigin := runGit(bareOrigin, "rev-parse", "refs/heads/main"); gotOrigin != originMainSHA {
		t.Fatalf("expected origin main untouched at %s, got %s", originMainSHA, gotOrigin)
	}

	// 2. Force-pushing or deleting `main` on `fork` MUST still be blocked by pre-push hook!
	cmdDelFork := exec.Command("git", "push", "fork", ":refs/heads/main")
	cmdDelFork.Dir = workRepo
	if out, err := cmdDelFork.CombinedOutput(); err == nil {
		t.Fatalf("expected deleting main on fork to be blocked, succeeded:\n%s", string(out))
	}

	// Create a divergent history and verify --force to fork main is blocked.
	runGit(workRepo, "reset", "--hard", "HEAD~1")
	if err := os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("v2-diverged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workRepo, "add", ".")
	runGit(workRepo, "commit", "-m", "divergent commit")
	cmdForceFork := exec.Command("git", "push", "--force", "fork", "HEAD:refs/heads/main")
	cmdForceFork.Dir = workRepo
	if out, err := cmdForceFork.CombinedOutput(); err == nil {
		t.Fatalf("expected force-pushing main on fork to be blocked, succeeded:\n%s", string(out))
	}

	// 3. Bypass check: if someone points `fork` at `origin`'s URL, pushing `main` MUST be blocked by both SafeGitPush and pre-push!
	runGit(workRepo, "remote", "set-url", "fork", bareOrigin)
	if _, err := SafeGitPush(ctx, workRepo, GitPushOptions{
		Remote:            "fork",
		RemoteBranch:      "main",
		ProtectedBranches: []string{"main", "master"},
	}); err == nil || !strings.Contains(err.Error(), "protected branch") {
		t.Fatalf("expected SafeGitPush to block fork pointing at origin URL, got: %v", err)
	}
	cmdSneaky := exec.Command("git", "push", "fork", "HEAD:refs/heads/main")
	cmdSneaky.Dir = workRepo
	if out, err := cmdSneaky.CombinedOutput(); err == nil {
		t.Fatalf("expected pre-push hook to block fork pointing at origin URL, succeeded:\n%s", string(out))
	}
}
