package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type variantCooldownTestExecutor struct {
	id          string
	onExecute   func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	onStream    func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
	calledAuths []string
}

func (e *variantCooldownTestExecutor) Identifier() string { return e.id }

func (e *variantCooldownTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calledAuths = append(e.calledAuths, auth.ID)
	if e.onExecute != nil {
		return e.onExecute(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *variantCooldownTestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.calledAuths = append(e.calledAuths, auth.ID)
	if e.onStream != nil {
		return e.onStream(ctx, auth, req, opts)
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`data: {"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *variantCooldownTestExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *variantCooldownTestExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (e *variantCooldownTestExecutor) HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func setupVariantCooldownTestAuth(t *testing.T, id string) *Auth {
	t.Helper()
	auth := &Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{"email": "user@example.com"},
	}
	StoreAntigravityModelCatalogFull(t.Context(), auth,
		map[string]string{
			"gemini-4-neon-medium": "MODEL_GEMINI_4_NEON_MEDIUM",
			"gemini-4-neon-high":   "MODEL_GEMINI_4_NEON_HIGH",
		},
		map[string]map[string]int{
			"gemini-4-neon": {
				"medium": 65536,
				"high":   65536,
			},
		},
		nil, nil, nil, nil,
	)
	return auth
}

func TestAntigravityVariantCooldownSelection(t *testing.T) {
	highPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)

	t.Run("aliased_medium_cooled_allows_high_execute_and_stream", func(t *testing.T) {
		cfg := &internalconfig.Config{
			OAuthModelAlias: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {
					{Name: "gemini-4-neon-medium", Alias: "gemini-4-neon", Fork: true},
				},
			},
		}
		mgr := NewManager(nil, NewSessionAffinitySelector(&RoundRobinSelector{}), nil)
		mgr.SetConfig(cfg)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		agAuth := setupVariantCooldownTestAuth(t, "ag-variant-aliased-"+t.Name())
		now := time.Now()
		agAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(12 * time.Hour),
				LastError:      &Error{HTTPStatus: 404, Message: "not found"},
			},
		}
		regAuth, errReg := mgr.Register(t.Context(), agAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regAuth.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon", SourceModelID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regAuth.ID) })

		// Execute with opts.OriginalRequest omitted (falls back to req.Payload).
		if _, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat: translator.FormatGemini,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v, want nil (healthy -high variant)", errExec)
		}

		// ExecuteStream with opts.OriginalRequest populated.
		streamRes, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    translator.FormatGemini,
			OriginalRequest: highPayload,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil (healthy -high variant)", errStream)
		}
		for range streamRes.Chunks {
		}
		if len(exec.calledAuths) != 2 {
			t.Fatalf("calledAuths = %v, want 2 calls to antigravity auth", exec.calledAuths)
		}
	})

	t.Run("unaliased_direct_medium_cooled_bypasses_scheduler_fast_path_for_high", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		agAuth := setupVariantCooldownTestAuth(t, "ag-variant-direct-"+t.Name())
		agAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(12 * time.Hour),
				LastError:      &Error{HTTPStatus: 404, Message: "not found"},
			},
		}
		regAuth, errReg := mgr.Register(t.Context(), agAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regAuth.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regAuth.ID) })

		if _, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    translator.FormatGemini,
			OriginalRequest: highPayload,
		}); errExec != nil {
			t.Fatalf("Execute() via scheduler fast path error = %v, want nil", errExec)
		}
		if len(exec.calledAuths) != 1 || exec.calledAuths[0] != regAuth.ID {
			t.Fatalf("calledAuths = %v, want [%s]", exec.calledAuths, regAuth.ID)
		}
	})

	t.Run("credential_lockout_still_blocked_even_with_healthy_variant", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		agAuth := setupVariantCooldownTestAuth(t, "ag-variant-cred-locked-"+t.Name())
		now := time.Now()
		agAuth.Unavailable = true
		agAuth.NextRetryAfter = now.Add(30 * time.Minute)
		agAuth.Quota = QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(30 * time.Minute),
		}
		agAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(12 * time.Hour),
			},
		}
		regAuth, errReg := mgr.Register(t.Context(), agAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regAuth.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regAuth.ID) })

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    translator.FormatGemini,
			OriginalRequest: highPayload,
		})
		if errExec == nil {
			t.Fatal("Execute() succeeded despite credential-level lockout")
		}
		if len(exec.calledAuths) != 0 {
			t.Fatalf("executor should not be called on credential lockout, got %v", exec.calledAuths)
		}
	})

	t.Run("both_medium_and_high_cooled_uses_high_cooldown_deadline", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		agAuth := setupVariantCooldownTestAuth(t, "ag-variant-both-cooled-"+t.Name())
		now := time.Now()
		agAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(12 * time.Hour),
				LastError:      &Error{HTTPStatus: 404, Message: "medium missing"},
			},
			"gemini-4-neon-high": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(5 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: now.Add(5 * time.Minute),
				},
				LastError: &Error{HTTPStatus: 429, Message: "high busy"},
			},
		}
		regAuth, errReg := mgr.Register(t.Context(), agAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regAuth.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regAuth.ID) })

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    translator.FormatGemini,
			OriginalRequest: highPayload,
		})
		if errExec == nil {
			t.Fatal("Execute() succeeded when both medium and high are cooled")
		}
		cooldownErr, okCooldown := errExec.(*modelCooldownError)
		if !okCooldown {
			t.Fatalf("expected *modelCooldownError, got %T (%v)", errExec, errExec)
		}
		if cooldownErr.resetIn > 6*time.Minute || cooldownErr.resetIn < 4*time.Minute {
			t.Fatalf("resetIn = %v, want ~5m (gemini-4-neon-high's cooldown, not 12h medium cooldown)", cooldownErr.resetIn)
		}
	})

	t.Run("post_auth_interceptor_reverting_to_cooled_base_model_fails_over_without_executing", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		cooledAuth := setupVariantCooldownTestAuth(t, "ag-post-intercept-cooled")
		cooledAuth.Attributes = map[string]string{"priority": "20"}
		cooledAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(12 * time.Hour),
				LastError:      &Error{HTTPStatus: 404, Message: "medium missing"},
			},
		}
		regCooled, errReg := mgr.Register(t.Context(), cooledAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regCooled.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regCooled.ID) })

		healthyAuth := setupVariantCooldownTestAuth(t, "ag-post-intercept-healthy")
		healthyAuth.Attributes = map[string]string{"priority": "10"}
		regHealthy, errReg := mgr.Register(t.Context(), healthyAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regHealthy.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regHealthy.ID) })

		mediumOnlyPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		stripThinkingInterceptor := func(ctx context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: mediumOnlyPayload}
		}

		// Execute must reject cooledAuth after interceptor strips HIGH and fail over to healthyAuth.
		if _, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:                translator.FormatGemini,
			OriginalRequest:             highPayload,
			RequestAfterAuthInterceptor: stripThinkingInterceptor,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v, want failover to healthy auth", errExec)
		}

		// ExecuteStream must do the same.
		streamRes, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:                translator.FormatGemini,
			OriginalRequest:             highPayload,
			RequestAfterAuthInterceptor: stripThinkingInterceptor,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want failover to healthy auth", errStream)
		}
		for range streamRes.Chunks {
		}

		if len(exec.calledAuths) != 2 || exec.calledAuths[0] != regHealthy.ID || exec.calledAuths[1] != regHealthy.ID {
			t.Fatalf("calledAuths = %v, want [%s %s] (cooled auth must never execute)", exec.calledAuths, regHealthy.ID, regHealthy.ID)
		}
	})

	t.Run("post_auth_headers_only_interceptor_preserves_req_payload_fallback", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &variantCooldownTestExecutor{id: "antigravity"}
		mgr.RegisterExecutor(exec)

		agAuth := setupVariantCooldownTestAuth(t, "ag-headers-only-interceptor")
		agAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(12 * time.Hour),
				LastError:      &Error{HTTPStatus: 404, Message: "medium missing"},
			},
		}
		regAuth, errReg := mgr.Register(t.Context(), agAuth)
		if errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(regAuth.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-neon-medium"},
			{ID: "gemini-4-neon-high"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(regAuth.ID) })

		headersOnlyInterceptor := func(ctx context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{
				Headers: http.Header{"X-Test": []string{"1"}},
			}
		}

		// Options.OriginalRequest is intentionally omitted; HIGH comes only from req.Payload.
		if _, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:                translator.FormatGemini,
			RequestAfterAuthInterceptor: headersOnlyInterceptor,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v, want nil (healthy -high from req.Payload)", errExec)
		}

		streamRes, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: highPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:                translator.FormatGemini,
			RequestAfterAuthInterceptor: headersOnlyInterceptor,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil (healthy -high from req.Payload)", errStream)
		}
		for range streamRes.Chunks {
		}
		if len(exec.calledAuths) != 2 {
			t.Fatalf("calledAuths = %v, want 2 calls", exec.calledAuths)
		}
	})

	t.Run("post_auth_interceptor_honors_credits_retry_and_protects_non_quota_cooldowns", func(t *testing.T) {
		now := time.Now()
		noopInterceptor := func(ctx context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
		}
		baseOpts := cliproxyexecutor.Options{
			SourceFormat:                translator.FormatGemini,
			RequestAfterAuthInterceptor: noopInterceptor,
		}
		plainPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)

		// Direct model with credits-eligible quota cooldown is allowed under WithAntigravityCredits.
		quotaAuth := setupVariantCooldownTestAuth(t, "ag-credits-quota")
		quotaAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(30 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(30 * time.Minute),
				},
				LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
			},
		}
		if errBlocked := antigravityPostInterceptTargetBlockedError(WithAntigravityCredits(t.Context()), quotaAuth, "gemini-4-neon-medium", "gemini-4-neon-medium", plainPayload, baseOpts, nil, now); errBlocked != nil {
			t.Fatalf("credits-eligible quota cooldown rejected under WithAntigravityCredits: %v", errBlocked)
		}

		// Non-quota 404 cooldown remains blocked even under WithAntigravityCredits.
		nonQuotaAuth := setupVariantCooldownTestAuth(t, "ag-credits-404")
		nonQuotaAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:                   StatusActive,
				Unavailable:              true,
				NextRetryAfter:           now.Add(12 * time.Hour),
				nonQuotaCooldownUntil:    now.Add(12 * time.Hour),
				nonCapacityCooldownUntil: now.Add(12 * time.Hour),
				LastError:                &Error{HTTPStatus: http.StatusNotFound, Message: "not found"},
			},
		}
		if errBlocked := antigravityPostInterceptTargetBlockedError(WithAntigravityCredits(t.Context()), nonQuotaAuth, "gemini-4-neon-medium", "gemini-4-neon-medium", plainPayload, baseOpts, nil, now); errBlocked == nil {
			t.Fatal("non-quota 404 cooldown was unexpectedly allowed under WithAntigravityCredits")
		}

		// Credential-wide lockout remains blocked even under WithAntigravityCredits.
		lockedAuth := setupVariantCooldownTestAuth(t, "ag-credits-locked")
		lockedAuth.Quota = QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(30 * time.Minute),
		}
		lockedAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(30 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(30 * time.Minute),
				},
			},
		}
		if errBlocked := antigravityPostInterceptTargetBlockedError(WithAntigravityCredits(t.Context()), lockedAuth, "gemini-4-neon-medium", "gemini-4-neon-medium", plainPayload, baseOpts, nil, now); errBlocked == nil {
			t.Fatal("credential-wide lockout was unexpectedly allowed under WithAntigravityCredits")
		}
	})

	t.Run("session_affinity_classification_follows_observed_or_requested_variant", func(t *testing.T) {
		now := time.Now()
		boundAuth := setupVariantCooldownTestAuth(t, "ag-affinity-variant")
		boundAuth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(30 * time.Minute),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(30 * time.Minute),
				},
				LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "medium quota"},
			},
			"gemini-4-neon-high": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(15 * time.Second),
				LastError:      &Error{HTTPStatus: http.StatusBadGateway, Message: "transient 502"},
			},
		}

		opts := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatGemini,
			OriginalRequest: highPayload,
		}
		ctx := withAntigravityAttemptedModels(t.Context())
		recordAntigravityAttemptedModel(ctx, boundAuth.ID, "gemini-4-neon-high")

		// Unrelated -medium quota must NOT classify transient 502 on executed -high as quota-blocked.
		if isAuthBlockedByQuotaOrAuthForAntigravityRequest(ctx, boundAuth, "gemini-4-neon-medium", "gemini-4-neon-medium", opts, nil, now) {
			t.Fatal("transient 502 on observed -high was misclassified as quota-blocked due to unrelated -medium quota")
		}

		// Credential-wide lockout MUST still classify as quota/auth-blocked even when observed -high had 502.
		locked := boundAuth.Clone()
		locked.Quota = QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(30 * time.Minute),
		}
		if !isAuthBlockedByQuotaOrAuthForAntigravityRequest(ctx, locked, "gemini-4-neon-medium", "gemini-4-neon-medium", opts, nil, now) {
			t.Fatal("credential-wide lockout must still classify as quota/auth-blocked")
		}
	})

	t.Run("post_auth_interceptor_allows_expired_token_refresh", func(t *testing.T) {
		now := time.Now()
		auth := setupVariantCooldownTestAuth(t, "ag-expired-refresh")
		auth.Metadata["access_token"] = "expired-access"
		auth.Metadata["refresh_token"] = "refresh-grant"
		auth.Metadata["expired"] = now.Add(-time.Minute).UTC().Format(time.RFC3339)
		auth.ModelStates = map[string]*ModelState{
			"gemini-4-neon-medium": {Status: StatusActive},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: translator.FormatGemini,
			RequestAfterAuthInterceptor: func(context.Context, cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
				return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
			},
		}
		payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		if errBlocked := antigravityPostInterceptTargetBlockedError(t.Context(), auth, "gemini-4-neon-medium", "gemini-4-neon-medium", payload, opts, nil, now); errBlocked != nil {
			t.Fatalf("expired refreshable token rejected before refresh: %v", errBlocked)
		}

		auth.ModelStates["gemini-4-neon-medium"] = &ModelState{
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: now.Add(12 * time.Hour),
		}
		if errBlocked := antigravityPostInterceptTargetBlockedError(t.Context(), auth, "gemini-4-neon-medium", "gemini-4-neon-medium", payload, opts, nil, now); errBlocked == nil {
			t.Fatal("model cooldown was allowed after interceptor")
		}
	})
}
