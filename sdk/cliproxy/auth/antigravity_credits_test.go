package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type antigravityCreditsFallbackExecutor struct {
	executeCreditsRequested []bool
	streamCreditsRequested  []bool
}

func (e *antigravityCreditsFallbackExecutor) Identifier() string { return "antigravity" }

func (e *antigravityCreditsFallbackExecutor) Execute(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	creditsRequested := AntigravityCreditsRequested(ctx)
	e.executeCreditsRequested = append(e.executeCreditsRequested, creditsRequested)
	if !creditsRequested {
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}
	}
	return cliproxyexecutor.Response{
		Payload: []byte("credits fallback"),
		Headers: http.Header{"X-Credits": {req.Model}},
	}, nil
}

func (e *antigravityCreditsFallbackExecutor) ExecuteStream(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	creditsRequested := AntigravityCreditsRequested(ctx)
	e.streamCreditsRequested = append(e.streamCreditsRequested, creditsRequested)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	if !creditsRequested {
		ch <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}}
		close(ch)
		return &cliproxyexecutor.StreamResult{Headers: http.Header{"X-Initial": {req.Model}}, Chunks: ch}, nil
	}
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("credits fallback")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Headers: http.Header{"X-Credits": {req.Model}}, Chunks: ch}, nil
}

func (e *antigravityCreditsFallbackExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *antigravityCreditsFallbackExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "CountTokens not implemented"}
}

func (e *antigravityCreditsFallbackExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "HttpRequest not implemented"}
}

type codexOnlyFailureExecutor struct{}

func (codexOnlyFailureExecutor) Identifier() string { return "codex" }

func (codexOnlyFailureExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "codex quota exhausted"}
}

func (codexOnlyFailureExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "codex quota exhausted"}
}

func (codexOnlyFailureExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (codexOnlyFailureExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "codex quota exhausted"}
}

func (codexOnlyFailureExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "codex quota exhausted"}
}

type captureLogHook struct {
	messages []string
}

func (h *captureLogHook) Levels() []log.Level {
	return log.AllLevels
}

func (h *captureLogHook) Fire(entry *log.Entry) error {
	h.messages = append(h.messages, entry.Message)
	return nil
}

func TestManagerExecuteStream_AntigravityCreditsFallbackAfterBootstrap429(t *testing.T) {
	const model = "claude-opus-4-6-thinking"
	executor := &antigravityCreditsFallbackExecutor{}
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})
	manager.RegisterExecutor(executor)
	registry.GetGlobalRegistry().RegisterClient("ag-credits", "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("ag-credits") })
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: "ag-credits", Provider: "antigravity"}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	streamResult, errExecute := manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("execute stream: %v", errExecute)
	}

	var payload []byte
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
		payload = append(payload, chunk.Payload...)
	}
	if string(payload) != "credits fallback" {
		t.Fatalf("payload = %q, want %q", string(payload), "credits fallback")
	}
	if got := streamResult.Headers.Get("X-Credits"); got != model {
		t.Fatalf("X-Credits header = %q, want routed model", got)
	}
	if len(executor.streamCreditsRequested) != 2 {
		t.Fatalf("stream calls = %d, want 2", len(executor.streamCreditsRequested))
	}
	if executor.streamCreditsRequested[0] || !executor.streamCreditsRequested[1] {
		t.Fatalf("credits flags = %v, want [false true]", executor.streamCreditsRequested)
	}
}

func TestManagerExecuteStream_AntigravityCreditsHomeModeFailsClosedWithoutDispatch(t *testing.T) {
	const model = "claude-opus-4-6-thinking"
	executor := &antigravityCreditsFallbackExecutor{}
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:          internalconfig.HomeConfig{Enabled: true},
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})
	manager.RegisterExecutor(executor)
	registry.GetGlobalRegistry().RegisterClient("ag-credits-home-kv", "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("ag-credits-home-kv") })
	homekv.SetCurrent(homekv.New(internalconfig.HomeConfig{Enabled: false}))
	t.Cleanup(homekv.ClearCurrent)
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: "ag-credits-home-kv", Provider: "antigravity"}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	_, errExecute := manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute == nil {
		t.Fatal("ExecuteStream() error = nil, want home kv unavailable error")
	}
	if status := statusCodeFromError(errExecute); status != http.StatusServiceUnavailable {
		t.Fatalf("ExecuteStream() status = %d, want %d; err=%v", status, http.StatusServiceUnavailable, errExecute)
	}
	if !strings.Contains(errExecute.Error(), "home dispatch bundle unavailable") {
		t.Fatalf("ExecuteStream() error = %v, want home dispatch bundle unavailable", errExecute)
	}
}

