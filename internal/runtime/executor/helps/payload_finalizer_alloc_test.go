package helps

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func makeLargePayloadForFinalizerTest(size int) []byte {
	prefix := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	suffix := []byte(`"}]}]}`)
	buf := make([]byte, 0, len(prefix)+size+len(suffix))
	buf = append(buf, prefix...)
	buf = append(buf, bytes.Repeat([]byte("A"), size)...)
	buf = append(buf, suffix...)
	return buf
}

func TestNewPayloadFinalizerSkipsSnapshotWithoutRules(t *testing.T) {
	largeOriginal := makeLargePayloadForFinalizerTest(8 << 20)
	cfg := &config.Config{}
	req := cliproxyexecutor.Request{Model: "gpt-5.4"}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Headers:      http.Header{"User-Agent": {"codex-cli/0.1"}},
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			fn := NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", largeOriginal, req, opts)
			if fn == nil {
				b.Fatal("expected non-nil finalizer")
			}
		}
	})
	if res.AllocedBytesPerOp() > 64<<10 {
		t.Fatalf("NewPayloadFinalizer without payload rules allocated %d B/op for 8 MiB original, want <= %d", res.AllocedBytesPerOp(), 64<<10)
	}

	t.Run("built-in edits and format callback still run without payload rules", func(t *testing.T) {
		var observedFormat string
		cfgNoRules := &config.Config{}
		cfgNoRules.DisableImageGeneration = config.DisableImageGenerationAll
		optsCB := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Headers:      http.Header{"User-Agent": {"codex-cli/0.1"}},
			Metadata: map[string]any{
				cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey: func(val string) {
					observedFormat = val
				},
			},
		}
		body := []byte(`{"model":"gpt-5.4","response_format":{"type":"json_object"},"tools":[{"type":"image_generation"},{"type":"function","function":{"name":"tool_search","parameters":{"type":"object","properties":{"limit":{"type":"number"}}}}}]}`)
		fn := NewPayloadFinalizer(cfgNoRules, "openai", "upstream", "openai", "", body, req, optsCB)
		doc := ojson.NewDoc(body)
		fn.FinalizeDoc(doc)
		out := doc.Bytes()
		if ojson.GetBytesNoCopy(out, "tools.#").Int() != 1 {
			t.Fatalf("expected image_generation tool to be stripped without payload rules, got: %s", out)
		}
		if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.properties.limit.type").String(); got != "integer" {
			t.Fatalf("expected Codex tool integer normalization without payload rules, got %q", got)
		}
		if observedFormat == "" {
			t.Fatalf("expected formatCallback to be invoked without payload rules")
		}
	})

	t.Run("configured rules keep isolated snapshot of original", func(t *testing.T) {
		cfgWithRules := &config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4"}},
					Params: map[string]any{"temperature": 0.2, "top_p": 0.9},
				}},
			},
		}
		original := []byte(`{"model":"gpt-5.4","temperature":0.7}`)
		fn := NewPayloadFinalizer(cfgWithRules, "codex", "gpt-5.4", "codex", "", original, req, opts)
		// Mutate caller buffer in place after constructing finalizer.
		copy(original, `{"model":"gpt-5.4","other_field":0.7}`)

		// Final doc intentionally omits temperature so the test verifies both
		// that a snapshot was taken (not falling back to doc) and that it was
		// isolated from caller mutation of original.
		doc := ojson.NewDoc([]byte(`{"model":"gpt-5.4"}`))
		ctx := WithPayloadFinalizer(context.Background(), fn)
		FinalizePayloadDoc(ctx, doc)
		out := doc.Bytes()
		if ojson.GetBytesNoCopy(out, "temperature").Exists() {
			t.Fatalf("expected default temperature not to be re-added when present in original snapshot, got body=%s", out)
		}
		if got := ojson.GetBytesNoCopy(out, "top_p").Float(); got != 0.9 {
			t.Fatalf("top_p = %v, want 0.9", got)
		}
	})
}

func BenchmarkNewPayloadFinalizerWithoutRules(b *testing.B) {
	largeOriginal := makeLargePayloadForFinalizerTest(8 << 20)
	cfg := &config.Config{}
	req := cliproxyexecutor.Request{Model: "gpt-5.4"}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Headers:      http.Header{"User-Agent": {"codex-cli/0.1"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(largeOriginal)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", largeOriginal, req, opts)
	}
}
