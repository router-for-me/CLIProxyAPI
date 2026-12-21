package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRPCCapabilitiesIncludeSessionBindingAdvisor(t *testing.T) {
	plugin := validTestPlugin("quota-advisor")
	plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{}, nil
	})
	plugin.Capabilities.SchedulerPickCancel = true

	if !validPlugin(plugin) {
		t.Fatal("validPlugin(advisor-only) = false, want true")
	}

	caps := rpcCapabilitiesFromPlugin(plugin)
	if caps.Scheduler {
		t.Fatal("Scheduler = true, want false")
	}
	if !caps.SessionBindingAdvisor {
		t.Fatal("SessionBindingAdvisor = false, want true")
	}
	if !caps.SchedulerPickCancel {
		t.Fatal("SchedulerPickCancel = false, want true")
	}

	raw, errMarshal := json.Marshal(caps)
	if errMarshal != nil {
		t.Fatalf("Marshal() error = %v", errMarshal)
	}
	var decoded map[string]any
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if decoded["session_binding_advisor"] != true {
		t.Fatalf("session_binding_advisor = %#v, want true", decoded["session_binding_advisor"])
	}
	if decoded["scheduler"] != false {
		t.Fatalf("scheduler = %#v, want false", decoded["scheduler"])
	}
	if decoded["scheduler_pick_cancel"] != true {
		t.Fatalf("scheduler_pick_cancel = %#v, want true", decoded["scheduler_pick_cancel"])
	}
}

