package vmagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
)

type trackedRepo struct {
	Name            string
	URL             string
	HeadRepoURL     string
	RelPath         string
	AbsDir          string
	DefaultBranch   string
	Branch          string
	Ref             string
	Primary         bool
	Depth           int
	ProtectBranches []string
}

// resolveRepoDir normalizes both workspace-relative ("." or "api") and absolute
// ("/workspace", "/workspace/api", or "<workspace>/api") RepoSpec.Path values
// via blueprint.ValidateWorkspaceRelPath and verifies no symlink traversal escapes
// the workspace root.
func resolveRepoDir(workspace, rawPath, repoName string) (absDir, relPath string, err error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		p = strings.TrimSpace(repoName)
	}
	if p == "" {
		p = "."
	}
	if strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return "", "", fmt.Errorf("repo path %q contains forbidden characters", rawPath)
	}

	cleanWS := filepath.Clean(workspace)
	if strings.HasPrefix(p, "/") {
		cleanP := filepath.Clean(p)
		switch {
		case cleanP == cleanWS || cleanP == blueprint.DefaultWorkspaceRoot:
			p = "."
		case strings.HasPrefix(cleanP, cleanWS+string(os.PathSeparator)):
			p = filepath.ToSlash(strings.TrimPrefix(cleanP, cleanWS+string(os.PathSeparator)))
		case strings.HasPrefix(cleanP, blueprint.DefaultWorkspaceRoot+"/"):
			p = strings.TrimPrefix(cleanP, blueprint.DefaultWorkspaceRoot+"/")
		default:
			return "", "", fmt.Errorf("repo path %q escapes workspace %q", rawPath, workspace)
		}
	}

	relPath, err = blueprint.ValidateWorkspaceRelPath(p, true)
	if err != nil {
		return "", "", err
	}
	if relPath == "." {
		absDir = cleanWS
	} else {
		absDir = filepath.Join(cleanWS, filepath.FromSlash(relPath))
	}
	if err := ensureNoSymlinkEscape(cleanWS, absDir); err != nil {
		return "", "", err
	}
	return absDir, relPath, nil
}

// normalizeRepoSpecs resolves, validates, checks for path collisions / illegal
// nesting, and orders RepoSpecs with any umbrella "." repo first.
func normalizeRepoSpecs(workspace string, specs []protocol.RepoSpec) ([]trackedRepo, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]trackedRepo, 0, len(specs))
	seenPaths := make(map[string]string, len(specs))
	var nonDotPaths []string

	for i, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			name = fmt.Sprintf("repo-%d", i+1)
		}
		absDir, relPath, err := resolveRepoDir(workspace, spec.Path, spec.Name)
		if err != nil {
			return nil, fmt.Errorf("repo %q path: %w", name, err)
		}
		pathKey := strings.ToLower(relPath)
		if prev, dup := seenPaths[pathKey]; dup {
			return nil, fmt.Errorf("repo %q path %q collides with repo %q", name, relPath, prev)
		}
		seenPaths[pathKey] = name
		if relPath != "." {
			nonDotPaths = append(nonDotPaths, pathKey)
		}
		out = append(out, trackedRepo{
			Name:            name,
			URL:             strings.TrimSpace(spec.URL),
			HeadRepoURL:     strings.TrimSpace(spec.HeadRepoURL),
			RelPath:         relPath,
			AbsDir:          absDir,
			DefaultBranch:   strings.TrimSpace(spec.DefaultBranch),
			Branch:          strings.TrimSpace(spec.Branch),
			Ref:             strings.TrimSpace(spec.Ref),
			Primary:         spec.Primary,
			Depth:           spec.Depth,
			ProtectBranches: append([]string(nil), spec.ProtectBranches...),
		})
	}

	sort.Strings(nonDotPaths)
	for i := 0; i < len(nonDotPaths); i++ {
		for j := i + 1; j < len(nonDotPaths); j++ {
			if strings.HasPrefix(nonDotPaths[j], nonDotPaths[i]+"/") {
				return nil, fmt.Errorf("nested repo paths %q and %q are not allowed", nonDotPaths[i], nonDotPaths[j])
			}
		}
	}

	// Ensure umbrella "." repo is processed first so fresh clone never collides with child dirs.
	ordered := make([]trackedRepo, 0, len(out))
	for _, r := range out {
		if r.RelPath == "." {
			ordered = append(ordered, r)
		}
	}
	for _, r := range out {
		if r.RelPath != "." {
			ordered = append(ordered, r)
		}
	}
	return ordered, nil
}

func blueprintReposToProtocol(bpRepos []blueprint.RepoSpec) []protocol.RepoSpec {
	if len(bpRepos) == 0 {
		return nil
	}
	out := make([]protocol.RepoSpec, 0, len(bpRepos))
	for _, r := range bpRepos {
		out = append(out, protocol.RepoSpec{
			Name:            r.Name,
			URL:             r.URL,
			DefaultBranch:   r.EffectiveBranch(),
			Ref:             r.Ref,
			Path:            r.EffectivePath(),
			Primary:         r.Primary,
			Depth:           r.Depth,
			ProtectBranches: append([]string(nil), r.ProtectBranches...),
		})
	}
	return out
}

func trackedToProtocolRepos(repos []trackedRepo) []protocol.RepoSpec {
	if len(repos) == 0 {
		return nil
	}
	out := make([]protocol.RepoSpec, 0, len(repos))
	for _, r := range repos {
		out = append(out, protocol.RepoSpec{
			Name:            r.Name,
			URL:             r.URL,
			HeadRepoURL:     r.HeadRepoURL,
			Branch:          r.Branch,
			DefaultBranch:   r.DefaultBranch,
			Ref:             r.Ref,
			Path:            r.RelPath,
			Primary:         r.Primary,
			Depth:           r.Depth,
			ProtectBranches: append([]string(nil), r.ProtectBranches...),
		})
	}
	return out
}

// setupGitRepo clones or fetches a single repository directly into d.cfg.Workspace
// and checks out branchName when specified. Kept as a helper for v1 single-repo flows
// and direct unit tests.
func (d *Daemon) setupGitRepo(ctx context.Context, repoURL, defaultBranch, branchName, gitToken string) error {
	spec := trackedRepo{
		Name:          "workspace",
		URL:           strings.TrimSpace(repoURL),
		RelPath:       ".",
		AbsDir:        filepath.Clean(d.cfg.Workspace),
		DefaultBranch: strings.TrimSpace(defaultBranch),
		Branch:        strings.TrimSpace(branchName),
	}
	return d.setupRepoAtDir(ctx, spec, "", gitToken, true)
}

func (d *Daemon) setupRepos(ctx context.Context, repos []trackedRepo, fallbackBranch, gitToken string, isSnapshotBuild bool) error {
	for _, repo := range repos {
		// normalizeRepoSpecs guarantees any umbrella "." repo is ordered first, so
		// clearing repo.AbsDir before a fresh clone never clobbers sibling repos.
		allowClean := true
		fb := fallbackBranch
		if isSnapshotBuild {
			fb = ""
		}
		if err := d.setupRepoAtDir(ctx, repo, fb, gitToken, allowClean); err != nil {
			return fmt.Errorf("setup repo %q (%s): %w", repo.Name, repo.RelPath, err)
		}
	}
	return nil
}

