package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func bindIssue9316FileSnapshot(t *testing.T, path string, raw []byte, auth *Auth) *Auth {
	t.Helper()
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("write auth file %s: %v", path, errWrite)
	}
	auth.BindFileSnapshot(path, raw)
	return auth
}

func TestIssue9316_FileSnapshotDisableAndReenablePreservesQuotaObservation(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-user.json")

	manager := NewManager(nil, nil, nil)
	initial := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-1","refresh_token":"rt-1","disabled":false}`), &Auth{
		ID:       "claude-user.json",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "alice@example.com",
			"account_uuid":      "acct-1",
			"organization_uuid": "org-1",
			"access_token":      "tok-1",
			"refresh_token":     "rt-1",
			"disabled":          false,
		},
	})
	if _, errRegister := manager.Register(ctx, initial); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	reqCtx := internallogging.WithResponseHeadersHolder(ctx)
	internallogging.SetResponseHeaders(reqCtx, http.Header{
		"Anthropic-Ratelimit-Unified-Status":         []string{"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.42"},
		"Anthropic-Ratelimit-Unified-7d-Utilization": []string{"0.15"},
	})
	manager.MarkResult(reqCtx, Result{
		AuthID:   initial.ID,
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Success:  true,
	})

	observed, okObserved := manager.GetByID(initial.ID)
	if !okObserved || observed == nil || observed.Quota.ObservedAt.IsZero() {
		t.Fatalf("expected recorded quota observation after MarkResult, got %#v", observed)
	}
	wantObservedAt := observed.Quota.ObservedAt

	// Step 1: disable via file snapshot reload.
	disabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-1","refresh_token":"rt-1","disabled":true}`), &Auth{
		ID:       initial.ID,
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "alice@example.com",
			"account_uuid":      "acct-1",
			"organization_uuid": "org-1",
			"access_token":      "tok-1",
			"refresh_token":     "rt-1",
			"disabled":          true,
		},
	})
	afterDisable, errDisable := manager.Update(ctx, disabledSnap)
	if errDisable != nil {
		t.Fatalf("Update(disable) error = %v", errDisable)
	}
	if !afterDisable.Disabled || afterDisable.Status != StatusDisabled {
		t.Fatalf("afterDisable state = (disabled=%v, status=%q), want disabled", afterDisable.Disabled, afterDisable.Status)
	}
	if !afterDisable.Quota.ObservedAt.Equal(wantObservedAt) {
		t.Fatalf("afterDisable Quota.ObservedAt = %v, want %v", afterDisable.Quota.ObservedAt, wantObservedAt)
	}
	if got := afterDisable.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"]; got != "0.42" {
		t.Fatalf("afterDisable Quota.Signals = %#v, want 5h utilization 0.42", afterDisable.Quota.Signals)
	}

	// Mutating the returned snapshot's Signals must not alias live manager state.
	afterDisable.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] = "mutated"

	// Step 2: another file snapshot reload while disabled (e.g. non-credential edit).
	stillDisabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-1","refresh_token":"rt-1","prefix":"pfx-1","disabled":true}`), &Auth{
		ID:       initial.ID,
		Provider: "claude",
		Prefix:   "pfx-1",
		Disabled: true,
		Status:   StatusDisabled,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "alice@example.com",
			"account_uuid":      "acct-1",
			"organization_uuid": "org-1",
			"access_token":      "tok-1",
			"refresh_token":     "rt-1",
			"prefix":            "pfx-1",
			"disabled":          true,
		},
	})
	afterReloadDisabled, errReloadDisabled := manager.Update(ctx, stillDisabledSnap)
	if errReloadDisabled != nil {
		t.Fatalf("Update(still disabled) error = %v", errReloadDisabled)
	}
	if !afterReloadDisabled.Quota.ObservedAt.Equal(wantObservedAt) || afterReloadDisabled.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.42" {
		t.Fatalf("afterReloadDisabled lost or corrupted observation: %#v", afterReloadDisabled.Quota)
	}

	// Step 3: re-enable via file snapshot reload.
	reenabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-1","refresh_token":"rt-1","prefix":"pfx-1","disabled":false}`), &Auth{
		ID:       initial.ID,
		Provider: "claude",
		Prefix:   "pfx-1",
		Disabled: false,
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "alice@example.com",
			"account_uuid":      "acct-1",
			"organization_uuid": "org-1",
			"access_token":      "tok-1",
			"refresh_token":     "rt-1",
			"prefix":            "pfx-1",
			"disabled":          false,
		},
	})
	afterReenable, errReenable := manager.Update(ctx, reenabledSnap)
	if errReenable != nil {
		t.Fatalf("Update(re-enable) error = %v", errReenable)
	}
	if afterReenable.Disabled || afterReenable.Status != StatusActive {
		t.Fatalf("afterReenable state = (disabled=%v, status=%q), want active", afterReenable.Disabled, afterReenable.Status)
	}
	if !afterReenable.Quota.ObservedAt.Equal(wantObservedAt) {
		t.Fatalf("afterReenable Quota.ObservedAt = %v, want %v", afterReenable.Quota.ObservedAt, wantObservedAt)
	}
	if got := afterReenable.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"]; got != "0.42" {
		t.Fatalf("afterReenable Quota.Signals = %#v, want 5h utilization 0.42", afterReenable.Quota.Signals)
	}

	// Step 4: StatusDisabled without Disabled=true (and recovery back to StatusActive) also keeps observation.
	statusDisabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-1","refresh_token":"rt-1","prefix":"pfx-2","disabled":false}`), &Auth{
		ID:       initial.ID,
		Provider: "claude",
		Prefix:   "pfx-2",
		Disabled: false,
		Status:   StatusDisabled,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":              "claude",
			"email":             "alice@example.com",
			"account_uuid":      "acct-1",
			"organization_uuid": "org-1",
			"access_token":      "tok-1",
			"refresh_token":     "rt-1",
			"prefix":            "pfx-2",
			"disabled":          false,
		},
	})
	afterStatusDisabled, errStatusDisabled := manager.Update(ctx, statusDisabledSnap)
	if errStatusDisabled != nil {
		t.Fatalf("Update(StatusDisabled) error = %v", errStatusDisabled)
	}
	if !afterStatusDisabled.Quota.ObservedAt.Equal(wantObservedAt) || afterStatusDisabled.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.42" {
		t.Fatalf("StatusDisabled transition lost observation: %#v", afterStatusDisabled.Quota)
	}
}

