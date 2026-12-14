package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestRestoreCooldownStatesReconcilesPublishedForceBeforeSelection(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%t", provider, reverse), func(t *testing.T) {
				now := time.Now().UTC()
				deadline := now.Add(time.Hour)
				id, model := t.Name(), provider+"/m"
				manager := NewManager(nil, nil, nil)
				if _, err := manager.Register(t.Context(), &Auth{ID: id, Provider: provider, Status: StatusActive}); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model, MetadataModelID: "m"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				records := []CooldownStateRecord{
					{AuthID: id, Provider: provider, Model: "m", UpdatedAt: now.Add(-time.Minute), NextRetryAfter: deadline,
						LastError: &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 403}, ForceCooldownEvaluated: true, ForceCooldownUntil: deadline},
					{AuthID: id, Provider: provider, Model: model, UpdatedAt: now, NextRetryAfter: now.Add(10 * time.Minute),
						LastError: &Error{HTTPStatus: 429}, ForceCooldownEvaluated: true,
						Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(10 * time.Minute)}},
				}
				if reverse {
					records[0], records[1] = records[1], records[0]
				}
				store := &recordingCooldownStateStore{load: records}
				manager.SetCooldownStateStore(store)
				if err := manager.RestoreCooldownStates(t.Context()); err != nil {
					t.Fatal(err)
				}
				auth, _ := manager.GetByID(id)
				blocked, _, next := ModelAvailability(auth, model, now.Add(20*time.Minute))
				if !blocked || !next.Equal(deadline) {
					t.Fatalf("restored model blocked=%t until %s, want %s", blocked, next, deadline)
				}
				if len(auth.ModelStates) != 1 || auth.ModelStates[model] == nil || !effectiveModelForceUntil(auth.ModelStates[model]).Equal(deadline) {
					t.Fatalf("restored keys lost canonical force provenance: %+v", auth.ModelStates)
				}
				if !reg.IsModelSuspendedForClient(id, model) {
					t.Fatal("restored force cooldown was not projected to the registry")
				}
				for _, record := range store.savedRecords() {
					if record.Model != "" && (record.Model != model || !record.ForceCooldownUntil.Equal(deadline)) {
						t.Fatalf("persisted force cooldown was not reconciled: %+v", record)
					}
				}
			})
		}
	}
}

func TestRestoreLegacyAfterNewerObservation(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, observation := range []string{"success", "quota reset"} {
			t.Run(provider+"/"+observation, func(t *testing.T) {
				now := time.Now().UTC()
				failedAt, observedAt := now.Add(-2*time.Minute), now.Add(-time.Minute)
				id, model := t.Name(), provider+"/m"
				state := &ModelState{Status: StatusActive, UpdatedAt: observedAt, LastObservedAt: observedAt}
				if observation == "quota reset" {
					state.UpdatedAt, state.LastObservedAt = failedAt.Add(-time.Minute), failedAt.Add(-time.Minute)
					state.QuotaResetAt = observedAt
				}
				manager := NewManager(nil, nil, nil)
				if _, err := manager.Register(t.Context(), &Auth{ID: id, Provider: provider, Status: StatusActive, ModelStates: map[string]*ModelState{
					model: state,
				}}); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model, MetadataModelID: "m"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				store := &recordingCooldownStateStore{load: []CooldownStateRecord{{
					AuthID: id, Provider: provider, Model: "m", UpdatedAt: failedAt, LastObservedAt: failedAt,
					NextRetryAfter: now.Add(time.Hour), LastError: &Error{HTTPStatus: 429},
					Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)},
				}}}
				manager.SetCooldownStateStore(store)
				if err := manager.RestoreCooldownStates(t.Context()); err != nil {
					t.Fatal(err)
				}
				auth, _ := manager.GetByID(id)
				if blocked, _, deadline := ModelAvailability(auth, model, now); blocked {
					t.Fatalf("older quota reopened %s cooldown until %s after %s", model, deadline, observation)
				}
				if reg.IsModelSuspendedForClient(id, model) || reg.IsModelQuotaExceededForClient(id, model) {
					t.Fatal("invalidated cooldown was published to the registry")
				}
				if saved := store.savedRecords(); len(saved) != 0 {
					t.Fatalf("invalidated cooldown was persisted: %+v", saved)
				}
				if got := auth.ModelStates[model]; got == nil || !got.LastObservedAt.Equal(state.LastObservedAt) || !got.QuotaResetAt.Equal(state.QuotaResetAt) {
					t.Fatalf("newer model clocks were changed: %+v", got)
				}
			})
		}
	}
}