func (d *Daemon) setupRepoAtDir(ctx context.Context, repo trackedRepo, fallbackBranch, gitToken string, allowClean bool) error {
	if err := os.MkdirAll(repo.AbsDir, 0o755); err != nil {
		return fmt.Errorf("ensure repo dir %q: %w", repo.AbsDir, err)
	}

	baseEnv := os.Environ()
	hasValidRepo := false
	freshlyCloned := false
	gitDir := filepath.Join(repo.AbsDir, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		insideOut, insideErr := runGitInDir(ctx, repo.AbsDir, baseEnv, "rev-parse", "--is-inside-work-tree")
		_, headErr := runGitInDir(ctx, repo.AbsDir, baseEnv, "rev-parse", "--verify", "HEAD")
		originOut, originErr := runGitInDir(ctx, repo.AbsDir, baseEnv, "remote", "get-url", "origin")
		if insideErr == nil && strings.TrimSpace(insideOut) == "true" && headErr == nil {
			if repo.URL == "" || (originErr == nil && sameGitRepoURL(originOut, repo.URL)) {
				hasValidRepo = true
			}
		}
	}

	targetBranch := strings.TrimSpace(repo.Branch)
	if targetBranch == "" {
		targetBranch = strings.TrimSpace(fallbackBranch)
	}
	targetRef := strings.TrimSpace(repo.Ref)
	headRepoURL := strings.TrimSpace(repo.HeadRepoURL)

	if hasValidRepo {
		if repo.URL != "" {
			if out, err := runGitWithAuth(ctx, repo.AbsDir, baseEnv, gitToken, "fetch", "--all", "--no-tags"); err != nil {
				return fmt.Errorf("git fetch failed: %w (%s)", err, strings.TrimSpace(out))
			}
			if err := syncOriginRemoteTags(ctx, repo.AbsDir, baseEnv, gitToken); err != nil {
				return err
			}
		} else if targetRef != "" {
			_ = syncOriginRemoteTags(ctx, repo.AbsDir, baseEnv, gitToken)
		}
	} else if repo.URL != "" {
		if allowClean {
			if err := clearDirContents(repo.AbsDir); err != nil {
				return fmt.Errorf("prepare dir %q for clone: %w", repo.AbsDir, err)
			}
		}
		defaultBranch := strings.TrimSpace(repo.DefaultBranch)
		cloneArgs := []string{"clone"}
		if repo.Depth > 0 {
			cloneArgs = append(cloneArgs, "--depth", fmt.Sprintf("%d", repo.Depth))
		}
		if defaultBranch != "" {
			withBranch := append(append([]string(nil), cloneArgs...), "--branch", defaultBranch, repo.URL, repo.AbsDir)
			out, err := runGitWithAuth(ctx, "", baseEnv, gitToken, withBranch...)
			if err != nil {
				if allowClean {
					_ = clearDirContents(repo.AbsDir)
				}
				fallbackArgs := append(append([]string(nil), cloneArgs...), repo.URL, repo.AbsDir)
				out2, err2 := runGitWithAuth(ctx, "", baseEnv, gitToken, fallbackArgs...)
				if err2 != nil {
					msg1 := strings.TrimSpace(out)
					msg2 := strings.TrimSpace(out2)
					if msg1 == "" || msg1 == msg2 {
						return fmt.Errorf("git clone failed: %w (%s)", err2, msg2)
					}
					return fmt.Errorf("git clone failed: %w (%s / %s)", err2, msg1, msg2)
				}
			}
		} else {
			args := append(cloneArgs, repo.URL, repo.AbsDir)
			out, err := runGitWithAuth(ctx, "", baseEnv, gitToken, args...)
			if err != nil {
				return fmt.Errorf("git clone failed: %w (%s)", err, strings.TrimSpace(out))
			}
		}
		freshlyCloned = true
		if err := syncOriginRemoteTags(ctx, repo.AbsDir, baseEnv, gitToken); err != nil {
			return err
		}
	}

	// Checkout requested ref or working branch if a git repo exists in repo.AbsDir.
	if _, err := os.Stat(filepath.Join(repo.AbsDir, ".git")); err != nil {
		return nil
	}

	isPRHeadSync := strings.HasPrefix(targetRef, "refs/pull/") || headRepoURL != ""
	if isPRHeadSync {
		if targetRef != "" || targetBranch != "" {
			if err := checkoutPRHeadRef(ctx, repo.AbsDir, baseEnv, gitToken, targetRef, targetBranch, headRepoURL, freshlyCloned); err != nil {
				return err
			}
		}
		return nil
	}
	if targetRef != "" {
		return checkoutExactGitRef(ctx, repo.AbsDir, baseEnv, gitToken, targetRef, targetBranch, freshlyCloned)
	}

	if targetBranch != "" {
		if err := checkoutGitBranch(ctx, repo.AbsDir, baseEnv, targetBranch); err != nil {
			return err
		}
	}
	return nil
}

func validateGitRemoteURL(val string) error {
	if val == "" {
		return nil
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("invalid git remote URL %q: must not start with '-'", val)
	}
	if strings.ContainsAny(val, "\x00\r\n") {
		return fmt.Errorf("invalid git remote URL %q: contains control characters", val)
	}
	lower := strings.ToLower(val)
	if strings.HasPrefix(lower, "ext::") {
		return fmt.Errorf("invalid git remote URL %q: ext transport is not allowed", val)
	}
	// Reject arbitrary git remote-helper transports (<transport>::<addr>) while
	// allowing IPv6 literals inside URLs (http://[::1]/...) or SCP (git@[::1]:...).
	if idx := strings.Index(val, "::"); idx >= 0 {
		prefix := val[:idx]
		if !strings.ContainsAny(prefix, "/\\[") {
			return fmt.Errorf("invalid git remote URL %q: remote helper transport is not allowed", val)
		}
	}
	return nil
}

func validateGitCheckoutArg(kind, val string) error {
	if val == "" {
		return nil
	}
	if kind == "remote URL" {
		return validateGitRemoteURL(val)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("invalid git %s %q: must not start with '-'", kind, val)
	}
	if strings.ContainsAny(val, "\x00\r\n") {
		return fmt.Errorf("invalid git %s %q: contains control characters", kind, val)
	}
	return nil
}

func configureForkPushRemote(ctx context.Context, repoDir string, baseEnv []string, baseURL, headRepoURL, targetBranch string) error {
	headRepoURL = strings.TrimSpace(headRepoURL)
	targetBranch = strings.TrimSpace(targetBranch)
	if headRepoURL == "" {
		return nil
	}
	if err := validateGitRemoteURL(headRepoURL); err != nil {
		return err
	}
	effectiveBase := strings.TrimSpace(baseURL)
	if effectiveBase == "" {
		if originOut, err := runGitInDir(ctx, repoDir, baseEnv, "remote", "get-url", "origin"); err == nil {
			effectiveBase = strings.TrimSpace(originOut)
		}
	}
	if !isDistinctForkRepoURL(effectiveBase, headRepoURL) {
		return nil
	}

	if _, err := runGitInDir(ctx, repoDir, baseEnv, "remote", "get-url", "fork"); err == nil {
		if out, sErr := runGitInDir(ctx, repoDir, baseEnv, "remote", "set-url", "fork", headRepoURL); sErr != nil {
			return fmt.Errorf("git remote set-url fork %q failed: %w (%s)", headRepoURL, sErr, strings.TrimSpace(out))
		}
	} else {
		if out, aErr := runGitInDir(ctx, repoDir, baseEnv, "remote", "add", "fork", headRepoURL); aErr != nil {
			return fmt.Errorf("git remote add fork %q failed: %w (%s)", headRepoURL, aErr, strings.TrimSpace(out))
		}
	}

	if targetBranch == "" {
		return nil
	}
	if err := validateGitCheckoutArg("branch", targetBranch); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		{"branch." + targetBranch + ".remote", "fork"},
		{"branch." + targetBranch + ".pushRemote", "fork"},
		{"branch." + targetBranch + ".merge", "refs/heads/" + targetBranch},
	} {
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "config", kv[0], kv[1]); err != nil {
			return fmt.Errorf("git config %s %q failed: %w (%s)", kv[0], kv[1], err, strings.TrimSpace(out))
		}
	}
	return nil
}

