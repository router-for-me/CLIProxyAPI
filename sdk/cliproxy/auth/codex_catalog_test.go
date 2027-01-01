package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexCatalogPermissions(t *testing.T) {
	now := time.Now()
	catalog, err := ParseCodexCatalog([]byte(`{"models":[
		{"slug":"gpt-6-sol","available_access_programs":{"cyber":["standard","daybreak_blue"]}},
		{"slug":"gpt-6-luna","available_access_programs":{"cyber":["standard"],"daybreak_availability":"enrollment_required"}},
		{"slug":"gpt-6-cyber","visibility":"list","available_access_programs":{"cyber":["daybreak_red","daybreak_blue"]}},
		{"slug":"gpt-6-cyber","visibility":"list"},
		{"slug":"gpt-6.2-cyber","visibility":"hide"},
		{"slug":"gpt-5.6-cyber","available_access_programs":{"cyber":[],"daybreak_availability":"enrollment_required"}},
		{"slug":"gpt-daybreak-blue-latest"},
		{"slug":"unknown"}
	]}`), now)
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{Provider: "codex", CodexCatalog: catalog, Metadata: map[string]any{"access_token": "synthetic"}}
	if a.DaybreakBlueForModel("gpt-6-sol", now) {
		t.Fatal("Blue must start off")
	}
	a.Metadata["daybreak_blue"] = true
	if !slices.Equal(catalog.BlueModels(), []string{"gpt-6-sol"}) || !a.DaybreakBlueForModel("gpt-6-sol", now) || a.DaybreakBlueForModel("gpt-6-cyber", now) {
		t.Fatal("program selection did not match the directory")
	}
	plan := []*registry.ModelInfo{{ID: "gpt-6-sol"}, {ID: "gpt-6.2-cyber"}}
	if models := a.WithCodexCatalog(plan, now); len(models) != 2 || models[0].ID != "gpt-6-sol" || models[1].ID != "gpt-6-cyber" {
		t.Fatalf("unexpected model set: %+v", models)
	}
	expired := now.Add(CodexCatalogMaxAge)
	if a.DaybreakBlueForModel("gpt-6-sol", expired) || len(a.WithCodexCatalog(plan, expired)) != 1 {
		t.Fatal("expired permissions survived")
	}
	m := NewManager(nil, nil, nil)
	candidates := []string{"gpt-6-cyber(high)", "gpt-6.2-cyber", "gpt-6-sol"}
	if got := m.filterExecutionModels(a, "alias", candidates, false); !slices.Equal(got, []string{"gpt-6-cyber(high)", "gpt-6-sol"}) {
		t.Fatalf("wrong specialist routes: %v", got)
	}
	stale := *catalog
	stale.expires = now.Add(-time.Minute)
	a.CodexCatalog = &stale
	if got := m.filterExecutionModels(a, "alias", candidates, false); !slices.Equal(got, []string{"gpt-6-sol"}) {
		t.Fatalf("stale directory used before registry refresh: %v", got)
	}
	a.CodexCatalog = catalog
	a.Metadata["expired"] = now.Add(-time.Minute).Format(time.RFC3339)
	if a.DaybreakBlueForModel("gpt-6-sol", now) {
		t.Fatal("expired grant retained Blue eligibility")
	}
	delete(a.Metadata, "expired")
	a.Attributes = map[string]string{"api_key": "synthetic"}
	if a.CanDiscoverCodexModels(now) || a.DaybreakBlueForModel("gpt-6-sol", now) {
		t.Fatal("API key inherited OAuth access")
	}
	for _, invalid := range []string{`{}`, `{"models":null}`, `{"models":"wrong"}`, `[`} {
		if _, errParse := ParseCodexCatalog([]byte(invalid), now); errParse == nil {
			t.Fatal("accepted invalid catalog")
		}
	}
}

func TestCodexCatalogPluginRoutes(t *testing.T) {
	m := NewManager(nil, nil, nil)
	const model = "gpt-6-cyber"
	candidates := []string{model + "(high)"}
	a := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "synthetic"}}
	if got := m.filterExecutionModels(a, "alias", candidates, false); len(got) != 0 {
		t.Fatal("native credential without a catalog routed a specialist model")
	}
	for _, key := range []string{AttributePluginOwned, AttributePluginVirtual, "plugin_oauth_override"} {
		a.Attributes = map[string]string{key: "true"}
		if got := m.filterExecutionModels(a, "alias", candidates, false); !slices.Equal(got, candidates) {
			t.Errorf("%s: plugin route was filtered: %v", key, got)
		}
		if a.CodexOAuthCatalogEnabled() || a.UsesCodexCatalog(model, false) {
			t.Errorf("%s: plugin credential used native catalog discovery or validation", key)
		}
	}
}

