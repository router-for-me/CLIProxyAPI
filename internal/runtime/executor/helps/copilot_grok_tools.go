package helps

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	applypatch "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/apply-patch"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// The CLI exposes discovery to Grok as a function. The caller owns its tool
// registry and returns the matching declarations in tool_search_output.
const copilotGrokSearch = "tool_search_tool"
const copilotGrokSearchSchema = `{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":200,"description":"A search query describing the tool capability you need. Be specific and include relevant keywords. If you know the relevant deferred tool name, include the exact tool name for more accurate results."},"limit":{"type":"integer","minimum":1,"maximum":20,"default":5,"description":"Maximum number of matching tools to load (default: 5)."}},"required":["query"]}`
const copilotGrokSearchDescription = "Search for tools in the tool registry to discover capabilities for completing the current task. Use this when you need functionality not provided by your currently available tools. The search queries against tool names, descriptions, and parameter information to find the most relevant tools. Returns references to matching tools which will be expanded into full definitions you can then invoke."
const copilotGrokWebSearch = "web_search"

type copilotGrokTool struct {
	kind, namespace, name string
}

type grokDeclaration struct {
	ref      copilotGrokTool
	tool     ojson.Result
	deferred bool
}

// CopilotGrokResponses maps a single request's client identities to the flat
// functions accepted by Copilot's Grok route, and back on the reply.
type CopilotGrokResponses struct {
	hostedWebSearch      bool
	names                map[copilotGrokTool]string
	functions            map[string]copilotGrokTool
	calls                map[string]*grokStreamCall
	sequenceOffset       int64
	scope                uuid.UUID
	turns                *CopilotTurnLinks
	early                map[string]uuid.UUID
	unresolvedChoice     string
	unresolvedChoiceTool string
}

func grokToolRef(tool ojson.Result, namespace string) copilotGrokTool {
	return copilotGrokTool{
		kind: cmp.Or(tool.Get("type").String(), "function"), namespace: namespace,
		name: cmp.Or(tool.Get("name").String(), tool.Get("function.name").String()),
	}
}

// Copilot's Grok /responses route rejects Codex Desktop's codex_app
// automation_update schema ($defs/$ref and nested oneOf) with HTTP 400.
func isCopilotGrokFilteredTool(ref copilotGrokTool) bool {
	if ref.kind != "function" {
		return false
	}
	if common.IsDevinCodexAppAutomationUpdate(ref.namespace, ref.name) {
		return true
	}
	ns := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ref.namespace)), "mcp__"), "__")
	name := strings.ToLower(strings.TrimSpace(ref.name))
	if ns != "" {
		return ns == "codex_app" && name == "automation_update"
	}
	return name == "codex_app__automation_update" || name == "codex_app-automation_update"
}

func grokDeclarations(tools ojson.Result, discovered bool) []grokDeclaration {
	var result []grokDeclaration
	add := func(tool ojson.Result, namespace string, deferred bool) {
		ref := grokToolRef(tool, namespace)
		switch ref.kind {
		case "function", "custom":
			if ref.name == "" || isCopilotGrokFilteredTool(ref) {
				return
			}
		case util.ResponsesToolSearchType:
			if discovered || !util.IsResponsesClientToolSearchDeclaration(tool) {
				return
			}
			ref = copilotGrokTool{kind: util.ResponsesToolSearchType}
		default:
			return
		}
		result = append(result, grokDeclaration{ref, tool, !discovered && (deferred || tool.Get("defer_loading").Bool())})
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case copilotGrokWebSearch:
			// Dropping options such as external_web_access:false would turn a
			// restricted search into an unrestricted one.
			if !discovered && len(tool.Map()) == 1 {
				result = append(result, grokDeclaration{ref: copilotGrokTool{kind: copilotGrokWebSearch}, tool: tool})
			}
		case "namespace":
			children := tool.Get("tools")
			if !children.IsArray() {
				children = tool.Get("children")
			}
			for _, child := range children.Array() {
				add(child, tool.Get("name").String(), tool.Get("defer_loading").Bool())
			}
		default:
			add(tool, "", false)
		}
	}
	return result
}

