package circuit

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

var (
	// ErrCycleDetected is returned when a flow specification contains a directed cycle.
	ErrCycleDetected = errors.New("circuit flow contains a cycle")
	// ErrInvalidFlow is returned when a flow has invalid node types, duplicate IDs, or dangling edges.
	ErrInvalidFlow = errors.New("invalid circuit flow specification")
)

// DAGPlan holds a validated circuit graph decomposed into parallelizable topological waves.
type DAGPlan struct {
	NodesByID map[string]workspace.NodeSpec
	Incoming  map[string][]workspace.EdgeSpec
	Outgoing  map[string][]workspace.EdgeSpec
	Waves     [][]workspace.NodeSpec
}

// ValidateDAG validates node IDs, node types, edge endpoints, and acyclicity,
// returning a topological wave execution plan (Kahn's algorithm) where nodes in
// the same wave have zero dependencies on one another and can execute concurrently.
func ValidateDAG(flow workspace.FlowSpec) (*DAGPlan, error) {
	if len(flow.Nodes) == 0 {
		return nil, fmt.Errorf("%w: flow %q has no nodes", ErrInvalidFlow, flow.ID)
	}

	nodesByID := make(map[string]workspace.NodeSpec, len(flow.Nodes))
	nodeOrder := make([]string, 0, len(flow.Nodes))
	inDegree := make(map[string]int, len(flow.Nodes))
	incoming := make(map[string][]workspace.EdgeSpec, len(flow.Nodes))
	outgoing := make(map[string][]workspace.EdgeSpec, len(flow.Nodes))

	for _, n := range flow.Nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return nil, fmt.Errorf("%w: node with empty id", ErrInvalidFlow)
		}
		if _, dup := nodesByID[id]; dup {
			return nil, fmt.Errorf("%w: duplicate node id %q", ErrInvalidFlow, id)
		}
		if !workspace.IsValidNodeType(n.Type) {
			return nil, fmt.Errorf("%w: node %q has unsupported type %q", ErrInvalidFlow, id, n.Type)
		}
		n.ID = id
		n.Type = strings.TrimSpace(n.Type)
		nodesByID[id] = n
		nodeOrder = append(nodeOrder, id)
		inDegree[id] = 0
	}

	for idx, e := range flow.Edges {
		from := strings.TrimSpace(e.From)
		to := strings.TrimSpace(e.To)
		if from == "" || to == "" {
			return nil, fmt.Errorf("%w: edge #%d has empty endpoint (%q -> %q)", ErrInvalidFlow, idx, from, to)
		}
		if _, ok := nodesByID[from]; !ok {
			return nil, fmt.Errorf("%w: edge %q references unknown source node %q", ErrInvalidFlow, e.ID, from)
		}
		if _, ok := nodesByID[to]; !ok {
			return nil, fmt.Errorf("%w: edge %q references unknown target node %q", ErrInvalidFlow, e.ID, to)
		}
		if from == to {
			return nil, fmt.Errorf("%w: self-loop on node %q", ErrCycleDetected, from)
		}
		normEdge := workspace.EdgeSpec{
			ID:    strings.TrimSpace(e.ID),
			From:  from,
			To:    to,
			Label: strings.TrimSpace(e.Label),
		}
		outgoing[from] = append(outgoing[from], normEdge)
		incoming[to] = append(incoming[to], normEdge)
		inDegree[to]++
	}

	var waves [][]workspace.NodeSpec
	visited := 0
	ready := make([]string, 0, len(nodeOrder))
	for _, id := range nodeOrder {
		if inDegree[id] == 0 {
			ready = append(ready, id)
		}
	}

	orderIndex := make(map[string]int, len(nodeOrder))
	for i, id := range nodeOrder {
		orderIndex[id] = i
	}

	for len(ready) > 0 {
		wave := make([]workspace.NodeSpec, 0, len(ready))
		nextReadySet := make(map[string]struct{})
		for _, id := range ready {
			wave = append(wave, nodesByID[id])
			visited++
			for _, edge := range outgoing[id] {
				inDegree[edge.To]--
				if inDegree[edge.To] == 0 {
					nextReadySet[edge.To] = struct{}{}
				}
			}
		}
		waves = append(waves, wave)

		if len(nextReadySet) == 0 {
			ready = nil
			continue
		}
		nextReady := make([]string, 0, len(nextReadySet))
		for _, id := range nodeOrder {
			if _, ok := nextReadySet[id]; ok {
				nextReady = append(nextReady, id)
			}
		}
		_ = orderIndex
		ready = nextReady
	}

	if visited != len(flow.Nodes) {
		var cycleNodes []string
		for _, id := range nodeOrder {
			if inDegree[id] > 0 {
				cycleNodes = append(cycleNodes, id)
			}
		}
		return nil, fmt.Errorf("%w: cycle involves nodes [%s]", ErrCycleDetected, strings.Join(cycleNodes, ", "))
	}

	return &DAGPlan{
		NodesByID: nodesByID,
		Incoming:  incoming,
		Outgoing:  outgoing,
		Waves:     waves,
	}, nil
}

