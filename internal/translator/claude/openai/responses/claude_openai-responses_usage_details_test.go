package responses

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// omittedThinkingStream mirrors a Claude stream where thinking content is not
// returned (the thinking block only carries a signature) while the prompt is
// written to a 1h cache and upstream reports the billed thinking tokens.
var omittedThinkingStream = []string{
	`data: {"type":"message_start","message":{"id":"msg_usage","usage":{"input_tokens":2,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":27176,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":27176}}}}`,
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_omitted"}}`,
	`data: {"type":"content_block_stop","index":0}`,
	`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"16"}}`,
	`data: {"type":"content_block_stop","index":1}`,
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":180,"output_tokens_details":{"thinking_tokens":172}}}`,
	`data: {"type":"message_stop"}`,
}

func completedResponseFromStream(t *testing.T, chunks []string) ojson.Result {
	t.Helper()
	var param any
	var completed ojson.Result
	for _, chunk := range chunks {
		for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", nil, nil, []byte(chunk), &param) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			if event == "response.completed" {
				completed = data
			}
		}
	}
	if !completed.Exists() {
		t.Fatal("expected response.completed event")
	}
	return completed.Get("response")
}

func assertUsageInt(t *testing.T, root ojson.Result, path string, want int64) {
	t.Helper()
	got := root.Get(path)
	if !got.Exists() {
		t.Fatalf("%s missing; payload=%s", path, root.Raw)
	}
	if got.Int() != want {
		t.Fatalf("%s = %d, want %d", path, got.Int(), want)
	}
}

func assertUsageMissing(t *testing.T, root ojson.Result, path string) {
	t.Helper()
	if got := root.Get(path); got.Exists() {
		t.Fatalf("%s = %s, want omitted", path, got.Raw)
	}
}

func TestConvertClaudeResponseToOpenAIResponses_ReportsCacheWriteAndThinkingTokens(t *testing.T) {
	response := completedResponseFromStream(t, omittedThinkingStream)

	assertUsageInt(t, response, "usage.input_tokens", 27178)
	assertUsageInt(t, response, "usage.input_tokens_details.cached_tokens", 0)
	assertUsageInt(t, response, "usage.input_tokens_details.cache_write_tokens", 27176)
	assertUsageInt(t, response, "usage.input_tokens_details.cache_write_tokens_details.ttl_5m_tokens", 0)
	assertUsageInt(t, response, "usage.input_tokens_details.cache_write_tokens_details.ttl_1h_tokens", 27176)
	assertUsageInt(t, response, "usage.output_tokens", 180)
	assertUsageInt(t, response, "usage.output_tokens_details.reasoning_tokens", 172)
	assertUsageInt(t, response, "usage.total_tokens", 27358)
}

func TestConvertClaudeResponseToOpenAIResponses_OmitsUnreportedCacheWriteAndEstimatesReasoning(t *testing.T) {
	response := completedResponseFromStream(t, []string{
		`data: {"type":"message_start","message":{"id":"msg_plain","usage":{"input_tokens":13,"output_tokens":1}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"abcdefgh"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		`data: {"type":"message_stop"}`,
	})

	assertUsageMissing(t, response, "usage.input_tokens_details.cache_write_tokens")
	assertUsageMissing(t, response, "usage.input_tokens_details.cache_write_tokens_details")
	assertUsageInt(t, response, "usage.output_tokens_details.reasoning_tokens", 2)
}

func TestConvertClaudeResponseToOpenAIResponses_CacheWriteWithoutTTLBreakdown(t *testing.T) {
	response := completedResponseFromStream(t, []string{
		`data: {"type":"message_start","message":{"id":"msg_legacy","usage":{"input_tokens":13,"output_tokens":1,"cache_read_input_tokens":100,"cache_creation_input_tokens":7}}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		`data: {"type":"message_stop"}`,
	})

	assertUsageInt(t, response, "usage.input_tokens_details.cache_write_tokens", 7)
	assertUsageMissing(t, response, "usage.input_tokens_details.cache_write_tokens_details")
}

func TestConvertClaudeResponseToOpenAIResponsesNonStream_ReportsCacheWriteAndThinkingTokens(t *testing.T) {
	out := ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", nil, nil, []byte(strings.Join(omittedThinkingStream, "\n")), nil)
	root := util.ParseGJSONBytesNoCopy(out)

	assertUsageInt(t, root, "usage.input_tokens", 27178)
	assertUsageInt(t, root, "usage.input_tokens_details.cache_write_tokens", 27176)
	assertUsageInt(t, root, "usage.input_tokens_details.cache_write_tokens_details.ttl_5m_tokens", 0)
	assertUsageInt(t, root, "usage.input_tokens_details.cache_write_tokens_details.ttl_1h_tokens", 27176)
	assertUsageInt(t, root, "usage.output_tokens", 180)
	assertUsageInt(t, root, "usage.output_tokens_details.reasoning_tokens", 172)
}

func TestConvertClaudeResponseToOpenAIResponsesNonStream_NativeJSONReportsCacheWriteAndThinkingTokens(t *testing.T) {
	raw := []byte(`{"id":"msg_native_usage","type":"message","role":"assistant","model":"claude-test","content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"16"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":2,"cache_read_input_tokens":27176,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":87,"output_tokens_details":{"thinking_tokens":80}}}`)
	out := ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", nil, nil, raw, nil)
	root := util.ParseGJSONBytesNoCopy(out)

	assertUsageInt(t, root, "usage.input_tokens", 27178)
	assertUsageInt(t, root, "usage.input_tokens_details.cached_tokens", 27176)
	assertUsageInt(t, root, "usage.input_tokens_details.cache_write_tokens", 0)
	assertUsageInt(t, root, "usage.input_tokens_details.cache_write_tokens_details.ttl_1h_tokens", 0)
	assertUsageInt(t, root, "usage.output_tokens_details.reasoning_tokens", 80)
}

func TestConvertClaudeResponseToOpenAIResponsesNonStream_OmitsUnreportedCacheWrite(t *testing.T) {
	raw := []byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_plain","usage":{"input_tokens":13,"output_tokens":1}}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		`data: {"type":"message_stop"}`,
	}, "\n"))
	root := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", nil, nil, raw, nil))

	assertUsageMissing(t, root, "usage.input_tokens_details.cache_write_tokens")
	assertUsageMissing(t, root, "usage.output_tokens_details.reasoning_tokens")
}