func TestRestoreLegacyObservationPreservesValidLayers(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, tc := range []struct {
			name       string
			success    bool
			newerQuota bool
			wrapped    bool
		}{
			{name: "reset retains independent force"},
			{name: "success clears old independent force", success: true},
			{name: "reset retains newer quota", newerQuota: true},
			{name: "reset under account wrap", wrapped: true},
			{name: "success under account wrap", success: true, wrapped: true},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				now := time.Now().UTC()
				id, model := t.Name(), provider+"/m"
				observedAt := now.Add(-time.Minute)
				failedAt := now.Add(-2 * time.Minute)
				if tc.newerQuota {
					failedAt = now.Add(-30 * time.Second)
				}
				legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
				ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 403}}, failedAt.Add(-time.Minute), CredentialResultPolicy{})
				forceUntil := effectiveModelForceUntil(legacy.ModelStates["m"])
				delay := time.Hour
				ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429}, RetryAfter: &delay}, failedAt, CredentialResultPolicy{})
				if tc.wrapped {
					delay = 2 * time.Hour
					ApplyCredentialFeedback(legacy, Result{Model: "metered", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}, failedAt.Add(time.Second), CredentialResultPolicy{})
				}
				var records []CooldownStateRecord
				for _, record := range CredentialCooldowns(legacy, now, false) {
					if record.Model == "m" || record.Model == "" {
						records = append(records, record)
					}
				}
				state := &ModelState{Status: StatusActive, UpdatedAt: failedAt.Add(-time.Minute), LastObservedAt: failedAt.Add(-time.Minute), QuotaResetAt: observedAt}
				if tc.success {
					state.UpdatedAt, state.LastObservedAt, state.QuotaResetAt = observedAt, observedAt, time.Time{}
				}
				manager := NewManager(nil, nil, nil)
				if _, err := manager.Register(t.Context(), &Auth{ID: id, Provider: provider, Status: StatusActive, ModelStates: map[string]*ModelState{
					model:                 state,
					provider + "/sibling": {Status: StatusError, Unavailable: true, UpdatedAt: failedAt, NextRetryAfter: now.Add(3 * time.Hour), LastError: &Error{HTTPStatus: 403}},
				}}); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/sibling", SourceModelID: provider + "/sibling"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				store := &recordingCooldownStateStore{load: records}
				manager.SetCooldownStateStore(store)
				if err := manager.RestoreCooldownStates(t.Context()); err != nil {
					t.Fatal(err)
				}
				auth, _ := manager.GetByID(id)
				if tc.wrapped {
					if blocked, _, next := ModelAvailability(auth, model, now); !blocked || !next.Equal(legacy.Quota.NextRecoverAt) {
						t.Fatalf("account wrap changed: blocked=%t until %s", blocked, next)
					}
					if !ReleaseCredentialQuota(auth, now) {
						t.Fatal("missing restored account quota")
					}
				}
				blocked, _, next := ModelAvailability(auth, model, now)
				wantDeadline := forceUntil
				if tc.newerQuota {
					wantDeadline = failedAt.Add(time.Hour)
				}
				if blocked != !tc.success || (blocked && !next.Equal(wantDeadline)) {
					t.Fatalf("independent model blocked=%t until %s, want blocked=%t until %s", blocked, next, !tc.success, wantDeadline)
				}
				if !tc.success && !tc.newerQuota {
					got := auth.ModelStates[model]
					if got.Quota.Exceeded || got.LastError == nil || got.LastError.HTTPStatus != 403 || !effectiveModelForceUntil(got).Equal(forceUntil) {
						t.Fatalf("quota reset changed independent force provenance: %+v", got)
					}
				}
				if blocked, _, next := ModelAvailability(auth, provider+"/sibling", now); !blocked || !next.Equal(now.Add(3*time.Hour)) {
					t.Fatalf("unrelated sibling cooldown changed: blocked=%t until %s", blocked, next)
				}
			})
		}
	}
}

