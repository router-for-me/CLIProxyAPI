package gemini

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestRestoreUsageMetadata(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected string
	}{
		{
			name:     "cpaUsageMetadata renamed to usageMetadata",
			input:    []byte(`{"modelVersion":"gemini-3-pro","cpaUsageMetadata":{"promptTokenCount":100,"candidatesTokenCount":200}}`),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":200}}`,
		},
		{
			name:     "no cpaUsageMetadata unchanged",
			input:    []byte(`{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
		{
			name:     "empty input",
			input:    []byte(`{}`),
			expected: `{}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDoc(tt.input)
			restoreUsageMetadata(doc, "")
			result := doc.Bytes()
			if string(result) != tt.expected {
				t.Errorf("restoreUsageMetadata() = %s, want %s", string(result), tt.expected)
			}
		})
	}
}

func TestConvertAntigravityResponseToGeminiNonStream(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected string
	}{
		{
			name:     "cpaUsageMetadata restored in response",
			input:    []byte(`{"response":{"modelVersion":"gemini-3-pro","cpaUsageMetadata":{"promptTokenCount":100}}}`),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
		{
			name:     "usageMetadata preserved",
			input:    []byte(`{"response":{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}}`),
			expected: `{"modelVersion":"gemini-3-pro","usageMetadata":{"promptTokenCount":100}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConvertAntigravityResponseToGeminiNonStream(context.Background(), "", nil, nil, tt.input, nil)
			if string(result) != tt.expected {
				t.Errorf("ConvertAntigravityResponseToGeminiNonStream() = %s, want %s", string(result), tt.expected)
			}
		})
	}
}

func TestConvertAntigravityResponseToGeminiNonStreamRestoresDisambiguatedName(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	original := []byte(`{"tools":[{"functionDeclarations":[{"name":"` + first + `"},{"name":"` + second + `"}]}]}`)
	mapped := util.SanitizedFunctionNameMap(original)[second]
	raw := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + mapped + `","args":{}}}]}}]}}`)

	out := ConvertAntigravityResponseToGeminiNonStream(context.Background(), "", original, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.name").String(); got != second {
		t.Fatalf("functionCall.name = %q, want %q. Output: %s", got, second, out)
	}
}

func TestConvertAntigravityResponseToGeminiStream_SynthesizesFinishReasonOnDoneWhenOmitted(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	// Pure thinking chunk with 0 output tokens and NO finishReason (reproducing real upstream Antigravity logs)
	chunk1 := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Thinking..."}],"role":"model"}}],"usageMetadata":{"promptTokenCount":100,"totalTokenCount":150,"thoughtsTokenCount":50},"modelVersion":"gemini-3.7-flash","responseId":"resp-123"}}`)
	results1 := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, chunk1, &param)
	if len(results1) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(results1))
	}
	if fr := ojson.GetBytesNoCopy(results1[0], "candidates.0.finishReason").String(); fr != "" {
		t.Fatalf("chunk1 should not have finishReason yet, got %q", fr)
	}

	// Upstream finishes cleanly with [DONE]
	doneResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(doneResults) != 1 {
		t.Fatalf("expected synthetic terminal chunk on [DONE], got %d results", len(doneResults))
	}
	synthetic := doneResults[0]
	if fr := ojson.GetBytesNoCopy(synthetic, "candidates.0.finishReason").String(); fr != "STOP" {
		t.Fatalf("synthetic chunk finishReason = %q, want STOP", fr)
	}
	// Upstream terminal chunks always carry a model-role candidate with an empty
	// text part, so the synthetic chunk mirrors that shape for client compatibility.
	if role := ojson.GetBytesNoCopy(synthetic, "candidates.0.content.role").String(); role != "model" {
		t.Fatalf("synthetic chunk content role = %q, want model", role)
	}
	if parts := ojson.GetBytesNoCopy(synthetic, "candidates.0.content.parts"); parts.String() != `[{"text":""}]` {
		t.Fatalf("synthetic chunk parts = %s, want [{\"text\":\"\"}]", parts.Raw)
	}
	// The last real chunk carries usage, so the synthetic terminal chunk must keep it.
	if got := ojson.GetBytesNoCopy(synthetic, "usageMetadata.promptTokenCount").Int(); got != 100 {
		t.Fatalf("synthetic chunk promptTokenCount = %d, want 100", got)
	}
	if got := ojson.GetBytesNoCopy(synthetic, "usageMetadata.totalTokenCount").Int(); got != 150 {
		t.Fatalf("synthetic chunk totalTokenCount = %d, want 150", got)
	}
	if mv := ojson.GetBytesNoCopy(synthetic, "modelVersion").String(); mv != "gemini-3.7-flash" {
		t.Fatalf("synthetic chunk modelVersion = %q, want gemini-3.7-flash", mv)
	}
	if rid := ojson.GetBytesNoCopy(synthetic, "responseId").String(); rid != "resp-123" {
		t.Fatalf("synthetic chunk responseId = %q, want resp-123", rid)
	}

	// Repeated [DONE] should not emit another chunk
	dupResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(dupResults) != 0 {
		t.Fatalf("duplicate [DONE] should yield 0 results, got %d", len(dupResults))
	}
}