// CanonicalToolName resolves a flattened Grok wire tool name back to its
// original namespaced tool name for schema compatibility matching.
func (g *CopilotGrokResponses) CanonicalToolName(wireName string) string {
	if g == nil {
		return wireName
	}
	ref, ok := g.functions[wireName]
	if !ok || ref.name == "" {
		return wireName
	}
	if ref.namespace != "" {
		return ref.namespace + "__" + ref.name
	}
	return ref.name
}

func (g *CopilotGrokResponses) wireName(ref copilotGrokTool) string {
	if ref.kind == util.ResponsesToolSearchType {
		return copilotGrokSearch
	}
	if g.hostedWebSearch && ref.namespace == "" && ref.name == copilotGrokWebSearch {
		return "clientfn_web_search"
	}
	// Codex presents MCP tools either as mcp__server + tool or as a
	// flat mcp__server__tool. Both spellings become server-tool on the wire.
	if mcp, ok := strings.CutPrefix(ref.name, "mcp__"); ok {
		if server, tool, found := strings.Cut(mcp, "__"); found && server != "" && tool != "" {
			return server + "-" + tool
		}
	}
	if ref.namespace != "" {
		return strings.TrimSuffix(strings.TrimPrefix(ref.namespace, "mcp__"), "__") + "-" + ref.name
	}
	return ref.name
}

func (g *CopilotGrokResponses) bind(ref copilotGrokTool) string {
	if existing, ok := g.names[ref]; ok {
		return existing
	}
	base := g.wireName(ref)
	name := base
	for suffix := 1; ; suffix++ {
		if _, taken := g.functions[name]; !taken {
			break
		}
		name = base + "_" + strconv.Itoa(suffix)
	}
	g.names[ref], g.functions[name] = name, ref
	return name
}

func (d grokDeclaration) function(wireName string) []byte {
	fn := ojson.NewDocString(`{"type":"function","strict":false}`)
	_ = fn.Set("name", wireName)
	description := util.ResponsesToolDescription(d.tool)
	parameters := util.ResponsesToolParameters(d.tool).Raw
	switch d.ref.kind {
	case util.ResponsesToolSearchType:
		description = copilotGrokSearchDescription
		parameters = cmp.Or(parameters, copilotGrokSearchSchema)
	case "custom":
		parameters = `{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}`
		if applypatch.IsCustomTool(d.tool) {
			description, parameters = applypatch.Description(d.tool), string(applypatch.Parameters())
		} else if grammar := d.tool.Get("format.definition").String(); grammar != "" {
			description = strings.TrimSpace(description + "\n\nInput grammar:\n" + grammar)
		}
	case "function":
		if strict := d.tool.Get("strict"); strict.Exists() {
			_ = fn.SetRaw("strict", strict.Raw)
		}
	}
	if description != "" {
		_ = fn.Set("description", description)
	}
	_ = fn.SetRaw("parameters", cmp.Or(parameters, `{"type":"object","properties":{}}`))
	grokSchemaConstraints(fn, "parameters", fn.Get("parameters"))
	return fn.Bytes()
}

// Copilot CLI moves these JSON Schema constraints into a description on the
// same schema node. Property names and values in examples remain literal.
func grokSchemaConstraints(doc *ojson.Doc, path string, node ojson.Result) {
	if !node.IsObject() {
		return
	}
	var hints []string
	for _, key := range []string{"minLength", "maxLength", "pattern", "format", "minimum", "maximum", "multipleOf", "exclusiveMinimum", "exclusiveMaximum", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties"} {
		if value := node.Get(key); value.Exists() {
			hints = append(hints, key+": "+value.Raw)
			_ = doc.Delete(path + "." + key)
		}
	}
	if len(hints) > 0 {
		description := "{" + strings.Join(hints, ", ") + "}"
		if original := node.Get("description").String(); original != "" {
			description = original + "\n\n" + description
		}
		_ = doc.Set(path+".description", description)
	}
	node.ForEach(func(key, value ojson.Result) bool {
		child := path + "." + key.String()
		switch key.String() {
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			value.ForEach(func(name, schema ojson.Result) bool {
				grokSchemaConstraints(doc, child+".:"+ojson.Escape(name.String()), schema)
				return true
			})
		case "items", "prefixItems", "allOf", "anyOf", "oneOf", "additionalProperties", "contains", "not", "if", "then", "else":
			if value.IsArray() {
				for i, schema := range value.Array() {
					grokSchemaConstraints(doc, child+"."+strconv.Itoa(i), schema)
				}
			} else {
				grokSchemaConstraints(doc, child, value)
			}
		}
		return true
	})
}