func effectiveThreadSource(thread brainstore.IncomingThread) string {
	src := strings.ToLower(strings.TrimSpace(thread.Source))
	if src == "" {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(thread.ChannelKind)), "github_") {
			return brainstore.ThreadSourceGitHub
		}
		return brainstore.ThreadSourceSlack
	}
	return src
}

func normalizeRepoFilterToken(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "#")
	if strings.HasPrefix(s, "git@") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			s = s[idx+1:]
		}
	} else if strings.HasPrefix(strings.ToLower(s), "https://") || strings.HasPrefix(strings.ToLower(s), "http://") {
		if idx := strings.Index(s, "://"); idx >= 0 {
			rest := s[idx+3:]
			if slash := strings.Index(rest, "/"); slash >= 0 {
				s = rest[slash+1:]
			}
		}
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return s
}

func threadMatchesRepoFilter(thread brainstore.IncomingThread, rawFilter string) bool {
	filter := normalizeRepoFilterToken(rawFilter)
	if filter == "" {
		return false
	}
	candidates := make([]string, 0, 2)
	if thread.GitHub != nil && strings.TrimSpace(thread.GitHub.RepoFullName) != "" {
		candidates = append(candidates, normalizeRepoFilterToken(thread.GitHub.RepoFullName))
	}
	if strings.TrimSpace(thread.ChannelID) != "" {
		candidates = append(candidates, normalizeRepoFilterToken(thread.ChannelID))
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if strings.EqualFold(filter, cand) {
			return true
		}
		if idx := strings.LastIndex(cand, "/"); idx >= 0 {
			owner := cand[:idx]
			shortRepo := cand[idx+1:]
			if shortRepo != "" && strings.EqualFold(filter, shortRepo) {
				return true
			}
			if strings.HasSuffix(filter, "/*") && strings.EqualFold(strings.TrimSuffix(filter, "/*"), owner) {
				return true
			}
		}
	}
	return false
}

func deriveActiveGitHubEvents(thread brainstore.IncomingThread, messages []brainstore.ThreadMessage) map[string]bool {
	active := make(map[string]bool, 9)
	var lastMsg brainstore.ThreadMessage
	for i := len(messages) - 1; i >= 0; i-- {
		if !messages[i].IsSelf {
			lastMsg = messages[i]
			break
		}
	}
	lastSrc := strings.ToLower(strings.TrimSpace(lastMsg.Source))
	gh := thread.GitHub

	if lastSrc == "gh_ci_failure" || (gh != nil && strings.EqualFold(strings.TrimSpace(gh.CIStatus), "failure")) {
		active["ci_failure"] = true
	}
	if lastSrc == "gh_ci_success" {
		active["ci_success"] = true
	}
	if lastSrc == "gh_review_changes_requested" || (gh != nil && strings.EqualFold(strings.TrimSpace(gh.ReviewDecision), "CHANGES_REQUESTED")) {
		active["changes_requested"] = true
	}
	if lastSrc == "gh_review_approved" || (gh != nil && strings.EqualFold(strings.TrimSpace(gh.ReviewDecision), "APPROVED")) {
		active["approved"] = true
	}
	if lastSrc == "gh_review_comment" {
		active["review_comment"] = true
	}
	if lastSrc == "gh_issue_comment" || lastSrc == "gh_review_comment" || lastSrc == "gh_review_commented" {
		active["pr_comment"] = true
	}
	if gh != nil && strings.EqualFold(strings.TrimSpace(gh.Reason), "review_requested") {
		active["review_requested"] = true
	}
	if thread.MentionsSelf || strings.EqualFold(strings.TrimSpace(thread.CaptureReason), "mention") {
		active["mention"] = true
	}
	if strings.EqualFold(strings.TrimSpace(thread.ChannelKind), brainstore.ChannelKindGitHubBranch) || lastSrc == "gh_branch_push" {
		active["branch_push"] = true
	}
	return active
}

