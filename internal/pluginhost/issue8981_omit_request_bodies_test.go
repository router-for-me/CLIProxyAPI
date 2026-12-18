package pluginhost

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type rawRegisterTestClient struct {
	registerJSON     string
	lastMethod       string
	lastWireRequest  []byte
	responseCalls    int
	streamChunkCalls int
}

func (c *rawRegisterTestClient) Call(_ context.Context, method string, request []byte) ([]byte, error) {
	c.lastMethod = method
	c.lastWireRequest = append([]byte(nil), request...)
	switch method {
	case pluginabi.MethodPluginRegister:
		return marshalRPCEnvelope(json.RawMessage(c.registerJSON))
	case pluginabi.MethodResponseInterceptAfter:
		c.responseCalls++
		return marshalRPCResult(pluginapi.ResponseInterceptResponse{})
	case pluginabi.MethodResponseInterceptStreamChunk:
		c.streamChunkCalls++
		return marshalRPCResult(pluginapi.StreamChunkInterceptResponse{})
	default:
		return marshalRPCResult(rpcEmptyResponse{})
	}
}

func (c *rawRegisterTestClient) Shutdown() {}

type methodOmitResponseAndStreamInterceptor struct {
	responseInterceptorFunc
}

func (methodOmitResponseAndStreamInterceptor) ResponseInterceptorWantsOmitRequestBodies() bool {
	return true
}

func (methodOmitResponseAndStreamInterceptor) StreamChunkInterceptorWantsOmitRequestBodiesOnHeaderInit() bool {
	return true
}

func TestIssue8981_RPCCapabilitiesIncludeResponseAndStreamHeaderInitOmit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		plugin pluginapi.Plugin
	}{
		{
			name: "struct capability flags",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor:                      responseInterceptorFunc{},
					ResponseInterceptorOmitRequestBodies:     true,
					StreamChunkInterceptor:                   responseInterceptorFunc{},
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
				},
			},
		},
		{
			name: "optional interface methods",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor:    methodOmitResponseAndStreamInterceptor{},
					StreamChunkInterceptor: methodOmitResponseAndStreamInterceptor{},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := rpcCapabilitiesFromPlugin(tc.plugin)
			if !caps.ResponseInterceptor || !caps.ResponseInterceptorOmitRequestBodies {
				t.Fatalf("response omit cap not set: %+v", caps)
			}
			if !caps.StreamChunkInterceptor || !caps.StreamChunkOmitRequestBodiesOnHeaderInit {
				t.Fatalf("stream header-init omit cap not set: %+v", caps)
			}
			raw, errMarshal := json.Marshal(caps)
			if errMarshal != nil {
				t.Fatalf("Marshal() error = %v", errMarshal)
			}
			var decoded map[string]any
			if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
				t.Fatalf("Unmarshal() error = %v", errUnmarshal)
			}
			if decoded["response_interceptor_omit_request_bodies"] != true {
				t.Fatalf("response_interceptor_omit_request_bodies = %#v, want true", decoded["response_interceptor_omit_request_bodies"])
			}
			if decoded["stream_chunk_omit_request_bodies_on_header_init"] != true {
				t.Fatalf("stream_chunk_omit_request_bodies_on_header_init = %#v, want true", decoded["stream_chunk_omit_request_bodies_on_header_init"])
			}
		})
	}
}

