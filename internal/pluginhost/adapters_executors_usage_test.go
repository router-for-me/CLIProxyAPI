package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type testUsageCapturePlugin struct {
	targetProvider string
	records        chan coreusage.Record
}

func newTestUsageCapturePlugin(targetProvider string) *testUsageCapturePlugin {
	return &testUsageCapturePlugin{
		targetProvider: targetProvider,
		records:        make(chan coreusage.Record, 50),
	}
}

func (p *testUsageCapturePlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	if p.targetProvider != "" && record.Provider != p.targetProvider {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func (p *testUsageCapturePlugin) waitRecord(t *testing.T, timeout time.Duration) coreusage.Record {
	t.Helper()
	select {
	case rec := <-p.records:
		return rec
	case <-time.After(timeout):
		t.Fatal("timed out waiting for usage record")
		return coreusage.Record{}
	}
}

func (p *testUsageCapturePlugin) assertNoRecord(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case rec := <-p.records:
		t.Fatalf("expected no usage record for %q, got %+v", p.targetProvider, rec)
	case <-time.After(wait):
	}
}

const testUsageDrainPluginName = "pluginhost-test-usage-drain"

var (
	testUsageDrainMu           sync.Mutex
	testUsageBarrierID         atomic.Uint64
	testUsageDrainAfterPublish func()
)

type testUsageBarrierPlugin struct {
	barrier string
	onHit   func()
}

func (p testUsageBarrierPlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	if record.Provider == p.barrier && p.onHit != nil {
		p.onHit()
	}
}

func drainTestUsageQueue(t *testing.T) {
	t.Helper()
	testUsageDrainMu.Lock()
	defer testUsageDrainMu.Unlock()

	done := make(chan struct{})
	var once sync.Once
	barrier := fmt.Sprintf("pluginhost-usage-drain-%d", testUsageBarrierID.Add(1))
	coreusage.RegisterNamedPlugin(testUsageDrainPluginName, testUsageBarrierPlugin{
		barrier: barrier,
		onHit: func() {
			once.Do(func() { close(done) })
		},
	})
	defer coreusage.RegisterNamedPlugin(testUsageDrainPluginName, noopUsagePlugin{})

	coreusage.PublishRecord(context.Background(), coreusage.Record{Provider: barrier})
	if hook := testUsageDrainAfterPublish; hook != nil {
		hook()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out draining default usage queue")
	}
}

func registerTestUsagePlugin(t *testing.T, name string, plugin coreusage.Plugin) {
	t.Helper()
	// Drain preexisting records queued by earlier tests before registering
	// this capture plugin so FIFO delivery only observes records published after setup.
	drainTestUsageQueue(t)
	coreusage.RegisterNamedPlugin(name, plugin)
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin(name, noopUsagePlugin{})
	})
}

type noopUsagePlugin struct{}

func (noopUsagePlugin) HandleUsage(context.Context, coreusage.Record) {}

func TestRegisterTestUsagePluginDrainsQueuedRecords(t *testing.T) {
	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	releaseGate := sync.OnceFunc(func() { close(gateRelease) })
	defer releaseGate()

	gateProvider := fmt.Sprintf("%s-gate-%d", t.Name(), testUsageBarrierID.Add(1))
	gateName := t.Name() + "-gate"
	var enterOnce sync.Once
	coreusage.RegisterNamedPlugin(gateName, testUsageBarrierPlugin{
		barrier: gateProvider,
		onHit: func() {
			enterOnce.Do(func() { close(gateEntered) })
			<-gateRelease
		},
	})
	t.Cleanup(func() {
		releaseGate()
		coreusage.RegisterNamedPlugin(gateName, noopUsagePlugin{})
	})

	// Block the global usage worker inside gate.HandleUsage so staleRecord is guaranteed
	// to remain queued when registerTestUsagePlugin starts.
	coreusage.PublishRecord(t.Context(), coreusage.Record{Provider: gateProvider})
	select {
	case <-gateEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for usage worker to enter gate")
	}

	staleAuthID := fmt.Sprintf("%s-stale-%d", t.Name(), testUsageBarrierID.Add(1))
	coreusage.PublishRecord(t.Context(), coreusage.Record{
		Provider:     "antigravity",
		ExecutorType: "plugin:" + homePluginID,
		Model:        homePluginModel,
		AuthID:       staleAuthID,
	})

	prevHook := testUsageDrainAfterPublish
	testUsageDrainAfterPublish = releaseGate
	defer func() { testUsageDrainAfterPublish = prevHook }()

	capture := newTestUsageCapturePlugin("")
	registerTestUsagePlugin(t, t.Name(), capture)
	// If registerTestUsagePlugin did not drain before registering capture, releasing
	// the gate here deterministically delivers the queued stale record to capture.
	releaseGate()

	barrier := fmt.Sprintf("%s-barrier-%d", t.Name(), testUsageBarrierID.Add(1))
	coreusage.PublishRecord(t.Context(), coreusage.Record{Provider: barrier})
	for {
		rec := capture.waitRecord(t, 5*time.Second)
		if rec.Provider == barrier {
			break
		}
		if rec.AuthID == staleAuthID {
			t.Fatalf("captured preexisting queued usage record: %+v", rec)
		}
	}
}

func TestExecutorAdapterExecutePublishesUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider")
	registerTestUsagePlugin(t, "test-executor-adapter-execute-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)

	auth := &coreauth.Auth{
		ID:         "auth-1",
		Provider:   "plugin-provider",
		FileName:   "auth-1.json",
		Attributes: map[string]string{"type": "oauth"},
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}

	resp, err := adapter.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("adapter.Execute returned unexpected error: %v", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("adapter.Execute returned empty payload")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Provider != "plugin-provider" {
		t.Errorf("got provider %q, want %q", rec.Provider, "plugin-provider")
	}
	if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 20 || rec.Detail.TotalTokens != 30 {
		t.Errorf("got usage %+v, want 10 input, 20 output, 30 total", rec.Detail)
	}
}

func TestExecutorAdapterExecuteThroughAuthManagerPublishesUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-mgr")
	registerTestUsagePlugin(t, "test-executor-adapter-auth-manager-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-mgr"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-mgr",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-mgr"

	authMgr := coreauth.NewManager(nil, nil, nil)
	authMgr.RegisterExecutor(adapter)

	model := "test-model-mgr"
	auth := &coreauth.Auth{
		ID:         "auth-mgr-1",
		Provider:   "plugin-provider-mgr",
		Status:     coreauth.StatusActive,
		FileName:   "auth-mgr-1.json",
		Attributes: map[string]string{"type": "oauth"},
	}
	if _, err := authMgr.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}

	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	req := coreexecutor.Request{
		Model:   model,
		Payload: []byte(`{"model":"test-model-mgr","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}

	resp, err := authMgr.Execute(context.Background(), []string{"plugin-provider-mgr"}, req, opts)
	if err != nil {
		t.Fatalf("authMgr.Execute returned unexpected error: %v", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("authMgr.Execute returned empty payload")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Provider != "plugin-provider-mgr" {
		t.Errorf("got provider %q, want %q", rec.Provider, "plugin-provider-mgr")
	}
	if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 20 || rec.Detail.TotalTokens != 30 {
		t.Errorf("got usage %+v, want 10 input, 20 output, 30 total", rec.Detail)
	}
}

func TestExecutorAdapterExecuteNilAuthSkipsUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-nil-auth")
	registerTestUsagePlugin(t, "test-executor-adapter-execute-nil-auth", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-nil-auth"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-nil-auth",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`),
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-nil-auth"

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}

	resp, err := adapter.Execute(context.Background(), nil, req, opts)
	if err != nil {
		t.Fatalf("adapter.Execute returned unexpected error: %v", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("adapter.Execute returned empty payload")
	}

	plugin.assertNoRecord(t, 50*time.Millisecond)
}

func TestExecutorAdapterExecuteErrorPublishesFailure(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-error")
	registerTestUsagePlugin(t, "test-executor-adapter-execute-error", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-error"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-error",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{}, errors.New("upstream failed")
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-error"

	auth := &coreauth.Auth{
		ID:       "auth-1",
		Provider: "plugin-provider-error",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model"}`),
	}

	_, err := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{})
	if err == nil {
		t.Fatal("expected error from adapter.Execute")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if !rec.Failed {
		t.Errorf("rec.Failed = false, want true")
	}
}

func TestExecutorAdapterExecutePanicPublishesFailure(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-panic")
	registerTestUsagePlugin(t, "test-executor-adapter-execute-panic", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-panic"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-panic",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			panic("execute panic boom")
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-panic"

	auth := &coreauth.Auth{
		ID:       "auth-panic-1",
		Provider: "plugin-provider-panic",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model"}`),
	}

	_, err := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{})
	if err == nil {
		t.Fatal("expected error from adapter.Execute on panic")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if !rec.Failed {
		t.Errorf("rec.Failed = false, want true")
	}
}

func TestExecutorAdapterExecuteStreamPublishesUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 4)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":25,\"total_tokens\":40}}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream"

	auth := &coreauth.Auth{
		ID:       "auth-stream-1",
		Provider: "plugin-provider-stream",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	var receivedChunks [][]byte
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		receivedChunks = append(receivedChunks, chunk.Payload)
	}

	if len(receivedChunks) == 0 {
		t.Fatal("expected non-empty received chunks")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Provider != "plugin-provider-stream" {
		t.Errorf("got provider %q, want %q", rec.Provider, "plugin-provider-stream")
	}
	if rec.Detail.InputTokens != 15 || rec.Detail.OutputTokens != 25 || rec.Detail.TotalTokens != 40 {
		t.Errorf("got usage %+v, want prompt=15 completion=25 total=40", rec.Detail)
	}
}

// TestExecutorAdapterExecuteStreamSameFormatStripsSSEFraming pins the contract
// that same-format plugin executor streams are normalized like built-in
// executor streams: SSE-framed chunks ("data: {...}\n\n") must reach callers
// as bare JSON payloads without the "[DONE]" marker, because the HTTP handlers
// add their own "data:" prefix and terminal marker. Forwarding the framed
// chunks unchanged produced a doubled "data: data:" prefix on the wire.
func TestExecutorAdapterExecuteStreamSameFormatStripsSSEFraming(t *testing.T) {
	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-framing"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 4)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-framing",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-framing"

	auth := &coreauth.Auth{ID: "auth-stream-framing-1", Provider: "plugin-provider-stream-framing"}
	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	}

	streamRes, errStream := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", errStream)
	}

	var received []string
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		received = append(received, string(chunk.Payload))
	}

	want := []string{
		`{"choices":[{"delta":{"content":"Hello"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	}
	if len(received) != len(want) {
		t.Fatalf("received %d chunks %q, want %d %q", len(received), received, len(want), want)
	}
	for i := range want {
		if received[i] != want[i] {
			t.Errorf("chunk %d = %q, want %q", i, received[i], want[i])
		}
		if strings.HasPrefix(received[i], "data:") {
			t.Errorf("chunk %d still carries SSE framing: %q", i, received[i])
		}
	}
}

func TestExecutorAdapterExecuteStreamThroughAuthManagerPublishesUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream-mgr")
	registerTestUsagePlugin(t, "test-executor-adapter-auth-manager-stream-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-mgr"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 4)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":25,\"total_tokens\":40}}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-mgr",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-mgr"

	authMgr := coreauth.NewManager(nil, nil, nil)
	authMgr.RegisterExecutor(adapter)

	model := "test-model-stream-mgr"
	auth := &coreauth.Auth{
		ID:         "auth-stream-mgr-1",
		Provider:   "plugin-provider-stream-mgr",
		Status:     coreauth.StatusActive,
		FileName:   "auth-stream-mgr-1.json",
		Attributes: map[string]string{"type": "oauth"},
	}
	if _, err := authMgr.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}

	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	req := coreexecutor.Request{
		Model:   model,
		Payload: []byte(`{"model":"test-model-stream-mgr","stream":true}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	}

	streamRes, err := authMgr.ExecuteStream(context.Background(), []string{"plugin-provider-stream-mgr"}, req, opts)
	if err != nil {
		t.Fatalf("authMgr.ExecuteStream returned unexpected error: %v", err)
	}

	for range streamRes.Chunks {
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Provider != "plugin-provider-stream-mgr" {
		t.Errorf("got provider %q, want %q", rec.Provider, "plugin-provider-stream-mgr")
	}
	if rec.Detail.InputTokens != 15 || rec.Detail.OutputTokens != 25 || rec.Detail.TotalTokens != 40 {
		t.Errorf("got usage %+v, want prompt=15 completion=25 total=40", rec.Detail)
	}
}

