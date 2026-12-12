package helps

import (
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestInspectGeminiZeroOutputPayload(t *testing.T) {
	tests := []struct {
		name                 string
		payload              string
		allowResponseWrapper bool
		wantReason           string
		wantVisible          bool
		wantThought          bool
		wantUsage            bool
	}{
		{
			name:                 "antigravity partless malformed",
			payload:              `{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":10}}}`,
			allowResponseWrapper: true,
			wantReason:           "MALFORMED_FUNCTION_CALL",
			wantUsage:            true,
		},
		{
			name:        "gemini whitespace and empty parts unexpected tool call",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"text":"   "},{"thought":true,"text":"thinking"}]},"finishReason":"UNEXPECTED_TOOL_CALL"}]}`,
			wantReason:  "UNEXPECTED_TOOL_CALL",
			wantThought: true,
		},
		{
			name:        "gemini valid functionCall with malformed finish reason keeps visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"bash","args":{}}}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			wantReason:  "MALFORMED_FUNCTION_CALL",
			wantVisible: true,
		},
		{
			name:        "gemini inlineData media keeps visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"AA=="}}]},"finishReason":"MALFORMED_RESPONSE"}]}`,
			wantReason:  "MALFORMED_RESPONSE",
			wantVisible: true,
		},
		{
			name:                 "cpaUsageMetadata does not count as upstream usageMetadata",
			payload:              `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"cpaUsageMetadata":{"promptTokenCount":12}}}`,
			allowResponseWrapper: true,
			wantUsage:            false,
		},
		{
			name:        "empty functionCall placeholder is not visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			wantReason:  "MALFORMED_FUNCTION_CALL",
			wantVisible: false,
		},
		{
			name:        "empty inlineData and fileData placeholders are not visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":""}},{"fileData":{}},{"executableCode":{}},{"codeExecutionResult":{}}]},"finishReason":"MALFORMED_RESPONSE"}]}`,
			wantReason:  "MALFORMED_RESPONSE",
			wantVisible: false,
		},
		{
			name:        "vertex streaming partialArgs functionCall counts as visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.cmd","stringValue":"ls"}]}}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			wantReason:  "MALFORMED_FUNCTION_CALL",
			wantVisible: true,
		},
		{
			name:        "partial non-whitespace text counts as visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"text":"partial answer"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			wantReason:  "MALFORMED_FUNCTION_CALL",
			wantVisible: true,
		},
		{
			name:        "valid fileData executableCode and codeExecutionResult keep visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"executableCode":{"code":"print(1)"}}]},"finishReason":"UNEXPECTED_TOOL_CALL"}]}`,
			wantReason:  "UNEXPECTED_TOOL_CALL",
			wantVisible: true,
		},
		{
			name:        "thought inlineData counts as thought only, not visible output",
			payload:     `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"AA=="}}]},"finishReason":"MALFORMED_RESPONSE"}]}`,
			wantReason:  "MALFORMED_RESPONSE",
			wantVisible: false,
			wantThought: true,
		},
		{
			name:                 "antigravity non-thought thoughtSignature with empty text does not count as thought or visible output",
			payload:              `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"opaque-sig","text":""}]}}],"usageMetadata":{"promptTokenCount":378515,"cachedContentTokenCount":376466,"totalTokenCount":378515}}}`,
			allowResponseWrapper: true,
			wantVisible:          false,
			wantThought:          false,
			wantUsage:            true,
		},
		{
			name:                 "antigravity thought flag with thoughtSignature and empty text does not count as thought or visible output",
			payload:              `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"thoughtSignature":"opaque-sig","text":""}]}}]}}`,
			allowResponseWrapper: true,
			wantVisible:          false,
			wantThought:          false,
			wantUsage:            false,
		},
		{
			name:                 "antigravity snake_case grounding_metadata grounding_chunks counts as visible output",
			payload:              `{"response":{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}}`,
			allowResponseWrapper: true,
			wantVisible:          true,
		},
		{
			name:                 "antigravity snake_case finish_reason CONTINUATION is recognized",
			payload:              `{"response":{"candidates":[{"finish_reason":"CONTINUATION","continuation_token":"tok-1"}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}`,
			allowResponseWrapper: true,
			wantReason:           "CONTINUATION",
			wantVisible:          false,
			wantThought:          false,
			wantUsage:            true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := InspectGeminiZeroOutputPayload([]byte(tc.payload), tc.allowResponseWrapper)
			if got.FinishReason != tc.wantReason || got.HasVisibleOutput != tc.wantVisible || got.HasThoughtOutput != tc.wantThought || got.HasUsageMetadata != tc.wantUsage {
				t.Fatalf("InspectGeminiZeroOutputPayload() = %+v, want reason=%q visible=%v thought=%v usage=%v",
					got, tc.wantReason, tc.wantVisible, tc.wantThought, tc.wantUsage)
			}
		})
	}
}