// EvaluateTriggerNode checks whether a trigger node config matches thread & messages.
func EvaluateTriggerNode(config map[string]any, thread brainstore.IncomingThread, messages []brainstore.ThreadMessage) (bool, string) {
	threadSource := effectiveThreadSource(thread)
	isGitHub := threadSource == brainstore.ThreadSourceGitHub ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(thread.ChannelKind)), "github_") ||
		thread.GitHub != nil

	sources := cfgStringSlice(config, "sources")
	if len(sources) > 0 && !containsWildcard(sources) {
		matchedSource := false
		for _, s := range sources {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if strings.EqualFold(s, threadSource) {
				matchedSource = true
				break
			}
		}
		if !matchedSource {
			return false, fmt.Sprintf("source %q not in trigger sources", threadSource)
		}
	}

	workspaces := cfgStringSlice(config, "workspaces")
	if len(workspaces) > 0 && !containsWildcard(workspaces) {
		matchedWS := false
		for _, w := range workspaces {
			w = strings.TrimSpace(w)
			if w == "" {
				continue
			}
			if strings.EqualFold(w, thread.Profile) ||
				strings.EqualFold(w, thread.WorkspaceID) ||
				strings.EqualFold(w, thread.WorkspaceName) {
				matchedWS = true
				break
			}
		}
		if !matchedWS {
			return false, fmt.Sprintf("workspace %q not in trigger workspaces", firstNonEmpty(thread.WorkspaceName, thread.Profile))
		}
	}

	channelKinds := cfgStringSlice(config, "channel_kinds")
	if len(channelKinds) > 0 && !containsWildcard(channelKinds) {
		matchedKind := false
		tk := strings.ToLower(strings.TrimSpace(thread.ChannelKind))
		for _, ck := range channelKinds {
			ck = strings.ToLower(strings.TrimSpace(ck))
			if ck == "" {
				continue
			}
			if ck == tk ||
				(ck == "dm" && (tk == "im" || tk == "dm")) ||
				(ck == "channel" && (tk == "public_channel" || tk == "private_channel" || tk == "channel")) ||
				(ck == "github" && (strings.HasPrefix(tk, "github_") || tk == "github")) {
				matchedKind = true
				break
			}
		}
		if !matchedKind {
			return false, fmt.Sprintf("channel_kind %q not in trigger channel_kinds", thread.ChannelKind)
		}
	}

	repos := cfgStringSlice(config, "repos")
	if len(repos) > 0 && !containsWildcard(repos) {
		matchedRepo := false
		for _, r := range repos {
			if threadMatchesRepoFilter(thread, r) {
				matchedRepo = true
				break
			}
		}
		if !matchedRepo {
			repoLabel := thread.ChannelID
			if thread.GitHub != nil && strings.TrimSpace(thread.GitHub.RepoFullName) != "" {
				repoLabel = thread.GitHub.RepoFullName
			}
			return false, fmt.Sprintf("repo %q not in trigger repos", repoLabel)
		}
	}

	channels := cfgStringSlice(config, "channels")
	if len(channels) > 0 && !containsWildcard(channels) {
		matchedChan := false
		cleanThreadName := strings.TrimPrefix(strings.TrimSpace(thread.ChannelName), "#")
		for _, ch := range channels {
			ch = strings.TrimSpace(ch)
			if ch == "" {
				continue
			}
			cleanFilter := strings.TrimPrefix(ch, "#")
			if strings.EqualFold(ch, thread.ChannelID) ||
				(cleanThreadName != "" && strings.EqualFold(cleanFilter, cleanThreadName)) ||
				(isGitHub && threadMatchesRepoFilter(thread, cleanFilter)) {
				matchedChan = true
				break
			}
		}
		if !matchedChan {
			return false, fmt.Sprintf("channel %q (%s) not in trigger channels", thread.ChannelName, thread.ChannelID)
		}
	}

	if cfgBool(config, "only_authored_by_me", false) {
		if thread.GitHub == nil || !thread.GitHub.IsAuthoredByMe {
			return false, "only_authored_by_me is true and thread is not authored by self"
		}
	}

	githubEvents := cfgStringSlice(config, "github_events")
	if len(githubEvents) > 0 && !containsWildcard(githubEvents) {
		activeEvents := deriveActiveGitHubEvents(thread, messages)
		matchedEvent := false
		for _, ev := range githubEvents {
			key := strings.ToLower(strings.TrimSpace(ev))
			if key != "" && activeEvents[key] {
				matchedEvent = true
				break
			}
		}
		if !matchedEvent {
			return false, fmt.Sprintf("github_events %v did not match active thread events", githubEvents)
		}
	}

	if cfgBool(config, "require_mention", false) && !thread.MentionsSelf {
		return false, "require_mention is true and thread does not mention self"
	}

	if cfgBool(config, "ignore_self_last_message", false) && len(messages) > 0 {
		if messages[len(messages)-1].IsSelf {
			return false, "last message was sent by self"
		}
	}

	return true, fmt.Sprintf("Matched %s in %s", firstNonEmpty(thread.ChannelName, thread.ChannelID, thread.ChannelKind), firstNonEmpty(thread.WorkspaceName, thread.Profile, "workspace"))
}