func TestExecutorAdapterExecuteStreamTwoCompleteChunksWithoutNewline(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-no-newline")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-no-newline", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-no-newline"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 3)
	// Two complete chunks without trailing \n
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":22,\"total_tokens\":33}}")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-no-newline",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-no-newline"

	auth := &coreauth.Auth{
		ID:       "auth-no-newline-1",
		Provider: "plugin-provider-no-newline",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	for range streamRes.Chunks {
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Detail.InputTokens != 11 || rec.Detail.OutputTokens != 22 || rec.Detail.TotalTokens != 33 {
		t.Errorf("got usage %+v, want prompt=11 completion=22 total=33", rec.Detail)
	}
}

func TestExecutorAdapterExecuteStreamSplitChunks(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-split")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-split", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-split"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 5)
	// Split SSE frame across two chunks
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tok")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("ens\":18,\"completion_tokens\":22,\"total_tokens\":40}}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-split",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-split"

	auth := &coreauth.Auth{
		ID:       "auth-split-1",
		Provider: "plugin-provider-split",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	for range streamRes.Chunks {
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Detail.InputTokens != 18 || rec.Detail.OutputTokens != 22 || rec.Detail.TotalTokens != 40 {
		t.Errorf("got usage %+v, want prompt=18 completion=22 total=40", rec.Detail)
	}
}

func TestExecutorAdapterExecuteStreamErrorChunk(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream-err")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-err", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-err"})
	host := newHostWithRecords(executorRecord)

	expectedErr := errors.New("mid-stream chunk failure")
	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 2)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"start\"}}]}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Err: expectedErr}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-err",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-err"

	auth := &coreauth.Auth{
		ID:       "auth-stream-err-1",
		Provider: "plugin-provider-stream-err",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	var gotError error
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			gotError = chunk.Err
		}
	}

	if gotError == nil || !errors.Is(gotError, expectedErr) {
		t.Fatalf("expected error %v, got %v", expectedErr, gotError)
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if !rec.Failed {
		t.Errorf("rec.Failed = false, want true")
	}
}

func TestExecutorAdapterExecuteStreamPanicPublishesFailure(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream-panic")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-panic", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-panic"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-panic",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			panic("execute stream panic boom")
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-panic"

	auth := &coreauth.Auth{
		ID:       "auth-stream-panic-1",
		Provider: "plugin-provider-stream-panic",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	_, err := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{})
	if err == nil {
		t.Fatal("expected error from adapter.ExecuteStream on panic")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if !rec.Failed {
		t.Errorf("rec.Failed = false, want true")
	}
}

func TestExecutorAdapterExecuteStreamNilAuthSkipsUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream-nil")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-nil", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-nil"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 2)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20,\"total_tokens\":30}}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-nil",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-nil"

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), nil, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	for range streamRes.Chunks {
	}

	plugin.assertNoRecord(t, 50*time.Millisecond)
}

func TestExecutorAdapterExecuteStreamSplitAcrossBraceBoundary(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-split-brace")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-split-brace", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-split-brace"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 3)
	// Split exactly before opening brace of usage object
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"choices\":[],\"usage\":")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("{\"prompt_tokens\":18,\"completion_tokens\":22,\"total_tokens\":40}}\n\n")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-split-brace",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-split-brace"

	auth := &coreauth.Auth{
		ID:       "auth-split-brace-1",
		Provider: "plugin-provider-split-brace",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	for range streamRes.Chunks {
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.Detail.InputTokens != 18 || rec.Detail.OutputTokens != 22 || rec.Detail.TotalTokens != 40 {
		t.Errorf("got usage %+v, want prompt=18 completion=22 total=40", rec.Detail)
	}
}

func TestExecutorAdapterExecuteStreamErrorChunkImmediatePublishWithoutClose(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-stream-err-unclosed")
	registerTestUsagePlugin(t, "test-executor-adapter-stream-err-unclosed", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-stream-err-unclosed"})
	host := newHostWithRecords(executorRecord)

	expectedErr := errors.New("mid-stream chunk failure without close")
	streamChunks := make(chan pluginapi.ExecutorStreamChunk)

	exec := &fakeExecutor{
		identifier: "plugin-provider-stream-err-unclosed",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{
				Chunks: streamChunks,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "plugin-provider-stream-err-unclosed"

	auth := &coreauth.Auth{
		ID:       "auth-stream-err-unclosed-1",
		Provider: "plugin-provider-stream-err-unclosed",
	}

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","stream":true}`),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamRes, err := adapter.ExecuteStream(ctx, auth, req, coreexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}

	// Send error chunk but do NOT close the channel
	go func() {
		streamChunks <- pluginapi.ExecutorStreamChunk{Err: expectedErr}
	}()

	chunk := <-streamRes.Chunks
	if chunk.Err == nil || !errors.Is(chunk.Err, expectedErr) {
		t.Fatalf("expected chunk error %v, got %v", expectedErr, chunk.Err)
	}

	// Verify that usage failure record was published immediately without channel close
	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if !rec.Failed {
		t.Errorf("rec.Failed = false, want true")
	}
}

func TestObservePluginExecutorStreamTTFT_Antigravity(t *testing.T) {
	reporter := helps.NewUsageReporter(context.Background(), "antigravity", "test-model", nil)
	reporter.StartResponseTTFT()
	antigravityChunk := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}}`)
	helps.ObservePluginExecutorStreamTTFT("antigravity", reporter, antigravityChunk)
	if !reporter.IsTTFTSet() {
		t.Errorf("ObservePluginExecutorStreamTTFT for antigravity should set TTFT on token event")
	}
}

type capturingUsagePlugin struct {
	captured chan pluginapi.UsageRecord
}

func (p *capturingUsagePlugin) HandleUsage(_ context.Context, record pluginapi.UsageRecord) {
	p.captured <- record
}

func TestUsageAdapterRecoversSessionHierarchyFromContext(t *testing.T) {
	plugin := &capturingUsagePlugin{captured: make(chan pluginapi.UsageRecord, 1)}
	host := newHostWithRecords(capabilityRecord{
		id: "usage-session",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		}},
	})
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-session",
	}

	ctx := logging.WithClientRequestMetadata(context.Background(), logging.ClientRequestMetadata{
		SessionID:       "sess-ctx-1",
		ParentSessionID: "parent-ctx-1",
	})

	// 1. Record has empty session fields, should recover from context
	adapter.HandleUsage(ctx, coreusage.Record{
		Provider: "test-provider",
		Model:    "test-model",
	})
	rec := <-plugin.captured
	if rec.SessionID != "sess-ctx-1" || rec.ParentSessionID != "parent-ctx-1" {
		t.Fatalf("recovered session = (%q, %q), want (sess-ctx-1, parent-ctx-1)", rec.SessionID, rec.ParentSessionID)
	}

	// 2. Self-referential loop protection in context
	ctxLoop := logging.WithClientRequestMetadata(context.Background(), logging.ClientRequestMetadata{
		SessionID:       "loop-sess",
		ParentSessionID: "loop-sess",
	})
	adapter.HandleUsage(ctxLoop, coreusage.Record{
		Provider: "test-provider",
		Model:    "test-model",
	})
	recLoop := <-plugin.captured
	if recLoop.SessionID != "loop-sess" || recLoop.ParentSessionID != "" {
		t.Fatalf("loop protection = (%q, %q), want (loop-sess, empty)", recLoop.SessionID, recLoop.ParentSessionID)
	}
}

func TestUsageAdapterPropagatesNativeKeyAndAccessProvider(t *testing.T) {
	plugin := &capturingUsagePlugin{captured: make(chan pluginapi.UsageRecord, 1)}
	host := newHostWithRecords(capabilityRecord{
		id: "usage-native-key",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		}},
	})
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-native-key",
	}

	// 1. Direct record propagation
	adapter.HandleUsage(context.Background(), coreusage.Record{
		Provider:       "test-provider",
		Model:          "test-model",
		APIKey:         "sk-native-key",
		IsNativeKey:    true,
		AccessProvider: "config-inline",
	})
	rec := <-plugin.captured
	if !rec.IsNativeKey {
		t.Fatalf("rec.IsNativeKey = false, want true")
	}
	if rec.AccessProvider != "config-inline" {
		t.Fatalf("rec.AccessProvider = %q, want %q", rec.AccessProvider, "config-inline")
	}

	// 2. Fallback to context values when record fields are omitted
	ctx := coreusage.WithAPIKey(context.Background(), "sk-ctx-native")
	ctx = coreusage.WithAccessProvider(ctx, "config-inline")
	adapter.HandleUsage(ctx, coreusage.Record{
		Provider: "test-provider",
		Model:    "test-model",
	})
	recCtx := <-plugin.captured
	if recCtx.APIKey != "sk-ctx-native" {
		t.Fatalf("recCtx.APIKey = %q, want sk-ctx-native", recCtx.APIKey)
	}
	if !recCtx.IsNativeKey {
		t.Fatalf("recCtx.IsNativeKey = false, want true")
	}
	if recCtx.AccessProvider != "config-inline" {
		t.Fatalf("recCtx.AccessProvider = %q, want config-inline", recCtx.AccessProvider)
	}
}

func TestUsageAdapterDeliversClaudeStreamingAndNonStreamingCacheCreationTTL(t *testing.T) {
	plugin := &capturingUsagePlugin{captured: make(chan pluginapi.UsageRecord, 2)}
	host := newHostWithRecords(capabilityRecord{
		id: "usage-claude-ttl",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		}},
	})
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-claude-ttl",
		plugin:   plugin,
	}

	// Non-streaming Claude usage payload with 5m + 1h breakdown.
	nonStreamDetail := helps.ParseClaudeUsage([]byte(`{
		"usage": {
			"input_tokens": 100,
			"output_tokens": 50,
			"cache_creation_input_tokens": 1500,
			"cache_creation": {
				"ephemeral_5m_input_tokens": 1000,
				"ephemeral_1h_input_tokens": 500
			}
		}
	}`))
	adapter.HandleUsage(context.Background(), coreusage.Record{
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Stream:   false,
		Detail:   nonStreamDetail,
	})
	recNonStream := <-plugin.captured
	if recNonStream.Detail.CacheCreationTokens != 1500 {
		t.Fatalf("non-stream CacheCreationTokens = %d, want 1500", recNonStream.Detail.CacheCreationTokens)
	}
	if recNonStream.Detail.CacheCreation5mTokens == nil || *recNonStream.Detail.CacheCreation5mTokens != 1000 {
		t.Fatalf("non-stream CacheCreation5mTokens = %v, want 1000", recNonStream.Detail.CacheCreation5mTokens)
	}
	if recNonStream.Detail.CacheCreation1hTokens == nil || *recNonStream.Detail.CacheCreation1hTokens != 500 {
		t.Fatalf("non-stream CacheCreation1hTokens = %v, want 500", recNonStream.Detail.CacheCreation1hTokens)
	}

	// Streaming Claude SSE events with 5m=0 and 1h=45045 preserved across message_start + message_delta.
	var streamBuf helps.StreamUsageBuffer
	streamBuf.ObserveClaudeStream([]byte(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":16,"cache_creation_input_tokens":45045,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":45045},"output_tokens":4}}}`))
	streamBuf.ObserveClaudeStream([]byte(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":24}}`))
	streamDetail, ok := streamBuf.Detail()
	if !ok {
		t.Fatal("expected streaming Claude usage detail")
	}
	adapter.HandleUsage(context.Background(), coreusage.Record{
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Stream:   true,
		Detail:   streamDetail,
	})
	recStream := <-plugin.captured
	if recStream.Detail.CacheCreationTokens != 45045 {
		t.Fatalf("stream CacheCreationTokens = %d, want 45045", recStream.Detail.CacheCreationTokens)
	}
	if recStream.Detail.CacheCreation5mTokens == nil || *recStream.Detail.CacheCreation5mTokens != 0 {
		t.Fatalf("stream CacheCreation5mTokens = %v, want explicit 0", recStream.Detail.CacheCreation5mTokens)
	}
	if recStream.Detail.CacheCreation1hTokens == nil || *recStream.Detail.CacheCreation1hTokens != 45045 {
		t.Fatalf("stream CacheCreation1hTokens = %v, want 45045", recStream.Detail.CacheCreation1hTokens)
	}
}

func TestExecutorAdapterExecuteAttributesResponsesUsageToSelectedAuth(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-responses")
	registerTestUsagePlugin(t, "test-executor-adapter-responses-auth-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-responses"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider-responses",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"resp_1","object":"response","service_tier":"default","usage":{"input_tokens":34,"output_tokens":499,"total_tokens":533}}`),
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		[]sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	)
	adapter.provider = "plugin-provider-responses"

	auth := &coreauth.Auth{
		ID:         "auth-responses-1",
		Provider:   "plugin-provider-responses",
		FileName:   "auth-responses-1.json",
		Attributes: map[string]string{"type": "oauth"},
	}
	req := coreexecutor.Request{
		Model:   "deepseek/deepseek-v4.1-flash",
		Payload: []byte(`{"model":"deepseek/deepseek-v4.1-flash","input":"Write me a poem"}`),
	}
	opts := coreexecutor.Options{
		Stream:         false,
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	ctx := coreusage.WithStream(context.Background(), false)
	resp, errExecute := adapter.Execute(ctx, auth, req, opts)
	if errExecute != nil {
		t.Fatalf("adapter.Execute returned unexpected error: %v", errExecute)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("adapter.Execute returned empty payload")
	}

	rec := plugin.waitRecord(t, 200*time.Millisecond)
	if rec.AuthID != auth.ID {
		t.Errorf("AuthID = %q, want %q", rec.AuthID, auth.ID)
	}
	if rec.Stream {
		t.Errorf("Stream = true, want false")
	}
	if rec.Detail.InputTokens != 34 || rec.Detail.OutputTokens != 499 || rec.Detail.TotalTokens != 533 {
		t.Errorf("usage = %+v, want input=34 output=499 total=533", rec.Detail)
	}
}

func TestExecutorAdapterExecuteStreamLargeSSELineKeepsUsage(t *testing.T) {
	plugin := newTestUsageCapturePlugin("plugin-provider-bigline")
	registerTestUsagePlugin(t, "test-executor-adapter-bigline-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-bigline"})
	host := newHostWithRecords(executorRecord)

	echo := strings.Repeat("i", 70*1024)
	terminal := `event: response.completed` + "\n" +
		`data: {"type":"response.completed","response":{"instructions":"` + echo +
		`","usage":{"input_tokens":7000,"output_tokens":30,"total_tokens":7030}}}` + "\n\n"
	prefix := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"
	whole := prefix + terminal

	// The first read ends 66KB into the terminal data line: more than 64KB
	// has accumulated and the newline has not arrived yet.
	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 4)
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(whole[:66000])}
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(whole[66000:])}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: "plugin-provider-bigline",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		[]sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	)
	adapter.provider = "plugin-provider-bigline"

	auth := &coreauth.Auth{ID: "auth-bigline-1", Provider: "plugin-provider-bigline"}
	req := coreexecutor.Request{Model: "test-model", Payload: []byte(`{"model":"test-model","stream":true}`)}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}

	streamRes, errExecuteStream := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if errExecuteStream != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", errExecuteStream)
	}
	var got strings.Builder
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		got.Write(chunk.Payload)
	}
	if got.String() != whole {
		t.Fatal("payload was altered")
	}

	rec := plugin.waitRecord(t, 500*time.Millisecond)
	if rec.Detail.InputTokens != 7000 || rec.Detail.OutputTokens != 30 || rec.Detail.TotalTokens != 7030 {
		t.Errorf("got usage input=%d output=%d total=%d, want input=7000 output=30 total=7030: "+
			"the terminal frame's usage was dropped",
			rec.Detail.InputTokens, rec.Detail.OutputTokens, rec.Detail.TotalTokens)
	}
}