func TestManagerExecuteStream_CodexOnlyDoesNotEnterAntigravityCreditsFallback(t *testing.T) {
	const model = "gpt-5.5"
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	hook := &captureLogHook{}
	logger.SetLevel(log.DebugLevel)
	logger.AddHook(hook)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.ReplaceHooks(oldHooks)
	})

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})
	manager.RegisterExecutor(codexOnlyFailureExecutor{})
	manager.RegisterExecutor(&antigravityCreditsFallbackExecutor{})
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("codex-only", "codex", []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient("ag-unrelated", "antigravity", []*registry.ModelInfo{{ID: "gemini-3-flash"}})
	t.Cleanup(func() {
		reg.UnregisterClient("codex-only")
		reg.UnregisterClient("ag-unrelated")
	})
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: "codex-only", Provider: "codex"}); errRegister != nil {
		t.Fatalf("register codex auth: %v", errRegister)
	}
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: "ag-unrelated", Provider: "antigravity"}); errRegister != nil {
		t.Fatalf("register antigravity auth: %v", errRegister)
	}

	_, errExecute := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute == nil {
		t.Fatal("expected codex execution failure")
	}

	for _, message := range hook.messages {
		if strings.Contains(message, "shouldAttemptAntigravityCreditsFallback") {
			t.Fatalf("codex-only request entered antigravity credits fallback gate; messages=%v", hook.messages)
		}
	}
}

func TestStatusCodeFromError_UnwrapsStreamBootstrap429(t *testing.T) {
	bootstrapErr := newStreamBootstrapError(&Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"}, nil)
	wrappedErr := fmt.Errorf("conductor stream failed: %w", bootstrapErr)

	if status := statusCodeFromError(wrappedErr); status != http.StatusTooManyRequests {
		t.Fatalf("statusCodeFromError() = %d, want %d", status, http.StatusTooManyRequests)
	}
}

func TestIsAuthBlockedForModel_ClaudeWithCreditsStillBlockedDuringCooldown(t *testing.T) {
	auth := &Auth{
		ID:       "ag-1",
		Provider: "antigravity",
		ModelStates: map[string]*ModelState{
			"claude-sonnet-4-6": {
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(10 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: time.Now().Add(10 * time.Minute),
				},
			},
		},
	}

	SetAntigravityCreditsHint(auth.ID, AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	}, auth.RegistrationEpoch)

	blocked, reason, _ := isAuthBlockedForModel(auth, "claude-sonnet-4-6", time.Now())
	if !blocked || reason != blockReasonCooldown {
		t.Fatalf("expected auth to be blocked during cooldown even with credits, got blocked=%v reason=%v", blocked, reason)
	}
}

func TestIsAuthBlockedForModel_KeepsGeminiBlockedWithoutCreditsBypass(t *testing.T) {
	auth := &Auth{
		ID:       "ag-2",
		Provider: "antigravity",
		ModelStates: map[string]*ModelState{
			"gemini-3-flash": {
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(10 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: time.Now().Add(10 * time.Minute),
				},
			},
		},
	}

	SetAntigravityCreditsHint(auth.ID, AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	}, auth.RegistrationEpoch)

	blocked, reason, _ := isAuthBlockedForModel(auth, "gemini-3-flash", time.Now())
	if !blocked || reason != blockReasonCooldown {
		t.Fatalf("expected gemini model to remain blocked, got blocked=%v reason=%v", blocked, reason)
	}
}

