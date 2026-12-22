package vmagent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s) failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initBareOriginWithMain(t *testing.T) (bareOriginDir, seedWorkDir, mainSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	root := t.TempDir()
	bareOriginDir = filepath.Join(root, "origin.git")
	runTestGit(t, "", "init", "--bare", bareOriginDir)

	seedWorkDir = filepath.Join(root, "seed")
	if err := os.MkdirAll(seedWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedWorkDir, "init", "-b", "main")
	runTestGit(t, seedWorkDir, "remote", "add", "origin", bareOriginDir)
	if err := os.WriteFile(filepath.Join(seedWorkDir, "README.md"), []byte("base-main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedWorkDir, "add", "README.md")
	runTestGit(t, seedWorkDir, "-c", "commit.gpgsign=false", "commit", "-m", "initial main commit")
	runTestGit(t, seedWorkDir, "push", "-u", "origin", "main")
	runTestGit(t, bareOriginDir, "symbolic-ref", "HEAD", "refs/heads/main")
	mainSHA = runTestGit(t, seedWorkDir, "rev-parse", "HEAD")
	return bareOriginDir, seedWorkDir, mainSHA
}

func TestSetupRepoFetchesOriginPullRequestHeadRef(t *testing.T) {
	bareOrigin, seedDir, mainSHA := initBareOriginWithMain(t)

	// Simulate a fork PR commit stored ONLY under refs/pull/42/head on origin (not on any refs/heads/* in origin).
	runTestGit(t, seedDir, "checkout", "-b", "local-pr-prep")
	if err := os.WriteFile(filepath.Join(seedDir, "pr42.txt"), []byte("from-pr-42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "add", "pr42.txt")
	runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "feat: fork PR 42 change")
	prSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
	if prSHA == mainSHA {
		t.Fatalf("expected distinct PR commit SHA, got %s", prSHA)
	}
	runTestGit(t, seedDir, "push", "origin", prSHA+":refs/pull/42/head")

	ws := filepath.Join(t.TempDir(), "workspace")
	d := New(Config{
		Workspace: ws,
		RunDir:    t.TempDir(),
		HomeDir:   t.TempDir(),
	})

	norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
		Name:          "workspace",
		URL:           bareOrigin,
		DefaultBranch: "main",
		Branch:        "contributor/pr-42-branch",
		Ref:           "refs/pull/42/head",
		Path:          "/workspace",
		Primary:       true,
	}})
	if err != nil {
		t.Fatalf("normalizeRepoSpecs: %v", err)
	}
	if err := d.setupRepos(context.Background(), norm, "", "", false); err != nil {
		t.Fatalf("setupRepos with refs/pull/42/head: %v", err)
	}

	gotSHA := runTestGit(t, ws, "rev-parse", "HEAD")
	if gotSHA != prSHA {
		t.Fatalf("expected checked-out SHA %s (PR 42 head), got %s (main=%s)", prSHA, gotSHA, mainSHA)
	}
	gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD")
	if gotBranch != "contributor/pr-42-branch" {
		t.Fatalf("expected checked-out branch contributor/pr-42-branch, got %q", gotBranch)
	}
	content, err := os.ReadFile(filepath.Join(ws, "pr42.txt"))
	if err != nil || string(content) != "from-pr-42\n" {
		t.Fatalf("expected pr42.txt from PR commit, got %q err=%v", string(content), err)
	}
}

func TestSetupRepoFetchesForkHeadRepoURL(t *testing.T) {
	bareOrigin, _, mainSHA := initBareOriginWithMain(t)

	// Create a separate bare fork repository cloned from origin with a fork-only branch `feat/fork-only`
	// that does NOT exist on origin at all.
	forkRoot := t.TempDir()
	bareFork := filepath.Join(forkRoot, "fork.git")
	runTestGit(t, "", "clone", "--bare", bareOrigin, bareFork)

	forkWork := filepath.Join(forkRoot, "fork-work")
	runTestGit(t, "", "clone", bareFork, forkWork)
	runTestGit(t, forkWork, "checkout", "-b", "feat/fork-only")
	if err := os.WriteFile(filepath.Join(forkWork, "fork.txt"), []byte("commit-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, forkWork, "add", "fork.txt")
	runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: fork commit 1")
	forkCommit1 := runTestGit(t, forkWork, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(forkWork, "fork.txt"), []byte("commit-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, forkWork, "add", "fork.txt")
	runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: fork commit 2")
	forkCommit2 := runTestGit(t, forkWork, "rev-parse", "HEAD")
	runTestGit(t, forkWork, "push", "-u", "origin", "feat/fork-only")

	t.Run("fork branch without target ref fetches from HeadRepoURL", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			HeadRepoURL:   bareFork,
			DefaultBranch: "main",
			Branch:        "feat/fork-only",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(context.Background(), norm, "", "", false); err != nil {
			t.Fatalf("setupRepos fork branch: %v", err)
		}

		gotSHA := runTestGit(t, ws, "rev-parse", "HEAD")
		if gotSHA != forkCommit2 {
			t.Fatalf("expected fork commit %s, got %s (origin/main=%s)", forkCommit2, gotSHA, mainSHA)
		}
		gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD")
		if gotBranch != "feat/fork-only" {
			t.Fatalf("expected branch feat/fork-only, got %q", gotBranch)
		}
	})

	t.Run("missing refs/pull on origin falls back to HeadRepoURL branch", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			HeadRepoURL:   bareFork,
			DefaultBranch: "main",
			Branch:        "feat/fork-only",
			Ref:           "refs/pull/99/head",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(context.Background(), norm, "", "", false); err != nil {
			t.Fatalf("setupRepos fallback to HeadRepoURL: %v", err)
		}

		gotSHA := runTestGit(t, ws, "rev-parse", "HEAD")
		if gotSHA != forkCommit2 {
			t.Fatalf("expected fork commit %s, got %s", forkCommit2, gotSHA)
		}
	})

	t.Run("specific older commit SHA on fork branch checks out exact SHA", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			HeadRepoURL:   bareFork,
			DefaultBranch: "main",
			Branch:        "feat/fork-only",
			Ref:           forkCommit1,
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(context.Background(), norm, "", "", false); err != nil {
			t.Fatalf("setupRepos specific fork SHA: %v", err)
		}

		gotSHA := runTestGit(t, ws, "rev-parse", "HEAD")
		if gotSHA != forkCommit1 {
			t.Fatalf("expected exact requested fork commit %s, got %s", forkCommit1, gotSHA)
		}
	})

	t.Run("unreachable ref fails explicitly instead of checking out base main", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			HeadRepoURL:   bareFork,
			DefaultBranch: "main",
			Branch:        "feat/nonexistent-branch",
			Ref:           "refs/pull/404/head",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(context.Background(), norm, "", "", false); err == nil {
			t.Fatalf("expected explicit error when ref/branch is unreachable on both origin and HeadRepoURL")
		}
	})
}

