package chat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

// ValidateAndLayoutDraft parses either rawYAML or flowObj, validates the flow schema
// and DAG acyclicity, preserves the canonical existing flow ID when editing an existing
// flow, assigns topological coordinates (80 + wave*280, 180 + idx*150) ONLY to nodes at
// (0, 0) while preserving existing non-zero node positions, and computes a DraftDiff
// against prevDraft.
func ValidateAndLayoutDraft(
	ws *workspace.Manager,
	fallbackID string,
	prevDraft *workspace.FlowSpec,
	flowObj *workspace.FlowSpec,
	rawYAML string,
) (*workspace.FlowSpec, brainstore.DraftDiff, []string, error) {
	canonicalID := strings.TrimSpace(fallbackID)
	if canonicalID == "" && prevDraft != nil {
		canonicalID = strings.TrimSpace(prevDraft.ID)
	}

	idHint := canonicalID
	if idHint == "" && flowObj != nil {
		idHint = strings.TrimSpace(flowObj.ID)
	}
	if idHint == "" {
		idHint = "draft-flow"
	}

	var parsed *workspace.FlowSpec
	switch {
	case strings.TrimSpace(rawYAML) != "":
		effectiveYAML := rawYAML
		if canonicalID != "" {
			effectiveYAML = enforceTopLevelYAMLID(rawYAML, canonicalID)
		}
		var err error
		parsed, err = workspace.ParseFlowYAML(effectiveYAML)
		if err != nil && idHint != "" && canonicalID == "" {
			withID := fmt.Sprintf("id: %s\n%s", idHint, rawYAML)
			if retry, rErr := workspace.ParseFlowYAML(withID); rErr == nil {
				parsed = retry
				err = nil
			}
		}
		if err != nil {
			return nil, brainstore.DraftDiff{}, nil, err
		}
		if canonicalID != "" {
			parsed.ID = canonicalID
		}

	case flowObj != nil:
		cp := *flowObj
		if canonicalID != "" {
			cp.ID = canonicalID
		} else if strings.TrimSpace(cp.ID) == "" {
			cp.ID = idHint
		}
		if strings.TrimSpace(cp.Name) == "" {
			if prevDraft != nil && strings.TrimSpace(prevDraft.Name) != "" {
				cp.Name = prevDraft.Name
			} else {
				cp.Name = cp.ID
			}
		}
		yamlStr, mErr := workspace.MarshalFlowYAML(cp)
		if mErr != nil {
			return nil, brainstore.DraftDiff{}, nil, mErr
		}
		var pErr error
		parsed, pErr = workspace.ParseFlowYAML(yamlStr)
		if pErr != nil {
			return nil, brainstore.DraftDiff{}, nil, pErr
		}
		if canonicalID != "" {
			parsed.ID = canonicalID
		}

	default:
		return nil, brainstore.DraftDiff{}, nil, fmt.Errorf("%w: either flow or raw_yaml is required", workspace.ErrInvalidSpec)
	}

	plan, err := circuit.ValidateDAG(*parsed)
	if err != nil {
		return nil, brainstore.DraftDiff{}, nil, err
	}

	// Auto-assign clean topological (x, y) coordinates ONLY to nodes whose position is (0, 0).
	autoCoords := make(map[string]workspace.Position, len(parsed.Nodes))
	for waveIdx, wave := range plan.Waves {
		for idx, wn := range wave {
			autoCoords[wn.ID] = workspace.Position{
				X: float64(80 + waveIdx*280),
				Y: float64(180 + idx*150),
			}
		}
	}
	for i := range parsed.Nodes {
		if parsed.Nodes[i].Position.X == 0 && parsed.Nodes[i].Position.Y == 0 {
			if pos, ok := autoCoords[parsed.Nodes[i].ID]; ok {
				parsed.Nodes[i].Position = pos
			}
		}
	}

	if canonicalYAML, mErr := workspace.MarshalFlowYAML(*parsed); mErr == nil {
		parsed.RawYAML = canonicalYAML
	}

	var prev workspace.FlowSpec
	if prevDraft != nil {
		prev = *prevDraft
	}
	diff := ComputeDraftDiff(prev, *parsed)
	warnings := collectDraftWarnings(ws, *parsed)

	return parsed, diff, warnings, nil
}

