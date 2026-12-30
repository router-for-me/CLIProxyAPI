package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const accountGroupTestModel = "claude-account-group-model"

// accountGroupPool holds the IDs of a pool with two Claude accounts of two logins each and a single-login account. IDs are chosen so that ID order disagrees with login order.
type accountGroupPool struct {
	aPrimary, aStandby string
	bPrimary, bStandby string
	single             string
}

func (p accountGroupPool) all() []string {
	return []string{p.aPrimary, p.aStandby, p.bPrimary, p.bStandby, p.single}
}

func claudeLoginAuth(id, accountUUID string, loggedInAt time.Time) *Auth {
	metadata := map[string]any{"email": "user@example.com", "refresh_token": "refresh-" + id}
	if accountUUID != "" {
		metadata["account_uuid"] = accountUUID
	}
	if !loggedInAt.IsZero() {
		metadata[MetadataKeyLoginAt] = loggedInAt.UTC().Format(time.RFC3339Nano)
	}
	return &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: metadata}
}

// newAccountGroupManager registers the pool on a manager using selector. Account A's primary has the later ID; account B's standby has no login time and the earlier ID, so it must still rank after its timestamped sibling.
func newAccountGroupManager(t *testing.T, selector Selector, models ...string) (*Manager, accountGroupPool) {
	t.Helper()
	if len(models) == 0 {
		models = []string{accountGroupTestModel}
	}
	prefix := uuid.NewString()
	pool := accountGroupPool{
		aPrimary: prefix + "-a-2",
		aStandby: prefix + "-a-1",
		bPrimary: prefix + "-b-2",
		bStandby: prefix + "-b-1",
		single:   prefix + "-c",
	}
	accountA := uuid.NewString()
	accountB := uuid.NewString()
	first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	auths := []*Auth{
		claudeLoginAuth(pool.aPrimary, accountA, first),
		claudeLoginAuth(pool.aStandby, accountA, first.Add(time.Hour)),
		claudeLoginAuth(pool.bPrimary, accountB, first),
		claudeLoginAuth(pool.bStandby, accountB, time.Time{}),
		claudeLoginAuth(pool.single, uuid.NewString(), first),
	}

	manager := NewManager(nil, nil, nil)
	manager.SetSelector(selector)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	modelInfos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		modelInfos = append(modelInfos, &registry.ModelInfo{ID: model})
	}
	for _, auth := range auths {
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", modelInfos)
		authID := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatalf("Register(%s): %v", auth.ID, errRegister)
		}
	}
	return manager, pool
}

type accountGroupPickPath struct {
	name string
	pick func(*Manager, string, cliproxyexecutor.Options) (*Auth, error)
}

var accountGroupPickPaths = []accountGroupPickPath{
	{name: "scheduler", pick: func(manager *Manager, model string, opts cliproxyexecutor.Options) (*Auth, error) {
		auth, _, errPick := manager.pickNext(context.Background(), "claude", model, opts, nil)
		return auth, errPick
	}},
	{name: "selector", pick: func(manager *Manager, model string, opts cliproxyexecutor.Options) (*Auth, error) {
		auth, _, errPick := manager.pickNextLegacy(context.Background(), "claude", model, opts, nil)
		return auth, errPick
	}},
	{name: "mixed", pick: func(manager *Manager, model string, opts cliproxyexecutor.Options) (*Auth, error) {
		auth, _, _, errPick := manager.pickNextMixed(context.Background(), []string{"claude"}, model, opts, nil)
		return auth, errPick
	}},
}

// pickedSet picks rounds times and returns how often each auth was chosen.
func pickedSet(t *testing.T, manager *Manager, path accountGroupPickPath, model string, rounds int) map[string]int {
	t.Helper()
	picked := make(map[string]int)
	for range rounds {
		auth, errPick := path.pick(manager, model, cliproxyexecutor.Options{})
		if errPick != nil {
			t.Fatalf("%s pick: %v", path.name, errPick)
		}
		picked[auth.ID]++
	}
	return picked
}

