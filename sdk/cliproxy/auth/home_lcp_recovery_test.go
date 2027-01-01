package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type recoveryDispatcher struct {
	homeVertexDispatchStub
	pins     []string
	reject   string
	authID   string
	provider string
}

func (d *recoveryDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pin string) ([]byte, error) {
	d.pins = append(d.pins, pin)
	if d.reject != "" {
		return json.Marshal(map[string]any{"error": map[string]any{"type": d.reject, "message": "denied"}})
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: d.authID, Provider: d.provider, Status: StatusActive}})
}

func TestHomeLCPExpiredRouteRecovery(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &recoveryDispatcher{authID: "cred-a", provider: "codex"}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	executions := 0
	manager.RegisterExecutor(&homeCaptureExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, onExecute: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		executions++
		return cliproxyexecutor.Response{Payload: []byte("{}")}, nil
	}})
	turn := func(n int) error {
		_, err := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{Model: "gpt-5", Payload: buildClaudeTurnPayload(n)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Headers: http.Header{"Authorization": {"Bearer test-caller"}}})
		return err
	}
	for n := 1; n <= 2; n++ {
		if err := turn(n); err != nil {
			t.Fatal(err)
		}
	}
	cache := &manager.homeSessionAliases
	cache.mu.Lock()
	var key string
	for k, e := range cache.groups {
		if e.lcpRouteVersion != 0 {
			key = k
			e.expiresAt = time.Now().Add(-time.Minute)
			cache.groups[k] = e
		}
	}
	cache.mu.Unlock()
	if key == "" {
		t.Fatal("missing initial verified route")
	}
	dispatcher.pins = nil
	dispatcher.reject = "credential_concurrency_exceeded"
	var busy *HomeConcurrencyBusyError
	if err := turn(3); !errors.As(err, &busy) || busy.StatusCode() != 429 {
		t.Fatalf("expected Home concurrency 429, got %v", err)
	}
	if executions != 2 || !slices.Equal(dispatcher.pins, []string{"cred-a"}) {
		t.Fatalf("guard bypass or replay: %v, %d", dispatcher.pins, executions)
	}
	dispatcher.reject = "auth_unavailable"
	if err := turn(3); err == nil || !slices.Equal(dispatcher.pins, []string{"cred-a", "cred-a"}) {
		t.Fatalf("unexpected unpinned retry: %v, %v", err, dispatcher.pins)
	}
	dispatcher.reject = ""
	dispatcher.authID = "cred-b"
	if err := turn(3); err == nil || executions != 2 {
		t.Fatalf("wrong credential accepted: %v", err)
	}
	dispatcher.authID = "cred-a"
	dispatcher.provider = "antigravity"
	if err := turn(3); err == nil || executions != 2 {
		t.Fatalf("unverified grant accepted: %v", err)
	}
	dispatcher.provider = "codex"
	if err := turn(3); err != nil {
		t.Fatal(err)
	}
	if route, ok := cache.peekEntry(time.Now(), key); !ok || route.authID != "cred-a" || route.provider != canonicalLCPProvider("codex") || executions != 3 {
		t.Fatalf("route not restored: %v, %d", ok, executions)
	}
}

func TestHomeLCPRouteRenewal(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Unix(100, 0)
	version, ok := cache.claimLCPRoute("bound", "openai", "cred-a", "", time.Hour, now)
	if !ok {
		t.Fatal("claim failed")
	}
	cache.matchLCPRoute("bound", "cred-a", time.Hour, now.Add(45*time.Minute))
	route, ok := cache.peekEntry(now.Add(70*time.Minute), "bound")
	if !ok || route.lcpRouteVersion != version {
		t.Fatal("route lost or version changed on match")
	}
	cache.matchLCPRoute("bound", "cred-b", time.Hour, now.Add(75*time.Minute))
	if _, ok := cache.matchLCPRoute("bound", "cred-a", time.Hour, now.Add(106*time.Minute)); ok {
		t.Fatal("mismatch renewed or expired route reused")
	}
}