func TestGeminiZeroOutputStreamGuard_ShellBufferingAndSplitUsage(t *testing.T) {
	t.Run("buffers leading shells then flushes when real content arrives", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		shell := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]}}]}}`)
		if flush, action, _ := guard.Observe(shell); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("shell observe = (%d, %v), want (0, Continue)", len(flush), action)
		}
		textFrame := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`)
		flush, action, _ := guard.Observe(textFrame)
		if action != GeminiZeroOutputEmit || len(flush) != 1 {
			t.Fatalf("content observe = (%d, %v), want (1, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if !guard.Emitted() {
			t.Fatal("expected Emitted() = true after MarkEmitted()")
		}
		if !guard.HasVisibleOutput() {
			t.Fatal("expected HasVisibleOutput() = true after real text chunk")
		}
		if guard.HasAbnormalFinish() {
			t.Fatal("expected HasAbnormalFinish() = false for normal text chunk")
		}
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputEmit || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, Emit)", len(finFlush), finAction)
		}
	})

	t.Run("discards leading shells and waits for trailing usage on zero-output abnormal finish", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatOpenAI)
		shell := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}]}`)
		if _, action, _ := guard.Observe(shell); action != GeminiZeroOutputContinue {
			t.Fatalf("shell action = %v, want Continue", action)
		}
		abnormal := []byte(`{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_RESPONSE"}]}`)
		if flush, action, reason := guard.Observe(abnormal); action != GeminiZeroOutputContinue || len(flush) != 0 || reason != "MALFORMED_RESPONSE" {
			t.Fatalf("abnormal without usage = (%d, %v, %q), want (0, Continue, MALFORMED_RESPONSE)", len(flush), action, reason)
		}
		usageOnly := []byte(`{"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"totalTokenCount":130}}`)
		if flush, action, reason := guard.Observe(usageOnly); action != GeminiZeroOutputFailNow || len(flush) != 0 || reason != "MALFORMED_RESPONSE" {
			t.Fatalf("usage after abnormal = (%d, %v, %q), want (0, FailNow, MALFORMED_RESPONSE)", len(flush), action, reason)
		}
		if guard.Emitted() {
			t.Fatal("expected Emitted() = false when pre-bootstrap zero-output fails")
		}
	})

	t.Run("thought chunk is unbuffered and post-thought malformed claude emits error then fails", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatClaude)
		thought := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"hmm"}]}}]}`)
		flush, action, _ := guard.Observe(thought)
		if action != GeminiZeroOutputEmit || len(flush) != 0 {
			t.Fatalf("thought chunk must emit immediately without buffering: (%d, %v)", len(flush), action)
		}
		guard.MarkEmitted()
		abnormalNoUsage := []byte(`{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`)
		if _, action, _ := guard.Observe(abnormalNoUsage); action != GeminiZeroOutputContinue {
			t.Fatalf("post-thought abnormal without usage = %v, want Continue awaiting usage", action)
		}
		if !guard.HasAbnormalFinish() {
			t.Fatal("expected HasAbnormalFinish() = true while awaiting trailing usage")
		}
		if guard.HasVisibleOutput() {
			t.Fatal("expected HasVisibleOutput() = false after thought-only chunk")
		}
		usageOnly := []byte(`{"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}}`)
		_, action, reason := guard.Observe(usageOnly)
		if action != GeminiZeroOutputEmitErrorThenFail || reason != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("post-thought claude usage action = (%v, %q), want (EmitErrorThenFail, MALFORMED_FUNCTION_CALL)", action, reason)
		}
		if len(guard.AbnormalFrame()) == 0 {
			t.Fatal("expected retained abnormal frame for split post-thought Claude error emission")
		}
	})

	t.Run("preliminary usage on early frame does not short-circuit final usage after abnormal finish", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		earlyShellWithPrelimUsage := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}`)
		if _, action, _ := guard.Observe(earlyShellWithPrelimUsage); action != GeminiZeroOutputContinue {
			t.Fatalf("early shell action = %v, want Continue", action)
		}
		abnormalNoUsage := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}}`)
		if _, action, _ := guard.Observe(abnormalNoUsage); action != GeminiZeroOutputContinue {
			t.Fatalf("abnormal without usage after preliminary usage = %v, want Continue awaiting final usage", action)
		}
		finalUsage := []byte(`{"response":{"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443}}}`)
		if _, action, reason := guard.Observe(finalUsage); action != GeminiZeroOutputFailNow || reason != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("final usage observe = (%v, %q), want (FailNow, MALFORMED_FUNCTION_CALL)", action, reason)
		}
	})

	t.Run("leading thoughtSignature-only empty-text frame buffers and fails on EOF without finishReason", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatOpenAI)
		sigOnly := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"opaque-sig","text":""}]}}],"usageMetadata":{"promptTokenCount":378515,"totalTokenCount":378515},"modelVersion":"gemini-4-hydrogen","responseId":"resp-7536"}}`)
		if flush, action, _ := guard.Observe(sigOnly); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("sig-only observe = (%d, %v), want (0, Continue)", len(flush), action)
		}
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputFailNow || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, FailNow)", len(finFlush), finAction)
		}
	})

	t.Run("leading thoughtSignature-only empty-text frame flushes when real content follows", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatOpenAI)
		sigOnly := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"opaque-sig","text":""}]}}]}}`)
		if flush, action, _ := guard.Observe(sigOnly); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("sig-only observe = (%d, %v), want (0, Continue)", len(flush), action)
		}
		textFrame := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`)
		flush, action, _ := guard.Observe(textFrame)
		if action != GeminiZeroOutputEmit || len(flush) != 1 {
			t.Fatalf("content observe = (%d, %v), want (1, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputEmit || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, Emit)", len(finFlush), finAction)
		}
	})
}

func TestGeminiZeroOutputStreamGuard_EarlyUsageZeroOutputEOF(t *testing.T) {
	t.Run("leading contentless usage shell fails on EOF without finishReason", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatOpenAI)
		frame := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}`)
		if flush, action, _ := guard.ObserveWithEarlyUsage(frame, true); action != GeminiZeroOutputEmit || len(flush) != 0 {
			t.Fatalf("early usage shell observe = (%d, %v), want (0, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if !guard.HasOnlyEmptyShells() {
			t.Fatal("expected HasOnlyEmptyShells() = true after contentless usage shell")
		}
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputFailNow || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, FailNow)", len(finFlush), finAction)
		}
	})

	t.Run("buffered shell flushed by contentless usage frame fails on EOF", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		shell := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]}}]}}`)
		if flush, action, _ := guard.ObserveWithEarlyUsage(shell, true); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("leading shell observe = (%d, %v), want (0, Continue)", len(flush), action)
		}
		usageOnly := []byte(`{"response":{"usageMetadata":{"promptTokenCount":50,"totalTokenCount":50}}}`)
		if flush, action, _ := guard.ObserveWithEarlyUsage(usageOnly, true); action != GeminiZeroOutputEmit || len(flush) != 1 {
			t.Fatalf("usage flush observe = (%d, %v), want (1, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputFailNow || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, FailNow)", len(finFlush), finAction)
		}
	})

	t.Run("leading usage-only frame without candidates fails on EOF", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatAntigravity)
		usageOnly := []byte(`{"response":{"usageMetadata":{"promptTokenCount":777}}}`)
		if flush, action, _ := guard.ObserveWithEarlyUsage(usageOnly, true); action != GeminiZeroOutputEmit || len(flush) != 0 {
			t.Fatalf("usage-only observe = (%d, %v), want (0, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputFailNow || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, FailNow)", len(finFlush), finAction)
		}
	})

	t.Run("early usage shell followed by meaningful output or normal finishReason succeeds on EOF", func(t *testing.T) {
		cases := []struct {
			name   string
			second string
		}{
			{
				name:   "visible_text",
				second: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`,
			},
			{
				name:   "thought_output",
				second: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking"}]}}]}}`,
			},
			{
				name:   "prompt_block",
				second: `{"response":{"promptFeedback":{"blockReason":"SAFETY"}}}`,
			},
			{
				name:   "normal_finish_reason",
				second: `{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}]}}`,
			},
			{
				name:   "snake_case_continuation_finish_reason",
				second: `{"response":{"candidates":[{"finish_reason":"CONTINUATION","continuation_token":"tok-cont-1"}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatOpenAI)
				first := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}`)
				if _, action, _ := guard.ObserveWithEarlyUsage(first, true); action != GeminiZeroOutputEmit {
					t.Fatalf("first observe action = %v, want Emit", action)
				}
				guard.MarkEmitted()
				if _, action, _ := guard.ObserveWithEarlyUsage([]byte(tc.second), true); action != GeminiZeroOutputEmit {
					t.Fatalf("second observe action = %v, want Emit", action)
				}
				guard.MarkEmitted()
				if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputEmit || len(finFlush) != 0 {
					t.Fatalf("Finalize() = (%d, %v), want (0, Emit)", len(finFlush), finAction)
				}
			})
		}
	})
}

