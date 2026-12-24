package config

import (
	"bytes"
	"errors"
	"strings"

	"go.yaml.in/yaml/v4"
)

// ValidateConfigSave checks that rewriting a plaintext management setting
// leaves a parseable stream. Local edits may still set a new plaintext key.
func ValidateConfigSave(original, replacement []byte) error {
	if bytes.Equal(original, replacement) {
		return nil
	}
	// Allow repairs even if only the original prefix can be parsed.
	docs, _ := decodeConfigStream(original)
	plaintext, _ := inspectConfigSecrets(docs)
	if !plaintext {
		return nil
	}
	_, err := decodeConfigStream(replacement)
	return err
}

func verifyStartupRewrite(original []*yaml.Node, prepared []byte) error {
	plaintext, malformed := inspectConfigSecrets(original)
	if malformed {
		return errManagementKeyType
	}
	if !plaintext {
		return nil
	}
	docs, err := decodeConfigStream(prepared)
	if err != nil {
		return err
	}
	return verifyConfigUpload(docs)
}

var errManagementKeyType = errors.New("remote management key in config stream must be a scalar")

func verifyConfigUpload(docs []*yaml.Node) error {
	plaintext, malformed := inspectConfigSecrets(docs)
	if malformed {
		return errManagementKeyType
	}
	if plaintext {
		return errors.New("plaintext remote management key is still set in the config stream")
	}
	return nil
}

// Only management settings identify secrets. Check both spellings in every
// document, including values shadowed by explicit keys or earlier merges.
func inspectConfigSecrets(docs []*yaml.Node) (plaintext, malformed bool) {
	for _, doc := range docs {
		for _, path := range managementSecretPaths {
			visitConfigEntries(doc.Content[0], path[0], func(_, mapping *yaml.Node) bool {
				return visitConfigEntries(mapping, path[1], func(_, raw *yaml.Node) bool {
					node := derefConfigNode(raw)
					if node.Kind != yaml.ScalarNode {
						malformed = true
					} else if isPlaintextSecret(node) {
						plaintext = true
					}
					return true
				})
			})
		}
	}
	return plaintext, malformed
}

func isPlaintextSecret(node *yaml.Node) bool {
	if node.Kind != yaml.ScalarNode || isConfigNullScalar(node) {
		return false
	}
	value := configScalarString(node)
	return value != "" && !((node.ShortTag() == "!!str" || node.ShortTag() == "!!binary") && looksLikeBcrypt(value))
}

// removeShadowedPlaintextSecret deletes a plaintext remote-management.secret-key
// that management.secret-key overrides.
func removeShadowedPlaintextSecret(root *yaml.Node) bool {
	view := expandConfigAliases(root)
	active, legacy := strings.Join(managementSecretPaths[0], "."), strings.Join(managementSecretPaths[1], ".")
	value := yamlPath(view, legacy)
	if yamlPath(view, active) == nil || value == nil || !isPlaintextSecret(value) {
		return false
	}
	return removeConfigPath(root, legacy, false)
}

func isConfigNullScalar(node *yaml.Node) bool {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!null" {
		return false
	}
	// A merge can hide a scalar with an explicit tag and an invalid value
	// from the YAML decoder. Do not treat its tag as proof that it is null.
	var value any
	return node.Decode(&value) == nil && value == nil
}
