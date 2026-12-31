package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestAntigravityTransientNotFoundRestoreCooldownSkippedAndPruned(t *testing.T) {
	const (
		generic404Msg        = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
		explicitModel404Msg  = `{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}`
		structuredType404Msg = `{"error":{"code":404,"type":"model_not_found","message":"Requested entity was not found.","status":"NOT_FOUND"}}`
		typedErrorInfo404    = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND"}]}}`
	)

	now := time.Now().UTC().Truncate(time.Second)
	future := now.Add(11 * time.Hour)

	store := &recordingCooldownStateStore{
		load: []CooldownStateRecord{
			// 1. Stale Antigravity model-level generic 404 -> skipped & pruned.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-4-neon-xhigh",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 2. Stale Antigravity aggregated auth-level generic 404 (no credential retry/rebind) -> skipped & pruned.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-only-generic",
				Model:          "",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 3. Antigravity auth-level record with active 401 CredentialRetryAfter -> preserved.
			{
				Provider:             "antigravity",
				AuthID:               "ag-restore-with-cred-retry",
				Model:                "",
				Status:               "cooling",
				NextRetryAfter:       future,
				CredentialRetryAfter: now.Add(20 * time.Minute),
				Reason:               "not_found",
				LastError:            &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt:            now.Add(-time.Minute),
			},
			// 4. Antigravity explicit model_not_found -> preserved.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-missing-model",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{Code: "model_not_found", HTTPStatus: http.StatusNotFound, Message: explicitModel404Msg},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 5. Antigravity structured error.type=model_not_found -> preserved.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-structured-type",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: structuredType404Msg},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 6. Antigravity typed ErrorInfo 404 -> preserved.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-typed-errorinfo",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: typedErrorInfo404},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 7. Antigravity 429 quota exceeded -> preserved even if LastError message matches.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-quota",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "quota",
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: future,
				},
				LastError: &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt: now.Add(-time.Minute),
			},
			// 8. Antigravity forced cooldown -> preserved.
			{
				Provider:           "antigravity",
				AuthID:             "ag-restore-1",
				Model:              "gemini-forced",
				Status:             "cooling",
				NextRetryAfter:     future,
				ForceCooldownUntil: future,
				Reason:             "not_found",
				LastError:          &Error{Code: ErrorCodeForceCooldown, HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt:          now.Add(-time.Minute),
			},
			// 9. Antigravity 403 auth error -> preserved.
			{
				Provider:       "antigravity",
				AuthID:         "ag-restore-1",
				Model:          "gemini-forbidden",
				Status:         "cooling",
				NextRetryAfter: now.Add(25 * time.Minute),
				Reason:         "forbidden",
				LastError:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				UpdatedAt:      now.Add(-time.Minute),
			},
			// 10. Non-Antigravity provider generic 404 -> preserved.
			{
				Provider:       "codex",
				AuthID:         "codex-restore-1",
				Model:          "gpt-6-sol",
				Status:         "cooling",
				NextRetryAfter: future,
				Reason:         "not_found",
				LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				UpdatedAt:      now.Add(-time.Minute),
			},
		},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetCooldownStateStore(store)
	for _, a := range []*Auth{
		{ID: "ag-restore-1", Provider: "antigravity"},
		{ID: "ag-restore-only-generic", Provider: "antigravity"},
		{ID: "ag-restore-with-cred-retry", Provider: "antigravity"},
		{ID: "codex-restore-1", Provider: "codex"},
	} {
		if _, errReg := mgr.Register(WithSkipPersist(context.Background()), a); errReg != nil {
			t.Fatalf("Register(%s) error = %v", a.ID, errReg)
		}
	}

	if errRestore := mgr.RestoreCooldownStates(context.Background()); errRestore != nil {
		t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
	}

	agAuth, okAG := mgr.GetByID("ag-restore-1")
	if !okAG {
		t.Fatal("antigravity auth not found")
	}
	if st := agAuth.ModelStates["gemini-4-neon-xhigh"]; st != nil && st.Unavailable {
		t.Fatalf("persisted Antigravity generic 404 was restored as unavailable: %+v", st)
	}
	for _, preservedModel := range []string{
		"gemini-missing-model",
		"gemini-structured-type",
		"gemini-typed-errorinfo",
		"gemini-quota",
		"gemini-forced",
		"gemini-forbidden",
	} {
		if st := agAuth.ModelStates[preservedModel]; st == nil || !st.Unavailable {
			t.Fatalf("persisted Antigravity %s was dropped: %+v", preservedModel, st)
		}
	}

	agOnlyGeneric, okOnly := mgr.GetByID("ag-restore-only-generic")
	if !okOnly {
		t.Fatal("ag-restore-only-generic not found")
	}
	if agOnlyGeneric.Unavailable {
		t.Fatalf("persisted Antigravity aggregated generic 404 auth record was restored as unavailable: %+v", agOnlyGeneric)
	}

	agWithCredRetry, okCredRetry := mgr.GetByID("ag-restore-with-cred-retry")
	if !okCredRetry {
		t.Fatal("ag-restore-with-cred-retry not found")
	}
	if !agWithCredRetry.Unavailable {
		t.Fatalf("persisted Antigravity auth record with active CredentialRetryAfter was dropped: %+v", agWithCredRetry)
	}

	codexAuth, okCodex := mgr.GetByID("codex-restore-1")
	if !okCodex {
		t.Fatal("codex auth not found")
	}
	if st := codexAuth.ModelStates["gpt-6-sol"]; st == nil || !st.Unavailable {
		t.Fatalf("persisted non-Antigravity 404 was dropped: %+v", st)
	}

	if gotSaves := store.saveCount.Load(); gotSaves != 1 {
		t.Fatalf("persistCooldownStates saveCount = %d, want 1", gotSaves)
	}
	for _, rec := range store.savedRecords() {
		if rec.AuthID == "ag-restore-1" && rec.Model == "gemini-4-neon-xhigh" {
			t.Fatalf("stale Antigravity generic 404 model record was not pruned: %+v", rec)
		}
		if rec.AuthID == "ag-restore-only-generic" && rec.Model == "" {
			t.Fatalf("stale Antigravity generic 404 auth record was not pruned: %+v", rec)
		}
	}

	// Verify public SDK RestoreCredentialCooldowns applies the same rule.
	sdkAuth := &Auth{ID: "ag-sdk-1", Provider: "antigravity"}
	RestoreCredentialCooldowns(sdkAuth, []CooldownStateRecord{
		{
			Provider:       "antigravity",
			AuthID:         "ag-sdk-1",
			Model:          "gemini-4-neon-xhigh",
			NextRetryAfter: future,
			LastError:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
			UpdatedAt:      now,
		},
		{
			Provider:       "antigravity",
			AuthID:         "ag-sdk-1",
			Model:          "gemini-missing-model",
			NextRetryAfter: future,
			LastError:      &Error{Code: "model_not_found", HTTPStatus: http.StatusNotFound, Message: explicitModel404Msg},
			UpdatedAt:      now,
		},
	}, now, false)
	if st := sdkAuth.ModelStates["gemini-4-neon-xhigh"]; st != nil && st.Unavailable {
		t.Fatalf("RestoreCredentialCooldowns restored Antigravity generic 404: %+v", st)
	}
	if st := sdkAuth.ModelStates["gemini-missing-model"]; st == nil || !st.Unavailable {
		t.Fatalf("RestoreCredentialCooldowns dropped explicit model_not_found: %+v", st)
	}
}