func TestIssue9316_DisableClearsCooldownAndModelStatesWhileKeepingObservation(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-cooling.json")
	observedAt := time.Unix(1787279282, 0).UTC()
	recoverAt := time.Now().Add(time.Hour)

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(ctx, &Auth{
		ID:             "claude-cooling.json",
		Provider:       "claude",
		Status:         StatusError,
		StatusMessage:  "quota exceeded",
		Unavailable:    true,
		NextRetryAfter: recoverAt,
		Metadata: map[string]any{
			"type":          "claude",
			"email":         "alice@example.com",
			"access_token":  "tok-1",
			"refresh_token": "rt-1",
		},
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: recoverAt,
			BackoffLevel:  3,
			ObservedAt:    observedAt,
			Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status": "rejected",
			},
			cooldownSignals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status": "rejected",
			},
			cooldownEvaluated: true,
		},
		ModelStates: map[string]*ModelState{
			"claude-sonnet-4-6": {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: recoverAt,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: recoverAt,
					BackoffLevel:  2,
				},
			},
		},
	}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	disabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","access_token":"tok-1","refresh_token":"rt-1","disabled":true}`), &Auth{
		ID:       "claude-cooling.json",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":          "claude",
			"email":         "alice@example.com",
			"access_token":  "tok-1",
			"refresh_token": "rt-1",
			"disabled":      true,
		},
	})
	afterDisable, errDisable := manager.Update(ctx, disabledSnap)
	if errDisable != nil {
		t.Fatalf("Update(disable) error = %v", errDisable)
	}
	if afterDisable.Quota.Exceeded || afterDisable.Quota.Reason != "" || !afterDisable.Quota.NextRecoverAt.IsZero() || afterDisable.Quota.BackoffLevel != 0 {
		t.Fatalf("disable inherited cooldown fields: %#v", afterDisable.Quota)
	}
	if len(afterDisable.ModelStates) != 0 {
		t.Fatalf("disable inherited stale ModelStates: %#v", afterDisable.ModelStates)
	}
	if !afterDisable.Quota.ObservedAt.Equal(observedAt) || afterDisable.Quota.Signals["Anthropic-Ratelimit-Unified-Status"] != "rejected" {
		t.Fatalf("disable lost passive quota observation: %#v", afterDisable.Quota)
	}

	reenabledSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","access_token":"tok-1","refresh_token":"rt-1","disabled":false}`), &Auth{
		ID:       "claude-cooling.json",
		Provider: "claude",
		Disabled: false,
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":          "claude",
			"email":         "alice@example.com",
			"access_token":  "tok-1",
			"refresh_token": "rt-1",
			"disabled":      false,
		},
	})
	afterReenable, errReenable := manager.Update(ctx, reenabledSnap)
	if errReenable != nil {
		t.Fatalf("Update(re-enable) error = %v", errReenable)
	}
	if afterReenable.Unavailable || afterReenable.Quota.Exceeded || !afterReenable.NextRetryAfter.IsZero() || len(afterReenable.ModelStates) != 0 {
		t.Fatalf("re-enable revived cooldown or ModelStates: unavailable=%v retry=%v quota=%#v models=%#v", afterReenable.Unavailable, afterReenable.NextRetryAfter, afterReenable.Quota, afterReenable.ModelStates)
	}
	if !afterReenable.Quota.ObservedAt.Equal(observedAt) || afterReenable.Quota.Signals["Anthropic-Ratelimit-Unified-Status"] != "rejected" {
		t.Fatalf("re-enable lost passive quota observation: %#v", afterReenable.Quota)
	}
}

