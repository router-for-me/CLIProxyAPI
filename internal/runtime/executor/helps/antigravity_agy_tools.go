package helps

import (
	_ "embed"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

//go:embed fixtures/antigravity_agy_client_tools_1_5_28.json
var antigravityAGYClientToolsJSON string

// AntigravityAGYTool is one downstream tool recovered from the request.
type AntigravityAGYTool struct {
	Name        string
	Description string
	Parameters  ojson.Result
}

// AntigravityAGYToolProfileOptions controls the tool rewrite.
type AntigravityAGYToolProfileOptions struct {
	IncludeBuiltins bool
	ServerName      string
	CatalogMode     string // compact, off, full
}

// AntigravityAGYToolProfile is the generated request-side tool state.
type AntigravityAGYToolProfile struct {
	Servers          []AntigravityAGYMCPServer
	Catalog          string
	Tools            []string
	ToolRestriction  string
	DisabledBuiltins bool
}

// ApplyAntigravityAGYToolProfileDoc replaces request.tools with the captured
// built-in declarations and returns the MCP server list/catalog for the system
// prompt. It does not map responses yet; that lands with the response mapper.
func ApplyAntigravityAGYToolProfileDoc(doc *ojson.Doc, opts AntigravityAGYToolProfileOptions) (AntigravityAGYToolProfile, bool) {
	profile := AntigravityAGYToolProfileFromDoc(doc, opts)
	return profile, ApplyAntigravityAGYBuiltinToolsDoc(doc, opts.IncludeBuiltins)
}

// AntigravityAGYToolProfileFromDoc collects the downstream tools and builds
// the catalog/server state without replacing request.tools. Replay runs between
// this extraction and the built-in replacement.
func AntigravityAGYToolProfileFromDoc(doc *ojson.Doc, opts AntigravityAGYToolProfileOptions) AntigravityAGYToolProfile {
	profile := AntigravityAGYToolProfile{DisabledBuiltins: !opts.IncludeBuiltins}
	if doc == nil {
		return profile
	}
	tools := AntigravityAGYExtractToolsDoc(doc)
	serverName := strings.TrimSpace(opts.ServerName)
	if serverName == "" {
		serverName = "tools"
	}
	downstream := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		downstream[tool.Name] = struct{}{}
	}
	profile.Tools = make([]string, 0, len(tools))
	for _, tool := range tools {
		profile.Tools = append(profile.Tools, tool.Name)
	}
	sort.Strings(profile.Tools)

	// A request may spell the tool controls in camelCase, snake_case or a
	// mix. Canonicalize them first and unconditionally, so the allowlist
	// remap and the streaming-argument disable below both read and write one
	// block. Skipping this without an allowlist would leave the streaming
	// flag in a snake_case container, and upstream would then stream partial
	// arguments that the response mapper cannot project.
	for _, container := range []string{"request", ""} {
		antigravityAGYCanonicalizeToolConfig(doc, container)
	}

	// Forced tool choice: map the downstream names to call_mcp_tool and keep
	// only the allowed downstream tools visible in the catalog/server list.
	allowedDownstream := make([]string, 0)
	if allowed, configPath := antigravityAGYAllowedFunctionNames(doc); len(allowed) > 0 {
		mapped := make([]string, 0, len(allowed))
		seen := make(map[string]struct{}, len(allowed))
		for _, name := range allowed {
			target := name
			if _, ok := downstream[name]; ok {
				target = "call_mcp_tool"
				allowedDownstream = append(allowedDownstream, name)
			}
			if _, dup := seen[target]; dup {
				continue
			}
			seen[target] = struct{}{}
			mapped = append(mapped, target)
		}
		_ = antigravityAGYSetAllowedFunctionNames(doc, configPath, mapped)
		if len(allowedDownstream) > 0 {
			sort.Strings(allowedDownstream)
			profile.ToolRestriction = "For this request, only use ToolName=" + strings.Join(allowedDownstream, ", ") + " through call_mcp_tool."
		}
	}
	// The mapper only understands complete calls; force complete arguments.
	antigravityAGYDisableStreamingArgs(doc)

	visible := tools
	if len(allowedDownstream) > 0 {
		allowed := make(map[string]struct{}, len(allowedDownstream))
		for _, name := range allowedDownstream {
			allowed[name] = struct{}{}
		}
		visible = make([]AntigravityAGYTool, 0, len(allowed))
		for _, tool := range tools {
			if _, ok := allowed[tool.Name]; ok {
				visible = append(visible, tool)
			}
		}
	}
	names := make([]string, 0, len(visible))
	for _, tool := range visible {
		if name := strings.TrimSpace(tool.Name); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) > 0 {
		profile.Servers = []AntigravityAGYMCPServer{{Name: serverName, Tools: names}}
	}
	profile.Catalog = renderAntigravityAGYToolCatalog(serverName, visible, opts.CatalogMode)

	return profile
}

