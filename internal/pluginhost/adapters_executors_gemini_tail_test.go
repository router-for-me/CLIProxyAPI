package pluginhost

import (
	"context"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// 本测试确认：输出 Gemini 格式的插件执行器，被转换成 Claude 流时，结尾要有 message_stop
func TestExecutorAdapterExecuteStreamGeminiToClaudeEmitsMessageStop(t *testing.T) {
	record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-gemini-tail"})
	host := newHostWithRecords(record)
	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 1)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`)}
	close(streamChunks)
	exec := &fakeExecutor{
		identifier: "plugin-provider-gemini-tail",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, record, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = "plugin-provider-gemini-tail"
	auth := &coreauth.Auth{ID: "auth-gemini-tail-1", Provider: "plugin-provider-gemini-tail"}
	req := coreexecutor.Request{Model: "test-model", Payload: []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         true,
	}
	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}
	got, streamErr := collectStreamChunkPayloads(t, streamRes.Chunks)
	if streamErr != nil {
		t.Fatalf("stream returned error: %v", streamErr)
	}
	joined := strings.Join(got, "")
	if !strings.Contains(joined, "OK") || !strings.Contains(joined, "message_stop") {
		t.Fatalf("claude stream must carry the text and end with message_stop: %q", joined)
	}
}