func TestIssue8981_RPCResponseInterceptorOmitsRequestBodiesOnWire(t *testing.T) {
	client := &rawRegisterTestClient{
		registerJSON: `{
			"schema_version": 13,
			"metadata": {"name": "omit-resp-bodies", "version": "1.0.0"},
			"capabilities": {
				"response_interceptor": true,
				"response_interceptor_omit_request_bodies": true
			}
		}`,
	}
	registered, errRegister := registerRPCPlugin(context.Background(), nil, "omit-resp-bodies", client, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	if !registered.Capabilities.ResponseInterceptorOmitRequestBodies {
		t.Fatal("registered ResponseInterceptorOmitRequestBodies = false, want true")
	}
	host := newHostWithRecords(capabilityRecord{id: "omit-resp-bodies", plugin: registered})
	if !host.HasResponseInterceptors() {
		t.Fatal("HasResponseInterceptors() = false, want true")
	}
	if host.ResponseInterceptorIncludesRequestBody() {
		t.Fatal("ResponseInterceptorIncludesRequestBody() = true, want false when all response interceptors opt out")
	}

	largeBody := bytes.Repeat([]byte("a"), 256<<10)
	_ = host.InterceptResponse(context.Background(), pluginapi.ResponseInterceptRequest{
		Kind:            pluginapi.ResponseInterceptKindExecution,
		RequestID:       "req-8981",
		SourceFormat:    "openai",
		Model:           "gpt-5",
		RequestedModel:  "gpt-5",
		RequestHeaders:  http.Header{"X-Req": []string{"1"}},
		ResponseHeaders: http.Header{"X-Resp": []string{"2"}},
		OriginalRequest: largeBody,
		RequestBody:     largeBody,
		Body:            []byte(`{"id":"resp-1"}`),
		StatusCode:      http.StatusOK,
		Metadata:        map[string]any{"k": "v"},
	})

	if client.responseCalls != 1 {
		t.Fatalf("responseCalls = %d, want 1", client.responseCalls)
	}
	if len(client.lastWireRequest) >= 4096 {
		t.Fatalf("wire payload len = %d, want small frame without large request bodies", len(client.lastWireRequest))
	}
	var decoded pluginapi.ResponseInterceptRequest
	if errUnmarshal := json.Unmarshal(client.lastWireRequest, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal wire request: %v", errUnmarshal)
	}
	if len(decoded.OriginalRequest) != 0 || len(decoded.RequestBody) != 0 {
		t.Fatalf("wire request bodies = original:%q request:%q, want omitted", decoded.OriginalRequest, decoded.RequestBody)
	}
	if decoded.Kind != pluginapi.ResponseInterceptKindExecution || decoded.RequestID != "req-8981" {
		t.Fatalf("wire Kind=%q RequestID=%q, want execution / req-8981", decoded.Kind, decoded.RequestID)
	}
	if decoded.RequestHeaders.Get("X-Req") != "1" || decoded.ResponseHeaders.Get("X-Resp") != "2" {
		t.Fatalf("wire headers lost: req=%#v resp=%#v", decoded.RequestHeaders, decoded.ResponseHeaders)
	}
	if decoded.Metadata["k"] != "v" || string(decoded.Body) != `{"id":"resp-1"}` {
		t.Fatalf("wire metadata/body lost: meta=%#v body=%q", decoded.Metadata, decoded.Body)
	}
}

func TestIssue8981_RPCStreamChunkHeaderInitOmitsRequestBodiesOnWire(t *testing.T) {
	client := &rawRegisterTestClient{
		registerJSON: `{
			"schema_version": 13,
			"metadata": {"name": "omit-stream-init-bodies", "version": "1.0.0"},
			"capabilities": {
				"response_stream_interceptor": true,
				"stream_chunk_omit_request_bodies_on_header_init": true
			}
		}`,
	}
	registered, errRegister := registerRPCPlugin(context.Background(), nil, "omit-stream-init-bodies", client, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	if !registered.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit {
		t.Fatal("registered StreamChunkOmitRequestBodiesOnHeaderInit = false, want true")
	}
	host := newHostWithRecords(capabilityRecord{id: "omit-stream-init-bodies", plugin: registered})
	if host.StreamChunkHeaderInitIncludesRequestBody() {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody() = true, want false when all stream interceptors opt out")
	}
	if host.StreamChunkPayloadIncludesRequestBody() {
		t.Fatal("StreamChunkPayloadIncludesRequestBody() = true, want false for schema v13")
	}

	largeBody := bytes.Repeat([]byte("b"), 256<<10)
	_ = host.InterceptStreamChunk(context.Background(), pluginapi.StreamChunkInterceptRequest{
		RequestID:       "req-stream-8981",
		SourceFormat:    "openai",
		Model:           "gpt-5",
		RequestedModel:  "gpt-5",
		RequestHeaders:  http.Header{"X-Req": []string{"1"}},
		ResponseHeaders: http.Header{"X-Resp": []string{"2"}},
		OriginalRequest: largeBody,
		RequestBody:     largeBody,
		ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
		Metadata:        map[string]any{"k": "v"},
	})

	if client.streamChunkCalls != 1 {
		t.Fatalf("streamChunkCalls = %d, want 1", client.streamChunkCalls)
	}
	if len(client.lastWireRequest) >= 4096 {
		t.Fatalf("wire payload len = %d, want small frame without large request bodies", len(client.lastWireRequest))
	}
	var decoded pluginapi.StreamChunkInterceptRequest
	if errUnmarshal := json.Unmarshal(client.lastWireRequest, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal wire request: %v", errUnmarshal)
	}
	if len(decoded.OriginalRequest) != 0 || len(decoded.RequestBody) != 0 {
		t.Fatalf("wire header-init bodies = original:%q request:%q, want omitted", decoded.OriginalRequest, decoded.RequestBody)
	}
	if decoded.RequestID != "req-stream-8981" || decoded.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		t.Fatalf("wire RequestID=%q ChunkIndex=%d", decoded.RequestID, decoded.ChunkIndex)
	}
	if decoded.RequestHeaders.Get("X-Req") != "1" || decoded.ResponseHeaders.Get("X-Resp") != "2" || decoded.Metadata["k"] != "v" {
		t.Fatalf("wire headers/metadata lost: req=%#v resp=%#v meta=%#v", decoded.RequestHeaders, decoded.ResponseHeaders, decoded.Metadata)
	}
}

func TestIssue8981_ResponseInterceptorOmitPolicyAndSchemaGating(t *testing.T) {
	emptyHost := newHostWithRecords()
	if emptyHost.HasResponseInterceptors() || emptyHost.ResponseInterceptorIncludesRequestBody() {
		t.Fatal("empty host should report HasResponseInterceptors=false and ResponseInterceptorIncludesRequestBody=false")
	}

	var omitGot, defaultGot, legacyGot pluginapi.ResponseInterceptRequest
	host := newHostWithRecords(
		capabilityRecord{
			id: "omit-v13",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionResponseInterceptorOmitRequestBodies,
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptorOmitRequestBodies: true,
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
							omitGot = req
							return pluginapi.ResponseInterceptResponse{
								Headers: http.Header{"X-Omit": []string{"ok"}},
							}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id: "default-v13",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionResponseInterceptorOmitRequestBodies,
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
							defaultGot = req
							// Mutate delivered slices to verify isolation for in-process plugins.
							req.OriginalRequest[0] = 'X'
							req.RequestBody[0] = 'Y'
							return pluginapi.ResponseInterceptResponse{}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id: "legacy-v12-flag-ignored",
			plugin: pluginapi.Plugin{
				SchemaVersion: 12,
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptorOmitRequestBodies: true,
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
							legacyGot = req
							return pluginapi.ResponseInterceptResponse{}, nil
						},
					},
				},
			},
		},
	)

	if !host.HasResponseInterceptors() {
		t.Fatal("HasResponseInterceptors() = false, want true")
	}
	if !host.ResponseInterceptorIncludesRequestBody() {
		t.Fatal("ResponseInterceptorIncludesRequestBody() = false, want true with non-opt-out and schema < 13 plugins")
	}

	orig := []byte("original-req")
	reqBody := []byte("executed-req")
	out := host.InterceptResponse(context.Background(), pluginapi.ResponseInterceptRequest{
		Kind:            pluginapi.ResponseInterceptKindExecution,
		RequestID:       "req-mix",
		OriginalRequest: orig,
		RequestBody:     reqBody,
		Body:            []byte("resp-body"),
	})
	if out.Headers.Get("X-Omit") != "ok" {
		t.Fatalf("merged headers = %#v, want X-Omit=ok", out.Headers)
	}
	if len(omitGot.OriginalRequest) != 0 || len(omitGot.RequestBody) != 0 {
		t.Fatalf("omit-v13 received request bodies = original:%q req:%q, want nil", omitGot.OriginalRequest, omitGot.RequestBody)
	}
	if omitGot.Kind != pluginapi.ResponseInterceptKindExecution || omitGot.RequestID != "req-mix" {
		t.Fatalf("omit-v13 lost Kind/RequestID: %+v", omitGot)
	}
	if len(defaultGot.OriginalRequest) == 0 || len(defaultGot.RequestBody) == 0 {
		t.Fatalf("default-v13 missing request bodies")
	}
	if string(legacyGot.OriginalRequest) != "original-req" || string(legacyGot.RequestBody) != "executed-req" {
		t.Fatalf("legacy-v12 bodies = original:%q req:%q, want preserved isolated copies", legacyGot.OriginalRequest, legacyGot.RequestBody)
	}
	if string(orig) != "original-req" || string(reqBody) != "executed-req" {
		t.Fatalf("caller slices mutated: orig=%q reqBody=%q", orig, reqBody)
	}

	// Fuse non-opt-out plugins; only omit-v13 remains active.
	host.fusePlugin("default-v13", "test", "boom")
	host.fusePlugin("legacy-v12-flag-ignored", "test", "boom")
	if !host.HasResponseInterceptors() {
		t.Fatal("HasResponseInterceptors() = false while omit-v13 is still active")
	}
	if host.ResponseInterceptorIncludesRequestBody() {
		t.Fatal("ResponseInterceptorIncludesRequestBody() = true after all non-opt-out plugins fused, want false")
	}

	host.fusePlugin("omit-v13", "test", "boom")
	if host.HasResponseInterceptors() {
		t.Fatal("HasResponseInterceptors() = true after all response interceptors fused, want false")
	}
}