func TestConvertAntigravityResponseToGeminiStream_DoesNotDuplicateFinishReasonWhenPresent(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	// Chunk with explicit STOP finishReason
	chunk1 := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"Hello"}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash"}}`)
	results1 := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, chunk1, &param)
	if len(results1) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(results1))
	}
	if fr := ojson.GetBytesNoCopy(results1[0], "candidates.0.finishReason").String(); fr != "STOP" {
		t.Fatalf("chunk1 finishReason = %q, want STOP", fr)
	}

	// [DONE] should not emit a second chunk
	doneResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(doneResults) != 0 {
		t.Fatalf("expected 0 results on [DONE] when finishReason already observed, got %d", len(doneResults))
	}
}

func TestConvertAntigravityResponseToGeminiStream_CarriesFilteredUsageIntoSyntheticTerminal(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	// Real streams reach the translator after FilterSSEUsageMetadata, which renames
	// non-terminal usage to cpaUsageMetadata because finishReason is missing. The
	// filtered payload is inlined here so this package keeps no dependency on the
	// executor helpers; the executor tests cover the real filter end to end.
	filtered := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello"}],"role":"model"}}],"modelVersion":"gemini-3.7-flash","responseId":"resp-filtered","cpaUsageMetadata":{"promptTokenCount":42,"candidatesTokenCount":7,"totalTokenCount":49}}}`)
	results := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, filtered, &param)
	if len(results) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(results))
	}
	if got := ojson.GetBytesNoCopy(results[0], "usageMetadata.totalTokenCount").Int(); got != 49 {
		t.Fatalf("restored chunk totalTokenCount = %d, want 49", got)
	}

	doneResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(doneResults) != 1 {
		t.Fatalf("expected synthetic terminal chunk, got %d results", len(doneResults))
	}
	if fr := ojson.GetBytesNoCopy(doneResults[0], "candidates.0.finishReason").String(); fr != "STOP" {
		t.Fatalf("synthetic finishReason = %q, want STOP", fr)
	}
	if got := ojson.GetBytesNoCopy(doneResults[0], "usageMetadata.totalTokenCount").Int(); got != 49 {
		t.Fatalf("synthetic totalTokenCount = %d, want 49", got)
	}
	if got := ojson.GetBytesNoCopy(doneResults[0], "usageMetadata.candidatesTokenCount").Int(); got != 7 {
		t.Fatalf("synthetic candidatesTokenCount = %d, want 7", got)
	}
}

