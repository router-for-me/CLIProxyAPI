package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type noopUsagePlugin struct{}

func (noopUsagePlugin) HandleUsage(context.Context, usage.Record) {}

type capturePluginExecutorUsagePlugin struct {
	targetProvider string
	records        chan usage.Record
}

func newCapturePluginExecutorUsagePlugin(targetProvider string) *capturePluginExecutorUsagePlugin {
	return &capturePluginExecutorUsagePlugin{
		targetProvider: targetProvider,
		records:        make(chan usage.Record, 50),
	}
}

func (p *capturePluginExecutorUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	if p.targetProvider != "" && record.Provider != p.targetProvider {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func (p *capturePluginExecutorUsagePlugin) waitRecord(t *testing.T) usage.Record {
	t.Helper()
	select {
	case rec := <-p.records:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage record")
		return usage.Record{}
	}
}

func (p *capturePluginExecutorUsagePlugin) assertNoRecord(t *testing.T) {
	t.Helper()
	select {
	case rec := <-p.records:
		t.Fatalf("expected no usage record for %q, got %+v", p.targetProvider, rec)
	case <-time.After(50 * time.Millisecond):
	}
}

func registerUsagePluginForTest(t *testing.T, name string, plugin usage.Plugin) {
	t.Helper()
	usage.RegisterNamedPlugin(name, plugin)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(name, noopUsagePlugin{})
	})
}

