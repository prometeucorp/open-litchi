package circuit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

func formatThreadTranscript(thread brainstore.IncomingThread, messages []brainstore.ThreadMessage, maxMessages int) string {
	if maxMessages <= 0 {
		maxMessages = 25
	}
	slice := messages
	if len(slice) > maxMessages {
		slice = slice[len(slice)-maxMessages:]
	}

	var sb strings.Builder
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
	var sb strings.Builder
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

	if strings.TrimSpace(contextBlock) != "" {
		sb.WriteString("## Operator Context\n")
		sb.WriteString(strings.TrimSpace(contextBlock))
		sb.WriteString("\n\n")
	}
	sb.WriteString("## System 1 Signals\n")
	sb.WriteString(string(sigJSON))
	sb.WriteString("\n\n")
	sb.WriteString("## Slack Thread\n")
	sb.WriteString(fmt.Sprintf("Target ChannelID: %s | ThreadTS: %s\n", thread.ChannelID, effectiveReplyThreadTS(thread)))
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
			env.Actions = append(env.Actions, rawAgentAction{
				Kind:     "slack_reply",
				Title:    "Reply in Slack thread",
				Text:     strings.TrimSpace(env.Reply),
				Reaction: strings.TrimSpace(env.Reaction),
			})
		} else if strings.TrimSpace(env.Reaction) != "" {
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
		if mode == "reply_only" && kind != "slack_reply" {
			continue
		}
		payload := make(map[string]any, len(a.Payload)+4)
		for k, v := range a.Payload {
			payload[k] = v
		}

		switch kind {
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

	if mode == "reply_only" {
		if engageMode == "none" || lastIsSelf {
			return []ProposedDraft{}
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
		drafts = append(drafts, ProposedDraft{
			SourceNodeID: nodeID,
			Kind:         "followup_watch",
			Title:        "Monitorar follow-up prometido",
			Rationale:    fmt.Sprintf("needs_followup=%.2f", needsFollowup),
			Confidence:   conf,
			BlastRadius:  0.2,
			DueAt:        &due,
			Payload: map[string]any{
				"summary":  summary,
				"text":     summary,
				"due_at":   due.Format(time.RFC3339),
				"reaction": "eyes",
			},
		})
	}

	if needsAction >= 0.50 {
		switch actionKind {
		case "outreach":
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
		if engageMode == "reaction_only" || (resolvesOpen >= 0.65 && engageMode == "") {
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

	resolvedSlug := cfgProjSlug
	if strings.EqualFold(resolvedSlug, "auto") || resolvedSlug == "" {
		if existingWS != nil && reuseWS && strings.TrimSpace(existingWS.ProjectSlug) != "" {
			resolvedSlug = existingWS.ProjectSlug
		} else {
			resolvedSlug = matchProjectHeuristically(projects, transcript)
		}
	}

	lastText, lastAuthor := latestNonSelfMessage(thread, messages)
	defaultTitle := fmt.Sprintf("Investigate %s: %s", firstNonEmpty(thread.ChannelName, thread.ChannelID, "Slack thread"), summarizeSnippet(lastText, 56))
	defaultPrompt := buildFallbackWorkspacePrompt(thread, lastAuthor, transcript)
	providerUsed := "heuristic_planner"

	// Try System 2 planner agent if configured and available.
	if runner != nil && wsMgr != nil && agentID != "" {
		if agentSpec, err := wsMgr.GetAgent(agentID); err == nil && agentSpec != nil {
			planPrompt := buildWorkspacePlannerPrompt(cfgProjSlug, projects, existingWS, contextBlock, transcript, signals)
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
				if (strings.EqualFold(cfgProjSlug, "auto") || cfgProjSlug == "") && strings.TrimSpace(parsed.ProjectSlug) != "" {
					resolvedSlug = strings.TrimSpace(parsed.ProjectSlug)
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
		if len(projects) > 0 {
			resolvedSlug = firstNonEmpty(projects[0].Slug, projects[0].ID)
		} else {
			resolvedSlug = "default"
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
	if existingWS != nil && reuseWS && existingWS.EnvironmentID != "" {
		payload["existing_environment_id"] = existingWS.EnvironmentID
		if existingWS.LastRunID != "" {
			payload["existing_run_id"] = existingWS.LastRunID
		}
	}

	actionTitle := fmt.Sprintf("Workspace %s (%s)", resolvedSlug, cliAdapter)
	if existingWS != nil && reuseWS && existingWS.EnvironmentID != "" {
		actionTitle = fmt.Sprintf("Follow-up em workspace %s (%s)", resolvedSlug, existingWS.EnvironmentID)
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
) string {
	projJSON, _ := json.MarshalIndent(projects, "", "  ")
	sigJSON, _ := json.MarshalIndent(signals, "", "  ")
	var sb strings.Builder
	sb.WriteString("Prepare a concrete 1:1 Open Litchi engineering workspace launch/follow-up plan in JSON ONLY.\n")
	sb.WriteString("Required JSON format:\n")
	sb.WriteString("{\n  \"project_slug\": \"slug\",\n  \"title\": \"Concise engineering task title\",\n  \"prompt\": \"Detailed investigation/implementation prompt with reproduction context & verification steps\",\n  \"confidence\": 0.88\n}\n\n")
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
	sb.WriteString("## Slack Thread\n")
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

func matchProjectHeuristically(projects []ProjectSummary, transcript string) string {
	if len(projects) == 0 {
		return ""
	}
	lower := strings.ToLower(transcript)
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
		for _, u := range p.RepoURLs {
			uLower := strings.ToLower(u)
			if idx := strings.LastIndex(uLower, "/"); idx >= 0 {
				repoName := strings.TrimSuffix(uLower[idx+1:], ".git")
				if len(repoName) >= 3 && strings.Contains(lower, repoName) {
					score += 4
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
	return firstNonEmpty(projects[0].Slug, projects[0].ID)
}

func buildFallbackWorkspacePrompt(thread brainstore.IncomingThread, lastAuthor, transcript string) string {
	ch := firstNonEmpty(thread.ChannelName, thread.ChannelID, thread.ChannelKind)
	var sb strings.Builder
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
