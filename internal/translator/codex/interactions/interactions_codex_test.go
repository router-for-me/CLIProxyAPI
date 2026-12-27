package interactions

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestConvertInteractionsRequestToCodexMaxOutputTokens(t *testing.T) {
	for _, path := range []string{
		"generation_config.max_output_tokens",
		"generation_config.maxOutputTokens",
		"generation_config.max_completion_tokens",
		"generation_config.maxCompletionTokens",
		"generation_config.max_tokens",
		"generationConfig.max_output_tokens",
		"generationConfig.maxOutputTokens",
		"generationConfig.max_completion_tokens",
		"generationConfig.maxCompletionTokens",
		"generationConfig.max_tokens",
		"max_output_tokens",
		"maxOutputTokens",
		"max_completion_tokens",
		"maxCompletionTokens",
		"max_tokens",
		"agent_config.max_total_tokens",
		"agentConfig.maxTotalTokens",
	} {
		t.Run(path, func(t *testing.T) {
			inputDoc := ojson.NewDocString(`{"input":"hi"}`)
			_ = inputDoc.Set(path, 1024)
			out, errConvert := ConvertInteractionsRequestToCodex("codex-test", inputDoc.Bytes(), false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_output_tokens").Raw; got != "1024" {
				t.Fatalf("max_output_tokens = %q, want 1024; output=%s", got, out)
			}
			for _, sourcePath := range []string{"generation_config", "generationConfig", "maxOutputTokens", "max_completion_tokens", "maxCompletionTokens", "max_tokens", "agent_config", "agentConfig"} {
				if ojson.GetBytesNoCopy(out, sourcePath).Exists() {
					t.Fatalf("%s should not be forwarded; output=%s", sourcePath, out)
				}
			}
		})
	}
}

func TestConvertInteractionsRequestToCodexMaxOutputTokensPriority(t *testing.T) {
	for _, prefix := range []string{"generation_config.", "generationConfig.", ""} {
		paths := []string{"max_output_tokens", "maxOutputTokens", "max_completion_tokens", "maxCompletionTokens", "max_tokens"}
		if prefix == "" {
			paths = append(paths, "agent_config.max_total_tokens", "agentConfig.maxTotalTokens")
		}
		for index, path := range paths {
			t.Run(prefix+path, func(t *testing.T) {
				inputDoc := ojson.NewDocString(`{"input":"hi"}`)
				for offset, sourcePath := range paths[index:] {
					_ = inputDoc.Set(prefix+sourcePath, 1024+offset)
				}
				if prefix != "" {
					_ = inputDoc.Set("max_output_tokens", 4096)
					_ = inputDoc.Set("agent_config.max_total_tokens", 8192)
				}
				out, errConvert := ConvertInteractionsRequestToCodex("codex-test", inputDoc.Bytes(), false)
				if errConvert != nil {
					t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
				}
				if got := ojson.GetBytesNoCopy(out, "max_output_tokens").Raw; got != "1024" {
					t.Fatalf("max_output_tokens = %q, want first matching limit 1024; output=%s", got, out)
				}
			})
		}
	}
}

func TestConvertInteractionsRequestToCodexMaxOutputTokensFallbacks(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no limit", `{"input":"hi"}`, ""},
		{"empty generation config", `{"input":"hi","generation_config":{},"max_tokens":1024}`, "1024"},
		{"generation config without token limit", `{"input":"hi","generationConfig":{"thinking_level":"high"},"agentConfig":{"maxTotalTokens":1024}}`, "1024"},
		{"zero config limit takes precedence", `{"input":"hi","generation_config":{"max_tokens":0},"max_output_tokens":1024}`, "0"},
		{"zero top-level limit takes precedence", `{"input":"hi","max_output_tokens":0,"max_tokens":1024}`, "0"},
		{"snake config takes precedence", `{"input":"hi","generation_config":{"max_tokens":1024},"generationConfig":{"max_output_tokens":2048}}`, "1024"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errConvert := ConvertInteractionsRequestToCodex("codex-test", []byte(tt.input), false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_output_tokens").Raw; got != tt.want {
				t.Fatalf("max_output_tokens = %q, want %q; output=%s", got, tt.want, out)
			}
		})
	}
}

