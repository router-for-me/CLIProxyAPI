package config

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
	"go.yaml.in/yaml/v4"
)

// Config remains the effective runtime/wire representation. Layout translation is
// confined to YAML boundaries so older SDK and Home consumers keep their contract.
type legacyConfig Config

type configPath struct{ old, current string }

// configSetting is one leaf of the schema and every location the loader accepts it at.
type configSetting struct {
	path      string       // the flat path Config's own yaml tags spell
	spellings []string     // in order of precedence: v8, historical aliases, legacy
	valueType reflect.Type // the Go type the value loads into
	index     []int        // the field in Config, for reflect.Value.FieldByIndex
}

// configSettings is the single description of where settings live. Loading, removing
// overridden spellings, migrating and saving all read it.
var configSettings, v8StructPaths = buildConfigSettings()

// v8Paths maps the settings that the v8 layout keeps somewhere else.
var v8Paths = v8MovedPaths()

// locate returns the spelling the loader reads in root, or "" when the setting is absent.
func (s configSetting) locate(root *yaml.Node) string {
	for _, spelling := range s.spellings {
		if legacyPath(root, spelling) != nil {
			return spelling
		}
	}
	return ""
}

// move leaves only the spelling the loader reads, written at target.
func (s configSetting) move(root *yaml.Node, target string) {
	winner := s.locate(root)
	if winner == "" {
		return
	}
	var value *yaml.Node
	if winner != target {
		value = copyYAMLPathValue(root, winner)
	}
	for _, spelling := range s.spellings {
		if (spelling != target || value != nil) && legacyPath(root, spelling) != nil {
			deleteYAMLPath(root, spelling)
		}
	}
	if value != nil {
		setYAMLPathWithComments(root, target, value)
	}
}

// Historical spellings are YAML-boundary aliases, not provider runtime fields.
// The canonical client path wins by presence (including explicit false/null).
// If it is absent, prefer the previous v8 OAuth path, then providers, then codex.
var v8ClientPaths = []configPath{
	{"oauth.providers.codex.optimize-multi-agent-v2", "client.codex.optimize-multi-agent-v2"},
	{"providers.codex.optimize-multi-agent-v2", "client.codex.optimize-multi-agent-v2"},
	{"codex.optimize-multi-agent-v2", "client.codex.optimize-multi-agent-v2"},
}

// Canonical upstream fields win by presence; historical OAuth fields precede globals.
var v8SharedPaths = []configPath{
	{"oauth.providers.codex.disable-codex-cloaking", "upstream.codex.disable-codex-cloaking"},
	{"oauth.providers.codex.stream-bootstrap-buffering", "upstream.codex.stream-bootstrap-buffering"},
	{"oauth.providers.codex.stream-bootstrap-timeout", "upstream.codex.stream-bootstrap-timeout"},
	{"oauth.providers.codex.orphan-delegation-compatibility", "upstream.codex.orphan-delegation-compatibility"},
	{"oauth.providers.codex.model-level-cooling", "upstream.codex.model-level-cooling"},
	{"oauth.providers.codex.response-steering", "upstream.codex.response-steering"},
	{"oauth.providers.codex.upstream-request-compression", "upstream.codex.upstream-request-compression"},
	{"oauth.providers.codex.upstream-request-compression-min-bytes", "upstream.codex.upstream-request-compression-min-bytes"},
	{"oauth.providers.codex.websocket-compression", "upstream.codex.websocket-compression"},
	{"oauth.providers.claude.model-level-cooling", "upstream.claude.model-level-cooling"},
	{"oauth.providers.claude.claude-code.disable-cloaking-model-list", "upstream.claude.disable-cloaking-model-list"},
	{"oauth.providers.claude.disable-claude-cloak-mode", "upstream.claude.disable-claude-cloak-mode"},
	{"oauth.providers.claude.header-defaults.user-agent", "upstream.claude.header-defaults.user-agent"},
	{"oauth.providers.claude.header-defaults.min-native-version", "upstream.claude.header-defaults.min-native-version"},
	{"oauth.providers.claude.header-defaults.package-version", "upstream.claude.header-defaults.package-version"},
	{"oauth.providers.claude.header-defaults.runtime-version", "upstream.claude.header-defaults.runtime-version"},
	{"oauth.providers.claude.header-defaults.os", "upstream.claude.header-defaults.os"},
	{"oauth.providers.claude.header-defaults.arch", "upstream.claude.header-defaults.arch"},
	{"oauth.providers.claude.header-defaults.timeout", "upstream.claude.header-defaults.timeout"},
	{"oauth.providers.claude.header-defaults.timezone", "upstream.claude.header-defaults.timezone"},
	{"oauth.providers.claude.header-defaults.stabilize-device-profile", "upstream.claude.header-defaults.stabilize-device-profile"},
	{"oauth.providers.xai.inject-x-search", "upstream.xai.inject-x-search"},
}

var v8Aliases = append(append([]configPath(nil), v8ClientPaths...), v8SharedPaths...)

var v8SharedStructPaths = []configPath{
	{"oauth.providers.claude.header-defaults", "upstream.claude.header-defaults"},
	{"oauth.providers.claude.claude-code", "upstream.claude"},
	{"oauth.providers.claude", "upstream.claude"},
	{"oauth.providers.xai", "upstream.xai"},
}

var v8KeyFamilies = []configPath{
	{"gemini-api-key", "gemini"}, {"interactions-api-key", "interactions"},
	{"vertex-api-key", "vertex"}, {"codex-api-key", "codex"},
	{"claude-api-key", "claude"}, {"xai-api-key", "xai"}, {"meta-api-key", "meta"},
	{"openai-compatibility", "openai-compatibility"},
}

// CredentialKeyFamily describes a supported API-key group and its flat config key.
type CredentialKeyFamily struct{ Legacy, Name string }

// CredentialKeyFamilies returns a copy so hosts cannot mutate the parser's configuration.
func CredentialKeyFamilies() []CredentialKeyFamily {
	families := make([]CredentialKeyFamily, len(v8KeyFamilies))
	for i, family := range v8KeyFamilies {
		families[i] = CredentialKeyFamily{Legacy: family.old, Name: family.current}
	}
	return families
}