// ComputeDraftDiff computes added, updated, and removed node/edge IDs plus a concise
// summary between prev and next.
func ComputeDraftDiff(prev, next workspace.FlowSpec) brainstore.DraftDiff {
	diff := brainstore.DraftDiff{
		AddedNodeIDs:   []string{},
		UpdatedNodeIDs: []string{},
		RemovedNodeIDs: []string{},
		AddedEdgeIDs:   []string{},
		RemovedEdgeIDs: []string{},
	}

	prevNodes := make(map[string]workspace.NodeSpec, len(prev.Nodes))
	for _, n := range prev.Nodes {
		prevNodes[n.ID] = n
	}
	nextNodes := make(map[string]workspace.NodeSpec, len(next.Nodes))
	for _, n := range next.Nodes {
		nextNodes[n.ID] = n
	}

	for _, n := range next.Nodes {
		old, existed := prevNodes[n.ID]
		if !existed {
			diff.AddedNodeIDs = append(diff.AddedNodeIDs, n.ID)
			continue
		}
		if !nodesSemanticallyEqual(old, n) {
			diff.UpdatedNodeIDs = append(diff.UpdatedNodeIDs, n.ID)
		}
	}
	for _, n := range prev.Nodes {
		if _, stillThere := nextNodes[n.ID]; !stillThere {
			diff.RemovedNodeIDs = append(diff.RemovedNodeIDs, n.ID)
		}
	}

	prevEdges := make(map[string]workspace.EdgeSpec, len(prev.Edges))
	for _, e := range prev.Edges {
		prevEdges[e.ID] = e
	}
	nextEdges := make(map[string]workspace.EdgeSpec, len(next.Edges))
	for _, e := range next.Edges {
		nextEdges[e.ID] = e
	}

	for _, e := range next.Edges {
		old, existed := prevEdges[e.ID]
		if !existed || old.From != e.From || old.To != e.To || old.Label != e.Label {
			diff.AddedEdgeIDs = append(diff.AddedEdgeIDs, e.ID)
		}
	}
	for _, e := range prev.Edges {
		cur, stillThere := nextEdges[e.ID]
		if !stillThere || cur.From != e.From || cur.To != e.To || cur.Label != e.Label {
			diff.RemovedEdgeIDs = append(diff.RemovedEdgeIDs, e.ID)
		}
	}

	diff.Summary = formatDraftDiffSummary(diff, prev, next)
	return diff
}

func formatDraftDiffSummary(diff brainstore.DraftDiff, prev, next workspace.FlowSpec) string {
	var parts []string
	if n := len(diff.AddedNodeIDs); n > 0 {
		if n == 1 {
			parts = append(parts, "+1 nó")
		} else {
			parts = append(parts, fmt.Sprintf("+%d nós", n))
		}
	}
	if n := len(diff.UpdatedNodeIDs); n > 0 {
		if n == 1 {
			parts = append(parts, "~1 editado")
		} else {
			parts = append(parts, fmt.Sprintf("~%d editados", n))
		}
	}
	if n := len(diff.RemovedNodeIDs); n > 0 {
		if n == 1 {
			parts = append(parts, "-1 removido")
		} else {
			parts = append(parts, fmt.Sprintf("-%d removidos", n))
		}
	}
	if n := len(diff.AddedEdgeIDs); n > 0 {
		if n == 1 {
			parts = append(parts, "+1 conexão")
		} else {
			parts = append(parts, fmt.Sprintf("+%d conexões", n))
		}
	}
	if n := len(diff.RemovedEdgeIDs); n > 0 {
		if n == 1 {
			parts = append(parts, "-1 conexão")
		} else {
			parts = append(parts, fmt.Sprintf("-%d conexões", n))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, ", ")
	}
	if prev.Name != next.Name || prev.Description != next.Description || prev.Enabled != next.Enabled || prev.Priority != next.Priority {
		return "Metadados do fluxo atualizados"
	}
	return "Fluxo sincronizado"
}