func TestReviewRestoreLegacyFailureAfterSuccessUnderLiveWrap(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			id, model := t.Name(), provider+"/m"
			auth := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(auth, Result{Model: model, Success: true}, now.Add(-time.Minute), CredentialResultPolicy{})
			delay := 10 * time.Minute
			ApplyCredentialFeedback(auth, Result{Model: provider + "/sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}, now.Add(-30*time.Second), CredentialResultPolicy{})
			accountUntil := auth.Quota.NextRecoverAt
			manager := NewManager(nil, nil, nil)
			if _, err := manager.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/sibling", SourceModelID: provider + "/sibling"}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			deadline := now.Add(time.Hour)
			store := &recordingCooldownStateStore{load: []CooldownStateRecord{{
				AuthID: id, Provider: provider, Model: "m", UpdatedAt: now.Add(-2 * time.Minute), LastObservedAt: now.Add(-2 * time.Minute),
				NextRetryAfter: deadline, LastError: &Error{HTTPStatus: 403, Code: ErrorCodeForceCooldown}, ForceCooldownEvaluated: true, ForceCooldownUntil: deadline,
			}}}
			manager.SetCooldownStateStore(store)
			if err := manager.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, _ := manager.GetByID(id)
			if blocked, _, next := ModelAvailability(got, model, now); !blocked || !next.Equal(accountUntil) {
				t.Fatalf("active account cooldown changed: blocked=%t until %s, want %s", blocked, next, accountUntil)
			}
			if blocked, _, next := ModelAvailability(got, model, now.Add(20*time.Minute)); blocked {
				t.Fatalf("stale failure reopened after newer success: blocked until %s", next)
			}
			for _, record := range store.savedRecords() {
				if record.Model == "m" || record.ForceCooldownUntil.Equal(deadline) {
					t.Fatalf("stale failure was persisted: %+v", record)
				}
			}
		})
	}
}

func TestReviewRestoreLegacyWrapPreservesLiveIndependentFailure(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			id, model := t.Name(), provider+"/m"
			legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{HTTPStatus: 403}}, now.Add(-2*time.Minute), CredentialResultPolicy{})
			delay := 10 * time.Minute
			ApplyCredentialFeedback(legacy, Result{Model: "other", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}, now.Add(-time.Minute), CredentialResultPolicy{})
			auth := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(auth, Result{Model: model, Error: &Error{HTTPStatus: 404}}, now.Add(-30*time.Second), CredentialResultPolicy{})
			want := auth.ModelStates[model].NextRetryAfter
			manager := NewManager(nil, nil, nil)
			if _, err := manager.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/other", SourceModelID: provider + "/other"}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			store := &recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)}
			manager.SetCooldownStateStore(store)
			if err := manager.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, _ := manager.GetByID(id)
			if blocked, _, next := ModelAvailability(got, model, now.Add(time.Hour)); !blocked || !next.Equal(want) {
				t.Fatalf("live 404 lost after account quota expiry: blocked=%t until %s, want %s", blocked, next, want)
			}
			restored := &Auth{ID: id, Provider: provider, Status: StatusActive}
			RestoreCredentialCooldowns(restored, store.savedRecords(), now, false)
			ReleaseCredentialQuota(restored, now)
			if blocked, _, next := ModelAvailability(restored, model, now.Add(time.Hour)); !blocked || !next.Equal(want) {
				t.Fatalf("persisted 404 lost: blocked=%t until %s, want %s", blocked, next, want)
			}
			if !ReleaseCredentialQuota(got, now) {
				t.Fatal("missing restored account quota")
			}
			if blocked, _, next := ModelAvailability(got, model, now.Add(time.Hour)); !blocked || !next.Equal(want) {
				t.Fatalf("live 404 lost: blocked=%t until %s, want %s", blocked, next, want)
			}
			if state := got.ModelStates[model]; state.LastError == nil || state.LastError.HTTPStatus != 404 {
				t.Fatalf("released independent error changed: %+v", state)
			}
		})
	}
}