func TestConvertInteractionsRequestToCodexGenerationConfigAliasPriority(t *testing.T) {
	out, errConvert := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"input":"hi","generation_config":{"top_p":0.5,"topP":0.9,"parallel_tool_calls":false,"parallelToolCalls":true,"tool_choice":"none","toolChoice":"auto","text":{"verbosity":"low"},"verbosity":"high"}}`), false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
	}
	for path, want := range map[string]string{
		"top_p":               "0.5",
		"parallel_tool_calls": "false",
		"tool_choice":         `"none"`,
		"text.verbosity":      `"low"`,
	} {
		if got := ojson.GetBytesNoCopy(out, path).Raw; got != want {
			t.Fatalf("%s = %q, want %q; output=%s", path, got, want, out)
		}
	}
}

func TestConvertInteractionsRequestToCodexServiceTierNormalization(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		want       string
		wantExists bool
	}{
		{name: "top level ultrafast preserved", input: `{"input":"hi","service_tier":"ultrafast"}`, want: "ultrafast", wantExists: true},
		{name: "generation_config fast maps to priority", input: `{"input":"hi","generation_config":{"service_tier":"fast"}}`, want: "priority", wantExists: true},
		{name: "generation_config ultrafast trimmed", input: `{"input":"hi","generation_config":{"service_tier":"  ULTRAFAST  "}}`, want: "ultrafast", wantExists: true},
		{name: "generation_config invalid dropped", input: `{"input":"hi","generation_config":{"service_tier":"default"}}`},
		{name: "generation_config non string dropped", input: `{"input":"hi","generation_config":{"service_tier":123}}`},
		{name: "invalid snake falls through to camel", input: `{"input":"hi","generation_config":{"service_tier":"default","serviceTier":"ultrafast"}}`, want: "ultrafast", wantExists: true},
		{name: "top level wins over generation_config", input: `{"input":"hi","service_tier":"ultrafast","generation_config":{"service_tier":"fast"}}`, want: "ultrafast", wantExists: true},
		{name: "invalid generation_config does not block top level", input: `{"input":"hi","service_tier":"ultrafast","generation_config":{"service_tier":"bogus"}}`, want: "ultrafast", wantExists: true},
		{name: "invalid top level falls through to generation_config", input: `{"input":"hi","service_tier":"bogus","generation_config":{"service_tier":"fast"}}`, want: "priority", wantExists: true},
		{name: "camelCase generationConfig honored", input: `{"input":"hi","generationConfig":{"serviceTier":"ultrafast"}}`, want: "ultrafast", wantExists: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errConvert := ConvertInteractionsRequestToCodex("codex-test", []byte(tt.input), false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
			}
			tier := ojson.GetBytesNoCopy(out, "service_tier")
			if tier.Exists() != tt.wantExists {
				t.Fatalf("service_tier exists = %v, want %v; output=%s", tier.Exists(), tt.wantExists, out)
			}
			if tt.wantExists && tier.String() != tt.want {
				t.Fatalf("service_tier = %q, want %q; output=%s", tier.String(), tt.want, out)
			}
		})
	}
}

func TestConvertInteractionsRequestToCodexWithToolMessagesDirect(t *testing.T) {
	out, errConvert := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"model":"codex-test","system_instruction":"be brief","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"thought","content":[{"type":"text","text":"thinking"}]},{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"call_1","result":{"ok":true}}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}`), false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
	}
	// The signatureless thought step is dropped entirely: a reasoning item
	// without replayable encrypted_content is rejected by both upstreams.
	root := util.ParseGJSONBytesNoCopy(out)
	for path, want := range map[string]string{
		"instructions":           "",
		"input.#":                "4",
		"input.0.type":           "message",
		"input.0.role":           "developer",
		"input.0.content.#":      "1",
		"input.0.content.0.type": "input_text",
		"input.0.content.0.text": "be brief",
		"input.1.role":           "user",
		"input.1.content.0.text": "hi",
		"input.2.type":           "function_call",
		"input.2.call_id":        "call_1",
		"input.3.type":           "function_call_output",
		"input.3.call_id":        "call_1",
		"tools.0.name":           "lookup",
	} {
		if got := root.Get(path).String(); got != want {
			t.Errorf("%s = %q, want %q; output=%s", path, got, want, out)
		}
	}
	for _, path := range []string{"contents", "system_instruction", "systemInstruction"} {
		if root.Get(path).Exists() {
			t.Errorf("%s should not be forwarded; output=%s", path, out)
		}
	}
}

func TestConvertInteractionsRequestToCodexSystemInstructionForms(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fields string
		want   string
	}{
		{"snake case takes precedence", `,"system_instruction":"  first\n","systemInstruction":"ignored"`, "  first\n"},
		{"camel case alias", `,"systemInstruction":"alias"`, "alias"},
		{"object text takes precedence", `,"system_instruction":{"text":"  object text  ","parts":[{"text":"ignored"}]}`, "  object text  "},
		{"parts joined with newlines", `,"systemInstruction":{"parts":[{"text":" first "},{"text":""},{"type":"image"},{"text":"\tsecond\n"}]}`, " first \n\tsecond\n"},
		{"whitespace is preserved", `,"system_instruction":" \t "`, " \t "},
		{"absent", "", ""},
		{"empty string suppresses alias", `,"system_instruction":"","systemInstruction":"ignored"`, ""},
		{"null suppresses alias", `,"system_instruction":null,"systemInstruction":"ignored"`, ""},
		{"empty object text suppresses parts", `,"system_instruction":{"text":"","parts":[{"text":"ignored"}]}`, ""},
		{"empty parts", `,"system_instruction":{"parts":[{}, {"text":""}]}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, errConvert := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"input":"hi"`+tt.fields+`}`), false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToCodex() error = %v", errConvert)
			}
			root := util.ParseGJSONBytesNoCopy(out)
			if got := root.Get("instructions").Raw; got != `""` {
				t.Errorf("instructions = %s, want empty string; output=%s", got, out)
			}
			items := root.Get("input").Array()
			wantLen := 1
			if tt.want != "" {
				wantLen++
			}
			if len(items) != wantLen {
				t.Fatalf("input has %d items, want %d; output=%s", len(items), wantLen, out)
			}
			if tt.want != "" {
				if got := items[0].Get("content.0.text").String(); got != tt.want || items[0].Get("role").String() != "developer" {
					t.Errorf("input[0] = %s, want developer message with text %q", items[0].Raw, tt.want)
				}
			}
			if user := items[wantLen-1]; user.Get("role").String() != "user" || user.Get("content.0.text").String() != "hi" {
				t.Errorf("last input item = %s, want user message with text hi", user.Raw)
			}
		})
	}
}

