package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotGrokFinalReasoningReplay(t *testing.T) {
	const model = "grok-4.7"
	for _, tc := range []struct {
		name        string
		stream      bool
		content     string
		replayToken string
	}{
		{"stream client echoes item.done", true, "", "early"},
		{"stream client echoes completed", true, "", "terminal"},
		{"upstream supplied null", true, `,"content":null`, "early"},
		{"nonstream client adds null", false, "", "terminal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			final := `{"type":"reasoning","id":"rs_1","status":"completed","summary":[{"type":"summary_text","text":"final"}],"encrypted_content":"terminal"` + tc.content + `}`
			upstream := `{"id":"resp_1","object":"response","status":"completed","output":[` + final + `]}`
			if tc.stream {
				upstream = "data: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"early","summary":[]}}` +
					"\n\ndata: " + `{"type":"response.completed","response":` + upstream + `}` + "\n\n"
			}
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(upstream)), Request: r}, nil
			}))
			e := NewCopilotExecutor(nil)
			auth := copilotTestAuth(t, "a", model, copilot.Responses)
			opts := x.Options{SourceFormat: tr.FormatOpenAIResponse, Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: "same-session"}}
			req := x.Request{Model: model, Payload: []byte(`{"input":"hi","store":false}`)}
			if tc.stream {
				r, err := e.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range r.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := e.Execute(ctx, auth, req, opts); err != nil {
				t.Fatal(err)
			}
			req.Payload = fmt.Appendf(nil, `{"input":[{"type":"reasoning","content":null,"encrypted_content":%q,"summary":[]}]}`, tc.replayToken)
			for _, session := range []string{"same-session", "other-session"} {
				opts.Metadata[x.CanonicalSessionIDMetadataKey] = session
				p, err := e.prepare(ctx, auth, req, opts, tc.stream, false)
				if err != nil {
					t.Fatal(err)
				}
				item := ojson.GetBytes(p.body, "input.0")
				if session == "same-session" {
					if item.Raw != final {
						t.Fatalf("replayed %s, want terminal item %s", item.Raw, final)
					}
				} else if item.Get("content").Exists() || item.Get("encrypted_content").String() != tc.replayToken || item.Get("id").Exists() {
					t.Fatalf("foreign reasoning restored: %s", item.Raw)
				}
			}
		})
	}
}

func TestCopilotGrokChatToolReplay(t *testing.T) {
	const model = "grok-4.7"
	const result = `{"id":"resp","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"terminal"},{"id":"fc_1","type":"function_call","status":"completed","name":"wireprobe-read_marker","call_id":"call_1","arguments":"{}"}]}`
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(result)), Request: r}, nil
	}))
	e := NewCopilotExecutor(nil)
	auth := copilotTestAuth(t, "a", model, copilot.Responses)
	opts := x.Options{SourceFormat: tr.FormatOpenAI, Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: "chat-session"}}
	doc := ojson.NewDocString(`{"messages":[{"role":"user","content":"check"}],"tools":[{"type":"function","function":{"name":"mcp__wireprobe__read_marker","parameters":{"type":"object","properties":{}}}}]}`)
	req := x.Request{Model: model, Payload: doc.Bytes()}
	resp, err := e.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	message := ojson.GetBytes(resp.Payload, "choices.0.message")
	if message.Get("tool_calls.0.function.name").String() != "mcp__wireprobe__read_marker" {
		t.Fatalf("unexpected chat tool name: %s", message.Raw)
	}
	_ = doc.SetRaw("messages.-1", message.Raw)
	_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_1","content":"ok"}`)
	req.Payload = doc.Bytes()
	p, err := e.prepare(ctx, auth, req, opts, false, false)
	if err != nil {
		t.Fatal(err)
	}
	input := ojson.GetBytes(p.body, "input")
	if input.Get(`#(type=="reasoning").encrypted_content`).String() != "terminal" || input.Get(`#(type=="function_call").name`).String() != "wireprobe-read_marker" {
		t.Fatalf("upstream tool turn was not restored: %s", input.Raw)
	}
}

func TestCopilotGrokFunctionSchema(t *testing.T) {
	const model = "grok-4.7"
	const payload = `{"input":"hi","tools":[{"type":"function","name":"edit","parameters":{"type":"object","minProperties":1,"properties":{"field.name":{"type":"string","description":"value","maxLength":8,"pattern":"abc","examples":["abc"]},"0":{"type":"number","minimum":1},"minimum":{"type":"array","items":{"type":"integer","maximum":7},"maxItems":4}},"examples":[{"minimum":2}],"additionalProperties":false}}]}`
	req := x.Request{Model: model, Payload: []byte(payload)}
	p, err := NewCopilotExecutor(nil).prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	schema := ojson.GetBytes(p.body, "tools.0.parameters")
	for _, tc := range []struct{ path, want string }{
		{"description", "{minProperties: 1}"},
		{`properties.field\.name.description`, "value\n\n{maxLength: 8, pattern: \"abc\"}"},
		{`properties.field\.name.examples.0`, "abc"},
		{"properties.0.description", "{minimum: 1}"},
		{"properties.minimum.description", "{maxItems: 4}"},
		{"properties.minimum.items.description", "{maximum: 7}"},
		{"examples.0.minimum", "2"},
		{"additionalProperties", "false"},
	} {
		if got := schema.Get(tc.path).String(); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.path, got, tc.want)
		}
	}
	if schema.Get("minProperties").Exists() || schema.Get(`properties.field\.name.maxLength`).Exists() || schema.Get("properties.minimum.items.maximum").Exists() {
		t.Fatalf("wire schema still contains unsupported constraints: %s", schema.Raw)
	}
}

func TestCopilotGrokEmptyToolSearch(t *testing.T) {
	const model = "grok-4.6"
	req := x.Request{Model: model, Payload: []byte(`{"input":[{"type":"tool_search_call","id":"issued","call_id":"s","execution":"client","arguments":{"query":"missing"}},{"type":"tool_search_output","execution":"client","call_id":"s","tools":[]}],"tools":[{"type":"tool_search","execution":"client"}]}`)}
	p, err := NewCopilotExecutor(nil).prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	wire := ojson.ParseBytes(p.body)
	if got := wire.Get("input.1.output").String(); got != "No tools found matching 'missing'. Try broader capability keywords." || wire.Get("tools.#").Int() != 1 || wire.Get("input.0.id").String() != "fc_s" || wire.Get("input.0.status").String() != "completed" {
		t.Fatalf("empty search result: %s", p.body)
	}
}