func TestMergeModelStatePreservesIndependentOutcome(t *testing.T) {
	at := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	older := &ModelState{Status: StatusError, Unavailable: true, UpdatedAt: at, LastObservedAt: at,
		LastError: &Error{HTTPStatus: 403}, NextRetryAfter: at.Add(30 * time.Minute)}
	newer := &ModelState{Status: StatusError, Unavailable: true, UpdatedAt: at.Add(time.Minute), LastObservedAt: at.Add(time.Minute),
		LastError: &Error{HTTPStatus: 404}, NextRetryAfter: at.Add(12 * time.Hour)}
	for _, tc := range []struct {
		name        string
		wrapNewer   bool
		shadowClock bool
		success     bool
		olderLonger bool
		reset       bool
	}{
		{name: "unwrapped newer failure"},
		{name: "wrapped newer failure", wrapNewer: true},
		{name: "independent shadow clock", wrapNewer: true, shadowClock: true},
		{name: "unwrapped newer success", success: true},
		{name: "wrapped newer success", wrapNewer: true, success: true},
		{name: "older longer failure", olderLonger: true},
		{name: "older longer wrapped failure", olderLonger: true, wrapNewer: true},
		{name: "success clears older longer failure", olderLonger: true, success: true},
		{name: "wrapped success clears older longer failure", olderLonger: true, success: true, wrapNewer: true},
		{name: "reset retains independent failure", reset: true},
		{name: "wrapped reset retains independent failure", reset: true, wrapNewer: true},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%t", tc.name, reverse), func(t *testing.T) {
				oldOwn, newOwn := older.Clone(), newer.Clone()
				if tc.olderLonger {
					oldOwn.LastError, oldOwn.NextRetryAfter = &Error{HTTPStatus: 404}, at.Add(12*time.Hour)
					newOwn.LastError, newOwn.NextRetryAfter = &Error{HTTPStatus: 403}, at.Add(30*time.Minute)
				}
				oldState, newState := oldOwn.Clone(), newOwn.Clone()
				oldState.credentialQuotaShadow = oldOwn.Clone()
				oldState.credentialQuotaPropagated = true
				oldState.AccountEventAt = at.Add(3 * time.Minute)
				oldState.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: at.Add(10 * time.Minute)}
				if tc.success || tc.reset {
					resetModelState(newState, newer.UpdatedAt)
					if tc.reset {
						newState.QuotaResetAt = newState.UpdatedAt.Add(time.Minute)
					}
				}
				if tc.wrapNewer {
					if !tc.success && !tc.reset {
						newState.credentialQuotaShadow = newOwn.Clone()
					}
					newState.credentialQuotaPropagated = true
					newState.Status, newState.Unavailable = StatusError, true
					newState.AccountEventAt = at.Add(2 * time.Minute)
					newState.Quota = oldState.Quota.Clone()
					if tc.shadowClock {
						newState.UpdatedAt, newState.LastObservedAt = time.Time{}, time.Time{}
					}
				}
				target, source := oldState, newState
				if reverse {
					target, source = source, target
				}
				merged := mergeModelState(target, source)
				releaseModelWrap(merged, at.Add(4*time.Minute))
				if tc.success {
					if merged.Unavailable || merged.LastError != nil || !merged.NextRetryAfter.IsZero() {
						t.Fatalf("older failure replaced newer success: %+v", merged)
					}
				} else {
					want := newOwn
					if tc.olderLonger || tc.reset {
						want = oldOwn
					}
					if !merged.NextRetryAfter.Equal(want.NextRetryAfter) || merged.LastError == nil || merged.LastError.HTTPStatus != want.LastError.HTTPStatus {
						t.Fatalf("longer independent failure changed: %+v", merged)
					}
				}
			})
		}
	}
}