func TestConvertAntigravityResponseToGeminiStream_DoesNotFinalizeEmptyUpstreamStream(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	// A 200 response whose body carried no response chunk must not be reported as
	// a successful empty completion.
	doneResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(doneResults) != 0 {
		t.Fatalf("empty stream must not synthesize a terminal chunk, got %d results: %s", len(doneResults), doneResults[0])
	}
}

func TestConvertAntigravityResponseToGeminiStream_ResponseFreeEventDoesNotStartStream(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	// A JSON keepalive or malformed envelope carries no candidates and no usage,
	// so it must not make an otherwise empty stream look complete.
	for _, chunk := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"response":{}}`),
		[]byte(`{"response":{"candidates":[]}}`),
		[]byte(`{"response":{"candidates":[],"usageMetadata":{}}}`),
	} {
		ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	}
	doneResults := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(doneResults) != 0 {
		t.Fatalf("response-free events must not synthesize a terminal chunk, got %d results: %s", len(doneResults), doneResults[0])
	}
}

func TestGeminiStreamTerminalRequiresGeneratedOutput(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	for _, tt := range []struct {
		name     string
		response string
		wantStop bool
	}{
		{"signature only", `{"candidates":[{"content":{"parts":[{"thoughtSignature":"sig","text":""}]}}]}`, false},
		{"prompt tokens only", `{"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":0,"thoughtsTokenCount":0}}`, false},
		{"signature and filtered prompt usage", `{"candidates":[{"content":{"parts":[{"thoughtSignature":"sig","text":""}]}}],"cpaUsageMetadata":{"promptTokenCount":120}}`, false},
		{"thought tokens only", `{"usageMetadata":{"thoughtsTokenCount":2}}`, true},
		{"filtered candidate tokens only", `{"cpaUsageMetadata":{"candidatesTokenCount":1}}`, true},
		{"grounding only", `{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"title":"source"}}]}}]}`, true},
		{"snake grounding only", `{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}`, true},
		{"snake candidate tokens only", `{"usage_metadata":{"candidates_token_count":1}}`, true},
		{"null functionCall part only", `{"candidates":[{"content":{"parts":[{"text":"","functionCall":null}]}}]}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			ConvertAntigravityResponseToGemini(ctx, "", nil, nil, []byte(`{"response":`+tt.response+`}`), &param)
			tail := ConvertAntigravityResponseToGemini(ctx, "", nil, nil, []byte("[DONE]"), &param)
			if !tt.wantStop {
				if len(tail) != 0 {
					t.Fatalf("zero-output stream produced a terminal chunk: %s", tail)
				}
			} else if len(tail) != 1 || ojson.GetBytesNoCopy(tail[0], "candidates.0.finishReason").String() != "STOP" {
				t.Fatalf("expected a single STOP chunk, got %s", tail)
			}
		})
	}
}

