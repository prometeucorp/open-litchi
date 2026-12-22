package workspace_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestEnsureBootstrappedAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	mgr := workspace.NewManager(dir)

	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	// 1. Verify all 6 starter context docs exist.
	docs, err := mgr.ListContextDocs()
	if err != nil {
		t.Fatalf("ListContextDocs: %v", err)
	}
	wantDocs := []string{
		"calibration_rules.md",
		"identity.md",
		"learned_memory.md",
		"okrs.md",
		"team.md",
		"voice.md",
	}
	if len(docs) != len(wantDocs) {
		t.Fatalf("expected %d starter context docs, got %d", len(wantDocs), len(docs))
	}
	for i, want := range wantDocs {
		if docs[i].Filename != want {
			t.Errorf("docs[%d].Filename = %q, want %q", i, docs[i].Filename, want)
		}
		if docs[i].Title == "" || docs[i].Content == "" || docs[i].UpdatedAt.IsZero() {
			t.Errorf("doc %q missing title/content/updated_at: %+v", want, docs[i])
		}
	}

	// 2. Verify starter agents: planner (claude) and slack-twin (codex).
	agents, err := mgr.ListAgents()
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("expected 2 starter agents, got %d", len(agents))
	}
	if agents[0].ID != "planner" || agents[0].Harness != "claude" || agents[0].RawYAML == "" {
		t.Fatalf("unexpected planner agent: %+v", agents[0])
	}
	if agents[1].ID != "slack-twin" || agents[1].Harness != "codex" || agents[1].RawYAML == "" {
		t.Fatalf("unexpected slack-twin agent: %+v", agents[1])
	}

	// 3. Verify starter flows sorted by Priority ASC, ID ASC, covering all 7 node types and 6 primitives.
	flows, err := mgr.ListFlows()
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(flows) != 3 {
		t.Fatalf("expected 3 starter flows, got %d", len(flows))
	}
	if flows[0].ID != "10-incidents" || flows[0].Priority != 10 || !flows[0].Enabled || flows[0].RawYAML == "" {
		t.Fatalf("unexpected first flow: %+v", flows[0])
	}
	if flows[1].ID != "35-github-prs" || flows[1].Priority != 35 || !flows[1].Enabled || flows[1].RawYAML == "" || flows[1].Name != "GitHub PR Reviews & CI Auto-Resolver" {
		t.Fatalf("unexpected second flow: %+v", flows[1])
	}
	if flows[2].ID != "90-default-triage" || flows[2].Priority != 90 || !flows[2].Enabled || flows[2].RawYAML == "" {
		t.Fatalf("unexpected third flow: %+v", flows[2])
	}

	seenNodeTypes := make(map[string]bool)
	var classifierNode workspace.NodeSpec
	for _, n := range flows[2].Nodes {
		seenNodeTypes[n.Type] = true
		if n.Type == workspace.NodeTypeClassifier {
			classifierNode = n
		}
	}
	for _, nt := range workspace.ValidNodeTypes() {
		if !seenNodeTypes[nt] {
			t.Errorf("90-default-triage missing required node type %q", nt)
		}
	}

	questions := classifierNode.Questions()
	for _, sig := range []string{
		"is_relevant",
		"extract_knowledge",
		"needs_engage",
		"needs_action",
		"needs_followup",
		"resolves_open_item",
		"engage_mode",
		"action_kind",
		"okr_impact",
		"urgency",
		"blast_radius",
	} {
		if _, ok := questions[sig]; !ok {
			t.Errorf("90-default-triage classifier missing signal question %q", sig)
		}
	}

	choiceMap, ok := questions["action_kind"].ChoiceCriteria()
	if !ok || choiceMap["engineering"] == "" {
		t.Fatalf("expected choice criteria map[string]string on action_kind, got %#v", questions["action_kind"].Criteria)
	}
	scoreSlice, ok := questions["urgency"].ScoreCriteria()
	if !ok || len(scoreSlice) != 4 {
		t.Fatalf("expected 4 score criteria items on urgency, got %#v", questions["urgency"].Criteria)
	}

	// Ensure flows JSON-marshal cleanly without map[any]any errors.
	if _, err := json.Marshal(flows); err != nil {
		t.Fatalf("json.Marshal(flows) failed: %v", err)
	}

	// 4. Verify idempotency: customize identity.md, re-run EnsureBootstrapped, ensure edits survive.
	customIdentity := "# Custom Identity\n\nPrincipal Systems Architect.\n"
	if _, err := mgr.PutContextDoc("identity.md", customIdentity); err != nil {
		t.Fatalf("PutContextDoc: %v", err)
	}
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("second EnsureBootstrapped: %v", err)
	}
	gotDoc, err := mgr.GetContextDoc("identity.md")
	if err != nil {
		t.Fatalf("GetContextDoc: %v", err)
	}
	if gotDoc.Content != customIdentity || gotDoc.Title != "Custom Identity" {
		t.Fatalf("EnsureBootstrapped overwrote custom content: %+v", gotDoc)
	}
}

