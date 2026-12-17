package server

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

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const defaultGitHubAPIBase = "https://api.github.com"

type createPRRequest struct {
	Repo          string `json:"repo"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	CommitMessage string `json:"commit_message"`
	Base          string `json:"base"`
	Draft         bool   `json:"draft"`
}

type createPRResponse struct {
	PRURL     string `json:"pr_url"`
	Branch    string `json:"branch"`
	CommitSHA string `json:"commit_sha"`
	Repo      string `json:"repo,omitempty"`
}

// handleRunCreatePR pushes the run environment's target repository branch via
// Layer 1 Hub.EnvGitPush and opens (or updates) a GitHub Pull Request,
// persisting pr_url on the AgentRun.
func (m *Module) handleRunCreatePR(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req createPRRequest
	if err := hub.DecodeJSONOptional(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	env, err := m.hub.GetEnvironment(r.Context(), run.EnvironmentID)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "bound environment not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	targetRepo := selectEnvRepo(env.Repos, req.Repo)
	commitMsg := strings.TrimSpace(req.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("litchi: %s", run.Title)
	}

	pushRes, err := m.hub.EnvGitPush(r.Context(), env.ID, hub.EnvGitPushRequest{
		Repo:          strings.TrimSpace(req.Repo),
		RemoteBranch:  targetRepo.Branch,
		CommitMessage: commitMsg,
	})
	if err != nil {
		hub.WriteNodeRPCError(w, err)
		return
	}

	branch := pushRes.Branch
	if branch == "" {
		branch = targetRepo.Branch
	}

	owner, repo, err := parseGitHubRepo(targetRepo.URL)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot open PR for repo_url %q: %v", targetRepo.URL, err))
		return
	}

	gitToken := m.hub.Vault().LookupGitToken(r.Context(), env.ProjectID)
	if gitToken == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "GITHUB_TOKEN is required in Vault or environment to create a GitHub PR")
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = run.Title
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		body = fmt.Sprintf("Opened automatically by Open Litchi (run `%s`).\n\nPrompt:\n> %s", run.ID, run.Prompt)
	}
	baseBranch := strings.TrimSpace(req.Base)
	if baseBranch == "" {
		baseBranch = targetRepo.DefaultBranch
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	prURL, err := m.createOrUpdateGitHubPR(r.Context(), gitToken, owner, repo, branch, baseBranch, title, body, req.Draft)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, fmt.Sprintf("github PR error: %s", sanitize.RedactToken(err.Error(), gitToken)))
		return
	}

	if err := m.store.UpdateRunPRURL(r.Context(), run.ID, prURL); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	evPayload, _ := json.Marshal(map[string]any{
		"phase":      "pr_opened",
		"summary":    fmt.Sprintf("Pull request ready: %s", prURL),
		"pr_url":     prURL,
		"branch":     branch,
		"commit_sha": pushRes.CommitSHA,
		"repo":       targetRepo.Name,
	})
	if ev, aErr := m.store.AppendRunEvent(r.Context(), run.ID, autoproto.EventProgress, evPayload); aErr == nil {
		m.broker.PublishEvent(run.ID, ev)
	}
	if updated, gErr := m.store.GetRun(r.Context(), run.ID); gErr == nil {
		m.broker.PublishRun(updated)
	}

	hub.WriteJSON(w, http.StatusOK, createPRResponse{
		PRURL:     prURL,
		Branch:    branch,
		CommitSHA: pushRes.CommitSHA,
		Repo:      targetRepo.Name,
	})
}

func selectEnvRepo(repos []l1store.EnvironmentRepo, requested string) l1store.EnvironmentRepo {
	if len(repos) == 0 {
		return l1store.EnvironmentRepo{}
	}
	requested = strings.TrimSpace(requested)
	if requested != "" {
		for _, r := range repos {
			if strings.EqualFold(r.Name, requested) {
				return r
			}
		}
	}
	for _, r := range repos {
		if r.Primary {
			return r
		}
	}
	return repos[0]
}

func (m *Module) createOrUpdateGitHubPR(ctx context.Context, token, owner, repo, headBranch, baseBranch, title, body string, draft bool) (string, error) {
	apiBase := strings.TrimRight(strings.TrimSpace(m.cfg.GitHubAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
	}
	client := &http.Client{Timeout: 20 * time.Second}

	listURL := fmt.Sprintf("%s/repos/%s/%s/pulls?head=%s&state=open",
		apiBase, url.PathEscape(owner), url.PathEscape(repo), url.QueryEscape(owner+":"+headBranch))
	listReq, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	if err != nil {
		return "", err
	}
	setGitHubHeaders(listReq, token)

	if listResp, lErr := client.Do(listReq); lErr == nil {
		defer listResp.Body.Close()
		if listResp.StatusCode == http.StatusOK {
			var existing []struct {
				Number  int    `json:"number"`
				HTMLURL string `json:"html_url"`
			}
			if json.NewDecoder(listResp.Body).Decode(&existing) == nil && len(existing) > 0 {
				patchBody, _ := json.Marshal(map[string]any{"title": title, "body": body})
				patchURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
					apiBase, url.PathEscape(owner), url.PathEscape(repo), existing[0].Number)
				patchReq, _ := http.NewRequestWithContext(ctx, http.MethodPatch, patchURL, bytes.NewReader(patchBody))
				setGitHubHeaders(patchReq, token)
				if pResp, pErr := client.Do(patchReq); pErr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(pResp.Body, 4096))
					pResp.Body.Close()
				}
				return existing[0].HTMLURL, nil
			}
		}
	}

	createBody, _ := json.Marshal(map[string]any{
		"title": title,
		"body":  body,
		"head":  headBranch,
		"base":  baseBranch,
		"draft": draft,
	})
	createURL := fmt.Sprintf("%s/repos/%s/%s/pulls", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, createURL, bytes.NewReader(createBody))
	if err != nil {
		return "", err
	}
	setGitHubHeaders(createReq, token)

	resp, err := client.Do(createReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(respBytes, &pr); err != nil || pr.HTMLURL == "" {
		return "", fmt.Errorf("invalid github PR response: %s", string(respBytes))
	}
	return pr.HTMLURL, nil
}

func setGitHubHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "open-litchi")
}

// handleGitHubWebhook handles GitHub App / Repository webhooks at POST /api/v1/webhooks/github.
func (m *Module) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, "failed to read github webhook body")
		return
	}

	secret := strings.TrimSpace(m.cfg.GitHubWebhookSecret)
	if secret == "" {
		if v, ok := m.hub.Vault().LookupKey(r.Context(), "", "GITHUB_WEBHOOK_SECRET"); ok {
			secret = strings.TrimSpace(v)
		}
	}
	if secret == "" {
		if strings.TrimSpace(m.hub.Config().AuthToken) != "" {
			hub.WriteJSONError(w, http.StatusServiceUnavailable, "github webhook secret is not configured; set GITHUB_WEBHOOK_SECRET or --github-webhook-secret")
			return
		}
	} else {
		sig := r.Header.Get("X-Hub-Signature-256")
		if !verifyHMACSHA256(rawBody, secret, sig) {
			hub.WriteJSONError(w, http.StatusUnauthorized, "invalid X-Hub-Signature-256 signature")
			return
		}
	}

	event := strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	switch event {
	case "ping":
		hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "event": "ping"})
		return
	case "issues":
		m.handleGitHubIssueEvent(w, r, rawBody)
		return
	case "issue_comment", "pull_request_review_comment":
		m.handleGitHubPRCommentEvent(w, r, event, rawBody)
		return
	default:
		hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": event})
		return
	}
}

func (m *Module) handleGitHubIssueEvent(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	var payload struct {
		Action string `json:"action"`
		Label  struct {
			Name string `json:"name"`
		} `json:"label"`
		Issue struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			Body    string `json:"body"`
			HTMLURL string `json:"html_url"`
		} `json:"issue"`
		Repository struct {
			FullName string `json:"full_name"`
			CloneURL string `json:"clone_url"`
			HTMLURL  string `json:"html_url"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, "invalid issues webhook payload")
		return
	}
	if payload.Action != "labeled" {
		hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored_action": payload.Action})
		return
	}

	autos, err := m.store.ListAutomations(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var triggered []*autostore.AgentRun
	for i := range autos {
		auto := &autos[i]
		if !auto.Enabled || auto.Kind != "github_issue" {
			continue
		}
		cfg := parseAutomationConfig(auto.Config)
		wantLabel := strings.TrimSpace(cfg.Label)
		if wantLabel == "" {
			wantLabel = "litchi"
		}
		if !strings.EqualFold(payload.Label.Name, wantLabel) {
			continue
		}
		if cfg.Repo != "" && !strings.EqualFold(cfg.Repo, payload.Repository.FullName) {
			continue
		}
		if auto.ProjectID != "" && payload.Repository.FullName != "" {
			if proj, pErr := m.hub.Store().GetProject(r.Context(), auto.ProjectID); pErr == nil {
				if !projectMatchesGitHubRepo(*proj, payload.Repository.FullName) {
					continue
				}
			}
		}

		vars := map[string]string{
			"event":        "github_issue",
			"label":        payload.Label.Name,
			"issue_number": strconv.Itoa(payload.Issue.Number),
			"title":        payload.Issue.Title,
			"body":         payload.Issue.Body,
			"url":          payload.Issue.HTMLURL,
			"repo":         payload.Repository.FullName,
		}
		run, _, _, tErr := m.triggerAutomation(r.Context(), auto, "github_issue", vars, payload.Repository.CloneURL)
		if tErr == nil && run != nil {
			triggered = append(triggered, run)
		}
	}

	hub.WriteJSON(w, http.StatusCreated, map[string]any{
		"ok":        true,
		"triggered": len(triggered),
		"runs":      triggered,
	})
}