// ApplyAntigravityAGYBuiltinToolsDoc replaces request.tools with the captured
// built-ins while preserving native non-function entries.
func ApplyAntigravityAGYBuiltinToolsDoc(doc *ojson.Doc, includeAll bool) bool {
	if doc == nil {
		return false
	}
	preservedTools := antigravityAGYPreservedTools(doc)
	builtins, ok := antigravityAGYBuiltinTools(includeAll)
	if !ok {
		return false
	}
	container := ojson.NewDocString(`{"functionDeclarations":[]}`)
	if errSet := container.SetRawBytes("functionDeclarations", []byte(builtins.Raw)); errSet != nil {
		return false
	}
	array := ojson.NewDocString(`{"tools":[]}`)
	if errSet := array.SetRawBytes("tools.0", container.Bytes()); errSet != nil {
		return false
	}
	for i, tool := range preservedTools {
		if errSet := array.SetRawBytes("tools."+strconv.Itoa(i+1), []byte(tool)); errSet != nil {
			return false
		}
	}
	return doc.SetRawBytes("request.tools", []byte(array.Get("tools").Raw)) == nil
}

// antigravityAGYAllowedFunctionNames returns the forced-tool allowlist and the
// camelCase path of the function-calling config that carries it. A request
// may spell the tool containers in camelCase or snake_case, or mix the two,
// so every alias pair is accepted and the block is moved to the canonical
// camelCase path, which leaves one control block for the rest of the builder.
func antigravityAGYAllowedFunctionNames(doc *ojson.Doc) ([]string, string) {
	for _, container := range []string{"request", ""} {
		for _, toolConfig := range []string{"toolConfig", "tool_config"} {
			for _, callingConfig := range []string{"functionCallingConfig", "function_calling_config"} {
				for _, namesKey := range []string{"allowedFunctionNames", "allowed_function_names"} {
					base := antigravityAGYJoinPath(container, toolConfig, callingConfig)
					allowed := doc.Get(base + "." + namesKey)
					if !allowed.IsArray() {
						continue
					}
					names := make([]string, 0, len(allowed.Array()))
					allowed.ForEach(func(_, name ojson.Result) bool {
						if value := strings.TrimSpace(name.String()); value != "" {
							names = append(names, value)
						}
						return true
					})
					if len(names) == 0 {
						continue
					}
					return names, antigravityAGYJoinPath(container, "toolConfig", "functionCallingConfig")
				}
			}
		}
	}
	return nil, ""
}

func antigravityAGYJoinPath(parts ...string) string {
	joined := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if joined != "" {
			joined += "."
		}
		joined += part
	}
	return joined
}

// antigravityAGYCanonicalizeToolConfig rewrites snake_case tool controls into
// the camelCase block and removes the snake_case spelling, so exactly one
// control block remains for the rest of the builder and for the upstream
// request. Keys inside the function-calling config keep their own spelling
// except the names key. When both spellings exist the camelCase block wins:
// it is kept as is, and keys it does not carry are merged in from the
// snake_case block.
func antigravityAGYCanonicalizeToolConfig(doc *ojson.Doc, container string) {
	prefix := container
	if prefix != "" {
		prefix += "."
	}
	camelCalling := prefix + "toolConfig.functionCallingConfig"
	for _, snake := range []string{
		prefix + "toolConfig.function_calling_config",
		prefix + "tool_config.functionCallingConfig",
		prefix + "tool_config.function_calling_config",
	} {
		block := doc.Get(snake)
		if !block.IsObject() {
			continue
		}
		camelExists := doc.Get(camelCalling).IsObject()
		block.ForEach(func(key, value ojson.Result) bool {
			name := key.String()
			if name == "allowed_function_names" {
				name = "allowedFunctionNames"
			}
			path := camelCalling + "." + name
			if camelExists && doc.Get(path).Exists() {
				return true
			}
			_ = doc.SetRawBytes(path, []byte(value.Raw))
			return true
		})
		_ = doc.Delete(snake)
	}
	for _, snake := range []string{prefix + "tool_config"} {
		if doc.Get(snake).Exists() && doc.Get(prefix+"toolConfig").Exists() {
			_ = doc.Delete(snake)
		}
	}
}

