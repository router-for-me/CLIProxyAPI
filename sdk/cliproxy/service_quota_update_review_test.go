package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestServicePriorityUpdateRetainsNativeQuotaScopes(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector coreauth.Selector = &coreauth.EarliestResetSelector{}
			if affinity {
				wrapped := coreauth.NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := coreauth.NewManager(nil, selector, nil)
			cfg := &config.Config{}
			cfg.Claude.ModelLevelCooling = true
			for _, key := range []string{"a-key", "b-key"} {
				cfg.ClaudeKey = append(cfg.ClaudeKey, config.ClaudeKey{APIKey: key, Models: []config.ClaudeModel{{Name: "claude-opus-4-6", Alias: "public"}, {Name: "claude-sonnet-4-6", Alias: "public(low)"}}})
			}
			m.SetConfig(cfg)
			m.RegisterExecutor(mockBatchTestExecutor{provider: "claude"})
			service := &Service{cfg: cfg, coreManager: m}
			a := &coreauth.Auth{ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "a-key"}}
			registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: "public"}, {ID: "public(low)"}, {ID: "claude-opus-4-6"}, {ID: "claude-sonnet-4-6"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			if _, err := m.Register(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			record := func(route, status, used string) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {status}, "Anthropic-Ratelimit-Unified-5h-Utilization": {used}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}})
				m.MarkResult(ctx, coreauth.Result{AuthID: a.ID, Provider: "claude", Model: route, RouteModel: route, Success: true})
			}
			record("public(low)", "rejected", "1")
			record("public", "allowed", "0.2")
			before, _ := m.GetByID(a.ID)
			if m.IsAuthAvailableForModel(before, "public(low)", time.Now()) {
				t.Fatal("fixture did not exhaust exact route")
			}
			incoming := &coreauth.Auth{ID: a.ID, Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "a-key", "priority": "9"}}
			updated := service.updateCoreAuthForModelRegistration(context.Background(), before, incoming)
			if updated == nil || updated.CredentialVersion != before.CredentialVersion || updated.Attributes["priority"] != "9" {
				t.Fatal("same-credential priority update did not apply")
			}
			if m.IsAuthAvailableForModel(updated, "public(low)", time.Now()) {
				t.Fatal("priority update erased exhausted native upstream quota")
			}
			if !m.IsAuthAvailableForModel(updated, "public", time.Now()) {
				t.Fatal("priority update blocked healthy plain route")
			}
			if _, err := m.SelectAuth(context.Background(), "claude", "public(low)", cliproxyexecutor.Options{}); err == nil {
				t.Fatal("exhausted route selectable after update")
			}
			replacement := &coreauth.Auth{ID: a.ID, Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "b-key", "priority": "10"}}
			replaced := service.updateCoreAuthForModelRegistration(context.Background(), updated, replacement)
			if replaced == nil || replaced.CredentialVersion <= updated.CredentialVersion {
				t.Fatal("replacement did not change credential version")
			}
			if !m.IsAuthAvailableForModel(replaced, "public(low)", time.Now()) {
				t.Fatal("replacement inherited previous key's retained quota scope")
			}
		})
	}
}
