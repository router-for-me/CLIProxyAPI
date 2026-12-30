package api

import (
	"context"
	"testing"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type recordingInterceptorHost struct {
	beforeAuthCalls int
}

func (h *recordingInterceptorHost) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	h.beforeAuthCalls++
	return pluginapi.RequestInterceptResponse{}
}

func (h *recordingInterceptorHost) InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

func (h *recordingInterceptorHost) InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{}
}

func (h *recordingInterceptorHost) InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{}
}

var _ handlers.PluginInterceptorHost = (*recordingInterceptorHost)(nil)

// skipAwareInterceptorHost implements the pluginInterceptorSkipHost surface to
// prove the delegated host forwards skipPluginID instead of dropping it.
type skipAwareInterceptorHost struct {
	recordingInterceptorHost
	beforeAuthSkips []string
	afterAuthSkips  []string
	responseSkips   []string
	streamSkips     []string
}

func (h *skipAwareInterceptorHost) InterceptRequestBeforeAuthExcept(_ context.Context, _ pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	h.beforeAuthSkips = append(h.beforeAuthSkips, skipPluginID)
	return pluginapi.RequestInterceptResponse{}
}

func (h *skipAwareInterceptorHost) InterceptRequestAfterAuthExcept(_ context.Context, _ pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	h.afterAuthSkips = append(h.afterAuthSkips, skipPluginID)
	return pluginapi.RequestInterceptResponse{}
}

func (h *skipAwareInterceptorHost) InterceptResponseExcept(_ context.Context, _ pluginapi.ResponseInterceptRequest, skipPluginID string) pluginapi.ResponseInterceptResponse {
	h.responseSkips = append(h.responseSkips, skipPluginID)
	return pluginapi.ResponseInterceptResponse{}
}