func antigravityAGYSetAllowedFunctionNames(doc *ojson.Doc, configPath string, names []string) bool {
	if configPath == "" {
		return false
	}
	array := ojson.NewDocString(`{"names":[]}`)
	for i, name := range names {
		_ = array.Set("names."+strconv.Itoa(i), name)
	}
	return doc.SetRawBytes(configPath+".allowedFunctionNames", []byte(array.Get("names").Raw)) == nil
}

// antigravityAGYDisableStreamingArgs removes the streamed tool-argument flag.
// It runs after antigravityAGYCanonicalizeToolConfig, so only the canonical
// containers exist; the inner key is still accepted in both spellings.
func antigravityAGYDisableStreamingArgs(doc *ojson.Doc) {
	for _, path := range []string{
		"request.toolConfig.functionCallingConfig.streamFunctionCallArguments",
		"request.toolConfig.functionCallingConfig.stream_function_call_arguments",
		"toolConfig.functionCallingConfig.streamFunctionCallArguments",
		"toolConfig.functionCallingConfig.stream_function_call_arguments",
	} {
		if doc.Get(path).Exists() {
			_ = doc.Delete(path)
		}
	}
}

// antigravityAGYPreservedTools keeps native non-function tool entries
// (googleSearch, urlContext, codeExecution, ...) while replacing downstream
// function declarations. Mixed entries keep their non-function keys.
func antigravityAGYPreservedTools(doc *ojson.Doc) []string {
	if doc == nil {
		return nil
	}
	tools := doc.Get("request.tools")
	if !tools.IsArray() {
		tools = doc.Get("tools")
	}
	if !tools.IsArray() {
		return nil
	}
	out := make([]string, 0)
	tools.ForEach(func(_, tool ojson.Result) bool {
		if !tool.IsObject() {
			return true
		}
		hasFunctions := tool.Get("functionDeclarations").Exists() || tool.Get("function_declarations").Exists()
		if !hasFunctions {
			out = append(out, tool.Raw)
			return true
		}
		extra := ojson.NewDocString(`{}`)
		hasExtra := false
		tool.ForEach(func(key, val ojson.Result) bool {
			name := key.String()
			if name == "functionDeclarations" || name == "function_declarations" {
				return true
			}
			if errSet := extra.SetRawBytes(name, []byte(val.Raw)); errSet == nil {
				hasExtra = true
			}
			return true
		})
		if hasExtra {
			out = append(out, string(extra.Bytes()))
		}
		return true
	})
	return out
}

