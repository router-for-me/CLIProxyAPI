package builtin_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

func TestNewResponsesRegistry_RegistersStandardPairsAndStaysIsolated(t *testing.T) {
	reg := builtin.NewResponsesRegistry()

	for _, source := range []sdktranslator.Format{sdktranslator.FormatClaude, sdktranslator.FormatOpenAI} {
		if !reg.HasRequestTransformer(source, sdktranslator.FormatOpenAIResponse) {
			t.Fatalf("expected request transformer for %s -> %s", source, sdktranslator.FormatOpenAIResponse)
		}
		if !reg.HasStreamResponseTransformer(source, sdktranslator.FormatOpenAIResponse) {
			t.Fatalf("expected stream response transformer for %s -> %s", source, sdktranslator.FormatOpenAIResponse)
		}
		if !reg.HasNonStreamResponseTransformer(source, sdktranslator.FormatOpenAIResponse) {
			t.Fatalf("expected non-stream response transformer for %s -> %s", source, sdktranslator.FormatOpenAIResponse)
		}
	}

	if !reg.HasTokenCountTransformer(sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude) {
		t.Fatalf("expected token count transformer for %s -> %s", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude)
	}
	tokenOut := reg.TranslateTokenCount(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, 42, nil)
	if got := ojson.GetBytesNoCopy(tokenOut, "input_tokens").Int(); got != 42 {
		t.Fatalf("expected input_tokens=42, got %d (%s)", got, tokenOut)
	}

	defaultReg := builtin.Registry()
	for _, source := range []sdktranslator.Format{sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, sdktranslator.FormatGemini} {
		if defaultReg.HasRequestTransformer(source, sdktranslator.FormatOpenAIResponse) ||
			defaultReg.HasStreamResponseTransformer(source, sdktranslator.FormatOpenAIResponse) ||
			defaultReg.HasNonStreamResponseTransformer(source, sdktranslator.FormatOpenAIResponse) ||
			defaultReg.HasTokenCountTransformer(sdktranslator.FormatOpenAIResponse, source) {
			t.Fatalf("default registry unexpectedly advertised %s -> %s", source, sdktranslator.FormatOpenAIResponse)
		}
	}

	other := builtin.NewResponsesRegistry()
	reg.Unregister(sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse)
	if reg.HasRequestTransformer(sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse) {
		t.Fatal("expected unregister to remove route from first registry")
	}
	if !other.HasRequestTransformer(sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse) {
		t.Fatal("expected NewResponsesRegistry instances to be independent")
	}
}

func TestNewResponsesRegistry_ClaudeToResponsesWithoutCodexDefaults(t *testing.T) {
	reg := builtin.NewResponsesRegistry()
	input := []byte(`{
		"model": "gpt-5.4",
		"max_tokens": 256,
		"temperature": 0.4,
		"top_p": 0.9,
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"name": "lookup",
				"description": "optional args",
				"input_schema": {"type": "object", "properties": {"q": {"type": "string"}}}
			},
			{
				"name": "strict_tool",
				"description": "strict args",
				"strict": true,
				"input_schema": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]}
			}
		]
	}`)

	env := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatClaude,
		Model:  "gpt-5.4",
		Body:   input,
		Stream: false,
	})
	if env.Err != nil {
		t.Fatalf("TranslateRequestEnvelope returned error: %v", env.Err)
	}

	out := ojson.ParseBytes(env.Body)
	if out.Get("model").String() != "gpt-5.4" {
		t.Fatalf("model = %q, want gpt-5.4", out.Get("model").String())
	}
	if out.Get("stream").Type != ojson.False {
		t.Fatalf("stream = %s, want false", out.Get("stream").Raw)
	}
	if out.Get("store").Exists() {
		t.Fatalf("store should not be forced, got %s", out.Get("store").Raw)
	}
	if out.Get("include").Exists() {
		t.Fatalf("include should not be forced, got %s", out.Get("include").Raw)
	}
	if out.Get("temperature").Float() != 0.4 {
		t.Fatalf("temperature = %s, want 0.4", out.Get("temperature").Raw)
	}
	if out.Get("top_p").Float() != 0.9 {
		t.Fatalf("top_p = %s, want 0.9", out.Get("top_p").Raw)
	}
	if out.Get("max_output_tokens").Int() != 256 {
		t.Fatalf("max_output_tokens = %s, want 256", out.Get("max_output_tokens").Raw)
	}
	if out.Get("tools.0.strict").Type != ojson.False {
		t.Fatalf("tools.0.strict = %s, want false when omitted", out.Get("tools.0.strict").Raw)
	}
	if out.Get("tools.1.strict").Type != ojson.True {
		t.Fatalf("tools.1.strict = %s, want true when explicitly set", out.Get("tools.1.strict").Raw)
	}

	streamEnv := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatClaude,
		Model:  "gpt-5.4",
		Body:   input,
		Stream: true,
	})
	if streamEnv.Err != nil {
		t.Fatalf("streaming TranslateRequestEnvelope returned error: %v", streamEnv.Err)
	}
	if ojson.GetBytesNoCopy(streamEnv.Body, "stream").Type != ojson.True {
		t.Fatalf("streaming request stream = %s, want true", ojson.GetBytesNoCopy(streamEnv.Body, "stream").Raw)
	}

	// Verify existing Claude -> Codex behavior on builtin.Registry() is untouched.
	codexEnv := builtin.Registry().TranslateRequestEnvelope(context.Background(), sdktranslator.FormatClaude, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatClaude,
		Model:  "gpt-5.4",
		Body:   input,
		Stream: false,
	})
	if codexEnv.Err != nil {
		t.Fatalf("codex TranslateRequestEnvelope returned error: %v", codexEnv.Err)
	}
	codexOut := ojson.ParseBytes(codexEnv.Body)
	if codexOut.Get("stream").Type != ojson.True || codexOut.Get("store").Type != ojson.False || !codexOut.Get("include").Exists() {
		t.Fatalf("codex defaults changed unexpectedly: %s", codexEnv.Body)
	}
	if codexOut.Get("temperature").Exists() || codexOut.Get("top_p").Exists() || codexOut.Get("tools.1.strict").Type != ojson.False {
		t.Fatalf("codex overrides changed unexpectedly: %s", codexEnv.Body)
	}
}