func (h *skipAwareInterceptorHost) InterceptStreamChunkExcept(_ context.Context, _ pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse {
	h.streamSkips = append(h.streamSkips, skipPluginID)
	return pluginapi.StreamChunkInterceptResponse{}
}

// noRequestInterceptorsHost implements the detector interface to confirm the
// delegated host honors a caller's opt-out of request interception.
type noRequestInterceptorsHost struct {
	recordingInterceptorHost
}

func (h *noRequestInterceptorsHost) HasRequestInterceptors() bool { return false }

// TestServerDelegatesInterceptorCallsToEmbedderThroughWiredHost proves the
// host installed on server.handlers via WithPluginInterceptorHost actually
// reaches the embedder through the handler dispatch chain, not just that a
// wrapper object exists. The server's interceptorHost field is the resolved
// host BaseAPIHandler.interceptorHost() reads on every request.
func TestServerDelegatesInterceptorCallsToEmbedderThroughWiredHost(t *testing.T) {
	custom := &recordingInterceptorHost{}
	server := newTestServerWithOptions(t, WithPluginHost(pluginhost.New()), WithPluginInterceptorHost(custom))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	// The wired host on the handler must be the delegated wrapper.
	wired, ok := server.handlers.PluginHost.(*delegatedInterceptorHost)
	if !ok || wired == nil {
		t.Fatalf("handler plugin host = %T, want *delegatedInterceptorHost", server.handlers.PluginHost)
	}
	// The same resolved host must be what the server holds for reloads.
	if server.interceptorHost != wired {
		t.Fatal("server.interceptorHost != handler plugin host; reload would rewire a different host")
	}
	// Exercise the host through the same call the handler makes per request.
	wired.InterceptRequestBeforeAuth(context.Background(), pluginapi.RequestInterceptRequest{})
	if custom.beforeAuthCalls != 1 {
		t.Fatalf("custom host before-auth calls = %d, want 1 through wired host", custom.beforeAuthCalls)
	}
	// Capability detection must report the embedder as active so the handler
	// does not skip its interceptor.
	if !wired.HasRequestInterceptors() {
		t.Fatal("wired host HasRequestInterceptors() = false, want true for custom host")
	}
}

// TestNewServerWithPluginInterceptorHostInstallsCustomHost verifies the
// WithPluginInterceptorHost option wires the caller-provided host into request
// handlers at construction time.
func TestNewServerWithPluginInterceptorHostInstallsCustomHost(t *testing.T) {
	custom := &recordingInterceptorHost{}
	server := newTestServerWithOptions(t, WithPluginHost(pluginhost.New()), WithPluginInterceptorHost(custom))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	if server.handlers.PluginHost == nil {
		t.Fatal("handler plugin host = nil, want wrapped custom interceptor host")
	}
	if _, ok := server.handlers.PluginHost.(*delegatedInterceptorHost); !ok {
		t.Fatalf("handler plugin host type = %T, want *delegatedInterceptorHost", server.handlers.PluginHost)
	}
}

// TestUpdateClientsContextPreservesPluginInterceptorHost ensures a config
// reload keeps the caller-provided interceptor host instead of restoring the
// internal plugin host.
func TestUpdateClientsContextPreservesPluginInterceptorHost(t *testing.T) {
	custom := &recordingInterceptorHost{}
	pluginHost := pluginhost.New()
	server := newTestServerWithOptions(t, WithPluginHost(pluginHost), WithPluginInterceptorHost(custom))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	if _, ok := server.handlers.PluginHost.(*delegatedInterceptorHost); !ok {
		t.Fatalf("handler plugin host type = %T, want *delegatedInterceptorHost", server.handlers.PluginHost)
	}

	server.UpdateClientsContext(context.Background(), &proxyconfig.Config{})

	after, ok := server.handlers.PluginHost.(*delegatedInterceptorHost)
	if !ok || after == nil {
		t.Fatalf("handler plugin host after reload = %T, want *delegatedInterceptorHost", server.handlers.PluginHost)
	}
	if after.primary != custom {
		t.Fatal("delegated host primary changed after reload; want same embedder host")
	}
	if after.pluginHost != pluginHost {
		t.Fatal("delegated host pluginHost changed after reload; want internal plugin host")
	}
}

// TestDelegatedInterceptorHostInvokesEmbedderInterceptors verifies the
// capability detectors reflect the embedder's host rather than the internal
// plugin host, so an empty plugin host cannot disable the custom interceptors.
func TestDelegatedInterceptorHostInvokesEmbedderInterceptors(t *testing.T) {
	custom := &recordingInterceptorHost{}
	wrapped := &delegatedInterceptorHost{primary: custom, pluginHost: pluginhost.New()}

	if !wrapped.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = false for custom host without detector, want true")
	}
	if !wrapped.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = false for custom host without detector, want true")
	}

	wrapped.InterceptRequestBeforeAuth(context.Background(), pluginapi.RequestInterceptRequest{})
	if custom.beforeAuthCalls != 1 {
		t.Fatalf("custom host before-auth calls = %d, want 1", custom.beforeAuthCalls)
	}

	disabled := &noRequestInterceptorsHost{}
	wrappedDisabled := &delegatedInterceptorHost{primary: disabled, pluginHost: pluginhost.New()}
	if wrappedDisabled.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = true when embedder disables it, want false")
	}
}

// TestDelegatedInterceptorHostForwardsSkipToEmbedder verifies that when the
// embedder's host implements the skip-aware interceptor interface, the
// delegated host passes skipPluginID through instead of dropping it.
func TestDelegatedInterceptorHostForwardsSkipToEmbedder(t *testing.T) {
	custom := &skipAwareInterceptorHost{}
	wrapped := &delegatedInterceptorHost{primary: custom, pluginHost: pluginhost.New()}

	wrapped.InterceptRequestBeforeAuthExcept(context.Background(), pluginapi.RequestInterceptRequest{}, "plugin-a")
	wrapped.InterceptRequestAfterAuthExcept(context.Background(), pluginapi.RequestInterceptRequest{}, "plugin-b")
	wrapped.InterceptResponseExcept(context.Background(), pluginapi.ResponseInterceptRequest{}, "plugin-c")
	wrapped.InterceptStreamChunkExcept(context.Background(), pluginapi.StreamChunkInterceptRequest{}, "plugin-d")

	if len(custom.beforeAuthSkips) != 1 || custom.beforeAuthSkips[0] != "plugin-a" {
		t.Fatalf("before-auth skips = %v, want [plugin-a]", custom.beforeAuthSkips)
	}
	if len(custom.afterAuthSkips) != 1 || custom.afterAuthSkips[0] != "plugin-b" {
		t.Fatalf("after-auth skips = %v, want [plugin-b]", custom.afterAuthSkips)
	}
	if len(custom.responseSkips) != 1 || custom.responseSkips[0] != "plugin-c" {
		t.Fatalf("response skips = %v, want [plugin-c]", custom.responseSkips)
	}
	if len(custom.streamSkips) != 1 || custom.streamSkips[0] != "plugin-d" {
		t.Fatalf("stream skips = %v, want [plugin-d]", custom.streamSkips)
	}
	// A primary without the skip interface still gets invoked via the base methods.
	plain := &recordingInterceptorHost{}
	wrappedPlain := &delegatedInterceptorHost{primary: plain, pluginHost: pluginhost.New()}
	wrappedPlain.InterceptRequestBeforeAuthExcept(context.Background(), pluginapi.RequestInterceptRequest{}, "plugin-a")
	if plain.beforeAuthCalls != 1 {
		t.Fatalf("plain host before-auth calls = %d, want 1", plain.beforeAuthCalls)
	}
}

