package helps

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

const devinCUAJSToolName = "mcp__cua_repl__js"

// NormalizeDevinCUAToolSchemas folds the proven root union on Codex's CUA JS
// tool for Anthropic-backed Devin models. Unsupported union shapes are left
// unchanged rather than weakened.
func NormalizeDevinCUAToolSchemas(tools []DevinTool, rawModel string) []DevinTool {
	if !isAnthropicBackedDevinModel(rawModel) {
		return tools
	}
	for i := range tools {
		if tools[i].Name != devinCUAJSToolName {
			continue
		}
		if normalized, ok := foldDevinCUARootUnion(tools[i].Parameters); ok {
			tools[i].Parameters = normalized
		}
	}
	return tools
}

func isAnthropicBackedDevinModel(rawModel string) bool {
	model := strings.ToLower(strings.TrimSpace(rawModel))
	model = strings.TrimPrefix(model, "devin/")
	if model == "" {
		return false
	}
	baseModel := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if colon := strings.LastIndex(baseModel, ":"); colon >= 0 {
		baseModel = strings.TrimSpace(baseModel[:colon])
	}
	baseModel = strings.ReplaceAll(baseModel, ".", "-")
	if info := registry.LookupDevinModel(baseModel); info != nil && info.OwnedBy != "" {
		return strings.EqualFold(info.OwnedBy, "anthropic")
	}
	if strings.HasPrefix(baseModel, "claude-") {
		return true
	}
	// Match the special Opus UID spelling accepted by ResolveDevinChatModelUID.
	alias := strings.ReplaceAll(baseModel, "-", "_")
	return alias == "model_claude_4_5_opus" || alias == "model_claude_4_5_opus_thinking"
}

func foldDevinCUARootUnion(schema []byte) ([]byte, bool) {
	root := ojson.ParseBytes(schema)
	if !root.IsObject() || root.Get("$ref").Exists() {
		return nil, false
	}
	if rootType := root.Get("type"); rootType.Exists() && (rootType.Type != ojson.String || rootType.String() != "object") {
		return nil, false
	}

	unionName := ""
	for _, candidate := range []string{"oneOf", "anyOf"} {
		union := root.Get(candidate)
		if !union.Exists() {
			continue
		}
		if !union.IsArray() || unionName != "" {
			return nil, false
		}
		unionName = candidate
	}
	if unionName == "" {
		return nil, false
	}

	propertiesDoc := ojson.NewDocString("{}")
	seenProperties := make(map[string]struct{})
	if !collectDevinSchemaProperties(propertiesDoc, seenProperties, root.Get("properties")) {
		return nil, false
	}

	branches := root.Get(unionName).Array()
	if len(branches) == 0 {
		return nil, false
	}
	for _, branch := range branches {
		if !foldableDevinUnionBranch(branch) {
			return nil, false
		}
		if !collectDevinSchemaProperties(propertiesDoc, seenProperties, branch.Get("properties")) {
			return nil, false
		}
	}

	doc := ojson.NewDoc(schema)
	if err := doc.Delete(unionName); err != nil {
		return nil, false
	}
	if err := doc.Set("type", "object"); err != nil {
		return nil, false
	}
	if err := doc.SetRawBytes("properties", propertiesDoc.Bytes()); err != nil {
		return nil, false
	}
	return doc.Bytes(), true
}

func foldableDevinUnionBranch(branch ojson.Result) bool {
	if !branch.IsObject() || branch.Get("$ref").Exists() {
		return false
	}
	if branchType := branch.Get("type"); branchType.Exists() && (branchType.Type != ojson.String || branchType.String() != "object") {
		return false
	}
	supported := true
	branch.ForEach(func(key, _ ojson.Result) bool {
		switch key.String() {
		case "type", "properties", "required":
			return true
		default:
			supported = false
			return false
		}
	})
	return supported
}

func collectDevinSchemaProperties(doc *ojson.Doc, seen map[string]struct{}, properties ojson.Result) bool {
	if !properties.Exists() {
		return true
	}
	if !properties.IsObject() {
		return false
	}
	ok := true
	properties.ForEach(func(key, value ojson.Result) bool {
		name := key.String()
		if name == "" {
			ok = false
			return false
		}
		if _, exists := seen[name]; exists {
			ok = false
			return false
		}
		if err := doc.SetRawBytes(escapeDevinSchemaPathKey(name), []byte(value.Raw)); err != nil {
			ok = false
			return false
		}
		seen[name] = struct{}{}
		return true
	})
	return ok
}

func escapeDevinSchemaPathKey(key string) string {
	var escaped strings.Builder
	escaped.Grow(len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < 0x80 && !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			escaped.WriteByte('\\')
		}
		escaped.WriteByte(c)
	}
	return escaped.String()
}