func TestManagerExecuteAndStream_ExpiredNegativeCreditsHintRecoversDuringModelCooldown(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "execute_stream"
		}
		t.Run(name, func(t *testing.T) {
			authID := "ag-expired-negative-hint-" + name
			const model = "claude-sonnet-4-6"
			executor := &antigravityCreditsFallbackExecutor{}
			manager := NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{
				QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
			})
			manager.RegisterExecutor(executor)
			registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(authID)
				SetAntigravityCreditsHint(authID, AntigravityCreditsHint{})
			})

			cooldownUntil := time.Now().Add(30 * time.Minute)
			if _, errRegister := manager.Register(context.Background(), &Auth{
				ID:       authID,
				Provider: "antigravity",
				ModelStates: map[string]*ModelState{
					model: {
						Unavailable:    true,
						NextRetryAfter: cooldownUntil,
						Quota: QuotaState{
							Exceeded:      true,
							NextRecoverAt: cooldownUntil,
						},
					},
				},
			}); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}

			// Fresh negative hint must still suppress credits fallback while model is in cooldown.
			registered, errGet := manager.GetByID(authID)
			if !errGet {
				t.Fatal("registered auth not found")
			}
			SetAntigravityCreditsHint(authID, AntigravityCreditsHint{
				Known:     true,
				Available: false,
				UpdatedAt: time.Now(),
			}, registered.RegistrationEpoch)
			if stream {
				if _, errStream := manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errStream == nil {
					t.Fatal("ExecuteStream() succeeded with fresh negative credits hint, want cooldown error")
				}
			} else {
				if _, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errExec == nil {
					t.Fatal("Execute() succeeded with fresh negative credits hint, want cooldown error")
				}
			}
			if len(executor.executeCreditsRequested) != 0 || len(executor.streamCreditsRequested) != 0 {
				t.Fatalf("executor calls during fresh negative hint = (%d, %d), want (0, 0)", len(executor.executeCreditsRequested), len(executor.streamCreditsRequested))
			}

			// Once the negative hint expires, execution must enter credits fallback even while model cooldown is active.
			SetAntigravityCreditsHint(authID, AntigravityCreditsHint{
				Known:     true,
				Available: false,
				UpdatedAt: time.Now().Add(-AntigravityCreditsHintRefreshInterval - time.Second),
			}, registered.RegistrationEpoch)

			if stream {
				streamResult, errStream := manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				if errStream != nil {
					t.Fatalf("ExecuteStream() after negative hint expiry error = %v", errStream)
				}
				var streamed []byte
				for chunk := range streamResult.Chunks {
					if chunk.Err != nil {
						t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
					}
					streamed = append(streamed, chunk.Payload...)
				}
				if string(streamed) != "credits fallback" {
					t.Fatalf("ExecuteStream() payload = %q, want %q", string(streamed), "credits fallback")
				}
				if len(executor.streamCreditsRequested) != 1 || !executor.streamCreditsRequested[0] {
					t.Fatalf("streamCreditsRequested = %v, want [true]", executor.streamCreditsRequested)
				}
			} else {
				resp, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				if errExec != nil {
					t.Fatalf("Execute() after negative hint expiry error = %v", errExec)
				}
				if string(resp.Payload) != "credits fallback" {
					t.Fatalf("Execute() payload = %q, want %q", string(resp.Payload), "credits fallback")
				}
				if len(executor.executeCreditsRequested) != 1 || !executor.executeCreditsRequested[0] {
					t.Fatalf("executeCreditsRequested = %v, want [true]", executor.executeCreditsRequested)
				}
			}
		})
	}
}