// CredentialConfigPath maps a flat provider setting to its V8 location.
// More specific prefixes take precedence over their parents.
type CredentialConfigPath struct{ Legacy, Path string }

// CredentialConfigPaths returns the ordered OAuth and upstream prefixes used by the V8 parser.
func CredentialConfigPaths() []CredentialConfigPath {
	return []CredentialConfigPath{
		{"auth-dir", "oauth.auth-dir"}, {"auth-auto-refresh-workers", "oauth.auth-auto-refresh-workers"},
		{"oauth-model-alias", "oauth.model-alias"}, {"oauth-excluded-models", "oauth.excluded-models"},
		{"oauth-request-scoped-errors", "oauth.request-scoped-errors"}, {"oauth-settings", "oauth.settings"}, {"ws-auth", "oauth.providers.aistudio.ws-auth"},
		{"codex.disable-codex-cloaking", "upstream.codex.disable-codex-cloaking"},
		{"codex.stream-bootstrap-buffering", "upstream.codex.stream-bootstrap-buffering"},
		{"codex.stream-bootstrap-timeout", "upstream.codex.stream-bootstrap-timeout"},
		{"codex.orphan-delegation-compatibility", "upstream.codex.orphan-delegation-compatibility"},
		{"codex.model-level-cooling", "upstream.codex.model-level-cooling"},
		{"codex.response-steering", "upstream.codex.response-steering"},
		{"codex.upstream-request-compression", "upstream.codex.upstream-request-compression"},
		{"codex.upstream-request-compression-min-bytes", "upstream.codex.upstream-request-compression-min-bytes"},
		{"codex.websocket-compression", "upstream.codex.websocket-compression"},
		{"codex", "oauth.providers.codex"}, {"codex-header-defaults", "oauth.providers.codex.header-defaults"},
		{"claude.oauth-include-create-api-key", "oauth.providers.claude.oauth-include-create-api-key"},
		{"claude", "upstream.claude"}, {"claude-code", "upstream.claude"},
		{"disable-claude-cloak-mode", "upstream.claude.disable-claude-cloak-mode"},
		{"claude-header-defaults", "upstream.claude.header-defaults"},
		{"antigravity", "oauth.providers.antigravity"},
		{"antigravity-signature-cache-enabled", "oauth.providers.antigravity.signature-cache-enabled"},
		{"antigravity-signature-bypass-strict", "oauth.providers.antigravity.signature-bypass-strict"},
		{"quota-exceeded.antigravity-credits", "oauth.providers.antigravity.antigravity-credits"},
		{"xai", "upstream.xai"}, {"meta", "upstream.meta"}, {"devin", "oauth.providers.devin"}, {"google-ultra", "oauth.providers.google-ultra"},
	}
}

func buildConfigSettings() (settings []configSetting, structs []configPath) {
	prefixes := []configPath{
		{"host", "server.host"}, {"port", "server.port"}, {"max-request-body-bytes", "server.max-request-body-bytes"}, {"trusted-proxies", "server.trusted-proxies"},
		{"github-token", "server.github-token"},
		{"tls", "server.tls"}, {"shutdown-timeout", "server.shutdown-timeout"}, {"commercial-mode", "server.commercial-mode"}, {"discovery", "server.discovery"}, {"kv-store", "server.kv-store"},
		{"remote-management", "management"}, {"api-keys", "access.api-keys"},
		{"credential-concurrency", "credentials.concurrency"}, {"credential-in-flight", "credentials.in-flight"},
		{"force-model-prefix", "routing.force-model-prefix"},
		{"request-retry", "routing.retry.request-retry"}, {"max-retry-credentials", "routing.retry.max-retry-credentials"},
		{"max-retry-interval", "routing.retry.max-retry-interval"},
		{"disable-cooling", "routing.cooldown.disable-cooling"}, {"save-cooldown-status", "routing.cooldown.save-cooldown-status"},
		{"transient-error-cooldown-seconds", "routing.cooldown.transient-error-cooldown-seconds"},
		{"cooldown-status-code", "routing.cooldown.status-code"},
		{"proxy-url", "requests.proxy-url"}, {"tls-handshake-timeout-seconds", "requests.tls-handshake-timeout-seconds"}, {"passthrough-headers", "requests.passthrough-headers"},
		{"nonstream-keepalive-interval", "requests.nonstream-keepalive-interval"}, {"streaming", "requests.streaming"}, {"payload", "requests.payload"},
		{"response-compression", "server.response-compression"},
		{"disable-image-generation", "multimedia.disable-image-generation"}, {"gpt-image-2-base-model", "multimedia.gpt-image-2-base-model"},
		{"video-result-auth-cache-ttl", "multimedia.video-result-auth-cache-ttl"},
		{"codex-video", "multimedia.codex-video"},
		{"debug", "observability.logs.debug"}, {"logging-to-file", "observability.logs.logging-to-file"},
		{"logs-max-total-size-mb", "observability.logs.logs-max-total-size-mb"}, {"request-log", "observability.logs.request-log"},
		{"error-logs-max-files", "observability.logs.error-logs-max-files"},
		{"usage-statistics-enabled", "observability.usage.usage-statistics-enabled"},
		{"redis-usage-queue-retention-seconds", "observability.usage.redis-usage-queue-retention-seconds"}, {"pprof", "observability.pprof"},
	}
	for _, path := range CredentialConfigPaths() {
		prefixes = append(prefixes, configPath{path.Legacy, path.Path})
	}
	// More specific prefixes come first in the list.
	v8Location := func(path string) (string, bool) {
		for _, prefix := range prefixes {
			if path == prefix.old || strings.HasPrefix(path, prefix.old+".") {
				return prefix.current + strings.TrimPrefix(path, prefix.old), true
			}
		}
		return path, false
	}
	var walk func(reflect.Type, string, []int)
	walk = func(t reflect.Type, path string, index []int) {
		location, moved := v8Location(path)
		if t.Kind() != reflect.Struct {
			spellings := []string{location}
			for _, alias := range v8Aliases {
				if alias.current == location {
					spellings = append(spellings, alias.old)
				}
			}
			if moved {
				spellings = append(spellings, path)
			}
			settings = append(settings, configSetting{path, spellings, t, index})
			return
		}
		if moved {
			structs = append(structs, configPath{path, location})
		}
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			tag := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if tag == "-" || field.PkgPath != "" {
				continue
			}
			fieldIndex := append(append([]int(nil), index...), i)
			child := tag
			if field.Anonymous {
				child = path
			} else if path != "" {
				child = path + "." + tag
			}
			walk(field.Type, child, fieldIndex)
		}
	}
	walk(reflect.TypeFor[Config](), "", nil)
	return settings, structs
}