func assertPickedExactly(t *testing.T, picked map[string]int, want ...string) {
	t.Helper()
	wantSet := make(map[string]struct{}, len(want))
	for _, id := range want {
		wantSet[id] = struct{}{}
		if picked[id] == 0 {
			t.Fatalf("picks %v never chose %q; want exactly %v", picked, id, want)
		}
	}
	for id := range picked {
		if _, ok := wantSet[id]; !ok {
			t.Fatalf("picks %v chose %q; want exactly %v", picked, id, want)
		}
	}
}

func refreshAccountGroupScheduler(manager *Manager, pool accountGroupPool) {
	for _, id := range pool.all() {
		manager.RefreshSchedulerEntry(id)
	}
}

func markAccountGroupFailure(manager *Manager, authID string, status int, credentialScope bool, model string) {
	manager.MarkResult(context.Background(), Result{
		AuthID:          authID,
		Provider:        "claude",
		Model:           model,
		Success:         false,
		CredentialScope: credentialScope,
		Error:           &Error{HTTPStatus: status, Message: http.StatusText(status)},
	})
}

func TestClaudeAccountGrouping(t *testing.T) {
	t.Run("group key and login order", func(t *testing.T) {
		account := uuid.NewString()
		first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		early := claudeLoginAuth("z", account, first)
		late := claudeLoginAuth("a", account, first.Add(time.Minute))
		legacy := claudeLoginAuth("0", account, time.Time{})
		if accountGroupKey(early) == "" || accountGroupKey(early) != accountGroupKey(late) {
			t.Fatalf("logins of one account must share a group key: %q, %q", accountGroupKey(early), accountGroupKey(late))
		}
		if accountGroupKey(claudeLoginAuth("x", "", first)) != "" {
			t.Fatal("a login without account_uuid must be its own group")
		}
		otherOrg := claudeLoginAuth("o", account, first)
		otherOrg.Metadata["organization_uuid"] = uuid.NewString()
		if accountGroupKey(otherOrg) == accountGroupKey(early) {
			t.Fatal("a login of the account into another organization must not share its quota group")
		}
		codex := &Auth{ID: "codex", Provider: "codex", Metadata: map[string]any{"account_uuid": account}}
		if accountGroupKey(codex) != "" {
			t.Fatal("only Claude logins are grouped")
		}
		if !accountLoginBefore(early, late) || accountLoginBefore(late, early) {
			t.Fatal("an earlier login time must rank first regardless of ID")
		}
		if !accountLoginBefore(late, legacy) || accountLoginBefore(legacy, late) {
			t.Fatal("a timestamped login must rank before one without a login time")
		}
		if !accountLoginBefore(claudeLoginAuth("a", account, time.Time{}), claudeLoginAuth("b", account, time.Time{})) {
			t.Fatal("logins without a login time must rank by ID")
		}
		scheduled := func(auths ...*Auth) []*scheduledAuth {
			entries := make([]*scheduledAuth, 0, len(auths))
			for _, auth := range auths {
				entries = append(entries, &scheduledAuth{auth: auth, meta: &scheduledAuthMeta{auth: auth, accountGroup: accountGroupKey(auth)}})
			}
			return entries
		}
		if buildReadyView(scheduled(early, claudeLoginAuth("y", uuid.NewString(), first))).accountGrouped {
			t.Fatal("a view of single-login accounts must not take the account-group path")
		}
		if !buildReadyView(scheduled(early, late)).accountGrouped {
			t.Fatal("a view holding two logins of one account must take the account-group path")
		}
	})

	for _, strategy := range []struct {
		name     string
		selector func() Selector
		rounds   int
	}{
		{name: "round-robin", selector: func() Selector { return &RoundRobinSelector{} }, rounds: 9},
		{name: "fill-first", selector: func() Selector { return &FillFirstSelector{} }, rounds: 3},
		{name: "weighted", selector: func() Selector { return &WeightedRoundRobinSelector{} }, rounds: 9},
	} {
		for _, path := range accountGroupPickPaths {
			t.Run("selection/"+strategy.name+"/"+path.name, func(t *testing.T) {
				manager, pool := newAccountGroupManager(t, strategy.selector())
				picked := pickedSet(t, manager, path, accountGroupTestModel, strategy.rounds)
				if strategy.name == "fill-first" {
					assertPickedExactly(t, picked, pool.aPrimary)
				} else {
					assertPickedExactly(t, picked, pool.aPrimary, pool.bPrimary, pool.single)
					for id, count := range picked {
						if count != strategy.rounds/3 {
							t.Fatalf("picks %v: %q chosen %d times; each account must be one candidate", picked, id, count)
						}
					}
				}

				// An unauthorised primary hands its account to the standby without cooling it.
				markAccountGroupFailure(manager, pool.aPrimary, http.StatusUnauthorized, false, accountGroupTestModel)
				refreshAccountGroupScheduler(manager, pool)
				picked = pickedSet(t, manager, path, accountGroupTestModel, strategy.rounds)
				if strategy.name == "fill-first" {
					assertPickedExactly(t, picked, pool.aStandby)
				} else {
					assertPickedExactly(t, picked, pool.aStandby, pool.bPrimary, pool.single)
				}
			})
		}
	}

	for _, strategy := range []struct {
		name     string
		selector func() Selector
	}{
		{name: "round-robin", selector: func() Selector { return &RoundRobinSelector{} }},
		{name: "fill-first", selector: func() Selector { return &FillFirstSelector{} }},
		{name: "weighted", selector: func() Selector { return &WeightedRoundRobinSelector{} }},
	} {
		t.Run("selection/"+strategy.name+"/mixed providers", func(t *testing.T) {
			manager, pool := newAccountGroupManager(t, strategy.selector())
			otherProvider := "account-group-other"
			other := &Auth{ID: pool.single + "-other", Provider: otherProvider, Status: StatusActive}
			manager.RegisterExecutor(schedulerTestExecutor{provider: otherProvider})
			registry.GetGlobalRegistry().RegisterClient(other.ID, otherProvider, []*registry.ModelInfo{{ID: accountGroupTestModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(other.ID) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), other); errRegister != nil {
				t.Fatalf("Register(%s): %v", other.ID, errRegister)
			}
			picked := make(map[string]int)
			for range 8 {
				auth, _, _, errPick := manager.pickNextMixed(context.Background(), []string{"claude", otherProvider}, accountGroupTestModel, cliproxyexecutor.Options{}, nil)
				if errPick != nil {
					t.Fatalf("mixed pick: %v", errPick)
				}
				picked[auth.ID]++
			}
			if strategy.name == "fill-first" {
				if len(picked) != 1 || (picked[pool.aPrimary] == 0 && picked[other.ID] == 0) {
					t.Fatalf("fill-first mixed picks %v, want only %q or %q", picked, pool.aPrimary, other.ID)
				}
				return
			}
			assertPickedExactly(t, picked, pool.aPrimary, pool.bPrimary, pool.single, other.ID)
		})
	}

	t.Run("selection/disabled primary", func(t *testing.T) {
		manager, pool := newAccountGroupManager(t, &FillFirstSelector{})
		disabled := mustAccountGroupAuth(t, manager, pool.aPrimary)
		disabled.Disabled = true
		disabled.Status = StatusDisabled
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
			t.Fatalf("Update(%s): %v", disabled.ID, errUpdate)
		}
		for _, path := range accountGroupPickPaths {
			assertPickedExactly(t, pickedSet(t, manager, path, accountGroupTestModel, 3), pool.aStandby)
		}
	})

	for _, path := range accountGroupPickPaths {
		t.Run("quota 429 cools the whole account/"+path.name, func(t *testing.T) {
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{})
			markAccountGroupQuota(manager, pool.aPrimary, true, accountGroupTestModel, time.Hour)

			primary := mustAccountGroupAuth(t, manager, pool.aPrimary)
			standby := mustAccountGroupAuth(t, manager, pool.aStandby)
			if primary.Quota.Reason != "credential_quota" || !primary.Quota.NextRecoverAt.After(time.Now()) {
				t.Fatalf("reporting login quota = %+v, want an active credential_quota cooldown", primary.Quota)
			}
			if standby.Quota.Reason != "credential_quota" || !standby.Quota.NextRecoverAt.Equal(primary.Quota.NextRecoverAt) {
				t.Fatalf("standby quota = %+v, want credential_quota until %v like its sibling", standby.Quota, primary.Quota.NextRecoverAt)
			}
			for _, id := range []string{pool.aPrimary, pool.aStandby} {
				assertAccountGroupBlocked(t, manager, id, accountGroupTestModel, true)
			}
			for _, id := range []string{pool.bPrimary, pool.bStandby, pool.single} {
				assertAccountGroupBlocked(t, manager, id, accountGroupTestModel, false)
			}
			assertPickedExactly(t, pickedSet(t, manager, path, accountGroupTestModel, 6), pool.bPrimary, pool.single)

			// A single login cools only itself, exactly as before grouping.
			markAccountGroupQuota(manager, pool.single, true, accountGroupTestModel, time.Hour)
			assertAccountGroupBlocked(t, manager, pool.bPrimary, accountGroupTestModel, false)
			assertAccountGroupBlocked(t, manager, pool.bStandby, accountGroupTestModel, false)
			assertPickedExactly(t, pickedSet(t, manager, path, accountGroupTestModel, 4), pool.bPrimary)
		})
	}
}

