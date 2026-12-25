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