// MatchesFlowTrigger returns true if at least one trigger node (or the flow if it has no trigger node)
// matches the incoming thread. Used by Live Brain priority routing.
func MatchesFlowTrigger(flow workspace.FlowSpec, thread brainstore.IncomingThread, messages []brainstore.ThreadMessage) (bool, string) {
	hasTrigger := false
	lastReason := ""
	for _, n := range flow.Nodes {
		if strings.TrimSpace(n.Type) != workspace.NodeTypeTrigger {
			continue
		}
		hasTrigger = true
		if ok, reason := EvaluateTriggerNode(n.Config, thread, messages); ok {
			return true, reason
		} else {
			lastReason = reason
		}
	}
	if !hasTrigger {
		return true, "no trigger filter"
	}
	return false, lastReason
}

// EvaluateGate evaluates `all` (conjunction) and `any` (disjunction) GateConditions against signals.
func EvaluateGate(all, anyConds []workspace.GateCondition, signals map[string]any) (bool, string) {
	passed, summary, _ := EvaluateGateDetailed(all, anyConds, signals)
	return passed, summary
}

// EvaluateGateDetailed evaluates every `all` and `any` GateCondition against signals,
// returning the overall gate verdict, human-readable summary, and per-condition breakdown
// for the Circuit Inspector UI.
func EvaluateGateDetailed(all, anyConds []workspace.GateCondition, signals map[string]any) (bool, string, []map[string]any) {
	evals := make([]map[string]any, 0, len(all)+len(anyConds))
	allPassed := true
	firstFailedAllDesc := ""
	var allDescs []string

	for _, cond := range all {
		sigKey := strings.TrimSpace(cond.Signal)
		op := strings.TrimSpace(cond.Op)
		if op == "" {
			op = "=="
		}
		var actualVal any
		if signals != nil {
			actualVal = signals[sigKey]
		}
		ok, desc := EvaluateCondition(cond, signals)
		allDescs = append(allDescs, desc)
		if !ok && allPassed {
			allPassed = false
			firstFailedAllDesc = desc
		}
		evals = append(evals, map[string]any{
			"group":    "all",
			"signal":   sigKey,
			"actual":   actualVal,
			"op":       op,
			"expected": cond.Value,
			"passed":   ok,
		})
	}

	anyPassed := len(anyConds) == 0
	firstMatchedAnyDesc := ""
	var failedAnyDescs []string

	for _, cond := range anyConds {
		sigKey := strings.TrimSpace(cond.Signal)
		op := strings.TrimSpace(cond.Op)
		if op == "" {
			op = "=="
		}
		var actualVal any
		if signals != nil {
			actualVal = signals[sigKey]
		}
		ok, desc := EvaluateCondition(cond, signals)
		if ok {
			if !anyPassed {
				anyPassed = true
				firstMatchedAnyDesc = desc
			}
		} else {
			failedAnyDescs = append(failedAnyDescs, desc)
		}
		evals = append(evals, map[string]any{
			"group":    "any",
			"signal":   sigKey,
			"actual":   actualVal,
			"op":       op,
			"expected": cond.Value,
			"passed":   ok,
		})
	}

	if !allPassed {
		return false, "Inhibited: failed all-condition (" + firstFailedAllDesc + ")", evals
	}
	if !anyPassed {
		return false, "Inhibited: no any-condition matched (" + strings.Join(failedAnyDescs, "; ") + ")", evals
	}

	checks := append([]string(nil), allDescs...)
	if firstMatchedAnyDesc != "" {
		checks = append(checks, firstMatchedAnyDesc)
	}
	if len(checks) == 0 {
		return true, "Gate open (unconditional)", evals
	}
	return true, "Activated (" + strings.Join(checks, ", ") + ")", evals
}

