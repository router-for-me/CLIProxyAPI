package auth

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const deadLoginTestModel = "claude-opus-5-6"

func coolingClaudeAuth(id string, next time.Time) *Auth {
	return &Auth{
		ID: id, Provider: "claude", Status: StatusActive,
		ModelStates: map[string]*ModelState{deadLoginTestModel: {
			Status: StatusError, Unavailable: true, NextRetryAfter: next,
			Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: next},
		}},
	}
}

func deadLoginClaudeAuth(id string) *Auth {
	return &Auth{
		ID: id, Provider: "claude", Status: StatusError, Unavailable: true,
		StatusMessage: "unauthorized (refresh token invalid)",
		LastError:     &Error{Code: "unauthorized", Message: "refresh token invalid", HTTPStatus: http.StatusUnauthorized},
	}
}

// deadLoginPaths runs every code path that reports why no credential could be picked.
func deadLoginPaths(t *testing.T, auths []*Auth) map[string]error {
	t.Helper()
	out := map[string]error{}
	now := time.Now()
	_, out["selector"] = getAvailableAuths(auths, "claude", deadLoginTestModel, now)
	_, out["manager"] = NewManager(nil, nil, nil).availableAuthsForRouteModelWithPriorityMode(auths, "claude", deadLoginTestModel, now, false)
	for _, a := range auths {
		registerSchedulerModels(t, "claude", deadLoginTestModel, a.ID)
	}
	s := newSchedulerForTest(&FillFirstSelector{}, auths...)
	s.mu.Lock()
	defer s.mu.Unlock()
	out["scheduler mixed"] = s.mixedUnavailableErrorLocked([]string{"claude"}, deadLoginTestModel, nil)
	shard := s.providers["claude"].ensureModelLocked(canonicalModelLookupKey(deadLoginTestModel), now)
	out["scheduler shard"] = shard.unavailableErrorLocked("claude", deadLoginTestModel, nil)
	return out
}

// retryingLoginClaudeAuth is a rejected refresh token that the refresher still retries.
func retryingLoginClaudeAuth(id string) *Auth {
	now := time.Now()
	return &Auth{
		ID: id, Provider: "claude", Status: StatusError, Unavailable: true,
		StatusMessage: "invalid grant (retrying)", NextRefreshAfter: now.Add(time.Minute),
		Metadata:  map[string]any{"access_token": "expired", "expired": now.Add(-time.Hour).Format(time.RFC3339)},
		LastError: &Error{Message: "token refresh failed with status 400: invalid_grant", HTTPStatus: http.StatusBadRequest},
	}
}

func TestDeadLoginDoesNotHideCooldownReset(t *testing.T) {
	now := time.Now()
	auths := []*Auth{
		retryingLoginClaudeAuth("dl-retrying"),
		coolingClaudeAuth("dl-a", now.Add(24*time.Minute)),
		coolingClaudeAuth("dl-b", now.Add(14*time.Minute)),
		deadLoginClaudeAuth("dl-dead"),
	}
	for path, err := range deadLoginPaths(t, auths) {
		var cooldown *modelCooldownError
		if !errors.As(err, &cooldown) {
			t.Errorf("%s: want model cooldown, got %T %v", path, err, err)
			continue
		}
		if cooldown.StatusCode() != http.StatusTooManyRequests {
			t.Errorf("%s: status = %d, want 429", path, cooldown.StatusCode())
		}
		if cooldown.resetIn < 13*time.Minute || cooldown.resetIn > 14*time.Minute {
			t.Errorf("%s: resetIn = %v, want the earliest reset (~14m)", path, cooldown.resetIn)
		}
		if !strings.Contains(err.Error(), "cooling down") {
			t.Errorf("%s: message = %q", path, err)
		}
	}
}

func TestOnlyDeadLoginsStayUnavailable(t *testing.T) {
	for path, err := range deadLoginPaths(t, []*Auth{deadLoginClaudeAuth("dl-only-1"), deadLoginClaudeAuth("dl-only-2")}) {
		var cooldown *modelCooldownError
		if err == nil || errors.As(err, &cooldown) {
			t.Errorf("%s: dead logins must not report a cooldown, got %v", path, err)
		}
	}
}

func TestTemporarilyBlockedAuthStillPreventsCooldownReport(t *testing.T) {
	now := time.Now()
	blocked := coolingClaudeAuth("dl-blocked", now.Add(time.Minute))
	blocked.ModelStates[deadLoginTestModel].Quota = QuotaState{}
	for path, err := range deadLoginPaths(t, []*Auth{coolingClaudeAuth("dl-c", now.Add(20*time.Minute)), blocked, deadLoginClaudeAuth("dl-d")}) {
		var cooldown *modelCooldownError
		if err == nil || errors.As(err, &cooldown) {
			t.Errorf("%s: a non-quota block must not be reported as quota cooldown, got %v", path, err)
		}
	}
}

