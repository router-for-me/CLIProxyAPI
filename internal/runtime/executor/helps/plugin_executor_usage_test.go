package helps

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestObservePluginExecutorStreamUsageKeepsTopLevelResponsesTokensWhenServiceTierPresent(t *testing.T) {
	t.Parallel()

	var buffer StreamUsageBuffer
	payload := []byte("data: {\"type\":\"response.completed\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":34,\"output_tokens\":499,\"total_tokens\":533}}\n\n")
	ObservePluginExecutorStreamUsage("openai-response", payload, &buffer)
	detail, ok := buffer.Detail()
	if !ok {
		t.Fatal("expected observed usage")
	}
	if detail.InputTokens != 34 || detail.OutputTokens != 499 || detail.TotalTokens != 533 {
		t.Fatalf("detail = %+v, want input=34 output=499 total=533", detail)
	}
	if detail.ResponseServiceTier != "default" {
		t.Fatalf("response service tier = %q, want default", detail.ResponseServiceTier)
	}
}

func TestParsePluginExecutorResponseUsageKeepsTopLevelResponsesTokensWhenServiceTierPresent(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"id":"resp_1","object":"response","service_tier":"default","usage":{"input_tokens":34,"output_tokens":499,"total_tokens":533}}`)
	detail := ParsePluginExecutorResponseUsage("openai-response", payload)
	if detail.InputTokens != 34 || detail.OutputTokens != 499 || detail.TotalTokens != 533 {
		t.Fatalf("detail = %+v, want input=34 output=499 total=533", detail)
	}
	if detail.ResponseServiceTier != "default" {
		t.Fatalf("response service tier = %q, want default", detail.ResponseServiceTier)
	}
}

func TestParsePluginExecutorResponseUsageResponsesShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		protocol     string
		payload      string
		inputTokens  int64
		outputTokens int64
		totalTokens  int64
		tier         string
	}{
		{
			name:         "top-level usage without service tier",
			protocol:     "openai-response",
			payload:      `{"usage":{"input_tokens":34,"output_tokens":499,"total_tokens":533}}`,
			inputTokens:  34,
			outputTokens: 499,
			totalTokens:  533,
		},
		{
			name:         "codex protocol keeps top-level usage with service tier",
			protocol:     "codex",
			payload:      `{"service_tier":"default","usage":{"input_tokens":34,"output_tokens":499,"total_tokens":533}}`,
			inputTokens:  34,
			outputTokens: 499,
			totalTokens:  533,
			tier:         "default",
		},
		{
			name:         "nested response usage wins over top-level usage",
			protocol:     "openai-response",
			payload:      `{"service_tier":"priority","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"response":{"usage":{"input_tokens":18,"output_tokens":22,"total_tokens":40}}}`,
			inputTokens:  18,
			outputTokens: 22,
			totalTokens:  40,
			tier:         "priority",
		},
		{
			name:     "service tier only stays empty of tokens",
			protocol: "openai-response",
			payload:  `{"service_tier":"default"}`,
			tier:     "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			detail := ParsePluginExecutorResponseUsage(tt.protocol, []byte(tt.payload))
			if detail.InputTokens != tt.inputTokens || detail.OutputTokens != tt.outputTokens || detail.TotalTokens != tt.totalTokens {
				t.Fatalf("detail = %+v, want input=%d output=%d total=%d", detail, tt.inputTokens, tt.outputTokens, tt.totalTokens)
			}
			if detail.ResponseServiceTier != tt.tier {
				t.Fatalf("response service tier = %q, want %q", detail.ResponseServiceTier, tt.tier)
			}
		})
	}
}