func (c *CopilotTurnLinks) PrepareGrokResponses(doc *ojson.Doc, authID string, opts cliproxyexecutor.Options) *CopilotGrokResponses {
	g := &CopilotGrokResponses{names: make(map[copilotGrokTool]string), functions: make(map[string]copilotGrokTool), turns: c}
	if authID != "" {
		scope, _ := copilotSessionScope(authID, opts)
		g.scope = uuid.NewSHA1(scope, []byte("grok-reasoning\x00"+doc.Get("model").String()))
	}
	input := doc.Get("input").Array()
	decls := grokDeclarations(doc.Get("tools"), false)
	hasTools := doc.Get("tools").IsArray() || doc.Get("additional_tools").IsArray()
	var discovered []grokDeclaration
	var unqualifiedFunctionNames []string
	queries := make(map[string]string)
	for _, item := range input {
		switch item.Get("type").String() {
		case "function_call":
			if item.Get("namespace").String() == "" {
				unqualifiedFunctionNames = append(unqualifiedFunctionNames, grokToolRef(item, "").name)
			}
		case "additional_tools":
			decls = append(decls, grokDeclarations(item.Get("tools"), false)...)
			hasTools = true
		case util.ResponsesToolSearchCallType:
			if util.IsResponsesClientToolSearchItem(item) {
				queries[common.ExtractResponsesCallID(item)] = ojson.Get(item.Get("arguments").String(), "query").String()
			}
		case util.ResponsesToolSearchOutputType:
			if util.IsResponsesClientToolSearchItem(item) {
				discovered = append(discovered, grokDeclarations(item.Get("tools"), true)...)
				hasTools = true
			}
		}
	}
	decls = append(decls, grokDeclarations(doc.Get("additional_tools"), false)...)
	decls = append(decls, discovered...)
	_ = util.DeleteJSONDocIfExists(doc, "additional_tools")

	var hasSearch bool
	for _, d := range decls {
		switch d.ref.kind {
		case "function":
			if d.ref.namespace == "" {
				unqualifiedFunctionNames = append(unqualifiedFunctionNames, d.ref.name)
			}
		case util.ResponsesToolSearchType:
			hasSearch = true
		case copilotGrokWebSearch:
			g.hostedWebSearch = true
		}
	}
	// Reserve literal names from both declarations and replayed calls before assigning aliases.
	for _, name := range unqualifiedFunctionNames {
		ref := copilotGrokTool{kind: "function", name: name}
		if name != "" && g.wireName(ref) == name {
			g.bind(ref)
		}
	}
	var tools [][]byte
	emitted := make(map[copilotGrokTool]bool)
	for _, d := range decls {
		if emitted[d.ref] {
			continue
		}
		if d.ref.kind == copilotGrokWebSearch {
			tools = append(tools, []byte(d.tool.Raw))
		} else {
			// Reserve deferred names too so discovery cannot rename an earlier call.
			name := g.bind(d.ref)
			if hasSearch && d.deferred && d.ref.kind != util.ResponsesToolSearchType {
				continue
			}
			tools = append(tools, d.function(name))
		}
		emitted[d.ref] = true
	}
	if hasTools {
		_ = doc.SetRawBytes("tools", common.JoinRawArray(tools))
	}
	g.prepareChoice(doc)
	g.prepareInput(doc, input, queries, opts.SourceFormat == translator.FormatOpenAIResponse || opts.SourceFormat == translator.FormatCodex)
	return g
}

