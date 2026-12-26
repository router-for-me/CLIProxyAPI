package config

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v4"
)

// SaveConfigPreserveComments writes the config back to YAML. Only the differences
// between the file's current effective config and cfg are spliced into the file's
// own text, at the locations (legacy or v8 spelling) it already uses, so comments,
// blank lines, unknown keys and absent defaults are left exactly as they were.
//
// migrateV8 migrates a file that is not v8 yet to the v8 layout; a v8 file is never
// migrated again. A successful save also synchronizes cfg's OAuth scope with the
// file it wrote, so runtime snapshots match what a reload of that file gives.
func SaveConfigPreserveComments(configFile string, cfg *Config, migrateV8 ...bool) error {
	var saved *Config
	var ignored []string
	err := withConfigFile(configFile, configWrite, func(file *lockedConfigFile) error {
		data, cfgAfter, sections, errRender := renderConfigSave(file.snapshot.data, cfg, len(migrateV8) > 0 && migrateV8[0])
		if errRender != nil {
			return errRender
		}
		if _, errWrite := file.replace(data); errWrite != nil {
			return errWrite
		}
		saved, ignored = cfgAfter, sections
		return nil
	})
	if err != nil {
		return err
	}
	WarnIgnoredV8Sections(ignored)
	// Keep runtime-only values intact and publish scope only after the write succeeds.
	cfg.OAuthOnlyFields = saved.OAuthOnlyFields
	return nil
}

// renderConfigSave patches only what changed. The layout migration runs solely
// for a file that is not v8 yet and only when the caller asks for it. The returned
// config is the one loaded from the bytes to write.
// The returned sections are keys the runtime ignores; the caller reports them once the write succeeded.
func renderConfigSave(data []byte, persistCfg *Config, migrating bool) ([]byte, *Config, []string, error) {
	patched, saved, err := renderConfigSavePatched(data, persistCfg)
	if err != nil || !migrating || isV8ConfigData(data) {
		return patched, saved, nil, err
	}
	normalized, _, ignored, err := normalizeConfigLayout(patched, true)
	if err != nil {
		return nil, nil, nil, err
	}
	want, err := validateStartupConfig(patched, false)
	if err != nil {
		return nil, nil, nil, err
	}
	wanted, err := encodeSettings(want.cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	migrated, err := verifySavedConfig(normalized, len(want.docs), wanted)
	if err != nil {
		return nil, nil, nil, err
	}
	return normalized, migrated, ignored, nil
}

func isV8ConfigData(data []byte) bool {
	docs, err := decodeConfigStream(data)
	if err != nil || len(docs) == 0 || docs[0].Content[0].Kind != yaml.MappingNode {
		return false
	}
	return IsV8ConfigLayout(expandConfigAliases(docs[0].Content[0]))
}

// SaveConfigPreserveCommentsUpdateNestedScalar updates a nested scalar key path like ["a","b"]
// while preserving comments and positions.
func SaveConfigPreserveCommentsUpdateNestedScalar(configFile string, path []string, value string) error {
	if len(path) == 0 {
		return fmt.Errorf("config scalar path must not be empty")
	}
	return withConfigFile(configFile, configWrite, func(file *lockedConfigFile) error {
		data := file.snapshot.data
		docs, errDecode := decodeConfigStream(data)
		if errDecode != nil {
			return errDecode
		}
		if len(docs) == 0 || docs[0].Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("expected root mapping node")
		}
		setConfigScalar(docs[0].Content[0], path, value)
		updated, errEncode := renderConfigDocument(data, docs[0])
		if errEncode != nil {
			return errEncode
		}
		closed, errParse := decodeConfigStream(updated)
		if errParse != nil {
			return errParse
		}
		if len(closed) != len(docs) {
			return fmt.Errorf("save changed the number of config documents")
		}
		_, errWrite := file.replace(updated)
		return errWrite
	})
}

// NormalizeCommentIndentation removes indentation from standalone YAML comment lines to keep them left aligned.
func NormalizeCommentIndentation(data []byte) []byte {
	lines := bytes.Split(data, []byte("\n"))
	changed := false
	for i, line := range lines {
		trimmed := bytes.TrimLeft(line, " \t")
		if len(trimmed) == 0 || trimmed[0] != '#' {
			continue
		}
		if len(trimmed) == len(line) {
			continue
		}
		lines[i] = append([]byte(nil), trimmed...)
		changed = true
	}
	if !changed {
		return data
	}
	return bytes.Join(lines, []byte("\n"))
}