func v8MovedPaths() []configPath {
	var moved []configPath
	for _, setting := range configSettings {
		if setting.spellings[0] != setting.path {
			moved = append(moved, configPath{setting.path, setting.spellings[0]})
		}
	}
	return moved
}

func yamlPath(root *yaml.Node, path string) *yaml.Node {
	for _, key := range strings.Split(path, ".") {
		idx := findMapKeyIndex(root, key)
		if idx < 0 {
			return nil
		}
		root = root.Content[idx+1]
	}
	return root
}

func setYAMLPath(root *yaml.Node, path string, value *yaml.Node) {
	parts := strings.Split(path, ".")
	for _, key := range parts[:len(parts)-1] {
		root = getOrCreateMapValue(root, key)
	}
	dst := getOrCreateMapValue(root, parts[len(parts)-1])
	*dst = *deepCopyNode(value)
}

// setYAMLPathWithComments attaches leading comments to the destination key;
// yaml.v3 does not render a scalar value's HeadComment.
func setYAMLPathWithComments(root *yaml.Node, path string, value *yaml.Node) {
	setYAMLPath(root, path, value)
	parts := strings.Split(path, ".")
	parent := root
	if len(parts) > 1 {
		parent = yamlPath(root, strings.Join(parts[:len(parts)-1], "."))
	}
	parent.Content[findMapKeyIndex(parent, parts[len(parts)-1])].HeadComment = value.HeadComment
	parent.Content[findMapKeyIndex(parent, parts[len(parts)-1])].FootComment = value.FootComment
	yamlPath(root, path).HeadComment = ""
	yamlPath(root, path).FootComment = ""
}

// copyYAMLPathValue carries key comments and comments of pruned ancestors.
func copyYAMLPathValue(root *yaml.Node, path string) *yaml.Node {
	copy := deepCopyNode(yamlPath(root, path))
	parts := strings.Split(path, ".")
	parent := root
	parents := []*yaml.Node{root}
	if len(parts) > 1 {
		for _, part := range parts[:len(parts)-1] {
			parent = yamlPath(parent, part)
			parents = append(parents, parent)
		}
	}
	if idx := findMapKeyIndex(parent, parts[len(parts)-1]); idx >= 0 {
		key := parent.Content[idx]
		copy.HeadComment = strings.TrimSpace(key.HeadComment + "\n" + key.LineComment + "\n" + copy.HeadComment)
		copy.FootComment = strings.TrimSpace(copy.FootComment + "\n" + key.FootComment)
	}
	// A move also prunes single-child ancestors. Carry their comments with the
	// field; section line comments become leading comments at the destination.
	for i := len(parents) - 1; i > 0 && len(parents[i].Content) == 2; i-- {
		idx := findMapKeyIndex(parents[i-1], parts[i-1])
		key := parents[i-1].Content[idx]
		copy.HeadComment = strings.TrimSpace(key.HeadComment + "\n" + key.LineComment + "\n" + parents[i].HeadComment + "\n" + parents[i].LineComment + "\n" + copy.HeadComment)
		copy.FootComment = strings.TrimSpace(copy.FootComment + "\n" + parents[i].FootComment + "\n" + key.FootComment)
	}
	return copy
}

func deleteYAMLPath(root *yaml.Node, path string) bool {
	parts := strings.SplitN(path, ".", 2)
	idx := findMapKeyIndex(root, parts[0])
	if idx < 0 {
		return false
	}
	if len(parts) == 2 {
		child := root.Content[idx+1]
		if !deleteYAMLPath(child, parts[1]) {
			return false
		}
		if len(child.Content) != 0 {
			return true
		}
	}
	root.Content = append(root.Content[:idx], root.Content[idx+2:]...)
	return true
}

func legacyPath(root *yaml.Node, path string) *yaml.Node {
	node := yamlPath(root, path)
	if path == "api-keys" && node != nil && node.Kind == yaml.MappingNode {
		return nil
	}
	return node
}

// EffectiveResponseCompression returns the downstream response compression
// settings from their canonical storage (SDKConfig.ResponseCompression, YAML
// server.response-compression), falling back to the JSON/programmatic mirror
// on the outer Config when the canonical value was never populated.
func (cfg *Config) EffectiveResponseCompression() ResponseCompressionConfig {
	if cfg == nil {
		return ResponseCompressionConfig{}
	}
	if cfg.ResponseCompression.Enabled != nil || cfg.ResponseCompression.MinBytes != 0 {
		return cfg.ResponseCompression
	}
	return cfg.ServerResponseCompression
}

// SyncServerResponseCompression copies the canonical response compression
// settings into the JSON-visible mirror on the outer Config.
func (cfg *Config) SyncServerResponseCompression() {
	if cfg == nil {
		return
	}
	cfg.ServerResponseCompression = cfg.ResponseCompression
}

// UnmarshalYAML accepts both layouts, including partially migrated documents.
// Presence, rather than Go zero values, determines which setting wins.
func (cfg *Config) UnmarshalYAML(node *yaml.Node) error {
	root, err := flattenV8(node)
	if err != nil {
		return err
	}
	id, errID := configuredServerID(node)
	if errID != nil {
		return errID
	}
	decoded := legacyConfig(*cfg)
	if err = root.Decode(&decoded); err != nil {
		return err
	}
	if errValidate := decoded.Models.Validate(); errValidate != nil {
		return errValidate
	}
	*cfg = Config(decoded)
	cfg.ServerID = id
	cfg.SyncServerResponseCompression()
	cfg.OAuthOnlyFields = nil
	source := expandConfigAliases(node)
	for _, path := range v8Paths {
		if strings.HasPrefix(path.current, "oauth.providers.") && yamlPath(source, path.current) != nil {
			if cfg.OAuthOnlyFields == nil {
				cfg.OAuthOnlyFields = make(map[string]bool)
			}
			cfg.OAuthOnlyFields[path.old] = true
		}
	}
	return nil
}

