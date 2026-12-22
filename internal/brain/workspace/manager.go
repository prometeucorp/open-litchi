package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	validIDPattern       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	validMarkdownPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}\.md$`)
)

// Manager manages disk-synced Brain workspace files under <brain-dir>/{context,agents,flows}.
type Manager struct {
	dir string
	mu  sync.RWMutex
}

// NewManager constructs a workspace Manager rooted at dir.
func NewManager(dir string) *Manager {
	cleaned := strings.TrimSpace(dir)
	if cleaned != "" {
		cleaned = filepath.Clean(cleaned)
	}
	return &Manager{dir: cleaned}
}

// Dir returns the root --brain-dir path.
func (m *Manager) Dir() string {
	return m.dir
}

// ContextDir returns <brain-dir>/context.
func (m *Manager) ContextDir() string {
	return filepath.Join(m.dir, "context")
}

// AgentsDir returns <brain-dir>/agents.
func (m *Manager) AgentsDir() string {
	return filepath.Join(m.dir, "agents")
}

// FlowsDir returns <brain-dir>/flows.
func (m *Manager) FlowsDir() string {
	return filepath.Join(m.dir, "flows")
}

// EnsureBootstrapped creates context/, agents/, and flows/ subdirectories under
// <brain-dir>, populating starter Markdown/YAML templates in any empty subdirectory.
func (m *Manager) EnsureBootstrapped() error {
	if strings.TrimSpace(m.dir) == "" {
		return fmt.Errorf("%w: brain workspace directory is empty", ErrInvalidName)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("create brain workspace root %s: %w", m.dir, err)
	}
	if err := os.Chmod(m.dir, 0o700); err != nil {
		return fmt.Errorf("chmod brain workspace root %s: %w", m.dir, err)
	}

	for _, sub := range []string{m.ContextDir(), m.AgentsDir(), m.FlowsDir()} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return fmt.Errorf("create brain workspace dir %s: %w", sub, err)
		}
		if err := os.Chmod(sub, 0o700); err != nil {
			return fmt.Errorf("chmod brain workspace dir %s: %w", sub, err)
		}
	}

	hasCtx, err := dirHasMatchingFiles(m.ContextDir(), isMarkdownExt)
	if err != nil {
		return err
	}
	if !hasCtx {
		for _, sf := range starterContextDocs() {
			target, err := safeJoin(m.ContextDir(), sf.filename)
			if err != nil {
				return err
			}
			if err := writeFileAtomic(target, []byte(ensureTrailingNewline(sf.content))); err != nil {
				return err
			}
		}
	}

	hasAgents, err := dirHasMatchingFiles(m.AgentsDir(), isYAMLExt)
	if err != nil {
		return err
	}
	if !hasAgents {
		for _, sf := range starterAgentFiles() {
			target, err := safeJoin(m.AgentsDir(), sf.filename)
			if err != nil {
				return err
			}
			if err := writeFileAtomic(target, []byte(ensureTrailingNewline(sf.content))); err != nil {
				return err
			}
		}
	}

	hasFlows, err := dirHasMatchingFiles(m.FlowsDir(), isYAMLExt)
	if err != nil {
		return err
	}
	if !hasFlows {
		for _, sf := range starterFlowFiles() {
			target, err := safeJoin(m.FlowsDir(), sf.filename)
			if err != nil {
				return err
			}
			if err := writeFileAtomic(target, []byte(ensureTrailingNewline(sf.content))); err != nil {
				return err
			}
		}
	}

	return nil
}

// EnsureStarterFlow idempotently installs the built-in starter flow template matching flowID
// if no flow with that ID currently exists on disk under <brain-dir>/flows/.
// If the flow is already present on disk (including user-customized versions), it returns nil.
func (m *Manager) EnsureStarterFlow(flowID string) error {
	if strings.TrimSpace(m.dir) == "" {
		return fmt.Errorf("%w: brain workspace directory is empty", ErrInvalidName)
	}
	cleanID, err := sanitizeID(flowID)
	if err != nil {
		return err
	}

	var matched *starterFile
	for _, sf := range starterFlowFiles() {
		stem := stripYAMLExt(sf.filename)
		if stem == cleanID {
			cp := sf
			matched = &cp
			break
		}
		if spec, pErr := parseFlowYAMLInternal(sf.content, stem); pErr == nil && spec.ID == cleanID {
			cp := sf
			matched = &cp
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("starter flow %q: %w", cleanID, ErrNotFound)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, _, found, err := m.locateFlowPathLocked(cleanID); err != nil {
		return err
	} else if found {
		return nil
	}

	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("create brain workspace root %s: %w", m.dir, err)
	}
	if err := os.MkdirAll(m.FlowsDir(), 0o700); err != nil {
		return fmt.Errorf("create brain flows dir %s: %w", m.FlowsDir(), err)
	}

	target, err := safeJoin(m.FlowsDir(), matched.filename)
	if err != nil {
		return err
	}
	return writeFileAtomic(target, []byte(ensureTrailingNewline(matched.content)))
}

// ---------------------------------------------------------------------------
// Context Docs (<brain-dir>/context/*.md)
// ---------------------------------------------------------------------------

// ListContextDocs returns all Markdown documents in <brain-dir>/context/*.md sorted by Filename.
func (m *Manager) ListContextDocs() ([]ContextDoc, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	entries, err := os.ReadDir(m.ContextDir())
	if os.IsNotExist(err) {
		return []ContextDoc{}, nil
	}
	if err != nil {
		return nil, err
	}

	docs := make([]ContextDoc, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isMarkdownExt(name) {
			continue
		}
		if _, err := sanitizeMarkdownFilename(name); err != nil {
			continue
		}
		doc, err := readContextDocFromPath(filepath.Join(m.ContextDir(), name), name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		docs = append(docs, *doc)
	}

	sort.Slice(docs, func(i, j int) bool {
		return docs[i].Filename < docs[j].Filename
	})
	return docs, nil
}

// GetContextDoc reads a single Markdown document from <brain-dir>/context/<filename>.
func (m *Manager) GetContextDoc(filename string) (*ContextDoc, error) {
	cleanName, err := sanitizeMarkdownFilename(filename)
	if err != nil {
		return nil, err
	}
	target, err := safeJoin(m.ContextDir(), cleanName)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	doc, err := readContextDocFromPath(target, cleanName)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("context doc %q: %w", cleanName, ErrNotFound)
	}
	return doc, err
}

// PutContextDoc atomically creates or updates <brain-dir>/context/<filename>.
func (m *Manager) PutContextDoc(filename, content string) (*ContextDoc, error) {
	cleanName, err := sanitizeMarkdownFilename(filename)
	if err != nil {
		return nil, err
	}
	target, err := safeJoin(m.ContextDir(), cleanName)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	normalized := content
	if normalized != "" {
		normalized = ensureTrailingNewline(normalized)
	}
	if err := writeFileAtomic(target, []byte(normalized)); err != nil {
		return nil, err
	}
	return readContextDocFromPath(target, cleanName)
}

// DeleteContextDoc removes <brain-dir>/context/<filename>.
func (m *Manager) DeleteContextDoc(filename string) error {
	cleanName, err := sanitizeMarkdownFilename(filename)
	if err != nil {
		return err
	}
	target, err := safeJoin(m.ContextDir(), cleanName)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("context doc %q: %w", cleanName, ErrNotFound)
		}
		return err
	}
	return nil
}

// AppendMarkdownBullet atomically appends a single Markdown bullet ("- <line>") to
// <brain-dir>/context/<filename> (such as learned_memory.md or calibration_rules.md),
// creating the file with a clean heading if it does not exist yet.
func (m *Manager) AppendMarkdownBullet(filename, line string) error {
	cleanName, err := sanitizeMarkdownFilename(filename)
	if err != nil {
		return err
	}
	bullet := strings.TrimSpace(line)
	bullet = strings.TrimSpace(strings.TrimPrefix(bullet, "- "))
	bullet = strings.TrimSpace(strings.TrimPrefix(bullet, "* "))
	// Collapse internal newlines into single spaces so one bullet remains a clean list item.
	bullet = strings.Join(strings.Fields(strings.ReplaceAll(bullet, "\r", "")), " ")
	if bullet == "" {
		return fmt.Errorf("%w: markdown bullet line is empty", ErrInvalidSpec)
	}

	target, err := safeJoin(m.ContextDir(), cleanName)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	existing, err := os.ReadFile(target)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	var b strings.Builder
	if len(existing) == 0 {
		b.WriteString("# ")
		b.WriteString(extractMarkdownTitle(cleanName, ""))
		b.WriteString("\n\n")
	} else {
		text := strings.TrimRight(string(existing), " \t\r\n")
		b.WriteString(text)
		b.WriteString("\n")
	}
	b.WriteString("- ")
	b.WriteString(bullet)
	b.WriteString("\n")

	return writeFileAtomic(target, []byte(b.String()))
}

func readContextDocFromPath(path, filename string) (*ContextDoc, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	content := string(data)
	return &ContextDoc{
		Filename:  filename,
		Title:     extractMarkdownTitle(filename, content),
		Content:   content,
		UpdatedAt: info.ModTime().UTC(),
	}, nil
}

// ---------------------------------------------------------------------------
// Agents (<brain-dir>/agents/*.yaml)
// ---------------------------------------------------------------------------

// ParseAgentYAML delegates to package-level ParseAgentYAML and validates the parsed spec.
func (m *Manager) ParseAgentYAML(rawYAML string) (*AgentSpec, error) {
	spec, err := ParseAgentYAML(rawYAML)
	if err != nil {
		return nil, err
	}
	if err := ValidateAgentSpec(*spec); err != nil {
		return nil, err
	}
	return spec, nil
}

// ListAgents reads all agent specs under <brain-dir>/agents/*.yaml sorted by ID ASC,
// always populating RawYAML.
func (m *Manager) ListAgents() ([]AgentSpec, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	entries, err := os.ReadDir(m.AgentsDir())
	if os.IsNotExist(err) {
		return []AgentSpec{}, nil
	}
	if err != nil {
		return nil, err
	}

	agents := make([]AgentSpec, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isYAMLExt(name) {
			continue
		}
		stem := stripYAMLExt(name)
		if _, err := sanitizeID(stem); err != nil {
			continue
		}
		spec, err := readAgentFromPath(filepath.Join(m.AgentsDir(), name), stem)
		if err != nil {
			return nil, fmt.Errorf("load agent %s: %w", name, err)
		}
		agents = append(agents, *spec)
	}

	sort.Slice(agents, func(i, j int) bool {
		return agents[i].ID < agents[j].ID
	})
	return agents, nil
}

// GetAgent loads a single AgentSpec by ID, always populating RawYAML.
func (m *Manager) GetAgent(id string) (*AgentSpec, error) {
	cleanID, err := sanitizeID(id)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	path, stem, found, err := m.locateAgentPathLocked(cleanID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("agent %q: %w", cleanID, ErrNotFound)
	}
	return readAgentFromPath(path, stem)
}

// PutAgent validates, serializes to YAML, and atomically writes an AgentSpec to disk,
// returning the normalized AgentSpec with RawYAML populated.
func (m *Manager) PutAgent(spec AgentSpec) (*AgentSpec, error) {
	normalizeAgentSpec(&spec)
	if err := ValidateAgentSpec(spec); err != nil {
		return nil, err
	}
	yamlText, err := MarshalAgentYAML(spec)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	target, err := m.resolveWriteAgentPathLocked(spec.ID)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(target, []byte(yamlText)); err != nil {
		return nil, err
	}
	spec.RawYAML = yamlText
	return &spec, nil
}

// PutAgentYAML parses, validates, and atomically saves raw YAML for an agent.
// If id is non-empty, it must be a valid safe ID and either match the YAML's id field
// or supply the id when omitted from rawYAML.
func (m *Manager) PutAgentYAML(id, rawYAML string) (*AgentSpec, error) {
	var cleanID string
	if strings.TrimSpace(id) != "" {
		var err error
		cleanID, err = sanitizeID(id)
		if err != nil {
			return nil, err
		}
	}

	spec, err := ParseAgentYAML(rawYAML)
	if err != nil {
		return nil, err
	}
	injectedID := false
	if cleanID != "" {
		if spec.ID == "" {
			spec.ID = cleanID
			normalizeAgentSpec(spec)
			injectedID = true
		} else if spec.ID != cleanID {
			return nil, fmt.Errorf("%w: agent yaml id %q does not match %q", ErrInvalidSpec, spec.ID, cleanID)
		}
	}
	if err := ValidateAgentSpec(*spec); err != nil {
		return nil, err
	}

	yamlToWrite := ensureTrailingNewline(rawYAML)
	if injectedID {
		yamlToWrite, err = MarshalAgentYAML(*spec)
		if err != nil {
			return nil, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	target, err := m.resolveWriteAgentPathLocked(spec.ID)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(target, []byte(yamlToWrite)); err != nil {
		return nil, err
	}
	spec.RawYAML = yamlToWrite
	return spec, nil
}

// DeleteAgent removes an agent YAML file by ID.
func (m *Manager) DeleteAgent(id string) error {
	cleanID, err := sanitizeID(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	path, _, found, err := m.locateAgentPathLocked(cleanID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("agent %q: %w", cleanID, ErrNotFound)
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("agent %q: %w", cleanID, ErrNotFound)
		}
		return err
	}
	return nil
}

func readAgentFromPath(path, fallbackID string) (*AgentSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw := string(data)
	spec, err := ParseAgentYAML(raw)
	if err != nil {
		return nil, err
	}
	if spec.ID == "" {
		spec.ID = fallbackID
		normalizeAgentSpec(spec)
	}
	if err := ValidateAgentSpec(*spec); err != nil {
		return nil, err
	}
	spec.RawYAML = ensureTrailingNewline(raw)
	return spec, nil
}

func (m *Manager) locateAgentPathLocked(cleanID string) (path string, stem string, found bool, err error) {
	for _, ext := range []string{".yaml", ".yml"} {
		candidate, jErr := safeJoin(m.AgentsDir(), cleanID+ext)
		if jErr != nil {
			return "", "", false, jErr
		}
		if info, sErr := os.Stat(candidate); sErr == nil && !info.IsDir() {
			return candidate, cleanID, true, nil
		}
	}

	entries, rErr := os.ReadDir(m.AgentsDir())
	if os.IsNotExist(rErr) {
		return "", "", false, nil
	}
	if rErr != nil {
		return "", "", false, rErr
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !isYAMLExt(entry.Name()) {
			continue
		}
		st := stripYAMLExt(entry.Name())
		if _, sErr := sanitizeID(st); sErr != nil {
			continue
		}
		full := filepath.Join(m.AgentsDir(), entry.Name())
		spec, pErr := readAgentFromPath(full, st)
		if pErr == nil && spec.ID == cleanID {
			return full, st, true, nil
		}
	}
	return "", "", false, nil
}

func (m *Manager) resolveWriteAgentPathLocked(cleanID string) (string, error) {
	if existing, _, found, err := m.locateAgentPathLocked(cleanID); err != nil {
		return "", err
	} else if found {
		return existing, nil
	}
	return safeJoin(m.AgentsDir(), cleanID+".yaml")
}

// ---------------------------------------------------------------------------
// Flows (<brain-dir>/flows/*.yaml)
// ---------------------------------------------------------------------------

// ParseFlowYAML delegates to package-level ParseFlowYAML, validating the DAG nodes/edges
// and populating RawYAML.
func (m *Manager) ParseFlowYAML(rawYAML string) (*FlowSpec, error) {
	return ParseFlowYAML(rawYAML)
}

// ListFlows reads all flow specs under <brain-dir>/flows/*.yaml sorted by Priority ASC, ID ASC,
// always populating RawYAML.
func (m *Manager) ListFlows() ([]FlowSpec, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	entries, err := os.ReadDir(m.FlowsDir())
	if os.IsNotExist(err) {
		return []FlowSpec{}, nil
	}
	if err != nil {
		return nil, err
	}

	flows := make([]FlowSpec, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isYAMLExt(name) {
			continue
		}
		stem := stripYAMLExt(name)
		if _, err := sanitizeID(stem); err != nil {
			continue
		}
		spec, err := readFlowFromPath(filepath.Join(m.FlowsDir(), name), stem)
		if err != nil {
			return nil, fmt.Errorf("load flow %s: %w", name, err)
		}
		flows = append(flows, *spec)
	}

	sort.Slice(flows, func(i, j int) bool {
		if flows[i].Priority != flows[j].Priority {
			return flows[i].Priority < flows[j].Priority
		}
		return flows[i].ID < flows[j].ID
	})
	return flows, nil
}

// GetFlow loads a single FlowSpec by ID, always populating RawYAML.
func (m *Manager) GetFlow(id string) (*FlowSpec, error) {
	cleanID, err := sanitizeID(id)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	path, stem, found, err := m.locateFlowPathLocked(cleanID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("flow %q: %w", cleanID, ErrNotFound)
	}
	return readFlowFromPath(path, stem)
}

// PutFlow validates, serializes to YAML, and atomically writes a FlowSpec to disk,
// returning the normalized FlowSpec with RawYAML populated.
func (m *Manager) PutFlow(spec FlowSpec) (*FlowSpec, error) {
	normalizeFlowSpec(&spec)
	if err := ValidateFlowSpec(spec); err != nil {
		return nil, err
	}
	yamlText, err := MarshalFlowYAML(spec)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	target, err := m.resolveWriteFlowPathLocked(spec.ID)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(target, []byte(yamlText)); err != nil {
		return nil, err
	}
	spec.RawYAML = yamlText
	if info, sErr := os.Stat(target); sErr == nil {
		spec.UpdatedAt = info.ModTime().UTC()
	} else {
		spec.UpdatedAt = time.Now().UTC()
	}
	return &spec, nil
}

// PutFlowYAML parses, validates, and atomically saves raw YAML for a flow,
// returning the parsed FlowSpec with RawYAML populated.
func (m *Manager) PutFlowYAML(id, rawYAML string) (*FlowSpec, error) {
	var cleanID string
	if strings.TrimSpace(id) != "" {
		var err error
		cleanID, err = sanitizeID(id)
		if err != nil {
			return nil, err
		}
	}

	var rawSpec FlowSpec
	if strings.TrimSpace(rawYAML) == "" {
		return nil, fmt.Errorf("%w: empty flow yaml", ErrInvalidSpec)
	}

	spec, err := parseFlowYAMLInternal(rawYAML, cleanID)
	if err != nil {
		return nil, err
	}
	if cleanID != "" && spec.ID != cleanID {
		return nil, fmt.Errorf("%w: flow yaml id %q does not match %q", ErrInvalidSpec, spec.ID, cleanID)
	}

	// Check whether rawYAML omitted `id:` and inherited cleanID; if so, marshal canonical YAML so disk file carries `id:`.
	yamlToWrite := ensureTrailingNewline(rawYAML)
	if cleanID != "" && !yamlHasTopLevelID(rawYAML, &rawSpec) {
		yamlToWrite, err = MarshalFlowYAML(*spec)
		if err != nil {
			return nil, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	target, err := m.resolveWriteFlowPathLocked(spec.ID)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(target, []byte(yamlToWrite)); err != nil {
		return nil, err
	}
	spec.RawYAML = yamlToWrite
	if info, sErr := os.Stat(target); sErr == nil {
		spec.UpdatedAt = info.ModTime().UTC()
	} else {
		spec.UpdatedAt = time.Now().UTC()
	}
	return spec, nil
}

func yamlHasTopLevelID(rawYAML string, probe *FlowSpec) bool {
	// ParseFlowYAML without fallback checks if top-level id was explicitly provided.
	parsed, err := ParseFlowYAML(rawYAML)
	if err != nil || parsed == nil {
		_ = probe
		return false
	}
	return strings.TrimSpace(parsed.ID) != ""
}

// DeleteFlow removes a flow YAML file by ID.
func (m *Manager) DeleteFlow(id string) error {
	cleanID, err := sanitizeID(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	path, _, found, err := m.locateFlowPathLocked(cleanID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("flow %q: %w", cleanID, ErrNotFound)
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("flow %q: %w", cleanID, ErrNotFound)
		}
		return err
	}
	return nil
}

func readFlowFromPath(path, fallbackID string) (*FlowSpec, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw := string(data)
	spec, err := parseFlowYAMLInternal(raw, fallbackID)
	if err != nil {
		return nil, err
	}
	spec.RawYAML = ensureTrailingNewline(raw)
	spec.UpdatedAt = info.ModTime().UTC()
	return spec, nil
}

func (m *Manager) locateFlowPathLocked(cleanID string) (path string, stem string, found bool, err error) {
	for _, ext := range []string{".yaml", ".yml"} {
		candidate, jErr := safeJoin(m.FlowsDir(), cleanID+ext)
		if jErr != nil {
			return "", "", false, jErr
		}
		if info, sErr := os.Stat(candidate); sErr == nil && !info.IsDir() {
			// Verify the file either has matching ID or empty ID defaulting to stem.
			if spec, pErr := readFlowFromPath(candidate, cleanID); pErr == nil && spec.ID == cleanID {
				return candidate, cleanID, true, nil
			}
		}
	}

	entries, rErr := os.ReadDir(m.FlowsDir())
	if os.IsNotExist(rErr) {
		return "", "", false, nil
	}
	if rErr != nil {
		return "", "", false, rErr
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !isYAMLExt(entry.Name()) {
			continue
		}
		st := stripYAMLExt(entry.Name())
		if _, sErr := sanitizeID(st); sErr != nil {
			continue
		}
		full := filepath.Join(m.FlowsDir(), entry.Name())
		spec, pErr := readFlowFromPath(full, st)
		if pErr == nil && spec.ID == cleanID {
			return full, st, true, nil
		}
	}
	return "", "", false, nil
}

func (m *Manager) resolveWriteFlowPathLocked(cleanID string) (string, error) {
	if existing, _, found, err := m.locateFlowPathLocked(cleanID); err != nil {
		return "", err
	} else if found {
		return existing, nil
	}
	return safeJoin(m.FlowsDir(), cleanID+".yaml")
}

// ---------------------------------------------------------------------------
// Path Sanitization & Atomic Disk Helpers
// ---------------------------------------------------------------------------

func sanitizeMarkdownFilename(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("%w: filename is required", ErrInvalidName)
	}
	if strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: illegal path characters in %q", ErrInvalidName, name)
	}
	if filepath.Base(trimmed) != trimmed {
		return "", fmt.Errorf("%w: filename %q must not contain directory segments", ErrInvalidName, name)
	}
	if !validMarkdownPattern.MatchString(trimmed) {
		return "", fmt.Errorf("%w: filename %q must match [a-zA-Z0-9._-]+.md", ErrInvalidName, name)
	}
	return trimmed, nil
}

func sanitizeID(id string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "", fmt.Errorf("%w: id is required", ErrInvalidName)
	}
	if strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: illegal path characters in id %q", ErrInvalidName, id)
	}
	if filepath.Base(trimmed) != trimmed {
		return "", fmt.Errorf("%w: id %q must not contain directory segments", ErrInvalidName, id)
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
		return "", fmt.Errorf("%w: id %q must not include .yaml/.yml extension", ErrInvalidName, id)
	}
	if !validIDPattern.MatchString(trimmed) {
		return "", fmt.Errorf("%w: id %q must match [a-zA-Z0-9][a-zA-Z0-9._-]*", ErrInvalidName, id)
	}
	return trimmed, nil
}

func safeJoin(baseDir, cleanChild string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", fmt.Errorf("%w: base workspace directory is empty", ErrInvalidName)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(filepath.Join(absBase, cleanChild))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(rel, string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path %q escapes workspace subdirectory", ErrInvalidName, cleanChild)
	}
	return absTarget, nil
}

func writeFileAtomic(destPath string, data []byte) error {
	parent := filepath.Dir(destPath)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", parent, err)
	}

	targetMode := os.FileMode(0o600)
	if st, err := os.Stat(destPath); err == nil && st.Mode().IsRegular() {
		if masked := st.Mode().Perm() & 0o600; masked != 0 {
			targetMode = masked
		}
	}

	tmp, err := os.CreateTemp(parent, ".tmp-brain-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", parent, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(targetMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, destPath, err)
	}
	cleanup = false
	return nil
}

func dirHasMatchingFiles(dir string, match func(name string) bool) (bool, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if match(entry.Name()) {
			return true, nil
		}
	}
	return false, nil
}

func isMarkdownExt(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".md")
}

func isYAMLExt(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

func stripYAMLExt(name string) string {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".yaml") {
		return name[:len(name)-len(".yaml")]
	}
	if strings.HasSuffix(lower, ".yml") {
		return name[:len(name)-len(".yml")]
	}
	return name
}