func TestHandlerPluginExecutorPublishesUsageNonStreamOpenAIResponseWithServiceTier(t *testing.T) {
	targetPluginID := "custom-responses-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-nonstream-responses-tier", plugin)

	originalModel := "deepseek/deepseek-v4.1-flash"
	responseBody := []byte(`{"id":"resp_1","object":"response","service_tier":"default","usage":{"input_tokens":34,"output_tokens":499,"total_tokens":533}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{Payload: responseBody},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai-response", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Stream {
		t.Errorf("record.Stream = true, want false")
	}
	if record.Detail.InputTokens != 34 || record.Detail.OutputTokens != 499 || record.Detail.TotalTokens != 533 {
		t.Errorf("record.Detail = %+v, want input=34 output=499 total=533", record.Detail)
	}
	if record.Detail.ResponseServiceTier != "default" {
		t.Errorf("record.Detail.ResponseServiceTier = %q, want default", record.Detail.ResponseServiceTier)
	}
}

func TestHandlerPluginExecutorPublishesUsageNonStreamOpenAI(t *testing.T) {
	targetPluginID := "custom-openai-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-nonstream-openai", plugin)

	originalModel := "gpt-4o"

	openAIResponseBody := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":12,"completion_tokens":34,"total_tokens":46}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{
			Payload: openAIResponseBody,
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Stream {
		t.Errorf("record.Stream = true, want false")
	}
	if record.Detail.InputTokens != 12 || record.Detail.OutputTokens != 34 || record.Detail.TotalTokens != 46 {
		t.Errorf("record.Detail = %+v, want prompt=12 completion=34 total=46", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesUsageStreamOpenAI(t *testing.T) {
	targetPluginID := "custom-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-openai", plugin)

	originalModel := "gpt-4o"

	chunks := make(chan coreexecutor.StreamChunk, 3)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":25,\"total_tokens\":40}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if !record.Stream {
		t.Errorf("record.Stream = false, want true")
	}
	if record.Detail.InputTokens != 15 || record.Detail.OutputTokens != 25 || record.Detail.TotalTokens != 40 {
		t.Errorf("record.Detail = %+v, want prompt=15 completion=25 total=40", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesUsageStreamCodex(t *testing.T) {
	targetPluginID := "custom-codex-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-codex", plugin)

	originalModel := "codex-5.2"

	chunks := make(chan coreexecutor.StreamChunk, 2)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":18,\"output_tokens\":22,\"total_tokens\":40}}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 18 || record.Detail.OutputTokens != 22 || record.Detail.TotalTokens != 40 {
		t.Errorf("record.Detail = %+v, want input=18 output=22 total=40", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesUsageNonStreamClaude(t *testing.T) {
	targetPluginID := "custom-claude-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-nonstream-claude", plugin)

	originalModel := "claude-3-5-sonnet"

	claudeResponseBody := []byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":50,"output_tokens":30,"output_tokens_details":{"thinking_tokens":10}}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{
			Payload: claudeResponseBody,
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "claude", originalModel, []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, originalModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 50 || record.Detail.OutputTokens != 30 || record.Detail.ReasoningTokens != 10 || record.Detail.TotalTokens != 80 {
		t.Errorf("record.Detail = %+v, want input=50 output=30 reasoning=10 total=80", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesUsageStreamClaude(t *testing.T) {
	targetPluginID := "custom-claude-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-claude", plugin)

	originalModel := "claude-3-5-sonnet"

	// Claude streams split usage between message_start (input, cache) and message_delta (output, thinking)
	chunks := make(chan coreexecutor.StreamChunk, 4)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":50,\"cache_creation_input_tokens\":20,\"output_tokens\":1}}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":25,\"output_tokens_details\":{\"thinking_tokens\":5}}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "claude", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 100 || record.Detail.CacheReadTokens != 50 || record.Detail.CacheCreationTokens != 20 || record.Detail.OutputTokens != 25 || record.Detail.ReasoningTokens != 5 || record.Detail.TotalTokens != 195 {
		t.Errorf("record.Detail = %+v, want input=100 cache_read=50 cache_creation=20 output=25 reasoning=5 total=195", record.Detail)
	}
	tb := record.Detail.TokenBreakdown
	if !tb.Valid() || tb.TotalTokens != 195 || tb.Input.TotalTokens != 170 || tb.Input.UncachedTokens != 100 || tb.Input.CacheReadTokens != 50 || tb.Input.CacheWriteTokens != 20 || tb.Output.TotalTokens != 25 || tb.Output.NonReasoningTokens != 20 || tb.Output.ReasoningTokens != 5 {
		t.Errorf("record.Detail.TokenBreakdown = %+v, want valid independent breakdown with total=195 input=170 output=25", tb)
	}
}

func TestHandlerPluginExecutorPublishesUsageGemini(t *testing.T) {
	targetPluginID := "custom-gemini-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-gemini", plugin)

	originalModel := "gemini-2.5-flash"

	geminiResponseBody := []byte(`{"candidates":[{"content":{"parts":[{"text":"hello"}]}}],"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":60,"totalTokenCount":100}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{
			Payload: geminiResponseBody,
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "gemini", originalModel, []byte(fmt.Sprintf(`{"contents":[{"parts":[{"text":"hi"}]}]}`)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 40 || record.Detail.OutputTokens != 60 || record.Detail.TotalTokens != 100 {
		t.Errorf("record.Detail = %+v, want prompt=40 candidates=60 total=100", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesUsageStreamInteractions(t *testing.T) {
	targetPluginID := "custom-interactions-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-interactions", plugin)

	originalModel := "gemini-2.5-flash"

	chunks := make(chan coreexecutor.StreamChunk, 3)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"event_type\":\"start\",\"usage\":{\"input_tokens\":100,\"cache_read_tokens\":20,\"output_tokens\":0,\"reasoning_tokens\":0,\"total_tokens\":100}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"event_type\":\"finish\",\"usage\":{\"input_tokens\":100,\"cache_read_tokens\":20,\"output_tokens\":30,\"reasoning_tokens\":10,\"total_tokens\":140}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "interactions", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 100 || record.Detail.CacheReadTokens != 20 || record.Detail.OutputTokens != 30 || record.Detail.ReasoningTokens != 10 || record.Detail.TotalTokens != 140 {
		t.Errorf("record.Detail = %+v, want input=100 cache_read=20 output=30 reasoning=10 total=140", record.Detail)
	}
	tb := record.Detail.TokenBreakdown
	if !tb.Valid() || tb.Quality != usage.TokenAccountingQualityComplete ||
		tb.TotalTokens != 140 ||
		tb.Input.TotalTokens != 100 || tb.Input.UncachedTokens != 80 || tb.Input.CacheReadTokens != 20 ||
		tb.Output.TotalTokens != 40 || tb.Output.NonReasoningTokens != 30 || tb.Output.ReasoningTokens != 10 {
		t.Errorf("record.Detail.TokenBreakdown = %+v, want valid separate-reasoning breakdown with total=140 input=(100/80/20/0) output=(40/30/10)", tb)
	}
}

func TestHandlerPluginExecutorPublishesUsageStreamAntigravity(t *testing.T) {
	targetPluginID := "custom-antigravity-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-antigravity", plugin)

	originalModel := "claude-3-5-sonnet"

	chunks := make(chan coreexecutor.StreamChunk, 2)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":33,\"candidatesTokenCount\":67,\"totalTokenCount\":100}}}\n\n")}
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "antigravity", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if record.Detail.InputTokens != 33 || record.Detail.OutputTokens != 67 || record.Detail.TotalTokens != 100 {
		t.Errorf("record.Detail = %+v, want prompt=33 candidates=67 total=100", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesFailure(t *testing.T) {
	targetPluginID := "failing-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-failure", plugin)

	originalModel := "gpt-4o"

	mockHost := &mockPluginUsageHost{
		execErr: errors.New("upstream plugin failure"),
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if errMsg == nil {
		t.Fatal("expected ExecuteWithAuthManager() to fail")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if !record.Failed {
		t.Error("record.Failed = false, want true")
	}
	if record.Fail.Body != "upstream plugin failure" {
		t.Errorf("record.Fail.Body = %q, want %q", record.Fail.Body, "upstream plugin failure")
	}
}

func TestHandlerPluginExecutorPublishesStreamFailure(t *testing.T) {
	targetPluginID := "failing-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-failure", plugin)

	originalModel := "gpt-4o"

	chunks := make(chan coreexecutor.StreamChunk, 2)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")}
	chunks <- coreexecutor.StreamChunk{Err: errors.New("upstream stream broke")}
	close(chunks)

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	seenErr := false
	for err := range errChan {
		if err != nil {
			seenErr = true
		}
	}
	if !seenErr {
		t.Fatal("expected stream error")
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if !record.Failed {
		t.Error("record.Failed = false, want true")
	}
}

func TestHandlerPluginExecutorPublishesStreamCancellation(t *testing.T) {
	targetPluginID := "canceling-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-stream-cancel", plugin)

	originalModel := "gpt-4o"

	ctx, cancel := context.WithCancel(context.Background())
	chunks := make(chan coreexecutor.StreamChunk, 5)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")}

	mockHost := &mockPluginUsageHost{
		streamResult: &coreexecutor.StreamResult{Chunks: chunks},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, _ := handler.ExecuteStreamWithAuthManager(ctx, "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	// Receive the first chunk, then cancel. The chunk channel stays open until the stream
	// goroutine has exited: closed early, it races ctx.Done() in nextStreamChunk's select and the
	// stream can end as a normal completion (about 1 in 1000 runs under -race).
	<-dataChan
	cancel()
	for range dataChan {
	}
	close(chunks)

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID {
		t.Errorf("record.Provider = %q, want %q", record.Provider, targetPluginID)
	}
	if !record.Failed {
		t.Error("record.Failed = false, want true for canceled stream")
	}
}

func TestHandlerPluginExecutorSkipsUsageForNestedExecution(t *testing.T) {
	targetPluginID := "nested-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-usage-nested", plugin)

	originalModel := "gpt-4o"

	openAIResponseBody := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":12,"completion_tokens":34,"total_tokens":46}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{
			Payload: openAIResponseBody,
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	// ExecuteModel triggers execution with InternalSource = true (host.model.execute callback)
	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         originalModel,
		Body:          []byte(fmt.Sprintf(`{"model":%q}`, originalModel)),
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if len(resp.Body) == 0 {
		t.Fatal("empty response body")
	}

	plugin.assertNoRecord(t)
}

func TestHandlerPluginExecutorSkipsOuterUsageWhenPluginCallsHostModelExecute(t *testing.T) {
	targetPluginID := "agent-wrapper-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-nested-callback", plugin)

	outerModel := "agent-wrapper-model"
	innerModel := "inner-model"

	manager := coreauth.NewManager(nil, nil, nil)
	innerExecutor := &modelExecutionCaptureExecutor{
		provider: "openai",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{
				Payload: []byte(`{"id":"chatcmpl-inner","choices":[{"message":{"role":"assistant","content":"inner"}}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`),
			}, nil
		},
	}
	manager.RegisterExecutor(innerExecutor)
	auth := &coreauth.Auth{
		ID:       "auth-" + innerModel,
		Provider: innerExecutor.Identifier(),
		Status:   coreauth.StatusActive,
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: innerModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	mockHost := &mockPluginUsageHost{}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		if req.RequestedModel == outerModel {
			return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
		}
		return pluginapi.ModelRouteResponse{}, false
	}
	// When the plugin executor executes, it simulates calling back into the host via ExecuteModel
	mockHost.execFunc = func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
		// Plugin calls back into host.model.execute using the provided ctx
		innerResp, errInner := handler.ExecuteModel(ctx, ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         innerModel,
			Body:          []byte(fmt.Sprintf(`{"model":%q}`, innerModel)),
		})
		if errInner != nil {
			return coreexecutor.Response{}, errInner.Error
		}
		// Return response payload back to outer caller
		return coreexecutor.Response{Payload: innerResp.Body}, nil
	}

	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", outerModel, []byte(fmt.Sprintf(`{"model":%q}`, outerModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	// Since inner ExecuteModel was executed, the outer plugin executor must NOT publish a duplicate record for targetPluginID
	plugin.assertNoRecord(t)
}

