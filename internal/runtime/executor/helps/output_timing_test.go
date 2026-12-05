package helps

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	timingChatText      = `data: {"choices":[{"delta":{"content":"hello"}}]}`
	timingChatDone      = "data: [DONE]"
	timingGeminiFirst   = `{"candidates":[{"content":{"parts":[{"text":"first","thought":true}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"thoughtsTokenCount":1}}`
	timingGeminiOutput  = `{"candidates":[{"content":{"parts":[{"inlineData":{"data":"aGVsbG8="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7,"thoughtsTokenCount":2}}`
	timingGeminiTail    = `{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":12,"thoughtsTokenCount":2}}`
	timingGeminiDone    = `{"candidates":[{"finishReason":"STOP"}]}`
	timingResponsesDone = `{"type":"response.completed","response":{}}`
)

func TestOutputTimingProtocols(t *testing.T) {
	tests := []struct {
		name                 string
		protocol             OutputProtocol
		frames               []string
		detail               usage.Detail
		interval             *int64
		reason               string
		first                *int64
		total                int64
		terminalAtLastOutput bool
	}{
		{
			name: "Claude", protocol: OutputProtocolClaude,
			frames: []string{
				"event: message_start\n" + `data: {"type":"message_start","message":{"usage":{"input_tokens":8,"output_tokens":0}}}`,
				`{"type":"content_block_delta","delta":{"type":"text_delta","text":"first"}}`,
				`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{}"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
				`{"type":"message_stop"}`,
			},
			detail: timingUsageDetail(t, ParseClaudeStreamUsage, `{"type":"message_delta","usage":{"output_tokens":5}}`),
			total:  5, reason: usage.OutputTimingReasonFirstOutputUsageUnreported,
		},
		{
			name: "Chat", protocol: OutputProtocolChat,
			frames: []string{
				`{"choices":[{"delta":{"role":"assistant"},"finish_reason":null}],"usage":null}`,
				timingChatText,
				`{"choices":[{"delta":{"refusal":"last"},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":6}}`,
				timingChatDone,
			},
			detail: timingUsageDetail(t, ParseOpenAIStreamUsage, `{"usage":{"prompt_tokens":10,"completion_tokens":6}}`),
			total:  6, reason: usage.OutputTimingReasonFirstOutputUsageUnreported, terminalAtLastOutput: true,
		},
		{
			name: "Gemini", protocol: OutputProtocolGemini,
			frames: []string{`{"promptFeedback":{}}`, timingGeminiFirst, timingGeminiOutput, timingGeminiTail},
			detail: timingUsageDetail(t, ParseGeminiStreamUsage, timingGeminiTail),
			total:  14, first: usage.Int64Ptr(3), interval: usage.Int64Ptr(6), terminalAtLastOutput: true,
		},
		{
			name: "Gemini first output with input-only usage", protocol: OutputProtocolGemini,
			frames: []string{
				`{"promptFeedback":{}}`,
				`{"candidates":[{"content":{"parts":[{"text":"first"}]}}],"usageMetadata":{"promptTokenCount":10}}`,
				timingGeminiOutput, timingGeminiTail,
			},
			detail: timingUsageDetail(t, ParseGeminiStreamUsage, timingGeminiTail),
			total:  14, reason: usage.OutputTimingReasonFirstOutputUsageUnreported, terminalAtLastOutput: true,
		},
		{
			name: "Responses", protocol: OutputProtocolResponses,
			frames: []string{
				`{"type":"response.created","response":{"id":"resp_1"}}`,
				`{"type":"response.output_text.delta","output_index":0,"delta":"first"}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"lookup","arguments":"{}"}}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":7}}}`,
			},
			detail: timingUsageDetail(t, ParseCodexUsage, `{"response":{"usage":{"input_tokens":10,"output_tokens":7}}}`),
			total:  7, reason: usage.OutputTimingReasonFirstOutputUsageUnreported,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter := observeTimingFrames(test.protocol, test.frames...)
			record := reporter.buildRecordForModel("model", test.detail, false, usage.Failure{})
			timing := record.OutputTiming
			if timing.Version != usage.OutputTimingVersion || timing.Status != usage.OutputTimingMeasured || timing.OutputEvents != 2 {
				t.Fatalf("output timing = %+v, want two measured frames", timing)
			}
			offsets := []*float64{timing.FirstEventMs, timing.FirstOutputMs, timing.LastOutputMs, timing.UsageMs}
			for i, at := range offsets {
				if at == nil || *at < 0 || (i > 0 && *at <= *offsets[i-1]) {
					t.Fatalf("offset %d = %v, want first event < first output < last output < usage", i, at)
				}
			}
			if timing.TerminalMs == nil || *timing.TerminalMs < *timing.LastOutputMs ||
				(*timing.TerminalMs == *timing.LastOutputMs) != test.terminalAtLastOutput {
				t.Fatalf("terminal offset = %v, last output = %g, simultaneous = %v", timing.TerminalMs, *timing.LastOutputMs, test.terminalAtLastOutput)
			}
			if timing.GeneratedTokens == nil || *timing.GeneratedTokens != test.total {
				t.Fatalf("generated_tokens = %v, want %d", timing.GeneratedTokens, test.total)
			}
			assertTimingTokenCount(t, "first_output_tokens", timing.FirstOutputTokens, test.first)
			assertTimingTokenCount(t, "interval_tokens", timing.IntervalTokens, test.interval)
			basis := usage.OutputTimingBasisUnavailable
			if test.interval != nil {
				basis = usage.OutputTimingBasisCumulativeUsageDelta
			}
			if timing.IntervalTokenBasis != basis || timing.IntervalTokensReason != test.reason {
				t.Fatalf("interval basis/reason = %s/%s, want %s/%s", timing.IntervalTokenBasis, timing.IntervalTokensReason, basis, test.reason)
			}
		})
	}
}

func TestOutputTimingStatus(t *testing.T) {
	tests := []struct {
		name     string
		protocol OutputProtocol
		frames   []string
		failed   bool
		status   string
		events   int
		terminal bool
	}{
		{"single chunk", OutputProtocolChat, []string{timingChatText, timingChatDone}, false, usage.OutputTimingSingleChunk, 1, true},
		{"one-shot done", OutputProtocolResponses, []string{`{"type":"response.output_text.done","text":"answer"}`, timingResponsesDone}, false, usage.OutputTimingSingleChunk, 1, true},
		{"output only in terminal frame", OutputProtocolResponses, []string{
			`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"Hello!"}]}]}}`,
		}, false, usage.OutputTimingSingleChunk, 1, true},
		{"two one-shot tool calls", OutputProtocolResponses, []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"weather","arguments":"{}"}}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"other","arguments":"{}"}}`,
			timingResponsesDone,
		}, false, usage.OutputTimingMeasured, 2, true},
		{"partial image", OutputProtocolResponses, []string{
			`{"type":"response.image_generation_call.partial_image","output_index":0,"partial_image_b64":"AA=="}`,
			timingResponsesDone,
		}, false, usage.OutputTimingSingleChunk, 1, true},
		{"no output", OutputProtocolChat, []string{timingChatDone}, false, usage.OutputTimingNoOutput, 0, true},
		{"no frames", OutputProtocolChat, nil, true, usage.OutputTimingNoOutput, 0, false},
		{"missing terminal", OutputProtocolChat, []string{timingChatText}, false, usage.OutputTimingIncomplete, 1, false},
		{"terminal error", OutputProtocolResponses, []string{
			`{"type":"response.output_text.delta","delta":"partial"}`, `{"type":"response.incomplete","response":{}}`,
		}, false, usage.OutputTimingIncomplete, 1, true},
		{"terminal-only incomplete output", OutputProtocolResponses, []string{
			`{"type":"response.incomplete","response":{"id":"r_buf","status":"incomplete","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}]}}`,
		}, false, usage.OutputTimingIncomplete, 1, true},
		{"typeless Codex error", OutputProtocolResponses, []string{
			`{"error":{"type":"rate_limit_error","message":"Too many requests"},"headers":{"retry-after":"11","x-request-id":"req-inferred-type"}}`,
		}, true, usage.OutputTimingNoOutput, 0, true},
		{"failed record", OutputProtocolChat, []string{timingChatText, timingChatDone}, true, usage.OutputTimingIncomplete, 1, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter := observeTimingFrames(test.protocol, test.frames...)
			reporter.BeginOutputTiming(test.protocol)
			got := reporter.buildRecordForModel("model", usage.Detail{}, test.failed, usage.Failure{}).OutputTiming
			if got.Status != test.status || got.OutputEvents != test.events || (got.TerminalMs != nil) != test.terminal {
				t.Fatalf("output timing = %+v, want %s with %d output frames and terminal = %v", got, test.status, test.events, test.terminal)
			}
			intervalReason := usage.OutputTimingReasonNotMeasured
			if test.status == usage.OutputTimingMeasured {
				intervalReason = usage.OutputTimingReasonFirstOutputUsageUnreported
			}
			if got.IntervalTokens != nil || got.IntervalTokensReason != intervalReason ||
				got.IntervalTokenBasis != usage.OutputTimingBasisUnavailable {
				t.Fatalf("output timing = %+v, want unavailable interval", got)
			}
			switch test.events {
			case 0:
				if got.FirstOutputMs != nil || got.LastOutputMs != nil {
					t.Fatalf("empty output has offsets: %+v", got)
				}
			case 1:
				if got.FirstOutputMs == nil || got.LastOutputMs == nil || *got.FirstOutputMs != *got.LastOutputMs {
					t.Fatalf("single frame must share first and last offsets: %+v", got)
				}
			}
		})
	}
}