func TestReviewOverlayWrappedFailureKeepsLongerIndependentCooldown(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			id, model := t.Name(), provider+"/m"
			legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{HTTPStatus: 404}}, now.Add(-2*time.Minute), CredentialResultPolicy{})
			want := legacy.ModelStates["m"].NextRetryAfter
			delay := 10 * time.Minute
			ApplyCredentialFeedback(legacy, Result{Model: "other", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}, now.Add(-time.Minute), CredentialResultPolicy{})
			live := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(live, Result{Model: model, Error: &Error{HTTPStatus: 403}}, now.Add(-30*time.Second), CredentialResultPolicy{})
			m := NewManager(nil, nil, nil)
			if _, err := m.Register(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/other", SourceModelID: provider + "/other"}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			m.SetCooldownStateStore(&recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)})
			if err := m.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.ReconcileRegistryModelStates(t.Context(), id)
			got, _ := m.GetByID(id)
			ReleaseCredentialQuota(got, now)
			if blocked, _, next := ModelAvailability(got, model, now.Add(time.Hour)); !blocked || !next.Equal(want) {
				t.Fatalf("lost independent 404 cooldown: blocked=%t next=%s want=%s state=%+v", blocked, next, want, got.ModelStates[model])
			}
		})
	}
}

func TestReviewOverlayQuotaResetIsNotModelSuccess(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			id, model := t.Name(), provider+"/m"
			legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{HTTPStatus: 403}}, now.Add(-2*time.Minute), CredentialResultPolicy{})
			want := legacy.ModelStates["m"].NextRetryAfter
			live := &Auth{ID: id, Provider: provider, Status: StatusActive}
			delay := time.Hour
			ApplyCredentialFeedback(live, Result{Model: model, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}, now.Add(-time.Minute), CredentialResultPolicy{})
			ResetCredentialQuota(live, []string{model}, now.Add(-30*time.Second))
			m := NewManager(nil, nil, nil)
			if _, err := m.Register(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			m.SetCooldownStateStore(&recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)})
			if err := m.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.ReconcileRegistryModelStates(t.Context(), id)
			got, _ := m.GetByID(id)
			if blocked, _, next := ModelAvailability(got, model, now); !blocked || !next.Equal(want) {
				t.Fatalf("quota reset cleared independent 403: blocked=%t next=%s want=%s state=%+v", blocked, next, want, got.ModelStates[model])
			}
		})
	}
}

func TestReviewMergedWrappedQuotaPreservesNonQuotaAfterReset(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			id := t.Name()
			legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
			ApplyCredentialFeedback(legacy, Result{Model: "public", Error: &Error{HTTPStatus: 403}}, now.Add(-3*time.Minute), CredentialResultPolicy{})
			want := legacy.ModelStates["public"].NextRetryAfter
			wrap := 2 * time.Hour
			ApplyCredentialFeedback(legacy, Result{Model: "sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-2*time.Minute), CredentialResultPolicy{})
			live := &Auth{ID: id, Provider: provider, Status: StatusActive}
			quota := time.Hour
			ApplyCredentialFeedback(live, Result{Model: provider + "/m", Error: &Error{HTTPStatus: 429}, RetryAfter: &quota}, now.Add(-time.Minute), CredentialResultPolicy{})
			ApplyCredentialFeedback(live, Result{Model: provider + "/sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-30*time.Second), CredentialResultPolicy{})
			manager := NewManager(nil, nil, nil)
			if _, err := manager.Register(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: "public", SourceModelID: provider + "/m"}, {ID: provider + "/m", SourceModelID: provider + "/m"}, {ID: provider + "/sibling", SourceModelID: provider + "/sibling"}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			manager.SetCooldownStateStore(&recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)})
			if err := manager.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			manager.ReconcileRegistryModelStates(t.Context(), id)
			got, _ := manager.GetByID(id)
			ResetCredentialQuota(got, nil, now)
			if blocked, _, until := ModelAvailability(got, provider+"/m", now); !blocked || !until.Equal(want) {
				t.Fatalf("non-quota failure lost after reset: blocked=%t until=%s want=%s state=%+v", blocked, until, want, got.ModelStates[provider+"/m"])
			}
		})
	}
}