func TestHandlerPluginExecutorSkipsOuterFailureWhenPluginCallsHostModelExecute(t *testing.T) {
	targetPluginID := "agent-wrapper-plugin-failure"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-nested-callback-failure", plugin)

	outerModel := "agent-wrapper-model-fail"
	innerModel := "inner-model-fail"

	manager := coreauth.NewManager(nil, nil, nil)
	innerExecutor := &modelExecutionCaptureExecutor{
		provider: "openai",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{}, errors.New("inner failure")
		},
	}
	manager.RegisterExecutor(innerExecutor)
	auth := &coreauth.Auth{
		ID:       "auth-" + innerModel,
		Provider: innerExecutor.Identifier(),
		Status:   coreauth.StatusActive,
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: innerModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	mockHost := &mockPluginUsageHost{}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		if req.RequestedModel == outerModel {
			return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
		}
		return pluginapi.ModelRouteResponse{}, false
	}
	mockHost.execFunc = func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
		_, errInner := handler.ExecuteModel(ctx, ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         innerModel,
			Body:          []byte(fmt.Sprintf(`{"model":%q}`, innerModel)),
		})
		if errInner != nil {
			return coreexecutor.Response{}, errInner.Error
		}
		return coreexecutor.Response{Payload: []byte("ok")}, nil
	}

	handler.SetModelRouterHost(mockHost)

	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", outerModel, []byte(fmt.Sprintf(`{"model":%q}`, outerModel)), "")
	if errMsg == nil {
		t.Fatal("expected failure")
	}

	// Since inner ExecuteModel was executed, the outer plugin executor must NOT publish a duplicate failure record
	plugin.assertNoRecord(t)
}