func TestIssue8981_StreamChunkHeaderInitOmitPolicyAndSchemaGating(t *testing.T) {
	var omitGot, defaultGot, legacyGot pluginapi.StreamChunkInterceptRequest
	host := newHostWithRecords(
		capabilityRecord{
			id: "omit-v13",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionStreamChunkHeaderInitOmitRequestBodies,
				Capabilities: pluginapi.Capabilities{
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							omitGot = req
							return pluginapi.StreamChunkInterceptResponse{Headers: http.Header{"X-Init": []string{"ok"}}}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id: "default-v13",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionStreamChunkHeaderInitOmitRequestBodies,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							defaultGot = req
							return pluginapi.StreamChunkInterceptResponse{}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id: "legacy-v12-flag-ignored",
			plugin: pluginapi.Plugin{
				SchemaVersion: 12,
				Capabilities: pluginapi.Capabilities{
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							legacyGot = req
							return pluginapi.StreamChunkInterceptResponse{}, nil
						},
					},
				},
			},
		},
	)

	if !host.StreamChunkHeaderInitIncludesRequestBody() {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody() = false, want true with default and schema < 13 plugins")
	}
	if host.StreamChunkPayloadIncludesRequestBody() {
		t.Fatal("StreamChunkPayloadIncludesRequestBody() = true, want false when all plugins are schema >= 3")
	}

	out := host.InterceptStreamChunk(context.Background(), pluginapi.StreamChunkInterceptRequest{
		RequestID:       "stream-mix",
		OriginalRequest: []byte("original-req"),
		RequestBody:     []byte("executed-req"),
		ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
	})
	if out.Headers.Get("X-Init") != "ok" {
		t.Fatalf("header-init merged headers = %#v, want X-Init=ok", out.Headers)
	}
	if len(omitGot.OriginalRequest) != 0 || len(omitGot.RequestBody) != 0 {
		t.Fatalf("omit-v13 header-init bodies = original:%q req:%q, want nil", omitGot.OriginalRequest, omitGot.RequestBody)
	}
	if string(defaultGot.OriginalRequest) != "original-req" || string(defaultGot.RequestBody) != "executed-req" {
		t.Fatalf("default-v13 header-init bodies = original:%q req:%q, want preserved", defaultGot.OriginalRequest, defaultGot.RequestBody)
	}
	if string(legacyGot.OriginalRequest) != "original-req" || string(legacyGot.RequestBody) != "executed-req" {
		t.Fatalf("legacy-v12 header-init bodies = original:%q req:%q, want preserved", legacyGot.OriginalRequest, legacyGot.RequestBody)
	}

	host.fusePlugin("default-v13", "test", "boom")
	host.fusePlugin("legacy-v12-flag-ignored", "test", "boom")
	if host.StreamChunkHeaderInitIncludesRequestBody() {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody() = true after non-opt-out plugins fused, want false")
	}
}