func TestNewResponsesRegistry_OpenAIChatToResponsesWithoutCodexDefaults(t *testing.T) {
	reg := builtin.NewResponsesRegistry()
	input := []byte(`{
		"model": "gpt-5.4",
		"temperature": 0.3,
		"top_p": 0.85,
		"store": true,
		"parallel_tool_calls": false,
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "lookup",
					"parameters": {"type": "object", "properties": {"q": {"type": "string"}}}
				}
			},
			{
				"type": "function",
				"function": {
					"name": "strict_tool",
					"strict": true,
					"parameters": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]}
				}
			}
		]
	}`)

	env := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatOpenAI,
		Model:  "gpt-5.4",
		Body:   input,
		Stream: false,
	})
	if env.Err != nil {
		t.Fatalf("TranslateRequestEnvelope returned error: %v", env.Err)
	}

	out := ojson.ParseBytes(env.Body)
	if out.Get("stream").Type != ojson.False {
		t.Fatalf("stream = %s, want false", out.Get("stream").Raw)
	}
	if out.Get("temperature").Float() != 0.3 {
		t.Fatalf("temperature = %s, want 0.3", out.Get("temperature").Raw)
	}
	if out.Get("top_p").Float() != 0.85 {
		t.Fatalf("top_p = %s, want 0.85", out.Get("top_p").Raw)
	}
	if out.Get("store").Type != ojson.True {
		t.Fatalf("store = %s, want true", out.Get("store").Raw)
	}
	if out.Get("parallel_tool_calls").Type != ojson.False {
		t.Fatalf("parallel_tool_calls = %s, want false", out.Get("parallel_tool_calls").Raw)
	}
	if out.Get("include").Exists() {
		t.Fatalf("include should not be forced, got %s", out.Get("include").Raw)
	}
	if out.Get("reasoning").Exists() {
		t.Fatalf("reasoning should not be forced, got %s", out.Get("reasoning").Raw)
	}
	if out.Get("tools.0.strict").Type != ojson.False {
		t.Fatalf("tools.0.strict = %s, want false when omitted", out.Get("tools.0.strict").Raw)
	}
	if out.Get("tools.1.strict").Type != ojson.True {
		t.Fatalf("tools.1.strict = %s, want true when explicitly set", out.Get("tools.1.strict").Raw)
	}

	// Verify existing OpenAI Chat -> Codex behavior on builtin.Registry() is untouched.
	codexEnv := builtin.Registry().TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatOpenAI,
		Model:  "gpt-5.4",
		Body:   input,
		Stream: false,
	})
	if codexEnv.Err != nil {
		t.Fatalf("codex TranslateRequestEnvelope returned error: %v", codexEnv.Err)
	}
	codexOut := ojson.ParseBytes(codexEnv.Body)
	if codexOut.Get("store").Type != ojson.False || !codexOut.Get("include").Exists() || codexOut.Get("reasoning.effort").String() != "medium" {
		t.Fatalf("codex defaults changed unexpectedly: %s", codexEnv.Body)
	}
}

