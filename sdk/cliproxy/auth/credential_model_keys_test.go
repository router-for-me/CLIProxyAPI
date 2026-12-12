package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestMixedNodeModelFeedbackUsesSharedExecutionAndResetClocks(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			key := provider + "/Model"
			shared := &Auth{Provider: provider, ModelStates: map[string]*ModelState{key: {
				Status: StatusActive, UpdatedAt: now, LastObservedAt: now, QuotaResetAt: now,
			}}}
			old := &Auth{Provider: provider, ModelStates: map[string]*ModelState{"model": {
				Status: StatusError, Unavailable: true, NextRetryAfter: now.Add(time.Hour), LastError: &Error{HTTPStatus: 403}, UpdatedAt: now.Add(-time.Minute),
			}}}
			if MergeCredentialModelFeedback(shared, old, now, false, false) || len(shared.ModelStates) != 1 || shared.ModelStates[key].Unavailable {
				t.Fatal("legacy failure beat newer shared success")
			}
			newer := now.Add(time.Second)
			old.ModelStates["model"].UpdatedAt = newer
			old.ModelStates["model"].LastObservedAt = newer
			if !MergeCredentialModelFeedback(shared, old, newer, false, false) || len(shared.ModelStates) != 1 || !shared.ModelStates[key].Unavailable || !shared.ModelStates[key].QuotaResetAt.Equal(now) {
				t.Fatal("newer legacy failure lost its state or reset fence")
			}
			// Simulate an older peer writing a bare model record alongside the canonical row.
			bare := old.ModelStates["model"].Clone()
			bare.UpdatedAt = newer.Add(time.Second)
			bare.LastObservedAt = bare.UpdatedAt
			bare.QuotaResetAt = time.Time{}
			shared.ModelStates["MODEL"] = bare
			keys := ResolveCredentialModelKeys(provider, key, "public(high)", shared.ModelStates, identityModelState)
			originalUntil := now.Add(30 * time.Minute)
			records, changed := ConsolidateCredentialModelState(keys, shared.ModelStates, []CooldownStateRecord{
				{Model: "MODEL", IndependentForceCooldownUntil: originalUntil}, {Model: key}, {Model: "sibling"},
			}, modelQuotaResetAt)
			if !changed || len(records) != 2 || records[0].Model != key || !records[0].IndependentForceCooldownUntil.Equal(originalUntil) || records[1].Model != "sibling" || len(shared.ModelStates) != 1 || shared.ModelStates[key] != bare || !bare.QuotaResetAt.Equal(now) {
				t.Fatal("legacy private cooldown and its state did not move together")
			}
		})
	}
}

func TestDevinIndependentRegisteredModelKeys(t *testing.T) {
	const bare, qualified = "widget", "devin/widget"
	for _, failed := range []string{bare, qualified} {
		t.Run(failed, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.RegisterExecutor(schedulerProviderTestExecutor{provider: "devin"})
			id := t.Name()
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, "devin", []*registry.ModelInfo{{ID: bare}, {ID: qualified}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			auth, err := manager.Register(t.Context(), &Auth{ID: id, Provider: "devin", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			for _, model := range []string{bare, qualified} {
				if got := manager.ResolveExecutionModel(auth, model); got != model {
					t.Fatalf("execution model for %q = %q", model, got)
				}
			}
			manager.MarkResult(t.Context(), Result{AuthID: id, Provider: "devin", Model: failed, RouteModel: failed, Error: &Error{HTTPStatus: 403, Message: "forbidden"}})
			for _, model := range []string{bare, qualified} {
				picked, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"devin"}, model, cliproxyexecutor.Options{}, nil)
				if ready := errPick == nil && picked != nil; ready != (model != failed) {
					t.Errorf("pick %q after %q failed: ready=%t, err=%v", model, failed, ready, errPick)
				}
			}
			other := bare
			if failed == bare {
				other = qualified
			}
			manager.MarkResult(t.Context(), Result{AuthID: id, Provider: "devin", Model: other, RouteModel: other, Success: true})
			current, _ := manager.GetByID(id)
			if state := current.ModelStates[failed]; state == nil || !state.Unavailable || current.ModelStates[other] == nil || current.ModelStates[other].Unavailable {
				t.Errorf("success on %q affected failure on %q: states=%v", other, failed, current.ModelStates)
			}
		})
	}
}

func TestPublishedLegacyLookupUsesOnlyTheOwningCatalog(t *testing.T) {
	const bare, qualified = "widget", "devin/widget"
	id := t.Name()
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	states := map[string]*ModelState{bare: {Status: StatusError, Unavailable: true, NextRetryAfter: deadline, LastError: &Error{HTTPStatus: 403}}}
	manager := NewManager(nil, nil, nil)
	auth, err := manager.Register(t.Context(), &Auth{ID: id, Provider: "devin", Status: StatusActive, ModelStates: states})
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(id) })
	for _, target := range []string{"devin/other", qualified} {
		reg.RegisterClient(id, "devin", []*registry.ModelInfo{{ID: bare, SourceModelID: target}, {ID: qualified, SourceModelID: qualified}})
		blocked, _, next := ModelAvailability(auth, qualified, now)
		if blocked != (target == qualified) || (blocked && !next.Equal(deadline)) {
			t.Errorf("bare route to %s: blocked=%t, retry=%s", target, blocked, next)
		}
		// A host-owned projection with the same ID does not belong to the local registry.
		header := &Auth{ID: id, Provider: "devin", Status: StatusActive}
		blocked, _, next = ProjectedModelAvailability(header, states, nil, (*ModelState).Clone, qualified, now)
		if !blocked || !next.Equal(deadline) {
			t.Errorf("local route to %s changed host projection: blocked=%t, retry=%s", target, blocked, next)
		}
	}
}

func TestResetAtLegacyExecutionTimeClearsOnlyQuota(t *testing.T) {
	reset := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	canonical := &ModelState{Status: StatusActive, UpdatedAt: reset, QuotaResetAt: reset}
	states := map[string]*ModelState{"devin/m": canonical, "m": {UpdatedAt: reset, Unavailable: true, Quota: QuotaState{Exceeded: true}}}
	if keys := ResolveCredentialModelKeys("devin", "devin/m", "", states, identityModelState); keys.Current != "devin/m" {
		t.Fatal("quota at the reset watermark was reopened")
	}
	states["m"] = &ModelState{LastError: &Error{HTTPStatus: 403}, UpdatedAt: reset.Add(-time.Second), NextRetryAfter: reset.Add(time.Hour), Unavailable: true}
	if keys := ResolveCredentialModelKeys("devin", "devin/m", "", states, identityModelState); keys.Current != "m" {
		t.Fatal("a reset-only row cleared an independent failure")
	}
}
