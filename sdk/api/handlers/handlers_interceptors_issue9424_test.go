package handlers

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type issue9424SkipHistoryHost struct {
	*handlerInterceptorTestHost
	skipTarget       string
	mu               sync.Mutex
	baseCalled       bool
	exceptCalled     bool
	payloadHistories [][][]byte
}

func (h *issue9424SkipHistoryHost) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	h.mu.Lock()
	h.baseCalled = true
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.payloadHistories = append(h.payloadHistories, cloneByteSlices(req.HistoryChunks))
	}
	h.mu.Unlock()
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func (h *issue9424SkipHistoryHost) InterceptStreamChunkExcept(_ context.Context, req pluginapi.StreamChunkInterceptRequest, _ string) pluginapi.StreamChunkInterceptResponse {
	h.mu.Lock()
	h.exceptCalled = true
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.payloadHistories = append(h.payloadHistories, cloneByteSlices(req.HistoryChunks))
	}
	h.mu.Unlock()
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func (h *issue9424SkipHistoryHost) HasStreamInterceptorsExcept(string) bool {
	return true
}

func (h *issue9424SkipHistoryHost) StreamChunkPayloadIncludesHistoryExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

type issue9424NoSkipDispatchHistoryHost struct {
	*handlerInterceptorTestHost
	skipTarget       string
	mu               sync.Mutex
	baseCalled       bool
	payloadHistories [][][]byte
}

func (h *issue9424NoSkipDispatchHistoryHost) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	h.mu.Lock()
	h.baseCalled = true
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.payloadHistories = append(h.payloadHistories, cloneByteSlices(req.HistoryChunks))
	}
	h.mu.Unlock()
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func (h *issue9424NoSkipDispatchHistoryHost) HasStreamInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue9424NoSkipDispatchHistoryHost) StreamChunkPayloadIncludesHistoryExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

// issue9424SkipNoPolicyHost supports InterceptStreamChunkExcept without reporting any history policy.
type issue9424SkipNoPolicyHost struct {
	mu               sync.Mutex
	exceptCalled     bool
	payloadHistories [][][]byte
}

func (h *issue9424SkipNoPolicyHost) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers)}
}

func (h *issue9424SkipNoPolicyHost) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers)}
}

func (h *issue9424SkipNoPolicyHost) InterceptResponse(_ context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{Headers: cloneHeader(req.ResponseHeaders), Body: cloneBytes(req.Body)}
}

func (h *issue9424SkipNoPolicyHost) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func (h *issue9424SkipNoPolicyHost) InterceptStreamChunkExcept(_ context.Context, req pluginapi.StreamChunkInterceptRequest, _ string) pluginapi.StreamChunkInterceptResponse {
	h.mu.Lock()
	h.exceptCalled = true
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.payloadHistories = append(h.payloadHistories, cloneByteSlices(req.HistoryChunks))
	}
	h.mu.Unlock()
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

type issue9424SkipBaseOnlyHistoryHost struct {
	issue9424SkipNoPolicyHost
	includeHistory bool
}

func (h *issue9424SkipBaseOnlyHistoryHost) StreamChunkPayloadIncludesHistory() bool {
	return h.includeHistory
}

type issue9424ExceptOnlyFalseHistoryHost struct {
	issue9424SkipNoPolicyHost
}

func (h *issue9424ExceptOnlyFalseHistoryHost) StreamChunkPayloadIncludesHistoryExcept(string) bool {
	return false
}