func TestNewResponsesRegistry_ResponseTranslation(t *testing.T) {
	reg := builtin.NewResponsesRegistry()
	ctx := context.Background()

	flatCompleted := []byte(`{
		"id": "resp_1",
		"object": "response",
		"status": "completed",
		"model": "gpt-5.4",
		"output": [
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "hello"}]
			}
		],
		"usage": {"input_tokens": 11, "output_tokens": 7}
	}`)
	wrappedCompleted := append([]byte(`{"type":"response.completed","response":`), append(flatCompleted, '}')...)

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "flat_responses_object", raw: flatCompleted},
		{name: "wrapped_terminal_event", raw: wrappedCompleted},
	} {
		t.Run("nonstream_claude_"+tc.name, func(t *testing.T) {
			var state any
			out := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "gpt-5.4", nil, nil, tc.raw, &state)
			parsed := ojson.ParseBytes(out)
			if parsed.Get("type").String() != "message" || parsed.Get("content.0.text").String() != "hello" {
				t.Fatalf("unexpected Claude non-stream output: %s", out)
			}
			if parsed.Get("usage.input_tokens").Int() != 11 || parsed.Get("usage.output_tokens").Int() != 7 {
				t.Fatalf("unexpected Claude usage: %s", out)
			}
		})

		t.Run("nonstream_openai_"+tc.name, func(t *testing.T) {
			var state any
			out := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "gpt-5.4", nil, nil, tc.raw, &state)
			parsed := ojson.ParseBytes(out)
			if parsed.Get("object").String() != "chat.completion" || parsed.Get("choices.0.message.content").String() != "hello" {
				t.Fatalf("unexpected OpenAI non-stream output: %s", out)
			}
			if parsed.Get("usage.prompt_tokens").Int() != 11 || parsed.Get("usage.completion_tokens").Int() != 7 {
				t.Fatalf("unexpected OpenAI usage: %s", out)
			}
		})
	}

	sseLines := [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"resp_stream","model":"gpt-5.4"}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"hello"}`),
		[]byte(`data: {"type":"response.completed","response":{"id":"resp_stream","model":"gpt-5.4","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}`),
	}

	t.Run("stream_claude", func(t *testing.T) {
		var state any
		var joined []byte
		for _, line := range sseLines {
			chunks := reg.TranslateStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "gpt-5.4", nil, nil, line, &state)
			for _, chunk := range chunks {
				joined = append(joined, chunk...)
			}
		}
		if !bytes.Contains(joined, []byte("event: message_start")) || !bytes.Contains(joined, []byte(`"text":"hello"`)) || !bytes.Contains(joined, []byte("event: message_stop")) {
			t.Fatalf("unexpected Claude stream output: %s", joined)
		}
	})

	t.Run("stream_openai", func(t *testing.T) {
		var state any
		var joined []byte
		for _, line := range sseLines {
			chunks := reg.TranslateStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "gpt-5.4", nil, nil, line, &state)
			for _, chunk := range chunks {
				joined = append(joined, chunk...)
			}
		}
		if !bytes.Contains(joined, []byte("chat.completion.chunk")) || !bytes.Contains(joined, []byte(`"content":"hello"`)) {
			t.Fatalf("unexpected OpenAI stream output: %s", joined)
		}
	})

	flatIncomplete := []byte(`{
		"id": "resp_inc",
		"object": "response",
		"status": "incomplete",
		"incomplete_details": {"reason": "max_output_tokens"},
		"model": "gpt-5.4",
		"output": [
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "partial"}]
			}
		],
		"usage": {"input_tokens": 3, "output_tokens": 4}
	}`)

	t.Run("nonstream_incomplete", func(t *testing.T) {
		var claudeState, openaiState any
		claudeOut := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "gpt-5.4", nil, nil, flatIncomplete, &claudeState)
		if ojson.GetBytesNoCopy(claudeOut, "stop_reason").String() != "max_tokens" {
			t.Fatalf("unexpected Claude incomplete output: %s", claudeOut)
		}
		openaiOut := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "gpt-5.4", nil, nil, flatIncomplete, &openaiState)
		if ojson.GetBytesNoCopy(openaiOut, "choices.0.finish_reason").String() != "length" {
			t.Fatalf("unexpected OpenAI incomplete output: %s", openaiOut)
		}
	})

	t.Run("nonstream_unrecognized_returns_empty", func(t *testing.T) {
		var claudeState, openaiState any
		if out := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "gpt-5.4", nil, nil, []byte(`{"status":"in_progress"}`), &claudeState); len(out) != 0 {
			t.Fatalf("expected empty Claude output for in_progress response, got %s", out)
		}
		if out := reg.TranslateNonStream(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "gpt-5.4", nil, nil, []byte(`{"status":"in_progress"}`), &openaiState); len(out) != 0 {
			t.Fatalf("expected empty OpenAI output for in_progress response, got %s", out)
		}
	})

	t.Run("pipeline_integration", func(t *testing.T) {
		p := sdktranslator.NewPipeline(builtin.NewResponsesRegistry())
		out, errTranslate := p.TranslateRequest(ctx, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatClaude,
			Model:  "gpt-5.4",
			Body:   []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"ping"}]}`),
			Stream: false,
		})
		if errTranslate != nil {
			t.Fatalf("pipeline TranslateRequest returned error: %v", errTranslate)
		}
		if !ojson.GetBytesNoCopy(out.Body, "input.0").Exists() || ojson.GetBytesNoCopy(out.Body, "stream").Type != ojson.False {
			t.Fatalf("unexpected pipeline output: %s", out.Body)
		}
	})
}