func TestOutputTimingIntervalFallback(t *testing.T) {
	const outputWithoutUsage = `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup"}}]}}]}`
	tests := []struct {
		name   string
		last   string
		detail usage.Detail
		tokens *int64
		reason string
	}{
		{"published final", outputWithoutUsage, timingUsageDetail(t, ParseGeminiStreamUsage, timingGeminiTail), usage.Int64Ptr(11), ""},
		{"missing final", outputWithoutUsage, usage.Detail{}, nil, usage.OutputTimingReasonFinalUsageUnreported},
		{"decreasing cumulative usage",
			`{"candidates":[{"content":{"parts":[{"text":"last"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}`,
			timingUsageDetail(t, ParseGeminiStreamUsage, timingGeminiTail), nil, usage.OutputTimingReasonAmbiguousUsage},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter := observeTimingFrames(OutputProtocolGemini, timingGeminiFirst, test.last, timingGeminiDone)
			got := reporter.buildRecordForModel("model", test.detail, false, usage.Failure{}).OutputTiming
			if got.Status != usage.OutputTimingMeasured || got.IntervalTokensReason != test.reason {
				t.Fatalf("output timing = %+v, want measured with reason %q", got, test.reason)
			}
			assertTimingTokenCount(t, "interval_tokens", got.IntervalTokens, test.tokens)
		})
	}
}