func TestReviewMergeTwoWrappedLayersPreservesNonQuota(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("force=%t/reverse=%t", force, reverse), func(t *testing.T) {
				now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
				left := &Auth{ID: "left", Provider: "copilot", Status: StatusActive}
				right := &Auth{ID: "right", Provider: "copilot", Status: StatusActive}
				code := ""
				if force {
					code = ErrorCodeForceCooldown
				}
				ApplyCredentialFeedback(left, Result{Model: "m", Error: &Error{Code: code, HTTPStatus: 403}}, now.Add(-3*time.Minute), CredentialResultPolicy{})
				want := left.ModelStates["m"].NextRetryAfter
				quota := time.Hour
				ApplyCredentialFeedback(right, Result{Model: "m", Error: &Error{Code: code, HTTPStatus: 429}, RetryAfter: &quota}, now.Add(-time.Minute), CredentialResultPolicy{})
				wrap := 2 * time.Hour
				for _, auth := range []*Auth{left, right} {
					ApplyCredentialFeedback(auth, Result{Model: "sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-30*time.Second), CredentialResultPolicy{})
				}
				quotaUntil := right.ModelStates["m"].credentialQuotaShadow.NextRetryAfter
				target, source := left.ModelStates["m"], right.ModelStates["m"]
				if reverse {
					target, source = source, target
				}
				merged := mergeModelState(target, source)
				releaseModelWrap(merged, now)
				if !merged.Quota.Exceeded || !merged.NextRetryAfter.Equal(quotaUntil) {
					t.Fatalf("model quota was lost before reset: %+v", merged)
				}
				stripModelQuota(merged, now)
				if !merged.Unavailable || !merged.NextRetryAfter.Equal(want) || merged.LastError == nil || merged.LastError.HTTPStatus != 403 || merged.Quota.Exceeded {
					t.Fatalf("independent 403 lost: %+v, want retry %s", merged, want)
				}
				if force && !effectiveModelForceUntil(merged).Equal(want) {
					t.Fatalf("quota reset changed independent force deadline: %s, want %s", effectiveModelForceUntil(merged), want)
				}
			})
		}
	}
}

func TestReviewProbeLegacyAggregateDoesNotBecomeAccountForce(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, kind := range []string{"aggregate", "explicit force", "credential quota", "credential retry", "genuine legacy force"} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reverse=%t", provider, kind, reverse), func(t *testing.T) {
					now := time.Now().UTC()
					id, model, other := t.Name(), provider+"/m", provider+"/other"
					failure := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 403}
					short, long := now.Add(10*time.Minute), now.Add(time.Hour)
					newer, older := now.Add(-time.Minute), now.Add(-2*time.Minute)
					account := CooldownStateRecord{AuthID: id, Provider: provider, UpdatedAt: newer, NextRetryAfter: short, LastError: failure}
					wantAccountUntil := short
					switch kind {
					case "explicit force":
						account.ForceCooldownEvaluated, account.ForceCooldownUntil = true, short
					case "credential quota":
						account.LastError = &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429}
						account.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: short}
					case "credential retry":
						account.CredentialRetryAfter, account.NonAuthCredentialRetryAfter = short, short
					case "genuine legacy force":
						// This is not an aggregate until alias migration changes the minimum deadline.
						account.NextRetryAfter, wantAccountUntil = long, long
					}
					records := []CooldownStateRecord{
						account,
						{AuthID: id, Provider: provider, Model: model, UpdatedAt: newer, NextRetryAfter: short, LastError: failure},
						{AuthID: id, Provider: provider, Model: "m", UpdatedAt: older, NextRetryAfter: long, LastError: failure},
					}
					if reverse {
						records[0], records[2] = records[2], records[0]
					}
					manager := NewManager(nil, nil, nil)
					if _, err := manager.Register(t.Context(), &Auth{ID: id, Provider: provider, Status: StatusActive}); err != nil {
						t.Fatal(err)
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: other, SourceModelID: other}})
					t.Cleanup(func() { reg.UnregisterClient(id) })
					store := &recordingCooldownStateStore{load: records}
					manager.SetCooldownStateStore(store)
					if err := manager.RestoreCooldownStates(t.Context()); err != nil {
						t.Fatal(err)
					}
					manager.ReconcileRegistryModelStates(t.Context(), id)
					got, _ := manager.GetByID(id)
					blocked, _, until := ModelAvailability(got, other, now)
					wantBlocked := kind != "aggregate"
					if blocked != wantBlocked || (blocked && !until.Equal(wantAccountUntil)) {
						t.Fatalf("unrelated model blocked=%t until %s, want blocked=%t until %s", blocked, until, wantBlocked, wantAccountUntil)
					}
					if blocked, _, until := ModelAvailability(got, model, now.Add(20*time.Minute)); !blocked || !until.Equal(long) {
						t.Fatalf("independent model cooldown changed: blocked=%t until %s, want %s", blocked, until, long)
					}
					if kind == "aggregate" {
						for _, record := range store.savedRecords() {
							if record.Model == "" && recordAuthLevelForceUntil(record).After(now) {
								t.Fatalf("synthetic aggregate was persisted as account force: %+v", record)
							}
						}
					}
				})
			}
		}
	}
}