func TestMergeStreamUsageDetailPreservesInteractionsCacheAndReasoningSemantics(t *testing.T) {
	t.Parallel()

	initialPayload := []byte(`{"usage":{"input_tokens":100,"cache_read_tokens":20,"output_tokens":0,"reasoning_tokens":0,"total_tokens":100}}`)
	finalPayload := []byte(`{"usage":{"input_tokens":100,"cache_read_tokens":20,"output_tokens":30,"reasoning_tokens":10,"total_tokens":140}}`)

	initial := ParseInteractionsUsage(initialPayload)
	final := ParseInteractionsUsage(finalPayload)

	for _, tc := range []struct {
		name   string
		merged usage.Detail
	}{
		{
			name:   "cumulative initial and final snapshots",
			merged: MergeStreamUsageDetail(initial, final),
		},
		{
			name:   "identical final snapshots",
			merged: MergeStreamUsageDetail(final, final),
		},
		{
			name: "partial delta snapshot after initial input snapshot",
			merged: MergeStreamUsageDetail(
				initial,
				ParseInteractionsUsage([]byte(`{"usage":{"output_tokens":30,"reasoning_tokens":10}}`)),
			),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.merged
			if got.InputTokens != 100 || got.CacheReadTokens != 20 || got.OutputTokens != 30 || got.ReasoningTokens != 10 || got.TotalTokens != 140 {
				t.Fatalf("detail = %+v, want input=100 cache_read=20 output=30 reasoning=10 total=140", got)
			}
			tb := got.TokenBreakdown
			if !tb.Valid() || tb.Quality != usage.TokenAccountingQualityComplete {
				t.Fatalf("token breakdown = %+v, want valid complete breakdown", tb)
			}
			if tb.TotalTokens != 140 ||
				tb.Input.TotalTokens != 100 ||
				tb.Input.UncachedTokens != 80 ||
				tb.Input.CacheReadTokens != 20 ||
				tb.Input.CacheWriteTokens != 0 ||
				tb.Output.TotalTokens != 40 ||
				tb.Output.NonReasoningTokens != 30 ||
				tb.Output.ReasoningTokens != 10 {
				t.Fatalf("token breakdown = %+v, want total=140 input=(100/80/20/0) output=(40/30/10)", tb)
			}
		})
	}
}

func TestObservePluginExecutorStreamUsageInteractionsMergesSnapshotsWithoutMisclassifyingTokens(t *testing.T) {
	t.Parallel()

	for _, protocol := range []string{"interactions", "interactions-response"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			var buffer StreamUsageBuffer
			payload := []byte(
				"data: {\"usage\":{\"input_tokens\":100,\"cache_read_tokens\":20,\"output_tokens\":0,\"reasoning_tokens\":0,\"total_tokens\":100}}\n\n" +
					"data: {\"usage\":{\"input_tokens\":100,\"cache_read_tokens\":20,\"output_tokens\":30,\"reasoning_tokens\":10,\"total_tokens\":140}}\n\n",
			)
			ObservePluginExecutorStreamUsage(protocol, payload, &buffer)
			detail, ok := buffer.Detail()
			if !ok {
				t.Fatal("expected observed usage")
			}
			if detail.InputTokens != 100 || detail.CacheReadTokens != 20 || detail.OutputTokens != 30 || detail.ReasoningTokens != 10 || detail.TotalTokens != 140 {
				t.Fatalf("detail = %+v, want input=100 cache_read=20 output=30 reasoning=10 total=140", detail)
			}
			tb := detail.TokenBreakdown
			if !tb.Valid() || tb.Quality != usage.TokenAccountingQualityComplete ||
				tb.TotalTokens != 140 ||
				tb.Input.TotalTokens != 100 || tb.Input.UncachedTokens != 80 || tb.Input.CacheReadTokens != 20 ||
				tb.Output.TotalTokens != 40 || tb.Output.NonReasoningTokens != 30 || tb.Output.ReasoningTokens != 10 {
				t.Fatalf("token breakdown = %+v, want total=140 input=(100/80/20/0) output=(40/30/10)", tb)
			}
		})
	}
}

