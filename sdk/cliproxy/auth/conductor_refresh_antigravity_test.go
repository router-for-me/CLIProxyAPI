package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAntigravityTokenRefresh408And429AreNotTerminalRevocations(t *testing.T) {
	t.Parallel()

	antigravityAuth := &Auth{
		ID:       "ag-refresh-transient",
		Provider: "antigravity",
	}

	cases := []struct {
		name string
		err  *Error
	}{
		{
			name: "HTTP 408 Request Timeout",
			err: &Error{
				Code:       "request_timeout",
				Message:    "oauth2 token endpoint timed out",
				HTTPStatus: http.StatusRequestTimeout,
			},
		},
		{
			name: "HTTP 408 with noisy invalid_grant body",
			err: &Error{
				Code:       "timeout",
				Message:    "upstream timeout while checking invalid_grant",
				HTTPStatus: http.StatusRequestTimeout,
			},
		},
		{
			name: "HTTP 429 Too Many Requests",
			err: &Error{
				Code:       "rate_limit",
				Message:    "too many token refresh requests",
				HTTPStatus: http.StatusTooManyRequests,
			},
		},
		{
			name: "HTTP 429 with noisy invalid_grant body",
			err: &Error{
				Code:       "rate_limit",
				Message:    "rate limited: invalid_grant retry later",
				HTTPStatus: http.StatusTooManyRequests,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if isTerminalRefreshError(antigravityAuth, tc.err) {
				t.Fatalf("isTerminalRefreshError(%d) = true, want false", tc.err.HTTPStatus)
			}
			if isInvalidGrantError(tc.err) {
				t.Fatalf("isInvalidGrantError(%d) = true, want false", tc.err.HTTPStatus)
			}
			sanitized := sanitizeRenewalError(antigravityAuth, tc.err)
			if sanitized == nil {
				t.Fatal("sanitizeRenewalError() returned nil")
			}
			if !sanitized.Retryable {
				t.Fatalf("sanitizeRenewalError(%d).Retryable = false, want true (code=%q)", tc.err.HTTPStatus, sanitized.Code)
			}
		})
	}
}

type typedAntigravityRefreshErr struct {
	statusCode         int
	msg                string
	tosViolation       bool
	validationRequired bool
	appealURL          string
	appealText         string
}

func (e typedAntigravityRefreshErr) Error() string                { return e.msg }
func (e typedAntigravityRefreshErr) StatusCode() int              { return e.statusCode }
func (e typedAntigravityRefreshErr) IsTerminalTOSViolation() bool { return e.tosViolation }
func (e typedAntigravityRefreshErr) ErrorCode() string {
	if e.tosViolation {
		return "tos_violation"
	}
	if e.validationRequired {
		return "validation_required"
	}
	return ""
}
func (e typedAntigravityRefreshErr) TOSAppealMetadata() map[string]string {
	if !e.tosViolation || (e.appealURL == "" && e.appealText == "") {
		return nil
	}
	return map[string]string{
		"tos_appeal_url":      e.appealURL,
		"tos_appeal_url_text": e.appealText,
	}
}

type antigravityRefreshErrorStubExecutor struct {
	refreshErr error
}