func TestReviewProbeDiagnosticDoesNotSupersedeWrappedFailure(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, tc := range []struct {
			name    string
			wrapped bool
			success bool
		}{
			{name: "diagnostic"},
			{name: "wrapped diagnostic", wrapped: true},
			{name: "success", success: true},
			{name: "wrapped success", wrapped: true, success: true},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				now := time.Now().UTC()
				id, model := t.Name(), provider+"/m"
				legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
				ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{HTTPStatus: 404}}, now.Add(-3*time.Minute), CredentialResultPolicy{})
				want := legacy.ModelStates["m"].NextRetryAfter
				wrap := 2 * time.Hour
				ApplyCredentialFeedback(legacy, Result{Model: "sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-2*time.Minute), CredentialResultPolicy{})
				live := &Auth{ID: id, Provider: provider, Status: StatusActive}
				result := Result{Model: model, ObservedAt: now.Add(-time.Minute), Error: &Error{Code: ErrorCodeStreamTruncated, HTTPStatus: 502, Message: "diagnostic details"}}
				if tc.success {
					result.Success, result.Error = true, nil
				}
				ApplyCredentialFeedback(live, result, result.ObservedAt, CredentialResultPolicy{})
				if tc.wrapped {
					ApplyCredentialFeedback(live, Result{Model: provider + "/sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-30*time.Second), CredentialResultPolicy{})
				}
				manager := NewManager(nil, nil, nil)
				if _, err := manager.Register(t.Context(), live); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/sibling", SourceModelID: provider + "/sibling"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				manager.SetCooldownStateStore(&recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)})
				if err := manager.RestoreCooldownStates(t.Context()); err != nil {
					t.Fatal(err)
				}
				manager.ReconcileRegistryModelStates(t.Context(), id)
				got, _ := manager.GetByID(id)
				if blocked, _, until := ModelAvailability(got, model, now.Add(3*time.Hour)); blocked != !tc.success || (blocked && !until.Equal(want)) {
					t.Fatalf("model after account expiry: blocked=%t until %s, want blocked=%t until %s", blocked, until, !tc.success, want)
				}
				ReleaseCredentialQuota(got, now)
				if blocked, _, until := ModelAvailability(got, model, now); blocked != !tc.success || (blocked && !until.Equal(want)) {
					t.Fatalf("model after account release: blocked=%t until %s, want blocked=%t until %s", blocked, until, !tc.success, want)
				}
				if !tc.success {
					state := got.ModelStates[model]
					if state.LastError == nil || state.LastError.HTTPStatus != 404 {
						t.Fatalf("diagnostic replaced independent failure reason: %+v", state)
					}
				}
			})
		}
	}
}