// retainedLoginClaudeAuth is briefly blocked for another reason when its refresh token is rejected.
// The access token is still valid, so the credential serves again once the short block ends.
func retainedLoginClaudeAuth(t *testing.T, id string, now, blockedUntil time.Time) *Auth {
	t.Helper()
	lastError := &Error{Message: "upstream unavailable", HTTPStatus: http.StatusServiceUnavailable}
	auth := &Auth{
		ID: id, Provider: "claude", Status: StatusError, Unavailable: true, NextRetryAfter: blockedUntil,
		Metadata: map[string]any{"access_token": "still-valid", "expired": now.Add(time.Hour).Format(time.RFC3339)},
		ModelStates: map[string]*ModelState{deadLoginTestModel: {
			Status: StatusError, Unavailable: true, NextRetryAfter: blockedUntil, LastError: lastError,
		}},
	}
	refreshErr := &Error{Message: "token refresh failed with status 400: invalid_grant", HTTPStatus: http.StatusBadRequest}
	if decision := ApplyCredentialRefreshFailure(auth, refreshErr, now, RefreshFailureOptions{}); !decision.RetainAccess {
		t.Fatalf("refresh failure must retain the valid access token, got %+v", decision)
	}
	return auth
}

func TestRetainedAccessTokenIsNotADeadLogin(t *testing.T) {
	now := time.Now()
	for path, err := range deadLoginPaths(t, []*Auth{
		coolingClaudeAuth("dl-long", now.Add(3*time.Hour)),
		retainedLoginClaudeAuth(t, "dl-retained", now, now.Add(time.Minute)),
	}) {
		var cooldown *modelCooldownError
		if err == nil || errors.As(err, &cooldown) {
			t.Errorf("%s: the credential usable in a minute must not be hidden behind the long cooldown, got %v", path, err)
		}
	}
}

func TestDeadLoginsDoNotMakeRecoverablePoolTerminal(t *testing.T) {
	now := time.Now()
	blocked := coolingClaudeAuth("dl-blocked-2", now.Add(time.Minute))
	blocked.ModelStates[deadLoginTestModel].Quota = QuotaState{}
	for path, err := range deadLoginPaths(t, []*Auth{
		deadLoginClaudeAuth("dl-dead-1"),
		deadLoginClaudeAuth("dl-dead-2"),
		coolingClaudeAuth("dl-cooling", now.Add(20*time.Minute)),
		blocked,
	}) {
		var terminal *terminalAuthError
		if err == nil || errors.As(err, &terminal) {
			t.Errorf("%s: a pool with recoverable credentials must not report a terminal login failure, got %v", path, err)
			continue
		}
		if !strings.Contains(err.Error(), "unauthorized (2)") {
			t.Errorf("%s: the dead logins must stay in the blocking reasons, got %v", path, err)
		}
	}
}

// An API key has no login that can die: invalid_grant from an inference request only pauses it.
func TestAPIKeyBackoffIsNotADeadLogin(t *testing.T) {
	now := time.Now()
	blockedUntil := now.Add(30 * time.Minute)
	lastError := &Error{Message: "invalid_grant", HTTPStatus: http.StatusBadRequest}
	apiKey := &Auth{
		ID: "dl-api-key", Provider: "claude", Status: StatusError, Unavailable: true, NextRetryAfter: blockedUntil,
		Attributes: map[string]string{AttributeAPIKey: "test-key"}, LastError: lastError,
		ModelStates: map[string]*ModelState{deadLoginTestModel: {
			Status: StatusError, Unavailable: true, NextRetryAfter: blockedUntil, LastError: lastError,
		}},
	}
	for path, err := range deadLoginPaths(t, []*Auth{coolingClaudeAuth("dl-long-2", now.Add(3*time.Hour)), apiKey}) {
		var cooldown *modelCooldownError
		if err == nil || errors.As(err, &cooldown) {
			t.Errorf("%s: the API key usable in 30 minutes must not be hidden behind the long cooldown, got %v", path, err)
		}
	}
}

// A dead login can still carry an earlier backoff, which says nothing about when the pool recovers.
func TestDeadLoginBackoffIsNotTheCooldownReset(t *testing.T) {
	now := time.Now()
	dead := retryingLoginClaudeAuth("dl-backoff")
	dead.Metadata = map[string]any{"refresh_token": "rejected"}
	dead.NextRetryAfter = now.Add(time.Minute)
	dead.ModelStates = map[string]*ModelState{deadLoginTestModel: {
		Status: StatusError, Unavailable: true, NextRetryAfter: dead.NextRetryAfter,
	}}
	for path, err := range deadLoginPaths(t, []*Auth{dead, coolingClaudeAuth("dl-cooling-2", now.Add(20*time.Minute))}) {
		var cooldown *modelCooldownError
		if !errors.As(err, &cooldown) {
			t.Errorf("%s: want model cooldown, got %T %v", path, err, err)
			continue
		}
		if cooldown.resetIn < 19*time.Minute || cooldown.resetIn > 20*time.Minute {
			t.Errorf("%s: resetIn = %v, want the cooling credential's reset (~20m)", path, cooldown.resetIn)
		}
	}
}