func nodesSemanticallyEqual(a, b workspace.NodeSpec) bool {
	type nodeCompareView struct {
		Type   string         `json:"type"`
		Label  string         `json:"label"`
		Config map[string]any `json:"config"`
	}
	cfgA := a.Config
	if cfgA == nil {
		cfgA = map[string]any{}
	}
	cfgB := b.Config
	if cfgB == nil {
		cfgB = map[string]any{}
	}
	bytesA, errA := json.Marshal(nodeCompareView{
		Type:   strings.TrimSpace(a.Type),
		Label:  strings.TrimSpace(a.Label),
		Config: cfgA,
	})
	bytesB, errB := json.Marshal(nodeCompareView{
		Type:   strings.TrimSpace(b.Type),
		Label:  strings.TrimSpace(b.Label),
		Config: cfgB,
	})
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(bytesA, bytesB)
}

// FlowsMeaningfullyDiffer reports whether two FlowSpecs differ in metadata, nodes
// (including configs or positions), or edges, ignoring RawYAML text formatting.
func FlowsMeaningfullyDiffer(a, b workspace.FlowSpec) bool {
	cpA := a
	cpA.RawYAML = ""
	if cpA.Nodes == nil {
		cpA.Nodes = []workspace.NodeSpec{}
	}
	if cpA.Edges == nil {
		cpA.Edges = []workspace.EdgeSpec{}
	}
	cpB := b
	cpB.RawYAML = ""
	if cpB.Nodes == nil {
		cpB.Nodes = []workspace.NodeSpec{}
	}
	if cpB.Edges == nil {
		cpB.Edges = []workspace.EdgeSpec{}
	}
	bytesA, errA := json.Marshal(cpA)
	bytesB, errB := json.Marshal(cpB)
	if errA != nil || errB != nil {
		return true
	}
	return !bytes.Equal(bytesA, bytesB)
}

func collectDraftWarnings(ws *workspace.Manager, spec workspace.FlowSpec) []string {
	if ws == nil {
		return nil
	}
	agentsList, _ := ws.ListAgents()
	knownAgents := make(map[string]struct{}, len(agentsList))
	for _, a := range agentsList {
		knownAgents[a.ID] = struct{}{}
	}
	docsList, _ := ws.ListContextDocs()
	knownDocs := make(map[string]struct{}, len(docsList))
	for _, d := range docsList {
		knownDocs[d.Filename] = struct{}{}
	}

	var warnings []string
	for _, n := range spec.Nodes {
		switch n.Type {
		case workspace.NodeTypeAgent, workspace.NodeTypeLitchiWorkspace:
			if aid := strings.TrimSpace(fmt.Sprint(n.Config["agent_id"])); aid != "" && aid != "<nil>" {
				if _, ok := knownAgents[aid]; !ok {
					warnings = append(warnings, fmt.Sprintf("node %q references agent_id %q which does not exist in agents/*.yaml yet (use workflow_upsert_agent to create it)", n.ID, aid))
				}
			}
		case workspace.NodeTypeClassifier:
			if aid := strings.TrimSpace(fmt.Sprint(n.Config["fallback_agent_id"])); aid != "" && aid != "<nil>" {
				if _, ok := knownAgents[aid]; !ok {
					warnings = append(warnings, fmt.Sprintf("classifier node %q references fallback_agent_id %q which does not exist in agents/*.yaml yet", n.ID, aid))
				}
			}
		case workspace.NodeTypeContext:
			if files, ok := n.Config["files"].([]any); ok {
				for _, raw := range files {
					fn := strings.TrimSpace(fmt.Sprint(raw))
					if fn != "" && fn != "<nil>" {
						if _, exists := knownDocs[fn]; !exists {
							warnings = append(warnings, fmt.Sprintf("context node %q references file %q which does not exist in context/*.md yet (use workflow_upsert_context_doc to create it)", n.ID, fn))
						}
					}
				}
			}
		}
	}
	return warnings
}