func flattenV8(node *yaml.Node) (*yaml.Node, error) {
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config must be a mapping")
	}
	// Decode once before transformation to reject duplicate keys even when a
	// winning v8 value would otherwise hide the malformed legacy subtree.
	if err := validateConfigYAMLShape(node); err != nil {
		return nil, err
	}
	node = expandConfigAliases(node)
	if _, err := normalizeV8PrivateIPAlias(node, true); err != nil {
		return nil, err
	}
	for _, path := range append(append([]configPath(nil), v8Paths...), v8Aliases...) {
		parts := strings.Split(path.current, ".")
		for i := 1; i < len(parts); i++ {
			parentPath := strings.Join(parts[:i], ".")
			parent := yamlPath(node, parentPath)
			if parent == nil {
				break
			}
			// Routing is shared with the legacy layout, where null means defaults,
			// and null oauth.providers.claude is migrated as an empty shared container.
			if parent.Tag == "!!null" && ((i == 1 && parts[0] == "routing") || parentPath == "oauth.providers.claude") {
				break
			}
			if parent.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("%s must be a mapping", parentPath)
			}
		}
	}
	root := deepCopyNode(node)
	for _, path := range v8SharedStructPaths {
		value := yamlPath(root, path.old)
		if value == nil {
			continue
		}
		if value.Tag != "!!null" && value.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s must be a mapping", path.old)
		}
		if value.Tag != "!!null" && len(value.Content) != 0 {
			continue
		}
		if yamlPath(root, path.current) == nil {
			copy := copyYAMLPathValue(root, path.old)
			copy.Kind, copy.Tag, copy.Value = yaml.MappingNode, "!!map", ""
			setYAMLPathWithComments(root, path.current, copy)
		}
		deleteYAMLPath(root, path.old)
	}
	if version := yamlPath(root, "config-version"); version != nil && (version.Tag != "!!int" || version.Value != "8") {
		return nil, fmt.Errorf("unsupported config-version (expected 8)")
	}
	// The v8 upstream map reuses the legacy client-key field name.
	if keys := yamlPath(root, "api-keys"); keys != nil && keys.Kind == yaml.MappingNode {
		deleteYAMLPath(root, "api-keys")
	}
	for _, setting := range configSettings {
		setting.move(root, setting.path)
	}
	for _, family := range v8KeyFamilies {
		if groups := yamlPath(node, "api-keys."+family.current); groups != nil {
			keys, err := ExpandV8Groups(groups, family.current)
			if err != nil {
				return nil, err
			}
			setYAMLPath(root, family.old, keys)
		}
	}
	return root, nil
}

var sharedKeyFields = map[string]bool{
	"account-id": true, "priority": true, "prefix": true, "proxy-url": true, "headers": true,
	"models": true, "excluded-models": true, "disable-cooling": true,
	"request-retry": true, "request-scoped-errors": true,
	// connection-pool follows proxy-url: a group-level default that each key may
	// override, so an operator can pool one provider without touching the others.
	"connection-pool": true,
}

// IsAllowedV8GroupField identifies inheritable provider defaults.
func IsAllowedV8GroupField(provider, field string) bool {
	if sharedKeyFields[field] {
		return true
	}
	if provider == "vertex" && field == "stream-function-call-arguments" {
		return true
	}
	if (provider == "gemini" || provider == "interactions") && field == "allow-vertex-signatures" {
		return true
	}
	return provider == "codex" && field == "disable-image-generation"
}

// ExpandV8Groups validates credential groups and merges key overrides.
func ExpandV8Groups(groups *yaml.Node, provider string) (*yaml.Node, error) {
	if groups.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("api-keys.%s must be a list", provider)
	}
	out := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for index, group := range groups.Content {
		if group.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("api-keys.%s[%d] must be a mapping", provider, index)
		}
		keys := yamlPath(group, "keys")
		if keys == nil || keys.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("api-keys.%s[%d].keys must be a list", provider, index)
		}
		if err := validateWeightSequenceNode(keys, "api-keys."+provider+".keys"); err != nil {
			return nil, err
		}
		if provider == "openai-compatibility" {
			if yamlPath(group, "disable-image-generation") != nil {
				return nil, fmt.Errorf("api-keys.%s: unsupported group field disable-image-generation", provider)
			}
			item := deepCopyNode(group)
			deleteYAMLPath(item, "keys")
			deleteYAMLPath(item, "auth_index")
			deleteYAMLPath(item, "auth-index")
			cleanKeys := deepCopyNode(keys)
			for _, k := range cleanKeys.Content {
				if yamlPath(k, "disable-image-generation") != nil {
					return nil, fmt.Errorf("api-keys.%s: unsupported key field disable-image-generation", provider)
				}
				deleteYAMLPath(k, "auth_index")
				deleteYAMLPath(k, "auth-index")
			}
			setYAMLPath(item, "api-key-entries", cleanKeys)
			out.Content = append(out.Content, item)
			continue
		}
		for i := 0; i < len(group.Content); i += 2 {
			field := group.Content[i].Value
			if field != "name" && field != "base-url" && field != "keys" && !IsAllowedV8GroupField(provider, field) {
				return nil, fmt.Errorf("api-keys.%s: unsupported group field %s", provider, field)
			}
		}
		for _, key := range keys.Content {
			if key.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("api-keys.%s key must be a mapping", provider)
			}
			if yamlPath(key, "base-url") != nil {
				return nil, fmt.Errorf("api-keys.%s: base-url belongs to the group", provider)
			}
			item := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			for i := 0; i < len(group.Content); i += 2 {
				field := group.Content[i].Value
				if field == "base-url" || IsAllowedV8GroupField(provider, field) {
					setYAMLPath(item, field, group.Content[i+1])
				}
			}
			for i := 0; i < len(key.Content); i += 2 {
				field := key.Content[i].Value
				if field == "auth_index" || field == "auth-index" {
					continue
				}
				if field == "disable-image-generation" && provider != "codex" {
					return nil, fmt.Errorf("api-keys.%s: unsupported key field %s", provider, field)
				}
				if key.Content[i+1].Tag == "!!null" {
					continue
				}
				if field == "connection-pool" {
					// A per-key block merges onto the group block so a key that overrides
					// one field keeps inheriting the rest, matching the runtime resolution
					// where an omitted field inherits the outer value. Replacing the whole
					// block would silently drop the group's enabled: true.
					setYAMLPath(item, field, mergeConnectionPoolNode(yamlPath(group, field), key.Content[i+1]))
					continue
				}
				setYAMLPath(item, field, key.Content[i+1])
			}
			out.Content = append(out.Content, item)
		}
	}
	return out, nil
}