func (g *CopilotGrokResponses) prepareInput(doc *ojson.Doc, input []ojson.Result, queries map[string]string, responsesIDs bool) {
	ids := make(map[string]int)
	for _, item := range input {
		if id := item.Get("id").String(); id != "" {
			ids[id]++
		}
	}
	// Removing declaration-only input items must not shift the remaining paths.
	for i := len(input) - 1; i >= 0; i-- {
		item := input[i]
		path := "input." + strconv.Itoa(i)
		var callID string
		switch item.Get("type").String() {
		case "additional_tools":
			_ = doc.Delete(path)
		case "reasoning":
			g.restoreReasoning(doc, path, item)
		case "function_call", "custom_tool_call":
			callID = item.Get("call_id").String()
			ref := grokToolRef(item, item.Get("namespace").String())
			if ref.kind == "custom_tool_call" {
				ref.kind = "custom"
				_ = doc.Set(path+".type", "function_call")
				_ = doc.Set(path+".arguments", applypatch.WrapInput(item.Get("input").String()))
				_ = doc.Delete(path + ".input")
			} else {
				ref.kind = "function"
			}
			if ref.name != "" {
				if name := g.bind(ref); name != item.Get("name").String() {
					_ = doc.Set(path+".name", name)
				}
			}
			_ = util.DeleteJSONDocIfExists(doc, path+".namespace")
		case "custom_tool_call_output":
			_ = doc.Set(path+".type", "function_call_output")
		case util.ResponsesToolSearchCallType, util.ResponsesToolSearchOutputType:
			if !util.IsResponsesClientToolSearchItem(item) {
				continue
			}
			call := ojson.NewDocString("{}")
			_ = call.Set("call_id", common.ExtractResponsesCallID(item))
			if item.Get("type").String() == util.ResponsesToolSearchCallType {
				callID = common.ExtractResponsesCallID(item)
				_ = call.Set("type", "function_call")
				_ = call.Set("name", g.bind(copilotGrokTool{kind: util.ResponsesToolSearchType}))
				_ = call.Set("arguments", cmp.Or(item.Get("arguments").String(), "{}"))
				for _, key := range []string{"id", "status"} {
					if value := item.Get(key); value.Type == ojson.String {
						_ = call.Set(key, value.String())
					}
				}
			} else {
				var matches []string
				for _, d := range grokDeclarations(item.Get("tools"), true) {
					match := "- " + g.names[d.ref]
					if desc := util.ResponsesToolDescription(d.tool); desc != "" {
						match += ": " + desc
					}
					matches = append(matches, match)
				}
				_ = call.Set("type", "function_call_output")
				if len(matches) > 0 {
					_ = call.Set("output", fmt.Sprintf("Loaded %d matching tool(s) for the next step:\n%s", len(matches), strings.Join(matches, "\n")))
				} else {
					_ = call.Set("output", fmt.Sprintf("No tools found matching '%s'. Try broader capability keywords.", queries[common.ExtractResponsesCallID(item)]))
				}
			}
			_ = doc.SetRaw(path, call.String())
		}
		if responsesIDs && callID != "" {
			// CLI reconstructs historical function IDs from call_id. Preserve an
			// explicitly referenced item or an ID already used elsewhere.
			id, wireID := item.Get("id").String(), "fc_"+callID
			if id != wireID && ids[id] <= 1 && ids[wireID] == 0 {
				_ = doc.Set(path+".id", wireID)
				ids[wireID]++
			}
			if item.Get("status").String() == "" {
				_ = doc.Set(path+".status", "completed")
			}
		}
	}
}