func testCodexCatalog(t *testing.T, now time.Time) *CodexCatalog {
	t.Helper()
	catalog, err := ParseCodexCatalog([]byte(`{"models":[{"slug":"gpt-6-sol","available_access_programs":{"cyber":["daybreak_blue"]}},{"slug":"gpt-6-cyber","visibility":"list"}]}`), now)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

type bindingSessionRecorder struct {
	recordingSIWCExecutor
	closed []string
}

func (e *bindingSessionRecorder) CloseAuthExecutionSessions(id string) {
	e.closed = append(e.closed, id)
}

func TestCodexDaybreakBindingAdoptsLogin(t *testing.T) {
	m, a, path, _ := setupSIWCBinding(t, "auth.json")
	exec := &bindingSessionRecorder{recordingSIWCExecutor: recordingSIWCExecutor{id: "codex"}}
	m.RegisterExecutor(exec)
	catalog := testCodexCatalog(t, time.Now())
	if _, _, err := m.Modify(t.Context(), a.ID, a.RegistrationEpoch, func(current *Auth) error {
		current.CodexCatalog = catalog
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m.MarkResult(t.Context(), Result{AuthID: a.ID, Provider: "codex", AccessToken: "outer",
		Error: &Error{Code: "cyberPolicy", Message: "Daybreak Blue requires you to re-authenticate with a hardware key."}})
	for _, replaced := range []bool{false, true} {
		if replaced {
			disk := readBindingDisk(t, path)
			disk["access_token"], disk["refresh_token"] = "new", "new-refresh"
			if err := codex.WriteJSONFileAtomic(path, disk); err != nil {
				t.Fatal(err)
			}
		}
		got, err := m.BindCodexSIWC(t.Context(), a.ID, a.RegistrationEpoch, "account", bindingTokens("nested"))
		if err != nil || got.DaybreakKeyRequired == replaced || (got.ActiveCodexCatalog(time.Now()) == catalog) == replaced ||
			(replaced && !slices.Equal(exec.closed, []string{a.ID})) || (!replaced && len(exec.closed) != 0) {
			t.Fatalf("binding did not reconcile the outer grant, replaced=%v: %v", replaced, err)
		}
	}
}

func TestCodexCatalogSpecialistRetryAfterRefresh(t *testing.T) {
	for _, stream := range []bool{false, true} {
		m := NewManager(nil, nil, nil)
		exec := &unauthorizedRefreshExecutor{id: "codex", tokenInvalid: map[string]struct{}{"synthetic": {}}}
		m.RegisterExecutor(exec)
		const model = "gpt-6-cyber"
		a := registerIssue7734Auth(t, m, t.Name(), "codex", "synthetic", model)
		a.CodexCatalog = testCodexCatalog(t, time.Now())
		if _, err := m.Update(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		var err error
		req := cliproxyexecutor.Request{Model: model}
		if stream {
			_, err = m.ExecuteStream(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{Stream: true})
		} else {
			_, err = m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
		}
		if err == nil || !strings.Contains(err.Error(), "model access") || exec.RefreshCalls() != 1 || len(exec.ExecuteCalls())+len(exec.StreamCalls()) != 1 {
			t.Fatalf("stream=%t: refreshed specialist request replayed or refresh skipped: %v", stream, err)
		}
	}
}

func TestCodexCatalogVerifyInference(t *testing.T) {
	const model = "gpt-6-cyber"
	for _, scenario := range []string{"missing", "expired", "entitled", "refreshed", "revoked_before_fallback"} {
		t.Run(scenario, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			exec := &issue7737VerifyExecutor{id: "codex"}
			m.RegisterExecutor(exec)
			a := &Auth{ID: t.Name(), Provider: "codex", Metadata: map[string]any{"access_token": "synthetic", "refresh_token": "fixture"}}
			if scenario != "missing" {
				now := time.Now()
				if scenario == "expired" {
					now = now.Add(-CodexCatalogMaxAge)
				}
				a.CodexCatalog = testCodexCatalog(t, now)
			}
			registerCapabilityTestAuth(t, m, a)
			if scenario == "refreshed" || scenario == "revoked_before_fallback" {
				exec.onStream = func(ctx context.Context, current *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					if scenario == "refreshed" {
						return nil, &Error{HTTPStatus: 401, Message: "Your authentication token has been invalidated. Please try signing in again."}
					}
					_, _, err := m.Modify(ctx, current.ID, current.RegistrationEpoch, func(latest *Auth) error {
						latest.CodexCatalog = &CodexCatalog{}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
					return nil, &Error{HTTPStatus: http.StatusNotImplemented}
				}
				exec.onRefresh = func(_ context.Context, current *Auth) (*Auth, error) {
					current.Metadata["access_token"] = "replacement"
					return current, nil
				}
			}
			_, err := m.VerifyInference(t.Context(), a.ID, model)
			wantStream := 1
			if scenario == "missing" || scenario == "expired" {
				wantStream = 0
			}
			if int(exec.streamCalls.Load()) != wantStream || exec.executeCalls.Load() != 0 || (scenario == "refreshed" && exec.refreshCalls.Load() != 1) {
				t.Fatalf("unexpected submissions: streams=%d fallback=%d refresh=%d", exec.streamCalls.Load(), exec.executeCalls.Load(), exec.refreshCalls.Load())
			}
			if scenario == "entitled" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "model access") {
				t.Fatalf("expected missing model access, got %v", err)
			}
		})
	}
}

func TestCodexDaybreakHardwareKeyFields(t *testing.T) {
	const message = "Daybreak Blue requires you to re-authenticate with a hardware key."
	for _, tc := range []struct {
		name string
		err  *Error
		want bool
	}{
		{"plain", &Error{Code: "cyberPolicy", Message: message}, true},
		{"trailing_partial_field", &Error{Message: `{"error":{"message":"` + message + `","code":"cyberPolicy","more":"`}, true},
		{"incomplete_message", &Error{Message: `{"error":{"code":"cyberPolicy","message":"` + message}, false},
		{"different_errors", &Error{Message: `{"error":{"code":"cyberPolicy"},"response":{"error":{"message":"` + message + `"}}}`}, false},
		{"ordinary_policy", &Error{Message: `{"error":{"code":"cyberPolicy","message":"Policy refusal","details":"` + message}, false},
		{"output", &Error{Message: `{"type":"response.output_text.delta","delta":{"code":"cyberPolicy","message":"` + message + `"}}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if IsDaybreakHardwareKeyError(tc.err) != tc.want {
				t.Fatal("unexpected hardware-key classification")
			}
		})
	}
}

func TestCodexDaybreakVerifyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		challenge     bool
	}{
		{"policy", "Ordinary policy refusal.", 400, false},
		{"bad_request", "Daybreak Blue requires you to re-authenticate with a hardware key.", 400, true},
		{"unauthorized", "Daybreak Blue session not authenticated with a hardware key.", 401, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook := &issue7737ResultHook{}
			m := NewManager(nil, nil, hook)
			exec := &issue7737VerifyExecutor{id: "codex"}
			exec.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				return nil, &Error{HTTPStatus: tc.status, Message: `{"error":{"code":"cyberPolicy","message":"` + tc.message + `","access_token":"fixture-sensitive"}}`}
			}
			m.RegisterExecutor(exec)
			a := &Auth{ID: t.Name(), Provider: "codex", Metadata: map[string]any{"access_token": "fixture", "refresh_token": "fixture"}}
			registerCapabilityTestAuth(t, m, a)
			if _, err := m.VerifyInference(t.Context(), a.ID, "gpt-6-sol"); err == nil || exec.streamCalls.Load() != 1 || exec.executeCalls.Load() != 0 || exec.refreshCalls.Load() != 0 {
				t.Fatal("verification refused upstream should not be replayed")
			}
			current, _ := m.GetByID(a.ID)
			if current.DaybreakKeyRequired != tc.challenge || current.RequiresSignIn || current.RejectedAccessToken != "" {
				t.Error("verification lost or misclassified a hardware-key challenge")
			}
			results := hook.snapshot()
			if len(results) != 1 || results[0].Error == nil || strings.Contains(results[0].Error.Message, "fixture-sensitive") || strings.Contains(results[0].Error.Message, "cyberPolicy") {
				t.Error("verification diagnostics missing or not redacted")
			}
		})
	}
}

func TestCodexDaybreakUnidentifiedGrant(t *testing.T) {
	const model = "gpt-6-sol"
	for _, operation := range []string{"update", "modify", "renewal", "patch_renewal", "disk_adoption", "workspace_only", "known_owner"} {
		t.Run(operation, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			a := &Auth{ID: t.Name(), Provider: "codex", CodexCatalog: testCodexCatalog(t, time.Now()), Metadata: map[string]any{"access_token": "initial", "daybreak_blue": true}}
			if operation == "known_owner" || operation == "workspace_only" || operation == "patch_renewal" {
				a.Metadata["account_id"] = "same"
			}
			if operation == "known_owner" {
				a.Metadata["email"] = "owner@example.test"
			}
			first, err := m.Register(t.Context(), a)
			if err != nil || !first.DaybreakBlueForModel(model, time.Now()) {
				t.Fatal("expected initial opt-in")
			}
			next := first.Clone()
			next.Metadata["access_token"] = "replacement"
			switch operation {
			case "modify":
				next, _, err = m.Modify(t.Context(), first.ID, first.RegistrationEpoch, func(current *Auth) error {
					current.Metadata["access_token"] = "replacement"
					return nil
				})
			case "renewal":
				next, err = m.UpdateRefreshedAuth(t.Context(), first, next)
			case "patch_renewal", "disk_adoption":
				next.CodexRefreshPatch = codex.NewCredentialRefreshPatch(first.Metadata, next.Metadata, true, false)
				next.CodexRefreshPatch.SetUpstreamRefreshed(operation == "patch_renewal")
				next, err = m.UpdateRefreshedAuth(t.Context(), first, next)
			default:
				next, err = m.Update(t.Context(), next)
			}
			if err != nil || next.Metadata["access_token"] != "replacement" || next.CodexCatalog != nil {
				t.Fatal("expected a fresh grant pending rediscovery")
			}
			next.CodexCatalog = testCodexCatalog(t, time.Now())
			updated, err := m.Update(t.Context(), next)
			want := operation == "known_owner" || operation == "renewal" || operation == "patch_renewal"
			if err != nil || updated.CodexCatalog == nil || (updated.Metadata["daybreak_blue"] == true) != want || updated.DaybreakBlueForModel(model, time.Now()) != want {
				t.Fatal("rediscovery restored an unrelated preference or lost the original owner's opt-in")
			}
		})
	}
}

func TestCodexDaybreakRenewalWithFileWatcher(t *testing.T) {
	for _, order := range []string{"refresh_first", "watcher_first", "result_first", "settings_first"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const id, model = "renew.json", "gpt-6-cyber"
				ctx := t.Context()
				cfg := &config.Config{AuthDir: t.TempDir()}
				path := filepath.Join(cfg.AuthDir, id)
				m := NewManager(&simpleCodexDiskStore{path: path}, nil, nil)
				cfg.Codex.ModelLevelCooling = true
				m.SetConfig(cfg)
				initial := &Auth{ID: id, Provider: "codex", DaybreakKeyRequired: true, Metadata: map[string]any{"type": "codex", "access_token": "old", "refresh_token": "test", "daybreak_blue": true}}
				if order != "refresh_first" {
					initial.Metadata["account_id"] = "workspace"
					initial.Metadata["email"] = "test@example.test"
				}
				registerCapabilityTestAuth(t, m, initial)
				delay := time.Hour
				m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: &delay, Error: &Error{HTTPStatus: 429, Message: "usage_limit_reached"}})
				base, _ := m.GetByID(id)
				if !base.DaybreakKeyRequired || base.ModelStates[model] == nil {
					t.Fatal("missing initial challenge or cooldown")
				}
				var snapshot *Auth
				watch := func() {
					if _, err := m.Update(WithSkipPersist(ctx), snapshot); err != nil {
						t.Error(err)
					}
				}
				m.RegisterExecutor(&issue7737VerifyExecutor{id: "codex", onRefresh: func(refreshCtx context.Context, a *Auth) (*Auth, error) {
					a.Metadata["access_token"], a.Metadata["account_id"] = "renewed", "workspace"
					a.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, a.Metadata, true, false)
					if errWrite := codex.WithFileLock(path, func() error { return a.WriteCodexRefresh(refreshCtx, path, a.Metadata) }); errWrite != nil {
						return nil, errWrite
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						return nil, err
					}
					snapshot = &Auth{ID: id, Provider: "codex", Metadata: CloneMetadata(a.Metadata)}
					snapshot.BindFileSnapshot(path, raw)
					switch order {
					case "watcher_first":
						go watch()
						synctest.Wait()
					case "result_first":
						m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: "gpt-6-sol", Success: true})
					case "settings_first":
						_, committed, errEdit := m.Modify(WithDaybreakPreferenceEdit(ctx, base.Metadata), id, base.RegistrationEpoch, func(current *Auth) error {
							current.Metadata["daybreak_blue"] = false
							return nil
						})
						if !committed || errEdit != nil {
							t.Errorf("settings failed: %v", errEdit)
						}
					}
					return a, nil
				}})
				renewed, err := m.ForceRefreshAuth(ctx, id)
				wantBlue := order != "settings_first"
				if err != nil || renewed == nil || renewed.Metadata["daybreak_blue"] != wantBlue || !renewed.DaybreakKeyRequired {
					t.Fatalf("refresh lost the preference or key prompt: %v", err)
				}
				if order == "refresh_first" {
					watch()
				}
				synctest.Wait()
				got, _ := m.GetByID(id)
				if got.Metadata["access_token"] != "renewed" || got.Metadata["daybreak_blue"] != wantBlue || !got.DaybreakKeyRequired ||
					got.ModelStates[model] == nil || !got.ModelStates[model].NextRetryAfter.Equal(base.ModelStates[model].NextRetryAfter) {
					t.Errorf("renewal lost account state: preference=%v challenge=%v cooldown=%v", got.Metadata["daybreak_blue"], got.DaybreakKeyRequired, got.ModelStates[model] != nil)
				}
			})
		})
	}
}

func TestCodexDaybreakHardwareKeyIsAccountLocal(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		stream, challenge   bool
	}{
		{"http", "cyberPolicy", "Approved for Daybreak Blue. This session was not authenticated with an authorized hardware key.", false, true},
		{"stream", "cyber_policy", "Daybreak Blue requires you to re-authenticate with your hardware key.", true, true},
		{"policy", "cyber_policy", "This content was flagged for possible cybersecurity risk.", true, false},
		{"unrelated", "invalid_prompt", "Daybreak Blue requires you to re-authenticate with your hardware key.", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetRetryConfig(2, time.Second, 0)
			const model = "gpt-6-sol"
			first, second := t.Name()+"-a", t.Name()+"-b"
			failure := &Error{HTTPStatus: http.StatusBadGateway, Message: `{"error":{"code":"` + tc.code + `","message":"` + tc.message + `"}}`}
			exec := &authFallbackExecutor{id: "codex", executeErrors: map[string]error{first: failure}, streamFirstErrors: map[string]error{first: failure}}
			m.RegisterExecutor(exec)
			for _, id := range []string{first, second} {
				registerIssue7734Auth(t, m, id, "codex", "synthetic", model)
			}
			req := cliproxyexecutor.Request{Model: model}
			var err error
			if tc.stream {
				_, err = collectStreamResult(m.ExecuteStream(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{Stream: true}))
			} else {
				_, err = m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
			}
			if err == nil || !strings.Contains(err.Error(), tc.message) || len(exec.executeCalls)+len(exec.streamCalls) != 1 {
				t.Fatalf("error was lost or replayed: %v", err)
			}
			a, _ := m.GetByID(first)
			b, _ := m.GetByID(second)
			if a.DaybreakKeyRequired != tc.challenge || a.RequiresSignIn || a.Unavailable || b.DaybreakKeyRequired || !a.NextRetryAfter.IsZero() {
				t.Fatalf("wrong recovery state: first=%v second=%v", a.DaybreakKeyRequired, b.DaybreakKeyRequired)
			}
			a.Metadata["use_siwc"] = true
			a, err = m.Update(t.Context(), a)
			if err != nil || a.DaybreakKeyRequired != tc.challenge {
				t.Fatalf("SIWC edit changed the outer login's key prompt: %v", err)
			}
			a.Metadata["access_token"] = "replacement"
			updated, errUpdate := m.Update(t.Context(), a)
			if errUpdate != nil || updated.DaybreakKeyRequired {
				t.Fatalf("new grant retained stale challenge: %v", errUpdate)
			}
			m.MarkResult(t.Context(), Result{AuthID: first, Provider: "codex", Model: model, Error: failure, CredentialVersion: a.CredentialVersion - 1, RegistrationEpoch: a.RegistrationEpoch})
			if current, _ := m.GetByID(first); current.DaybreakKeyRequired {
				t.Fatal("old grant marked replacement")
			}
		})
	}
}
