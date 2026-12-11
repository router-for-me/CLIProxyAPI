package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

type issue8817RetryAfterErr struct {
	code       int
	msg        string
	retryAfter *time.Duration
}

func (e issue8817RetryAfterErr) Error() string              { return e.msg }
func (e issue8817RetryAfterErr) StatusCode() int            { return e.code }
func (e issue8817RetryAfterErr) RetryAfter() *time.Duration { return e.retryAfter }

type issue8817PreFlightErr struct {
	err error
}

func (e issue8817PreFlightErr) Error() string                 { return e.err.Error() }
func (e issue8817PreFlightErr) Unwrap() error                 { return e.err }
func (e issue8817PreFlightErr) IsPreFlightContextError() bool { return true }

type issue8817FlippingDeadlineContext struct {
	context.Context
	expired atomic.Bool
}

func (c *issue8817FlippingDeadlineContext) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

type issue8817BlockingCooldownStore struct {
	records []CooldownStateRecord
	started chan struct{}
	release chan struct{}
}

func (s *issue8817BlockingCooldownStore) Load(context.Context) ([]CooldownStateRecord, error) {
	close(s.started)
	<-s.release
	out := make([]CooldownStateRecord, len(s.records))
	copy(out, s.records)
	return out, nil
}

func (s *issue8817BlockingCooldownStore) Save(context.Context, []CooldownStateRecord) error {
	return nil
}

func TestIssue8817_ExecutionAuthRefreshRecordsTransientFailures(t *testing.T) {
	retryHint := 8 * time.Minute

	cases := []struct {
		name           string
		err            error
		wantStatusCode int
		wantMinBackoff time.Duration
	}{
		{
			name:           "429_too_many_requests_with_retry_after",
			err:            issue8817RetryAfterErr{code: http.StatusTooManyRequests, msg: "rate limited", retryAfter: &retryHint},
			wantStatusCode: http.StatusTooManyRequests,
			wantMinBackoff: 7 * time.Minute,
		},
		{
			name:           "503_service_unavailable",
			err:            issue8817RetryAfterErr{code: http.StatusServiceUnavailable, msg: "service unavailable"},
			wantStatusCode: http.StatusServiceUnavailable,
			wantMinBackoff: time.Minute,
		},
		{
			name:           "network_error_status_zero",
			err:            errors.New("dial tcp 127.0.0.1:443: connection refused"),
			wantStatusCode: 0,
			wantMinBackoff: time.Minute,
		},
		{
			name: "oauth_transport_deadline_exceeded_with_live_caller",
			err: &url.Error{
				Op:  "Post",
				URL: "https://oauth2.googleapis.com/token",
				Err: context.DeadlineExceeded,
			},
			wantStatusCode: 0,
			wantMinBackoff: time.Minute,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			before := time.Now()
			cred := &Auth{
				ID:       "ag-8817-" + tc.name,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-8817",
					"refresh_token": "rt-8817",
					"expired":       before.Add(10 * time.Minute).UTC().Format(time.RFC3339),
				},
			}
			registered, errReg := manager.Register(context.Background(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			var calls atomic.Int32
			ctx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
			_, errFirst := RefreshExecutionAuth(ctx, registered.Clone(), func(_ context.Context, _ *Auth) (*Auth, error) {
				calls.Add(1)
				return nil, tc.err
			})
			if errFirst == nil {
				t.Fatal("first RefreshExecutionAuth() = nil, want error")
			}

			stored, ok := manager.GetByID(cred.ID)
			if !ok || stored == nil {
				t.Fatal("GetByID() returned nil")
			}
			if stored.NextRefreshAfter.IsZero() || !stored.NextRefreshAfter.After(before.Add(tc.wantMinBackoff)) {
				t.Fatalf("NextRefreshAfter = %v, want > %v", stored.NextRefreshAfter, before.Add(tc.wantMinBackoff))
			}
			if stored.RefreshError == nil {
				t.Fatal("RefreshError = nil, want recorded refresh error")
			}
			if tc.wantStatusCode != 0 && stored.RefreshError.HTTPStatus != tc.wantStatusCode {
				t.Fatalf("RefreshError.HTTPStatus = %d, want %d", stored.RefreshError.HTTPStatus, tc.wantStatusCode)
			}

			// A second non-forced call during the backoff window must be deferred without re-invoking refresh.
			_, errSecond := RefreshExecutionAuth(ctx, stored.Clone(), func(_ context.Context, _ *Auth) (*Auth, error) {
				calls.Add(1)
				return nil, tc.err
			})
			if errSecond == nil {
				t.Fatal("second RefreshExecutionAuth() = nil, want deferred error")
			}
			if calls.Load() != 1 {
				t.Fatalf("refresh callback calls = %d, want 1 (deferred during backoff)", calls.Load())
			}
		})
	}

	t.Run("transient_429_does_not_condemn_rejected_access_token", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		before := time.Now()
		cred := &Auth{
			ID:       "ag-8817-no-condemn",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-live-8817",
				"refresh_token": "rt-live-8817",
				"expired":       before.Add(10 * time.Minute).UTC().Format(time.RFC3339),
			},
		}
		registered, errReg := manager.Register(context.Background(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		ctx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
		ctx = WithRejectedAccessToken(ctx, "tok-live-8817")
		_, errRefresh := RefreshExecutionAuth(ctx, registered.Clone(), func(_ context.Context, _ *Auth) (*Auth, error) {
			return nil, issue8817RetryAfterErr{code: http.StatusTooManyRequests, msg: "rate limited"}
		})
		if errRefresh == nil {
			t.Fatal("RefreshExecutionAuth() = nil, want 429 error")
		}
		stored, ok := manager.GetByID(cred.ID)
		if !ok || stored == nil {
			t.Fatal("GetByID() returned nil")
		}
		if stored.NextRefreshAfter.IsZero() {
			t.Fatal("NextRefreshAfter = zero, want backoff recorded")
		}
		if stored.RejectedAccessToken != "" {
			t.Fatalf("RejectedAccessToken = %q, want empty on transient 429", stored.RejectedAccessToken)
		}
	})

	t.Run("pre_flight_context_error_does_not_record_failure", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		before := time.Now()
		cred := &Auth{
			ID:       "ag-8817-preflight",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-preflight",
				"refresh_token": "rt-preflight",
				"expired":       before.Add(10 * time.Minute).UTC().Format(time.RFC3339),
			},
		}
		registered, errReg := manager.Register(context.Background(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		ctx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
		_, errRefresh := RefreshExecutionAuth(ctx, registered.Clone(), func(_ context.Context, _ *Auth) (*Auth, error) {
			return nil, issue8817PreFlightErr{err: errors.New("pre-flight aborted")}
		})
		if errRefresh == nil {
			t.Fatal("RefreshExecutionAuth() = nil, want pre-flight error")
		}
		stored, ok := manager.GetByID(cred.ID)
		if !ok || stored == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !stored.NextRefreshAfter.IsZero() || stored.RefreshError != nil {
			t.Fatalf("pre-flight error mutated refresh state: NextRefreshAfter=%v RefreshError=%+v", stored.NextRefreshAfter, stored.RefreshError)
		}
	})

	t.Run("caller_deadline_exceeded_during_refresh_does_not_record_failure", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		before := time.Now()
		cred := &Auth{
			ID:       "ag-8817-caller-deadline",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-deadline",
				"refresh_token": "rt-deadline",
				"expired":       before.Add(10 * time.Minute).UTC().Format(time.RFC3339),
			},
		}
		registered, errReg := manager.Register(context.Background(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		flipCtx := &issue8817FlippingDeadlineContext{Context: context.Background()}
		ctx := manager.withExecutionAuthRefresh(flipCtx, executionAuthRefreshOptions{})
		var calls atomic.Int32
		_, errRefresh := RefreshExecutionAuth(ctx, registered.Clone(), func(callCtx context.Context, _ *Auth) (*Auth, error) {
			calls.Add(1)
			// Flip caller context deadline inside the callback to exercise the post-refresh error path.
			flipCtx.expired.Store(true)
			return nil, callCtx.Err()
		})
		if calls.Load() != 1 {
			t.Fatalf("refresh callback calls = %d, want 1", calls.Load())
		}
		if !errors.Is(errRefresh, context.DeadlineExceeded) {
			t.Fatalf("RefreshExecutionAuth() error = %v, want context.DeadlineExceeded", errRefresh)
		}
		stored, ok := manager.GetByID(cred.ID)
		if !ok || stored == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !stored.NextRefreshAfter.IsZero() || stored.RefreshError != nil {
			t.Fatalf("caller deadline exceeded mutated refresh state: NextRefreshAfter=%v RefreshError=%+v", stored.NextRefreshAfter, stored.RefreshError)
		}
	})
}