func TestConvertInteractionsRequestToCodexPreservesNonImageMediaContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"model":"codex-test","input":[{"type":"model_output","content":[{"type":"audio","mime_type":"audio/wav","data":"UklGRg=="},{"type":"video","mime_type":"video/mp4","data":"AAAAIGZ0eXA="},{"type":"document","mime_type":"application/pdf","data":"JVBERi0="}]}]}`), false)

	if got := ojson.GetBytesNoCopy(out, "input.0.role").String(); got != "assistant" {
		t.Fatalf("input.0.role = %q, want assistant. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); got != "input_audio" {
		t.Fatalf("audio content type = %q, want input_audio. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.content.0.type").String(); got != "input_file" {
		t.Fatalf("video content type = %q, want input_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.content.0.type").String(); got != "input_file" {
		t.Fatalf("document content type = %q, want input_file. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToCodexPreservesTopLevelThinkingLevel(t *testing.T) {
	out, _ := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"model":"codex-test","generation_config":{"thinking_level":"high"},"input":"hi"}`), true)
	if got := ojson.GetBytesNoCopy(out, "reasoning.effort").String(); got != "high" {
		t.Fatalf("reasoning.effort = %q, want high. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "stream").Bool(); !got {
		t.Fatalf("stream = %v, want true. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToCodexUsesBodyStream(t *testing.T) {
	out, _ := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"model":"codex-test","stream":true,"input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "stream").Bool(); !got {
		t.Fatalf("stream = %v, want true. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToCodexFunctionDeclarations(t *testing.T) {
	out, _ := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"model":"codex-test","input":"hi","tools":[{"function_declarations":[{"name":"lookup","description":"Lookup data","parameters":{"type":"object","$schema":"http://json-schema.org/draft-07/schema#","properties":{"q":{"type":"string"}}}}]}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "tools.0.type").String(); got != "function" {
		t.Fatalf("tools.0.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "lookup" {
		t.Fatalf("tools.0.name = %q, want lookup. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "tools.0.parameters.$schema").Exists() {
		t.Fatalf("tool parameters should not keep $schema. Output: %s", string(out))
	}
}

func TestConvertCodexResponseToInteractionsIncompleteTerminal(t *testing.T) {
	raw := []byte(`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	nonStreamOut := ConvertCodexResponseToInteractionsNonStream(context.Background(), "codex-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(nonStreamOut, "status").String(); got != "incomplete" {
		t.Fatalf("non-stream status = %q, want incomplete. Output: %s", got, nonStreamOut)
	}

	var param any
	streamOut := ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, append([]byte("data: "), raw...), &param)
	payload := findCodexInteractionsEventPayload(streamOut, "interaction.completed")
	if len(payload) == 0 {
		t.Fatalf("stream incomplete event did not terminate interaction: %q", streamOut)
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.status").String(); got != "incomplete" {
		t.Fatalf("stream status = %q, want incomplete. Payload: %s", got, payload)
	}
}

func TestConvertCodexResponseToInteractionsNonStream(t *testing.T) {
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"usage":{"input_tokens":3,"output_tokens":2},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]},{"type":"reasoning","content":"thinking"},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"x\"}"}]}}`)
	out := ConvertCodexResponseToInteractionsNonStream(context.Background(), "codex-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.content.0.text").String(); got != "ok" {
		t.Fatalf("steps.0.content.0.text = %q, want ok. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.1.type").String(); got != "thought" {
		t.Fatalf("steps.1.type = %q, want thought. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.2.type").String(); got != "function_call" {
		t.Fatalf("steps.2.type = %q, want function_call. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); got != 5 {
		t.Fatalf("usage.total_tokens = %d, want 5. Output: %s", got, string(out))
	}
}

func TestConvertCodexResponseToInteractionsStream(t *testing.T) {
	var param any
	events := ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"ok"}`), &param)
	payload := findCodexInteractionsEventPayload(events, "step.delta")
	if len(payload) == 0 {
		t.Fatalf("step.delta event not found: %q", events)
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "ok" {
		t.Fatalf("delta.text = %q, want ok. Payload: %s", got, string(payload))
	}
}

func TestConvertCodexResponseToInteractionsStreamFunctionCallStartHasCallID(t *testing.T) {
	var param any
	events := ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"x\"}"}}`), &param)
	payload := findCodexInteractionsEventPayload(events, "step.start")
	if got := ojson.GetBytesNoCopy(payload, "step.call_id").String(); got != "call_1" {
		t.Fatalf("step.call_id = %q, want call_1. Payload: %s", got, string(payload))
	}
}

func TestConvertCodexResponseToInteractionsStreamCompletesAfterSteps(t *testing.T) {
	var param any
	var events [][]byte
	for _, chunk := range [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"codex-test"}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"我将调用工具。"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"weather\"}"},"output_index":1}`),
		[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`),
	} {
		events = append(events, ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, chunk, &param)...)
	}

	got := strings.Join(codexInteractionsEventNames(events), ",")
	want := "interaction.created,interaction.status_update,step.start,step.delta,step.stop,step.start,step.delta,step.stop,interaction.completed,done"
	if got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	completed := findCodexInteractionsEventPayload(events, "interaction.completed")
	if gotTokens := ojson.GetBytesNoCopy(completed, "interaction.usage.total_tokens").Int(); gotTokens != 3 {
		t.Fatalf("total_tokens = %d, want 3. Payload: %s", gotTokens, string(completed))
	}
}

// testInteractionsMetaSignature builds a shape-valid synthetic Meta envelope;
// no captured signature is embedded.
func testInteractionsMetaSignature() string {
	return "Q-PaDgE" + strings.Repeat("A", 1419)
}

