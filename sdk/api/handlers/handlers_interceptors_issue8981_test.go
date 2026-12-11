package handlers

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type issue8981OmitPolicyHost struct {
	*handlerInterceptorTestHost
	hasResponseInterceptors         bool
	responseIncludesRequestBody     bool
	streamHeaderInitIncludesReqBody bool
	streamPayloadIncludesReqBody    atomic.Bool
}

func (h *issue8981OmitPolicyHost) HasResponseInterceptors() bool {
	return h.hasResponseInterceptors
}

func (h *issue8981OmitPolicyHost) ResponseInterceptorIncludesRequestBody() bool {
	return h.responseIncludesRequestBody
}

func (h *issue8981OmitPolicyHost) StreamChunkHeaderInitIncludesRequestBody() bool {
	return h.streamHeaderInitIncludesReqBody
}

func (h *issue8981OmitPolicyHost) StreamChunkPayloadIncludesRequestBody() bool {
	return h.streamPayloadIncludesReqBody.Load()
}

func TestIssue8981_ApplyResponseInterceptorsSkipsWhenDisabled(t *testing.T) {
	calls := 0
	host := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptResponse: func(_ context.Context, _ pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
				calls++
				return pluginapi.ResponseInterceptResponse{}
			},
		},
		hasResponseInterceptors: false,
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetPluginHost(host)

	respBody := []byte(`{"id":"resp-ok"}`)
	origReq := bytes.Repeat([]byte("a"), 512<<10)
	gotBody, _ := handler.applyResponseInterceptors(
		context.Background(),
		pluginapi.ResponseInterceptKindExecution,
		"req-disabled",
		"openai",
		"gpt-5",
		"gpt-5",
		coreexecutor.Options{},
		http.Header{"Content-Type": []string{"application/json"}},
		http.Header{"Content-Type": []string{"application/json"}},
		origReq,
		origReq,
		respBody,
		http.StatusOK,
		"",
		false,
	)
	if calls != 0 {
		t.Fatalf("InterceptResponse calls = %d, want 0 when HasResponseInterceptors() is false", calls)
	}
	if unsafe.SliceData(gotBody) != unsafe.SliceData(respBody) {
		t.Fatal("applyResponseInterceptors cloned response body even when no response interceptors are active")
	}

	const iterations = 8
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < iterations; i++ {
		_, _ = handler.applyResponseInterceptors(
			context.Background(),
			pluginapi.ResponseInterceptKindExecution,
			"req-disabled",
			"openai",
			"gpt-5",
			"gpt-5",
			coreexecutor.Options{},
			http.Header{"Content-Type": []string{"application/json"}},
			http.Header{"Content-Type": []string{"application/json"}},
			origReq,
			origReq,
			respBody,
			http.StatusOK,
			"",
			false,
		)
	}
	runtime.ReadMemStats(&after)
	bytesPerIter := (after.TotalAlloc - before.TotalAlloc) / iterations
	if bytesPerIter >= uint64(len(origReq)/2) {
		t.Fatalf("allocated %d bytes/iter when disabled with %d-byte request; want zero request clones", bytesPerIter, len(origReq))
	}
}