func TestIssue8817_IsAuthBlockedByQuotaOrAuthHonorsAuthLevelBlocksWithOtherModelStates(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("auth_unavailable_with_other_model_state_and_403_last_error", func(t *testing.T) {
		auth := &Auth{
			ID:             "auth-8817-unavail-403",
			Provider:       "antigravity",
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: now.Add(30 * time.Minute),
			LastError:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
			ModelStates: map[string]*ModelState{
				"other-model": {Status: StatusActive},
			},
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true for auth-level 403 block with other-model state")
		}
	})

	t.Run("auth_permanent_unavailable_with_other_model_state", func(t *testing.T) {
		auth := &Auth{
			ID:          "auth-8817-perm-unavail",
			Provider:    "antigravity",
			Status:      StatusError,
			Unavailable: true,
			ModelStates: map[string]*ModelState{
				"other-model": {Status: StatusActive},
			},
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true for permanent auth-level unavailable with other-model state")
		}
	})

	t.Run("credential_retry_after_403_blocks_absent_and_healthy_models", func(t *testing.T) {
		deadline := now.Add(30 * time.Minute)
		auth := &Auth{
			ID:                          "auth-8817-cred-retry-403",
			Provider:                    "antigravity",
			Status:                      StatusError,
			Unavailable:                 true,
			NextRetryAfter:              deadline,
			credentialRetryAfter:        deadline,
			nonAuthCredentialRetryAfter: deadline,
			nonAuthCredentialLastError:  &Error{HTTPStatus: http.StatusForbidden, Message: "VALIDATION_REQUIRED"},
			LastError:                   &Error{HTTPStatus: http.StatusForbidden, Message: "VALIDATION_REQUIRED"},
			ModelStates: map[string]*ModelState{
				"other-model": {
					Status:         StatusError,
					Unavailable:    true,
					NextRetryAfter: deadline,
					LastError:      &Error{HTTPStatus: http.StatusForbidden, Message: "VALIDATION_REQUIRED"},
				},
				"healthy-model": {Status: StatusActive},
			},
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("absent model = false, want true under active credentialRetryAfter 403")
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "healthy-model", now) {
			t.Fatal("healthy model = false, want true under active credentialRetryAfter 403")
		}
	})

	t.Run("credential_retry_after_401_exceeding_transient_non_auth_blocks_sibling", func(t *testing.T) {
		auth := &Auth{
			ID:                          "auth-8817-cred-retry-401",
			Provider:                    "antigravity",
			Status:                      StatusError,
			Unavailable:                 true,
			NextRetryAfter:              now.Add(30 * time.Minute),
			credentialRetryAfter:        now.Add(30 * time.Minute),
			nonAuthCredentialRetryAfter: now.Add(1 * time.Minute),
			nonAuthCredentialLastError:  &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient"},
			LastError:                   &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient"},
			ModelStates: map[string]*ModelState{
				"other-model": {Status: StatusActive},
			},
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("at now: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true when 401 credentialRetryAfter outlasts transient nonAuthCredentialRetryAfter")
		}
		// After the shorter 1m transient 503 window expires, the remaining 28m 401 block must still hold.
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now.Add(2*time.Minute)) {
			t.Fatal("at now+2m: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true after transient nonAuthCredentialRetryAfter expired")
		}
		// Even if updateAggregatedAvailability has already cleared the expired nonAuth fields while LastError stays 503.
		authCleared := auth.Clone()
		authCleared.nonAuthCredentialRetryAfter = time.Time{}
		authCleared.nonAuthCredentialLastError = nil
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, authCleared, "target-model", now.Add(2*time.Minute)) {
			t.Fatal("after clearing expired nonAuth fields: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true for active 401 credentialRetryAfter")
		}
	})

	t.Run("effective_auth_force_cooldown_blocks_sibling_model", func(t *testing.T) {
		deadline := now.Add(10 * time.Minute)
		auth := &Auth{
			ID:                  "auth-8817-force",
			Provider:            "antigravity",
			Status:              StatusError,
			Unavailable:         true,
			NextRetryAfter:      deadline,
			forceCooldownSeeded: true,
			forceCooldownUntil:  deadline,
			LastError:           &Error{Code: ErrorCodeForceCooldown, HTTPStatus: http.StatusForbidden, Message: "forced"},
			ModelStates: map[string]*ModelState{
				"other-model": {Status: StatusActive},
			},
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true for active auth-level force cooldown")
		}
	})

	t.Run("single_model_429_aggregate_does_not_block_unrelated_sibling_model", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		cred := &Auth{
			ID:       "auth-8817-single-model-429",
			Provider: "antigravity",
			Status:   StatusActive,
		}
		if _, errReg := manager.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		retryAfter := time.Hour
		manager.MarkResult(ctx, Result{
			AuthID:     cred.ID,
			Provider:   "antigravity",
			Model:      "other-model",
			RouteModel: "other-model",
			Success:    false,
			RetryAfter: &retryAfter,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
		})
		snap, ok := manager.GetByID(cred.ID)
		if !ok || snap == nil {
			t.Fatal("GetByID() returned nil")
		}
		checkNow := time.Now()
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "other-model", checkNow) {
			t.Fatal("cooled other-model = false, want true")
		}
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "target-model", checkNow) {
			t.Fatal("unrelated target-model = true, want false when only other-model has a single-model 429 aggregate")
		}
	})

	t.Run("transient_503_auth_unavailable_with_other_model_state_stays_false", func(t *testing.T) {
		auth := &Auth{
			ID:             "auth-8817-transient-503",
			Provider:       "antigravity",
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: now.Add(30 * time.Second),
			LastError:      &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "overloaded"},
			ModelStates: map[string]*ModelState{
				"other-model": {Status: StatusActive},
			},
		}
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, "target-model", now) {
			t.Fatal("transient 503 auth block = true, want false (transient, not quota/auth)")
		}
	})

	t.Run("credential_transient_503_then_model_429_preserves_healthy_model_binding", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		cred := &Auth{
			ID:       "auth-8817-cred-503-model-429",
			Provider: "antigravity",
			Status:   StatusActive,
		}
		if _, errReg := manager.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		// Seed healthy model-a in ModelStates.
		manager.MarkResult(ctx, Result{
			AuthID:     cred.ID,
			Provider:   "antigravity",
			Model:      "model-a",
			RouteModel: "model-a",
			Success:    true,
		})
		// Record a credential-scoped transient 503 cooldown.
		credRetry := 5 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:          cred.ID,
			Provider:        "antigravity",
			CredentialScope: true,
			Success:         false,
			RetryAfter:      &credRetry,
			Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
		})
		// An in-flight request on model-b reports a model-level 429, overwriting auth.LastError.
		modelRetry := time.Hour
		manager.MarkResult(ctx, Result{
			AuthID:     cred.ID,
			Provider:   "antigravity",
			Model:      "model-b",
			RouteModel: "model-b",
			Success:    false,
			RetryAfter: &modelRetry,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
		})
		snap, ok := manager.GetByID(cred.ID)
		if !ok || snap == nil {
			t.Fatal("GetByID() returned nil")
		}
		checkNow := time.Now()
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", checkNow) {
			t.Fatal("at now: healthy model-a = true, want false (credential block is transient 503, not model-b's 429)")
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-b", checkNow) {
			t.Fatal("at now: quota-exceeded model-b = false, want true")
		}
		// Once the 5m credential-scoped 503 expires, model-b's 1h quota recovery must still not block model-a.
		afterCred503 := checkNow.Add(6 * time.Minute)
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", afterCred503) {
			t.Fatal("at now+6m: healthy model-a = true, want false after transient 503 expired")
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-b", afterCred503) {
			t.Fatal("at now+6m: quota-exceeded model-b = false, want true")
		}
	})

	t.Run("credential_forced_503_then_model_429_preserves_healthy_model_binding", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		cred := &Auth{
			ID:       "auth-8817-forced-503-model-429",
			Provider: "antigravity",
			Status:   StatusActive,
		}
		if _, errReg := manager.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		manager.MarkResult(ctx, Result{
			AuthID:     cred.ID,
			Provider:   "antigravity",
			Model:      "model-a",
			RouteModel: "model-a",
			Success:    true,
		})
		credRetry := 5 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:          cred.ID,
			Provider:        "antigravity",
			CredentialScope: true,
			Success:         false,
			RetryAfter:      &credRetry,
			Error:           &Error{Code: ErrorCodeForceCooldown, HTTPStatus: http.StatusServiceUnavailable, Message: "forced 503"},
		})
		modelRetry := time.Hour
		manager.MarkResult(ctx, Result{
			AuthID:     cred.ID,
			Provider:   "antigravity",
			Model:      "model-b",
			RouteModel: "model-b",
			Success:    false,
			RetryAfter: &modelRetry,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
		})
		snap, ok := manager.GetByID(cred.ID)
		if !ok || snap == nil {
			t.Fatal("GetByID() returned nil")
		}
		checkNow := time.Now()
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", checkNow) {
			t.Fatal("healthy model-a = true, want false under credential forced 503 followed by model-b 429")
		}
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-b", checkNow) {
			t.Fatal("quota-exceeded model-b = false, want true")
		}
	})

	t.Run("longer_credential_503_then_shorter_credential_403_still_blocks_as_auth", func(t *testing.T) {
		for _, withModelState := range []bool{false, true} {
			name := "without_model_states"
			if withModelState {
				name = "with_model_states"
			}
			t.Run(name, func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				cred := &Auth{
					ID:       "auth-8817-503-then-403-" + name,
					Provider: "antigravity",
					Status:   StatusActive,
				}
				if _, errReg := manager.Register(ctx, cred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if withModelState {
					manager.MarkResult(ctx, Result{
						AuthID:     cred.ID,
						Provider:   "antigravity",
						Model:      "model-a",
						RouteModel: "model-a",
						Success:    true,
					})
				}
				longRetry := time.Hour
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					RetryAfter:      &longRetry,
					Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
				})
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				})
				snap, ok := manager.GetByID(cred.ID)
				if !ok || snap == nil {
					t.Fatal("GetByID() returned nil")
				}
				checkNow := time.Now()
				if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", checkNow) {
					t.Fatal("at now: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true while 30m 403 is active")
				}
				// After 31m, the 30m 403 has expired while the 1h transient 503 remains active.
				after403 := checkNow.Add(31 * time.Minute)
				if IsAuthAvailableForModel(snap, "model-a", after403) {
					t.Fatal("at now+31m: IsAuthAvailableForModel() = true, want false (1h 503 cooldown still active)")
				}
				if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", after403) {
					t.Fatal("at now+31m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after 30m 403 expired leaving only transient 503")
				}
			})
		}
	})

	t.Run("persisted_403_rebind_deadline_survives_restart_with_longer_503", func(t *testing.T) {
		cooldownDir := t.TempDir()
		store1 := NewFileCooldownStateStore(cooldownDir)
		mgr1 := NewManager(nil, &RoundRobinSelector{}, nil)
		mgr1.SwapCooldownStateStore(ctx, store1, false)
		cred := &Auth{
			ID:       "auth-8817-restart-503-403",
			Provider: "antigravity",
			Status:   StatusActive,
		}
		if _, errReg := mgr1.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		longRetry := time.Hour
		mgr1.MarkResult(ctx, Result{
			AuthID:          cred.ID,
			Provider:        "antigravity",
			CredentialScope: true,
			Success:         false,
			RetryAfter:      &longRetry,
			Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
		})
		mgr1.MarkResult(ctx, Result{
			AuthID:          cred.ID,
			Provider:        "antigravity",
			CredentialScope: true,
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})
		mgr1.PersistCooldownStates(ctx)

		// Simulate restart into a fresh manager loading the persisted cooldown record.
		store2 := NewFileCooldownStateStore(cooldownDir)
		mgr2 := NewManager(nil, &RoundRobinSelector{}, nil)
		mgr2.SwapCooldownStateStore(ctx, store2, false)
		if _, errReg := mgr2.Register(ctx, &Auth{
			ID:       cred.ID,
			Provider: "antigravity",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("mgr2.Register() error = %v", errReg)
		}
		if errRestore := mgr2.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
		}
		restored, ok := mgr2.GetByID(cred.ID)
		if !ok || restored == nil {
			t.Fatal("mgr2.GetByID() returned nil")
		}

		checkNow := time.Now()
		at10m := checkNow.Add(10 * time.Minute)
		if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, restored, "model-a", at10m) {
			t.Fatal("at now+10m after restart: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true while restored 30m 403 rebind deadline is active")
		}
		at31m := checkNow.Add(31 * time.Minute)
		if IsAuthAvailableForModel(restored, "model-a", at31m) {
			t.Fatal("at now+31m after restart: IsAuthAvailableForModel() = true, want false (1h 503 cooldown still active)")
		}
		if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, restored, "model-a", at31m) {
			t.Fatal("at now+31m after restart: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after restored 30m 403 expired")
		}
	})

	t.Run("longer_credential_503_then_shorter_credential_401_rebinds_until_refresh_or_expiry", func(t *testing.T) {
		for _, withModelState := range []bool{false, true} {
			name := "without_model_states"
			if withModelState {
				name = "with_model_states"
			}
			t.Run(name+"_expiry", func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				cred := &Auth{
					ID:       "auth-8817-503-then-401-expiry-" + name,
					Provider: "antigravity",
					Status:   StatusActive,
				}
				if _, errReg := manager.Register(ctx, cred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if withModelState {
					manager.MarkResult(ctx, Result{
						AuthID:     cred.ID,
						Provider:   "antigravity",
						Model:      "model-a",
						RouteModel: "model-a",
						Success:    true,
					})
				}
				longRetry := time.Hour
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					RetryAfter:      &longRetry,
					Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
				})
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
				})
				snap, ok := manager.GetByID(cred.ID)
				if !ok || snap == nil {
					t.Fatal("GetByID() returned nil")
				}

				checkNow := time.Now()
				if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", checkNow) {
					t.Fatal("at now: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true while 30m 401 is active")
				}
				// Once the 30m 401 expires, only the 1h transient 503 remains.
				after401 := checkNow.Add(31 * time.Minute)
				if IsAuthAvailableForModel(snap, "model-a", after401) {
					t.Fatal("at now+31m: IsAuthAvailableForModel() = true, want false (1h 503 cooldown still active)")
				}
				if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", after401) {
					t.Fatal("at now+31m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after 30m 401 expired leaving only transient 503")
				}
			})

			t.Run(name+"_refresh", func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				cred := &Auth{
					ID:       "auth-8817-503-then-401-refresh-" + name,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "tok-old-8817",
						"refresh_token": "rt-8817",
					},
				}
				if _, errReg := manager.Register(ctx, cred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if withModelState {
					manager.MarkResult(ctx, Result{
						AuthID:     cred.ID,
						Provider:   "antigravity",
						Model:      "model-a",
						RouteModel: "model-a",
						Success:    true,
					})
				}
				longRetry := time.Hour
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					RetryAfter:      &longRetry,
					Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
				})
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					AccessToken:     "tok-old-8817",
					RefreshToken:    "rt-8817",
					Success:         false,
					Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
				})
				snap, ok := manager.GetByID(cred.ID)
				if !ok || snap == nil {
					t.Fatal("GetByID() returned nil")
				}

				checkNow := time.Now()
				if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, snap, "model-a", checkNow) {
					t.Fatal("at now before refresh: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true while 30m 401 is active")
				}
				// A successful OAuth token refresh clears the 401 rebind layer early while retaining the 1h 503 unavailability.
				refreshed := snap.Clone()
				refreshed.Metadata["access_token"] = "tok-new-8817"
				refreshed.Metadata["expired"] = checkNow.Add(2 * time.Hour).UTC().Format(time.RFC3339)
				if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
					t.Fatalf("Update() after refresh error = %v", errUpd)
				}
				afterRefreshSnap, ok := manager.GetByID(cred.ID)
				if !ok || afterRefreshSnap == nil {
					t.Fatal("GetByID() after refresh returned nil")
				}
				at5m := checkNow.Add(5 * time.Minute)
				if IsAuthAvailableForModel(afterRefreshSnap, "model-a", at5m) {
					t.Fatal("at now+5m after refresh: IsAuthAvailableForModel() = true, want false (1h 503 cooldown must be retained)")
				}
				if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, afterRefreshSnap, "model-a", at5m) {
					t.Fatal("at now+5m after refresh: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after refresh cleared 401")
				}
			})
		}
	})

	t.Run("concurrent_refresh_during_restore_does_not_reapply_stale_401_rebind", func(t *testing.T) {
		for _, include403 := range []bool{false, true} {
			name := "503_and_401"
			if include403 {
				name = "503_403_and_401"
			}
			t.Run(name, func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				cred := &Auth{
					ID:       "auth-8817-concurrent-restore-" + name,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "tok-old-8817",
						"refresh_token": "rt-8817",
					},
				}
				if _, errReg := manager.Register(ctx, cred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				longRetry := time.Hour
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					Success:         false,
					RetryAfter:      &longRetry,
					Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
				})
				if include403 {
					manager.MarkResult(ctx, Result{
						AuthID:          cred.ID,
						Provider:        "antigravity",
						CredentialScope: true,
						Success:         false,
						Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
					})
				}
				manager.MarkResult(ctx, Result{
					AuthID:          cred.ID,
					Provider:        "antigravity",
					CredentialScope: true,
					AccessToken:     "tok-old-8817",
					RefreshToken:    "rt-8817",
					Success:         false,
					Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
				})

				// Capture the pre-refresh cooldown snapshot (contains 1h 503 + 30m 401 [+ 30m 403]).
				staleRecords := manager.cooldownStateRecordsSnapshot()
				if len(staleRecords) == 0 {
					t.Fatal("expected non-empty cooldown snapshot")
				}
				blockingStore := &issue8817BlockingCooldownStore{
					records: staleRecords,
					started: make(chan struct{}),
					release: make(chan struct{}),
				}
				manager.SwapCooldownStateStore(ctx, blockingStore, false)

				restoreDone := make(chan error, 1)
				go func() {
					restoreDone <- manager.RestoreCooldownStates(ctx)
				}()

				// Deterministic ordering: wait until Load has started -> refresh succeeds -> release stale Load result.
				<-blockingStore.started
				preRefreshSnap, ok := manager.GetByID(cred.ID)
				if !ok || preRefreshSnap == nil {
					t.Fatal("GetByID() returned nil")
				}
				refreshed := preRefreshSnap.Clone()
				refreshed.Metadata["access_token"] = "tok-new-8817"
				refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
				if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
					t.Fatalf("Update() during restore error = %v", errUpd)
				}
				close(blockingStore.release)
				if errRestore := <-restoreDone; errRestore != nil {
					t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
				}

				finalSnap, ok := manager.GetByID(cred.ID)
				if !ok || finalSnap == nil {
					t.Fatal("GetByID() after restore returned nil")
				}
				checkNow := time.Now()
				at5m := checkNow.Add(5 * time.Minute)
				if IsAuthAvailableForModel(finalSnap, "model-a", at5m) {
					t.Fatal("at now+5m: IsAuthAvailableForModel() = true, want false (1h 503 must keep auth unavailable)")
				}
				if include403 {
					if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at5m) {
						t.Fatal("at now+5m: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true (non-auth 403 must still restore)")
					}
					at31m := checkNow.Add(31 * time.Minute)
					if IsAuthAvailableForModel(finalSnap, "model-a", at31m) {
						t.Fatal("at now+31m: IsAuthAvailableForModel() = true, want false (1h 503 still active)")
					}
					if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at31m) {
						t.Fatal("at now+31m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after 30m 403 expired")
					}
				} else {
					if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at5m) {
						t.Fatal("at now+5m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false (stale 401 rebind must not be re-applied after refresh)")
					}
				}
			})
		}

		t.Run("401_only_stays_available_after_refresh", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-401-only",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			if len(staleRecords) == 0 {
				t.Fatal("expected non-empty cooldown snapshot")
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			preRefreshSnap, ok := manager.GetByID(cred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			at5m := time.Now().Add(5 * time.Minute)
			if !IsAuthAvailableForModel(finalSnap, "model-a", at5m) {
				t.Fatalf("at now+5m: IsAuthAvailableForModel() = false, want true after refresh cleared 401-only cooldown (Unavailable=%v NextRetryAfter=%v)", finalSnap.Unavailable, finalSnap.NextRetryAfter)
			}
			if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at5m) {
				t.Fatal("at now+5m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after refresh cleared 401-only cooldown")
			}
		})

		t.Run("503_and_model_scoped_401_does_not_reapply_stale_model_401", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-503-model-401",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			longRetry := time.Hour
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				CredentialScope: true,
				Success:         false,
				RetryAfter:      &longRetry,
				Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
			})
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			if len(staleRecords) < 2 {
				t.Fatalf("expected both model and auth cooldown records, got %d", len(staleRecords))
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			preRefreshSnap, ok := manager.GetByID(cred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			at5m := time.Now().Add(5 * time.Minute)
			if IsAuthAvailableForModel(finalSnap, "model-a", at5m) {
				t.Fatal("at now+5m: IsAuthAvailableForModel() = true, want false (1h 503 must keep model-a unavailable)")
			}
			if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at5m) {
				t.Fatal("at now+5m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false (stale model-a 401 must not re-trigger rebind after refresh)")
			}
		})

		t.Run("30m_401_then_5m_503_clamps_to_5m_after_refresh", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-401-then-503",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})
			short503 := 5 * time.Minute
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				CredentialScope: true,
				Success:         false,
				RetryAfter:      &short503,
				Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "service overloaded"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			if len(staleRecords) == 0 {
				t.Fatal("expected non-empty cooldown snapshot")
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			preRefreshSnap, ok := manager.GetByID(cred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			checkNow := time.Now()
			at2m := checkNow.Add(2 * time.Minute)
			if IsAuthAvailableForModel(finalSnap, "model-a", at2m) {
				t.Fatal("at now+2m: IsAuthAvailableForModel() = true, want false (5m 503 still active)")
			}
			if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at2m) {
				t.Fatal("at now+2m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false (stale 401 cleared)")
			}
			at6m := checkNow.Add(6 * time.Minute)
			if !IsAuthAvailableForModel(finalSnap, "model-a", at6m) {
				t.Fatalf("at now+6m: IsAuthAvailableForModel() = false, want true after 5m 503 expired (NextRetryAfter=%v)", finalSnap.NextRetryAfter)
			}
			if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at6m) {
				t.Fatal("at now+6m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false")
			}
		})

		t.Run("5m_cred_quota_wrapped_30m_model_401_clamps_to_quota_after_refresh", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-wrapped-401",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			quotaRetry := 5 * time.Minute
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				CredentialScope: true,
				Success:         false,
				RetryAfter:      &quotaRetry,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "credential quota exceeded"},
			})
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			if len(staleRecords) < 2 {
				t.Fatalf("expected wrapped model and auth cooldown records, got %d", len(staleRecords))
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			preRefreshSnap, ok := manager.GetByID(cred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			checkNow := time.Now()
			at2m := checkNow.Add(2 * time.Minute)
			if IsAuthAvailableForModel(finalSnap, "model-a", at2m) {
				t.Fatal("at now+2m: IsAuthAvailableForModel() = true, want false (5m credential quota still active)")
			}
			if !isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at2m) {
				t.Fatal("at now+2m: isAuthBlockedByQuotaOrAuthForModelForRequest() = false, want true (5m credential quota still active)")
			}
			if !isQuotaCooldownBlock(finalSnap, "model-a", at2m) {
				t.Fatalf("at now+2m: isQuotaCooldownBlock() = false, want true (remaining 5m block must be recognized as pure quota, nonQuota=%v)", finalSnap.nonQuotaCooldownUntil)
			}
			at6m := checkNow.Add(6 * time.Minute)
			if !IsAuthAvailableForModel(finalSnap, "model-a", at6m) {
				t.Fatalf("at now+6m: IsAuthAvailableForModel() = false, want true after 5m credential quota expired (NextRetryAfter=%v modelState=%+v)", finalSnap.NextRetryAfter, finalSnap.ModelStates["model-a"])
			}
			if isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, finalSnap, "model-a", at6m) {
				t.Fatal("at now+6m: isAuthBlockedByQuotaOrAuthForModelForRequest() = true, want false after 5m credential quota expired")
			}
		})

		t.Run("skipped_stale_model_401_does_not_populate_empty_model_states", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-empty-model-states",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			if len(staleRecords) == 0 {
				t.Fatal("expected non-empty cooldown snapshot")
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			// Replace the credential during Load with a fresh auth carrying empty ModelStates.
			if _, errReg := manager.Register(ctx, &Auth{
				ID:       cred.ID,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-replaced-8817",
					"refresh_token": "rt-replaced-8817",
					"expired":       time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
				},
			}); errReg != nil {
				t.Fatalf("re-Register() during restore error = %v", errReg)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			if len(finalSnap.ModelStates) != 0 {
				t.Fatalf("len(finalSnap.ModelStates) = %d, want 0 when stale model 401 record is skipped", len(finalSnap.ModelStates))
			}
		})

		t.Run("mixed_model_quota_and_401_under_cred_quota_clamps_and_stays_pure_quota", func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cred := &Auth{
				ID:       "auth-8817-concurrent-restore-mixed-shadow",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			shortQuota := 5 * time.Minute
			// 1) 5m model-level quota on model-a
			manager.MarkResult(ctx, Result{
				AuthID:     cred.ID,
				Provider:   "antigravity",
				Model:      "model-a",
				RouteModel: "model-a",
				Success:    false,
				RetryAfter: &shortQuota,
				Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
			})
			// 2) 30m 401 on model-a (extends model-a retry to 30m and records nonQuotaCooldownUntil)
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})
			// 3) 5m credential-level 429 reported by model-a wraps model-a's mixed (5m quota + 30m 401)
			// state into IndependentState while leaving outer LastError as 429 (not 401).
			manager.MarkResult(ctx, Result{
				AuthID:          cred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				Success:         false,
				RetryAfter:      &shortQuota,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "credential quota exceeded"},
			})

			staleRecords := manager.cooldownStateRecordsSnapshot()
			foundMixedShadow := false
			for _, rec := range staleRecords {
				if rec.Model == "model-a" &&
					rec.LastError != nil && rec.LastError.HTTPStatus == http.StatusTooManyRequests &&
					!isRefreshClearableCredentialError(rec.LastError) &&
					rec.IndependentState != nil &&
					rec.IndependentState.Quota.Exceeded &&
					isRefreshClearableCredentialError(rec.IndependentState.LastError) {
					foundMixedShadow = true
					break
				}
			}
			if !foundMixedShadow {
				t.Fatalf("expected wrapped model-a snapshot with outer 429 and mixed quota+401 IndependentState, got %+v", staleRecords)
			}

			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			preRefreshSnap, ok := manager.GetByID(cred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(cred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			checkNow := time.Now()
			at2m := checkNow.Add(2 * time.Minute)
			if IsAuthAvailableForModel(finalSnap, "model-a", at2m) {
				t.Fatal("at now+2m: IsAuthAvailableForModel() = true, want false (5m quota still active)")
			}
			if !isQuotaCooldownBlock(finalSnap, "model-a", at2m) {
				t.Fatalf("at now+2m: isQuotaCooldownBlock() = false, want true (remaining block must be pure quota; authNonQuota=%v modelState=%+v)", finalSnap.nonQuotaCooldownUntil, finalSnap.ModelStates["model-a"])
			}
			at6m := checkNow.Add(6 * time.Minute)
			if !IsAuthAvailableForModel(finalSnap, "model-a", at6m) {
				t.Fatalf("at now+6m: IsAuthAvailableForModel() = false, want true after both 5m quotas expired (NextRetryAfter=%v modelState=%+v)", finalSnap.NextRetryAfter, finalSnap.ModelStates["model-a"])
			}
			if ms := finalSnap.ModelStates["model-a"]; ms == nil || !ms.NextRetryAfter.Before(at6m) || !ms.nonQuotaCooldownUntil.IsZero() {
				t.Fatalf("at now+6m: model-a state did not clamp cleanly to 5m pure quota: %+v", ms)
			}
		})

		t.Run("model_404_preserved_across_401_strip_on_replaced_credential", func(t *testing.T) {
			sourceManager := NewManager(nil, &RoundRobinSelector{}, nil)
			sourceCred := &Auth{
				ID:       "auth-8817-concurrent-restore-preserve-404",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := sourceManager.Register(ctx, sourceCred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			shortQuota := 5 * time.Minute
			// 1) Ordinary model-level 404 (default 12h cooldown) on model-a
			sourceManager.MarkResult(ctx, Result{
				AuthID:     sourceCred.ID,
				Provider:   "antigravity",
				Model:      "model-a",
				RouteModel: "model-a",
				Success:    false,
				Error:      &Error{HTTPStatus: http.StatusNotFound, Message: "model not found"},
			})
			// 2) 5m model-level 429 on model-a
			sourceManager.MarkResult(ctx, Result{
				AuthID:     sourceCred.ID,
				Provider:   "antigravity",
				Model:      "model-a",
				RouteModel: "model-a",
				Success:    false,
				RetryAfter: &shortQuota,
				Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
			})
			// 3) 30m 401 on model-a
			sourceManager.MarkResult(ctx, Result{
				AuthID:          sourceCred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})
			// 4) 5m credential-level 429 reported by model-a wraps the 404+quota+401 shadow
			sourceManager.MarkResult(ctx, Result{
				AuthID:          sourceCred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				Success:         false,
				RetryAfter:      &shortQuota,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "credential quota exceeded"},
			})

			staleRecords := sourceManager.cooldownStateRecordsSnapshot()
			found404Shadow := false
			for _, rec := range staleRecords {
				if rec.Model == "model-a" &&
					rec.LastError != nil && rec.LastError.HTTPStatus == http.StatusTooManyRequests &&
					rec.IndependentState != nil &&
					rec.IndependentState.Quota.Exceeded &&
					isRefreshClearableCredentialError(rec.IndependentState.LastError) &&
					rec.IndependentNonAuthNonQuotaCooldownUntil.After(time.Now().Add(10*time.Hour)) {
					found404Shadow = true
					break
				}
			}
			if !found404Shadow {
				t.Fatalf("expected wrapped model-a snapshot preserving 12h 404 deadline alongside quota+401 shadow, got %+v", staleRecords)
			}

			// Simulate restart + credential replacement with NO live ModelStates during Load.
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			cleanCred := &Auth{
				ID:       sourceCred.ID,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := manager.Register(ctx, cleanCred); errReg != nil {
				t.Fatalf("Register() cleanCred error = %v", errReg)
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			manager.SwapCooldownStateStore(ctx, blockingStore, false)

			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- manager.RestoreCooldownStates(ctx)
			}()

			<-blockingStore.started
			replaced := cleanCred.Clone()
			replaced.Metadata["access_token"] = "tok-new-8817"
			replaced.Metadata["expired"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := manager.Update(ctx, replaced); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}

			finalSnap, ok := manager.GetByID(sourceCred.ID)
			if !ok || finalSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			checkNow := time.Now()
			at6m := checkNow.Add(6 * time.Minute)
			if IsAuthAvailableForModel(finalSnap, "model-a", at6m) {
				t.Fatalf("at now+6m: IsAuthAvailableForModel() = true, want false (12h model-level 404 must survive 401 strip; modelState=%+v)", finalSnap.ModelStates["model-a"])
			}
			if isQuotaCooldownBlock(finalSnap, "model-a", at6m) {
				t.Fatalf("at now+6m: isQuotaCooldownBlock() = true, want false (remaining block is 12h 404 non-quota, not pure quota)")
			}
			at13h := checkNow.Add(13 * time.Hour)
			if !IsAuthAvailableForModel(finalSnap, "model-a", at13h) {
				t.Fatalf("at now+13h: IsAuthAvailableForModel() = false, want true after 12h 404 expires (modelState=%+v)", finalSnap.ModelStates["model-a"])
			}
		})

		t.Run("legacy_snapshot_preserves_12h_404_and_still_strips_30m_401", func(t *testing.T) {
			// Subcase A: legacy snapshot with 12h 404 -> 5m model 429 -> 30m 401 -> 5m cred 429
			// (four new NonAuthNonQuota* fields stripped to simulate pre-upgrade persistence).
			buildLegacySnapshot := func(with404 bool, authID string) []CooldownStateRecord {
				sourceManager := NewManager(nil, &RoundRobinSelector{}, nil)
				sourceCred := &Auth{
					ID:       authID,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "tok-old-8817",
						"refresh_token": "rt-8817",
					},
				}
				if _, errReg := sourceManager.Register(ctx, sourceCred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				shortQuota := 5 * time.Minute
				if with404 {
					sourceManager.MarkResult(ctx, Result{
						AuthID:     sourceCred.ID,
						Provider:   "antigravity",
						Model:      "model-a",
						RouteModel: "model-a",
						Success:    false,
						Error:      &Error{HTTPStatus: http.StatusNotFound, Message: "model not found"},
					})
				}
				sourceManager.MarkResult(ctx, Result{
					AuthID:     sourceCred.ID,
					Provider:   "antigravity",
					Model:      "model-a",
					RouteModel: "model-a",
					Success:    false,
					RetryAfter: &shortQuota,
					Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota exceeded"},
				})
				sourceManager.MarkResult(ctx, Result{
					AuthID:          sourceCred.ID,
					Provider:        "antigravity",
					Model:           "model-a",
					RouteModel:      "model-a",
					CredentialScope: true,
					AccessToken:     "tok-old-8817",
					RefreshToken:    "rt-8817",
					Success:         false,
					Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
				})
				sourceManager.MarkResult(ctx, Result{
					AuthID:          sourceCred.ID,
					Provider:        "antigravity",
					Model:           "model-a",
					RouteModel:      "model-a",
					CredentialScope: true,
					Success:         false,
					RetryAfter:      &shortQuota,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "credential quota exceeded"},
				})
				records := sourceManager.cooldownStateRecordsSnapshot()
				for i := range records {
					// Older records dated the shadow by its last mutation.
					if shadow := records[i].IndependentState; shadow != nil {
						shadow.UpdatedAt = laterTime(shadow.UpdatedAt, shadow.AccountEventAt)
						shadow.AccountEventAt = time.Time{}
						shadow.NonQuota = nil
					}
					records[i].NonQuota = nil
					records[i].NonAuthNonQuotaCooldownUntil = time.Time{}
					records[i].NonAuthNonCapacityCooldownUntil = time.Time{}
					records[i].IndependentNonAuthNonQuotaCooldownUntil = time.Time{}
					records[i].IndependentNonAuthNonCapacityCooldownUntil = time.Time{}
				}
				return records
			}
			restoreOnReplaced := func(authID string, records []CooldownStateRecord) *Auth {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				cleanCred := &Auth{
					ID:       authID,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "tok-old-8817",
						"refresh_token": "rt-8817",
					},
				}
				if _, errReg := manager.Register(ctx, cleanCred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				blockingStore := &issue8817BlockingCooldownStore{
					records: records,
					started: make(chan struct{}),
					release: make(chan struct{}),
				}
				manager.SwapCooldownStateStore(ctx, blockingStore, false)
				restoreDone := make(chan error, 1)
				go func() {
					restoreDone <- manager.RestoreCooldownStates(ctx)
				}()
				<-blockingStore.started
				replaced := cleanCred.Clone()
				replaced.Metadata["access_token"] = "tok-new-8817"
				replaced.Metadata["expired"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
				if _, errUpd := manager.Update(ctx, replaced); errUpd != nil {
					t.Fatalf("Update() error = %v", errUpd)
				}
				close(blockingStore.release)
				if errRestore := <-restoreDone; errRestore != nil {
					t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
				}
				snap, ok := manager.GetByID(authID)
				if !ok || snap == nil {
					t.Fatal("GetByID() returned nil")
				}
				return snap
			}

			checkNow := time.Now()
			at2m := checkNow.Add(2 * time.Minute)
			at6m := checkNow.Add(6 * time.Minute)
			at13h := checkNow.Add(13 * time.Hour)

			// Legacy snapshot WITH 12h 404 (> 30m 401 window): 12h 404 must be preserved.
			legacy404Records := buildLegacySnapshot(true, "auth-8817-legacy-404")
			snapWith404 := restoreOnReplaced("auth-8817-legacy-404", legacy404Records)
			if IsAuthAvailableForModel(snapWith404, "model-a", at6m) {
				t.Fatalf("legacy 404 at now+6m: IsAuthAvailableForModel() = true, want false (12h 404 exceeds 30m 401 window; modelState=%+v)", snapWith404.ModelStates["model-a"])
			}
			if isQuotaCooldownBlock(snapWith404, "model-a", at6m) {
				t.Fatal("legacy 404 at now+6m: isQuotaCooldownBlock() = true, want false")
			}
			if !IsAuthAvailableForModel(snapWith404, "model-a", at13h) {
				t.Fatal("legacy 404 at now+13h: IsAuthAvailableForModel() = false, want true")
			}

			// Legacy snapshot WITHOUT 404 (only 5m quotas + 30m 401): 30m 401 must STILL be stripped.
			legacy401Records := buildLegacySnapshot(false, "auth-8817-legacy-401-only")
			snapWithout404 := restoreOnReplaced("auth-8817-legacy-401-only", legacy401Records)
			if !isQuotaCooldownBlock(snapWithout404, "model-a", at2m) {
				t.Fatalf("legacy 401-only at now+2m: isQuotaCooldownBlock() = false, want true (30m 401 must not be blindly kept; modelState=%+v)", snapWithout404.ModelStates["model-a"])
			}
			if !IsAuthAvailableForModel(snapWithout404, "model-a", at6m) {
				t.Fatalf("legacy 401-only at now+6m: IsAuthAvailableForModel() = false, want true after 5m quotas expire (modelState=%+v)", snapWithout404.ModelStates["model-a"])
			}

			// Staggered timestamps: shadow 401 recorded 20m earlier (t-20m -> expires at t+10m),
			// surviving 404 expires at t+25m (> shadow 401 window t+10m, but < outer 429's t+30m),
			// and outer 5m credential 429 recorded at t (expires at t+5m).
			staggeredRecords := buildLegacySnapshot(true, "auth-8817-legacy-staggered-404")
			shadowUpdated := checkNow.Add(-20 * time.Minute)
			surviving404Deadline := checkNow.Add(25 * time.Minute)
			for i := range staggeredRecords {
				if staggeredRecords[i].Model != "model-a" || staggeredRecords[i].IndependentState == nil {
					continue
				}
				staggeredRecords[i].UpdatedAt = checkNow
				staggeredRecords[i].NextRetryAfter = surviving404Deadline
				staggeredRecords[i].NonQuotaCooldownUntil = surviving404Deadline
				staggeredRecords[i].NonCapacityCooldownUntil = surviving404Deadline
				staggeredRecords[i].IndependentState.UpdatedAt = shadowUpdated
				staggeredRecords[i].IndependentState.NextRetryAfter = surviving404Deadline
				staggeredRecords[i].IndependentNonQuotaCooldownUntil = surviving404Deadline
				staggeredRecords[i].IndependentNonCapacityCooldownUntil = surviving404Deadline
			}
			snapStaggered := restoreOnReplaced("auth-8817-legacy-staggered-404", staggeredRecords)
			if IsAuthAvailableForModel(snapStaggered, "model-a", at6m) {
				t.Fatalf("legacy staggered 404 at now+6m: IsAuthAvailableForModel() = true, want false (404 deadline +25m exceeds shadow 401 window +10m; modelState=%+v)", snapStaggered.ModelStates["model-a"])
			}
			if isQuotaCooldownBlock(snapStaggered, "model-a", at6m) {
				t.Fatal("legacy staggered 404 at now+6m: isQuotaCooldownBlock() = true, want false")
			}
			at26m := checkNow.Add(26 * time.Minute)
			if !IsAuthAvailableForModel(snapStaggered, "model-a", at26m) {
				t.Fatalf("legacy staggered 404 at now+26m: IsAuthAvailableForModel() = false, want true after 404 deadline +25m expires (modelState=%+v)", snapStaggered.ModelStates["model-a"])
			}
		})

		t.Run("capacity_503_then_401_preserves_credits_fallback_after_refresh_and_restore", func(t *testing.T) {
			cap503Err := &Error{
				Code:       "model_capacity_exhausted",
				HTTPStatus: http.StatusServiceUnavailable,
				Message:    "model capacity exhausted",
			}
			shortCap := 5 * time.Minute

			// Subcase 1: live refresh clears 401 while 5m capacity 503 remains active.
			liveManager := NewManager(nil, &RoundRobinSelector{}, nil)
			liveCred := &Auth{
				ID:       "auth-8817-cap503-live-refresh",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := liveManager.Register(ctx, liveCred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			liveManager.MarkResult(ctx, Result{
				AuthID:     liveCred.ID,
				Provider:   "antigravity",
				Model:      "model-a",
				RouteModel: "model-a",
				Success:    false,
				RetryAfter: &shortCap,
				Error:      cap503Err,
			})
			liveManager.MarkResult(ctx, Result{
				AuthID:          liveCred.ID,
				Provider:        "antigravity",
				Model:           "model-a",
				RouteModel:      "model-a",
				CredentialScope: true,
				AccessToken:     "tok-old-8817",
				RefreshToken:    "rt-8817",
				Success:         false,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			})

			// Capture snapshot BEFORE live refresh for Subcase 2 (restore on replaced credential).
			staleRecords := liveManager.cooldownStateRecordsSnapshot()

			preRefreshSnap, ok := liveManager.GetByID(liveCred.ID)
			if !ok || preRefreshSnap == nil {
				t.Fatal("GetByID() returned nil")
			}
			refreshed := preRefreshSnap.Clone()
			refreshed.Metadata["access_token"] = "tok-new-8817"
			refreshed.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := liveManager.Update(ctx, refreshed); errUpd != nil {
				t.Fatalf("Update() live refresh error = %v", errUpd)
			}
			liveSnap, ok := liveManager.GetByID(liveCred.ID)
			if !ok || liveSnap == nil {
				t.Fatal("GetByID() after live refresh returned nil")
			}

			checkNow := time.Now()
			at2m := checkNow.Add(2 * time.Minute)
			at6m := checkNow.Add(6 * time.Minute)
			if IsAuthAvailableForModel(liveSnap, "model-a", at2m) {
				t.Fatal("live refresh at now+2m: normal request IsAuthAvailableForModel() = true, want false (5m capacity 503 active)")
			}
			if !antigravityCreditsAllowsModelState(liveSnap, liveSnap.ModelStates["model-a"], at2m) {
				t.Fatalf("live refresh at now+2m: antigravityCreditsAllowsModelState() = false, want true for surviving capacity 503 (modelState=%+v)", liveSnap.ModelStates["model-a"])
			}
			if !antigravityCreditsAllowsTargetQuota(liveSnap, liveSnap.ModelStates["model-a"], at2m) {
				t.Fatalf("live refresh at now+2m: antigravityCreditsAllowsTargetQuota() = false, want true for surviving capacity 503 (modelState=%+v)", liveSnap.ModelStates["model-a"])
			}
			if !IsAuthAvailableForModel(liveSnap, "model-a", at6m) {
				t.Fatal("live refresh at now+6m: normal request IsAuthAvailableForModel() = false, want true after 5m capacity 503 expires")
			}

			// Subcase 2: persistence restore onto a replaced credential during concurrent Load.
			restoreManager := NewManager(nil, &RoundRobinSelector{}, nil)
			cleanCred := &Auth{
				ID:       liveCred.ID,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-old-8817",
					"refresh_token": "rt-8817",
				},
			}
			if _, errReg := restoreManager.Register(ctx, cleanCred); errReg != nil {
				t.Fatalf("Register() restore cleanCred error = %v", errReg)
			}
			blockingStore := &issue8817BlockingCooldownStore{
				records: staleRecords,
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			restoreManager.SwapCooldownStateStore(ctx, blockingStore, false)
			restoreDone := make(chan error, 1)
			go func() {
				restoreDone <- restoreManager.RestoreCooldownStates(ctx)
			}()
			<-blockingStore.started
			replaced := cleanCred.Clone()
			replaced.Metadata["access_token"] = "tok-new-8817"
			replaced.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errUpd := restoreManager.Update(ctx, replaced); errUpd != nil {
				t.Fatalf("Update() during restore error = %v", errUpd)
			}
			close(blockingStore.release)
			if errRestore := <-restoreDone; errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}
			restoredSnap, ok := restoreManager.GetByID(liveCred.ID)
			if !ok || restoredSnap == nil {
				t.Fatal("GetByID() after restore returned nil")
			}
			if IsAuthAvailableForModel(restoredSnap, "model-a", at2m) {
				t.Fatal("restore at now+2m: normal request IsAuthAvailableForModel() = true, want false (5m capacity 503 active)")
			}
			if !antigravityCreditsAllowsModelState(restoredSnap, restoredSnap.ModelStates["model-a"], at2m) {
				t.Fatalf("restore at now+2m: antigravityCreditsAllowsModelState() = false, want true for surviving capacity 503 (modelState=%+v)", restoredSnap.ModelStates["model-a"])
			}
			if !antigravityCreditsAllowsTargetQuota(restoredSnap, restoredSnap.ModelStates["model-a"], at2m) {
				t.Fatalf("restore at now+2m: antigravityCreditsAllowsTargetQuota() = false, want true for surviving capacity 503 (modelState=%+v)", restoredSnap.ModelStates["model-a"])
			}
			if !IsAuthAvailableForModel(restoredSnap, "model-a", at6m) {
				t.Fatal("restore at now+6m: normal request IsAuthAvailableForModel() = false, want true after 5m capacity 503 expires")
			}
		})
	})
}
