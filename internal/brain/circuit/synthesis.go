package circuit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

// ProposedDraft represents an unpersisted action draft synthesized by an `agent`
// or `litchi_workspace` node before outbox policy resolution.
type ProposedDraft struct {
	SourceNodeID   string         `json:"source_node_id"`
	Kind           string         `json:"kind"`
	ExplicitPolicy string         `json:"explicit_policy,omitempty"` // "", "oversee", "auto", "by_confidence"
	Title          string         `json:"title"`
	Rationale      string         `json:"rationale,omitempty"`
	Confidence     float64        `json:"confidence"`
	BlastRadius    float64        `json:"blast_radius"`
	Payload        map[string]any `json:"payload"`
	DueAt          *time.Time     `json:"due_at,omitempty"`
}

type agentActionsEnvelope struct {
	Actions []rawAgentAction `json:"actions"`
	// Optional shorthand fields if a custom agent emits flat keys.
	Reply        string `json:"reply,omitempty"`
	Reaction     string `json:"reaction,omitempty"`
	MemoryFact   string `json:"memory_fact,omitempty"`
	FollowupNote string `json:"followup_note,omitempty"`
	ResolveItems bool   `json:"resolve_items,omitempty"`
}

type rawAgentAction struct {
	Kind        string         `json:"kind"`
	Title       string         `json:"title"`
	Rationale   string         `json:"rationale"`
	Confidence  *float64       `json:"confidence,omitempty"`
	BlastRadius *float64       `json:"blast_radius,omitempty"`
	DueAt       string         `json:"due_at,omitempty"`
	Payload     map[string]any `json:"payload"`
	Text        string         `json:"text,omitempty"`
	Reaction    string         `json:"reaction,omitempty"`
	Channel     string         `json:"channel,omitempty"`
	Fact        string         `json:"fact,omitempty"`
}

type workspacePlanJSON struct {
	ProjectSlug string   `json:"project_slug"`
	Title       string   `json:"title"`
	Prompt      string   `json:"prompt"`
	CLIAdapter  string   `json:"cli_adapter,omitempty"`
	Rationale   string   `json:"rationale,omitempty"`
	Confidence  *float64 `json:"confidence,omitempty"`
}

var explicitGitHubRepoURLPattern = regexp.MustCompile(`(?i)(?:https?://github\.com/|git@github\.com:)([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)`)

var reservedGitHubTopPaths = map[string]struct{}{
	"orgs":          {},
	"settings":      {},
	"notifications": {},
	"pulls":         {},
	"issues":        {},
	"users":         {},
	"sponsors":      {},
	"marketplace":   {},
	"features":      {},
	"about":         {},
	"login":         {},
	"enterprise":    {},
	"apps":          {},
	"topics":        {},
	"collections":   {},
	"events":        {},
	"explore":       {},
	"trending":      {},
	"gist":          {},
}

func isGitHubThread(thread brainstore.IncomingThread) bool {
	if strings.EqualFold(strings.TrimSpace(thread.Source), brainstore.ThreadSourceGitHub) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(thread.ChannelKind)), "github_") {
		return true
	}
	return thread.GitHub != nil
}

func isGitHubPRThread(thread brainstore.IncomingThread) bool {
	if thread.GitHub == nil || githubThreadNumber(thread) <= 0 {
		return false
	}
	return thread.ChannelKind == brainstore.ChannelKindGitHubPR ||
		strings.EqualFold(strings.TrimSpace(thread.GitHub.SubjectType), "PullRequest") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(thread.ThreadTS)), "pr:")
}

func githubPRHeadRepoURL(gh *brainstore.GitHubThreadMeta) string {
	if gh == nil {
		return ""
	}
	if u := strings.TrimSpace(gh.HeadRepoCloneURL); u != "" {
		return u
	}
	if rf := strings.TrimSpace(gh.HeadRepoFullName); rf != "" {
		if ow, rp := splitOwnerRepo(rf); ow != "" && rp != "" {
			return "https://github.com/" + ow + "/" + rp + ".git"
		}
	}
	return ""
}

func extractOwnerRepoFromText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	matches := explicitGitHubRepoURLPattern.FindAllStringSubmatch(raw, -1)
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		owner := strings.Trim(strings.TrimSpace(m[1]), ".,:;)]}>'\"")
		repo := strings.Trim(strings.TrimSpace(m[2]), ".,:;)]}>'\"")
		repo = strings.TrimSuffix(repo, ".git")
		repo = strings.TrimSuffix(repo, ".GIT")
		if owner == "" || repo == "" || repo == "." || repo == ".." {
			continue
		}
		if _, reserved := reservedGitHubTopPaths[strings.ToLower(owner)]; reserved {
			continue
		}
		return owner + "/" + repo
	}
	return ""
}

// ExtractExplicitRepoForThread returns an explicit "owner/repo" targeted by thread
// (either from GitHubThreadMeta/ChannelID on a GitHub thread or from an explicit
// github.com/owner/repo URL in the thread permalink, messages, or extraTexts).
func ExtractExplicitRepoForThread(
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
	extraTexts ...string,
) string {
	if rf := githubThreadRepoFullName(thread); rf != "" {
		return rf
	}
	if rf := extractOwnerRepoFromText(thread.Permalink); rf != "" {
		return rf
	}
	for _, extra := range extraTexts {
		if rf := extractOwnerRepoFromText(extra); rf != "" {
			return rf
		}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if rf := extractOwnerRepoFromText(firstNonEmpty(messages[i].RenderedText, messages[i].RawText)); rf != "" {
			return rf
		}
	}
	if rf := extractOwnerRepoFromText(thread.PreviewText); rf != "" {
		return rf
	}
	return ""
}

func extractExplicitRepoFromTranscript(thread brainstore.IncomingThread, transcript string) string {
	if rf := githubThreadRepoFullName(thread); rf != "" {
		return rf
	}
	if rf := extractOwnerRepoFromText(thread.Permalink); rf != "" {
		return rf
	}
	if rf := extractOwnerRepoFromText(transcript); rf != "" {
		return rf
	}
	return extractOwnerRepoFromText(thread.PreviewText)
}

// MatchProjectByRepo returns the slug (or ID) of the registered project whose RepoURL/RepoURLs
// matches repoRef ("owner/repo" or git clone/HTTPS URL), or "" when no project matches.
func MatchProjectByRepo(projects []ProjectSummary, repoRef string) string {
	targetOwner, targetRepo := splitOwnerRepo(repoRef)
	if targetOwner == "" || targetRepo == "" {
		return ""
	}
	targetFull := targetOwner + "/" + targetRepo
	for _, p := range projects {
		if projectMatchesOwnerRepo(p, targetFull) {
			return firstNonEmpty(p.Slug, p.ID)
		}
	}
	return ""
}

func projectMatchesOwnerRepo(p ProjectSummary, targetRepoFull string) bool {
	if strings.TrimSpace(targetRepoFull) == "" {
		return false
	}
	if ow, rp := splitOwnerRepo(p.RepoURL); ow != "" && rp != "" && strings.EqualFold(ow+"/"+rp, targetRepoFull) {
		return true
	}
	for _, u := range p.RepoURLs {
		if ow, rp := splitOwnerRepo(u); ow != "" && rp != "" && strings.EqualFold(ow+"/"+rp, targetRepoFull) {
			return true
		}
	}
	return false
}

func projectMismatchesExplicitRepo(projects []ProjectSummary, slugOrID string, explicitRepo string) bool {
	slugOrID = strings.TrimSpace(slugOrID)
	explicitRepo = strings.TrimSpace(explicitRepo)
	if slugOrID == "" || strings.EqualFold(slugOrID, "auto") || explicitRepo == "" {
		return false
	}
	for _, p := range projects {
		if p.ID == slugOrID || strings.EqualFold(p.Slug, slugOrID) {
			return !projectMatchesOwnerRepo(p, explicitRepo)
		}
	}
	return false
}

func splitOwnerRepo(raw string) (string, string) {
	clean := normalizeRepoFilterToken(raw)
	if clean == "" {
		return "", ""
	}
	parts := strings.Split(clean, "/")
	if len(parts) < 2 {
		return "", ""
	}
	owner := strings.TrimSpace(parts[0])
	repo := strings.TrimSpace(parts[1])
	if owner == "" || repo == "" {
		return "", ""
	}
	return owner, repo
}

