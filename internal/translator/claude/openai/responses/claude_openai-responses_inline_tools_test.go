package responses

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func convertInlineTools(t *testing.T, ctx context.Context, model, body string) ojson.Result {
	t.Helper()
	out, errConvert := ConvertOpenAIResponsesRequestToClaudeWithCompatContext(ctx, model, []byte(body), false)
	if errConvert != nil {
		t.Fatalf("convert failed: %v", errConvert)
	}
	return util.ParseGJSONBytesNoCopy(out)
}

func TestResponsesInlineAdditionalToolsMinimalReproAndDefaultFallback(t *testing.T) {
	body := `{
		"model": "claude-opus-5-5",
		"stream": true,
		"tools": [{ "type": "function", "name": "lookup", "description": "Look up", "parameters": { "type": "object", "properties": {} } }],
		"input": [
			{ "role": "user", "content": [{ "type": "input_text", "text": "hi" }] },
			{ "type": "function_call", "call_id": "c1", "name": "lookup", "arguments": "{}" },
			{ "type": "function_call_output", "call_id": "c1", "output": "found" },
			{ "type": "additional_tools", "role": "developer", "tools": [{ "type": "function", "name": "discovered", "description": "New", "parameters": { "type": "object", "properties": {} }, "cache_control": { "type": "ephemeral" } }] }
		]
	}`

	// Default context keeps top-level fallback.
	fallback := convertInlineTools(t, context.Background(), "claude-opus-5-5", body)
	if got := fallback.Get("tools.#.name").Raw; got != `["lookup","discovered"]` {
		t.Fatalf("default fallback tools = %s, want [lookup,discovered]", got)
	}
	if strings.Contains(fallback.Get("messages").Raw, "tool_addition") {
		t.Fatalf("default fallback must not emit tool_addition: %s", fallback.Get("messages").Raw)
	}

	// Opt-in context emits in-place role=system tool_addition without mutating tools[].
	inline := convertInlineTools(t, WithInlineAdditionalTools(context.Background(), true), "claude-opus-5-5", body)
	if got := inline.Get("tools.#.name").Raw; got != `["lookup"]` {
		t.Fatalf("inline tools[] = %s, want [lookup]", got)
	}
	if got := inline.Get("messages.#.role").Raw; got != `["user","assistant","user","system"]` {
		t.Fatalf("messages roles = %s, want [user,assistant,user,system]", got)
	}
	block := inline.Get("messages.3.content.0")
	if block.Get("type").String() != "tool_addition" ||
		block.Get("tool.type").String() != "tool_definition" ||
		block.Get("tool.definition.name").String() != "discovered" ||
		block.Get("tool.definition.description").String() != "New" {
		t.Fatalf("unexpected tool_addition block: %s", block.Raw)
	}
	if block.Get("tool.definition.cache_control").Exists() {
		t.Fatalf("inline tool.definition must not carry cache_control: %s", block.Raw)
	}
	if problems := claudeMessageInvariantProblems(placementMessages(inline)); len(problems) > 0 {
		t.Fatalf("invariant problems: %v", problems)
	}
}