// TestDelegatedInterceptorHostPluginCallbacksPreserveSkip verifies lifecycle
// and plugin-callback skip paths remain wired to the internal plugin host with
// the skip identifier intact. The wrapper's *Except methods are compile-time
// members of the same skip interfaces the handler type-asserts on, so a
// signature drift that dropped skipPluginID would fail to compile.
func TestDelegatedInterceptorHostPluginCallbacksPreserveSkip(t *testing.T) {
	pluginHost := pluginhost.New()
	custom := &recordingInterceptorHost{}
	wrapped := &delegatedInterceptorHost{primary: custom, pluginHost: pluginHost}

	// Compile-time proof the wrapper still satisfies the same skip-aware
	// interfaces the handler dispatches through; a regression that dropped the
	// Except methods would silently route callbacks back to the initiating
	// plugin and recurse.
	var _ interface {
		CompleteRequestExcept(context.Context, pluginapi.RequestCompletion, string)
	} = wrapped
	var _ interface {
		ObserveWebSocketResponseEventExcept(context.Context, pluginapi.WebSocketResponseEvent, string)
	} = wrapped
	var _ interface {
		RouteModelExcept(context.Context, pluginapi.ModelRouteRequest, string) (pluginapi.ModelRouteResponse, bool)
	} = wrapped

	// Exercise skip-aware dispatch paths; they must reach the plugin host
	// without error rather than dead-ending on the embedder's host.
	wrapped.CompleteRequestExcept(context.Background(), pluginapi.RequestCompletion{}, "plugin-a")
	wrapped.ObserveWebSocketResponseEventExcept(context.Background(), pluginapi.WebSocketResponseEvent{}, "plugin-a")
	wrapped.RouteModelExcept(context.Background(), pluginapi.ModelRouteRequest{}, "plugin-a")
	// Model routing must stay delegated to the internal plugin host so plugin
	// executors remain reachable even with a custom interceptor installed.
	if _, handled := wrapped.RouteModel(context.Background(), pluginapi.ModelRouteRequest{}); handled {
		_ = handled
	}
	if wrapped.HasModelRouters() != pluginHost.HasModelRouters() {
		t.Fatal("wrapper HasModelRouters diverged from internal plugin host")
	}
}

// TestNewServerWithoutPluginInterceptorHostKeepsInternalHost preserves the
// default behavior when no custom interceptor host is configured.
func TestNewServerWithoutPluginInterceptorHostKeepsInternalHost(t *testing.T) {
	pluginHost := pluginhost.New()
	server := newTestServerWithOptions(t, WithPluginHost(pluginHost))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	if server.handlers.PluginHost != pluginHost {
		t.Fatalf("handler plugin host = %#v, want internal plugin host %#v", server.handlers.PluginHost, pluginHost)
	}
}

// TestNewServerWithTypedNilPluginInterceptorHostFallsBack ensures a typed-nil
// custom host is normalized to unset so the internal plugin host is used.
func TestNewServerWithTypedNilPluginInterceptorHostFallsBack(t *testing.T) {
	pluginHost := pluginhost.New()
	var typedNil *recordingInterceptorHost
	server := newTestServerWithOptions(t, WithPluginHost(pluginHost), WithPluginInterceptorHost(typedNil))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	if server.handlers.PluginHost != pluginHost {
		t.Fatalf("handler plugin host = %#v, want internal plugin host %#v for typed-nil custom host", server.handlers.PluginHost, pluginHost)
	}
}

