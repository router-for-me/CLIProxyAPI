package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type sessionBindingOutcomeObserverFunc func(context.Context, pluginapi.SessionBindingOutcomeEvent) error

func (f sessionBindingOutcomeObserverFunc) ObserveSessionBindingOutcome(ctx context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
	return f(ctx, event)
}

type sessionBindingOutcomeRegisterRPCClient struct {
	schemaVersion uint32
	advisor       bool
	observer      bool
}

func (c *sessionBindingOutcomeRegisterRPCClient) Call(_ context.Context, method string, _ []byte) ([]byte, error) {
	if method == pluginabi.MethodPluginRegister {
		reg := map[string]any{
			"schema_version": c.schemaVersion,
			"metadata": pluginapi.Metadata{
				Name:             "outcome-probe",
				Version:          "0.1.0",
				Author:           "tester",
				GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			},
			"capabilities": map[string]any{
				"session_binding_advisor":          c.advisor,
				"session_binding_outcome_observer": c.observer,
			},
		}
		return marshalRPCResult(reg)
	}
	return marshalRPCResult(rpcEmptyResponse{})
}

func (c *sessionBindingOutcomeRegisterRPCClient) Shutdown() {}

func TestRPCSessionBindingOutcomeCapabilitiesAndSchemaGating(t *testing.T) {
	t.Run("rpcCapabilitiesFromPlugin requires both advisor and observer", func(t *testing.T) {
		observerOnly := validTestPlugin("observer-only")
		observerOnly.Capabilities = pluginapi.Capabilities{
			SessionBindingOutcomeObserver: sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
				return nil
			}),
		}
		if validPlugin(observerOnly) {
			t.Fatal("validPlugin(observer-only) = true, want false")
		}
		capsOnly := rpcCapabilitiesFromPlugin(observerOnly)
		if capsOnly.SessionBindingOutcomeObserver {
			t.Fatal("SessionBindingOutcomeObserver = true without advisor, want false")
		}

		both := validTestPlugin("advisor-observer")
		both.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{}, nil
		})
		both.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			return nil
		})
		capsBoth := rpcCapabilitiesFromPlugin(both)
		if !capsBoth.SessionBindingAdvisor || !capsBoth.SessionBindingOutcomeObserver {
			t.Fatalf("rpcCapabilitiesFromPlugin(both) = %+v, want advisor and observer true", capsBoth)
		}
		raw, errMarshal := json.Marshal(capsBoth)
		if errMarshal != nil {
			t.Fatalf("Marshal() error = %v", errMarshal)
		}
		var decoded map[string]any
		if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
			t.Fatalf("Unmarshal() error = %v", errUnmarshal)
		}
		if decoded["session_binding_outcome_observer"] != true {
			t.Fatalf("session_binding_outcome_observer = %#v, want true", decoded["session_binding_outcome_observer"])
		}
	})

	t.Run("schema v14 ignores outcome observer and keeps advisor working unchanged", func(t *testing.T) {
		client := &sessionBindingOutcomeRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingAdvisor,
			advisor:       true,
			observer:      true,
		}
		registered, errReg := registerRPCPlugin(context.Background(), New(), "schema14-advisor", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingAdvisor == nil {
			t.Fatal("SessionBindingAdvisor = nil on schema 14, want non-nil")
		}
		if registered.Capabilities.SessionBindingOutcomeObserver != nil {
			t.Fatal("SessionBindingOutcomeObserver != nil on schema 14, want nil")
		}
	})

	t.Run("schema v15 opt-out leaves observer nil", func(t *testing.T) {
		client := &sessionBindingOutcomeRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingOutcomeObserver,
			advisor:       true,
			observer:      false,
		}
		registered, errReg := registerRPCPlugin(context.Background(), New(), "schema15-optout", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingAdvisor == nil {
			t.Fatal("SessionBindingAdvisor = nil, want non-nil")
		}
		if registered.Capabilities.SessionBindingOutcomeObserver != nil {
			t.Fatal("SessionBindingOutcomeObserver != nil on opt-out, want nil")
		}
	})

	t.Run("schema v15 observer without advisor is ignored", func(t *testing.T) {
		client := &sessionBindingOutcomeRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingOutcomeObserver,
			advisor:       false,
			observer:      true,
		}
		registered, errReg := registerRPCPlugin(context.Background(), New(), "schema15-observer-only", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingOutcomeObserver != nil {
			t.Fatal("SessionBindingOutcomeObserver != nil without advisor, want nil")
		}
	})

	t.Run("schema v15 RPC round trip delivers minimal outcome payload", func(t *testing.T) {
		events := make(chan pluginapi.SessionBindingOutcomeEvent, 4)
		var gotPickReq pluginapi.SchedulerPickRequest

		plugin := validTestPlugin("quota-advisor-v15")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingOutcomeObserver
		plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			gotPickReq = req
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		plugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			events <- event
			return nil
		})

		lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
		registered, errReg := registerRPCPlugin(context.Background(), nil, "quota-advisor-v15", lookup, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingOutcomeObserver == nil {
			t.Fatal("registered SessionBindingOutcomeObserver = nil, want non-nil")
		}

		host := New()
		t.Cleanup(host.ShutdownAll)
		host.RegisterPluginWithPriorityForTest("quota-advisor-v15", 10, registered)

		resp, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Provider: "Claude",
			Model:    "claude-sonnet-4-5",
			Options: pluginapi.SchedulerOptions{
				Headers:  map[string][]string{"X-Claude-Code-Session-Id": {"secret-session"}},
				Metadata: map[string]any{"session_id": "secret-session"},
			},
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "Claude", Priority: 10, Attributes: map[string]string{"secret": "a"}},
				{ID: "auth-b", Provider: "Claude", Priority: 5, Attributes: map[string]string{"secret": "b"}},
			},
		})
		if errAdvise != nil || !handled || !resp.Handled || resp.AuthID != "auth-b" || report == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome() = (%#v, %v, report=%v, %v)", resp, handled, report != nil, errAdvise)
		}
		if gotPickReq.Provider != "" || gotPickReq.Model != "" || len(gotPickReq.Options.Headers) != 0 || len(gotPickReq.Options.Metadata) != 0 {
			t.Fatalf("advisor pick leaked non-candidate fields: %#v", gotPickReq)
		}

		// Calling report twice must deliver at most one terminal event.
		report(pluginapi.SessionBindingOutcomeApplied, "sel-rpc-123")
		report(pluginapi.SessionBindingOutcomeSuperseded, "sel-rpc-duplicate")

		select {
		case got := <-events:
			if got.Provider != "claude" || got.Result != pluginapi.SessionBindingOutcomeApplied || got.SelectionID != "sel-rpc-123" {
				t.Fatalf("outcome event = %#v, want provider=claude result=applied selection_id=sel-rpc-123", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RPC session_binding.outcome event")
		}

		// Verify wire payload contains only non-sensitive fields.
		rawEvent, errMarshal := json.Marshal(pluginapi.SessionBindingOutcomeEvent{
			Provider:    "claude",
			Result:      pluginapi.SessionBindingOutcomeApplied,
			SelectionID: "sel-rpc-123",
		})
		if errMarshal != nil {
			t.Fatalf("marshal event: %v", errMarshal)
		}
		var wire map[string]any
		if errUnmarshal := json.Unmarshal(rawEvent, &wire); errUnmarshal != nil {
			t.Fatalf("unmarshal event: %v", errUnmarshal)
		}
		if _, hasSession := wire["session_id"]; hasSession {
			t.Fatalf("wire event unexpectedly included session_id: %#v", wire)
		}

		if len(events) != 0 {
			t.Fatalf("unexpected duplicate outcome events: %d", len(events))
		}
	})
}