type endToEndSelectionTestExecutor struct {
	provider      string
	execute       func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	executeStream func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
}

func (e *endToEndSelectionTestExecutor) Identifier() string { return e.provider }

func (e *endToEndSelectionTestExecutor) Execute(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	if e.execute != nil {
		return e.execute(ctx, auth, req, opts)
	}
	return coreexecutor.Response{}, nil
}

func (e *endToEndSelectionTestExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if e.executeStream != nil {
		return e.executeStream(ctx, auth, req, opts)
	}
	return nil, nil
}

func (e *endToEndSelectionTestExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *endToEndSelectionTestExecutor) CountTokens(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *endToEndSelectionTestExecutor) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestSchedulerPickAndUsageRecordShareSelectionIDEndToEnd(t *testing.T) {
	provider := "selection-e2e-provider"
	model := "selection-e2e-model"

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("auth-e2e-1", provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient("auth-e2e-1")
	})

	pickSelectionIDs := make(chan string, 32)
	usageRecords := make(chan pluginapi.UsageRecord, 32)

	host := newHostWithRecords(capabilityRecord{
		id:       "routing-usage-plugin",
		priority: 10,
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			Scheduler: schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
				selID, _ := req.Options.Metadata[pluginapi.SelectionIDMetadataKey].(string)
				pickSelectionIDs <- selID
				return pluginapi.SchedulerPickResponse{
					Handled: true,
					AuthID:  "auth-e2e-1",
				}, nil
			}),
			UsagePlugin: usagePluginFunc(func(ctx context.Context, record pluginapi.UsageRecord) {
				if record.Provider == provider {
					usageRecords <- record
				}
			}),
		}},
	})
	host.RegisterUsagePlugins()
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin("plugin:routing-usage-plugin", noopUsagePlugin{})
	})

	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetRetryConfig(1, 0, 0)
	coreauth.SetQuotaCooldownDisabled(true)
	t.Cleanup(func() { coreauth.SetQuotaCooldownDisabled(false) })
	manager.SetPluginScheduler(host)

	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{ID: "auth-e2e-1", Provider: provider}); errReg != nil {
		t.Fatalf("Register(auth-e2e-1) error = %v", errReg)
	}

	attemptCount := 0
	streamRelease := make(chan struct{})
	manager.RegisterExecutor(&endToEndSelectionTestExecutor{
		provider: provider,
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			reporter := helps.NewUsageReporter(ctx, provider, req.Model, auth)
			if opts.Metadata["mode"] == "retry-429-once" {
				attemptCount++
				if attemptCount == 1 {
					reporter.PublishFailure(ctx, &coreauth.Error{Code: "rate_limited", Message: "429", HTTPStatus: http.StatusTooManyRequests, Retryable: true})
					return coreexecutor.Response{}, &coreauth.Error{Code: "rate_limited", Message: "429", HTTPStatus: http.StatusTooManyRequests, Retryable: true}
				}
			}
			reporter.Publish(ctx, coreusage.Detail{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
		executeStream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			reporter := helps.NewUsageReporter(ctx, provider, req.Model, auth)
			ch := make(chan coreexecutor.StreamChunk, 1)
			ch <- coreexecutor.StreamChunk{Payload: []byte("data: chunk\n\n")}
			go func() {
				<-streamRelease
				close(ch)
				// Delayed asynchronous usage publication after other requests have run.
				reporter.Publish(context.Background(), coreusage.Detail{InputTokens: 20, OutputTokens: 10, TotalTokens: 30})
			}()
			return &coreexecutor.StreamResult{Chunks: ch}, nil
		},
	})

	// 1. Single credential outer retry after 429: two Picks, two distinct SelectionIDs, each matching its UsageRecord.
	traceCtx := logging.WithRequestID(context.Background(), "trace-429")
	_, errExec := manager.Execute(traceCtx, []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{
		Metadata: map[string]any{"mode": "retry-429-once"},
	})
	if errExec != nil {
		t.Fatalf("Execute(retry-429-once) error = %v", errExec)
	}
	pick1 := <-pickSelectionIDs
	pick2 := <-pickSelectionIDs
	if pick1 == "" || pick2 == "" || pick1 == pick2 {
		t.Fatalf("outer retry pick SelectionIDs = (%q, %q), want two distinct non-empty IDs", pick1, pick2)
	}

	rec1 := waitPluginUsageRecord(t, usageRecords)
	rec2 := waitPluginUsageRecord(t, usageRecords)
	if rec1.SelectionID != pick1 || !rec1.Failed {
		t.Fatalf("first UsageRecord = (SelectionID=%q, Failed=%v), want (%q, true)", rec1.SelectionID, rec1.Failed, pick1)
	}
	if rec2.SelectionID != pick2 || rec2.Failed {
		t.Fatalf("second UsageRecord = (SelectionID=%q, Failed=%v), want (%q, false)", rec2.SelectionID, rec2.Failed, pick2)
	}
	if rec1.RequestID == rec2.RequestID {
		t.Fatalf("UsageRecord RequestIDs should remain distinct: %q", rec1.RequestID)
	}

	// 2. Concurrent requests and delayed asynchronous streaming usage keep their own SelectionIDs.
	sharedOpts := coreexecutor.Options{Stream: true, Metadata: map[string]any{"shared": "true"}}
	streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, sharedOpts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	streamPickID := <-pickSelectionIDs

	// Run a concurrent non-streaming request while the stream is still open and its usage has not been published.
	if _, errConcurrent := manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{Metadata: sharedOpts.Metadata}); errConcurrent != nil {
		t.Fatalf("concurrent Execute() error = %v", errConcurrent)
	}
	concurrentPickID := <-pickSelectionIDs
	if streamPickID == "" || concurrentPickID == "" || streamPickID == concurrentPickID {
		t.Fatalf("streamPickID=%q concurrentPickID=%q, want distinct non-empty IDs", streamPickID, concurrentPickID)
	}

	concurrentRec := waitPluginUsageRecord(t, usageRecords)
	if concurrentRec.SelectionID != concurrentPickID {
		t.Fatalf("concurrent UsageRecord.SelectionID = %q, want %q", concurrentRec.SelectionID, concurrentPickID)
	}

	close(streamRelease)
	for range streamRes.Chunks {
	}
	streamRec := waitPluginUsageRecord(t, usageRecords)
	if streamRec.SelectionID != streamPickID {
		t.Fatalf("delayed stream UsageRecord.SelectionID = %q, want %q", streamRec.SelectionID, streamPickID)
	}
}

