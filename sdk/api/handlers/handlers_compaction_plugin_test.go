package handlers

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type compactionTestInterceptorHost struct {
	handlerModelRouterTestHost
	hasCompaction bool
	compactFn     func(context.Context, pluginapi.CompactionRequest, string) (pluginapi.CompactionResponse, bool)
	sealFn        func(context.Context, pluginapi.CompactionSealRequest, string) (pluginapi.CompactionSealResponse, bool)
	expandFn      func(context.Context, pluginapi.CompactionExpandRequest, string) (pluginapi.CompactionExpandResponse, bool)
	lastSkipID    string
}

func (h *compactionTestInterceptorHost) HasCompactionProviders() bool {
	return h != nil && h.hasCompaction
}

func (h *compactionTestInterceptorHost) HasCompactionProvidersExcept(skipPluginID string) bool {
	return h != nil && h.hasCompaction && skipPluginID != "only-compaction-plugin"
}

func (h *compactionTestInterceptorHost) Compact(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, bool) {
	return h.CompactExcept(ctx, req, "")
}

func (h *compactionTestInterceptorHost) CompactExcept(ctx context.Context, req pluginapi.CompactionRequest, skipPluginID string) (pluginapi.CompactionResponse, bool) {
	h.lastSkipID = skipPluginID
	if h != nil && h.compactFn != nil {
		return h.compactFn(ctx, req, skipPluginID)
	}
	return pluginapi.CompactionResponse{}, false
}

func (h *compactionTestInterceptorHost) SealCompaction(ctx context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, bool) {
	return h.SealCompactionExcept(ctx, req, "")
}

func (h *compactionTestInterceptorHost) SealCompactionExcept(ctx context.Context, req pluginapi.CompactionSealRequest, skipPluginID string) (pluginapi.CompactionSealResponse, bool) {
	if h != nil && h.sealFn != nil {
		return h.sealFn(ctx, req, skipPluginID)
	}
	return pluginapi.CompactionSealResponse{}, false
}

func (h *compactionTestInterceptorHost) ExpandCompaction(ctx context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, bool) {
	return h.ExpandCompactionExcept(ctx, req, "")
}

func (h *compactionTestInterceptorHost) ExpandCompactionExcept(ctx context.Context, req pluginapi.CompactionExpandRequest, skipPluginID string) (pluginapi.CompactionExpandResponse, bool) {
	if h != nil && h.expandFn != nil {
		return h.expandFn(ctx, req, skipPluginID)
	}
	return pluginapi.CompactionExpandResponse{}, false
}

type compactionCaptureExecutor struct {
	provider         string
	lastOpts         coreexecutor.Options
	lastStreamOpts   coreexecutor.Options
	compactDecision  coreexecutor.CompactionHookResponse
	executeCallCount int
}

func (e *compactionCaptureExecutor) Identifier() string { return e.provider }

func (e *compactionCaptureExecutor) Execute(ctx context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.executeCallCount++
	e.lastOpts = opts
	if opts.CompactionHooks != nil && opts.CompactionHooks.Compact != nil && opts.Alt == "responses/compact" {
		e.compactDecision = opts.CompactionHooks.Compact(ctx, coreexecutor.CompactionHookRequest{
			Provider:       e.provider,
			Model:          req.Model,
			BaseModel:      req.Model,
			RequestedModel: req.Model,
			SourceFormat:   opts.SourceFormat.String(),
			Alt:            opts.Alt,
			Body:           req.Payload,
		})
	}
	return coreexecutor.Response{Payload: []byte(`{"object":"response.compaction","output":[]}`)}, nil
}

func (e *compactionCaptureExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.lastStreamOpts = opts
	ch := make(chan coreexecutor.StreamChunk, 1)
	ch <- coreexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
	close(ch)
	return &coreexecutor.StreamResult{Chunks: ch}, nil
}