func githubThreadRepoFullName(thread brainstore.IncomingThread) string {
	if thread.GitHub != nil {
		if ow, rp := splitOwnerRepo(thread.GitHub.RepoFullName); ow != "" && rp != "" {
			return ow + "/" + rp
		}
	}
	if isGitHubThread(thread) {
		if ow, rp := splitOwnerRepo(thread.ChannelID); ow != "" && rp != "" {
			return ow + "/" + rp
		}
		if ow, rp := splitOwnerRepo(thread.ChannelName); ow != "" && rp != "" {
			return ow + "/" + rp
		}
	}
	return ""
}

func githubThreadNumber(thread brainstore.IncomingThread) int {
	if thread.GitHub != nil && thread.GitHub.Number > 0 {
		return thread.GitHub.Number
	}
	ts := strings.TrimSpace(thread.ThreadTS)
	for _, prefix := range []string{"pr:", "issue:"} {
		if strings.HasPrefix(strings.ToLower(ts), prefix) {
			rest := strings.TrimSpace(ts[len(prefix):])
			if n, err := strconv.Atoi(rest); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func formatThreadTranscript(thread brainstore.IncomingThread, messages []brainstore.ThreadMessage, maxMessages int) string {
	if maxMessages <= 0 {
		maxMessages = 25
	}
	slice := messages
	if len(slice) > maxMessages {
		slice = slice[len(slice)-maxMessages:]
	}

	var sb strings.Builder
	if isGitHubThread(thread) {
		repoFull := firstNonEmpty(githubThreadRepoFullName(thread), thread.ChannelID, thread.ChannelName)
		sb.WriteString(fmt.Sprintf("Source: GitHub (%s)\n", firstNonEmpty(thread.WorkspaceName, thread.Profile, "github")))
		sb.WriteString(fmt.Sprintf("Repository: %s (kind=%s)\n", repoFull, thread.ChannelKind))
		if gh := thread.GitHub; gh != nil {
			subj := firstNonEmpty(gh.SubjectType, thread.ChannelKind)
			if gh.Number > 0 {
				sb.WriteString(fmt.Sprintf("Subject: %s #%d — %s (state=%s, draft=%v, author=%s, authored_by_me=%v)\n",
					subj,
					gh.Number,
					firstNonEmpty(gh.Title, thread.ChannelName),
					firstNonEmpty(gh.State, "open"),
					gh.Draft,
					firstNonEmpty(gh.AuthorLogin, "unknown"),
					gh.IsAuthoredByMe,
				))
			} else {
				sb.WriteString(fmt.Sprintf("Subject: %s — %s (state=%s, author=%s, authored_by_me=%v)\n",
					subj,
					firstNonEmpty(gh.Title, gh.HeadBranch, thread.ChannelName),
					firstNonEmpty(gh.State, "active"),
					firstNonEmpty(gh.AuthorLogin, "unknown"),
					gh.IsAuthoredByMe,
				))
			}
			if strings.TrimSpace(gh.HeadBranch) != "" || strings.TrimSpace(gh.BaseBranch) != "" {
				if strings.TrimSpace(gh.BaseBranch) != "" {
					sb.WriteString(fmt.Sprintf("Branches: %s -> %s", gh.HeadBranch, gh.BaseBranch))
				} else {
					sb.WriteString(fmt.Sprintf("Branch: %s", gh.HeadBranch))
				}
				if strings.TrimSpace(gh.HeadSHA) != "" {
					sb.WriteString(fmt.Sprintf(" (head_sha=%s)", gh.HeadSHA))
				}
				sb.WriteString("\n")
			}
			if strings.TrimSpace(gh.CIStatus) != "" || strings.TrimSpace(gh.ReviewDecision) != "" || strings.TrimSpace(gh.Reason) != "" {
				sb.WriteString(fmt.Sprintf("GitHub Status: CIStatus=%s | ReviewDecision=%s | Reason=%s\n",
					firstNonEmpty(gh.CIStatus, "none"),
					firstNonEmpty(gh.ReviewDecision, "none"),
					firstNonEmpty(gh.Reason, "none"),
				))
			}
		}
		sb.WriteString(fmt.Sprintf("ThreadID: %s | ThreadTS: %s | MentionsSelf: %v\n", thread.ID, thread.ThreadTS, thread.MentionsSelf))
		if thread.Permalink != "" {
			sb.WriteString(fmt.Sprintf("Permalink: %s\n", thread.Permalink))
		}
	} else {
		chDisplay := strings.TrimSpace(thread.ChannelName)
		if chDisplay != "" && !strings.HasPrefix(chDisplay, "#") && thread.ChannelKind != "dm" {
			chDisplay = "#" + chDisplay
		}
		if chDisplay == "" {
			chDisplay = firstNonEmpty(thread.ChannelID, thread.ChannelKind)
		}

		sb.WriteString(fmt.Sprintf("Workspace: %s (%s)\n", firstNonEmpty(thread.WorkspaceName, thread.Profile), thread.Profile))
		sb.WriteString(fmt.Sprintf("Channel: %s (id=%s, kind=%s)\n", chDisplay, thread.ChannelID, thread.ChannelKind))
		sb.WriteString(fmt.Sprintf("ThreadID: %s | ThreadTS: %s | MentionsSelf: %v\n", thread.ID, thread.ThreadTS, thread.MentionsSelf))
		if thread.Permalink != "" {
			sb.WriteString(fmt.Sprintf("Permalink: %s\n", thread.Permalink))
		}
	}

	sb.WriteString("\n## Thread Transcript\n")
	if len(slice) == 0 {
		if strings.TrimSpace(thread.PreviewText) != "" {
			sb.WriteString(fmt.Sprintf("[%s] %s: %s\n", thread.LastMessageTS, firstNonEmpty(thread.LastAuthorName, thread.LastAuthorID, "user"), strings.TrimSpace(thread.PreviewText)))
		} else {
			sb.WriteString("(no messages)\n")
		}
		return sb.String()
	}

	for _, m := range slice {
		author := firstNonEmpty(m.AuthorName, m.AuthorID, "unknown")
		roleTag := ""
		if m.IsSelf {
			roleTag = " (SELF)"
		} else if m.IsBot {
			roleTag = " (BOT)"
		}
		text := strings.TrimSpace(firstNonEmpty(m.RenderedText, m.RawText))
		ts := m.MessageTS
		if !m.MessageTime.IsZero() {
			ts = m.MessageTime.UTC().Format("2006-01-02 15:04:05Z")
		}
		sb.WriteString(fmt.Sprintf("[%s] %s%s: %s\n", ts, author, roleTag, text))
	}
	return sb.String()
}

func normalizeAgentOutputMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "reply_only", "reply":
		return "reply_only"
	default:
		return "structured_actions"
	}
}

func buildAgentSynthesisPrompt(
	contextBlock string,
	transcript string,
	signals map[string]any,
	thread brainstore.IncomingThread,
	outputMode string,
) string {
	mode := normalizeAgentOutputMode(outputMode)
	sigJSON, _ := json.MarshalIndent(signals, "", "  ")
	isGH := isGitHubThread(thread)
	ghNum := githubThreadNumber(thread)
	repoFull := githubThreadRepoFullName(thread)

	var sb strings.Builder
	if isGH {
		sb.WriteString("Analyze the GitHub PR/Issue/Branch thread, operator context, and System 1 signals below.\n")
		sb.WriteString("Produce surgical, high-signal action drafts in valid JSON ONLY (no markdown prose outside JSON).\n\n")
		sb.WriteString("### Allowed Action Kinds & Payload Schemas\n")
		if mode == "reply_only" {
			if ghNum > 0 {
				sb.WriteString("- `github_comment`: payload `{ \"text\": \"...\" }`\n")
				sb.WriteString("IMPORTANT: output_mode is `reply_only`. Emit at most ONE `github_comment` action (or `\"actions\": []` if no comment should be posted, e.g. when the latest message is already from `(SELF)` or CI noise requires no public comment). Do NOT emit `slack_reply`, `slack_reaction`, `slack_outreach`, `memory_fact`, `followup_watch`, `resolve_items`, or `organize`.\n\n")
			} else {
				sb.WriteString("IMPORTANT: This is a standalone GitHub branch thread without an open PR/Issue number (`number <= 0`), so `github_comment` CANNOT be posted. Return `{\"actions\": []}`.\n\n")
			}
		} else {
			if ghNum > 0 {
				sb.WriteString("- `github_comment`: payload `{ \"text\": \"...\" }` (at most ONE concise technical PR/Issue comment when helpful; omit if latest message is already from `(SELF)` or no public comment is needed)\n")
			} else {
				sb.WriteString("- NOTE: This is a standalone GitHub branch thread (`number == 0`); do NOT emit `github_comment`.\n")
			}
			sb.WriteString("- Do NOT emit `slack_reply`, `slack_reaction`, or `slack_outreach` on GitHub threads.\n")
			sb.WriteString("- `memory_fact`: payload `{ \"fact\": \"concise durable fact/decision\", \"text\": \"...\" }` (ONLY emit for concrete, durable architectural/operational decisions worth remembering long-term)\n")
			sb.WriteString("- `followup_watch`: payload `{ \"summary\": \"what to follow up on\", \"due_at\": \"RFC3339 timestamp\" }`\n")
			sb.WriteString("- `resolve_items`: payload `{ \"reason\": \"why prior open items are now resolved\" }`\n")
			sb.WriteString("- `organize`: payload `{ \"summary\": \"structured task / note\", \"text\": \"...\" }`\n\n")
			sb.WriteString("If no action is warranted (for instance, `(SELF)` already handled the thread or no comment/follow-up is needed), return `{\"actions\": []}`.\n\n")
		}
		sb.WriteString("### Required JSON Output Shape\n")
		if ghNum > 0 {
			sb.WriteString("{\n  \"actions\": [\n    {\n      \"kind\": \"github_comment\",\n      \"title\": \"Short UI label\",\n      \"rationale\": \"1-sentence why\",\n      \"confidence\": 0.88,\n      \"blast_radius\": 1.0,\n      \"payload\": { \"text\": \"...\" }\n    }\n  ]\n}\n\n")
		} else {
			sb.WriteString("{\n  \"actions\": [\n    {\n      \"kind\": \"resolve_items\",\n      \"title\": \"Short UI label\",\n      \"rationale\": \"1-sentence why\",\n      \"confidence\": 0.88,\n      \"blast_radius\": 0.2,\n      \"payload\": { \"reason\": \"...\" }\n    }\n  ]\n}\n\n")
		}
	} else {
		sb.WriteString("Analyze the Slack thread, operator context, and System 1 signals below.\n")
		sb.WriteString("Produce surgical, high-signal action drafts in valid JSON ONLY (no markdown prose outside JSON).\n\n")
		sb.WriteString("### Allowed Action Kinds & Payload Schemas\n")
		if mode == "reply_only" {
			sb.WriteString("- `slack_reply`: payload `{ \"text\": \"...\", \"reaction\": \"eyes\" }`\n")
			sb.WriteString("IMPORTANT: output_mode is `reply_only`. Emit at most ONE `slack_reply` action (or `\"actions\": []` if no reply should be sent, e.g. when the latest message is already from `(self)`). Do NOT emit `memory_fact`, `slack_outreach`, `followup_watch`, `resolve_items`, `organize`, or standalone `slack_reaction`.\n\n")
		} else {
			sb.WriteString("- `slack_reply`: payload `{ \"text\": \"...\", \"reaction\": \"eyes\" }` (at most ONE per thread; omit if the latest message is already from `(self)` and addresses the thread)\n")
			sb.WriteString("- `slack_reaction`: payload `{ \"emoji\": \"eyes\", \"reaction\": \"eyes\" }` (omit if already addressed by `(self)`)\n")
			sb.WriteString("- `slack_outreach`: payload `{ \"channel\": \"#team-channel\", \"text\": \"...\" }`\n")
			sb.WriteString("- `memory_fact`: payload `{ \"fact\": \"concise durable fact/decision\", \"text\": \"...\" }` (ONLY emit for concrete, durable decisions/architectural facts/operational rules worth remembering long-term; NEVER copy raw questions, pings, or transient chat messages)\n")
			sb.WriteString("- `followup_watch`: payload `{ \"summary\": \"what to follow up on\", \"due_at\": \"RFC3339 timestamp\", \"reaction\": \"eyes\" }`\n")
			sb.WriteString("- `resolve_items`: payload `{ \"reason\": \"why prior open items are now resolved\" }`\n")
			sb.WriteString("- `organize`: payload `{ \"summary\": \"structured task / note\", \"text\": \"...\" }`\n\n")
			sb.WriteString("If no action is warranted (for instance, the operator `(self)` already replied and handled the thread), return `{\"actions\": []}`.\n\n")
		}
		sb.WriteString("### Required JSON Output Shape\n")
		sb.WriteString("{\n  \"actions\": [\n    {\n      \"kind\": \"slack_reply\",\n      \"title\": \"Short UI label\",\n      \"rationale\": \"1-sentence why\",\n      \"confidence\": 0.88,\n      \"blast_radius\": 1.0,\n      \"payload\": { \"text\": \"...\", \"reaction\": \"eyes\" }\n    }\n  ]\n}\n\n")
	}

	if strings.TrimSpace(contextBlock) != "" {
		sb.WriteString("## Operator Context\n")
		sb.WriteString(strings.TrimSpace(contextBlock))
		sb.WriteString("\n\n")
	}
	sb.WriteString("## System 1 Signals\n")
	sb.WriteString(string(sigJSON))
	sb.WriteString("\n\n")
	if isGH {
		sb.WriteString("## GitHub Thread\n")
		sb.WriteString(fmt.Sprintf("Target Repo: %s | Number: %d | ThreadTS: %s\n", firstNonEmpty(repoFull, thread.ChannelID), ghNum, thread.ThreadTS))
	} else {
		sb.WriteString("## Slack Thread\n")
		sb.WriteString(fmt.Sprintf("Target ChannelID: %s | ThreadTS: %s\n", thread.ChannelID, effectiveReplyThreadTS(thread)))
	}
	sb.WriteString(transcript)
	return sb.String()
}

func parseSynthesizedActions(
	nodeID string,
	rawJSON string,
	signals map[string]any,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
	outputMode string,
) ([]ProposedDraft, error) {
	mode := normalizeAgentOutputMode(outputMode)
	defaultConf := signalFloat(signals, "confidence", 0.82)
	defaultBlast := signalFloat(signals, "blast_radius", 1.0)
	replyTS := effectiveReplyThreadTS(thread)
	lastTS := effectiveReactionTS(thread, messages)
	isGH := isGitHubThread(thread)
	ghNum := githubThreadNumber(thread)
	ghRepo := githubThreadRepoFullName(thread)

	var env agentActionsEnvelope
	if err := json.Unmarshal([]byte(rawJSON), &env); err != nil {
		// Also accept a top-level JSON array `[ ... ]`.
		var arr []rawAgentAction
		if arrErr := json.Unmarshal([]byte(rawJSON), &arr); arrErr != nil {
			return nil, err
		}
		env.Actions = arr
	}

	if len(env.Actions) == 0 {
		if strings.TrimSpace(env.Reply) != "" {
			if isGH {
				if ghNum > 0 {
					env.Actions = append(env.Actions, rawAgentAction{
						Kind:  brainstore.ActionKindGitHubComment,
						Title: defaultActionTitle(brainstore.ActionKindGitHubComment, thread),
						Text:  strings.TrimSpace(env.Reply),
					})
				}
			} else {
				env.Actions = append(env.Actions, rawAgentAction{
					Kind:     "slack_reply",
					Title:    "Reply in Slack thread",
					Text:     strings.TrimSpace(env.Reply),
					Reaction: strings.TrimSpace(env.Reaction),
				})
			}
		} else if !isGH && strings.TrimSpace(env.Reaction) != "" {
			env.Actions = append(env.Actions, rawAgentAction{
				Kind:     "slack_reaction",
				Title:    "React on Slack thread",
				Reaction: strings.TrimSpace(env.Reaction),
			})
		}
		if strings.TrimSpace(env.MemoryFact) != "" {
			env.Actions = append(env.Actions, rawAgentAction{
				Kind:  "memory_fact",
				Title: "Save learned fact",
				Fact:  strings.TrimSpace(env.MemoryFact),
			})
		}
		if strings.TrimSpace(env.FollowupNote) != "" {
			env.Actions = append(env.Actions, rawAgentAction{
				Kind:  "followup_watch",
				Title: "Follow-up watch",
				Text:  strings.TrimSpace(env.FollowupNote),
			})
		}
		if env.ResolveItems {
			env.Actions = append(env.Actions, rawAgentAction{
				Kind:  "resolve_items",
				Title: "Resolve open thread items",
			})
		}
	}

	drafts := make([]ProposedDraft, 0, len(env.Actions))
	for _, a := range env.Actions {
		kind := normalizeActionKind(a.Kind)
		if kind == "" {
			continue
		}
		if isGH {
			switch kind {
			case "slack_reply":
				kind = brainstore.ActionKindGitHubComment
			case "slack_reaction", "slack_outreach":
				continue
			}
		}
		if mode == "reply_only" {
			if isGH {
				if kind != brainstore.ActionKindGitHubComment {
					continue
				}
			} else if kind != "slack_reply" {
				continue
			}
		}
		payload := make(map[string]any, len(a.Payload)+4)
		for k, v := range a.Payload {
			payload[k] = v
		}

		switch kind {
		case brainstore.ActionKindGitHubComment:
			txt := firstNonEmpty(
				cfgString(payload, "text", ""),
				cfgString(payload, "body", ""),
				cfgString(payload, "draft_text", ""),
				cfgString(payload, "message", ""),
				a.Text,
			)
			if txt == "" {
				continue
			}
			num := cfgInt(payload, "number", ghNum)
			if num <= 0 {
				continue
			}
			payload["text"] = txt
			payload["number"] = num
			if repo := firstNonEmpty(cfgString(payload, "repo", ""), cfgString(payload, "repo_full_name", ""), ghRepo); repo != "" {
				payload["repo"] = repo
			}

		case "slack_reply":
			txt := firstNonEmpty(cfgString(payload, "text", ""), cfgString(payload, "draft_text", ""), cfgString(payload, "message", ""), a.Text)
			if txt == "" {
				continue
			}
			payload["text"] = txt
			if rx := firstNonEmpty(cfgString(payload, "reaction", ""), cfgString(payload, "emoji", ""), a.Reaction); rx != "" {
				payload["reaction"] = rx
			}
			payload["channel_id"] = firstNonEmpty(cfgString(payload, "channel_id", ""), thread.ChannelID)
			payload["thread_ts"] = firstNonEmpty(cfgString(payload, "thread_ts", ""), replyTS)

		case "slack_reaction":
			rx := firstNonEmpty(cfgString(payload, "emoji", ""), cfgString(payload, "reaction", ""), a.Reaction, "eyes")
			payload["emoji"] = rx
			payload["reaction"] = rx
			payload["channel_id"] = firstNonEmpty(cfgString(payload, "channel_id", ""), thread.ChannelID)
			payload["timestamp"] = firstNonEmpty(cfgString(payload, "timestamp", ""), lastTS)

		case "slack_outreach":
			ch := firstNonEmpty(cfgString(payload, "channel", ""), cfgString(payload, "channel_id", ""), a.Channel, thread.ChannelID)
			txt := firstNonEmpty(cfgString(payload, "text", ""), cfgString(payload, "message", ""), a.Text)
			if txt == "" {
				continue
			}
			payload["channel"] = ch
			payload["text"] = txt

		case "memory_fact":
			fact := firstNonEmpty(cfgString(payload, "fact", ""), cfgString(payload, "text", ""), cfgString(payload, "content", ""), a.Fact, a.Text)
			if fact == "" {
				continue
			}
			payload["fact"] = fact
			payload["text"] = fact

		case "followup_watch":
			summary := firstNonEmpty(cfgString(payload, "summary", ""), cfgString(payload, "text", ""), cfgString(payload, "note", ""), a.Text, a.Title, "Follow up on promised update")
			payload["summary"] = summary
			payload["text"] = summary
			dueRaw := firstNonEmpty(cfgString(payload, "due_at", ""), a.DueAt)
			if dueRaw == "" {
				dueRaw = time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
			}
			payload["due_at"] = dueRaw

		case "resolve_items":
			reason := firstNonEmpty(cfgString(payload, "reason", ""), cfgString(payload, "summary", ""), cfgString(payload, "text", ""), a.Text, a.Rationale, "Resolved by latest thread messages")
			payload["reason"] = reason
			payload["text"] = reason

		case "organize":
			summary := firstNonEmpty(cfgString(payload, "summary", ""), cfgString(payload, "text", ""), cfgString(payload, "note", ""), a.Text, a.Title)
			if summary == "" {
				continue
			}
			payload["summary"] = summary
			payload["text"] = summary
		}

		conf := defaultConf
		if a.Confidence != nil && *a.Confidence > 0 {
			conf = *a.Confidence
		}
		blast := defaultBlast
		if a.BlastRadius != nil && *a.BlastRadius >= 0 {
			blast = *a.BlastRadius
		}

		var duePtr *time.Time
		if dueStr := cfgString(payload, "due_at", ""); dueStr != "" {
			if parsed, pErr := time.Parse(time.RFC3339, dueStr); pErr == nil {
				u := parsed.UTC()
				duePtr = &u
			}
		}

		title := strings.TrimSpace(a.Title)
		if title == "" {
			title = defaultActionTitle(kind, thread)
		}

		drafts = append(drafts, ProposedDraft{
			SourceNodeID: nodeID,
			Kind:         kind,
			Title:        title,
			Rationale:    strings.TrimSpace(a.Rationale),
			Confidence:   conf,
			BlastRadius:  blast,
			Payload:      payload,
			DueAt:        duePtr,
		})
	}
	return drafts, nil
}

// fallbackSynthesizeActions generates deterministic, natural engineering action drafts
// directly from System 1 signals and the thread transcript whenever local CLI/API
// harnesses are not yet installed/authenticated (ensuring dry-run simulation and
// unauthenticated dev setups work out of the box).
func fallbackSynthesizeActions(
	nodeID string,
	signals map[string]any,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
	outputMode string,
) []ProposedDraft {
	mode := normalizeAgentOutputMode(outputMode)
	conf := signalFloat(signals, "confidence", 0.80)
	blast := signalFloat(signals, "blast_radius", 1.0)
	resolvesOpen := signalFloat(signals, "resolves_open_item", 0)
	needsFollowup := signalFloat(signals, "needs_followup", 0)
	needsEngage := signalFloat(signals, "needs_engage", 0)
	needsAction := signalFloat(signals, "needs_action", 0)
	engageMode := strings.ToLower(signalString(signals, "engage_mode", ""))
	actionKind := strings.ToLower(signalString(signals, "action_kind", ""))

	lastIsSelf := latestMessageIsSelf(messages)
	lastText, lastAuthor := latestNonSelfMessage(thread, messages)
	isPT := looksPortuguese(lastText)
	replyTS := effectiveReplyThreadTS(thread)
	lastTS := effectiveReactionTS(thread, messages)
	isGH := isGitHubThread(thread)
	ghNum := githubThreadNumber(thread)
	ghRepo := githubThreadRepoFullName(thread)

	if mode == "reply_only" {
		if engageMode == "none" || lastIsSelf {
			return []ProposedDraft{}
		}
		if isGH {
			if ghNum <= 0 {
				return []ProposedDraft{}
			}
			commentText := buildFallbackReplyDraft(isPT, engageMode, actionKind, resolvesOpen, lastAuthor)
			payload := map[string]any{
				"text":   commentText,
				"number": ghNum,
			}
			if ghRepo != "" {
				payload["repo"] = ghRepo
			}
			return []ProposedDraft{{
				SourceNodeID: nodeID,
				Kind:         brainstore.ActionKindGitHubComment,
				Title:        defaultActionTitle(brainstore.ActionKindGitHubComment, thread),
				Rationale:    fmt.Sprintf("output_mode=reply_only, engage_mode=%s", firstNonEmpty(engageMode, "direct_reply")),
				Confidence:   conf,
				BlastRadius:  blast,
				Payload:      payload,
			}}
		}
		replyText := buildFallbackReplyDraft(isPT, engageMode, actionKind, resolvesOpen, lastAuthor)
		return []ProposedDraft{{
			SourceNodeID: nodeID,
			Kind:         "slack_reply",
			Title:        "Responder na thread do Slack",
			Rationale:    fmt.Sprintf("output_mode=reply_only, engage_mode=%s", firstNonEmpty(engageMode, "direct_reply")),
			Confidence:   conf,
			BlastRadius:  blast,
			Payload: map[string]any{
				"text":       replyText,
				"reaction":   "eyes",
				"channel_id": thread.ChannelID,
				"thread_ts":  replyTS,
			},
		}}
	}

	var drafts []ProposedDraft

	if resolvesOpen >= 0.65 {
		reason := "Latest thread messages confirm the issue is resolved."
		if isPT {
			reason = "Últimas mensagens da thread confirmam que a pendência foi resolvida."
		}
		drafts = append(drafts, ProposedDraft{
			SourceNodeID: nodeID,
			Kind:         "resolve_items",
			Title:        "Dar baixa nas pendências da thread",
			Rationale:    fmt.Sprintf("resolves_open_item=%.2f", resolvesOpen),
			Confidence:   conf,
			BlastRadius:  0.0,
			Payload: map[string]any{
				"reason": reason,
				"text":   reason,
			},
		})
	}

	// NOTE: We intentionally do NOT synthesize `memory_fact` actions in the heuristic fallback.
	// Extracting durable facts/decisions for learned_memory.md requires LLM synthesis; copying raw
	// Slack messages (questions, pings, fragments) creates noisy "Lembrar:" spam.

	if needsFollowup >= 0.55 {
		due := time.Now().UTC().Add(24 * time.Hour)
		summary := fmt.Sprintf("Follow up on update from %s: %s", firstNonEmpty(lastAuthor, "teammate"), summarizeSnippet(lastText, 110))
		if isPT {
			summary = fmt.Sprintf("Acompanhar retorno de %s: %s", firstNonEmpty(lastAuthor, "colega"), summarizeSnippet(lastText, 110))
		}
		watchPayload := map[string]any{
			"summary": summary,
			"text":    summary,
			"due_at":  due.Format(time.RFC3339),
		}
		if !isGH {
			watchPayload["reaction"] = "eyes"
		}
		drafts = append(drafts, ProposedDraft{
			SourceNodeID: nodeID,
			Kind:         "followup_watch",
			Title:        "Monitorar follow-up prometido",
			Rationale:    fmt.Sprintf("needs_followup=%.2f", needsFollowup),
			Confidence:   conf,
			BlastRadius:  0.2,
			DueAt:        &due,
			Payload:      watchPayload,
		})
	}

	if needsAction >= 0.50 {
		switch actionKind {
		case "outreach":
			if !isGH {
				ch := firstNonEmpty(thread.ChannelName, thread.ChannelID)
				if ch != "" && !strings.HasPrefix(ch, "#") && thread.ChannelKind != "dm" {
					ch = "#" + ch
				}
				msg := fmt.Sprintf("Alinhando próximo passo sobre: %s", summarizeSnippet(lastText, 110))
				if !isPT {
					msg = fmt.Sprintf("Syncing on next step regarding: %s", summarizeSnippet(lastText, 110))
				}
				drafts = append(drafts, ProposedDraft{
					SourceNodeID: nodeID,
					Kind:         "slack_outreach",
					Title:        "Alinhar outreach no Slack",
					Rationale:    "action_kind=outreach",
					Confidence:   conf,
					BlastRadius:  blast,
					Payload: map[string]any{
						"channel": ch,
						"text":    msg,
					},
				})
			}
		case "organize":
			summary := fmt.Sprintf("Estruturar item: %s", summarizeSnippet(lastText, 120))
			if !isPT {
				summary = fmt.Sprintf("Organize follow-up item: %s", summarizeSnippet(lastText, 120))
			}
			drafts = append(drafts, ProposedDraft{
				SourceNodeID: nodeID,
				Kind:         "organize",
				Title:        "Organizar tarefa estruturada",
				Rationale:    "action_kind=organize",
				Confidence:   conf,
				BlastRadius:  0.3,
				Payload: map[string]any{
					"summary": summary,
					"text":    summary,
				},
			})
		}
	}

	if !lastIsSelf && needsEngage >= 0.45 && engageMode != "none" {
		if isGH {
			if ghNum > 0 {
				commentText := buildFallbackReplyDraft(isPT, engageMode, actionKind, resolvesOpen, lastAuthor)
				payload := map[string]any{
					"text":   commentText,
					"number": ghNum,
				}
				if ghRepo != "" {
					payload["repo"] = ghRepo
				}
				drafts = append(drafts, ProposedDraft{
					SourceNodeID: nodeID,
					Kind:         brainstore.ActionKindGitHubComment,
					Title:        defaultActionTitle(brainstore.ActionKindGitHubComment, thread),
					Rationale:    fmt.Sprintf("engage_mode=%s, needs_engage=%.2f", firstNonEmpty(engageMode, "direct_reply"), needsEngage),
					Confidence:   conf,
					BlastRadius:  blast,
					Payload:      payload,
				})
			}
		} else if engageMode == "reaction_only" || (resolvesOpen >= 0.65 && engageMode == "") {
			emoji := "eyes"
			if resolvesOpen >= 0.65 {
				emoji = "white_check_mark"
			}
			drafts = append(drafts, ProposedDraft{
				SourceNodeID: nodeID,
				Kind:         "slack_reaction",
				Title:        "Reagir na thread do Slack",
				Rationale:    fmt.Sprintf("engage_mode=%s, needs_engage=%.2f", firstNonEmpty(engageMode, "reaction_only"), needsEngage),
				Confidence:   conf,
				BlastRadius:  0.3,
				Payload: map[string]any{
					"emoji":      emoji,
					"reaction":   emoji,
					"channel_id": thread.ChannelID,
					"timestamp":  lastTS,
				},
			})
		} else {
			replyText := buildFallbackReplyDraft(isPT, engageMode, actionKind, resolvesOpen, lastAuthor)
			drafts = append(drafts, ProposedDraft{
				SourceNodeID: nodeID,
				Kind:         "slack_reply",
				Title:        "Responder na thread do Slack",
				Rationale:    fmt.Sprintf("engage_mode=%s, needs_engage=%.2f", firstNonEmpty(engageMode, "direct_reply"), needsEngage),
				Confidence:   conf,
				BlastRadius:  blast,
				Payload: map[string]any{
					"text":       replyText,
					"reaction":   "eyes",
					"channel_id": thread.ChannelID,
					"thread_ts":  replyTS,
				},
			})
		}
	}

	// Ensure an activated agent node emits a lightweight ack when triggered by someone else.
	if len(drafts) == 0 && !lastIsSelf {
		if isGH {
			if ghNum > 0 {
				commentText := buildFallbackReplyDraft(isPT, engageMode, actionKind, resolvesOpen, lastAuthor)
				payload := map[string]any{
					"text":   commentText,
					"number": ghNum,
				}
				if ghRepo != "" {
					payload["repo"] = ghRepo
				}
				drafts = append(drafts, ProposedDraft{
					SourceNodeID: nodeID,
					Kind:         brainstore.ActionKindGitHubComment,
					Title:        defaultActionTitle(brainstore.ActionKindGitHubComment, thread),
					Rationale:    "Active GitHub branch fallback comment",
					Confidence:   conf,
					BlastRadius:  blast,
					Payload:      payload,
				})
			}
		} else {
			drafts = append(drafts, ProposedDraft{
				SourceNodeID: nodeID,
				Kind:         "slack_reaction",
				Title:        "Reagir com 👀 na thread",
				Rationale:    "Active branch fallback acknowledgement",
				Confidence:   conf,
				BlastRadius:  0.2,
				Payload: map[string]any{
					"emoji":      "eyes",
					"reaction":   "eyes",
					"channel_id": thread.ChannelID,
					"timestamp":  lastTS,
				},
			})
		}
	}

	return drafts
}

func synthesizeWorkspaceDraft(
	ctx context.Context,
	node workspace.NodeSpec,
	wsMgr *workspace.Manager,
	runner *agents.Runner,
	projects []ProjectSummary,
	existingWS *brainstore.ThreadWorkspace,
	contextBlock string,
	transcript string,
	signals map[string]any,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
) (ProposedDraft, string, error) {
	cfgProjSlug := cfgString(node.Config, "project_slug", "auto")
	runMode := strings.ToLower(cfgString(node.Config, "run_mode", "agent_run"))
	if runMode != "environment_only" {
		runMode = "agent_run"
	}
	cliAdapter := cfgString(node.Config, "cli_adapter", "claude")
	reuseWS := cfgBool(node.Config, "reuse_thread_workspace", true)
	execPolicy := strings.ToLower(cfgString(node.Config, "execution_policy", ""))
	agentID := cfgString(node.Config, "agent_id", "planner")

	conf := signalFloat(signals, "confidence", 0.84)
	blast := signalFloat(signals, "blast_radius", 1.0)

	explicitRepo := ExtractExplicitRepoForThread(thread, messages, transcript)
	resolvedSlug := strings.TrimSpace(cfgProjSlug)
	if strings.EqualFold(resolvedSlug, "auto") || resolvedSlug == "" {
		if existingWS != nil && reuseWS && strings.TrimSpace(existingWS.ProjectSlug) != "" {
			resolvedSlug = strings.TrimSpace(existingWS.ProjectSlug)
		} else {
			resolvedSlug = matchProjectHeuristically(projects, thread, transcript)
		}
	}

	lastText, lastAuthor := latestNonSelfMessage(thread, messages)
	ghRepo := githubThreadRepoFullName(thread)
	repoFull := firstNonEmpty(ghRepo, explicitRepo)
	defaultTitle := fmt.Sprintf("Investigate %s: %s", firstNonEmpty(thread.ChannelName, thread.ChannelID, "Slack thread"), summarizeSnippet(lastText, 56))
	if isGitHubThread(thread) {
		if thread.GitHub != nil && thread.GitHub.Number > 0 {
			defaultTitle = fmt.Sprintf("Resolve %s #%d: %s", firstNonEmpty(ghRepo, "GitHub"), thread.GitHub.Number, summarizeSnippet(firstNonEmpty(thread.GitHub.Title, lastText), 56))
		} else if thread.GitHub != nil && strings.TrimSpace(thread.GitHub.HeadBranch) != "" {
			defaultTitle = fmt.Sprintf("Fix %s (%s): %s", strings.TrimSpace(thread.GitHub.HeadBranch), firstNonEmpty(ghRepo, "GitHub"), summarizeSnippet(lastText, 48))
		} else {
			defaultTitle = fmt.Sprintf("Investigate %s: %s", firstNonEmpty(ghRepo, thread.ChannelName, "GitHub"), summarizeSnippet(lastText, 56))
		}
	}
	defaultPrompt := buildFallbackWorkspacePrompt(thread, lastAuthor, transcript)
	providerUsed := "heuristic_planner"

	// Try System 2 planner agent if configured and available.
	if runner != nil && wsMgr != nil && agentID != "" {
		if agentSpec, err := wsMgr.GetAgent(agentID); err == nil && agentSpec != nil {
			planPrompt := buildWorkspacePlannerPrompt(cfgProjSlug, projects, existingWS, contextBlock, transcript, signals, thread)
			sysPrompt := buildSystemPromptWithAgentDocs(wsMgr, *agentSpec, nil)
			var parsed workspacePlanJSON
			_, execErr := runner.ExecuteJSON(ctx, agents.ExecuteRequest{
				Harness:      agentSpec.Harness,
				Model:        agentSpec.Model,
				Workdir:      effectiveAgentWorkdir(agentSpec.Workdir),
				MaxTurns:     maxInt(agentSpec.MaxTurns, 2),
				Timeout:      time.Duration(maxInt(agentSpec.TimeoutSec, 90)) * time.Second,
				SystemPrompt: sysPrompt,
				UserPrompt:   planPrompt,
			}, &parsed)
			if execErr == nil {
				providerUsed = agentSpec.ID + ":" + agents.NormalizeHarness(agentSpec.Harness)
				candSlug := strings.TrimSpace(parsed.ProjectSlug)
				if (strings.EqualFold(cfgProjSlug, "auto") || cfgProjSlug == "") &&
					candSlug != "" &&
					!strings.EqualFold(candSlug, "auto") &&
					!projectMismatchesExplicitRepo(projects, candSlug, repoFull) {
					resolvedSlug = candSlug
				}
				if strings.TrimSpace(parsed.Title) != "" {
					defaultTitle = strings.TrimSpace(parsed.Title)
				}
				if strings.TrimSpace(parsed.Prompt) != "" {
					defaultPrompt = strings.TrimSpace(parsed.Prompt)
				}
				if strings.TrimSpace(parsed.CLIAdapter) != "" && cfgString(node.Config, "cli_adapter", "") == "" {
					cliAdapter = strings.TrimSpace(parsed.CLIAdapter)
				}
				if parsed.Confidence != nil && *parsed.Confidence > 0 {
					conf = *parsed.Confidence
				}
			} else if !isRecoverableAgentUnavailable(execErr) {
				// Even on unexpected CLI failure, degrade gracefully so simulation / oversee still gets a usable workspace draft.
				providerUsed = "fallback_after_error"
			}
		}
	}

	if resolvedSlug == "" || strings.EqualFold(resolvedSlug, "auto") {
		if repoFull != "" {
			resolvedSlug = MatchProjectByRepo(projects, repoFull)
		} else if len(projects) == 1 {
			resolvedSlug = firstNonEmpty(projects[0].Slug, projects[0].ID)
		} else {
			resolvedSlug = ""
		}
	}

	payload := map[string]any{
		"project_slug":           resolvedSlug,
		"title":                  defaultTitle,
		"prompt":                 defaultPrompt,
		"cli_adapter":            cliAdapter,
		"run_mode":               runMode,
		"reuse_thread_workspace": reuseWS,
	}
	if repoFull != "" {
		payload["repo_url"] = "https://github.com/" + repoFull + ".git"
	}
	if thread.GitHub != nil {
		if hb := strings.TrimSpace(thread.GitHub.HeadBranch); hb != "" {
			payload["branch"] = hb
		}
		if isGitHubPRThread(thread) {
			if prLink := firstNonEmpty(strings.TrimSpace(thread.GitHub.HTMLURL), strings.TrimSpace(thread.Permalink)); prLink != "" {
				payload["pr_url"] = prLink
			}
			if prNum := githubThreadNumber(thread); prNum > 0 {
				payload["fetch_ref"] = fmt.Sprintf("refs/pull/%d/head", prNum)
			}
			if headURL := githubPRHeadRepoURL(thread.GitHub); headURL != "" {
				payload["head_repo_url"] = headURL
			}
			if hsha := strings.TrimSpace(thread.GitHub.HeadSHA); hsha != "" {
				payload["head_sha"] = hsha
			}
		}
	}
	if existingWS != nil && reuseWS && existingWS.EnvironmentID != "" {
		payload["existing_environment_id"] = existingWS.EnvironmentID
		if existingWS.LastRunID != "" {
			payload["existing_run_id"] = existingWS.LastRunID
		}
	}

	targetLabel := firstNonEmpty(resolvedSlug, repoFull, "auto")
	actionTitle := fmt.Sprintf("Workspace %s (%s)", targetLabel, cliAdapter)
	if existingWS != nil && reuseWS && existingWS.EnvironmentID != "" {
		actionTitle = fmt.Sprintf("Follow-up em workspace %s (%s)", targetLabel, existingWS.EnvironmentID)
	}

	return ProposedDraft{
		SourceNodeID:   node.ID,
		Kind:           "litchi_workspace",
		ExplicitPolicy: execPolicy,
		Title:          actionTitle,
		Rationale:      fmt.Sprintf("Synthesized via %s (run_mode=%s, reuse=%v)", providerUsed, runMode, reuseWS),
		Confidence:     conf,
		BlastRadius:    blast,
		Payload:        payload,
	}, providerUsed, nil
}

func buildWorkspacePlannerPrompt(
	cfgProjSlug string,
	projects []ProjectSummary,
	existingWS *brainstore.ThreadWorkspace,
	contextBlock string,
	transcript string,
	signals map[string]any,
	thread brainstore.IncomingThread,
) string {
	projJSON, _ := json.MarshalIndent(projects, "", "  ")
	sigJSON, _ := json.MarshalIndent(signals, "", "  ")
	var sb strings.Builder
	sb.WriteString("Prepare a concrete 1:1 Open Litchi engineering workspace launch/follow-up plan in JSON ONLY.\n")
	sb.WriteString("Required JSON format:\n")
	sb.WriteString("{\n  \"project_slug\": \"slug\",\n  \"title\": \"Concise engineering task title\",\n  \"prompt\": \"Detailed investigation/implementation prompt with reproduction context & verification steps\",\n  \"confidence\": 0.88\n}\n\n")
	if isGitHubThread(thread) && thread.GitHub != nil {
		repoFull := githubThreadRepoFullName(thread)
		sb.WriteString("## GitHub PR / Branch Target\n")
		sb.WriteString(fmt.Sprintf("Repository: %s | SubjectType: %s | Number: %d | HeadBranch: %s | BaseBranch: %s | CIStatus: %s | ReviewDecision: %s\n",
			firstNonEmpty(repoFull, thread.ChannelID),
			thread.GitHub.SubjectType,
			thread.GitHub.Number,
			thread.GitHub.HeadBranch,
			thread.GitHub.BaseBranch,
			thread.GitHub.CIStatus,
			thread.GitHub.ReviewDecision,
		))
		sb.WriteString("Select the project matching this repository (`owner/repo`) if registered, and instruct the coding agent in the checked-out branch (`HeadBranch`) to address the review feedback or failing CI checks, run tests locally, and commit/push the fix.\n\n")
	}
	if !strings.EqualFold(cfgProjSlug, "auto") && cfgProjSlug != "" {
		sb.WriteString(fmt.Sprintf("Fixed project_slug: %q\n\n", cfgProjSlug))
	}
	if existingWS != nil && existingWS.EnvironmentID != "" {
		sb.WriteString(fmt.Sprintf("Existing 1:1 Thread Workspace: project_slug=%q environment_id=%q last_run_id=%q\n\n",
			existingWS.ProjectSlug, existingWS.EnvironmentID, existingWS.LastRunID))
	}
	sb.WriteString("## Registered Open Litchi Projects\n")
	sb.WriteString(string(projJSON))
	sb.WriteString("\n\n")
	if strings.TrimSpace(contextBlock) != "" {
		sb.WriteString("## Operator Context\n")
		sb.WriteString(strings.TrimSpace(contextBlock))
		sb.WriteString("\n\n")
	}
	sb.WriteString("## System 1 Signals\n")
	sb.WriteString(string(sigJSON))
	sb.WriteString("\n\n")
	if isGitHubThread(thread) {
		sb.WriteString("## GitHub Thread\n")
	} else {
		sb.WriteString("## Slack Thread\n")
	}
	sb.WriteString(transcript)
	return sb.String()
}

func buildSystemPromptWithAgentDocs(wsMgr *workspace.Manager, spec workspace.AgentSpec, extraFiles []string) string {
	var sb strings.Builder
	if strings.TrimSpace(spec.SystemPrompt) != "" {
		sb.WriteString(strings.TrimSpace(spec.SystemPrompt))
		sb.WriteString("\n\n")
	}
	if wsMgr == nil {
		return strings.TrimSpace(sb.String())
	}
	seen := make(map[string]struct{})
	allFiles := append(append([]string(nil), spec.ContextFiles...), extraFiles...)
	for _, fname := range allFiles {
		fname = strings.TrimSpace(fname)
		if fname == "" {
			continue
		}
		if _, dup := seen[fname]; dup {
			continue
		}
		seen[fname] = struct{}{}
		if doc, err := wsMgr.GetContextDoc(fname); err == nil && doc != nil && strings.TrimSpace(doc.Content) != "" {
			sb.WriteString(fmt.Sprintf("### %s\n%s\n\n", doc.Filename, strings.TrimSpace(doc.Content)))
		}
	}
	return strings.TrimSpace(sb.String())
}

func isRecoverableAgentUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, agents.ErrHarnessNotInstalled) ||
		errors.Is(err, agents.ErrMissingCredentials)
}