func testInteractionsGPTSignature() string {
	decoded := make([]byte, 89)
	decoded[0] = 0x80
	for i := 9; i < len(decoded); i++ {
		decoded[i] = byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(decoded)
}

func findCodexInteractionsEventPayloads(events [][]byte, eventType string) []ojson.Result {
	var out []ojson.Result
	for _, event := range events {
		for _, line := range bytes.Split(event, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(line[len("data:"):])
			if codexInteractionsEventName(codexInteractionsFrameEventName(event), payload) == eventType {
				out = append(out, util.ParseGJSONBytesNoCopy(payload))
			}
		}
	}
	return out
}

func TestConvertCodexResponseToInteractionsNonStream_ReasoningSignature(t *testing.T) {
	metaSig := testInteractionsMetaSignature()
	routedSig := metaSig + "." + strings.Repeat("Ab3", 23)[:67]
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking hard"}],"encrypted_content":"` + metaSig + `"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"` + routedSig + `"},` +
		`{"type":"reasoning","summary":[]}` +
		`]}}`)

	out := ConvertCodexResponseToInteractionsNonStream(context.Background(), "codex-test", nil, nil, raw, nil)
	steps := ojson.GetBytesNoCopy(out, "steps").Array()
	if len(steps) != 2 {
		t.Fatalf("steps len = %d, want 2 (empty reasoning emits no step). Output: %s", len(steps), string(out))
	}
	if got := steps[0].Get("type").String(); got != "thought" {
		t.Fatalf("steps.0.type = %q, want thought. Output: %s", got, string(out))
	}
	if got := steps[0].Get("signature").String(); got != metaSig {
		t.Fatalf("steps.0.signature = %q, want Meta signature verbatim. Output: %s", got, string(out))
	}
	if got := steps[0].Get("content.0.text").String(); got != "thinking hard" {
		t.Fatalf("steps.0.content.0.text = %q, want thinking hard. Output: %s", got, string(out))
	}
	if got := steps[1].Get("signature").String(); got != routedSig {
		t.Fatalf("steps.1.signature = %q, want routed Meta signature verbatim. Output: %s", got, string(out))
	}
	if steps[1].Get("content").Exists() {
		t.Fatalf("steps.1 should carry no content when there is no text. Output: %s", string(out))
	}
}

func TestConvertCodexResponseToInteractionsStream_ReasoningSignature(t *testing.T) {
	metaSig := testInteractionsMetaSignature()
	var param any
	var events [][]byte
	for _, chunk := range [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"codex-test"}}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"streamed thinking"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"streamed thinking"}],"encrypted_content":"` + metaSig + `"}}`),
		// A duplicated done event for the same item must not re-emit the signature or summary.
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"streamed thinking"}],"encrypted_content":"` + metaSig + `"}}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"answer"}]}}`),
	} {
		events = append(events, ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, chunk, &param)...)
	}

	starts := findCodexInteractionsEventPayloads(events, "step.start")
	if len(starts) != 2 {
		t.Fatalf("step.start count = %d, want thought + model_output. Events: %q", len(starts), events)
	}
	if got := starts[0].Get("step.type").String(); got != "thought" {
		t.Fatalf("step.start[0] type = %q, want thought", got)
	}
	if got := starts[1].Get("step.type").String(); got != "model_output" {
		t.Fatalf("step.start[1] type = %q, want model_output", got)
	}

	signatureDeltas := 0
	for _, delta := range findCodexInteractionsEventPayloads(events, "step.delta") {
		if delta.Get("delta.type").String() != "thought_signature" {
			continue
		}
		signatureDeltas++
		if got := delta.Get("delta.signature").String(); got != metaSig {
			t.Fatalf("thought_signature delta signature = %q, want Meta signature verbatim", got)
		}
	}
	if signatureDeltas != 1 {
		t.Fatalf("thought_signature delta count = %d, want 1 (duplicate suppressed)", signatureDeltas)
	}
	summaryDeltas := 0
	for _, delta := range findCodexInteractionsEventPayloads(events, "step.delta") {
		if delta.Get("delta.type").String() == "thought_summary" {
			summaryDeltas++
		}
	}
	if summaryDeltas != 1 {
		t.Fatalf("thought_summary delta count = %d, want 1 (output_item.done must not duplicate streamed summary)", summaryDeltas)
	}

	names := strings.Join(codexInteractionsEventNames(events), ",")
	want := "interaction.created,interaction.status_update,step.start,step.delta,step.delta,step.stop,step.start,step.delta,step.stop"
	if names != want {
		t.Fatalf("events = %s, want %s", names, want)
	}

	// A second done-only reasoning item after a streamed-delta reasoning item must still emit its summary.
	var param2 any
	var events2 [][]byte
	for _, chunk := range [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"resp_2","model":"codex-test"}}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"first summary"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_a","type":"reasoning","summary":[{"type":"summary_text","text":"first summary"}],"encrypted_content":"` + metaSig + `"}}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_b","type":"reasoning","summary":[{"type":"summary_text","text":"second summary only in done"}]}}`),
	} {
		events2 = append(events2, ConvertCodexResponseToInteractions(context.Background(), "codex-test", nil, nil, chunk, &param2)...)
	}
	var summaries2 []string
	for _, delta := range findCodexInteractionsEventPayloads(events2, "step.delta") {
		if delta.Get("delta.type").String() == "thought_summary" {
			summaries2 = append(summaries2, delta.Get("delta.content.text").String())
		}
	}
	if len(summaries2) != 2 || summaries2[0] != "first summary" || summaries2[1] != "second summary only in done" {
		t.Fatalf("consecutive reasoning summaries = %v, want [first summary, second summary only in done]", summaries2)
	}
}

func TestConvertInteractionsRequestToCodex_RestoresThoughtSignature(t *testing.T) {
	metaSig := testInteractionsMetaSignature()
	routedSig := metaSig + "." + strings.Repeat("Ab3", 23)[:67]
	for _, tc := range []struct {
		name  string
		model string
		sig   string
	}{
		{"native meta", "muse-spark-1.3", metaSig},
		{"namespaced router model", "meta/muse-wonder", metaSig},
		{"routed meta verbatim", "meta/muse-wonder", routedSig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"model":"` + tc.model + `","input":[{"type":"thought","signature":"` + tc.sig + `","content":[{"type":"text","text":"thinking"}]}]}`)
			out, _ := ConvertInteractionsRequestToCodex(tc.model, payload, false)
			item := ojson.GetBytesNoCopy(out, "input.0")
			if got := item.Get("type").String(); got != "reasoning" {
				t.Fatalf("input.0.type = %q, want reasoning. Output: %s", got, string(out))
			}
			if got := item.Get("encrypted_content").String(); got != tc.sig {
				t.Fatalf("encrypted_content = %q, want signature verbatim. Output: %s", got, string(out))
			}
			if got := item.Get("summary.0.text").String(); got != "thinking" {
				t.Fatalf("summary.0.text = %q, want thinking. Output: %s", got, string(out))
			}
			if item.Get("content").Exists() {
				t.Fatalf("replay item must not carry content. Output: %s", string(out))
			}
		})
	}
}