// mergeConnectionPoolNode merges a per-key connection-pool block onto the group block.
// Missing sub-keys fall back to the group value; the result is always a fresh node.
func mergeConnectionPoolNode(base, override *yaml.Node) *yaml.Node {
	merged := deepCopyNode(base)
	if merged == nil || merged.Kind != yaml.MappingNode || override == nil || override.Kind != yaml.MappingNode {
		return deepCopyNode(override)
	}
	for i := 0; i < len(override.Content); i += 2 {
		if override.Content[i+1].Tag == "!!null" {
			continue
		}
		setYAMLPath(merged, override.Content[i].Value, override.Content[i+1])
	}
	return merged
}

// GroupLegacyKeys deliberately keeps one group per legacy entry: equal endpoints
// do not imply equal routing, headers, models, or credential policies.
func GroupLegacyKeys(keys *yaml.Node, provider string) *yaml.Node {
	out := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for index, entry := range keys.Content {
		group := deepCopyNode(entry)
		if provider == "openai-compatibility" {
			entries := yamlPath(group, "api-key-entries")
			if entries == nil {
				entries = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			}
			oldKey := findMapKeyIndex(group, "api-key-entries")
			var comments [3]string
			if oldKey >= 0 {
				node := group.Content[oldKey]
				comments = [3]string{node.HeadComment, node.LineComment, node.FootComment}
			}
			setYAMLPath(group, "keys", entries)
			deleteYAMLPath(group, "api-key-entries")
			if newKey := findMapKeyIndex(group, "keys"); newKey >= 0 && oldKey >= 0 {
				node := group.Content[newKey]
				node.HeadComment, node.LineComment, node.FootComment = comments[0], comments[1], comments[2]
			}
		} else {
			group = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLPath(group, "name", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("%s-%d", provider, index+1)})
			key := deepCopyNode(entry)
			for i := 0; i < len(entry.Content); i += 2 {
				field := entry.Content[i].Value
				if field == "base-url" || IsAllowedV8GroupField(provider, field) {
					setYAMLPath(group, field, entry.Content[i+1])
					moved := group.Content[findMapKeyIndex(group, field)]
					moved.HeadComment, moved.LineComment, moved.FootComment = entry.Content[i].HeadComment, entry.Content[i].LineComment, entry.Content[i].FootComment
					deleteYAMLPath(key, field)
				}
			}
			setYAMLPath(group, "keys", &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{key}})
		}
		out.Content = append(out.Content, group)
	}
	return out
}

// NormalizeConfigLayout removes conflicting legacy fields. migrate also moves
// legacy-only fields; callers use it only for an explicit v8 configuration write.
// Keys the v8 schema does not know are never removed or commented out; migrating
// a file that is not v8 yet only warns that the runtime ignores them.
func NormalizeConfigLayout(data []byte, migrate bool) ([]byte, bool, error) {
	out, changed, ignored, err := normalizeConfigLayout(data, migrate)
	if err == nil {
		for _, section := range ignored {
			warnUnrecognizedV8Section(section)
		}
	}
	return out, changed, err
}

// ProjectV8ConfigView returns the first document migrated to the v8 layout in
// memory. Nodes keep their source positions, so the view can be edited and
// spliced back into data without rewriting untouched text.
func ProjectV8ConfigView(data []byte) (*yaml.Node, error) {
	docs, err := decodeConfigStream(data)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty config")
	}
	if _, _, err = migrateConfigDocument(docs[0], true); err != nil {
		return nil, err
	}
	return docs[0], nil
}

func normalizeConfigLayout(data []byte, migrate bool) ([]byte, bool, []string, error) {
	docs, err := decodeConfigStream(data)
	if err != nil {
		return nil, false, nil, err
	}
	if len(docs) == 0 {
		if !migrate {
			return data, false, nil, nil
		}
		return nil, false, nil, fmt.Errorf("empty config")
	}
	doc := docs[0]
	wasV8 := IsV8ConfigLayout(expandConfigAliases(doc.Content[0]))
	changed, ignored, err := migrateConfigDocument(doc, migrate)
	if err != nil {
		return nil, false, nil, err
	}
	if !changed {
		return data, false, nil, nil
	}
	out, err := renderConfigDocument(data, doc)
	if err == nil {
		_, err = decodeConfigStream(out)
	}
	if wasV8 {
		ignored = nil
	}
	return out, true, ignored, err
}

// IsV8ConfigBytes reports whether the first document of data already uses the v8 layout.
func IsV8ConfigBytes(data []byte) bool { return isV8ConfigData(data) }

// IgnoredV8Sections lists the keys of a v8 view that the runtime ignores.
func IgnoredV8Sections(view *yaml.Node) []string {
	if view == nil || len(view.Content) == 0 {
		return nil
	}
	return unknownV8Sections(view.Content[0])
}

// PresentConfigSections keeps the dotted section paths that still exist in data.
func PresentConfigSections(data []byte, sections []string) []string {
	doc, err := DecodeFirstConfigDocument(data)
	if err != nil || len(doc.Content) == 0 {
		return nil
	}
	var out []string
	for _, section := range sections {
		if yamlPath(doc.Content[0], section) != nil {
			out = append(out, section)
		}
	}
	return out
}