func (e *antigravityRefreshErrorStubExecutor) Identifier() string { return "antigravity" }
func (e *antigravityRefreshErrorStubExecutor) Execute(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}
func (e *antigravityRefreshErrorStubExecutor) ExecuteStream(context.Context, *Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, nil
}
func (e *antigravityRefreshErrorStubExecutor) Refresh(context.Context, *Auth) (*Auth, error) {
	return nil, e.refreshErr
}
func (e *antigravityRefreshErrorStubExecutor) CountTokens(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}
func (e *antigravityRefreshErrorStubExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestManagerBackgroundRefresh_PreservesTyped403TOSAndValidationMetadata(t *testing.T) {
	const appealURL = "https://accounts.google.com/appeal?plt=PRIVATE_BG_APPEAL_PLT_888"
	const appealText = "Submit appeal"

	t.Run("background renewal preserves typed 403 TOS_VIOLATION and appeal metadata without leaking secrets", func(t *testing.T) {
		for _, skipOnTOS := range []bool{false, true} {
			name := "default_self_healing"
			if skipOnTOS {
				name = "skip_refresh_on_tos"
			}
			t.Run(name, func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				cfg := &internalconfig.Config{}
				cfg.Antigravity.SkipRefreshOnTOSViolation = skipOnTOS
				manager.SetConfigSnapshot(cfg)
				manager.RegisterExecutor(&antigravityRefreshErrorStubExecutor{
					refreshErr: typedAntigravityRefreshErr{
						statusCode: http.StatusForbidden,
						// Public message intentionally omits TOS_VIOLATION (details-only upstream)
						// and embeds inline secrets to verify renewal redaction.
						msg:          "code=403, status=PERMISSION_DENIED, Access denied ya29.a0AfB_bgTosSecret plt=PRIVATE_BG_MSG_PLT",
						tosViolation: true,
						appealURL:    appealURL,
						appealText:   appealText,
					},
				})
				cred := &Auth{
					ID:       "ag-bg-tos-" + name,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "initial-access-tok",
						"refresh_token": "rt-bg-tos",
						"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					},
				}
				if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}

				manager.refreshAuth(context.Background(), cred.ID)

				updated, ok := manager.GetByID(cred.ID)
				if !ok || updated == nil {
					t.Fatal("GetByID() returned nil after background refresh")
				}
				if !updated.Disabled || updated.Status != StatusDisabled || !updated.Unavailable || updated.StatusMessage != "tos_violation" {
					t.Fatalf("auth state = (disabled=%v status=%q unavail=%v statusMsg=%q), want disabled/tos_violation",
						updated.Disabled, updated.Status, updated.Unavailable, updated.StatusMessage)
				}
				if !HasAntigravityTOSViolation(updated) {
					t.Fatal("HasAntigravityTOSViolation() = false, want true")
				}
				if updated.LastError == nil || updated.LastError.HTTPStatus != http.StatusForbidden || updated.LastError.Code != "tos_violation" || updated.LastError.Retryable {
					t.Fatalf("LastError = %+v, want non-retryable 403 tos_violation", updated.LastError)
				}
				if updated.RefreshError == nil || updated.RefreshError.HTTPStatus != http.StatusForbidden || updated.RefreshError.Code != "tos_violation" || updated.RefreshError.Retryable {
					t.Fatalf("RefreshError = %+v, want non-retryable 403 tos_violation", updated.RefreshError)
				}
				if updated.LastError.Metadata["tos_appeal_url"] != appealURL || updated.LastError.Metadata["tos_appeal_url_text"] != appealText {
					t.Fatalf("LastError.Metadata = %+v, want appeal metadata", updated.LastError.Metadata)
				}
				if updated.RefreshError.Metadata["tos_appeal_url"] != appealURL || updated.RefreshError.Metadata["tos_appeal_url_text"] != appealText {
					t.Fatalf("RefreshError.Metadata = %+v, want appeal metadata", updated.RefreshError.Metadata)
				}
				if authMetadataString(updated, antigravityTOSDisabledReasonKey) != antigravityTOSDisabledReason {
					t.Fatalf("Metadata[disabled_reason] = %q, want %q", authMetadataString(updated, antigravityTOSDisabledReasonKey), antigravityTOSDisabledReason)
				}
				if authMetadataString(updated, antigravityTOSAppealURLMetaKey) != appealURL || authMetadataString(updated, antigravityTOSAppealTextMetaKey) != appealText {
					t.Fatalf("auth Metadata appeal = (%q, %q), want (%q, %q)",
						authMetadataString(updated, antigravityTOSAppealURLMetaKey),
						authMetadataString(updated, antigravityTOSAppealTextMetaKey),
						appealURL, appealText)
				}
				if skipOnTOS && !updated.NextRefreshAfter.IsZero() {
					t.Fatalf("SkipRefreshOnTOSViolation=true left NextRefreshAfter=%v, want zero", updated.NextRefreshAfter)
				}
				if !skipOnTOS && updated.NextRefreshAfter.IsZero() {
					t.Fatal("SkipRefreshOnTOSViolation=false cleared NextRefreshAfter, want scheduled backoff")
				}
				for _, pub := range []string{updated.LastError.Message, updated.RefreshError.Message} {
					for _, leaked := range []string{"ya29.a0AfB_bgTosSecret", "PRIVATE_BG_MSG_PLT", "PRIVATE_BG_APPEAL_PLT_888"} {
						if strings.Contains(pub, leaked) {
							t.Fatalf("public renewal message leaked %q: %q", leaked, pub)
						}
					}
				}
			})
		}
	})

	t.Run("background renewal preserves typed 403 VALIDATION_REQUIRED without leaking secrets", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		manager.RegisterExecutor(&antigravityRefreshErrorStubExecutor{
			refreshErr: typedAntigravityRefreshErr{
				statusCode: http.StatusForbidden,
				// Public message intentionally omits VALIDATION_REQUIRED (details-only upstream).
				msg:                "code=403, status=PERMISSION_DENIED, Verify account ya29.a0AfB_bgValSecret 1//0gBgValRef",
				validationRequired: true,
			},
		})
		cred := &Auth{
			ID:       "ag-bg-val",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "initial-access-tok",
				"refresh_token": "rt-bg-val",
				"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		manager.refreshAuth(context.Background(), cred.ID)

		updated, ok := manager.GetByID(cred.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil after background refresh")
		}
		if updated.Disabled || HasAntigravityTOSViolation(updated) {
			t.Fatalf("VALIDATION_REQUIRED unexpectedly marked TOS disabled: disabled=%v", updated.Disabled)
		}
		if updated.LastError == nil || updated.LastError.HTTPStatus != http.StatusForbidden || updated.LastError.Code != "validation_required" || !IsAntigravityValidationRequiredError(updated.LastError) {
			t.Fatalf("LastError = %+v, want 403 validation_required", updated.LastError)
		}
		if updated.RefreshError == nil || updated.RefreshError.HTTPStatus != http.StatusForbidden || updated.RefreshError.Code != "validation_required" || !IsAntigravityValidationRequiredError(updated.RefreshError) {
			t.Fatalf("RefreshError = %+v, want 403 validation_required", updated.RefreshError)
		}
		for _, pub := range []string{updated.LastError.Message, updated.RefreshError.Message} {
			for _, leaked := range []string{"ya29.a0AfB_bgValSecret", "1//0gBgValRef"} {
				if strings.Contains(pub, leaked) {
					t.Fatalf("public renewal message leaked %q: %q", leaked, pub)
				}
			}
		}
	})

	t.Run("non-403 refresh error never promotes to tos_violation or validation_required", func(t *testing.T) {
		authObj := &Auth{ID: "ag-bg-500", Provider: "antigravity"}
		non403TOS := typedAntigravityRefreshErr{
			statusCode:   http.StatusInternalServerError,
			msg:          "internal error",
			tosViolation: true,
			appealURL:    appealURL,
		}
		if gotLast := refreshErrorFromError(non403TOS); gotLast == nil || gotLast.Code == "tos_violation" || len(gotLast.Metadata) > 0 {
			t.Fatalf("refreshErrorFromError(500) = %+v, must not promote to tos_violation", gotLast)
		}
		if gotRef := sanitizeRenewalError(authObj, non403TOS); gotRef == nil || gotRef.Code == "tos_violation" || len(gotRef.Metadata) > 0 {
			t.Fatalf("sanitizeRenewalError(500) = %+v, must not promote to tos_violation", gotRef)
		}
		non403Val := typedAntigravityRefreshErr{
			statusCode:         http.StatusInternalServerError,
			msg:                "internal error",
			validationRequired: true,
		}
		if gotLast := refreshErrorFromError(non403Val); gotLast == nil || gotLast.Code == "validation_required" {
			t.Fatalf("refreshErrorFromError(500 val) = %+v, must not promote to validation_required", gotLast)
		}
		if gotRef := sanitizeRenewalError(authObj, non403Val); gotRef == nil || gotRef.Code == "validation_required" {
			t.Fatalf("sanitizeRenewalError(500 val) = %+v, must not promote to validation_required", gotRef)
		}
	})
}

