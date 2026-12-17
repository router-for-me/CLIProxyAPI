package gemini

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestPassthroughGeminiResponseStream_RestoresUsageOnDoneWhenTerminalChunkOmitsUsage(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")
	var param any

	chunk1 := []byte("data: " + `{"candidates":[{"content":{"parts":[{"text":"OK"}],"role":"model"},"index":0}],"cpaUsageMetadata":{"promptTokenCount":36,"candidatesTokenCount":2,"totalTokenCount":94,"thoughtsTokenCount":56},"modelVersion":"gemini-2.5-pro","responseId":"resp_example"}`)
	chunk2 := []byte("data: " + `{"candidates":[{"index":0}]}`)
	chunk3 := []byte("data: " + `{"candidates":[{"finishReason":"STOP","index":0}]}`)

	out1 := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, chunk1, &param)
	if len(out1) != 1 {
		t.Fatalf("chunk1 output count = %d, want 1", len(out1))
	}
	if ojson.GetBytesNoCopy(out1[0], "usageMetadata").Exists() {
		t.Fatalf("intermediate chunk leaked usageMetadata: %s", out1[0])
	}
	if got := ojson.GetBytesNoCopy(out1[0], "cpaUsageMetadata.totalTokenCount").Int(); got != 94 {
		t.Fatalf("intermediate chunk cpaUsageMetadata.totalTokenCount = %d, want 94; payload=%s", got, out1[0])
	}

	out2 := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, chunk2, &param)
	if len(out2) != 1 {
		t.Fatalf("chunk2 output count = %d, want 1", len(out2))
	}
	out3 := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, chunk3, &param)
	if len(out3) != 1 {
		t.Fatalf("chunk3 output count = %d, want 1", len(out3))
	}

	doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &param)
	if len(doneOut) != 1 {
		t.Fatalf("[DONE] output count = %d, want 1 trailing usage-only chunk", len(doneOut))
	}
	trailing := doneOut[0]
	if ojson.GetBytesNoCopy(trailing, "candidates").Exists() {
		t.Fatalf("trailing usage chunk must not contain candidates: %s", trailing)
	}
	if ojson.GetBytesNoCopy(trailing, "cpaUsageMetadata").Exists() {
		t.Fatalf("trailing usage chunk must not contain cpaUsageMetadata: %s", trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "usageMetadata.promptTokenCount").Int(); got != 36 {
		t.Fatalf("trailing usageMetadata.promptTokenCount = %d, want 36; payload=%s", got, trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "usageMetadata.candidatesTokenCount").Int(); got != 2 {
		t.Fatalf("trailing usageMetadata.candidatesTokenCount = %d, want 2; payload=%s", got, trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "usageMetadata.thoughtsTokenCount").Int(); got != 56 {
		t.Fatalf("trailing usageMetadata.thoughtsTokenCount = %d, want 56; payload=%s", got, trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "usageMetadata.totalTokenCount").Int(); got != 94 {
		t.Fatalf("trailing usageMetadata.totalTokenCount = %d, want 94; payload=%s", got, trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "modelVersion").String(); got != "gemini-2.5-pro" {
		t.Fatalf("trailing modelVersion = %q, want gemini-2.5-pro; payload=%s", got, trailing)
	}
	if got := ojson.GetBytesNoCopy(trailing, "responseId").String(); got != "resp_example" {
		t.Fatalf("trailing responseId = %q, want resp_example; payload=%s", got, trailing)
	}
}

func TestPassthroughGeminiResponseStream_NoDuplicateUsageWhenAlreadyEmitted(t *testing.T) {
	ctx := context.WithValue(context.Background(), "alt", "")

	t.Run("single_frame_terminal_with_usageMetadata", func(t *testing.T) {
		var param any
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"hel"}]}}],"cpaUsageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12},"modelVersion":"gemini-2.5-flash","responseId":"resp-1"}`), &param)
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"lo"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-flash","responseId":"resp-1"}`), &param)

		doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte("[DONE]"), &param)
		if len(doneOut) != 0 {
			t.Fatalf("[DONE] emitted unexpected duplicate usage chunk: %s", doneOut[0])
		}
	})

	t.Run("vertex_split_terminal_trailing_usageMetadata", func(t *testing.T) {
		var param any
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"hel"}]}}],"cpaUsageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12},"modelVersion":"gemini-2.5-flash","responseId":"resp-2"}`), &param)
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"lo"}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-flash","responseId":"resp-2"}`), &param)
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte(`{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-flash","responseId":"resp-2"}`), &param)

		doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-flash", nil, nil, []byte("[DONE]"), &param)
		if len(doneOut) != 0 {
			t.Fatalf("[DONE] emitted unexpected duplicate usage chunk: %s", doneOut[0])
		}
	})
}

func TestPassthroughGeminiResponseStream_GuardsAltFinishReasonAndNullUsage(t *testing.T) {
	t.Run("non_sse_alt_skips_trailing_chunk", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "json")
		var param any
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}],"cpaUsageMetadata":{"promptTokenCount":10,"totalTokenCount":12}}`), &param)
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"finishReason":"STOP"}]}`), &param)

		doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &param)
		if len(doneOut) != 0 {
			t.Fatalf("non-SSE alt=json unexpectedly emitted [DONE] chunk: %s", doneOut[0])
		}
	})

	t.Run("missing_or_unspecified_finishReason_skips_trailing_chunk", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "")
		var param any
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"cpaUsageMetadata":{"promptTokenCount":10,"totalTokenCount":12}}`), &param)

		doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &param)
		if len(doneOut) != 0 {
			t.Fatalf("stream without terminal finishReason unexpectedly emitted [DONE] chunk: %s", doneOut[0])
		}
	})

	t.Run("null_usageMetadata_and_snake_case_fallback", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "alt", "")
		var param any
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}],"cpa_usage_metadata":{"promptTokenCount":11,"candidatesTokenCount":4,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro"}`), &param)
		_ = PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"finish_reason":"STOP"}],"usageMetadata":null}`), &param)

		doneOut := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &param)
		if len(doneOut) != 1 {
			t.Fatalf("[DONE] output count = %d, want 1", len(doneOut))
		}
		if got := ojson.GetBytesNoCopy(doneOut[0], "usageMetadata.totalTokenCount").Int(); got != 15 {
			t.Fatalf("trailing usageMetadata.totalTokenCount = %d, want 15; payload=%s", got, doneOut[0])
		}
	})

	t.Run("nil_param_does_not_panic", func(t *testing.T) {
		ctx := context.Background()
		out := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte(`{"candidates":[{"finishReason":"STOP"}]}`), nil)
		if len(out) != 1 {
			t.Fatalf("output count = %d, want 1", len(out))
		}
		if done := PassthroughGeminiResponseStream(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), nil); len(done) != 0 {
			t.Fatalf("done output count = %d, want 0", len(done))
		}
	})
}