func waitPluginUsageRecord(t *testing.T, ch <-chan pluginapi.UsageRecord) pluginapi.UsageRecord {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pluginapi.UsageRecord")
		return pluginapi.UsageRecord{}
	}
}

func TestExecutorAdapterPropagatesAttributionAndPluginExecutorType(t *testing.T) {
	plugin := newTestUsageCapturePlugin("")
	registerTestUsagePlugin(t, "test-executor-adapter-plugin-type", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "custom-plugin-id"})
	host := newHostWithRecords(executorRecord)

	exec := &fakeExecutor{
		identifier: "plugin-provider",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload:  []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`),
				Metadata: map[string]any{"k": "v"},
				Attribution: &pluginapi.UsageAttribution{
					AuthIndex: " idx-1 ",
					AuthType:  " oauth ",
					Source:    " acct@example.com ",
				},
			}, nil
		},
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			ch := make(chan pluginapi.ExecutorStreamChunk, 1)
			ch <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
			close(ch)
			return pluginapi.ExecutorStreamResponse{
				Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
				Attribution: &pluginapi.UsageAttribution{
					AuthIndex: "idx-stream",
					AuthType:  "api_key",
					Source:    "stream-acct",
				},
				Chunks: ch,
			}, nil
		},
	}

	executorRecord.plugin.Capabilities.Executor = exec
	executorRecord.plugin.Capabilities.ExecutorInputFormats = []string{"openai"}
	executorRecord.plugin.Capabilities.ExecutorOutputFormats = []string{"openai"}
	host = newHostWithRecords(executorRecord)
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)

	req := coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}

	_, attr, errExec := host.ExecutePluginExecutorWithAttribution(context.Background(), "custom-plugin-id", req, opts)
	if errExec != nil {
		t.Fatalf("ExecutePluginExecutorWithAttribution error = %v", errExec)
	}
	if attr == nil ||
		attr.AuthIndex != " idx-1 " ||
		attr.AuthType != " oauth " ||
		attr.Source != " acct@example.com " {
		t.Fatalf("attr = %+v", attr)
	}

	streamRes, streamAttr, errStream := host.ExecutePluginExecutorStreamWithAttribution(context.Background(), "custom-plugin-id", req, opts)
	if errStream != nil {
		t.Fatalf("ExecutePluginExecutorStreamWithAttribution error = %v", errStream)
	}
	if streamAttr == nil ||
		streamAttr.AuthIndex != "idx-stream" ||
		streamAttr.AuthType != "api_key" ||
		streamAttr.Source != "stream-acct" {
		t.Fatalf("streamAttr = %+v", streamAttr)
	}
	for range streamRes.Chunks {
	}

	// Verify auth-backed executions report "plugin:<id>", preserve auth credentials, and apply source attribution.
	auth := &coreauth.Auth{
		ID:         "auth-1",
		Provider:   "plugin-provider",
		FileName:   "auth-1.json",
		Attributes: map[string]string{coreauth.AttributeAuthKind: "oauth"},
	}
	if _, errAuthExec := adapter.Execute(context.Background(), auth, req, opts); errAuthExec != nil {
		t.Fatalf("Execute(auth!=nil) error = %v", errAuthExec)
	}
	rec := plugin.waitRecord(t, 2*time.Second)
	if rec.ExecutorType != "plugin:custom-plugin-id" ||
		rec.Provider != "plugin-provider" ||
		rec.AuthID != "auth-1" ||
		rec.AuthIndex != auth.EnsureIndex() ||
		rec.AuthType != "oauth" ||
		rec.Source != "acct@example.com" {
		t.Fatalf("auth-backed Execute rec = %+v", rec)
	}

	authStreamRes, errAuthStream := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if errAuthStream != nil {
		t.Fatalf("ExecuteStream(auth!=nil) error = %v", errAuthStream)
	}
	for range authStreamRes.Chunks {
	}
	streamRec := plugin.waitRecord(t, 2*time.Second)
	if streamRec.ExecutorType != "plugin:custom-plugin-id" ||
		streamRec.Provider != "plugin-provider" ||
		streamRec.AuthID != "auth-1" ||
		streamRec.AuthIndex != auth.EnsureIndex() ||
		streamRec.AuthType != "oauth" ||
		streamRec.Source != "stream-acct" {
		t.Fatalf("auth-backed ExecuteStream rec = %+v", streamRec)
	}
}

func TestExecutorAdapterExecuteStreamClientDisconnectAfterTerminalChunkPublishesSuccess(t *testing.T) {
	tests := []struct {
		name           string
		provider       string
		outputFormat   sdktranslator.Format
		requestFormat  sdktranslator.Format
		chunks         []string
		terminalMarker string
		withDelivery   bool
		wantInput      int64
		wantOutput     int64
		wantTotal      int64
	}{
		{
			name:          "gemini_to_responses_with_stream_delivery_cancel",
			provider:      "plugin-term-disconnect-responses",
			outputFormat:  sdktranslator.FormatGemini,
			requestFormat: sdktranslator.FormatOpenAIResponse,
			chunks: []string{
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}\n\n",
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":120,\"candidatesTokenCount\":45,\"totalTokenCount\":165}}\n\n",
			},
			terminalMarker: "response.completed",
			withDelivery:   true,
			wantInput:      120,
			wantOutput:     45,
			wantTotal:      165,
		},
		{
			name:          "gemini_same_format_plain_cancel",
			provider:      "plugin-term-disconnect-gemini",
			outputFormat:  sdktranslator.FormatGemini,
			requestFormat: sdktranslator.FormatGemini,
			chunks: []string{
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"done\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":30,\"candidatesTokenCount\":12,\"totalTokenCount\":42}}\n\n",
			},
			terminalMarker: "\"finishReason\":\"STOP\"",
			withDelivery:   false,
			wantInput:      30,
			wantOutput:     12,
			wantTotal:      42,
		},
		{
			name:          "claude_same_format_plain_cancel",
			provider:      "plugin-term-disconnect-claude",
			outputFormat:  sdktranslator.FormatClaude,
			requestFormat: sdktranslator.FormatClaude,
			chunks: []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":50,\"output_tokens\":0}}}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			},
			terminalMarker: "\"message_stop\"",
			withDelivery:   false,
			wantInput:      50,
			wantOutput:     25,
			wantTotal:      75,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plugin := newTestUsageCapturePlugin(tc.provider)
			registerTestUsagePlugin(t, "test-plugin-term-disconnect-"+tc.name, plugin)

			executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-" + tc.name})
			host := newHostWithRecords(executorRecord)

			streamChunks := make(chan pluginapi.ExecutorStreamChunk)
			upstreamRelease := make(chan struct{})
			defer close(upstreamRelease)

			exec := &fakeExecutor{
				identifier: tc.provider,
				executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
					go func() {
						defer close(streamChunks)
						for _, payload := range tc.chunks {
							select {
							case streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(payload)}:
							case <-ctx.Done():
								return
							}
						}
						// Keep the plugin stream open after emitting the terminal chunk to
						// simulate post-emit cleanup while the client disconnects first.
						select {
						case <-ctx.Done():
						case <-upstreamRelease:
						}
					}()
					return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
				},
			}

			adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
				[]sdktranslator.Format{tc.outputFormat},
				[]sdktranslator.Format{tc.outputFormat},
			)
			adapter.provider = tc.provider

			auth := &coreauth.Auth{
				ID:       "auth-" + tc.name,
				Provider: tc.provider,
			}

			baseCtx := context.Background()
			var finishDelivery func(error)
			if tc.withDelivery {
				baseCtx, finishDelivery = coreusage.WithStreamDelivery(baseCtx)
				defer finishDelivery(context.Canceled)
			}
			ctx, cancel := context.WithCancel(baseCtx)
			defer cancel()

			streamRes, err := adapter.ExecuteStream(ctx, auth, coreexecutor.Request{
				Model:   "test-model",
				Payload: []byte("{\"model\":\"test-model\",\"stream\":true}"),
			}, coreexecutor.Options{
				SourceFormat:   tc.requestFormat,
				ResponseFormat: tc.requestFormat,
				Stream:         true,
			})
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}

			sawTerminal := false
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("unexpected chunk error: %v", chunk.Err)
				}
				if strings.Contains(string(chunk.Payload), tc.terminalMarker) {
					sawTerminal = true
					if finishDelivery != nil {
						finishDelivery(context.Canceled)
					}
					cancel()
					break
				}
			}
			if !sawTerminal {
				t.Fatalf("did not observe terminal marker %q before stream ended", tc.terminalMarker)
			}

			rec := plugin.waitRecord(t, 2*time.Second)
			if rec.Failed {
				t.Fatalf("rec.Failed = true (status=%d, body=%q), want false", rec.Fail.StatusCode, rec.Fail.Body)
			}
			if rec.Detail.InputTokens != tc.wantInput || rec.Detail.OutputTokens != tc.wantOutput || rec.Detail.TotalTokens != tc.wantTotal {
				t.Fatalf("rec.Detail = %+v, want input=%d output=%d total=%d", rec.Detail, tc.wantInput, tc.wantOutput, tc.wantTotal)
			}
		})
	}
}

func TestExecutorAdapterExecuteStreamClientDisconnectBeforeTerminalChunkPublishesFailure(t *testing.T) {
	const provider = "plugin-early-disconnect"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-early-disconnect", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-early-disconnect"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk)
	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			go func() {
				defer close(streamChunks)
				select {
				case streamChunks <- pluginapi.ExecutorStreamChunk{
					Payload: []byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n"),
				}:
				case <-ctx.Done():
					return
				}
				<-ctx.Done()
			}()
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "auth-early-disconnect", Provider: provider}
	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	defer finishDelivery(context.Canceled)
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	streamRes, err := adapter.ExecuteStream(ctx, auth, coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte("{\"model\":\"test-model\",\"stream\":true}"),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	// Receive first non-terminal chunk, then cancel before any terminal event is delivered.
	if _, ok := <-streamRes.Chunks; !ok {
		t.Fatal("expected initial non-terminal chunk")
	}
	finishDelivery(context.Canceled)
	cancel()

	rec := plugin.waitRecord(t, 2*time.Second)
	if !rec.Failed {
		t.Fatal("rec.Failed = false, want true")
	}
	if rec.Fail.StatusCode != clienterror.StatusClientClosedRequest {
		t.Fatalf("rec.Fail.StatusCode = %d, want %d", rec.Fail.StatusCode, clienterror.StatusClientClosedRequest)
	}
}

func TestExecutorAdapterExecuteStreamDeliveryErrorAfterTerminalChunkPublishesFailure(t *testing.T) {
	const provider = "plugin-term-flush-error"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-term-flush-error", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-term-flush-error"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 1)
	streamChunks <- pluginapi.ExecutorStreamChunk{
		Payload: []byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":15,\"candidatesTokenCount\":5,\"totalTokenCount\":20}}\n\n"),
	}
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "auth-term-flush-error", Provider: provider}
	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	streamRes, err := adapter.ExecuteStream(ctx, auth, coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte("{\"model\":\"test-model\",\"stream\":true}"),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	for range streamRes.Chunks {
	}
	finishDelivery(io.ErrClosedPipe)

	rec := plugin.waitRecord(t, 2*time.Second)
	if !rec.Failed {
		t.Fatal("rec.Failed = false, want true on non-canceled delivery error")
	}
}

func TestExecutorAdapterEmptyStreamReleasesDeliverySupportBeforeConsumerAck(t *testing.T) {
	const provider = "plugin-empty-release-support"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-empty-release-support", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-empty-release-support"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk)
	close(streamChunks)

	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "auth-empty-release-support", Provider: provider}
	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	defer finishDelivery(nil)

	streamRes, err := adapter.ExecuteStream(deliveryCtx, auth, coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte("{\"model\":\"test-model\",\"stream\":true}"),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	for range streamRes.Chunks {
	}

	// Before downstream acknowledges delivery (e.g., while AuthManager retries onto
	// another executor), the abandoned empty attempt must already have released
	// StreamDeliverySupported.
	if coreusage.StreamDeliverySupported(deliveryCtx) {
		t.Fatal("StreamDeliverySupported(deliveryCtx) = true after abandoned empty stream closed, want false")
	}
	finishDelivery(nil)
	_ = plugin.waitRecord(t, 2*time.Second)
}

func TestExecutorAdapterErrorChunkReleasesDeliverySupportBeforeChunkRead(t *testing.T) {
	const provider = "plugin-errchunk-release-support"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-errchunk-release-support", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-errchunk-release-support"})
	host := newHostWithRecords(executorRecord)

	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 1)
	streamChunks <- pluginapi.ExecutorStreamChunk{Err: errors.New("bootstrap failed")}

	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "auth-errchunk-release-support", Provider: provider}
	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	defer finishDelivery(nil)

	streamRes, err := adapter.ExecuteStream(deliveryCtx, auth, coreexecutor.Request{
		Model:   "test-model",
		Payload: []byte("{\"model\":\"test-model\",\"stream\":true}"),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	chunk, ok := <-streamRes.Chunks
	if !ok || chunk.Err == nil {
		t.Fatalf("first chunk = (%+v, ok=%v), want error chunk", chunk, ok)
	}
	// Before streamChunks even closes or downstream acknowledges delivery, reading
	// the error chunk must already observe StreamDeliverySupported == false so an
	// immediate AuthManager retry cannot inherit early-cancel support.
	if coreusage.StreamDeliverySupported(deliveryCtx) {
		t.Fatal("StreamDeliverySupported(deliveryCtx) = true after error chunk read, want false")
	}

	close(streamChunks)
	for range streamRes.Chunks {
	}
	finishDelivery(nil)
	_ = plugin.waitRecord(t, 2*time.Second)
}

func TestExecutorAdapterPropagatesUsageMeasurementsNonStreamAndStream(t *testing.T) {
	const provider = "plugin-metered-usage"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-metered-usage", plugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
	host := newHostWithRecords(executorRecord)

	credits := 0.01
	zeroVal := 0.0
	exec := &fakeExecutor{
		identifier: provider,
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"credit":0.01}}`),
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credits, Unit: "credits"},
					{Name: "zero_check", Value: &zeroVal, Unit: "credits"},
					{Name: "missing_value", Value: nil, Unit: "credits"},
				},
			}, nil
		},
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			ch := make(chan pluginapi.ExecutorStreamChunk, 3)
			ch <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")}
			ch <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: {\"choices\":[],\"usage\":{\"credit\":0.01}}\n\n"),
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credits, Unit: "credits"},
				},
			}
			ch <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
			close(ch)
			return pluginapi.ExecutorStreamResponse{
				Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
				Chunks:  ch,
			}, nil
		},
	}

	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "auth-workbuddy-1", Provider: provider}
	req := coreexecutor.Request{
		Model:   "workbuddy-model",
		Payload: []byte(`{"model":"workbuddy-model","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}

	if _, errExec := adapter.Execute(context.Background(), auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	nonStreamRec := plugin.waitRecord(t, 2*time.Second)
	if nonStreamRec.Detail.InputTokens != 10 || nonStreamRec.Detail.OutputTokens != 5 || nonStreamRec.Detail.TotalTokens != 15 {
		t.Fatalf("non-stream tokens = %+v, want 10/5/15", nonStreamRec.Detail)
	}
	nonStreamMeasurements := nonStreamRec.Detail.MeasurementSlice()
	if len(nonStreamMeasurements) != 2 {
		t.Fatalf("non-stream measurements = %+v, want 2 entries", nonStreamMeasurements)
	}
	if nonStreamMeasurements[0].Name != "workbuddy:credits" ||
		nonStreamMeasurements[0].Value == nil ||
		*nonStreamMeasurements[0].Value != 0.01 ||
		nonStreamMeasurements[0].Unit != "credits" {
		t.Fatalf("non-stream measurement[0] = %+v", nonStreamMeasurements[0])
	}
	if nonStreamMeasurements[1].Name != "workbuddy:zero_check" ||
		nonStreamMeasurements[1].Value == nil ||
		*nonStreamMeasurements[1].Value != 0 {
		t.Fatalf("non-stream measurement[1] = %+v, want explicit 0", nonStreamMeasurements[1])
	}

	streamRes, errStream := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for range streamRes.Chunks {
	}
	streamRec := plugin.waitRecord(t, 2*time.Second)
	if streamRec.Detail.InputTokens != 0 || streamRec.Detail.OutputTokens != 0 || streamRec.Detail.TotalTokens != 0 {
		t.Fatalf("stream tokens = %+v, want untouched zero tokens", streamRec.Detail)
	}
	streamMeasurements := streamRec.Detail.MeasurementSlice()
	if len(streamMeasurements) != 1 ||
		streamMeasurements[0].Name != "workbuddy:credits" ||
		streamMeasurements[0].Value == nil ||
		*streamMeasurements[0].Value != 0.01 ||
		streamMeasurements[0].Unit != "credits" {
		t.Fatalf("stream measurements = %+v, want workbuddy:credits=0.01", streamMeasurements)
	}
}

func TestExecutorAdapterStreamUsageMeasurementsCoexistWithTokensAndFilterEmptyChunks(t *testing.T) {
	provider := "workbuddy-coexist"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-executor-usage-measurements-coexist", plugin)

	credit := 0.015
	zero := 0.0
	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy-plugin"})
	host := newHostWithRecords(executorRecord)
	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			chunks := make(chan pluginapi.ExecutorStreamChunk, 4)
			chunks <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"),
			}
			chunks <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-2\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4,\"total_tokens\":14}}\n\n"),
			}
			chunks <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: [DONE]\n\n"),
			}
			// End-of-stream measurement-only chunk (as emitted by host.stream.close).
			chunks <- pluginapi.ExecutorStreamChunk{
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credit, Unit: "credits"},
					{Name: "workbuddy.zero", Value: &zero},
					{Name: "omitted_value", Value: nil},
				},
			}
			close(chunks)
			return pluginapi.ExecutorStreamResponse{
				Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
				Chunks:  chunks,
			}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "wb-auth-2", Provider: provider}
	req := coreexecutor.Request{Model: "wb-model", Payload: []byte(`{"model":"wb-model","stream":true}`)}
	streamRes, errStream := adapter.ExecuteStream(context.Background(), auth, req, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	var receivedPayloads int
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		if len(chunk.Payload) == 0 {
			t.Fatalf("empty measurement-only chunk leaked downstream")
		}
		receivedPayloads++
	}
	if receivedPayloads != 2 {
		t.Fatalf("receivedPayloads = %d, want 2 data chunks (measurement-only close chunk must be filtered)", receivedPayloads)
	}

	rec := plugin.waitRecord(t, 2*time.Second)
	if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 4 || rec.Detail.TotalTokens != 14 {
		t.Fatalf("tokens = %+v, want 10/4/14 untouched", rec.Detail)
	}
	gotMeasurements := rec.Detail.MeasurementSlice()
	if len(gotMeasurements) != 2 {
		t.Fatalf("measurements = %+v, want 2 valid measurements", gotMeasurements)
	}
	if gotMeasurements[0].Name != "workbuddy-plugin:credits" || *gotMeasurements[0].Value != 0.015 || gotMeasurements[0].Unit != "credits" {
		t.Fatalf("measurement[0] = %+v, want workbuddy-plugin:credits=0.015", gotMeasurements[0])
	}
	if gotMeasurements[1].Name != "workbuddy-plugin:workbuddy.zero" || gotMeasurements[1].Value == nil || *gotMeasurements[1].Value != 0 {
		t.Fatalf("measurement[1] = %+v, want workbuddy-plugin:workbuddy.zero=0", gotMeasurements[1])
	}
}

func TestExecutorAdapterStreamFailurePreservesUsageMeasurements(t *testing.T) {
	provider := "workbuddy-fail"
	plugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-plugin-executor-usage-measurements-fail", plugin)

	credit := 0.005
	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
	host := newHostWithRecords(executorRecord)
	exec := &fakeExecutor{
		identifier: provider,
		executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			chunks := make(chan pluginapi.ExecutorStreamChunk, 2)
			chunks <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"),
			}
			chunks <- pluginapi.ExecutorStreamChunk{
				Err: errors.New("upstream interrupted"),
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
				},
			}
			close(chunks)
			return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = provider

	auth := &coreauth.Auth{ID: "wb-auth-fail", Provider: provider}
	streamRes, errStream := adapter.ExecuteStream(context.Background(), auth, coreexecutor.Request{Model: "wb-model"}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var gotErr error
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected stream chunk error")
	}

	rec := plugin.waitRecord(t, 2*time.Second)
	if !rec.Failed {
		t.Fatalf("rec.Failed = false, want true")
	}
	failedMeasurements := rec.Detail.MeasurementSlice()
	if len(failedMeasurements) != 1 || *failedMeasurements[0].Value != 0.005 {
		t.Fatalf("failed record measurements = %+v, want 0.005", failedMeasurements)
	}
}

func TestExecutorAdapterDirectCollectorCapturesMeasurementsAndFiltersEmptyChunks(t *testing.T) {
	credit := 0.04
	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
	host := newHostWithRecords(executorRecord)
	exec := &fakeExecutor{
		identifier: "workbuddy",
		execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"resp-direct"}`),
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credit, Unit: "credits"},
				},
			}, nil
		},
		executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			chunks := make(chan pluginapi.ExecutorStreamChunk, 3)
			chunks <- pluginapi.ExecutorStreamChunk{
				Payload: []byte("data: {\"id\":\"chatcmpl-direct\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"),
			}
			chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
			chunks <- pluginapi.ExecutorStreamChunk{
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: &credit, Unit: "credits"},
				},
			}
			close(chunks)
			return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, exec,
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "workbuddy"

	nonStreamCtx, nonStreamCollector := helps.WithPluginUsageMeasurementCollector(context.Background())
	if _, errExec := adapter.Execute(nonStreamCtx, nil, coreexecutor.Request{Model: "wb-model"}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	nonStreamGot := nonStreamCollector.Snapshot()
	if len(nonStreamGot) != 1 || nonStreamGot[0].Name != "workbuddy:credits" || *nonStreamGot[0].Value != 0.04 {
		t.Fatalf("non-stream collector = %+v, want workbuddy:credits=0.04", nonStreamGot)
	}

	streamCtx, streamCollector := helps.WithPluginUsageMeasurementCollector(context.Background())
	streamRes, errStream := adapter.ExecuteStream(streamCtx, nil, coreexecutor.Request{Model: "wb-model"}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	count := 0
	for chunk := range streamRes.Chunks {
		if len(chunk.Payload) == 0 {
			t.Fatal("empty measurement-only chunk leaked on direct path")
		}
		count++
	}
	if count != 1 {
		t.Fatalf("stream payload count = %d, want 1", count)
	}
	streamGot := streamCollector.Snapshot()
	if len(streamGot) != 1 || streamGot[0].Name != "workbuddy:credits" || *streamGot[0].Value != 0.04 {
		t.Fatalf("stream collector = %+v, want workbuddy:credits=0.04", streamGot)
	}
}

type mutatingUsageConsumer struct {
	mu      sync.Mutex
	records []pluginapi.UsageRecord
	mutate  bool
}

func (c *mutatingUsageConsumer) HandleUsage(_ context.Context, record pluginapi.UsageRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, record)
	if c.mutate && record.Detail.Measurements != nil && len(*record.Detail.Measurements) > 0 {
		items := *record.Detail.Measurements
		if items[0].Value != nil {
			*items[0].Value = 999
		}
	}
}