type tosPersistFailureStore struct {
	err error
}

func (s *tosPersistFailureStore) List(context.Context) ([]*Auth, error) { return nil, nil }

func (s *tosPersistFailureStore) Save(context.Context, *Auth) (string, error) {
	return "", s.err
}

func (s *tosPersistFailureStore) Delete(context.Context, string) error { return nil }

func TestManagerForceRefreshTerminalUnauthorized_TOSViolationRespectsSkipRefreshPolicy(t *testing.T) {
	const appealURL = "https://accounts.google.com/appeal?plt=PRIVATE_TERM401_PLT"
	const appealText = "Submit appeal"

	for _, skipOnTOS := range []bool{false, true} {
		name := "default_schedules_recovery"
		if skipOnTOS {
			name = "skip_refresh_unschedules"
		}
		t.Run(name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			cfg := &internalconfig.Config{}
			cfg.Antigravity.SkipRefreshOnTOSViolation = skipOnTOS
			manager.SetConfigSnapshot(cfg)
			manager.RegisterExecutor(&antigravityRefreshErrorStubExecutor{
				refreshErr: typedAntigravityRefreshErr{
					statusCode:   http.StatusForbidden,
					msg:          "code=403, status=PERMISSION_DENIED, Access denied",
					tosViolation: true,
					appealURL:    appealURL,
					appealText:   appealText,
				},
			})

			cred := &Auth{
				ID:                   "ag-term401-tos-" + name,
				Provider:             "antigravity",
				Status:               StatusError,
				Unavailable:          true,
				RequiresSignIn:       true,
				RejectedRefreshToken: "rt-term401",
				StatusMessage:        "unauthorized (refresh token invalid)",
				LastError: &Error{
					Code:       "unauthorized",
					Message:    "unauthorized (refresh token invalid)",
					HTTPStatus: http.StatusUnauthorized,
				},
				Metadata: map[string]any{
					"access_token":  "expired-access-tok",
					"refresh_token": "rt-term401",
					"expired":       time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
				},
			}
			if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			before, okBefore := manager.GetByID(cred.ID)
			if !okBefore || !hasUnauthorizedAuthFailure(before) {
				t.Fatalf("precondition failed: expected terminal-401 state, got %+v", before)
			}

			loop := newAuthAutoRefreshLoop(manager, refreshCheckInterval, 1)
			if skipOnTOS {
				loop.upsert(cred.ID, time.Now().Add(time.Minute))
			}
			manager.mu.Lock()
			manager.refreshLoop = loop
			manager.mu.Unlock()

			if _, errForce := manager.ForceRefreshAuth(context.Background(), cred.ID); errForce == nil {
				t.Fatal("ForceRefreshAuth() = nil, want 403 TOS error")
			}

			updated, okAfter := manager.GetByID(cred.ID)
			if !okAfter || updated == nil {
				t.Fatal("GetByID() returned nil after ForceRefreshAuth")
			}
			if !updated.Disabled || updated.Status != StatusDisabled || !updated.Unavailable || updated.StatusMessage != "tos_violation" {
				t.Fatalf("auth state = (disabled=%v status=%q unavail=%v statusMsg=%q), want disabled/tos_violation",
					updated.Disabled, updated.Status, updated.Unavailable, updated.StatusMessage)
			}
			if hasUnauthorizedAuthFailure(updated) {
				t.Fatal("hasUnauthorizedAuthFailure() = true after rewrite to tos_violation, want false")
			}
			if !HasAntigravityTOSViolation(updated) {
				t.Fatal("HasAntigravityTOSViolation() = false, want true")
			}
			if authMetadataString(updated, antigravityTOSDisabledReasonKey) != antigravityTOSDisabledReason {
				t.Fatalf("Metadata[disabled_reason] = %q, want %q", authMetadataString(updated, antigravityTOSDisabledReasonKey), antigravityTOSDisabledReason)
			}
			if authMetadataString(updated, antigravityTOSAppealURLMetaKey) != appealURL || authMetadataString(updated, antigravityTOSAppealTextMetaKey) != appealText {
				t.Fatalf("auth Metadata appeal = (%q, %q), want (%q, %q)",
					authMetadataString(updated, antigravityTOSAppealURLMetaKey),
					authMetadataString(updated, antigravityTOSAppealTextMetaKey),
					appealURL, appealText)
			}

			if skipOnTOS {
				if !updated.NextRefreshAfter.IsZero() {
					t.Fatalf("SkipRefreshOnTOSViolation=true left NextRefreshAfter=%v, want zero", updated.NextRefreshAfter)
				}
				loop.mu.Lock()
				_, inIndex := loop.index[cred.ID]
				_, inDirty := loop.dirty[cred.ID]
				loop.mu.Unlock()
				if inIndex || inDirty {
					t.Fatalf("SkipRefreshOnTOSViolation=true left refresh loop entry (inIndex=%v inDirty=%v), want unscheduled", inIndex, inDirty)
				}
				if next, okCheck := manager.nextRefreshCheckAt(time.Now(), updated, refreshCheckInterval); okCheck {
					t.Fatalf("nextRefreshCheckAt() = (%v, true), want false when SkipRefreshOnTOSViolation=true", next)
				}
				if manager.shouldRefresh(updated, time.Now().Add(time.Hour)) {
					t.Fatal("shouldRefresh() = true, want false when SkipRefreshOnTOSViolation=true")
				}
			} else {
				if updated.NextRefreshAfter.IsZero() {
					t.Fatal("SkipRefreshOnTOSViolation=false cleared NextRefreshAfter, want recovery backoff")
				}
				loop.mu.Lock()
				_, queuedDirty := loop.dirty[cred.ID]
				loop.mu.Unlock()
				if !queuedDirty {
					t.Fatal("SkipRefreshOnTOSViolation=false did not queue refresh reschedule on loop")
				}
				loop.applyDirty(updated.NextRefreshAfter.Add(-time.Second))
				loop.mu.Lock()
				item, inIndex := loop.index[cred.ID]
				loop.mu.Unlock()
				if !inIndex || item == nil || !item.next.Equal(updated.NextRefreshAfter) {
					t.Fatalf("refresh loop item = %+v (inIndex=%v), want scheduled at %v", item, inIndex, updated.NextRefreshAfter)
				}
				if _, okDue := manager.nextRefreshCheckAt(updated.NextRefreshAfter, updated, refreshCheckInterval); !okDue {
					t.Fatal("nextRefreshCheckAt(NextRefreshAfter) = false, want true for recovery check")
				}
				if !manager.shouldRefresh(updated, updated.NextRefreshAfter) {
					t.Fatal("shouldRefresh(NextRefreshAfter) = false, want true for recovery check")
				}
			}
		})
	}
}

