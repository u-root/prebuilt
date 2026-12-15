package spec

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gopkg.in/yaml.v3"
)

// UpdateSourcePin surgically updates source.ref and source.commit in the
// artifact.yaml file at specPath while preserving comments and formatting.
func UpdateSourcePin(specPath, newRef, newCommit string) (err error) {
	if err := validateGitCommit(newCommit); err != nil {
		return fmt.Errorf("update %s: %w", specPath, err)
	}
	if newRef != "" {
		if err := validateCLIArg("source.ref", newRef); err != nil {
			return fmt.Errorf("update %s: %w", specPath, err)
		}
	}

	raw, err := os.ReadFile(specPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", specPath, err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", specPath, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("update %s: expected top-level YAML mapping", specPath)
	}
	root := doc.Content[0]
	srcNode := findMappingValue(root, "source")
	if srcNode == nil || srcNode.Kind != yaml.MappingNode {
		return fmt.Errorf("update %s: missing source mapping", specPath)
	}

	if newRef != "" {
		setOrInsertScalar(srcNode, "ref", newRef, "commit")
	}
	setOrInsertScalar(srcNode, "commit", newCommit, "")

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("encode %s: %w", specPath, err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("encode %s: %w", specPath, err)
	}

	// Validate the rewritten YAML before replacing the original file.
	var check Artifact
	if err := yaml.Unmarshal(buf.Bytes(), &check); err != nil {
		return fmt.Errorf("validate updated %s: %w", specPath, err)
	}
	if err := check.Validate(); err != nil {
		return fmt.Errorf("validate updated %s: %w", specPath, err)
	}

	dir := filepath.Dir(specPath)
	tmp, err := os.CreateTemp(dir, ".artifact-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", specPath, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file for %s: %w", specPath, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file for %s: %w", specPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file for %s: %w", specPath, err)
	}
	if err := os.Rename(tmpPath, specPath); err != nil {
		return fmt.Errorf("replace %s: %w", specPath, err)
	}
	return nil
}

func findMappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setOrInsertScalar sets key=val in mapping m. If key does not exist, it is
// inserted before beforeKey (when non-empty and present) or appended.
func setOrInsertScalar(m *yaml.Node, key, val, beforeKey string) {
	if existing := findMappingValue(m, key); existing != nil {
		existing.Kind = yaml.ScalarNode
		existing.Tag = "!!str"
		existing.Value = val
		return
	}
	kNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	vNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val}
	if beforeKey != "" {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == beforeKey {
				m.Content = slices.Insert(m.Content, i, kNode, vNode)
				return
			}
		}
	}
	m.Content = append(m.Content, kNode, vNode)
}