func TestIssue8981_HostSkipsLargeRequestBodyClonesWhenOptedOut(t *testing.T) {
	client := &rawRegisterTestClient{
		registerJSON: `{
			"schema_version": 13,
			"metadata": {"name": "omit-alloc", "version": "1.0.0"},
			"capabilities": {
				"response_interceptor": true,
				"response_interceptor_omit_request_bodies": true,
				"response_stream_interceptor": true,
				"stream_chunk_omit_request_bodies_on_header_init": true
			}
		}`,
	}
	registered, errRegister := registerRPCPlugin(context.Background(), nil, "omit-alloc", client, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	host := newHostWithRecords(capabilityRecord{id: "omit-alloc", plugin: registered})

	largeBody := bytes.Repeat([]byte("z"), 512<<10)
	respReq := pluginapi.ResponseInterceptRequest{
		Kind:            pluginapi.ResponseInterceptKindExecution,
		RequestID:       "req-alloc",
		OriginalRequest: largeBody,
		RequestBody:     largeBody,
		Body:            []byte(`{"ok":true}`),
	}
	streamReq := pluginapi.StreamChunkInterceptRequest{
		RequestID:       "stream-alloc",
		OriginalRequest: largeBody,
		RequestBody:     largeBody,
		ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
	}

	// Warm up before measuring allocations.
	_ = host.InterceptResponse(context.Background(), respReq)
	_ = host.InterceptStreamChunk(context.Background(), streamReq)

	const iterations = 8
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < iterations; i++ {
		_ = host.InterceptResponse(context.Background(), respReq)
		_ = host.InterceptStreamChunk(context.Background(), streamReq)
	}
	runtime.ReadMemStats(&after)
	bytesPerIter := (after.TotalAlloc - before.TotalAlloc) / iterations
	if bytesPerIter >= uint64(len(largeBody)/2) {
		t.Fatalf("allocated %d bytes/iter for opted-out interceptors with %d-byte request body; expected request body clones to be skipped", bytesPerIter, len(largeBody))
	}
}

type issue8981StaticExecutor struct {
	provider string
	exec     func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	stream   func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
}

func (e *issue8981StaticExecutor) Identifier() string { return e.provider }

func (e *issue8981StaticExecutor) Execute(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	if e.exec != nil {
		return e.exec(ctx, auth, req, opts)
	}
	return coreexecutor.Response{
		Payload: []byte(`{"id":"resp-ok"}`),
		Headers: http.Header{"X-Upstream": []string{"ok"}},
	}, nil
}

func (e *issue8981StaticExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if e.stream != nil {
		return e.stream(ctx, auth, req, opts)
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
	close(chunks)
	return &coreexecutor.StreamResult{
		Headers: http.Header{"X-Upstream": []string{"stream"}},
		Chunks:  chunks,
	}, nil
}

func (e *issue8981StaticExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue8981StaticExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"total_tokens":1}`)}, nil
}

func (e *issue8981StaticExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func newIssue8981TestHandler(t *testing.T, model string, exec *issue8981StaticExecutor) *handlers.BaseAPIHandler {
	t.Helper()
	provider := "issue8981-prov"
	if exec == nil {
		exec = &issue8981StaticExecutor{provider: provider}
	} else if exec.provider == "" {
		exec.provider = provider
	}
	authID := "issue8981-auth-" + model
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, exec.provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient(authID)
	})
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.RegisterExecutor(exec)
	if _, errReg := mgr.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: exec.provider,
		Status:   coreauth.StatusActive,
	}); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	return handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, mgr)
}

func swapHostRecordsForTest(host *Host, records ...capabilityRecord) {
	setHostSnapshotForTest(host, true, records...)
}

type issue8981SyncPointHost struct {
	*Host
	onHasResponse func()
	onHasStream   func()
}

func (h *issue8981SyncPointHost) HasResponseInterceptors() bool {
	return h.HasResponseInterceptorsExcept("")
}

func (h *issue8981SyncPointHost) HasResponseInterceptorsExcept(skipPluginID string) bool {
	ok := h.Host.HasResponseInterceptorsExcept(skipPluginID)
	if h.onHasResponse != nil {
		h.onHasResponse()
	}
	return ok
}

func (h *issue8981SyncPointHost) HasStreamInterceptors() bool {
	return h.HasStreamInterceptorsExcept("")
}

func (h *issue8981SyncPointHost) HasStreamInterceptorsExcept(skipPluginID string) bool {
	ok := h.Host.HasStreamInterceptorsExcept(skipPluginID)
	if h.onHasStream != nil {
		h.onHasStream()
	}
	return ok
}

type issue8981DirectPluginExecutorRouter struct {
	pluginID string
	stream   func(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
}

func (r *issue8981DirectPluginExecutorRouter) HasModelRouters() bool { return true }

func (r *issue8981DirectPluginExecutorRouter) RouteModel(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
	return pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetExecutor,
		Target:     r.pluginID,
	}, true
}

func (r *issue8981DirectPluginExecutorRouter) ExecutePluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (r *issue8981DirectPluginExecutorRouter) ExecutePluginExecutorStream(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return r.stream(ctx, pluginID, req, opts)
}

func (r *issue8981DirectPluginExecutorRouter) CountPluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func TestIssue8981_HotReloadSyncPointResponseInterceptorPreservesBodies(t *testing.T) {
	model := "issue8981-sync-resp-model"
	var omitCalled atomic.Bool
	var legacyCalled atomic.Bool
	var legacyOriginal []byte
	var legacyRequest []byte

	omitRecord := capabilityRecord{
		id: "omit-v13",
		plugin: pluginapi.Plugin{
			SchemaVersion: pluginabi.SchemaVersion,
			Capabilities: pluginapi.Capabilities{
				ResponseInterceptor: responseInterceptorFunc{
					interceptResponse: func(_ context.Context, _ pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
						omitCalled.Store(true)
						return pluginapi.ResponseInterceptResponse{}, nil
					},
				},
				ResponseInterceptorOmitRequestBodies: true,
			},
		},
	}
	legacyRecord := capabilityRecord{
		id: "legacy-v12",
		plugin: pluginapi.Plugin{
			SchemaVersion: 12,
			Capabilities: pluginapi.Capabilities{
				ResponseInterceptor: responseInterceptorFunc{
					interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
						legacyCalled.Store(true)
						legacyOriginal = bytes.Clone(req.OriginalRequest)
						legacyRequest = bytes.Clone(req.RequestBody)
						if len(req.OriginalRequest) > 0 {
							req.OriginalRequest[0] = 'X'
						}
						if len(req.RequestBody) > 0 {
							req.RequestBody[0] = 'Y'
						}
						return pluginapi.ResponseInterceptResponse{}, nil
					},
				},
			},
		},
	}

	host := newHostWithRecords(omitRecord)
	syncHost := &issue8981SyncPointHost{
		Host: host,
		onHasResponse: func() {
			// Simulate hot-reload swapping in a legacy v12 plugin between handler check and dispatch.
			swapHostRecordsForTest(host, legacyRecord)
		},
	}
	handler := newIssue8981TestHandler(t, model, nil)
	handler.SetPluginHost(syncHost)

	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"keep-intact"}]}`, model))
	rawReqCopy := bytes.Clone(rawReq)
	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", model, rawReq, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	if omitCalled.Load() {
		t.Fatal("replaced v13 opt-out plugin should not have been invoked")
	}
	if !legacyCalled.Load() {
		t.Fatal("hot-reloaded legacy v12 response interceptor was not invoked")
	}
	if !bytes.Equal(legacyOriginal, rawReqCopy) || !bytes.Equal(legacyRequest, rawReqCopy) {
		t.Fatalf("hot-reloaded legacy v12 received missing bodies: original=%q req=%q, want %q", legacyOriginal, legacyRequest, rawReqCopy)
	}
	if !bytes.Equal(rawReq, rawReqCopy) {
		t.Fatal("in-process legacy plugin mutated caller-owned rawReq slice")
	}
}