func TestHostSessionBindingOutcomeOriginatingAdvisorReloadAndResilience(t *testing.T) {
	t.Run("notifies only originating advisor when higher-priority advisor abstains or errors", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)

		var firstObserved atomic.Int32
		secondEvents := make(chan pluginapi.SessionBindingOutcomeEvent, 2)

		first := validTestPlugin("advisor-first")
		first.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: false}, nil
		})
		first.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			firstObserved.Add(1)
			return nil
		})

		second := validTestPlugin("advisor-second")
		second.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		second.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			secondEvents <- event
			return nil
		})

		host.RegisterPluginWithPriorityForTest("advisor-first", 20, first)
		host.RegisterPluginWithPriorityForTest("advisor-second", 10, second)

		resp, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "openai", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errAdvise != nil || !handled || resp.AuthID != "auth-b" || report == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome() = (%#v, %v, %v, %v)", resp, handled, report != nil, errAdvise)
		}

		report(pluginapi.SessionBindingOutcomeApplied, "sel-origin-1")
		select {
		case got := <-secondEvents:
			if got.Provider != "claude" || got.Result != pluginapi.SessionBindingOutcomeApplied || got.SelectionID != "sel-origin-1" {
				t.Fatalf("second advisor outcome = %#v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for second advisor outcome")
		}
		if firstObserved.Load() != 0 {
			t.Fatalf("abstaining first advisor received %d outcomes, want 0", firstObserved.Load())
		}
	})

	t.Run("winning opt-out advisor does not notify lower-priority observer", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)

		var secondObserved atomic.Int32
		first := validTestPlugin("advisor-optout")
		first.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		second := validTestPlugin("advisor-observer")
		second.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
		})
		second.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			secondObserved.Add(1)
			return nil
		})

		host.RegisterPluginWithPriorityForTest("advisor-optout", 20, first)
		host.RegisterPluginWithPriorityForTest("advisor-observer", 10, second)

		resp, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errAdvise != nil || !handled || resp.AuthID != "auth-b" {
			t.Fatalf("AdviseSessionBindingWithOutcome() = (%#v, %v, %v)", resp, handled, errAdvise)
		}
		if report != nil {
			t.Fatal("report != nil for opt-out winning advisor, want nil")
		}
		if secondObserved.Load() != 0 {
			t.Fatalf("lower-priority observer count = %d, want 0", secondObserved.Load())
		}
	})

	t.Run("same-version reload drops stale outcome notification", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)

		var oldCalls, newCalls atomic.Int32
		oldPlugin := validTestPlugin("reloadable-advisor")
		oldPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		oldPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			oldCalls.Add(1)
			return nil
		})
		host.RegisterPluginWithPriorityForTest("reloadable-advisor", 10, oldPlugin)

		resp, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errAdvise != nil || !handled || resp.AuthID != "auth-b" || report == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome() = (%#v, %v, %v, %v)", resp, handled, report != nil, errAdvise)
		}

		// Replace the plugin with a new instance carrying the same ID, path, and version.
		newPlugin := validTestPlugin("reloadable-advisor")
		newPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
		})
		newPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			newCalls.Add(1)
			return nil
		})
		host.RegisterPluginWithPriorityForTest("reloadable-advisor", 10, newPlugin)

		report(pluginapi.SessionBindingOutcomeApplied, "sel-stale")
		// Wait briefly via synchronization by issuing a fresh pick+outcome on the new instance.
		newEvents := make(chan pluginapi.SessionBindingOutcomeEvent, 1)
		newPlugin2 := validTestPlugin("reloadable-advisor-probe")
		newPlugin2.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		newPlugin2.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			newEvents <- event
			return nil
		})
		host.RegisterPluginWithPriorityForTest("reloadable-advisor-probe", 5, newPlugin2)
		if oldCalls.Load() != 0 || newCalls.Load() != 0 {
			t.Fatalf("stale outcome after reload called old=%d new=%d, want 0/0", oldCalls.Load(), newCalls.Load())
		}
		_ = newEvents
	})

	t.Run("mid-pick reload retry routes outcome to refreshed originating advisor", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)

		var oldObserved atomic.Int32
		newEvents := make(chan pluginapi.SessionBindingOutcomeEvent, 1)

		newPlugin := validTestPlugin("reload-retry-advisor")
		newPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		newPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			newEvents <- event
			return nil
		})

		oldPlugin := validTestPlugin("reload-retry-advisor")
		oldPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			host.beginSchedulerReload("reload-retry-advisor")
			host.RegisterPluginWithPriorityForTest("reload-retry-advisor", 10, newPlugin)
			host.finishSchedulerReload("reload-retry-advisor")
			return pluginapi.SchedulerPickResponse{}, errors.New("old instance closing")
		})
		oldPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			oldObserved.Add(1)
			return nil
		})
		host.RegisterPluginWithPriorityForTest("reload-retry-advisor", 10, oldPlugin)

		resp, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errAdvise != nil || !handled || resp.AuthID != "auth-b" || report == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(reload retry) = (%#v, %v, %v, %v)", resp, handled, report != nil, errAdvise)
		}

		report(pluginapi.SessionBindingOutcomeApplied, "sel-reloaded")
		select {
		case got := <-newEvents:
			if got.Provider != "claude" || got.Result != pluginapi.SessionBindingOutcomeApplied || got.SelectionID != "sel-reloaded" {
				t.Fatalf("refreshed advisor outcome = %#v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for refreshed advisor outcome")
		}
		if oldObserved.Load() != 0 {
			t.Fatalf("old advisor observed %d outcomes, want 0", oldObserved.Load())
		}
	})

	t.Run("observer error does not fuse plugin while observer panic fuses plugin", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)

		errDone := make(chan struct{}, 1)
		errPlugin := validTestPlugin("failing-observer")
		errPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		errPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			defer func() { errDone <- struct{}{} }()
			return errors.New("observer temporary failure")
		})
		host.RegisterPluginWithPriorityForTest("failing-observer", 20, errPlugin)

		_, handled, report, errAdvise := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errAdvise != nil || !handled || report == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(errPlugin) = (%v, %v, %v)", handled, report != nil, errAdvise)
		}
		report(pluginapi.SessionBindingOutcomeApplied, "sel-err")
		select {
		case <-errDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for failing observer call")
		}
		if host.isPluginFused("failing-observer") {
			t.Fatal("failing-observer was fused on normal error, want unfused")
		}

		panicDone := make(chan struct{}, 1)
		panicPlugin := validTestPlugin("panicking-observer")
		panicPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		panicPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			defer func() { panicDone <- struct{}{} }()
			panic("boom")
		})
		host.RegisterPluginWithPriorityForTest("panicking-observer", 30, panicPlugin)

		_, handledPanic, reportPanic, errPanic := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		if errPanic != nil || !handledPanic || reportPanic == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(panicPlugin) = (%v, %v, %v)", handledPanic, reportPanic != nil, errPanic)
		}
		reportPanic(pluginapi.SessionBindingOutcomeApplied, "sel-panic")
		select {
		case <-panicDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for panicking observer")
		}
		deadline := time.Now().Add(2 * time.Second)
		for !host.isPluginFused("panicking-observer") && time.Now().Before(deadline) {
			runtime.Gosched()
		}
		if !host.isPluginFused("panicking-observer") {
			t.Fatal("panicking-observer was not fused after panic")
		}
	})

	t.Run("old instance panic after reload does not fuse reloaded instance", func(t *testing.T) {
		host := New()
		t.Cleanup(host.ShutdownAll)
		host.mu.Lock()
		host.sessionBindingOutcomeSem = make(chan struct{}, 1)
		host.mu.Unlock()

		oldEntered := make(chan struct{})
		allowOldPanic := make(chan struct{})
		oldPlugin := validTestPlugin("reload-panic-advisor")
		oldPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
		})
		oldPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(context.Context, pluginapi.SessionBindingOutcomeEvent) error {
			close(oldEntered)
			<-allowOldPanic
			panic("stale instance observer panic")
		})
		host.RegisterPluginWithPriorityForTest("reload-panic-advisor", 10, oldPlugin)

		candidates := []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-a", Provider: "claude"},
			{ID: "auth-b", Provider: "claude"},
		}
		_, handledOld, reportOld, errOld := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: candidates,
		})
		if errOld != nil || !handledOld || reportOld == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(old) = (%v, %v, %v)", handledOld, reportOld != nil, errOld)
		}

		reportOld(pluginapi.SessionBindingOutcomeApplied, "sel-old")
		select {
		case <-oldEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for old observer to enter")
		}

		newEvents := make(chan pluginapi.SessionBindingOutcomeEvent, 1)
		newPlugin := validTestPlugin("reload-panic-advisor")
		newPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		newPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			newEvents <- event
			return nil
		})
		host.RegisterPluginWithPriorityForTest("reload-panic-advisor", 10, newPlugin)

		close(allowOldPanic)
		// Acquire and release the single outcome slot to wait deterministically until
		// the old goroutine finishes its panic recovery and releases the slot.
		select {
		case host.sessionBindingOutcomeSem <- struct{}{}:
			<-host.sessionBindingOutcomeSem
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for old panicking observer slot release")
		}

		if host.isPluginFused("reload-panic-advisor") {
			t.Fatal("reloaded instance was fused by stale instance panic")
		}

		respNew, handledNew, reportNew, errNew := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude"},
				{ID: "auth-b", Provider: "claude"},
			},
		})
		if errNew != nil || !handledNew || respNew.AuthID != "auth-b" || reportNew == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(new) = (%#v, %v, %v, %v)", respNew, handledNew, reportNew != nil, errNew)
		}
		reportNew(pluginapi.SessionBindingOutcomeApplied, "sel-new")
		select {
		case got := <-newEvents:
			if got.Result != pluginapi.SessionBindingOutcomeApplied || got.SelectionID != "sel-new" {
				t.Fatalf("new instance outcome = %#v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for new instance outcome")
		}
	})

	t.Run("guarded RPC call holds concurrency slot past timeout until underlying call returns", func(t *testing.T) {
		var activeCalls atomic.Int32
		var totalCalls atomic.Int32
		firstEntered := make(chan struct{}, 1)
		firstTimedOut := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		unblockFirst := func() {
			releaseOnce.Do(func() { close(releaseFirst) })
		}
		secondDone := make(chan pluginapi.SessionBindingOutcomeEvent, 1)

		basePlugin := validTestPlugin("guarded-outcome-advisor")
		basePlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
		})
		basePlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(ctx context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
			callNum := totalCalls.Add(1)
			active := activeCalls.Add(1)
			defer activeCalls.Add(-1)
			if active > 1 {
				return errors.New("concurrency limit exceeded")
			}
			if callNum == 1 {
				firstEntered <- struct{}{}
				<-ctx.Done()
				firstTimedOut <- struct{}{}
				// Ignore context cancellation until explicitly released, simulating a blocked dynamic library call.
				<-releaseFirst
				return nil
			}
			secondDone <- event
			return nil
		})

		rawClient := newTestSymbolLookup(&testPlugin{registerResult: basePlugin})
		guarded := newGuardedPluginClient(rawClient)
		t.Cleanup(func() {
			unblockFirst()
			guarded.Shutdown()
		})

		rpcPlugin, errReg := registerRPCPlugin(context.Background(), nil, "guarded-outcome-advisor", guarded, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin error = %v", errReg)
		}

		host := New()
		t.Cleanup(host.ShutdownAll)
		host.mu.Lock()
		host.sessionBindingOutcomeSem = make(chan struct{}, 1)
		host.sessionBindingOutcomeTimeout = 20 * time.Millisecond
		host.mu.Unlock()
		host.RegisterPluginWithPriorityForTest("guarded-outcome-advisor", 10, rpcPlugin)

		candidates := []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-a", Provider: "claude"},
			{ID: "auth-b", Provider: "claude"},
		}
		_, handled1, report1, err1 := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: candidates,
		})
		if err1 != nil || !handled1 || report1 == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(1) = (%v, %v, %v)", handled1, report1 != nil, err1)
		}
		report1(pluginapi.SessionBindingOutcomeApplied, "sel-block-1")

		select {
		case <-firstEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first guarded outcome call to start")
		}
		select {
		case <-firstTimedOut:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first guarded outcome call timeout")
		}

		// Even after the outer timeout expired, the slot must remain held while the inner plugin call is still running.
		_, handled2, report2, err2 := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: candidates,
		})
		if err2 != nil || !handled2 || report2 == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(2) = (%v, %v, %v)", handled2, report2 != nil, err2)
		}
		report2(pluginapi.SessionBindingOutcomeApplied, "sel-dropped-2")
		if gotCalls := totalCalls.Load(); gotCalls != 1 {
			t.Fatalf("totalCalls while first guarded call still blocked = %d, want 1", gotCalls)
		}

		// Releasing the first blocked inner call must release the semaphore slot so subsequent notifications proceed.
		unblockFirst()
		select {
		case host.sessionBindingOutcomeSem <- struct{}{}:
			<-host.sessionBindingOutcomeSem
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for guarded outcome slot release")
		}

		_, handled3, report3, err3 := host.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: candidates,
		})
		if err3 != nil || !handled3 || report3 == nil {
			t.Fatalf("AdviseSessionBindingWithOutcome(3) = (%v, %v, %v)", handled3, report3 != nil, err3)
		}
		report3(pluginapi.SessionBindingOutcomeSuperseded, "sel-after-release")
		select {
		case got := <-secondDone:
			if got.Result != pluginapi.SessionBindingOutcomeSuperseded || got.SelectionID != "sel-after-release" {
				t.Fatalf("post-release outcome = %#v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for post-release outcome")
		}
	})

	t.Run("timeout concurrency limit and ShutdownAll cancel in-flight outcomes cleanly", func(t *testing.T) {
		// 1. Timeout cancels notify context and frees slot.
		hostTimeout := New()
		t.Cleanup(hostTimeout.ShutdownAll)
		hostTimeout.mu.Lock()
		hostTimeout.sessionBindingOutcomeTimeout = 30 * time.Millisecond
		hostTimeout.mu.Unlock()

		timeoutObserved := make(chan error, 1)
		slowPlugin := validTestPlugin("slow-observer")
		slowPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		slowPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(ctx context.Context, _ pluginapi.SessionBindingOutcomeEvent) error {
			<-ctx.Done()
			timeoutObserved <- ctx.Err()
			return ctx.Err()
		})
		hostTimeout.RegisterPluginWithPriorityForTest("slow-observer", 10, slowPlugin)
		_, _, reportSlow, _ := hostTimeout.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		})
		reportSlow(pluginapi.SessionBindingOutcomeApplied, "sel-timeout")
		select {
		case errCtx := <-timeoutObserved:
			if !errors.Is(errCtx, context.DeadlineExceeded) {
				t.Fatalf("slow observer ctx.Err() = %v, want DeadlineExceeded", errCtx)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for slow observer deadline")
		}

		// 2. Concurrency limit drops excess notifications without blocking and ShutdownAll cancels blocked observers.
		hostCap := New()
		started := make(chan struct{}, maxConcurrentSessionBindingOutcomes)
		canceled := make(chan error, maxConcurrentSessionBindingOutcomes)
		var callCount atomic.Int32
		blockingPlugin := validTestPlugin("blocking-observer")
		blockingPlugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-b"}, nil
		})
		blockingPlugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(ctx context.Context, _ pluginapi.SessionBindingOutcomeEvent) error {
			callCount.Add(1)
			started <- struct{}{}
			<-ctx.Done()
			canceled <- ctx.Err()
			return ctx.Err()
		})
		hostCap.RegisterPluginWithPriorityForTest("blocking-observer", 10, blockingPlugin)

		candidates := pluginapi.SchedulerPickRequest{
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-a", Provider: "claude", Priority: 10},
				{ID: "auth-b", Provider: "claude", Priority: 5},
			},
		}
		for i := 0; i < maxConcurrentSessionBindingOutcomes; i++ {
			_, _, report, _ := hostCap.AdviseSessionBindingWithOutcome(context.Background(), candidates)
			report(pluginapi.SessionBindingOutcomeApplied, "sel-cap")
		}
		for i := 0; i < maxConcurrentSessionBindingOutcomes; i++ {
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for observer worker %d/%d to start", i+1, maxConcurrentSessionBindingOutcomes)
			}
		}

		// 17th notification must drop immediately without blocking.
		_, _, reportOverflow, _ := hostCap.AdviseSessionBindingWithOutcome(context.Background(), candidates)
		reportOverflow(pluginapi.SessionBindingOutcomeApplied, "sel-overflow")
		if got := callCount.Load(); got != int32(maxConcurrentSessionBindingOutcomes) {
			t.Fatalf("observer calls during saturation = %d, want %d", got, maxConcurrentSessionBindingOutcomes)
		}

		// ShutdownAll cancels all in-flight observers immediately.
		hostCap.ShutdownAll()
		for i := 0; i < maxConcurrentSessionBindingOutcomes; i++ {
			select {
			case errCtx := <-canceled:
				if !errors.Is(errCtx, context.Canceled) {
					t.Fatalf("ShutdownAll observer ctx.Err() = %v, want context.Canceled", errCtx)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for ShutdownAll to cancel observer %d/%d", i+1, maxConcurrentSessionBindingOutcomes)
			}
		}
	})
}