func TestUsageAdapterAndExternalDeliveryDeepCloneMeasurements(t *testing.T) {
	first := &mutatingUsageConsumer{mutate: true}
	second := &mutatingUsageConsumer{}

	host := newHostWithRecords(
		capabilityRecord{
			id: "consumer-1",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{UsagePlugin: first},
			},
		},
		capabilityRecord{
			id: "consumer-2",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{UsagePlugin: second},
			},
		},
	)

	credit := 0.01
	externalMeasurements := []pluginapi.UsageMeasurement{
		{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
	}
	externalRecord := pluginapi.UsageRecord{
		Provider: "workbuddy",
		Detail: pluginapi.UsageDetail{
			Measurements: &externalMeasurements,
		},
	}
	if errHandle := host.HandleUsage(context.Background(), externalRecord); errHandle != nil {
		t.Fatalf("Host.HandleUsage() error = %v", errHandle)
	}
	if credit != 0.01 {
		t.Fatalf("caller measurement mutated to %v, want 0.01", credit)
	}
	if len(second.records) != 1 {
		t.Fatalf("second consumer records = %d, want 1", len(second.records))
	}
	secondMeasurements := second.records[0].Detail.MeasurementSlice()
	if len(secondMeasurements) != 1 || secondMeasurements[0].Value == nil || *secondMeasurements[0].Value != 0.01 {
		t.Fatalf("second consumer saw mutated value: %+v", secondMeasurements)
	}

	// Verify local usageAdapter deep-clones coreusage.Record.Detail.Measurements.
	coreVal := 0.02
	adapter := &usageAdapter{host: host, pluginID: "consumer-1", plugin: first}
	adapter.HandleUsage(context.Background(), coreusage.Record{
		Provider: "workbuddy",
		Detail: coreusage.Detail{
			Measurements: coreusage.MeasurementsPtr([]coreusage.Measurement{
				{Name: "workbuddy.credits", Value: &coreVal, Unit: "credits"},
			}),
		},
	})
	if coreVal != 0.02 {
		t.Fatalf("core usage record measurement mutated to %v, want 0.02", coreVal)
	}
}