func TestConvertAntigravityResponseToGeminiStream_SnakeCaseFinishReasonDoesNotSynthesizeStop(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	chunk := []byte(`{"response":{"candidates":[{"finish_reason":"MAX_TOKENS"}]}}`)
	emitted := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	if len(emitted) != 1 {
		t.Fatalf("expected 1 forwarded chunk, got %d", len(emitted))
	}
	if got := ojson.GetBytesNoCopy(emitted[0], "candidates.0.finish_reason").String(); got != "MAX_TOKENS" {
		t.Fatalf("forwarded finish_reason = %q, want MAX_TOKENS; payload=%s", got, emitted[0])
	}

	tail := ConvertAntigravityResponseToGemini(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(tail) != 0 {
		t.Fatalf("stream with snake_case finish_reason MAX_TOKENS must not synthesize contradictory STOP on [DONE], got %d chunk(s): %s", len(tail), tail[0])
	}
}

func TestGeminiStreamJSONArrayRestoresResponseFields(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "json")
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := first + "_logs"
	original := []byte(`{"tools":[{"functionDeclarations":[{"name":"` + first + `"},{"name":"` + second + `"}]}]}`)
	mapped := util.SanitizedFunctionNameMap(original)[second]
	raw := []byte(`[{},
		{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + mapped + `"}}]}}],"cpaUsageMetadata":{"promptTokenCount":120}}},
		{"response":{"candidates":[{"content":{"parts":[{"functionResponse":{"name":"` + mapped + `"}}]}}],"cpaUsageMetadata":{"promptTokenCount":121}}}]`)

	out := ConvertAntigravityResponseToGemini(ctx, "", original, nil, raw, nil)
	if len(out) != 1 {
		t.Fatalf("expected one array chunk, got %d", len(out))
	}
	items := ojson.ParseBytes(out[0]).Array()
	if len(items) != 2 {
		t.Fatalf("expected two responses, got %s", out[0])
	}
	for i, field := range []string{"functionCall", "functionResponse"} {
		if got := items[i].Get("candidates.0.content.parts.0." + field + ".name").String(); got != second {
			t.Errorf("response %d: %s.name = %q, want %q", i, field, got, second)
		}
		if items[i].Get("cpaUsageMetadata").Exists() || items[i].Get("usageMetadata.promptTokenCount").Int() != int64(120+i) {
			t.Errorf("response %d: usage metadata not restored: %s", i, items[i].Raw)
		}
	}
}

func TestConvertAntigravityResponseToGeminiNonStream_DefaultsEveryCandidate(t *testing.T) {
	input := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"}},{"content":{"parts":[{"text":"b"}],"role":"model"},"finishReason":"MAX_TOKENS"},{"content":{"parts":[{"text":"c"}],"role":"model"}}]}}`)
	out := ConvertAntigravityResponseToGeminiNonStream(context.Background(), "", nil, nil, input, nil)
	want := []string{"STOP", "MAX_TOKENS", "STOP"}
	for i, expected := range want {
		got := ojson.GetBytesNoCopy(out, fmt.Sprintf("candidates.%d.finishReason", i)).String()
		if got != expected {
			t.Fatalf("candidates.%d.finishReason = %q, want %q", i, got, expected)
		}
	}
}

func TestConvertAntigravityResponseToGeminiNonStream_DefaultsMissingFinishReason(t *testing.T) {
	input := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hi"}],"role":"model"}}]}}`)
	out := ConvertAntigravityResponseToGeminiNonStream(context.Background(), "", nil, nil, input, nil)
	if fr := ojson.GetBytesNoCopy(out, "candidates.0.finishReason").String(); fr != "STOP" {
		t.Fatalf("ConvertAntigravityResponseToGeminiNonStream finishReason = %q, want STOP", fr)
	}
}