func TestAntigravityTransientNotFoundOverlappingNonTransientCooldownSurvivesRestart(t *testing.T) {
	const (
		generic404Msg       = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
		explicitModel404Msg = `{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}`
	)

	t.Run("explicit_model_not_found_12h_overlapped_by_shorter_generic_404_survives_restart", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-overlap-1", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		// Request 1 records explicit model_not_found (12h cooldown).
		mgr1.MarkResult(context.Background(), Result{
			AuthID:   "ag-overlap-1",
			Provider: "antigravity",
			Model:    "gemini-4-neon-xhigh",
			Success:  false,
			Error:    &Error{Code: "model_not_found", HTTPStatus: http.StatusNotFound, Message: explicitModel404Msg},
		})
		// Request 2 concurrently lands with generic transient 404 (30s retryAfter).
		shortRetry := 30 * time.Second
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-overlap-1",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &shortRetry,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})

		persisted := store.savedRecords()
		if len(persisted) == 0 {
			t.Fatal("expected persisted cooldown records")
		}

		// Simulate restart and verify the 12h explicit model_not_found cooldown survives.
		store2 := &recordingCooldownStateStore{load: persisted}
		mgr2 := NewManager(nil, nil, nil)
		mgr2.SetCooldownStateStore(store2)
		if _, errReg := mgr2.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-overlap-1", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register(mgr2) error = %v", errReg)
		}
		if errRestore := mgr2.RestoreCooldownStates(context.Background()); errRestore != nil {
			t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
		}

		restored, okRestored := mgr2.GetByID("ag-overlap-1")
		if !okRestored {
			t.Fatal("restored auth not found")
		}
		st := restored.ModelStates["gemini-4-neon-xhigh"]
		if st == nil || !st.Unavailable {
			t.Fatalf("legitimate 12h explicit model_not_found cooldown was dropped after concurrent generic 404: %+v", st)
		}
		if remaining := time.Until(st.NextRetryAfter); remaining < 11*time.Hour+50*time.Minute {
			t.Fatalf("restored remaining cooldown = %s, want ~12h", remaining)
		}
	})

	t.Run("model_forbidden_30m_overlapped_by_longer_generic_404_clamps_to_403_deadline_and_expires_after_30m", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-overlap-2", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		recordedAt := time.Now()
		// Request 1 records 403 forbidden (30m cooldown).
		mgr1.MarkResult(context.Background(), Result{
			AuthID:   "ag-overlap-2",
			Provider: "antigravity",
			Model:    "gemini-4-neon-xhigh",
			Success:  false,
			Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})
		// Request 2 lands with a longer escalated generic 404 (1h retryAfter).
		longerRetry := time.Hour
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-overlap-2",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &longerRetry,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})
		persisted := store.savedRecords()

		// Restart at +10m: surviving 403 (~20m remaining) is restored and clamped to 30m (not 1h).
		restoreAt10m := recordedAt.Add(10 * time.Minute)
		authAt10m := &Auth{ID: "ag-overlap-2", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt10m, persisted, restoreAt10m, false)
		st10m := authAt10m.ModelStates["gemini-4-neon-xhigh"]
		if st10m == nil || !st10m.Unavailable {
			t.Fatalf("overlapping 403 cooldown at +10m was dropped: %+v", st10m)
		}
		if st10m.LastError == nil || st10m.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("restored LastError = %+v, want 403 forbidden", st10m.LastError)
		}
		if rem := st10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
			t.Fatalf("restored remaining cooldown at +10m = %s, want ~20m (clamped from 1h generic 404)", rem)
		}

		// Restart at +35m (past 403 expiry, inside generic 404's remaining 25m): must NOT restore.
		restoreAt35m := recordedAt.Add(35 * time.Minute)
		authAt35m := &Auth{ID: "ag-overlap-2", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt35m, persisted, restoreAt35m, false)
		if st35m := authAt35m.ModelStates["gemini-4-neon-xhigh"]; st35m != nil && st35m.Unavailable {
			t.Fatalf("expired 403 + generic 404 restored at +35m: %+v, want skipped", st35m)
		}
	})

	t.Run("auth_level_forbidden_30m_overlapped_by_longer_generic_404_clamps_and_expires", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-overlap-auth", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		recordedAt := time.Now()
		// Auth-level (no model, CredentialScope=false) 403 forbidden (30m cooldown).
		mgr1.MarkResult(context.Background(), Result{
			AuthID:   "ag-overlap-auth",
			Provider: "antigravity",
			Success:  false,
			Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})
		// Auth-level generic 404 (1h cooldown).
		longerRetry := time.Hour
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-overlap-auth",
			Provider:   "antigravity",
			Success:    false,
			RetryAfter: &longerRetry,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})
		persisted := store.savedRecords()

		// Restart at +10m: auth-level 403 survives with clamped ~20m remaining.
		restoreAt10m := recordedAt.Add(10 * time.Minute)
		authAt10m := &Auth{ID: "ag-overlap-auth", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt10m, persisted, restoreAt10m, false)
		if !authAt10m.Unavailable {
			t.Fatalf("auth-level overlapping 403 at +10m was dropped: %+v", authAt10m)
		}
		if authAt10m.LastError == nil || authAt10m.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("auth-level restored LastError = %+v, want 403 forbidden", authAt10m.LastError)
		}
		if rem := authAt10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
			t.Fatalf("auth-level restored remaining cooldown at +10m = %s, want ~20m", rem)
		}

		// Restart at +35m: 403 expired, generic 404 stripped -> auth is available.
		restoreAt35m := recordedAt.Add(35 * time.Minute)
		authAt35m := &Auth{ID: "ag-overlap-auth", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt35m, persisted, restoreAt35m, false)
		if authAt35m.Unavailable {
			t.Fatalf("auth-level expired 403 + generic 404 restored at +35m: %+v, want skipped", authAt35m)
		}
	})

	t.Run("quota_429_overlapped_by_generic_404_never_pollutes_non_quota_and_resets_cleanly", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-overlap-quota", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		recordedAt := time.Now()
		quotaDelay := 30 * time.Minute
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-overlap-quota",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &quotaDelay,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exceeded"},
		})
		longer404 := time.Hour
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-overlap-quota",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &longer404,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})

		// Verify directly that 429 quota never pollutes NonQuota or NonTransientNotFound* on model OR aggregated auth records.
		persistedBeforeReset := store.savedRecords()
		foundModelRec := false
		foundAuthRec := false
		for _, rec := range persistedBeforeReset {
			if rec.Model == "gemini-4-neon-xhigh" {
				foundModelRec = true
			} else if rec.Model == "" {
				foundAuthRec = true
			}
			if !rec.NonTransientNotFoundUntil.IsZero() || rec.NonTransientNotFoundError != nil {
				t.Fatalf("429 quota polluted NonTransientNotFound* on model=%q: until=%v err=%+v", rec.Model, rec.NonTransientNotFoundUntil, rec.NonTransientNotFoundError)
			}
			if rec.NonQuota != nil && rec.NonQuota.Error != nil && isQuotaCooldownResultError(rec.NonQuota.Error) {
				t.Fatalf("429 quota polluted NonQuota.Error on model=%q: %+v", rec.Model, rec.NonQuota.Error)
			}
		}
		if !foundModelRec || !foundAuthRec {
			t.Fatalf("expected persisted model and aggregated auth records, got model=%v auth=%v", foundModelRec, foundAuthRec)
		}

		// 1) Before quota reset: restart at +10m restores ONLY the 30m quota layer (clamped from 1h).
		restoreAt10m := recordedAt.Add(10 * time.Minute)
		authAt10m := &Auth{ID: "ag-overlap-quota", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt10m, persistedBeforeReset, restoreAt10m, false)
		st10m := authAt10m.ModelStates["gemini-4-neon-xhigh"]
		if st10m == nil || !st10m.Unavailable || !st10m.Quota.Exceeded {
			t.Fatalf("quota layer at +10m = %+v, want unavailable quota state", st10m)
		}
		if rem := st10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
			t.Fatalf("quota restored remaining cooldown at +10m = %s, want ~20m", rem)
		}

		// 2) After quota expires (+35m), remaining generic 404 is skipped.
		restoreAt35m := recordedAt.Add(35 * time.Minute)
		authAt35m := &Auth{ID: "ag-overlap-quota", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt35m, persistedBeforeReset, restoreAt35m, false)
		if st35m := authAt35m.ModelStates["gemini-4-neon-xhigh"]; st35m != nil && st35m.Unavailable {
			t.Fatalf("expired quota + generic 404 restored at +35m: %+v, want skipped", st35m)
		}

		// 3) ResetCredentialQuota strips quota without leaking 429 into NonQuota; subsequent restart skips the remaining generic 404.
		liveAuth, okLive := mgr1.GetByID("ag-overlap-quota")
		if !okLive {
			t.Fatal("live auth not found")
		}
		ResetCredentialQuota(liveAuth, []string{"gemini-4-neon-xhigh"}, recordedAt.Add(time.Minute))
		stAfterStrip := liveAuth.ModelStates["gemini-4-neon-xhigh"]
		if stAfterStrip == nil || !isAntigravityTransientNotFoundResultError(stAfterStrip.LastError) {
			t.Fatalf("after ResetCredentialQuota, LastError = %+v, want generic 404 (not polluted 429)", stAfterStrip)
		}
		postResetRecords := CredentialCooldowns(liveAuth, recordedAt.Add(time.Minute), false)
		authAfterResetRestart := &Auth{ID: "ag-overlap-quota", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAfterResetRestart, postResetRecords, recordedAt.Add(2*time.Minute), false)
		if stRestart := authAfterResetRestart.ModelStates["gemini-4-neon-xhigh"]; stRestart != nil && stRestart.Unavailable {
			t.Fatalf("after ResetCredentialQuota + restart, generic 404 was restored: %+v, want skipped", stRestart)
		}
	})

	t.Run("reverse_order_generic_404_1h_then_forbidden_30m_clamps_and_expires_model_and_auth", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			model string
		}{
			{name: "model_level", model: "gemini-4-neon-xhigh"},
			{name: "auth_level", model: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := &recordingCooldownStateStore{}
				mgr1 := NewManager(nil, nil, nil)
				mgr1.SetCooldownStateStore(store)
				authID := "ag-reverse-" + tc.name
				if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: authID, Provider: "antigravity"}); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}

				recordedAt := time.Now()
				// Request 1: 1h escalated generic transient 404 arrives FIRST.
				longer404 := time.Hour
				mgr1.MarkResult(context.Background(), Result{
					AuthID:     authID,
					Provider:   "antigravity",
					Model:      tc.model,
					Success:    false,
					RetryAfter: &longer404,
					Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
				})
				// Request 2: 30m 403 forbidden arrives SECOND (overwriting LastError to 403 while NextRetryAfter stays 1h).
				mgr1.MarkResult(context.Background(), Result{
					AuthID:   authID,
					Provider: "antigravity",
					Model:    tc.model,
					Success:  false,
					Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				})
				persisted := store.savedRecords()
				foundTarget := false
				foundAggAuth := false
				for _, rec := range persisted {
					if rec.Model == tc.model {
						foundTarget = true
					}
					if rec.Model == "" {
						foundAggAuth = true
					}
					if rec.TransientNotFoundUntil.Sub(recordedAt) < 55*time.Minute {
						t.Fatalf("persisted model=%q TransientNotFoundUntil=%v, want ~1h", rec.Model, rec.TransientNotFoundUntil.Sub(recordedAt))
					}
					if nt := rec.NonTransientNotFoundUntil.Sub(recordedAt); nt < 29*time.Minute || nt > 31*time.Minute {
						t.Fatalf("persisted model=%q NonTransientNotFoundUntil=%v, want ~30m", rec.Model, nt)
					}
					if rec.NonTransientNotFoundError == nil || rec.NonTransientNotFoundError.HTTPStatus != http.StatusForbidden {
						t.Fatalf("persisted model=%q NonTransientNotFoundError=%+v, want 403", rec.Model, rec.NonTransientNotFoundError)
					}
				}
				if !foundTarget || !foundAggAuth {
					t.Fatalf("persisted records missing target=%v auth=%v", foundTarget, foundAggAuth)
				}

				// Restart at +10m: surviving 403 clamped to ~20m remaining (not 50m from 1h generic 404).
				restoreAt10m := recordedAt.Add(10 * time.Minute)
				authAt10m := &Auth{ID: authID, Provider: "antigravity"}
				RestoreCredentialCooldowns(authAt10m, persisted, restoreAt10m, false)
				if !authAt10m.Unavailable {
					t.Fatalf("reverse auth at +10m = %+v, want unavailable", authAt10m)
				}
				if authAt10m.LastError == nil || authAt10m.LastError.HTTPStatus != http.StatusForbidden {
					t.Fatalf("reverse auth LastError at +10m = %+v, want 403", authAt10m.LastError)
				}
				if remAuth := authAt10m.NextRetryAfter.Sub(restoreAt10m); remAuth < 19*time.Minute || remAuth > 21*time.Minute {
					t.Fatalf("reverse auth remaining at +10m = %s, want ~20m", remAuth)
				}
				if tc.model != "" {
					st10m := authAt10m.ModelStates[tc.model]
					if st10m == nil || !st10m.Unavailable {
						t.Fatalf("reverse model state at +10m = %+v, want unavailable", st10m)
					}
					if st10m.LastError == nil || st10m.LastError.HTTPStatus != http.StatusForbidden {
						t.Fatalf("reverse model LastError at +10m = %+v, want 403", st10m.LastError)
					}
					if rem := st10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
						t.Fatalf("reverse model remaining at +10m = %s, want ~20m", rem)
					}
				}

				// Restart at +35m: 403 expired and 1h generic 404 stripped -> fully available!
				restoreAt35m := recordedAt.Add(35 * time.Minute)
				authAt35m := &Auth{ID: authID, Provider: "antigravity"}
				RestoreCredentialCooldowns(authAt35m, persisted, restoreAt35m, false)
				if authAt35m.Unavailable {
					t.Fatalf("reverse auth at +35m still unavailable: %+v, want skipped", authAt35m)
				}
				if tc.model != "" {
					if st35m := authAt35m.ModelStates[tc.model]; st35m != nil && st35m.Unavailable {
						t.Fatalf("reverse model at +35m still unavailable: %+v, want skipped", st35m)
					}
				}
			})
		}
	})

	t.Run("credential_quota_wrap_over_model_generic_404_strips_shadow_on_restart", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-cred-wrap-404", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		recordedAt := time.Now()
		credQuotaDelay := 30 * time.Minute
		mgr1.MarkResult(context.Background(), Result{
			AuthID:          "ag-cred-wrap-404",
			Provider:        "antigravity",
			Model:           "gemini-4-neon-xhigh",
			CredentialScope: true,
			Success:         false,
			RetryAfter:      &credQuotaDelay,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "credential quota exceeded"},
		})
		// Model-level 1h generic 404 lands beneath the active credential_quota wrap -> stored in IndependentState.
		longer404 := time.Hour
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-cred-wrap-404",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &longer404,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})
		persisted := store.savedRecords()

		// At +10m: credential_quota (~20m remaining) survives, generic 404 shadow is stripped, deadline clamped from 1h to ~20m.
		restoreAt10m := recordedAt.Add(10 * time.Minute)
		authAt10m := &Auth{ID: "ag-cred-wrap-404", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt10m, persisted, restoreAt10m, false)
		st10m := authAt10m.ModelStates["gemini-4-neon-xhigh"]
		if st10m == nil || !st10m.Unavailable || !st10m.Quota.Exceeded {
			t.Fatalf("wrapped model at +10m = %+v, want unavailable credential_quota", st10m)
		}
		if st10m.credentialQuotaShadow != nil {
			t.Fatalf("wrapped model shadow at +10m = %+v, want stripped nil", st10m.credentialQuotaShadow)
		}
		if rem := st10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
			t.Fatalf("wrapped model remaining at +10m = %s, want ~20m (clamped from 1h shadow)", rem)
		}

		// At +35m: credential_quota expired AND generic 404 shadow stripped -> completely available.
		restoreAt35m := recordedAt.Add(35 * time.Minute)
		authAt35m := &Auth{ID: "ag-cred-wrap-404", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt35m, persisted, restoreAt35m, false)
		if authAt35m.Unavailable {
			t.Fatalf("wrapped auth at +35m still unavailable: %+v", authAt35m)
		}
		if st35m := authAt35m.ModelStates["gemini-4-neon-xhigh"]; st35m != nil && st35m.Unavailable {
			t.Fatalf("wrapped model at +35m still unavailable: %+v, want skipped", st35m)
		}
	})

	t.Run("clone_credential_cooldowns_deep_copies_non_transient_not_found_errors", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		orig := []CooldownStateRecord{{
			Provider:                             "antigravity",
			AuthID:                               "ag-clone-1",
			Model:                                "gemini-4-neon-xhigh",
			NextRetryAfter:                       now.Add(time.Hour),
			NonTransientNotFoundUntil:            now.Add(30 * time.Minute),
			NonTransientNotFoundError:            &Error{HTTPStatus: http.StatusForbidden, Message: "orig-outer", Metadata: map[string]string{"k": "v1"}},
			IndependentNonTransientNotFoundUntil: now.Add(20 * time.Minute),
			IndependentNonTransientNotFoundError: &Error{HTTPStatus: http.StatusForbidden, Message: "orig-indep", Metadata: map[string]string{"k": "v2"}},
		}}
		cloned := CloneCredentialCooldowns(orig)
		cloned[0].NonTransientNotFoundError.Message = "mutated-outer"
		cloned[0].NonTransientNotFoundError.Metadata["k"] = "mutated-v1"
		cloned[0].IndependentNonTransientNotFoundError.Message = "mutated-indep"
		cloned[0].IndependentNonTransientNotFoundError.Metadata["k"] = "mutated-v2"

		if orig[0].NonTransientNotFoundError.Message != "orig-outer" || orig[0].NonTransientNotFoundError.Metadata["k"] != "v1" {
			t.Fatalf("mutating cloned NonTransientNotFoundError leaked into original: %+v", orig[0].NonTransientNotFoundError)
		}
		if orig[0].IndependentNonTransientNotFoundError.Message != "orig-indep" || orig[0].IndependentNonTransientNotFoundError.Metadata["k"] != "v2" {
			t.Fatalf("mutating cloned IndependentNonTransientNotFoundError leaked into original: %+v", orig[0].IndependentNonTransientNotFoundError)
		}
	})

	t.Run("cross_layer_reverse_order_model_generic_404_1h_then_auth_forbidden_30m", func(t *testing.T) {
		store := &recordingCooldownStateStore{}
		mgr1 := NewManager(nil, nil, nil)
		mgr1.SetCooldownStateStore(store)
		if _, errReg := mgr1.Register(WithSkipPersist(context.Background()), &Auth{ID: "ag-cross-layer-rev", Provider: "antigravity"}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		recordedAt := time.Now()
		// 1) Model-level 1h generic transient 404 arrives FIRST.
		longer404 := time.Hour
		mgr1.MarkResult(context.Background(), Result{
			AuthID:     "ag-cross-layer-rev",
			Provider:   "antigravity",
			Model:      "gemini-4-neon-xhigh",
			Success:    false,
			RetryAfter: &longer404,
			Error:      &Error{HTTPStatus: http.StatusNotFound, Message: generic404Msg},
		})
		// 2) Auth-level (no model, CredentialScope=false) 30m 403 arrives SECOND.
		mgr1.MarkResult(context.Background(), Result{
			AuthID:   "ag-cross-layer-rev",
			Provider: "antigravity",
			Success:  false,
			Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		persisted := store.savedRecords()
		foundAuth := false
		for _, rec := range persisted {
			if rec.Model != "" {
				continue
			}
			foundAuth = true
			if rec.TransientNotFoundUntil.Sub(recordedAt) < 55*time.Minute {
				t.Fatalf("cross-layer auth record TransientNotFoundUntil = %v, want ~1h", rec.TransientNotFoundUntil.Sub(recordedAt))
			}
			if nt := rec.NonTransientNotFoundUntil.Sub(recordedAt); nt < 29*time.Minute || nt > 31*time.Minute {
				t.Fatalf("cross-layer auth record NonTransientNotFoundUntil = %v, want ~30m", nt)
			}
			if rec.NonTransientNotFoundError == nil || rec.NonTransientNotFoundError.HTTPStatus != http.StatusForbidden {
				t.Fatalf("cross-layer auth record NonTransientNotFoundError = %+v, want 403", rec.NonTransientNotFoundError)
			}
		}
		if !foundAuth {
			t.Fatal("expected persisted auth-level record")
		}

		// At +10m: auth-level 403 survives clamped to ~20m, while model-level generic 404 is stripped.
		restoreAt10m := recordedAt.Add(10 * time.Minute)
		authAt10m := &Auth{ID: "ag-cross-layer-rev", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt10m, persisted, restoreAt10m, false)
		if !authAt10m.Unavailable {
			t.Fatalf("cross-layer auth at +10m = %+v, want unavailable", authAt10m)
		}
		if authAt10m.LastError == nil || authAt10m.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("cross-layer auth LastError at +10m = %+v, want 403", authAt10m.LastError)
		}
		if rem := authAt10m.NextRetryAfter.Sub(restoreAt10m); rem < 19*time.Minute || rem > 21*time.Minute {
			t.Fatalf("cross-layer auth remaining at +10m = %s, want ~20m", rem)
		}
		if st10m := authAt10m.ModelStates["gemini-4-neon-xhigh"]; st10m != nil && st10m.Unavailable {
			t.Fatalf("cross-layer model generic 404 at +10m was restored: %+v, want skipped", st10m)
		}

		// At +35m: auth-level 403 expired AND model generic 404 stripped -> fully available.
		restoreAt35m := recordedAt.Add(35 * time.Minute)
		authAt35m := &Auth{ID: "ag-cross-layer-rev", Provider: "antigravity"}
		RestoreCredentialCooldowns(authAt35m, persisted, restoreAt35m, false)
		if authAt35m.Unavailable {
			t.Fatalf("cross-layer auth at +35m still unavailable: %+v, want skipped", authAt35m)
		}
		if st35m := authAt35m.ModelStates["gemini-4-neon-xhigh"]; st35m != nil && st35m.Unavailable {
			t.Fatalf("cross-layer model at +35m still unavailable: %+v, want skipped", st35m)
		}
	})
}
