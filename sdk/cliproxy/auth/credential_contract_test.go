package auth_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCredentialResultMatchesStandaloneAfterRestart(t *testing.T) {
	const accountBody = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":2700}}`
	now := time.Now().UTC()
	retry := 45 * time.Minute
	key := &auth.Auth{ID: t.Name(), Provider: "codex", Status: auth.StatusActive}
	local := auth.NewManager(nil, nil, nil)
	if _, err := local.Register(t.Context(), key.Clone()); err != nil {
		t.Fatal(err)
	}
	result := auth.Result{AuthID: key.ID, Provider: key.Provider, Model: "first", Error: &auth.Error{HTTPStatus: 429, Message: accountBody}, CredentialScope: true, RetryAfter: &retry}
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

func TestQuotaWindowMatchesStandaloneForPersistedOverflow(t *testing.T) {
	now := time.Now()
	q := auth.QuotaState{BackoffLevel: 64}
	next, level := auth.QuotaRecoveryWindow(q, now, nil)
	if level != 65 || next.Sub(now) != time.Second {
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

func TestProjectedModelAvailabilityPublishedLegacyKeys(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, provider := range []string{"copilot", "devin"} {
		for _, tc := range []struct {
			name        string
			status      int
			observed    time.Time
			prefixed    *auth.ModelState
			model       string
			wantBlocked bool
		}{
			{name: "legacy forbidden", status: http.StatusForbidden, observed: at, model: "m", wantBlocked: true},
			{name: "older legacy quota", status: http.StatusTooManyRequests, observed: at.Add(-time.Minute), model: "m", prefixed: &auth.ModelState{Status: auth.StatusActive, UpdatedAt: at, LastObservedAt: at}},
			{name: "newer legacy forbidden", status: http.StatusForbidden, observed: at, model: "m", prefixed: &auth.ModelState{Status: auth.StatusActive, UpdatedAt: at.Add(-time.Minute), LastObservedAt: at.Add(-time.Minute)}, wantBlocked: true},
			{name: "equal observation prefers prefixed", status: http.StatusForbidden, observed: at, model: "m", prefixed: &auth.ModelState{Status: auth.StatusActive, UpdatedAt: at, LastObservedAt: at}},
			{name: "quota reset fences legacy", status: http.StatusTooManyRequests, observed: at, model: "m", prefixed: &auth.ModelState{Status: auth.StatusActive, UpdatedAt: at, QuotaResetAt: at}},
			{name: "reset preserves independent forbidden", status: http.StatusForbidden, observed: at.Add(-time.Minute), model: "m", prefixed: &auth.ModelState{Status: auth.StatusActive, UpdatedAt: at, QuotaResetAt: at}, wantBlocked: true},
			{name: "rebound public alias", status: http.StatusForbidden, observed: at, model: "other"},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				a := &auth.Auth{ID: "key", Provider: provider, Status: auth.StatusActive}
				retry := time.Hour
				auth.ApplyCredentialResult(a, auth.Result{AuthID: a.ID, Provider: provider, Model: "m", Error: &auth.Error{HTTPStatus: tc.status, Message: "model failure"}, RetryAfter: &retry}, tc.observed, auth.CredentialResultPolicy{})
				if tc.prefixed != nil {
					a.ModelStates[provider+"/m"] = tc.prefixed.Clone()
				}
				if tc.model == "other" {
					// A public alias used to target m, but now resolves to another upstream.
					a.ModelStates["public"] = a.ModelStates["m"].Clone()
				}
				records := auth.CredentialCooldowns(a, at, false)
				if len(records) == 0 {
					t.Fatal("missing persisted cooldown records")
				}
				raw, err := json.Marshal(a)
				if err != nil {
					t.Fatal(err)
				}
				var public auth.Auth
				if err := json.Unmarshal(raw, &public); err != nil {
					t.Fatal(err)
				}
				model := provider + "/" + tc.model
				want, reason, deadline := auth.ModelAvailability(a, model, at)
				if want != tc.wantBlocked {
					t.Fatalf("full snapshot blocked=%v, want %v", want, tc.wantBlocked)
				}
				for _, persisted := range [][]auth.CooldownStateRecord{nil, records} {
					base := public
					base.ModelStates = nil
					got, why, next := auth.ProjectedModelAvailability(&base, public.ModelStates, persisted, (*auth.ModelState).Clone, model, at)
					if got != want || why != reason || !next.Equal(deadline) {
						t.Fatalf("records=%d got (%v,%s,%v), want (%v,%s,%v)", len(persisted), got, why, next, want, reason, deadline)
					}
				}
				if public.ModelStates["m"] == nil || len(public.ModelStates) != len(a.ModelStates) {
					t.Fatal("read projection migrated the source state map")
				}
			})
		}
	}
}

func TestProjectedModelAvailabilityPublishedLegacyAccountCooldowns(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			a := &auth.Auth{ID: "key", Provider: provider, Status: auth.StatusActive}
			auth.ApplyCredentialResult(a, auth.Result{AuthID: a.ID, Provider: provider, Model: "m", Error: &auth.Error{HTTPStatus: http.StatusForbidden, Message: "model forbidden"}}, at, auth.CredentialResultPolicy{})
			retry := 10 * time.Minute
			auth.ApplyCredentialResult(a, auth.Result{AuthID: a.ID, Provider: provider, Model: "sibling", CredentialScope: true, Error: &auth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"}, RetryAfter: &retry}, at.Add(time.Minute), auth.CredentialResultPolicy{})
			records := auth.CredentialCooldowns(a, at.Add(time.Minute), false)
			raw, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var public auth.Auth
			if err := json.Unmarshal(raw, &public); err != nil {
				t.Fatal(err)
			}
			for _, elapsed := range []time.Duration{2 * time.Minute, 12 * time.Minute} {
				now := at.Add(elapsed)
				full := public.Clone()
				auth.RestoreProjectedCredentialCooldowns(full, records, now, false)
				for _, model := range []string{provider + "/m", provider + "/other"} {
					base := public
					base.ModelStates = nil
					got, why, next := auth.ProjectedModelAvailability(&base, public.ModelStates, records, (*auth.ModelState).Clone, model, now)
					want, reason, deadline := auth.ModelAvailability(full, model, now)
					if got != want || why != reason || !next.Equal(deadline) {
						t.Fatalf("%s at %s got (%v,%s,%v), want (%v,%s,%v)", model, elapsed, got, why, next, want, reason, deadline)
					}
				}
			}
		})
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

func TestStandaloneCredentialTransientProbe(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	key := &auth.Auth{ID: t.Name(), Provider: "codex", Status: auth.StatusActive}
	probe := &auth.CredentialTransientProbeFeedback{InferenceAttempt: true}
	policy := auth.CredentialResultPolicy{TransientProbe: probe}
	failure := auth.Result{
		AuthID: key.ID, Provider: key.Provider, Model: "model",
		Error: &auth.Error{HTTPStatus: http.StatusBadGateway},
	}
	success := auth.Result{AuthID: key.ID, Provider: key.Provider, Model: "model", Success: true}
	assertDeadline := func(want time.Time) {
		t.Helper()
		if got := key.ModelStates[failure.Model].NextRetryAfter; !got.Equal(want) {
			t.Fatalf("retry deadline %v, want %v", got, want)
		}
	}
	auth.ApplyCredentialResult(key, failure, now, policy)
	assertDeadline(now.Add(10 * time.Second))
	if deadline, pending := auth.TransientProbeDeadline(key, failure.Model); !pending || !deadline.Equal(now.Add(10*time.Second)) {
		t.Fatalf("public probe deadline = %v, pending = %v", deadline, pending)
	}
	now = now.Add(11 * time.Second)
	auth.ApplyCredentialResult(key, success, now, policy)
	assertDeadline(now.Add(-time.Second))
	auth.ApplyCredentialResult(key, failure, now, policy)
	assertDeadline(now.Add(-time.Second))

	probe.AdmittedProbe = true
	for _, seconds := range []int{20, 40, 60, 60} {
		auth.ApplyCredentialResult(key, failure, now, policy)
		delay := time.Duration(seconds) * time.Second
		assertDeadline(now.Add(delay))
		now = now.Add(delay + time.Second)
	}
	auth.ApplyCredentialResult(key, success, now, policy)
	assertDeadline(time.Time{})
	if _, pending := auth.TransientProbeDeadline(key, failure.Model); pending {
		t.Fatal("successful probe still pending")
	}
	probe.AdmittedProbe = false
	auth.ApplyCredentialResult(key, failure, now, policy)
	assertDeadline(now.Add(10 * time.Second))

	retry := 30 * time.Second
	failure.RetryAfter = &retry
	now = now.Add(11 * time.Second)
	probe.AdmittedProbe = true
	auth.ApplyCredentialResult(key, failure, now, policy)
	assertDeadline(now.Add(retry))
}