func TestResponsesInlineAdditionalToolsKeepPromptPrefixAcrossTurns(t *testing.T) {
	ctx := WithInlineAdditionalTools(context.Background(), true)
	turn1 := `{
		"model": "claude-opus-5-5",
		"tools": [{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"found"}
		]
	}`
	turn2 := `{
		"model": "claude-opus-5-5",
		"tools": [{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"found"},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","parameters":{"type":"object","properties":{}}}]}
		]
	}`
	turn3 := `{
		"model": "claude-opus-5-5",
		"tools": [{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"found"},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","parameters":{"type":"object","properties":{}}}]},
			{"type":"function_call","call_id":"c2","name":"discovered","arguments":"{}"},
			{"type":"function_call_output","call_id":"c2","output":"done"},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","parameters":{"type":"object","properties":{}}},{"type":"function","name":"second_tool","parameters":{"type":"object","properties":{}}}]}
		]
	}`

	r1 := convertInlineTools(t, ctx, "claude-opus-5-5", turn1)
	r2 := convertInlineTools(t, ctx, "claude-opus-5-5", turn2)
	r3 := convertInlineTools(t, ctx, "claude-opus-5-5", turn3)

	if r1.Get("tools").Raw != r2.Get("tools").Raw || r2.Get("tools").Raw != r3.Get("tools").Raw {
		t.Fatalf("tools[] changed across turns:\nt1=%s\nt2=%s\nt3=%s", r1.Get("tools").Raw, r2.Get("tools").Raw, r3.Get("tools").Raw)
	}
	m1 := r1.Get("messages").Array()
	m2 := r2.Get("messages").Array()
	m3 := r3.Get("messages").Array()
	for i := range m1 {
		if m1[i].Raw != m2[i].Raw {
			t.Fatalf("messages[%d] changed from turn1 to turn2:\nt1=%s\nt2=%s", i, m1[i].Raw, m2[i].Raw)
		}
	}
	for i := range m2 {
		if m2[i].Raw != m3[i].Raw {
			t.Fatalf("messages[%d] changed from turn2 to turn3:\nt2=%s\nt3=%s", i, m2[i].Raw, m3[i].Raw)
		}
	}
	// Duplicate "discovered" in turn 3 additional_tools must be deduplicated, leaving only second_tool.
	lastBlocks := m3[len(m3)-1].Get("content").Array()
	if len(lastBlocks) != 1 || lastBlocks[0].Get("tool.definition.name").String() != "second_tool" {
		t.Fatalf("turn 3 last system blocks = %s, want only [second_tool]", m3[len(m3)-1].Get("content").Raw)
	}
}