func TestAntigravityGeminiResponseAllowsWhitespace(t *testing.T) {
	body := `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
	for _, separator := range []string{"", " ", "\n\t"} {
		t.Run(fmt.Sprintf("separator=%q", separator), func(t *testing.T) {
			raw := []byte(`{"response":` + separator + body + `}`)
			out := ConvertAntigravityResponseToGeminiNonStream(context.Background(), "", nil, nil, raw, nil)
			if !ojson.ValidBytes(out) || string(out) != body {
				t.Fatalf("incorrect response slice: %s", out)
			}
		})
	}
}

func TestConvertAntigravityResponseToGeminiStream_PinsToolNameMapPerStream(t *testing.T) {
	reqWithRenamedTool := []byte(`{"tools":[{"functionDeclarations":[{"name":"mcp/search"}]}]}`)
	reqWithoutRenamedTool := []byte(`{"tools":[{"functionDeclarations":[{"name":"plain_tool"}]}]}`)
	textChunk := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking"}]}}]}}`)
	toolCallChunk := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"mcp_search","args":{"q":"test"}}}]}}]}}`)

	t.Run("reuses_non_nil_map_across_chunks", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "")
		var param any
		_ = ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, textChunk, &param)
		out := ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.name").String(); got != "mcp/search" {
			t.Fatalf("restored tool name = %q, want %q", got, "mcp/search")
		}
	})

	t.Run("caches_nil_map_when_no_tool_renamed", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "")
		var param any
		_ = ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithoutRenamedTool, nil, textChunk, &param)
		out := ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.name").String(); got != "mcp_search" {
			t.Fatalf("tool name = %q, want %q (must not rebuild nil tool name map on later chunks)", got, "mcp_search")
		}
	})

	t.Run("alt_array_mode_pins_map_and_handles_nil_param", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "json")
		arrayTextChunk := []byte(`[{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}}]`)
		arrayToolChunk := []byte(`[{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"mcp_search","args":{}}}]}}]}}]`)

		var param any
		_ = ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithoutRenamedTool, nil, arrayTextChunk, &param)
		outCachedNil := ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, arrayToolChunk, &param)
		if len(outCachedNil) != 1 {
			t.Fatalf("expected 1 array output, got %d", len(outCachedNil))
		}
		if got := ojson.GetBytesNoCopy(outCachedNil[0], "0.candidates.0.content.parts.0.functionCall.name").String(); got != "mcp_search" {
			t.Fatalf("alt array cached nil map tool name = %q, want %q", got, "mcp_search")
		}

		outNilParam := ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, arrayToolChunk, nil)
		if len(outNilParam) != 1 {
			t.Fatalf("expected 1 array output with nil param, got %d", len(outNilParam))
		}
		if got := ojson.GetBytesNoCopy(outNilParam[0], "0.candidates.0.content.parts.0.functionCall.name").String(); got != "mcp/search" {
			t.Fatalf("alt array nil param tool name = %q, want %q", got, "mcp/search")
		}
	})

	t.Run("preserves_prepopulated_map", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "")
		var param any = &convertAntigravityGeminiParams{
			ToolNameMap: map[string]string{"mcp_search": "custom/search"},
		}
		out := ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.name").String(); got != "custom/search" {
			t.Fatalf("prepopulated tool name = %q, want %q", got, "custom/search")
		}
	})
}

func TestConvertAntigravityResponseToGeminiStream_ToolNameMapAllocationsBoundedPerStream(t *testing.T) {
	buildReq := func(count int, withRenamed bool) []byte {
		var b strings.Builder
		b.WriteString(`{"tools":[{"functionDeclarations":[`)
		for i := 0; i < count; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			if withRenamed && i == 0 {
				fmt.Fprintf(&b, `{"name":"mcp/tool_%02d"}`, i)
			} else {
				fmt.Fprintf(&b, `{"name":"tool_%02d"}`, i)
			}
		}
		b.WriteString(`]}]}`)
		return []byte(b.String())
	}

	const chunks = 100
	ctx := context.WithValue(context.Background(), "alt", "")
	chunk := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"delta"}]}}]}}`)

	runStream := func(origReq []byte) {
		var param any
		for i := 0; i < chunks; i++ {
			_ = ConvertAntigravityResponseToGemini(ctx, "gemini-2.5-pro", origReq, nil, chunk, &param)
		}
	}

	for _, tc := range []struct {
		name        string
		baselineReq []byte
		withRenamed bool
	}{
		{name: "no_renamed_tools", baselineReq: nil, withRenamed: false},
		{name: "with_renamed_tool", baselineReq: buildReq(1, true), withRenamed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baselineAllocs := testing.AllocsPerRun(5, func() { runStream(tc.baselineReq) })
			req := buildReq(32, tc.withRenamed)
			withToolsAllocs := testing.AllocsPerRun(5, func() { runStream(req) })
			extraAllocs := withToolsAllocs - baselineAllocs
			// Resolving the 32-tool map once adds ~50-60 allocs per stream;
			// rebuilding it per chunk over 100 chunks adds ~5,000+ allocs.
			if extraAllocs > 500 {
				t.Fatalf("extra allocs across %d chunks = %.0f (baseline=%.0f, withTools=%.0f), want <= 500", chunks, extraAllocs, baselineAllocs, withToolsAllocs)
			}
		})
	}
}
