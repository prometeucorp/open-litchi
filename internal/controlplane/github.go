package controlplane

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

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const defaultGitHubAPIBase = "https://api.github.com"

type createPRRequest struct {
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
}

// handleSessionCreatePR pushes the session branch via node.session.push and
// opens (or updates) a GitHub Pull Request, persisting pr_url on the session.
func (s *Server) handleSessionCreatePR(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req createPRRequest
	if err := decodeJSONOptional(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	sess, err := s.store.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess.NodeID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "session has no assigned node")
		return
	}

	gitToken := s.vault.LookupGitToken(r.Context(), sess.ProjectID)

	commitMsg := strings.TrimSpace(req.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("litchi: %s", sess.Title)
	}

	callCtx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	var pushRes protocol.SessionPushResult
	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.push", protocol.SessionPushParams{
		SessionID:       sess.ID,
		RemoteBranch:    sess.BranchName,
		CommitMessage:   commitMsg,
		GitToken:        gitToken,
		ProtectBranches: defaultProtectBranches(sess.DefaultBranch),
	}, &pushRes); err != nil {
		writeNodeRPCError(w, err)
		return
	}

	branch := pushRes.Branch
	if branch == "" {
		branch = sess.BranchName
	}

	owner, repo, err := parseGitHubRepo(sess.RepoURL)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot open PR for repo_url %q: %v", sess.RepoURL, err))
		return
	}
	if gitToken == "" {
		writeJSONError(w, http.StatusBadRequest, "GITHUB_TOKEN is required in Vault or environment to create a GitHub PR")
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = sess.Title
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		body = fmt.Sprintf("Opened automatically by Open Litchi (session `%s`).\n\nPrompt:\n> %s", sess.ID, sess.Prompt)
	}
	baseBranch := strings.TrimSpace(req.Base)
	if baseBranch == "" {
		baseBranch = sess.DefaultBranch
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	prURL, err := s.createOrUpdateGitHubPR(r.Context(), gitToken, owner, repo, branch, baseBranch, title, body, req.Draft)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("github PR error: %v", err))
		return
	}

	if err := s.store.UpdateSessionPRURL(r.Context(), sess.ID, prURL); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	evPayload, _ := json.Marshal(map[string]any{
		"phase":      "pr_opened",
		"summary":    fmt.Sprintf("Pull request ready: %s", prURL),
		"pr_url":     prURL,
		"branch":     branch,
		"commit_sha": pushRes.CommitSHA,
	})
	if ev, aErr := s.store.AppendEvent(r.Context(), sess.ID, protocol.EventProgress, evPayload); aErr == nil {
		s.broker.PublishEvent(sess.ID, ev)
	}
	if updated, gErr := s.store.GetSession(r.Context(), sess.ID); gErr == nil {
		s.broker.PublishSession(updated)
	}

	writeJSON(w, http.StatusOK, createPRResponse{
		PRURL:     prURL,
		Branch:    branch,
		CommitSHA: pushRes.CommitSHA,
	})
}

func (s *Server) createOrUpdateGitHubPR(ctx context.Context, token, owner, repo, headBranch, baseBranch, title, body string, draft bool) (string, error) {
	apiBase := strings.TrimRight(strings.TrimSpace(s.cfg.GitHubAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
	}
	client := &http.Client{Timeout: 20 * time.Second}

	// Check if an open PR already exists for head=<owner>:<branch>.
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
func (s *Server) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read github webhook body")
		return
	}

	secret := strings.TrimSpace(s.cfg.GitHubWebhookSecret)
	if secret == "" {
		if v, ok := s.vault.LookupKey(r.Context(), "", "GITHUB_WEBHOOK_SECRET"); ok {
			secret = v
		}
	}
	if secret != "" {
		sig := r.Header.Get("X-Hub-Signature-256")
		if !verifyHMACSHA256(rawBody, secret, sig) {
			writeJSONError(w, http.StatusUnauthorized, "invalid X-Hub-Signature-256 signature")
			return
		}
	}

	event := strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	switch event {
	case "ping":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": "ping"})
		return
	case "issues":
		s.handleGitHubIssueEvent(w, r, rawBody)
		return
	case "issue_comment", "pull_request_review_comment":
		s.handleGitHubPRCommentEvent(w, r, event, rawBody)
		return
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": event})
		return
	}
}

func (s *Server) handleGitHubIssueEvent(w http.ResponseWriter, r *http.Request, rawBody []byte) {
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
		writeJSONError(w, http.StatusBadRequest, "invalid issues webhook payload")
		return
	}
	if payload.Action != "labeled" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored_action": payload.Action})
		return
	}

	autos, err := s.store.ListAutomations(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var triggered []*store.Session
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
			if proj, pErr := s.store.GetProject(r.Context(), auto.ProjectID); pErr == nil {
				if ow, rp, rErr := parseGitHubRepo(proj.RepoURL); rErr == nil {
					if !strings.EqualFold(ow+"/"+rp, payload.Repository.FullName) {
						continue
					}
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
		sess, _, _, tErr := s.triggerAutomation(r.Context(), auto, "github_issue", vars, payload.Repository.CloneURL)
		if tErr == nil && sess != nil {
			triggered = append(triggered, sess)
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":        true,
		"triggered": len(triggered),
		"sessions":  triggered,
	})
}

func (s *Server) handleGitHubPRCommentEvent(w http.ResponseWriter, r *http.Request, event string, rawBody []byte) {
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
		writeJSONError(w, http.StatusBadRequest, "invalid comment webhook payload")
		return
	}
	if payload.Action != "created" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored_action": payload.Action})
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
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "no_pr_url_or_empty_comment"})
		return
	}

	// Primary path: find the existing session owning this PR, auto-resume if hibernated,
	// and deliver the comment directly to the agent!
	sess, err := s.store.FindSessionByPRURL(r.Context(), prURL)
	if err == nil && sess != nil {
		resumed := false
		if sess.State == protocol.StateHibernated {
			if _, rErr := s.resumeSession(r.Context(), sess.ID); rErr != nil {
				writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("failed to resume session %s: %v", sess.ID, rErr))
				return
			}
			resumed = true
		}

		author := payload.Comment.User.Login
		if author == "" {
			author = "reviewer"
		}
		msg := fmt.Sprintf("[GitHub PR comment by @%s on %s]:\n%s", author, prURL, commentBody)
		if _, mErr := s.deliverMessageToSession(r.Context(), sess.ID, msg, ""); mErr != nil {
			writeNodeRPCError(w, mErr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"session_id": sess.ID,
			"resumed":    resumed,
			"delivered":  true,
		})
		return
	}

	// Fallback: trigger any matching enabled github_pr_comment automation.
	autos, lErr := s.store.ListAutomations(r.Context())
	if lErr != nil {
		writeJSONError(w, http.StatusInternalServerError, lErr.Error())
		return
	}
	var triggered []*store.Session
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
		created, _, _, tErr := s.triggerAutomation(r.Context(), auto, "github_pr_comment", vars, payload.Repository.CloneURL)
		if tErr == nil && created != nil {
			triggered = append(triggered, created)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"matched":   false,
		"triggered": len(triggered),
	})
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