// WarnIgnoredV8Sections reports keys that stay in the file but are ignored by the runtime.
func WarnIgnoredV8Sections(sections []string) {
	for _, section := range sections {
		warnUnrecognizedV8Section(section)
	}
}

// migrateConfigDocument applies the layout normalization to doc in place. When
// migrate is false it only drops legacy paths a v8 path already overrides.
func migrateConfigDocument(doc *yaml.Node, migrate bool) (bool, []string, error) {
	root := doc.Content[0]
	if _, err := flattenV8(root); err != nil {
		return false, nil, err
	}
	if !migrate {
		return removeConflictingConfigPaths(root), nil, nil
	}
	root = expandConfigAliases(root)
	doc.Content[0] = root
	_, err := normalizeV8PrivateIPAlias(root, migrate)
	if err != nil {
		return false, nil, err
	}
	// Move leaf fields before checking empty containers so migrating a leaf into
	// an existing empty container (e.g. claude.oauth-include-create-api-key into
	// oauth.providers.claude: {}) populates it instead of moving it away.
	for _, setting := range configSettings {
		setting.move(root, setting.spellings[0])
	}
	// Empty legacy structs have no leaf fields to move. Preserve them as empty v8
	// mappings; null structs also mean defaults. User-owned maps are not included.
	for _, path := range append(append([]configPath(nil), v8StructPaths...), v8SharedStructPaths...) {
		old := yamlPath(root, path.old)
		if old == nil {
			continue
		}
		if old.Tag == "!!null" {
			old.Kind, old.Tag, old.Value = yaml.MappingNode, "!!map", ""
		} else if old.Kind != yaml.MappingNode || len(old.Content) != 0 {
			continue
		}
		current := yamlPath(root, path.current)
		copy := copyYAMLPathValue(root, path.old)
		deleteYAMLPath(root, path.old)
		if current == nil {
			setYAMLPathWithComments(root, path.current, copy)
		}
	}
	for _, family := range v8KeyFamilies {
		old := yamlPath(root, family.old)
		if old == nil {
			continue
		}
		path := "api-keys." + family.current
		if yamlPath(root, path) == nil {
			setYAMLPath(root, path, GroupLegacyKeys(old, family.current))
			// The comments above the legacy key go with the list to its new place.
			legacyKey := root.Content[findMapKeyIndex(root, family.old)]
			if index := findMapKeyIndex(yamlPath(root, "api-keys"), family.current); index >= 0 {
				moved := yamlPath(root, "api-keys").Content[index]
				moved.HeadComment, moved.LineComment, moved.FootComment = legacyKey.HeadComment, legacyKey.LineComment, legacyKey.FootComment
			}
		}
		deleteYAMLPath(root, family.old)
	}
	ignored := unknownV8Sections(root)
	if findMapKeyIndex(root, "config-version") < 0 {
		// The marker leads the file, where readers expect it.
		root.Content = append([]*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "config-version"}, {Kind: yaml.ScalarNode, Tag: "!!int", Value: "8"}}, root.Content...)
	} else {
		setYAMLPath(root, "config-version", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "8"})
	}
	return true, ignored, nil
}

// Select conflicts from the resolved view, but edit the actual graph without
// flattening unrelated aliases and merges in the startup file.
func removeConflictingConfigPaths(root *yaml.Node) bool {
	view := expandConfigAliases(root)
	changed := false
	for _, setting := range configSettings {
		winner := setting.locate(view)
		if winner != "" && setting.path == disablePrivateRemoteIPsPath {
			changed = removeConfigPath(root, allowPrivateRemoteIPsPath, false) || changed
		}
		for _, spelling := range setting.spellings {
			if spelling != winner && legacyPath(view, spelling) != nil {
				changed = removeConfigPath(root, spelling, false) || changed
			}
		}
	}
	for _, path := range append(append([]configPath(nil), v8StructPaths...), v8SharedStructPaths...) {
		if yamlPath(view, path.current) != nil {
			changed = removeConfigPath(root, path.old, true) || changed
		}
	}
	for _, family := range v8KeyFamilies {
		if yamlPath(view, "api-keys."+family.current) != nil {
			changed = removeConfigPath(root, family.old, false) || changed
		}
	}
	return changed
}

// IsV8ConfigLayout identifies a validated document by its version or v8 paths.
// Roots shared with the legacy runtime schema do not alone indicate v8.
func IsV8ConfigLayout(root *yaml.Node) bool {
	if root == nil || root.Kind != yaml.MappingNode {
		return false
	}
	root = expandConfigAliases(root)
	sections := v8AllowedRoots()
	for _, shared := range []string{"api-keys", "plugins", "quota-exceeded", "routing", "client"} {
		delete(sections, shared)
	}
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "server" {
			server := root.Content[i+1]
			if server.Kind == yaml.MappingNode && len(server.Content) == 2 && directConfigKey(server, "server-id") == 0 {
				continue
			}
		}
		if sections[root.Content[i].Value] {
			return true
		}
	}
	if keys := yamlPath(root, "api-keys"); keys != nil && keys.Kind == yaml.MappingNode {
		return true
	}
	paths := append(append(append([]configPath(nil), v8Paths...), v8StructPaths...), v8Aliases...)
	for _, path := range paths {
		if path.old != path.current && yamlPath(root, path.current) != nil {
			return true
		}
		if strings.HasPrefix(path.old, "providers.") && yamlPath(root, path.old) != nil {
			return true
		}
		if path.old != path.current && strings.HasPrefix(path.current, "routing.") {
			child, _, _ := strings.Cut(strings.TrimPrefix(path.current, "routing."), ".")
			if yamlPath(root, "routing."+child) != nil {
				return true
			}
		}
	}
	return false
}

func v8AllowedRoots() map[string]bool {
	allowed := map[string]bool{"models": true, "config-version": true, "api-keys": true, "plugins": true, "quota-exceeded": true, "client": true}
	for _, path := range v8Paths {
		section, _, _ := strings.Cut(path.current, ".")
		allowed[section] = true
	}
	return allowed
}