func TestRPCSessionBindingAdvisorSchemaVersionAndAffinityLookup(t *testing.T) {
	t.Run("ignored on schema version below 14", func(t *testing.T) {
		client := &sessionBindingAdvisorCancelRPCClient{
			blockingSchedulerRPCClient: &blockingSchedulerRPCClient{
				pluginID:      "old-advisor",
				schemaVersion: pluginabi.SchemaVersionSessionBindingAdvisor - 1,
			},
		}

		registered, errReg := registerRPCPlugin(context.Background(), New(), "old-advisor", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingAdvisor != nil {
			t.Fatal("SessionBindingAdvisor registered on schema < 14, want nil")
		}
	})

	t.Run("schema v14 round trip sanitizes request and keeps host.affinity.lookup available", func(t *testing.T) {
		var (
			gotReq    pluginapi.SchedulerPickRequest
			gotGinVal any
		)
		plugin := validTestPlugin("quota-advisor")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingAdvisor
		plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			gotReq = req
			gotGinVal = ctx.Value("gin")
			return pluginapi.SchedulerPickResponse{
				Handled: true,
				AuthID:  "auth-b",
			}, nil
		})

		lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
		registered, errReg := registerRPCPlugin(context.Background(), nil, "quota-advisor", lookup, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.Scheduler != nil {
			t.Fatal("registered Scheduler != nil, want nil")
		}
		if registered.Capabilities.SessionBindingAdvisor == nil {
			t.Fatal("registered SessionBindingAdvisor = nil, want non-nil")
		}

		host := newHostWithRecords(capabilityRecord{
			id:       "quota-advisor",
			priority: 10,
			meta:     plugin.Metadata,
			plugin:   registered,
		})

		if host.HasScheduler() {
			t.Fatal("HasScheduler() = true for advisor-only plugin, want false")
		}
		if !host.HasSessionBindingAdvisor() {
			t.Fatal("HasSessionBindingAdvisor() = false, want true")
		}

		// AdviseSessionBinding reuses scheduler.pick transport, isolates context values, and strips non-minimal fields.
		type ctxKey string
		reqCtx := context.WithValue(context.Background(), "gin", "secret-gin-context")
		reqCtx = context.WithValue(reqCtx, ctxKey("extra"), "secret-val")
		resp, handled, errAdvise := host.AdviseSessionBinding(reqCtx, pluginapi.SchedulerPickRequest{
			Provider:  "Claude",
			Providers: []string{"claude"},
			Model:     "claude-sonnet-4-5",
			Stream:    true,
			Options: pluginapi.SchedulerOptions{
				Headers:  map[string][]string{"Authorization": {"Bearer secret"}},
				Metadata: map[string]any{"session_id": "sess-secret"},
			},
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "Claude", Priority: 10, Status: "active", Attributes: map[string]string{"secret": "x"}, Metadata: map[string]any{"m": 1}},
				{ID: "auth-b", Provider: "Claude", Priority: 5, Status: "active", Attributes: map[string]string{"secret": "y"}, Metadata: map[string]any{"m": 2}},
			},
		})
		if errAdvise != nil || !handled || !resp.Handled || resp.AuthID != "auth-b" {
			t.Fatalf("AdviseSessionBinding() = (%#v, %v, %v), want (auth-b, true, nil)", resp, handled, errAdvise)
		}
		if gotGinVal != nil {
			t.Fatalf("RPC/in-process advisor saw leaked context value gin=%#v, want nil", gotGinVal)
		}
		if gotReq.Provider != "" || len(gotReq.Providers) != 0 || gotReq.Model != "" || gotReq.Stream {
			t.Fatalf("RPC received extra request fields = (%q, %v, %q, %v), want empty/false", gotReq.Provider, gotReq.Providers, gotReq.Model, gotReq.Stream)
		}
		if len(gotReq.Options.Headers) != 0 || len(gotReq.Options.Metadata) != 0 {
			t.Fatalf("RPC received leaked options: %#v", gotReq.Options)
		}
		if len(gotReq.Candidates) != 2 {
			t.Fatalf("RPC received candidates len = %d, want 2", len(gotReq.Candidates))
		}
		for _, cand := range gotReq.Candidates {
			if cand.Status != "" || len(cand.Attributes) != 0 || len(cand.Metadata) != 0 {
				t.Fatalf("RPC candidate leaked extra fields: %#v", cand)
			}
		}

		// PickAuth must NOT invoke advisor-only plugins.
		pickResp, pickHandled, errPick := host.PickAuth(context.Background(), pluginapi.SchedulerPickRequest{
			Provider: "claude",
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errPick != nil || pickHandled || pickResp.Handled {
			t.Fatalf("PickAuth() = (%#v, %v, %v), want unhandled", pickResp, pickHandled, errPick)
		}

		// host.affinity.lookup must stay available when only advisor is active.
		authB := &coreauth.Auth{ID: "auth-b", Provider: "claude"}
		authB.EnsureIndex()
		selector := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
		t.Cleanup(selector.Stop)
		manager := coreauth.NewManager(nil, nil, nil)
		manager.SetSelector(selector)
		if _, errAuth := manager.Register(context.Background(), authB.Clone()); errAuth != nil {
			t.Fatalf("register auth: %v", errAuth)
		}
		seedOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-advisor-lookup"}},
			Metadata: map[string]any{},
		}
		if picked, errSeed := selector.Pick(context.Background(), "claude", "claude-sonnet-4-5", seedOpts, []*coreauth.Auth{authB}); errSeed != nil || picked == nil || picked.ID != authB.ID {
			t.Fatalf("seed affinity binding = (%v, %v), want auth-b", picked, errSeed)
		}
		host.SetAuthManager(manager)
		manager.SetPluginScheduler(host)

		reqPayload, _ := json.Marshal(pluginapi.HostAffinityLookupRequest{
			Provider:  "claude",
			Model:     "claude-sonnet-4-5",
			SessionID: "sess-advisor-lookup",
		})
		rawResp, errLookup := host.callFromPlugin(context.Background(), pluginabi.MethodHostAffinityLookup, reqPayload)
		if errLookup != nil {
			t.Fatalf("callFromPlugin(host.affinity.lookup) error = %v", errLookup)
		}
		lookupResp, errDecode := decodeRPCEnvelope[pluginapi.HostAffinityLookupResponse](rawResp)
		if errDecode != nil {
			t.Fatalf("decode lookup response: %v", errDecode)
		}
		if lookupResp.Status != pluginapi.HostAffinityStatusBound || lookupResp.AuthIndex != authB.Index {
			t.Fatalf("host.affinity.lookup = (%q, %q), want (bound, %q)", lookupResp.Status, lookupResp.AuthIndex, authB.Index)
		}
	})
}

