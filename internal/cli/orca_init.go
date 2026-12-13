package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// OrcaInitOptions configures `litchi orca init`.
type OrcaInitOptions struct {
	Project       string
	Dir           string
	RecipeID      string
	RecipeName    string
	SyncLocalAuth bool
	ForwardPorts  bool
}

// OrcaInitResult reports files written by `litchi orca init`.
type OrcaInitResult struct {
	OrcaYAMLPath string
	ScriptPaths  []string
	Merged       bool
}

// InitOrcaWorkspace writes or merges orca.yaml and scaffolds the 4 executable
// POSIX wrapper scripts under .orca/litchi-{create,suspend,resume,destroy}.sh.
func InitOrcaWorkspace(opts OrcaInitOptions) (*OrcaInitResult, error) {
	project := strings.TrimSpace(opts.Project)
	if project == "" {
		return nil, errUsage{msg: "--project is required"}
	}
	if strings.ContainsAny(project, "\r\n\x00") {
		return nil, errUsage{msg: "--project must not contain control characters"}
	}

	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = "."
	}
	recipeID := strings.TrimSpace(opts.RecipeID)
	if recipeID == "" {
		recipeID = "open-litchi"
	}
	if err := ValidateRecipeID(recipeID); err != nil {
		return nil, errUsage{msg: err.Error()}
	}

	recipeName := strings.TrimSpace(opts.RecipeName)
	if recipeName == "" {
		recipeName = fmt.Sprintf("Open Litchi VM (%s)", project)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create target directory %s: %w", dir, err)
	}
	orcaDir := filepath.Join(dir, ".orca")
	if err := os.MkdirAll(orcaDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", orcaDir, err)
	}

	createExtra := ""
	resumeExtra := ""
	if opts.ForwardPorts {
		createExtra += " --forward-ports"
		resumeExtra += " --forward-ports"
	}
	if opts.SyncLocalAuth {
		createExtra += " --sync-local-auth"
		resumeExtra += " --sync-local-auth"
	}

	scripts := []struct {
		name    string
		content string
	}{
		{
			name: "litchi-create.sh",
			content: fmt.Sprintf("#!/usr/bin/env sh\nset -eu\nexec litchi env create --project %s --orca-json%s \"$@\"\n",
				shellQuoteArg(project), createExtra),
		},
		{
			name:    "litchi-suspend.sh",
			content: "#!/usr/bin/env sh\nset -eu\nexec litchi env suspend \"$@\"\n",
		},
		{
			name: "litchi-resume.sh",
			content: fmt.Sprintf("#!/usr/bin/env sh\nset -eu\nexec litchi env resume --orca-json%s \"$@\"\n",
				resumeExtra),
		},
		{
			name:    "litchi-destroy.sh",
			content: "#!/usr/bin/env sh\nset -eu\nexec litchi env destroy \"$@\"\n",
		},
	}

	writtenScripts := make([]string, 0, len(scripts))
	for _, s := range scripts {
		p := filepath.Join(orcaDir, s.name)
		if err := atomicWriteFile(p, []byte(s.content), 0o755); err != nil {
			return nil, fmt.Errorf("write %s: %w", p, err)
		}
		writtenScripts = append(writtenScripts, p)
	}

	orcaYAMLPath := filepath.Join(dir, "orca.yaml")
	merged, err := upsertOrcaYAML(orcaYAMLPath, recipeID, recipeName)
	if err != nil {
		return nil, err
	}

	return &OrcaInitResult{
		OrcaYAMLPath: orcaYAMLPath,
		ScriptPaths:  writtenScripts,
		Merged:       merged,
	}, nil
}

func upsertOrcaYAML(path, recipeID, recipeName string) (bool, error) {
	var doc yaml.Node
	existed := false

	existing, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
	} else if len(bytes.TrimSpace(existing)) > 0 {
		existed = true
		if err := yaml.Unmarshal(existing, &doc); err != nil {
			return false, fmt.Errorf("parse existing %s: %w", path, err)
		}
	}

	var root *yaml.Node
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		root = doc.Content[0]
		if root.Kind != yaml.MappingNode {
			return false, fmt.Errorf("existing %s root must be a YAML mapping", path)
		}
	} else {
		root = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		doc = yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{root},
		}
	}

	recipeNode := buildOrcaRecipeNode(recipeID, recipeName)

	// Locate or create `environmentRecipes` sequence node.
	var recipesSeq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "environmentRecipes" {
			recipesSeq = root.Content[i+1]
			if recipesSeq.Kind == yaml.ScalarNode && recipesSeq.Tag == "!!null" {
				recipesSeq.Kind = yaml.SequenceNode
				recipesSeq.Tag = "!!seq"
				recipesSeq.Value = ""
				recipesSeq.Content = nil
			}
			if recipesSeq.Kind != yaml.SequenceNode {
				return false, fmt.Errorf("existing %s has non-list environmentRecipes", path)
			}
			break
		}
	}

	if recipesSeq == nil {
		recipesSeq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content,
			yamlScalar("environmentRecipes"),
			recipesSeq,
		)
	}

	replaced := false
	for i, item := range recipesSeq.Content {
		if item.Kind == yaml.MappingNode && yamlMappingValue(item, "id") == recipeID {
			recipesSeq.Content[i] = recipeNode
			replaced = true
			break
		}
	}
	if !replaced {
		recipesSeq.Content = append(recipesSeq.Content, recipeNode)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return false, fmt.Errorf("encode %s: %w", path, err)
	}
	if err := enc.Close(); err != nil {
		return false, fmt.Errorf("close yaml encoder for %s: %w", path, err)
	}

	if err := atomicWriteFile(path, buf.Bytes(), 0o644); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return existed, nil
}

func buildOrcaRecipeNode(recipeID, recipeName string) *yaml.Node {
	passEnv := &yaml.Node{
		Kind: yaml.SequenceNode,
		Tag:  "!!seq",
		Content: []*yaml.Node{
			yamlScalar("LITCHI_*"),
			yamlScalar("SSH_AUTH_SOCK"),
		},
	}

	timeouts := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			yamlScalar("create"), yamlInt("300"),
			yamlScalar("suspend"), yamlInt("60"),
			yamlScalar("resume"), yamlInt("180"),
			yamlScalar("destroy"), yamlInt("60"),
		},
	}

	return &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			yamlScalar("id"), yamlScalar(recipeID),
			yamlScalar("name"), yamlScalar(recipeName),
			yamlScalar("create"), yamlScalar("./.orca/litchi-create.sh"),
			yamlScalar("suspend"), yamlScalar("./.orca/litchi-suspend.sh"),
			yamlScalar("resume"), yamlScalar("./.orca/litchi-resume.sh"),
			yamlScalar("destroy"), yamlScalar("./.orca/litchi-destroy.sh"),
			yamlScalar("passEnv"), passEnv,
			yamlScalar("timeoutSeconds"), timeouts,
		},
	}
}

func yamlScalar(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func yamlInt(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: v}
}

func yamlMappingValue(m *yaml.Node, key string) string {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1].Value
		}
	}
	return ""
}