func TestCopilotGrokSearchParameters(t *testing.T) {
	const model = "grok-4.7"
	for _, tc := range []struct{ name, parameters, arguments string }{
		{"client schema", `{"type":"object","properties":{"goal":{"type":"string"}},"required":["goal"],"additionalProperties":false}`, `{"goal":"find a marker"}`},
		{"empty schema", "{}", `{"tag":"marker"}`},
		{"default schema", "", `{"query":"marker"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := ojson.NewDocString(`{"input":"hi","tools":[{"type":"tool_search","execution":"client"}]}`)
			if tc.parameters != "" {
				_ = payload.SetRaw("tools.0.parameters", tc.parameters)
			}
			req := x.Request{Model: model, Payload: payload.Bytes()}
			p, err := NewCopilotExecutor(nil).prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
			if err != nil {
				t.Fatal(err)
			}
			schema := ojson.GetBytes(p.body, "tools.0.parameters")
			if tc.parameters != "" {
				if schema.Raw != tc.parameters {
					t.Errorf("wire schema = %s, want %s", schema.Raw, tc.parameters)
				}
			} else if schema.Get("required.0").String() != "query" || schema.Get("properties.limit.type").String() != "integer" {
				t.Errorf("default search schema = %s", schema.Raw)
			}
			response := fmt.Sprintf(`{"object":"response","status":"completed","output":[{"type":"function_call","name":"tool_search_tool","call_id":"c","arguments":%q}]}`, tc.arguments)
			events, err := executeGrokTestResponse(t, tr.FormatOpenAIResponse, false, payload.String(), response)
			if err != nil {
				t.Fatal(err)
			}
			call := events[0].Get("output.0")
			if call.Get("type").String() != "tool_search_call" || call.Get("arguments").Raw != tc.arguments {
				t.Errorf("restored search call = %s", call.Raw)
			}
		})
	}
}

func TestCopilotGrokExplicitTools(t *testing.T) {
	const model = "grok-4.6"
	doc := ojson.NewDocString(`{"input":"hi","tools":[{"type":"function","name":"web_fetch"},{"type":"function","name":"edit"},{"type":"function","name":"create"},{"type":"function","name":"mcp__one__read_marker"}]}`)
	for i := range 205 {
		_ = doc.SetRaw("tools.-1", fmt.Sprintf(`{"type":"namespace","name":"mcp__server%d","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"arg":{"type":"number"}}}}]}`, i))
	}
	e := NewCopilotExecutor(nil)
	p, err := e.prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), x.Request{Model: model, Payload: doc.Bytes()}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	wire := ojson.ParseBytes(p.body)
	if wire.Get("tools.#").Int() != 209 || wire.Get("tools.208.name").String() != "server204-read" || wire.Get("tools.208.parameters.properties.arg.type").String() != "number" {
		t.Fatal("explicit tool declarations were folded or dropped")
	}
	if wire.Get("tools.3.name").String() != "one-read_marker" || wire.Get(`tools.#(type!="function")`).Exists() || wire.Get(`tools.#(name=="tool_search_tool")`).Exists() {
		t.Fatal("unexpected tool identity or implicit search")
	}
}

func TestCopilotGrokSelectedByFusion(t *testing.T) {
	var meta copilot.AutoMetadata
	if err := json.Unmarshal([]byte(`{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":true}}]}`), &meta); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"grok-4.7", "gpt-5.3-codex"} {
		t.Run(model, func(t *testing.T) {
			auth := copilotTestAuth(t, t.Name(), model, copilot.Responses)
			auth.CopilotCatalog = auth.CopilotCatalog.WithAuto(meta)
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/auto" {
					t.Fatalf("unexpected route selection path %q", r.URL.Path)
				}
				wire := fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":["/responses"]},"session_token":"inference-token-for-test","expires_at":%d}`, model, time.Now().Add(time.Hour).Unix())
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
			}))
			req := x.Request{Model: copilot.FusionStandardModel, Payload: []byte(`{"input":[{"role":"user","content":"hello"}],"tools":[{"type":"namespace","name":"mcp__wireprobe","tools":[{"type":"function","name":"read_marker"}]}]}`)}
			p, err := NewCopilotExecutor(nil).prepare(ctx, auth, req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
			if err != nil {
				t.Fatal(err)
			}
			wire := ojson.ParseBytes(p.body)
			if wire.Get("model").String() != model || (wire.Get("tools.0.name").String() == "wireprobe-read_marker") != (model == "grok-4.7") {
				t.Fatalf("selected model %s, got %s", model, p.body)
			}
		})
	}
}

func TestCopilotAutoGrokPhysicalRoute(t *testing.T) {
	for _, tc := range []struct {
		model, endpoint string
		grok            bool
	}{{"grok-4.6", copilot.Responses, true}, {"grok-4.7", copilot.Responses, true}, {"grok-4.7", copilot.Chat, false}, {"gpt-5.3-codex", copilot.Responses, false}} {
		model := copilot.Model{ID: tc.model, Endpoints: []string{tc.endpoint}}
		route, ok := model.AutoRoute(copilot.NewCatalog([]copilot.Model{model}, time.Time{}))
		if !ok || route.Endpoint != tc.endpoint || route.GrokResponses != tc.grok {
			t.Errorf("physical route %s %s: ok=%v, route=%+v", tc.model, tc.endpoint, ok, route)
		}
	}
}

func TestCopilotGrokResponsesRequest(t *testing.T) {
	const payload = `{
		"previous_response_id":"resp_prev","tools":[{"type":"tool_search","execution":"client"},{"type":"web_search_preview_2025_03_11","search_context_size":"low"},{"type":"namespace","name":"mcp__wireprobe","tools":[{"type":"function","name":"read_marker"}]}],
		"input":[{"type":"reasoning","id":"rs_1","content":null,"encrypted_content":"opaque","summary":[]},{"type":"reasoning","id":"rs_2","content":[]}]
	}`
	for _, tc := range []struct {
		model string
		grok  bool
	}{{"grok-4.6", true}, {"grok-4.7", true}, {"gpt-5.3-codex", false}} {
		t.Run(tc.model, func(t *testing.T) {
			exec := NewCopilotExecutor(nil)
			auth := copilotTestAuth(t, "a", tc.model, copilot.Responses)
			opts := x.Options{SourceFormat: tr.FormatOpenAIResponse}
			p, err := exec.prepare(t.Context(), auth, x.Request{Model: copilot.ModelPrefix + tc.model, Payload: []byte(payload)}, opts, false, false)
			if err != nil {
				t.Fatal(err)
			}
			doc := ojson.NewDoc(p.body)
			if doc.Get("previous_response_id").String() != "resp_prev" || doc.Get("input.0.encrypted_content").String() != "opaque" || doc.Get("input.0.id").String() != "rs_1" || !doc.Get("input.0.summary").IsArray() || !doc.Get("input.1.content").IsArray() {
				t.Fatalf("lost replay fields: %s", p.body)
			}
			if tc.grok {
				if doc.Get("input.0.content").Exists() || doc.Get("tools.0.type").String() != "function" || doc.Get("tools.0.name").String() != "tool_search_tool" || doc.Get("tools.0.parameters.properties.limit.type").String() != "integer" || doc.Get("tools.1.name").String() != "wireprobe-read_marker" || doc.Get("tools.#").Int() != 2 {
					t.Fatalf("unexpected Grok request: %s", p.body)
				}
			} else if !doc.Get("input.0.content").Exists() || doc.Get("tools.0.type").String() != "tool_search" || doc.Get("tools.1.type").String() != "web_search_preview_2025_03_11" || doc.Get("tools.2.type").String() != "namespace" {
				t.Fatalf("native GPT request changed: %s", p.body)
			}
		})
	}
}