func TestManagerBackgroundRefresh_TOSViolationPersistFailureLogsWarnWithoutLeakingSecrets(t *testing.T) {
	hook := setupTestLoggerHook(t)
	manager := NewManager(nil, nil, nil)
	manager.SetStore(&tosPersistFailureStore{
		err: errors.New("persist store failure: permission denied ya29.a0AfB_storeSecret plt=PRIVATE_STORE_PLT"),
	})
	manager.RegisterExecutor(&antigravityRefreshErrorStubExecutor{
		refreshErr: typedAntigravityRefreshErr{
			statusCode:   http.StatusForbidden,
			msg:          "code=403, status=PERMISSION_DENIED",
			tosViolation: true,
			appealURL:    "https://accounts.google.com/appeal?plt=PRIVATE_PERSIST_APPEAL_PLT",
			appealText:   "Submit appeal",
		},
	})

	cred := &Auth{
		ID:       "ag-tos-persist-fail",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "initial-access-tok",
			"refresh_token": "rt-tos-persist",
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	}
	if _, errReg := manager.Register(WithSkipPersist(context.Background()), cred); errReg != nil {
		t.Fatalf("Register(skipPersist) error = %v", errReg)
	}

	hook.Reset()
	manager.refreshAuth(context.Background(), cred.ID)

	assertWarnEntry(t, hook, "failed to persist refreshed TOS violation", cred.ID, "antigravity", "permission denied")
	for _, entry := range hook.AllEntries() {
		for _, leaked := range []string{"ya29.a0AfB_storeSecret", "PRIVATE_STORE_PLT", "PRIVATE_PERSIST_APPEAL_PLT"} {
			if strings.Contains(entry.Message, leaked) {
				t.Fatalf("warn log leaked %q: %q", leaked, entry.Message)
			}
		}
	}

	updated, ok := manager.GetByID(cred.ID)
	if !ok || updated == nil {
		t.Fatal("GetByID() returned nil after background refresh")
	}
	if !updated.Disabled || updated.Status != StatusDisabled || updated.StatusMessage != "tos_violation" || !HasAntigravityTOSViolation(updated) {
		t.Fatalf("auth state = (disabled=%v status=%q statusMsg=%q tos=%v), want disabled/tos_violation",
			updated.Disabled, updated.Status, updated.StatusMessage, HasAntigravityTOSViolation(updated))
	}
}