func TestReviewProbeDiagnosticAfterAccountWrap(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, tc := range []struct {
			name         string
			priorSuccess time.Duration
			success      bool
			recovered    bool
		}{
			{name: "diagnostic after reporting model quota"},
			{name: "diagnostic after older success", priorSuccess: -4 * time.Minute},
			{name: "diagnostic after newer success", priorSuccess: -150 * time.Second, recovered: true},
			{name: "genuine success after quota release", success: true, recovered: true},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				now := time.Now().UTC()
				id, model := t.Name(), provider+"/m"
				legacy := &Auth{ID: id, Provider: provider, Status: StatusActive}
				ApplyCredentialFeedback(legacy, Result{Model: "m", Error: &Error{HTTPStatus: 404}}, now.Add(-3*time.Minute), CredentialResultPolicy{})
				want := legacy.ModelStates["m"].NextRetryAfter
				wrap := 2 * time.Hour
				ApplyCredentialFeedback(legacy, Result{Model: "sibling", CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-2*time.Minute), CredentialResultPolicy{})
				live := &Auth{ID: id, Provider: provider, Status: StatusActive}
				quotaModel := model
				if tc.priorSuccess != 0 {
					successAt := now.Add(tc.priorSuccess)
					ApplyCredentialFeedback(live, Result{Model: model, ObservedAt: successAt, Success: true}, successAt, CredentialResultPolicy{})
					quotaModel = provider + "/sibling"
				}
				ApplyCredentialFeedback(live, Result{Model: quotaModel, CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &wrap}, now.Add(-2*time.Minute), CredentialResultPolicy{})
				before := live.ModelStates[model].Clone()
				at := now.Add(-time.Minute)
				result := Result{Model: model, ObservedAt: at, Error: &Error{Code: ErrorCodeStreamTruncated, HTTPStatus: 502}}
				if tc.success {
					ReleaseCredentialQuota(live, at)
					result.Success, result.Error = true, nil
				}
				feedback := ApplyCredentialFeedback(live, result, at, CredentialResultPolicy{})
				if !tc.success {
					state := live.ModelStates[model]
					if !feedback.ObservationAdvanced || !state.LastObservedAt.Equal(at) || !state.UpdatedAt.Equal(before.UpdatedAt) || !cooldownErrorEqual(state.LastError, before.LastError) {
						t.Fatal("diagnostic must advance observation without changing the covered model execution")
					}
				}
				manager := NewManager(nil, nil, nil)
				if _, err := manager.Register(t.Context(), live); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}, {ID: provider + "/sibling", SourceModelID: provider + "/sibling"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				manager.SetCooldownStateStore(&recordingCooldownStateStore{load: CredentialCooldowns(legacy, now, false)})
				if err := manager.RestoreCooldownStates(t.Context()); err != nil {
					t.Fatal(err)
				}
				manager.ReconcileRegistryModelStates(t.Context(), id)
				got, _ := manager.GetByID(id)
				ReleaseCredentialQuota(got, now)
				if blocked, _, until := ModelAvailability(got, model, now); blocked != !tc.recovered || (blocked && !until.Equal(want)) {
					t.Fatalf("model blocked=%t until %s, want blocked=%t until %s", blocked, until, !tc.recovered, want)
				}
				if !got.ModelStates[model].LastObservedAt.Equal(at) {
					t.Fatal("restore or account release discarded the latest model observation")
				}
			})
		}
	}
}

func TestDevinSourceLessAliasUsesExecutionMappingForCooldown(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerProviderTestExecutor{provider: "devin"})
	manager.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{"devin": {{Name: "devin/m", Alias: "m"}}})
	id := t.Name()
	now := time.Now().UTC()
	deadline := now.Add(time.Hour)
	auth, err := manager.Register(t.Context(), &Auth{ID: id, Provider: "devin", Status: StatusActive, ModelStates: map[string]*ModelState{
		"m": {Status: StatusError, Unavailable: true, NextRetryAfter: deadline, UpdatedAt: now, LastError: &Error{HTTPStatus: 403}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "devin", []*registry.ModelInfo{{ID: "m"}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if got := manager.ResolveExecutionModel(auth, "m"); got != "devin/m" {
		t.Fatalf("execution model = %q, want devin/m", got)
	}
	if blocked, _, next := ModelAvailability(auth, "devin/m", now); !blocked || !next.Equal(deadline) {
		t.Errorf("alias cooldown blocked=%t until %s, want %s", blocked, next, deadline)
	}
	picked, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"devin"}, "m", cliproxyexecutor.Options{}, nil)
	if picked != nil || errPick == nil {
		t.Fatalf("selected credential with an active alias cooldown: auth=%v, err=%v", picked, errPick)
	}
}