func TestGeminiZeroOutputStreamGuard_SnakeGroundingAndOutputTokens(t *testing.T) {
	t.Run("snake_case grounding chunks emit immediately and succeed on EOF", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		frame := []byte(`{"response":{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}}`)
		flush, action, _ := guard.Observe(frame)
		if action != GeminiZeroOutputEmit || len(flush) != 0 {
			t.Fatalf("Observe() = (%d, %v), want (0, Emit)", len(flush), action)
		}
		guard.MarkEmitted()
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputEmit || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, Emit)", len(finFlush), finAction)
		}
	})

	t.Run("snake_case usage_metadata with candidates_token_count flushes on clean EOF", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		frame := []byte(`{"response":{"usage_metadata":{"candidates_token_count":1}}}`)
		if flush, action, _ := guard.Observe(frame); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("Observe() = (%d, %v), want (0, Continue)", len(flush), action)
		}
		finFlush, finAction, _ := guard.Finalize()
		if finAction != GeminiZeroOutputEmit || len(finFlush) != 1 {
			t.Fatalf("Finalize() = (%d, %v), want (1, Emit)", len(finFlush), finAction)
		}
	})

	t.Run("snake_case usage_metadata with prompt tokens only fails on EOF", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		frame := []byte(`{"response":{"usage_metadata":{"prompt_token_count":120,"candidates_token_count":0,"thoughts_token_count":0}}}`)
		if flush, action, _ := guard.Observe(frame); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("Observe() = (%d, %v), want (0, Continue)", len(flush), action)
		}
		if finFlush, finAction, _ := guard.Finalize(); finAction != GeminiZeroOutputFailNow || len(finFlush) != 0 {
			t.Fatalf("Finalize() = (%d, %v), want (0, FailNow)", len(finFlush), finAction)
		}
	})

	t.Run("preliminary output tokens followed by abnormal finish still fails without early emit", func(t *testing.T) {
		guard := NewGeminiZeroOutputStreamGuard(true, sdktranslator.FormatGemini)
		first := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usage_metadata":{"prompt_token_count":100,"thoughts_token_count":20}}}`)
		if flush, action, _ := guard.Observe(first); action != GeminiZeroOutputContinue || len(flush) != 0 {
			t.Fatalf("first Observe() = (%d, %v), want (0, Continue)", len(flush), action)
		}
		abnormal := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usage_metadata":{"prompt_token_count":100,"thoughts_token_count":20,"total_token_count":120}}}`)
		if flush, action, reason := guard.Observe(abnormal); action != GeminiZeroOutputFailNow || len(flush) != 0 || reason != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("abnormal Observe() = (%d, %v, %q), want (0, FailNow, MALFORMED_FUNCTION_CALL)", len(flush), action, reason)
		}
	})
}