func TestContextDocsCRUDAndAppendBullet(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir())
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	// Create custom doc without H1 heading -> title derived from filename.
	doc, err := mgr.PutContextDoc("service_slos.md", "p99 < 40ms across checkout.")
	if err != nil {
		t.Fatalf("PutContextDoc: %v", err)
	}
	if doc.Title != "Service Slos" {
		t.Fatalf("expected fallback humanized title 'Service Slos', got %q", doc.Title)
	}

	// Concurrent AppendMarkdownBullet calls on calibration_rules.md and learned_memory.md.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		rule := "- [2026-12-17] Rule item " + string(rune('A'+i))
		go func(r string) {
			defer wg.Done()
			if err := mgr.AppendMarkdownBullet("calibration_rules.md", r); err != nil {
				t.Errorf("AppendMarkdownBullet: %v", err)
			}
		}(rule)
	}
	wg.Wait()

	rulesDoc, err := mgr.GetContextDoc("calibration_rules.md")
	if err != nil {
		t.Fatalf("GetContextDoc calibration_rules.md: %v", err)
	}
	if strings.Contains(rulesDoc.Content, "- - ") {
		t.Fatalf("AppendMarkdownBullet double-prefixed bullet: %s", rulesDoc.Content)
	}
	for i := 0; i < 5; i++ {
		want := "- [2026-12-17] Rule item " + string(rune('A'+i))
		if !strings.Contains(rulesDoc.Content, want) {
			t.Errorf("missing appended bullet %q in:\n%s", want, rulesDoc.Content)
		}
	}

	// AppendMarkdownBullet on non-existent file creates it with a title heading.
	if err := mgr.AppendMarkdownBullet("extra_memory.md", "* Learned fact from incident #42"); err != nil {
		t.Fatalf("AppendMarkdownBullet new file: %v", err)
	}
	extraDoc, err := mgr.GetContextDoc("extra_memory.md")
	if err != nil {
		t.Fatalf("GetContextDoc extra_memory.md: %v", err)
	}
	if extraDoc.Title != "Extra Memory" || !strings.Contains(extraDoc.Content, "\n- Learned fact from incident #42\n") {
		t.Fatalf("unexpected newly created bullet doc: %+v", extraDoc)
	}

	// DeleteContextDoc and verify NotFound compatibility across sentinel types.
	if err := mgr.DeleteContextDoc("service_slos.md"); err != nil {
		t.Fatalf("DeleteContextDoc: %v", err)
	}
	_, err = mgr.GetContextDoc("service_slos.md")
	if !errors.Is(err, workspace.ErrNotFound) || !errors.Is(err, l1store.ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotFound/l1store.ErrNotFound/os.ErrNotExist, got %v", err)
	}
}

func TestAgentsCRUDAndYAMLSync(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir())
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	created, err := mgr.PutAgent(workspace.AgentSpec{
		ID:           "investigator",
		Name:         "Host Repo Investigator",
		Harness:      "agy",
		Workdir:      "/tmp/repo",
		MaxTurns:     8,
		TimeoutSec:   180,
		ContextFiles: []string{"identity.md", "learned_memory.md"},
		SystemPrompt: "Investigate stack traces locally.",
	})
	if err != nil {
		t.Fatalf("PutAgent: %v", err)
	}
	if created.RawYAML == "" || !strings.Contains(created.RawYAML, "harness: agy") {
		t.Fatalf("expected populated RawYAML, got %q", created.RawYAML)
	}

	// PutAgentYAML preserving comments and populating omitted ID from path param.
	rawWithComment := `# Custom YAML comment preserved on disk
name: "Investigator v2"
harness: claude
max_turns: 10
system_prompt: "Check logs first."
`
	updated, err := mgr.PutAgentYAML("investigator", rawWithComment)
	if err != nil {
		t.Fatalf("PutAgentYAML: %v", err)
	}
	if updated.ID != "investigator" || updated.Harness != "claude" || updated.MaxTurns != 10 {
		t.Fatalf("unexpected updated agent: %+v", updated)
	}

	// Mismatched ID in YAML vs target ID must fail validation.
	if _, err := mgr.PutAgentYAML("investigator", "id: wrong-id\nname: X\nharness: claude\nsystem_prompt: hi\n"); !errors.Is(err, workspace.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on ID mismatch, got %v", err)
	}

	got, err := mgr.GetAgent("investigator")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if got.Name != "Investigator v2" || got.RawYAML == "" {
		t.Fatalf("unexpected GetAgent result: %+v", got)
	}

	if err := mgr.DeleteAgent("investigator"); err != nil {
		t.Fatalf("DeleteAgent: %v", err)
	}
	if _, err := mgr.GetAgent("investigator"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteAgent, got %v", err)
	}
}