// getOrCreateMapValue finds the value node for a given key in a mapping node.
// If not found, it appends a new key/value pair and returns the new value node.
func getOrCreateMapValue(mapNode *yaml.Node, key string) *yaml.Node {
	if mapNode.Kind != yaml.MappingNode {
		mapNode.Kind = yaml.MappingNode
		mapNode.Tag = "!!map"
		mapNode.Content = nil
	}
	for i := 0; i+1 < len(mapNode.Content); i += 2 {
		k := mapNode.Content[i]
		if k.Value == key {
			return mapNode.Content[i+1]
		}
	}
	// append new key/value
	mapNode.Content = append(mapNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key})
	val := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""}
	mapNode.Content = append(mapNode.Content, val)
	return val
}

// findMapKeyIndex returns the index of key node in dst mapping (index of key, not value).
// Returns -1 when not found.
func findMapKeyIndex(mapNode *yaml.Node, key string) int {
	if mapNode == nil || mapNode.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(mapNode.Content); i += 2 {
		if mapNode.Content[i] != nil && mapNode.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// yamlFieldType returns the type of the field a struct reads from key.
func yamlFieldType(structType reflect.Type, key string) (reflect.Type, bool) {
	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if field.PkgPath != "" || name == "-" {
			continue
		}
		if field.Anonymous && name == "" {
			if found, ok := yamlFieldType(field.Type, key); ok {
				return found, true
			}
		} else if name == key {
			return field.Type, true
		}
	}
	return nil, false
}

// deepCopyNode creates a deep copy of a yaml.Node graph.
func deepCopyNode(n *yaml.Node) *yaml.Node {
	return deepCopyNodeSeen(n, map[*yaml.Node]*yaml.Node{})
}

func deepCopyNodeSeen(n *yaml.Node, seen map[*yaml.Node]*yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	if cp, ok := seen[n]; ok {
		return cp
	}
	cp := *n
	seen[n] = &cp
	if n.Alias != nil {
		cp.Alias = deepCopyNodeSeen(n.Alias, seen)
	}
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i := range n.Content {
			cp.Content[i] = deepCopyNodeSeen(n.Content[i], seen)
		}
	}
	return &cp
}

func sequenceElementIdentity(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	identityKeys := []string{"id", "name", "alias", "api-key", "api_key", "apikey", "key", "provider", "model"}
	for _, k := range identityKeys {
		if v := mappingScalarValue(node, k); v != "" {
			return k + "=" + v
		}
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valNode := node.Content[i+1]
		if keyNode == nil || valNode == nil || valNode.Kind != yaml.ScalarNode {
			continue
		}
		val := strings.TrimSpace(valNode.Value)
		if val != "" {
			return strings.ToLower(strings.TrimSpace(keyNode.Value)) + "=" + val
		}
	}
	return ""
}

func mappingScalarValue(node *yaml.Node, key string) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	lowerKey := strings.ToLower(key)
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valNode := node.Content[i+1]
		if keyNode == nil || valNode == nil || valNode.Kind != yaml.ScalarNode {
			continue
		}
		if strings.ToLower(strings.TrimSpace(keyNode.Value)) == lowerKey {
			return strings.TrimSpace(valNode.Value)
		}
	}
	return ""
}

// NormalizeCollectionNodeStyles forces YAML collections to use block notation, keeping
// lists and maps readable. Empty sequences retain flow style ([]) so empty list markers
// remain compact. It also clears double quotes from string mapping keys so JSON-derived
// keys render as standard unquoted YAML keys.
func NormalizeCollectionNodeStyles(node *yaml.Node) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for i := range node.Content {
			NormalizeCollectionNodeStyles(node.Content[i])
		}
	case yaml.MappingNode:
		node.Style = 0
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key != nil && key.Kind == yaml.ScalarNode && key.Tag == "!!str" && key.Style == yaml.DoubleQuotedStyle {
				key.Style = 0
			}
			NormalizeCollectionNodeStyles(key)
			if i+1 < len(node.Content) {
				NormalizeCollectionNodeStyles(node.Content[i+1])
			}
		}
	case yaml.SequenceNode:
		if len(node.Content) == 0 {
			node.Style = yaml.FlowStyle
		} else {
			node.Style = 0
		}
		for i := range node.Content {
			NormalizeCollectionNodeStyles(node.Content[i])
		}
	default:
		// Scalars keep their existing style to preserve quoting
	}
}