func TestIsDistinctForkRepoURL(t *testing.T) {
	cases := []struct {
		name string
		base string
		head string
		want bool
	}{
		{
			name: "distinct github owners https",
			base: "https://github.com/prometeucorp/open-litchi.git",
			head: "https://github.com/contributor/open-litchi.git",
			want: true,
		},
		{
			name: "distinct github owners ssh vs https",
			base: "git@github.com:prometeucorp/open-litchi.git",
			head: "https://github.com/contributor/open-litchi",
			want: true,
		},
		{
			name: "distinct local bare paths",
			base: "/tmp/repos/origin.git",
			head: "/tmp/repos/fork.git",
			want: true,
		},
		{
			name: "distinct non-default http ports",
			base: "http://127.0.0.1:50001/app.git",
			head: "http://127.0.0.1:50002/app.git",
			want: true,
		},
		{
			name: "same repo case and .git and trailing slash differences",
			base: "https://github.com/PrometeuCorp/Open-Litchi.git/",
			head: "https://GITHUB.COM/prometeucorp/open-litchi/",
			want: false,
		},
		{
			name: "same repo ssh scp vs https",
			base: "https://github.com/PrometeuCorp/Open-Litchi.git",
			head: "git@github.com:prometeucorp/open-litchi",
			want: false,
		},
		{
			name: "same repo ssh scheme port 22 vs https port 443",
			base: "ssh://git@github.com:22/prometeucorp/open-litchi.git",
			head: "https://x-access-token:tok@github.com:443/prometeucorp/open-litchi",
			want: false,
		},
		{
			name: "same local bare path with trailing slash and .git",
			base: "/tmp/repos/origin.git/",
			head: "/tmp/repos/origin",
			want: false,
		},
		{
			name: "empty head url",
			base: "https://github.com/prometeucorp/open-litchi.git",
			head: "",
			want: false,
		},
		{
			name: "empty base url",
			base: "",
			head: "https://github.com/contributor/open-litchi.git",
			want: false,
		},
		{
			name: "unsafe dash prefix rejected",
			base: "https://github.com/prometeucorp/open-litchi.git",
			head: "--upload-pack=evil",
			want: false,
		},
		{
			name: "unsafe ext remote helper rejected",
			base: "https://github.com/prometeucorp/open-litchi.git",
			head: "ext::sh -c whoami",
			want: false,
		},
		{
			name: "unsafe custom remote helper rejected",
			base: "https://github.com/prometeucorp/open-litchi.git",
			head: "fd::1",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDistinctForkRepoURL(tc.base, tc.head); got != tc.want {
				t.Fatalf("isDistinctForkRepoURL(%q, %q) = %v, want %v (normBase=%q normHead=%q)",
					tc.base, tc.head, got, tc.want, normalizeGitRepoURL(tc.base), normalizeGitRepoURL(tc.head))
			}
		})
	}
}