func isGitAncestor(ctx context.Context, repoDir string, baseEnv []string, ancestorSHA, descendantSHA string) bool {
	if ancestorSHA == "" || descendantSHA == "" {
		return false
	}
	_, err := runGitInDir(ctx, repoDir, baseEnv, "merge-base", "--is-ancestor", ancestorSHA, descendantSHA)
	return err == nil
}

func hasOriginRemote(ctx context.Context, repoDir string, baseEnv []string) bool {
	out, err := runGitInDir(ctx, repoDir, baseEnv, "remote", "get-url", "origin")
	return err == nil && strings.TrimSpace(out) != ""
}

func recordLocalTagAndPrefixes(tags, prefixes map[string]struct{}, tagName string) {
	tags[tagName] = struct{}{}
	for i := 0; i < len(tagName); i++ {
		if tagName[i] == '/' && i > 0 {
			prefixes[tagName[:i]] = struct{}{}
		}
	}
}

func hasConflictingLocalTag(tags, prefixes map[string]struct{}, tagName string) bool {
	if _, exists := tags[tagName]; exists {
		return true
	}
	if _, isPrefixOfExisting := prefixes[tagName]; isPrefixOfExisting {
		return true
	}
	for i := 0; i < len(tagName); i++ {
		if tagName[i] == '/' && i > 0 {
			if _, prefixIsExistingTag := tags[tagName[:i]]; prefixIsExistingTag {
				return true
			}
		}
	}
	return false
}

