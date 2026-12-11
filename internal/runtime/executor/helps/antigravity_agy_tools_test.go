package helps

import (
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func antigravityAGYToolDoc() *ojson.Doc {
	return ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[
		{"name":"write","description":"Write content. Extra detail.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"},"content":{"type":"STRING"}},"required":["path","content"]}},
		{"name":"read","description":"Read a file. Extra detail.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}
	]}]}}`)
}

func TestAntigravityAGYToolProfileOmitsDownstreamTools(t *testing.T) {
	doc := antigravityAGYToolDoc()
	profile, changed := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	if !changed {
		t.Fatal("expected the tool profile to change the document")
	}
	decls := doc.Get("request.tools.0.functionDeclarations")
	if len(decls.Array()) != 1 || decls.Get("0.name").String() != "call_mcp_tool" {
		t.Fatalf("omit mode should only declare call_mcp_tool: %s", doc.String())
	}
	if len(profile.Servers) != 1 || profile.Servers[0].Name != "tools" || len(profile.Servers[0].Tools) != 2 {
		t.Fatalf("unexpected servers: %+v", profile.Servers)
	}
	for _, want := range []string{
		"- tools.read(path: string) — Read a file.",
		"- tools.write(content: string, path: string) — Write content.",
	} {
		if !strings.Contains(profile.Catalog, want) {
			t.Fatalf("catalog is missing %q:\n%s", want, profile.Catalog)
		}
	}
}

func TestAntigravityAGYToolProfileClientModeKeepsBuiltins(t *testing.T) {
	doc := antigravityAGYToolDoc()
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{IncludeBuiltins: true, ServerName: "tools", CatalogMode: "compact"})
	decls := doc.Get("request.tools.0.functionDeclarations")
	if len(decls.Array()) != 4 {
		t.Fatalf("client mode should declare the four official MCP tools: %s", doc.String())
	}
	for i, want := range []string{"call_mcp_tool", "list_resources", "read_resource", "manage_task"} {
		if got := decls.Get(strconv.Itoa(i) + ".name").String(); got != want {
			t.Fatalf("client tool %d = %q, want %q: %s", i, got, want, doc.String())
		}
	}
	if profile.DisabledBuiltins {
		t.Fatal("client mode should not mark built-ins disabled")
	}
}

func TestAntigravityAGYToolProfileMapsForcedToolChoice(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[
		{"name":"read","description":"Read a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}},
		{"name":"write","description":"Write a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}
	]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read"],"streamFunctionCallArguments":true}}}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	if got := doc.Get("request.toolConfig.functionCallingConfig.allowedFunctionNames"); got.Raw != `["call_mcp_tool"]` {
		t.Fatalf("allowedFunctionNames = %s, want [call_mcp_tool]", got.Raw)
	}
	if doc.Get("request.toolConfig.functionCallingConfig.streamFunctionCallArguments").Exists() {
		t.Fatal("streamFunctionCallArguments should be removed")
	}
	if strings.Contains(profile.Catalog, "tools.write") {
		t.Fatalf("catalog should be restricted to the allowed tool: %s", profile.Catalog)
	}
	if !strings.Contains(profile.ToolRestriction, "ToolName=read") {
		t.Fatalf("restriction is missing: %q", profile.ToolRestriction)
	}
}

func TestAntigravityAGYToolProfileFullCatalog(t *testing.T) {
	doc := antigravityAGYToolDoc()
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "full"})
	if !strings.Contains(profile.Catalog, `"type":"OBJECT"`) {
		t.Fatalf("full catalog should inline the schema: %s", profile.Catalog)
	}
}

func TestAntigravityAGYToolProfileReadsSnakeCaseParameters(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"read","description":"Read a file.","parameters_json_schema":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}]}]}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	if !strings.Contains(profile.Catalog, "tools.read(path: string)") {
		t.Fatalf("snake-case parameters_json_schema was not read: %s", profile.Catalog)
	}
}

func TestAntigravityAGYToolCatalogPreservesNumericEnums(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"set","description":"Set a value.","parameters":{"type":"OBJECT","properties":{"priority":{"type":"INTEGER","enum":[0,1]},"enabled":{"type":"BOOLEAN","enum":[true,false]}},"required":["priority"]}}]}]}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	for _, want := range []string{"priority: integer (0|1)", "enabled?: boolean (true|false)"} {
		if !strings.Contains(profile.Catalog, want) {
			t.Fatalf("catalog is missing %q: %s", want, profile.Catalog)
		}
	}
}

func TestAntigravityAGYToolProfilePreservesNativeTools(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"read","description":"Read.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}]}]}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	if !doc.Get("request.tools.1.googleSearch").Exists() {
		t.Fatalf("native googleSearch tool was dropped: %s", doc.Get("request.tools").Raw)
	}
	if doc.Get("request.tools.0.functionDeclarations.0.name").String() != "call_mcp_tool" {
		t.Fatalf("function declarations were not replaced: %s", doc.Get("request.tools").Raw)
	}
	if len(profile.Servers) != 1 || len(profile.Servers[0].Tools) != 1 {
		t.Fatalf("catalog should only list the function tool: %+v", profile.Servers)
	}
}

func TestAntigravityAGYToolProfilePreservesMixedNativeKeys(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"googleSearch":{},"functionDeclarations":[{"name":"read","description":"Read.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}]}]}}`)
	ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	found := false
	doc.Get("request.tools").ForEach(func(_, tool ojson.Result) bool {
		if tool.Get("googleSearch").Exists() {
			found = true
		}
		return true
	})
	if !found {
		t.Fatalf("mixed googleSearch key was dropped: %s", doc.Get("request.tools").Raw)
	}
}