func TestConvertInteractionsRequestToCodex_ThoughtSignatureTargetMismatch(t *testing.T) {
	metaSig := testInteractionsMetaSignature()
	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"thought","signature":"` + metaSig + `","content":[{"type":"text","text":"thinking"}],"id":"step_1"}]}`)

	// A foreign signature is never replayed and the thought step is dropped
	// entirely rather than sent as an unsigned reasoning item.
	out, _ := ConvertInteractionsRequestToCodex("gpt-5.4", payload, false)
	if got := len(ojson.GetBytesNoCopy(out, "input").Array()); got != 0 {
		t.Fatalf("input len = %d, want 0 (mismatched thought dropped). Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToCodex_DropsEmptyThoughtSteps(t *testing.T) {
	metaSig := testInteractionsMetaSignature()

	// A rejected signature with no text emits no item at all: a bare
	// reasoning item carries nothing replayable and is rejected upstream.
	out, _ := ConvertInteractionsRequestToCodex("gpt-5.4", []byte(`{"input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"thought","signature":"`+metaSig+`"}]}`), false)
	if got := len(ojson.GetBytesNoCopy(out, "input").Array()); got != 1 {
		t.Fatalf("input len = %d, want 1 (thought step dropped). Output: %s", got, string(out))
	}

	// A signatureless, textless thought step emits no item.
	out, _ = ConvertInteractionsRequestToCodex("muse-spark-1.3", []byte(`{"input":[{"type":"thought"}]}`), false)
	if got := len(ojson.GetBytesNoCopy(out, "input").Array()); got != 0 {
		t.Fatalf("input len = %d, want 0. Output: %s", got, string(out))
	}

	// A duplicate accepted signature with no text emits nothing the second
	// time either.
	out, _ = ConvertInteractionsRequestToCodex("muse-spark-1.3", []byte(`{"input":[{"type":"thought","signature":"`+metaSig+`"},{"type":"thought","signature":"`+metaSig+`"}]}`), false)
	if got := len(ojson.GetBytesNoCopy(out, "input").Array()); got != 1 {
		t.Fatalf("input len = %d, want 1 (duplicate without text dropped). Output: %s", got, string(out))
	}

	// A signatureless thought with text is dropped too, and the message/tool
	// items around it keep their order.
	out, _ = ConvertInteractionsRequestToCodex("muse-spark-1.3", []byte(`{"input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"thought","content":[{"type":"text","text":"thinking"}]},{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}}]}`), false)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 2 || items[0].Get("type").String() != "message" || items[1].Get("type").String() != "function_call" {
		t.Fatalf("input = %s, want [message, function_call] with the thought dropped", items)
	}
}