func TestStreamBridgeCloseMeasurementsSurvivePostTerminalCancel(t *testing.T) {
	credit := 0.01
	terminalPayload := []byte("data: {\"id\":\"chatcmpl-term\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
	secondPayload := []byte("data: {\"id\":\"chatcmpl-term\",\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n")
	queuedPayload := []byte("data: {\"id\":\"chatcmpl-term\",\"choices\":[{\"delta\":{\"content\":\"unread\"}}]}\n\n")

	ownerCtx := withHostCallbackPluginID(context.Background(), "workbuddy")
	emitChunk := func(t *testing.T, host *Host, streamID string, payload []byte) {
		t.Helper()
		raw, errMarshal := json.Marshal(rpcStreamEmitRequest{
			StreamID: streamID,
			Payload:  payload,
		})
		if errMarshal != nil {
			t.Fatalf("marshal emit: %v", errMarshal)
		}
		if _, errEmit := host.callHostStreamEmit(ownerCtx, raw); errEmit != nil {
			t.Fatalf("callHostStreamEmit: %v", errEmit)
		}
	}

	closeWithMeasurement := func(t *testing.T, host *Host, streamID string) {
		t.Helper()
		raw, errMarshal := json.Marshal(rpcStreamCloseRequest{
			StreamID: streamID,
			UsageMeasurements: []pluginapi.UsageMeasurement{
				{Name: "credits", Value: &credit, Unit: "credits"},
			},
		})
		if errMarshal != nil {
			t.Fatalf("marshal close: %v", errMarshal)
		}
		if _, errClose := host.callHostStreamClose(ownerCtx, raw); errClose != nil {
			t.Fatalf("callHostStreamClose: %v", errClose)
		}
	}

	t.Run("auth_backed", func(t *testing.T) {
		const provider = "workbuddy-post-terminal-auth"
		usagePlugin := newTestUsageCapturePlugin(provider)
		registerTestUsagePlugin(t, "test-stream-bridge-close-post-terminal-auth", usagePlugin)

		executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
		host := newHostWithRecords(executorRecord)
		rpcClient := newStreamCallbackPluginClient()
		rpcExec := &rpcPluginAdapter{
			id:     "workbuddy",
			host:   host,
			client: rpcClient,
		}
		adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
			identifier:    provider,
			executeStream: rpcExec.ExecuteStream,
		},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		)
		adapter.provider = provider

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		streamRes, errStream := adapter.ExecuteStream(ctx, &coreauth.Auth{ID: "wb-auth-pt", Provider: provider}, coreexecutor.Request{
			Model:   "wb-model",
			Payload: []byte(`{"model":"wb-model","stream":true}`),
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		waitForStreamCallbackPlugin(t, rpcClient)

		emitChunk(t, host, rpcClient.streamID, terminalPayload)
		emitChunk(t, host, rpcClient.streamID, secondPayload)
		emitChunk(t, host, rpcClient.streamID, queuedPayload)

		// Reading both the terminal frame and second frame guarantees terminalDelivered is set
		// before cancellation while leaving queuedPayload unread in the streamBridge queue.
		for i := 0; i < 2; i++ {
			select {
			case chunk, ok := <-streamRes.Chunks:
				if !ok || chunk.Err != nil {
					t.Fatalf("chunk[%d] = (%+v, ok=%v), want valid payload", i, chunk, ok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for chunk[%d]", i)
			}
		}

		// Close is acknowledged by host before client cancels.
		closeWithMeasurement(t, host, rpcClient.streamID)
		cancel()
		for range streamRes.Chunks {
		}

		rec := usagePlugin.waitRecord(t, 2*time.Second)
		if rec.Failed {
			t.Fatalf("rec.Failed = true, want false after post-terminal disconnect")
		}
		got := rec.Detail.MeasurementSlice()
		if len(got) != 1 || got[0].Name != "workbuddy:credits" || got[0].Value == nil || *got[0].Value != 0.01 || got[0].Unit != "credits" {
			t.Fatalf("measurements = %+v, want workbuddy:credits=0.01 credits", got)
		}
	})

	t.Run("direct_routed", func(t *testing.T) {
		executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
		host := newHostWithRecords(executorRecord)
		rpcClient := newStreamCallbackPluginClient()
		rpcExec := &rpcPluginAdapter{
			id:     "workbuddy",
			host:   host,
			client: rpcClient,
		}
		adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
			identifier:    "workbuddy",
			executeStream: rpcExec.ExecuteStream,
		},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		)
		adapter.provider = "workbuddy"

		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		execCtx, collector := helps.WithPluginUsageMeasurementCollector(baseCtx)
		streamRes, errStream := adapter.ExecuteStream(execCtx, nil, coreexecutor.Request{
			Model:   "wb-model",
			Payload: []byte(`{"model":"wb-model","stream":true}`),
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		waitForStreamCallbackPlugin(t, rpcClient)

		emitChunk(t, host, rpcClient.streamID, terminalPayload)
		emitChunk(t, host, rpcClient.streamID, secondPayload)
		emitChunk(t, host, rpcClient.streamID, queuedPayload)

		for i := 0; i < 2; i++ {
			select {
			case chunk, ok := <-streamRes.Chunks:
				if !ok || chunk.Err != nil {
					t.Fatalf("chunk[%d] = (%+v, ok=%v), want valid payload", i, chunk, ok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for chunk[%d]", i)
			}
		}

		// Close is acknowledged while queuedPayload is still unread, then ctx is canceled immediately.
		closeWithMeasurement(t, host, rpcClient.streamID)
		cancel()
		for range streamRes.Chunks {
		}

		got := collector.Snapshot()
		if len(got) != 1 || got[0].Name != "workbuddy:credits" || got[0].Value == nil || *got[0].Value != 0.01 || got[0].Unit != "credits" {
			t.Fatalf("direct collector measurements = %+v, want workbuddy:credits=0.01 credits", got)
		}
	})
}

type callbackDuringExecuteStreamClient struct {
	fn func(ctx context.Context, req rpcExecutorRequest) ([]byte, error)
}

func (c *callbackDuringExecuteStreamClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	var req rpcExecutorRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	return c.fn(ctx, req)
}

func (c *callbackDuringExecuteStreamClient) Shutdown() {}

func TestStreamInitialMeasurementsDoNotOverwriteEarlierCloseCallback(t *testing.T) {
	initialZero := 0.0
	finalCredit := 0.01
	requestsVal := 1.0
	ownerCtx := withHostCallbackPluginID(context.Background(), "workbuddy")

	newSyncCloseRPCClient := func(t *testing.T, host *Host) *callbackDuringExecuteStreamClient {
		t.Helper()
		return &callbackDuringExecuteStreamClient{
			fn: func(_ context.Context, req rpcExecutorRequest) ([]byte, error) {
				emitRaw, errMarshalEmit := json.Marshal(rpcStreamEmitRequest{
					StreamID: req.StreamID,
					Payload:  []byte("data: {\"id\":\"chatcmpl-sync\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"),
				})
				if errMarshalEmit != nil {
					return nil, errMarshalEmit
				}
				if _, errEmit := host.callHostStreamEmit(ownerCtx, emitRaw); errEmit != nil {
					return nil, errEmit
				}
				closeRaw, errMarshalClose := json.Marshal(rpcStreamCloseRequest{
					StreamID: req.StreamID,
					UsageMeasurements: []pluginapi.UsageMeasurement{
						{Name: "credits", Value: &finalCredit, Unit: "credits"},
					},
				})
				if errMarshalClose != nil {
					return nil, errMarshalClose
				}
				if _, errClose := host.callHostStreamClose(ownerCtx, closeRaw); errClose != nil {
					return nil, errClose
				}
				return marshalRPCResult(rpcExecutorStreamResponse{
					Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
					UsageMeasurements: []pluginapi.UsageMeasurement{
						{Name: "credits", Value: &initialZero, Unit: "credits"},
						{Name: "requests", Value: &requestsVal, Unit: "requests"},
					},
				})
			},
		}
	}

	t.Run("auth_backed", func(t *testing.T) {
		const provider = "workbuddy-sync-close-auth"
		usagePlugin := newTestUsageCapturePlugin(provider)
		registerTestUsagePlugin(t, "test-stream-sync-close-initial-baseline-auth", usagePlugin)

		executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
		host := newHostWithRecords(executorRecord)
		rpcExec := &rpcPluginAdapter{
			id:     "workbuddy",
			host:   host,
			client: newSyncCloseRPCClient(t, host),
		}
		adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
			identifier:    provider,
			executeStream: rpcExec.ExecuteStream,
		},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		)
		adapter.provider = provider

		streamRes, errStream := adapter.ExecuteStream(context.Background(), &coreauth.Auth{ID: "wb-sync", Provider: provider}, coreexecutor.Request{
			Model:   "wb-model",
			Payload: []byte(`{"model":"wb-model","stream":true}`),
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}

		rec := usagePlugin.waitRecord(t, 2*time.Second)
		got := rec.Detail.MeasurementSlice()
		if len(got) != 2 {
			t.Fatalf("measurements = %+v, want 2 entries", got)
		}
		if got[0].Name != "workbuddy:credits" || *got[0].Value != 0.01 {
			t.Fatalf("measurement[0] = %+v, want workbuddy:credits=0.01 (close value must win over initial 0)", got[0])
		}
		if got[1].Name != "workbuddy:requests" || *got[1].Value != 1.0 {
			t.Fatalf("measurement[1] = %+v, want workbuddy:requests=1", got[1])
		}
	})

	t.Run("direct_routed", func(t *testing.T) {
		executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
		host := newHostWithRecords(executorRecord)
		rpcExec := &rpcPluginAdapter{
			id:     "workbuddy",
			host:   host,
			client: newSyncCloseRPCClient(t, host),
		}
		adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
			identifier:    "workbuddy",
			executeStream: rpcExec.ExecuteStream,
		},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
			[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		)
		adapter.provider = "workbuddy"

		execCtx, collector := helps.WithPluginUsageMeasurementCollector(context.Background())
		streamRes, errStream := adapter.ExecuteStream(execCtx, nil, coreexecutor.Request{
			Model:   "wb-model",
			Payload: []byte(`{"model":"wb-model","stream":true}`),
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}

		got := collector.Snapshot()
		if len(got) != 2 {
			t.Fatalf("direct collector = %+v, want 2 entries", got)
		}
		if got[0].Name != "workbuddy:credits" || *got[0].Value != 0.01 {
			t.Fatalf("direct measurement[0] = %+v, want workbuddy:credits=0.01", got[0])
		}
		if got[1].Name != "workbuddy:requests" || *got[1].Value != 1.0 {
			t.Fatalf("direct measurement[1] = %+v, want workbuddy:requests=1", got[1])
		}
	})
}

func TestExecutorAdapterStreamSetupFailurePreservesAcceptedMeasurements(t *testing.T) {
	const provider = "workbuddy-setup-fail"
	usagePlugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-stream-setup-failure-measurements", usagePlugin)

	credit := 0.01
	ownerCtx := withHostCallbackPluginID(context.Background(), "workbuddy")
	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
	host := newHostWithRecords(executorRecord)
	rpcExec := &rpcPluginAdapter{
		id:   "workbuddy",
		host: host,
		client: &callbackDuringExecuteStreamClient{
			fn: func(_ context.Context, req rpcExecutorRequest) ([]byte, error) {
				emitRaw, errMarshalEmit := json.Marshal(rpcStreamEmitRequest{
					StreamID: req.StreamID,
					UsageMeasurements: []pluginapi.UsageMeasurement{
						{Name: "credits", Value: &credit, Unit: "credits"},
					},
				})
				if errMarshalEmit != nil {
					return nil, errMarshalEmit
				}
				if _, errEmit := host.callHostStreamEmit(ownerCtx, emitRaw); errEmit != nil {
					return nil, errEmit
				}
				return nil, errors.New("stream setup failed after charge")
			},
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
		identifier:    provider,
		executeStream: rpcExec.ExecuteStream,
	},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = provider

	_, errStream := adapter.ExecuteStream(context.Background(), &coreauth.Auth{ID: "wb-setup-fail", Provider: provider}, coreexecutor.Request{
		Model:   "wb-model",
		Payload: []byte(`{"model":"wb-model","stream":true}`),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream == nil {
		t.Fatal("ExecuteStream() error = nil, want setup failure")
	}

	rec := usagePlugin.waitRecord(t, 2*time.Second)
	if !rec.Failed {
		t.Fatal("rec.Failed = false, want true")
	}
	got := rec.Detail.MeasurementSlice()
	if len(got) != 1 || got[0].Name != "workbuddy:credits" || *got[0].Value != 0.01 {
		t.Fatalf("failed setup measurements = %+v, want workbuddy:credits=0.01", got)
	}
	usagePlugin.assertNoRecord(t, 50*time.Millisecond)
}

func TestStreamCloseMeasurementsRejectedAfterFailurePublication(t *testing.T) {
	const provider = "workbuddy-post-failure-close"
	usagePlugin := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, "test-stream-close-after-failure-publication", usagePlugin)

	executorRecord := normalizeTestCapabilityRecord(capabilityRecord{id: "workbuddy"})
	host := newHostWithRecords(executorRecord)
	rpcClient := newStreamCallbackPluginClient()
	rpcExec := &rpcPluginAdapter{
		id:     "workbuddy",
		host:   host,
		client: rpcClient,
	}
	adapter := newExecutorAdapterForRecordForTest(host, executorRecord, &fakeExecutor{
		identifier:    provider,
		executeStream: rpcExec.ExecuteStream,
	},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = provider

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streamRes, errStream := adapter.ExecuteStream(ctx, &coreauth.Auth{ID: "wb-post-fail", Provider: provider}, coreexecutor.Request{
		Model:   "wb-model",
		Payload: []byte(`{"model":"wb-model","stream":true}`),
	}, coreexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	waitForStreamCallbackPlugin(t, rpcClient)

	ownerCtx := withHostCallbackPluginID(context.Background(), "workbuddy")
	errEmitReq, errMarshalErr := json.Marshal(rpcStreamEmitRequest{
		StreamID: rpcClient.streamID,
		Error:    "upstream failed mid-stream",
	})
	if errMarshalErr != nil {
		t.Fatalf("marshal error emit: %v", errMarshalErr)
	}
	if _, errEmit := host.callFromPlugin(ownerCtx, pluginabi.MethodHostStreamEmit, errEmitReq); errEmit != nil {
		t.Fatalf("error emit failed: %v", errEmit)
	}

	// Receiving the error chunk guarantees publishFailure already finalized the collector.
	select {
	case chunk, ok := <-streamRes.Chunks:
		if !ok || chunk.Err == nil {
			t.Fatalf("chunk = (%+v, ok=%v), want error chunk", chunk, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for error chunk")
	}

	lateCredit := 0.01
	lateCloseReq, errMarshalClose := json.Marshal(rpcStreamCloseRequest{
		StreamID: rpcClient.streamID,
		UsageMeasurements: []pluginapi.UsageMeasurement{
			{Name: "credits", Value: &lateCredit, Unit: "credits"},
		},
	})
	if errMarshalClose != nil {
		t.Fatalf("marshal late close: %v", errMarshalClose)
	}
	if _, errClose := host.callFromPlugin(ownerCtx, pluginabi.MethodHostStreamClose, lateCloseReq); errClose == nil {
		t.Fatal("close with measurements after failure publication succeeded, want error")
	}
	for range streamRes.Chunks {
	}

	rec := usagePlugin.waitRecord(t, 2*time.Second)
	if !rec.Failed {
		t.Fatal("rec.Failed = false, want true")
	}
	if got := rec.Detail.MeasurementSlice(); len(got) != 0 {
		t.Fatalf("published failure record measurements = %+v, want empty", got)
	}
	usagePlugin.assertNoRecord(t, 50*time.Millisecond)
}