func mustAccountGroupAuth(t *testing.T, manager *Manager, id string) *Auth {
	t.Helper()
	auth, ok := manager.GetByID(id)
	if !ok || auth == nil {
		t.Fatalf("auth %q not found", id)
	}
	return auth
}

func assertAccountGroupBlocked(t *testing.T, manager *Manager, id, model string, wantBlocked bool) {
	t.Helper()
	blocked, reason, next := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, id), model, time.Now())
	if blocked != wantBlocked {
		t.Fatalf("auth %q on %q: blocked=%v reason=%v next=%v, want blocked=%v", id, model, blocked, reason, next, wantBlocked)
	}
}

func markAccountGroupQuota(manager *Manager, authID string, credentialScope bool, model string, retryAfter time.Duration) {
	manager.MarkResult(context.Background(), Result{
		AuthID:          authID,
		Provider:        "claude",
		Model:           model,
		Success:         false,
		CredentialScope: credentialScope,
		RetryAfter:      &retryAfter,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"},
	})
}

func TestClaudeAccountGroupingAuthFailureDoesNotCoolSiblings(t *testing.T) {
	for _, failure := range []struct {
		name string
		fail func(*Manager, accountGroupPool)
	}{
		{name: "unauthorized", fail: func(manager *Manager, pool accountGroupPool) {
			markAccountGroupFailure(manager, pool.aPrimary, http.StatusUnauthorized, true, accountGroupTestModel)
		}},
		{name: "invalid_grant", fail: func(manager *Manager, pool accountGroupPool) {
			manager.MarkResult(context.Background(), Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           accountGroupTestModel,
				CredentialScope: true,
				Error:           &Error{HTTPStatus: http.StatusBadRequest, Code: "invalid_grant", Message: "invalid_grant: refresh token revoked"},
			})
		}},
		{name: "refresh failure", fail: func(manager *Manager, pool accountGroupPool) {
			manager.RegisterExecutor(unauthorizedRefreshTestExecutor{
				schedulerProviderTestExecutor: schedulerProviderTestExecutor{provider: "claude"},
			})
			manager.refreshAuth(context.Background(), pool.aPrimary)
		}},
	} {
		t.Run(failure.name, func(t *testing.T) {
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{})
			failure.fail(manager, pool)
			refreshAccountGroupScheduler(manager, pool)

			assertAccountGroupBlocked(t, manager, pool.aPrimary, accountGroupTestModel, true)
			standby := mustAccountGroupAuth(t, manager, pool.aStandby)
			if standby.Quota.Exceeded || standby.Unavailable || standby.LastError != nil {
				t.Fatalf("standby state changed by its sibling's auth failure: quota=%+v unavailable=%v lastErr=%v", standby.Quota, standby.Unavailable, standby.LastError)
			}
			assertAccountGroupBlocked(t, manager, pool.aStandby, accountGroupTestModel, false)
			for _, path := range accountGroupPickPaths[:2] {
				assertPickedExactly(t, pickedSet(t, manager, path, accountGroupTestModel, 6), pool.aStandby, pool.bPrimary, pool.single)
			}
		})
	}
}