func TestForkPRPushRemoteAndSameRepoGuardrails(t *testing.T) {
	ctx := context.Background()

	t.Run("distinct HeadRepoURL configures fork remote and pushes to fork leaving origin untouched", func(t *testing.T) {
		bareOrigin, _, mainSHA := initBareOriginWithMain(t)

		forkRoot := t.TempDir()
		bareFork := filepath.Join(forkRoot, "fork.git")
		runTestGit(t, "", "clone", "--bare", bareOrigin, bareFork)

		forkWork := filepath.Join(forkRoot, "fork-work")
		runTestGit(t, "", "clone", bareFork, forkWork)
		runTestGit(t, forkWork, "checkout", "-b", "feat/fork-pr")
		if err := os.WriteFile(filepath.Join(forkWork, "pr.txt"), []byte("initial-pr\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, forkWork, "add", "pr.txt")
		runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: open fork PR")
		prSHA := runTestGit(t, forkWork, "rev-parse", "HEAD")
		runTestGit(t, forkWork, "push", "-u", "origin", "feat/fork-pr")
		// Also populate refs/pull/55/head on bareOrigin just like GitHub does.
		runTestGit(t, forkWork, "push", bareOrigin, prSHA+":refs/pull/55/head")

		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		setupRaw, _ := json.Marshal(protocol.VMSetupParams{
			EnvID:         "env-fork-55",
			DefaultBranch: "main",
			BranchName:    "feat/fork-pr",
			Repos: []protocol.RepoSpec{{
				Name:          "workspace",
				URL:           bareOrigin,
				HeadRepoURL:   bareFork,
				DefaultBranch: "main",
				Branch:        "feat/fork-pr",
				Ref:           "refs/pull/55/head",
				Path:          "/workspace",
				Primary:       true,
			}},
		})
		if _, err := d.rpcSetup(ctx, setupRaw); err != nil {
			t.Fatalf("rpcSetup fork PR: %v", err)
		}

		// Verify trackedToProtocolRepos preserved HeadRepoURL.
		protoRepos := trackedToProtocolRepos(d.resolveTrackedRepos())
		if len(protoRepos) != 1 || protoRepos[0].HeadRepoURL != bareFork {
			t.Fatalf("expected HeadRepoURL=%q preserved in trackedToProtocolRepos, got %+v", bareFork, protoRepos)
		}

		// Verify git remote and branch push configuration.
		if got := runTestGit(t, ws, "remote", "get-url", "fork"); got != bareFork {
			t.Fatalf("remote.fork.url = %q, want %q", got, bareFork)
		}
		if got := runTestGit(t, ws, "config", "--get", "branch.feat/fork-pr.remote"); got != "fork" {
			t.Fatalf("branch.feat/fork-pr.remote = %q, want fork", got)
		}
		if got := runTestGit(t, ws, "config", "--get", "branch.feat/fork-pr.pushRemote"); got != "fork" {
			t.Fatalf("branch.feat/fork-pr.pushRemote = %q, want fork", got)
		}
		if got := runTestGit(t, ws, "config", "--get", "branch.feat/fork-pr.merge"); got != "refs/heads/feat/fork-pr" {
			t.Fatalf("branch.feat/fork-pr.merge = %q, want refs/heads/feat/fork-pr", got)
		}

		// 1. Plain `git push` from coding agent must push to `bareFork` and leave `bareOrigin` untouched!
		if err := os.WriteFile(filepath.Join(ws, "pr.txt"), []byte("agent-cli-push\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "pr.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "fix: agent plain git push")
		cliPushSHA := runTestGit(t, ws, "rev-parse", "HEAD")
		runTestGit(t, ws, "push")

		if gotForkSHA := runTestGit(t, bareFork, "rev-parse", "refs/heads/feat/fork-pr"); gotForkSHA != cliPushSHA {
			t.Fatalf("expected fork branch updated to %s after plain git push, got %s", cliPushSHA, gotForkSHA)
		}
		if out, err := exec.Command("git", "--git-dir="+bareOrigin, "show-ref", "--verify", "refs/heads/feat/fork-pr").CombinedOutput(); err == nil {
			t.Fatalf("expected NO stray branch created on base origin repo, found: %s", string(out))
		}
		if gotOriginMain := runTestGit(t, bareOrigin, "rev-parse", "refs/heads/main"); gotOriginMain != mainSHA {
			t.Fatalf("expected origin/main untouched at %s, got %s", mainSHA, gotOriginMain)
		}

		// 2. `rpcGitPush` (SafeGitPush) must also push to `bareFork` and leave `bareOrigin` untouched!
		if err := os.WriteFile(filepath.Join(ws, "pr.txt"), []byte("rpc-git-push\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pushRaw, _ := json.Marshal(protocol.EnvGitPushParams{
			CommitMessage: "fix: rpc git push to fork",
		})
		pushResAny, err := d.rpcGitPush(ctx, pushRaw)
		if err != nil {
			t.Fatalf("rpcGitPush fork PR: %v", err)
		}
		pushRes := pushResAny.(protocol.EnvGitPushResult)
		if !pushRes.Pushed || pushRes.Branch != "feat/fork-pr" {
			t.Fatalf("unexpected rpcGitPush result: %+v", pushRes)
		}
		if gotForkSHA := runTestGit(t, bareFork, "rev-parse", "refs/heads/feat/fork-pr"); gotForkSHA != pushRes.CommitSHA {
			t.Fatalf("expected fork branch updated to %s after rpcGitPush, got %s", pushRes.CommitSHA, gotForkSHA)
		}
		if out, err := exec.Command("git", "--git-dir="+bareOrigin, "show-ref", "--verify", "refs/heads/feat/fork-pr").CombinedOutput(); err == nil {
			t.Fatalf("expected NO stray branch on base origin after rpcGitPush, found: %s", string(out))
		}
	})

	t.Run("fork PR whose source branch is main can push to fork while origin main stays protected", func(t *testing.T) {
		bareOrigin, _, mainSHA := initBareOriginWithMain(t)

		forkRoot := t.TempDir()
		bareFork := filepath.Join(forkRoot, "fork-main.git")
		runTestGit(t, "", "clone", "--bare", bareOrigin, bareFork)

		forkWork := filepath.Join(forkRoot, "fork-work")
		runTestGit(t, "", "clone", bareFork, forkWork)
		runTestGit(t, forkWork, "checkout", "main")
		if err := os.WriteFile(filepath.Join(forkWork, "fork-main.txt"), []byte("from-fork-main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, forkWork, "add", "fork-main.txt")
		runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: PR opened from fork main")
		forkMainSHA := runTestGit(t, forkWork, "rev-parse", "HEAD")
		runTestGit(t, forkWork, "push", "origin", "main")
		runTestGit(t, forkWork, "push", bareOrigin, forkMainSHA+":refs/pull/88/head")

		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		setupRaw, _ := json.Marshal(protocol.VMSetupParams{
			EnvID:         "env-fork-main-88",
			DefaultBranch: "main",
			BranchName:    "main",
			Repos: []protocol.RepoSpec{{
				Name:          "workspace",
				URL:           bareOrigin,
				HeadRepoURL:   bareFork,
				DefaultBranch: "main",
				Branch:        "main",
				Ref:           "refs/pull/88/head",
				Path:          "/workspace",
				Primary:       true,
			}},
		})
		if _, err := d.rpcSetup(ctx, setupRaw); err != nil {
			t.Fatalf("rpcSetup fork main PR: %v", err)
		}

		// Plain `git push` on `main` pushes to `fork` (permitted) without touching `origin`!
		if err := os.WriteFile(filepath.Join(ws, "fork-main.txt"), []byte("followup-1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "fork-main.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "fix: commit on fork main")
		commit1 := runTestGit(t, ws, "rev-parse", "HEAD")
		runTestGit(t, ws, "push")

		if got := runTestGit(t, bareFork, "rev-parse", "refs/heads/main"); got != commit1 {
			t.Fatalf("expected fork main at %s, got %s", commit1, got)
		}
		if got := runTestGit(t, bareOrigin, "rev-parse", "refs/heads/main"); got != mainSHA {
			t.Fatalf("expected base origin main untouched at %s, got %s", mainSHA, got)
		}

		// Direct push to `origin` main MUST still be blocked by pre-push guardrail!
		cmdOrigin := exec.Command("git", "push", "origin", "HEAD:refs/heads/main")
		cmdOrigin.Dir = ws
		if out, err := cmdOrigin.CombinedOutput(); err == nil {
			t.Fatalf("expected git push origin main to be blocked, but succeeded:\n%s", string(out))
		} else if !strings.Contains(string(out), "git guardrail") {
			t.Fatalf("expected guardrail message on origin main push, got:\n%s", string(out))
		}

		// `rpcGitPush` on `main` also pushes to `fork`!
		if err := os.WriteFile(filepath.Join(ws, "fork-main.txt"), []byte("followup-2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pushRaw, _ := json.Marshal(protocol.EnvGitPushParams{
			CommitMessage: "fix: second commit via rpcGitPush on fork main",
		})
		pushResAny, err := d.rpcGitPush(ctx, pushRaw)
		if err != nil {
			t.Fatalf("rpcGitPush on fork main failed: %v", err)
		}
		pushRes := pushResAny.(protocol.EnvGitPushResult)
		if got := runTestGit(t, bareFork, "rev-parse", "refs/heads/main"); got != pushRes.CommitSHA {
			t.Fatalf("expected fork main at %s, got %s", pushRes.CommitSHA, got)
		}
		if got := runTestGit(t, bareOrigin, "rev-parse", "refs/heads/main"); got != mainSHA {
			t.Fatalf("expected base origin main still untouched at %s, got %s", mainSHA, got)
		}
	})

	t.Run("same-repo HeadRepoURL does NOT create fork remote and pushes to origin with guardrails", func(t *testing.T) {
		bareOrigin, seedDir, _ := initBareOriginWithMain(t)
		runTestGit(t, seedDir, "checkout", "-b", "feat/same-repo")
		if err := os.WriteFile(filepath.Join(seedDir, "same.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seedDir, "add", "same.txt")
		runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "feat: same-repo PR")
		runTestGit(t, seedDir, "push", "-u", "origin", "feat/same-repo")
		prSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
		runTestGit(t, seedDir, "push", "origin", prSHA+":refs/pull/12/head")

		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		// Pass trailing slash / stripped .git variant of bareOrigin as HeadRepoURL.
		sameRepoVariant := strings.TrimSuffix(bareOrigin, ".git") + "/"
		setupRaw, _ := json.Marshal(protocol.VMSetupParams{
			EnvID:         "env-same-12",
			DefaultBranch: "main",
			BranchName:    "feat/same-repo",
			Repos: []protocol.RepoSpec{{
				Name:          "workspace",
				URL:           bareOrigin,
				HeadRepoURL:   sameRepoVariant,
				DefaultBranch: "main",
				Branch:        "feat/same-repo",
				Ref:           "refs/pull/12/head",
				Path:          "/workspace",
				Primary:       true,
			}},
		})
		if _, err := d.rpcSetup(ctx, setupRaw); err != nil {
			t.Fatalf("rpcSetup same-repo PR: %v", err)
		}

		// Must NOT create a `fork` remote!
		cmdGetFork := exec.Command("git", "remote", "get-url", "fork")
		cmdGetFork.Dir = ws
		if out, err := cmdGetFork.CombinedOutput(); err == nil {
			t.Fatalf("expected NO fork remote for same-repo HeadRepoURL, got: %s", string(out))
		}

		// Pushing feature branch via rpcGitPush pushes to `origin`.
		if err := os.WriteFile(filepath.Join(ws, "same.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pushRaw, _ := json.Marshal(protocol.EnvGitPushParams{
			CommitMessage: "feat: update same-repo PR",
		})
		pushResAny, err := d.rpcGitPush(ctx, pushRaw)
		if err != nil {
			t.Fatalf("rpcGitPush same-repo PR: %v", err)
		}
		pushRes := pushResAny.(protocol.EnvGitPushResult)
		if got := runTestGit(t, bareOrigin, "rev-parse", "refs/heads/feat/same-repo"); got != pushRes.CommitSHA {
			t.Fatalf("expected origin feat/same-repo updated to %s, got %s", pushRes.CommitSHA, got)
		}

		// Pushing to protected `main` via rpcGitPush MUST be blocked!
		badPushRaw, _ := json.Marshal(protocol.EnvGitPushParams{
			RemoteBranch: "main",
		})
		if _, err := d.rpcGitPush(ctx, badPushRaw); err == nil || !strings.Contains(err.Error(), "protected branch") {
			t.Fatalf("expected protected branch error when pushing main on same-repo PR, got: %v", err)
		}
	})
}

func TestSetupReposPreservesLocalCommitsFastForwardsAndRejectsDivergedOrDirty(t *testing.T) {
	ctx := context.Background()

	// 1. Create a pinned dependency repository (tagged v1.0.0, with main advancing past v1.0.0)
	//    and a target PR repository with a fork PR ref (refs/pull/8/head).
	depOrigin, depSeed, _ := initBareOriginWithMain(t)
	runTestGit(t, depSeed, "tag", "v1.0.0")
	depV1SHA := runTestGit(t, depSeed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(depSeed, "README.md"), []byte("dep-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, depSeed, "add", "README.md")
	runTestGit(t, depSeed, "-c", "commit.gpgsign=false", "commit", "-m", "advance dep main past v1.0.0")
	runTestGit(t, depSeed, "push", "origin", "main", "--tags")

	appOrigin, _, _ := initBareOriginWithMain(t)
	forkRoot := t.TempDir()
	bareFork := filepath.Join(forkRoot, "fork.git")
	runTestGit(t, "", "clone", "--bare", appOrigin, bareFork)

	forkWork := filepath.Join(forkRoot, "fork-work")
	runTestGit(t, "", "clone", bareFork, forkWork)
	runTestGit(t, forkWork, "checkout", "-b", "feat/pr-8")
	if err := os.WriteFile(filepath.Join(forkWork, "feature.txt"), []byte("pr-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, forkWork, "add", "feature.txt")
	runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: initial PR commit")
	prCommit1 := runTestGit(t, forkWork, "rev-parse", "HEAD")
	runTestGit(t, forkWork, "push", "-u", "origin", "feat/pr-8")
	runTestGit(t, forkWork, "push", appOrigin, prCommit1+":refs/pull/8/head")

	ws := filepath.Join(t.TempDir(), "workspace")
	d := New(Config{
		Workspace: ws,
		RunDir:    t.TempDir(),
		HomeDir:   t.TempDir(),
	})

	specs := []protocol.RepoSpec{
		{
			Name:          "sdk-dep",
			URL:           depOrigin,
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace/sdk-dep",
			Primary:       false,
		},
		{
			Name:          "payments-app",
			URL:           appOrigin,
			HeadRepoURL:   bareFork,
			DefaultBranch: "main",
			Branch:        "feat/pr-8",
			Ref:           "refs/pull/8/head",
			Path:          "/workspace/payments-app",
			Primary:       true,
		},
	}
	norm, err := normalizeRepoSpecs(ws, specs)
	if err != nil {
		t.Fatalf("normalizeRepoSpecs: %v", err)
	}
	if err := d.setupRepos(ctx, norm, "", "", false); err != nil {
		t.Fatalf("initial setupRepos: %v", err)
	}

	depDir := filepath.Join(ws, "sdk-dep")
	appDir := filepath.Join(ws, "payments-app")

	if got := runTestGit(t, depDir, "rev-parse", "HEAD"); got != depV1SHA {
		t.Fatalf("expected sdk-dep pinned at v1.0.0 (%s), got %s", depV1SHA, got)
	}
	if got := runTestGit(t, appDir, "rev-parse", "HEAD"); got != prCommit1 {
		t.Fatalf("expected payments-app at prCommit1 (%s), got %s", prCommit1, got)
	}

	// 2. Agent commits locally on feat/pr-8 (unpushed commit ahead of FETCH_HEAD):
	//    Re-running setupRepos (simulating VM resume / follow-up setup) MUST preserve the local commit!
	if err := os.WriteFile(filepath.Join(appDir, "local_agent.txt"), []byte("unpushed-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, appDir, "add", "local_agent.txt")
	runTestGit(t, appDir, "-c", "commit.gpgsign=false", "commit", "-m", "fix: unpushed agent commit")
	agentLocal1 := runTestGit(t, appDir, "rev-parse", "HEAD")

	if err := d.setupRepos(ctx, norm, "", "", false); err != nil {
		t.Fatalf("resume setupRepos with unpushed local commit failed: %v", err)
	}
	if got := runTestGit(t, appDir, "rev-parse", "HEAD"); got != agentLocal1 {
		t.Fatalf("setupRepos discarded local commit! HEAD=%s, want %s (prCommit1=%s)", got, agentLocal1, prCommit1)
	}
	if got := runTestGit(t, depDir, "rev-parse", "HEAD"); got != depV1SHA {
		t.Fatalf("expected sdk-dep untouched at %s, got %s", depV1SHA, got)
	}

	// Even if HEAD was temporarily switched to main (clean working tree), setupRepos switches back
	// to feat/pr-8 WITHOUT resetting agentLocal1 back to prCommit1!
	runTestGit(t, appDir, "checkout", "main")
	if err := d.setupRepos(ctx, norm, "", "", false); err != nil {
		t.Fatalf("setupRepos switching back to ahead PR branch failed: %v", err)
	}
	if got := runTestGit(t, appDir, "rev-parse", "--abbrev-ref", "HEAD"); got != "feat/pr-8" {
		t.Fatalf("expected switched back to feat/pr-8, got %q", got)
	}
	if got := runTestGit(t, appDir, "rev-parse", "HEAD"); got != agentLocal1 {
		t.Fatalf("switching back discarded local commit! HEAD=%s, want %s", got, agentLocal1)
	}

	// 3. Push agentLocal1 and advance remote PR to remoteCommit2 (local branch is now behind remoteCommit2):
	//    - Dirty working tree MUST error rather than clobbering uncommitted edits;
	//    - Clean working tree MUST fast-forward cleanly to remoteCommit2!
	runTestGit(t, appDir, "push", "fork", "feat/pr-8")
	runTestGit(t, forkWork, "pull", "--ff-only", "origin", "feat/pr-8")
	if err := os.WriteFile(filepath.Join(forkWork, "feature.txt"), []byte("pr-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, forkWork, "add", "feature.txt")
	runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: remote PR commit 2")
	remoteCommit2 := runTestGit(t, forkWork, "rev-parse", "HEAD")
	runTestGit(t, forkWork, "push", "origin", "feat/pr-8")
	runTestGit(t, forkWork, "push", appOrigin, remoteCommit2+":refs/pull/8/head")

	// Dirty tracked file blocks fast-forward with clear error and preserves dirty content.
	if err := os.WriteFile(filepath.Join(appDir, "feature.txt"), []byte("dirty-local-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.setupRepos(ctx, norm, "", "", false); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("expected uncommitted changes error when fast-forwarding dirty tree, got: %v", err)
	}
	if gotContent, rErr := os.ReadFile(filepath.Join(appDir, "feature.txt")); rErr != nil || string(gotContent) != "dirty-local-edit\n" {
		t.Fatalf("expected dirty local edit preserved, got %q err=%v", string(gotContent), rErr)
	}

	// Restore clean file and verify fast-forward to remoteCommit2 succeeds.
	runTestGit(t, appDir, "checkout", "--", "feature.txt")
	if err := d.setupRepos(ctx, norm, "", "", false); err != nil {
		t.Fatalf("clean fast-forward setupRepos failed: %v", err)
	}
	if got := runTestGit(t, appDir, "rev-parse", "HEAD"); got != remoteCommit2 {
		t.Fatalf("expected fast-forward to %s, got %s", remoteCommit2, got)
	}

	// 4. Diverged local commit vs remote PR head:
	//    setupRepos MUST refuse to overwrite local commits and return a clear error!
	if err := os.WriteFile(filepath.Join(appDir, "precious_local.txt"), []byte("do-not-lose-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, appDir, "add", "precious_local.txt")
	runTestGit(t, appDir, "-c", "commit.gpgsign=false", "commit", "-m", "feat: unpushed local commit 2")
	preciousLocalSHA := runTestGit(t, appDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(forkWork, "remote_diverged.txt"), []byte("conflicting-remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, forkWork, "add", "remote_diverged.txt")
	runTestGit(t, forkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: diverged remote PR commit")
	remoteDivergedSHA := runTestGit(t, forkWork, "rev-parse", "HEAD")
	runTestGit(t, forkWork, "push", "origin", "feat/pr-8")
	runTestGit(t, forkWork, "push", appOrigin, remoteDivergedSHA+":refs/pull/8/head")

	divErr := d.setupRepos(ctx, norm, "", "", false)
	if divErr == nil || !strings.Contains(divErr.Error(), "has commits missing from fetched PR head") {
		t.Fatalf("expected explicit diverged commit error from setupRepos, got: %v", divErr)
	}
	if got := runTestGit(t, appDir, "rev-parse", "HEAD"); got != preciousLocalSHA {
		t.Fatalf("diverged setupRepos lost local commit! HEAD=%s, want %s", got, preciousLocalSHA)
	}
	if gotContent, rErr := os.ReadFile(filepath.Join(appDir, "precious_local.txt")); rErr != nil || string(gotContent) != "do-not-lose-me\n" {
		t.Fatalf("expected precious_local.txt preserved on disk, got %q err=%v", string(gotContent), rErr)
	}
}

func TestSetupReposPinnedRefChecksOutExactTagAndSHAWhenMainIsAhead(t *testing.T) {
	ctx := context.Background()

	// Build bare origin with:
	//   C1 (tagged v1.0.0) -> C2 -> C3 (tagged v2.0.0) -> C4 (HEAD of main).
	bareOrigin, seedDir, c1SHA := initBareOriginWithMain(t)
	runTestGit(t, seedDir, "tag", "v1.0.0")

	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("main-c2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "add", "README.md")
	runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "advance main to C2")
	c2SHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("release-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "add", "README.md")
	runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "release v2.0.0")
	runTestGit(t, seedDir, "tag", "v2.0.0")
	c3SHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("main-c4-unreleased\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedDir, "add", "README.md")
	runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "advance main to C4")
	c4SHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	runTestGit(t, seedDir, "push", "origin", "main", "--tags")
	// Also publish refs/pull/7/head pointing to C1 (an older ancestor of origin/main C4).
	runTestGit(t, seedDir, "push", "origin", c1SHA+":refs/pull/7/head")

	t.Run("pinned tag with Branch main checks out C1 not newer origin main and handles resume and pin updates", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})

		v1Spec := []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace",
			Primary:       true,
		}}
		normV1, err := normalizeRepoSpecs(ws, v1Spec)
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("initial setupRepos v1.0.0: %v", err)
		}

		// Must check out exact C1 (v1.0.0), NOT C2/C3/C4!
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected pinned tag v1.0.0 (%s), got %s (origin/main=%s)", c1SHA, got, c4SHA)
		}
		if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "main" {
			t.Fatalf("expected branch main, got %q", gotBranch)
		}

		// Re-run setupRepos (simulating VM resume with unchanged pin): stays at C1.
		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("resume setupRepos v1.0.0: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected C1 preserved on resume (%s), got %s", c1SHA, got)
		}

		// Clean pin update from v1.0.0 -> v2.0.0 updates to C3, and back to v1.0.0 rolls back to C1!
		v2Spec := []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}}
		normV2, err := normalizeRepoSpecs(ws, v2Spec)
		if err != nil {
			t.Fatalf("normalizeRepoSpecs v2: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err != nil {
			t.Fatalf("clean pin upgrade to v2.0.0 failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c3SHA {
			t.Fatalf("expected v2.0.0 (%s), got %s", c3SHA, got)
		}
		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("clean pin rollback to v1.0.0 failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected rollback to v1.0.0 (%s), got %s", c1SHA, got)
		}

		// Local commit on top of pinned C1 is preserved on VM resume with same Ref=v1.0.0,
		// and changing Ref to v2.0.0 refuses to overwrite local commits!
		if err := os.WriteFile(filepath.Join(ws, "local.txt"), []byte("on-top-of-v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "local.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "feat: local work on v1.0.0")
		localSHA := runTestGit(t, ws, "rev-parse", "HEAD")

		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("resume setupRepos with local commit on top of v1.0.0 failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != localSHA {
			t.Fatalf("expected local commit %s preserved on resume, got %s", localSHA, got)
		}

		if err := d.setupRepos(ctx, normV2, "", "", false); err == nil {
			t.Fatalf("expected error refusing to overwrite local commit when changing pinned ref to v2.0.0")
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != localSHA {
			t.Fatalf("expected local commit %s preserved after rejected pin change, got %s", localSHA, got)
		}
	})

	t.Run("pinned exact commit SHA with Branch main checks out exact SHA", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		norm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           c2SHA,
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, norm, "", "", false); err != nil {
			t.Fatalf("setupRepos exact SHA: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c2SHA {
			t.Fatalf("expected exact pinned SHA %s, got %s (origin/main=%s)", c2SHA, got, c4SHA)
		}
	})

	t.Run("detached pinned tag snapshot followed by Branch main boot keeps exact pinned commit", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		detachedNorm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "",
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs detached: %v", err)
		}
		if err := d.setupRepos(ctx, detachedNorm, "", "", true); err != nil {
			t.Fatalf("snapshot setupRepos detached v1.0.0: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected detached HEAD at %s, got %s", c1SHA, got)
		}
		if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "HEAD" {
			t.Fatalf("expected detached HEAD, got %q", gotBranch)
		}

		// Subsequent environment boot from snapshot with Hub-populated Branch="main", Ref="v1.0.0"
		// MUST keep C1 (v1.0.0) on branch main rather than jumping to origin/main C4!
		bootNorm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs boot: %v", err)
		}
		if err := d.setupRepos(ctx, bootNorm, "", "", false); err != nil {
			t.Fatalf("boot setupRepos from snapshot: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected HEAD to remain at pinned v1.0.0 (%s), got %s (origin/main=%s)", c1SHA, got, c4SHA)
		}
		if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "main" {
			t.Fatalf("expected branch main after boot, got %q", gotBranch)
		}
	})

	t.Run("PR head pointing to ancestor of origin main checks out PR commit on fresh clone and preserves local commits on resume", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		prNorm, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "refs/pull/7/head",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs PR 7: %v", err)
		}
		if err := d.setupRepos(ctx, prNorm, "", "", false); err != nil {
			t.Fatalf("initial setupRepos PR 7: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c1SHA {
			t.Fatalf("expected PR 7 ancestor head %s checked out on fresh clone, got %s (origin/main=%s)", c1SHA, got, c4SHA)
		}

		// Local commit L on top of C1 is preserved on subsequent setupRepos (VM resume).
		if err := os.WriteFile(filepath.Join(ws, "pr7_fix.txt"), []byte("agent-fix\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "pr7_fix.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "fix: local PR 7 commit")
		localPRSHA := runTestGit(t, ws, "rev-parse", "HEAD")

		if err := d.setupRepos(ctx, prNorm, "", "", false); err != nil {
			t.Fatalf("resume setupRepos PR 7: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != localPRSHA {
			t.Fatalf("expected local commit %s preserved on PR 7 resume, got %s", localPRSHA, got)
		}
	})

	t.Run("older Golden Snapshot detached at tag without litchi config updates cleanly to changed pin", func(t *testing.T) {
		// Create a release-only tag v0.9.0 not reachable from origin/main (diverged off C1),
		// simulating an older Golden Snapshot detached at v0.9.0 before v2.0.0 even existed
		// in the snapshot's local tag cache and with zero litchi.* git config markers.
		runTestGit(t, seedDir, "checkout", "--detach", c1SHA)
		if err := os.WriteFile(filepath.Join(seedDir, "release.txt"), []byte("v0.9.0-hotfix\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seedDir, "add", "release.txt")
		runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "release v0.9.0 on hotfix line")
		v09SHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
		runTestGit(t, seedDir, "tag", "v0.9.0")
		runTestGit(t, seedDir, "push", "origin", "refs/tags/v0.9.0")
		runTestGit(t, seedDir, "checkout", "main")

		ws := filepath.Join(t.TempDir(), "workspace")
		runTestGit(t, "", "clone", bareOrigin, ws)
		runTestGit(t, ws, "checkout", "--detach", "v0.9.0")
		// Simulate an older snapshot that had not fetched v2.0.0 yet and had NO litchi.* config keys.
		runTestGit(t, ws, "tag", "-d", "v2.0.0")

		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err != nil {
			t.Fatalf("setupRepos on older detached-tag snapshot without litchi.* markers failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c3SHA {
			t.Fatalf("expected updated pin v2.0.0 (%s), got %s (old snapshot=%s)", c3SHA, got, v09SHA)
		}
		if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "main" {
			t.Fatalf("expected branch main, got %q", gotBranch)
		}
		if gotCfg := runTestGit(t, ws, "config", "--get", "litchi.lastPinnedSHA"); gotCfg != c3SHA {
			t.Fatalf("expected litchi.lastPinnedSHA=%s, got %q", c3SHA, gotCfg)
		}
	})

	t.Run("older Golden Snapshot with legacy litchi.lastSyncedPRHead updates cleanly to changed pin", func(t *testing.T) {
		// Push an unreferenced commit SHA (not on any branch or tag) to origin via a custom ref,
		// clone into ws, detach at that SHA with ONLY legacy litchi.lastSyncedPRHead set (no litchi.lastPinnedSHA),
		// then delete the custom ref so the commit is not reachable from any branch or tag!
		runTestGit(t, seedDir, "checkout", "--detach", c1SHA)
		if err := os.WriteFile(filepath.Join(seedDir, "legacy_pin.txt"), []byte("pinned-sha-only\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seedDir, "add", "legacy_pin.txt")
		runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "legacy pinned commit")
		legacyPinSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
		runTestGit(t, seedDir, "push", "origin", legacyPinSHA+":refs/custom/legacy-pin")
		runTestGit(t, seedDir, "checkout", "main")

		ws := filepath.Join(t.TempDir(), "workspace")
		runTestGit(t, "", "clone", bareOrigin, ws)
		runTestGit(t, ws, "fetch", "--no-tags", "origin", "refs/custom/legacy-pin")
		runTestGit(t, ws, "checkout", "--detach", legacyPinSHA)
		runTestGit(t, ws, "config", "litchi.lastSyncedPRHead", legacyPinSHA)
		runTestGit(t, bareOrigin, "update-ref", "-d", "refs/custom/legacy-pin")

		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err != nil {
			t.Fatalf("setupRepos on older snapshot with legacy litchi.lastSyncedPRHead failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c3SHA {
			t.Fatalf("expected updated pin v2.0.0 (%s), got %s", c3SHA, got)
		}
		if gotCfg := runTestGit(t, ws, "config", "--get", "litchi.lastPinnedSHA"); gotCfg != c3SHA {
			t.Fatalf("expected litchi.lastPinnedSHA=%s, got %q", c3SHA, gotCfg)
		}
	})

	t.Run("unmarked or legacy-marked workspace with unpushed local commit refuses pin change and preserves commit", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		runTestGit(t, "", "clone", bareOrigin, ws)
		runTestGit(t, ws, "checkout", "-B", "main", "v1.0.0")
		// No litchi.* config markers at all, plus an unpushed local commit L on top of v1.0.0!
		if err := os.WriteFile(filepath.Join(ws, "unpushed_local.txt"), []byte("keep-me\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "unpushed_local.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "feat: unpushed local work on v1.0.0")
		localSHA := runTestGit(t, ws, "rev-parse", "HEAD")

		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err == nil {
			t.Fatalf("expected setupRepos to refuse overwriting unpushed local commit when changing pin to v2.0.0")
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != localSHA {
			t.Fatalf("expected unpushed local commit %s preserved, got %s", localSHA, got)
		}
	})

	t.Run("locally tagged unpushed commit (lightweight, annotated, and overwritten tag) refuses pin change and stays on branch", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})

		normV1, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs v1: %v", err)
		}
		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("initial setupRepos v1.0.0: %v", err)
		}

		// User makes an unpushed local commit L on main modifying README.md + adding tagged_work.txt,
		// and tags L locally with BOTH lightweight and annotated tags (plus overwrites local v1.0.0 and v2.0.0!).
		if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("local-tagged-readme\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "tagged_work.txt"), []byte("precious-tagged-local-work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, ws, "add", "README.md", "tagged_work.txt")
		runTestGit(t, ws, "-c", "commit.gpgsign=false", "commit", "-m", "feat: locally tagged unpushed commit")
		localSHA := runTestGit(t, ws, "rev-parse", "HEAD")

		runTestGit(t, ws, "tag", "local-wip")
		runTestGit(t, ws, "-c", "tag.gpgsign=false", "tag", "-a", "-m", "local annotated wip", "local-annotated")
		runTestGit(t, ws, "tag", "-f", "v1.0.0")
		runTestGit(t, ws, "tag", "-f", "v2.0.0")

		for _, targetRef := range []string{"v2.0.0", "refs/tags/v2.0.0"} {
			normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
				Name:          "workspace",
				URL:           bareOrigin,
				Branch:        "main",
				DefaultBranch: "main",
				Ref:           targetRef,
				Path:          "/workspace",
				Primary:       true,
			}})
			if err != nil {
				t.Fatalf("normalizeRepoSpecs(%s): %v", targetRef, err)
			}
			if err := d.setupRepos(ctx, normV2, "", "", false); err == nil {
				t.Fatalf("expected setupRepos(%s) to refuse overwriting locally tagged unpushed commit %s", targetRef, localSHA)
			}
			if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "main" {
				t.Fatalf("expected HEAD to remain on main after refused pin change (%s), got %q", targetRef, gotBranch)
			}
			if gotSHA := runTestGit(t, ws, "rev-parse", "HEAD"); gotSHA != localSHA {
				t.Fatalf("expected HEAD to remain at locally tagged commit %s (%s), got %s", localSHA, targetRef, gotSHA)
			}
			if gotBranchSHA := runTestGit(t, ws, "rev-parse", "refs/heads/main"); gotBranchSHA != localSHA {
				t.Fatalf("expected refs/heads/main to remain at %s (%s), got %s", localSHA, targetRef, gotBranchSHA)
			}
			content, rErr := os.ReadFile(filepath.Join(ws, "tagged_work.txt"))
			if rErr != nil || string(content) != "precious-tagged-local-work\n" {
				t.Fatalf("expected tagged_work.txt intact in working tree (%s), got %q err=%v", targetRef, string(content), rErr)
			}
		}

		// Also verify an older unmarked workspace (no litchi.* config keys at all) with a locally tagged unpushed commit refuses pin change!
		runTestGit(t, ws, "config", "--unset-all", "litchi.lastPinnedSHA")
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs unmarked v2: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err == nil {
			t.Fatalf("expected unmarked workspace with locally tagged unpushed commit to refuse pin change to v2.0.0")
		}
		if gotSHA := runTestGit(t, ws, "rev-parse", "HEAD"); gotSHA != localSHA {
			t.Fatalf("expected HEAD to remain at %s in unmarked workspace, got %s", localSHA, gotSHA)
		}
	})

	t.Run("remote-confirmed annotated tag on non-branch commit in unmarked Golden Snapshot updates cleanly to changed pin", func(t *testing.T) {
		// Create an annotated tag v1.0.0-annotated on origin pointing to a commit NOT reachable from origin/main.
		runTestGit(t, seedDir, "checkout", "--detach", c1SHA)
		if err := os.WriteFile(filepath.Join(seedDir, "annotated_release.txt"), []byte("v1-annotated-only\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, seedDir, "add", "annotated_release.txt")
		runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "release v1.0.0-annotated off-branch")
		annCommitSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
		runTestGit(t, seedDir, "-c", "tag.gpgsign=false", "tag", "-a", "-m", "official v1.0.0-annotated release", "v1.0.0-annotated")
		runTestGit(t, seedDir, "push", "origin", "refs/tags/v1.0.0-annotated")
		runTestGit(t, seedDir, "checkout", "main")

		// Simulate an older Golden Snapshot detached at v1.0.0-annotated with zero litchi.* config keys.
		ws := filepath.Join(t.TempDir(), "workspace")
		runTestGit(t, "", "clone", bareOrigin, ws)
		runTestGit(t, ws, "checkout", "--detach", "v1.0.0-annotated")
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != annCommitSHA {
			t.Fatalf("expected snapshot detached at %s, got %s", annCommitSHA, got)
		}

		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           bareOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err != nil {
			t.Fatalf("setupRepos on Golden Snapshot detached at remote-confirmed annotated tag failed: %v", err)
		}
		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != c3SHA {
			t.Fatalf("expected updated pin v2.0.0 (%s), got %s", c3SHA, got)
		}
		if gotBranch := runTestGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "main" {
			t.Fatalf("expected branch main, got %q", gotBranch)
		}
	})

	t.Run("existing snapshot populates new upstream tags for git describe without overwriting local user tags", func(t *testing.T) {
		snapOrigin, snapSeed, snapV1SHA := initBareOriginWithMain(t)
		runTestGit(t, snapSeed, "-c", "tag.gpgsign=false", "tag", "-a", "-m", "release v1.0.0", "v1.0.0")
		runTestGit(t, snapSeed, "push", "origin", "refs/tags/v1.0.0")

		// Initialize snapshot workspace at v1.0.0 before v2.0.0 exists on origin.
		ws := filepath.Join(t.TempDir(), "workspace")
		d := New(Config{
			Workspace: ws,
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		})
		normV1, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           snapOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v1.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs v1: %v", err)
		}
		if err := d.setupRepos(ctx, normV1, "", "", false); err != nil {
			t.Fatalf("initial snapshot setupRepos v1.0.0: %v", err)
		}
		if got := runTestGit(t, ws, "describe", "--tags", "--exact-match", "HEAD"); got != "v1.0.0" {
			t.Fatalf("expected initial describe v1.0.0, got %q", got)
		}

		// Create a pre-existing local user tag (`user-custom-tag`), a locally moved `v1.0.0`
		// pointing to a separate unreferenced local tag target commit (without moving HEAD/main),
		// and a hierarchical local user tag `rel` that D/F-conflicts with an upstream `rel/v2.0.0`.
		customTagCommit := runTestGit(t, ws, "commit-tree", "HEAD^{tree}", "-m", "local custom tag target")
		runTestGit(t, ws, "tag", "user-custom-tag", customTagCommit)
		runTestGit(t, ws, "tag", "-f", "v1.0.0", customTagCommit)
		runTestGit(t, ws, "tag", "rel", snapV1SHA)

		// Upstream origin publishes a new release commit with annotated tag v2.0.0 (plus rel/v2.0.0).
		if err := os.WriteFile(filepath.Join(snapSeed, "README.md"), []byte("release-v2.0.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, snapSeed, "add", "README.md")
		runTestGit(t, snapSeed, "-c", "commit.gpgsign=false", "commit", "-m", "release v2.0.0")
		snapV2SHA := runTestGit(t, snapSeed, "rev-parse", "HEAD")
		runTestGit(t, snapSeed, "-c", "tag.gpgsign=false", "tag", "-a", "-m", "official release v2.0.0", "v2.0.0")
		snapV2TagObjSHA := runTestGit(t, snapSeed, "rev-parse", "refs/tags/v2.0.0")
		runTestGit(t, snapSeed, "tag", "rel/v2.0.0")
		runTestGit(t, snapSeed, "push", "origin", "main", "refs/tags/v2.0.0", "refs/tags/rel/v2.0.0")

		// Restore snapshot and check out v2.0.0.
		normV2, err := normalizeRepoSpecs(ws, []protocol.RepoSpec{{
			Name:          "workspace",
			URL:           snapOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Ref:           "v2.0.0",
			Path:          "/workspace",
			Primary:       true,
		}})
		if err != nil {
			t.Fatalf("normalizeRepoSpecs v2: %v", err)
		}
		if err := d.setupRepos(ctx, normV2, "", "", false); err != nil {
			t.Fatalf("setupRepos upgrade to v2.0.0: %v", err)
		}

		if got := runTestGit(t, ws, "rev-parse", "HEAD"); got != snapV2SHA {
			t.Fatalf("expected HEAD at v2.0.0 commit %s, got %s", snapV2SHA, got)
		}
		// Both `git describe --tags --exact-match HEAD` and annotated-only `git describe --exact-match HEAD`
		// (as well as Makefile's `git describe --tags --always --dirty`) must report v2.0.0!
		if got := runTestGit(t, ws, "describe", "--tags", "--exact-match", "HEAD"); got != "v2.0.0" {
			t.Fatalf("expected git describe --tags --exact-match HEAD = v2.0.0, got %q", got)
		}
		if got := runTestGit(t, ws, "describe", "--exact-match", "HEAD"); got != "v2.0.0" {
			t.Fatalf("expected annotated git describe --exact-match HEAD = v2.0.0, got %q", got)
		}
		if got := runTestGit(t, ws, "describe", "--tags", "--always", "--dirty"); got != "v2.0.0" {
			t.Fatalf("expected Makefile git describe --tags --always --dirty = v2.0.0, got %q", got)
		}
		if gotType := runTestGit(t, ws, "cat-file", "-t", "refs/tags/v2.0.0"); gotType != "tag" {
			t.Fatalf("expected annotated tag object type 'tag' for refs/tags/v2.0.0, got %q", gotType)
		}
		if gotObj := runTestGit(t, ws, "rev-parse", "refs/tags/v2.0.0"); gotObj != snapV2TagObjSHA {
			t.Fatalf("expected refs/tags/v2.0.0 object SHA %s, got %s", snapV2TagObjSHA, gotObj)
		}

		// Pre-existing local user tags (`user-custom-tag`, locally modified `v1.0.0`, and `rel`) must NOT be overwritten!
		if got := runTestGit(t, ws, "rev-parse", "refs/tags/user-custom-tag"); got != customTagCommit {
			t.Fatalf("expected user-custom-tag preserved at %s, got %s", customTagCommit, got)
		}
		if got := runTestGit(t, ws, "rev-parse", "refs/tags/v1.0.0"); got != customTagCommit {
			t.Fatalf("expected locally modified v1.0.0 tag preserved at %s, got %s", customTagCommit, got)
		}
		if got := runTestGit(t, ws, "rev-parse", "refs/tags/rel"); got != snapV1SHA {
			t.Fatalf("expected local rel tag preserved at %s, got %s", snapV1SHA, got)
		}
	})
}