func TestCopilotGrokHostedToolChoice(t *testing.T) {
	const model = "grok-4.7"
	const web = `{"type":"web_search"}`
	const fetch = `{"type":"function","name":"web_fetch"}`
	const cached = `{"type":"web_search","external_web_access":false}`
	const mixed = web + "," + fetch
	for _, tc := range []struct {
		name, tools, choice, wantChoice, wantTools string
		wantError                                  bool
	}{
		{"pi web search", web, `"auto"`, "auto", web, false},
		{"optional cached web search", cached + "," + fetch, `"auto"`, "auto", "web_fetch", false},
		{"force cached web search", cached + "," + fetch, web, "", "", true},
		{"force hosted search", mixed, web, "required", web, false},
		{"required preview search", `{"type":"web_search_preview"}`, `"required"`, "", "", true},
		{"force hosted discovery", `{"type":"tool_search","execution":"client"},{"type":"tool_search","execution":"server"}`, `{"type":"tool_search","execution":"server"}`, "", "", true},
		{"required with a client function", mixed, `"required"`, "required", web + ",web_fetch", false},
		{"allow only hosted search", mixed, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"}]}`, "auto", web, false},
		{"require only hosted search", mixed, `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`, "required", web, false},
		{"allow hosted and client tools", mixed + `,{"type":"function","name":"other"}`, `{"type":"allowed_tools","tools":[` + fetch + `,` + web + `]}`, "auto", web + ",web_fetch", false},
		{"client function cannot satisfy hosted choice", `{"type":"function","name":"web_search"}`, `{"type":"allowed_tools","tools":[{"type":"web_search"}]}`, "none", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := x.Request{Model: model, Payload: fmt.Appendf(nil, `{"input":"hi","tools":[%s],"tool_choice":%s}`, tc.tools, tc.choice)}
			p, err := NewCopilotExecutor(nil).prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
			if tc.wantError {
				if status, ok := err.(x.StatusError); !ok || status.StatusCode() != http.StatusBadRequest || !strings.Contains(err.Error(), "tool_choice") {
					t.Fatalf("expected unavailable tool error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wire := ojson.ParseBytes(p.body)
			var tools []string
			for _, tool := range wire.Get("tools").Array() {
				if tool.Get("type").String() == "function" {
					tools = append(tools, tool.Get("name").String())
				} else {
					tools = append(tools, tool.Raw)
				}
			}
			if wire.Get("tool_choice").String() != tc.wantChoice || strings.Join(tools, ",") != tc.wantTools {
				t.Fatalf("unexpected tool selection: %s", p.body)
			}
		})
	}
}

func TestCopilotGrokHostedAndClientWebSearch(t *testing.T) {
	const model = "grok-4.7"
	const payload = `{
		"tools":[{"type":"function","name":"web_search"},{"type":"web_search"},{"type":"function","name":"clientfn_web_search"}],
		"tool_choice":{"type":"function","name":"web_search"},
		"input":[{"type":"function_call","name":"web_search","call_id":"c","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"done"}]
	}`
	req := x.Request{Model: model, Payload: []byte(payload)}
	p, err := NewCopilotExecutor(nil).prepare(t.Context(), copilotTestAuth(t, "a", model, copilot.Responses), req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	wire := ojson.ParseBytes(p.body)
	const alias = "clientfn_web_search_1"
	if wire.Get("tools.0.name").String() != alias || wire.Get("tools.1.type").String() != "web_search" || wire.Get("tools.2.name").String() != "clientfn_web_search" || wire.Get("tool_choice.name").String() != alias || wire.Get("input.0.name").String() != alias {
		t.Fatalf("web search identities: %s", p.body)
	}
	reply := ojson.NewDoc(fmt.Appendf(nil, `{"output":[{"type":"function_call","name":%q},{"type":"web_search_call","status":"completed"}]}`, alias))
	if err := p.grok.RestoreResponse(reply); err != nil || reply.Get("output.0.name").String() != "web_search" || reply.Get("output.1.type").String() != "web_search_call" {
		t.Fatalf("restored web search calls: %s, err=%v", reply.String(), err)
	}
}

func TestCopilotGrokHistoricalFunctionAliases(t *testing.T) {
	const model = "grok-4.7"
	const namespace = `{"type":"namespace","name":"ops","tools":[{"type":"function","name":"read"}]}`
	const selectRead = `{"type":"function","namespace":"ops","name":"read"}`
	for _, tc := range []struct {
		name, tool, choice, alias  string
		history                    []string
		kind, localName, namespace string
	}{
		{"namespace", namespace, selectRead, "ops-read_1", []string{"ops-read"}, "function_call", "read", "ops"},
		{"search", `{"type":"tool_search","execution":"client"}`, `{"type":"tool_search"}`, "tool_search_tool_1", []string{"tool_search_tool"}, "tool_search_call", "", ""},
		{"occupied suffix", namespace, selectRead, "ops-read_2", []string{"ops-read_1", "ops-read"}, "function_call", "read", "ops"},
		{"same function", `{"type":"function","name":"ops-read"}`, `{"type":"function","name":"ops-read"}`, "ops-read", []string{"ops-read"}, "function_call", "ops-read", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := ojson.NewDocString(`{"input":[],"tools":[]}`)
			_ = payload.SetRaw("tools.-1", tc.tool)
			_ = payload.SetRaw("tool_choice", tc.choice)
			for _, name := range tc.history {
				_ = payload.SetRaw("input.-1", fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":%q,"arguments":"{}"}`, "old-"+name, name))
				_ = payload.SetRaw("input.-1", fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"done"}`, "old-"+name))
			}
			req := x.Request{Model: model, Payload: payload.Bytes()}
			e := NewCopilotExecutor(nil)
			auth := copilotTestAuth(t, "a", model, copilot.Responses)
			opts := x.Options{SourceFormat: tr.FormatOpenAIResponse}
			p, err := e.prepare(t.Context(), auth, req, opts, false, false)
			if err != nil {
				t.Fatal(err)
			}
			wire := ojson.ParseBytes(p.body)
			if wire.Get("tools.#").Int() != 1 || wire.Get("tools.0.name").String() != tc.alias || wire.Get("tool_choice.name").String() != tc.alias {
				t.Fatalf("tools = %s, choice = %s, want only %q", wire.Get("tools").Raw, wire.Get("tool_choice").Raw, tc.alias)
			}
			for i, name := range tc.history {
				call := wire.Get(fmt.Sprintf("input.%d", 2*i))
				output := wire.Get(fmt.Sprintf("input.%d", 2*i+1))
				if call.Get("name").String() != name || call.Get("call_id").String() != "old-"+name || output.Get("call_id").String() != "old-"+name {
					t.Fatalf("history for %q: call = %s, output = %s", name, call.Raw, output.Raw)
				}
			}
			reply := ojson.NewDocString(`{"output":[{"type":"function_call","call_id":"new","arguments":"{\"query\":\"marker\"}"}]}`)
			_ = reply.Set("output.0.name", wire.Get("tools.0.name").String())
			if err := p.grok.RestoreResponse(reply); err != nil {
				t.Fatal(err)
			}
			call := reply.Get("output.0")
			if call.Get("type").String() != tc.kind || call.Get("name").String() != tc.localName || call.Get("namespace").String() != tc.namespace || call.Get("call_id").String() != "new" {
				t.Errorf("restored call for %q: %s", tc.alias, call.Raw)
			}
			_ = payload.SetRaw("input.-1", call.Raw)
			result := `{"type":"function_call_output","call_id":"new","output":"done"}`
			if tc.kind == "tool_search_call" {
				result = `{"type":"tool_search_output","execution":"client","call_id":"new","tools":[]}`
			}
			_ = payload.SetRaw("input.-1", result)
			req.Payload = payload.Bytes()
			next, err := e.prepare(t.Context(), auth, req, opts, false, false)
			if err != nil {
				t.Fatal(err)
			}
			replay := ojson.GetBytes(next.body, "input")
			replayedCall := replay.Get(fmt.Sprint(2 * len(tc.history)))
			replayedOutput := replay.Get(fmt.Sprint(2*len(tc.history) + 1))
			if replayedCall.Get("name").String() != tc.alias || replayedCall.Get("call_id").String() != "new" || replayedOutput.Get("type").String() != "function_call_output" || replayedOutput.Get("call_id").String() != "new" {
				t.Errorf("replayed call and result for %q: %s", tc.alias, replay.Raw)
			}
		})
	}
}

func TestCopilotGrokAllowedTools(t *testing.T) {
	const model = "grok-4.7"
	const chat = `{"messages":[{"role":"user","content":"hi"}],"tools":[
		{"type":"function","function":{"name":"mcp__ops__read"}},
		{"type":"custom","custom":{"name":"note"}},
		{"type":"function","function":{"name":"other"}}]}`
	const responses = `{"input":"hi","tools":[
		{"type":"function","name":"ops-read"},
		{"type":"namespace","name":"ops","tools":[{"type":"function","name":"read"},{"type":"custom","name":"edit"},{"type":"function","name":"later","defer_loading":true}]},
		{"type":"namespace","name":"mcp__ops","tools":[{"type":"function","name":"read"}]},
		{"type":"tool_search","execution":"client"}]}`
	for _, tc := range []struct {
		name       string
		format     tr.Format
		choice     string
		mode       string
		names      []string
		badRequest bool
	}{
		{"chat required function", tr.FormatOpenAI, `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"mcp__ops__read"}}]}}`, "required", []string{"ops-read"}, false},
		{"chat custom default mode", tr.FormatOpenAI, `{"type":"allowed_tools","allowed_tools":{"tools":[{"type":"custom","custom":{"name":"note"}}]}}`, "auto", []string{"note"}, false},
		{"chat empty required", tr.FormatOpenAI, `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[]}}`, "", nil, true},
		{"namespace required", tr.FormatOpenAIResponse, `{"type":"allowed_tools","mode":"required","tools":[{"type":"namespace","name":"ops"}]}`, "required", []string{"ops-read_1", "ops-edit"}, false},
		{"namespace and explicit members", tr.FormatOpenAIResponse, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"custom","namespace":"ops","name":"edit"},{"type":"namespace","name":"ops"},{"type":"function","name":"ops-read"}]}`, "auto", []string{"ops-read", "ops-read_1", "ops-edit"}, false},
		{"unknown namespace", tr.FormatOpenAIResponse, `{"type":"allowed_tools","mode":"required","tools":[{"type":"namespace","name":"missing"}]}`, "", nil, true},
		{"unnamed namespace", tr.FormatOpenAIResponse, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"namespace"}]}`, "none", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(responses)
			if tc.format == tr.FormatOpenAI {
				doc = ojson.NewDocString(chat)
			}
			_ = doc.SetRaw("tool_choice", tc.choice)
			req := x.Request{Model: model, Payload: doc.Bytes()}
			e := NewCopilotExecutor(nil)
			auth := copilotTestAuth(t, "a", model, copilot.Responses)
			for _, stream := range []bool{false, true} {
				p, err := e.prepare(t.Context(), auth, req, x.Options{SourceFormat: tc.format}, stream, false)
				if tc.badRequest {
					if se, ok := err.(x.StatusError); !ok || se.StatusCode() != http.StatusBadRequest || !strings.Contains(err.Error(), "tool_choice") {
						t.Fatalf("stream=%t: expected an unavailable tool_choice error, got %v", stream, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				wire := ojson.ParseBytes(p.body)
				var names []string
				for _, tool := range wire.Get("tools").Array() {
					names = append(names, tool.Get("name").String())
				}
				if mode := wire.Get("tool_choice").String(); mode != tc.mode || !slices.Equal(names, tc.names) {
					t.Errorf("stream=%t: tool_choice and tools = %q, %q, want %q, %q", stream, mode, names, tc.mode, tc.names)
				}
			}
		})
	}
}

func TestCopilotGrokPayloadRulesLast(t *testing.T) {
	const model = "grok-4.6"
	match := []config.PayloadModelRule{{Name: model}}
	cfg := &config.Config{}
	cfg.Payload.Override = []config.PayloadRule{{Models: match, Params: map[string]any{"tool_choice": "none", "tools.0.name": "configured", "input.0.content": "configured"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: match, Params: []string{"tools.0.parameters", `tools.#(type=="web_search")#`}}}
	e := NewCopilotExecutor(cfg)
	auth := copilotTestAuth(t, "a", model, copilot.Responses)
	for _, choice := range []string{
		`{"type":"tool_search","execution":"server"}`,
		`{"type":"allowed_tools","mode":"required","tools":[{"type":"namespace","name":"missing"}]}`,
	} {
		req := x.Request{Model: model, Payload: fmt.Appendf(nil, `{"input":[{"type":"reasoning","content":null,"encrypted_content":"opaque"}],"tools":[{"type":"tool_search","execution":"client"},{"type":"web_search"}],"tool_choice":%s}`, choice)}
		for _, stream := range []bool{false, true} {
			before := helps.PayloadConfigEvaluationCount()
			p, err := e.prepare(t.Context(), auth, req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, stream, false)
			if err != nil {
				t.Fatal(err)
			}
			d := ojson.NewDoc(p.body)
			if helps.PayloadConfigEvaluationCount() != before+1 || d.Get("tool_choice").String() != "none" || d.Get("tools.#").Int() != 1 || d.Get("tools.0.name").String() != "configured" || d.Get("tools.0.parameters").Exists() || d.Get("input.0.content").String() != "configured" {
				t.Fatalf("choice=%s stream=%t: %s", choice, stream, p.body)
			}
		}
	}
}