func (m *Module) handleGitHubPRCommentEvent(w http.ResponseWriter, r *http.Request, event string, rawBody []byte) {
	var payload struct {
		Action  string `json:"action"`
		Comment struct {
			Body    string `json:"body"`
			HTMLURL string `json:"html_url"`
			User    struct {
				Login string `json:"login"`
			} `json:"user"`
		} `json:"comment"`
		Issue struct {
			Number      int    `json:"number"`
			Title       string `json:"title"`
			HTMLURL     string `json:"html_url"`
			PullRequest *struct {
				HTMLURL string `json:"html_url"`
			} `json:"pull_request"`
		} `json:"issue"`
		PullRequest struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			HTMLURL string `json:"html_url"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
			CloneURL string `json:"clone_url"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, "invalid comment webhook payload")
		return
	}
	if payload.Action != "created" {
		hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored_action": payload.Action})
		return
	}

	prURL := strings.TrimSpace(payload.PullRequest.HTMLURL)
	if prURL == "" && payload.Issue.PullRequest != nil {
		prURL = strings.TrimSpace(payload.Issue.PullRequest.HTMLURL)
	}
	if prURL == "" && payload.Issue.HTMLURL != "" {
		prURL = strings.Replace(strings.TrimSpace(payload.Issue.HTMLURL), "/issues/", "/pull/", 1)
	}
	commentBody := strings.TrimSpace(payload.Comment.Body)
	if prURL == "" || commentBody == "" {
		hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "no_pr_url_or_empty_comment"})
		return
	}

	// Primary path: find the existing active/non-terminal run owning this PR, auto-resume
	// its environment if hibernated, and deliver the comment directly to the agent.
	run, err := m.store.FindRunByPRURL(r.Context(), prURL)
	if err == nil && run != nil && !run.State.IsTerminal() {
		wasHibernated := false
		if env, gErr := m.hub.GetEnvironment(r.Context(), run.EnvironmentID); gErr == nil && env != nil {
			wasHibernated = env.State == l1proto.EnvStateHibernated
		}

		author := payload.Comment.User.Login
		if author == "" {
			author = "reviewer"
		}
		msg := fmt.Sprintf("[GitHub PR comment by @%s on %s]:\n%s", author, prURL, commentBody)
		if _, mErr := m.deliverMessageToRun(r.Context(), run.ID, msg, "", false); mErr != nil {
			var conflict *l1store.LeaseConflictError
			if errors.As(mErr, &conflict) {
				cur := conflict.Current
				hub.WriteAPIError(w, http.StatusConflict, hub.APIErrorBody{
					Error: mErr.Error(),
					Code:  "environment_leased",
					Lease: &cur,
				})
				return
			}
			hub.WriteNodeRPCError(w, mErr)
			return
		}
		hub.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"run_id":    run.ID,
			"resumed":   wasHibernated,
			"delivered": true,
		})
		return
	}

	// Fallback: trigger any matching enabled github_pr_comment automation.
	autos, lErr := m.store.ListAutomations(r.Context())
	if lErr != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, lErr.Error())
		return
	}
	var triggered []*autostore.AgentRun
	for i := range autos {
		auto := &autos[i]
		if !auto.Enabled || auto.Kind != "github_pr_comment" {
			continue
		}
		cfg := parseAutomationConfig(auto.Config)
		if cfg.Repo != "" && !strings.EqualFold(cfg.Repo, payload.Repository.FullName) {
			continue
		}
		vars := map[string]string{
			"event": event,
			"title": firstNonEmpty(payload.PullRequest.Title, payload.Issue.Title),
			"body":  commentBody,
			"url":   prURL,
			"repo":  payload.Repository.FullName,
		}
		created, _, _, tErr := m.triggerAutomation(r.Context(), auto, "github_pr_comment", vars, payload.Repository.CloneURL)
		if tErr == nil && created != nil {
			triggered = append(triggered, created)
		}
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"matched":   false,
		"triggered": len(triggered),
		"runs":      triggered,
	})
}

func projectMatchesGitHubRepo(proj l1store.Project, fullName string) bool {
	repos := proj.EffectiveRepos()
	if len(repos) == 0 {
		return true
	}
	for _, r := range repos {
		if ow, rp, err := parseGitHubRepo(r.URL); err == nil {
			if strings.EqualFold(ow+"/"+rp, fullName) {
				return true
			}
		}
	}
	return false
}

func parseGitHubRepo(repoURL string) (owner, repo string, err error) {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		return "", "", errors.New("empty repo_url")
	}
	if strings.HasPrefix(raw, "git@") {
		idx := strings.Index(raw, ":")
		if idx < 0 {
			return "", "", errors.New("invalid SSH git URL")
		}
		pathPart := strings.TrimSuffix(strings.TrimPrefix(raw[idx+1:], "/"), ".git")
		parts := strings.Split(pathPart, "/")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return "", "", errors.New("expected owner/repo in SSH git URL")
		}
		return parts[0], parts[1], nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", "", err
	}
	pathPart := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(pathPart, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("expected owner/repo in repo URL")
	}
	return parts[0], parts[1], nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