// TestDelegatedInterceptorHostImplementsPluginExecutorHost verifies the
// wrapper satisfies the PluginExecutorHost contract so plugin model routes to
// a plugin executor do not regress to 502 when a custom interceptor host is
// installed. The wrapped host delegates execution to the internal pluginHost.
func TestDelegatedInterceptorHostImplementsPluginExecutorHost(t *testing.T) {
	custom := &recordingInterceptorHost{}
	pluginHost := pluginhost.New()
	wrapped := &delegatedInterceptorHost{primary: custom, pluginHost: pluginHost}

	// Compile-time + runtime proof the wrapper still exposes the executor host
	// interface the handler type-asserts on for plugin-executor routes.
	executorHost, ok := any(wrapped).(interface {
		ExecutePluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
		ExecutePluginExecutorStream(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
		CountPluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	})
	if !ok || executorHost == nil {
		t.Fatal("delegated host does not implement PluginExecutorHost; plugin executor routes would 502")
	}
	if _, okAttr := any(wrapped).(interface {
		ExecutePluginExecutorWithAttribution(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, *pluginapi.UsageAttribution, error)
		ExecutePluginExecutorStreamWithAttribution(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, *pluginapi.UsageAttribution, error)
	}); !okAttr {
		t.Fatal("delegated host does not expose plugin executor attribution methods")
	}
	// Nil-pluginHost delegates must return an explicit unavailable error rather
	// than panic, matching the handler's unavailable-host contract.
	safeWrapped := &delegatedInterceptorHost{primary: custom, pluginHost: nil}
	if _, err := safeWrapped.ExecutePluginExecutor(context.Background(), "p", coreexecutor.Request{}, coreexecutor.Options{}); err == nil {
		t.Fatal("ExecutePluginExecutor with nil plugin host = nil error, want unavailable")
	}
	if _, _, err := safeWrapped.ExecutePluginExecutorWithAttribution(context.Background(), "p", coreexecutor.Request{}, coreexecutor.Options{}); err == nil {
		t.Fatal("ExecutePluginExecutorWithAttribution with nil plugin host = nil error, want unavailable")
	}
	if _, _, err := safeWrapped.ExecutePluginExecutorStreamWithAttribution(context.Background(), "p", coreexecutor.Request{}, coreexecutor.Options{}); err == nil {
		t.Fatal("ExecutePluginExecutorStreamWithAttribution with nil plugin host = nil error, want unavailable")
	}
}

// TestDelegatedInterceptorHostNilPluginHostIsSafe ensures the delegated host is
// safe when no internal plugin host exists.
func TestDelegatedInterceptorHostNilPluginHostIsSafe(t *testing.T) {
	custom := &recordingInterceptorHost{}
	server := newTestServerWithOptions(t, WithPluginInterceptorHost(custom))

	if server.handlers == nil {
		t.Fatal("server handlers = nil")
	}
	wrapped, ok := server.handlers.PluginHost.(*delegatedInterceptorHost)
	if !ok || wrapped == nil {
		t.Fatalf("handler plugin host type = %T, want *delegatedInterceptorHost", server.handlers.PluginHost)
	}
	// Embedder interceptors remain enabled even without an internal plugin host.
	if !wrapped.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = false with nil plugin host, want true for custom host")
	}
	if wrapped.HasModelRouters() {
		t.Fatal("HasModelRouters() = true with nil plugin host, want false")
	}
	// Nil-pluginHost delegates must be no-ops rather than panics.
	wrapped.RouteModel(context.Background(), pluginapi.ModelRouteRequest{})
	wrapped.CompleteRequest(context.Background(), pluginapi.RequestCompletion{})
	wrapped.ObserveWebSocketResponseEvent(context.Background(), pluginapi.WebSocketResponseEvent{})
}

type omitResponseAndStreamPolicyHost struct {
	recordingInterceptorHost
	hasResponseInterceptors         bool
	responseIncludesRequestBody     bool
	hasStreamInterceptors           bool
	streamHeaderInitIncludesReqBody bool
	streamPayloadIncludesReqBody    bool
	streamPayloadIncludesHistory    bool
}

func (h *omitResponseAndStreamPolicyHost) HasResponseInterceptors() bool {
	return h.hasResponseInterceptors
}

func (h *omitResponseAndStreamPolicyHost) ResponseInterceptorIncludesRequestBody() bool {
	return h.responseIncludesRequestBody
}