var (
	v8WarnMu   sync.RWMutex
	v8WarnFunc func(section, msg string)
)

// SetV8MigrationWarnFunc sets a custom warning handler (e.g. from logging package).
func SetV8MigrationWarnFunc(fn func(section, msg string)) {
	v8WarnMu.Lock()
	defer v8WarnMu.Unlock()
	v8WarnFunc = fn
}

func warnUnrecognizedV8Section(section string) {
	msg := fmt.Sprintf("unrecognized configuration section %q is ignored by the runtime and kept as-is", section)
	v8WarnMu.RLock()
	fn := v8WarnFunc
	v8WarnMu.RUnlock()
	if fn != nil {
		fn(section, msg)
		return
	}
	log.Warn(msg)
}

// unknownV8Sections lists keys the v8 schema does not know, as dotted paths. It never edits root.
func unknownV8Sections(root *yaml.Node) []string {
	warned := unknownV8Fields(root, v8AllowedRoots(), "")

	children := make(map[string]map[string]bool)
	for _, path := range append(append([]configPath(nil), v8Paths...), v8StructPaths...) {
		parts := strings.Split(path.current, ".")
		for i := 1; i < len(parts); i++ {
			parent := strings.Join(parts[:i], ".")
			if children[parent] == nil {
				children[parent] = make(map[string]bool)
			}
			children[parent][parts[i]] = true
		}
	}
	children["server"]["server-id"] = true
	// Some structs already live at their v8 path and therefore have no remap entry.
	allowedRoots := v8AllowedRoots()
	var includeNative func(reflect.Type, string)
	includeNative = func(t reflect.Type, path string) {
		if t.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			tag := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if tag == "-" || field.PkgPath != "" {
				continue
			}
			if field.Anonymous {
				includeNative(field.Type, path)
				continue
			}
			if path == "" && !allowedRoots[tag] {
				continue
			}
			if children[path] == nil {
				children[path] = make(map[string]bool)
			}
			children[path][tag] = true
			child := tag
			if path != "" {
				child = path + "." + tag
			}
			includeNative(field.Type, child)
		}
	}
	includeNative(reflect.TypeOf(Config{}), "")
	var walk func(*yaml.Node, string)
	walk = func(node *yaml.Node, path string) {
		if node == nil || node.Kind != yaml.MappingNode || children[path] == nil {
			return
		}
		warned = append(warned, unknownV8Fields(node, children[path], path)...)
		for i := 0; i+1 < len(node.Content); i += 2 {
			walk(node.Content[i+1], path+"."+node.Content[i].Value)
		}
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		walk(root.Content[i+1], root.Content[i].Value)
	}
	return warned
}

func unknownV8Fields(node *yaml.Node, allowed map[string]bool, path string) []string {
	var unknown []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if allowed[key] {
			continue
		}
		section := key
		if path != "" {
			section = path + "." + key
		}
		unknown = append(unknown, section)
	}
	return unknown
}

const (
	allowPrivateRemoteIPsPath   = "codex.live-media-relay.allow-private-remote-ips"
	disablePrivateRemoteIPsPath = "codex.live-media-relay.disable-private-remote-ips"
)

// The deprecated allow flag is the inverse of disable-private-remote-ips.
// Resolve it before applying v8 precedence so both names cannot reach the runtime
// decoder together. Legacy-only files are left untouched until a migration/save.
func normalizeV8PrivateIPAlias(root *yaml.Node, migrate bool) (bool, error) {
	value := yamlPath(root, allowPrivateRemoteIPsPath)
	if value == nil {
		return false, nil
	}
	if yamlPath(root, "oauth.providers."+disablePrivateRemoteIPsPath) != nil {
		return deleteYAMLPath(root, allowPrivateRemoteIPsPath), nil
	}
	if !migrate || yamlPath(root, disablePrivateRemoteIPsPath) != nil {
		return false, nil
	}
	var allow bool
	if err := value.Decode(&allow); err != nil {
		return false, fmt.Errorf("decode %s: %w", allowPrivateRemoteIPsPath, err)
	}
	replacement := deepCopyNode(value)
	if err := replacement.Encode(!allow); err != nil {
		return false, err
	}
	setYAMLPath(root, disablePrivateRemoteIPsPath, replacement)
	deleteYAMLPath(root, allowPrivateRemoteIPsPath)
	return true, nil
}

// Expand aliases and YAML merge keys before moving paths. Keeping an alias to a
// removed legacy anchor would produce an unreadable file, and updating a shared
// anchor in place could unintentionally change an unrelated setting.
// Callers must validate the complete alias graph before expansion.
func expandConfigAliases(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return expandConfigAliases(node.Alias)
	}
	copy := *node
	copy.Anchor = ""
	copy.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		copy.Content[i] = expandConfigAliases(child)
		if node.Kind == yaml.MappingNode && i%2 == 0 {
			normalizeConfigKey(copy.Content[i], child.Kind == yaml.AliasNode)
		}
	}
	if copy.Kind != yaml.MappingNode {
		return &copy
	}
	var keys map[string]bool
	for i := 0; i < len(copy.Content); i += 2 {
		if !isConfigMergeKey(copy.Content[i]) {
			continue
		}
		if keys == nil {
			keys = make(map[string]bool, len(copy.Content)/2)
			for j := 0; j < len(copy.Content); j += 2 {
				if !isConfigMergeKey(copy.Content[j]) {
					keys[copy.Content[j].Value] = true
				}
			}
		}
		merge := copy.Content[i+1]
		copy.Content = append(copy.Content[:i], copy.Content[i+2:]...)
		mappings := []*yaml.Node{merge}
		if merge.Kind == yaml.SequenceNode {
			mappings = merge.Content
		}
		for _, mapping := range mappings {
			for j := 0; j < len(mapping.Content); j += 2 {
				key := mapping.Content[j].Value
				if !keys[key] {
					copy.Content = append(copy.Content, mapping.Content[j], mapping.Content[j+1])
					keys[key] = true
				}
			}
		}
		i -= 2
	}
	return &copy
}