// ReconstructDryRunActions reconstructs proposed ActionItems from a dry-run FlowRun's
// recorded outbox or producer node traces when no live ActionItems were persisted in SQLite.
func ReconstructDryRunActions(run brainstore.FlowRun) []brainstore.ActionItem {
	var rawEntries []map[string]any
	hasOutboxNode := false

	for _, tr := range run.NodeTraces {
		if tr.NodeType == workspace.NodeTypeOutbox {
			hasOutboxNode = true
		}
		if tr.NodeType != workspace.NodeTypeOutbox || tr.Status != brainstore.NodeStatusActivated || tr.Output == nil {
			continue
		}
		rawEntries = append(rawEntries, extractMapSlice(tr.Output["dispatched_actions"])...)
	}

	if len(rawEntries) == 0 && !hasOutboxNode {
		for _, tr := range run.NodeTraces {
			if tr.Status != brainstore.NodeStatusActivated || tr.Output == nil {
				continue
			}
			switch tr.NodeType {
			case workspace.NodeTypeAgent:
				for _, m := range extractMapSlice(tr.Output["drafts"]) {
					if _, ok := m["source_node_id"]; !ok {
						m["source_node_id"] = tr.NodeID
					}
					rawEntries = append(rawEntries, m)
				}
			case workspace.NodeTypeLitchiWorkspace:
				if dm, ok := toStringAnyMap(tr.Output["draft"]); ok {
					if _, hasSrc := dm["source_node_id"]; !hasSrc {
						dm["source_node_id"] = tr.NodeID
					}
					rawEntries = append(rawEntries, dm)
				}
			}
		}
	}

	out := make([]brainstore.ActionItem, 0, len(rawEntries))
	for idx, entry := range rawEntries {
		kind := strings.TrimSpace(fmt.Sprint(entry["kind"]))
		if kind == "" || kind == "<nil>" {
			continue
		}
		policy := strings.TrimSpace(fmt.Sprint(entry["policy"]))
		if policy == "" || policy == "<nil>" {
			policy = brainstore.ActionPolicyOversee
		}
		srcNode := strings.TrimSpace(fmt.Sprint(entry["source_node_id"]))
		if srcNode == "<nil>" {
			srcNode = ""
		}
		title := strings.TrimSpace(fmt.Sprint(entry["title"]))
		if title == "<nil>" {
			title = ""
		}
		rationale := strings.TrimSpace(fmt.Sprint(entry["rationale"]))
		if rationale == "<nil>" {
			rationale = ""
		}
		conf, _ := anyToFloat64(entry["confidence"])
		blast, _ := anyToFloat64(entry["blast_radius"])
		payload, _ := toStringAnyMap(entry["payload"])
		if payload == nil {
			payload = map[string]any{}
		}
		out = append(out, brainstore.ActionItem{
			ID:           fmt.Sprintf("sim_%d", idx+1),
			ThreadID:     run.ThreadID,
			FlowRunID:    run.ID,
			SourceNodeID: srcNode,
			Kind:         kind,
			Policy:       policy,
			Status:       brainstore.ActionStatusPendingOversee,
			Title:        title,
			Rationale:    rationale,
			Confidence:   conf,
			BlastRadius:  blast,
			Payload:      payload,
			CreatedAt:    run.CreatedAt,
			UpdatedAt:    run.CreatedAt,
		})
	}
	return out
}

func extractMapSlice(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, m := range typed {
			if cp, ok := toStringAnyMap(m); ok {
				out = append(out, cp)
			}
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if m, ok := toStringAnyMap(item); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func toStringAnyMap(raw any) (map[string]any, bool) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp, true
}

func anyToFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func isTopLevelIDLine(line string) bool {
	if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
		return false
	}
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	key := strings.TrimSpace(line[:colon])
	key = strings.Trim(key, `"'`)
	if key != "id" {
		return false
	}
	if colon+1 < len(line) && line[colon+1] != ' ' && line[colon+1] != '\t' {
		return false
	}
	return true
}

func enforceTopLevelYAMLID(rawYAML, canonicalID string) string {
	canonicalID = strings.TrimSpace(canonicalID)
	if canonicalID == "" {
		return rawYAML
	}
	lines := strings.Split(rawYAML, "\n")
	out := make([]string, 0, len(lines)+1)
	replaced := false
	for _, line := range lines {
		clean := strings.TrimRight(line, "\r")
		if isTopLevelIDLine(clean) {
			if !replaced {
				out = append(out, "id: "+canonicalID)
				replaced = true
			}
			continue
		}
		out = append(out, clean)
	}
	if !replaced {
		insertAt := 0
		for i, l := range out {
			t := strings.TrimSpace(l)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if t == "---" {
				insertAt = i + 1
			}
			break
		}
		withID := make([]string, 0, len(out)+1)
		withID = append(withID, out[:insertAt]...)
		withID = append(withID, "id: "+canonicalID)
		withID = append(withID, out[insertAt:]...)
		out = withID
	}
	return strings.Join(out, "\n")
}