// EvaluateCondition evaluates a single GateCondition (`>=`, `>`, `<=`, `<`, `==`, `!=`) against signals.
func EvaluateCondition(cond workspace.GateCondition, signals map[string]any) (bool, string) {
	sigKey := strings.TrimSpace(cond.Signal)
	op := strings.TrimSpace(cond.Op)
	if op == "" {
		op = "=="
	}

	var actual any
	var exists bool
	if signals != nil {
		actual, exists = signals[sigKey]
	}

	expNum, expIsNum := toFloat64(cond.Value)
	actNum, actIsNum := toFloat64(actual)
	if !exists || actual == nil {
		if expIsNum && (op == ">=" || op == ">" || op == "<=" || op == "<") {
			actNum = 0
			actIsNum = true
		}
	}

	if expIsNum && actIsNum {
		var ok bool
		switch op {
		case ">=":
			ok = actNum >= expNum
		case ">":
			ok = actNum > expNum
		case "<=":
			ok = actNum <= expNum
		case "<":
			ok = actNum < expNum
		case "==", "=":
			ok = math.Abs(actNum-expNum) <= 1e-9
		case "!=":
			ok = math.Abs(actNum-expNum) > 1e-9
		default:
			ok = false
		}
		return ok, fmt.Sprintf("%s=%.2f %s %.2f", sigKey, actNum, op, expNum)
	}

	actStr := ""
	if exists && actual != nil {
		actStr = strings.TrimSpace(fmt.Sprint(actual))
	}
	expStr := ""
	if cond.Value != nil {
		expStr = strings.TrimSpace(fmt.Sprint(cond.Value))
	}

	var ok bool
	switch op {
	case "==", "=":
		ok = strings.EqualFold(actStr, expStr)
	case "!=":
		ok = !strings.EqualFold(actStr, expStr)
	case ">=":
		ok = strings.ToLower(actStr) >= strings.ToLower(expStr)
	case ">":
		ok = strings.ToLower(actStr) > strings.ToLower(expStr)
	case "<=":
		ok = strings.ToLower(actStr) <= strings.ToLower(expStr)
	case "<":
		ok = strings.ToLower(actStr) < strings.ToLower(expStr)
	default:
		ok = false
	}
	return ok, fmt.Sprintf("%s=%q %s %q", sigKey, actStr, op, expStr)
}

func toFloat64(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func containsWildcard(items []string) bool {
	for _, item := range items {
		if strings.TrimSpace(item) == "*" {
			return true
		}
	}
	return false
}

func cfgString(cfg map[string]any, key, fallback string) string {
	if len(cfg) == 0 {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return fallback
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if s == "" {
		return fallback
	}
	return s
}

func cfgBool(cfg map[string]any, key string, fallback bool) bool {
	if len(cfg) == 0 {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return fallback
	}
	switch b := raw.(type) {
	case bool:
		return b
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	case int:
		return b != 0
	case float64:
		return b != 0
	}
	return fallback
}

func cfgInt(cfg map[string]any, key string, fallback int) int {
	if len(cfg) == 0 {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return fallback
	}
	if f, ok := toFloat64(raw); ok {
		return int(f)
	}
	return fallback
}

func cfgInt64(cfg map[string]any, key string, fallback int64) int64 {
	if len(cfg) == 0 {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return fallback
	}
	switch n := raw.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case uint64:
		return int64(n)
	case json.Number:
		if v, err := n.Int64(); err == nil {
			return v
		}
	case string:
		if v, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return v
		}
	}
	if f, ok := toFloat64(raw); ok {
		return int64(f)
	}
	return fallback
}

func cfgFloat(cfg map[string]any, key string, fallback float64) float64 {
	if len(cfg) == 0 {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return fallback
	}
	if f, ok := toFloat64(raw); ok {
		return f
	}
	return fallback
}

func cfgStringSlice(cfg map[string]any, key string) []string {
	if len(cfg) == 0 {
		return nil
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return nil
	}
	switch s := raw.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if item == nil {
				continue
			}
			if t := strings.TrimSpace(fmt.Sprint(item)); t != "" {
				out = append(out, t)
			}
		}
		return out
	case string:
		if t := strings.TrimSpace(s); t != "" {
			return []string{t}
		}
	}
	return nil
}

func cfgMap(cfg map[string]any, key string) map[string]any {
	if len(cfg) == 0 {
		return nil
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return nil
	}
	switch m := raw.(type) {
	case map[string]any:
		return m
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[strings.TrimSpace(fmt.Sprint(k))] = v
		}
		return out
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