func TestMergeStreamUsageDetailKeepsInconsistentClaudeDeltaInconsistent(t *testing.T) {
	t.Parallel()

	initial := ParseClaudeUsage([]byte(`{"usage":{"input_tokens":100,"cache_read_input_tokens":20,"output_tokens":0}}`))
	delta := ParseClaudeUsage([]byte(`{"usage":{"cache_read_input_tokens":20,"output_tokens":10,"output_tokens_details":{"thinking_tokens":20}}}`))

	merged := MergeStreamUsageDetail(initial, delta)
	if !merged.TokenBreakdown.Valid() || merged.TokenBreakdown.Quality != usage.TokenAccountingQualityInconsistent {
		t.Fatalf("token breakdown = %+v, want valid inconsistent breakdown", merged.TokenBreakdown)
	}
}

func TestObservePluginExecutorStreamTTFTCoalescedChunks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		protocol          string
		provider          string
		payload           string
		wantTTFT          bool
		wantFirstPacket   bool
		wantResponseModel string
	}{
		{
			name:     "responses coalesced event created and text delta",
			protocol: "openai-response",
			provider: "codex",
			payload: "event: response.created\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5\"}}\n\n" +
				"event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "gpt-5",
		},
		{
			name:     "codex coalesced comment and text delta",
			protocol: "codex",
			provider: "codex",
			payload: ": keep-alive\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses coalesced data-only created and text delta",
			protocol: "openai-response",
			provider: "openai",
			payload: "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses single event with event header",
			protocol: "openai-response",
			provider: "openai",
			payload: "event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses multiline sse data event",
			protocol: "openai-response",
			provider: "openai",
			payload: "event: response.output_text.delta\n" +
				"data: {\n" +
				"data:   \"type\": \"response.output_text.delta\",\n" +
				"data:   \"delta\": \"hello\"\n" +
				"data: }\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses coalesced delta and completed preserves response model",
			protocol: "openai-response",
			provider: "openai",
			payload: "event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
				"event: response.completed\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.2\"}}\n\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "gpt-5.2",
		},
		{
			name:     "responses coalesced init events only keeps ttft unset",
			protocol: "openai-response",
			provider: "openai",
			payload: "event: response.created\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n" +
				"event: response.in_progress\n" +
				"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\"}}\n\n",
			wantTTFT:        false,
			wantFirstPacket: true,
		},
		{
			name:     "claude coalesced message_start and content_block_delta",
			protocol: "claude",
			provider: "claude",
			payload: "event: message_start\n" +
				"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-sonnet-4-6\"}}\n\n" +
				"event: content_block_delta\n" +
				"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "claude-sonnet-4-6",
		},
		{
			name:     "claude coalesced handshake and ping only keeps ttft unset",
			protocol: "claude",
			provider: "claude",
			payload: "event: message_start\n" +
				"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\"}}\n\n" +
				"event: ping\n" +
				"data: {\"type\":\"ping\"}\n\n",
			wantTTFT:        false,
			wantFirstPacket: true,
		},
		{
			name:     "interactions coalesced metadata signature and text delta",
			protocol: "interactions",
			provider: "gemini",
			payload: "event: interaction.created\n" +
				"data: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"status\":\"in_progress\",\"model\":\"gemini-4-neon\"}}\n\n" +
				"event: step.delta\n" +
				"data: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"thought_signature\",\"signature\":\"sig_1\"}}\n\n" +
				"event: step.delta\n" +
				"data: {\"event_type\":\"step.delta\",\"index\":1,\"delta\":{\"type\":\"text\",\"text\":\"hello\"}}\n\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "gemini-4-neon",
		},
		{
			name:     "interactions-response metadata and thought signature only keeps ttft unset",
			protocol: "interactions-response",
			provider: "gemini",
			payload: "event: interaction.created\n" +
				"data: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"status\":\"in_progress\"}}\n\n" +
				"event: step.delta\n" +
				"data: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"thought_signature\",\"signature\":\"sig_1\"}}\n\n",
			wantTTFT:        false,
			wantFirstPacket: true,
		},
		{
			name:     "interactions-response coalesced delta and completed updates terminal model",
			protocol: "interactions-response",
			provider: "gemini",
			payload: "event: step.delta\n" +
				"data: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n" +
				"event: interaction.completed\n" +
				"data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"completed\",\"model\":\"gemini-4-neon-002\"}}\n\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "gemini-4-neon-002",
		},
		{
			name:     "gemini coalesced usage metadata and text candidate",
			protocol: "gemini",
			provider: "gemini",
			payload: "data: {\"usageMetadata\":{\"promptTokenCount\":5}}\n\n" +
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "antigravity coalesced comment and text candidate",
			protocol: "antigravity",
			provider: "antigravity",
			payload: ": keep-alive\n\n" +
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "chat coalesced role chunk and content delta",
			protocol: "openai",
			provider: "openai",
			payload: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "chat coalesced role-only chunks keeps ttft unset",
			protocol: "openai",
			provider: "openai",
			payload: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{}}]}\n\n",
			wantTTFT:        false,
			wantFirstPacket: true,
		},
		{
			name:            "responses single pretty-printed json payload",
			protocol:        "openai-response",
			provider:        "openai",
			payload:         "{\n  \"type\": \"response.output_text.delta\",\n  \"delta\": \"hello\"\n}",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses coalesced json-like sse comment and text delta",
			protocol: "openai-response",
			provider: "codex",
			payload: ": {\"heartbeat\":true}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses multiline sse data with interleaved event metadata",
			protocol: "openai-response",
			provider: "openai",
			payload: "data: {\n" +
				"event: response.output_text.delta\n" +
				"data:   \"type\": \"response.output_text.delta\",\n" +
				"data:   \"delta\": \"hello\"\n" +
				"data: }\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "chat coalesced role chunk and done terminal marker",
			protocol: "openai",
			provider: "openai",
			payload: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
				"data: [DONE]\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses cr-only coalesced comment and text delta",
			protocol: "openai-response",
			provider: "codex",
			payload: ": ping\r\r" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\r\r",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses crlf coalesced created and text delta",
			protocol: "openai-response",
			provider: "codex",
			payload: "event: response.created\r\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5\"}}\r\n\r\n" +
				"event: response.output_text.delta\r\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\r\n\r\n",
			wantTTFT:          true,
			wantFirstPacket:   true,
			wantResponseModel: "gpt-5",
		},
		{
			name:     "responses multiline sse data with interleaved extension field",
			protocol: "openai-response",
			provider: "openai",
			payload: "event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\n" +
				"x-trace: 1\n" +
				"data: \"delta\":\"hi\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
		{
			name:     "responses multiline sse data with interleaved colonless field",
			protocol: "openai-response",
			provider: "openai",
			payload: "data: {\"type\":\"response.output_text.delta\",\n" +
				"id\n" +
				"data: \"delta\":\"hi\"}\n\n",
			wantTTFT:        true,
			wantFirstPacket: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reporter := NewUsageReporter(context.Background(), tt.provider, "test-model", nil)
			reporter.StartResponseTTFT()
			ObservePluginExecutorStreamTTFT(tt.protocol, reporter, []byte(tt.payload))
			if got := reporter.IsFirstPacketSet(); got != tt.wantFirstPacket {
				t.Errorf("IsFirstPacketSet() = %v, want %v", got, tt.wantFirstPacket)
			}
			if got := reporter.IsTTFTSet(); got != tt.wantTTFT {
				t.Errorf("IsTTFTSet() = %v, want %v", got, tt.wantTTFT)
			}
			if tt.wantResponseModel != "" {
				if got := reporter.ResponseModel(); got != tt.wantResponseModel {
					t.Errorf("ResponseModel() = %q, want %q", got, tt.wantResponseModel)
				}
			}
		})
	}
}