func TestIssue8981_HotReloadSyncPointStreamHeaderInitPreservesBodies(t *testing.T) {
	runCase := func(t *testing.T, pluginExecutor bool) {
		t.Helper()
		model := "issue8981-sync-stream-auth"
		if pluginExecutor {
			model = "issue8981-sync-stream-plugin"
		}
		var omitCalled atomic.Bool
		var legacyHeaderCalled atomic.Bool
		var legacyOriginal []byte
		var legacyRequest []byte

		omitRecord := capabilityRecord{
			id: "omit-v13-stream",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersion,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							omitCalled.Store(true)
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
				},
			},
		}
		legacyRecord := capabilityRecord{
			id: "legacy-v12-stream",
			plugin: pluginapi.Plugin{
				SchemaVersion: 12,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
								legacyHeaderCalled.Store(true)
								legacyOriginal = bytes.Clone(req.OriginalRequest)
								legacyRequest = bytes.Clone(req.RequestBody)
								if len(req.OriginalRequest) > 0 {
									req.OriginalRequest[0] = 'X'
								}
								if len(req.RequestBody) > 0 {
									req.RequestBody[0] = 'Y'
								}
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		}

		host := newHostWithRecords(omitRecord)
		syncHost := &issue8981SyncPointHost{
			Host: host,
			onHasStream: func() {
				// Swap in legacy v12 plugin after HasStreamInterceptorsExcept and before header-init dispatch.
				swapHostRecordsForTest(host, legacyRecord)
			},
		}
		var handler *handlers.BaseAPIHandler
		if pluginExecutor {
			handler = handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
			handler.SetModelRouterHost(&issue8981DirectPluginExecutorRouter{
				pluginID: "issue8981-stream-exec",
				stream: func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					chunks := make(chan coreexecutor.StreamChunk, 1)
					chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
					close(chunks)
					return &coreexecutor.StreamResult{
						Headers: http.Header{"X-Plugin-Stream": []string{"1"}},
						Chunks:  chunks,
					}, nil
				},
			})
		} else {
			handler = newIssue8981TestHandler(t, model, nil)
		}
		handler.SetPluginHost(syncHost)

		rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"stream-intact"}]}`, model))
		rawReqCopy := bytes.Clone(rawReq)
		dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
		for range dataChan {
		}
		for msg := range errChan {
			if msg != nil {
				t.Fatalf("unexpected stream error: %+v", msg)
			}
		}
		if omitCalled.Load() {
			t.Fatal("replaced v13 opt-out stream plugin should not have been invoked")
		}
		if !legacyHeaderCalled.Load() {
			t.Fatal("hot-reloaded legacy v12 stream interceptor did not receive header-init")
		}
		if !bytes.Equal(legacyOriginal, rawReqCopy) || !bytes.Equal(legacyRequest, rawReqCopy) {
			t.Fatalf("hot-reloaded legacy v12 header-init received missing bodies: original=%q req=%q, want %q", legacyOriginal, legacyRequest, rawReqCopy)
		}
		if !bytes.Equal(rawReq, rawReqCopy) {
			t.Fatal("in-process legacy stream plugin mutated caller-owned rawReq slice")
		}
	}

	t.Run("AuthManagerStream", func(t *testing.T) { runCase(t, false) })
	t.Run("PluginExecutorStream", func(t *testing.T) { runCase(t, true) })
}

func TestIssue8981_MidStreamReloadToLegacyV2PreservesChunkRequestBodies(t *testing.T) {
	model := "issue8981-midstream-v2"
	var v2ChunkOriginal []byte
	var v2ChunkRequest []byte
	var v2ChunkCalled atomic.Bool

	var host *Host
	legacyV2 := capabilityRecord{
		id: "legacy-v2",
		plugin: pluginapi.Plugin{
			SchemaVersion: 2,
			Capabilities: pluginapi.Capabilities{
				StreamChunkInterceptor: responseInterceptorFunc{
					interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
						if req.ChunkIndex >= 0 {
							v2ChunkCalled.Store(true)
							v2ChunkOriginal = bytes.Clone(req.OriginalRequest)
							v2ChunkRequest = bytes.Clone(req.RequestBody)
						}
						return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
					},
				},
			},
		},
	}
	omitV13 := capabilityRecord{
		id: "omit-v13",
		plugin: pluginapi.Plugin{
			SchemaVersion: pluginabi.SchemaVersion,
			Capabilities: pluginapi.Capabilities{
				StreamChunkInterceptor: responseInterceptorFunc{
					interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
						if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
							swapHostRecordsForTest(host, legacyV2)
						}
						return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
					},
				},
				StreamChunkOmitRequestBodiesOnHeaderInit: true,
			},
		},
	}
	host = newHostWithRecords(omitV13)
	handler := newIssue8981TestHandler(t, model, nil)
	handler.SetPluginHost(host)

	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"midstream-v2"}]}`, model))
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
	for range dataChan {
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("unexpected stream error: %+v", msg)
		}
	}
	if !v2ChunkCalled.Load() {
		t.Fatal("expected hot-reloaded schema v2 plugin to receive payload chunk")
	}
	if !bytes.Equal(v2ChunkOriginal, rawReq) || !bytes.Equal(v2ChunkRequest, rawReq) {
		t.Fatalf("hot-reloaded schema v2 payload chunk bodies = original:%q req:%q, want %q", v2ChunkOriginal, v2ChunkRequest, rawReq)
	}
}