func TestIssue9424_StreamChunkPayloadIncludesHistoryHelper(t *testing.T) {
	if streamChunkPayloadIncludesHistory(nil, "legacy") {
		t.Fatal("streamChunkPayloadIncludesHistory(nil) = true, want false")
	}

	noPolicy := &issue9424SkipNoPolicyHost{}
	if !streamChunkPayloadIncludesHistory(noPolicy, "") || !streamChunkPayloadIncludesHistory(noPolicy, "legacy") {
		t.Fatal("host without history policy should default to true")
	}

	baseOnlyTrue := &issue9424SkipBaseOnlyHistoryHost{includeHistory: true}
	if !streamChunkPayloadIncludesHistory(baseOnlyTrue, "legacy") {
		t.Fatal("host with base-only history policy returning true should stay true on skip")
	}
	baseOnlyFalse := &issue9424SkipBaseOnlyHistoryHost{includeHistory: false}
	if streamChunkPayloadIncludesHistory(baseOnlyFalse, "legacy") {
		t.Fatal("host with base-only history policy returning false should return false")
	}

	exceptOnlyFalse := &issue9424ExceptOnlyFalseHistoryHost{}
	if streamChunkPayloadIncludesHistory(exceptOnlyFalse, "") {
		t.Fatal("host with Except-only history policy returning false should return false for empty skip")
	}

	noSkipDispatch := &issue9424NoSkipDispatchHistoryHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
		skipTarget:                 "legacy",
	}
	if !streamChunkPayloadIncludesHistory(noSkipDispatch, "legacy") {
		t.Fatal("host without InterceptStreamChunkExcept must not exclude skipped plugin from history policy")
	}

	skipCapable := &issue9424SkipHistoryHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
		skipTarget:                 "legacy",
	}
	if streamChunkPayloadIncludesHistory(skipCapable, "legacy") {
		t.Fatal("skip-capable host should omit history when legacy plugin is skipped")
	}
	if !streamChunkPayloadIncludesHistory(skipCapable, "other") || !streamChunkPayloadIncludesHistory(skipCapable, "") {
		t.Fatal("skip-capable host should include history when legacy plugin is not skipped")
	}
}