// ResolveProjectSlugForThread matches an incoming GitHub PR/Issue/Branch or Slack thread
// against registered Layer 1 Open Litchi projects using repository owner/repo and transcript heuristics.
func ResolveProjectSlugForThread(
	projects []ProjectSummary,
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
) string {
	if len(projects) == 0 {
		return ""
	}
	transcript := formatThreadTranscript(thread, messages, 25)
	return matchProjectHeuristically(projects, thread, transcript)
}

// DefaultWorkspaceTitleForThread builds a concise workspace/run title for a GitHub or Slack thread.
func DefaultWorkspaceTitleForThread(
	thread brainstore.IncomingThread,
	messages []brainstore.ThreadMessage,
) string {
	lastText, _ := latestNonSelfMessage(thread, messages)
	ghRepo := githubThreadRepoFullName(thread)
	if isGitHubThread(thread) {
		if thread.GitHub != nil && thread.GitHub.Number > 0 {
			return fmt.Sprintf("Resolve %s #%d: %s", firstNonEmpty(ghRepo, "GitHub"), thread.GitHub.Number, summarizeSnippet(firstNonEmpty(thread.GitHub.Title, lastText), 56))
		}
		if thread.GitHub != nil && strings.TrimSpace(thread.GitHub.HeadBranch) != "" {
			return fmt.Sprintf("Fix %s (%s): %s", strings.TrimSpace(thread.GitHub.HeadBranch), firstNonEmpty(ghRepo, "GitHub"), summarizeSnippet(lastText, 48))
		}
		return fmt.Sprintf("Investigate %s: %s", firstNonEmpty(ghRepo, thread.ChannelName, "GitHub"), summarizeSnippet(lastText, 56))
	}
	return fmt.Sprintf("Investigate %s: %s", firstNonEmpty(thread.ChannelName, thread.ChannelID, "Slack thread"), summarizeSnippet(lastText, 56))
}