func TestConvertInteractionsRequestToCodex_ThoughtSignatureVariants(t *testing.T) {
	metaSig := testInteractionsMetaSignature()
	gptSig := testInteractionsGPTSignature()

	// A cache-prefixed signature normalizes to its native payload.
	out, _ := ConvertInteractionsRequestToCodex("gpt-5.4", []byte(`{"input":[{"type":"thought","signature":"gpt#`+gptSig+`"}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "input.0.encrypted_content").String(); got != gptSig {
		t.Fatalf("prefixed GPT signature should normalize to native payload. Output: %s", string(out))
	}

	// The snake_case thought_signature spelling is accepted too.
	out, _ = ConvertInteractionsRequestToCodex("muse-spark-1.3", []byte(`{"input":[{"type":"thought","thought_signature":"`+metaSig+`"}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "input.0.encrypted_content").String(); got != metaSig {
		t.Fatalf("thought_signature field should be accepted. Output: %s", string(out))
	}

	// An identical signature replays once; the duplicate thought is dropped.
	out, _ = ConvertInteractionsRequestToCodex("muse-spark-1.3", []byte(`{"input":[{"type":"thought","signature":"`+metaSig+`","content":[{"type":"text","text":"one"}]},{"type":"thought","signature":"`+metaSig+`","content":[{"type":"text","text":"two"}]}]}`), false)
	if got := len(ojson.GetBytesNoCopy(out, "input").Array()); got != 1 {
		t.Fatalf("input len = %d, want 1 (duplicate dropped). Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.encrypted_content").String(); got != metaSig {
		t.Fatalf("first thought should carry the signature. Output: %s", string(out))
	}
}

func TestConvertInteractionsRequestToCodex_IncludeEncryptedContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToCodex("codex-test", []byte(`{"input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "include.0").String(); got != "reasoning.encrypted_content" {
		t.Fatalf("include.0 = %q, want reasoning.encrypted_content. Output: %s", got, string(out))
	}

	out, _ = ConvertInteractionsRequestToCodex("codex-test", []byte(`{"input":"hi","include":["web_search_call.action.sources"]}`), false)
	include := ojson.GetBytesNoCopy(out, "include").Array()
	if len(include) != 2 || include[0].String() != "web_search_call.action.sources" || include[1].String() != "reasoning.encrypted_content" {
		t.Fatalf("include = %s, want sources + reasoning.encrypted_content. Output: %s", include, string(out))
	}

	out, _ = ConvertInteractionsRequestToCodex("codex-test", []byte(`{"input":"hi","include":["reasoning.encrypted_content"]}`), false)
	if include := ojson.GetBytesNoCopy(out, "include").Array(); len(include) != 1 {
		t.Fatalf("include = %s, want unchanged single entry. Output: %s", include, string(out))
	}
}

func findCodexInteractionsEventPayload(events [][]byte, eventType string) []byte {
	prefix := []byte("data:")
	for _, event := range events {
		eventName := codexInteractionsFrameEventName(event)
		for _, line := range bytes.Split(event, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, prefix) {
				continue
			}
			payload := bytes.TrimSpace(line[len(prefix):])
			if codexInteractionsEventName(eventName, payload) == eventType {
				return payload
			}
		}
	}
	return nil
}

func codexInteractionsEventNames(events [][]byte) []string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		eventName := codexInteractionsFrameEventName(event)
		for _, line := range bytes.Split(event, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(line[len("data:"):])
			if name := codexInteractionsEventName(eventName, payload); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

func codexInteractionsEventName(eventName string, payload []byte) string {
	if eventType := ojson.GetBytesNoCopy(payload, "event_type").String(); eventType != "" {
		return eventType
	}
	if eventType := ojson.GetBytesNoCopy(payload, "type").String(); eventType != "" {
		return eventType
	}
	return eventName
}

func codexInteractionsFrameEventName(event []byte) string {
	for _, line := range bytes.Split(event, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("event:")) {
			return strings.TrimSpace(string(line[len("event:"):]))
		}
	}
	return ""
}

func TestConvertCodexResponseToInteractions_RefusalStreamAndNonStream(t *testing.T) {
	const refusalText = "I'm sorry, but I can't help with that request."
	ctx := context.Background()

	t.Run("streamed_refusal_delta_no_duplicate", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":"I'm sorry, but I can't help with that request."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var combined strings.Builder
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToInteractions(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				combined.Write(out)
			}
		}
		got := combined.String()
		if count := strings.Count(got, refusalText); count != 1 {
			t.Fatalf("stream refusal count = %d, want 1:\n%s", count, got)
		}
	})

	t.Run("done_only_refusal_fallback", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var combined strings.Builder
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToInteractions(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				combined.Write(out)
			}
		}
		got := combined.String()
		if count := strings.Count(got, refusalText); count != 1 {
			t.Fatalf("done-only stream refusal count = %d, want 1:\n%s", count, got)
		}
	})

	t.Run("nonstream_refusal", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToInteractionsNonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "steps.0.content.0.text").String(); got != refusalText {
			t.Fatalf("nonstream text = %q, want %q; body=%s", got, refusalText, out)
		}
	})

	t.Run("empty_refusal_delta_does_not_suppress_done_fallback", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":""}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var combined strings.Builder
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToInteractions(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				combined.Write(out)
			}
		}
		got := combined.String()
		if count := strings.Count(got, refusalText); count != 1 {
			t.Fatalf("empty-delta fallback refusal count = %d, want 1:\n%s", count, got)
		}
	})

	t.Run("empty_refusal_field_falls_back_to_text", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"","text":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToInteractionsNonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "steps.0.content.0.text").String(); got != refusalText {
			t.Fatalf("nonstream fallback text = %q, want %q; body=%s", got, refusalText, out)
		}
	})
}

func TestConvertInteractionsRequestToCodex_ExcludesNamedBuiltins(t *testing.T) {
	t.Run("named mcp_server and client tool_search are not converted to Codex functions", func(t *testing.T) {
		payload := []byte(`{"input":"hi","tools":[{"type":"mcp_server","name":"my_mcp","url":"https://example.com/mcp"},{"type":"tool_search","execution":"client","name":"find_tools","description":"search tools","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}`)
		out, err := ConvertInteractionsRequestToCodex("codex-test", payload, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "tools").Exists() {
			t.Fatalf("named built-in tools must not leak into Codex tools: %s", string(out))
		}
		if ojson.GetBytesNoCopy(out, "tool_choice").Exists() {
			t.Fatalf("tool_choice must not default to auto when only unsupported built-in tools exist: %s", string(out))
		}
	})

	t.Run("whitelist referencing only excluded built-ins fails closed to none", func(t *testing.T) {
		payload := []byte(`{"input":"hi","tools":[{"type":"mcp_server","name":"my_mcp","url":"https://example.com/mcp"},{"type":"tool_search","execution":"client","name":"find_tools"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["my_mcp","find_tools"]}}}}`)
		out, err := ConvertInteractionsRequestToCodex("codex-test", payload, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != 1 || ojson.GetBytesNoCopy(out, "tools.0.name").String() != "lookup" {
			t.Fatalf("tools = %s, want only [lookup]", ojson.GetBytesNoCopy(out, "tools").Raw)
		}
		if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != `"none"` {
			t.Fatalf("tool_choice = %s, want none when whitelist only references excluded built-ins", got)
		}
	})

	t.Run("bare any fails closed when all tools are filtered out", func(t *testing.T) {
		cases := []struct {
			name       string
			payload    string
			wantChoice string
			wantTools  int64
		}{
			{
				name:       "only named mcp_server with any",
				payload:    `{"input":"hi","tools":[{"type":"mcp_server","name":"weather_service","url":"https://example.com/mcp"}],"generation_config":{"tool_choice":"any"}}`,
				wantChoice: `"none"`,
				wantTools:  0,
			},
			{
				name:       "only client tool_search with any",
				payload:    `{"input":"hi","tools":[{"type":"tool_search","execution":"client","name":"find_tools"}],"generation_config":{"tool_choice":"any"}}`,
				wantChoice: `"none"`,
				wantTools:  0,
			},
			{
				name:       "named mcp_server plus valid function with any stays required",
				payload:    `{"input":"hi","tools":[{"type":"mcp_server","name":"weather_service","url":"https://example.com/mcp"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":"any"}}`,
				wantChoice: `"required"`,
				wantTools:  1,
			},
			{
				name:       "no tools with any keeps existing required behavior",
				payload:    `{"input":"hi","generation_config":{"tool_choice":"any"}}`,
				wantChoice: `"required"`,
				wantTools:  0,
			},
			{
				name:       "unnamed server tool_search stays hosted",
				payload:    `{"input":"hi","tools":[{"type":"tool_search","execution":"server"}],"generation_config":{"tool_choice":"any"}}`,
				wantChoice: `"required"`,
				wantTools:  1,
			},
			{
				name:       "whitelist mixing excluded builtin and valid function keeps only valid function",
				payload:    `{"input":"hi","tools":[{"type":"mcp_server","name":"my_mcp","url":"https://example.com/mcp"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["my_mcp","lookup"]}}}}`,
				wantChoice: `{"type":"function","name":"lookup"}`,
				wantTools:  1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := ConvertInteractionsRequestToCodex("codex-test", []byte(tc.payload), false)
				if err != nil {
					t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != tc.wantTools {
					t.Fatalf("tools len = %d, want %d. Output: %s", got, tc.wantTools, string(out))
				}
				if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantChoice {
					t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantChoice, string(out))
				}
			})
		}
	})
}

func TestConvertInteractionsRequestToCodex_OfficialToolChoice(t *testing.T) {
	cases := []struct {
		name       string
		payload    string
		wantChoice string
	}{
		{
			name:       "any maps to required",
			payload:    `{"input":"hi","generation_config":{"tool_choice":"any"}}`,
			wantChoice: `"required"`,
		},
		{
			name:       "validated degrades to auto",
			payload:    `{"input":"hi","generation_config":{"tool_choice":"validated"}}`,
			wantChoice: `"auto"`,
		},
		{
			name:       "single any maps to Responses function choice",
			payload:    `{"input":"hi","generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["lookup"]}}}}`,
			wantChoice: `{"type":"function","name":"lookup"}`,
		},
		{
			name:       "single auto maps to allowed_tools auto",
			payload:    `{"input":"hi","generation_config":{"tool_choice":{"allowed_tools":{"mode":"auto","tools":["lookup"]}}}}`,
			wantChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`,
		},
		{
			name:       "top-level multi any maps to allowed_tools required",
			payload:    `{"input":"hi","tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}],"tool_choice":{"allowed_tools":{"mode":"any","tools":["a","b"]}}}`,
			wantChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertInteractionsRequestToCodex("codex-test", []byte(tc.payload), false)
			if err != nil {
				t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantChoice {
				t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantChoice, string(out))
			}
		})
	}

	t.Run("long mcp tool name is shortened consistently in tools and tool_choice", func(t *testing.T) {
		longName := "mcp__very_long_server_namespace_prefix_exceeding_sixty_four_bytes__run_action"
		wantName := shortenCodexToolNameIfNeeded(longName)
		payload := []byte(`{"input":"hi","tools":[{"type":"function","name":"` + longName + `","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["` + longName + `"]}}}}`)
		out, err := ConvertInteractionsRequestToCodex("codex-test", payload, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != wantName {
			t.Fatalf("tool_choice.name = %q, want %q. Output: %s", got, wantName, string(out))
		}
	})

	t.Run("native hosted tool types are preserved instead of wrapped as functions", func(t *testing.T) {
		// Direct hosted-tool choice
		payloadDirect := []byte(`{"input":"hi","tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`)
		outDirect, err := ConvertInteractionsRequestToCodex("codex-test", payloadDirect, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(outDirect, "tool_choice").Raw; got != `{"type":"web_search"}` {
			t.Fatalf("direct hosted tool_choice = %s, want web_search selector. Output: %s", got, string(outDirect))
		}

		// allowed_tools with hosted tool (required single -> direct hosted choice)
		payloadAllowedSingle := []byte(`{"input":"hi","tools":[{"type":"web_search"}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}}`)
		outAllowedSingle, err := ConvertInteractionsRequestToCodex("codex-test", payloadAllowedSingle, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(outAllowedSingle, "tool_choice").Raw; got != `{"type":"web_search"}` {
			t.Fatalf("allowed single hosted tool_choice = %s, want web_search selector. Output: %s", got, string(outAllowedSingle))
		}

		// allowed_tools mixing hosted tool + declared function preserves BOTH tools and tool_choice
		payloadMixed := []byte(`{"input":"hi","tools":[{"type":"web_search","search_context_size":"low"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"auto","tools":["web_search","lookup"]}}}}`)
		outMixed, err := ConvertInteractionsRequestToCodex("codex-test", payloadMixed, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		toolsArr := ojson.GetBytesNoCopy(outMixed, "tools").Array()
		if len(toolsArr) != 2 || toolsArr[0].Get("type").String() != "web_search" || toolsArr[0].Get("search_context_size").String() != "low" || toolsArr[1].Get("type").String() != "function" || toolsArr[1].Get("name").String() != "lookup" {
			t.Fatalf("mixed hosted+function tools = %s, want [web_search, lookup]", ojson.GetBytesNoCopy(outMixed, "tools").Raw)
		}
		wantMixed := `{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"},{"type":"function","name":"lookup"}]}`
		if got := ojson.GetBytesNoCopy(outMixed, "tool_choice").Raw; got != wantMixed {
			t.Fatalf("mixed hosted+function tool_choice = %s, want %s. Output: %s", got, wantMixed, string(outMixed))
		}

		// Google-only Interactions built-in (google_search) mixed with function must not leak into Codex tools or tool_choice
		payloadGoogleMixed := []byte(`{"input":"hi","tools":[{"type":"google_search"},{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
		outGoogleMixed, err := ConvertInteractionsRequestToCodex("codex-test", payloadGoogleMixed, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		googleTools := ojson.GetBytesNoCopy(outGoogleMixed, "tools").Array()
		if len(googleTools) != 1 || googleTools[0].Get("type").String() != "function" || googleTools[0].Get("name").String() != "lookup" {
			t.Fatalf("google_search leaked into Codex tools = %s, want only [lookup]", ojson.GetBytesNoCopy(outGoogleMixed, "tools").Raw)
		}

		// Whitelist referencing only Google-only built-in fails closed to none in Codex
		payloadGoogleOnlyChoice := []byte(`{"input":"hi","tools":[{"type":"google_search"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"auto","tools":["google_search"]}}}}`)
		outGoogleOnlyChoice, err := ConvertInteractionsRequestToCodex("codex-test", payloadGoogleOnlyChoice, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(outGoogleOnlyChoice, "tool_choice").Raw; got != `"none"` {
			t.Fatalf("google_search-only whitelist tool_choice = %s, want none. Output: %s", got, string(outGoogleOnlyChoice))
		}

		// Pure Google-only built-in declaration without tool_choice must not fall back to raw tools
		payloadGoogleOnlyNoChoice := []byte(`{"input":"Search today's news","tools":[{"type":"google_search"}]}`)
		outGoogleOnlyNoChoice, err := ConvertInteractionsRequestToCodex("codex-test", payloadGoogleOnlyNoChoice, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if ojson.GetBytesNoCopy(outGoogleOnlyNoChoice, "tools").Exists() {
			t.Fatalf("pure google_search declaration must not leak into Codex tools: %s", string(outGoogleOnlyNoChoice))
		}

		// Pure Google-only built-in declaration with allowed_tools must omit tools and fail closed to none
		payloadGoogleOnlyWithChoice := []byte(`{"input":"Search today's news","tools":[{"type":"google_search"}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["google_search"]}}}}`)
		outGoogleOnlyWithChoice, err := ConvertInteractionsRequestToCodex("codex-test", payloadGoogleOnlyWithChoice, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if ojson.GetBytesNoCopy(outGoogleOnlyWithChoice, "tools").Exists() {
			t.Fatalf("pure google_search declaration with whitelist must not leak into Codex tools: %s", string(outGoogleOnlyWithChoice))
		}
		if got := ojson.GetBytesNoCopy(outGoogleOnlyWithChoice, "tool_choice").Raw; got != `"none"` {
			t.Fatalf("pure google_search whitelist tool_choice = %s, want none. Output: %s", got, string(outGoogleOnlyWithChoice))
		}

		// Google FileSearch (file_search_store_names) must NOT be passed through to Codex, while OpenAI FileSearch (vector_store_ids) IS preserved.
		payloadGoogleFS := []byte(`{"input":"find doc","tools":[{"type":"file_search","file_search_store_names":["fileSearchStores/s1"]},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["file_search"]}}}}`)
		outGoogleFS, err := ConvertInteractionsRequestToCodex("codex-test", payloadGoogleFS, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		fsTools := ojson.GetBytesNoCopy(outGoogleFS, "tools").Array()
		if len(fsTools) != 1 || fsTools[0].Get("name").String() != "lookup" {
			t.Fatalf("Google file_search leaked into Codex tools = %s, want only [lookup]", ojson.GetBytesNoCopy(outGoogleFS, "tools").Raw)
		}
		if got := ojson.GetBytesNoCopy(outGoogleFS, "tool_choice").Raw; got != `"none"` {
			t.Fatalf("Google file_search whitelist tool_choice = %s, want none. Output: %s", got, string(outGoogleFS))
		}

		payloadOpenAIFS := []byte(`{"input":"find doc","tools":[{"type":"file_search","vector_store_ids":["vs_123"]}],"tool_choice":{"type":"file_search"}}`)
		outOpenAIFS, err := ConvertInteractionsRequestToCodex("codex-test", payloadOpenAIFS, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
		}
		if ojson.GetBytesNoCopy(outOpenAIFS, "tools.0.type").String() != "file_search" || ojson.GetBytesNoCopy(outOpenAIFS, "tools.0.vector_store_ids.0").String() != "vs_123" {
			t.Fatalf("OpenAI file_search was not preserved: %s", string(outOpenAIFS))
		}
		if got := ojson.GetBytesNoCopy(outOpenAIFS, "tool_choice").Raw; got != `{"type":"file_search"}` {
			t.Fatalf("OpenAI file_search tool_choice = %s, want file_search selector", got)
		}
	})

	t.Run("generation_config.tool_choice takes precedence over top-level fallback", func(t *testing.T) {
		cases := []struct {
			name       string
			payload    string
			wantChoice string
		}{
			{
				name:       "generation_config.tool_choice beats top-level tool_choice",
				payload:    `{"input":"hi","generation_config":{"tool_choice":"none"},"tool_choice":"any","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`,
				wantChoice: `"none"`,
			},
			{
				name:       "generation_config.toolChoice camelCase honored over top-level",
				payload:    `{"input":"hi","generation_config":{"toolChoice":"none"},"tool_choice":"any","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`,
				wantChoice: `"none"`,
			},
			{
				name:       "generationConfig.tool_choice honored over top-level",
				payload:    `{"input":"hi","generationConfig":{"tool_choice":"validated"},"tool_choice":"any","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`,
				wantChoice: `"auto"`,
			},
			{
				name:       "top-level tool_choice remains fallback when generation_config omits it",
				payload:    `{"input":"hi","generation_config":{"max_output_tokens":16},"tool_choice":"any","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`,
				wantChoice: `"required"`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := ConvertInteractionsRequestToCodex("codex-test", []byte(tc.payload), false)
				if err != nil {
					t.Fatalf("ConvertInteractionsRequestToCodex error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantChoice {
					t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantChoice, string(out))
				}
			})
		}
	})
}