func TestClearAntigravityCreditsUnavailableHintForAuth(t *testing.T) {
	auth := &Auth{
		ID:                fmt.Sprintf("ag-clear-hint-%d", time.Now().UnixNano()),
		Provider:          "antigravity",
		RegistrationEpoch: 1,
	}
	t.Cleanup(func() {
		SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{})
	})

	// Preserve available hints even when clearFresh is true.
	SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{
		Known:           true,
		Available:       true,
		CreditAmount:    2516,
		MinCreditAmount: 50,
		PaidTierID:      "tier-1",
		UpdatedAt:       time.Now(),
	})
	ClearAntigravityCreditsUnavailableHintForAuth(auth, true)
	hint, ok := GetAntigravityCreditsHintForAuth(auth)
	if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 2516 {
		t.Fatalf("after clearing with available hint = %#v (ok=%v), want Known=true Available=true CreditAmount=2516", hint, ok)
	}

	// Preserve fresh unavailable hints when clearFresh is false.
	SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{
		Known:     true,
		Available: false,
		UpdatedAt: time.Now(),
	})
	ClearAntigravityCreditsUnavailableHintForAuth(auth, false)
	hint, ok = GetAntigravityCreditsHintForAuth(auth)
	if !ok || !hint.Known || hint.Available {
		t.Fatalf("after clearFresh=false on fresh unavailable hint = %#v (ok=%v), want Known=true Available=false", hint, ok)
	}

	// Clear fresh unavailable hints when clearFresh is true.
	ClearAntigravityCreditsUnavailableHintForAuth(auth, true)
	hint, ok = GetAntigravityCreditsHintForAuth(auth)
	if !ok || hint.Known || hint.Available {
		t.Fatalf("after clearFresh=true on fresh unavailable hint = %#v (ok=%v), want Known=false Available=false", hint, ok)
	}

	// Clear expired unavailable hints even when clearFresh is false.
	SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{
		Known:     true,
		Available: false,
		UpdatedAt: time.Now().Add(-AntigravityCreditsHintRefreshInterval - time.Second),
	})
	ClearAntigravityCreditsUnavailableHintForAuth(auth, false)
	hint, ok = GetAntigravityCreditsHintForAuth(auth)
	if !ok || hint.Known || hint.Available {
		t.Fatalf("after clearFresh=false on stale unavailable hint = %#v (ok=%v), want Known=false Available=false", hint, ok)
	}
}

func TestAntigravityCreditsAnthropicAliasModels(t *testing.T) {
	auth := &Auth{
		ID:                "ag-anthropic-alias-credits",
		Provider:          "antigravity",
		Status:            StatusActive,
		RegistrationEpoch: 1,
	}
	SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	})
	t.Cleanup(func() {
		SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{})
	})

	for _, model := range []string{"claude-sonnet-5-5", "fable-1-high", "opus-4-6", "sonnet-4-6", "haiku-4-5", "anthropic/custom"} {
		if !IsAntigravityAnthropicModel(model) {
			t.Errorf("IsAntigravityAnthropicModel(%q) = false, want true", model)
		}
		if !antigravityCreditsAvailableForModel(auth, model) {
			t.Errorf("antigravityCreditsAvailableForModel(%q) = false, want true", model)
		}
	}
	for _, model := range []string{"gemini-4-carbon-high", "gpt-5", "fable", "my-opus-model", ""} {
		if IsAntigravityAnthropicModel(model) {
			t.Errorf("IsAntigravityAnthropicModel(%q) = true, want false", model)
		}
		if antigravityCreditsAvailableForModel(auth, model) {
			t.Errorf("antigravityCreditsAvailableForModel(%q) = true, want false", model)
		}
	}

	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(&antigravityCreditsFallbackExecutor{})
	const aliasModel = "fable-5-1"
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: aliasModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	candidates, errCand := manager.findAllAntigravityCreditsCandidateAuths(context.Background(), aliasModel, cliproxyexecutor.Options{})
	if errCand != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(%q) error = %v", aliasModel, errCand)
	}
	if len(candidates) != 1 || candidates[0].auth.ID != auth.ID {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(%q) = %d candidates, want 1 (%s)", aliasModel, len(candidates), auth.ID)
	}
}