// ValidateV8Config accepts only the v8 layout in management writes.
// Plugin-owned configuration remains extensible through its existing decoder.
func ValidateV8Config(data []byte) error { return ValidateV8ConfigChange(nil, data) }

// v8Unknowns records keys the v8 schema does not know, so a write can be
// checked against what the file already carried before the request.
type v8Unknowns struct {
	roots, providers, fields, sections map[string]bool
}

func collectV8Unknowns(root *yaml.Node) v8Unknowns {
	found := v8Unknowns{roots: map[string]bool{}, providers: map[string]bool{}, fields: map[string]bool{}, sections: map[string]bool{}}
	allowedRoots := v8AllowedRoots()
	view := expandConfigAliases(root)
	for i := 0; i+1 < len(view.Content); i += 2 {
		if key := view.Content[i].Value; !allowedRoots[key] {
			found.roots[key] = true
		}
	}
	if groups := yamlPath(view, "api-keys"); groups != nil && groups.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(groups.Content); i += 2 {
			known := false
			for _, family := range v8KeyFamilies {
				if groups.Content[i].Value == family.current {
					known = true
					break
				}
			}
			if !known {
				found.providers[groups.Content[i].Value] = true
			}
		}
	}
	for _, section := range unknownV8Sections(view) {
		found.sections[section] = true
	}
	if flat, err := flattenV8(root); err == nil {
		var cfg legacyConfig
		if errDecode := strictDecodeV8(flat, &cfg); errDecode != nil {
			for _, message := range unknownFieldMessages(errDecode) {
				found.fields[message] = true
			}
		}
	}
	return found
}

func strictDecodeV8(flat *yaml.Node, cfg *legacyConfig) error {
	encoded, err := yaml.Marshal(flat)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(encoded))
	decoder.KnownFields(true)
	return decoder.Decode(cfg)
}

// unknownFieldMessages returns the "field X not found in type T" entries of a
// decode error without their line numbers; other failures are not included.
func unknownFieldMessages(err error) []string {
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) {
		return nil
	}
	var out []string
	for _, message := range typeErr.Errors {
		if strings.Contains(message, "not found in type") {
			if _, rest, ok := strings.Cut(message, ": "); ok && strings.HasPrefix(message, "line ") {
				message = rest
			}
			out = append(out, message)
		}
	}
	return out
}

// ValidateV8ConfigChange validates the v8 document after a management write.
// Unknown keys are rejected only when the write introduces them: keys that the
// previous document (before, any layout; nil for none) already carried stay valid.
func ValidateV8ConfigChange(before, after []byte) error {
	var tolerated v8Unknowns
	tolerated.roots, tolerated.providers, tolerated.fields, tolerated.sections = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	if len(before) > 0 {
		if view, err := ProjectV8ConfigView(before); err == nil {
			tolerated = collectV8Unknowns(view.Content[0])
		}
	}
	docs, err := decodeConfigStream(after)
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		return fmt.Errorf("empty config")
	}
	root := docs[0].Content[0]
	if _, errID := configuredServerID(root); errID != nil {
		return errID
	}
	flat, err := flattenV8(root)
	if err != nil {
		return err
	}
	root = expandConfigAliases(root)
	for _, path := range append(append([]configPath(nil), v8Paths...), v8Aliases...) {
		if legacyPath(root, path.old) != nil {
			return fmt.Errorf("legacy field %s is not accepted by v8; use %s", path.old, path.current)
		}
	}
	for _, path := range v8SharedStructPaths {
		if value := legacyPath(root, path.old); value != nil && (path.old != "oauth.providers.claude" || value.Tag == "!!null" || (value.Kind == yaml.MappingNode && len(value.Content) == 0)) {
			return fmt.Errorf("legacy field %s is not accepted by v8; use %s", path.old, path.current)
		}
	}
	introduced := collectV8Unknowns(docs[0].Content[0])
	for key := range introduced.roots {
		if !tolerated.roots[key] {
			return fmt.Errorf("unknown v8 configuration section %s", key)
		}
	}
	for section := range introduced.sections {
		if !tolerated.sections[section] {
			return fmt.Errorf("unknown v8 configuration field %s", section)
		}
	}
	for name := range introduced.providers {
		if !tolerated.providers[name] {
			return fmt.Errorf("unknown API-key provider %s", name)
		}
	}
	deleteYAMLPath(flat, "server.server-id")
	deleteYAMLPath(flat, "config-version")
	// Empty struct containers are valid replacements. Only strip known structural
	// paths; empty user maps (headers, aliases, plugin options) carry real values.
	for _, path := range v8Paths {
		parts := strings.Split(path.current, ".")
		for end := len(parts) - 1; end > 0; end-- {
			container := strings.Join(parts[:end], ".")
			if value := yamlPath(flat, container); value != nil && value.Kind == yaml.MappingNode && len(value.Content) == 0 {
				deleteYAMLPath(flat, container)
			}
		}
	}
	var cfg legacyConfig
	if errDecode := strictDecodeV8(flat, &cfg); errDecode != nil {
		messages := unknownFieldMessages(errDecode)
		var typeErr *yaml.TypeError
		if !errors.As(errDecode, &typeErr) || len(messages) != len(typeErr.Errors) {
			return errDecode
		}
		for _, message := range messages {
			if !tolerated.fields[message] {
				return errDecode
			}
		}
		cfg = legacyConfig{}
		encoded, errMarshal := yaml.Marshal(flat)
		if errMarshal != nil {
			return errMarshal
		}
		if errLenient := yaml.Unmarshal(encoded, &cfg); errLenient != nil {
			return errLenient
		}
	}
	if errModels := cfg.Models.Validate(); errModels != nil {
		return errModels
	}
	if errAntigravity := cfg.Antigravity.Validate(); errAntigravity != nil {
		return errAntigravity
	}
	if errMeta := cfg.Meta.Validate(); errMeta != nil {
		return errMeta
	}
	if errKVStore := cfg.KVStore.Validate(); errKVStore != nil {
		return errKVStore
	}
	return nil
}