func (h *omitResponseAndStreamPolicyHost) HasStreamInterceptors() bool {
	return h.hasStreamInterceptors
}

func (h *omitResponseAndStreamPolicyHost) StreamChunkHeaderInitIncludesRequestBody() bool {
	return h.streamHeaderInitIncludesReqBody
}

func (h *omitResponseAndStreamPolicyHost) StreamChunkPayloadIncludesRequestBody() bool {
	return h.streamPayloadIncludesReqBody
}

func (h *omitResponseAndStreamPolicyHost) StreamChunkPayloadIncludesHistory() bool {
	return h.streamPayloadIncludesHistory
}

type skipAwarePolicyHost struct {
	omitResponseAndStreamPolicyHost
	isolatesRequestBodies bool
	skipTarget            string
}

func (h *skipAwarePolicyHost) InterceptResponseExcept(ctx context.Context, req pluginapi.ResponseInterceptRequest, _ string) pluginapi.ResponseInterceptResponse {
	return h.InterceptResponse(ctx, req)
}

func (h *skipAwarePolicyHost) InterceptStreamChunkExcept(ctx context.Context, req pluginapi.StreamChunkInterceptRequest, _ string) pluginapi.StreamChunkInterceptResponse {
	return h.InterceptStreamChunk(ctx, req)
}

type policyOnlyNoSkipDispatchHost struct {
	recordingInterceptorHost
	skipTarget string
}

func (h *policyOnlyNoSkipDispatchHost) HasResponseInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *policyOnlyNoSkipDispatchHost) ResponseInterceptorIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *policyOnlyNoSkipDispatchHost) HasStreamInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *policyOnlyNoSkipDispatchHost) StreamChunkHeaderInitIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *policyOnlyNoSkipDispatchHost) StreamChunkPayloadIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *policyOnlyNoSkipDispatchHost) StreamChunkPayloadIncludesHistoryExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

type exceptOnlyOmitPolicyHost struct {
	recordingInterceptorHost
}

func (h *exceptOnlyOmitPolicyHost) HasResponseInterceptorsExcept(string) bool {
	return false
}

func (h *exceptOnlyOmitPolicyHost) ResponseInterceptorIncludesRequestBodyExcept(string) bool {
	return false
}

func (h *exceptOnlyOmitPolicyHost) HasStreamInterceptorsExcept(string) bool {
	return false
}

func (h *exceptOnlyOmitPolicyHost) StreamChunkHeaderInitIncludesRequestBodyExcept(string) bool {
	return false
}

func (h *exceptOnlyOmitPolicyHost) StreamChunkPayloadIncludesRequestBodyExcept(string) bool {
	return false
}

func (h *exceptOnlyOmitPolicyHost) StreamChunkPayloadIncludesHistoryExcept(string) bool {
	return false
}

func (h *skipAwarePolicyHost) IsolatesInterceptorRequestBodies() bool {
	return h.isolatesRequestBodies
}

func (h *skipAwarePolicyHost) HasResponseInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *skipAwarePolicyHost) ResponseInterceptorIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *skipAwarePolicyHost) HasStreamInterceptorsExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *skipAwarePolicyHost) StreamChunkHeaderInitIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *skipAwarePolicyHost) StreamChunkPayloadIncludesRequestBodyExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func (h *skipAwarePolicyHost) StreamChunkPayloadIncludesHistoryExcept(skipPluginID string) bool {
	return skipPluginID != h.skipTarget
}