func matchProjectHeuristically(projects []ProjectSummary, thread brainstore.IncomingThread, transcript string) string {
	if len(projects) == 0 {
		return ""
	}
	lower := strings.ToLower(transcript)
	explicitRepo := strings.ToLower(extractExplicitRepoFromTranscript(thread, transcript))

	// When the thread targets an explicit GitHub repository (via GitHubThreadMeta or an
	// explicit github.com/owner/repo URL), ONLY match registered projects that own that
	// repository; never fall back to an unrelated project or projects[0].
	if explicitRepo != "" {
		bestSlug := ""
		bestScore := 0
		for _, p := range projects {
			if !projectMatchesOwnerRepo(p, explicitRepo) {
				continue
			}
			score := 15
			slug := strings.ToLower(strings.TrimSpace(p.Slug))
			name := strings.ToLower(strings.TrimSpace(p.Name))
			if slug != "" && strings.Contains(lower, slug) {
				score += 5
			}
			if name != "" && strings.Contains(lower, name) {
				score += 4
			}
			if score > bestScore {
				bestScore = score
				bestSlug = firstNonEmpty(p.Slug, p.ID)
			}
		}
		return bestSlug
	}

	bestSlug := ""
	bestScore := 0
	for _, p := range projects {
		score := 0
		slug := strings.ToLower(strings.TrimSpace(p.Slug))
		name := strings.ToLower(strings.TrimSpace(p.Name))
		if slug != "" && strings.Contains(lower, slug) {
			score += 5
		}
		if name != "" && strings.Contains(lower, name) {
			score += 4
		}
		for _, part := range strings.FieldsFunc(slug+" "+name, func(r rune) bool {
			return r == '-' || r == '_' || r == ' ' || r == '/'
		}) {
			if len(part) >= 4 && strings.Contains(lower, part) {
				score += 2
			}
		}

		candidateURLs := make([]string, 0, len(p.RepoURLs)+1)
		if strings.TrimSpace(p.RepoURL) != "" {
			candidateURLs = append(candidateURLs, p.RepoURL)
		}
		candidateURLs = append(candidateURLs, p.RepoURLs...)

		seenRepoNames := make(map[string]struct{}, len(candidateURLs))
		for _, u := range candidateURLs {
			uLower := strings.ToLower(strings.TrimSpace(u))
			if idx := strings.LastIndex(uLower, "/"); idx >= 0 {
				repoName := strings.TrimSuffix(uLower[idx+1:], ".git")
				if _, dup := seenRepoNames[repoName]; !dup {
					seenRepoNames[repoName] = struct{}{}
					if len(repoName) >= 3 && strings.Contains(lower, repoName) {
						score += 4
					}
				}
			}
		}
		if score > bestScore {
			bestScore = score
			bestSlug = firstNonEmpty(p.Slug, p.ID)
		}
	}
	if bestSlug != "" {
		return bestSlug
	}
	if len(projects) == 1 {
		return firstNonEmpty(projects[0].Slug, projects[0].ID)
	}
	return ""
}