func (g *CopilotGrokResponses) prepareChoice(doc *ojson.Doc) {
	choice := doc.Get("tool_choice")
	if !choice.IsObject() {
		return
	}
	resolve := func(choice ojson.Result) string {
		kind := strings.ToLower(strings.TrimSpace(choice.Get("type").String()))
		var nested ojson.Result
		switch kind {
		case util.ResponsesToolSearchType:
			if !util.IsResponsesClientToolSearchItem(choice) {
				return ""
			}
			return g.names[copilotGrokTool{kind: kind}]
		case "function", "custom":
			nested = choice.Get(kind)
		case "", "tool":
			fn, custom := choice.Get("function"), choice.Get("custom")
			switch {
			case fn.IsObject() && !custom.IsObject():
				kind, nested = "function", fn
			case custom.IsObject() && !fn.IsObject():
				kind, nested = "custom", custom
			}
		}
		return g.names[copilotGrokTool{
			kind:      cmp.Or(kind, "function"),
			name:      cmp.Or(strings.TrimSpace(choice.Get("name").String()), strings.TrimSpace(nested.Get("name").String())),
			namespace: cmp.Or(strings.TrimSpace(choice.Get("namespace").String()), strings.TrimSpace(nested.Get("namespace").String())),
		}]
	}
	var choices []ojson.Result
	var mode string
	switch choice.Get("type").String() {
	case copilotGrokWebSearch:
		if !g.hostedWebSearch {
			return // The final payload check reports unavailable required tools.
		}
		// Grok accepts required with only the hosted tool, but rejects the typed choice.
		choices, mode = []ojson.Result{choice}, "required"
	case "allowed_tools":
		nested := choice.Get("allowed_tools")
		selectors := choice.Get("tools")
		if !selectors.IsArray() {
			selectors = nested.Get("tools")
		}
		choices = selectors.Array()
		mode = strings.ToLower(cmp.Or(strings.TrimSpace(choice.Get("mode").String()), strings.TrimSpace(nested.Get("mode").String()), "auto"))
	default:
		if name := resolve(choice); name != "" {
			_ = doc.SetRaw("tool_choice", `{"type":"function"}`)
			_ = doc.Set("tool_choice.name", name)
		} else {
			g.unresolvedChoice = choice.Raw
			kind, wireName := choice.Get("type").String(), choice.Get("name").String()
			for _, tool := range doc.Get("tools").Array() {
				if tool.Get("type").String() == kind && tool.Get("name").String() == wireName {
					g.unresolvedChoiceTool = tool.Raw
					break
				}
			}
		}
		return
	}
	allowed := make(map[string]bool)
	allowedNamespaces := make(map[string]bool)
	var allowWebSearch bool
	for _, tool := range choices {
		switch tool.Get("type").String() {
		case copilotGrokWebSearch:
			allowWebSearch = true
		case "namespace":
			if ns := cmp.Or(tool.Get("name").String(), tool.Get("namespace").String()); ns != "" {
				allowedNamespaces[ns] = true
			}
		default:
			if name := resolve(tool); name != "" {
				allowed[name] = true
			}
		}
	}
	var selected [][]byte
	// Namespace membership follows the original declaration even when the wire name needs an alias.
	for _, tool := range doc.Get("tools").Array() {
		name := tool.Get("name").String()
		if allowed[name] || allowedNamespaces[g.functions[name].namespace] || allowWebSearch && tool.Get("type").String() == copilotGrokWebSearch {
			selected = append(selected, []byte(tool.Raw))
		}
	}
	_ = doc.SetRawBytes("tools", common.JoinRawArray(selected))
	if len(selected) == 0 && mode == "auto" {
		mode = "none"
	}
	_ = doc.Set("tool_choice", mode)
}

// Check the final configured payload so a caller can replace an unavailable tool.
func (g *CopilotGrokResponses) MissingRequiredTool(doc *ojson.Doc) bool {
	choice := doc.Get("tool_choice")
	tools := doc.Get("tools")
	if !tools.IsArray() {
		return false
	}
	if !choice.IsObject() {
		return choice.String() == "required" && len(tools.Array()) == 0
	}
	kind, name := choice.Get("type").String(), choice.Get("name").String()
	if kind == "allowed_tools" {
		return false // A payload rule supplied its own allowed_tools selection.
	}
	if choice.Get("namespace").String() != "" {
		return true
	}
	unchangedUnresolved := g.unresolvedChoice != "" && choice.Raw == g.unresolvedChoice
	for _, tool := range tools.Array() {
		if tool.Get("type").String() == kind && tool.Get("name").String() == name {
			if unchangedUnresolved && g.unresolvedChoiceTool != "" && tool.Raw == g.unresolvedChoiceTool {
				continue
			}
			return false
		}
	}
	return true
}
