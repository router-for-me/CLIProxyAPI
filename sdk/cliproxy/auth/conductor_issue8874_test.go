package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestReconcileRegistryModelStates_PreservesCredentialLevelLockout_Issue8874(t *testing.T) {
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("403 VALIDATION_REQUIRED credentialRetryAfter preserved when dropped model pruned", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-reconcile-validation-required"
		droppedModel := "issue8874-dropped-validation"
		keptModel := "issue8874-kept-validation"

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{
			{ID: droppedModel},
			{ID: keptModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "antigravity",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 30 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "antigravity",
			Model:           droppedModel,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusForbidden,
				Code:       "validation_required",
				Message:    "VALIDATION_REQUIRED",
			},
		})

		before, okBefore := manager.GetByID(authID)
		if !okBefore || before == nil {
			t.Fatal("auth missing after MarkResult")
		}
		now := time.Now()
		if !before.Unavailable || before.Status != StatusError || before.LastError == nil || before.StatusMessage == "" || !before.credentialRetryAfter.After(now) {
			t.Fatalf("unexpected precondition before reconcile: unavailable=%v status=%q msg=%q err=%+v credRetry=%v",
				before.Unavailable, before.Status, before.StatusMessage, before.LastError, before.credentialRetryAfter)
		}

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: keptModel}})
		manager.ReconcileRegistryModelStates(ctx, authID)

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after ReconcileRegistryModelStates")
		}
		if !after.Unavailable || !after.NextRetryAfter.After(now) {
			t.Fatalf("expected credential lockout to remain unavailable with future NextRetryAfter: unavailable=%v nextRetry=%v",
				after.Unavailable, after.NextRetryAfter)
		}
		if after.Status != StatusError {
			t.Fatalf("auth.Status = %q, want %q while auth.Unavailable is true", after.Status, StatusError)
		}
		if after.LastError == nil || after.LastError.Code != "validation_required" {
			t.Fatalf("auth.LastError = %+v, want preserved validation_required error", after.LastError)
		}
		if after.StatusMessage == "" {
			t.Fatalf("auth.StatusMessage = %q, want non-empty message preserved", after.StatusMessage)
		}
	})

	t.Run("credential_quota preserved when dropped model pruned", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-reconcile-credential-quota"
		droppedModel := "issue8874-dropped-quota"
		keptModel := "issue8874-kept-quota"

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
			{ID: droppedModel},
			{ID: keptModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 30 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           droppedModel,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit_exceeded",
				Message:    "credential quota exceeded",
			},
		})

		before, okBefore := manager.GetByID(authID)
		if !okBefore || before == nil {
			t.Fatal("auth missing after MarkResult")
		}
		now := time.Now()
		if !before.Unavailable || before.Status != StatusError || before.LastError == nil || !before.Quota.Exceeded || before.Quota.Reason != "credential_quota" || !before.Quota.NextRecoverAt.After(now) {
			t.Fatalf("unexpected precondition before reconcile: unavailable=%v status=%q err=%+v quota=%+v",
				before.Unavailable, before.Status, before.LastError, before.Quota)
		}

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: keptModel}})
		manager.ReconcileRegistryModelStates(ctx, authID)

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after ReconcileRegistryModelStates")
		}
		if !after.Unavailable || !after.Quota.Exceeded || after.Quota.Reason != "credential_quota" {
			t.Fatalf("expected active credential_quota to remain unavailable: unavailable=%v quota=%+v", after.Unavailable, after.Quota)
		}
		if after.Status != StatusError {
			t.Fatalf("auth.Status = %q, want %q while credential_quota is active", after.Status, StatusError)
		}
		if after.LastError == nil {
			t.Fatal("auth.LastError = nil, want preserved quota error")
		}
		if after.StatusMessage == "" {
			t.Fatal("auth.StatusMessage is empty, want preserved quota status message")
		}
	})

	t.Run("ErrorCodeForceCooldown preserved when dropped model pruned", func(t *testing.T) {
		t.Run("seeded via registry reconcile", func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			authID := "issue8874-reconcile-force-seeded"
			droppedModel := "issue8874-dropped-force-seeded"
			keptModel := "issue8874-kept-force-seeded"

			reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: keptModel}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })

			future := time.Now().Add(30 * time.Minute)
			auth := &Auth{
				ID:                  authID,
				Provider:            "codex",
				Status:              StatusError,
				StatusMessage:       "forced cooldown",
				Unavailable:         true,
				NextRetryAfter:      future,
				forceCooldownSeeded: true,
				forceCooldownUntil:  future,
				LastError: &Error{
					Code:       ErrorCodeForceCooldown,
					Message:    "forced cooldown",
					HTTPStatus: http.StatusTooManyRequests,
				},
				ModelStates: map[string]*ModelState{
					droppedModel: {Status: StatusActive},
				},
			}
			if _, errReg := manager.Register(ctx, auth); errReg != nil {
				t.Fatalf("Register error = %v", errReg)
			}

			manager.ReconcileRegistryModelStates(ctx, authID)

			after, okAfter := manager.GetByID(authID)
			if !okAfter || after == nil {
				t.Fatal("auth missing after ReconcileRegistryModelStates")
			}
			now := time.Now()
			if !after.Unavailable || !effectiveAuthForceUntil(after).After(now) {
				t.Fatalf("expected active force cooldown preserved: unavailable=%v forceUntil=%v",
					after.Unavailable, effectiveAuthForceUntil(after))
			}
			if after.Status != StatusError {
				t.Fatalf("auth.Status = %q, want %q", after.Status, StatusError)
			}
			if after.LastError == nil || after.LastError.Code != ErrorCodeForceCooldown {
				t.Fatalf("auth.LastError = %+v, want preserved %q", after.LastError, ErrorCodeForceCooldown)
			}
			if after.StatusMessage != "forced cooldown" {
				t.Fatalf("auth.StatusMessage = %q, want %q", after.StatusMessage, "forced cooldown")
			}
		})

		t.Run("unseeded direct reconcileAggregatedAuthState", func(t *testing.T) {
			now := time.Now()
			future := now.Add(30 * time.Minute)
			auth := &Auth{
				ID:             "issue8874-reconcile-force-unseeded",
				Provider:       "codex",
				Status:         StatusError,
				StatusMessage:  "forced cooldown",
				Unavailable:    true,
				NextRetryAfter: future,
				LastError: &Error{
					Code:       ErrorCodeForceCooldown,
					Message:    "forced cooldown",
					HTTPStatus: http.StatusTooManyRequests,
				},
			}

			reconcileAggregatedAuthState(auth, now)

			if !auth.Unavailable || !effectiveAuthForceUntil(auth).After(now) {
				t.Fatalf("expected unseeded force cooldown preserved: unavailable=%v forceUntil=%v",
					auth.Unavailable, effectiveAuthForceUntil(auth))
			}
			if auth.Status != StatusError {
				t.Fatalf("auth.Status = %q, want %q", auth.Status, StatusError)
			}
			if auth.LastError == nil || auth.LastError.Code != ErrorCodeForceCooldown {
				t.Fatalf("auth.LastError = %+v, want preserved %q", auth.LastError, ErrorCodeForceCooldown)
			}
			if auth.StatusMessage != "forced cooldown" {
				t.Fatalf("auth.StatusMessage = %q, want %q", auth.StatusMessage, "forced cooldown")
			}
		})
	})

	t.Run("publishOAuthModelAliasAndReconcileStates preserves credentialRetryAfter during alias migration", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-alias-validation-required"
		upstreamModel := "issue8874-alias-upstream"
		aliasModel := "issue8874-alias-legacy"

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: upstreamModel}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		future := time.Now().Add(30 * time.Minute)
		if _, errReg := manager.Register(ctx, &Auth{
			ID:                   authID,
			Provider:             "antigravity",
			Status:               StatusError,
			StatusMessage:        "VALIDATION_REQUIRED",
			Unavailable:          true,
			NextRetryAfter:       future,
			credentialRetryAfter: future,
			LastError: &Error{
				HTTPStatus: http.StatusForbidden,
				Code:       "validation_required",
				Message:    "VALIDATION_REQUIRED",
			},
			ModelStates: map[string]*ModelState{
				aliasModel: {Status: StatusActive},
			},
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			"antigravity": {{Name: upstreamModel, Alias: aliasModel}},
		})

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after SetOAuthModelAlias")
		}
		if !after.Unavailable || !after.NextRetryAfter.After(time.Now()) {
			t.Fatalf("expected credential lockout preserved after alias reconciliation: unavailable=%v nextRetry=%v",
				after.Unavailable, after.NextRetryAfter)
		}
		if after.Status != StatusError {
			t.Fatalf("auth.Status = %q, want %q", after.Status, StatusError)
		}
		if after.LastError == nil || after.LastError.Code != "validation_required" {
			t.Fatalf("auth.LastError = %+v, want preserved validation_required error", after.LastError)
		}
		if after.StatusMessage != "VALIDATION_REQUIRED" {
			t.Fatalf("auth.StatusMessage = %q, want %q", after.StatusMessage, "VALIDATION_REQUIRED")
		}
	})

	t.Run("control: pruning last errored model without credential lockout resets to StatusActive", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-reconcile-control"
		droppedModel := "issue8874-control-dropped"
		keptModel := "issue8874-control-kept"

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{
			{ID: droppedModel},
			{ID: keptModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "antigravity",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 10 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "antigravity",
			Model:      droppedModel,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit_exceeded",
				Message:    "model quota exceeded",
			},
		})

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: keptModel}})
		manager.ReconcileRegistryModelStates(ctx, authID)

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after ReconcileRegistryModelStates")
		}
		if after.Unavailable {
			t.Fatalf("auth.Unavailable = true, want false after pruning last errored model")
		}
		if after.Status != StatusActive {
			t.Fatalf("auth.Status = %q, want %q", after.Status, StatusActive)
		}
		if after.LastError != nil || after.StatusMessage != "" {
			t.Fatalf("expected cleared error/message, got err=%+v msg=%q", after.LastError, after.StatusMessage)
		}
	})
}