func buildFallbackWorkspacePrompt(thread brainstore.IncomingThread, lastAuthor, transcript string) string {
	var sb strings.Builder
	if isGitHubThread(thread) {
		repoFull := firstNonEmpty(githubThreadRepoFullName(thread), thread.ChannelID, thread.ChannelName, "repository")
		headBranch := ""
		baseBranch := ""
		if thread.GitHub != nil {
			headBranch = strings.TrimSpace(thread.GitHub.HeadBranch)
			baseBranch = strings.TrimSpace(thread.GitHub.BaseBranch)
		}
		if thread.GitHub != nil && thread.GitHub.Number > 0 {
			sb.WriteString(fmt.Sprintf("Resolve the GitHub %s feedback / CI failure on %s #%d (%s)",
				firstNonEmpty(thread.GitHub.SubjectType, "Pull Request"),
				repoFull,
				thread.GitHub.Number,
				firstNonEmpty(thread.GitHub.Title, "PR"),
			))
		} else if headBranch != "" {
			sb.WriteString(fmt.Sprintf("Investigate and fix the GitHub branch / CI issue on %s (branch `%s`)", repoFull, headBranch))
		} else {
			sb.WriteString(fmt.Sprintf("Investigate and address the GitHub issue on %s", repoFull))
		}
		if lastAuthor != "" {
			sb.WriteString(fmt.Sprintf(", latest activity by %s", lastAuthor))
		}
		sb.WriteString(".\n\n")
		if headBranch != "" {
			if baseBranch != "" {
				sb.WriteString(fmt.Sprintf("Checked-out branch: `%s` (base: `%s`)\n\n", headBranch, baseBranch))
			} else {
				sb.WriteString(fmt.Sprintf("Checked-out branch: `%s`\n\n", headBranch))
			}
		}
		sb.WriteString("Steps:\n")
		if headBranch != "" {
			sb.WriteString(fmt.Sprintf("1. Inspect the checked-out branch (`%s`) and review the inline code review feedback, requested changes, or failing CI checks in the transcript below.\n", headBranch))
		} else {
			sb.WriteString("1. Inspect the repository code paths and review the feedback or failing CI checks in the transcript below.\n")
		}
		sb.WriteString("2. Implement a minimal, surgical, well-tested fix addressing every review comment or failing CI check.\n")
		sb.WriteString("3. Run the relevant build, lint, and unit/integration test suite locally to verify everything passes.\n")
		if headBranch != "" {
			sb.WriteString(fmt.Sprintf("4. Commit and push the fix to `%s` and summarize what was resolved.\n\n", headBranch))
		} else {
			sb.WriteString("4. Commit the fix and summarize what was resolved.\n\n")
		}
		sb.WriteString(transcript)
		return sb.String()
	}

	ch := firstNonEmpty(thread.ChannelName, thread.ChannelID, thread.ChannelKind)
	sb.WriteString(fmt.Sprintf("Investigate and address the engineering issue reported in Slack (%s", ch))
	if lastAuthor != "" {
		sb.WriteString(fmt.Sprintf(", latest message by %s", lastAuthor))
	}
	sb.WriteString(").\n\n")
	sb.WriteString("Steps:\n")
	sb.WriteString("1. Reproduce or locate the relevant code paths and recent changes.\n")
	sb.WriteString("2. Implement a minimal, well-tested fix (or prepare root-cause findings if read-only investigation is warranted).\n")
	sb.WriteString("3. Run the relevant test suite and summarize findings clearly.\n\n")
	sb.WriteString(transcript)
	return sb.String()
}

