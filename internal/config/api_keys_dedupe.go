package config

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// DedupeAPIKeyGroups collapses duplicate upstream connections inside every
// api-keys group. Connections are duplicates when their name and base URL
// match; keys carried only by a later copy are merged into the first copy so a
// repeated save never drops credentials. It returns the number of removed
// connections.
func DedupeAPIKeyGroups(root *yaml.Node) int {
	groups := yamlPath(root, "api-keys")
	if groups == nil || groups.Kind != yaml.MappingNode {
		return 0
	}
	removed := 0
	for i := 0; i+1 < len(groups.Content); i += 2 {
		seq := groups.Content[i+1]
		if seq == nil || seq.Kind != yaml.SequenceNode {
			continue
		}
		removed += dedupeProviderSequence(seq)
	}
	return removed
}

func dedupeProviderSequence(seq *yaml.Node) int {
	first := make(map[string]*yaml.Node, len(seq.Content))
	out := make([]*yaml.Node, 0, len(seq.Content))
	removed := 0
	for _, item := range seq.Content {
		identity, ok := providerIdentity(item)
		if !ok {
			out = append(out, item)
			continue
		}
		kept, duplicate := first[identity]
		if !duplicate {
			first[identity] = item
			out = append(out, item)
			continue
		}
		mergeProviderKeys(kept, item)
		removed++
	}
	seq.Content = out
	return removed
}

func providerIdentity(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.MappingNode {
		return "", false
	}
	name := providerField(node, "name")
	if name == "" {
		return "", false
	}
	baseURL := strings.TrimRight(strings.TrimSpace(providerField(node, "base-url")), "/")
	return name + "\x00" + baseURL, true
}

func providerField(node *yaml.Node, key string) string {
	value := yamlPath(node, key)
	if value == nil || value.Kind != yaml.ScalarNode {
		return ""
	}
	return value.Value
}

// mergeProviderKeys appends every key of dup that kept does not already carry.
func mergeProviderKeys(kept, dup *yaml.Node) {
	dupKeys := yamlPath(dup, "keys")
	if dupKeys == nil || dupKeys.Kind != yaml.SequenceNode {
		return
	}
	keptKeys := yamlPath(kept, "keys")
	if keptKeys == nil {
		kept.Content = append(kept.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "keys"}, dupKeys)
		return
	}
	if keptKeys.Kind != yaml.SequenceNode {
		return
	}
	seen := make(map[string]struct{}, len(keptKeys.Content))
	for _, key := range keptKeys.Content {
		if identity := providerKeyIdentity(key); identity != "" {
			seen[identity] = struct{}{}
		}
	}
	for _, key := range dupKeys.Content {
		identity := providerKeyIdentity(key)
		if identity != "" {
			if _, exists := seen[identity]; exists {
				continue
			}
			seen[identity] = struct{}{}
		}
		keptKeys.Content = append(keptKeys.Content, key)
	}
}

func providerKeyIdentity(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	return providerField(node, "api-key")
}