func TestClaudeAccountGroupingModelLevelCooling(t *testing.T) {
	const otherModel = "claude-account-group-other-model"
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "model scoped", credentialScope: false},
		{name: "credential scoped", credentialScope: true},
	} {
		t.Run(scope.name, func(t *testing.T) {
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, accountGroupTestModel, otherModel)
			markAccountGroupQuota(manager, pool.aPrimary, scope.credentialScope, accountGroupTestModel, time.Hour)

			primary := mustAccountGroupAuth(t, manager, pool.aPrimary)
			standby := mustAccountGroupAuth(t, manager, pool.aStandby)
			for _, id := range []string{pool.aPrimary, pool.aStandby} {
				assertAccountGroupBlocked(t, manager, id, accountGroupTestModel, true)
				// Model-level cooling leaves the account's other models available; a
				// credential-scoped quota cools every model of every login.
				assertAccountGroupBlocked(t, manager, id, otherModel, scope.credentialScope)
			}
			if !scope.credentialScope {
				primaryState := existingModelState(primary, accountGroupTestModel)
				standbyState := existingModelState(standby, accountGroupTestModel)
				if primaryState == nil || standbyState == nil {
					t.Fatalf("model states: reporter=%v standby=%v, want both", primaryState, standbyState)
				}
				if standbyState.Quota.Reason != "quota" || !standbyState.Quota.NextRecoverAt.Equal(primaryState.Quota.NextRecoverAt) {
					t.Fatalf("standby model quota = %+v, want quota until %v like its sibling", standbyState.Quota, primaryState.Quota.NextRecoverAt)
				}
				if standby.Quota.Reason == "credential_quota" {
					t.Fatalf("model-level cooling escalated the standby to a credential cooldown: %+v", standby.Quota)
				}
			}
			for _, id := range []string{pool.bPrimary, pool.bStandby, pool.single} {
				assertAccountGroupBlocked(t, manager, id, accountGroupTestModel, false)
			}
			for _, path := range accountGroupPickPaths[:2] {
				assertPickedExactly(t, pickedSet(t, manager, path, accountGroupTestModel, 6), pool.bPrimary, pool.single)
				if scope.credentialScope {
					assertPickedExactly(t, pickedSet(t, manager, path, otherModel, 6), pool.bPrimary, pool.single)
				} else {
					assertPickedExactly(t, pickedSet(t, manager, path, otherModel, 6), pool.aPrimary, pool.bPrimary, pool.single)
				}
			}
		})
	}
}

