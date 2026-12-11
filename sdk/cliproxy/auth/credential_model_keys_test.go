package auth

import (
	"testing"
	"time"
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