func TestIssue9316_ModifyDisableFollowedByFileSnapshotReloadPreservesObservation(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-modify.json")
	observedAt := time.Unix(1787279300, 0).UTC()

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(ctx, &Auth{
		ID:       "codex-modify.json",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "codex",
			"email":         "codex@example.com",
			"account_id":    "acct-codex-1",
			"access_token":  "tok-1",
			"refresh_token": "rt-1",
		},
		Quota: QuotaState{
			ObservedAt: observedAt,
			Signals: map[string]string{
				"X-Codex-Primary-Used-Percent": "37",
			},
		},
	}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	modified, committed, errModify := manager.Modify(ctx, "codex-modify.json", 0, func(current *Auth) error {
		current.Disabled = true
		current.Status = StatusDisabled
		current.Metadata["disabled"] = true
		return nil
	})
	if errModify != nil || !committed || modified == nil {
		t.Fatalf("Modify(disable) = (%v, %v, %v)", modified, committed, errModify)
	}
	if !modified.Quota.ObservedAt.Equal(observedAt) || modified.Quota.Signals["X-Codex-Primary-Used-Percent"] != "37" {
		t.Fatalf("Modify(disable) lost observation: %#v", modified.Quota)
	}

	// Simulate watcher reloading the persisted disabled file from disk.
	reloadSnap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"codex","email":"codex@example.com","account_id":"acct-codex-1","access_token":"tok-1","refresh_token":"rt-1","disabled":true}`), &Auth{
		ID:       "codex-modify.json",
		Provider: "codex",
		Disabled: true,
		Status:   StatusDisabled,
		Attributes: map[string]string{
			AttributePath: path,
		},
		Metadata: map[string]any{
			"type":          "codex",
			"email":         "codex@example.com",
			"account_id":    "acct-codex-1",
			"access_token":  "tok-1",
			"refresh_token": "rt-1",
			"disabled":      true,
		},
	})
	afterReload, errReload := manager.Update(ctx, reloadSnap)
	if errReload != nil {
		t.Fatalf("Update(reload) error = %v", errReload)
	}
	if !afterReload.Quota.ObservedAt.Equal(observedAt) || afterReload.Quota.Signals["X-Codex-Primary-Used-Percent"] != "37" {
		t.Fatalf("watcher reload while disabled lost observation: %#v", afterReload.Quota)
	}
}

func TestIssue9316_QuotaObservationAccountBoundaryAndFreshness(t *testing.T) {
	observedAt := time.Unix(1787279400, 0).UTC()
	newerAt := observedAt.Add(time.Minute)
	olderAt := observedAt.Add(-time.Minute)

	t.Run("same account with rotated tokens keeps observation", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		dir := t.TempDir()
		path := filepath.Join(dir, "claude-rotated.json")
		manager := NewManager(nil, nil, nil)
		if _, errRegister := manager.Register(ctx, &Auth{
			ID:       "claude-rotated.json",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":              "claude",
				"email":             "Alice@Example.com",
				"account_uuid":      "acct-1",
				"organization_uuid": "org-1",
				"access_token":      "tok-old",
				"refresh_token":     "rt-old",
			},
			Quota: QuotaState{
				ObservedAt: observedAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.5"},
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		snap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","account_uuid":"acct-1","organization_uuid":"org-1","access_token":"tok-new","refresh_token":"rt-new","disabled":true}`), &Auth{
			ID:       "claude-rotated.json",
			Provider: "claude",
			Disabled: true,
			Status:   StatusDisabled,
			Attributes: map[string]string{
				AttributePath: path,
			},
			Metadata: map[string]any{
				"type":              "claude",
				"email":             "alice@example.com",
				"account_uuid":      "acct-1",
				"organization_uuid": "org-1",
				"access_token":      "tok-new",
				"refresh_token":     "rt-new",
				"disabled":          true,
			},
		})
		updated, errUpdate := manager.Update(ctx, snap)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if !updated.Quota.ObservedAt.Equal(observedAt) || updated.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.5" {
			t.Fatalf("same-account token rotation lost observation: %#v", updated.Quota)
		}
	})

	t.Run("newer and older incoming observations obey mergeQuotaObservation ordering", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		manager := NewManager(nil, nil, nil)
		if _, errRegister := manager.Register(ctx, &Auth{
			ID:       "claude-freshness.json",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"email":         "alice@example.com",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
			},
			Quota: QuotaState{
				ObservedAt: observedAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.5"},
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		// Older incoming observation must not replace existing observation.
		afterOlder, errOlder := manager.Update(ctx, &Auth{
			ID:       "claude-freshness.json",
			Provider: "claude",
			Disabled: true,
			Status:   StatusDisabled,
			Metadata: map[string]any{
				"email":         "alice@example.com",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
			},
			Quota: QuotaState{
				ObservedAt: olderAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.1"},
			},
		})
		if errOlder != nil {
			t.Fatalf("Update(older) error = %v", errOlder)
		}
		if !afterOlder.Quota.ObservedAt.Equal(observedAt) || afterOlder.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.5" {
			t.Fatalf("older observation replaced newer one: %#v", afterOlder.Quota)
		}

		// Newer incoming observation must win even on disabled transition.
		afterNewer, errNewer := manager.Update(ctx, &Auth{
			ID:       "claude-freshness.json",
			Provider: "claude",
			Disabled: false,
			Status:   StatusActive,
			Metadata: map[string]any{
				"email":         "alice@example.com",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
			},
			Quota: QuotaState{
				ObservedAt: newerAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.8"},
			},
		})
		if errNewer != nil {
			t.Fatalf("Update(newer) error = %v", errNewer)
		}
		if !afterNewer.Quota.ObservedAt.Equal(newerAt) || afterNewer.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.8" {
			t.Fatalf("newer observation did not win: %#v", afterNewer.Quota)
		}
	})

	mismatchCases := []struct {
		name     string
		existing *Auth
		incoming *Auth
	}{
		{
			name: "different email",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"email": "bob@example.com", "access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
		{
			name: "different claude organization_uuid with same email",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "organization_uuid": "org-1", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"email": "alice@example.com", "organization_uuid": "org-2", "access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
		{
			name: "different codex account_id with same email",
			existing: &Auth{
				ID: "a.json", Provider: "codex", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "account_id": "acct-1", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "codex", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"email": "alice@example.com", "account_id": "acct-2", "access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
		{
			name: "different devin org_id",
			existing: &Auth{
				ID: "a.json", Provider: "devin", Status: StatusActive,
				Metadata: map[string]any{"user_id": "u-1", "org_id": "org-1", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "devin", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"user_id": "u-1", "org_id": "org-2", "access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
		{
			name: "different provider",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "access_token": "tok-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "codex", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"email": "alice@example.com", "access_token": "tok-1"},
			},
		},
		{
			name: "different auth kind",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: true, Status: StatusDisabled,
				Attributes: map[string]string{AttributeAPIKey: "sk-ant-1"},
				Metadata:   map[string]any{"email": "alice@example.com"},
			},
		},
		{
			name: "different base_url",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "base_url": "https://api-a.example", "access_token": "tok-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"email": "alice@example.com", "base_url": "https://api-b.example", "access_token": "tok-1"},
			},
		},
		{
			name: "anonymous credential replaced with different tokens",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
		{
			name: "anonymous devin session_token replaced with different session_token",
			existing: &Auth{
				ID: "a.json", Provider: "devin", Status: StatusActive,
				Metadata: map[string]any{"session_token": "devin-sess-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "devin", Disabled: true, Status: StatusDisabled,
				Metadata: map[string]any{"session_token": "devin-sess-2"},
			},
		},
		{
			name: "anonymous devin attribute token replaced with different token",
			existing: &Auth{
				ID: "a.json", Provider: "devin", Status: StatusActive,
				Attributes: map[string]string{"token": "devin-attr-tok-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "devin", Disabled: true, Status: StatusDisabled,
				Attributes: map[string]string{"token": "devin-attr-tok-2"},
			},
		},
		{
			name: "active file snapshot replaced with different account must not leak observation",
			existing: &Auth{
				ID: "a.json", Provider: "claude", Status: StatusActive,
				Metadata: map[string]any{"email": "alice@example.com", "access_token": "tok-1", "refresh_token": "rt-1"},
			},
			incoming: &Auth{
				ID: "a.json", Provider: "claude", Disabled: false, Status: StatusActive,
				Metadata: map[string]any{"email": "bob@example.com", "access_token": "tok-2", "refresh_token": "rt-2"},
			},
		},
	}

	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSkipPersist(context.Background())
			dir := t.TempDir()
			path := filepath.Join(dir, "a.json")
			manager := NewManager(nil, nil, nil)

			existing := tc.existing.Clone()
			existing.Quota = QuotaState{
				ObservedAt: observedAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.9"},
			}
			if _, errRegister := manager.Register(ctx, existing); errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}

			incoming := tc.incoming.Clone()
			if incoming.Attributes == nil {
				incoming.Attributes = map[string]string{}
			}
			incoming.Attributes[AttributePath] = path
			bindIssue9316FileSnapshot(t, path, []byte(`{"replaced":true}`), incoming)

			updated, errUpdate := manager.Update(ctx, incoming)
			if errUpdate != nil {
				t.Fatalf("Update() error = %v", errUpdate)
			}
			if !updated.Quota.ObservedAt.IsZero() || len(updated.Quota.Signals) != 0 {
				t.Fatalf("mismatched account inherited quota observation: %#v", updated.Quota)
			}
		})
	}

	t.Run("explicit auth_kind added on file reload keeps observation for access_token-only credential", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		dir := t.TempDir()
		path := filepath.Join(dir, "claude-access-only.json")
		manager := NewManager(nil, nil, nil)
		if _, errRegister := manager.Register(ctx, &Auth{
			ID:       "claude-access-only.json",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token": "tok-only-1",
			},
			Quota: QuotaState{
				ObservedAt: observedAt,
				Signals:    map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.33"},
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		snap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","access_token":"tok-only-1","disabled":true}`), &Auth{
			ID:       "claude-access-only.json",
			Provider: "claude",
			Disabled: true,
			Status:   StatusDisabled,
			Attributes: map[string]string{
				AttributePath:     path,
				AttributeAuthKind: AuthKindOAuth,
			},
			Metadata: map[string]any{
				"type":         "claude",
				"auth_kind":    AuthKindOAuth,
				"access_token": "tok-only-1",
				"disabled":     true,
			},
		})
		updated, errUpdate := manager.Update(ctx, snap)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if !updated.Quota.ObservedAt.Equal(observedAt) || updated.Quota.Signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.33" {
			t.Fatalf("explicit auth_kind normalization dropped observation: %#v", updated.Quota)
		}
	})

	t.Run("active update preserves cooldownEvaluated false fallback for Claude unified signals", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		dir := t.TempDir()
		path := filepath.Join(dir, "claude-legacy-cooldown.json")
		now := time.Now()
		recoverAt := now.Add(2 * time.Hour)
		manager := NewManager(nil, nil, nil)

		if _, errRegister := manager.Register(ctx, &Auth{
			ID:             "claude-legacy-cooldown.json",
			Provider:       "claude",
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: recoverAt,
			Metadata: map[string]any{
				"email":        "alice@example.com",
				"access_token": "tok-1",
			},
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: recoverAt,
				ObservedAt:    observedAt,
				Signals: map[string]string{
					"Anthropic-Ratelimit-Unified-Status":               "rejected",
					"Anthropic-Ratelimit-Unified-Representative-Claim": "seven_day",
					"Anthropic-Ratelimit-Unified-7d-Status":            "rejected",
					"Anthropic-Ratelimit-Unified-7d-Reset":             "1787695200",
					"Anthropic-Ratelimit-Unified-5h-Status":            "allowed",
					"Anthropic-Ratelimit-Unified-5h-Utilization":       "0.12",
				},
				cooldownEvaluated: false,
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		before, _ := manager.GetByID("claude-legacy-cooldown.json")
		okBefore, sigBefore := claudeUnifiedCooldownForAuth(before, "claude-sonnet-4-6", now)
		if !okBefore || sigBefore["Anthropic-Ratelimit-Unified-7d-Status"] != "rejected" {
			t.Fatalf("before update claudeUnifiedCooldownForAuth = (%v, %#v), want rejected 7d signals", okBefore, sigBefore)
		}

		snap := bindIssue9316FileSnapshot(t, path, []byte(`{"type":"claude","email":"alice@example.com","access_token":"tok-1","prefix":"pfx-updated"}`), &Auth{
			ID:       "claude-legacy-cooldown.json",
			Provider: "claude",
			Prefix:   "pfx-updated",
			Status:   StatusActive,
			Attributes: map[string]string{
				AttributePath: path,
			},
			Metadata: map[string]any{
				"type":         "claude",
				"email":        "alice@example.com",
				"access_token": "tok-1",
				"prefix":       "pfx-updated",
			},
		})
		after, errUpdate := manager.Update(ctx, snap)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if after.Quota.cooldownEvaluated {
			t.Fatal("Update() flipped Quota.cooldownEvaluated from false to true")
		}
		okAfter, sigAfter := claudeUnifiedCooldownForAuth(after, "claude-sonnet-4-6", now)
		if !okAfter || sigAfter["Anthropic-Ratelimit-Unified-7d-Status"] != "rejected" || sigAfter["Anthropic-Ratelimit-Unified-Representative-Claim"] != "seven_day" {
			t.Fatalf("after update claudeUnifiedCooldownForAuth = (%v, %#v), want preserved rejected 7d signals", okAfter, sigAfter)
		}
	})
}