func TestClaudeAccountGroupingSessionFailover(t *testing.T) {
	for _, rebindOn := range []string{SessionAffinityRebindOnAny, SessionAffinityRebindOnQuota} {
		t.Run(rebindOn, func(t *testing.T) {
			affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				TTL:      time.Hour,
				RebindOn: rebindOn,
			})
			defer affinity.Stop()
			manager, pool := newAccountGroupManager(t, affinity)
			session := cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.DerivedSessionIDMetadataKey: "account-group-session",
			}}
			pick := func() string {
				t.Helper()
				auth, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, session, nil)
				if errPick != nil {
					t.Fatalf("pick: %v", errPick)
				}
				return auth.ID
			}

			if got := pick(); got != pool.aPrimary {
				t.Fatalf("cold binding = %q, want account A's primary %q", got, pool.aPrimary)
			}
			// Other sessions rotating through the pool do not move a bound session.
			for range 3 {
				if _, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, nil); errPick != nil {
					t.Fatalf("unbound pick: %v", errPick)
				}
				if got := pick(); got != pool.aPrimary {
					t.Fatalf("bound session moved to %q while its login %q was available", got, pool.aPrimary)
				}
			}

			// The bound login becomes unavailable for a reason that does not cool its
			// siblings: the session fails over to the same account's standby, not to
			// whichever account the round-robin cursor reaches next.
			markAccountGroupFailure(manager, pool.aPrimary, http.StatusInternalServerError, false, accountGroupTestModel)
			assertAccountGroupBlocked(t, manager, pool.aStandby, accountGroupTestModel, false)
			if got := pick(); got != pool.aStandby {
				t.Fatalf("failover from unavailable %q = %q, want the same account's standby %q", pool.aPrimary, got, pool.aStandby)
			}

			// Once the primary recovers, the session follows the existing rebind rule: a
			// rebinding failover stays on the login it moved to, while a transient failover
			// under rebind-on quota kept the binding on the primary.
			expireSessionAffinityPriorityModelCooldown(t, manager, pool.aPrimary, accountGroupTestModel)
			wantAfterRecovery := pool.aStandby
			if rebindOn == SessionAffinityRebindOnQuota {
				wantAfterRecovery = pool.aPrimary
			}
			if got := pick(); got != wantAfterRecovery {
				t.Fatalf("binding after %q recovered = %q, want %q", pool.aPrimary, got, wantAfterRecovery)
			}

			// A quota 429 cools the whole account, so the session leaves it.
			markAccountGroupQuota(manager, pool.aStandby, true, accountGroupTestModel, time.Hour)
			if got := pick(); got != pool.bPrimary && got != pool.single {
				t.Fatalf("failover from a quota-exhausted account = %q, want another account", got)
			}
		})
	}
}