func TestHostAdviseSessionBindingValidationFallbackPanicAndDualPrecedence(t *testing.T) {
	candidates := []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-a", Provider: "claude", Priority: 10},
		{ID: "auth-b", Provider: "claude", Priority: 5},
	}

	t.Run("chains past abstain, invalid, reject, delegate, error, and panic to lower-priority advisor", func(t *testing.T) {
		host := newHostWithRecords(
			capabilityRecord{
				id:       "p-abstain",
				priority: 60,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: false, ExcludeCandidates: []string{"auth-a"}}, nil
					}),
				}},
			},
			capabilityRecord{
				id:       "p-invalid-id",
				priority: 50,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "unknown"}, nil
					}),
				}},
			},
			capabilityRecord{
				id:       "p-reject",
				priority: 40,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectReason: "denied"}, nil
					}),
				}},
			},
			capabilityRecord{
				id:       "p-delegate",
				priority: 30,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst}, nil
					}),
				}},
			},
			capabilityRecord{
				id:       "p-internal-timeout",
				priority: 20,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						// Internal timeout while request ctx is still live must fall back rather than cancel request.
						return pluginapi.SchedulerPickResponse{}, context.DeadlineExceeded
					}),
				}},
			},
			capabilityRecord{
				id:       "p-panic",
				priority: 15,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						panic("advisor boom")
					}),
				}},
			},
			capabilityRecord{
				id:       "p-good",
				priority: 10,
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
					}),
				}},
			},
		)

		resp, handled, errAdvise := host.AdviseSessionBinding(context.Background(), pluginapi.SchedulerPickRequest{
			Provider:   "claude",
			Model:      "claude-sonnet-4-5",
			Candidates: candidates,
		})
		if errAdvise != nil || !handled || !resp.Handled || resp.AuthID != "auth-b" {
			t.Fatalf("AdviseSessionBinding() = (%#v, %v, %v), want (auth-b, true, nil)", resp, handled, errAdvise)
		}
		if !host.isPluginFused("p-panic") {
			t.Fatal("panicking advisor plugin was not fused")
		}
	})

	t.Run("dual-capability plugin acts only as full scheduler and is not double-called as advisor", func(t *testing.T) {
		calls := 0
		dual := schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			calls++
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		host := newHostWithRecords(capabilityRecord{
			id:       "dual",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				Scheduler:             dual,
				SessionBindingAdvisor: dual,
			}},
		})
		if !host.HasScheduler() {
			t.Fatal("HasScheduler() = false, want true")
		}
		if host.HasSessionBindingAdvisor() {
			t.Fatal("HasSessionBindingAdvisor() = true for dual plugin, want false")
		}
		resp, handled, errAdvise := host.AdviseSessionBinding(context.Background(), pluginapi.SchedulerPickRequest{
			Provider:   "claude",
			Candidates: candidates,
		})
		if errAdvise != nil || handled || resp.Handled || calls != 0 {
			t.Fatalf("AdviseSessionBinding(dual) = (%#v, %v, %v) calls=%d, want unhandled/0", resp, handled, errAdvise, calls)
		}
	})
}

