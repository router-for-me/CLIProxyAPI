package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const catalogMissBody = `{"error":{"code":"model_not_found","type":"invalid_request_error","param":"model","message":"unknown provider for model upstream/model"}}`

func TestCatalogMissPolicy(t *testing.T) {
	now := time.Unix(100000, 0)
	for _, tc := range []struct {
		name              string
		hint, prior, want time.Duration
		disabled          bool
	}{
		{name: "positive retry hint", hint: 24 * time.Hour, want: 24 * time.Hour},
		{name: "zero hint", want: time.Minute},
		{name: "negative hint", hint: -time.Second, want: time.Minute},
		{name: "cooling disabled", hint: time.Hour, disabled: true},
		{name: "existing longer deadline", prior: 3 * time.Hour, want: 3 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{ID: "proxy"}
			if tc.prior > 0 {
				ApplyCredentialResult(a, Result{Model: "alias", Error: &Error{HTTPStatus: 404, Message: "not found"}, RetryAfter: &tc.prior}, now, CredentialResultPolicy{})
			}
			ApplyCredentialResult(a, Result{Model: "alias", Error: resultErrorFromError(&statusBearingError{status: 400, msg: catalogMissBody}), RetryAfter: &tc.hint}, now, CredentialResultPolicy{DisableCooling: tc.disabled})
			state := a.ModelStates["alias"]
			if tc.disabled {
				if !state.NextRetryAfter.IsZero() || state.Unavailable {
					t.Fatalf("disabled cooling: %+v", state)
				}
				return
			}
			if got := state.NextRetryAfter.Sub(now); got != tc.want {
				t.Fatalf("cooldown %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProxyCatalogMissRequiresStructured400(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{404, catalogMissBody},
		{400, `unknown provider for model test`},
		{400, `{"error":{"message":"unknown provider for model test","code":"unsupported"}}`},
		{400, `{"error":{"message":"unknown provider for model ","code":"model_not_found"}}`},
		{400, `{"error":{"message":"model does not exist","code":"model_not_found"}}`},
	} {
		if isProxyCatalogMiss(&Error{HTTPStatus: tc.status, Code: "model_not_found", Message: tc.body}) {
			t.Errorf("unexpected catalog miss for %d %q", tc.status, tc.body)
		}
	}
}

func TestCatalogMissSurvivesAliasMerge(t *testing.T) {
	for _, incoming := range []bool{false, true} {
		now := time.Unix(100000, 0)
		a := &Auth{ID: "proxy"}
		r := Result{Model: "alias", Error: resultErrorFromError(&statusBearingError{status: http.StatusBadRequest, msg: catalogMissBody})}
		ApplyCredentialResult(a, r, now, CredentialResultPolicy{})
		other := &ModelState{UpdatedAt: now.Add(time.Second)}
		if incoming {
			a.ModelStates[r.Model], other = other, a.ModelStates[r.Model]
		}
		mergeOrSetModelState(a, r.Model, other)
		ApplyCredentialResult(a, r, now.Add(2*time.Second), CredentialResultPolicy{})
		if got := a.ModelStates[r.Model].NextRetryAfter.Sub(now); got != time.Minute {
			t.Fatalf("incoming=%t: duplicate after merge moved deadline to %v", incoming, got)
		}
		now = now.Add(time.Minute + time.Second)
		ApplyCredentialResult(a, r, now, CredentialResultPolicy{})
		if got := a.ModelStates[r.Model].NextRetryAfter.Sub(now); got != 2*time.Minute {
			t.Fatalf("incoming=%t: cooldown after merge = %v, want 2m", incoming, got)
		}
	}
}

func TestCatalogMissSurvivesExpiryReconciliation(t *testing.T) {
	const id, model = "catalog-expiry-client", "catalog-expiry-model"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	manager := NewManager(nil, nil, nil)
	a := &Auth{ID: id, Provider: "codex", Status: StatusActive}
	r := Result{AuthID: id, Model: model, Error: resultErrorFromError(&statusBearingError{status: http.StatusBadRequest, msg: catalogMissBody})}
	ApplyCredentialResult(a, r, time.Now().Add(-2*time.Minute), CredentialResultPolicy{})
	if _, err := manager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	manager.ReconcileRegistryModelStates(t.Context(), id)
	current, ok := manager.GetByID(id)
	if !ok || current.ModelStates[model] == nil || !modelStateIsClean(current.ModelStates[model]) {
		t.Fatal("expected expired state to be cleared for a supported model")
	}
	now := time.Now()
	ApplyCredentialResult(current, r, now, CredentialResultPolicy{})
	if got := current.ModelStates[model].NextRetryAfter.Sub(now); got != 2*time.Minute {
		t.Fatalf("after expiry reconciliation: cooldown %v, want 2m", got)
	}
}

func TestCatalogMissCooldown(t *testing.T) {
	now := time.Unix(100000, 0)
	a := &Auth{ID: "proxy"}
	r := Result{AuthID: a.ID, Model: "alias", Error: resultErrorFromError(&statusBearingError{status: http.StatusBadRequest, msg: catalogMissBody})}
	for i := 0; i < 14; i++ {
		ApplyCredentialResult(a, r, now, CredentialResultPolicy{})
		s := a.ModelStates[r.Model]
		want := min(time.Minute<<i, 12*time.Hour)
		if got := s.NextRetryAfter.Sub(now); got != want {
			t.Fatalf("miss %d: cooldown %v, want %v", i+1, got, want)
		}
		if s.Quota.Exceeded || s.Quota.BackoffLevel != 0 {
			t.Fatalf("catalog miss changed quota: %+v", s.Quota)
		}
		// In-flight requests from the same probe window must not exhaust backoff.
		deadline := s.NextRetryAfter
		ApplyCredentialResult(a, r, now.Add(time.Second), CredentialResultPolicy{})
		if !s.NextRetryAfter.Equal(deadline) {
			t.Fatalf("duplicate miss moved deadline by %v", s.NextRetryAfter.Sub(deadline))
		}
		now = s.NextRetryAfter.Add(time.Second)
	}
	ApplyCredentialResult(a, Result{Model: r.Model, Success: true}, now, CredentialResultPolicy{})
	ApplyCredentialResult(a, r, now, CredentialResultPolicy{})
	if got := a.ModelStates[r.Model].NextRetryAfter.Sub(now); got != time.Minute {
		t.Fatalf("after success: cooldown %v, want one minute", got)
	}
}