func TestProviderHelpers_CanonicalSchedulingProviderAndExecutorKey_Issue8874(t *testing.T) {
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("normalizeProviders canonicalizes and deduplicates kimi aliases", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		got := manager.normalizeProviders([]string{" Kimi.AI ", "kimi-ai", "kimi.com", "KIMI", "Claude"})
		want := []string{"kimi-ai", "kimi", "claude"}
		if !slices.Equal(got, want) {
			t.Fatalf("normalizeProviders() = %v, want %v", got, want)
		}
	})

	t.Run("retryAllowedForRequest and closestCooldownWaitWithAttemptedForRequest match kimi aliases", func(t *testing.T) {
		model := "issue8874-kimi-retry-model"
		recoverAt := time.Now().Add(20 * time.Second)

		authAI := &Auth{
			ID:       "issue8874-retry-kimi-ai",
			Provider: "kimi-ai",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				model: {
					Status:         StatusError,
					Unavailable:    true,
					NextRetryAfter: recoverAt,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "quota",
						NextRecoverAt: recoverAt,
					},
				},
			},
		}
		authCom := &Auth{
			ID:       "issue8874-retry-kimi-com",
			Provider: "kimi",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				model: {
					Status:         StatusError,
					Unavailable:    true,
					NextRetryAfter: recoverAt,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "quota",
						NextRecoverAt: recoverAt,
					},
				},
			},
		}

		reg.RegisterClient(authAI.ID, authAI.Provider, []*registry.ModelInfo{{ID: model}})
		reg.RegisterClient(authCom.ID, authCom.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() {
			reg.UnregisterClient(authAI.ID)
			reg.UnregisterClient(authCom.ID)
		})

		mgrAI := NewManager(nil, nil, nil)
		if _, errReg := mgrAI.Register(ctx, authAI); errReg != nil {
			t.Fatalf("Register kimi-ai error = %v", errReg)
		}
		if !mgrAI.retryAllowedForRequest(ctx, 0, []string{"kimi.ai"}, model, authSelectionEligibility{}, "", 3) {
			t.Fatal("retryAllowedForRequest([kimi.ai]) = false, want true")
		}
		if wait, found := mgrAI.closestCooldownWaitWithAttemptedForRequest(ctx, []string{"kimi.ai"}, model, 0, authSelectionEligibility{}, "", 3, http.StatusTooManyRequests, nil); !found || wait <= 0 {
			t.Fatalf("closestCooldownWaitWithAttemptedForRequest([kimi.ai]) = (%v, %v), want (wait>0, true)", wait, found)
		}
		if mgrAI.retryAllowedForRequest(ctx, 0, []string{"kimi.com"}, model, authSelectionEligibility{}, "", 3) {
			t.Fatal("retryAllowedForRequest([kimi.com]) = true on kimi-ai-only manager, want false")
		}

		mgrCom := NewManager(nil, nil, nil)
		if _, errReg := mgrCom.Register(ctx, authCom); errReg != nil {
			t.Fatalf("Register kimi error = %v", errReg)
		}
		if !mgrCom.retryAllowedForRequest(ctx, 0, []string{"kimi.com"}, model, authSelectionEligibility{}, "", 3) {
			t.Fatal("retryAllowedForRequest([kimi.com]) = false, want true")
		}
		if wait, found := mgrCom.closestCooldownWaitWithAttemptedForRequest(ctx, []string{"kimi.com"}, model, 0, authSelectionEligibility{}, "", 3, http.StatusTooManyRequests, nil); !found || wait <= 0 {
			t.Fatalf("closestCooldownWaitWithAttemptedForRequest([kimi.com]) = (%v, %v), want (wait>0, true)", wait, found)
		}
		if mgrCom.retryAllowedForRequest(ctx, 0, []string{"kimi.ai"}, model, authSelectionEligibility{}, "", 3) {
			t.Fatal("retryAllowedForRequest([kimi.ai]) = true on kimi-only manager, want false")
		}
	})

	t.Run("AvailableProviders and HasProviderAuth resolve executorKeyFromAuth", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		auths := []*Auth{
			{
				ID:       "issue8874-compat-attr",
				Provider: "openai-compatibility",
				Status:   StatusActive,
				Attributes: map[string]string{
					"compat_name":  "Review",
					"provider_key": "review",
				},
			},
			{
				ID:       "issue8874-compat-label",
				Provider: "openai-compatibility",
				Label:    "CustomLabel",
				Status:   StatusActive,
			},
			{
				ID:       "issue8874-kimi-ai-dot",
				Provider: "kimi.ai",
				Status:   StatusActive,
			},
			{
				ID:       "issue8874-kimi-com-dot",
				Provider: "kimi.com",
				Status:   StatusActive,
			},
		}
		for _, a := range auths {
			if _, errReg := manager.Register(ctx, a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
		}

		gotProviders := manager.AvailableProviders()
		wantProviders := []string{"kimi", "kimi-ai", "openai-compatible-customlabel", "openai-compatible-review"}
		if !slices.Equal(gotProviders, wantProviders) {
			t.Fatalf("AvailableProviders() = %v, want %v", gotProviders, wantProviders)
		}

		for _, provider := range []string{"openai-compatible-review", "openai-compatible-customlabel", "kimi.ai", "kimi-ai", "kimi.com", "kimi"} {
			if !manager.HasProviderAuth(provider) {
				t.Errorf("HasProviderAuth(%q) = false, want true", provider)
			}
		}
		if manager.HasProviderAuth("openai-compatibility") {
			t.Error("HasProviderAuth(openai-compatibility) = true, want false when all compat auths map to custom keys")
		}
	})

	t.Run("LookupSessionAffinity canonicalizes provider aliases and resolves openai-compatibility keys", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelector(nil)
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)

		authKimiAI := &Auth{ID: "issue8874-aff-kimi-ai", Provider: "kimi-ai", Status: StatusActive}
		authKimiAIAlt := &Auth{ID: "issue8874-aff-kimi-ai-alt", Provider: "kimi.ai", Status: StatusActive}
		authKimiCom := &Auth{ID: "issue8874-aff-kimi-com", Provider: "kimi.com", Status: StatusActive}
		authCompatAttr := &Auth{
			ID:       "issue8874-aff-compat-attr",
			Provider: "openai-compatibility",
			Status:   StatusActive,
			Attributes: map[string]string{
				"compat_name":  "Review",
				"provider_key": "review",
			},
		}
		authCompatLabel := &Auth{
			ID:       "issue8874-aff-compat-label",
			Provider: "openai-compatibility",
			Label:    "CustomLabel",
			Status:   StatusActive,
		}
		for _, a := range []*Auth{authKimiAI, authKimiAIAlt, authKimiCom, authCompatAttr, authCompatLabel} {
			a.EnsureIndex()
			if _, errReg := manager.Register(ctx, a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
		}

		bindOpts := func(sessionID string) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Headers:  map[string][]string{"X-Claude-Code-Session-Id": {sessionID}},
				Metadata: make(map[string]any),
			}
		}

		if picked, errPick := selector.Pick(ctx, "kimi-ai", "kimi-k2", bindOpts("sess-kimi-ai"), []*Auth{authKimiAI}); errPick != nil || picked.ID != authKimiAI.ID {
			t.Fatalf("Pick(kimi-ai) = (%v, %v), want %q", picked, errPick, authKimiAI.ID)
		}
		if picked, errPick := selector.Pick(ctx, "mixed", "kimi-k2", bindOpts("sess-kimi-com"), []*Auth{authKimiCom}); errPick != nil || picked.ID != authKimiCom.ID {
			t.Fatalf("Pick(mixed/kimi-com) = (%v, %v), want %q", picked, errPick, authKimiCom.ID)
		}
		if picked, errPick := selector.Pick(ctx, "mixed", "review-model", bindOpts("sess-compat-attr"), []*Auth{authCompatAttr}); errPick != nil || picked.ID != authCompatAttr.ID {
			t.Fatalf("Pick(mixed/compat-attr) = (%v, %v), want %q", picked, errPick, authCompatAttr.ID)
		}
		if picked, errPick := selector.Pick(ctx, "openai-compatible-customlabel", "label-model", bindOpts("sess-compat-label"), []*Auth{authCompatLabel}); errPick != nil || picked.ID != authCompatLabel.ID {
			t.Fatalf("Pick(compat-label) = (%v, %v), want %q", picked, errPick, authCompatLabel.ID)
		}
		if picked, errPick := selector.Pick(ctx, "kimi.ai", "kimi-k2", bindOpts("sess-kimi-ai-raw"), []*Auth{authKimiAI}); errPick != nil || picked.ID != authKimiAI.ID {
			t.Fatalf("Pick(kimi.ai raw) = (%v, %v), want %q", picked, errPick, authKimiAI.ID)
		}
		if picked, errPick := selector.Pick(ctx, "kimi.ai", "kimi-k2", bindOpts("sess-kimi-ai-ambiguous"), []*Auth{authKimiAI}); errPick != nil || picked.ID != authKimiAI.ID {
			t.Fatalf("Pick(kimi.ai ambiguous direct) = (%v, %v), want %q", picked, errPick, authKimiAI.ID)
		}
		if picked, errPick := selector.Pick(ctx, "mixed", "kimi-k2", bindOpts("sess-kimi-ai-ambiguous"), []*Auth{authKimiAIAlt}); errPick != nil || picked.ID != authKimiAIAlt.ID {
			t.Fatalf("Pick(mixed ambiguous) = (%v, %v), want %q", picked, errPick, authKimiAIAlt.ID)
		}

		cases := []struct {
			name       string
			provider   string
			model      string
			sessionID  string
			wantStatus string
			wantAuthID string
		}{
			{name: "kimi.ai alias hits kimi-ai binding", provider: "kimi.ai", model: "kimi-k2", sessionID: "sess-kimi-ai", wantStatus: "bound", wantAuthID: authKimiAI.ID},
			{name: "kimi-ai mixed-case hits kimi-ai binding", provider: " KIMI-AI ", model: "kimi-k2", sessionID: "sess-kimi-ai", wantStatus: "bound", wantAuthID: authKimiAI.ID},
			{name: "kimi.com alias does not match kimi-ai binding", provider: "kimi.com", model: "kimi-k2", sessionID: "sess-kimi-ai", wantStatus: "unbound"},
			{name: "kimi canonical hits mixed kimi.com auth binding", provider: "kimi", model: "kimi-k2", sessionID: "sess-kimi-com", wantStatus: "bound", wantAuthID: authKimiCom.ID},
			{name: "kimi.com alias hits mixed kimi.com auth binding", provider: "kimi.com", model: "kimi-k2", sessionID: "sess-kimi-com", wantStatus: "bound", wantAuthID: authKimiCom.ID},
			{name: "kimi.ai alias does not match kimi.com binding", provider: "kimi.ai", model: "kimi-k2", sessionID: "sess-kimi-com", wantStatus: "unbound"},
			{name: "compat attrs key hits mixed openai-compatibility binding", provider: "openai-compatible-review", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "bound", wantAuthID: authCompatAttr.ID},
			{name: "raw openai-compatibility does not match custom compat key", provider: "openai-compatibility", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "unbound"},
			{name: "compat label key hits direct binding", provider: "openai-compatible-customlabel", model: "label-model", sessionID: "sess-compat-label", wantStatus: "bound", wantAuthID: authCompatLabel.ID},
			{name: "compat label key mixed case hits direct binding", provider: " OpenAI-Compatible-CustomLabel ", model: "label-model", sessionID: "sess-compat-label", wantStatus: "bound", wantAuthID: authCompatLabel.ID},
			{name: "mixed with whitespace/case hits mixed binding", provider: " Mixed ", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "bound", wantAuthID: authCompatAttr.ID},
			{name: "alias kimi.ai binding resolves via kimi.ai lookup", provider: "kimi.ai", model: "kimi-k2", sessionID: "sess-kimi-ai-raw", wantStatus: "bound", wantAuthID: authKimiAI.ID},
			{name: "alias kimi.ai binding resolves via canonical kimi-ai lookup", provider: "kimi-ai", model: "kimi-k2", sessionID: "sess-kimi-ai-raw", wantStatus: "bound", wantAuthID: authKimiAI.ID},
			{name: "direct alias binding plus different mixed binding reports ambiguous via canonical key", provider: "kimi-ai", model: "kimi-k2", sessionID: "sess-kimi-ai-ambiguous", wantStatus: "ambiguous"},
			{name: "direct alias binding plus different mixed binding reports ambiguous via alias key", provider: "kimi.ai", model: "kimi-k2", sessionID: "sess-kimi-ai-ambiguous", wantStatus: "ambiguous"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, status := manager.LookupSessionAffinity(tc.provider, tc.model, tc.sessionID)
				if status != tc.wantStatus {
					t.Fatalf("LookupSessionAffinity(%q, %q, %q) status = %q (auth=%v), want %q",
						tc.provider, tc.model, tc.sessionID, status, got, tc.wantStatus)
				}
				if tc.wantAuthID == "" {
					if got != nil {
						t.Fatalf("LookupSessionAffinity(%q, %q, %q) auth = %v, want nil",
							tc.provider, tc.model, tc.sessionID, got)
					}
					return
				}
				if got == nil || got.ID != tc.wantAuthID {
					t.Fatalf("LookupSessionAffinity(%q, %q, %q) auth = %v, want %q",
						tc.provider, tc.model, tc.sessionID, got, tc.wantAuthID)
				}
			})
		}
	})
}