func TestAntigravityCreditsAllowsTargetQuotaGuards(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	future := now.Add(5 * time.Minute)
	past := now.Add(-5 * time.Minute)

	const quota429Body = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`

	newBaselineAuth := func() *Auth {
		return &Auth{
			ID:       "ag-quota-baseline",
			Provider: "antigravity",
			Status:   StatusActive,
		}
	}

	newPureQuota429State := func() *ModelState {
		return &ModelState{
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: future,
			LastError:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: quota429Body},
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "quota",
				NextRecoverAt: future,
			},
		}
	}

	// Prove the baseline fixture is positively eligible before mutating individual guards.
	if !antigravityCreditsAllowsTargetQuota(newBaselineAuth(), newPureQuota429State(), now) {
		t.Fatal("baseline pure-quota-429 fixture must be allowed by antigravityCreditsAllowsTargetQuota")
	}
	if !antigravityCreditsAllowsSwitchedModelState(newBaselineAuth(), newPureQuota429State(), now) {
		t.Fatal("baseline pure-quota-429 fixture must be allowed by antigravityCreditsAllowsSwitchedModelState")
	}

	cases := []struct {
		name  string
		auth  *Auth
		state *ModelState
		want  bool
	}{
		{
			name:  "nil_auth",
			auth:  nil,
			state: newPureQuota429State(),
			want:  false,
		},
		{
			name:  "nil_state",
			auth:  newBaselineAuth(),
			state: nil,
			want:  false,
		},
		{
			name: "requires_sign_in_blocks_credits",
			auth: func() *Auth {
				a := newBaselineAuth()
				a.RequiresSignIn = true
				return a
			}(),
			state: newPureQuota429State(),
			want:  false,
		},
		{
			name: "active_credential_retry_after_blocks_credits",
			auth: func() *Auth {
				a := newBaselineAuth()
				a.credentialRetryAfter = future
				return a
			}(),
			state: newPureQuota429State(),
			want:  false,
		},
		{
			name: "active_non_auth_credential_retry_after_blocks_credits",
			auth: func() *Auth {
				a := newBaselineAuth()
				a.nonAuthCredentialRetryAfter = future
				return a
			}(),
			state: newPureQuota429State(),
			want:  false,
		},
		{
			name: "active_auth_402_cooldown_blocks_credits",
			auth: func() *Auth {
				a := newBaselineAuth()
				a.LastError = &Error{HTTPStatus: http.StatusPaymentRequired, Message: "prepaid balance exhausted"}
				a.NextRetryAfter = future
				return a
			}(),
			state: newPureQuota429State(),
			want:  false,
		},
		{
			name: "active_state_402_cooldown_blocks_credits",
			auth: newBaselineAuth(),
			state: func() *ModelState {
				st := newPureQuota429State()
				st.LastError = &Error{HTTPStatus: http.StatusPaymentRequired, Message: "prepaid balance exhausted"}
				return st
			}(),
			want: false,
		},
		{
			name: "disabled_state_blocks_credits",
			auth: newBaselineAuth(),
			state: func() *ModelState {
				st := newPureQuota429State()
				st.Status = StatusDisabled
				return st
			}(),
			want: false,
		},
		{
			name: "active_non_capacity_cooldown_blocks_credits",
			auth: newBaselineAuth(),
			state: func() *ModelState {
				st := newPureQuota429State()
				st.nonCapacityCooldownUntil = future
				return st
			}(),
			want: false,
		},
		{
			name:  "pure_quota_429_still_allows_credits",
			auth:  newBaselineAuth(),
			state: newPureQuota429State(),
			want:  true,
		},
		{
			name: "expired_credential_and_402_cooldowns_allow_credits",
			auth: func() *Auth {
				a := newBaselineAuth()
				a.credentialRetryAfter = past
				a.nonAuthCredentialRetryAfter = past
				a.LastError = &Error{HTTPStatus: http.StatusPaymentRequired}
				a.NextRetryAfter = past
				return a
			}(),
			state: func() *ModelState {
				st := newPureQuota429State()
				st.nonCapacityCooldownUntil = past
				return st
			}(),
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := antigravityCreditsAllowsTargetQuota(tc.auth, tc.state, now); got != tc.want {
				t.Fatalf("antigravityCreditsAllowsTargetQuota() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("switched_model_state_rejects_active_non_capacity_and_non_quota_cooldowns", func(t *testing.T) {
		auth := newBaselineAuth()

		nonCapState := newPureQuota429State()
		nonCapState.nonCapacityCooldownUntil = future
		if antigravityCreditsAllowsSwitchedModelState(auth, nonCapState, now) {
			t.Fatal("expected switched model state with active nonCapacityCooldownUntil to be rejected")
		}

		nonQuotaState := newPureQuota429State()
		nonQuotaState.nonQuotaCooldownUntil = future
		if antigravityCreditsAllowsSwitchedModelState(auth, nonQuotaState, now) {
			t.Fatal("expected switched model state with active nonQuotaCooldownUntil to be rejected")
		}

		expiredState := newPureQuota429State()
		expiredState.nonCapacityCooldownUntil = past
		expiredState.nonQuotaCooldownUntil = past
		if !antigravityCreditsAllowsSwitchedModelState(auth, expiredState, now) {
			t.Fatal("expected switched model state with pure quota 429 and expired non-capacity/non-quota cooldowns to be allowed")
		}
	})
}
