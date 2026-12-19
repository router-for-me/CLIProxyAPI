package config

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/MoeForge/moego/json"
	"gopkg.in/yaml.v3"
)

// ClientAPIKey is one key that clients use to authenticate to this proxy.
// Config accepts a plain string (a key with no name) or a {key, name} mapping,
// and writes an unnamed key back as a plain string so existing configs keep their shape.
type ClientAPIKey struct {
	Key  string `yaml:"key" json:"key"`
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
}

// clientAPIKeyFields has ClientAPIKey's fields without its marshal methods,
// so decoding the mapping form does not recurse.
type clientAPIKeyFields ClientAPIKey

var errClientAPIKeyMissingKey = errors.New("api-keys entry mapping requires a non-empty key")

// UnmarshalYAML accepts a scalar key or a {key, name} mapping.
func (k *ClientAPIKey) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		*k = ClientAPIKey{Key: node.Value}
		return nil
	case yaml.MappingNode:
		var fields clientAPIKeyFields
		if err := node.Decode(&fields); err != nil {
			return err
		}
		if fields.Key == "" {
			return fmt.Errorf("line %d: %w", node.Line, errClientAPIKeyMissingKey)
		}
		*k = ClientAPIKey(fields)
		return nil
	default:
		return fmt.Errorf("line %d: api-keys entry must be a string or a {key, name} mapping", node.Line)
	}
}

// MarshalYAML emits a plain string for an unnamed key and a mapping otherwise.
func (k ClientAPIKey) MarshalYAML() (any, error) {
	if k.Name == "" {
		return k.Key, nil
	}
	return clientAPIKeyFields(k), nil
}

// UnmarshalJSON accepts a string key or a {"key", "name"} object.
func (k *ClientAPIKey) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var key string
		if err := json.Unmarshal(trimmed, &key); err != nil {
			return err
		}
		*k = ClientAPIKey{Key: key}
		return nil
	}
	var fields clientAPIKeyFields
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return fmt.Errorf("api-keys entry must be a string or a {key, name} object: %w", err)
	}
	if fields.Key == "" {
		return errClientAPIKeyMissingKey
	}
	*k = ClientAPIKey(fields)
	return nil
}

// MarshalJSON emits a string for an unnamed key and an object otherwise.
func (k ClientAPIKey) MarshalJSON() ([]byte, error) {
	if k.Name == "" {
		return json.Marshal(k.Key)
	}
	return json.Marshal(clientAPIKeyFields(k))
}

// ClientAPIKeyValues returns the bare key strings, for callers that only match keys.
func ClientAPIKeyValues(keys []ClientAPIKey) []string {
	if keys == nil {
		return nil
	}
	values := make([]string, len(keys))
	for i, key := range keys {
		values[i] = key.Key
	}
	return values
}