func TestResponsesInlineAdditionalToolsLeadingAndOrderingEdgeCases(t *testing.T) {
	ctx := WithInlineAdditionalTools(context.Background(), true)

	t.Run("leading additional_tools without role stays top-level and keeps following developer top-level", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"input": [
				{"type":"additional_tools","tools":[{"type":"function","name":"lead_tool","parameters":{"type":"object"}}]},
				{"type":"message","role":"developer","content":[{"type":"input_text","text":"base sys"}]},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["lead_tool"]` {
			t.Fatalf("leading additional_tools tools = %s, want [lead_tool]", got)
		}
		if got := root.Get("system.#.text").Raw; got != `["base sys"]` {
			t.Fatalf("leading developer text = %s, want [base sys]", got)
		}
		if got := root.Get("messages.#.role").Raw; got != `["user"]` {
			t.Fatalf("messages roles = %s, want [user]", got)
		}
	})

	t.Run("additional_tools between tool_call and tool_output waits for tool_result", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"function","name":"lookup","parameters":{"type":"object"}}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"run"}]},
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"mid_tool","parameters":{"type":"object"}}]},
				{"type":"function_call_output","call_id":"c1","output":"ok"}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("messages.#.role").Raw; got != `["user","assistant","user","system"]` {
			t.Fatalf("roles = %s, want [user,assistant,user,system]", got)
		}
		if got := root.Get("messages.3.content.0.tool.definition.name").String(); got != "mid_tool" {
			t.Fatalf("messages[3] tool_addition = %q, want mid_tool", got)
		}
		if problems := claudeMessageInvariantProblems(placementMessages(root)); len(problems) > 0 {
			t.Fatalf("invariant problems: %v", problems)
		}
	})

	t.Run("trailing additional_tools after assistant with no following user falls back to top-level", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"function","name":"lookup","parameters":{"type":"object"}}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"hi"}]},
				{"role":"assistant","content":[{"type":"output_text","text":"hello"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"dangling_tool","parameters":{"type":"object"}}]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["lookup","dangling_tool"]` {
			t.Fatalf("tools = %s, want [lookup,dangling_tool]", got)
		}
		if strings.Contains(root.Get("messages").Raw, "tool_addition") {
			t.Fatalf("dangling additional_tools must not emit unattached tool_addition: %s", root.Get("messages").Raw)
		}
	})

	t.Run("non-inlineable web_search stays top-level while function goes inline", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"function","name":"lookup","parameters":{"type":"object"}}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"hi"}]},
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"function","name":"discovered","parameters":{"type":"object"}},
					{"type":"web_search"}
				]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["lookup","web_search"]` {
			t.Fatalf("tools = %s, want [lookup,web_search]", got)
		}
		if got := root.Get("messages.1.content.#.tool.definition.name").Raw; got != `["discovered"]` {
			t.Fatalf("inline tools = %s, want [discovered]", got)
		}
	})

	t.Run("tool_choice and parallel_tool_calls work for inline-only tools", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"parallel_tool_calls": false,
			"tool_choice": {"type":"function","name":"discovered"},
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"hi"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","parameters":{"type":"object"}}]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if root.Get("tools").Exists() {
			t.Fatalf("expected no top-level tools[], got %s", root.Get("tools").Raw)
		}
		if root.Get("tool_choice.type").String() != "tool" ||
			root.Get("tool_choice.name").String() != "discovered" ||
			!root.Get("tool_choice.disable_parallel_tool_use").Bool() {
			t.Fatalf("unexpected tool_choice: %s", root.Get("tool_choice").Raw)
		}
	})

	t.Run("allowed_tools filters inline additional_tools", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"tool_choice": {"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"keep_me"}]},
			"tools": [{"type":"function","name":"lookup","parameters":{"type":"object"}}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"hi"}]},
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"function","name":"keep_me","parameters":{"type":"object"}},
					{"type":"function","name":"drop_me","parameters":{"type":"object"}}
				]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if root.Get("tools").Exists() {
			t.Fatalf("lookup should be filtered out of tools[], got %s", root.Get("tools").Raw)
		}
		if got := root.Get("messages.1.content.#.tool.definition.name").Raw; got != `["keep_me"]` {
			t.Fatalf("inline tools = %s, want [keep_me]", got)
		}
		if got := root.Get("tool_choice.type").String(); got != "any" {
			t.Fatalf("tool_choice.type = %q, want any", got)
		}
	})
}

func TestBuildClaudeToolNames_InlineAdditionalToolDoesNotRenameTopLevelTool(t *testing.T) {
	ctx := WithInlineAdditionalTools(context.Background(), true)
	turn1 := `{
		"model": "claude-opus-5-5",
		"tools": [{"type":"function","name":"ns.lookup","parameters":{"type":"object"}}],
		"input": [{"role":"user","content":[{"type":"input_text","text":"hi"}]}]
	}`
	turn2 := `{
		"model": "claude-opus-5-5",
		"tools": [{"type":"function","name":"ns.lookup","parameters":{"type":"object"}}],
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"ns/lookup","parameters":{"type":"object"}}]}
		]
	}`

	r1 := convertInlineTools(t, ctx, "claude-opus-5-5", turn1)
	r2 := convertInlineTools(t, ctx, "claude-opus-5-5", turn2)

	if r1.Get("tools").Raw != r2.Get("tools").Raw {
		t.Fatalf("adding colliding inline tool changed top-level tools[]:\nt1=%s\nt2=%s", r1.Get("tools").Raw, r2.Get("tools").Raw)
	}
	topName := r2.Get("tools.0.name").String()
	inlineName := r2.Get("messages.1.content.0.tool.definition.name").String()
	if topName != "ns_lookup" {
		t.Fatalf("top-level tool name = %q, want ns_lookup", topName)
	}
	if inlineName == topName || !strings.HasPrefix(inlineName, "ns_lookup_") {
		t.Fatalf("inline tool name = %q, want hashed ns_lookup_*", inlineName)
	}

	// Response translation must restore the exact original inline tool name.
	claudeResp := []byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_inline_ns","usage":{"input_tokens":10,"output_tokens":5}}}`,
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":%q,"input":{}}}`, inlineName),
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_stop"}`,
	}, "\n"))
	translatedResp := ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-opus-5-5", []byte(turn2), nil, claudeResp, nil)
	if got := ojson.GetBytesNoCopy(translatedResp, "output.0.name").String(); got != "ns/lookup" {
		t.Fatalf("restored output.0.name = %q, want ns/lookup", got)
	}
}

