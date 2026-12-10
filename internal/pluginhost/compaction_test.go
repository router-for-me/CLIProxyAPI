package pluginhost

import (
	"context"
	"net/http"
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

type testCompactionProvider struct {
	compactFn func(context.Context, pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error)
	sealFn    func(context.Context, pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, error)
	expandFn  func(context.Context, pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error)
}

func (p *testCompactionProvider) Compact(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
	if p != nil && p.compactFn != nil {
		return p.compactFn(ctx, req)
	}
	return pluginapi.CompactionResponse{}, nil
}

func (p *testCompactionProvider) SealCompaction(ctx context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, error) {
	if p != nil && p.sealFn != nil {
		return p.sealFn(ctx, req)
	}
	return pluginapi.CompactionSealResponse{}, nil
}

func (p *testCompactionProvider) ExpandCompaction(ctx context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error) {
	if p != nil && p.expandFn != nil {
		return p.expandFn(ctx, req)
	}
	return pluginapi.CompactionExpandResponse{}, nil
}

func TestHostCompactionPrioritySkipPanicAndValidation(t *testing.T) {
	var order []string
	host := newHostWithRecords(
		capabilityRecord{
			id:       "p-high",
			priority: 20,
			meta:     pluginapi.Metadata{Name: "High", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					CompactionProvider: &testCompactionProvider{
						compactFn: func(_ context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
							order = append(order, "high:"+req.Model)
							if req.Model == "panic-model" {
								panic("boom")
							}
							if req.Model == "invalid-body" {
								return pluginapi.CompactionResponse{Handled: true, SummaryBody: []byte("not-json")}, nil
							}
							if req.Model == "handled-high" {
								return pluginapi.CompactionResponse{
									Handled: true,
									Summary: "summary-from-high",
									Headers: http.Header{"X-Source": []string{"high"}},
								}, nil
							}
							return pluginapi.CompactionResponse{Handled: false}, nil
						},
						expandFn: func(_ context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error) {
							if req.EncryptedContent == "forbidden-replacement" {
								return pluginapi.CompactionExpandResponse{
									Handled:          true,
									ReplacementItems: []json.RawMessage{json.RawMessage(`{"type":"compaction_trigger"}`)},
								}, nil
							}
							return pluginapi.CompactionExpandResponse{Handled: false}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id:       "p-low",
			priority: 10,
			meta:     pluginapi.Metadata{Name: "Low", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					CompactionProvider: &testCompactionProvider{
						compactFn: func(_ context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
							order = append(order, "low:"+req.Model)
							return pluginapi.CompactionResponse{
								Handled:       true,
								SummaryPrompt: "custom-low-prompt",
							}, nil
						},
						sealFn: func(_ context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, error) {
							return pluginapi.CompactionSealResponse{
								Handled:          true,
								EncryptedContent: "low-seal:" + req.Summary,
								ItemID:           "cmp_low_1",
								ResponseID:       "resp_low_1",
							}, nil
						},
						expandFn: func(_ context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error) {
							if req.EncryptedContent == "low-seal:abc" {
								return pluginapi.CompactionExpandResponse{
									Handled: true,
									Summary: "abc",
								}, nil
							}
							return pluginapi.CompactionExpandResponse{}, nil
						},
					},
				},
			},
		},
	)

	if !host.HasCompactionProviders() {
		t.Fatal("HasCompactionProviders() = false, want true")
	}
	if !host.HasCompactionProvidersExcept("p-high") {
		t.Fatal("HasCompactionProvidersExcept(p-high) = false, want true")
	}

	// Priority order: high handles first.
	resp, ok := host.Compact(context.Background(), pluginapi.CompactionRequest{Model: "handled-high"})
	if !ok || !resp.Handled || resp.Summary != "summary-from-high" {
		t.Fatalf("Compact(handled-high) = (%+v, %v), want high summary", resp, ok)
	}
	if len(order) != 1 || order[0] != "high:handled-high" {
		t.Fatalf("call order = %v, want [high:handled-high]", order)
	}

	// Skip plugin ID avoids re-entering p-high.
	respSkip, okSkip := host.CompactExcept(context.Background(), pluginapi.CompactionRequest{Model: "handled-high"}, "p-high")
	if !okSkip || respSkip.SummaryPrompt != "custom-low-prompt" {
		t.Fatalf("CompactExcept(p-high) = (%+v, %v), want low prompt", respSkip, okSkip)
	}

	// Invalid summary_body from high falls through to low.
	respFallback, okFallback := host.Compact(context.Background(), pluginapi.CompactionRequest{Model: "invalid-body"})
	if !okFallback || respFallback.SummaryPrompt != "custom-low-prompt" {
		t.Fatalf("Compact(invalid-body) = (%+v, %v), want fallback to low", respFallback, okFallback)
	}

	// Forbidden compaction_trigger replacement item from high is rejected cleanly.
	if expandResp, okExpand := host.ExpandCompaction(context.Background(), pluginapi.CompactionExpandRequest{EncryptedContent: "forbidden-replacement"}); okExpand {
		t.Fatalf("ExpandCompaction(forbidden-replacement) = (%+v, true), want false", expandResp)
	}

	// Seal + Expand round-trip through low provider.
	sealResp, okSeal := host.SealCompaction(context.Background(), pluginapi.CompactionSealRequest{Summary: "abc"})
	if !okSeal || sealResp.EncryptedContent != "low-seal:abc" || sealResp.ItemID != "cmp_low_1" {
		t.Fatalf("SealCompaction = (%+v, %v)", sealResp, okSeal)
	}
	expandResp, okExpand := host.ExpandCompaction(context.Background(), pluginapi.CompactionExpandRequest{EncryptedContent: sealResp.EncryptedContent})
	if !okExpand || expandResp.Summary != "abc" {
		t.Fatalf("ExpandCompaction = (%+v, %v)", expandResp, okExpand)
	}

	// Panic in p-high fuses p-high and falls through to p-low.
	respPanic, okPanic := host.Compact(context.Background(), pluginapi.CompactionRequest{Model: "panic-model"})
	if !okPanic || respPanic.SummaryPrompt != "custom-low-prompt" {
		t.Fatalf("Compact(panic-model) = (%+v, %v), want fallback to low after fuse", respPanic, okPanic)
	}
	if !host.isPluginFused("p-high") {
		t.Fatal("p-high was not fused after panic")
	}
	if host.HasCompactionProvidersExcept("p-low") {
		t.Fatal("HasCompactionProvidersExcept(p-low) = true after p-high fused, want false")
	}
}

func TestRPCCompactionProviderRoundTripAndHostCallback(t *testing.T) {
	var seenCallbackID string
	lookup := &testSymbolLookup{
		schemaVersion: pluginabi.SchemaVersionCompaction,
		plugin: &testPlugin{
			registerResult: pluginapi.Plugin{
				Metadata: pluginapi.Metadata{Name: "RPCCompaction", Version: "1.0.0"},
				Capabilities: pluginapi.Capabilities{
					CompactionProvider: &testCompactionProvider{
						compactFn: func(_ context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
							return pluginapi.CompactionResponse{
								Handled:          true,
								EncryptedContent: "rpc-cap:" + req.Model,
								ItemID:           "cmp_rpc_1",
								ResponseID:       "resp_rpc_1",
							}, nil
						},
						sealFn: func(_ context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, error) {
							return pluginapi.CompactionSealResponse{
								Handled:          true,
								EncryptedContent: "rpc-seal:" + req.Summary,
							}, nil
						},
						expandFn: func(_ context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error) {
							return pluginapi.CompactionExpandResponse{
								Handled: true,
								Summary: "rpc-expanded:" + req.EncryptedContent,
							}, nil
						},
					},
				},
			},
		},
		onCall: func(method string, request []byte) {
			if method == pluginabi.MethodCompactionCompact {
				var wire rpcCompactionRequest
				if errUnmarshal := json.Unmarshal(request, &wire); errUnmarshal == nil {
					seenCallbackID = wire.HostCallbackID
				}
			}
		},
	}

	host := New()
	registered, errRegister := registerRPCPlugin(context.Background(), host, "rpc-compaction", lookup, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	if registered.Capabilities.CompactionProvider == nil {
		t.Fatal("registered CompactionProvider = nil, want RPC adapter")
	}
	host = newHostWithRecords(capabilityRecord{
		id:       "rpc-compaction",
		priority: 10,
		meta:     registered.Metadata,
		plugin:   registered,
	})

	if !host.HasCompactionProviders() {
		t.Fatal("HasCompactionProviders() = false, want true")
	}

	compactResp, okCompact := host.Compact(context.Background(), pluginapi.CompactionRequest{
		Provider:             "claude",
		Model:                "claude-sonnet-5",
		Alt:                  "responses/compact",
		DefaultSummaryPrompt: "default",
	})
	if !okCompact || compactResp.EncryptedContent != "rpc-cap:claude-sonnet-5" || compactResp.ItemID != "cmp_rpc_1" {
		t.Fatalf("RPC Compact = (%+v, %v)", compactResp, okCompact)
	}
	if seenCallbackID == "" {
		t.Fatal("expected non-empty host_callback_id on compaction.compact RPC request")
	}

	sealResp, okSeal := host.SealCompaction(context.Background(), pluginapi.CompactionSealRequest{Summary: "state"})
	if !okSeal || sealResp.EncryptedContent != "rpc-seal:state" {
		t.Fatalf("RPC SealCompaction = (%+v, %v)", sealResp, okSeal)
	}

	expandResp, okExpand := host.ExpandCompaction(context.Background(), pluginapi.CompactionExpandRequest{EncryptedContent: "rpc-seal:state"})
	if !okExpand || expandResp.Summary != "rpc-expanded:rpc-seal:state" {
		t.Fatalf("RPC ExpandCompaction = (%+v, %v)", expandResp, okExpand)
	}
}

type compactionNestedTrackingStubExecutor struct {
	provider     string
	lastDecision coreexecutor.CompactionHookResponse
}

func (e *compactionNestedTrackingStubExecutor) Identifier() string { return e.provider }

func (e *compactionNestedTrackingStubExecutor) Execute(ctx context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	if opts.Alt == "responses/compact" && opts.CompactionHooks != nil && opts.CompactionHooks.Compact != nil {
		e.lastDecision = opts.CompactionHooks.Compact(ctx, coreexecutor.CompactionHookRequest{
			Provider:       e.provider,
			Model:          req.Model,
			BaseModel:      req.Model,
			RequestedModel: req.Model,
			Alt:            opts.Alt,
			Body:           req.Payload,
		})
	}
	return coreexecutor.Response{Payload: []byte(`{"id":"resp_ok","object":"response","output":[]}`)}, nil
}

func (e *compactionNestedTrackingStubExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	ch := make(chan coreexecutor.StreamChunk)
	close(ch)
	return &coreexecutor.StreamResult{Chunks: ch}, nil
}

func (e *compactionNestedTrackingStubExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *compactionNestedTrackingStubExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"total_tokens":1}`)}, nil
}

func (e *compactionNestedTrackingStubExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestHostCompaction_PerCandidateNestedExecutionTracking(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	execStub := &compactionNestedTrackingStubExecutor{provider: "claude"}
	manager.RegisterExecutor(execStub)
	auth := &coreauth.Auth{
		ID:       "pluginhost-f5-claude-auth",
		Provider: "claude",
		Status:   coreauth.StatusActive,
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "claude-f5-test"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	pluginBCallsNested := false

	host := newHostWithRecords(
		capabilityRecord{
			id:       "plugin-a",
			priority: 20,
			meta:     pluginapi.Metadata{Name: "Plugin A", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					CompactionProvider: &testCompactionProvider{
						compactFn: func(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
							// Plugin A calls nested ExecuteModel, then decides not to handle compaction.
							_, errNested := handler.ExecuteModel(ctx, handlers.ModelExecutionRequest{
								EntryProtocol:           "openai-response",
								Model:                   req.Model,
								Body:                    []byte(`{"model":"claude-f5-test","input":"probe"}`),
								SkipInterceptorPluginID: "plugin-a",
							})
							if errNested != nil {
								t.Errorf("plugin-a nested ExecuteModel error = %+v", errNested)
							}
							return pluginapi.CompactionResponse{Handled: false}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id:       "plugin-b",
			priority: 10,
			meta:     pluginapi.Metadata{Name: "Plugin B", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					CompactionProvider: &testCompactionProvider{
						compactFn: func(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
							if pluginBCallsNested {
								_, errNested := handler.ExecuteModel(ctx, handlers.ModelExecutionRequest{
									EntryProtocol:           "openai-response",
									Model:                   req.Model,
									Body:                    []byte(`{"model":"claude-f5-test","input":"summarize"}`),
									SkipInterceptorPluginID: "plugin-b",
								})
								if errNested != nil {
									t.Errorf("plugin-b nested ExecuteModel error = %+v", errNested)
								}
							}
							return pluginapi.CompactionResponse{
								Handled: true,
								Summary: "summary-from-b",
								Usage:   &pluginapi.CompactionUsage{InputTokens: 12, OutputTokens: 8, TotalTokens: 20},
							}, nil
						},
					},
				},
			},
		},
	)
	handler.SetPluginHost(host)

	// Case 1: Plugin A called ExecuteModel and returned unhandled; Plugin B handled directly -> NestedExecution must be false.
	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai-response", "claude-f5-test", []byte(`{"model":"claude-f5-test","input":"hi"}`), "responses/compact")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(case 1) error = %+v", errMsg)
	}
	if !execStub.lastDecision.Handled || execStub.lastDecision.Summary != "summary-from-b" {
		t.Fatalf("case 1 decision = %+v, want Handled=true Summary=summary-from-b", execStub.lastDecision)
	}
	if execStub.lastDecision.NestedExecution {
		t.Fatal("case 1 NestedExecution = true, want false (must not inherit unhandled candidate A's nested execution)")
	}

	// Case 2: Plugin B itself calls ExecuteModel -> NestedExecution must be true.
	pluginBCallsNested = true
	_, _, errMsg2 := handler.ExecuteWithAuthManager(context.Background(), "openai-response", "claude-f5-test", []byte(`{"model":"claude-f5-test","input":"hi"}`), "responses/compact")
	if errMsg2 != nil {
		t.Fatalf("ExecuteWithAuthManager(case 2) error = %+v", errMsg2)
	}
	if !execStub.lastDecision.Handled || !execStub.lastDecision.NestedExecution {
		t.Fatalf("case 2 decision = %+v, want Handled=true NestedExecution=true", execStub.lastDecision)
	}
}