func TestIssue8981_ApplyResponseInterceptorsOmitsRequestBodiesWhenAllOptOut(t *testing.T) {
	var captured pluginapi.ResponseInterceptRequest
	host := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
				captured = req
				return pluginapi.ResponseInterceptResponse{}
			},
		},
		hasResponseInterceptors:     true,
		responseIncludesRequestBody: false,
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetPluginHost(host)

	origReq := bytes.Repeat([]byte("b"), 512<<10)
	respBody := []byte(`{"id":"resp-ok"}`)
	opts := coreexecutor.Options{
		Headers:  http.Header{"X-Req": []string{"1"}},
		Metadata: map[string]any{"k": "v"},
	}
	rawRespHeaders := http.Header{"X-Resp": []string{"2"}}
	_, _ = handler.applyResponseInterceptors(
		context.Background(),
		pluginapi.ResponseInterceptKindExecution,
		"req-omit",
		"openai",
		"gpt-5",
		"gpt-5",
		opts,
		rawRespHeaders,
		rawRespHeaders,
		origReq,
		origReq,
		respBody,
		http.StatusOK,
		"",
		true,
	)
	if len(captured.OriginalRequest) != 0 || len(captured.RequestBody) != 0 {
		t.Fatalf("captured request bodies = original:%q request:%q, want omitted", captured.OriginalRequest, captured.RequestBody)
	}
	if captured.Kind != pluginapi.ResponseInterceptKindExecution || captured.RequestID != "req-omit" {
		t.Fatalf("captured Kind=%q RequestID=%q", captured.Kind, captured.RequestID)
	}
	if captured.RequestHeaders.Get("X-Req") != "1" || captured.ResponseHeaders.Get("X-Resp") != "2" || captured.Metadata["k"] != "v" {
		t.Fatalf("captured headers/metadata lost: req=%#v resp=%#v meta=%#v", captured.RequestHeaders, captured.ResponseHeaders, captured.Metadata)
	}

	const iterations = 8
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < iterations; i++ {
		_, _ = handler.applyResponseInterceptors(
			context.Background(),
			pluginapi.ResponseInterceptKindExecution,
			"req-omit",
			"openai",
			"gpt-5",
			"gpt-5",
			opts,
			rawRespHeaders,
			rawRespHeaders,
			origReq,
			origReq,
			respBody,
			http.StatusOK,
			"",
			true,
		)
	}
	runtime.ReadMemStats(&after)
	bytesPerIter := (after.TotalAlloc - before.TotalAlloc) / iterations
	if bytesPerIter >= uint64(len(origReq)/2) {
		t.Fatalf("allocated %d bytes/iter when opted out with %d-byte request; want zero request clones", bytesPerIter, len(origReq))
	}
}

func TestIssue8981_WriteModelListResponseSkipsInterceptorWhenDisabledButCompletesLifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	interceptCalls := 0
	completeCalls := 0
	host := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptResponse: func(_ context.Context, _ pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
				interceptCalls++
				return pluginapi.ResponseInterceptResponse{}
			},
			completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) {
				completeCalls++
				if completion.Outcome != pluginapi.RequestCompletionSucceeded {
					t.Errorf("completion.Outcome = %q, want succeeded", completion.Outcome)
				}
			},
		},
		hasResponseInterceptors: false,
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetPluginHost(host)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	handler.WriteModelListResponse(ctx, "openai", gin.H{"object": "list", "data": []any{}})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if interceptCalls != 0 {
		t.Fatalf("interceptCalls = %d, want 0", interceptCalls)
	}
	if completeCalls != 1 {
		t.Fatalf("completeCalls = %d, want 1", completeCalls)
	}
}

func TestIssue8981_StreamHeaderInitOmitsRequestBodiesWhenAllOptOut(t *testing.T) {
	model := "handler-issue8981-stream-omit-header-init"
	executor := &interceptorCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
			close(chunks)
			return &coreexecutor.StreamResult{
				Headers: http.Header{"X-Upstream": []string{"stream"}},
				Chunks:  chunks,
			}, nil
		},
	}
	handler := newInterceptorHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: true})
	var headerInitReq pluginapi.StreamChunkInterceptRequest
	headerInitCalled := false
	host := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
				if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
					headerInitCalled = true
					headerInitReq = req
				}
				return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
			},
		},
		streamHeaderInitIncludesReqBody: false,
	}
	host.streamPayloadIncludesReqBody.Store(false)
	handler.SetPluginHost(host)

	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, string(bytes.Repeat([]byte("c"), 512<<10))))
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
	for range dataChan {
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("unexpected stream error: %+v", msg)
		}
	}
	if !headerInitCalled {
		t.Fatal("expected StreamChunkHeaderInitIndex call")
	}
	if len(headerInitReq.OriginalRequest) != 0 || len(headerInitReq.RequestBody) != 0 {
		t.Fatalf("header-init bodies = original:%q request:%q, want omitted", headerInitReq.OriginalRequest, headerInitReq.RequestBody)
	}
	if headerInitReq.RequestID == "" || headerInitReq.ResponseHeaders.Get("X-Upstream") != "stream" {
		t.Fatalf("header-init metadata/headers lost: req=%#v", headerInitReq)
	}

	measureBytesPerIter := func(h PluginInterceptorHost) uint64 {
		handler.SetPluginHost(h)
		const iterations = 4
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < iterations; i++ {
			dCh, _, eCh := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
			for range dCh {
			}
			for msg := range eCh {
				if msg != nil {
					t.Fatalf("unexpected stream error: %+v", msg)
				}
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / iterations
	}

	noStreamHost := &handlerInterceptorNoStreamTestHost{handlerInterceptorTestHost: &handlerInterceptorTestHost{}}
	optInHost := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
				return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
			},
		},
		streamHeaderInitIncludesReqBody: true,
	}
	optInHost.streamPayloadIncludesReqBody.Store(false)

	baselineBytes := measureBytesPerIter(noStreamHost)
	optOutBytes := measureBytesPerIter(host)
	optInBytes := measureBytesPerIter(optInHost)

	if optOutBytes > baselineBytes && optOutBytes-baselineBytes >= uint64(len(rawReq)/2) {
		t.Fatalf("opted-out stream interceptor added %d bytes/iter over no-stream baseline (%d vs %d) for %d-byte request; expected zero request body clones", optOutBytes-baselineBytes, optOutBytes, baselineBytes, len(rawReq))
	}
	if optInBytes <= optOutBytes || optInBytes-optOutBytes < uint64(len(rawReq)) {
		t.Fatalf("expected opt-in header-init (%d bytes/iter) to allocate at least one %d-byte body more than opted-out (%d bytes/iter)", optInBytes, len(rawReq), optOutBytes)
	}
}

