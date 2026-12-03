package auth

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAuthSelectionModelProtocols(t *testing.T) {
	const native = "gpt-6-luna-decisions"
	const chat = "gpt-6-luna"
	const alias = "shared-decisions-alias"
	entries := []copilot.Model{
		{ID: native, Endpoints: []string{copilot.Decisions}},
		{ID: chat, Endpoints: []string{copilot.Decisions}},
	}
	now := time.Now()
	active := copilot.NewCatalog(entries, now)
	expired := copilot.NewCatalog(entries, now.Add(-copilot.CatalogMaxAge))
	for _, tc := range []struct {
		name, provider, source string
		catalog                *copilot.Catalog
		declared               bool
		wantOrdinary           bool
		wantDecisions          bool
	}{
		{name: "chat only", provider: "other", source: native, wantOrdinary: true},
		{name: "both protocols", provider: "other", source: native, declared: true, wantOrdinary: true, wantDecisions: true},
		{name: "dedicated catalog route", provider: copilot.Provider, source: native, catalog: active, declared: true, wantDecisions: true},
		{name: "discovered endpoint on a chat model", provider: copilot.Provider, source: chat, catalog: active, declared: true, wantDecisions: true},
		{name: "legacy source only", provider: copilot.Provider, source: native, catalog: active, wantDecisions: true},
		{name: "expired grant with stale registration", provider: copilot.Provider, source: native, catalog: expired, declared: true},
		{name: "revoked grant with stale registration", provider: copilot.Provider, source: native, catalog: copilot.UnavailableCatalog, declared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &Auth{ID: t.Name(), Provider: tc.provider, CopilotCatalog: tc.catalog}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{
				ID: alias, SourceModelID: tc.provider + "/" + tc.source, SupportsDecisions: tc.declared,
			}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if got := (authSelectionEligibility{}).allows(auth, alias); got != tc.wantOrdinary {
				t.Errorf("ordinary request allowed = %t, want %t", got, tc.wantOrdinary)
			}
			if got := (authSelectionEligibility{decisions: true}).allows(auth, alias); got != tc.wantDecisions {
				t.Errorf("Decisions request allowed = %t, want %t", got, tc.wantDecisions)
			}
		})
	}
}

type routePlanningTestExecutor struct {
	afterAuthTestExecutor
	routeErr error
	planned  []string
}

func (e *routePlanningTestExecutor) PlanRequestRoute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options, _ bool) (cliproxyexecutor.Options, error) {
	e.planned = append(e.planned, auth.ID)
	if auth.ID == "cred-a" {
		return opts, e.routeErr
	}
	return opts, nil
}

func TestRoutePlanningFailureBoundary(t *testing.T) {
	for _, homeMode := range []bool{false, true} {
		for _, mode := range []string{"execute", "count", "stream"} {
			for _, tc := range []struct {
				name     string
				err      error
				failover bool
			}{
				{"quota", copilot.HTTPError{Code: http.StatusTooManyRequests}, true},
				{"validation", copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "invalid request"}, false},
				{"invalid-plan", copilot.FusionPlanError{Detail: "invalid plan"}, false},
			} {
				t.Run(fmt.Sprintf("home=%t/%s/%s", homeMode, mode, tc.name), func(t *testing.T) {
					provider := "route-planning-test"
					if homeMode {
						provider = "home-retry-contract"
					}
					model := t.Name()
					executor := &routePlanningTestExecutor{afterAuthTestExecutor: afterAuthTestExecutor{id: provider}, routeErr: tc.err}
					hook := &recordingResultHook{}
					manager := NewManager(nil, &FillFirstSelector{}, hook)
					manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: homeMode}})
					manager.SetRetryConfig(4, 0, 0)
					manager.RegisterExecutor(executor)
					if homeMode {
						manager.PublishHomeDispatch(&retryContractHomeDispatcher{authIDs: []string{"cred-a", "cred-b"}}, executionregistry.New(), 1)
					} else {
						for _, id := range []string{"cred-a", "cred-b"} {
							registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
							t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
							if _, errReg := manager.Register(t.Context(), &Auth{ID: id, Provider: provider, Status: StatusActive}); errReg != nil {
								t.Fatal(errReg)
							}
						}
					}
					var intercepted int
					opts := cliproxyexecutor.Options{RequestAfterAuthInterceptor: func(context.Context, cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
						intercepted++
						return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
					}}
					_, errInvoke := invokeAfterAuthMode(manager, provider, model, mode, opts)
					if tc.failover {
						if errInvoke != nil || !slices.Equal(executor.planned, []string{"cred-a", "cred-b"}) || !slices.Equal(executor.Calls(), []string{"cred-b"}) || intercepted != 1 {
							t.Fatalf("error=%v planned=%v executed=%v intercepted=%d", errInvoke, executor.planned, executor.Calls(), intercepted)
						}
						if !homeMode {
							results := hook.Results()
							if len(results) != 2 || results[0].Success || !results[0].CredentialScope || !results[1].Success {
								t.Fatalf("credential failure was not recorded: %+v", results)
							}
						}
					} else if errInvoke == nil || statusCodeFromError(errInvoke) != statusCodeFromError(tc.err) || !slices.Equal(executor.planned, []string{"cred-a"}) || len(executor.Calls()) != 0 || intercepted != 0 || len(hook.Results()) != 0 {
						t.Fatalf("request fault triggered execution or cooldown: error=%v planned=%v executed=%v intercepted=%d results=%v", errInvoke, executor.planned, executor.Calls(), intercepted, hook.Results())
					}
				})
			}
		}
	}
}