func buildFallbackReplyDraft(isPT bool, engageMode, actionKind string, resolvesOpen float64, lastAuthor string) string {
	prefix := ""
	if lastAuthor != "" {
		first := strings.Fields(lastAuthor)[0]
		if first != "" {
			prefix = first + ", "
		}
	}
	if resolvesOpen >= 0.65 {
		if isPT {
			return "Boa, obrigado pela atualização! Dando baixa por aqui."
		}
		return "Awesome, thanks for the update! Marking this resolved on my side."
	}
	if engageMode == "ack_and_work" || actionKind == "engineering" || actionKind == "investigate" {
		if isPT {
			return prefix + "olhando isso agora por aqui — já volto na thread com o diagnóstico."
		}
		return prefix + "looking into this right now — I'll follow up here with findings shortly."
	}
	if isPT {
		return prefix + "recebido por aqui! Vou validar os detalhes e te confirmo em seguida."
	}
	return prefix + "on my radar! Let me double-check the details and confirm shortly."
}

func normalizeActionKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "slack_reply", "reply":
		return "slack_reply"
	case "slack_reaction", "reaction", "emoji":
		return "slack_reaction"
	case "slack_outreach", "outreach":
		return "slack_outreach"
	case "github_comment", "pr_comment", "gh_comment":
		return brainstore.ActionKindGitHubComment
	case "memory_fact", "memory", "remember", "fact":
		return "memory_fact"
	case "litchi_workspace", "workspace":
		return "litchi_workspace"
	case "followup_watch", "followup", "follow_up", "watch":
		return "followup_watch"
	case "resolve_items", "resolve":
		return "resolve_items"
	case "organize", "task", "note":
		return "organize"
	default:
		return ""
	}
}