type mockPluginUsageHost struct {
	handlerDirectExecutorRouteHost
	execResp          coreexecutor.Response
	execAttribution   *pluginapi.UsageAttribution
	execErr           error
	execFunc          func(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	streamResult      *coreexecutor.StreamResult
	streamAttribution *pluginapi.UsageAttribution
	streamFunc        func(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
}

func (h *mockPluginUsageHost) ExecutePluginExecutor(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	h.lastPluginID = pluginID
	h.lastRequest = req
	h.lastOptions = opts
	if h.execFunc != nil {
		return h.execFunc(ctx, pluginID, req, opts)
	}
	if h.execErr != nil {
		return coreexecutor.Response{}, h.execErr
	}
	return h.execResp, nil
}

func (h *mockPluginUsageHost) ExecutePluginExecutorWithAttribution(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, *pluginapi.UsageAttribution, error) {
	resp, err := h.ExecutePluginExecutor(ctx, pluginID, req, opts)
	if err != nil {
		return coreexecutor.Response{}, nil, err
	}
	return resp, h.execAttribution, nil
}

func (h *mockPluginUsageHost) ExecutePluginExecutorStream(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	h.lastPluginID = pluginID
	h.lastRequest = req
	h.lastOptions = opts
	if h.streamFunc != nil {
		return h.streamFunc(ctx, pluginID, req, opts)
	}
	return h.streamResult, nil
}

func (h *mockPluginUsageHost) ExecutePluginExecutorStreamWithAttribution(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, *pluginapi.UsageAttribution, error) {
	streamResult, err := h.ExecutePluginExecutorStream(ctx, pluginID, req, opts)
	if err != nil {
		return nil, nil, err
	}
	return streamResult, h.streamAttribution, nil
}

func advanceMonotonicClock() time.Duration {
	start := time.Now()
	for {
		elapsed := time.Since(start)
		if elapsed > 0 {
			return elapsed
		}
		runtime.Gosched()
	}
}

func TestHandlerPluginExecutorPublishesNonZeroTTFTNonStream(t *testing.T) {
	targetPluginID := "custom-ttft-nonstream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-ttft-nonstream", plugin)

	originalModel := "gpt-4o"
	openAIResponseBody := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":12,"completion_tokens":34,"total_tokens":46}}`)

	mockHost := &mockPluginUsageHost{
		execFunc: func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			advanceMonotonicClock()
			return coreexecutor.Response{Payload: openAIResponseBody}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}

	record := plugin.waitRecord(t)
	if record.TTFT <= 0 {
		t.Fatalf("record.TTFT = %v, want > 0", record.TTFT)
	}
	if record.Latency <= 0 {
		t.Fatalf("record.Latency = %v, want > 0", record.Latency)
	}
}

func TestHandlerPluginExecutorPublishesNonZeroTTFTStream(t *testing.T) {
	targetPluginID := "custom-ttft-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-ttft-stream", plugin)

	originalModel := "codex-5.2"
	firstChunkDelivered := make(chan struct{})
	var minTokenOffset time.Duration

	mockHost := &mockPluginUsageHost{
		streamFunc: func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			streamStart := time.Now()
			chunks := make(chan coreexecutor.StreamChunk)
			go func() {
				defer close(chunks)
				advanceMonotonicClock()
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")}
				<-firstChunkDelivered
				advanceMonotonicClock()
				minTokenOffset = time.Since(streamStart)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}\n\n")}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	firstSeen := false
	for range dataChan {
		if !firstSeen {
			firstSeen = true
			close(firstChunkDelivered)
		}
	}
	if !firstSeen {
		close(firstChunkDelivered)
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.TTFT <= 0 {
		t.Fatalf("record.TTFT = %v, want > 0", record.TTFT)
	}
	if record.TTFT < minTokenOffset {
		t.Fatalf("record.TTFT = %v, want >= token delta offset %v (must reflect token event, not metadata first packet)", record.TTFT, minTokenOffset)
	}
}

func TestHandlerPluginExecutorPublishesTTFTOnCoalescedInitAndDeltaChunk(t *testing.T) {
	targetPluginID := "custom-ttft-coalesced-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-ttft-coalesced-stream", plugin)

	originalModel := "codex-5.2"
	firstChunkDelivered := make(chan struct{})
	beforeExec := time.Now()
	var maxFirstChunkTTFT time.Duration

	mockHost := &mockPluginUsageHost{
		streamFunc: func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			streamStart := time.Now()
			chunks := make(chan coreexecutor.StreamChunk)
			go func() {
				defer close(chunks)
				advanceMonotonicClock()
				chunks <- coreexecutor.StreamChunk{Payload: []byte(
					"event: response.created\n" +
						"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5\"}}\n\n" +
						"event: response.output_text.delta\n" +
						"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}\n\n",
				)}
				<-firstChunkDelivered
				maxFirstChunkTTFT = time.Since(beforeExec)
				// Ensure the second chunk arrives strictly past maxFirstChunkTTFT so
				// any delayed TTFT sampling on the second chunk is caught deterministically.
				for time.Since(streamStart) <= maxFirstChunkTTFT {
					runtime.Gosched()
				}
				chunks <- coreexecutor.StreamChunk{Payload: []byte(
					"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n",
				)}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	firstSeen := false
	for range dataChan {
		if !firstSeen {
			firstSeen = true
			close(firstChunkDelivered)
		}
	}
	if !firstSeen {
		close(firstChunkDelivered)
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.TTFT <= 0 {
		t.Fatalf("record.TTFT = %v, want > 0", record.TTFT)
	}
	if record.TTFT > maxFirstChunkTTFT {
		t.Fatalf("record.TTFT = %v, want <= %v (must reflect delta inside first coalesced chunk, not later chunk)", record.TTFT, maxFirstChunkTTFT)
	}
	if record.Detail.InputTokens != 10 || record.Detail.OutputTokens != 5 || record.Detail.TotalTokens != 15 {
		t.Fatalf("record.Detail = %+v, want input=10 output=5 total=15", record.Detail)
	}
}

func TestHandlerPluginExecutorPublishesFirstPacketFallbackTTFTStream(t *testing.T) {
	targetPluginID := "custom-ttft-fallback-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-ttft-fallback-stream", plugin)

	originalModel := "codex-5.2"

	mockHost := &mockPluginUsageHost{
		streamFunc: func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 2)
			advanceMonotonicClock()
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")}
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.TTFT <= 0 {
		t.Fatalf("record.TTFT = %v, want > 0 for first-packet fallback", record.TTFT)
	}
}

func TestHandlerPluginExecutorPublishesAttributionNonStream(t *testing.T) {
	targetPluginID := "custom-attr-nonstream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-attr-nonstream", plugin)

	originalModel := "gpt-4o"
	openAIResponseBody := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)

	mockHost := &mockPluginUsageHost{
		execResp: coreexecutor.Response{
			Payload: openAIResponseBody,
		},
		execAttribution: &pluginapi.UsageAttribution{
			AuthIndex: "idx-1",
			AuthType:  "oauth",
			Source:    "acct@example.com",
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	ctx := usage.WithAPIKey(context.Background(), "sk-downstream-key")
	_, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID ||
		record.ExecutorType != "plugin:"+targetPluginID ||
		record.AuthIndex != "idx-1" ||
		record.AuthType != "oauth" ||
		record.Source != "acct@example.com" {
		t.Fatalf("record attribution = %+v", record)
	}
}

func TestHandlerPluginExecutorPublishesAttributionStreamAndFailureExecutorType(t *testing.T) {
	targetPluginID := "custom-attr-stream-plugin"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-plugin-executor-attr-stream", plugin)

	originalModel := "gpt-4o"
	mockHost := &mockPluginUsageHost{
		streamAttribution: &pluginapi.UsageAttribution{
			AuthIndex: "idx-stream",
			AuthType:  "oauth",
			Source:    "stream@example.com",
		},
		streamFunc: func(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 2)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")}
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":4,\"total_tokens\":10}}\n\n")}
			close(chunks)
			return &coreexecutor.StreamResult{
				Chunks: chunks,
			}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: targetPluginID}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, originalModel)), "")
	for range dataChan {
	}
	for err := range errChan {
		if err != nil {
			t.Fatalf("stream error = %+v", err)
		}
	}

	record := plugin.waitRecord(t)
	if record.Provider != targetPluginID ||
		record.ExecutorType != "plugin:"+targetPluginID ||
		record.AuthIndex != "idx-stream" ||
		record.AuthType != "oauth" ||
		record.Source != "stream@example.com" {
		t.Fatalf("stream record attribution = %+v", record)
	}

	// Failure paths must still report plugin:<id> executorType.
	mockHost.execErr = errors.New("upstream error")
	_, _, failErr := handler.ExecuteWithAuthManager(context.Background(), "openai", originalModel, []byte(fmt.Sprintf(`{"model":%q}`, originalModel)), "")
	if failErr == nil {
		t.Fatal("expected error from ExecuteWithAuthManager")
	}
	failRecord := plugin.waitRecord(t)
	if !failRecord.Failed || failRecord.ExecutorType != "plugin:"+targetPluginID {
		t.Fatalf("failRecord = %+v, want Failed=true ExecutorType=%q", failRecord, "plugin:"+targetPluginID)
	}
}