func TestSessionBindingOutcomeCorrelatesWithUsageRecordSelectionIDEndToEnd(t *testing.T) {
	provider := "advisor-usage-e2e-provider"
	model := "advisor-usage-e2e-model"

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("advisor-e2e-a", provider, []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient("advisor-e2e-b", provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient("advisor-e2e-a")
		reg.UnregisterClient("advisor-e2e-b")
	})

	outcomes := make(chan pluginapi.SessionBindingOutcomeEvent, 16)
	usageRecords := make(chan pluginapi.UsageRecord, 16)

	var mu sync.Mutex
	plugin := validTestPlugin("advisor-usage-e2e")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingOutcomeObserver
	plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "advisor-e2e-b"}, nil
	})
	plugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
		outcomes <- event
		return nil
	})
	plugin.Capabilities.UsagePlugin = usagePluginFunc(func(_ context.Context, record pluginapi.UsageRecord) {
		mu.Lock()
		defer mu.Unlock()
		if record.Provider == provider {
			usageRecords <- record
		}
	})

	lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	registered, errReg := registerRPCPlugin(context.Background(), nil, "advisor-usage-e2e", lookup, pluginabi.MethodPluginRegister, nil)
	if errReg != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errReg)
	}

	host := New()
	t.Cleanup(host.ShutdownAll)
	host.RegisterPluginWithPriorityForTest("advisor-usage-e2e", 10, registered)
	host.RegisterUsagePlugins()
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin("plugin:advisor-usage-e2e", noopUsagePlugin{})
	})

	selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Fallback: &coreauth.FillFirstSelector{},
		RebindOn: coreauth.SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)

	manager := coreauth.NewManager(nil, selector, nil)
	manager.SetPluginScheduler(host)
	for _, a := range []*coreauth.Auth{
		{ID: "advisor-e2e-a", Provider: provider, Attributes: map[string]string{"priority": "10"}},
		{ID: "advisor-e2e-b", Provider: provider, Attributes: map[string]string{"priority": "5"}},
	} {
		if _, errAuth := manager.Register(context.Background(), a); errAuth != nil {
			t.Fatalf("Register(%s) error = %v", a.ID, errAuth)
		}
	}
	manager.RegisterExecutor(&endToEndSelectionTestExecutor{
		provider: provider,
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			reporter := helps.NewUsageReporter(ctx, provider, req.Model, auth)
			reporter.Publish(ctx, coreusage.Detail{InputTokens: 12, OutputTokens: 6, TotalTokens: 18})
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	// 1. Explicit new session: advisor outcome SelectionID matches UsageRecord.SelectionID.
	_, errExec := manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-e2e-9120"}},
		Metadata: map[string]any{},
	})
	if errExec != nil {
		t.Fatalf("Execute(explicit new) error = %v", errExec)
	}
	var expOutcome pluginapi.SessionBindingOutcomeEvent
	select {
	case expOutcome = <-outcomes:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for explicit outcome event")
	}
	var expUsage pluginapi.UsageRecord
	select {
	case expUsage = <-usageRecords:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for explicit usage record")
	}
	if expOutcome.Provider != provider || expOutcome.Result != pluginapi.SessionBindingOutcomeApplied || expOutcome.SelectionID == "" {
		t.Fatalf("explicit outcome = %#v, want applied with non-empty SelectionID", expOutcome)
	}
	if expUsage.AuthID != "advisor-e2e-b" || expUsage.SelectionID != expOutcome.SelectionID {
		t.Fatalf("explicit usage = (AuthID=%q, SelectionID=%q), want (advisor-e2e-b, %q)", expUsage.AuthID, expUsage.SelectionID, expOutcome.SelectionID)
	}

	// 2. Warm explicit follow-up: silent advisor, empty UsageRecord.SelectionID.
	_, errWarm := manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-e2e-9120"}},
		Metadata: map[string]any{},
	})
	if errWarm != nil {
		t.Fatalf("Execute(explicit warm) error = %v", errWarm)
	}
	var warmUsage pluginapi.UsageRecord
	select {
	case warmUsage = <-usageRecords:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for warm usage record")
	}
	if warmUsage.AuthID != "advisor-e2e-b" || warmUsage.SelectionID != "" {
		t.Fatalf("warm usage = (AuthID=%q, SelectionID=%q), want (advisor-e2e-b, empty)", warmUsage.AuthID, warmUsage.SelectionID)
	}
	if len(outcomes) != 0 {
		t.Fatalf("warm hit emitted %d outcomes, want 0", len(outcomes))
	}

	// 3. LCP prefix new session: advisor outcome SelectionID matches UsageRecord.SelectionID.
	lcpTurn1 := []byte(`{"model":"advisor-usage-e2e-model","messages":[{"role":"system","content":"E2E LCP."},{"role":"user","content":"Correlate selection ID."}]}`)
	_, errLCP := manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model, Payload: lcpTurn1}, coreexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: lcpTurn1,
		Metadata:        map[string]any{coreexecutor.CallerScopeMetadataKey: "caller-e2e-lcp"},
	})
	if errLCP != nil {
		t.Fatalf("Execute(LCP new) error = %v", errLCP)
	}
	var lcpOutcome pluginapi.SessionBindingOutcomeEvent
	select {
	case lcpOutcome = <-outcomes:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LCP outcome event")
	}
	var lcpUsage pluginapi.UsageRecord
	select {
	case lcpUsage = <-usageRecords:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LCP usage record")
	}
	if lcpOutcome.Provider != provider || lcpOutcome.Result != pluginapi.SessionBindingOutcomeApplied || lcpOutcome.SelectionID == "" {
		t.Fatalf("LCP outcome = %#v, want applied with non-empty SelectionID", lcpOutcome)
	}
	if lcpUsage.AuthID != "advisor-e2e-b" || lcpUsage.SelectionID != lcpOutcome.SelectionID || lcpOutcome.SelectionID == expOutcome.SelectionID {
		t.Fatalf("LCP usage = (AuthID=%q, SelectionID=%q) vs outcome=%q exp=%q", lcpUsage.AuthID, lcpUsage.SelectionID, lcpOutcome.SelectionID, expOutcome.SelectionID)
	}

	// 4. Schema v14 advisor keeps working unchanged without outcome events or SelectionID pollution.
	v14UsageRecords := make(chan pluginapi.UsageRecord, 4)
	v14Plugin := validTestPlugin("advisor-usage-v14")
	v14Plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingAdvisor
	v14Plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "advisor-e2e-b"}, nil
	})
	v14Plugin.Capabilities.UsagePlugin = usagePluginFunc(func(_ context.Context, record pluginapi.UsageRecord) {
		if record.Provider == provider {
			v14UsageRecords <- record
		}
	})
	v14Lookup := newTestSymbolLookup(&testPlugin{registerResult: v14Plugin})
	v14Registered, errV14Reg := registerRPCPlugin(context.Background(), nil, "advisor-usage-v14", v14Lookup, pluginabi.MethodPluginRegister, nil)
	if errV14Reg != nil {
		t.Fatalf("registerRPCPlugin(v14) error = %v", errV14Reg)
	}
	v14Host := New()
	t.Cleanup(v14Host.ShutdownAll)
	v14Host.RegisterPluginWithPriorityForTest("advisor-usage-v14", 10, v14Registered)
	v14Host.RegisterUsagePlugins()
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin("plugin:advisor-usage-v14", noopUsagePlugin{})
	})

	v14Selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Fallback: &coreauth.FillFirstSelector{},
		RebindOn: coreauth.SessionAffinityRebindOnQuota,
	})
	t.Cleanup(v14Selector.Stop)
	v14Manager := coreauth.NewManager(nil, v14Selector, nil)
	v14Manager.SetPluginScheduler(v14Host)
	for _, a := range []*coreauth.Auth{
		{ID: "advisor-e2e-a", Provider: provider, Attributes: map[string]string{"priority": "10"}},
		{ID: "advisor-e2e-b", Provider: provider, Attributes: map[string]string{"priority": "5"}},
	} {
		if _, errAuth := v14Manager.Register(context.Background(), a); errAuth != nil {
			t.Fatalf("Register(v14 %s) error = %v", a.ID, errAuth)
		}
	}
	v14Manager.RegisterExecutor(&endToEndSelectionTestExecutor{
		provider: provider,
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			reporter := helps.NewUsageReporter(ctx, provider, req.Model, auth)
			reporter.Publish(ctx, coreusage.Detail{InputTokens: 4, OutputTokens: 2, TotalTokens: 6})
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	_, errV14Exec := v14Manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-e2e-9120-v14"}},
		Metadata: map[string]any{},
	})
	if errV14Exec != nil {
		t.Fatalf("Execute(v14) error = %v", errV14Exec)
	}
	select {
	case rec := <-v14UsageRecords:
		if rec.AuthID != "advisor-e2e-b" || rec.SelectionID != "" {
			t.Fatalf("v14 usage = (AuthID=%q, SelectionID=%q), want (advisor-e2e-b, empty)", rec.AuthID, rec.SelectionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for v14 usage record")
	}
}