// AntigravityAGYExtractToolsDoc returns the downstream function declarations.
func AntigravityAGYExtractToolsDoc(doc *ojson.Doc) []AntigravityAGYTool {
	if doc == nil {
		return nil
	}
	tools := doc.Get("request.tools")
	if !tools.IsArray() {
		tools = doc.Get("tools")
	}
	if !tools.IsArray() {
		return nil
	}
	out := make([]AntigravityAGYTool, 0)
	tools.ForEach(func(_, tool ojson.Result) bool {
		for _, key := range []string{"functionDeclarations", "function_declarations"} {
			decls := tool.Get(key)
			if !decls.IsArray() {
				continue
			}
			decls.ForEach(func(_, decl ojson.Result) bool {
				name := strings.TrimSpace(decl.Get("name").String())
				if name == "" {
					return true
				}
				params := decl.Get("parameters")
				if !params.Exists() {
					params = decl.Get("parametersJsonSchema")
				}
				if !params.Exists() {
					params = decl.Get("parameters_json_schema")
				}
				out = append(out, AntigravityAGYTool{
					Name:        name,
					Description: strings.TrimSpace(decl.Get("description").String()),
					Parameters:  params,
				})
				return true
			})
		}
		return true
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func antigravityAGYBuiltinTools(includeAll bool) (ojson.Result, bool) {
	decls := ojson.Parse(antigravityAGYClientToolsJSON)
	if !decls.IsArray() {
		return ojson.Result{}, false
	}
	if includeAll {
		return decls, true
	}
	filtered := ojson.NewDocString(`{"declarations":[]}`)
	decls.ForEach(func(_, decl ojson.Result) bool {
		if decl.Get("name").String() == "call_mcp_tool" {
			_ = filtered.SetRawBytes("declarations.0", []byte(decl.Raw))
		}
		return true
	})
	out := filtered.Get("declarations")
	if !out.IsArray() || len(out.Array()) == 0 {
		return ojson.Result{}, false
	}
	return out, true
}

func renderAntigravityAGYToolCatalog(serverName string, tools []AntigravityAGYTool, mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "off":
		return ""
	}
	var b strings.Builder
	for _, tool := range tools {
		line := "- " + serverName + "." + tool.Name + "(" + antigravityAGYToolSignature(tool.Parameters) + ")"
		if desc := antigravityAGYFirstSentence(tool.Description); desc != "" {
			if !strings.EqualFold(strings.TrimSpace(mode), "full") && len(desc) > 200 {
				desc = desc[:200] + "…"
			}
			line += " — " + desc
		}
		if strings.EqualFold(strings.TrimSpace(mode), "full") && tool.Parameters.Exists() {
			line += ": " + tool.Parameters.Raw
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func antigravityAGYToolSignature(params ojson.Result) string {
	if !params.Exists() || !params.IsObject() {
		return ""
	}
	props := params.Get("properties")
	if !props.IsObject() {
		return ""
	}
	required := make(map[string]struct{})
	params.Get("required").ForEach(func(_, name ojson.Result) bool {
		required[name.String()] = struct{}{}
		return true
	})
	keys := make([]string, 0, len(props.Map()))
	for key := range props.Map() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		schema := props.Get(ojson.Escape(key))
		typ := antigravityAGYTypeDisplay(schema, 1)
		if enum := schema.Get("enum"); enum.IsArray() && len(enum.Array()) > 0 {
			declared := antigravityAGYTypeName(schema.Get("type").String())
			values := make([]string, 0, len(enum.Array()))
			allStrings := true
			enum.ForEach(func(_, value ojson.Result) bool {
				if value.Type == ojson.String {
					values = append(values, "\""+value.String()+"\"")
				} else {
					allStrings = false
					values = append(values, value.Raw)
				}
				return true
			})
			if allStrings {
				typ = strings.Join(values, "|")
			} else {
				typ = declared + " (" + strings.Join(values, "|") + ")"
			}
		}
		suffix := ""
		if _, ok := required[key]; !ok {
			suffix = "?"
		}
		parts = append(parts, key+suffix+": "+typ)
	}
	return strings.Join(parts, ", ")
}

// antigravityAGYTypeDisplay renders nested object/array argument shapes so the
// compact catalog keeps required nested fields instead of a bare object.
func antigravityAGYTypeDisplay(schema ojson.Result, depth int) string {
	typ := antigravityAGYTypeName(schema.Get("type").String())
	if typ == "" {
		return ""
	}
	if strings.EqualFold(typ, "array") {
		if itemType := antigravityAGYTypeDisplay(schema.Get("items"), depth+1); itemType != "" {
			return itemType + "[]"
		}
		return "array"
	}
	if !strings.EqualFold(typ, "object") || depth > 2 {
		return typ
	}
	props := schema.Get("properties")
	if !props.IsObject() {
		return "object"
	}
	required := make(map[string]struct{})
	schema.Get("required").ForEach(func(_, name ojson.Result) bool {
		required[name.String()] = struct{}{}
		return true
	})
	keys := make([]string, 0, len(props.Map()))
	for key := range props.Map() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		child := props.Get(ojson.Escape(key))
		childType := antigravityAGYTypeDisplay(child, depth+1)
		if childType == "" {
			childType = "value"
		}
		suffix := ""
		if _, ok := required[key]; !ok {
			suffix = "?"
		}
		parts = append(parts, key+suffix+": "+childType)
	}
	if len(parts) == 0 {
		return "object"
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func antigravityAGYTypeName(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "STRING":
		return "string"
	case "NUMBER":
		return "number"
	case "INTEGER":
		return "integer"
	case "BOOLEAN":
		return "boolean"
	case "ARRAY":
		return "array"
	case "OBJECT":
		return "object"
	case "NULL":
		return "null"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func antigravityAGYFirstSentence(description string) string {
	description = strings.TrimSpace(description)
	if description == "" {
		return ""
	}
	if idx := strings.Index(description, ". "); idx >= 0 {
		return description[:idx+1]
	}
	if idx := strings.IndexByte(description, '\n'); idx >= 0 {
		return strings.TrimSpace(description[:idx])
	}
	return description
}

// AntigravityAGYToolPromptSuffix renders the prompt additions for the tool
// profile. It is appended inside <System Prompt>.
func AntigravityAGYToolPromptSuffix(profile AntigravityAGYToolProfile) string {
	var b strings.Builder
	if profile.DisabledBuiltins {
		b.WriteString("\n\nsend_message, manage_task, list_resources, read_resource are disabled in this environment; do not call them.")
	}
	if profile.Catalog != "" {
		b.WriteString("\n\n## MCP tool reference\nAll tools are called through call_mcp_tool(ServerName, ToolName, Arguments).\n")
		b.WriteString(profile.Catalog)
	}
	if profile.ToolRestriction != "" {
		b.WriteString("\n\n")
		b.WriteString(profile.ToolRestriction)
	}
	return b.String()
}
