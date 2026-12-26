package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func parseDedupeDoc(t *testing.T, src string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if len(doc.Content) == 0 {
		t.Fatalf("empty document")
	}
	return doc.Content[0]
}

func sequenceEntries(t *testing.T, root *yaml.Node, path string) []*yaml.Node {
	t.Helper()
	seq := yamlPath(root, path)
	if seq == nil {
		return nil
	}
	if seq.Kind != yaml.SequenceNode {
		t.Fatalf("%s is not a sequence", path)
	}
	return seq.Content
}

func providerKeys(t *testing.T, entry *yaml.Node) []string {
	t.Helper()
	keys := yamlPath(entry, "keys")
	if keys == nil {
		return nil
	}
	if keys.Kind != yaml.SequenceNode {
		t.Fatalf("keys is not a sequence")
	}
	out := make([]string, 0, len(keys.Content))
	for _, key := range keys.Content {
		out = append(out, providerField(key, "api-key"))
	}
	return out
}

func TestDedupeAPIKeyGroupsMergesDuplicateConnections(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-one
    - name: apikey_claude
      base-url: https://api.apikey.fan/
      keys:
        - api-key: key-two
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-one
    - name: other
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-three
`)

	if removed := DedupeAPIKeyGroups(root); removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	entries := sequenceEntries(t, root, "api-keys.claude")
	if len(entries) != 2 {
		t.Fatalf("claude entries = %d, want 2", len(entries))
	}
	if name := providerField(entries[0], "name"); name != "apikey_claude" {
		t.Fatalf("first entry name = %q", name)
	}
	keys := providerKeys(t, entries[0])
	if len(keys) != 2 || keys[0] != "key-one" || keys[1] != "key-two" {
		t.Fatalf("merged keys = %v, want [key-one key-two]", keys)
	}
	if name := providerField(entries[1], "name"); name != "other" {
		t.Fatalf("second entry name = %q, want other", name)
	}
}

func TestDedupeAPIKeyGroupsKeepsDifferentBaseURLs(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  gemini:
    - name: apikey
      base-url: https://one.example
      keys:
        - api-key: key-one
    - name: apikey
      base-url: https://two.example
      keys:
        - api-key: key-two
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.gemini"); len(entries) != 2 {
		t.Fatalf("gemini entries = %d, want 2", len(entries))
	}
}

func TestDedupeAPIKeyGroupsLeavesUnnamedEntries(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  codex:
    - base-url: https://one.example
      keys:
        - api-key: key-one
    - base-url: https://one.example
      keys:
        - api-key: key-two
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.codex"); len(entries) != 2 {
		t.Fatalf("codex entries = %d, want 2", len(entries))
	}
}

func TestDedupeAPIKeyGroupsNoGroups(t *testing.T) {
	for _, src := range []string{
		"access:\n  api-keys:\n    - client-key\n",
		"api-keys:\n  - client-key\n",
		"server:\n  port: 8317\n",
	} {
		root := parseDedupeDoc(t, src)
		if removed := DedupeAPIKeyGroups(root); removed != 0 {
			t.Fatalf("src %q removed = %d, want 0", src, removed)
		}
	}
}

func TestDedupeAPIKeyGroupsIsIdempotent(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  openai-compatibility:
    - name: duplicate
      base-url: https://api.example
      keys:
        - api-key: key-one
    - name: duplicate
      base-url: https://api.example
      keys:
        - api-key: key-one
`)
	if removed := DedupeAPIKeyGroups(root); removed != 1 {
		t.Fatalf("first pass removed = %d, want 1", removed)
	}
	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("second pass removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.openai-compatibility"); len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
}

func TestDedupeAPIKeyGroupsKeepsDifferentGroupPolicy(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      priority: 10
      keys:
        - api-key: key-one
    - name: apikey_claude
      base-url: https://api.apikey.fan
      priority: 20
      keys:
        - api-key: key-two
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	entries := sequenceEntries(t, root, "api-keys.claude")
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
}

func TestDedupeAPIKeyGroupsKeepsKeyOverrides(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: shared
          weight: 1
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: shared
          weight: 5
`)

	if removed := DedupeAPIKeyGroups(root); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	entries := sequenceEntries(t, root, "api-keys.claude")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	keys := yamlPath(entries[0], "keys")
	if keys == nil || keys.Kind != yaml.SequenceNode || len(keys.Content) != 2 {
		t.Fatalf("keys = %#v, want two variants", keys)
	}
	if got := providerField(keys.Content[0], "weight"); got != "1" {
		t.Fatalf("first weight = %q, want 1", got)
	}
	if got := providerField(keys.Content[1], "weight"); got != "5" {
		t.Fatalf("second weight = %q, want 5", got)
	}
}

func TestDedupeAPIKeyGroupsKeepsMalformedDuplicateKeys(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-one
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        api-key: key-two
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.claude"); len(entries) != 2 {
		t.Fatalf("entries = %d, want both entries kept for validation", len(entries))
	}
}

func TestDedupeAPIKeyGroupsKeepsDuplicatesWithMissingKeys(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-one
    - name: apikey_claude
      base-url: https://api.apikey.fan
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.claude"); len(entries) != 2 {
		t.Fatalf("entries = %d, want both entries kept for validation", len(entries))
	}
}

func TestDedupeAPIKeyGroupsKeepsNonScalarBaseURL(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: key-one
    - name: apikey_claude
      base-url:
        - https://api.apikey.fan
      keys:
        - api-key: key-two
`)

	if removed := DedupeAPIKeyGroups(root); removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if entries := sequenceEntries(t, root, "api-keys.claude"); len(entries) != 2 {
		t.Fatalf("entries = %d, want both entries kept for validation", len(entries))
	}
}

func TestDedupeAPIKeyGroupsFingerprintHasNoCollisions(t *testing.T) {
	root := parseDedupeDoc(t, `
api-keys:
  claude:
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: "x;weight=!!int=5"
    - name: apikey_claude
      base-url: https://api.apikey.fan
      keys:
        - api-key: x
          weight: 5
`)

	if removed := DedupeAPIKeyGroups(root); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	entries := sequenceEntries(t, root, "api-keys.claude")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	keys := yamlPath(entries[0], "keys")
	if keys == nil || keys.Kind != yaml.SequenceNode || len(keys.Content) != 2 {
		t.Fatalf("keys = %#v, want both distinct key mappings", keys)
	}
}