func (e *compactionCaptureExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *compactionCaptureExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"total_tokens":1}`)}, nil
}

func (e *compactionCaptureExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestModelRouterReceivesAltAndCompactionHooksTrackScopedNestedExecution(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	execStub := &compactionCaptureExecutor{provider: "claude"}
	manager.RegisterExecutor(execStub)
	auth := &coreauth.Auth{
		ID:       "compaction-hooks-claude-auth-1",
		Provider: "claude",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": "compaction@example.com"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "claude-sonnet-5"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	host := &compactionTestInterceptorHost{
		handlerModelRouterTestHost: handlerModelRouterTestHost{hasRouters: true},
		hasCompaction:              true,
	}
	host.route = func(_ context.Context, req pluginapi.ModelRouteRequest, _ string) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetProvider,
			Target:     "claude",
		}, true
	}
	handler.SetModelRouterHost(host)
	handler.SetPluginHost(host)

	// Case 1: Compact does NOT call nested ExecuteModel -> NestedExecution must be false,
	// even if an outer nestedExecutionTracker already exists on ctx!
	outerCtx, outerTracker := withNestedExecutionTracker(context.Background())
	outerTracker.mark()

	host.compactFn = func(_ context.Context, req pluginapi.CompactionRequest, _ string) (pluginapi.CompactionResponse, bool) {
		return pluginapi.CompactionResponse{
			Handled: true,
			Summary: "direct summary",
			Usage:   &pluginapi.CompactionUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		}, true
	}

	_, _, errMsg := handler.ExecuteWithAuthManager(outerCtx, "openai-response", "claude-sonnet-5", []byte(`{"model":"claude-sonnet-5","input":"hi"}`), "responses/compact")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() err = %+v", errMsg)
	}
	if host.lastReq == nil || host.lastReq.Alt != "responses/compact" {
		t.Fatalf("ModelRouteRequest.Alt = %#v, want responses/compact", host.lastReq)
	}
	if execStub.lastOpts.CompactionHooks == nil {
		t.Fatal("opts.CompactionHooks = nil, want non-nil")
	}
	if !execStub.compactDecision.Handled || execStub.compactDecision.NestedExecution {
		t.Fatalf("compactDecision = %+v, want Handled=true and NestedExecution=false", execStub.compactDecision)
	}

	// Case 2: Compact triggers nested ExecuteModel -> scoped NestedExecution must be true,
	// and SkipInterceptorPluginID must prevent re-entering the same plugin.
	host.compactFn = func(callCtx context.Context, req pluginapi.CompactionRequest, _ string) (pluginapi.CompactionResponse, bool) {
		_, nestedErr := handler.ExecuteModel(callCtx, ModelExecutionRequest{
			EntryProtocol:           "openai-response",
			Model:                   "claude-sonnet-5",
			Body:                    []byte(`{"model":"claude-sonnet-5","input":"summarize"}`),
			SkipInterceptorPluginID: "only-compaction-plugin",
		})
		if nestedErr != nil {
			t.Errorf("nested ExecuteModel() err = %+v", nestedErr)
		}
		return pluginapi.CompactionResponse{
			Handled: true,
			Summary: "nested summary",
			Usage:   &pluginapi.CompactionUsage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
		}, true
	}

	_, _, errMsg2 := handler.ExecuteWithAuthManager(context.Background(), "openai-response", "claude-sonnet-5", []byte(`{"model":"claude-sonnet-5","input":"hi"}`), "responses/compact")
	if errMsg2 != nil {
		t.Fatalf("ExecuteWithAuthManager(nested) err = %+v", errMsg2)
	}
	if !execStub.compactDecision.Handled || !execStub.compactDecision.NestedExecution {
		t.Fatalf("compactDecision(nested) = %+v, want Handled=true and NestedExecution=true", execStub.compactDecision)
	}
	// The inner nested ExecuteModel skipped "only-compaction-plugin" so opts.CompactionHooks was nil there.
	if execStub.lastOpts.CompactionHooks != nil {
		t.Fatal("nested ExecuteModel unexpectedly attached CompactionHooks when only compaction plugin was skipped")
	}

	// Case 3: Streaming path attaches CompactionHooks and cloneExecutionPoolOptions clears it.
	streamCh, _, errCh := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "claude-sonnet-5", []byte(`{"model":"claude-sonnet-5","stream":true,"input":"hi"}`), "")
	for range streamCh {
	}
	for range errCh {
	}
	if execStub.lastStreamOpts.CompactionHooks == nil {
		t.Fatal("stream opts.CompactionHooks = nil, want non-nil")
	}
	cloned := cloneExecutionPoolOptions(execStub.lastStreamOpts)
	if cloned.CompactionHooks != nil {
		t.Fatal("cloneExecutionPoolOptions did not clear CompactionHooks")
	}
}

type sessionLockingCompactionExecutor struct {
	provider     string
	mu           sync.Mutex
	sessionLocks map[string]*sync.Mutex
	innerExecCnt int
	innerSessID  string
	innerDownWS  bool
	innerAPIKey  string
}

func (e *sessionLockingCompactionExecutor) Identifier() string { return e.provider }

func (e *sessionLockingCompactionExecutor) lockForSession(sessionID string) *sync.Mutex {
	if sessionID == "" {
		return &sync.Mutex{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessionLocks == nil {
		e.sessionLocks = make(map[string]*sync.Mutex)
	}
	lock, ok := e.sessionLocks[sessionID]
	if !ok {
		lock = &sync.Mutex{}
		e.sessionLocks[sessionID] = lock
	}
	return lock
}

func (e *sessionLockingCompactionExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	sessionID, _ := opts.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string)
	lock := e.lockForSession(sessionID)
	lock.Lock()
	defer lock.Unlock()
	e.mu.Lock()
	e.innerExecCnt++
	e.innerSessID = sessionID
	e.innerDownWS = coreexecutor.DownstreamWebsocket(ctx)
	if v, ok := ctx.Value("apiKey").(string); ok {
		e.innerAPIKey = v
	}
	e.mu.Unlock()
	return coreexecutor.Response{Payload: []byte(`{"id":"resp_inner","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"inner-ok"}]}]}`)}, nil
}