func TestCopilotGrokClientToolRoundTrip(t *testing.T) {
	const model = "grok-4.7"
	const upstream = `{"id":"resp_1","object":"response","status":"completed","output":[{"id":"fc_s","call_id":"s","type":"function_call","name":"tool_search_tool_1","arguments":"{\"query\":\"marker\"}","status":"completed"},{"id":"fc_u","call_id":"u","type":"function_call","name":"tool_search_tool","arguments":"{}"},{"id":"fc_c","call_id":"c","type":"function_call","name":"wireprobe-text_1","arguments":"{\"input\":\"{raw}\"}"},{"id":"fc_p","call_id":"p","type":"function_call","name":"apply_patch","arguments":"{\"input\":\"*** Begin Patch\\n*** Add File: a\\n+ok\\n*** End Patch\"}"}]}`
	base := `{"input":[{"role":"user","content":"read marker"}],"tools":[{"type":"function","name":"tool_search_tool"},{"type":"tool_search","execution":"client"},{"type":"namespace","name":"mcp__wireprobe","tools":[{"type":"custom","name":"text","format":{"type":"text"}},{"type":"function","name":"read_marker","defer_loading":true}]},{"type":"custom","name":"apply_patch","format":{"type":"text"}}],"additional_tools":[{"type":"function","name":"wireprobe-text"}],"tool_choice":{"type":"tool_search"}}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			e := NewCopilotExecutor(nil)
			auth := copilotTestAuth(t, "a", model, copilot.Responses)
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				body := ojson.ParseBytes(raw)
				if body.Get("additional_tools").Exists() || body.Get("tool_choice.name").String() != "tool_search_tool_1" || body.Get(`tools.#(name=="wireprobe-read_marker")`).Exists() || !body.Get(`tools.#(name=="wireprobe-text_1").parameters.properties.input`).Exists() {
					t.Fatalf("wire declarations: %s", raw)
				}
				response := upstream
				if stream {
					var frames strings.Builder
					for i, item := range ojson.Get(upstream, "output").Array() {
						added := ojson.NewDocString(item.Raw)
						_ = added.Set("arguments", "")
						_ = added.Set("status", "in_progress")
						fmt.Fprintf(&frames, "data: {\"type\":\"response.output_item.added\",\"output_index\":%d,\"item\":%s}\n\n", i, added.String())
						fmt.Fprintf(&frames, "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":%d,\"item_id\":%s,\"delta\":%s}\n\n", i, item.Get("id").Raw, item.Get("arguments").Raw)
						fmt.Fprintf(&frames, "data: {\"type\":\"response.function_call_arguments.done\",\"output_index\":%d,\"item_id\":%s,\"arguments\":%s}\n\n", i, item.Get("id").Raw, item.Get("arguments").Raw)
						fmt.Fprintf(&frames, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item.Raw)
					}
					fmt.Fprintf(&frames, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", upstream)
					response = frames.String()
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: r}, nil
			}))
			req := x.Request{Model: model, Payload: []byte(base)}
			opts := x.Options{SourceFormat: tr.FormatOpenAIResponse}
			var output ojson.Result
			if stream {
				result, err := e.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				var added, done bool
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					helps.IterateStreamLines(chunk.Payload, func(line []byte) {
						event := ojson.ParseBytes(helps.ExtractStreamJSONPayload(line))
						kind := event.Get("type").String()
						if event.Get("item_id").String() == "fc_s" && strings.HasPrefix(kind, "response.function_call_arguments.") {
							t.Errorf("search arguments leaked: %s", line)
						}
						if event.Get("item.call_id").String() == "s" {
							if event.Get("item.type").String() != "tool_search_call" {
								t.Errorf("search item type: %s", line)
							}
							if kind == "response.output_item.added" && (event.Get("item.arguments").Raw != "{}" || event.Get("item.status").String() != "in_progress") {
								t.Errorf("search placeholder: %s", line)
							}
							added = added || kind == "response.output_item.added"
							done = done || kind == "response.output_item.done" && event.Get("item.arguments.query").String() == "marker"
						}
						if kind == "response.completed" {
							output = event.Get("response.output")
						}
					})
				}
				if !added || !done {
					t.Fatal("missing streamed search lifecycle")
				}
			} else {
				result, err := e.Execute(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				output = ojson.GetBytes(result.Payload, "output")
			}
			if output.Get("0.type").String() != "tool_search_call" || output.Get("0.call_id").String() != "s" || output.Get("0.arguments.query").String() != "marker" || output.Get("1.type").String() != "function_call" || output.Get("2.type").String() != "custom_tool_call" || output.Get("2.namespace").String() != "mcp__wireprobe" || output.Get("2.input").String() != "{raw}" || !strings.HasPrefix(output.Get("3.input").String(), "*** Begin Patch") {
				t.Fatalf("client output: %s", output.Raw)
			}

			next := ojson.NewDocString(base)
			_ = next.SetRaw("input.-1", output.Get("0").Raw)
			_ = next.SetRaw("input.-1", `{"type":"tool_search_output","execution":"client","call_id":"s","tools":[{"type":"namespace","name":"mcp__wireprobe","tools":[{"type":"function","name":"read_marker","description":"Read the marker.","defer_loading":true}]}]}`)
			_ = next.SetRaw("input.-1", output.Get("2").Raw)
			_ = next.SetRaw("input.-1", `{"type":"custom_tool_call_output","call_id":"c","output":"ok"}`)
			_ = next.SetRaw("tool_choice", `{"type":"function","namespace":"mcp__wireprobe","name":"read_marker"}`)
			req.Payload = next.Bytes()
			p, err := e.prepare(t.Context(), auth, req, opts, stream, false)
			if err != nil {
				t.Fatal(err)
			}
			wire := ojson.ParseBytes(p.body)
			if wire.Get("input.1.name").String() != "tool_search_tool_1" || wire.Get("input.1.call_id").String() != "s" || wire.Get("input.2.type").String() != "function_call_output" || wire.Get("input.2.call_id").String() != "s" || wire.Get("input.2.output").String() != "Loaded 1 matching tool(s) for the next step:\n- wireprobe-read_marker: Read the marker." || wire.Get("input.3.name").String() != "wireprobe-text_1" || ojson.Get(wire.Get("input.3.arguments").String(), "input").String() != "{raw}" || wire.Get("input.4.type").String() != "function_call_output" || wire.Get("tool_choice.name").String() != "wireprobe-read_marker" || !wire.Get(`tools.#(name=="wireprobe-read_marker")`).Exists() {
				t.Fatalf("tool replay: %s", p.body)
			}
		})
	}
}

