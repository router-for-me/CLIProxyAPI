package config

import (
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DedupeAPIKeyGroups collapses duplicate upstream connections inside every
// api-keys group. Connections are duplicates when their name, base URL, and
// every other field except keys match; keys carried only by a later copy are
// merged into the first copy so a repeated save never drops credentials. It
// returns the number of removed connections.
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

// providerIdentity covers the name, base URL, and every group policy field
// except keys. Connections that share a name and endpoint but differ in prefix,
// proxy, headers, models, retry, cooling, or pool settings are never collapsed,
// so merging cannot move keys under a different policy.
func providerIdentity(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.MappingNode {
		return "", false
	}
	name := providerField(node, "name")
	if name == "" {
		return "", false
	}
	baseURL := strings.TrimRight(strings.TrimSpace(providerField(node, "base-url")), "/")
	return name + "\x00" + baseURL + "\x00" + providerPolicyFingerprint(node), true
}

func providerPolicyFingerprint(node *yaml.Node) string {
	pairs := make([]string, 0, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if key == "keys" || key == "name" || key == "base-url" {
			continue
		}
		pairs = append(pairs, key+"="+fingerprintNode(node.Content[i+1]))
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ";")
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

// providerKeyIdentity fingerprints the whole key mapping, so one secret with
// different per-key overrides is preserved as a distinct entry instead of
// being discarded as a duplicate.
func providerKeyIdentity(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	return fingerprintNode(node)
}

// fingerprintNode renders a node as an order-independent string. Comments are
// excluded so cosmetic edits do not change identity.
func fingerprintNode(node *yaml.Node) string {
	if node == nil {
		return "~"
	}
	switch node.Kind {
	case yaml.MappingNode:
		pairs := make([]string, 0, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			pairs = append(pairs, node.Content[i].Value+"="+fingerprintNode(node.Content[i+1]))
		}
		sort.Strings(pairs)
		return "{" + strings.Join(pairs, ";") + "}"
	case yaml.SequenceNode:
		items := make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			items = append(items, fingerprintNode(item))
		}
		return "[" + strings.Join(items, ",") + "]"
	case yaml.AliasNode:
		return fingerprintNode(node.Alias)
	default:
		return node.Tag + "=" + node.Value
	}
}