func TestFlowsCRUDPriorityOrderingAndValidation(t *testing.T) {
	dir := t.TempDir()
	mgr := workspace.NewManager(dir)
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	// Write a flow manually on disk whose filename ("20-vip-dms.yaml") differs from inner YAML id ("vip-dms").
	manualYAML := `id: vip-dms
name: "VIP Direct Messages"
enabled: true
priority: 10
nodes:
  - id: t1
    type: trigger
    label: "DM Trigger"
    position: { x: 10, y: 20 }
    config:
      channel_kinds: ["dm"]
  - id: g1
    type: gate
    label: "Always Pass"
    position: { x: 200, y: 20 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.5 }
  - id: o1
    type: outbox
    label: "Outbox"
    position: { x: 400, y: 20 }
    config:
      default_policy: "oversee"
edges:
  - { id: e1, from: t1, to: g1 }
  - { id: e2, from: g1, to: o1 }
`
	manualPath := filepath.Join(mgr.FlowsDir(), "20-vip-dms.yaml")
	if err := os.WriteFile(manualPath, []byte(manualYAML), 0o644); err != nil {
		t.Fatalf("write manual flow: %v", err)
	}

	// Verify ListFlows sorts by Priority ASC, ID ASC:
	// priority 10: "10-incidents" then "vip-dms", priority 35: "35-github-prs", then priority 90: "90-default-triage".
	flows, err := mgr.ListFlows()
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(flows) != 4 {
		t.Fatalf("expected 4 flows, got %d", len(flows))
	}
	if flows[0].ID != "10-incidents" || flows[1].ID != "vip-dms" || flows[2].ID != "35-github-prs" || flows[3].ID != "90-default-triage" {
		t.Fatalf("unexpected flow sort order: [%s(%d), %s(%d), %s(%d), %s(%d)]",
			flows[0].ID, flows[0].Priority,
			flows[1].ID, flows[1].Priority,
			flows[2].ID, flows[2].Priority,
			flows[3].ID, flows[3].Priority,
		)
	}

	// GetFlow("vip-dms") finds 20-vip-dms.yaml and updates it in-place on PutFlow.
	vip, err := mgr.GetFlow("vip-dms")
	if err != nil {
		t.Fatalf("GetFlow vip-dms: %v", err)
	}
	allConds, _ := vip.Nodes[1].GateConditions()
	if len(allConds) != 1 || allConds[0].Signal != "is_relevant" || allConds[0].Op != ">=" {
		t.Fatalf("unexpected gate conditions: %+v", allConds)
	}

	vip.Priority = 5
	if _, err := mgr.PutFlow(*vip); err != nil {
		t.Fatalf("PutFlow vip-dms: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mgr.FlowsDir(), "vip-dms.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected PutFlow to update existing 20-vip-dms.yaml in-place without creating duplicate vip-dms.yaml")
	}

	// Validation: invalid node type, unknown edge node, and self-loop must fail.
	badNodeYAML := `id: bad-flow
name: "Bad"
enabled: true
priority: 50
nodes:
  - id: n1
    type: unknown_neuron
    label: "Bad"
    position: { x: 0, y: 0 }
edges: []
`
	if _, err := mgr.ParseFlowYAML(badNodeYAML); !errors.Is(err, workspace.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for unknown node type, got %v", err)
	}

	selfLoopSpec := *vip
	selfLoopSpec.Edges = append(selfLoopSpec.Edges, workspace.EdgeSpec{ID: "e_loop", From: "t1", To: "t1"})
	if _, err := mgr.PutFlow(selfLoopSpec); !errors.Is(err, workspace.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for self-loop edge, got %v", err)
	}

	if err := mgr.DeleteFlow("vip-dms"); err != nil {
		t.Fatalf("DeleteFlow vip-dms: %v", err)
	}
	if _, err := os.Stat(manualPath); !os.IsNotExist(err) {
		t.Fatalf("expected 20-vip-dms.yaml removed by DeleteFlow")
	}
}

func TestQuestionSpecJSONAndYAMLNormalization(t *testing.T) {
	// Unmarshal from JSON where choice criteria becomes map[string]any and score criteria becomes []any.
	rawJSON := `{
		"choice_q": {
			"type": "CHOICE",
			"instructions": " Pick one ",
			"criteria": { "a": "Option A", "b": "Option B" }
		},
		"score_q": {
			"type": "score",
			"instructions": "Rate 0..2",
			"criteria": ["Low", "Med", "High"]
		},
		"noul_q": {
			"type": "noul",
			"instructions": "Relevant?",
			"criteria": ["ignored"]
		}
	}`
	var decoded map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	qs := workspace.ExtractQuestions(map[string]any{"questions": decoded})
	if len(qs) != 3 {
		t.Fatalf("expected 3 normalized questions, got %d", len(qs))
	}

	cm, ok := qs["choice_q"].ChoiceCriteria()
	if !ok || cm["a"] != "Option A" || qs["choice_q"].Type != "choice" || qs["choice_q"].Instructions != "Pick one" {
		t.Fatalf("unexpected normalized choice_q: %#v", qs["choice_q"])
	}
	sc, ok := qs["score_q"].ScoreCriteria()
	if !ok || len(sc) != 3 || sc[2] != "High" {
		t.Fatalf("unexpected normalized score_q: %#v", qs["score_q"])
	}
	if qs["noul_q"].Criteria != nil {
		t.Fatalf("expected nil criteria for noul question, got %#v", qs["noul_q"].Criteria)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir())
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	badDocNames := []string{
		"",
		"../secret.md",
		"../../etc/passwd",
		"sub/nested.md",
		`sub\nested.md`,
		".hidden.md",
		"not_markdown.txt",
		"foo..bar.md",
	}
	for _, bad := range badDocNames {
		if _, err := mgr.GetContextDoc(bad); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("GetContextDoc(%q): expected ErrInvalidName, got %v", bad, err)
		}
		if _, err := mgr.PutContextDoc(bad, "evil"); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("PutContextDoc(%q): expected ErrInvalidName, got %v", bad, err)
		}
		if err := mgr.DeleteContextDoc(bad); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("DeleteContextDoc(%q): expected ErrInvalidName, got %v", bad, err)
		}
		if err := mgr.AppendMarkdownBullet(bad, "evil"); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("AppendMarkdownBullet(%q): expected ErrInvalidName, got %v", bad, err)
		}
	}

	badIDs := []string{
		"",
		"../evil",
		"sub/flow",
		`sub\flow`,
		".hidden",
		"-leading-dash",
		"foo..bar",
		"with.yaml",
		"with.yml",
	}
	for _, bad := range badIDs {
		if _, err := mgr.GetAgent(bad); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("GetAgent(%q): expected ErrInvalidName, got %v", bad, err)
		}
		if _, err := mgr.GetFlow(bad); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("GetFlow(%q): expected ErrInvalidName, got %v", bad, err)
		}
		if _, err := mgr.PutFlowYAML(bad, "name: x\nnodes: []\nedges: []\n"); !errors.Is(err, workspace.ErrInvalidName) {
			t.Errorf("PutFlowYAML(%q): expected ErrInvalidName, got %v", bad, err)
		}
	}
}

