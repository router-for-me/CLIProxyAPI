package auth_test

import (
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/feedback"
)

func TestCredentialResultMatchesStandaloneAfterRestart(t *testing.T) {
	const accountBody = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":2700}}`
	now := time.Now().UTC()
	facts := feedback.LegacyFailure("codex", 429, accountBody, false, now)
	if facts == nil || !facts.CredentialScope || facts.RetryAfter == nil || *facts.RetryAfter != 45*time.Minute {
		t.Fatalf("Codex classification: %+v", facts)
	}
	key := &auth.Auth{ID: t.Name(), Provider: "codex", Status: auth.StatusActive}
	local := auth.NewManager(nil, nil, nil)
	if _, err := local.Register(t.Context(), key.Clone()); err != nil {
		t.Fatal(err)
	}
	result := auth.Result{AuthID: key.ID, Provider: key.Provider, Model: "first", Error: &auth.Error{HTTPStatus: 429, Code: facts.Code, Message: accountBody}, CredentialScope: facts.CredentialScope, RetryAfter: facts.RetryAfter}
	local.MarkResult(t.Context(), result)
	auth.ApplyCredentialResult(key, result, now, auth.CredentialResultPolicy{})
	records := auth.CredentialCooldowns(key, now, false)
	wire, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	var saved []auth.CooldownStateRecord
	if err = json.Unmarshal(wire, &saved); err != nil {
		t.Fatal(err)
	}
	restored := &auth.Auth{ID: key.ID, Provider: key.Provider, Status: auth.StatusActive}
	auth.RestoreCredentialCooldowns(restored, saved, now, false)
	standalone, ok := local.GetByID(key.ID)
	if !ok {
		t.Fatal("unregistered standalone auth")
	}
	for _, model := range []string{"first", "sibling"} {
		for _, candidate := range []*auth.Auth{standalone, key, restored} {
			blocked, _, deadline := auth.ModelAvailability(candidate, model, now)
			if !blocked || deadline.Before(now.Add(45*time.Minute-time.Second)) || deadline.After(now.Add(45*time.Minute+time.Second)) {
				t.Fatalf("%s block=%v deadline=%v", model, blocked, deadline)
			}
		}
	}
	// Normal traffic must not release an account-wide throttle.
	auth.ApplyCredentialResult(restored, auth.Result{AuthID: key.ID, Model: "sibling", Success: true}, now.Add(time.Second), auth.CredentialResultPolicy{})
	if blocked, _, _ := auth.ModelAvailability(restored, "sibling", now.Add(time.Second)); !blocked {
		t.Fatal("ordinary success released shared quota")
	}
}

func TestQuotaWindowSaturatesForPersistedExtremeLevel(t *testing.T) {
	now := time.Now()
	q := auth.QuotaState{BackoffLevel: int(^uint(0) >> 1)}
	next, level := auth.QuotaRecoveryWindow(q, now, nil)
	if level != q.BackoffLevel || next.Sub(now) != 30*time.Minute {
		t.Fatalf("retry after %v at level %v", next.Sub(now), level)
	}
}

func TestCredentialResultReportsEffectiveScope(t *testing.T) {
	key := &auth.Auth{ID: t.Name(), Provider: "devin", Status: auth.StatusActive}
	result := auth.Result{AuthID: key.ID, Provider: key.Provider, Model: "metered", CredentialScope: true, Error: &auth.Error{HTTPStatus: 429, Message: "weekly usage quota exhausted"}}
	now := time.Now()
	if account := auth.ApplyCredentialResult(key, result, now, auth.CredentialResultPolicy{DevinModelLevelCooling: true}); account {
		t.Fatal("model-level policy returned an account-wide observation")
	}
	if blocked, _, _ := auth.ModelAvailability(key, "other", now); blocked {
		t.Fatal("model-level policy blocked a sibling")
	}
}