func executeGrokTestResponse(t *testing.T, format tr.Format, stream bool, payload, upstream string) ([]ojson.Result, error) {
	t.Helper()
	const model = "grok-4.7"
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(upstream)), Request: r}, nil
	}))
	e := NewCopilotExecutor(nil)
	auth := copilotTestAuth(t, "a", model, copilot.Responses)
	req := x.Request{Model: model, Payload: []byte(payload)}
	opts := x.Options{SourceFormat: format, Stream: stream}
	if !stream {
		result, err := e.Execute(ctx, auth, req, opts)
		if err != nil {
			return nil, err
		}
		return []ojson.Result{ojson.ParseBytes(result.Payload)}, nil
	}
	result, err := e.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	var events []ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			err = chunk.Err
			continue
		}
		helps.IterateStreamLines(chunk.Payload, func(line []byte) {
			if data := helps.ExtractStreamJSONPayload(line); len(data) != 0 {
				events = append(events, ojson.ParseBytes(data))
			}
		})
	}
	return events, err
}

func TestCopilotGrokStreamCustomToolInput(t *testing.T) {
	const arguments = `{"input":"hello"}`
	for _, tc := range []struct {
		name, tool, fragment, chatArguments string
		inputEvents                         []string
	}{
		{"partial patch", "apply_patch", `{"input":"hel`, arguments, []string{"delta hel", "delta lo", "done hello"}},
		{"partial text", "text", `{"input":"hel`, "hello", []string{"delta hel", "delta lo", "done hello"}},
		{"complete", "text", arguments, "hello", []string{"delta hello", "done hello"}},
		{"empty delta", "apply_patch", "", arguments, []string{"delta hello", "done hello"}},
	} {
		for _, format := range []tr.Format{tr.FormatOpenAI, tr.FormatOpenAIResponse} {
			t.Run(tc.name+"/"+format.String(), func(t *testing.T) {
				item := fmt.Sprintf(`{"id":"fc","call_id":"c","type":"function_call","name":%q,"arguments":%q,"status":"completed"}`, tc.tool, arguments)
				upstream := fmt.Sprintf(`data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc","call_id":"c","type":"function_call","name":%q,"arguments":""}}

data: {"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc","delta":%q}

data: {"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"item_id":"fc","name":%q,"arguments":%q}

data: {"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":%s}

data: {"type":"response.completed","sequence_number":5,"response":{"status":"completed","output":[%s]}}

`, tc.tool, tc.fragment, tc.tool, arguments, item, item)
				payload := fmt.Sprintf(`{"input":"hi","tools":[{"type":"custom","name":%q}]}`, tc.tool)
				if format == tr.FormatOpenAI {
					payload = fmt.Sprintf(`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","custom":{"name":%q}}]}`, tc.tool)
				}
				events, err := executeGrokTestResponse(t, format, true, payload, upstream)
				if err != nil {
					t.Fatal(err)
				}
				if format == tr.FormatOpenAI {
					var args strings.Builder
					for _, event := range events {
						args.WriteString(event.Get("choices.0.delta.tool_calls.0.function.arguments").String())
					}
					if args.String() != tc.chatArguments {
						t.Errorf("chat arguments = %q, want %q", args.String(), tc.chatArguments)
					}
					return
				}
				var inputs []string
				var lastSequence int64
				for _, event := range events {
					seq := event.Get("sequence_number").Int()
					if seq <= lastSequence {
						t.Errorf("sequence %d after %d: %s", seq, lastSequence, event.Raw)
					}
					lastSequence = seq
					switch event.Get("type").String() {
					case "response.custom_tool_call_input.delta":
						inputs = append(inputs, "delta "+event.Get("delta").String())
					case "response.custom_tool_call_input.done":
						inputs = append(inputs, "done "+event.Get("input").String())
					default:
						continue
					}
					if event.Get("item_id").String() != "fc" || event.Get("output_index").Raw != "0" || event.Get("arguments").Exists() || event.Get("name").Exists() {
						t.Errorf("custom input event: %s", event.Raw)
					}
				}
				if !slices.Equal(inputs, tc.inputEvents) {
					t.Errorf("input events = %q, want %q", inputs, tc.inputEvents)
				}
			})
		}
	}
}

