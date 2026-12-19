package responses

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func makeSystemAndInputImageResponsesPayloadForBench(imageBytes int) []byte {
	var builder strings.Builder
	builder.Grow(imageBytes + 512)
	builder.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"system","content":[{"type":"input_text","text":"Be concise."}]},{"type":"function_call","call_id":"call_1","name":"ping","arguments":""},{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	builder.WriteString(strings.Repeat("A", imageBytes))
	builder.WriteString(`"}]}]}`)
	return []byte(builder.String())
}

func TestConvertOpenAIResponsesRequestToCodexLargeImageAllocations(t *testing.T) {
	t.Run("already normalized 8MiB avoids input copy", func(t *testing.T) {
		inputJSON := makeNormalizedResponsesRequestForBenchmark(8 << 20)
		out, errConv := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", inputJSON, true)
		if errConv != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToCodex: %v", errConv)
		}
		if &out[0] != &inputJSON[0] {
			t.Fatal("normalized payload should reuse original slice")
		}
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				got, errBench := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", inputJSON, true)
				if errBench != nil || len(got) != len(inputJSON) {
					b.Fatalf("convert failed: len=%d err=%v", len(got), errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > 64<<10 {
			t.Fatalf("normalized 8 MiB conversion allocated %d B/op, want <= %d", res.AllocedBytesPerOp(), 64<<10)
		}
	})

	t.Run("system role and empty function arguments with 8MiB input_image", func(t *testing.T) {
		inputJSON := makeSystemAndInputImageResponsesPayloadForBench(8 << 20)
		out, errConv := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", inputJSON, true)
		if errConv != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToCodex: %v", errConv)
		}
		if got := ojson.GetBytesNoCopy(out, "input.0.role").String(); got != "developer" {
			t.Fatalf("input.0.role = %q, want developer", got)
		}
		if got := ojson.GetBytesNoCopy(out, "input.1.arguments").String(); got != "{}" {
			t.Fatalf("input.1.arguments = %q, want {}", got)
		}
		if gotLen := len(ojson.GetBytesNoCopy(out, "input.2.content.0.image_url").String()); gotLen != len("data:image/png;base64,")+(8<<20) {
			t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+(8<<20))
		}

		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				got, errBench := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", inputJSON, true)
				if errBench != nil || len(got) == 0 {
					b.Fatalf("convert failed: err=%v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > 12<<20 {
			t.Fatalf("system + 8 MiB input_image conversion allocated %d B/op, want <= %d", res.AllocedBytesPerOp(), 12<<20)
		}
	})

	t.Run("mixed plain and unicode-escaped prompt_cache_breakpoint are both stripped", func(t *testing.T) {
		payload := []byte(`{"model":"gpt-5.4","instructions":"sys","stream":true,"store":false,"input":[{"type":"message","role":"user","prompt_cache_breakpoint":true,"content":[{"type":"input_text","text":"a"}]},{"type":"message","role":"user","prompt_cache_\u0062reakpoint":true,"content":[{"type":"input_text","text":"b","prompt_cache_\u0062reakpoint":true}]}]}`)
		out, errConv := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", payload, true)
		if errConv != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToCodex: %v", errConv)
		}
		if ojson.GetBytesNoCopy(out, "input.0.prompt_cache_breakpoint").Exists() {
			t.Fatalf("expected plain prompt_cache_breakpoint to be stripped, got: %s", out)
		}
		if ojson.GetBytesNoCopy(out, "input.1.prompt_cache_breakpoint").Exists() {
			t.Fatalf("expected unicode-escaped item prompt_cache_breakpoint to be stripped, got: %s", out)
		}
		if ojson.GetBytesNoCopy(out, "input.1.content.0.prompt_cache_breakpoint").Exists() {
			t.Fatalf("expected unicode-escaped content prompt_cache_breakpoint to be stripped, got: %s", out)
		}
	})
}

func BenchmarkConvertOpenAIResponsesRequestToCodexSystemAndInputImage(b *testing.B) {
	inputJSON := makeSystemAndInputImageResponsesPayloadForBench(8 << 20)
	b.ReportAllocs()
	b.SetBytes(int64(len(inputJSON)))
	b.ResetTimer()
	var output []byte
	for i := 0; i < b.N; i++ {
		output, _ = ConvertOpenAIResponsesRequestToCodex("gpt-5.4", inputJSON, true)
	}
	benchmarkConvertNormalizedOutput = output
}
