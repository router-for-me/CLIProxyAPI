package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCheckAntigravityModelAdmission_ReadsLiveCooldownAfterRoutineOAuthRefresh(t *testing.T) {
	const targetModel = "claude-sonnet-4-6-low"

	t.Run("same_refresh_token_429_cooldown", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-refresh-429",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-1",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		refreshed := stale.Clone()
		refreshed.Metadata["access_token"] = "access-2"
		committed, errUpdate := m.UpdateRefreshedAuth(context.Background(), stale, refreshed)
		if errUpdate != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpdate)
		}
		if committed.RegistrationEpoch != stale.RegistrationEpoch {
			t.Fatalf("RegistrationEpoch changed: got %d, want %d", committed.RegistrationEpoch, stale.RegistrationEpoch)
		}
		if committed.CredentialVersion <= stale.CredentialVersion {
			t.Fatalf("CredentialVersion did not advance: got %d, stale %d", committed.CredentialVersion, stale.CredentialVersion)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            committed.ID,
			Provider:          "antigravity",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: committed.CredentialVersion,
			RegistrationEpoch: committed.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})

		if errCheck := CheckAntigravityTargetModel(ctx, stale, targetModel, time.Now(), false); errCheck == nil {
			t.Fatal("CheckAntigravityTargetModel() = nil, want live 429 cooldown error after routine OAuth refresh")
		}
	})

	t.Run("same_refresh_token_403_cooldown_blocks_target_and_direct_credits", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-refresh-403",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-1",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		refreshed := stale.Clone()
		refreshed.Metadata["access_token"] = "access-2"
		committed, errUpdate := m.UpdateRefreshedAuth(context.Background(), stale, refreshed)
		if errUpdate != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpdate)
		}
		if committed.CredentialVersion <= stale.CredentialVersion {
			t.Fatalf("CredentialVersion did not advance: got %d, stale %d", committed.CredentialVersion, stale.CredentialVersion)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            committed.ID,
			Provider:          "antigravity",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: committed.CredentialVersion,
			RegistrationEpoch: committed.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		now := time.Now()
		if errTarget := CheckAntigravityTargetModel(ctx, stale, targetModel, now, false); errTarget == nil {
			t.Fatal("CheckAntigravityTargetModel() = nil, want live 403 cooldown error after routine OAuth refresh")
		}
		if errDirect := CheckAntigravityDirectCreditsModel(ctx, stale, targetModel, now); errDirect == nil {
			t.Fatal("CheckAntigravityDirectCreditsModel() = nil, want live 403 cooldown error after routine OAuth refresh")
		}
	})

	t.Run("rotated_refresh_token_with_lineage", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-refresh-rotated",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-1",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		refreshed := stale.Clone()
		refreshed.Metadata["refresh_token"] = "grant-a-rotated"
		refreshed.Metadata["access_token"] = "access-2"
		RecordAntigravityOAuthRefresh(stale, refreshed)

		committed, errUpdate := m.UpdateRefreshedAuth(context.Background(), stale, refreshed)
		if errUpdate != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpdate)
		}
		if committed.CredentialVersion <= stale.CredentialVersion {
			t.Fatalf("CredentialVersion did not advance: got %d, stale %d", committed.CredentialVersion, stale.CredentialVersion)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            committed.ID,
			Provider:          "antigravity",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: committed.CredentialVersion,
			RegistrationEpoch: committed.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})

		if errCheck := CheckAntigravityTargetModel(ctx, stale, targetModel, time.Now(), false); errCheck == nil {
			t.Fatal("CheckAntigravityTargetModel() = nil, want live 429 cooldown error after lineage-linked refresh token rotation")
		}
	})
}

func TestCheckAntigravityModelAdmission_IgnoresLiveStateForDifferentCredential(t *testing.T) {
	const targetModel = "claude-sonnet-4-6-low"

	t.Run("different_refresh_grant_without_lineage", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-replaced-grant",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-a",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		replaced := stale.Clone()
		replaced.Metadata["refresh_token"] = "grant-b"
		replaced.Metadata["access_token"] = "access-b"
		committed, errUpdate := m.Update(context.Background(), replaced)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            committed.ID,
			Provider:          "antigravity",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: committed.CredentialVersion,
			RegistrationEpoch: committed.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})

		if errCheck := CheckAntigravityTargetModel(ctx, stale, targetModel, time.Now(), false); errCheck != nil {
			t.Fatalf("CheckAntigravityTargetModel() = %v, want nil for unrelated credential", errCheck)
		}
	})

	t.Run("different_registration_epoch", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-reregistered",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-a",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		m.Remove(context.Background(), registered.ID)
		reregistered, errRereg := m.Register(context.Background(), &Auth{
			ID:       "ag-reregistered",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-a",
			},
		})
		if errRereg != nil {
			t.Fatalf("Register() error = %v", errRereg)
		}
		if reregistered.RegistrationEpoch == stale.RegistrationEpoch {
			t.Fatalf("RegistrationEpoch did not change after re-registration: %d", reregistered.RegistrationEpoch)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            reregistered.ID,
			Provider:          "antigravity",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: reregistered.CredentialVersion,
			RegistrationEpoch: reregistered.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})

		if errCheck := CheckAntigravityTargetModel(ctx, stale, targetModel, time.Now(), false); errCheck != nil {
			t.Fatalf("CheckAntigravityTargetModel() = %v, want nil for different registration epoch", errCheck)
		}
	})

	t.Run("different_provider_same_refresh_token", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		registered, errReg := m.Register(context.Background(), &Auth{
			ID:       "ag-provider-switch",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"refresh_token": "grant-a",
				"access_token":  "access-1",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		stale := registered.Clone()
		ctx := m.withAntigravityModelState(context.Background(), stale)

		replaced := stale.Clone()
		replaced.Provider = "claude"
		replaced.Metadata["access_token"] = "access-2"
		committed, errUpdate := m.Update(context.Background(), replaced)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if committed.RegistrationEpoch != stale.RegistrationEpoch {
			t.Fatalf("RegistrationEpoch changed: got %d, want %d", committed.RegistrationEpoch, stale.RegistrationEpoch)
		}
		if committed.CredentialVersion <= stale.CredentialVersion {
			t.Fatalf("CredentialVersion did not advance: got %d, stale %d", committed.CredentialVersion, stale.CredentialVersion)
		}

		retryAfter := 30 * time.Second
		m.MarkResult(context.Background(), Result{
			AuthID:            committed.ID,
			Provider:          "claude",
			Model:             targetModel,
			Success:           false,
			RetryAfter:        &retryAfter,
			CredentialVersion: committed.CredentialVersion,
			RegistrationEpoch: committed.RegistrationEpoch,
			Error:             &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})

		now := time.Now()
		live, okLive := m.GetByID(committed.ID)
		if !okLive || live == nil {
			t.Fatal("expected updated auth in manager")
		}
		state := existingModelState(live, targetModel)
		if state == nil {
			t.Fatalf("expected cooldown model state on updated %q auth", live.Provider)
		}
		if blocked, _, _ := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now); !blocked {
			t.Fatalf("expected %q model %q to be in active cooldown", live.Provider, targetModel)
		}

		if errCheck := CheckAntigravityTargetModel(ctx, stale, targetModel, now, false); errCheck != nil {
			t.Fatalf("CheckAntigravityTargetModel() = %v, want nil when live auth switched provider", errCheck)
		}
	})
}