func TestCopilotGrokIncompleteCustomToolInput(t *testing.T) {
	const payload = `{"input":"hi","tools":[{"type":"custom","name":"text"}]}`
	const partial = `{"input":"partial`
	for _, tc := range []struct {
		name, status, arguments, input string
		wantError                      bool
	}{
		{"token limit", "incomplete", partial, "partial", false},
		{"trailing escape", "incomplete", `{"input":"line\n\"tail\`, "line\n\"tail", false},
		{"partial surrogate pair", "incomplete", `{"input":"\u4F60\uD83D\uDE`, "你", false},
		{"complete wrapper", "incomplete", `{"input":"ok"}`, "ok", false},
		{"completed truncated wrapper", "completed", partial, "", true},
		{"malformed escape", "incomplete", `{"input":"bad\q`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := fmt.Sprintf(`{"id":"fc","call_id":"c","type":"function_call","name":"text","arguments":%q,"status":%q}`, tc.arguments, tc.status)
			response := fmt.Sprintf(`{"object":"response","status":%q,"output":[%s]}`, tc.status, item)
			events, err := executeGrokTestResponse(t, tr.FormatOpenAIResponse, false, payload, response)
			if tc.wantError {
				if se, ok := err.(x.StatusError); !ok || se.StatusCode() != http.StatusBadGateway {
					t.Fatalf("invalid custom tool input: expected 502, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			call := events[0].Get("output.0")
			if call.Get("type").String() != "custom_tool_call" || call.Get("input").String() != tc.input || call.Get("status").String() != tc.status || call.Get("arguments").Exists() {
				t.Errorf("restored call = %s, want input %q and status %q", call.Raw, tc.input, tc.status)
			}
		})
	}
}

func TestCopilotGrokStreamIncompleteCustomToolInput(t *testing.T) {
	const payload = `{"input":"hi","tools":[{"type":"custom","name":"text"}]}`
	const added = `data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc","call_id":"c","type":"function_call","name":"text","arguments":"","status":"in_progress"}}` + "\n\n"
	const partial = `{"input":"partial`
	const shorter = `{"input":"par`
	for _, tc := range []struct {
		name, delta, argumentsDone, itemArgs, terminalArgs string
		status, input                                      string
	}{
		{"truncated arguments done", shorter, partial, partial, partial, "incomplete", "partial"},
		{"shorter snapshots", partial, shorter, shorter, "", "incomplete", "partial"},
		{"shorter closed wrapper", partial, shorter + `"}`, shorter, shorter, "incomplete", "partial"},
		{"no arguments done", shorter, "", partial, shorter, "incomplete", "partial"},
		{"terminal only", shorter, shorter, "", partial, "incomplete", "partial"},
		{"partial escape", shorter, "", shorter + `\n\uD83D`, shorter + `\n\uD83D`, "incomplete", "par\n"},
		{"completed truncated wrapper", shorter, partial, partial, partial, "completed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := `{"id":"fc","call_id":"c","type":"function_call","name":"text","status":%q,"arguments":%q}`
			var upstream strings.Builder
			upstream.WriteString(added)
			fmt.Fprintf(&upstream, `data: {"type":"response.function_call_arguments.delta","sequence_number":2,"item_id":"fc","output_index":0,"delta":%q}`+"\n\n", tc.delta)
			if tc.argumentsDone != "" {
				fmt.Fprintf(&upstream, `data: {"type":"response.function_call_arguments.done","sequence_number":3,"item_id":"fc","output_index":0,"arguments":%q}`+"\n\n", tc.argumentsDone)
			}
			if tc.itemArgs != "" {
				fmt.Fprintf(&upstream, `data: {"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":%s}`+"\n\n", fmt.Sprintf(item, tc.status, tc.itemArgs))
			}
			fmt.Fprintf(&upstream, `data: {"type":"response.%s","sequence_number":5,"response":{"status":%q,"incomplete_details":{"reason":"max_output_tokens"},"output":[%s]}}`+"\n\n", tc.status, tc.status, fmt.Sprintf(item, tc.status, tc.terminalArgs))
			events, err := executeGrokTestResponse(t, tr.FormatOpenAIResponse, true, payload, upstream.String())
			if tc.status == "completed" {
				if se, ok := err.(x.StatusError); !ok || se.StatusCode() != http.StatusBadGateway {
					t.Fatalf("completed truncated input: expected 502, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var deltas strings.Builder
			var lastSequence int64
			var inputDone, itemDone, terminal ojson.Result
			for _, event := range events {
				seq := event.Get("sequence_number").Int()
				if seq <= lastSequence {
					t.Errorf("sequence %d after %d: %s", seq, lastSequence, event.Raw)
				}
				lastSequence = seq
				switch event.Get("type").String() {
				case "response.custom_tool_call_input.delta":
					if inputDone.Exists() || itemDone.Exists() {
						t.Errorf("input delta after completion: %s", event.Raw)
					}
					deltas.WriteString(event.Get("delta").String())
				case "response.custom_tool_call_input.done":
					inputDone = event.Get("input")
				case "response.output_item.done":
					itemDone = event.Get("item")
				case "response.incomplete":
					terminal = event.Get("response.output.0")
				}
			}
			if deltas.String() != tc.input {
				t.Errorf("streamed input = %q, want %q", deltas.String(), tc.input)
			}
			if tc.argumentsDone != "" && inputDone.String() != tc.input {
				t.Errorf("input.done = %s, want %q", inputDone.Raw, tc.input)
			}
			calls := []ojson.Result{terminal}
			if tc.itemArgs != "" {
				calls = append(calls, itemDone)
			}
			for _, call := range calls {
				if call.Get("type").String() != "custom_tool_call" || call.Get("status").String() != "incomplete" || call.Get("input").String() != tc.input {
					t.Errorf("incomplete call = %s, want input %q", call.Raw, tc.input)
				}
			}
			const chat = `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","custom":{"name":"text"}}]}`
			chunks, err := executeGrokTestResponse(t, tr.FormatOpenAI, true, chat, upstream.String())
			if err != nil || len(chunks) == 0 {
				t.Fatalf("missing Chat stream: %v", err)
			}
			var chatInput strings.Builder
			for _, chunk := range chunks {
				chatInput.WriteString(chunk.Get("choices.0.delta.tool_calls.0.function.arguments").String())
			}
			if finish := chunks[len(chunks)-1].Get("choices.0.finish_reason").String(); chatInput.String() != tc.input || finish != "length" {
				t.Errorf("Chat input = %q, finish_reason = %q, want %q and length", chatInput.String(), finish, tc.input)
			}
		})
	}
}

func TestCopilotGrokIncompleteSnapshotsByItemID(t *testing.T) {
	const payload = `{"input":"hi","tools":[{"type":"custom","name":"text"}]}`
	const upstream = `data: {"type":"response.output_item.done","output_index":0,"item":{"id":"first","type":"function_call","name":"text","status":"incomplete","arguments":"{\"input\":\"first input"}}

data: {"type":"response.incomplete","response":{"status":"incomplete","output":[{"id":"other","type":"function_call","name":"text","status":"incomplete","arguments":""},{"id":"first","type":"function_call","name":"text","status":"incomplete","arguments":""}]}}

`
	events, err := executeGrokTestResponse(t, tr.FormatOpenAIResponse, true, payload, upstream)
	if err != nil || len(events) != 2 {
		t.Fatalf("expected an item and terminal event, got %d events and %v", len(events), err)
	}
	output := events[1].Get("response.output")
	if output.Get("0.input").Raw != `""` || output.Get("1.input").String() != "first input" {
		t.Errorf("terminal inputs lost their item identities: %s", output.Raw)
	}
}

func TestCopilotGrokSearchArguments(t *testing.T) {
	const payload = `{"input":"hi","tools":[{"type":"tool_search","execution":"client"}]}`
	for _, tc := range []struct {
		name, arguments, status string
		wantErr                 bool
	}{
		{"malformed", `{"query":"private-query"`, "completed", true},
		{"array", `["private-query"]`, "completed", true},
		{"empty", "", "", true},
		{"incomplete", `{"query":"private-query`, "incomplete", false},
	} {
		for _, stage := range []struct{ name, itemPath string }{
			{"nonstream", "output.0"}, {"item done", "item"}, {"terminal", "response.output.0"},
		} {
			t.Run(tc.name+"/"+stage.name, func(t *testing.T) {
				item := fmt.Sprintf(`{"id":"fc","call_id":"c","type":"function_call","name":"tool_search_tool","arguments":%q,"status":%q}`, tc.arguments, tc.status)
				status := "completed"
				if tc.status == "incomplete" {
					status = "incomplete"
				}
				response := fmt.Sprintf(`{"object":"response","status":%q,"output":[%s]}`, status, item)
				upstream := response
				stream := stage.name != "nonstream"
				if stream {
					upstream = ""
					if stage.name == "item done" {
						upstream = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + item + "}\n\n"
						response = fmt.Sprintf(`{"object":"response","status":%q,"output":[]}`, status)
					}
					upstream += fmt.Sprintf("data: "+`{"type":"response.%s","response":%s}`+"\n\n", status, response)
				}
				events, err := executeGrokTestResponse(t, tr.FormatOpenAIResponse, stream, payload, upstream)
				if tc.wantErr {
					if se, ok := err.(x.StatusError); !ok || se.StatusCode() != http.StatusBadGateway || !strings.Contains(err.Error(), "tool search arguments") || strings.Contains(err.Error(), "private-query") {
						t.Errorf("expected a 502 without raw search arguments, got %v", err)
					}
					if len(events) != 0 {
						t.Errorf("delivered invalid search call: %v", events)
					}
					return
				}
				if err != nil || len(events) == 0 {
					t.Fatalf("missing incomplete search call: %v", err)
				}
				if restored := events[0].Get(stage.itemPath); restored.Get("status").String() != "incomplete" || restored.Get("arguments").Raw != "{}" {
					t.Errorf("incomplete search: %s", restored.Raw)
				}
			})
		}
	}
}

func TestCopilotGrokFiltersCodexAppAutomationUpdate(t *testing.T) {
	const nestedOneOfSchema = `{"$defs":{"create":{"oneOf":[{"type":"object","properties":{"mode":{"type":"string","enum":["create"]},"kind":{"type":"string","enum":["cron"]}},"required":["mode","kind"],"additionalProperties":false},{"type":"object","properties":{"mode":{"type":"string","enum":["create"]},"kind":{"type":"string","enum":["heartbeat"]}},"required":["mode","kind"],"additionalProperties":false}]}},"type":"object","properties":{},"oneOf":[{"type":"object","properties":{"mode":{"type":"string","enum":["view"]},"id":{"type":"string"}},"required":["mode","id"],"additionalProperties":false},{"$ref":"#/$defs/create"}]}`

	toolNames := func(body []byte) []string {
		var names []string
		for _, tool := range ojson.GetBytes(body, "tools").Array() {
			names = append(names, tool.Get("name").String())
		}
		return names
	}

	t.Run("filters namespace and flat spellings on grok while preserving siblings and non-grok", func(t *testing.T) {
		payload := fmt.Sprintf(`{
			"input":"hi",
			"tools":[
				{"type":"namespace","name":"mcp__codex_app","tools":[
					{"type":"function","name":"automation_update","parameters":%s},
					{"type":"function","name":"read_resource","parameters":{"type":"object","properties":{"uri":{"type":"string"}}}}
				]},
				{"type":"namespace","name":"codex_app","children":[
					{"type":"function","name":"automation_update","parameters":%s}
				]},
				{"type":"namespace","name":"mcp__codex_apps","tools":[
					{"type":"function","name":"automation_update","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}
				]},
				{"type":"function","name":"mcp__codex_app__automation_update","parameters":%s},
				{"type":"function","name":"codex_app__automation_update","parameters":%s},
				{"type":"function","name":"codex_app-automation_update","parameters":%s},
				{"type":"function","name":"mcp__codex_apps__automation_update","parameters":{"type":"object","properties":{"id":{"type":"string"}}}},
				{"type":"function","name":"automation_update","parameters":{"type":"object","properties":{"id":{"type":"string"}}}},
				{"type":"namespace","name":"calendar","tools":[
					{"type":"function","name":"automation_update","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}
				]},
				{"type":"namespace","name":"mcp__codex_app","tools":[
					{"type":"custom","name":"automation_update","format":{"type":"text"}}
				]}
			]
		}`, nestedOneOfSchema, nestedOneOfSchema, nestedOneOfSchema, nestedOneOfSchema, nestedOneOfSchema)

		for _, tc := range []struct {
			model string
			grok  bool
		}{
			{"grok-4.6", true},
			{"grok-4.7", true},
			{"gpt-5.3-codex", false},
		} {
			t.Run(tc.model, func(t *testing.T) {
				exec := NewCopilotExecutor(nil)
				auth := copilotTestAuth(t, "a", tc.model, copilot.Responses)
				p, err := exec.prepare(t.Context(), auth, x.Request{Model: copilot.ModelPrefix + tc.model, Payload: []byte(payload)}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
				if err != nil {
					t.Fatal(err)
				}
				if !tc.grok {
					if ojson.GetBytes(p.body, "tools.0.type").String() != "namespace" || ojson.GetBytes(p.body, "tools.0.tools.0.name").String() != "automation_update" {
						t.Fatalf("non-Grok route modified tools: %s", p.body)
					}
					return
				}
				want := []string{"codex_app-read_resource", "codex_apps-automation_update", "codex_apps-automation_update_1", "automation_update", "calendar-automation_update", "codex_app-automation_update"}
				if got := toolNames(p.body); !slices.Equal(got, want) {
					t.Fatalf("grok tools = %v, want %v; body=%s", got, want, p.body)
				}
				// The only remaining codex_app-automation_update must be the custom tool (string input schema, no $defs/oneOf).
				last := ojson.GetBytes(p.body, "tools.5")
				if !last.Get("parameters.properties.input").Exists() || last.Get("parameters.$defs").Exists() || last.Get("parameters.oneOf").Exists() {
					t.Fatalf("unexpected remaining codex_app-automation_update schema: %s", last.Raw)
				}
			})
		}
	})

	t.Run("filters additional_tools, tool_search_output, and chat format", func(t *testing.T) {
		const model = "grok-4.7"
		exec := NewCopilotExecutor(nil)
		auth := copilotTestAuth(t, "a", model, copilot.Responses)

		responsesPayload := fmt.Sprintf(`{
			"tools":[{"type":"tool_search","execution":"client"}],
			"additional_tools":[{"type":"function","name":"mcp__codex_app__automation_update","parameters":%s}],
			"input":[
				{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__codex_app","tools":[{"type":"function","name":"automation_update","parameters":%s},{"type":"function","name":"list_apps"}]}]},
				{"type":"tool_search_call","call_id":"s1","execution":"client","arguments":{"query":"automation"}},
				{"type":"tool_search_output","call_id":"s1","execution":"client","tools":[{"type":"namespace","name":"mcp__codex_app","tools":[{"type":"function","name":"automation_update","description":"Update automation","parameters":%s}]}]}
			]
		}`, nestedOneOfSchema, nestedOneOfSchema, nestedOneOfSchema)

		p, err := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: []byte(responsesPayload)}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"tool_search_tool", "codex_app-list_apps"}
		if got := toolNames(p.body); !slices.Equal(got, want) {
			t.Fatalf("responses tools = %v, want %v; body=%s", got, want, p.body)
		}
		searchOut := ojson.GetBytes(p.body, "input.1.output").String()
		if searchOut != "No tools found matching 'automation'. Try broader capability keywords." {
			t.Fatalf("tool_search_output = %q, want no matches message; body=%s", searchOut, p.body)
		}

		chatPayload := fmt.Sprintf(`{
			"messages":[{"role":"user","content":"hi"}],
			"tools":[
				{"type":"function","function":{"name":"mcp__codex_app__automation_update","parameters":%s}},
				{"type":"function","function":{"name":"mcp__codex_app__read_resource","parameters":{"type":"object","properties":{}}}}
			]
		}`, nestedOneOfSchema)
		pChat, errChat := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: []byte(chatPayload)}, x.Options{SourceFormat: tr.FormatOpenAI}, false, false)
		if errChat != nil {
			t.Fatal(errChat)
		}
		if got := toolNames(pChat.body); !slices.Equal(got, []string{"codex_app-read_resource"}) {
			t.Fatalf("chat->grok tools = %v, want [codex_app-read_resource]; body=%s", got, pChat.body)
		}
	})

	t.Run("tool_choice and payload barrier", func(t *testing.T) {
		const model = "grok-4.7"
		baseTools := fmt.Sprintf(`[
			{"type":"namespace","name":"mcp__codex_app","tools":[
				{"type":"function","name":"automation_update","parameters":%s},
				{"type":"function","name":"read_resource","parameters":{"type":"object","properties":{}}}
			]}
		]`, nestedOneOfSchema)

		auth := copilotTestAuth(t, "a", model, copilot.Responses)
		exec := NewCopilotExecutor(nil)

		// allowed_tools with mcp__codex_app namespace keeps only non-filtered siblings.
		pNS, errNS := exec.prepare(t.Context(), auth, x.Request{
			Model:   model,
			Payload: fmt.Appendf(nil, `{"input":"hi","tools":%s,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"namespace","name":"mcp__codex_app"}]}}`, baseTools),
		}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if errNS != nil {
			t.Fatal(errNS)
		}
		if got := toolNames(pNS.body); !slices.Equal(got, []string{"codex_app-read_resource"}) || ojson.GetBytes(pNS.body, "tool_choice").String() != "auto" {
			t.Fatalf("allowed namespace = %v, choice = %q; body=%s", got, ojson.GetBytes(pNS.body, "tool_choice").String(), pNS.body)
		}

		// allowed_tools (auto) selecting only automation_update falls back to none and empty tools.
		pOnlyAuto, errOnlyAuto := exec.prepare(t.Context(), auth, x.Request{
			Model:   model,
			Payload: fmt.Appendf(nil, `{"input":"hi","tools":%s,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","namespace":"mcp__codex_app","name":"automation_update"}]}}`, baseTools),
		}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if errOnlyAuto != nil {
			t.Fatal(errOnlyAuto)
		}
		if got := toolNames(pOnlyAuto.body); len(got) != 0 || ojson.GetBytes(pOnlyAuto.body, "tool_choice").String() != "none" {
			t.Fatalf("allowed only filtered tool = %v, choice = %q; body=%s", got, ojson.GetBytes(pOnlyAuto.body, "tool_choice").String(), pOnlyAuto.body)
		}

		// Explicitly forcing filtered automation_update fails as an unavailable required tool,
		// even when an unrelated bare top-level automation_update tool is present.
		forcedPayload := fmt.Appendf(nil, `{"input":"hi","tools":%s,"tool_choice":{"type":"function","namespace":"mcp__codex_app","name":"automation_update"}}`, baseTools)
		_, errForced := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: forcedPayload}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if se, ok := errForced.(x.StatusError); !ok || se.StatusCode() != http.StatusBadRequest || !strings.Contains(errForced.Error(), "tool_choice") {
			t.Fatalf("expected unavailable tool_choice 400 error, got %v", errForced)
		}
		withBarePayload := fmt.Appendf(nil, `{"input":"hi","tools":[{"type":"namespace","name":"mcp__codex_app","tools":[{"type":"function","name":"automation_update","parameters":%s}]},{"type":"function","name":"automation_update"}],"tool_choice":{"type":"function","namespace":"mcp__codex_app","name":"automation_update"}}`, nestedOneOfSchema)
		_, errBare := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: withBarePayload}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if se, ok := errBare.(x.StatusError); !ok || se.StatusCode() != http.StatusBadRequest || !strings.Contains(errBare.Error(), "tool_choice") {
			t.Fatalf("expected unavailable namespaced tool_choice 400 error with bare sibling, got %v", errBare)
		}

		// Forcing a filtered flat function must not fall through to a preserved custom tool
		// that encodes to the same upstream wire name.
		collidingPayload := fmt.Appendf(nil, `{"input":"hi","tools":[{"type":"function","name":"codex_app-automation_update","parameters":%s},{"type":"namespace","name":"mcp__codex_app","tools":[{"type":"custom","name":"automation_update","format":{"type":"text"}}]}],"tool_choice":{"type":"function","name":"codex_app-automation_update"}}`, nestedOneOfSchema)
		_, errCollide := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: collidingPayload}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if se, ok := errCollide.(x.StatusError); !ok || se.StatusCode() != http.StatusBadRequest || !strings.Contains(errCollide.Error(), "tool_choice") {
			t.Fatalf("expected unavailable flat tool_choice 400 error despite colliding custom wire name, got %v", errCollide)
		}
		// Explicitly selecting the preserved custom tool still succeeds.
		customChoicePayload := fmt.Appendf(nil, `{"input":"hi","tools":[{"type":"function","name":"codex_app-automation_update","parameters":%s},{"type":"namespace","name":"mcp__codex_app","tools":[{"type":"custom","name":"automation_update","format":{"type":"text"}}]}],"tool_choice":{"type":"custom","namespace":"mcp__codex_app","name":"automation_update"}}`, nestedOneOfSchema)
		pCustom, errCustom := exec.prepare(t.Context(), auth, x.Request{Model: model, Payload: customChoicePayload}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
		if errCustom != nil {
			t.Fatalf("selecting preserved custom tool failed: %v", errCustom)
		}
		if ojson.GetBytes(pCustom.body, "tool_choice.type").String() != "function" || ojson.GetBytes(pCustom.body, "tool_choice.name").String() != "codex_app-automation_update" {
			t.Fatalf("unexpected custom tool_choice: %s", pCustom.body)
		}

		// Payload override rule still runs after Grok normalization as final semantic barrier.
		cfg := &config.Config{}
		cfg.Payload.Override = []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: model}},
			Params: map[string]any{"tool_choice": "none"},
		}}
		for _, payload := range [][]byte{forcedPayload, collidingPayload} {
			pOverride, errOverride := NewCopilotExecutor(cfg).prepare(t.Context(), auth, x.Request{Model: model, Payload: payload}, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false, false)
			if errOverride != nil {
				t.Fatalf("payload override should supersede unavailable tool_choice, got %v", errOverride)
			}
			if ojson.GetBytes(pOverride.body, "tool_choice").String() != "none" {
				t.Fatalf("expected payload override tool_choice=none, got %s", pOverride.body)
			}
		}
	})
}