func (e *sessionLockingCompactionExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	sessionID, _ := opts.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string)
	lock := e.lockForSession(sessionID)
	lock.Lock()
	defer lock.Unlock()
	coreexecutor.MarkLocalWebsocketTurn(ctx)
	if opts.CompactionHooks != nil && opts.CompactionHooks.Compact != nil {
		decision := opts.CompactionHooks.Compact(ctx, coreexecutor.CompactionHookRequest{
			Provider:       e.provider,
			Model:          req.Model,
			BaseModel:      req.Model,
			RequestedModel: req.Model,
			SourceFormat:   opts.SourceFormat.String(),
			Alt:            opts.Alt,
			Body:           req.Payload,
		})
		if !decision.Handled || decision.Summary != "inner-ok" {
			return nil, context.DeadlineExceeded
		}
	}
	ch := make(chan coreexecutor.StreamChunk, 1)
	ch <- coreexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
	close(ch)
	return &coreexecutor.StreamResult{Chunks: ch}, nil
}

func (e *sessionLockingCompactionExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *sessionLockingCompactionExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"total_tokens":1}`)}, nil
}

func (e *sessionLockingCompactionExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestCompactionHooks_DetachesOuterWebsocketAndExecutionSessionToPreventDeadlock(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	execStub := &sessionLockingCompactionExecutor{provider: "codex"}
	manager.RegisterExecutor(execStub)
	auth := &coreauth.Auth{
		ID:       "compaction-ws-lock-codex-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gpt-6-astra-lock-test"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	var compactCtxHasCancel, sealCtxDetached, expandCtxDetached bool
	host := &compactionTestInterceptorHost{
		hasCompaction: true,
		compactFn: func(callCtx context.Context, req pluginapi.CompactionRequest, _ string) (pluginapi.CompactionResponse, bool) {
			_, compactCtxHasCancel = callCtx.Deadline()
			if executionSessionIDFromContext(callCtx) != "" {
				t.Errorf("Compact callCtx retained outer executionSessionID: %q", executionSessionIDFromContext(callCtx))
			}
			if coreexecutor.DownstreamWebsocket(callCtx) {
				t.Error("Compact callCtx retained outer DownstreamWebsocket flag")
			}
			if pinnedAuthIDFromContext(callCtx) != "" {
				t.Errorf("Compact callCtx retained outer pinnedAuthID: %q", pinnedAuthIDFromContext(callCtx))
			}
			if selectedAuthIDCallbackFromContext(callCtx) != nil {
				t.Error("Compact callCtx retained outer selectedAuthIDCallback")
			}
			if cb, _ := callCtx.Value(executionPoolTargetCallbackContextKey{}).(func(ExecutionPoolTarget)); cb != nil {
				t.Error("Compact callCtx retained outer executionPoolTargetCallback")
			}
			if finalizedResponseFormatCallbackFromContext(callCtx) != nil {
				t.Error("Compact callCtx retained outer finalizedResponseFormatCallback")
			}
			_, nestedErr := handler.ExecuteModel(callCtx, ModelExecutionRequest{
				EntryProtocol:           "openai-response",
				Model:                   req.Model,
				Body:                    []byte(`{"model":"gpt-6-astra-lock-test","input":"summarize"}`),
				SkipInterceptorPluginID: "only-compaction-plugin",
			})
			if nestedErr != nil {
				t.Errorf("nested ExecuteModel() error = %+v", nestedErr)
				return pluginapi.CompactionResponse{}, false
			}
			return pluginapi.CompactionResponse{Handled: true, Summary: "inner-ok"}, true
		},
		sealFn: func(callCtx context.Context, _ pluginapi.CompactionSealRequest, _ string) (pluginapi.CompactionSealResponse, bool) {
			sealCtxDetached = executionSessionIDFromContext(callCtx) == "" &&
				!coreexecutor.DownstreamWebsocket(callCtx) &&
				selectedAuthIDCallbackFromContext(callCtx) == nil &&
				pinnedAuthIDFromContext(callCtx) == ""
			return pluginapi.CompactionSealResponse{Handled: true, EncryptedContent: "sealed"}, true
		},
		expandFn: func(callCtx context.Context, _ pluginapi.CompactionExpandRequest, _ string) (pluginapi.CompactionExpandResponse, bool) {
			expandCtxDetached = executionSessionIDFromContext(callCtx) == "" &&
				!coreexecutor.DownstreamWebsocket(callCtx) &&
				selectedAuthIDCallbackFromContext(callCtx) == nil &&
				pinnedAuthIDFromContext(callCtx) == ""
			return pluginapi.CompactionExpandResponse{Handled: true, Summary: "expanded"}, true
		},
	}
	handler.SetPluginHost(host)

	baseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx := WithExecutionSessionID(coreexecutor.WithDownstreamWebsocket(baseCtx), "ws-sess-f1")
	ctx = coreexecutor.WithLocalWebsocketTurnTracker(ctx)
	var outerSelectedAuthCalls, outerPoolTargetCalls, outerFormatCalls int
	ctx = WithSelectedAuthIDCallback(ctx, func(_ string) {
		outerSelectedAuthCalls++
		coreexecutor.ResetLocalWebsocketTurn(ctx)
	})
	ctx = WithExecutionPoolTargetCallback(ctx, func(_ ExecutionPoolTarget) {
		outerPoolTargetCalls++
	})
	ctx = WithFinalizedResponseFormatCallback(ctx, func(_ string) {
		outerFormatCalls++
	})
	ctx = WithPinnedAuthID(ctx, auth.ID)
	ctx = context.WithValue(ctx, "apiKey", "caller-api-key")

	done := make(chan struct{})
	go func() {
		defer close(done)
		streamCh, _, errCh := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", "gpt-6-astra-lock-test", []byte(`{"model":"gpt-6-astra-lock-test","stream":true,"input":"hi"}`), "")
		if streamCh != nil {
			for range streamCh {
			}
		}
		if errCh != nil {
			for errMsg := range errCh {
				if errMsg != nil {
					t.Errorf("ExecuteStreamWithAuthManager() error = %+v", errMsg)
				}
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected when compaction plugin called nested ExecuteModel on same outer WebSocket session")
	}

	if !compactCtxHasCancel {
		t.Fatal("expected deadline/cancellation context to be preserved on compaction hook call")
	}
	if execStub.innerExecCnt != 1 {
		t.Fatalf("innerExecCnt = %d, want 1", execStub.innerExecCnt)
	}
	if execStub.innerSessID != "" || execStub.innerDownWS {
		t.Fatalf("inner execution inherited outer transport state: sessionID=%q downstreamWS=%v", execStub.innerSessID, execStub.innerDownWS)
	}
	if execStub.innerAPIKey != "caller-api-key" {
		t.Fatalf("inner execution lost caller auth context: apiKey=%q, want caller-api-key", execStub.innerAPIKey)
	}
	// Outer turn's selectedAuthCallback must only fire once (for the outer auth selection before ExecuteStream),
	// and LocalWebsocketTurnExecuted marked inside ExecuteStream must remain true after nested ExecuteModel.
	if !coreexecutor.LocalWebsocketTurnExecuted(ctx) {
		t.Fatal("nested ExecuteModel cleared outer LocalWebsocketTurnExecuted marker via leaked selectedAuthIDCallback")
	}
	if outerSelectedAuthCalls != 1 {
		t.Fatalf("outer selectedAuthIDCallback called %d times, want 1 (outer turn only)", outerSelectedAuthCalls)
	}
	if outerPoolTargetCalls > 1 || outerFormatCalls != 0 {
		t.Fatalf("outer turn callbacks leaked into nested execution: poolTarget=%d format=%d", outerPoolTargetCalls, outerFormatCalls)
	}

	// Seal and Expand hooks must also detach outer transport/session context.
	hooks := handler.compactionHooks("openai-response", "gpt-6-astra-lock-test", "")
	if hooks == nil {
		t.Fatal("compactionHooks(\"\") = nil")
	}
	if sealResp := hooks.Seal(ctx, coreexecutor.CompactionSealHookRequest{Summary: "s"}); !sealResp.Handled || !sealCtxDetached {
		t.Fatalf("Seal hook did not detach outer transport/session context: resp=%+v detached=%v", sealResp, sealCtxDetached)
	}
	if expandResp := hooks.Expand(ctx, coreexecutor.CompactionExpandHookRequest{EncryptedContent: "e"}); !expandResp.Handled || !expandCtxDetached {
		t.Fatalf("Expand hook did not detach outer transport/session context: resp=%+v detached=%v", expandResp, expandCtxDetached)
	}
}

type nonSkipCompactionOnlyHost struct {
	handlerModelRouterTestHost
	compactCalls int
}

func (h *nonSkipCompactionOnlyHost) HasCompactionProviders() bool { return true }
func (h *nonSkipCompactionOnlyHost) Compact(_ context.Context, _ pluginapi.CompactionRequest) (pluginapi.CompactionResponse, bool) {
	h.compactCalls++
	return pluginapi.CompactionResponse{Handled: true, Summary: "non-skip"}, true
}
func (h *nonSkipCompactionOnlyHost) SealCompaction(_ context.Context, _ pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, bool) {
	return pluginapi.CompactionSealResponse{}, false
}
func (h *nonSkipCompactionOnlyHost) ExpandCompaction(_ context.Context, _ pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, bool) {
	return pluginapi.CompactionExpandResponse{}, false
}

func TestCompactionHooks_SkipPluginOnCustomHostWithoutSkipSupportDisablesHooks(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	host := &nonSkipCompactionOnlyHost{}
	handler.SetPluginHost(host)

	if hooks := handler.compactionHooks("openai-response", "claude-sonnet-5", ""); hooks == nil {
		t.Fatal("compactionHooks(\"\") = nil, want non-nil when skipPluginID is empty")
	}
	if hooks := handler.compactionHooks("openai-response", "claude-sonnet-5", "calling-plugin"); hooks != nil {
		t.Fatalf("compactionHooks(\"calling-plugin\") = %#v, want nil when host lacks skip-aware compaction interface", hooks)
	}
	if host.compactCalls != 0 {
		t.Fatalf("compactCalls = %d, want 0", host.compactCalls)
	}
}

func TestPreparedCompactionReplayKeepsLifecycleAndNestedIsolation(t *testing.T) {
	const model = "gpt-6-r3-lifecycle"
	manager := coreauth.NewManager(nil, nil, nil)
	registry.GetGlobalRegistry().RegisterClient(t.Name(), "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(t.Name()) })
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	host := &compactionTestInterceptorHost{hasCompaction: true}
	handler.SetPluginHost(host)
	target, ok := handler.PrepareResponsesCompactionReplay(context.Background(), "openai-response", model, []byte(`{"input":[]}`))
	if !ok || target.Options.CompactionHooks == nil {
		t.Fatal("preflight did not prepare hooks")
	}
	metadata := make(map[string]any)
	lifecycle := handler.newRequestLifecycleTracker(target.Ctx, "openai-response", model, model, true, metadata, "")
	var hookID string
	host.expandFn = func(_ context.Context, req pluginapi.CompactionExpandRequest, _ string) (pluginapi.CompactionExpandResponse, bool) {
		hookID = req.RequestID
		return pluginapi.CompactionExpandResponse{}, false
	}
	target.Options.CompactionHooks.Expand(target.Ctx, coreexecutor.CompactionExpandHookRequest{})
	if hookID == "" || lifecycle.requestID() != hookID {
		t.Error("preflight hook and execution lifecycle have different request IDs")
	}
	if hooks := handler.executionCompactionHooks(target.Ctx, lifecycle.requestID(), model, ""); hooks != target.Options.CompactionHooks {
		t.Error("execution lost the request-owned hooks")
	}
	nested := withoutOuterTurnState(target.Ctx)
	if hooks := handler.executionCompactionHooks(nested, "nested", model, ""); hooks == target.Options.CompactionHooks {
		t.Error("nested execution inherited outer replay cache")
	}
	if hooks := handler.executionCompactionHooks(target.Ctx, "nested", model, "calling-plugin"); hooks == target.Options.CompactionHooks {
		t.Error("skip-aware execution inherited outer plugin chain")
	}
}