func defaultActionTitle(kind string, thread brainstore.IncomingThread) string {
	ch := firstNonEmpty(thread.ChannelName, thread.ChannelID, "Slack")
	switch kind {
	case "slack_reply":
		return "Responder em " + ch
	case "slack_reaction":
		return "Reagir em " + ch
	case "slack_outreach":
		return "Enviar outreach no Slack"
	case brainstore.ActionKindGitHubComment:
		repo := firstNonEmpty(githubThreadRepoFullName(thread), thread.ChannelName, thread.ChannelID, "GitHub")
		if num := githubThreadNumber(thread); num > 0 {
			return fmt.Sprintf("Comment on %s #%d", repo, num)
		}
		return "Comment on " + repo
	case "memory_fact":
		return "Salvar aprendizado em learned_memory.md"
	case "litchi_workspace":
		return "Abrir workspace Open Litchi"
	case "followup_watch":
		return "Monitorar follow-up"
	case "resolve_items":
		return "Dar baixa nas pendências abertas"
	default:
		return "Organizar ação (" + ch + ")"
	}
}

func effectiveReplyThreadTS(thread brainstore.IncomingThread) string {
	if !thread.IsActualThread && (thread.ChannelKind == "dm" || thread.ChannelKind == "im") {
		// Unthreaded top-level DM burst replies directly in the DM channel without forcing a subthread,
		// unless ThreadTS explicitly points to an actual thread.
		return ""
	}
	return firstNonEmpty(thread.ThreadTS, thread.FirstMessageTS, thread.LastMessageTS)
}