func TestIssue9424_StreamHistorySkipAwarenessAcrossStreamPaths(t *testing.T) {
	model := "handler-issue9424-stream-history"
	rawReq := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))

	newTwoChunkExecutor := func() *interceptorCaptureExecutor {
		return &interceptorCaptureExecutor{
			stream: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 2)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-1")}
				close(chunks)
				return &coreexecutor.StreamResult{
					Headers: http.Header{"X-Upstream": []string{"stream"}},
					Chunks:  chunks,
				}, nil
			},
		}
	}

	drainStream := func(t *testing.T, handler *BaseAPIHandler, skipID string) {
		t.Helper()
		streamRes, errStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Stream:                  true,
			Body:                    rawReq,
			SkipInterceptorPluginID: skipID,
		})
		if errStream != nil {
			t.Fatalf("ExecuteModelStream() error = %+v", errStream)
		}
		count := 0
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %+v", chunk.Err)
			}
			count++
		}
		if count != 2 {
			t.Fatalf("delivered chunks = %d, want 2", count)
		}
	}

	t.Run("AuthManagerStreamSkipsHistoryWhenLegacySkipped", func(t *testing.T) {
		handler := newInterceptorHandler(t, model, newTwoChunkExecutor(), &sdkconfig.SDKConfig{PassthroughHeaders: true})
		host := &issue9424SkipHistoryHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
			skipTarget:                 "legacy",
		}
		handler.SetPluginHost(host)

		drainStream(t, handler, "legacy")

		host.mu.Lock()
		defer host.mu.Unlock()
		if !host.exceptCalled || host.baseCalled {
			t.Fatalf("dispatch flags except=%v base=%v, want true/false", host.exceptCalled, host.baseCalled)
		}
		if len(host.payloadHistories) != 2 {
			t.Fatalf("payload calls = %d, want 2", len(host.payloadHistories))
		}
		for i, hist := range host.payloadHistories {
			if len(hist) != 0 {
				t.Fatalf("chunk %d history = %#v, want empty when legacy skipped", i, hist)
			}
		}
	})

	t.Run("AuthManagerStreamPreservesHistoryWhenHostCannotSkip", func(t *testing.T) {
		handler := newInterceptorHandler(t, model, newTwoChunkExecutor(), &sdkconfig.SDKConfig{PassthroughHeaders: true})
		host := &issue9424NoSkipDispatchHistoryHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
			skipTarget:                 "legacy",
		}
		handler.SetPluginHost(host)

		drainStream(t, handler, "legacy")

		host.mu.Lock()
		defer host.mu.Unlock()
		if !host.baseCalled {
			t.Fatal("expected base InterceptStreamChunk to be called when InterceptStreamChunkExcept is unsupported")
		}
		if len(host.payloadHistories) != 2 || len(host.payloadHistories[1]) != 1 || string(host.payloadHistories[1][0]) != "chunk-0" {
			t.Fatalf("non-skipping host payload histories = %#v, want ['chunk-0'] on second chunk", host.payloadHistories)
		}
	})

	t.Run("AuthManagerStreamPreservesHistoryWhenHostReportsNoHistoryPolicy", func(t *testing.T) {
		handler := newInterceptorHandler(t, model, newTwoChunkExecutor(), &sdkconfig.SDKConfig{PassthroughHeaders: true})
		host := &issue9424SkipNoPolicyHost{}
		handler.SetPluginHost(host)

		drainStream(t, handler, "legacy")

		host.mu.Lock()
		defer host.mu.Unlock()
		if !host.exceptCalled {
			t.Fatal("expected InterceptStreamChunkExcept to be called")
		}
		if len(host.payloadHistories) != 2 || len(host.payloadHistories[1]) != 1 || string(host.payloadHistories[1][0]) != "chunk-0" {
			t.Fatalf("no-policy host payload histories = %#v, want ['chunk-0'] on second chunk", host.payloadHistories)
		}
	})

	t.Run("PluginExecutorStreamRespectsSkipHistoryPolicy", func(t *testing.T) {
		routeHost := &handlerDirectExecutorRouteHost{
			handlerRouterOnlyTestHost: handlerRouterOnlyTestHost{
				hasRouters: true,
				route: func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
					return pluginapi.ModelRouteResponse{
						Handled:    true,
						TargetKind: pluginapi.ModelRouteTargetExecutor,
						Target:     "stream-exec-plugin",
					}, true
				},
			},
			stream: func(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 2)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-1")}
				close(chunks)
				return &coreexecutor.StreamResult{
					Headers: http.Header{"X-Upstream": []string{"plugin-stream"}},
					Chunks:  chunks,
				}, nil
			},
		}

		handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
		handler.SetModelRouterHost(routeHost)

		skippedHost := &issue9424SkipHistoryHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
			skipTarget:                 "legacy",
		}
		handler.SetPluginHost(skippedHost)
		drainStream(t, handler, "legacy")

		skippedHost.mu.Lock()
		if !skippedHost.exceptCalled || skippedHost.baseCalled {
			skippedHost.mu.Unlock()
			t.Fatalf("plugin executor stream dispatch flags except=%v base=%v, want true/false", skippedHost.exceptCalled, skippedHost.baseCalled)
		}
		if len(skippedHost.payloadHistories) != 2 || len(skippedHost.payloadHistories[0]) != 0 || len(skippedHost.payloadHistories[1]) != 0 {
			got := skippedHost.payloadHistories
			skippedHost.mu.Unlock()
			t.Fatalf("plugin executor stream skipped histories = %#v, want empty", got)
		}
		skippedHost.mu.Unlock()

		activeHost := &issue9424SkipHistoryHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{includeStreamChunkHistory: true},
			skipTarget:                 "legacy",
		}
		handler.SetPluginHost(activeHost)
		drainStream(t, handler, "")

		activeHost.mu.Lock()
		defer activeHost.mu.Unlock()
		if len(activeHost.payloadHistories) != 2 || len(activeHost.payloadHistories[1]) != 1 || string(activeHost.payloadHistories[1][0]) != "chunk-0" {
			t.Fatalf("plugin executor stream non-skipped histories = %#v, want ['chunk-0'] on second chunk", activeHost.payloadHistories)
		}
	})
}