func TestIssue8981_PluginExecutorStreamHeaderInitOmitsRequestBodiesWhenAllOptOut(t *testing.T) {
	model := "handler-issue8981-plugin-exec-stream-omit"
	var headerInitReq pluginapi.StreamChunkInterceptRequest
	headerInitCalled := false
	baseHost := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost: &handlerInterceptorTestHost{
			interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
				if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
					headerInitCalled = true
					headerInitReq = req
				}
				return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
			},
		},
		streamHeaderInitIncludesReqBody: false,
	}
	baseHost.streamPayloadIncludesReqBody.Store(false)
	routerHost := &handlerDirectExecutorRouteHost{}
	routerHost.hasRouters = true
	routerHost.route = func(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetExecutor,
			Target:     "plugin-stream-exec",
		}, true
	}
	routerHost.stream = func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
		chunks := make(chan coreexecutor.StreamChunk, 1)
		chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
		close(chunks)
		return &coreexecutor.StreamResult{
			Headers: http.Header{"X-Plugin-Stream": []string{"1"}},
			Chunks:  chunks,
		}, nil
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
	handler.SetModelRouterHost(routerHost)
	handler.SetPluginHost(baseHost)

	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"large"}]}`, model))
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
	for range dataChan {
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("unexpected stream error: %+v", msg)
		}
	}
	if !headerInitCalled {
		t.Fatal("expected plugin executor StreamChunkHeaderInitIndex call")
	}
	if len(headerInitReq.OriginalRequest) != 0 || len(headerInitReq.RequestBody) != 0 {
		t.Fatalf("plugin executor header-init bodies = original:%q request:%q, want omitted", headerInitReq.OriginalRequest, headerInitReq.RequestBody)
	}
	if headerInitReq.ResponseHeaders.Get("X-Plugin-Stream") != "1" {
		t.Fatalf("plugin executor header-init headers = %#v", headerInitReq.ResponseHeaders)
	}
}

func TestIssue8981_StreamMidStreamLegacyReloadLazilySnapshotsRequestBodies(t *testing.T) {
	model := "handler-issue8981-stream-lazy-snapshot"
	executor := &interceptorCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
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
	handler := newInterceptorHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: true})
	var payloadBodies [][]byte
	host := &issue8981OmitPolicyHost{
		handlerInterceptorTestHost:      &handlerInterceptorTestHost{},
		streamHeaderInitIncludesReqBody: false,
	}
	host.streamPayloadIncludesReqBody.Store(false)
	host.interceptStreamChunk = func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
		if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
			if len(req.OriginalRequest) != 0 || len(req.RequestBody) != 0 {
				t.Errorf("header-init bodies = original:%q req:%q, want omitted", req.OriginalRequest, req.RequestBody)
			}
			// Simulate mid-stream hot-reload enabling a legacy schema < 3 plugin.
			host.streamPayloadIncludesReqBody.Store(true)
			return pluginapi.StreamChunkInterceptResponse{}
		}
		payloadBodies = append(payloadBodies, req.OriginalRequest)
		if len(req.OriginalRequest) > 0 {
			req.OriginalRequest[0] = 'X'
		}
		return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
	}
	handler.SetPluginHost(host)

	rawReq := []byte(fmt.Sprintf(`{"model":%q}`, model))
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
	for range dataChan {
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("unexpected stream error: %+v", msg)
		}
	}
	if len(payloadBodies) != 2 {
		t.Fatalf("payloadBodies count = %d, want 2", len(payloadBodies))
	}
	if string(rawReq) != fmt.Sprintf(`{"model":%q}`, model) {
		t.Fatalf("rawReq mutated: %q", rawReq)
	}
	if unsafe.SliceData(payloadBodies[0]) == unsafe.SliceData(payloadBodies[1]) {
		t.Fatal("payload chunk request bodies aliased across chunks; want isolated clones")
	}
}

// issue8981ResponseOnlySkipHost implements only response-phase skip dispatch and policy
// (intentionally omitting request-phase and stream-phase Except dispatch methods).
type issue8981ResponseOnlySkipHost struct {
	*handlerInterceptorTestHost
	skipTarget          string
	baseCalled          bool
	exceptCalled        bool
	receivedSkipID      string
	receivedResponseReq pluginapi.ResponseInterceptRequest
}

func (h *issue8981ResponseOnlySkipHost) InterceptResponse(ctx context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	h.baseCalled = true
	return h.handlerInterceptorTestHost.InterceptResponse(ctx, req)
}

func (h *issue8981ResponseOnlySkipHost) InterceptResponseExcept(_ context.Context, req pluginapi.ResponseInterceptRequest, skipPluginID string) pluginapi.ResponseInterceptResponse {
	h.exceptCalled = true
	h.receivedSkipID = skipPluginID
	h.receivedResponseReq = req
	return pluginapi.ResponseInterceptResponse{Body: req.Body}
}

func (h *issue8981ResponseOnlySkipHost) HasResponseInterceptorsExcept(string) bool {
	return true
}

func (h *issue8981ResponseOnlySkipHost) ResponseInterceptorIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

// issue8981StreamOnlySkipHost implements only stream-phase skip dispatch and policy.
type issue8981StreamOnlySkipHost struct {
	*handlerInterceptorTestHost
	skipTarget        string
	baseCalled        bool
	exceptCalled      bool
	receivedSkipID    string
	receivedHeaderReq pluginapi.StreamChunkInterceptRequest
}

func (h *issue8981StreamOnlySkipHost) InterceptStreamChunk(ctx context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	h.baseCalled = true
	return h.handlerInterceptorTestHost.InterceptStreamChunk(ctx, req)
}

func (h *issue8981StreamOnlySkipHost) InterceptStreamChunkExcept(_ context.Context, req pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse {
	h.exceptCalled = true
	h.receivedSkipID = skipPluginID
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		h.receivedHeaderReq = req
	}
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func (h *issue8981StreamOnlySkipHost) HasStreamInterceptorsExcept(string) bool {
	return true
}

func (h *issue8981StreamOnlySkipHost) StreamChunkHeaderInitIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue8981StreamOnlySkipHost) StreamChunkPayloadIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

// issue8981PolicyOnlyNoSkipDispatchHost exposes *Except policy methods without
// implementing InterceptResponseExcept or InterceptStreamChunkExcept.
type issue8981PolicyOnlyNoSkipDispatchHost struct {
	*handlerInterceptorTestHost
	skipTarget string
}

func (h *issue8981PolicyOnlyNoSkipDispatchHost) HasResponseInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue8981PolicyOnlyNoSkipDispatchHost) ResponseInterceptorIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue8981PolicyOnlyNoSkipDispatchHost) HasStreamInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue8981PolicyOnlyNoSkipDispatchHost) StreamChunkHeaderInitIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *issue8981PolicyOnlyNoSkipDispatchHost) StreamChunkPayloadIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func TestIssue8981_CustomHostSkipPluginIDMatchesPhaseDispatch(t *testing.T) {
	model := "handler-issue8981-custom-skip"
	executor := &interceptorCaptureExecutor{
		execute: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`), Headers: http.Header{"X-Up": []string{"1"}}}, nil
		},
		stream: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
			close(chunks)
			return &coreexecutor.StreamResult{Headers: http.Header{"X-Up": []string{"1"}}, Chunks: chunks}, nil
		},
	}
	handler := newInterceptorHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: true})
	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"skip-test"}]}`, model))

	t.Run("ResponsePhaseOnlySkipHost", func(t *testing.T) {
		host := &issue8981ResponseOnlySkipHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{},
			skipTarget:                 "caller-needs-bodies",
		}
		handler.SetPluginHost(host)
		if _, errExec := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Body:                    rawReq,
			SkipInterceptorPluginID: "caller-needs-bodies",
		}); errExec != nil {
			t.Fatalf("ExecuteModel() error = %+v", errExec)
		}
		if host.baseCalled || !host.exceptCalled {
			t.Fatalf("response dispatch baseCalled=%v exceptCalled=%v, want false/true", host.baseCalled, host.exceptCalled)
		}
		if host.receivedSkipID != "caller-needs-bodies" {
			t.Fatalf("receivedSkipID = %q, want caller-needs-bodies", host.receivedSkipID)
		}
		if len(host.receivedResponseReq.OriginalRequest) != 0 || len(host.receivedResponseReq.RequestBody) != 0 {
			t.Fatalf("response bodies = original:%q req:%q, want omitted", host.receivedResponseReq.OriginalRequest, host.receivedResponseReq.RequestBody)
		}
	})

	t.Run("StreamPhaseOnlySkipHost", func(t *testing.T) {
		host := &issue8981StreamOnlySkipHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{},
			skipTarget:                 "caller-needs-bodies",
		}
		handler.SetPluginHost(host)
		streamRes, errStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Stream:                  true,
			Body:                    rawReq,
			SkipInterceptorPluginID: "caller-needs-bodies",
		})
		if errStream != nil {
			t.Fatalf("ExecuteModelStream() error = %+v", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %+v", chunk.Err)
			}
		}
		if host.baseCalled || !host.exceptCalled {
			t.Fatalf("stream dispatch baseCalled=%v exceptCalled=%v, want false/true", host.baseCalled, host.exceptCalled)
		}
		if host.receivedSkipID != "caller-needs-bodies" {
			t.Fatalf("receivedSkipID = %q, want caller-needs-bodies", host.receivedSkipID)
		}
		if len(host.receivedHeaderReq.OriginalRequest) != 0 || len(host.receivedHeaderReq.RequestBody) != 0 {
			t.Fatalf("stream header-init bodies = original:%q req:%q, want omitted", host.receivedHeaderReq.OriginalRequest, host.receivedHeaderReq.RequestBody)
		}
	})

	t.Run("PolicyWithoutSkipDispatchPreservesBodies", func(t *testing.T) {
		var gotRespReq pluginapi.ResponseInterceptRequest
		var gotStreamHeaderReq pluginapi.StreamChunkInterceptRequest
		respCalled := false
		streamHeaderCalled := false
		host := &issue8981PolicyOnlyNoSkipDispatchHost{
			handlerInterceptorTestHost: &handlerInterceptorTestHost{
				interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
					respCalled = true
					gotRespReq = req
					return pluginapi.ResponseInterceptResponse{Body: req.Body}
				},
				interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
					if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
						streamHeaderCalled = true
						gotStreamHeaderReq = req
					}
					return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
				},
			},
			skipTarget: "caller-needs-bodies",
		}
		handler.SetPluginHost(host)

		if _, errExec := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Body:                    rawReq,
			SkipInterceptorPluginID: "caller-needs-bodies",
		}); errExec != nil {
			t.Fatalf("ExecuteModel() error = %+v", errExec)
		}
		if !respCalled {
			t.Fatal("expected base InterceptResponse to be invoked when InterceptResponseExcept is unsupported")
		}
		if string(gotRespReq.OriginalRequest) != string(rawReq) || string(gotRespReq.RequestBody) != string(rawReq) {
			t.Fatalf("non-skipping host response bodies = original:%q req:%q, want %q", gotRespReq.OriginalRequest, gotRespReq.RequestBody, rawReq)
		}

		streamRes, errStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Stream:                  true,
			Body:                    rawReq,
			SkipInterceptorPluginID: "caller-needs-bodies",
		})
		if errStream != nil {
			t.Fatalf("ExecuteModelStream() error = %+v", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %+v", chunk.Err)
			}
		}
		if !streamHeaderCalled {
			t.Fatal("expected base InterceptStreamChunk to be invoked when InterceptStreamChunkExcept is unsupported")
		}
		if string(gotStreamHeaderReq.OriginalRequest) != string(rawReq) || string(gotStreamHeaderReq.RequestBody) != string(rawReq) {
			t.Fatalf("non-skipping host stream header-init bodies = original:%q req:%q, want %q", gotStreamHeaderReq.OriginalRequest, gotStreamHeaderReq.RequestBody, rawReq)
		}
	})
}
