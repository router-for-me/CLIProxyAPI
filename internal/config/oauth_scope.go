package config

import (
	"reflect"
	"strings"

	"go.yaml.in/yaml/v4"
)

// ForAPIKey returns a request-local configuration view without v8 OAuth-only
// overrides. Legacy global settings and explicit API-key settings keep their
// existing semantics. The shared configuration is never modified.
func (cfg *Config) ForAPIKey() *Config {
	if cfg == nil || len(cfg.OAuthOnlyFields) == 0 {
		return cfg
	}
	filtered := *cfg
	value := reflect.ValueOf(&filtered).Elem()
	for _, setting := range configSettings {
		if !strings.HasPrefix(setting.spellings[0], "oauth.providers.") || !cfg.OAuthOnlyFields[setting.path] {
			continue
		}
		value.FieldByIndex(setting.index).SetZero()
	}
	filtered.OAuthOnlyFields = nil
	return &filtered
}

// MarshalYAML preserves OAuth scope across watcher/server YAML snapshots. A
// legacy-only Config still produces its original layout. Persistence explicitly
// marshals legacyConfig before reconciling the on-disk layout.
func (cfg Config) MarshalYAML() (any, error) {
	var root yaml.Node
	if err := root.Encode(legacyConfig(cfg)); err != nil {
		return nil, err
	}
	if cfg.ServerID != "" {
		setConfigScalar(&root, serverIDPath, cfg.ServerID)
	}
	value := reflect.ValueOf(cfg)
	for _, setting := range configSettings {
		if !strings.HasPrefix(setting.spellings[0], "oauth.providers.") || !cfg.OAuthOnlyFields[setting.path] {
			continue
		}
		field := yamlPath(&root, setting.path)
		if field == nil {
			field = new(yaml.Node)
			if err := field.Encode(value.FieldByIndex(setting.index).Interface()); err != nil {
				return nil, err
			}
		}
		copy := deepCopyNode(field)
		deleteYAMLPath(&root, setting.path)
		setYAMLPath(&root, setting.spellings[0], copy)
	}
	return &root, nil
}