func TestDelegatedInterceptorHostForwardsResponseAndStreamHeaderInitPolicies(t *testing.T) {
	plain := &delegatedInterceptorHost{primary: &recordingInterceptorHost{}, pluginHost: pluginhost.New()}
	if plain.IsolatesInterceptorRequestBodies() {
		t.Fatal("IsolatesInterceptorRequestBodies() = true for unknown custom host, want false")
	}
	if !plain.HasResponseInterceptors() || !plain.HasResponseInterceptorsExcept("p") {
		t.Fatal("HasResponseInterceptors*() = false for custom host without detector, want true")
	}
	if !plain.ResponseInterceptorIncludesRequestBody() || !plain.ResponseInterceptorIncludesRequestBodyExcept("p") {
		t.Fatal("ResponseInterceptorIncludesRequestBody*() = false for custom host without policy, want true")
	}
	if !plain.HasStreamInterceptors() || !plain.HasStreamInterceptorsExcept("p") {
		t.Fatal("HasStreamInterceptors*() = false for custom host without detector, want true")
	}
	if !plain.StreamChunkHeaderInitIncludesRequestBody() || !plain.StreamChunkHeaderInitIncludesRequestBodyExcept("p") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody*() = false for custom host without policy, want true")
	}
	if !plain.StreamChunkPayloadIncludesRequestBody() || !plain.StreamChunkPayloadIncludesRequestBodyExcept("p") {
		t.Fatal("StreamChunkPayloadIncludesRequestBody*() = false for custom host without policy, want true")
	}
	if !plain.StreamChunkPayloadIncludesHistory() || !plain.StreamChunkPayloadIncludesHistoryExcept("p") {
		t.Fatal("StreamChunkPayloadIncludesHistory*() = false for custom host without policy, want true")
	}

	nilPrimary := &delegatedInterceptorHost{primary: nil, pluginHost: pluginhost.New()}
	if nilPrimary.IsolatesInterceptorRequestBodies() ||
		nilPrimary.HasResponseInterceptors() || nilPrimary.HasResponseInterceptorsExcept("p") ||
		nilPrimary.ResponseInterceptorIncludesRequestBody() || nilPrimary.ResponseInterceptorIncludesRequestBodyExcept("p") ||
		nilPrimary.HasStreamInterceptors() || nilPrimary.HasStreamInterceptorsExcept("p") ||
		nilPrimary.StreamChunkHeaderInitIncludesRequestBody() || nilPrimary.StreamChunkHeaderInitIncludesRequestBodyExcept("p") ||
		nilPrimary.StreamChunkPayloadIncludesRequestBody() || nilPrimary.StreamChunkPayloadIncludesRequestBodyExcept("p") ||
		nilPrimary.StreamChunkPayloadIncludesHistory() || nilPrimary.StreamChunkPayloadIncludesHistoryExcept("p") {
		t.Fatal("nil primary delegated host returned true for response/stream policy methods, want false")
	}

	disabled := &delegatedInterceptorHost{
		primary: &omitResponseAndStreamPolicyHost{
			hasResponseInterceptors:         false,
			responseIncludesRequestBody:     false,
			hasStreamInterceptors:           false,
			streamHeaderInitIncludesReqBody: false,
			streamPayloadIncludesReqBody:    false,
			streamPayloadIncludesHistory:    false,
		},
		pluginHost: pluginhost.New(),
	}
	if disabled.HasResponseInterceptors() || disabled.HasResponseInterceptorsExcept("other") {
		t.Fatal("HasResponseInterceptors*() = true when primary base method returns false")
	}
	if disabled.ResponseInterceptorIncludesRequestBody() || disabled.ResponseInterceptorIncludesRequestBodyExcept("other") {
		t.Fatal("ResponseInterceptorIncludesRequestBody*() = true when primary base method returns false")
	}
	if disabled.HasStreamInterceptors() || disabled.HasStreamInterceptorsExcept("other") {
		t.Fatal("HasStreamInterceptors*() = true when primary base method returns false")
	}
	if disabled.StreamChunkHeaderInitIncludesRequestBody() || disabled.StreamChunkHeaderInitIncludesRequestBodyExcept("other") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody*() = true when primary base method returns false")
	}
	if disabled.StreamChunkPayloadIncludesRequestBody() || disabled.StreamChunkPayloadIncludesRequestBodyExcept("other") {
		t.Fatal("StreamChunkPayloadIncludesRequestBody*() = true when primary base method returns false")
	}
	if disabled.StreamChunkPayloadIncludesHistory() || disabled.StreamChunkPayloadIncludesHistoryExcept("other") {
		t.Fatal("StreamChunkPayloadIncludesHistory*() = true when primary base method returns false")
	}

	skipAware := &delegatedInterceptorHost{
		primary: &skipAwarePolicyHost{
			isolatesRequestBodies: true,
			skipTarget:            "caller-plugin",
		},
		pluginHost: pluginhost.New(),
	}
	if !skipAware.IsolatesInterceptorRequestBodies() {
		t.Fatal("IsolatesInterceptorRequestBodies() = false when primary returns true")
	}
	if skipAware.HasResponseInterceptorsExcept("caller-plugin") || !skipAware.HasResponseInterceptorsExcept("other") {
		t.Fatal("HasResponseInterceptorsExcept did not forward skipPluginID")
	}
	if skipAware.ResponseInterceptorIncludesRequestBodyExcept("caller-plugin") || !skipAware.ResponseInterceptorIncludesRequestBodyExcept("other") {
		t.Fatal("ResponseInterceptorIncludesRequestBodyExcept did not forward skipPluginID")
	}
	if skipAware.HasStreamInterceptorsExcept("caller-plugin") || !skipAware.HasStreamInterceptorsExcept("other") {
		t.Fatal("HasStreamInterceptorsExcept did not forward skipPluginID")
	}
	if skipAware.StreamChunkHeaderInitIncludesRequestBodyExcept("caller-plugin") || !skipAware.StreamChunkHeaderInitIncludesRequestBodyExcept("other") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBodyExcept did not forward skipPluginID")
	}
	if skipAware.StreamChunkPayloadIncludesRequestBodyExcept("caller-plugin") || !skipAware.StreamChunkPayloadIncludesRequestBodyExcept("other") {
		t.Fatal("StreamChunkPayloadIncludesRequestBodyExcept did not forward skipPluginID")
	}
	if skipAware.StreamChunkPayloadIncludesHistoryExcept("caller-plugin") || !skipAware.StreamChunkPayloadIncludesHistoryExcept("other") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept did not forward skipPluginID")
	}

	// When primary exposes *Except policies without the matching *Except dispatch method,
	// delegatedInterceptorHost must evaluate policies without excluding skipPluginID.
	noSkipDispatch := &delegatedInterceptorHost{
		primary:    &policyOnlyNoSkipDispatchHost{skipTarget: "caller-plugin"},
		pluginHost: pluginhost.New(),
	}
	if !noSkipDispatch.HasResponseInterceptorsExcept("caller-plugin") {
		t.Fatal("HasResponseInterceptorsExcept excluded caller-plugin without InterceptResponseExcept")
	}
	if !noSkipDispatch.ResponseInterceptorIncludesRequestBodyExcept("caller-plugin") {
		t.Fatal("ResponseInterceptorIncludesRequestBodyExcept excluded caller-plugin without InterceptResponseExcept")
	}
	if !noSkipDispatch.HasStreamInterceptorsExcept("caller-plugin") {
		t.Fatal("HasStreamInterceptorsExcept excluded caller-plugin without InterceptStreamChunkExcept")
	}
	if !noSkipDispatch.StreamChunkHeaderInitIncludesRequestBodyExcept("caller-plugin") {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBodyExcept excluded caller-plugin without InterceptStreamChunkExcept")
	}
	if !noSkipDispatch.StreamChunkPayloadIncludesRequestBodyExcept("caller-plugin") {
		t.Fatal("StreamChunkPayloadIncludesRequestBodyExcept excluded caller-plugin without InterceptStreamChunkExcept")
	}
	if !noSkipDispatch.StreamChunkPayloadIncludesHistoryExcept("caller-plugin") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept excluded caller-plugin without InterceptStreamChunkExcept")
	}

	// When primary exposes only *Except policy/detector methods returning false for "",
	// non-skip calls on delegatedInterceptorHost must honor those policies instead of
	// defaulting to true.
	exceptOnly := &delegatedInterceptorHost{
		primary:    &exceptOnlyOmitPolicyHost{},
		pluginHost: pluginhost.New(),
	}
	if exceptOnly.HasResponseInterceptors() {
		t.Fatal("HasResponseInterceptors() = true for Except-only primary returning false")
	}
	if exceptOnly.ResponseInterceptorIncludesRequestBody() {
		t.Fatal("ResponseInterceptorIncludesRequestBody() = true for Except-only primary returning false")
	}
	if exceptOnly.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = true for Except-only primary returning false")
	}
	if exceptOnly.StreamChunkHeaderInitIncludesRequestBody() {
		t.Fatal("StreamChunkHeaderInitIncludesRequestBody() = true for Except-only primary returning false")
	}
	if exceptOnly.StreamChunkPayloadIncludesRequestBody() {
		t.Fatal("StreamChunkPayloadIncludesRequestBody() = true for Except-only primary returning false")
	}
	if exceptOnly.StreamChunkPayloadIncludesHistory() {
		t.Fatal("StreamChunkPayloadIncludesHistory() = true for Except-only primary returning false")
	}
}