func TestResponsesInlineAdditionalToolsLaterDeclarationsPreserveHistoricalPrefix(t *testing.T) {
	t.Run("later direct declaration does not erase earlier namespace inline declaration", func(t *testing.T) {
		ctx := WithInlineAdditionalTools(context.Background(), true)
		turn1 := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"lookup","description":"v1","parameters":{"type":"object","properties":{}}}]}]}
			]
		}`
		turn3Redefine := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"lookup","description":"v1","parameters":{"type":"object","properties":{}}}]}]},
				{"type":"function_call","call_id":"c1","name":"n__lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"n__lookup","description":"v2","parameters":{"type":"object","properties":{}}}]}
			]
		}`
		turn3Identical := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"lookup","description":"v1","parameters":{"type":"object","properties":{}}}]}]},
				{"type":"function_call","call_id":"c1","name":"n__lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"n__lookup","description":"v1","parameters":{"type":"object","properties":{}}}]}
			]
		}`

		r1 := convertInlineTools(t, ctx, "claude-opus-5-5", turn1)
		r3Redef := convertInlineTools(t, ctx, "claude-opus-5-5", turn3Redefine)
		r3Ident := convertInlineTools(t, ctx, "claude-opus-5-5", turn3Identical)

		m1 := r1.Get("messages").Array()
		m3Redef := r3Redef.Get("messages").Array()
		m3Ident := r3Ident.Get("messages").Array()
		if len(m1) != 2 || len(m3Redef) != 5 || len(m3Ident) != 4 {
			t.Fatalf("unexpected message counts: m1=%d m3Redef=%d m3Ident=%d", len(m1), len(m3Redef), len(m3Ident))
		}
		for i := range m1 {
			if m1[i].Raw != m3Redef[i].Raw {
				t.Fatalf("redefine broke historical messages[%d]:\nwant: %s\ngot:  %s", i, m1[i].Raw, m3Redef[i].Raw)
			}
			if m1[i].Raw != m3Ident[i].Raw {
				t.Fatalf("identical broke historical messages[%d]:\nwant: %s\ngot:  %s", i, m1[i].Raw, m3Ident[i].Raw)
			}
		}
		if got := m3Redef[2].Get("content.0.type").String(); got != "tool_use" {
			t.Fatalf("messages[2] = %s, want historical tool_use after messages[1] declaration", m3Redef[2].Raw)
		}
		if got := m3Redef[4].Get("content.0.tool.definition.name").String(); got != "n__lookup" {
			t.Fatalf("redefined inline name = %q, want n__lookup", got)
		}
		if got := m3Redef[4].Get("content.0.tool.definition.description").String(); got != "v2" {
			t.Fatalf("redefined inline description = %q, want v2", got)
		}
	})

	t.Run("later additional_tools does not disturb earlier tool_search_output deferred declaration", func(t *testing.T) {
		ctx := WithClientToolSearch(WithInlineAdditionalTools(context.Background(), true), true)
		turn1 := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"tool_search","execution":"client"}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"find foo"}]},
				{"type":"tool_search_call","call_id":"call_s1","status":"completed","execution":"client","arguments":{"query":"foo"}},
				{"type":"tool_search_output","call_id":"call_s1","status":"completed","execution":"client","tools":[{"type":"function","name":"foo","description":"v1","defer_loading":true,"parameters":{"type":"object","properties":{}}}]}
			]
		}`
		turn2Identical := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"tool_search","execution":"client"}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"find foo"}]},
				{"type":"tool_search_call","call_id":"call_s1","status":"completed","execution":"client","arguments":{"query":"foo"}},
				{"type":"tool_search_output","call_id":"call_s1","status":"completed","execution":"client","tools":[{"type":"function","name":"foo","description":"v1","defer_loading":true,"parameters":{"type":"object","properties":{}}}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"foo","description":"v1","parameters":{"type":"object","properties":{}}}]}
			]
		}`
		turn2Redefine := `{
			"model": "claude-opus-5-5",
			"tools": [{"type":"tool_search","execution":"client"}],
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"find foo"}]},
				{"type":"tool_search_call","call_id":"call_s1","status":"completed","execution":"client","arguments":{"query":"foo"}},
				{"type":"tool_search_output","call_id":"call_s1","status":"completed","execution":"client","tools":[{"type":"function","name":"foo","description":"v1","defer_loading":true,"parameters":{"type":"object","properties":{}}}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"foo","description":"v2","parameters":{"type":"object","properties":{}}}]}
			]
		}`

		r1 := convertInlineTools(t, ctx, "claude-opus-5-5", turn1)
		r2Ident := convertInlineTools(t, ctx, "claude-opus-5-5", turn2Identical)
		r2Redef := convertInlineTools(t, ctx, "claude-opus-5-5", turn2Redefine)

		if r1.Get("tools").Raw != r2Ident.Get("tools").Raw || r1.Get("tools").Raw != r2Redef.Get("tools").Raw {
			t.Fatalf("top-level deferred tools[] drifted:\nt1=%s\nt2Ident=%s\nt2Redef=%s",
				r1.Get("tools").Raw, r2Ident.Get("tools").Raw, r2Redef.Get("tools").Raw)
		}
		if r1.Get("messages.2").Raw != r2Ident.Get("messages.2").Raw || r1.Get("messages.2").Raw != r2Redef.Get("messages.2").Raw {
			t.Fatalf("tool_search_output tool_reference drifted:\nt1=%s\nt2Ident=%s\nt2Redef=%s",
				r1.Get("messages.2").Raw, r2Ident.Get("messages.2").Raw, r2Redef.Get("messages.2").Raw)
		}
		if len(r2Ident.Get("messages").Array()) != 3 {
			t.Fatalf("identical re-declaration should be deduplicated, got messages=%s", r2Ident.Get("messages").Raw)
		}
		if len(r2Redef.Get("messages").Array()) != 4 ||
			r2Redef.Get("messages.3.content.0.tool.definition.name").String() != "foo" ||
			r2Redef.Get("messages.3.content.0.tool.definition.description").String() != "v2" {
			t.Fatalf("changed re-declaration should emit inline tool_addition, got messages=%s", r2Redef.Get("messages").Raw)
		}
	})
}

func TestResponsesInlineAdditionalToolsDeferredAnchorYieldsToInlineToolName(t *testing.T) {
	ctx := WithClientToolSearch(WithInlineAdditionalTools(context.Background(), true), true)
	for name, toolName := range map[string]string{
		"exact inline anchor name":      responsesDeferredAnchorName,
		"normalized inline anchor name": "tool.search.deferred.anchor",
	} {
		t.Run(name, func(t *testing.T) {
			body := fmt.Sprintf(`{
				"model": "claude-opus-5-5",
				"tools": [{"type":"tool_search","execution":"client"}],
				"input": [
					{"role":"user","content":[{"type":"input_text","text":"hi"}]},
					{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":%q,"description":"Client inline tool.","parameters":{"type":"object","properties":{}}}]}
				]
			}`, toolName)
			root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
			if strings.Contains(root.Get("tools").Raw, responsesDeferredAnchorName) {
				t.Fatalf("deferred anchor must not be added when inline tool owns %q: tools=%s", responsesDeferredAnchorName, root.Get("tools").Raw)
			}
			if got := root.Get("messages.1.content.0.tool.definition.name").String(); got != responsesDeferredAnchorName {
				t.Fatalf("inline tool name = %q, want %q", got, responsesDeferredAnchorName)
			}
		})
	}
}

func TestResponsesInlineAdditionalToolsHistoricalCallOrderingAndRedefinitionEdgeCases(t *testing.T) {
	ctx := WithInlineAdditionalTools(context.Background(), true)

	t.Run("later direct declaration does not rewrite earlier bare historical tool call", func(t *testing.T) {
		turn2 := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]}]},
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"}
			]
		}`
		turn3 := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]}]},
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup","description":"direct lookup","parameters":{"type":"object","properties":{}}}]},
				{"type":"function_call","call_id":"c2","name":"lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c2","output":"direct ok"}
			]
		}`

		r2 := convertInlineTools(t, ctx, "claude-opus-5-5", turn2)
		r3 := convertInlineTools(t, ctx, "claude-opus-5-5", turn3)
		m2 := r2.Get("messages").Array()
		m3 := r3.Get("messages").Array()
		for i := range m2 {
			if m2[i].Raw != m3[i].Raw {
				t.Fatalf("historical messages[%d] drifted after later direct lookup:\nwant: %s\ngot:  %s", i, m2[i].Raw, m3[i].Raw)
			}
		}
		if got := m3[2].Get("content.0.name").String(); got != "n__lookup" {
			t.Fatalf("earlier bare call resolved to %q, want n__lookup", got)
		}
		if got := m3[4].Get("content.0.tool.definition.name").String(); got != "lookup" {
			t.Fatalf("later inline tool_addition name = %q, want lookup", got)
		}
		if got := m3[5].Get("content.0.name").String(); got != "lookup" {
			t.Fatalf("later bare call resolved to %q, want direct lookup", got)
		}
	})

	t.Run("additional_tools trapped after assistant text before first tool_use promotes to top-level", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"role":"assistant","content":[{"type":"output_text","text":"calling x"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x","description":"tool x","parameters":{"type":"object","properties":{}}}]},
				{"type":"function_call","call_id":"c1","name":"x","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["x"]` {
			t.Fatalf("tools[] = %s, want [x] declared ahead of first tool_use", got)
		}
		if strings.Contains(root.Get("messages").Raw, `"tool_addition"`) {
			t.Fatalf("promoted tool x must not also emit late tool_addition after tool_result: %s", root.Get("messages").Raw)
		}
		if got := root.Get("messages.1.content.1.type").String(); got != "tool_use" {
			t.Fatalf("messages[1] = %s, want assistant text + tool_use", root.Get("messages.1").Raw)
		}
	})

	t.Run("trailing un-emitted redefinition promotes latest definition and strips superseded inline block", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x","description":"v1","parameters":{"type":"object","properties":{}}}]},
				{"role":"assistant","content":[{"type":"output_text","text":"done"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x","description":"v2","parameters":{"type":"object","properties":{}}}]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["x"]` {
			t.Fatalf("tools[] = %s, want [x]", got)
		}
		if got := root.Get("tools.0.description").String(); got != "v2" {
			t.Fatalf("tools[0].description = %q, want latest v2", got)
		}
		if strings.Contains(root.Get("messages").Raw, `"tool_addition"`) {
			t.Fatalf("superseded inline v1 block must be stripped so v1 cannot overwrite v2: %s", root.Get("messages").Raw)
		}
	})

	t.Run("function-to-custom inline redefinition translates stream and non-stream responses as custom_tool_call", func(t *testing.T) {
		reqJSON := []byte(`{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"editor","description":"v1 func","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}]},
				{"role":"assistant","content":[{"type":"output_text","text":"ready"}]},
				{"role":"user","content":[{"type":"input_text","text":"switch to custom"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"editor","description":"v2 custom"}]}
			]
		}`)
		translatedReq := convertInlineTools(t, ctx, "claude-opus-5-5", string(reqJSON))
		msgs := translatedReq.Get("messages").Array()
		if got := msgs[1].Get("content.0.tool.definition.description").String(); got != "v1 func" {
			t.Fatalf("first inline definition = %s, want v1 func", msgs[1].Raw)
		}
		if got := msgs[4].Get("content.0.tool.definition.description").String(); got != "v2 custom" {
			t.Fatalf("redefined inline definition = %s, want v2 custom", msgs[4].Raw)
		}
		if got := msgs[4].Get("content.0.tool.definition.input_schema.properties.input.type").String(); got != "string" {
			t.Fatalf("redefined custom schema = %s, want string input property", msgs[4].Raw)
		}

		claudeEvents := []string{
			`data: {"type":"message_start","message":{"id":"msg_redef","usage":{"input_tokens":10,"output_tokens":5}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_ed_1","name":"editor","input":{}}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"raw patch\"}"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
			`data: {"type":"message_stop"}`,
		}

		// Non-stream response translation with inline context
		nonStreamOut := ConvertClaudeResponseToOpenAIResponsesNonStream(ctx, "claude-opus-5-5", reqJSON, nil, []byte(strings.Join(claudeEvents, "\n")), nil)
		item := ojson.GetBytesNoCopy(nonStreamOut, "output.0")
		if item.Get("type").String() != "custom_tool_call" || item.Get("name").String() != "editor" || item.Get("input").String() != "raw patch" {
			t.Fatalf("non-stream output.0 = %s, want custom_tool_call with unwrapped input", item.Raw)
		}

		// Stream response translation with inline context
		var param any
		var streamChunks []string
		for _, ev := range claudeEvents {
			for _, chunk := range ConvertClaudeResponseToOpenAIResponses(ctx, "claude-opus-5-5", reqJSON, nil, []byte(ev), &param) {
				streamChunks = append(streamChunks, string(chunk))
			}
		}
		streamJoined := strings.Join(streamChunks, "")
		if !strings.Contains(streamJoined, `"type":"custom_tool_call"`) || !strings.Contains(streamJoined, `"input":"raw patch"`) {
			t.Fatalf("stream translation did not emit custom_tool_call with unwrapped input: %s", streamJoined)
		}
	})

	t.Run("promoted earlier declaration keeps subsequent valid inline redefinition", func(t *testing.T) {
		body := `{
			"model": "claude-opus-5-5",
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"role":"assistant","content":[{"type":"output_text","text":"calling x"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x","description":"v1","parameters":{"type":"object","properties":{}}}]},
				{"type":"function_call","call_id":"c1","name":"x","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x","description":"v2","parameters":{"type":"object","properties":{}}}]}
			]
		}`
		root := convertInlineTools(t, ctx, "claude-opus-5-5", body)
		if got := root.Get("tools.#.name").Raw; got != `["x"]` {
			t.Fatalf("tools[] = %s, want [x] for promoted v1", got)
		}
		if got := root.Get("tools.0.description").String(); got != "v1" {
			t.Fatalf("tools[0].description = %q, want promoted v1", got)
		}
		msgs := root.Get("messages").Array()
		if len(msgs) != 4 {
			t.Fatalf("messages len = %d, want 4 (user, assistant, user tool_result, system tool_addition v2): %s", len(msgs), root.Get("messages").Raw)
		}
		if msgs[3].Get("role").String() != "system" ||
			msgs[3].Get("content.0.type").String() != "tool_addition" ||
			msgs[3].Get("content.0.tool.definition.name").String() != "x" ||
			msgs[3].Get("content.0.tool.definition.description").String() != "v2" {
			t.Fatalf("messages[3] = %s, want kept inline redefinition v2", msgs[3].Raw)
		}
	})

	t.Run("response translation ignores redefinition filtered out by allowed_tools", func(t *testing.T) {
		reqJSON := []byte(`{
			"model": "claude-opus-5-5",
			"tool_choice": {"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"editor"}]},
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"editor","description":"v1 func","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}]},
				{"role":"assistant","content":[{"type":"output_text","text":"ready"}]},
				{"role":"user","content":[{"type":"input_text","text":"next"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"editor","description":"v2 custom"}]}
			]
		}`)
		translatedReq := convertInlineTools(t, ctx, "claude-opus-5-5", string(reqJSON))
		if strings.Contains(translatedReq.Get("messages").Raw, "v2 custom") {
			t.Fatalf("filtered custom redefinition leaked into messages: %s", translatedReq.Get("messages").Raw)
		}

		claudeEvents := []string{
			`data: {"type":"message_start","message":{"id":"msg_allowed","usage":{"input_tokens":10,"output_tokens":5}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_ed_2","name":"editor","input":{}}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"ok\"}"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
			`data: {"type":"message_stop"}`,
		}

		nonStreamOut := ConvertClaudeResponseToOpenAIResponsesNonStream(ctx, "claude-opus-5-5", reqJSON, nil, []byte(strings.Join(claudeEvents, "\n")), nil)
		item := ojson.GetBytesNoCopy(nonStreamOut, "output.0")
		if item.Get("type").String() != "function_call" || item.Get("name").String() != "editor" || item.Get("arguments").String() != `{"code":"ok"}` {
			t.Fatalf("non-stream output.0 = %s, want function_call (custom redefinition was filtered out)", item.Raw)
		}

		var param any
		var streamChunks []string
		for _, ev := range claudeEvents {
			for _, chunk := range ConvertClaudeResponseToOpenAIResponses(ctx, "claude-opus-5-5", reqJSON, nil, []byte(ev), &param) {
				streamChunks = append(streamChunks, string(chunk))
			}
		}
		streamJoined := strings.Join(streamChunks, "")
		if !strings.Contains(streamJoined, `"type":"function_call"`) || strings.Contains(streamJoined, `"type":"custom_tool_call"`) {
			t.Fatalf("stream translation emitted wrong call type when custom redefinition was filtered out: %s", streamJoined)
		}
	})

	t.Run("intra-item collision winner filtered by allowed_tools does not resurrect sibling custom tool in response", func(t *testing.T) {
		reqJSON := []byte(`{
			"model": "claude-opus-5-5",
			"tool_choice": {"type":"allowed_tools","mode":"auto","tools":[{"type":"namespace","name":"n"}]},
			"input": [
				{"role":"user","content":[{"type":"input_text","text":"start"}]},
				{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"editor","description":"v1 func","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}]}]},
				{"role":"assistant","content":[{"type":"output_text","text":"ready"}]},
				{"role":"user","content":[{"type":"input_text","text":"next"}]},
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"function","name":"n__editor","description":"direct wins intra-item then filtered","parameters":{"type":"object","properties":{}}},
					{"type":"namespace","name":"n","tools":[{"type":"custom","name":"editor","description":"losing sibling custom"}]}
				]}
			]
		}`)
		translatedReq := convertInlineTools(t, ctx, "claude-opus-5-5", string(reqJSON))
		if strings.Contains(translatedReq.Get("messages").Raw, "losing sibling custom") ||
			strings.Contains(translatedReq.Get("messages").Raw, "direct wins intra-item") {
			t.Fatalf("filtered intra-item redefinition leaked into messages: %s", translatedReq.Get("messages").Raw)
		}

		claudeEvents := []string{
			`data: {"type":"message_start","message":{"id":"msg_intra","usage":{"input_tokens":10,"output_tokens":5}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_ed_3","name":"n__editor","input":{}}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"ok\"}"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
			`data: {"type":"message_stop"}`,
		}

		nonStreamOut := ConvertClaudeResponseToOpenAIResponsesNonStream(ctx, "claude-opus-5-5", reqJSON, nil, []byte(strings.Join(claudeEvents, "\n")), nil)
		item := ojson.GetBytesNoCopy(nonStreamOut, "output.0")
		if item.Get("type").String() != "function_call" || item.Get("name").String() != "editor" || item.Get("namespace").String() != "n" {
			t.Fatalf("non-stream output.0 = %s, want namespaced function_call", item.Raw)
		}

		var param any
		var streamChunks []string
		for _, ev := range claudeEvents {
			for _, chunk := range ConvertClaudeResponseToOpenAIResponses(ctx, "claude-opus-5-5", reqJSON, nil, []byte(ev), &param) {
				streamChunks = append(streamChunks, string(chunk))
			}
		}
		streamJoined := strings.Join(streamChunks, "")
		if !strings.Contains(streamJoined, `"type":"function_call"`) || strings.Contains(streamJoined, `"type":"custom_tool_call"`) {
			t.Fatalf("stream translation resurrected losing sibling custom tool: %s", streamJoined)
		}
	})
}
