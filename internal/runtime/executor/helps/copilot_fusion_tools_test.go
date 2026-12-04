package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestFusionDraftToolProjection(t *testing.T) {
	for _, tc := range []struct {
		format      translator.Format
		draft, want string
	}{
		{translator.FormatOpenAI,
			`[{"role":"assistant","content":"PRIVATE","reasoning_opaque":"PRIVATE","tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"PRIVATE"}}},{"id":"unanswered","function":{"name":"other"}}]},{"role":"tool","tool_call_id":"orphan","content":"PRIVATE"},{"role":"tool","tool_call_id":"a","content":"stock"}]`,
			`[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"stock"}]`},
		{translator.FormatClaude,
			`[{"role":"assistant","content":[{"type":"thinking","thinking":"PRIVATE"},{"type":"tool_use","id":"a","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"text","text":"PRIVATE"},{"type":"tool_result","tool_use_id":"a","is_error":true,"content":[{"type":"text","text":"stock"}]}]}]`,
			`[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"stock"}],"is_error":true}]}]`},
		{translator.FormatOpenAIResponse,
			`[{"type":"tool_search_call","id":"PRIVATE","call_id":"s","execution":"client","arguments":{"query":"lookup"}},{"type":"tool_search_output","call_id":"s","execution":"client","tools":[{"type":"function","name":"lookup"}]}]`,
			`[{"type":"tool_search_call","call_id":"s","execution":"client","arguments":{"query":"lookup"}},{"type":"tool_search_output","call_id":"s","execution":"client","tools":[{"type":"function","name":"lookup"}]}]`},
		{translator.FormatOpenAIResponse,
			`[{"type":"reasoning","encrypted_content":"PRIVATE"},{"type":"custom_tool_call","id":"PRIVATE","call_id":"a","namespace":"cli","name":"exec","input":"status"},{"type":"custom_tool_call_output","call_id":"a","output":"stock"}]`,
			`[{"type":"custom_tool_call","namespace":"cli","name":"exec","input":"status","call_id":"a"},{"type":"custom_tool_call_output","output":"stock","call_id":"a"}]`},
		{translator.FormatCodex,
			`[{"type":"function_call","id":"PRIVATE","call_id":"a","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"stock"}]`,
			`[{"type":"function_call","name":"lookup","arguments":"{}","call_id":"a"},{"type":"function_call_output","output":"stock","call_id":"a"}]`},
		{translator.FormatGemini,
			`[{"role":"model","parts":[{"thought":true,"text":"PRIVATE"},{"thoughtSignature":"PRIVATE","functionCall":{"name":"lookup","args":{"n":1}}},{"functionCall":{"name":"lookup","args":{"n":2}}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"stock":1}}}]}]`,
			`[{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"n":1}}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"stock":1}}}]}]`},
		{translator.FormatInteractions,
			`[{"type":"model_output","content":"PRIVATE"},{"type":"function_call","call_id":"a","name":"lookup","arguments":{}},{"type":"function_result","call_id":"a","result":"stock"}]`,
			`[{"type":"function_call","call_id":"a","name":"lookup","arguments":{}},{"type":"function_result","call_id":"a","result":"stock"}]`},
	} {
		t.Run(tc.format.String(), func(t *testing.T) {
			got := appendFusionDraftTools(nil, ojson.Parse(tc.draft).Array(), tc.format)
			want := ojson.Parse(tc.want).Array()
			if len(got) != len(want) {
				t.Fatalf("got %d tool history items, want %d", len(got), len(want))
			}
			for i := range want {
				// Object member order has no bearing on an exchange.
				if copilotJSONDigest(uuid.Nil, string(got[i])) != copilotJSONDigest(uuid.Nil, want[i].Raw) {
					t.Errorf("tool history item %d = %s, want %s", i, got[i], want[i].Raw)
				}
			}
		})
	}
}

func TestFusionRepeatedActionOnFinalWire(t *testing.T) {
	const chat = `{"messages":[{"role":"user","content":"Repair"},{"role":"assistant","tool_calls":[{"type":"function","id":"old","function":{"name":"lookup","arguments":"{\"n\":2}"}}]},{"role":"tool","tool_call_id":"old","content":"stock"}]}`
	const claude = `{"messages":[{"role":"user","content":"Repair"},{"role":"assistant","content":[{"type":"tool_use","id":"old","name":"lookup","input":{"n":2}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"old","content":"stock"}]}]}`
	const response = `{"input":[{"role":"user","content":"Repair"},{"type":"custom_tool_call","call_id":"old","namespace":"tools","name":"query","input":"exact input"},{"type":"custom_tool_call_output","call_id":"old","output":"stock"}]}`
	const custom = `{"type":"custom_tool_call","call_id":"new","namespace":"tools","name":"query","input":"exact input"}`
	claudeCall := `{"type":"tool_use","id":"new","name":"lookup","input":{"n":2}}`
	sse := func(events ...string) string { return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n" }
	for _, tc := range []struct {
		name           string
		format         translator.Format
		wire, reply    string
		stream, repeat bool
	}{
		{"chat split arguments", translator.FormatOpenAI, chat, sse(
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"new","function":{"name":"look","arguments":"{ \"n\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"2 }"}}]}}]}`,
		), true, true},
		{"messages", translator.FormatClaude, claude, `{"content":[` + claudeCall + `]}`, false, true},
		{"messages split arguments", translator.FormatClaude, claude, sse(
			`{"type":"message_start","message":{"content":[]}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"new","name":"lookup","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"n\":"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"2}"}}`,
			`{"type":"content_block_stop","index":0}`, `{"type":"message_stop"}`,
		), true, true},
		{"responses item done", translator.FormatOpenAIResponse, response, sse(`{"type":"response.output_item.done","output_index":0,"item":` + custom + `}`), true, true},
		{"responses terminal output", translator.FormatOpenAIResponse, response, sse(`{"type":"response.completed","response":{"output":[` + custom + `]}}`), true, true},
		{"custom name in different namespace", translator.FormatOpenAIResponse, response, `{"output":[` + strings.Replace(custom, `"tools"`, `"other"`, 1) + `]}`, false, false},
		{"different custom input", translator.FormatOpenAIResponse, response, `{"output":[` + strings.Replace(custom, "exact input", "exact  input", 1) + `]}`, false, false},
		{"missing result", translator.FormatClaude, strings.Replace(claude, `"tool_use_id":"old"`, `"tool_use_id":"unrelated"`, 1), `{"content":[` + claudeCall + `]}`, false, false},
		{"earlier user turn", translator.FormatClaude, strings.TrimSuffix(claude, "]}") + `,{"role":"user","content":"Check again"}]}`, `{"content":[` + claudeCall + `]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := FusionOutput{Body: []byte(tc.reply), Tools: true}
			if got := output.RepeatsDraftTool([]byte(tc.wire), tc.format, tc.stream); got != tc.repeat {
				t.Errorf("RepeatsDraftTool = %t, want %t", got, tc.repeat)
			}
		})
	}
}