func TestPrivatePermissionsAndPreservation(t *testing.T) {
	base := filepath.Join(t.TempDir(), "brain-root")
	// Pre-create loose 0755 directories to verify EnsureBootstrapped tightens them to 0700.
	if err := os.MkdirAll(filepath.Join(base, "context"), 0o755); err != nil {
		t.Fatalf("MkdirAll pre-existing: %v", err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatalf("Chmod base 0755: %v", err)
	}
	if err := os.Chmod(filepath.Join(base, "context"), 0o755); err != nil {
		t.Fatalf("Chmod context 0755: %v", err)
	}

	mgr := workspace.NewManager(base)
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	for _, dirPath := range []string{mgr.Dir(), mgr.ContextDir(), mgr.AgentsDir(), mgr.FlowsDir()} {
		st, err := os.Stat(dirPath)
		if err != nil {
			t.Fatalf("stat dir %s: %v", dirPath, err)
		}
		if got := st.Mode().Perm(); got != 0o700 {
			t.Errorf("dir %s mode = %04o, want 0700", dirPath, got)
		}
	}

	memPath := filepath.Join(mgr.ContextDir(), "learned_memory.md")
	agentPath := filepath.Join(mgr.AgentsDir(), "planner.yaml")
	flowPath := filepath.Join(mgr.FlowsDir(), "10-incidents.yaml")
	for _, fp := range []string{memPath, agentPath, flowPath} {
		st, err := os.Stat(fp)
		if err != nil {
			t.Fatalf("stat file %s: %v", fp, err)
		}
		if got := st.Mode().Perm(); got != 0o600 {
			t.Errorf("file %s mode = %04o, want 0600", fp, got)
		}
	}

	// AppendMarkdownBullet keeps 0600 (and tightens an overly permissive 0644 file back to 0600).
	if err := os.Chmod(memPath, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	if err := mgr.AppendMarkdownBullet("learned_memory.md", "Private memory fact"); err != nil {
		t.Fatalf("AppendMarkdownBullet: %v", err)
	}
	stMem, err := os.Stat(memPath)
	if err != nil {
		t.Fatalf("stat learned_memory.md after append: %v", err)
	}
	if got := stMem.Mode().Perm(); got != 0o600 {
		t.Fatalf("learned_memory.md mode after tightening rewrite = %04o, want 0600", got)
	}

	// Stricter owner-only mode (0400) is preserved across atomic rewrites and never widened.
	if err := os.Chmod(memPath, 0o400); err != nil {
		t.Fatalf("chmod 0400: %v", err)
	}
	if err := mgr.AppendMarkdownBullet("learned_memory.md", "Second fact preserving 0400"); err != nil {
		t.Fatalf("AppendMarkdownBullet on 0400 file: %v", err)
	}
	stStrict, err := os.Stat(memPath)
	if err != nil {
		t.Fatalf("stat learned_memory.md after strict rewrite: %v", err)
	}
	if got := stStrict.Mode().Perm(); got != 0o400 {
		t.Fatalf("learned_memory.md mode after strict rewrite = %04o, want 0400", got)
	}
}

func TestEnsureStarterFlowInstallsMissingAndPreservesCustomized(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir())
	if err := mgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	// Simulate an upgraded existing Brain workspace where 35-github-prs.yaml wasn't present yet.
	if err := mgr.DeleteFlow("35-github-prs"); err != nil {
		t.Fatalf("DeleteFlow 35-github-prs: %v", err)
	}
	if _, err := mgr.GetFlow("35-github-prs"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected 35-github-prs deleted, got %v", err)
	}

	// EnsureStarterFlow restores 35-github-prs atomically.
	if err := mgr.EnsureStarterFlow("35-github-prs"); err != nil {
		t.Fatalf("EnsureStarterFlow(35-github-prs): %v", err)
	}
	restored, err := mgr.GetFlow("35-github-prs")
	if err != nil {
		t.Fatalf("GetFlow 35-github-prs after EnsureStarterFlow: %v", err)
	}
	if restored.Name != "GitHub PR Reviews & CI Auto-Resolver" || restored.Priority != 35 || !restored.Enabled {
		t.Fatalf("unexpected restored 35-github-prs flow: %+v", restored)
	}

	// Customize 35-github-prs and confirm EnsureStarterFlow is idempotent and does NOT overwrite user edits.
	restored.Name = "Customized GitHub PR Flow"
	restored.Priority = 25
	if _, err := mgr.PutFlow(*restored); err != nil {
		t.Fatalf("PutFlow customized 35-github-prs: %v", err)
	}
	if err := mgr.EnsureStarterFlow("35-github-prs"); err != nil {
		t.Fatalf("second EnsureStarterFlow(35-github-prs): %v", err)
	}
	afterIdempotent, err := mgr.GetFlow("35-github-prs")
	if err != nil {
		t.Fatalf("GetFlow after second EnsureStarterFlow: %v", err)
	}
	if afterIdempotent.Name != "Customized GitHub PR Flow" || afterIdempotent.Priority != 25 {
		t.Fatalf("EnsureStarterFlow overwrote customized flow: %+v", afterIdempotent)
	}

	// Unknown starter flow ID returns ErrNotFound; invalid ID returns ErrInvalidName.
	if err := mgr.EnsureStarterFlow("nonexistent-starter"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown starter flow, got %v", err)
	}
	if err := mgr.EnsureStarterFlow("../bad"); !errors.Is(err, workspace.ErrInvalidName) {
		t.Fatalf("expected ErrInvalidName for invalid flow ID, got %v", err)
	}
}