func TestOutputTimingHiddenReasoning(t *testing.T) {
	const (
		thinkingStart = `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`
		thinkingText  = `{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"summary"}}`
		signature     = `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"opaque"}}`
		thinkingStop  = `{"type":"content_block_stop","index":1}`
	)
	tests := []struct {
		name     string
		protocol OutputProtocol
		frames   []string
		detail   usage.Detail
		want     string
		events   int
	}{
		{"redacted", OutputProtocolClaude, []string{`{"type":"content_block_start","content_block":{"type":"redacted_thinking","data":"opaque"}}`}, usage.Detail{ReasoningTokensReported: true}, usage.OutputTimingHiddenReasoningPresent, 0},
		{"signature only", OutputProtocolClaude, []string{thinkingStart, signature, thinkingStop}, usage.Detail{}, usage.OutputTimingHiddenReasoningPresent, 0},
		{"signature only at EOF", OutputProtocolClaude, []string{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`, thinkingStart, signature}, usage.Detail{}, usage.OutputTimingHiddenReasoningPresent, 1},
		{"summary and signature", OutputProtocolClaude, []string{thinkingStart, thinkingText, signature, thinkingStop}, usage.Detail{}, usage.OutputTimingHiddenReasoningUnknown, 1},
		{"no thinking blocks", OutputProtocolClaude, []string{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`}, usage.Detail{}, usage.OutputTimingHiddenReasoningAbsent, 1},
		{"Claude no output", OutputProtocolClaude, []string{thinkingStop}, usage.Detail{}, usage.OutputTimingHiddenReasoningUnknown, 0},
		{"Gemini unreported reasoning usage", OutputProtocolGemini, []string{
			`{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}`, timingGeminiDone,
		}, usage.Detail{}, usage.OutputTimingHiddenReasoningUnknown, 1},
		{"Responses encrypted reasoning", OutputProtocolResponses, []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","encrypted_content":"opaque"}}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","encrypted_content":"opaque"}}`,
		}, usage.Detail{}, usage.OutputTimingHiddenReasoningPresent, 0},
		{"raw reasoning", OutputProtocolChat, []string{`{"choices":[{"delta":{"reasoning_content":"thought"}}]}`}, usage.Detail{ReasoningTokens: 3, ReasoningTokensReported: true}, usage.OutputTimingHiddenReasoningAbsent, 1},
		{"positive usage without raw reasoning", OutputProtocolResponses, []string{`{"type":"response.reasoning_summary_text.delta","delta":"summary"}`}, usage.Detail{ReasoningTokens: 3, ReasoningTokensReported: true}, usage.OutputTimingHiddenReasoningPresent, 1},
		{"zero reasoning usage", OutputProtocolChat, []string{timingChatText}, usage.Detail{ReasoningTokensReported: true}, usage.OutputTimingHiddenReasoningAbsent, 1},
		{"unreported reasoning usage", OutputProtocolChat, []string{timingChatText}, usage.Detail{}, usage.OutputTimingHiddenReasoningUnknown, 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter := observeTimingFrames(test.protocol, test.frames...)
			got := reporter.buildRecordForModel("model", test.detail, false, usage.Failure{}).OutputTiming
			if got.HiddenReasoning != test.want || got.OutputEvents != test.events {
				t.Fatalf("hidden reasoning = %q with %d output frames, want %q with %d", got.HiddenReasoning, got.OutputEvents, test.want, test.events)
			}
		})
	}
}

func TestOutputTimingReporterOptIn(t *testing.T) {
	stream := NewUsageReporter(usage.WithStream(context.Background(), true), "provider", "model", nil)
	ObserveChatTokenEvent(stream, []byte(timingChatText))
	if got := stream.buildRecordForModel("model", usage.Detail{}, false, usage.Failure{}).OutputTiming; *got != usage.UnsupportedOutputTiming() {
		t.Fatalf("unwired stream = %+v, want unsupported", got)
	}
	stream.BeginOutputTiming(OutputProtocolChat)
	ObserveChatTokenEvent(stream, []byte(timingChatText))
	ObserveChatTokenEvent(stream, []byte(timingChatDone))
	if got := stream.buildRecordForModel("model", usage.Detail{}, false, usage.Failure{}).OutputTiming; got.Status != usage.OutputTimingSingleChunk {
		t.Fatalf("wired stream = %+v, want single chunk after TTFT is set", got)
	}

	nonStream := NewUsageReporter(context.Background(), "provider", "model", nil)
	ObserveOutputFrame(nonStream, OutputProtocolChat, []byte(timingChatText))
	if got := nonStream.buildRecordForModel("model", usage.Detail{}, false, usage.Failure{}).OutputTiming; *got != usage.UnsupportedOutputTiming() {
		t.Fatalf("non-stream = %+v, want unsupported", got)
	}
}

func TestOutputTimingUnreportedGeneratedTokens(t *testing.T) {
	reporter := observeTimingFrames(OutputProtocolChat, timingChatText, timingChatDone)
	detail := normalizeUsageDetailTotal(usage.Detail{}, reporter.provider, reporter.executorType)
	if got := reporter.buildRecord(detail, false).OutputTiming.GeneratedTokens; got != nil {
		t.Fatalf("generated_tokens = %d, want nil", *got)
	}
}

func TestOutputTimingAdditionalModel(t *testing.T) {
	reporter := observeTimingFrames(OutputProtocolResponses, `{"type":"response.output_text.delta","delta":"answer"}`, timingResponsesDone)
	record, ok := reporter.buildAdditionalModelRecord("image-model", usage.Detail{OutputTokens: 5})
	if !ok || record.OutputTiming == nil || *record.OutputTiming != usage.UnsupportedOutputTiming() {
		t.Fatalf("additional model timing = %+v, want unsupported", record.OutputTiming)
	}
}

// Frames stamped before a duplex follow-up reporter started keep signed offsets and their span.
func TestOutputTimingFramesBeforeReporterStart(t *testing.T) {
	reporter := NewUsageReporter(usage.WithStream(context.Background(), true), "provider", "model", nil)
	first := reporter.requestedAt.Add(-300 * time.Millisecond)
	ObserveOutputFrameAt(reporter, OutputProtocolChat, []byte(timingChatText), first)
	ObserveOutputFrameAt(reporter, OutputProtocolChat, []byte(timingChatText), first.Add(100*time.Millisecond))
	got := reporter.buildRecordForModel("model", usage.Detail{}, false, usage.Failure{}).OutputTiming
	if got.FirstOutputMs == nil || got.LastOutputMs == nil || *got.FirstOutputMs != -300 || *got.LastOutputMs-*got.FirstOutputMs != 100 {
		t.Fatalf("output offsets = %s, want -300 and a 100 ms span", timingOffsets(got))
	}
}

func timingOffsets(timing *usage.OutputTiming) string {
	if timing.FirstOutputMs == nil || timing.LastOutputMs == nil {
		return "nil"
	}
	return fmt.Sprintf("%.3f..%.3f", *timing.FirstOutputMs, *timing.LastOutputMs)
}

func observeTimingFrames(protocol OutputProtocol, frames ...string) *UsageReporter {
	ctx := usage.WithStream(context.Background(), true)
	reporter := NewUsageReporter(ctx, "provider", "model", nil)
	start := reporter.requestedAt
	for i, frame := range frames {
		// Space offsets without sleeping or requiring sub-millisecond timer resolution.
		reporter.requestedAt = start.Add(-time.Duration(i) * time.Millisecond)
		ObserveOutputFrame(reporter, protocol, []byte(frame))
	}
	return reporter
}

func timingUsageDetail(t *testing.T, parse func([]byte) (usage.Detail, bool), payload string) usage.Detail {
	t.Helper()
	detail, ok := parse([]byte(payload))
	if !ok || !detail.TokenBreakdown.Valid() {
		t.Fatalf("invalid test usage payload: %s", payload)
	}
	return detail
}

func assertTimingTokenCount(t *testing.T, field string, got, want *int64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s = %v, want %v", field, got, want)
	}
	if got != nil && *got != *want {
		t.Fatalf("%s = %d, want %d", field, *got, *want)
	}
}
