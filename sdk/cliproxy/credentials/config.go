package credentials

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"gopkg.in/yaml.v3"
)

// ExecutionOptionsFromConfig reprojects one stored credential with the current
// provider schema. Missing fields fall back to the legacy wire projection.
// Only execution options cross the boundary, never the source tree.
func ExecutionOptionsFromConfig(provider string, source map[string]any, stored any) (map[string]any, error) {
	legacy, ok := stored.(map[string]any)
	if !ok && stored != nil {
		var err error
		if legacy, err = executionFields(stored); err != nil {
			return nil, err
		}
	}
	options := MergeExecutionOptions(nil, legacy)
	if pool, ok := legacy["connection-pool"]; ok {
		options["connection-pool"] = pool
	}
	if source == nil {
		return options, nil
	}
	var entry any
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gemini", "interactions", "gemini-interactions":
		entry = &config.GeminiKey{}
	case "vertex":
		entry = &config.VertexCompatKey{}
	case "codex", "xai", "meta":
		entry = &config.CodexKey{}
	case "claude":
		entry = &config.ClaudeKey{}
	default:
		entry = &config.OpenAICompatibility{}
	}
	var node yaml.Node
	if err := node.Encode(source); err != nil {
		return nil, fmt.Errorf("encode credential configuration: %w", err)
	}
	if err := node.Decode(entry); err != nil {
		return nil, fmt.Errorf("decode credential configuration: %w", err)
	}
	var key *config.OpenAICompatibilityAPIKey
	if group, ok := entry.(*config.OpenAICompatibility); ok {
		switch len(group.APIKeyEntries) {
		case 0:
		case 1:
			key = &group.APIKeyEntries[0]
		default:
			return nil, fmt.Errorf("credential configuration contains more than one key")
		}
		group.APIKeyEntries = nil
	}
	fields, err := executionFields(entry)
	if err != nil {
		return nil, err
	}
	// Do not let omitempty resurrect an old true, non-empty list or pool.
	for field, raw := range source {
		delete(options, field)
		if _, exists := fields[field]; !exists {
			if off, ok := raw.(bool); ok && !off {
				fields[field] = false
			} else if field == "models" {
				fields[field] = nil
			} else if field == "connection-pool" && raw == nil {
				options[field] = nil
			}
		}
	}
	for field := range fields {
		if _, present := source[field]; !present {
			delete(fields, field)
		}
	}
	options = MergeExecutionOptions(options, fields)
	// A cleared catalog is authoritative even on rows that retained the
	// previous raw tree. Restoring it would resurrect removed model routes.
	if models, present := legacy["models"]; present {
		if list, ok := models.([]any); models == nil || ok && len(list) == 0 {
			options["models"] = models
		}
	}
	if key != nil {
		overrides, errKey := executionFields(key)
		if errKey != nil {
			return nil, errKey
		}
		options = MergeExecutionOptions(options, overrides)
	}
	return options, nil
}

func executionFields(entry any) (map[string]any, error) {
	data, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}