// syncOriginRemoteTags mirrors remote-confirmed tags from origin into the
// dedicated remote-tracking namespace refs/remotes/origin-tags/* and populates
// any missing local refs/tags/* entries without overwriting existing local tags.
// Safety checks continue reading only refs/remotes/origin-tags/* so unpushed or
// modified local tags cannot masquerade as upstream commits, while tools such
// as `git describe --tags` see newly fetched upstream releases on existing
// snapshot checkouts.
func syncOriginRemoteTags(ctx context.Context, repoDir string, baseEnv []string, gitToken string) error {
	if !hasOriginRemote(ctx, repoDir, baseEnv) {
		return nil
	}
	if out, err := runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--prune", "--no-tags", "origin", "+refs/tags/*:refs/remotes/origin-tags/*"); err != nil {
		return fmt.Errorf("git fetch origin remote tags failed: %w (%s)", err, strings.TrimSpace(out))
	}

	forEachOut, err := runGitInDir(ctx, repoDir, baseEnv, "for-each-ref", "--format=%(refname:strip=3)\t%(objectname)", "refs/remotes/origin-tags")
	if err != nil {
		return fmt.Errorf("git for-each-ref origin remote tags failed: %w (%s)", err, strings.TrimSpace(forEachOut))
	}
	if strings.TrimSpace(forEachOut) == "" {
		return nil
	}

	existingOut, err := runGitInDir(ctx, repoDir, baseEnv, "for-each-ref", "--format=%(refname:strip=2)", "refs/tags")
	if err != nil {
		return fmt.Errorf("git for-each-ref local tags failed: %w (%s)", err, strings.TrimSpace(existingOut))
	}
	existingLocalTags := make(map[string]struct{})
	existingLocalTagPrefixes := make(map[string]struct{})
	for _, line := range strings.Split(existingOut, "\n") {
		if localTag := strings.TrimSpace(line); localTag != "" {
			recordLocalTagAndPrefixes(existingLocalTags, existingLocalTagPrefixes, localTag)
		}
	}

	for _, line := range strings.Split(forEachOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		tagName, objSHA, ok := strings.Cut(line, "\t")
		if !ok || tagName == "" || objSHA == "" {
			continue
		}
		if hasConflictingLocalTag(existingLocalTags, existingLocalTagPrefixes, tagName) {
			continue
		}
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "update-ref", "--no-deref", "refs/tags/"+tagName, objSHA, ""); err != nil {
			return fmt.Errorf("git update-ref local tag %q failed: %w (%s)", tagName, err, strings.TrimSpace(out))
		}
		recordLocalTagAndPrefixes(existingLocalTags, existingLocalTagPrefixes, tagName)
	}
	return nil
}

func isHexCommitRef(s string) bool {
	if len(s) < 4 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// resolveImmutableLocalCommitOrTag resolves a remote-confirmed origin tag (or
// local tag when no origin remote exists) or hex commit SHA without matching
// mutable local/remote-tracking branch names or unpushed local tags.
func resolveImmutableLocalCommitOrTag(ctx context.Context, repoDir string, baseEnv []string, ref string) string {
	hasOrigin := hasOriginRemote(ctx, repoDir, baseEnv)
	if strings.HasPrefix(ref, "refs/tags/") {
		tagName := strings.TrimPrefix(ref, "refs/tags/")
		if tagName == "" {
			return ""
		}
		candidate := "refs/tags/" + tagName + "^{commit}"
		if hasOrigin {
			candidate = "refs/remotes/origin-tags/" + tagName + "^{commit}"
		}
		if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", candidate); err == nil {
			return strings.TrimSpace(shaOut)
		}
		return ""
	}
	if strings.HasPrefix(ref, "refs/") {
		return ""
	}
	tagCandidate := "refs/tags/" + ref + "^{commit}"
	if hasOrigin {
		tagCandidate = "refs/remotes/origin-tags/" + ref + "^{commit}"
	}
	if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", tagCandidate); err == nil && strings.TrimSpace(shaOut) != "" {
		return strings.TrimSpace(shaOut)
	}
	if !isHexCommitRef(ref) {
		return ""
	}
	for _, shadowedRef := range []string{
		"refs/heads/" + ref,
		"refs/tags/" + ref,
		"refs/remotes/origin/" + ref,
		"refs/remotes/fork/" + ref,
	} {
		if _, err := runGitInDir(ctx, repoDir, baseEnv, "show-ref", "--verify", "--quiet", shadowedRef); err == nil {
			return ""
		}
	}
	if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
		return strings.TrimSpace(shaOut)
	}
	return ""
}

// resolveLocalExactRefSHA resolves a remote-confirmed tag, remote-tracking ref,
// or commit SHA locally without mistakenly resolving an unadorned branch name
// to a mutable local refs/heads/<ref> working branch or an unpushed local tag.
func resolveLocalExactRefSHA(ctx context.Context, repoDir string, baseEnv []string, ref string) string {
	hasOrigin := hasOriginRemote(ctx, repoDir, baseEnv)
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		short := strings.TrimPrefix(ref, "refs/heads/")
		if short == "" {
			return ""
		}
		if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+short+"^{commit}"); err == nil {
			return strings.TrimSpace(shaOut)
		}
		return ""
	case strings.HasPrefix(ref, "refs/tags/"):
		tagName := strings.TrimPrefix(ref, "refs/tags/")
		if tagName == "" {
			return ""
		}
		candidate := "refs/tags/" + tagName + "^{commit}"
		if hasOrigin {
			candidate = "refs/remotes/origin-tags/" + tagName + "^{commit}"
		}
		if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", candidate); err == nil {
			return strings.TrimSpace(shaOut)
		}
		return ""
	case strings.HasPrefix(ref, "refs/remotes/"):
		if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return strings.TrimSpace(shaOut)
		}
		return ""
	case strings.HasPrefix(ref, "refs/"):
		if !hasOrigin {
			if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
				return strings.TrimSpace(shaOut)
			}
		}
		return ""
	default:
		var candidates []string
		if hasOrigin {
			candidates = []string{
				"refs/remotes/origin-tags/" + ref + "^{commit}",
				"refs/remotes/origin/" + ref + "^{commit}",
			}
		} else {
			candidates = []string{
				"refs/tags/" + ref + "^{commit}",
			}
		}
		for _, candidate := range candidates {
			if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", candidate); err == nil && strings.TrimSpace(shaOut) != "" {
				return strings.TrimSpace(shaOut)
			}
		}
		// Only resolve raw hex commit OIDs if no local branch or local tag shadows the ref.
		if isHexCommitRef(ref) {
			if _, localBranchErr := runGitInDir(ctx, repoDir, baseEnv, "show-ref", "--verify", "--quiet", "refs/heads/"+ref); localBranchErr != nil {
				if _, localTagErr := runGitInDir(ctx, repoDir, baseEnv, "show-ref", "--verify", "--quiet", "refs/tags/"+ref); localTagErr != nil {
					if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
						return strings.TrimSpace(shaOut)
					}
				}
			}
		}
		return ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// isUntouchedUpstreamOrRecordedSHA reports whether sha is empty, matches a
// previously recorded pin/sync SHA, or contains zero commits outside origin's
// remote-tracking branches and remote-confirmed origin tags (i.e. an untouched
// snapshot checkout with no unpushed local commits, ignoring unpushed local tags).
func isUntouchedUpstreamOrRecordedSHA(ctx context.Context, repoDir string, baseEnv []string, sha, recordedPinSHA string) bool {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return true
	}
	if recordedPinSHA != "" && strings.EqualFold(sha, strings.TrimSpace(recordedPinSHA)) {
		return true
	}
	out, err := runGitInDir(ctx, repoDir, baseEnv, "rev-list", "-n", "1", sha, "--not", "--remotes=origin", "--glob=refs/remotes/origin-tags/*")
	return err == nil && strings.TrimSpace(out) == ""
}

func checkoutExactGitRef(ctx context.Context, repoDir string, baseEnv []string, gitToken, ref, branch string, freshlyCloned bool) error {
	ref = strings.TrimSpace(ref)
	branch = strings.TrimSpace(branch)
	if ref == "" {
		return errors.New("checkoutExactGitRef requires a non-empty ref")
	}
	if err := validateGitCheckoutArg("ref", ref); err != nil {
		return err
	}
	if err := validateGitCheckoutArg("branch", branch); err != nil {
		return err
	}

	targetSHA := resolveLocalExactRefSHA(ctx, repoDir, baseEnv, ref)
	if targetSHA == "" {
		originOut, originErr := runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--no-tags", "origin", ref)
		if originErr != nil {
			return fmt.Errorf("git fetch origin %q failed: %w (%s)", ref, originErr, strings.TrimSpace(originOut))
		}
		if shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}"); err == nil && strings.TrimSpace(shaOut) != "" {
			targetSHA = strings.TrimSpace(shaOut)
		} else {
			targetSHA = resolveLocalExactRefSHA(ctx, repoDir, baseEnv, ref)
		}
		if targetSHA == "" {
			return fmt.Errorf("resolve git target commit for ref %q failed", ref)
		}
	}

	dirtyOut, _ := runGitInDir(ctx, repoDir, baseEnv, "status", "--porcelain", "--untracked-files=no")
	isDirty := strings.TrimSpace(dirtyOut) != ""

	curBranch := ""
	if cbOut, cbErr := runGitInDir(ctx, repoDir, baseEnv, "symbolic-ref", "--quiet", "--short", "HEAD"); cbErr == nil {
		curBranch = strings.TrimSpace(cbOut)
	}
	curHeadSHA := ""
	if hOut, hErr := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); hErr == nil {
		curHeadSHA = strings.TrimSpace(hOut)
	}
	lastPinnedSHA := ""
	if lpOut, lpErr := runGitInDir(ctx, repoDir, baseEnv, "config", "--get", "litchi.lastPinnedSHA"); lpErr == nil {
		lastPinnedSHA = strings.TrimSpace(lpOut)
	}
	lastSyncedPRHead := ""
	if lsOut, lsErr := runGitInDir(ctx, repoDir, baseEnv, "config", "--get", "litchi.lastSyncedPRHead"); lsErr == nil {
		lastSyncedPRHead = strings.TrimSpace(lsOut)
	}
	// Recognize both litchi.lastPinnedSHA and the earlier litchi.lastSyncedPRHead marker saved by older snapshots.
	recordedPinSHA := firstNonEmpty(lastPinnedSHA, lastSyncedPRHead)

	localBranchSHA := ""
	if branch != "" {
		if lbOut, lbErr := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); lbErr == nil {
			localBranchSHA = strings.TrimSpace(lbOut)
		}
	}

	checkoutExact := func() error {
		if branch != "" {
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-B", branch, targetSHA); err != nil {
				return fmt.Errorf("git checkout -B %q %q failed: %w (%s)", branch, targetSHA, err, strings.TrimSpace(out))
			}
		} else {
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "--detach", targetSHA); err != nil {
				return fmt.Errorf("git checkout --detach %q failed: %w (%s)", targetSHA, err, strings.TrimSpace(out))
			}
		}
		_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastPinnedSHA", targetSHA)
		return nil
	}

	headIsUntouched := isUntouchedUpstreamOrRecordedSHA(ctx, repoDir, baseEnv, curHeadSHA, recordedPinSHA)
	branchIsUntouched := branch == "" ||
		localBranchSHA == "" ||
		strings.EqualFold(localBranchSHA, targetSHA) ||
		isUntouchedUpstreamOrRecordedSHA(ctx, repoDir, baseEnv, localBranchSHA, recordedPinSHA)

	if freshlyCloned || (recordedPinSHA == "" && !isDirty && headIsUntouched && branchIsUntouched) {
		if isDirty {
			return fmt.Errorf("working tree has uncommitted changes; refusing to overwrite while checking out pinned ref %q", ref)
		}
		return checkoutExact()
	}

	if strings.EqualFold(curHeadSHA, targetSHA) {
		if branch != "" && curBranch != branch {
			if isDirty {
				return fmt.Errorf("working tree has uncommitted changes; refusing to switch to %q", branch)
			}
			if branchIsUntouched {
				return checkoutExact()
			}
			if strings.EqualFold(recordedPinSHA, targetSHA) {
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
					return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
				if !strings.EqualFold(lastPinnedSHA, targetSHA) {
					_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastPinnedSHA", targetSHA)
				}
				return nil
			}
			return fmt.Errorf("local branch %q has local commits; refusing to overwrite while pinning ref %q (%s)", branch, ref, targetSHA)
		} else if branch == "" && curBranch != "" {
			if isDirty {
				return errors.New("working tree has uncommitted changes; refusing to detach HEAD")
			}
			return checkoutExact()
		}
		if !strings.EqualFold(lastPinnedSHA, targetSHA) {
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastPinnedSHA", targetSHA)
		}
		return nil
	}

	if recordedPinSHA != "" && strings.EqualFold(recordedPinSHA, targetSHA) {
		// Exact pin was already checked out when the workspace was initialized; preserve any local commits or edits on top of it.
		if branch != "" && curBranch != branch {
			if isDirty {
				return fmt.Errorf("working tree has uncommitted changes; refusing to switch to %q", branch)
			}
			if localBranchSHA != "" {
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
					return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
			} else {
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-b", branch); err != nil {
					return fmt.Errorf("git checkout -b %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
			}
		}
		if !strings.EqualFold(lastPinnedSHA, targetSHA) {
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastPinnedSHA", targetSHA)
		}
		return nil
	}

	hasLocalWork := isDirty || !headIsUntouched || !branchIsUntouched
	if hasLocalWork {
		return fmt.Errorf("local workspace has uncommitted changes or local commits; refusing to overwrite while changing pinned ref to %q (%s)", ref, targetSHA)
	}
	return checkoutExact()
}

func checkoutPRHeadRef(ctx context.Context, repoDir string, baseEnv []string, gitToken, ref, branch, headRepoURL string, freshlyCloned bool) error {
	ref = strings.TrimSpace(ref)
	branch = strings.TrimSpace(branch)
	headRepoURL = strings.TrimSpace(headRepoURL)

	if err := validateGitCheckoutArg("ref", ref); err != nil {
		return err
	}
	if err := validateGitCheckoutArg("branch", branch); err != nil {
		return err
	}
	if err := validateGitCheckoutArg("remote URL", headRepoURL); err != nil {
		return err
	}

	commitTarget := ""

	if ref != "" {
		var localSHA string
		if !strings.HasPrefix(ref, "refs/pull/") {
			localSHA = resolveImmutableLocalCommitOrTag(ctx, repoDir, baseEnv, ref)
		}
		if localSHA != "" {
			commitTarget = localSHA
		} else {
			originOut, originErr := runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--no-tags", "origin", ref)
			if originErr == nil {
				commitTarget = "FETCH_HEAD"
			} else if headRepoURL != "" {
				var headErr error
				var headOut string
				fetchedHead := false

				if branch != "" {
					headOut, headErr = runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--no-tags", headRepoURL, branch)
					if headErr == nil {
						fetchedHead = true
						if !strings.HasPrefix(ref, "refs/pull/") {
							commitTarget = resolveImmutableLocalCommitOrTag(ctx, repoDir, baseEnv, ref)
						} else {
							commitTarget = "FETCH_HEAD"
						}
					}
				}
				if commitTarget == "" && !strings.HasPrefix(ref, "refs/pull/") && ref != branch {
					out2, err2 := runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--no-tags", headRepoURL, ref)
					if err2 == nil {
						commitTarget = "FETCH_HEAD"
					} else if !fetchedHead {
						headOut, headErr = out2, err2
					}
				}
				if commitTarget == "" && fetchedHead {
					if resolved := resolveImmutableLocalCommitOrTag(ctx, repoDir, baseEnv, ref); resolved != "" {
						commitTarget = resolved
					} else {
						return fmt.Errorf(
							"git ref %q is unreachable after fetching origin (%v: %s) and head repo %q branch %q",
							ref, originErr, strings.TrimSpace(originOut), headRepoURL, branch,
						)
					}
				}
				if commitTarget == "" {
					return fmt.Errorf(
						"git fetch %q failed from origin (%v: %s) and head repo %q (%v: %s)",
						ref, originErr, strings.TrimSpace(originOut), headRepoURL, headErr, strings.TrimSpace(headOut),
					)
				}
			} else {
				return fmt.Errorf("git fetch origin %q failed: %w (%s)", ref, originErr, strings.TrimSpace(originOut))
			}
		}
	} else if headRepoURL != "" && branch != "" {
		headOut, headErr := runGitWithAuth(ctx, repoDir, baseEnv, gitToken, "fetch", "--no-tags", headRepoURL, branch)
		if headErr != nil {
			return fmt.Errorf("git fetch %q from head repo %q failed: %w (%s)", branch, headRepoURL, headErr, strings.TrimSpace(headOut))
		}
		commitTarget = "FETCH_HEAD"
	} else {
		return errors.New("checkoutPRHeadRef requires a non-empty ref or headRepoURL with branch")
	}

	targetSHAOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", commitTarget+"^{commit}")
	if err != nil || strings.TrimSpace(targetSHAOut) == "" {
		return fmt.Errorf("resolve git target commit %q failed: %w (%s)", commitTarget, err, strings.TrimSpace(targetSHAOut))
	}
	targetSHA := strings.TrimSpace(targetSHAOut)

	dirtyOut, _ := runGitInDir(ctx, repoDir, baseEnv, "status", "--porcelain", "--untracked-files=no")
	isDirty := strings.TrimSpace(dirtyOut) != ""

	curBranch := ""
	if cbOut, cbErr := runGitInDir(ctx, repoDir, baseEnv, "symbolic-ref", "--quiet", "--short", "HEAD"); cbErr == nil {
		curBranch = strings.TrimSpace(cbOut)
	}
	curHeadSHA := ""
	if hOut, hErr := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); hErr == nil {
		curHeadSHA = strings.TrimSpace(hOut)
	}
	lastSynced := ""
	if lsOut, lsErr := runGitInDir(ctx, repoDir, baseEnv, "config", "--get", "litchi.lastSyncedPRHead"); lsErr == nil {
		lastSynced = strings.TrimSpace(lsOut)
	}
	lastPinned := ""
	if lpOut, lpErr := runGitInDir(ctx, repoDir, baseEnv, "config", "--get", "litchi.lastPinnedSHA"); lpErr == nil {
		lastPinned = strings.TrimSpace(lpOut)
	}
	headIsUntouched := isUntouchedUpstreamOrRecordedSHA(ctx, repoDir, baseEnv, curHeadSHA, lastPinned)

	if branch != "" {
		branchSHA := ""
		if bOut, bErr := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); bErr == nil {
			branchSHA = strings.TrimSpace(bOut)
		}
		branchIsUntouched := isUntouchedUpstreamOrRecordedSHA(ctx, repoDir, baseEnv, branchSHA, lastPinned)

		switch {
		case branchSHA == "":
			if isDirty || (curBranch == "" && !headIsUntouched) {
				return fmt.Errorf("working tree has uncommitted changes or detached local commits; refusing to overwrite while checking out %q", branch)
			}
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-b", branch, targetSHA); err != nil {
				return fmt.Errorf("git checkout -b %q %q failed: %w (%s)", branch, targetSHA, err, strings.TrimSpace(out))
			}
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

		case branchSHA == targetSHA:
			if curBranch != branch {
				if isDirty {
					return fmt.Errorf("working tree has uncommitted changes; refusing to switch to %q", branch)
				}
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
					return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
			}
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

		case freshlyCloned || (lastSynced == "" && (curBranch != "" || headIsUntouched) && branchIsUntouched):
			if isDirty {
				return fmt.Errorf("working tree has uncommitted changes; refusing to overwrite %q", branch)
			}
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-B", branch, targetSHA); err != nil {
				return fmt.Errorf("git checkout -B %q %q failed: %w (%s)", branch, targetSHA, err, strings.TrimSpace(out))
			}
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

		case isGitAncestor(ctx, repoDir, baseEnv, targetSHA, branchSHA):
			// Local branch has unpushed commits on top of the fetched PR head: preserve local commits!
			if curBranch != branch {
				if isDirty {
					return fmt.Errorf("working tree has uncommitted changes; refusing to switch to %q", branch)
				}
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
					return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
			}
			if lastSynced == "" {
				_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)
			}

		case isGitAncestor(ctx, repoDir, baseEnv, branchSHA, targetSHA):
			if isDirty {
				return fmt.Errorf("working tree has uncommitted changes; cannot fast-forward %q to PR head", branch)
			}
			if curBranch != branch {
				if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
					return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
				}
			}
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "merge", "--ff-only", targetSHA); err != nil {
				return fmt.Errorf("git merge --ff-only %q into %q failed: %w (%s)", targetSHA, branch, err, strings.TrimSpace(out))
			}
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

		default:
			return fmt.Errorf("local branch %q has commits missing from fetched PR head (%s); refusing to discard local commits", branch, targetSHA)
		}

		if err := configureForkPushRemote(ctx, repoDir, baseEnv, "", headRepoURL, branch); err != nil {
			return err
		}
		return nil
	}

	switch {
	case curHeadSHA == targetSHA:
		if curBranch != "" {
			if isDirty {
				return errors.New("working tree has uncommitted changes; refusing to detach HEAD")
			}
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "--detach", targetSHA); err != nil {
				return fmt.Errorf("git checkout --detach %q failed: %w (%s)", targetSHA, err, strings.TrimSpace(out))
			}
		}
		_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

	case freshlyCloned || (lastSynced == "" && headIsUntouched):
		if isDirty {
			return errors.New("working tree has uncommitted changes; refusing to detach HEAD")
		}
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "--detach", targetSHA); err != nil {
			return fmt.Errorf("git checkout --detach %q failed: %w (%s)", targetSHA, err, strings.TrimSpace(out))
		}
		_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

	case curHeadSHA != "" && isGitAncestor(ctx, repoDir, baseEnv, targetSHA, curHeadSHA):
		if lastSynced == "" {
			_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)
		}

	case curHeadSHA == "" || isGitAncestor(ctx, repoDir, baseEnv, curHeadSHA, targetSHA):
		if isDirty {
			return errors.New("working tree has uncommitted changes; cannot fast-forward detached HEAD")
		}
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "--detach", targetSHA); err != nil {
			return fmt.Errorf("git checkout --detach %q failed: %w (%s)", targetSHA, err, strings.TrimSpace(out))
		}
		_, _ = runGitInDir(ctx, repoDir, baseEnv, "config", "litchi.lastSyncedPRHead", targetSHA)

	default:
		return fmt.Errorf("local HEAD (%s) has commits missing from fetched target (%s); refusing to discard local commits", curHeadSHA, targetSHA)
	}
	return nil
}

func checkoutGitBranch(ctx context.Context, repoDir string, baseEnv []string, branch string) error {
	// 1. If local branch already exists, switch to it without resetting local commits.
	if _, err := runGitInDir(ctx, repoDir, baseEnv, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", branch); err != nil {
			return fmt.Errorf("git checkout %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
		}
		return nil
	}
	// 2. If remote branch origin/<branch> exists, create tracking branch from it.
	if _, err := runGitInDir(ctx, repoDir, baseEnv, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch); err == nil {
		if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-B", branch, "origin/"+branch); err != nil {
			return fmt.Errorf("git checkout -B %q origin/%s failed: %w (%s)", branch, branch, err, strings.TrimSpace(out))
		}
		return nil
	}
	// 3. Otherwise create a fresh working branch from current HEAD.
	if out, err := runGitInDir(ctx, repoDir, baseEnv, "checkout", "-B", branch); err != nil {
		return fmt.Errorf("git checkout -B %q failed: %w (%s)", branch, err, strings.TrimSpace(out))
	}
	return nil
}

// ensureUmbrellaGitRoot initializes a clean local non-bare git repository at
// /workspace when workspace.entry == "workspace" and no repo occupies ".",
// so remote editors and SSH tools recognize /workspace as a valid git project root.
func (d *Daemon) ensureUmbrellaGitRoot(ctx context.Context, repos []trackedRepo) error {
	for _, r := range repos {
		if r.RelPath == "." {
			return nil
		}
	}
	ws := filepath.Clean(d.cfg.Workspace)
	if _, err := os.Stat(filepath.Join(ws, ".git")); err == nil {
		return nil
	}

	env := ensureGitIdentityEnv(ctx, ws, os.Environ())
	if out, err := runGitInDir(ctx, ws, env, "init", "-b", "main"); err != nil {
		// Fallback for older git versions without init -b.
		if out2, err2 := runGitInDir(ctx, ws, env, "init"); err2 != nil {
			return fmt.Errorf("init umbrella git root: %w (%s / %s)", err2, strings.TrimSpace(out), strings.TrimSpace(out2))
		}
	}

	var ignore strings.Builder
	ignore.WriteString("# Managed by open-litchi umbrella workspace root\n")
	ignore.WriteString(".env\n.env.*\n")
	for _, r := range repos {
		if r.RelPath != "" && r.RelPath != "." {
			ignore.WriteString(strings.TrimSuffix(r.RelPath, "/") + "/\n")
		}
	}
	gitignorePath := filepath.Join(ws, ".gitignore")
	if _, err := os.Stat(gitignorePath); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(gitignorePath, []byte(ignore.String()), 0o644); err != nil {
			return fmt.Errorf("write umbrella .gitignore: %w", err)
		}
	}

	_, _ = runGitInDir(ctx, ws, env, "add", ".gitignore")
	if _, err := os.Stat(filepath.Join(ws, "litchi.yaml")); err == nil {
		_, _ = runGitInDir(ctx, ws, env, "add", "litchi.yaml")
	}
	if _, err := runGitInDir(ctx, ws, env, "rev-parse", "--verify", "HEAD"); err != nil {
		if out, err := runGitInDir(ctx, ws, env, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "chore: initialize litchi workspace root"); err != nil {
			return fmt.Errorf("commit umbrella git root: %w (%s)", err, strings.TrimSpace(out))
		}
	}
	return nil
}

// installAllPrePushHooks installs git pre-push guardrails on every tracked repo
// (and any discovered git repositories inside the workspace).
func (d *Daemon) installAllPrePushHooks(repos []trackedRepo, baseProtected []string) error {
	seen := make(map[string]struct{})
	for _, r := range repos {
		cleanDir := filepath.Clean(r.AbsDir)
		seen[cleanDir] = struct{}{}
		extra := append([]string(nil), baseProtected...)
		if r.DefaultBranch != "" {
			extra = append(extra, r.DefaultBranch)
		}
		extra = append(extra, r.ProtectBranches...)
		if err := InstallPrePushHook(cleanDir, extra); err != nil {
			return fmt.Errorf("install pre-push hook for repo %q: %w", r.Name, err)
		}
	}
	wsClean := filepath.Clean(d.cfg.Workspace)
	if _, done := seen[wsClean]; !done {
		if err := InstallPrePushHook(wsClean, baseProtected); err != nil {
			return fmt.Errorf("install pre-push hook for workspace: %w", err)
		}
	}
	return nil
}

// resolveTrackedRepos returns the active tracked repositories, falling back to
// blueprint repos or filesystem discovery when the daemon restarted after reboot.
func (d *Daemon) resolveTrackedRepos() []trackedRepo {
	d.mu.Lock()
	if len(d.trackedRepos) > 0 {
		cp := append([]trackedRepo(nil), d.trackedRepos...)
		d.mu.Unlock()
		return cp
	}
	var bp *blueprint.Blueprint
	if d.blueprint != nil {
		cp := *d.blueprint
		bp = &cp
	}
	d.mu.Unlock()

	ws := filepath.Clean(d.cfg.Workspace)
	if bp != nil && bp.IsMultiRepo() {
		if norm, err := normalizeRepoSpecs(ws, blueprintReposToProtocol(bp.OrderedRepos())); err == nil && len(norm) > 0 {
			return norm
		}
	}

	// Discover child git repos if any exist (multi-repo without in-memory state),
	// otherwise fall back to single repo at workspace root.
	var children []trackedRepo
	if entries, err := os.ReadDir(ws); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			subDir := filepath.Join(ws, ent.Name())
			if _, sErr := os.Stat(filepath.Join(subDir, ".git")); sErr == nil {
				originURL, forkURL := discoverGitRepoRemotes(subDir)
				children = append(children, trackedRepo{
					Name:        ent.Name(),
					URL:         originURL,
					HeadRepoURL: forkURL,
					RelPath:     ent.Name(),
					AbsDir:      subDir,
				})
			}
		}
	}
	if len(children) > 0 {
		sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
		children[0].Primary = true
		return children
	}

	if _, err := os.Stat(filepath.Join(ws, ".git")); err == nil {
		originURL, forkURL := discoverGitRepoRemotes(ws)
		return []trackedRepo{{
			Name:        "workspace",
			URL:         originURL,
			HeadRepoURL: forkURL,
			RelPath:     ".",
			AbsDir:      ws,
			Primary:     true,
		}}
	}
	return nil
}

func discoverGitRepoRemotes(repoDir string) (originURL, headRepoURL string) {
	ctx := context.Background()
	env := os.Environ()
	if out, err := runGitInDir(ctx, repoDir, env, "remote", "get-url", "origin"); err == nil {
		originURL = strings.TrimSpace(out)
	}
	if out, err := runGitInDir(ctx, repoDir, env, "remote", "get-url", "fork"); err == nil {
		cand := strings.TrimSpace(out)
		if isDistinctForkRepoURL(originURL, cand) {
			headRepoURL = cand
		}
	}
	return originURL, headRepoURL
}

func findTargetRepo(repos []trackedRepo, selector string) (trackedRepo, bool) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		for _, r := range repos {
			if r.Primary {
				return r, true
			}
		}
		if len(repos) > 0 {
			return repos[0], true
		}
		return trackedRepo{}, false
	}
	for _, r := range repos {
		if strings.EqualFold(r.Name, sel) || r.RelPath == sel {
			return r, true
		}
	}
	return trackedRepo{}, false
}

func (d *Daemon) collectRepoGitDiff(ctx context.Context, repo trackedRepo, env []string) protocol.RepoGitDiff {
	out := protocol.RepoGitDiff{
		Name:         repo.Name,
		Path:         repo.RelPath,
		ChangedFiles: []string{},
	}
	if _, err := os.Stat(filepath.Join(repo.AbsDir, ".git")); err != nil {
		return out
	}

	if branchOut, err := runGitInDir(ctx, repo.AbsDir, env, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		out.Branch = strings.TrimSpace(branchOut)
	}
	diffOut, err := runGitInDir(ctx, repo.AbsDir, env, "diff", "HEAD")
	if err != nil {
		diffOut, _ = runGitInDir(ctx, repo.AbsDir, env, "diff")
	}
	if len(diffOut) > maxDiffOutputSize {
		diffOut = diffOut[:maxDiffOutputSize] + "\n... [diff truncated]\n"
	}
	out.Diff = diffOut

	fileSet := make(map[string]struct{})
	namesOut, err := runGitInDir(ctx, repo.AbsDir, env, "diff", "--name-only", "HEAD")
	if err != nil {
		namesOut, _ = runGitInDir(ctx, repo.AbsDir, env, "diff", "--name-only")
	}
	for _, line := range strings.Split(namesOut, "\n") {
		if f := strings.TrimSpace(line); f != "" {
			fileSet[f] = struct{}{}
		}
	}
	if untrackedOut, err := runGitInDir(ctx, repo.AbsDir, env, "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(untrackedOut, "\n") {
			if f := strings.TrimSpace(line); f != "" {
				fileSet[f] = struct{}{}
			}
		}
	}

	files := make([]string, 0, len(fileSet))
	for f := range fileSet {
		files = append(files, f)
	}
	sort.Strings(files)
	out.ChangedFiles = files
	return out
}

func (d *Daemon) rpcGitDiff(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.EnvGitDiffParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.git.diff params: %w", err)
		}
	}

	res := protocol.EnvGitDiffResult{
		ChangedFiles: []string{},
	}

	repos := d.resolveTrackedRepos()
	if len(repos) == 0 {
		if strings.TrimSpace(params.Repo) != "" {
			return nil, fmt.Errorf("repo %q not found in workspace", params.Repo)
		}
		return res, nil
	}

	env := d.MergedProcessEnv()
	if strings.TrimSpace(params.Repo) != "" {
		target, ok := findTargetRepo(repos, params.Repo)
		if !ok {
			return nil, fmt.Errorf("repo %q not found in workspace", params.Repo)
		}
		rd := d.collectRepoGitDiff(ctx, target, env)
		res.Repo = rd.Name
		res.Branch = rd.Branch
		res.Diff = rd.Diff
		res.ChangedFiles = rd.ChangedFiles
		res.Repos = []protocol.RepoGitDiff{rd}
		return res, nil
	}

	// Single-repo at "." keeps clean backward-compatible shape.
	if len(repos) == 1 && repos[0].RelPath == "." {
		rd := d.collectRepoGitDiff(ctx, repos[0], env)
		res.Branch = rd.Branch
		res.Diff = rd.Diff
		res.ChangedFiles = rd.ChangedFiles
		res.Repo = rd.Name
		res.Repos = []protocol.RepoGitDiff{rd}
		return res, nil
	}

	// Multi-repo aggregation.
	var diffBuilder strings.Builder
	var allFiles []string
	var repoDiffs []protocol.RepoGitDiff

	primary, _ := findTargetRepo(repos, "")
	for _, r := range repos {
		rd := d.collectRepoGitDiff(ctx, r, env)
		repoDiffs = append(repoDiffs, rd)
		if r.Name == primary.Name && r.RelPath == primary.RelPath {
			res.Branch = rd.Branch
			res.Repo = rd.Name
		}
		if rd.Diff != "" {
			if diffBuilder.Len() > 0 {
				diffBuilder.WriteByte('\n')
			}
			fmt.Fprintf(&diffBuilder, "# repo: %s (%s)\n%s", rd.Name, rd.Path, rd.Diff)
		}
		for _, f := range rd.ChangedFiles {
			if rd.Path != "" && rd.Path != "." {
				allFiles = append(allFiles, rd.Path+"/"+f)
			} else {
				allFiles = append(allFiles, f)
			}
		}
	}
	sort.Strings(allFiles)
	aggDiff := diffBuilder.String()
	if len(aggDiff) > maxDiffOutputSize {
		aggDiff = aggDiff[:maxDiffOutputSize] + "\n... [diff truncated]\n"
	}
	res.Diff = aggDiff
	res.ChangedFiles = allFiles
	res.Repos = repoDiffs
	return res, nil
}

func (d *Daemon) rpcGitPush(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.EnvGitPushParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.git.push params: %w", err)
		}
	}

	repos := d.resolveTrackedRepos()
	targetDir := filepath.Clean(d.cfg.Workspace)
	targetRepoName := ""
	pushRemote := ""
	var repoProtected []string
	var repoBranch string

	if len(repos) > 0 {
		target, ok := findTargetRepo(repos, params.Repo)
		if !ok {
			return nil, fmt.Errorf("repo %q not found in workspace", params.Repo)
		}
		targetDir = target.AbsDir
		targetRepoName = target.Name
		repoBranch = target.Branch
		if target.DefaultBranch != "" {
			repoProtected = append(repoProtected, target.DefaultBranch)
		}
		repoProtected = append(repoProtected, target.ProtectBranches...)

		baseURL := strings.TrimSpace(target.URL)
		if baseURL == "" {
			if originOut, err := runGitInDir(ctx, targetDir, os.Environ(), "remote", "get-url", "origin"); err == nil {
				baseURL = strings.TrimSpace(originOut)
			}
		}
		if isDistinctForkRepoURL(baseURL, target.HeadRepoURL) {
			if err := configureForkPushRemote(ctx, targetDir, os.Environ(), baseURL, target.HeadRepoURL, ""); err != nil {
				return nil, err
			}
			pushRemote = "fork"
		}
	} else if strings.TrimSpace(params.Repo) != "" {
		return nil, fmt.Errorf("repo %q not found in workspace", params.Repo)
	}

	d.mu.Lock()
	token := params.GitToken
	if token == "" {
		token = d.gitToken
	}
	remoteBranch := strings.TrimSpace(params.RemoteBranch)
	if remoteBranch == "" {
		remoteBranch = repoBranch
	}
	if remoteBranch == "" {
		remoteBranch = d.branchName
	}
	extraProtected := append(repoProtected, params.ProtectBranches...)
	protected := d.protectedBranchesLocked(extraProtected)
	d.mu.Unlock()

	out, err := SafeGitPush(ctx, targetDir, GitPushOptions{
		Remote:            pushRemote,
		RemoteBranch:      remoteBranch,
		CommitMessage:     params.CommitMessage,
		GitToken:          token,
		ProtectedBranches: protected,
		BaseEnv:           d.MergedProcessEnv(),
	})
	if err != nil {
		return nil, err
	}
	return protocol.EnvGitPushResult{
		Repo:      targetRepoName,
		Branch:    out.Branch,
		CommitSHA: out.CommitSHA,
		Pushed:    out.Pushed,
	}, nil
}

// verifyCleanSnapshotWorkspace asserts strict Golden Snapshot hygiene across
// all cloned repositories, workspace files, home directory, and runDir:
// - zero persisted git tokens in .git/config or ~/.git-credentials
// - zero secret .env* files in workspace (templates .env.example/.sample/.template allowed)
// - zero symlinks pointing into runDir or /run/litchi
// - zero ~/.ssh/authorized_keys or runtime CLI credentials
// - zero runtime secret files in runDir (env.sh, git.token, authorized_keys, runtime/, envfiles/)
func verifyCleanSnapshotWorkspace(workspace, homeDir, runDir string, repoDirs []string, gitToken string) error {
	checked := make(map[string]struct{})
	for _, dir := range repoDirs {
		cleanDir := filepath.Clean(dir)
		if _, dup := checked[cleanDir]; dup {
			continue
		}
		checked[cleanDir] = struct{}{}
		if err := verifyCleanGitCredentials(cleanDir, homeDir, gitToken); err != nil {
			return err
		}
	}
	wsClean := filepath.Clean(workspace)
	if _, dup := checked[wsClean]; !dup {
		if err := verifyCleanGitCredentials(wsClean, homeDir, gitToken); err != nil {
			return err
		}
	}

	cleanRunDir := filepath.Clean(runDir)
	err := filepath.WalkDir(wsClean, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := entry.Name()
		if entry.IsDir() && name == ".git" {
			return filepath.SkipDir
		}

		// Check symlinks pointing into runDir or /run/litchi.
		if entry.Type()&os.ModeSymlink != 0 {
			target, rErr := os.Readlink(p)
			if rErr == nil {
				cleanTarget := filepath.Clean(target)
				if cleanTarget == "/run/litchi" || strings.HasPrefix(cleanTarget, "/run/litchi/") ||
					(cleanRunDir != "" && cleanRunDir != "." &&
						(cleanTarget == cleanRunDir || strings.HasPrefix(cleanTarget, cleanRunDir+string(os.PathSeparator)))) {
					return fmt.Errorf("security check failed: workspace symlink %q points into runtime dir %q", p, target)
				}
			}
		}

		if !entry.IsDir() && isForbiddenSnapshotDotenv(name) {
			return fmt.Errorf("security check failed: secret env file %q exists in workspace before snapshotting", p)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if homeDir != "" {
		forbiddenHome := []struct {
			rel  string
			desc string
		}{
			{filepath.Join(".ssh", "authorized_keys"), "~/.ssh/authorized_keys"},
			{filepath.Join(".claude", ".credentials.json"), "~/.claude/.credentials.json"},
			{".claude.json", "~/.claude.json"},
			{filepath.Join(".codex", "auth.json"), "~/.codex/auth.json"},
			{filepath.Join(".config", "opencode", "auth.json"), "~/.config/opencode/auth.json"},
			{filepath.Join(".config", "gh", "hosts.yml"), "~/.config/gh/hosts.yml"},
		}
		for _, item := range forbiddenHome {
			if _, sErr := os.Lstat(filepath.Join(homeDir, item.rel)); sErr == nil {
				return fmt.Errorf("security check failed: %s exists before snapshotting", item.desc)
			} else if !errors.Is(sErr, os.ErrNotExist) {
				return fmt.Errorf("verify snapshot home path %s: %w", item.desc, sErr)
			}
		}
	}

	if cleanRunDir != "" && cleanRunDir != "." {
		for _, name := range []string{"env.sh", "git.token", "git-askpass.sh", "authorized_keys", "runtime", "envfiles"} {
			if _, sErr := os.Lstat(filepath.Join(cleanRunDir, name)); sErr == nil {
				return fmt.Errorf("security check failed: runtime secret path %q exists in %s before snapshotting", name, cleanRunDir)
			} else if !errors.Is(sErr, os.ErrNotExist) {
				return fmt.Errorf("verify snapshot runDir %q: %w", name, sErr)
			}
		}
	}

	return nil
}

func isForbiddenSnapshotDotenv(baseName string) bool {
	lower := strings.ToLower(baseName)
	if lower == ".env" {
		return true
	}
	if !strings.HasPrefix(lower, ".env.") {
		return false
	}
	switch lower {
	case ".env.example", ".env.sample", ".env.template":
		return false
	default:
		return true
	}
}

func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.MkdirAll(dir, 0o755)
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func sameGitRepoURL(a, b string) bool {
	na := normalizeGitRepoURL(a)
	nb := normalizeGitRepoURL(b)
	return na != "" && na == nb
}

func isDistinctForkRepoURL(baseURL, headRepoURL string) bool {
	base := strings.TrimSpace(baseURL)
	head := strings.TrimSpace(headRepoURL)
	if base == "" || head == "" {
		return false
	}
	if err := validateGitRemoteURL(head); err != nil {
		return false
	}
	return !sameGitRepoURL(base, head)
}

func trimGitRepoSuffix(p string) string {
	for strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if len(p) >= 4 && strings.EqualFold(p[len(p)-4:], ".git") {
		p = p[:len(p)-4]
	}
	for strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

func isDefaultGitURLPort(scheme, port string) bool {
	switch scheme {
	case "http":
		return port == "80"
	case "https":
		return port == "443"
	case "ssh":
		return port == "22"
	case "git":
		return port == "9418"
	default:
		return false
	}
}

func normalizeGitRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}

	if strings.Contains(s, "://") {
		if u, err := parseGitNetURL(s); err == nil {
			scheme := strings.ToLower(u.Scheme)
			if scheme == "file" {
				return trimGitRepoSuffix(filepath.ToSlash(filepath.Clean(u.Path)))
			}
			host := strings.ToLower(u.Hostname())
			if port := u.Port(); port != "" && !isDefaultGitURLPort(scheme, port) {
				if strings.Contains(host, ":") {
					host = "[" + host + "]:" + port
				} else {
					host = host + ":" + port
				}
			}
			p := strings.ToLower(trimGitRepoSuffix(strings.TrimPrefix(u.Path, "/")))
			if p == "" {
				return host
			}
			return host + "/" + p
		}
	}

	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return trimGitRepoSuffix(filepath.ToSlash(filepath.Clean(s)))
	}

	// SCP-like SSH syntax: [user@]host:owner/repo(.git) or [user@][::1]:owner/repo(.git)
	afterAt := s
	if atIdx := strings.IndexByte(s, '@'); atIdx >= 0 && !strings.ContainsAny(s[:atIdx], "/:\\") {
		afterAt = s[atIdx+1:]
	}
	if strings.HasPrefix(afterAt, "[") {
		if endBracket := strings.Index(afterAt, "]:"); endBracket > 1 {
			host := "[" + strings.ToLower(afterAt[1:endBracket]) + "]"
			p := strings.ToLower(trimGitRepoSuffix(strings.TrimPrefix(afterAt[endBracket+2:], "/")))
			if p == "" {
				return host
			}
			return host + "/" + p
		}
	} else if cIdx := strings.IndexByte(afterAt, ':'); cIdx > 0 &&
		!strings.ContainsAny(afterAt[:cIdx], "/\\") &&
		!(cIdx == 1 && len(afterAt) > 2 && (afterAt[2] == '\\' || afterAt[2] == '/')) &&
		!strings.HasPrefix(afterAt[cIdx+1:], ":") {
		host := strings.ToLower(afterAt[:cIdx])
		p := strings.ToLower(trimGitRepoSuffix(strings.TrimPrefix(afterAt[cIdx+1:], "/")))
		if p == "" {
			return host
		}
		return host + "/" + p
	}

	return trimGitRepoSuffix(s)
}