func TestHandlerPluginExecutorStreamDeliverySupportAndPostTerminalCancel(t *testing.T) {
	for _, tc := range []struct {
		name         string
		emitTerminal bool
		deliveryErr  error
		wantFailed   bool
		wantOutcome  pluginapi.RequestCompletionOutcome
		wantStatus   int
	}{
		{
			name:         "delivered_early_cancel",
			emitTerminal: true,
			deliveryErr:  nil,
			wantFailed:   false,
			wantOutcome:  pluginapi.RequestCompletionSucceeded,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "post_terminal_client_canceled",
			emitTerminal: true,
			deliveryErr:  context.Canceled,
			wantFailed:   false,
			wantOutcome:  pluginapi.RequestCompletionSucceeded,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "pre_terminal_client_canceled",
			emitTerminal: false,
			deliveryErr:  context.Canceled,
			wantFailed:   true,
			wantOutcome:  pluginapi.RequestCompletionCanceled,
			wantStatus:   0,
		},
		{
			name:         "post_terminal_delivery_write_error",
			emitTerminal: true,
			deliveryErr:  io.ErrClosedPipe,
			wantFailed:   true,
			wantOutcome:  pluginapi.RequestCompletionFailed,
			wantStatus:   http.StatusInternalServerError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetPluginID := "plugin-stream-delivery-" + tc.name
			plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
			registerUsagePluginForTest(t, "test-"+targetPluginID, plugin)

			mockHost := &mockPluginUsageHost{
				streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					chunks := make(chan coreexecutor.StreamChunk, 2)
					go func() {
						defer close(chunks)
						if tc.emitTerminal {
							chunks <- coreexecutor.StreamChunk{
								Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":25,\"total_tokens\":125}}}\n\n"),
							}
						} else {
							chunks <- coreexecutor.StreamChunk{
								Payload: []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n"),
							}
						}
						<-ctx.Done()
					}()
					return &coreexecutor.StreamResult{Chunks: chunks}, nil
				},
			}
			mockHost.hasRouters = true
			mockHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				return pluginapi.ModelRouteResponse{
					Handled:    true,
					TargetKind: pluginapi.ModelRouteTargetExecutor,
					Target:     targetPluginID,
				}, true
			}

			completions := make(chan pluginapi.RequestCompletion, 1)
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
			handler.SetModelRouterHost(mockHost)
			handler.SetPluginHost(&handlerInterceptorTestHost{
				completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) {
					completions <- completion
				},
			})

			deliveryCtx, finishDelivery := usage.WithStreamDelivery(context.Background())
			defer finishDelivery(context.Canceled)
			ctx, cancel := context.WithCancel(deliveryCtx)
			defer cancel()

			dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", "agy/gemini-4-neon", []byte("{\"model\":\"agy/gemini-4-neon\",\"stream\":true}"), "")
			if !usage.StreamDeliverySupported(ctx) {
				t.Fatal("expected streamWithPluginExecutor to opt into StreamDeliverySupported")
			}

			select {
			case payload, ok := <-dataChan:
				if !ok || len(payload) == 0 {
					t.Fatal("expected initial payload chunk before cancel")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for stream chunk")
			}

			finishDelivery(tc.deliveryErr)
			cancel()

			for range dataChan {
			}
			for range errChan {
			}

			record := plugin.waitRecord(t)
			if record.Failed != tc.wantFailed {
				t.Fatalf("record.Failed = %v, want %v (record=%+v)", record.Failed, tc.wantFailed, record)
			}
			if tc.emitTerminal && (record.Detail.InputTokens != 100 || record.Detail.OutputTokens != 25 || record.Detail.TotalTokens != 125) {
				t.Fatalf("record.Detail = %+v, want input=100 output=25 total=125", record.Detail)
			}

			select {
			case comp := <-completions:
				if comp.Outcome != tc.wantOutcome || comp.StatusCode != tc.wantStatus {
					t.Fatalf("completion = %+v, want outcome=%s status=%d", comp, tc.wantOutcome, tc.wantStatus)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for lifecycle completion")
			}
		})
	}
}

