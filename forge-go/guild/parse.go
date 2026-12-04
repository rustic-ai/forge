package guild

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"gopkg.in/yaml.v3"
)

// ParseFile reads a YAML or JSON file, unmarshals it to a GuildSpec,
// and returns both the GuildSpec and the raw JSON bytes representing it.
func ParseFile(path string) (*protocol.GuildSpec, []byte, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read file %s: %w", path, err)
	}

	ext := strings.ToLower(filepath.Ext(path))

	var spec protocol.GuildSpec
	var rawJSON []byte

	switch ext {
	case ".yaml", ".yml":
		var rootNode yaml.Node
		if err := yaml.Unmarshal(content, &rootNode); err != nil {
			return nil, nil, fmt.Errorf("failed to unmarshal YAML %s: %w", path, err)
		}

		baseDir := filepath.Dir(path)
		if err := resolveYamlTags(&rootNode, baseDir, "", make(map[string]bool)); err != nil {
			return nil, nil, fmt.Errorf("failed to resolve modular guild tags: %w", err)
		}

		var body interface{}
		if err := rootNode.Decode(&body); err != nil {
			return nil, nil, fmt.Errorf("failed to decode revolved YAML node: %w", err)
		}

		rawJSON, err = json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal YAML body to JSON: %w", err)
		}
	case ".json":
		rawJSON = content
	default:
		return nil, nil, fmt.Errorf("unsupported file extension: %s", ext)
	}

	if err := json.Unmarshal(rawJSON, &spec); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal JSON into GuildSpec: %w", err)
	}

	return &spec, rawJSON, nil
}

// ResolveYAMLFile reads a YAML file and resolves its !include and !code tags.
// When root is not empty, every file the tags pull in must be inside root:
// absolute paths, ".." segments and symlinks that leave root are rejected.
// It returns the resolved document decoded into plain Go values.
func ResolveYAMLFile(path, root string) (interface{}, error) {
	if root != "" {
		if err := checkWithinRoot(path, root); err != nil {
			return nil, err
		}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read file %s: %w", path, err)
	}
	var rootNode yaml.Node
	if err := yaml.Unmarshal(content, &rootNode); err != nil {
		return nil, fmt.Errorf("failed to unmarshal YAML %s: %w", path, err)
	}
	if err := resolveYamlTags(&rootNode, filepath.Dir(path), root, map[string]bool{}); err != nil {
		return nil, err
	}
	var body interface{}
	if err := rootNode.Decode(&body); err != nil {
		return nil, fmt.Errorf("failed to decode resolved YAML %s: %w", path, err)
	}
	return body, nil
}

// checkWithinRoot rejects a tag target outside root, following symlinks.
func checkWithinRoot(target, root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if resolvedRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolvedRoot
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	resolved := absTarget
	if r, err := filepath.EvalSymlinks(absTarget); err == nil {
		resolved = r
	}
	if !isWithinRoot(resolved, absRoot) {
		return fmt.Errorf("%s is outside %s", target, root)
	}
	return nil
}

// resolveYamlTags recursively walks the parsed YAML AST to resolve !include and !code.
// A non-empty root confines every target to that folder.
func resolveYamlTags(node *yaml.Node, baseDir, root string, visited map[string]bool) error {
	switch node.ShortTag() {
	case "!include":
		if node.Kind != yaml.ScalarNode {
			return fmt.Errorf("!include tag must be on a scalar value (file path)")
		}

		targetPath, err := tagTarget(node.Value, baseDir, root)
		if err != nil {
			return err
		}

		if visited[targetPath] {
			return fmt.Errorf("circular include detected: %s", targetPath)
		}

		ext := strings.ToLower(filepath.Ext(targetPath))
		if ext != ".yaml" && ext != ".yml" {
			return fmt.Errorf("!include only supports .yaml or .yml files, found %s (use !code for texts)", ext)
		}

		content, err := os.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("failed to read included file %s: %w", targetPath, err)
		}

		var subNode yaml.Node
		if err := yaml.Unmarshal(content, &subNode); err != nil {
			return fmt.Errorf("failed to parse included YAML %s: %w", targetPath, err)
		}

		newVisited := maps.Clone(visited)
		newVisited[targetPath] = true

		if err := resolveYamlTags(&subNode, filepath.Dir(targetPath), root, newVisited); err != nil {
			return err
		}

		if subNode.Kind == yaml.DocumentNode && len(subNode.Content) > 0 {
			*node = *subNode.Content[0]
		}
		return nil

	case "!code":
		if node.Kind != yaml.ScalarNode {
			return fmt.Errorf("!code tag must be on a scalar value (file path)")
		}

		targetPath, err := tagTarget(node.Value, baseDir, root)
		if err != nil {
			return err
		}

		content, err := os.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("failed to read code file %s: %w", targetPath, err)
		}

		node.Tag = "!!str"
		node.Value = string(content)
		return nil
	}

	for _, child := range node.Content {
		if err := resolveYamlTags(child, baseDir, root, visited); err != nil {
			return err
		}
	}

	return nil
}

// tagTarget turns a tag's path into a file path, confined to root when set.
func tagTarget(value, baseDir, root string) (string, error) {
	if root != "" && filepath.IsAbs(value) {
		return "", fmt.Errorf("tag path %q must be relative to the file that uses it", value)
	}
	target := value
	if !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, target)
	}
	if root != "" {
		if err := checkWithinRoot(target, root); err != nil {
			return "", err
		}
	}
	return target, nil
}
