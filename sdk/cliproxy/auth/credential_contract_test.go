package auth_test

import (
	"fmt"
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

func TestReleaseCredentialQuotaAfterRestoringPublicProjection(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a := &auth.Auth{ID: "key", Provider: "codex", Status: auth.StatusActive}
	force := auth.Result{AuthID: a.ID, Model: "model", Error: &auth.Error{Code: auth.ErrorCodeForceCooldown, HTTPStatus: 403, Message: "forbidden"}}
	auth.ApplyCredentialResult(a, force, at, auth.CredentialResultPolicy{})
	delay := 45 * time.Minute
	account := auth.Result{AuthID: a.ID, Model: "model", CredentialScope: true, Error: &auth.Error{HTTPStatus: 429, Message: "quota"}, RetryAfter: &delay}
	auth.ApplyCredentialResult(a, account, at.Add(time.Second), auth.CredentialResultPolicy{})
	records := auth.CredentialCooldowns(a, at.Add(time.Second), false)
	body, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var restored auth.Auth
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	auth.RestoreCredentialCooldowns(&restored, records, at.Add(2*time.Second), false)
	if !auth.ReleaseCredentialQuota(&restored, at.Add(3*time.Second)) {
		t.Fatal("account quota was not released")
	}
	blocked, _, next := auth.ModelAvailability(&restored, "model", at.Add(4*time.Second))
	state := restored.ModelStates["model"]
	if !blocked || !next.Equal(at.Add(30*time.Minute)) || state.LastError == nil || state.LastError.HTTPStatus != 403 || state.Quota.Exceeded {
		t.Fatalf("restored independent failure = %+v, blocked=%v, next=%v", state, blocked, next)
	}
}

func TestProjectedModelAvailabilityMatchesFullSnapshot(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a := &auth.Auth{ID: "key", Provider: "codex", Status: auth.StatusActive, ModelStates: make(map[string]*auth.ModelState)}
	for i := range 100 {
		a.ModelStates[fmt.Sprintf("healthy-%d", i)] = &auth.ModelState{Status: auth.StatusActive}
	}
	a.ModelStates["LEGACY(high)"] = &auth.ModelState{Status: auth.StatusDisabled}
	compare := func(records []auth.CooldownStateRecord, now time.Time, limitConversions bool) {
		t.Helper()
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		var public auth.Auth
		if err := json.Unmarshal(raw, &public); err != nil {
			t.Fatal(err)
		}
		full := public.Clone()
		auth.RestoreCredentialCooldowns(full, records, now, false)
		for _, model := range []string{"healthy-1", "limited", "unknown", "legacy(low)", ""} {
			base := public
			base.ModelStates = nil
			converted := 0
			project := func(s *auth.ModelState) *auth.ModelState { converted++; return s.Clone() }
			got, why, next := auth.ProjectedModelAvailability(&base, public.ModelStates, records, project, model, now)
			want, reason, deadline := auth.ModelAvailability(full, model, now)
			if got != want || why != reason || !next.Equal(deadline) {
				t.Fatalf("%s got (%v,%s,%v), want (%v,%s,%v)", model, got, why, next, want, reason, deadline)
			}
			if limitConversions && model != "" && converted > 2 {
				t.Fatalf("query for %s copied %d independent model states", model, converted)
			}
		}
	}
	compare(nil, at, true)
	wait := time.Hour
	modelFailure := auth.Result{AuthID: a.ID, Model: "limited", Error: &auth.Error{HTTPStatus: 429, Message: "model quota"}, RetryAfter: &wait}
	auth.ApplyCredentialResult(a, modelFailure, at, auth.CredentialResultPolicy{})
	records := auth.CredentialCooldowns(a, at, false)
	compare(records, at, true)
	wait = 10 * time.Minute
	auth.ApplyCredentialResult(a, auth.Result{AuthID: a.ID, Model: "account", CredentialScope: true, Error: &auth.Error{HTTPStatus: 429, Message: "account quota"}, RetryAfter: &wait}, at.Add(time.Minute), auth.CredentialResultPolicy{})
	records = auth.CredentialCooldowns(a, at.Add(time.Minute), false)
	compare(records, at.Add(2*time.Minute), true)
	compare(records, at.Add(12*time.Minute), false)
}