func TestAntigravityAGYToolCatalogKeepsOversizedTools(t *testing.T) {
	big := strings.Repeat("x", 5000)
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[
		{"name":"alpha","description":"` + big + `","parameters":{"type":"OBJECT","properties":{"p":{"type":"STRING"}},"required":["p"]}},
		{"name":"beta","description":"Beta.","parameters":{"type":"OBJECT","properties":{"q":{"type":"STRING"}},"required":["q"]}}
	]}]}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "full"})
	for _, want := range []string{"tools.alpha", "tools.beta"} {
		if !strings.Contains(profile.Catalog, want) {
			t.Fatalf("catalog dropped %q after an oversized entry: %s", want, profile.Catalog)
		}
	}
}

func TestAntigravityAGYToolCatalogRendersNestedTypes(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"locate","description":"Locate.","parameters":{"type":"OBJECT","properties":{
		"location":{"type":"OBJECT","properties":{"latitude":{"type":"NUMBER"},"longitude":{"type":"NUMBER"}},"required":["latitude","longitude"]},
		"waypoints":{"type":"ARRAY","items":{"type":"OBJECT","properties":{"name":{"type":"STRING"}},"required":["name"]}}
	},"required":["location","waypoints"]}}]}]}}`)
	profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
	for _, want := range []string{
		"location: {latitude: number, longitude: number}",
		"waypoints: {name: string}[]",
	} {
		if !strings.Contains(profile.Catalog, want) {
			t.Fatalf("catalog is missing %q: %s", want, profile.Catalog)
		}
	}
}

// A forced tool choice may be spelled in camelCase, snake_case or a mix. Under
// the AGY profile the declared function becomes call_mcp_tool, so the allowlist
// must be remapped to it and exactly one camelCase control block must remain;
// a stale snake_case name would point the upstream request at a function that
// is no longer declared, and a dropped block would remove the restriction.
func TestAntigravityAGYToolProfileMapsForcedToolChoiceAcrossSpellings(t *testing.T) {
	for _, tc := range []struct{ name, config string }{
		{name: "camel", config: `"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read"]}}`},
		{name: "snake", config: `"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["read"]}}`},
		{name: "camel_outer_snake_inner", config: `"toolConfig":{"function_calling_config":{"mode":"ANY","allowed_function_names":["read"]}}`},
		{name: "snake_outer_camel_inner", config: `"tool_config":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read"]}}`},
		{name: "snake_names", config: `"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowed_function_names":["read"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[
				{"name":"read","description":"Read a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}},
				{"name":"write","description":"Write a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}
			]}],` + tc.config + `}}`)
			profile, _ := ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
			if got := doc.Get("request.tools.0.functionDeclarations.0.name").String(); got != "call_mcp_tool" {
				t.Fatalf("declaration = %q, want call_mcp_tool", got)
			}
			if got := doc.Get("request.toolConfig.functionCallingConfig.allowedFunctionNames").Raw; got != `["call_mcp_tool"]` {
				t.Fatalf("allowlist = %s, want [call_mcp_tool]", got)
			}
			if got := doc.Get("request.toolConfig.functionCallingConfig.mode").String(); got != "ANY" {
				t.Fatalf("mode = %q, want ANY kept", got)
			}
			for _, stale := range []string{
				"request.tool_config",
				"request.toolConfig.function_calling_config",
			} {
				if doc.Get(stale).Exists() {
					t.Fatalf("stale snake_case control block left behind at %s: %s", stale, doc.String())
				}
			}
			if !strings.Contains(profile.ToolRestriction, "ToolName=read") {
				t.Fatalf("restriction is missing the allowed downstream tool: %q", profile.ToolRestriction)
			}
		})
	}
}

// The streamed tool-argument flag must be removed whatever spelling the tool
// controls use, and whether or not the request pins an allowlist. A flag left
// in a snake_case container makes upstream stream partial arguments, which the
// response mapper cannot project, so the caller would see call_mcp_tool.
func TestAntigravityAGYToolProfileDisablesStreamingArgsAcrossSpellings(t *testing.T) {
	for _, tc := range []struct{ name, config string }{
		{name: "camel_with_allowlist", config: `"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read"],"streamFunctionCallArguments":true}}`},
		{name: "snake_no_allowlist", config: `"tool_config":{"function_calling_config":{"stream_function_call_arguments":true}}`},
		{name: "snake_outer_only", config: `"tool_config":{"functionCallingConfig":{"streamFunctionCallArguments":true}}`},
		{name: "snake_inner_only", config: `"toolConfig":{"function_calling_config":{"stream_function_call_arguments":true}}`},
		{name: "camel_flag_snake_key", config: `"toolConfig":{"functionCallingConfig":{"stream_function_call_arguments":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[
				{"name":"read","description":"Read a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}
			]}],` + tc.config + `}}`)
			_, _ = ApplyAntigravityAGYToolProfileDoc(doc, AntigravityAGYToolProfileOptions{ServerName: "tools", CatalogMode: "compact"})
			for _, path := range []string{
				"request.toolConfig.functionCallingConfig.streamFunctionCallArguments",
				"request.toolConfig.functionCallingConfig.stream_function_call_arguments",
				"request.toolConfig.function_calling_config",
				"request.tool_config",
			} {
				if doc.Get(path).Exists() {
					t.Fatalf("streaming flag or its snake_case container survived at %s: %s", path, doc.String())
				}
			}
			if got := doc.Get("request.tools.0.functionDeclarations.0.name").String(); got != "call_mcp_tool" {
				t.Fatalf("declaration = %q, want call_mcp_tool", got)
			}
		})
	}
}