func effectiveReactionTS(thread brainstore.IncomingThread, messages []brainstore.ThreadMessage) string {
	if len(messages) > 0 {
		if ts := strings.TrimSpace(messages[len(messages)-1].MessageTS); ts != "" {
			return ts
		}
	}
	return firstNonEmpty(thread.LastMessageTS, thread.ThreadTS, thread.FirstMessageTS)
}

func latestMessageIsSelf(messages []brainstore.ThreadMessage) bool {
	if len(messages) == 0 {
		return false
	}
	return messages[len(messages)-1].IsSelf
}

func latestNonSelfMessage(thread brainstore.IncomingThread, messages []brainstore.ThreadMessage) (text string, author string) {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if !m.IsSelf {
			t := strings.TrimSpace(firstNonEmpty(m.RenderedText, m.RawText))
			if t != "" {
				return t, firstNonEmpty(m.AuthorName, m.AuthorID)
			}
		}
	}
	if len(messages) > 0 {
		last := messages[len(messages)-1]
		return strings.TrimSpace(firstNonEmpty(last.RenderedText, last.RawText)), firstNonEmpty(last.AuthorName, last.AuthorID)
	}
	return strings.TrimSpace(thread.PreviewText), firstNonEmpty(thread.LastAuthorName, thread.LastAuthorID)
}

func looksPortuguese(text string) bool {
	lower := " " + strings.ToLower(text) + " "
	ptMarkers := []string{
		" não ", " nao ", " que ", " para ", " com ", " está ", " esta ",
		" você ", " voce ", " gente ", " pode ", " erro ", " produção ", " producao ",
		" conseguem ", " obrigado ", " valeu ", " amanhã ", " resolvido ",
	}
	hits := 0
	for _, m := range ptMarkers {
		if strings.Contains(lower, m) {
			hits++
		}
	}
	return hits >= 1 || strings.ContainsAny(lower, "ãõçáéíóúêô")
}

func summarizeSnippet(text string, maxRunes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if clean == "" {
		return "(empty message)"
	}
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes]) + "…"
}

func signalFloat(signals map[string]any, key string, fallback float64) float64 {
	if signals == nil {
		return fallback
	}
	if f, ok := toFloat64(signals[key]); ok {
		return f
	}
	return fallback
}

func signalString(signals map[string]any, key, fallback string) string {
	if signals == nil {
		return fallback
	}
	raw, ok := signals[key]
	if !ok || raw == nil {
		return fallback
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if s == "" {
		return fallback
	}
	return s
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func effectiveAgentWorkdir(raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	return os.TempDir()
}