func TestHandlerPluginExecutorStreamNilContextDoesNotPanic(t *testing.T) {
	targetPluginID := "plugin-stream-nil-ctx"
	mockHost := &mockPluginUsageHost{
		streamFunc: func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{
				Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_nil\",\"status\":\"completed\"}}\n\n"),
			}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetExecutor,
			Target:     targetPluginID,
		}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(nil, "openai-response", "agy/gemini-4-neon", []byte("{\"model\":\"agy/gemini-4-neon\",\"stream\":true}"), "")
	for range dataChan {
	}
	for errMsg := range errChan {
		if errMsg != nil {
			t.Fatalf("unexpected stream error: %+v", errMsg)
		}
	}
}

func TestHandlerDirectPluginExecutorPropagatesUsageMeasurementsNonStreamAndStream(t *testing.T) {
	targetPluginID := "workbuddy-direct"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-handler-plugin-executor-measurements", plugin)

	credit := 0.01
	zero := 0.0
	mockHost := &mockPluginUsageHost{
		execFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			upstream := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://provider.example/messages?key=hidden", nil)
			usage.UpstreamObserverFromContext(ctx).ObserveHTTP(upstream)
			helps.ObservePluginUsageMeasurements(ctx, targetPluginID, []pluginapi.UsageMeasurement{
				{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
				{Name: "zero_check", Value: &zero},
			})
			return coreexecutor.Response{
				Payload: []byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[],"usage":{"credit":0.01}}`),
			}, nil
		},
		streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 3)
			go func() {
				defer close(chunks)
				upstream := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://provider.example/stream", nil)
				usage.UpstreamObserverFromContext(ctx).ObserveHTTP(upstream)
				chunks <- coreexecutor.StreamChunk{
					Payload: []byte("data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"),
				}
				chunks <- coreexecutor.StreamChunk{
					Payload: []byte("data: {\"id\":\"chatcmpl-2\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n"),
				}
				chunks <- coreexecutor.StreamChunk{
					Payload: []byte("data: [DONE]\n\n"),
				}
				helps.ObservePluginUsageMeasurements(ctx, targetPluginID, []pluginapi.UsageMeasurement{
					{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
				})
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetExecutor,
			Target:     targetPluginID,
		}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	if _, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", "wb-model", []byte(`{"model":"wb-model"}`), ""); errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	nonStreamRec := plugin.waitRecord(t)
	nonStreamMeasurements := nonStreamRec.Detail.MeasurementSlice()
	if len(nonStreamMeasurements) != 2 {
		t.Fatalf("non-stream measurements = %+v, want 2", nonStreamMeasurements)
	}
	if nonStreamMeasurements[0].Name != "workbuddy-direct:workbuddy.credits" || *nonStreamMeasurements[0].Value != 0.01 {
		t.Fatalf("non-stream measurement[0] = %+v", nonStreamMeasurements[0])
	}
	if nonStreamMeasurements[1].Name != "workbuddy-direct:zero_check" || nonStreamMeasurements[1].Value == nil || *nonStreamMeasurements[1].Value != 0 {
		t.Fatalf("non-stream measurement[1] = %+v, want explicit 0", nonStreamMeasurements[1])
	}

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "wb-model", []byte(`{"model":"wb-model","stream":true}`), "")
	for range dataChan {
	}
	for errMsg := range errChan {
		if errMsg != nil {
			t.Fatalf("unexpected stream error: %+v", errMsg)
		}
	}
	streamRec := plugin.waitRecord(t)
	if streamRec.Detail.InputTokens != 7 || streamRec.Detail.OutputTokens != 3 || streamRec.Detail.TotalTokens != 10 {
		t.Fatalf("stream tokens = %+v, want 7/3/10", streamRec.Detail)
	}
	if nonStreamRec.UpstreamEndpoint != "POST /messages" || streamRec.UpstreamEndpoint != "POST /stream" {
		t.Errorf("plugin targets = %+v, %+v", nonStreamRec.UpstreamTarget, streamRec.UpstreamTarget)
	}
	streamMeasurements := streamRec.Detail.MeasurementSlice()
	if len(streamMeasurements) != 1 || streamMeasurements[0].Name != "workbuddy-direct:workbuddy.credits" || *streamMeasurements[0].Value != 0.01 {
		t.Fatalf("stream measurements = %+v, want workbuddy-direct:workbuddy.credits=0.01", streamMeasurements)
	}
}

func TestHandlerDirectPluginExecutorStreamCloseMeasurementsSurvivePostTerminalCancel(t *testing.T) {
	targetPluginID := "workbuddy-direct-pt"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-handler-direct-plugin-post-terminal-measurements", plugin)

	credit := 0.01
	terminalRead := make(chan struct{})
	closeAcked := make(chan struct{})

	mockHost := &mockPluginUsageHost{
		streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 3)
			chunks <- coreexecutor.StreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-pt\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"),
			}
			chunks <- coreexecutor.StreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-pt\",\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n"),
			}
			chunks <- coreexecutor.StreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-pt\",\"choices\":[{\"delta\":{\"content\":\"unread\"}}]}\n\n"),
			}
			go func() {
				defer close(chunks)
				<-terminalRead
				// Simulate streamBridge recording close measurements into execCtx before acking close.
				helps.ObservePluginUsageMeasurements(ctx, targetPluginID, []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credit, Unit: "credits"},
				})
				close(closeAcked)
				<-ctx.Done()
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetExecutor,
			Target:     targetPluginID,
		}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(ctx, "openai", "wb-model", []byte(`{"model":"wb-model","stream":true}`), "")

	// Reading both the terminal chunk and second chunk guarantees terminalDelivered is set
	// before cancellation while leaving the third chunk unread.
	for i := 0; i < 2; i++ {
		select {
		case _, ok := <-dataChan:
			if !ok {
				t.Fatalf("dataChan closed early at chunk %d", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for dataChan chunk %d", i)
		}
	}

	close(terminalRead)
	select {
	case <-closeAcked:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for simulated stream close ack")
	}
	cancel()
	for range dataChan {
	}
	for errMsg := range errChan {
		if errMsg != nil {
			t.Fatalf("unexpected errChan error: %+v", errMsg)
		}
	}

	rec := plugin.waitRecord(t)
	if rec.Failed {
		t.Fatalf("rec.Failed = true, want false after post-terminal disconnect")
	}
	got := rec.Detail.MeasurementSlice()
	if len(got) != 1 || got[0].Name != "workbuddy-direct-pt:credits" || got[0].Value == nil || *got[0].Value != 0.01 || got[0].Unit != "credits" {
		t.Fatalf("stream measurements = %+v, want workbuddy-direct-pt:credits=0.01 credits", got)
	}
}

func TestHandlerDirectPluginExecutorStreamSetupFailurePreservesAcceptedMeasurements(t *testing.T) {
	targetPluginID := "workbuddy-direct-setup-fail"
	plugin := newCapturePluginExecutorUsagePlugin(targetPluginID)
	registerUsagePluginForTest(t, "test-handler-direct-plugin-setup-fail-measurements", plugin)

	credit := 0.01
	mockHost := &mockPluginUsageHost{
		streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			helps.ObservePluginUsageMeasurements(ctx, targetPluginID, []pluginapi.UsageMeasurement{
				{Name: "credits", Value: &credit, Unit: "credits"},
			})
			return nil, errors.New("stream setup failed after charge")
		},
	}
	mockHost.hasRouters = true
	mockHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetExecutor,
			Target:     targetPluginID,
		}, true
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(mockHost)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "wb-model", []byte(`{"model":"wb-model","stream":true}`), "")
	if dataChan != nil {
		for range dataChan {
		}
	}
	var gotErr *interfaces.ErrorMessage
	for errMsg := range errChan {
		gotErr = errMsg
	}
	if gotErr == nil {
		t.Fatal("expected error from ExecuteStreamWithAuthManager")
	}

	rec := plugin.waitRecord(t)
	if !rec.Failed {
		t.Fatal("rec.Failed = false, want true")
	}
	got := rec.Detail.MeasurementSlice()
	if len(got) != 1 || got[0].Name != "workbuddy-direct-setup-fail:credits" || *got[0].Value != 0.01 {
		t.Fatalf("failed setup measurements = %+v, want workbuddy-direct-setup-fail:credits=0.01", got)
	}
	plugin.assertNoRecord(t)
}