func TestRPCSessionBindingAdvisorRequestCancellation(t *testing.T) {
	cancelCh := make(chan pluginapi.SchedulerPickCancelRequest, 1)
	entered := make(chan struct{})
	release := make(chan struct{})

	client := &sessionBindingAdvisorCancelRPCClient{
		blockingSchedulerRPCClient: &blockingSchedulerRPCClient{
			pluginID:         "cancel-advisor",
			instance:         &hostCallbackInstance{},
			schemaVersion:    pluginabi.SchemaVersionSessionBindingAdvisor,
			advertisesCancel: true,
			cancelCh:         cancelCh,
			onPick: func(_ context.Context, raw []byte) ([]byte, error) {
				var req rpcSchedulerPickRequest
				if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
					return nil, errUnmarshal
				}
				if req.HostCallbackID == "" {
					t.Error("scheduler.pick did not include host_callback_id")
				}
				if len(req.Options.Headers) != 0 {
					t.Errorf("scheduler.pick leaked headers: %#v", req.Options.Headers)
				}
				close(entered)
				<-release
				return marshalRPCResult(pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"})
			},
		},
	}

	host := New()
	registered, errReg := registerRPCPlugin(context.Background(), host, "cancel-advisor", client, pluginabi.MethodPluginRegister, nil)
	if errReg != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errReg)
	}
	if registered.Capabilities.Scheduler != nil || registered.Capabilities.SessionBindingAdvisor == nil || !registered.Capabilities.SchedulerPickCancel {
		t.Fatalf("unexpected registered capabilities: scheduler=%v advisor=%v cancel=%v",
			registered.Capabilities.Scheduler != nil,
			registered.Capabilities.SessionBindingAdvisor != nil,
			registered.Capabilities.SchedulerPickCancel,
		)
	}
	setHostSnapshotForTest(host, true, capabilityRecord{
		id:       "cancel-advisor",
		priority: 10,
		meta:     registered.Metadata,
		plugin:   registered,
	})

	// Pre-canceled context must return immediately without invoking RPC.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, _, errPre := host.AdviseSessionBinding(preCtx, pluginapi.SchedulerPickRequest{
		Provider: "claude",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-a", Provider: "claude", Priority: 10},
			{ID: "auth-b", Provider: "claude", Priority: 5},
		},
	}); !errors.Is(errPre, context.Canceled) {
		t.Fatalf("AdviseSessionBinding(pre-canceled) error = %v, want context.Canceled", errPre)
	}
	client.mu.Lock()
	preCalls := client.pickCount
	client.mu.Unlock()
	if preCalls != 0 {
		t.Fatalf("pre-canceled pickCount = %d, want 0", preCalls)
	}

	// In-flight cancellation must deliver scheduler.pick.cancel and return context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, errAdvise := host.AdviseSessionBinding(ctx, pluginapi.SchedulerPickRequest{
			Provider: "claude",
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		errCh <- errAdvise
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for advisor scheduler.pick entry")
	}

	cancel()

	select {
	case payload := <-cancelCh:
		if payload.SelectionID == "" {
			t.Fatal("scheduler.pick.cancel missing selection_id")
		}
		if payload.Reason != "canceled" {
			t.Fatalf("scheduler.pick.cancel reason = %q, want canceled", payload.Reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scheduler.pick.cancel notification")
	}

	close(release)

	select {
	case errAdvise := <-errCh:
		if !errors.Is(errAdvise, context.Canceled) {
			t.Fatalf("AdviseSessionBinding(canceled) error = %v, want context.Canceled", errAdvise)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AdviseSessionBinding to return")
	}
}

func TestSessionBindingAdvisorSynchronousCancelRejectsResponseAndStopsChain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	secondCalls := 0

	firstPlugin := validTestPlugin("advisor-first")
	firstPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(callCtx context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		cancel()
		if !errors.Is(callCtx.Err(), context.Canceled) {
			t.Errorf("callCtx.Err() immediately after parent cancel = %v, want context.Canceled", callCtx.Err())
		}
		// Immediately return a valid handled response after canceling parent ctx.
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
	})

	secondPlugin := validTestPlugin("advisor-second")
	secondPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		secondCalls++
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
	})

	host := newHostWithRecords(
		capabilityRecord{id: "advisor-first", priority: 20, meta: firstPlugin.Metadata, plugin: firstPlugin},
		capabilityRecord{id: "advisor-second", priority: 10, meta: secondPlugin.Metadata, plugin: secondPlugin},
	)

	resp, handled, errAdvise := host.AdviseSessionBinding(ctx, pluginapi.SchedulerPickRequest{
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-a", Provider: "claude", Priority: 10},
			{ID: "auth-b", Provider: "claude", Priority: 5},
		},
	})
	if !errors.Is(errAdvise, context.Canceled) || handled || resp.Handled || resp.AuthID != "" {
		t.Fatalf("AdviseSessionBinding(sync cancel) = (%#v, %v, %v), want zero response with context.Canceled", resp, handled, errAdvise)
	}
	if secondCalls != 0 {
		t.Fatalf("second advisor calls after cancellation = %d, want 0", secondCalls)
	}
}

type sessionBindingAdvisorCancelRPCClient struct {
	*blockingSchedulerRPCClient
}

func (c *sessionBindingAdvisorCancelRPCClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	if method == pluginabi.MethodPluginRegister {
		reg := map[string]any{
			"schema_version": c.schemaVersion,
			"metadata": pluginapi.Metadata{
				Name:             c.pluginID,
				Version:          "0.1.0",
				Author:           "tester",
				GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			},
			"capabilities": map[string]any{
				"session_binding_advisor": true,
				"scheduler_pick_cancel":   c.advertisesCancel,
			},
		}
		return marshalRPCResult(reg)
	}
	return c.blockingSchedulerRPCClient.Call(ctx, method, request)
}