func TestIssue8981_LegacyStreamSnapshotSurvivesCallerBufferReuse(t *testing.T) {
	runCase := func(t *testing.T, pluginExecutor bool) {
		t.Helper()
		model := "issue8981-v2-reuse-auth"
		if pluginExecutor {
			model = "issue8981-v2-reuse-plugin"
		}

		var headerOrig, headerReq []byte
		var chunk1Orig, chunk1Req []byte
		var chunk1Seen atomic.Bool

		legacyV2 := capabilityRecord{
			id: "legacy-v2-reuse",
			plugin: pluginapi.Plugin{
				SchemaVersion: 2,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							switch req.ChunkIndex {
							case pluginapi.StreamChunkHeaderInitIndex:
								headerOrig = bytes.Clone(req.OriginalRequest)
								headerReq = bytes.Clone(req.RequestBody)
							case 1:
								chunk1Seen.Store(true)
								chunk1Orig = bytes.Clone(req.OriginalRequest)
								chunk1Req = bytes.Clone(req.RequestBody)
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		}
		host := newHostWithRecords(legacyV2)

		releaseSecondChunk := make(chan struct{})
		startStream := func() (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
			go func() {
				<-releaseSecondChunk
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-1")}
				close(chunks)
			}()
			return &coreexecutor.StreamResult{
				Headers: http.Header{"X-Upstream": []string{"stream"}},
				Chunks:  chunks,
			}, nil
		}

		var handler *handlers.BaseAPIHandler
		if pluginExecutor {
			handler = handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
			handler.SetModelRouterHost(&issue8981DirectPluginExecutorRouter{
				pluginID: "issue8981-reuse-exec",
				stream: func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					return startStream()
				},
			})
		} else {
			handler = newIssue8981TestHandler(t, model, &issue8981StaticExecutor{
				stream: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					return startStream()
				},
			})
		}
		handler.SetPluginHost(host)

		rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"original-payload"}]}`, model))
		expected := bytes.Clone(rawReq)

		dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq, "")
		// Mutate caller's input buffer after ExecuteStreamWithAuthManager returns while chunk 1 is blocked.
		copy(rawReq, bytes.Repeat([]byte("Z"), len(rawReq)))
		close(releaseSecondChunk)

		for range dataChan {
		}
		for msg := range errChan {
			if msg != nil {
				t.Fatalf("unexpected stream error: %+v", msg)
			}
		}
		if !chunk1Seen.Load() {
			t.Fatal("expected legacy schema v2 plugin to receive chunk 1")
		}
		if !bytes.Equal(headerOrig, expected) || !bytes.Equal(headerReq, expected) {
			t.Fatalf("header-init bodies = original:%q req:%q, want %q", headerOrig, headerReq, expected)
		}
		if !bytes.Equal(chunk1Orig, expected) || !bytes.Equal(chunk1Req, expected) {
			t.Fatalf("chunk 1 bodies after caller buffer reuse = original:%q req:%q, want %q", chunk1Orig, chunk1Req, expected)
		}
	}

	t.Run("AuthManagerStream", func(t *testing.T) { runCase(t, false) })
	t.Run("PluginExecutorStream", func(t *testing.T) { runCase(t, true) })
}

func TestIssue8981_PostReturnLegacyV2ReloadDefersUntilNextStream(t *testing.T) {
	runCase := func(t *testing.T, pluginExecutor bool) {
		t.Helper()
		model := "issue8981-post-return-v2-auth"
		if pluginExecutor {
			model = "issue8981-post-return-v2-plugin"
		}

		var v13HeaderCalled atomic.Bool
		var v2Calls atomic.Int32
		var v2HeaderOrig, v2HeaderReq []byte
		var v2Chunk1Orig, v2Chunk1Req []byte
		var v2Chunk1Seen atomic.Bool

		omitV13 := capabilityRecord{
			id: "omit-v13-init",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersion,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
								v13HeaderCalled.Store(true)
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
				},
			},
		}
		legacyV2 := capabilityRecord{
			id: "late-legacy-v2",
			plugin: pluginapi.Plugin{
				SchemaVersion: 2,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							v2Calls.Add(1)
							switch req.ChunkIndex {
							case pluginapi.StreamChunkHeaderInitIndex:
								v2HeaderOrig = bytes.Clone(req.OriginalRequest)
								v2HeaderReq = bytes.Clone(req.RequestBody)
							case 1:
								v2Chunk1Seen.Store(true)
								v2Chunk1Orig = bytes.Clone(req.OriginalRequest)
								v2Chunk1Req = bytes.Clone(req.RequestBody)
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		}
		host := newHostWithRecords(omitV13)

		var releaseSecondChunk chan struct{}
		startStream := func() (*coreexecutor.StreamResult, error) {
			gate := releaseSecondChunk
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
			go func() {
				<-gate
				chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-1")}
				close(chunks)
			}()
			return &coreexecutor.StreamResult{
				Headers: http.Header{"X-Upstream": []string{"stream"}},
				Chunks:  chunks,
			}, nil
		}

		var handler *handlers.BaseAPIHandler
		if pluginExecutor {
			handler = handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
			handler.SetModelRouterHost(&issue8981DirectPluginExecutorRouter{
				pluginID: "issue8981-post-return-exec",
				stream: func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					return startStream()
				},
			})
		} else {
			handler = newIssue8981TestHandler(t, model, &issue8981StaticExecutor{
				stream: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					return startStream()
				},
			})
		}
		handler.SetPluginHost(host)

		// Stream 1: starts with opted-out v13 plugin (zero snapshot). Caller overwrites rawReq
		// after return, then legacy v2 hot-reloads before chunk 1. Legacy v2 must be deferred
		// to the next stream rather than invoked with missing or corrupted bodies.
		releaseSecondChunk = make(chan struct{})
		rawReq1 := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"stream-1"}]}`, model))
		dataChan1, _, errChan1 := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq1, "")
		if !v13HeaderCalled.Load() {
			t.Fatal("expected initial v13 plugin to receive header-init before return")
		}
		copy(rawReq1, bytes.Repeat([]byte("Z"), len(rawReq1)))
		swapHostRecordsForTest(host, legacyV2)
		close(releaseSecondChunk)

		for range dataChan1 {
		}
		for msg := range errChan1 {
			if msg != nil {
				t.Fatalf("unexpected stream 1 error: %+v", msg)
			}
		}
		if got := v2Calls.Load(); got != 0 {
			t.Fatalf("late-reloaded legacy v2 invoked %d times on unsnapshotted stream 1, want 0 (deferred to next stream)", got)
		}

		// Stream 2: starts with legacy v2 active; receives full original request bodies on
		// header-init and chunk 1 even after caller overwrites rawReq2 post-return.
		releaseSecondChunk = make(chan struct{})
		rawReq2 := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"stream-2"}]}`, model))
		expected2 := bytes.Clone(rawReq2)
		dataChan2, _, errChan2 := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", model, rawReq2, "")
		copy(rawReq2, bytes.Repeat([]byte("Z"), len(rawReq2)))
		close(releaseSecondChunk)

		for range dataChan2 {
		}
		for msg := range errChan2 {
			if msg != nil {
				t.Fatalf("unexpected stream 2 error: %+v", msg)
			}
		}
		if !v2Chunk1Seen.Load() {
			t.Fatal("expected legacy v2 plugin to receive chunk 1 on stream 2")
		}
		if !bytes.Equal(v2HeaderOrig, expected2) || !bytes.Equal(v2HeaderReq, expected2) {
			t.Fatalf("stream 2 header-init bodies = original:%q req:%q, want %q", v2HeaderOrig, v2HeaderReq, expected2)
		}
		if !bytes.Equal(v2Chunk1Orig, expected2) || !bytes.Equal(v2Chunk1Req, expected2) {
			t.Fatalf("stream 2 chunk 1 bodies = original:%q req:%q, want %q", v2Chunk1Orig, v2Chunk1Req, expected2)
		}
	}

	t.Run("AuthManagerStream", func(t *testing.T) { runCase(t, false) })
	t.Run("PluginExecutorStream", func(t *testing.T) { runCase(t, true) })
}

func TestIssue8981_NestedChildStreamOverridesParentUnavailableMarker(t *testing.T) {
	runCase := func(t *testing.T, pluginExecutor bool) {
		t.Helper()
		model := "issue8981-nested-child-auth"
		if pluginExecutor {
			model = "issue8981-nested-child-plugin"
		}

		var childHeaderSeen atomic.Bool
		var childChunk0Seen atomic.Bool
		var childChunk0Orig, childChunk0Req []byte
		var childErr atomic.Pointer[string]
		var handler *handlers.BaseAPIHandler

		childReqBody := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"child-stream-body"}]}`, model))

		pluginA := capabilityRecord{
			id: "plugin-a-v2",
			plugin: pluginapi.Plugin{
				SchemaVersion: 2,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							switch req.ChunkIndex {
							case pluginapi.StreamChunkHeaderInitIndex:
								childHeaderSeen.Store(true)
							case 0:
								childChunk0Seen.Store(true)
								childChunk0Orig = bytes.Clone(req.OriginalRequest)
								childChunk0Req = bytes.Clone(req.RequestBody)
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		}
		pluginB := capabilityRecord{
			id: "plugin-b-v13",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersion,
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(ctx context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
							if req.ChunkIndex == 0 {
								if !handlers.StreamChunkPayloadRequestBodiesUnavailable(ctx) {
									msg := "expected outer unsnapshotted stream context to mark payload request bodies unavailable"
									childErr.Store(&msg)
									return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
								}
								// Preserve parent context values (matching HostModelExecuteStream) and start
								// a nested child stream that skips plugin-b so plugin-a (v2) participates.
								childCtx := context.WithoutCancel(ctx)
								childStream, errChild := handler.ExecuteModelStream(childCtx, handlers.ModelExecutionRequest{
									EntryProtocol:           "openai",
									ExitProtocol:            "openai",
									Model:                   model,
									Stream:                  true,
									Body:                    bytes.Clone(childReqBody),
									SkipInterceptorPluginID: "plugin-b-v13",
								})
								if errChild != nil {
									msg := fmt.Sprintf("child ExecuteModelStream error: %+v", errChild)
									childErr.Store(&msg)
									return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
								}
								for chunk := range childStream.Chunks {
									if chunk.Err != nil {
										msg := fmt.Sprintf("child chunk error: %+v", chunk.Err)
										childErr.Store(&msg)
									}
								}
							}
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
					StreamChunkOmitRequestBodiesOnHeaderInit: true,
				},
			},
		}
		host := newHostWithRecords(pluginA, pluginB)

		if pluginExecutor {
			handler = handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
			handler.SetModelRouterHost(&issue8981DirectPluginExecutorRouter{
				pluginID: "issue8981-nested-exec",
				stream: func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					chunks := make(chan coreexecutor.StreamChunk, 1)
					chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk-0")}
					close(chunks)
					return &coreexecutor.StreamResult{
						Headers: http.Header{"X-Upstream": []string{"stream"}},
						Chunks:  chunks,
					}, nil
				},
			})
		} else {
			handler = newIssue8981TestHandler(t, model, nil)
		}
		handler.SetPluginHost(host)

		outerReqBody := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"outer-stream-body"}]}`, model))
		outerStream, errOuter := handler.ExecuteModelStream(context.Background(), handlers.ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Stream:                  true,
			Body:                    outerReqBody,
			SkipInterceptorPluginID: "plugin-a-v2",
		})
		if errOuter != nil {
			t.Fatalf("outer ExecuteModelStream() error = %+v", errOuter)
		}
		for chunk := range outerStream.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected outer stream error: %+v", chunk.Err)
			}
		}
		if errMsg := childErr.Load(); errMsg != nil {
			t.Fatal(*errMsg)
		}
		if !childHeaderSeen.Load() {
			t.Fatal("expected legacy v2 plugin-a to receive child stream header-init")
		}
		if !childChunk0Seen.Load() {
			t.Fatal("expected legacy v2 plugin-a to receive child stream payload chunk 0 (parent unavailable marker leaked into child)")
		}
		if !bytes.Equal(childChunk0Orig, childReqBody) || !bytes.Equal(childChunk0Req, childReqBody) {
			t.Fatalf("child chunk 0 bodies = original:%q req:%q, want %q", childChunk0Orig, childChunk0Req, childReqBody)
		}
	}

	t.Run("AuthManagerStream", func(t *testing.T) { runCase(t, false) })
	t.Run("PluginExecutorStream", func(t *testing.T) { runCase(t, true) })
}

func TestIssue8981_SkipPluginIDPolicyAndZeroAlloc(t *testing.T) {
	model := "issue8981-skip-caller"
	var callerRespCalled atomic.Bool
	var callerStreamCalled atomic.Bool
	var observerRespReq pluginapi.ResponseInterceptRequest
	var observerStreamReq pluginapi.StreamChunkInterceptRequest
	var observerRespCalled atomic.Bool
	var observerHeaderCalled atomic.Bool

	callerLegacy := capabilityRecord{
		id: "caller-legacy",
		plugin: pluginapi.Plugin{
			SchemaVersion: 2,
			Capabilities: pluginapi.Capabilities{
				ResponseInterceptor: responseInterceptorFunc{
					interceptResponse: func(_ context.Context, _ pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
						callerRespCalled.Store(true)
						return pluginapi.ResponseInterceptResponse{}, nil
					},
				},
				StreamChunkInterceptor: responseInterceptorFunc{
					interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
						callerStreamCalled.Store(true)
						return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
					},
				},
			},
		},
	}
	observerOptOut := capabilityRecord{
		id: "observer-optout",
		plugin: pluginapi.Plugin{
			SchemaVersion: pluginabi.SchemaVersion,
			Capabilities: pluginapi.Capabilities{
				ResponseInterceptor: responseInterceptorFunc{
					interceptResponse: func(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
						observerRespCalled.Store(true)
						observerRespReq = req
						return pluginapi.ResponseInterceptResponse{}, nil
					},
				},
				ResponseInterceptorOmitRequestBodies: true,
				StreamChunkInterceptor: responseInterceptorFunc{
					interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
						if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
							observerHeaderCalled.Store(true)
							observerStreamReq = req
						}
						return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
					},
				},
				StreamChunkOmitRequestBodiesOnHeaderInit: true,
			},
		},
	}

	// Single-plugin skip checks: when the only plugin is skipped, detectors report false.
	soloHost := newHostWithRecords(callerLegacy)
	if soloHost.HasResponseInterceptorsExcept("caller-legacy") {
		t.Fatal("HasResponseInterceptorsExcept(caller-legacy) = true when only caller-legacy is active, want false")
	}
	if soloHost.HasStreamInterceptorsExcept("caller-legacy") {
		t.Fatal("HasStreamInterceptorsExcept(caller-legacy) = true when only caller-legacy is active, want false")
	}

	// Mixed host: caller-legacy requires bodies, observer-optout omits them.
	mixedHost := newHostWithRecords(callerLegacy, observerOptOut)
	if !mixedHost.ResponseInterceptorIncludesRequestBodyExcept("") {
		t.Fatal("ResponseInterceptorIncludesRequestBodyExcept(empty) = false, want true")
	}
	if mixedHost.ResponseInterceptorIncludesRequestBodyExcept("caller-legacy") {
		t.Fatal("ResponseInterceptorIncludesRequestBodyExcept(caller-legacy) = true, want false")
	}
	if !mixedHost.StreamChunkHeaderInitIncludesRequestBodyExcept("") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBodyExcept(empty) = false, want true")
	}
	if mixedHost.StreamChunkHeaderInitIncludesRequestBodyExcept("caller-legacy") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBodyExcept(caller-legacy) = true, want false")
	}
	if !mixedHost.StreamChunkPayloadIncludesRequestBodyExcept("") {
		t.Fatal("StreamChunkPayloadIncludesRequestBodyExcept(empty) = false, want true")
	}
	if mixedHost.StreamChunkPayloadIncludesRequestBodyExcept("caller-legacy") {
		t.Fatal("StreamChunkPayloadIncludesRequestBodyExcept(caller-legacy) = true, want false")
	}

	// End-to-end nested execution (non-streaming and streaming) with 512 KiB request body.
	handler := newIssue8981TestHandler(t, model, nil)
	rawReq := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, strings.Repeat("n", 512<<10)))
	noPluginHost := newHostWithRecords()

	// Functional verification: skipped caller is not invoked, observer receives nil bodies.
	handler.SetPluginHost(mixedHost)
	_, errExec := handler.ExecuteModel(context.Background(), handlers.ModelExecutionRequest{
		EntryProtocol:           "openai",
		ExitProtocol:            "openai",
		Model:                   model,
		Body:                    rawReq,
		SkipInterceptorPluginID: "caller-legacy",
	})
	if errExec != nil {
		t.Fatalf("ExecuteModel() error = %+v", errExec)
	}
	if callerRespCalled.Load() {
		t.Fatal("skipped caller-legacy response interceptor should not be invoked")
	}
	if !observerRespCalled.Load() {
		t.Fatal("observer-optout response interceptor should be invoked")
	}
	if len(observerRespReq.OriginalRequest) != 0 || len(observerRespReq.RequestBody) != 0 {
		t.Fatalf("observer-optout response bodies = original:%d req:%d, want 0", len(observerRespReq.OriginalRequest), len(observerRespReq.RequestBody))
	}

	streamRes, errStream := handler.ExecuteModelStream(context.Background(), handlers.ModelExecutionRequest{
		EntryProtocol:           "openai",
		ExitProtocol:            "openai",
		Model:                   model,
		Stream:                  true,
		Body:                    rawReq,
		SkipInterceptorPluginID: "caller-legacy",
	})
	if errStream != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errStream)
	}
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %+v", chunk.Err)
		}
	}
	if callerStreamCalled.Load() {
		t.Fatal("skipped caller-legacy stream interceptor should not be invoked")
	}
	if !observerHeaderCalled.Load() {
		t.Fatal("observer-optout stream interceptor should receive header-init")
	}
	if len(observerStreamReq.OriginalRequest) != 0 || len(observerStreamReq.RequestBody) != 0 {
		t.Fatalf("observer-optout header-init bodies = original:%d req:%d, want 0", len(observerStreamReq.OriginalRequest), len(observerStreamReq.RequestBody))
	}

	// Allocation regression check: skipping the only body-requiring plugin adds zero body clones.
	measureNonStream := func(h handlers.PluginInterceptorHost) uint64 {
		handler.SetPluginHost(h)
		const iterations = 4
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < iterations; i++ {
			_, errRun := handler.ExecuteModel(context.Background(), handlers.ModelExecutionRequest{
				EntryProtocol:           "openai",
				ExitProtocol:            "openai",
				Model:                   model,
				Body:                    rawReq,
				SkipInterceptorPluginID: "caller-legacy",
			})
			if errRun != nil {
				t.Fatalf("ExecuteModel() error = %+v", errRun)
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / iterations
	}
	measureStream := func(h handlers.PluginInterceptorHost) uint64 {
		handler.SetPluginHost(h)
		const iterations = 4
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < iterations; i++ {
			sr, errRun := handler.ExecuteModelStream(context.Background(), handlers.ModelExecutionRequest{
				EntryProtocol:           "openai",
				ExitProtocol:            "openai",
				Model:                   model,
				Stream:                  true,
				Body:                    rawReq,
				SkipInterceptorPluginID: "caller-legacy",
			})
			if errRun != nil {
				t.Fatalf("ExecuteModelStream() error = %+v", errRun)
			}
			for chunk := range sr.Chunks {
				if chunk.Err != nil {
					t.Fatalf("unexpected stream error: %+v", chunk.Err)
				}
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / iterations
	}

	baseNonStream := measureNonStream(noPluginHost)
	skipNonStream := measureNonStream(mixedHost)
	if skipNonStream > baseNonStream && skipNonStream-baseNonStream >= uint64(len(rawReq)/2) {
		t.Fatalf("nested non-stream with skipped caller added %d bytes/iter over baseline (%d vs %d) for %d-byte request; expected zero body clones", skipNonStream-baseNonStream, skipNonStream, baseNonStream, len(rawReq))
	}

	baseStream := measureStream(noPluginHost)
	skipStream := measureStream(mixedHost)
	if skipStream > baseStream && skipStream-baseStream >= uint64(len(rawReq)/2) {
		t.Fatalf("nested stream with skipped caller added %d bytes/iter over baseline (%d vs %d) for %d-byte request; expected zero body clones", skipStream-baseStream, skipStream, baseStream, len(rawReq))
	}
}
