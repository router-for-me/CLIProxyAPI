package credentials

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"go.yaml.in/yaml/v4"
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
	provider = strings.ToLower(strings.TrimSpace(provider))
	entry := credentialSchema(provider)
	var node yaml.Node
	if err := node.Encode(source); err != nil {
		return nil, fmt.Errorf("encode credential configuration: %w", err)
	}
	if err := node.Decode(entry); err != nil {
		return nil, fmt.Errorf("decode credential configuration: %w", err)
	}
	switch key := entry.(type) {
	case *config.VertexCompatKey:
		key.NormalizeProviderFields()
	case *config.ClaudeKey:
		key.NormalizeProviderFields()
	case *config.CodexKey:
		key.NormalizeProviderFields(provider)
	case *config.GeminiKey:
		key.AccountID = strings.TrimSpace(key.AccountID)
	case *config.OpenAICompatibilityAPIKey:
		key.AccountID = strings.TrimSpace(key.AccountID)
	}
	var key *config.OpenAICompatibilityAPIKey
	var groupAccountID string
	if group, ok := entry.(*config.OpenAICompatibility); ok {
		group.AccountID = strings.TrimSpace(group.AccountID)
		groupAccountID = group.AccountID
		switch len(group.APIKeyEntries) {
		case 0:
		case 1:
			group.APIKeyEntries[0].AccountID = strings.TrimSpace(group.APIKeyEntries[0].AccountID)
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
	// Do not let omitempty resurrect an old true, non-empty list, pool, or account-id.
	for field, raw := range source {
		delete(options, field)
		if _, exists := fields[field]; !exists {
			if off, ok := raw.(bool); ok && !off {
				fields[field] = false
			} else if field == "models" {
				fields[field] = nil
			} else if field == "connection-pool" && raw == nil {
				options[field] = nil
			} else if field == "account-id" {
				fields[field] = ""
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
		if _, hasKeyAccountID := overrides["account-id"]; !hasKeyAccountID && groupAccountID == "" && sourceSingleAPIKeyEntryHasField(source, "account-id") {
			overrides["account-id"] = ""
		}
		options = MergeExecutionOptions(options, overrides)
	}
	return options, nil
}

func sourceSingleAPIKeyEntryHasField(source map[string]any, field string) bool {
	rawEntries, exists := source["api-key-entries"]
	if !exists || rawEntries == nil {
		return false
	}
	var entry map[string]any
	switch entries := rawEntries.(type) {
	case []any:
		if len(entries) != 1 {
			return false
		}
		entry, _ = entries[0].(map[string]any)
	case []map[string]any:
		if len(entries) != 1 {
			return false
		}
		entry = entries[0]
	default:
		return false
	}
	if entry == nil {
		return false
	}
	_, present := entry[field]
	return present
}

func credentialSchema(provider string) any {
	switch provider {
	case "gemini", "interactions", "gemini-interactions":
		return &config.GeminiKey{}
	case "vertex":
		return &config.VertexCompatKey{}
	case "codex", "xai", "meta":
		return &config.CodexKey{}
	case "claude":
		return &config.ClaudeKey{}
	case "openai-compatibility-key":
		return &config.OpenAICompatibilityAPIKey{}
	default:
		return &config.OpenAICompatibility{}
	}
}

// ConfigFromStoredOptions restores a legacy JSON projection using the same
// schema as the current execution path, with the host's recovered fields as defaults.
func ConfigFromStoredOptions(provider string, base, options any) (map[string]any, error) {
	entry := credentialSchema(strings.ToLower(strings.TrimSpace(provider)))
	for _, fields := range []any{base, options} {
		data, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		if errDecode := json.Unmarshal(data, entry); errDecode != nil {
			return nil, errDecode
		}
	}
	var node yaml.Node
	if err := node.Encode(entry); err != nil {
		return nil, err
	}
	var source map[string]any
	if err := node.Decode(&source); err != nil {
		return nil, err
	}
	return source, nil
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