// TestClaudeAccountGroupingProjectsSiblingCooldowns checks that a cooldown copied to the siblings of a quota-exhausted login also reaches the model registry, so a model whose only clients are those logins stops counting them as available.
func TestClaudeAccountGroupingProjectsSiblingCooldowns(t *testing.T) {
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "model scoped", credentialScope: false},
		{name: "credential scoped", credentialScope: true},
	} {
		t.Run(scope.name, func(t *testing.T) {
			model := "claude-account-group-projection-" + uuid.NewString()
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
			reg := registry.GetGlobalRegistry()
			if got := reg.GetModelCount(model); got != len(pool.all()) {
				t.Fatalf("available clients before the 429 = %d, want %d", got, len(pool.all()))
			}

			markAccountGroupQuota(manager, pool.aPrimary, scope.credentialScope, model, time.Hour)

			if !reg.IsModelQuotaExceededForClient(pool.aStandby, model) && !reg.IsModelSuspendedForClient(pool.aStandby, model) {
				t.Fatalf("registry still counts the cooled standby %q as available for %q", pool.aStandby, model)
			}
			if got, want := reg.GetModelCount(model), len(pool.all())-2; got != want {
				t.Fatalf("available clients after account A's 429 = %d, want %d", got, want)
			}
		})
	}
}

// TestClaudeAccountGroupingVerifyReleasesSiblingQuota checks that an operator verify which proves a shared credential quota available again releases the copy of that quota on every sibling, while a sibling's own auth failure is kept.
func TestClaudeAccountGroupingVerifyReleasesSiblingQuota(t *testing.T) {
	model := "claude-account-group-release-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
	reg := registry.GetGlobalRegistry()
	verify := func(authID string) {
		manager.MarkResult(context.Background(), Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
	}

	// Account A: the standby holds only the quota copied from its sibling.
	markAccountGroupQuota(manager, pool.aPrimary, true, model, time.Hour)
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	// Account B: the standby already failed authentication on its own token.
	markAccountGroupFailure(manager, pool.bStandby, http.StatusUnauthorized, true, model)
	_, _, authRetryAt := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, pool.bStandby), model, time.Now())
	markAccountGroupQuota(manager, pool.bPrimary, true, model, time.Hour)

	verify(pool.aPrimary)
	verify(pool.bPrimary)

	for _, id := range []string{pool.aPrimary, pool.aStandby, pool.bPrimary} {
		assertAccountGroupBlocked(t, manager, id, model, false)
		if auth := mustAccountGroupAuth(t, manager, id); auth.Quota.Exceeded {
			t.Fatalf("auth %q kept a quota after the shared quota was verified available: %+v", id, auth.Quota)
		}
		if reg.IsModelQuotaExceededForClient(id, model) || reg.IsModelSuspendedForClient(id, model) {
			t.Fatalf("registry still treats %q as cooled for %q after the verify", id, model)
		}
	}
	if blocked, reason, next := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, pool.bStandby), model, time.Now()); !blocked || !next.Equal(authRetryAt) {
		t.Fatalf("standby after the verify: blocked=%v reason=%v until %v, want blocked until its own auth retry at %v", blocked, reason, next, authRetryAt)
	}
	for _, path := range accountGroupPickPaths[:2] {
		assertPickedExactly(t, pickedSet(t, manager, path, model, 8), pool.aPrimary, pool.bPrimary, pool.single)
	}
}
