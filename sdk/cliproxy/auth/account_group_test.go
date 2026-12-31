package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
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
			newSessionOpts := func() cliproxyexecutor.Options {
				return cliproxyexecutor.Options{Metadata: map[string]any{
					cliproxyexecutor.DerivedSessionIDMetadataKey: "account-group-session",
				}}
			}
			pickWithOpts := func() (string, cliproxyexecutor.Options) {
				t.Helper()
				opts := newSessionOpts()
				auth, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, opts, nil)
				if errPick != nil {
					t.Fatalf("pick: %v", errPick)
				}
				return auth.ID, opts
			}
			pick := func() string {
				id, _ := pickWithOpts()
				return id
			}

			firstID, firstOpts := pickWithOpts()
			if firstID != pool.aPrimary {
				t.Fatalf("cold binding = %q, want account A's primary %q", firstID, pool.aPrimary)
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

			// Pass the real request options to MarkResult so rebind-on: any runs CompareAndDelete on the active cache binding before the retry.
			manager.MarkResult(context.Background(), Result{
				AuthID:   pool.aPrimary,
				Provider: "claude",
				Model:    accountGroupTestModel,
				Options:  firstOpts,
				Success:  false,
				Error:    &Error{HTTPStatus: http.StatusInternalServerError, Message: "synthetic failure"},
			})
			if rebindOn == SessionAffinityRebindOnAny {
				if bound, ok := affinity.peekBoundAuthForRequest([]string{"claude"}, accountGroupTestModel, newSessionOpts()); ok {
					t.Fatalf("expected rebind-on: any failure to delete cached binding, still bound to %q", bound)
				}
			}
			assertAccountGroupBlocked(t, manager, pool.aStandby, accountGroupTestModel, false)
			failoverID, failoverOpts := pickWithOpts()
			if failoverID != pool.aStandby {
				t.Fatalf("failover from unavailable %q = %q, want the same account's standby %q", pool.aPrimary, failoverID, pool.aStandby)
			}

			// Once the primary recovers, the session follows the existing rebind rule: a rebinding failover stays on the login it moved to, while a transient failover under rebind-on quota kept the binding on the primary.
			expireSessionAffinityPriorityModelCooldown(t, manager, pool.aPrimary, accountGroupTestModel)
			wantAfterRecovery := pool.aStandby
			if rebindOn == SessionAffinityRebindOnQuota {
				wantAfterRecovery = pool.aPrimary
			}
			if got := pick(); got != wantAfterRecovery {
				t.Fatalf("binding after %q recovered = %q, want %q", pool.aPrimary, got, wantAfterRecovery)
			}

			// Disabling the current owner invalidates its binding; retry still stays on the account.
			ownerID := wantAfterRecovery
			siblingID := pool.aPrimary
			if ownerID == pool.aPrimary {
				siblingID = pool.aStandby
			}
			disabled := mustAccountGroupAuth(t, manager, ownerID)
			disabled.Disabled = true
			disabled.Status = StatusDisabled
			if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
				t.Fatalf("Update(%s): %v", ownerID, errUpdate)
			}
			if got := pick(); got != siblingID {
				t.Fatalf("failover after disabling %q = %q, want sibling %q", ownerID, got, siblingID)
			}

			// Re-enable the disabled login so a quota 429 on the sibling cools the whole account.
			disabled.Disabled = false
			disabled.Status = StatusActive
			if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
				t.Fatalf("Update(%s re-enable): %v", ownerID, errUpdate)
			}
			// A quota 429 cools the whole account, so the session leaves it.
			retryAfter := time.Hour
			manager.MarkResult(context.Background(), Result{
				AuthID:          siblingID,
				Provider:        "claude",
				Model:           accountGroupTestModel,
				Options:         failoverOpts,
				Success:         false,
				CredentialScope: true,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"},
			})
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

func TestClaudeAccountGroupingWeightedBoundAndPinnedAccounting(t *testing.T) {
	newTwoAccountPool := func(t *testing.T, selector Selector) (*Manager, string, string, string, string) {
		t.Helper()
		prefix := uuid.NewString()
		aPrimary := prefix + "-a-2"
		aStandby := prefix + "-a-1"
		bPrimary := prefix + "-b-2"
		bStandby := prefix + "-b-1"
		accountA := uuid.NewString()
		accountB := uuid.NewString()
		first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		auths := []*Auth{
			claudeLoginAuth(aPrimary, accountA, first),
			claudeLoginAuth(aStandby, accountA, first.Add(time.Hour)),
			claudeLoginAuth(bPrimary, accountB, first),
			claudeLoginAuth(bStandby, accountB, first.Add(time.Hour)),
		}
		manager := NewManager(nil, nil, nil)
		manager.SetSelector(selector)
		manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
		modelInfo := []*registry.ModelInfo{{ID: accountGroupTestModel}}
		for _, auth := range auths {
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", modelInfo)
			id := auth.ID
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errRegister)
			}
		}
		return manager, aPrimary, aStandby, bPrimary, bStandby
	}

	t.Run("warm bound requests share grouped credits with cold picks", func(t *testing.T) {
		affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &WeightedRoundRobinSelector{},
			TTL:      time.Hour,
		})
		defer affinity.Stop()
		manager, aPrimary, _, bPrimary, _ := newTwoAccountPool(t, affinity)

		// Establish a session bound to account B using the legacy selector path.
		sessionID := "weighted-session-b"
		newBoundOpts := func(id string) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.DerivedSessionIDMetadataKey: id,
			}}
		}
		first, _, errFirst := manager.pickNextLegacy(context.Background(), "claude", accountGroupTestModel, newBoundOpts(sessionID), nil)
		if errFirst != nil {
			t.Fatalf("initial pick: %v", errFirst)
		}
		// Pick a second cold request if the first went to A so we have a session bound to B.
		if first.ID != bPrimary {
			sessionID = "weighted-session-b-2"
			second, _, errSecond := manager.pickNextLegacy(context.Background(), "claude", accountGroupTestModel, newBoundOpts(sessionID), nil)
			if errSecond != nil || second.ID != bPrimary {
				t.Fatalf("expected second cold pick to bind %q, got %v err=%v", bPrimary, second, errSecond)
			}
		}
		for range 4 {
			auth, _, errPick := manager.pickNextLegacy(context.Background(), "claude", accountGroupTestModel, newBoundOpts(sessionID), nil)
			if errPick != nil || auth.ID != bPrimary {
				t.Fatalf("warm bound pick = (%v, %v), want %q", auth, errPick, bPrimary)
			}
		}
		// After four bound requests to B, cold picks must favour A repeatedly instead of alternating A/B.
		var coldA int
		for range 3 {
			auth, _, errPick := manager.pickNextLegacy(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, nil)
			if errPick != nil {
				t.Fatalf("cold pick: %v", errPick)
			}
			if auth.ID == aPrimary {
				coldA++
			}
		}
		if coldA < 2 {
			t.Fatalf("cold picks for account A after 4 bound picks to B = %d/3, want at least 2", coldA)
		}
	})

	t.Run("bound standby returns standby and charges group leader", func(t *testing.T) {
		weighted := &WeightedRoundRobinSelector{}
		manager, _, aStandby, bPrimary, _ := newTwoAccountPool(t, weighted)
		auths := manager.List()
		var standby *Auth
		for _, auth := range auths {
			if auth.ID == aStandby {
				standby = auth
				break
			}
		}
		if standby == nil {
			t.Fatal("standby auth missing")
		}
		for range 3 {
			picked, reservation, errPick := weighted.reserveForRequest(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, auths, standby)
			if errPick != nil || picked == nil || picked.ID != aStandby {
				t.Fatalf("reserveForRequest(standby) = (%v, %v), want %q", picked, errPick, aStandby)
			}
			reservation.finish(true)
		}
		var coldB int
		for range 2 {
			picked, errPick := weighted.Pick(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, auths)
			if errPick != nil {
				t.Fatalf("cold Pick: %v", errPick)
			}
			if picked.ID == bPrimary {
				coldB++
			}
		}
		if coldB != 2 {
			t.Fatalf("cold picks for account B after 3 bound standby picks on A = %d/2, want 2", coldB)
		}
	})

	t.Run("scheduler pinned standby shares grouped pool with unpinned picks", func(t *testing.T) {
		manager, _, aStandby, bPrimary, _ := newTwoAccountPool(t, &WeightedRoundRobinSelector{})
		for range 3 {
			pinnedOpts := cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.PinnedAuthMetadataKey: aStandby,
			}}
			picked, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, pinnedOpts, nil)
			if errPick != nil || picked.ID != aStandby {
				t.Fatalf("pinned pick = (%v, %v), want %q", picked, errPick, aStandby)
			}
		}
		var coldB int
		for range 2 {
			picked, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, nil)
			if errPick != nil {
				t.Fatalf("unpinned pick: %v", errPick)
			}
			if picked.ID == bPrimary {
				coldB++
			}
		}
		if coldB != 2 {
			t.Fatalf("unpinned picks for account B after 3 pinned standby picks on A = %d/2, want 2", coldB)
		}
	})
}

func TestClaudeAccountGroupingVerifyReleaseAdvancesSiblingQuotaResetSeq(t *testing.T) {
	model := "claude-account-group-reset-seq-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

	// Confirm standby starts with no materialized ModelStates.
	if standby := mustAccountGroupAuth(t, manager, pool.aStandby); len(standby.ModelStates) != 0 {
		t.Fatalf("standby unexpectedly started with ModelStates: %+v", standby.ModelStates)
	}
	preVerifySeq := manager.NextExecutionSeq()

	markAccountGroupQuota(manager, pool.aPrimary, true, model, time.Hour)
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	if standby := mustAccountGroupAuth(t, manager, pool.aStandby); len(standby.ModelStates) != 0 {
		t.Fatalf("credential quota unexpectedly materialized standby ModelStates: %+v", standby.ModelStates)
	}

	verifySeq := manager.NextExecutionSeq()
	manager.MarkResult(context.Background(), Result{
		AuthID:            pool.aPrimary,
		Provider:          "claude",
		Model:             model,
		ExecutionSeq:      verifySeq,
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	})
	assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)

	// Late pre-verify credential-scoped 429 on standby must be rejected as stale.
	retryAfter := time.Hour
	manager.MarkResult(context.Background(), Result{
		AuthID:          pool.aStandby,
		Provider:        "claude",
		Model:           model,
		ExecutionSeq:    preVerifySeq,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retryAfter,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify 429"},
	})
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
	assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
	if standby := mustAccountGroupAuth(t, manager, pool.aStandby); standby.Quota.Exceeded {
		t.Fatalf("late pre-verify 429 re-cooled released standby: %+v", standby.Quota)
	}
}

func TestClaudeAccountGroupingSiblingCooldownRefreshPreservesWatermark(t *testing.T) {
	t.Run("credential scoped", func(t *testing.T) {
		model := "claude-account-group-watermark-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		markAccountGroupQuota(manager, pool.aPrimary, true, model, time.Hour)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

		staleVerifySeq := manager.NextExecutionSeq()
		// Second 429 reuses a shorter reset window that does not extend the sibling deadline.
		markAccountGroupQuota(manager, pool.aPrimary, true, model, 30*time.Minute)

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      staleVerifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
		if standby := mustAccountGroupAuth(t, manager, pool.aStandby); !standby.Quota.Exceeded {
			t.Fatalf("stale standby verify cleared refreshed credential quota: %+v", standby.Quota)
		}

		// A verify dispatched after the second 429 clears both siblings.
		freshVerifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      freshVerifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
	})

	t.Run("model scoped", func(t *testing.T) {
		model := "claude-account-group-watermark-model-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

		staleSeq := manager.NextExecutionSeq()
		// Second model 429 does not extend the sibling's existing deadline.
		markAccountGroupQuota(manager, pool.aPrimary, false, model, 30*time.Minute)

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: staleSeq,
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

		freshSeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: freshSeq,
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
	})
}

func TestClaudeAccountGroupingVerifyReleasesSiblingModelQuota(t *testing.T) {
	model := "claude-account-group-model-release-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
	reg := registry.GetGlobalRegistry()

	preVerifySeq := manager.NextExecutionSeq()
	markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

	// Account B standby holds an independent per-login 401 failure on the model.
	markAccountGroupFailure(manager, pool.bStandby, http.StatusUnauthorized, false, model)
	_, _, authRetryAt := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, pool.bStandby), model, time.Now())
	markAccountGroupQuota(manager, pool.bPrimary, false, model, time.Hour)

	verify := func(authID string) {
		manager.MarkResult(context.Background(), Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
	}
	verify(pool.aPrimary)
	verify(pool.bPrimary)

	for _, id := range []string{pool.aPrimary, pool.aStandby, pool.bPrimary} {
		assertAccountGroupBlocked(t, manager, id, model, false)
		if reg.IsModelQuotaExceededForClient(id, model) || reg.IsModelSuspendedForClient(id, model) {
			t.Fatalf("registry still treats %q as cooled for %q after model verify", id, model)
		}
	}
	if blocked, reason, next := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, pool.bStandby), model, time.Now()); !blocked || !next.Equal(authRetryAt) {
		t.Fatalf("standby after model verify: blocked=%v reason=%v until %v, want blocked until auth retry %v", blocked, reason, next, authRetryAt)
	}

	// Late pre-verify model 429 on standby must be rejected as stale.
	retryAfter := time.Hour
	manager.MarkResult(context.Background(), Result{
		AuthID:       pool.aStandby,
		Provider:     "claude",
		Model:        model,
		ExecutionSeq: preVerifySeq,
		Success:      false,
		RetryAfter:   &retryAfter,
		Error:        &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify model 429"},
	})
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)

	// If the verified login later gets a 401, its healthy standby can serve the model.
	markAccountGroupFailure(manager, pool.aPrimary, http.StatusUnauthorized, true, model)
	refreshAccountGroupScheduler(manager, pool)
	assertPickedExactly(t, pickedSet(t, manager, accountGroupPickPaths[0], model, 6), pool.aStandby, pool.bPrimary, pool.single)
}

func TestClaudeAccountGroupingManualInvalidateSessionUsesNormalColdSelection(t *testing.T) {
	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnAny,
	})
	defer affinity.Stop()
	manager, pool := newAccountGroupManager(t, affinity)
	newOpts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Metadata: map[string]any{
			cliproxyexecutor.DerivedSessionIDMetadataKey: "manual-release-session",
		}}
	}
	first, _, errFirst := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
	if errFirst != nil || first.ID != pool.aPrimary {
		t.Fatalf("initial pick = (%v, %v), want %q", first, errFirst, pool.aPrimary)
	}

	// Raise account B's priority while account A's primary remains healthy.
	for _, id := range []string{pool.bPrimary, pool.bStandby} {
		updated := mustAccountGroupAuth(t, manager, id)
		updated.Attributes = map[string]string{"priority": "10"}
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
			t.Fatalf("Update(%s): %v", id, errUpdate)
		}
	}
	refreshAccountGroupScheduler(manager, pool)

	affinity.InvalidateSession("manual-release-session")
	next, _, errNext := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
	if errNext != nil || next.ID != pool.bPrimary {
		t.Fatalf("pick after manual InvalidateSession = (%v, %v), want priority winner %q", next, errNext, pool.bPrimary)
	}
}

func TestClaudeAccountGroupingLCPFirstTurnFailoverPreservesOwner(t *testing.T) {
	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnAny,
	})
	defer affinity.Stop()
	manager, pool := newAccountGroupManager(t, affinity)
	payload := []byte(`{"messages":[{"role":"system","content":"sys-lcp-group"},{"role":"user","content":"turn-1"}]}`)
	newLCPOpts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-lcp-group",
			},
		}
	}

	firstOpts := newLCPOpts()
	first, _, errFirst := manager.pickNext(context.Background(), "claude", accountGroupTestModel, firstOpts, nil)
	if errFirst != nil || first.ID != pool.aPrimary {
		t.Fatalf("initial LCP pick = (%v, %v), want %q", first, errFirst, pool.aPrimary)
	}
	manager.MarkResult(context.Background(), Result{
		AuthID:   pool.aPrimary,
		Provider: "claude",
		Model:    accountGroupTestModel,
		Options:  firstOpts,
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusInternalServerError, Message: "synthetic LCP failure"},
	})
	retry, _, errRetry := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newLCPOpts(), nil)
	if errRetry != nil || retry.ID != pool.aStandby {
		t.Fatalf("LCP retry after first-turn failure = (%v, %v), want sibling %q", retry, errRetry, pool.aStandby)
	}
}

func TestAccountGroupStorageIndependentTransitions(t *testing.T) {
	now := time.Now()
	accountUUID := uuid.NewString()
	orgUUID := uuid.NewString()
	first := claudeLoginAuth("a-2", accountUUID, now.Add(-2*time.Hour))
	first.Metadata["organization_uuid"] = orgUUID
	second := claudeLoginAuth("a-1", accountUUID, now.Add(-time.Hour))
	second.Metadata["organization_uuid"] = orgUUID
	disabled := claudeLoginAuth("a-disabled", accountUUID, now.Add(-30*time.Minute))
	disabled.Metadata["organization_uuid"] = orgUUID
	disabled.Disabled = true
	disabled.Status = StatusDisabled
	unauth := claudeLoginAuth("a-unauth", accountUUID, now.Add(-15*time.Minute))
	unauth.Metadata["organization_uuid"] = orgUUID
	unauth.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized"}
	unauth.Status = StatusError
	unauth.Unavailable = true
	unauth.RequiresSignIn = true
	otherGroup := claudeLoginAuth("b-1", uuid.NewString(), now.Add(-2*time.Hour))

	if AccountGroupKey(first) == "" || AccountGroupKey(first) != AccountGroupKey(second) || AccountGroupKey(first) == AccountGroupKey(otherGroup) {
		t.Fatalf("unexpected AccountGroupKey results: first=%q second=%q other=%q", AccountGroupKey(first), AccountGroupKey(second), AccountGroupKey(otherGroup))
	}
	if !AccountLoginBefore(first, second) || AccountLoginBefore(second, first) {
		t.Fatal("AccountLoginBefore did not order earlier login first")
	}

	peers := []*Auth{first, second, disabled, unauth, otherGroup}
	retryAfter := time.Hour
	credScope, changed := ApplyCredentialResultToAccountGroup(first, peers, Result{
		AuthID:          first.ID,
		Provider:        "claude",
		Model:           accountGroupTestModel,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retryAfter,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"},
	}, now, CredentialResultPolicy{})
	if !credScope || len(changed) != 1 || changed[0].ID != second.ID {
		t.Fatalf("credential cooldown changed = (%v, %+v), want only %q", credScope, changed, second.ID)
	}
	if second.Quota.Reason != "credential_quota" || otherGroup.Quota.Exceeded || disabled.Quota.Exceeded {
		t.Fatalf("unexpected peer quota states: second=%+v other=%+v disabled=%+v", second.Quota, otherGroup.Quota, disabled.Quota)
	}

	// DisableCooling suppresses propagation.
	probe := claudeLoginAuth("a-probe", accountUUID, now)
	probe.Metadata["organization_uuid"] = orgUUID
	if got := ApplyAccountGroupQuotaCooldown(first, []*Auth{probe}, accountGroupTestModel, true, now, CredentialResultPolicy{DisableCooling: true}); len(got) != 0 || probe.Quota.Exceeded {
		t.Fatalf("DisableCooling propagated cooldown: changed=%+v quota=%+v", got, probe.Quota)
	}

	// Verified recovery clears the eligible sibling without touching unauthorized or disabled peers.
	_, released := ApplyCredentialResultToAccountGroup(first, peers, Result{
		AuthID:            first.ID,
		Provider:          "claude",
		Model:             accountGroupTestModel,
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	}, now, CredentialResultPolicy{})
	if len(released) != 1 || released[0].ID != second.ID || second.Quota.Exceeded {
		t.Fatalf("credential release = %+v second.Quota=%+v, want %q released", released, second.Quota, second.ID)
	}

	// Model-scoped cooldown and release work standalone as well.
	modelScope, modelChanged := ApplyCredentialResultToAccountGroup(first, []*Auth{second, otherGroup}, Result{
		AuthID:          first.ID,
		Provider:        "claude",
		Model:           accountGroupTestModel,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retryAfter,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit reached"},
	}, now, CredentialResultPolicy{})
	if modelScope || len(modelChanged) != 1 || modelChanged[0].ID != second.ID {
		t.Fatalf("model cooldown changed = (%v, %+v), want only %q", modelScope, modelChanged, second.ID)
	}
	if _, modelReleased := ApplyCredentialResultToAccountGroup(first, []*Auth{second, otherGroup}, Result{
		AuthID:            first.ID,
		Provider:          "claude",
		Model:             accountGroupTestModel,
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	}, now, CredentialResultPolicy{}); len(modelReleased) != 1 || modelReleased[0].ID != second.ID {
		t.Fatalf("model release = %+v, want only %q", modelReleased, second.ID)
	}
	if state := existingModelState(second, accountGroupTestModel); state != nil && state.Quota.Exceeded {
		t.Fatalf("second model quota remained exceeded after standalone release: %+v", state.Quota)
	}
}

func TestClaudeAccountGroupingRejectsSupersededCooldownSnapshot(t *testing.T) {
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(scope.name, func(t *testing.T) {
			for _, preCoolStandby := range []bool{false, true} {
				name := "standby-uncooked"
				if preCoolStandby {
					name = "standby-cooled"
				}
				t.Run(name, func(t *testing.T) {
					model := "claude-account-group-stale-snap-" + uuid.NewString()
					manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

					// Record the 429 on aPrimary and snapshot it before propagation.
					retryAfter := time.Hour
					markAccountGroupQuota(manager, pool.aPrimary, scope.credentialScope, model, retryAfter)
					staleSnapshot := mustAccountGroupAuth(t, manager, pool.aPrimary).Clone()
					if !preCoolStandby {
						// Simulate a paused 429 that had not yet reached aStandby.
						manager.mu.Lock()
						standby := manager.auths[pool.aStandby]
						standby.Quota = QuotaState{}
						standby.ModelStates = nil
						standby.Unavailable = false
						standby.Status = StatusActive
						standby.LastError = nil
						standby.StatusMessage = ""
						manager.mu.Unlock()
					}

					// Operator verify clears the quota on the live reporter (and standby if cooled).
					manager.MarkResult(context.Background(), Result{
						AuthID:            pool.aPrimary,
						Provider:          "claude",
						Model:             model,
						ExecutionSeq:      manager.NextExecutionSeq(),
						Success:           true,
						OperatorVerify:    true,
						CompletedResponse: true,
					})
					assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
					assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)

					// Resuming propagation with the obsolete snapshot must not re-cool aStandby.
					manager.coolAccountGroupSiblings(context.Background(), staleSnapshot, model, "", scope.credentialScope)
					assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
					standby := mustAccountGroupAuth(t, manager, pool.aStandby)
					if standby.Quota.Exceeded {
						t.Fatalf("stale snapshot re-cooled standby credential quota: %+v", standby.Quota)
					}
					if state := existingModelState(standby, model); state != nil && state.Quota.Exceeded {
						t.Fatalf("stale snapshot re-cooled standby model quota: %+v", state.Quota)
					}
				})
			}
		})
	}
}

func TestClaudeAccountGroupingWrappedModelQuotaPropagatesIndependentShadow(t *testing.T) {
	model := "claude-account-group-wrapped-" + uuid.NewString()
	otherModel := "claude-account-group-wrapped-other-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model, otherModel)

	// Cool the whole account for 1 hour first, wrapping both logins.
	markAccountGroupQuota(manager, pool.aPrimary, true, model, time.Hour)
	credRecover := mustAccountGroupAuth(t, manager, pool.aPrimary).Quota.NextRecoverAt

	// Then record a longer 2-hour model-scoped 429 on aPrimary while wrapped.
	markAccountGroupQuota(manager, pool.aPrimary, false, model, 2*time.Hour)
	standby := mustAccountGroupAuth(t, manager, pool.aStandby)
	standbyState := existingModelState(standby, model)
	if standbyState == nil || standbyState.credentialQuotaShadow == nil {
		t.Fatalf("standby did not receive independent model quota shadow: state=%+v", standbyState)
	}
	shadowRecover := standbyState.credentialQuotaShadow.Quota.NextRecoverAt
	if !shadowRecover.After(credRecover.Add(30 * time.Minute)) {
		t.Fatalf("shadow recover=%v, want longer than credential recover=%v", shadowRecover, credRecover)
	}

	// Releasing the 1-hour credential quota leaves the 2-hour model shadow active on aStandby.
	manager.MarkResult(context.Background(), Result{
		AuthID:            pool.aPrimary,
		Provider:          "claude",
		Model:             otherModel,
		ExecutionSeq:      manager.NextExecutionSeq(),
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	})
	assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	assertAccountGroupBlocked(t, manager, pool.aStandby, otherModel, false)
	if state := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model); state == nil || state.Quota.Reason != "quota" || !state.Quota.NextRecoverAt.Equal(shadowRecover) {
		t.Fatalf("standby model state after credential release = %+v, want quota until %v", state, shadowRecover)
	}
}

func TestClaudeAccountGroupingVerifyFencesUncooledSibling(t *testing.T) {
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(scope.name, func(t *testing.T) {
			model := "claude-account-group-fence-uncooled-" + uuid.NewString()
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
			preVerifySeq := manager.NextExecutionSeq()

			// Cool aPrimary, then clear aStandby to simulate a delayed propagation sweep.
			markAccountGroupQuota(manager, pool.aPrimary, scope.credentialScope, model, time.Hour)
			manager.mu.Lock()
			standby := manager.auths[pool.aStandby]
			standby.Quota = QuotaState{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			manager.mu.Unlock()

			// Operator verify on aPrimary must advance the recovery fence on the uncooled standby.
			manager.MarkResult(context.Background(), Result{
				AuthID:            pool.aPrimary,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      manager.NextExecutionSeq(),
				Success:           true,
				OperatorVerify:    true,
				CompletedResponse: true,
			})

			// A late pre-verify 429 on aStandby must be rejected as stale.
			retryAfter := time.Hour
			manager.MarkResult(context.Background(), Result{
				AuthID:          pool.aStandby,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    preVerifySeq,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify 429"},
			})
			assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
			if got := mustAccountGroupAuth(t, manager, pool.aStandby); got.Quota.Exceeded {
				t.Fatalf("late pre-verify 429 cooled fenced standby: %+v", got.Quota)
			}
			if state := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model); state != nil && state.Quota.Exceeded {
				t.Fatalf("late pre-verify model 429 cooled fenced standby: %+v", state.Quota)
			}
		})
	}
}

func TestClaudeAccountGroupingAdmittedLoginInheritsActiveCooldown(t *testing.T) {
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(scope.name, func(t *testing.T) {
			model := "claude-account-group-admit-" + uuid.NewString()
			otherModel := "claude-account-group-admit-other-" + uuid.NewString()
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model, otherModel)
			primary := mustAccountGroupAuth(t, manager, pool.aPrimary)
			accountUUID, _ := primary.Metadata["account_uuid"].(string)

			markAccountGroupQuota(manager, pool.aPrimary, scope.credentialScope, model, time.Hour)

			// Register a brand-new login of the already-cooled account.
			newID := pool.aPrimary + "-late-login"
			lateLogin := claudeLoginAuth(newID, accountUUID, time.Now())
			registry.GetGlobalRegistry().RegisterClient(newID, "claude", []*registry.ModelInfo{{ID: model}, {ID: otherModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(newID) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), lateLogin); errRegister != nil {
				t.Fatalf("Register(%s): %v", newID, errRegister)
			}

			assertAccountGroupBlocked(t, manager, newID, model, true)
			assertAccountGroupBlocked(t, manager, newID, otherModel, scope.credentialScope)
			reg := registry.GetGlobalRegistry()
			if !reg.IsModelQuotaExceededForClient(newID, model) && !reg.IsModelSuspendedForClient(newID, model) {
				t.Fatalf("registry still treats newly admitted login %q as available for %q", newID, model)
			}
			assertPickedExactly(t, pickedSet(t, manager, accountGroupPickPaths[0], model, 6), pool.bPrimary, pool.single)
		})
	}
}

func TestApplyAccountGroupQuotaReleaseRecomposesWrappedModelShadow(t *testing.T) {
	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	model := "claude-account-group-shadow-recompose"
	accountUUID := uuid.NewString()
	newWrappedSibling := func(credRecover, shadowRecover, nonQuotaUntil time.Time) *Auth {
		shadow := &ModelState{
			Status:              StatusError,
			Unavailable:         true,
			UpdatedAt:           base,
			NextRetryAfter:      shadowRecover,
			cooldownRecordedSeq: 5,
			quotaRecordedSeq:    5,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "quota",
				NextRecoverAt: shadowRecover,
			},
		}
		outerNext := shadowRecover
		if nonQuotaUntil.After(base) {
			shadow.nonQuotaCooldownUntil = nonQuotaUntil
			if nonQuotaUntil.After(shadow.NextRetryAfter) {
				shadow.NextRetryAfter = nonQuotaUntil
			}
			if nonQuotaUntil.After(outerNext) {
				outerNext = nonQuotaUntil
			}
		}
		return &Auth{
			ID:          "sibling-wrapped",
			Provider:    "claude",
			Status:      StatusError,
			Unavailable: true,
			Metadata: map[string]any{
				"account_uuid": accountUUID,
			},
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: credRecover,
			},
			NextRetryAfter: outerNext,
			ModelStates: map[string]*ModelState{
				model: {
					Status:                    StatusError,
					Unavailable:               true,
					UpdatedAt:                 base,
					NextRetryAfter:            outerNext,
					credentialQuotaPropagated: true,
					credentialQuotaShadow:     shadow,
					cooldownRecordedSeq:       5,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "credential_quota",
						NextRecoverAt: credRecover,
					},
				},
			},
		}
	}

	reporter := &Auth{
		ID:       "reporter",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"account_uuid": accountUUID,
		},
	}

	t.Run("expired credential wrap clears sibling completely", func(t *testing.T) {
		now := base.Add(90 * time.Minute)
		sibling := newWrappedSibling(base.Add(time.Hour), base.Add(2*time.Hour), time.Time{})
		changed := ApplyAccountGroupQuotaRelease(reporter, []*Auth{sibling}, model, false, 10, time.Time{}, time.Time{}, now, CredentialResultPolicy{})
		if len(changed) != 1 || changed[0] != sibling {
			t.Fatalf("changed = %v, want [sibling]", changed)
		}
		state := existingModelState(sibling, model)
		if state == nil || state.Unavailable || !state.NextRetryAfter.IsZero() || state.credentialQuotaPropagated || state.credentialQuotaShadow != nil {
			t.Fatalf("state after expired wrap release = %+v, want clean active state", state)
		}
		if blocked, reason, next := isAuthBlockedForModel(sibling, model, now); blocked {
			t.Fatalf("isAuthBlockedForModel = (blocked=%v, reason=%v, next=%v), want unblocked", blocked, reason, next)
		}
		if sibling.Status != StatusActive || sibling.Unavailable {
			t.Fatalf("sibling = (status=%s, unavailable=%v), want active", sibling.Status, sibling.Unavailable)
		}
	})

	t.Run("expired credential wrap unwraps to independent non-quota cooldown", func(t *testing.T) {
		now := base.Add(90 * time.Minute)
		nonQuotaUntil := base.Add(3 * time.Hour)
		sibling := newWrappedSibling(base.Add(time.Hour), base.Add(2*time.Hour), nonQuotaUntil)
		changed := ApplyAccountGroupQuotaRelease(reporter, []*Auth{sibling}, model, false, 10, time.Time{}, time.Time{}, now, CredentialResultPolicy{})
		if len(changed) != 1 || changed[0] != sibling {
			t.Fatalf("changed = %v, want [sibling]", changed)
		}
		state := existingModelState(sibling, model)
		if state == nil || state.Quota.Exceeded || state.credentialQuotaPropagated || state.credentialQuotaShadow != nil {
			t.Fatalf("state after non-quota unwrap = %+v, want non-quota cooldown without quota wrap", state)
		}
		if !state.NextRetryAfter.Equal(nonQuotaUntil) {
			t.Fatalf("state.NextRetryAfter = %v, want %v", state.NextRetryAfter, nonQuotaUntil)
		}
	})

	t.Run("active credential wrap shrinks outer deadline back to credential window", func(t *testing.T) {
		now := base.Add(30 * time.Minute)
		credRecover := base.Add(time.Hour)
		sibling := newWrappedSibling(credRecover, base.Add(2*time.Hour), time.Time{})
		changed := ApplyAccountGroupQuotaRelease(reporter, []*Auth{sibling}, model, false, 10, time.Time{}, time.Time{}, now, CredentialResultPolicy{})
		if len(changed) != 1 || changed[0] != sibling {
			t.Fatalf("changed = %v, want [sibling]", changed)
		}
		state := existingModelState(sibling, model)
		if state == nil || state.credentialQuotaShadow != nil {
			t.Fatalf("shadow was not cleared: %+v", state)
		}
		if !state.NextRetryAfter.Equal(credRecover) || !state.Quota.NextRecoverAt.Equal(credRecover) {
			t.Fatalf("state deadlines = (retry=%v, quota=%v), want %v", state.NextRetryAfter, state.Quota.NextRecoverAt, credRecover)
		}
		if blocked, _, next := isAuthBlockedForModel(sibling, model, now); !blocked || !next.Equal(credRecover) {
			t.Fatalf("isAuthBlockedForModel(now) = (blocked=%v, next=%v), want (true, %v)", blocked, next, credRecover)
		}
		if blocked, _, _ := isAuthBlockedForModel(sibling, model, base.Add(61*time.Minute)); blocked {
			t.Fatal("sibling remained blocked past the active credential wrap window")
		}
	})
}

func TestClaudeAccountGroupingRefreshesSchedulerViewWhenIdentityPopulated(t *testing.T) {
	t.Run("round-robin and fill-first collapse once account identity is populated", func(t *testing.T) {
		model := "claude-account-group-identity-" + uuid.NewString()
		prefix := uuid.NewString()
		primaryID := prefix + "-a-2"
		standbyID := prefix + "-a-1"
		first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

		manager := NewManager(nil, nil, nil)
		manager.SetSelector(&RoundRobinSelector{})
		manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
		for _, auth := range []*Auth{
			claudeLoginAuth(primaryID, "", first),
			claudeLoginAuth(standbyID, "", first.Add(time.Hour)),
		} {
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
			authID := auth.ID
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errRegister)
			}
		}

		viewGrouped := func() bool {
			manager.scheduler.mu.Lock()
			defer manager.scheduler.mu.Unlock()
			ps := manager.scheduler.providers["claude"]
			if ps == nil {
				return false
			}
			shard := ps.modelShards[canonicalModelLookupKey(model)]
			if shard == nil {
				return false
			}
			for _, bucket := range shard.readyByPriority {
				if bucket != nil && bucket.all.accountGrouped {
					return true
				}
			}
			return false
		}

		assertPickedExactly(t, pickedSet(t, manager, accountGroupPickPaths[0], model, 4), primaryID, standbyID)
		if viewGrouped() {
			t.Fatal("expected accountGrouped=false before account identity is populated")
		}

		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		for _, id := range []string{primaryID, standbyID} {
			cur, ok := manager.GetByID(id)
			if !ok || cur == nil {
				t.Fatalf("missing auth %s", id)
			}
			updated := cur.Clone()
			updated.Metadata["account_uuid"] = accountUUID
			updated.Metadata["organization_uuid"] = orgUUID
			if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
				t.Fatalf("Update(%s): %v", id, errUpdate)
			}
		}

		if !viewGrouped() {
			t.Fatal("expected accountGrouped=true after account identity is populated")
		}
		assertPickedExactly(t, pickedSet(t, manager, accountGroupPickPaths[0], model, 4), primaryID)

		manager.scheduler.mu.Lock()
		shard := manager.scheduler.providers["claude"].modelShards[canonicalModelLookupKey(model)]
		ffPicked := shard.pickReadyLocked(false, schedulerStrategyFillFirst, nil)
		manager.scheduler.mu.Unlock()
		if ffPicked == nil || ffPicked.ID != primaryID {
			t.Fatalf("fill-first pick after identity update = %v, want %s", ffPicked, primaryID)
		}
	})

	t.Run("legacy login inherits active group cooldown when identity is populated", func(t *testing.T) {
		model := "claude-account-group-rejoin-" + uuid.NewString()
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		identifiedID := uuid.NewString() + "-identified"
		legacyID := uuid.NewString() + "-legacy"
		first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

		manager := NewManager(nil, nil, nil)
		manager.SetSelector(&RoundRobinSelector{})
		manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
		identified := claudeLoginAuth(identifiedID, accountUUID, first)
		identified.Metadata["organization_uuid"] = orgUUID
		legacy := claudeLoginAuth(legacyID, "", first.Add(time.Hour))
		for _, auth := range []*Auth{identified, legacy} {
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
			authID := auth.ID
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errRegister)
			}
		}

		markAccountGroupQuota(manager, identifiedID, true, model, time.Hour)
		assertAccountGroupBlocked(t, manager, legacyID, model, false)

		cur, ok := manager.GetByID(legacyID)
		if !ok || cur == nil {
			t.Fatalf("missing auth %s", legacyID)
		}
		updated := cur.Clone()
		updated.Metadata["account_uuid"] = accountUUID
		updated.Metadata["organization_uuid"] = orgUUID
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
			t.Fatalf("Update(%s): %v", legacyID, errUpdate)
		}

		assertAccountGroupBlocked(t, manager, legacyID, model, true)
		reg := registry.GetGlobalRegistry()
		if !reg.IsModelQuotaExceededForClient(legacyID, model) && !reg.IsModelSuspendedForClient(legacyID, model) {
			t.Fatalf("registry still treats rejoined login %q as available for %q", legacyID, model)
		}
	})
}

func TestClaudeAccountGroupingPropagatesExistingQuotaWhenIdentityPopulated(t *testing.T) {
	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(scope.name, func(t *testing.T) {
			model := "claude-account-group-outgoing-" + uuid.NewString()
			otherModel := "claude-account-group-outgoing-other-" + uuid.NewString()
			accountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			identifiedID := uuid.NewString() + "-identified"
			legacyID := uuid.NewString() + "-legacy"
			first := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

			manager := NewManager(nil, nil, nil)
			manager.SetSelector(&RoundRobinSelector{})
			manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			identified := claudeLoginAuth(identifiedID, accountUUID, first)
			identified.Metadata["organization_uuid"] = orgUUID
			legacy := claudeLoginAuth(legacyID, "", first.Add(time.Hour))
			for _, auth := range []*Auth{identified, legacy} {
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}, {ID: otherModel}})
				authID := auth.ID
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
				if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errRegister)
				}
			}

			markAccountGroupQuota(manager, legacyID, scope.credentialScope, model, time.Hour)
			assertAccountGroupBlocked(t, manager, identifiedID, model, false)

			cur, ok := manager.GetByID(legacyID)
			if !ok || cur == nil {
				t.Fatalf("missing auth %s", legacyID)
			}
			updated := cur.Clone()
			updated.Metadata["account_uuid"] = accountUUID
			updated.Metadata["organization_uuid"] = orgUUID
			if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
				t.Fatalf("Update(%s): %v", legacyID, errUpdate)
			}

			assertAccountGroupBlocked(t, manager, identifiedID, model, true)
			assertAccountGroupBlocked(t, manager, identifiedID, otherModel, scope.credentialScope)
			reg := registry.GetGlobalRegistry()
			if !reg.IsModelQuotaExceededForClient(identifiedID, model) && !reg.IsModelSuspendedForClient(identifiedID, model) {
				t.Fatalf("registry still treats sibling %q as available for %q after outgoing group join", identifiedID, model)
			}
		})
	}

	t.Run("storage-independent ReconcileAccountGroupQuotaCooldowns reconciles both directions", func(t *testing.T) {
		now := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
		model := "claude-account-group-reconcile-model"
		accountUUID := uuid.NewString()
		member := &Auth{
			ID:             "member",
			Provider:       "claude",
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: now.Add(2 * time.Hour),
			Metadata:       map[string]any{"account_uuid": accountUUID},
			ModelStates: map[string]*ModelState{
				model: {
					Status:              StatusError,
					Unavailable:         true,
					NextRetryAfter:      now.Add(2 * time.Hour),
					cooldownRecordedSeq: 3,
					quotaRecordedSeq:    3,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "quota",
						NextRecoverAt: now.Add(2 * time.Hour),
					},
				},
			},
		}
		peer := &Auth{
			ID:                  "peer",
			Provider:            "claude",
			Status:              StatusError,
			Unavailable:         true,
			NextRetryAfter:      now.Add(time.Hour),
			cooldownRecordedSeq: 2,
			quotaRecordedSeq:    2,
			Metadata:            map[string]any{"account_uuid": accountUUID},
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: now.Add(time.Hour),
			},
		}

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(member, []*Auth{peer}, now, CredentialResultPolicy{})
		if !memberChanged {
			t.Fatal("expected member to inherit peer credential_quota")
		}
		if len(changedPeers) != 1 || changedPeers[0] != peer {
			t.Fatalf("changedPeers = %v, want [peer]", changedPeers)
		}
		if member.Quota.Reason != "credential_quota" || !member.Quota.NextRecoverAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("member.Quota = %+v, want inherited credential_quota", member.Quota)
		}
		peerState := existingModelState(peer, model)
		if peerState == nil || peerState.credentialQuotaShadow == nil || !peerState.credentialQuotaShadow.Quota.NextRecoverAt.Equal(now.Add(2*time.Hour)) {
			t.Fatalf("peer model state = %+v, want propagated model quota shadow until +2h", peerState)
		}
	})
}

func TestClaudeAccountGroupingFailedOwnerExpiresWithSessionTTL(t *testing.T) {
	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	payload := []byte(`{"messages":[{"role":"system","content":"sys-lcp-ttl"},{"role":"user","content":"turn-1"}]}`)

	for _, mode := range []string{"explicit", "lcp"} {
		for _, expire := range []bool{false, true} {
			name := mode + "/before-ttl"
			if expire {
				name = mode + "/after-ttl"
			}
			t.Run(name, func(t *testing.T) {
				var nowNano atomic.Int64
				nowNano.Store(base.UnixNano())
				clock := func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }

				affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &RoundRobinSelector{},
					TTL:      10 * time.Minute,
					RebindOn: SessionAffinityRebindOnAny,
				})
				affinity.setNowFuncForTest(clock, base)
				affinity.matcher.Clear()
				affinity.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
					TTL:     10 * time.Minute,
					NowFunc: clock,
				})
				defer func() {
					affinity.matcher.Clear()
					affinity.Stop()
				}()

				manager, pool := newAccountGroupManager(t, affinity)
				newOpts := func() cliproxyexecutor.Options {
					if mode == "explicit" {
						return cliproxyexecutor.Options{Metadata: map[string]any{
							cliproxyexecutor.DerivedSessionIDMetadataKey: "ttl-failed-owner-session",
						}}
					}
					return cliproxyexecutor.Options{
						OriginalRequest: payload,
						Metadata: map[string]any{
							cliproxyexecutor.CallerScopeMetadataKey: "scope-lcp-ttl",
						},
					}
				}

				first, _, errFirst := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
				if errFirst != nil || first.ID != pool.aPrimary {
					t.Fatalf("initial pick = (%v, %v), want %q", first, errFirst, pool.aPrimary)
				}

				for _, id := range []string{pool.bPrimary, pool.bStandby} {
					updated := mustAccountGroupAuth(t, manager, id)
					updated.Attributes = map[string]string{"priority": "10"}
					if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
						t.Fatalf("Update(%s): %v", id, errUpdate)
					}
				}
				disabled := mustAccountGroupAuth(t, manager, pool.aPrimary)
				disabled.Disabled = true
				disabled.Status = StatusDisabled
				if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
					t.Fatalf("Update(%s disable): %v", pool.aPrimary, errUpdate)
				}
				affinity.InvalidateAuth(pool.aPrimary)
				refreshAccountGroupScheduler(manager, pool)

				if expire {
					nowNano.Store(base.Add(11 * time.Minute).UnixNano())
					if mode == "explicit" {
						if owner := affinity.cache.failedSessionOwner([]string{"claude"}, []string{"ttl-failed-owner-session"}, nil); owner != "" {
							t.Fatalf("failedSessionOwner after TTL = %q, want empty", owner)
						}
						affinity.cache.cleanup()
						affinity.cache.mu.RLock()
						remaining := len(affinity.cache.failedOwners.entries)
						affinity.cache.mu.RUnlock()
						if remaining != 0 {
							t.Fatalf("cleanup left %d expired failed-owner entries, want 0", remaining)
						}
					}
				} else {
					nowNano.Store(base.Add(5 * time.Minute).UnixNano())
				}

				picked, _, errPick := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
				want := pool.aStandby
				if expire {
					want = pool.bPrimary
				}
				if errPick != nil || picked.ID != want {
					t.Fatalf("pick (%s) = (%v, %v), want %q", name, picked, errPick, want)
				}
			})
		}
	}
}

func TestAccountGroupStandaloneTransitionsPreserveTimestampFences(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	retryAfter := 5 * time.Minute
	model := "claude-account-group-standalone-fences"

	newPair := func() (*Auth, *Auth) {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth("standalone-a", accountUUID, base)
		b := claudeLoginAuth("standalone-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID
		return a, b
	}

	t.Run("model-scoped stale success cannot release propagated quota", func(t *testing.T) {
		a, b := newPair()
		_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			StartedAt:       t0,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, CredentialResultPolicy{})
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("cooldown changed = %v, want [b]", changed)
		}
		stateB := existingModelState(b, model)
		if stateB == nil || !stateB.QuotaObservedAt.Equal(t1) || !stateB.LastObservedAt.IsZero() {
			t.Fatalf("b QuotaObservedAt/LastObservedAt = %+v, want QuotaObservedAt=%v and zero LastObservedAt", stateB, t1)
		}

		// A pre-existing in-flight success on B started before the 429 must be rejected as stale.
		_, staleReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t0,
			ObservedAt: t2,
		}, t2, CredentialResultPolicy{})
		if len(staleReleased) != 0 {
			t.Fatalf("stale success released peers: %v", staleReleased)
		}
		if stA := existingModelState(a, model); stA == nil || !stA.Quota.Exceeded {
			t.Fatalf("a model quota lost after stale success on b: %+v", stA)
		}
		if stB := existingModelState(b, model); stB == nil || !stB.Quota.Exceeded {
			t.Fatalf("b model quota lost after stale success on b: %+v", stB)
		}

		// A post-429 success on B releases both B and A and fences A's quota resets at verification dispatch without advancing A's LastObservedAt.
		wantFence := t1.Add(time.Second)
		_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  wantFence,
			ObservedAt: t3,
		}, t3, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != a {
			t.Fatalf("post-429 release = %v, want [a]", released)
		}
		stA := existingModelState(a, model)
		if stA == nil || stA.Quota.Exceeded || !stA.QuotaResetFenceAt.Equal(wantFence) || !stA.LastObservedAt.Equal(t1) {
			t.Fatalf("a after post-429 release = %+v, want uncooled with QuotaResetFenceAt=%v and LastObservedAt=%v", stA, wantFence, t1)
		}

		// A late older 429 observation cannot re-cool A past its newer QuotaResetFenceAt fence.
		older := claudeLoginAuth("standalone-old", a.Metadata["account_uuid"].(string), base)
		older.Metadata["organization_uuid"] = a.Metadata["organization_uuid"]
		older.ModelStates = map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: t1.Add(retryAfter),
				LastObservedAt: t1,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t1.Add(retryAfter),
				},
			},
		}
		if recooled := ApplyAccountGroupQuotaCooldown(older, []*Auth{a}, model, false, t3, CredentialResultPolicy{}); len(recooled) != 0 {
			t.Fatalf("older 429 re-cooled a past LastObservedAt fence: %v", recooled)
		}
		if stA = existingModelState(a, model); stA != nil && stA.Quota.Exceeded {
			t.Fatalf("a model quota restored by older observation: %+v", stA)
		}
	})

	t.Run("credential-scoped stale verify cannot release propagated quota", func(t *testing.T) {
		a, b := newPair()
		_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t0,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, t1, CredentialResultPolicy{})
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("credential cooldown changed = %v, want [b]", changed)
		}
		if !b.QuotaObservedAt.Equal(t1) || !b.CredentialObservedAt.IsZero() {
			t.Fatalf("b.QuotaObservedAt=%v b.CredentialObservedAt=%v, want %v and zero", b.QuotaObservedAt, b.CredentialObservedAt, t1)
		}

		// Pre-429 OperatorVerify is rejected as stale.
		_, staleReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t0,
			ObservedAt:        t2,
		}, t2, CredentialResultPolicy{})
		if len(staleReleased) != 0 || a.Quota.Reason != "credential_quota" || b.Quota.Reason != "credential_quota" {
			t.Fatalf("stale verify released quota: released=%v a=%+v b=%+v", staleReleased, a.Quota, b.Quota)
		}

		// Post-429 OperatorVerify releases both and fences quota resets at verification dispatch.
		wantFence := t1.Add(time.Second)
		_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         wantFence,
			ObservedAt:        t3,
		}, t3, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != a {
			t.Fatalf("post-429 verify release = %v, want [a]", released)
		}
		if a.Quota.Exceeded || b.Quota.Exceeded || !a.QuotaResetAt.Equal(wantFence) || !a.CredentialObservedAt.Equal(t1) || !b.CredentialObservedAt.Equal(t3) || !b.QuotaResetAt.Equal(wantFence) {
			t.Fatalf("post-429 verify state: a=(quota=%+v obs=%v reset=%v) b=(quota=%+v obs=%v reset=%v)", a.Quota, a.CredentialObservedAt, a.QuotaResetAt, b.Quota, b.CredentialObservedAt, b.QuotaResetAt)
		}
	})

	t.Run("release started before newer sibling 429 preserves newer cooldown", func(t *testing.T) {
		a, b := newPair()
		a.ModelStates = map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: t2.Add(retryAfter),
				LastObservedAt: t2,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t2.Add(retryAfter),
				},
			},
		}
		b.ModelStates = map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: t1.Add(retryAfter),
				LastObservedAt: t1,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t1.Add(retryAfter),
				},
			},
		}
		_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t1.Add(time.Second),
			ObservedAt: t3,
		}, t3, CredentialResultPolicy{})
		if len(released) != 0 {
			t.Fatalf("pre-429 release cleared newer cooldown on a: %v", released)
		}
		if stA := existingModelState(a, model); stA == nil || !stA.Quota.Exceeded || !stA.LastObservedAt.Equal(t2) {
			t.Fatalf("a newer cooldown was disturbed: %+v", stA)
		}
	})
}

func TestClaudeAccountGroupingManualInvalidateUnboundSessionClearsFailedOwner(t *testing.T) {
	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnAny,
	})
	defer affinity.Stop()
	manager, pool := newAccountGroupManager(t, affinity)
	newOpts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Metadata: map[string]any{
			cliproxyexecutor.DerivedSessionIDMetadataKey: "manual-unbound-session",
		}}
	}

	first, _, errFirst := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
	if errFirst != nil || first.ID != pool.aPrimary {
		t.Fatalf("initial pick = (%v, %v), want %q", first, errFirst, pool.aPrimary)
	}
	for _, id := range []string{pool.bPrimary, pool.bStandby} {
		updated := mustAccountGroupAuth(t, manager, id)
		updated.Attributes = map[string]string{"priority": "10"}
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
			t.Fatalf("Update(%s): %v", id, errUpdate)
		}
	}
	// Disable and invalidate auth A so no live group remains while failedOwners retains pool.aPrimary.
	disabled := mustAccountGroupAuth(t, manager, pool.aPrimary)
	disabled.Disabled = true
	disabled.Status = StatusDisabled
	if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
		t.Fatalf("Update(%s disable): %v", pool.aPrimary, errUpdate)
	}
	affinity.InvalidateAuth(pool.aPrimary)
	refreshAccountGroupScheduler(manager, pool)

	if owner := affinity.cache.failedSessionOwner([]string{"claude"}, []string{"derived:manual-unbound-session"}, nil); owner != pool.aPrimary {
		t.Fatalf("failedSessionOwner before manual invalidate = %q, want %q", owner, pool.aPrimary)
	}
	res := affinity.InvalidateSession("manual-unbound-session")
	if res.CacheRemoved != 0 {
		t.Fatalf("CacheRemoved = %d, want 0 for already-unbound session", res.CacheRemoved)
	}
	if owner := affinity.cache.failedSessionOwner([]string{"claude"}, []string{"derived:manual-unbound-session"}, nil); owner != "" {
		t.Fatalf("failedSessionOwner after manual invalidate = %q, want empty", owner)
	}
	next, _, errNext := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
	if errNext != nil || next.ID != pool.bPrimary {
		t.Fatalf("pick after unbound InvalidateSession = (%v, %v), want priority winner %q", next, errNext, pool.bPrimary)
	}
}

func TestClaudeAccountGroupingReleasesWrappedModelQuotaAfterCredentialQuotaExpires(t *testing.T) {
	t.Run("manager", func(t *testing.T) {
		model := "claude-account-group-expired-wrap-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		markAccountGroupQuota(manager, pool.aPrimary, true, model, time.Hour)
		markAccountGroupQuota(manager, pool.aPrimary, false, model, 2*time.Hour)

		expiredAt := time.Now().Add(-time.Minute)
		manager.mu.Lock()
		for _, id := range []string{pool.aPrimary, pool.aStandby} {
			auth := manager.auths[id]
			if auth == nil {
				manager.mu.Unlock()
				t.Fatalf("missing auth %s", id)
			}
			auth.Quota.NextRecoverAt = expiredAt
			state := existingModelState(auth, model)
			if state == nil || state.credentialQuotaShadow == nil {
				manager.mu.Unlock()
				t.Fatalf("%s missing wrapped model shadow: %+v", id, state)
			}
			state.Quota.NextRecoverAt = expiredAt
			state.NextRetryAfter = state.credentialQuotaShadow.Quota.NextRecoverAt
			auth.NextRetryAfter = state.credentialQuotaShadow.Quota.NextRecoverAt
		}
		manager.mu.Unlock()

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})

		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
		for _, id := range []string{pool.aPrimary, pool.aStandby} {
			got := mustAccountGroupAuth(t, manager, id)
			if got.Unavailable {
				t.Fatalf("%s remained unavailable after wrapped model recovery: %+v", id, got)
			}
			if state := existingModelState(got, model); state != nil && (state.Quota.Exceeded || state.credentialQuotaShadow != nil) {
				t.Fatalf("%s retained model quota after wrapped model recovery: %+v", id, state)
			}
		}
	})

	t.Run("standalone", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(2 * time.Minute)
		credRetry := time.Minute
		modelRetry := 10 * time.Minute
		model := "claude-account-group-expired-wrap-standalone"
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth("expired-wrap-a", accountUUID, base)
		b := claudeLoginAuth("expired-wrap-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &credRetry,
			StartedAt:       t0,
			ObservedAt:      t0,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, t0, CredentialResultPolicy{})
		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &modelRetry,
			StartedAt:       t0.Add(5 * time.Second),
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, CredentialResultPolicy{})

		_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:     a.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t0.Add(90 * time.Second),
			ObservedAt: t2,
		}, t2, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != b {
			t.Fatalf("released peers = %v, want [b]", released)
		}
		if a.Unavailable || b.Unavailable {
			t.Fatalf("expected both logins available: a.Unavailable=%v b.Unavailable=%v", a.Unavailable, b.Unavailable)
		}
		if b.Quota.Exceeded {
			t.Fatalf("b retained expired credential wrap: %+v", b.Quota)
		}
		for _, auth := range []*Auth{a, b} {
			if state := existingModelState(auth, model); state != nil && (state.Quota.Exceeded || state.credentialQuotaShadow != nil) {
				t.Fatalf("%s retained model quota or shadow: %+v", auth.ID, state)
			}
		}
	})
}

func TestAccountGroupStandaloneReleaseFencesPreVerifySibling429(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	retryAfter := 5 * time.Minute
	model := "claude-account-group-reset-fence"

	newPair := func() (*Auth, *Auth) {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth("fence-a", accountUUID, base)
		b := claudeLoginAuth("fence-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID
		return a, b
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
		clearSibling    bool
	}{
		{name: "credential scoped", credentialScope: true, clearSibling: false},
		{name: "credential scoped uncooled sibling", credentialScope: true, clearSibling: true},
		{name: "model scoped", credentialScope: false, clearSibling: false},
		{name: "model scoped uncooled sibling", credentialScope: false, clearSibling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newPair()
			_, cooled := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
			}, t1, CredentialResultPolicy{})
			if len(cooled) != 1 || cooled[0] != b {
				t.Fatalf("cooldown changed = %v, want [b]", cooled)
			}
			if tc.clearSibling {
				a.Quota = QuotaState{}
				a.ModelStates = nil
				a.CredentialObservedAt = time.Time{}
				a.Unavailable = false
				a.Status = StatusActive
				a.LastError = nil
				a.StatusMessage = ""
			}

			_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:            b.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t1.Add(5 * time.Second),
				ObservedAt:        t2,
			}, t2, CredentialResultPolicy{})
			if len(released) != 1 || released[0] != a {
				t.Fatalf("release changed = %v, want [a]", released)
			}
			wantFence := t1.Add(5 * time.Second)
			if tc.credentialScope {
				if !a.QuotaResetAt.Equal(wantFence) || !b.QuotaResetAt.Equal(wantFence) {
					t.Fatalf("credential reset fences = (a:%v b:%v), want %v", a.QuotaResetAt, b.QuotaResetAt, wantFence)
				}
			} else {
				stA := existingModelState(a, model)
				stB := existingModelState(b, model)
				if stA == nil || !stA.QuotaResetFenceAt.Equal(wantFence) || stB == nil || !stB.QuotaResetFenceAt.Equal(wantFence) {
					t.Fatalf("model reset fences = (a:%+v b:%+v), want %v", stA, stB, wantFence)
				}
			}

			preVerify := func(reporter, peer *Auth) {
				_, staleChanged := ApplyCredentialResultToAccountGroup(reporter, []*Auth{peer}, Result{
					AuthID:          reporter.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t1.Add(2 * time.Second),
					ObservedAt:      t3,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify 429"},
				}, t3, CredentialResultPolicy{})
				if len(staleChanged) != 0 {
					t.Fatalf("late pre-verify 429 on %s propagated: %v", reporter.ID, staleChanged)
				}
				if tc.credentialScope {
					if reporter.Quota.Exceeded || peer.Quota.Exceeded {
						t.Fatalf("late pre-verify 429 re-cooled credential quota: reporter=%+v peer=%+v", reporter.Quota, peer.Quota)
					}
				} else {
					if st := existingModelState(reporter, model); st != nil && st.Quota.Exceeded {
						t.Fatalf("late pre-verify 429 re-cooled reporter model quota: %+v", st.Quota)
					}
					if st := existingModelState(peer, model); st != nil && st.Quota.Exceeded {
						t.Fatalf("late pre-verify 429 re-cooled peer model quota: %+v", st.Quota)
					}
				}
			}
			preVerify(a, b)
			preVerify(b, a)

			// A fresh post-verify 429 on the sibling must still cool both logins.
			_, freshChanged := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t2.Add(time.Second),
				ObservedAt:      t4,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "fresh post-verify 429"},
			}, t4, CredentialResultPolicy{})
			if len(freshChanged) != 1 || freshChanged[0] != b {
				t.Fatalf("fresh post-verify 429 changed = %v, want [b]", freshChanged)
			}
			if tc.credentialScope {
				if !a.Quota.Exceeded || !b.Quota.Exceeded {
					t.Fatalf("fresh post-verify 429 did not cool both logins: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else {
				stA := existingModelState(a, model)
				stB := existingModelState(b, model)
				if stA == nil || !stA.Quota.Exceeded || stB == nil || !stB.Quota.Exceeded {
					t.Fatalf("fresh post-verify 429 did not cool model on both logins: a=%+v b=%+v", stA, stB)
				}
			}
		})
	}
}

func TestClaudeAccountGroupingSiblingQuotaReleasePreservesNonQuotaFailures(t *testing.T) {
	t.Run("manager", func(t *testing.T) {
		for _, preCooled := range []bool{true, false} {
			name := "uncooled-sibling"
			if preCooled {
				name = "cooled-sibling"
			}
			t.Run(name, func(t *testing.T) {
				model := "claude-account-group-nonquota-fence-" + uuid.NewString()
				manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
				preVerifySeq := manager.NextExecutionSeq()

				markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
				if !preCooled {
					manager.mu.Lock()
					standby := manager.auths[pool.aStandby]
					standby.ModelStates = nil
					standby.Unavailable = false
					standby.Quota = QuotaState{}
					standby.NextRetryAfter = time.Time{}
					standby.Status = StatusActive
					standby.LastError = nil
					standby.StatusMessage = ""
					manager.mu.Unlock()
				}

				manager.MarkResult(context.Background(), Result{
					AuthID:       pool.aPrimary,
					Provider:     "claude",
					Model:        model,
					ExecutionSeq: manager.NextExecutionSeq(),
					Success:      true,
				})

				standby := mustAccountGroupAuth(t, manager, pool.aStandby)
				st := existingModelState(standby, model)
				if st == nil || st.quotaResetSeq == 0 || st.availabilityRecoveredSeq != 0 {
					t.Fatalf("standby model fences = %+v, want quotaResetSeq>0 and availabilityRecoveredSeq==0", st)
				}

				// Stale pre-verify 429 must still be rejected by quotaResetSeq.
				retryAfter := time.Hour
				manager.MarkResult(context.Background(), Result{
					AuthID:       pool.aStandby,
					Provider:     "claude",
					Model:        model,
					ExecutionSeq: preVerifySeq,
					Success:      false,
					RetryAfter:   &retryAfter,
					Error:        &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale 429"},
				})
				assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)

				// Pre-verify token-specific 403 must still cool standby without blocking primary.
				manager.MarkResult(context.Background(), Result{
					AuthID:       pool.aStandby,
					Provider:     "claude",
					Model:        model,
					ExecutionSeq: preVerifySeq,
					Success:      false,
					Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				})
				assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
				assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
			})
		}
	})

	t.Run("standalone", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(20 * time.Second)
		t3 := base.Add(30 * time.Second)
		retryAfter := 5 * time.Minute
		model := "claude-account-group-nonquota-standalone"

		for _, tc := range []struct {
			name            string
			credentialScope bool
		}{
			{name: "model scoped", credentialScope: false},
			{name: "credential scoped", credentialScope: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				a := claudeLoginAuth("nonquota-a", accountUUID, base)
				b := claudeLoginAuth("nonquota-b", accountUUID, base.Add(time.Minute))
				a.Metadata["organization_uuid"] = orgUUID
				b.Metadata["organization_uuid"] = orgUUID

				ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})

				_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1.Add(5 * time.Second),
					ObservedAt:        t3,
				}, t3, CredentialResultPolicy{})
				if len(released) != 1 || released[0] != b {
					t.Fatalf("release changed = %v, want [b]", released)
				}

				ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					StartedAt:       t1.Add(time.Second),
					ObservedAt:      t2,
					Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				}, t2, CredentialResultPolicy{})

				if tc.credentialScope {
					if !b.Unavailable {
						t.Fatalf("credential-scoped 403 on sibling b was suppressed: %+v", b)
					}
					if a.Unavailable {
						t.Fatalf("sibling 403 unexpectedly blocked primary a: %+v", a)
					}
				} else {
					stB := existingModelState(b, model)
					if stB == nil || !stB.Unavailable {
						t.Fatalf("model-scoped 403 on sibling b was suppressed: %+v", stB)
					}
					if stA := existingModelState(a, model); stA != nil && stA.Unavailable {
						t.Fatalf("sibling 403 unexpectedly blocked primary a: %+v", stA)
					}
				}
			})
		}
	})
}

func TestClaudeAccountGroupingModelQuotaPreservesRefreshClearableAuthError(t *testing.T) {
	t.Run("refresh while shared quota active clears 401 timer then quota release unblocks", func(t *testing.T) {
		model := "claude-account-group-401-overlay-refresh-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		// Record a 30-minute model-scoped 401 on standby first.
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})
		standbyBefore := mustAccountGroupAuth(t, manager, pool.aStandby)
		stBefore := existingModelState(standbyBefore, model)
		if stBefore == nil || !stBefore.nonQuotaCooldownUntil.After(time.Now().Add(20*time.Minute)) {
			t.Fatalf("expected 30m non-quota 401 cooldown on standby, got %+v", stBefore)
		}

		// Overlay a shorter 10-minute shared model quota from primary.
		markAccountGroupQuota(manager, pool.aPrimary, false, model, 10*time.Minute)
		standbyOverlaid := mustAccountGroupAuth(t, manager, pool.aStandby)
		stOverlaid := existingModelState(standbyOverlaid, model)
		if stOverlaid == nil || stOverlaid.LastError == nil || stOverlaid.LastError.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("expected 429 quota error on standby, got %+v", stOverlaid)
		}
		if stOverlaid.NonQuota == nil || stOverlaid.NonQuota.Error == nil || stOverlaid.NonQuota.Error.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("expected preserved 401 NonQuota provenance on standby, got %+v", stOverlaid.NonQuota)
		}
		if !isUnauthorizedModelState(stOverlaid) {
			t.Fatalf("expected isUnauthorizedModelState to recognise preserved 401 NonQuota: %+v", stOverlaid)
		}
		quotaRecoverAt := stOverlaid.Quota.NextRecoverAt

		// Simulate successful token refresh while the shared quota is still active.
		now := time.Now()
		manager.mu.Lock()
		liveStandby := manager.auths[pool.aStandby]
		clearUnauthorizedModelStates(liveStandby, now)
		stAfterRefresh := existingModelState(liveStandby, model).Clone()
		manager.mu.Unlock()
		if !stAfterRefresh.nonQuotaCooldownUntil.IsZero() {
			t.Fatalf("expected nonQuotaCooldownUntil cleared after refresh, got %v", stAfterRefresh.nonQuotaCooldownUntil)
		}
		if !stAfterRefresh.NextRetryAfter.Equal(quotaRecoverAt) {
			t.Fatalf("NextRetryAfter after refresh = %v, want quota deadline %v", stAfterRefresh.NextRetryAfter, quotaRecoverAt)
		}
		if stAfterRefresh.LastError == nil || stAfterRefresh.LastError.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("expected active 429 LastError preserved after refresh, got %+v", stAfterRefresh.LastError)
		}
		if isUnauthorizedModelState(stAfterRefresh) {
			t.Fatalf("expected unauthorized provenance cleared after refresh, got %+v", stAfterRefresh)
		}

		// Releasing the shared quota must now unblock standby immediately.
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
	})

	t.Run("quota release before refresh restores 401 error and refresh clears it", func(t *testing.T) {
		model := "claude-account-group-401-overlay-release-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})
		markAccountGroupQuota(manager, pool.aPrimary, false, model, 10*time.Minute)

		// Release the shared quota before standby refreshes its token.
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
		stAfterRelease := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stAfterRelease == nil || stAfterRelease.LastError == nil || stAfterRelease.LastError.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("expected 401 LastError restored after quota release, got %+v", stAfterRelease)
		}

		manager.mu.Lock()
		liveStandby := manager.auths[pool.aStandby]
		clearUnauthorizedModelStates(liveStandby, time.Now())
		stAfterRefresh := existingModelState(liveStandby, model).Clone()
		manager.mu.Unlock()
		if stAfterRefresh.Unavailable || stAfterRefresh.Status != StatusActive {
			t.Fatalf("expected standby active after refresh, got %+v", stAfterRefresh)
		}
	})
}

func TestClaudeAccountGroupingLoadAndRestoreReconcilesOfflineAddedSibling(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Now().UTC().Add(-time.Hour)
			accountUUID := uuid.NewString()
			otherAccountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			model := "claude-account-group-restore-" + uuid.NewString()
			models := []*registry.ModelInfo{{ID: model}}
			reg := registry.GetGlobalRegistry()

			loginA := claudeLoginAuth("restore-a", accountUUID, base)
			loginB := claudeLoginAuth("restore-b", accountUUID, base.Add(time.Minute))
			loginC := claudeLoginAuth("restore-c", otherAccountUUID, base.Add(2*time.Minute))
			for _, auth := range []*Auth{loginA, loginB, loginC} {
				auth.Metadata["organization_uuid"] = orgUUID
			}

			cooldownStore := NewFileCooldownStateStore(t.TempDir())
			initial := NewManager(&antigravityReloadTestStore{}, &RoundRobinSelector{}, nil)
			initial.SetCooldownStateStore(cooldownStore)
			if _, errReg := initial.Register(ctx, loginA.Clone()); errReg != nil {
				t.Fatalf("register loginA: %v", errReg)
			}
			reg.RegisterClient(loginA.ID, "claude", models)
			t.Cleanup(func() { reg.UnregisterClient(loginA.ID) })

			markAccountGroupQuota(initial, loginA.ID, tc.credentialScope, model, time.Hour)
			records, errLoad := cooldownStore.Load(ctx)
			if errLoad != nil {
				t.Fatalf("load persisted cooldowns: %v", errLoad)
			}
			if len(records) == 0 {
				t.Fatal("expected persisted cooldown record for loginA")
			}
			for _, rec := range records {
				if rec.AuthID == loginB.ID {
					t.Fatalf("unexpected persisted cooldown for offline-added loginB: %+v", rec)
				}
			}

			// Restart with loginA, offline-added same-account loginB, and unrelated loginC.
			for _, id := range []string{loginA.ID, loginB.ID, loginC.ID} {
				reg.RegisterClient(id, "claude", models)
				t.Cleanup(func() { reg.UnregisterClient(id) })
			}
			reloadStore := &antigravityReloadTestStore{items: []*Auth{loginA.Clone(), loginB.Clone(), loginC.Clone()}}
			restarted := NewManager(reloadStore, &RoundRobinSelector{}, nil)
			restarted.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			restarted.SetCooldownStateStore(cooldownStore)
			if errLoadAuths := restarted.Load(ctx); errLoadAuths != nil {
				t.Fatalf("restarted.Load: %v", errLoadAuths)
			}
			if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
				t.Fatalf("restarted.RestoreCooldownStates: %v", errRestore)
			}

			assertAccountGroupBlocked(t, restarted, loginA.ID, model, true)
			assertAccountGroupBlocked(t, restarted, loginB.ID, model, true)
			assertAccountGroupBlocked(t, restarted, loginC.ID, model, false)
			picked, _, errPick := restarted.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil)
			if errPick != nil || picked == nil || picked.ID != loginC.ID {
				t.Fatalf("pickNext after restore = (%v, %v), want unrelated %q", picked, errPick, loginC.ID)
			}
		})
	}

	t.Run("load reconciles pre-cooled auths", func(t *testing.T) {
		ctx := context.Background()
		base := time.Now().UTC().Add(-time.Hour)
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		model := "claude-account-group-load-precooled-" + uuid.NewString()
		models := []*registry.ModelInfo{{ID: model}}
		reg := registry.GetGlobalRegistry()

		loginA := claudeLoginAuth("load-a", accountUUID, base)
		loginB := claudeLoginAuth("load-b", accountUUID, base.Add(time.Minute))
		loginA.Metadata["organization_uuid"] = orgUUID
		loginB.Metadata["organization_uuid"] = orgUUID
		recoverAt := time.Now().Add(time.Hour)
		loginA.Status = StatusError
		loginA.Unavailable = true
		loginA.NextRetryAfter = recoverAt
		loginA.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt}

		for _, id := range []string{loginA.ID, loginB.ID} {
			reg.RegisterClient(id, "claude", models)
			t.Cleanup(func() { reg.UnregisterClient(id) })
		}
		reloadStore := &antigravityReloadTestStore{items: []*Auth{loginA, loginB}}
		manager := NewManager(reloadStore, &RoundRobinSelector{}, nil)
		if errLoadAuths := manager.Load(ctx); errLoadAuths != nil {
			t.Fatalf("manager.Load: %v", errLoadAuths)
		}
		assertAccountGroupBlocked(t, manager, loginA.ID, model, true)
		assertAccountGroupBlocked(t, manager, loginB.ID, model, true)
	})
}

func TestClaudeAccountGroupingSiblingNonQuotaFailureDoesNotBlockQuotaRelease(t *testing.T) {
	t.Run("manager model scoped", func(t *testing.T) {
		model := "claude-account-group-nonquota-release-model-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		markAccountGroupQuota(manager, pool.aPrimary, false, model, 2*time.Hour)
		verifySeq := manager.NextExecutionSeq()

		// Token-specific 403 on standby advances cooldownRecordedSeq past verifySeq without advancing quotaRecordedSeq.
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: verifySeq,
			Success:      true,
		})

		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		st := existingModelState(standby, model)
		if st == nil {
			t.Fatal("missing standby model state")
		}
		if st.Quota.Exceeded {
			t.Fatalf("standby 2h model quota was not released after non-quota 403: %+v", st.Quota)
		}
		if !st.nonQuotaCooldownUntil.After(time.Now()) || !st.NextRetryAfter.Before(time.Now().Add(45*time.Minute)) {
			t.Fatalf("expected standby independent 30m 403 timer preserved without 2h quota: %+v", st)
		}
		if st.LastError == nil || st.LastError.StatusCode() != http.StatusForbidden {
			t.Fatalf("expected standby LastError 403 restored, got %+v", st.LastError)
		}
		if st.quotaResetSeq != verifySeq {
			t.Fatalf("standby quotaResetSeq = %d, want %d", st.quotaResetSeq, verifySeq)
		}
	})

	t.Run("manager credential scoped", func(t *testing.T) {
		model := "claude-account-group-nonquota-release-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		verifySeq := manager.NextExecutionSeq()

		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           model,
			CredentialScope: true,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		got := mustAccountGroupAuth(t, manager, pool.aStandby)
		if got.Quota.Exceeded {
			t.Fatalf("standby 2h credential_quota was not released after non-quota 403: %+v", got.Quota)
		}
		if !got.nonAuthCredentialRetryAfter.After(time.Now()) && !got.nonQuotaCooldownUntil.After(time.Now()) {
			t.Fatalf("expected standby independent non-quota cooldown preserved: %+v", got)
		}
	})

	t.Run("standalone timestamp", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(20 * time.Second)
		t3 := base.Add(30 * time.Second)
		retryAfter := 2 * time.Hour

		for _, tc := range []struct {
			name            string
			credentialScope bool
		}{
			{name: "model scoped", credentialScope: false},
			{name: "credential scoped", credentialScope: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				model := "claude-account-group-nonquota-release-standalone"
				newPair := func() (*Auth, *Auth) {
					a := claudeLoginAuth("nq-rel-a", accountUUID, base)
					b := claudeLoginAuth("nq-rel-b", accountUUID, base.Add(time.Minute))
					a.Metadata["organization_uuid"] = orgUUID
					b.Metadata["organization_uuid"] = orgUUID
					return a, b
				}

				a, b := newPair()
				ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})

				ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					StartedAt:       t1.Add(2 * time.Second),
					ObservedAt:      t2,
					Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				}, t2, CredentialResultPolicy{})

				_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1.Add(5 * time.Second),
					ObservedAt:        t3,
				}, t3, CredentialResultPolicy{})
				if len(released) != 1 || released[0] != b {
					t.Fatalf("released = %v, want [b]", released)
				}
				if tc.credentialScope {
					if b.Quota.Exceeded {
						t.Fatalf("b credential_quota not released after 403: %+v", b.Quota)
					}
					if !b.Unavailable || !b.NextRetryAfter.Before(t1.Add(45*time.Minute)) {
						t.Fatalf("expected b 403 preserved without 2h quota: unavailable=%v next=%v", b.Unavailable, b.NextRetryAfter)
					}
					if !b.QuotaResetAt.Equal(t1.Add(5 * time.Second)) {
						t.Fatalf("b.QuotaResetAt = %v, want %v", b.QuotaResetAt, t1.Add(5*time.Second))
					}
				} else {
					stB := existingModelState(b, model)
					if stB == nil || stB.Quota.Exceeded {
						t.Fatalf("b model quota not released after 403: %+v", stB)
					}
					if !stB.Unavailable || !stB.NextRetryAfter.Before(t1.Add(45*time.Minute)) {
						t.Fatalf("expected b model 403 preserved without 2h quota: %+v", stB)
					}
					if !stB.QuotaResetFenceAt.Equal(t1.Add(5 * time.Second)) {
						t.Fatalf("b.QuotaResetFenceAt = %v, want %v", stB.QuotaResetFenceAt, t1.Add(5*time.Second))
					}
				}

				// A genuinely newer 429 on b at t2 must still block an earlier verify started at t1+5s.
				a2, b2 := newPair()
				ApplyCredentialResultToAccountGroup(a2, []*Auth{b2}, Result{
					AuthID:          a2.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})
				ApplyCredentialResultToAccountGroup(b2, []*Auth{a2}, Result{
					AuthID:          b2.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t1.Add(2 * time.Second),
					ObservedAt:      t2,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "newer limit"},
				}, t2, CredentialResultPolicy{})
				_, blocked := ApplyCredentialResultToAccountGroup(a2, []*Auth{b2}, Result{
					AuthID:            a2.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1.Add(5 * time.Second),
					ObservedAt:        t3,
				}, t3, CredentialResultPolicy{})
				if len(blocked) != 0 {
					t.Fatalf("earlier verify released newer 429 on b2: %v", blocked)
				}
				if tc.credentialScope {
					if !b2.Quota.Exceeded {
						t.Fatalf("b2 lost newer credential_quota: %+v", b2.Quota)
					}
				} else if st := existingModelState(b2, model); st == nil || !st.Quota.Exceeded {
					t.Fatalf("b2 lost newer model quota: %+v", st)
				}
			})
		}
	})
}

func TestClaudeAccountGroupingSiblingNonQuotaRecoveryDoesNotBlockQuotaCopy(t *testing.T) {
	t.Run("manager/sibling refresh clears 401 before delayed sweep", func(t *testing.T) {
		model := "claude-account-group-copy-401-refresh-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		// Record a model-scoped 401 on standby and snapshot it before primary's 429 sweep.
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})
		standby401 := mustAccountGroupAuth(t, manager, pool.aStandby).Clone()
		standby401State := existingModelState(standby401, model)
		if standby401State == nil || !isUnauthorizedModelState(standby401State) {
			t.Fatalf("expected unauthorized model state on standby before 429, got %+v", standby401State)
		}

		// Ensure execution sequence is non-zero before recording the 429 on primary.
		_ = manager.NextExecutionSeq()
		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
		primarySnapshot := mustAccountGroupAuth(t, manager, pool.aPrimary).Clone()
		primaryState := existingModelState(primarySnapshot, model)
		if primaryState == nil || primaryState.quotaRecordedSeq == 0 {
			t.Fatalf("expected primary quotaRecordedSeq > 0, got %+v", primaryState)
		}
		primaryQuotaSeq := primaryState.quotaRecordedSeq

		// Simulate a delayed sweep by restoring standby back to its pre-429 401 state.
		manager.mu.Lock()
		liveStandby := manager.auths[pool.aStandby]
		liveStandby.ModelStates[model] = standby401State.Clone()
		updateAggregatedAvailability(liveStandby, time.Now())
		manager.mu.Unlock()

		// Advance sequence and refresh standby's access token so the 401 clears and bumps availabilityRecoveredSeq.
		_ = manager.NextExecutionSeq()
		refreshed := mustAccountGroupAuth(t, manager, pool.aStandby).Clone()
		refreshed.Metadata["access_token"] = "refreshed-token-" + uuid.NewString()
		refreshed.Metadata["expired"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), refreshed); errUpdate != nil {
			t.Fatalf("Update(refreshed standby): %v", errUpdate)
		}
		stRefreshed := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stRefreshed == nil || stRefreshed.availabilityRecoveredSeq < primaryQuotaSeq || stRefreshed.quotaResetSeq != 0 || stRefreshed.Quota.Exceeded {
			t.Fatalf("unexpected standby state after 401 refresh: %+v (primaryQuotaSeq=%d)", stRefreshed, primaryQuotaSeq)
		}

		// Resuming the delayed 429 sweep must still cool standby with the shared model quota.
		manager.coolAccountGroupSiblings(context.Background(), primarySnapshot, model, "", false)
		stAfter := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stAfter == nil || !stAfter.Quota.Exceeded || stAfter.Quota.Reason != "quota" {
			t.Fatalf("expected shared model quota copied onto refreshed standby, got %+v", stAfter)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	})

	t.Run("manager/re-enabled sibling inherits active model quota despite availabilityRecoveredSeq", func(t *testing.T) {
		model := "claude-account-group-copy-reenable-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		disabled := mustAccountGroupAuth(t, manager, pool.aStandby).Clone()
		disabled.Disabled = true
		disabled.Status = StatusDisabled
		disabled.ModelStates = map[string]*ModelState{model: {Status: StatusDisabled}}
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), disabled); errUpdate != nil {
			t.Fatalf("Update(disable standby): %v", errUpdate)
		}

		_ = manager.NextExecutionSeq()
		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
		primaryState := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), model)
		if primaryState == nil || primaryState.quotaRecordedSeq == 0 {
			t.Fatalf("expected primary quotaRecordedSeq > 0, got %+v", primaryState)
		}
		primaryQuotaSeq := primaryState.quotaRecordedSeq

		_ = manager.NextExecutionSeq()
		reenabled := mustAccountGroupAuth(t, manager, pool.aStandby).Clone()
		reenabled.Disabled = false
		reenabled.Status = StatusActive
		reenabled.ModelStates = map[string]*ModelState{model: {Status: StatusActive}}
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), reenabled); errUpdate != nil {
			t.Fatalf("Update(re-enable standby): %v", errUpdate)
		}

		stReenabled := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stReenabled == nil || stReenabled.availabilityRecoveredSeq < primaryQuotaSeq || stReenabled.quotaResetSeq != 0 ||
			!stReenabled.Quota.Exceeded || stReenabled.Quota.Reason != "quota" {
			t.Fatalf("unexpected re-enabled standby state: %+v (primaryQuotaSeq=%d)", stReenabled, primaryQuotaSeq)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	})

	t.Run("manager/reporter non-quota availability watermark does not block sweep", func(t *testing.T) {
		model := "claude-account-group-copy-reporter-avail-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		_ = manager.NextExecutionSeq()
		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Hour)
		primarySnapshot := mustAccountGroupAuth(t, manager, pool.aPrimary).Clone()
		primaryState := existingModelState(primarySnapshot, model)
		if primaryState == nil || primaryState.quotaRecordedSeq == 0 {
			t.Fatalf("expected primary quotaRecordedSeq > 0, got %+v", primaryState)
		}
		primaryQuotaSeq := primaryState.quotaRecordedSeq

		manager.mu.Lock()
		standby := manager.auths[pool.aStandby]
		standby.ModelStates = nil
		standby.Unavailable = false
		standby.Quota = QuotaState{}
		standby.NextRetryAfter = time.Time{}
		standby.Status = StatusActive
		standby.LastError = nil
		standby.StatusMessage = ""
		manager.auths[pool.aPrimary].ModelStates[model].availabilityRecoveredSeq = primaryQuotaSeq + 1
		manager.mu.Unlock()

		manager.coolAccountGroupSiblings(context.Background(), primarySnapshot, model, "", false)
		stAfter := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stAfter == nil || !stAfter.Quota.Exceeded || stAfter.Quota.Reason != "quota" {
			t.Fatalf("expected shared model quota copied despite reporter availabilityRecoveredSeq, got %+v", stAfter)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	})

	t.Run("standalone/sibling non-quota 403 does not block quota copy", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(20 * time.Second)
		t3 := base.Add(30 * time.Second)
		retryAfter := 2 * time.Hour

		for _, tc := range []struct {
			name            string
			credentialScope bool
		}{
			{name: "model scoped", credentialScope: false},
			{name: "credential scoped", credentialScope: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				model := "claude-account-group-copy-403-standalone"
				a := claudeLoginAuth("copy-403-a", accountUUID, base)
				b := claudeLoginAuth("copy-403-b", accountUUID, base.Add(time.Minute))
				a.Metadata["organization_uuid"] = orgUUID
				b.Metadata["organization_uuid"] = orgUUID

				ApplyCredentialFeedback(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})

				ApplyCredentialFeedback(b, Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					StartedAt:       t1.Add(time.Second),
					ObservedAt:      t2,
					Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
				}, t2, CredentialResultPolicy{})

				changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, tc.credentialScope, t2, CredentialResultPolicy{})
				if len(changed) != 1 || changed[0] != b {
					t.Fatalf("ApplyAccountGroupQuotaCooldown changed = %v, want [b]", changed)
				}
				if tc.credentialScope {
					if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" {
						t.Fatalf("expected credential_quota copied onto b despite 403, got %+v", b.Quota)
					}
					if !b.nonAuthCredentialRetryAfter.After(t1) && !b.nonQuotaCooldownUntil.After(t1) {
						t.Fatalf("expected b non-quota 403 cooldown preserved, got %+v", b)
					}
				} else {
					stB := existingModelState(b, model)
					if stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
						t.Fatalf("expected model quota copied onto b despite 403, got %+v", stB)
					}
					if !stB.nonQuotaCooldownUntil.After(t1) || stB.NonQuota == nil || stB.NonQuota.Error == nil || stB.NonQuota.Error.StatusCode() != http.StatusForbidden {
						t.Fatalf("expected b model 403 provenance preserved, got %+v", stB)
					}
				}

				// Verified quota release at t3 advances QuotaResetAt / QuotaResetFenceAt and rejects older 429s from t1.
				_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1.Add(5 * time.Second),
					ObservedAt:        t3,
				}, t3, CredentialResultPolicy{})
				if len(released) != 1 || released[0] != b {
					t.Fatalf("released = %v, want [b]", released)
				}

				older := claudeLoginAuth("copy-403-old", accountUUID, base)
				older.Metadata["organization_uuid"] = orgUUID
				if tc.credentialScope {
					older.Status = StatusError
					older.Unavailable = true
					older.NextRetryAfter = t1.Add(retryAfter)
					older.CredentialObservedAt = t1
					older.QuotaObservedAt = t1
					older.Quota = QuotaState{
						Exceeded:      true,
						Reason:        "credential_quota",
						NextRecoverAt: t1.Add(retryAfter),
					}
				} else {
					older.ModelStates = map[string]*ModelState{
						model: {
							Status:          StatusError,
							Unavailable:     true,
							NextRetryAfter:  t1.Add(retryAfter),
							LastObservedAt:  t1,
							QuotaObservedAt: t1,
							Quota: QuotaState{
								Exceeded:      true,
								Reason:        "quota",
								NextRecoverAt: t1.Add(retryAfter),
							},
						},
					}
				}
				if recooled := ApplyAccountGroupQuotaCooldown(older, []*Auth{b}, model, tc.credentialScope, t3, CredentialResultPolicy{}); len(recooled) != 0 {
					t.Fatalf("older 429 from t1 re-cooled b past t3 reset fence: %v", recooled)
				}
				if tc.credentialScope {
					if b.Quota.Exceeded {
						t.Fatalf("b credential_quota restored by older 429: %+v", b.Quota)
					}
				} else if stB := existingModelState(b, model); stB != nil && stB.Quota.Exceeded {
					t.Fatalf("b model quota restored by older 429: %+v", stB.Quota)
				}
			})
		}
	})
}

func TestClaudeAccountGroupingCredentialQuotaReleasePreservesAuthOnlyRetry(t *testing.T) {
	t.Run("manager/auth-only 403 survives sibling credential_quota release", func(t *testing.T) {
		model := "claude-account-group-auth-only-403-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})
		if got := mustAccountGroupAuth(t, manager, pool.aStandby); len(got.ModelStates) != 0 {
			t.Fatalf("expected no model states on auth-only 403 standby, got %+v", got.ModelStates)
		}

		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		now := time.Now()
		if standby.Quota.Exceeded {
			t.Fatalf("standby retained credential_quota after verify: %+v", standby.Quota)
		}
		if !standby.Unavailable || standby.Status != StatusError {
			t.Fatalf("standby did not preserve auth-only retry status: unavailable=%v status=%v", standby.Unavailable, standby.Status)
		}
		if !standby.NextRetryAfter.After(now.Add(20*time.Minute)) || !standby.NextRetryAfter.Before(now.Add(45*time.Minute)) {
			t.Fatalf("standby NextRetryAfter = %v, want between +20m and +45m from %v", standby.NextRetryAfter, now)
		}
		if standby.LastError == nil || standby.LastError.StatusCode() != http.StatusForbidden {
			t.Fatalf("standby LastError = %+v, want 403", standby.LastError)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
	})

	t.Run("manager/auth-only 401 survives sibling release then clears on refresh", func(t *testing.T) {
		model := "claude-account-group-auth-only-401-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})

		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		now := time.Now()
		if standby.Quota.Exceeded || !standby.Unavailable || !standby.NextRetryAfter.Before(now.Add(45*time.Minute)) {
			t.Fatalf("expected auth-only 401 preserved without 2h quota: quota=%+v unavailable=%v next=%v", standby.Quota, standby.Unavailable, standby.NextRetryAfter)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

		refreshed := standby.Clone()
		refreshed.Metadata["access_token"] = "refreshed-token-" + uuid.NewString()
		refreshed.Metadata["expired"] = now.Add(time.Hour).UTC().Format(time.RFC3339)
		if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), refreshed); errUpdate != nil {
			t.Fatalf("Update(refreshed standby): %v", errUpdate)
		}
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
	})

	t.Run("standalone/auth-only 403 survives sibling credential_quota release", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(20 * time.Second)
		retryAfter := 2 * time.Hour
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		model := "claude-account-group-auth-only-403-standalone"

		a := claudeLoginAuth("auth-only-a", accountUUID, base)
		b := claudeLoginAuth("auth-only-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID

		ApplyCredentialFeedback(b, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Success:    false,
			StartedAt:  t0,
			ObservedAt: t0,
			Error:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		}, t0, CredentialResultPolicy{})

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t0.Add(time.Second),
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, t1, CredentialResultPolicy{})

		_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t1.Add(time.Second),
			ObservedAt:        t2,
		}, t2, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != b {
			t.Fatalf("released = %v, want [b]", released)
		}
		if b.Quota.Exceeded || !b.Unavailable {
			t.Fatalf("expected b quota released with non-quota block preserved: quota=%+v unavailable=%v", b.Quota, b.Unavailable)
		}
		if !b.NextRetryAfter.After(t0.Add(20*time.Minute)) || !b.NextRetryAfter.Before(t0.Add(45*time.Minute)) {
			t.Fatalf("b NextRetryAfter = %v, want between t0+20m and t0+45m", b.NextRetryAfter)
		}
		if b.LastError == nil || b.LastError.StatusCode() != http.StatusForbidden {
			t.Fatalf("b LastError = %+v, want 403", b.LastError)
		}
	})
}

func TestClaudeAccountGroupingModelQuotaOverlaysLongerCloudflareChallenge(t *testing.T) {
	setupChallengeAndShortQuota := func(t *testing.T) (*Manager, accountGroupPool, string) {
		t.Helper()
		model := "claude-account-group-cf-overlay-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		for range 9 {
			manager.MarkResult(context.Background(), Result{
				AuthID:       pool.aStandby,
				Provider:     "claude",
				Model:        model,
				ExecutionSeq: manager.NextExecutionSeq(),
				Success:      false,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			})
		}
		cfBefore := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if cfBefore == nil || !cfBefore.Quota.Exceeded || cfBefore.Quota.Reason != "cloudflare challenge" || !cfBefore.Quota.NextRecoverAt.After(time.Now().Add(3*time.Minute)) {
			t.Fatalf("expected >3m cloudflare challenge cooldown on standby, got %+v", cfBefore)
		}

		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Minute)
		stOverlaid := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stOverlaid == nil || !stOverlaid.Quota.Exceeded || stOverlaid.Quota.Reason != "quota" {
			t.Fatalf("expected shared model quota recorded beneath cloudflare challenge, got %+v", stOverlaid)
		}
		if !stOverlaid.NextRetryAfter.After(time.Now().Add(3 * time.Minute)) {
			t.Fatalf("expected longer cloudflare deadline retained in NextRetryAfter, got %v", stOverlaid.NextRetryAfter)
		}
		if stOverlaid.NonQuota == nil || stOverlaid.NonQuota.Challenge.Reason != "cloudflare challenge" {
			t.Fatalf("expected cloudflare challenge preserved in NonQuota, got %+v", stOverlaid.NonQuota)
		}
		return manager, pool, model
	}

	t.Run("verify on Cloudflare-cooled sibling releases shared quota on primary", func(t *testing.T) {
		manager, pool, model := setupChallengeAndShortQuota(t)
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		if stPrimary := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), model); stPrimary != nil && stPrimary.Quota.Exceeded {
			t.Fatalf("primary retained disproven shared quota after verify on Cloudflare-cooled sibling: %+v", stPrimary)
		}
	})

	t.Run("verify on primary restores sibling Cloudflare challenge", func(t *testing.T) {
		manager, pool, model := setupChallengeAndShortQuota(t)
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)
		stStandby := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stStandby == nil || !stStandby.Quota.Exceeded || stStandby.Quota.Reason != "cloudflare challenge" {
			t.Fatalf("expected sibling cloudflare challenge restored, got %+v", stStandby)
		}
		if !stStandby.NextRetryAfter.After(time.Now().Add(3 * time.Minute)) {
			t.Fatalf("expected >3m cloudflare NextRetryAfter restored, got %v", stStandby.NextRetryAfter)
		}
		if stStandby.StatusMessage != "cloudflare challenge" {
			t.Fatalf("expected StatusMessage cloudflare challenge, got %q", stStandby.StatusMessage)
		}
	})
}

func TestAccountGroupQuotaObservedAtPersistsAcrossCooldownRecords(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	retryAfter := 2 * time.Hour

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "model scoped", credentialScope: false},
		{name: "credential scoped", credentialScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			model := "claude-account-group-persist-quota-obs"
			a := claudeLoginAuth("persist-obs-a", accountUUID, base)
			b := claudeLoginAuth("persist-obs-b", accountUUID, base.Add(time.Minute))
			a.Metadata["organization_uuid"] = orgUUID
			b.Metadata["organization_uuid"] = orgUUID

			ApplyCredentialFeedback(a, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "earlier limit"},
			}, t1, CredentialResultPolicy{})

			// Peer b records non-quota provenance (403) before a newer 429 at t2.
			ApplyCredentialFeedback(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
			}, t1, CredentialResultPolicy{})
			ApplyCredentialFeedback(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t1.Add(time.Second),
				ObservedAt:      t2,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "newer limit"},
			}, t2, CredentialResultPolicy{})

			records := CredentialCooldowns(b, t2, false)
			encoded, errMarshal := json.Marshal(records)
			if errMarshal != nil {
				t.Fatalf("json.Marshal(records): %v", errMarshal)
			}
			var decoded []CooldownStateRecord
			if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
				t.Fatalf("json.Unmarshal(records): %v", errUnmarshal)
			}

			restoredB := claudeLoginAuth("persist-obs-b", accountUUID, base.Add(time.Minute))
			restoredB.Metadata["organization_uuid"] = orgUUID
			RestoreCredentialCooldowns(restoredB, decoded, t2, false)

			if tc.credentialScope {
				if !restoredB.QuotaObservedAt.Equal(t2) {
					t.Fatalf("restoredB.QuotaObservedAt = %v, want %v", restoredB.QuotaObservedAt, t2)
				}
				if !restoredB.nonQuotaCooldownUntil.After(t2) {
					t.Fatalf("expected nonQuotaCooldownUntil preserved on restoredB: %+v", restoredB)
				}
			} else {
				stB := existingModelState(restoredB, model)
				if stB == nil || !stB.QuotaObservedAt.Equal(t2) {
					t.Fatalf("restoredB model QuotaObservedAt = %+v, want %v", stB, t2)
				}
				if stB.NonQuota == nil || stB.NonQuota.Error == nil || stB.NonQuota.Error.StatusCode() != http.StatusForbidden {
					t.Fatalf("expected NonQuota 403 provenance preserved on restoredB: %+v", stB)
				}
			}

			// A verify on a started before b's newer 429 at t2 must not release restoredB's quota.
			_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{restoredB}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t1.Add(5 * time.Second),
				ObservedAt:        t3,
			}, t3, CredentialResultPolicy{})
			if len(released) != 0 {
				t.Fatalf("earlier verify released restoredB newer quota: %v", released)
			}
			if tc.credentialScope {
				if !restoredB.Quota.Exceeded {
					t.Fatalf("restoredB lost newer credential_quota after restore round-trip: %+v", restoredB.Quota)
				}
			} else if stB := existingModelState(restoredB, model); stB == nil || !stB.Quota.Exceeded {
				t.Fatalf("restoredB lost newer model quota after restore round-trip: %+v", stB)
			}
		})
	}
}

func TestAccountGroupCopiedQuotaPreservesOutOfOrderPerLogin401(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	retryAfter := 2 * time.Hour

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "model scoped", credentialScope: false},
		{name: "credential scoped", credentialScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			model := "claude-account-group-ooo-401"
			a := claudeLoginAuth("ooo-401-a", accountUUID, base)
			b := claudeLoginAuth("ooo-401-b", accountUUID, base.Add(time.Minute))
			a.Metadata["organization_uuid"] = orgUUID
			b.Metadata["organization_uuid"] = orgUUID

			_, cooled := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t1,
				ObservedAt:      t2,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
			}, t2, CredentialResultPolicy{})
			if len(cooled) != 1 || cooled[0] != b {
				t.Fatalf("cooled = %v, want [b]", cooled)
			}
			if tc.credentialScope {
				if !b.QuotaObservedAt.Equal(t2) || !b.CredentialObservedAt.IsZero() {
					t.Fatalf("b.QuotaObservedAt=%v b.CredentialObservedAt=%v, want %v and zero", b.QuotaObservedAt, b.CredentialObservedAt, t2)
				}
			} else {
				stB := existingModelState(b, model)
				if stB == nil || !stB.QuotaObservedAt.Equal(t2) || !stB.LastObservedAt.IsZero() {
					t.Fatalf("b model QuotaObservedAt/LastObservedAt = %+v, want QuotaObservedAt=%v and zero LastObservedAt", stB, t2)
				}
			}

			// Pre-429 in-flight success on b must remain rejected as stale.
			staleSuccess := Result{
				AuthID:            b.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t0,
				ObservedAt:        t3,
			}
			if !(CredentialResultPolicy{}).FeedbackStale(b, staleSuccess, nil) {
				t.Fatalf("expected pre-429 success on b to be stale")
			}
			if _, staleReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, staleSuccess, t3, CredentialResultPolicy{}); len(staleReleased) != 0 {
				t.Fatalf("stale success released peers: %v", staleReleased)
			}

			// Out-of-order pending 401 on b from t1 < t2 must not be discarded.
			pending401 := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
			}
			if (CredentialResultPolicy{}).FeedbackStale(b, pending401, nil) {
				t.Fatalf("out-of-order 401 on b was discarded by copied quota timestamp")
			}
			ApplyCredentialResultToAccountGroup(b, []*Auth{a}, pending401, t1, CredentialResultPolicy{})

			// Shared quota release at t3 clears the 2h quota while preserving b's independent 30m 401.
			_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t2.Add(time.Second),
				ObservedAt:        t3,
			}, t3, CredentialResultPolicy{})
			if len(released) != 1 || released[0] != b {
				t.Fatalf("released = %v, want [b]", released)
			}
			if tc.credentialScope {
				if b.Quota.Exceeded || !b.Unavailable {
					t.Fatalf("expected b quota cleared with 401 preserved: quota=%+v unavailable=%v", b.Quota, b.Unavailable)
				}
				if !b.NextRetryAfter.After(t1.Add(20*time.Minute)) || !b.NextRetryAfter.Before(t2.Add(45*time.Minute)) {
					t.Fatalf("b NextRetryAfter = %v, want independent 30m 401 window", b.NextRetryAfter)
				}
			} else {
				stB := existingModelState(b, model)
				if stB == nil || stB.Quota.Exceeded || !stB.Unavailable {
					t.Fatalf("expected b model quota cleared with 401 preserved: %+v", stB)
				}
				if !stB.NextRetryAfter.After(t1.Add(20*time.Minute)) || !stB.NextRetryAfter.Before(t2.Add(45*time.Minute)) {
					t.Fatalf("b model NextRetryAfter = %v, want independent 30m 401 window", stB.NextRetryAfter)
				}
			}
		})
	}
}

func TestManagerMarkResultForwardsVerificationTimestampsToSiblingReleases(t *testing.T) {
	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("newer sibling 429 preserved", func(t *testing.T) {
				model := "claude-account-group-mgr-ts-keep-" + uuid.NewString()
				manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
				base := time.Now().UTC().Add(-time.Minute)
				t1 := base
				t2 := base.Add(10 * time.Second)
				t3 := base.Add(20 * time.Second)
				t4 := base.Add(30 * time.Second)
				olderRetry := 2 * time.Hour
				newerRecover := time.Now().UTC().Add(3 * time.Hour)

				manager.MarkResult(context.Background(), Result{
					AuthID:          pool.aPrimary,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &olderRetry,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				})

				// Simulate a newer 429 recorded on aStandby at t3 whose sibling sweep to aPrimary is delayed.
				manager.mu.Lock()
				standby := manager.auths[pool.aStandby]
				if tc.credentialScope {
					standby.Unavailable = true
					standby.Status = StatusError
					standby.NextRetryAfter = newerRecover
					standby.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: newerRecover}
					standby.QuotaObservedAt = t3
				} else {
					st := ensureModelState(standby, model)
					st.Unavailable = true
					st.Status = StatusError
					st.NextRetryAfter = newerRecover
					st.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: newerRecover}
					st.QuotaObservedAt = t3
				}
				manager.mu.Unlock()

				manager.MarkResult(context.Background(), Result{
					AuthID:            pool.aPrimary,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t2,
					ObservedAt:        t4,
				})

				primary := mustAccountGroupAuth(t, manager, pool.aPrimary)
				afterStandby := mustAccountGroupAuth(t, manager, pool.aStandby)
				minRecover := time.Now().UTC().Add(2*time.Hour + 30*time.Minute)
				if tc.credentialScope {
					// The verification started before the standby's 429, so the shared quota still blocks the primary.
					if !primary.Quota.Exceeded || !primary.Quota.NextRecoverAt.After(minRecover) || !primary.QuotaResetAt.IsZero() {
						t.Fatalf("primary quota=%+v QuotaResetAt=%v, want the newer shared quota without a reset fence", primary.Quota, primary.QuotaResetAt)
					}
					if !afterStandby.Quota.Exceeded || !afterStandby.Quota.NextRecoverAt.After(minRecover) {
						t.Fatalf("standby lost newer credential quota: %+v", afterStandby.Quota)
					}
					if !afterStandby.QuotaResetAt.IsZero() {
						t.Fatalf("standby QuotaResetAt advanced to %v, want zero", afterStandby.QuotaResetAt)
					}
				} else {
					stPrimary := existingModelState(primary, model)
					if stPrimary == nil || !stPrimary.Quota.Exceeded || !stPrimary.Quota.NextRecoverAt.After(minRecover) || !stPrimary.QuotaResetFenceAt.IsZero() {
						t.Fatalf("primary model state = %+v, want the newer shared quota without a reset fence", stPrimary)
					}
					stStandby := existingModelState(afterStandby, model)
					if stStandby == nil || !stStandby.Quota.Exceeded || !stStandby.Quota.NextRecoverAt.After(minRecover) {
						t.Fatalf("standby lost newer model quota: %+v", stStandby)
					}
					if !stStandby.QuotaResetFenceAt.IsZero() {
						t.Fatalf("standby QuotaResetFenceAt advanced to %v, want zero", stStandby.QuotaResetFenceAt)
					}
				}
			})

			t.Run("older sibling 429 released with reset fence", func(t *testing.T) {
				model := "claude-account-group-mgr-ts-rel-" + uuid.NewString()
				manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
				base := time.Now().UTC().Add(-time.Minute)
				t1 := base
				t2 := base.Add(10 * time.Second)
				t4 := base.Add(30 * time.Second)
				olderRetry := 2 * time.Hour

				manager.MarkResult(context.Background(), Result{
					AuthID:          pool.aPrimary,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &olderRetry,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				})

				copiedStandby := mustAccountGroupAuth(t, manager, pool.aStandby)
				if tc.credentialScope {
					if !copiedStandby.QuotaObservedAt.Equal(t1) {
						t.Fatalf("standby QuotaObservedAt=%v, want %v", copiedStandby.QuotaObservedAt, t1)
					}
				} else if st := existingModelState(copiedStandby, model); st == nil || !st.QuotaObservedAt.Equal(t1) {
					t.Fatalf("standby model state = %+v, want QuotaObservedAt=%v", st, t1)
				}

				manager.MarkResult(context.Background(), Result{
					AuthID:            pool.aPrimary,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t2,
					ObservedAt:        t4,
				})

				afterStandby := mustAccountGroupAuth(t, manager, pool.aStandby)
				if tc.credentialScope {
					if afterStandby.Quota.Exceeded || !afterStandby.QuotaResetAt.Equal(t2) {
						t.Fatalf("standby quota=%+v QuotaResetAt=%v, want cleared with reset at %v", afterStandby.Quota, afterStandby.QuotaResetAt, t2)
					}
				} else {
					stStandby := existingModelState(afterStandby, model)
					if stStandby == nil || stStandby.Quota.Exceeded || !stStandby.QuotaResetFenceAt.Equal(t2) {
						t.Fatalf("standby model state = %+v, want cleared with QuotaResetFenceAt=%v", stStandby, t2)
					}
				}
			})
		})
	}
}

func TestCoolAccountGroupSiblingsRejectsTimestampSupersededSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "claude-account-group-ts-superseded-" + uuid.NewString()
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
			base := time.Now().UTC().Add(-time.Minute)
			t1 := base
			t2 := base.Add(10 * time.Second)
			t3 := base.Add(20 * time.Second)
			retryAfter2h := 2 * time.Hour
			retryAfter5m := 5 * time.Minute

			manager.MarkResult(context.Background(), Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter2h,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
			})
			staleSnap := mustAccountGroupAuth(t, manager, pool.aPrimary).Clone()

			manager.MarkResult(context.Background(), Result{
				AuthID:            pool.aPrimary,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t1.Add(time.Second),
				ObservedAt:        t2,
			})

			manager.MarkResult(context.Background(), Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter5m,
				ObservedAt:      t3,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
			})

			// Simulate a standby without prior reset fences so only liveReporter timestamp revalidation blocks staleSnap.
			manager.mu.Lock()
			standby := manager.auths[pool.aStandby]
			standby.Quota = QuotaState{}
			standby.QuotaObservedAt = time.Time{}
			standby.QuotaResetAt = time.Time{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			standby.NextRetryAfter = time.Time{}
			manager.mu.Unlock()

			manager.coolAccountGroupSiblings(context.Background(), staleSnap, model, "", tc.credentialScope)

			afterStandby := mustAccountGroupAuth(t, manager, pool.aStandby)
			if tc.credentialScope {
				if afterStandby.Quota.Exceeded {
					t.Fatalf("superseded timestamp snapshot re-cooled standby credential quota: %+v", afterStandby.Quota)
				}
			} else if st := existingModelState(afterStandby, model); st != nil && st.Quota.Exceeded {
				t.Fatalf("superseded timestamp snapshot re-cooled standby model quota: %+v", st)
			}
		})
	}
}

func TestAccountGroupModelQuotaPreservesAuthOnlyRetry(t *testing.T) {
	t.Run("model quota copy preserves auth-only 403 across models", func(t *testing.T) {
		modelA := "claude-account-group-authonly-403-a-" + uuid.NewString()
		modelB := "claude-account-group-authonly-403-b-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelA, modelB)
		now := time.Now()

		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		initial := mustAccountGroupAuth(t, manager, pool.aStandby)
		if len(initial.ModelStates) != 0 || !initial.nonQuotaCooldownUntil.After(now.Add(20*time.Minute)) {
			t.Fatalf("expected auth-only 403 without model states, got modelStates=%d nonQuotaUntil=%v", len(initial.ModelStates), initial.nonQuotaCooldownUntil)
		}

		markAccountGroupQuota(manager, pool.aPrimary, false, modelA, 5*time.Minute)

		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		minRetry := now.Add(20 * time.Minute)
		if !standby.Unavailable || !standby.NextRetryAfter.After(minRetry) ||
			!standby.credentialRetryAfter.After(minRetry) ||
			!standby.nonAuthCredentialRetryAfter.After(minRetry) ||
			standby.nonAuthCredentialLastError == nil ||
			standby.nonAuthCredentialLastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("auth-only 403 lost during model quota copy: unavailable=%v next=%v credRetry=%v nonAuthRetry=%v nonAuthErr=%+v",
				standby.Unavailable, standby.NextRetryAfter, standby.credentialRetryAfter, standby.nonAuthCredentialRetryAfter, standby.nonAuthCredentialLastError)
		}
		if blocked, _, next := isAuthBlockedForModel(standby, modelB, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelB blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
		if blocked, _, next := isAuthBlockedForModel(standby, modelA, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelA blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
		if blocked, _, _ := isAuthBlockedForModel(standby, modelA, now.Add(6*time.Minute)); !blocked {
			t.Fatalf("modelA unblocked after 5m shared quota despite 30m auth-only 403")
		}
		refreshed := standby.Clone()
		reconcileAuthGrantCooldownAfterRefresh(refreshed, refreshed.Clone(), true, now)
		if !refreshed.credentialRetryAfter.After(minRetry) {
			t.Fatalf("refresh reconciliation dropped auth-only 403: credRetry=%v", refreshed.credentialRetryAfter)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:   pool.aPrimary,
			Provider: "claude",
			Model:    modelA,
			Success:  true,
		})
		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if blocked, _, next := isAuthBlockedForModel(afterRelease, modelA, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelA after release blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
		if blocked, _, next := isAuthBlockedForModel(afterRelease, modelB, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelB after release blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
	})

	t.Run("model quota release fence preserves auth-only 403 across models", func(t *testing.T) {
		modelA := "claude-account-group-authonly-fence-a-" + uuid.NewString()
		modelB := "claude-account-group-authonly-fence-b-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelA, modelB)
		now := time.Now()

		markAccountGroupQuota(manager, pool.aPrimary, false, modelA, 5*time.Minute)

		manager.mu.Lock()
		standby := manager.auths[pool.aStandby]
		standby.ModelStates = nil
		standby.Quota = QuotaState{}
		standby.Unavailable = false
		standby.Status = StatusActive
		standby.NextRetryAfter = time.Time{}
		standby.LastError = nil
		standby.StatusMessage = ""
		standby.credentialRetryAfter = time.Time{}
		standby.nonQuotaCooldownUntil = time.Time{}
		standby.nonAuthCredentialRetryAfter = time.Time{}
		standby.nonAuthCredentialLastError = nil
		standby.authCredentialRebindUntil = time.Time{}
		standby.nonAuthCredentialRebindUntil = time.Time{}
		manager.mu.Unlock()

		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:     pool.aPrimary,
			Provider:   "claude",
			Model:      modelA,
			Success:    true,
			ObservedAt: time.Now().UTC(),
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		minRetry := now.Add(20 * time.Minute)
		if blocked, _, next := isAuthBlockedForModel(afterRelease, modelA, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelA after fence blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
		if blocked, _, next := isAuthBlockedForModel(afterRelease, modelB, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelB after fence blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
	})

	t.Run("model quota copy preserves refresh-clearable auth-only 401 provenance", func(t *testing.T) {
		modelA := "claude-account-group-authonly-401-a-" + uuid.NewString()
		modelB := "claude-account-group-authonly-401-b-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelA, modelB)
		now := time.Now()

		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})

		markAccountGroupQuota(manager, pool.aPrimary, false, modelA, 5*time.Minute)

		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		minRetry := now.Add(20 * time.Minute)
		if !standby.credentialRetryAfter.After(minRetry) ||
			!standby.authCredentialRebindUntil.After(minRetry) ||
			!standby.nonAuthCredentialRetryAfter.IsZero() {
			t.Fatalf("auth-only 401 provenance lost: credRetry=%v authRebind=%v nonAuthRetry=%v",
				standby.credentialRetryAfter, standby.authCredentialRebindUntil, standby.nonAuthCredentialRetryAfter)
		}
		if blocked, _, next := isAuthBlockedForModel(standby, modelB, now); !blocked || !next.After(minRetry) {
			t.Fatalf("modelB blocked=%v next=%v, want blocked past %v", blocked, next, minRetry)
		}
		refreshed := standby.Clone()
		reconcileAuthGrantCooldownAfterRefresh(refreshed, refreshed.Clone(), true, now)
		if !refreshed.credentialRetryAfter.IsZero() {
			t.Fatalf("refresh reconciliation did not clear auth-only 401 credRetry=%v", refreshed.credentialRetryAfter)
		}
		if st := existingModelState(refreshed, modelA); st == nil || !st.Quota.Exceeded || !st.Quota.NextRecoverAt.After(now) {
			t.Fatalf("refresh reconciliation lost modelA quota: %+v", st)
		}
	})
}

func TestApplyAccountGroupQuotaReleaseVerificationTimestamps(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t1 := base
	t2 := base.Add(10 * time.Second)
	t3 := base.Add(20 * time.Second)
	t4 := base.Add(30 * time.Second)
	olderRetry := 2 * time.Hour
	newerRetry := 3 * time.Hour

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("preserves newer sibling 429 started before observation", func(t *testing.T) {
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				model := "claude-account-group-release-ts-keep"
				a := claudeLoginAuth("rel-ts-keep-a", accountUUID, base)
				b := claudeLoginAuth("rel-ts-keep-b", accountUUID, base.Add(time.Minute))
				a.Metadata["organization_uuid"] = orgUUID
				b.Metadata["organization_uuid"] = orgUUID

				ApplyCredentialFeedback(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &olderRetry,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})
				ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, tc.credentialScope, t1, CredentialResultPolicy{})

				ApplyCredentialFeedback(b, Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &newerRetry,
					ObservedAt:      t3,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t3, CredentialResultPolicy{})

				ApplyCredentialFeedback(a, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t2,
					ObservedAt:        t4,
				}, t4, CredentialResultPolicy{})

				changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b}, model, tc.credentialScope, 0, t4, t2, t4, CredentialResultPolicy{})
				if len(changed) != 0 {
					t.Fatalf("changed = %v, want empty when verify started before sibling 429", changed)
				}
				if tc.credentialScope {
					if !b.Quota.Exceeded || !b.Quota.NextRecoverAt.After(t3.Add(2*time.Hour+30*time.Minute)) {
						t.Fatalf("b lost newer credential quota: %+v", b.Quota)
					}
					if !b.QuotaResetAt.IsZero() {
						t.Fatalf("b.QuotaResetAt = %v, want zero", b.QuotaResetAt)
					}
				} else {
					stB := existingModelState(b, model)
					if stB == nil || !stB.Quota.Exceeded || !stB.Quota.NextRecoverAt.After(t3.Add(2*time.Hour+30*time.Minute)) {
						t.Fatalf("b lost newer model quota: %+v", stB)
					}
					if !stB.QuotaResetFenceAt.IsZero() {
						t.Fatalf("b QuotaResetFenceAt = %v, want zero", stB.QuotaResetFenceAt)
					}
				}
			})

			t.Run("releases older sibling 429 with reset fence", func(t *testing.T) {
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				model := "claude-account-group-release-ts-rel"
				a := claudeLoginAuth("rel-ts-rel-a", accountUUID, base)
				b := claudeLoginAuth("rel-ts-rel-b", accountUUID, base.Add(time.Minute))
				a.Metadata["organization_uuid"] = orgUUID
				b.Metadata["organization_uuid"] = orgUUID

				ApplyCredentialFeedback(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &olderRetry,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t1, CredentialResultPolicy{})
				ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, tc.credentialScope, t1, CredentialResultPolicy{})

				ApplyCredentialFeedback(a, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t2,
					ObservedAt:        t4,
				}, t4, CredentialResultPolicy{})

				changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b}, model, tc.credentialScope, 0, t4, t2, t4, CredentialResultPolicy{})
				if len(changed) != 1 || changed[0] != b {
					t.Fatalf("changed = %v, want [b]", changed)
				}
				if tc.credentialScope {
					if b.Quota.Exceeded || !b.QuotaResetAt.Equal(t2) {
						t.Fatalf("b quota=%+v QuotaResetAt=%v, want cleared with reset at %v", b.Quota, b.QuotaResetAt, t2)
					}
				} else {
					stB := existingModelState(b, model)
					if stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) {
						t.Fatalf("b model state = %+v, want cleared with QuotaResetFenceAt=%v", stB, t2)
					}
				}
			})
		})
	}
}

func TestClaudeAccountGroupingRemovalPreservesAccountLocalFailover(t *testing.T) {
	t.Run("manager explicit session", func(t *testing.T) {
		affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnAny,
		})
		defer affinity.Stop()
		manager, pool := newAccountGroupManager(t, affinity)
		newOpts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.DerivedSessionIDMetadataKey: "remove-owner-session",
			}}
		}

		first, _, errFirst := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
		if errFirst != nil || first.ID != pool.aPrimary {
			t.Fatalf("initial pick = (%v, %v), want %q", first, errFirst, pool.aPrimary)
		}
		for _, id := range []string{pool.bPrimary, pool.bStandby} {
			updated := mustAccountGroupAuth(t, manager, id)
			updated.Attributes = map[string]string{"priority": "10"}
			if _, errUpdate := manager.Update(WithSkipPersist(context.Background()), updated); errUpdate != nil {
				t.Fatalf("Update(%s): %v", id, errUpdate)
			}
		}

		manager.Remove(context.Background(), pool.aPrimary)

		next, _, errNext := manager.pickNext(context.Background(), "claude", accountGroupTestModel, newOpts(), nil)
		if errNext != nil || next.ID != pool.aStandby {
			t.Fatalf("pick after Remove(aPrimary) = (%v, %v), want sibling %q", next, errNext, pool.aStandby)
		}
	})

	t.Run("manager re-register clears removed group tombstone", func(t *testing.T) {
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{})

		manager.Remove(context.Background(), pool.aPrimary)

		manager.mu.RLock()
		tombstone := manager.removedAuthGroups[pool.aPrimary]
		manager.mu.RUnlock()
		if tombstone == "" {
			t.Fatalf("expected removedAuthGroups tombstone for %q after Remove", pool.aPrimary)
		}

		newAccountUUID := uuid.NewString()
		reRegistered := claudeLoginAuth(pool.aPrimary, newAccountUUID, time.Now())
		if _, errReg := manager.Register(WithSkipPersist(context.Background()), reRegistered); errReg != nil {
			t.Fatalf("Register(%s): %v", pool.aPrimary, errReg)
		}

		manager.mu.RLock()
		afterTombstone := manager.removedAuthGroups[pool.aPrimary]
		manager.mu.RUnlock()
		if afterTombstone != "" {
			t.Fatalf("removedAuthGroups[%q] = %q after Register, want empty", pool.aPrimary, afterTombstone)
		}

		lookup := manager.withAccountGroupLookup(context.Background()).Value(accountGroupLookupKey{}).(func(string) string)
		wantGroup := accountGroupKey(reRegistered)
		if gotGroup := lookup(pool.aPrimary); gotGroup != wantGroup {
			t.Fatalf("lookup(%q) = %q, want %q", pool.aPrimary, gotGroup, wantGroup)
		}
	})

	t.Run("standalone selector without manager", func(t *testing.T) {
		affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnAny,
		})
		defer affinity.Stop()

		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		accountA := uuid.NewString()
		aPrimary := claudeLoginAuth("standalone-a-primary", accountA, base)
		aStandby := claudeLoginAuth("standalone-a-standby", accountA, base.Add(time.Hour))
		bPrimary := claudeLoginAuth("standalone-b-primary", uuid.NewString(), base)
		bPrimary.Attributes = map[string]string{"priority": "10"}
		newOpts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.DerivedSessionIDMetadataKey: "standalone-remove-owner-session",
			}}
		}

		first, errFirst := affinity.Pick(context.Background(), "claude", accountGroupTestModel, newOpts(), []*Auth{aPrimary, aStandby})
		if errFirst != nil || first == nil || first.ID != aPrimary.ID {
			t.Fatalf("initial Pick = (%v, %v), want %q", first, errFirst, aPrimary.ID)
		}

		affinity.InvalidateAuth(aPrimary.ID)

		next, errNext := affinity.Pick(context.Background(), "claude", accountGroupTestModel, newOpts(), []*Auth{aStandby, bPrimary})
		if errNext != nil || next == nil || next.ID != aStandby.ID {
			t.Fatalf("Pick after InvalidateAuth = (%v, %v), want sibling %q", next, errNext, aStandby.ID)
		}
	})
}

func TestAccountGroupSharedQuotaPreservesSiblingModelExecutionClock(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	retryAfter5m := 5 * time.Minute

	newMembers := func(accountUUID, orgUUID string) (*Auth, *Auth, *Auth) {
		sharedA := claudeLoginAuth("exec-clock-a", accountUUID, base)
		sharedB := claudeLoginAuth("exec-clock-b", accountUUID, base.Add(time.Minute))
		localB := claudeLoginAuth("exec-clock-b", accountUUID, base.Add(time.Minute))
		for _, auth := range []*Auth{sharedA, sharedB, localB} {
			auth.Metadata["organization_uuid"] = orgUUID
		}
		return sharedA, sharedB, localB
	}

	t.Run("merge local 403 before shared quota release", func(t *testing.T) {
		model := "claude-account-group-exec-clock-before"
		sharedA, sharedB, localB := newMembers(uuid.NewString(), uuid.NewString())

		ApplyCredentialFeedback(localB, Result{
			AuthID:     localB.ID,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			ObservedAt: t1,
			Error:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		}, t1, CredentialResultPolicy{})

		ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
			AuthID:     sharedA.ID,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			RetryAfter: &retryAfter5m,
			ObservedAt: t2,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
		}, t2, CredentialResultPolicy{})

		stCopied := existingModelState(sharedB, model)
		if stCopied == nil || !stCopied.UpdatedAt.IsZero() || !stCopied.AccountEventAt.Equal(t2) {
			t.Fatalf("copied state = %+v, want zero UpdatedAt and AccountEventAt=%v", stCopied, t2)
		}

		if changed := MergeCredentialModelFeedback(sharedB, localB, t2, false, false); !changed {
			t.Fatalf("expected local 403 from %v to merge onto sharedB", t1)
		}
		stMerged := existingModelState(sharedB, model)
		if stMerged == nil || !stMerged.UpdatedAt.Equal(t1) || stMerged.LastError == nil ||
			stMerged.LastError.HTTPStatus != http.StatusForbidden || !stMerged.Quota.Exceeded ||
			!stMerged.NextRetryAfter.After(t1.Add(20*time.Minute)) {
			t.Fatalf("merged state = %+v, want 403 with active quota and UpdatedAt=%v", stMerged, t1)
		}

		ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
			AuthID:     sharedA.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t2.Add(time.Second),
			ObservedAt: t3,
		}, t3, CredentialResultPolicy{})

		stReleased := existingModelState(sharedB, model)
		if stReleased == nil || stReleased.Quota.Exceeded || !stReleased.Unavailable ||
			stReleased.LastError == nil || stReleased.LastError.HTTPStatus != http.StatusForbidden ||
			!stReleased.NextRetryAfter.After(t1.Add(20*time.Minute)) ||
			!stReleased.UpdatedAt.Equal(t1) || !stReleased.AccountEventAt.Equal(t3) {
			t.Fatalf("released state = %+v, want 403 preserved with UpdatedAt=%v AccountEventAt=%v", stReleased, t1, t3)
		}
	})

	t.Run("merge local 403 after shared quota release", func(t *testing.T) {
		model := "claude-account-group-exec-clock-after"
		sharedA, sharedB, localB := newMembers(uuid.NewString(), uuid.NewString())

		ApplyCredentialFeedback(localB, Result{
			AuthID:     localB.ID,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			ObservedAt: t1,
			Error:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		}, t1, CredentialResultPolicy{})

		ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
			AuthID:     sharedA.ID,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			RetryAfter: &retryAfter5m,
			ObservedAt: t2,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
		}, t2, CredentialResultPolicy{})

		ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
			AuthID:     sharedA.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t2.Add(time.Second),
			ObservedAt: t3,
		}, t3, CredentialResultPolicy{})

		stReleased := existingModelState(sharedB, model)
		if stReleased == nil || !stReleased.UpdatedAt.IsZero() || !stReleased.AccountEventAt.Equal(t3) {
			t.Fatalf("released state = %+v, want zero UpdatedAt and AccountEventAt=%v", stReleased, t3)
		}

		if changed := MergeCredentialModelFeedback(sharedB, localB, t3, false, false); !changed {
			t.Fatalf("expected local 403 from %v to merge after shared release", t1)
		}
		stMerged := existingModelState(sharedB, model)
		if stMerged == nil || !stMerged.Unavailable || stMerged.LastError == nil ||
			stMerged.LastError.HTTPStatus != http.StatusForbidden ||
			!stMerged.NextRetryAfter.After(t1.Add(20*time.Minute)) ||
			!stMerged.UpdatedAt.Equal(t1) {
			t.Fatalf("merged state after release = %+v, want 403 preserved with UpdatedAt=%v", stMerged, t1)
		}
	})
}

func TestAccountGroupOverlappingPinnedVerificationAllowsLaterDispatchedQuota429(t *testing.T) {
	retryAfter := 2 * time.Hour
	policy := CredentialResultPolicy{}

	assertFence := func(t *testing.T, label string, a, b *Auth, model string, credentialScope bool, want time.Time) {
		t.Helper()
		if credentialScope {
			if a.Quota.Exceeded || b.Quota.Exceeded || !a.QuotaResetAt.Equal(want) || !b.QuotaResetAt.Equal(want) {
				t.Fatalf("%s credential state = (a:%+v reset=%v, b:%+v reset=%v), want cleared with reset=%v", label, a.Quota, a.QuotaResetAt, b.Quota, b.QuotaResetAt, want)
			}
			return
		}
		stA := existingModelState(a, model)
		stB := existingModelState(b, model)
		if stA == nil || stA.Quota.Exceeded || !stA.QuotaResetFenceAt.Equal(want) ||
			stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(want) {
			t.Fatalf("%s model state = (a:%+v, b:%+v), want cleared with QuotaResetFenceAt=%v", label, stA, stB, want)
		}
	}

	assertCooled := func(t *testing.T, label string, a, b *Auth, model string, credentialScope bool) {
		t.Helper()
		if credentialScope {
			if !a.Quota.Exceeded || !b.Quota.Exceeded {
				t.Fatalf("%s expected overlapping 429 to cool both logins: a=%+v b=%+v", label, a.Quota, b.Quota)
			}
			return
		}
		stA := existingModelState(a, model)
		stB := existingModelState(b, model)
		if stA == nil || !stA.Quota.Exceeded || stB == nil || !stB.Quota.Exceeded {
			t.Fatalf("%s expected overlapping 429 to cool both logins: a=%+v b=%+v", label, stA, stB)
		}
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scoped", credentialScope: true},
		{name: "model scoped", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("standalone", func(t *testing.T) {
				base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
				t0 := base
				t1 := base.Add(10 * time.Second)
				t2 := base.Add(20 * time.Second)
				t3 := base.Add(30 * time.Second)
				t4 := base.Add(40 * time.Second)
				accountUUID := uuid.NewString()
				orgUUID := uuid.NewString()
				model := "claude-account-group-overlap-verify-standalone"
				a := claudeLoginAuth("overlap-a", accountUUID, base)
				b := claudeLoginAuth("overlap-b", accountUUID, base.Add(time.Minute))
				a.Metadata["organization_uuid"] = orgUUID
				b.Metadata["organization_uuid"] = orgUUID

				ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					ObservedAt:      t0,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				}, t0, policy)

				ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1,
					ObservedAt:        t3,
				}, t3, policy)

				assertFence(t, "standalone", a, b, model, tc.credentialScope, t1)

				stalePreVerify := Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0.Add(time.Second),
					ObservedAt:      t4,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-verify 429"},
				}
				if !policy.FeedbackStale(b, stalePreVerify, nil) {
					t.Fatalf("expected pre-verify 429 starting before t1 to be stale")
				}

				overlapping429 := Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t2,
					ObservedAt:      t4,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "overlapping 429"},
				}
				if policy.FeedbackStale(b, overlapping429, nil) {
					t.Fatalf("overlapping 429 dispatched at t2 > t1 was rejected as stale")
				}
				_, changed := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, overlapping429, t4, policy)
				if len(changed) != 1 || changed[0] != a {
					t.Fatalf("overlapping 429 changed = %v, want [a]", changed)
				}
				assertCooled(t, "standalone", a, b, model, tc.credentialScope)
			})

			t.Run("manager", func(t *testing.T) {
				model := "claude-account-group-overlap-verify-mgr-" + uuid.NewString()
				manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
				base := time.Now().UTC().Add(-time.Minute)
				t0 := base
				t1 := base.Add(10 * time.Second)
				t2 := base.Add(20 * time.Second)
				t3 := base.Add(30 * time.Second)
				t4 := base.Add(40 * time.Second)

				manager.MarkResult(context.Background(), Result{
					AuthID:          pool.aPrimary,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					ObservedAt:      t0,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
				})

				manager.MarkResult(context.Background(), Result{
					AuthID:            pool.aPrimary,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t1,
					ObservedAt:        t3,
				})

				afterA := mustAccountGroupAuth(t, manager, pool.aPrimary)
				afterB := mustAccountGroupAuth(t, manager, pool.aStandby)
				assertFence(t, "manager", afterA, afterB, model, tc.credentialScope, t1)

				stalePreVerify := Result{
					AuthID:          pool.aStandby,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t0.Add(time.Second),
					ObservedAt:      t4,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-verify 429"},
				}
				if !policy.FeedbackStale(afterB, stalePreVerify, nil) {
					t.Fatalf("expected pre-verify 429 starting before t1 to be stale")
				}

				overlapping429 := Result{
					AuthID:          pool.aStandby,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryAfter,
					StartedAt:       t2,
					ObservedAt:      t4,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "overlapping 429"},
				}
				if policy.FeedbackStale(afterB, overlapping429, nil) {
					t.Fatalf("overlapping 429 dispatched at t2 > t1 was rejected as stale")
				}
				manager.MarkResult(context.Background(), overlapping429)
				assertCooled(t, "manager", mustAccountGroupAuth(t, manager, pool.aPrimary), mustAccountGroupAuth(t, manager, pool.aStandby), model, tc.credentialScope)
			})
		})
	}
}

func TestAccountGroupSharedRecoveryFenceSurvivesCooldownRecordRoundTrip(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	wantFence := t2.Add(5 * time.Second)
	retryAfter := 2 * time.Hour
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "model scoped", credentialScope: false},
		{name: "credential scoped", credentialScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			model := "claude-account-group-persist-recovery-fence"
			a := claudeLoginAuth("persist-fence-a", accountUUID, base)
			b := claudeLoginAuth("persist-fence-b", accountUUID, base.Add(time.Minute))
			a.Metadata["organization_uuid"] = orgUUID
			b.Metadata["organization_uuid"] = orgUUID

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
			}, t1, policy)

			ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				StartedAt:       t1.Add(2 * time.Second),
				ObservedAt:      t2,
				Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
			}, t2, policy)

			_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         wantFence,
				ObservedAt:        t3,
			}, t3, policy)
			if len(released) != 1 || released[0] != b {
				t.Fatalf("released = %v, want [b]", released)
			}

			records := CredentialCooldowns(b, t3, false)
			encoded, errMarshal := json.Marshal(records)
			if errMarshal != nil {
				t.Fatalf("json.Marshal(records): %v", errMarshal)
			}
			var decoded []CooldownStateRecord
			if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
				t.Fatalf("json.Unmarshal(records): %v", errUnmarshal)
			}
			if tc.credentialScope {
				found := false
				for _, rec := range decoded {
					if rec.Model == "" && rec.QuotaResetAt.Equal(wantFence) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("decoded auth records missing QuotaResetAt=%v: %+v", wantFence, decoded)
				}
			} else {
				found := false
				for _, rec := range decoded {
					if rec.Model == model && rec.QuotaResetFenceAt.Equal(wantFence) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("decoded model records missing QuotaResetFenceAt=%v: %+v", wantFence, decoded)
				}
			}

			preVerify429 := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t1.Add(time.Second),
				ObservedAt:      t4,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-verify 429"},
			}
			postVerify429 := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t2.Add(10 * time.Second),
				ObservedAt:      t4,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify 429"},
			}

			projectedB := claudeLoginAuth(b.ID, accountUUID, base.Add(time.Minute))
			projectedB.Metadata["organization_uuid"] = orgUUID
			if !policy.FeedbackStale(projectedB, preVerify429, decoded) {
				t.Fatalf("projectedB FeedbackStale(preVerify429) = false, want true")
			}
			if policy.FeedbackStale(projectedB, postVerify429, decoded) {
				t.Fatalf("projectedB FeedbackStale(postVerify429) = true, want false")
			}

			restoredB := claudeLoginAuth(b.ID, accountUUID, base.Add(time.Minute))
			restoredB.Metadata["organization_uuid"] = orgUUID
			RestoreCredentialCooldowns(restoredB, decoded, t3, false)
			if tc.credentialScope {
				if restoredB.Quota.Exceeded || !restoredB.Unavailable || !restoredB.NextRetryAfter.After(t3) || !restoredB.QuotaResetAt.Equal(wantFence) {
					t.Fatalf("restoredB credential state = (quota=%+v unavailable=%v next=%v reset=%v), want 403 preserved with QuotaResetAt=%v", restoredB.Quota, restoredB.Unavailable, restoredB.NextRetryAfter, restoredB.QuotaResetAt, wantFence)
				}
			} else {
				stB := existingModelState(restoredB, model)
				if stB == nil || stB.Quota.Exceeded || !stB.Unavailable || !stB.NextRetryAfter.After(t3) || !stB.QuotaResetFenceAt.Equal(wantFence) {
					t.Fatalf("restoredB model state = %+v, want 403 preserved with QuotaResetFenceAt=%v", stB, wantFence)
				}
			}

			if !policy.FeedbackStale(restoredB, preVerify429, nil) {
				t.Fatalf("restoredB FeedbackStale(preVerify429) = false, want true")
			}
			if _, changed := ApplyCredentialResultToAccountGroup(restoredB, []*Auth{a}, preVerify429, t4, policy); len(changed) != 0 {
				t.Fatalf("preVerify429 after restore propagated: %v", changed)
			}
			if tc.credentialScope {
				if restoredB.Quota.Exceeded || a.Quota.Exceeded {
					t.Fatalf("preVerify429 re-cooled credential quota after restore: restoredB=%+v a=%+v", restoredB.Quota, a.Quota)
				}
			} else {
				if stB := existingModelState(restoredB, model); stB != nil && stB.Quota.Exceeded {
					t.Fatalf("preVerify429 re-cooled restoredB model quota: %+v", stB.Quota)
				}
				if stA := existingModelState(a, model); stA != nil && stA.Quota.Exceeded {
					t.Fatalf("preVerify429 re-cooled a model quota: %+v", stA.Quota)
				}
			}

			if policy.FeedbackStale(restoredB, postVerify429, nil) {
				t.Fatalf("restoredB FeedbackStale(postVerify429) = true, want false")
			}
			if _, changed := ApplyCredentialResultToAccountGroup(restoredB, []*Auth{a}, postVerify429, t4, policy); len(changed) != 1 || changed[0] != a {
				t.Fatalf("postVerify429 after restore changed = %v, want [a]", changed)
			}
			if tc.credentialScope {
				if !restoredB.Quota.Exceeded || !a.Quota.Exceeded {
					t.Fatalf("postVerify429 did not re-cool credential quota: restoredB=%+v a=%+v", restoredB.Quota, a.Quota)
				}
			} else {
				stB := existingModelState(restoredB, model)
				stA := existingModelState(a, model)
				if stB == nil || !stB.Quota.Exceeded || stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("postVerify429 did not re-cool model quota: restoredB=%+v a=%+v", stB, stA)
				}
			}
		})
	}

	t.Run("manager persists fence update on surviving 403", func(t *testing.T) {
		model := "claude-account-group-mgr-persist-fence-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		store := &recordingCooldownStateStore{}
		manager.SetCooldownStateStore(store)

		mgrBase := time.Now().UTC().Add(-time.Minute)
		mt0 := mgrBase
		mt1 := mgrBase.Add(10 * time.Second)
		mt2 := mgrBase.Add(20 * time.Second)
		mt3 := mgrBase.Add(30 * time.Second)

		manager.MarkResult(context.Background(), Result{
			AuthID:     pool.aPrimary,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			RetryAfter: &retryAfter,
			ObservedAt: mt0,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:     pool.aStandby,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			StartedAt:  mt0.Add(2 * time.Second),
			ObservedAt: mt1,
			Error:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:     pool.aPrimary,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  mt2,
			ObservedAt: mt3,
		})

		saved := store.savedRecords()
		var standbyRec *CooldownStateRecord
		for i := range saved {
			if saved[i].AuthID == pool.aStandby && saved[i].Model == model {
				standbyRec = &saved[i]
				break
			}
		}
		if standbyRec == nil || standbyRec.Quota.Exceeded || !standbyRec.QuotaResetFenceAt.Equal(mt2) ||
			standbyRec.LastError == nil || standbyRec.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("saved standby record = %+v, want surviving 403 with QuotaResetFenceAt=%v", standbyRec, mt2)
		}

		withoutFence := CloneCredentialCooldowns([]CooldownStateRecord{*standbyRec})
		withoutFence[0].QuotaResetFenceAt = time.Time{}
		withFence := CloneCredentialCooldowns([]CooldownStateRecord{*standbyRec})
		if cooldownStateRecordsEqual(withoutFence, withFence) {
			t.Fatal("cooldownStateRecordsEqual ignored QuotaResetFenceAt change")
		}
		if !EqualCredentialCooldowns(withoutFence, withFence) {
			t.Fatal("EqualCredentialCooldowns treated QuotaResetFenceAt-only change as scheduling change")
		}

		authWithoutReset := CloneCredentialCooldowns([]CooldownStateRecord{{AuthID: pool.aStandby, Status: "cooling", NextRetryAfter: mt3.Add(time.Hour)}})
		authWithReset := CloneCredentialCooldowns(authWithoutReset)
		authWithReset[0].QuotaResetAt = mt2
		if cooldownStateRecordsEqual(authWithoutReset, authWithReset) {
			t.Fatal("cooldownStateRecordsEqual ignored QuotaResetAt change")
		}
		if !EqualCredentialCooldowns(authWithoutReset, authWithReset) {
			t.Fatal("EqualCredentialCooldowns treated QuotaResetAt-only change as scheduling change")
		}
	})
}

func TestAccountGroupManagerPersistsObservationOnlySharedModelQuotaUpdates(t *testing.T) {
	model := "claude-account-group-obs-only-" + uuid.NewString()
	otherModel := "claude-account-group-obs-other-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model, otherModel)
	store := &recordingCooldownStateStore{}
	manager.SetCooldownStateStore(store)

	base := time.Now().UTC().Add(-time.Minute)
	t1 := base
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	retry2h := 2 * time.Hour
	retry30m := 30 * time.Minute

	manager.MarkResult(context.Background(), Result{
		AuthID:     pool.aStandby,
		Provider:   "claude",
		Model:      otherModel,
		Success:    true,
		ObservedAt: base.Add(-time.Second),
	})

	manager.MarkResult(context.Background(), Result{
		AuthID:     pool.aPrimary,
		Provider:   "claude",
		Model:      model,
		Success:    false,
		RetryAfter: &retry2h,
		ObservedAt: t1,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit reached"},
	})

	manager.MarkResult(context.Background(), Result{
		AuthID:     pool.aPrimary,
		Provider:   "claude",
		Model:      model,
		Success:    false,
		RetryAfter: &retry30m,
		ObservedAt: t2,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "refreshed limit"},
	})

	saved := store.savedRecords()
	encoded, errMarshal := json.Marshal(saved)
	if errMarshal != nil {
		t.Fatalf("json.Marshal(saved): %v", errMarshal)
	}
	var decoded []CooldownStateRecord
	if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(saved): %v", errUnmarshal)
	}
	var standbyModelRec *CooldownStateRecord
	var standbyDecoded []CooldownStateRecord
	for i := range decoded {
		if decoded[i].AuthID != pool.aStandby {
			continue
		}
		standbyDecoded = append(standbyDecoded, decoded[i])
		if decoded[i].Model == model {
			standbyModelRec = &decoded[i]
		}
	}
	if standbyModelRec == nil || !standbyModelRec.QuotaObservedAt.Equal(t2) {
		t.Fatalf("saved standby model record = %+v, want QuotaObservedAt=%v", standbyModelRec, t2)
	}

	primary := mustAccountGroupAuth(t, manager, pool.aPrimary).Clone()
	accountUUID, _ := primary.Metadata["account_uuid"].(string)
	restoredB := claudeLoginAuth(pool.aStandby, accountUUID, base)
	if orgUUID, ok := primary.Metadata["organization_uuid"]; ok {
		restoredB.Metadata["organization_uuid"] = orgUUID
	}
	RestoreCredentialCooldowns(restoredB, standbyDecoded, t2, false)

	_, released := ApplyCredentialResultToAccountGroup(primary, []*Auth{restoredB}, Result{
		AuthID:     primary.ID,
		Provider:   "claude",
		Model:      model,
		Success:    true,
		StartedAt:  t1.Add(5 * time.Second),
		ObservedAt: t3,
	}, t3, CredentialResultPolicy{})
	if len(released) != 0 {
		t.Fatalf("pre-observation verify released restoredB: %v", released)
	}
	if stB := existingModelState(restoredB, model); stB == nil || !stB.Quota.Exceeded {
		t.Fatalf("restoredB lost model quota after pre-observation verify: %+v", stB)
	}

	obsBefore := CloneCredentialCooldowns([]CooldownStateRecord{*standbyModelRec})
	obsBefore[0].QuotaObservedAt = t1
	obsAfter := CloneCredentialCooldowns([]CooldownStateRecord{*standbyModelRec})
	if cooldownStateRecordsEqual(obsBefore, obsAfter) {
		t.Fatal("cooldownStateRecordsEqual ignored QuotaObservedAt change")
	}
	if !EqualCredentialCooldowns(obsBefore, obsAfter) {
		t.Fatal("EqualCredentialCooldowns treated QuotaObservedAt-only change as scheduling change")
	}

	shadowBefore := CloneCredentialCooldowns([]CooldownStateRecord{{
		AuthID:           pool.aStandby,
		Model:            model,
		Status:           "cooling",
		NextRetryAfter:   t3.Add(time.Hour),
		IndependentState: &ModelState{Status: StatusError, Unavailable: true, QuotaObservedAt: t1},
	}})
	shadowAfter := CloneCredentialCooldowns(shadowBefore)
	shadowAfter[0].IndependentState.QuotaObservedAt = t2
	if cooldownStateRecordsEqual(shadowBefore, shadowAfter) {
		t.Fatal("cooldownStateRecordsEqual ignored IndependentState.QuotaObservedAt change")
	}
	if !EqualCredentialCooldowns(shadowBefore, shadowAfter) {
		t.Fatal("EqualCredentialCooldowns treated IndependentState.QuotaObservedAt-only change as scheduling change")
	}
}

func TestAccountGroupAuthOnlyQuotaCoolingAndInheritance(t *testing.T) {
	retry2h := 2 * time.Hour
	policy := CredentialResultPolicy{}

	t.Run("manager MarkResult model-less 429", func(t *testing.T) {
		model := "claude-account-group-auth-only-429-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		base := time.Now().UTC().Add(-time.Minute)
		t1 := base
		t2 := base.Add(20 * time.Second)

		manager.MarkResult(context.Background(), Result{
			AuthID:     pool.aStandby,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			ObservedAt: base.Add(-time.Second),
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           "",
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		})

		primary := mustAccountGroupAuth(t, manager, pool.aPrimary)
		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !primary.Quota.Exceeded || primary.Quota.Reason != "credential_quota" ||
			!standby.Quota.Exceeded || standby.Quota.Reason != "credential_quota" {
			t.Fatalf("expected credential_quota on both logins: primary=%+v standby=%+v", primary.Quota, standby.Quota)
		}
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, true)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, true)

		picked, _, errPick := manager.pickNext(context.Background(), "claude", model, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked == nil || picked.ID == pool.aPrimary || picked.ID == pool.aStandby {
			t.Fatalf("pickNext = (%v, %v), want account other than A", picked, errPick)
		}

		accountUUID, _ := primary.Metadata["account_uuid"].(string)
		thirdID := pool.aPrimary + "-3"
		third := claudeLoginAuth(thirdID, accountUUID, base.Add(2*time.Minute))
		if orgUUID, ok := primary.Metadata["organization_uuid"]; ok {
			third.Metadata["organization_uuid"] = orgUUID
		}
		registry.GetGlobalRegistry().RegisterClient(thirdID, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(thirdID) })
		if _, errReg := manager.Register(WithSkipPersist(context.Background()), third); errReg != nil {
			t.Fatalf("Register(third): %v", errReg)
		}
		registeredThird := mustAccountGroupAuth(t, manager, thirdID)
		if !registeredThird.Quota.Exceeded || registeredThird.Quota.Reason != "credential_quota" {
			t.Fatalf("newly registered third login did not inherit credential_quota: %+v", registeredThird.Quota)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t1.Add(time.Second),
			ObservedAt:        t2,
		})
		for _, id := range []string{pool.aPrimary, pool.aStandby, thirdID} {
			if got := mustAccountGroupAuth(t, manager, id); got.Quota.Exceeded {
				t.Fatalf("login %s stayed quota-cooled after OperatorVerify: %+v", id, got.Quota)
			}
		}
	})

	t.Run("standalone ApplyCredentialResultToAccountGroup model-less 429", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(30 * time.Second)
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth("auth-only-a", accountUUID, base)
		b := claudeLoginAuth("auth-only-b", accountUUID, base.Add(time.Minute))
		c := claudeLoginAuth("auth-only-c", accountUUID, base.Add(2*time.Minute))
		for _, auth := range []*Auth{a, b, c} {
			auth.Metadata["organization_uuid"] = orgUUID
		}

		credScope, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           "",
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, t1, policy)
		if !credScope || len(changed) != 1 || changed[0] != b {
			t.Fatalf("ApplyCredentialResultToAccountGroup = (%v, %v), want (true, [b])", credScope, changed)
		}
		if !a.Quota.Exceeded || a.Quota.Reason != "credential_quota" || !a.QuotaObservedAt.Equal(t1) ||
			!b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !b.QuotaObservedAt.Equal(t1) {
			t.Fatalf("unexpected quotas: a=(%+v obs=%v) b=(%+v obs=%v)", a.Quota, a.QuotaObservedAt, b.Quota, b.QuotaObservedAt)
		}

		if !InheritAccountGroupQuotaCooldowns(c, []*Auth{a}, t1, policy) || !c.Quota.Exceeded || c.Quota.Reason != "credential_quota" {
			t.Fatalf("c did not inherit credential_quota: %+v", c.Quota)
		}

		_, released := ApplyCredentialResultToAccountGroup(a, []*Auth{b, c}, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             accountGroupTestModel,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t1.Add(time.Second),
			ObservedAt:        t2,
		}, t2, policy)
		if len(released) != 2 || a.Quota.Exceeded || b.Quota.Exceeded || c.Quota.Exceeded {
			t.Fatalf("OperatorVerify did not release all logins: released=%v a=%+v b=%+v c=%+v", released, a.Quota, b.Quota, c.Quota)
		}
	})

	t.Run("legacy auth-only quota vs aggregated model quota", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t1 := base.Add(10 * time.Second)
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		model := "claude-account-group-agg-vs-auth-only"

		a := claudeLoginAuth("legacy-auth-a", accountUUID, base)
		b := claudeLoginAuth("legacy-auth-b", accountUUID, base.Add(time.Minute))
		c := claudeLoginAuth("legacy-auth-c", accountUUID, base.Add(2*time.Minute))
		for _, auth := range []*Auth{a, b, c} {
			auth.Metadata["organization_uuid"] = orgUUID
		}
		a.Status = StatusError
		a.Unavailable = true
		a.NextRetryAfter = t1.Add(retry2h)
		a.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: t1.Add(retry2h)}

		if cooled := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, "", false, t1, policy); len(cooled) != 1 || cooled[0] != b {
			t.Fatalf("legacy auth-only cooldown = %v, want [b]", cooled)
		}
		if b.Quota.Reason != "credential_quota" || !b.Quota.Exceeded {
			t.Fatalf("b did not receive credential_quota from legacy auth-only quota: %+v", b.Quota)
		}
		if !InheritAccountGroupQuotaCooldowns(c, []*Auth{a}, t1, policy) || c.Quota.Reason != "credential_quota" {
			t.Fatalf("c did not inherit credential_quota from legacy auth-only quota: %+v", c.Quota)
		}

		a2 := claudeLoginAuth("agg-model-a", accountUUID, base)
		b2 := claudeLoginAuth("agg-model-b", accountUUID, base.Add(time.Minute))
		c2 := claudeLoginAuth("agg-model-c", accountUUID, base.Add(2*time.Minute))
		for _, auth := range []*Auth{a2, b2, c2} {
			auth.Metadata["organization_uuid"] = orgUUID
		}
		ApplyCredentialFeedback(a2, Result{
			AuthID:          a2.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, policy)
		if !a2.Quota.Exceeded || a2.Quota.Reason != "quota" || len(a2.ModelStates) != 1 {
			t.Fatalf("expected aggregated model quota on a2, got quota=%+v models=%d", a2.Quota, len(a2.ModelStates))
		}
		if cooled := ApplyAccountGroupQuotaCooldown(a2, []*Auth{b2}, "", false, t1, policy); len(cooled) != 0 || b2.Quota.Exceeded {
			t.Fatalf("aggregated model quota promoted to credential scope: cooled=%v b2=%+v", cooled, b2.Quota)
		}
		if !InheritAccountGroupQuotaCooldowns(c2, []*Auth{a2}, t1, policy) {
			t.Fatalf("c2 did not inherit model quota from a2")
		}
		if c2.Quota.Reason == "credential_quota" {
			t.Fatalf("c2 promoted aggregated model quota to credential_quota: %+v", c2.Quota)
		}
		if stC2 := existingModelState(c2, model); stC2 == nil || !stC2.Quota.Exceeded || stC2.Quota.Reason != "quota" {
			t.Fatalf("c2 missing model quota for %s: %+v", model, stC2)
		}
	})
}

func TestAccountGroupMergeWrappedLocalFeedbackPreservesCopiedModelQuota(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	t5 := base.Add(50 * time.Second)
	retry1h := time.Hour
	retry2h := 2 * time.Hour
	model := "claude-account-group-merge-wrapped-quota"
	policy := CredentialResultPolicy{}

	accountUUID := uuid.NewString()
	orgUUID := uuid.NewString()
	sharedA := claudeLoginAuth("merge-wrap-a", accountUUID, base)
	sharedB := claudeLoginAuth("merge-wrap-b", accountUUID, base.Add(time.Minute))
	localB := claudeLoginAuth("merge-wrap-b", accountUUID, base.Add(time.Minute))
	for _, auth := range []*Auth{sharedA, sharedB, localB} {
		auth.Metadata["organization_uuid"] = orgUUID
	}

	ApplyCredentialFeedback(localB, Result{
		AuthID:     localB.ID,
		Provider:   "claude",
		Model:      model,
		Success:    false,
		ObservedAt: t1,
		Error:      &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
	}, t1, policy)

	ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
		AuthID:          sharedA.ID,
		Provider:        "claude",
		Model:           model,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retry1h,
		ObservedAt:      t2,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
	}, t2, policy)

	ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
		AuthID:          sharedA.ID,
		Provider:        "claude",
		Model:           model,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retry2h,
		ObservedAt:      t3,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
	}, t3, policy)

	if changed := MergeCredentialModelFeedback(sharedB, localB, t3, false, false); !changed {
		t.Fatal("expected local 403 feedback to merge into wrapped sharedB")
	}

	wantModelRecover := t3.Add(retry2h)
	dst := existingModelState(sharedB, model)
	if dst == nil || dst.Quota.Reason != "credential_quota" || !dst.NextRetryAfter.Equal(wantModelRecover) {
		t.Fatalf("wrapped state after merge = %+v, want credential_quota with NextRetryAfter=%v", dst, wantModelRecover)
	}
	shadow := dst.credentialQuotaShadow
	if shadow == nil || !shadow.Quota.Exceeded || shadow.Quota.Reason != "quota" || !shadow.Quota.NextRecoverAt.Equal(wantModelRecover) || !shadow.QuotaObservedAt.Equal(t3) {
		t.Fatalf("shadow lost copied 2h model quota after merge: %+v", shadow)
	}
	if !shadow.nonQuotaCooldownUntil.After(t1.Add(20*time.Minute)) || shadow.NonQuota == nil || shadow.NonQuota.Error == nil || shadow.NonQuota.Error.StatusCode() != http.StatusForbidden {
		t.Fatalf("shadow lost local 403 provenance after merge: %+v", shadow)
	}

	checkAfterCred := t3.Add(90 * time.Minute)
	if blocked, _, until := ModelAvailability(sharedB, model, checkAfterCred); !blocked || !until.Equal(wantModelRecover) {
		t.Fatalf("ModelAvailability at +90m = (blocked=%v, until=%v), want (true, %v)", blocked, until, wantModelRecover)
	}

	ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
		AuthID:            sharedA.ID,
		Provider:          "claude",
		Model:             model,
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
		StartedAt:         t3.Add(time.Second),
		ObservedAt:        t4,
	}, t4, policy)
	dst = existingModelState(sharedB, model)
	if dst == nil || !dst.Quota.Exceeded || dst.Quota.Reason != "quota" || !dst.NextRetryAfter.Equal(wantModelRecover) {
		t.Fatalf("sharedB lost 2h model quota after credential verify release: %+v", dst)
	}

	ApplyCredentialResultToAccountGroup(sharedA, []*Auth{sharedB}, Result{
		AuthID:     sharedA.ID,
		Provider:   "claude",
		Model:      model,
		Success:    true,
		StartedAt:  t4.Add(time.Second),
		ObservedAt: t5,
	}, t5, policy)
	dst = existingModelState(sharedB, model)
	if dst == nil || dst.Quota.Exceeded || !dst.Unavailable || dst.LastError == nil || dst.LastError.HTTPStatus != http.StatusForbidden || !dst.NextRetryAfter.Before(t3.Add(45*time.Minute)) {
		t.Fatalf("sharedB did not reinstate local 403 after model quota release: %+v", dst)
	}
}

func TestAccountGroupModelQuotaSurvivesLaterCloudflareChallenge(t *testing.T) {
	setup := func(t *testing.T) (*Manager, accountGroupPool, string) {
		t.Helper()
		model := "claude-account-group-quota-then-cf-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		markAccountGroupQuota(manager, pool.aPrimary, false, model, time.Minute)
		for range 3 {
			manager.MarkResult(context.Background(), Result{
				AuthID:       pool.aStandby,
				Provider:     "claude",
				Model:        model,
				ExecutionSeq: manager.NextExecutionSeq(),
				Success:      false,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			})
		}
		stStandby := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stStandby == nil || !stStandby.Quota.Exceeded || stStandby.Quota.Reason != "quota" {
			t.Fatalf("expected shared model quota retained after cloudflare challenge, got %+v", stStandby)
		}
		if stStandby.NonQuota == nil || stStandby.NonQuota.Challenge.Reason != "cloudflare challenge" {
			t.Fatalf("expected cloudflare challenge preserved in NonQuota.Challenge, got %+v", stStandby.NonQuota)
		}
		if !stStandby.NonQuota.Challenge.NextRecoverAt.After(time.Now()) {
			t.Fatalf("expected a live cloudflare challenge deadline beneath the shared quota, got %v", stStandby.NonQuota.Challenge.NextRecoverAt)
		}
		return manager, pool, model
	}

	t.Run("verify on sibling releases shared quota on primary", func(t *testing.T) {
		manager, pool, model := setup(t)
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		if primary := mustAccountGroupAuth(t, manager, pool.aPrimary); primary.Quota.Exceeded {
			t.Fatalf("primary model quota not released after sibling verify: %+v", primary.Quota)
		}
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		assertAccountGroupBlocked(t, manager, pool.aStandby, model, false)
	})

	t.Run("verify on primary preserves sibling cloudflare challenge", func(t *testing.T) {
		manager, pool, model := setup(t)
		wantDeadline := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model).NonQuota.Challenge.NextRecoverAt
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})
		assertAccountGroupBlocked(t, manager, pool.aPrimary, model, false)
		stStandby := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), model)
		if stStandby == nil || !stStandby.Quota.Exceeded || stStandby.Quota.Reason != "cloudflare challenge" || stStandby.StatusMessage != "cloudflare challenge" {
			t.Fatalf("expected sibling cloudflare challenge restored after primary verify, got %+v", stStandby)
		}
		if !stStandby.NextRetryAfter.Equal(wantDeadline) {
			t.Fatalf("standby retry deadline = %v, want the challenge deadline %v", stStandby.NextRetryAfter, wantDeadline)
		}
	})

	t.Run("credential quota survives later auth-level cloudflare challenge", func(t *testing.T) {
		model := "claude-account-group-cred-quota-then-cf-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        "",
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
		})
		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !standby.Quota.Exceeded || standby.Quota.Reason != "credential_quota" || !standby.nonQuotaCooldownUntil.After(time.Now()) {
			t.Fatalf("expected credential_quota and active nonQuotaCooldownUntil on standby, got quota=%+v nonQuota=%v", standby.Quota, standby.nonQuotaCooldownUntil)
		}
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
		if primary := mustAccountGroupAuth(t, manager, pool.aPrimary); primary.Quota.Exceeded {
			t.Fatalf("primary credential_quota not released after OperatorVerify on standby: %+v", primary.Quota)
		}
	})
}

func TestAccountGroupPromotesLegacyAuthQuotaBeforeModelState(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	retry5m := 5 * time.Minute
	retry2h := 2 * time.Hour
	modelA := "claude-account-group-legacy-promote-a"
	modelB := "claude-account-group-legacy-promote-b"
	policy := CredentialResultPolicy{}

	newLegacyPair := func(prefix string) (*Auth, *Auth) {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth(prefix+"-a", accountUUID, base)
		b := claudeLoginAuth(prefix+"-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID
		b.Status = StatusError
		b.Unavailable = true
		b.NextRetryAfter = t1.Add(retry2h)
		b.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: t1.Add(retry2h)}
		b.QuotaObservedAt = t1
		return a, b
	}

	t.Run("copied sibling model quota promotes legacy auth quota", func(t *testing.T) {
		a, b := newLegacyPair("legacy-copy")
		_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           modelA,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry5m,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, policy)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("changed peers = %v, want [b]", changed)
		}
		if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !b.Quota.NextRecoverAt.Equal(t1.Add(retry2h)) {
			t.Fatalf("b quota not promoted to credential_quota until %v: %+v", t1.Add(retry2h), b.Quota)
		}
		if !hasActiveAuthQuotaCooldown(b, t1) {
			t.Fatalf("expected hasActiveAuthQuotaCooldown(b, t1) to remain true after materializing model state")
		}
		stB := existingModelState(b, modelA)
		if stB == nil || !stB.credentialQuotaPropagated || stB.Quota.Reason != "credential_quota" {
			t.Fatalf("expected wrapped credential_quota model state on b, got %+v", stB)
		}
		if stB.credentialQuotaShadow == nil || stB.credentialQuotaShadow.Quota.Reason != "quota" || !stB.credentialQuotaShadow.Quota.NextRecoverAt.Equal(t1.Add(retry5m)) {
			t.Fatalf("expected 5m model quota in credentialQuotaShadow, got %+v", stB.credentialQuotaShadow)
		}
		if blocked, _, next := isAuthBlockedForModel(b, modelB, t1); !blocked || !next.Equal(t1.Add(retry2h)) {
			t.Fatalf("modelB at t1 blocked=%v next=%v, want blocked until %v", blocked, next, t1.Add(retry2h))
		}
		at10m := t1.Add(10 * time.Minute)
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(b, model, at10m); !blocked || !next.Equal(t1.Add(retry2h)) {
				t.Fatalf("%s at +10m blocked=%v next=%v, want blocked until %v", model, blocked, next, t1.Add(retry2h))
			}
		}

		ApplyAccountGroupQuotaRelease(a, []*Auth{b}, "", true, 0, t2, t1.Add(time.Second), t2, policy)
		if b.Quota.Reason == "credential_quota" {
			t.Fatalf("b kept credential_quota after account verify: %+v", b.Quota)
		}
		if blocked, _, _ := isAuthBlockedForModel(b, modelB, t2); blocked {
			t.Fatalf("modelB stayed blocked after account verify")
		}
		if blocked, _, next := isAuthBlockedForModel(b, modelA, t2); !blocked || !next.Equal(t1.Add(retry5m)) {
			t.Fatalf("modelA after account verify blocked=%v next=%v, want blocked until %v", blocked, next, t1.Add(retry5m))
		}
	})

	t.Run("model release fence promotes legacy auth quota", func(t *testing.T) {
		a, b := newLegacyPair("legacy-release")
		ApplyAccountGroupQuotaRelease(a, []*Auth{b}, modelA, false, 0, t2, t1.Add(time.Second), t2, policy)
		if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !b.Quota.NextRecoverAt.Equal(t1.Add(retry2h)) {
			t.Fatalf("b quota not promoted to credential_quota until %v: %+v", t1.Add(retry2h), b.Quota)
		}
		if !hasActiveAuthQuotaCooldown(b, t2) {
			t.Fatalf("expected hasActiveAuthQuotaCooldown(b, t2) to remain true after release fence")
		}
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(b, model, t2); !blocked || !next.Equal(t1.Add(retry2h)) {
				t.Fatalf("%s at t2 blocked=%v next=%v, want blocked until %v", model, blocked, next, t1.Add(retry2h))
			}
		}
		stB := existingModelState(b, modelA)
		if stB == nil || !stB.QuotaResetFenceAt.Equal(t1.Add(time.Second)) {
			t.Fatalf("expected QuotaResetFenceAt=%v on b/%s, got %+v", t1.Add(time.Second), modelA, stB)
		}
	})
}

func TestAccountGroupSiblingQuotaReleaseRetainsAuthOnly401Provenance(t *testing.T) {
	t.Run("auth-only 401 after inherited credential quota clears on refresh", func(t *testing.T) {
		model := "claude-account-group-quota-release-401-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		now := time.Now()
		minRetry := now.Add(20 * time.Minute)

		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})

		beforeRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if beforeRelease.Quota.Reason != "credential_quota" || !beforeRelease.nonQuotaCooldownUntil.After(minRetry) ||
			beforeRelease.LastError == nil || beforeRelease.LastError.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("unexpected standby state before quota release: quota=%+v nonQuota=%v lastErr=%+v",
				beforeRelease.Quota, beforeRelease.nonQuotaCooldownUntil, beforeRelease.LastError)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterRelease.Quota.Exceeded || !afterRelease.Unavailable ||
			!afterRelease.NextRetryAfter.After(minRetry) ||
			!afterRelease.nonQuotaCooldownUntil.After(minRetry) ||
			afterRelease.LastError == nil || afterRelease.LastError.HTTPStatus != http.StatusUnauthorized ||
			!afterRelease.authCredentialRebindUntil.After(minRetry) {
			t.Fatalf("auth-only 401 provenance lost on sibling quota release: quota=%+v unavailable=%v next=%v nonQuota=%v authRebind=%v lastErr=%+v",
				afterRelease.Quota, afterRelease.Unavailable, afterRelease.NextRetryAfter,
				afterRelease.nonQuotaCooldownUntil, afterRelease.authCredentialRebindUntil, afterRelease.LastError)
		}

		refreshed := afterRelease.Clone()
		if !reconcileAuthGrantCooldownAfterRefresh(refreshed, afterRelease, true, now) {
			t.Fatalf("expected reconcileAuthGrantCooldownAfterRefresh to clear auth-only 401")
		}
		if refreshed.Unavailable || !refreshed.NextRetryAfter.IsZero() ||
			!refreshed.nonQuotaCooldownUntil.IsZero() || !refreshed.authCredentialRebindUntil.IsZero() {
			t.Fatalf("expected 30m auth-only 401 block cleared after refresh: unavailable=%v next=%v nonQuota=%v authRebind=%v",
				refreshed.Unavailable, refreshed.NextRetryAfter, refreshed.nonQuotaCooldownUntil, refreshed.authCredentialRebindUntil)
		}
		if blocked, _, next := isAuthBlockedForModel(refreshed, model, now); blocked {
			t.Fatalf("expected standby unblocked after refresh, got blocked until %v", next)
		}
	})

	t.Run("auth-only 403 after inherited credential quota survives refresh", func(t *testing.T) {
		model := "claude-account-group-quota-release-403-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		now := time.Now()
		minRetry := now.Add(20 * time.Minute)

		markAccountGroupQuota(manager, pool.aPrimary, true, model, 2*time.Hour)
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterRelease.LastError == nil || afterRelease.LastError.HTTPStatus != http.StatusForbidden ||
			!afterRelease.authCredentialRebindUntil.IsZero() ||
			!afterRelease.nonQuotaCooldownUntil.After(minRetry) {
			t.Fatalf("unexpected standby state after quota release for 403: nonQuota=%v authRebind=%v lastErr=%+v",
				afterRelease.nonQuotaCooldownUntil, afterRelease.authCredentialRebindUntil, afterRelease.LastError)
		}

		refreshed := afterRelease.Clone()
		if reconcileAuthGrantCooldownAfterRefresh(refreshed, afterRelease, true, now) {
			t.Fatalf("expected reconcileAuthGrantCooldownAfterRefresh to preserve auth-only 403")
		}
		if !refreshed.Unavailable || !refreshed.NextRetryAfter.After(minRetry) {
			t.Fatalf("expected auth-only 403 block to survive refresh: unavailable=%v next=%v",
				refreshed.Unavailable, refreshed.NextRetryAfter)
		}
	})
}

func TestAccountGroupCredentialScopedQuotaRespectsModelRecoveryFence(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	retry2h := 2 * time.Hour
	modelA := "claude-account-group-cred-fence-a"
	modelB := "claude-account-group-cred-fence-b"
	policy := CredentialResultPolicy{}

	accountUUID := uuid.NewString()
	orgUUID := uuid.NewString()
	a := claudeLoginAuth("cred-fence-a", accountUUID, base)
	b := claudeLoginAuth("cred-fence-b", accountUUID, base.Add(time.Minute))
	a.Metadata["organization_uuid"] = orgUUID
	b.Metadata["organization_uuid"] = orgUUID

	ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
		AuthID:          a.ID,
		Provider:        "claude",
		Model:           modelA,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retry2h,
		ObservedAt:      t1,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
	}, t1, policy)

	ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
		AuthID:     a.ID,
		Provider:   "claude",
		Model:      modelA,
		Success:    true,
		StartedAt:  t2,
		ObservedAt: t3,
	}, t3, policy)

	stB := existingModelState(b, modelA)
	if stB == nil || !stB.QuotaResetFenceAt.Equal(t2) {
		t.Fatalf("expected QuotaResetFenceAt=%v on b/%s, got %+v", t2, modelA, stB)
	}

	lateCred429 := Result{
		AuthID:          b.ID,
		Provider:        "claude",
		Model:           modelA,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retry2h,
		StartedAt:       t1,
		ObservedAt:      t4,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late cred limit"},
	}
	if !policy.FeedbackStale(b, lateCred429, nil) {
		t.Fatalf("expected late credential-scoped 429 for %s to be stale against QuotaResetFenceAt=%v", modelA, t2)
	}
	statelessB := b.Clone()
	statelessB.ModelStates = nil
	if !policy.FeedbackStale(statelessB, lateCred429, []CooldownStateRecord{{Model: modelA, QuotaResetFenceAt: t2}}) {
		t.Fatalf("expected stateless late credential-scoped 429 for %s to be stale against record QuotaResetFenceAt=%v", modelA, t2)
	}
	if _, changed := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, lateCred429, t4, policy); len(changed) != 0 || b.Quota.Exceeded || a.Quota.Exceeded {
		t.Fatalf("late credential-scoped 429 re-cooled recovered group: changed=%v b=%+v a=%+v", changed, b.Quota, a.Quota)
	}

	cred401 := Result{
		AuthID:          b.ID,
		Provider:        "claude",
		Model:           modelA,
		Success:         false,
		CredentialScope: true,
		StartedAt:       t1,
		ObservedAt:      t4,
		Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
	}
	if policy.FeedbackStale(b, cred401, nil) {
		t.Fatalf("non-quota credential-scoped 401 should not be blocked by model quota reset fence")
	}

	otherModelCred429 := Result{
		AuthID:          b.ID,
		Provider:        "claude",
		Model:           modelB,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retry2h,
		StartedAt:       t1,
		ObservedAt:      t4,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "other model cred limit"},
	}
	if policy.FeedbackStale(b, otherModelCred429, nil) {
		t.Fatalf("credential-scoped 429 for unrelated model %s should not be blocked by %s fence", modelB, modelA)
	}

	freshCred429 := Result{
		AuthID:          b.ID,
		Provider:        "claude",
		Model:           modelA,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retry2h,
		StartedAt:       t2.Add(time.Second),
		ObservedAt:      t4,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "fresh cred limit"},
	}
	if policy.FeedbackStale(b, freshCred429, nil) {
		t.Fatalf("fresh credential-scoped 429 dispatched after %v should not be rejected as stale", t2)
	}
	credScope, changed := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, freshCred429, t4, policy)
	if !credScope || len(changed) != 1 || changed[0] != a {
		t.Fatalf("fresh credential-scoped 429 = (credScope=%v, changed=%v), want (true, [a])", credScope, changed)
	}
	if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !a.Quota.Exceeded || a.Quota.Reason != "credential_quota" {
		t.Fatalf("expected credential_quota on both logins after fresh cred 429: b=%+v a=%+v", b.Quota, a.Quota)
	}
}

func TestAccountGroupRetainsAuthOnlyFailureAfterModelQuotaCopy(t *testing.T) {
	t.Run("auth-only 403 after model quota copy survives sibling recovery", func(t *testing.T) {
		modelA := "claude-account-group-late-authonly-403-a-" + uuid.NewString()
		modelB := "claude-account-group-late-authonly-403-b-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelA, modelB)
		now := time.Now()
		minRetry := now.Add(20 * time.Minute)

		markAccountGroupQuota(manager, pool.aPrimary, false, modelA, 5*time.Minute)
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"},
		})

		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(mustAccountGroupAuth(t, manager, pool.aStandby), model, now); !blocked || !next.After(minRetry) {
				t.Fatalf("before release %s blocked=%v next=%v, want blocked past %v", model, blocked, next, minRetry)
			}
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        modelA,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !afterRelease.Unavailable || afterRelease.Status != StatusError ||
			!afterRelease.NextRetryAfter.After(minRetry) ||
			afterRelease.LastError == nil || afterRelease.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("auth-only 403 lost after sibling recovery: unavailable=%v status=%s next=%v lastErr=%+v",
				afterRelease.Unavailable, afterRelease.Status, afterRelease.NextRetryAfter, afterRelease.LastError)
		}
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(afterRelease, model, now); !blocked || !next.After(minRetry) {
				t.Fatalf("after release %s blocked=%v next=%v, want blocked past %v", model, blocked, next, minRetry)
			}
		}

		refreshed := afterRelease.Clone()
		if reconcileAuthGrantCooldownAfterRefresh(refreshed, afterRelease, true, now) {
			t.Fatalf("expected reconcileAuthGrantCooldownAfterRefresh to preserve auth-only 403")
		}
		if !refreshed.Unavailable || !refreshed.NextRetryAfter.After(minRetry) {
			t.Fatalf("auth-only 403 cleared by refresh: unavailable=%v next=%v", refreshed.Unavailable, refreshed.NextRetryAfter)
		}
	})

	t.Run("auth-only 401 after model quota copy survives sibling recovery and clears on refresh", func(t *testing.T) {
		modelA := "claude-account-group-late-authonly-401-a-" + uuid.NewString()
		modelB := "claude-account-group-late-authonly-401-b-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelA, modelB)
		now := time.Now()
		minRetry := now.Add(20 * time.Minute)

		markAccountGroupQuota(manager, pool.aPrimary, false, modelA, 5*time.Minute)
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           "",
			CredentialScope: false,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			Error:           &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"},
		})

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        modelA,
			ExecutionSeq: manager.NextExecutionSeq(),
			Success:      true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !afterRelease.Unavailable || afterRelease.Status != StatusError ||
			!afterRelease.NextRetryAfter.After(minRetry) ||
			!afterRelease.authCredentialRebindUntil.After(minRetry) ||
			afterRelease.LastError == nil || afterRelease.LastError.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("auth-only 401 lost after sibling recovery: unavailable=%v status=%s next=%v authRebind=%v lastErr=%+v",
				afterRelease.Unavailable, afterRelease.Status, afterRelease.NextRetryAfter, afterRelease.authCredentialRebindUntil, afterRelease.LastError)
		}
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(afterRelease, model, now); !blocked || !next.After(minRetry) {
				t.Fatalf("after release %s blocked=%v next=%v, want blocked past %v", model, blocked, next, minRetry)
			}
		}

		refreshed := afterRelease.Clone()
		if !reconcileAuthGrantCooldownAfterRefresh(refreshed, afterRelease, true, now) {
			t.Fatalf("expected reconcileAuthGrantCooldownAfterRefresh to clear auth-only 401")
		}
		if refreshed.Unavailable || !refreshed.NextRetryAfter.IsZero() ||
			!refreshed.credentialRetryAfter.IsZero() || !refreshed.nonQuotaCooldownUntil.IsZero() ||
			!refreshed.authCredentialRebindUntil.IsZero() {
			t.Fatalf("auth-only 401 remained after refresh: unavailable=%v next=%v credRetry=%v nonQuota=%v authRebind=%v",
				refreshed.Unavailable, refreshed.NextRetryAfter, refreshed.credentialRetryAfter, refreshed.nonQuotaCooldownUntil, refreshed.authCredentialRebindUntil)
		}
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(refreshed, model, now); blocked {
				t.Fatalf("after refresh %s remained blocked until %v", model, next)
			}
		}
	})

	t.Run("standalone model release preserves pre-existing nonQuotaCooldownUntil without credentialRetryAfter", func(t *testing.T) {
		base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		t1 := base.Add(10 * time.Second)
		t2 := base.Add(20 * time.Second)
		retry5m := 5 * time.Minute
		modelA := "claude-account-group-standalone-late-403-a"
		modelB := "claude-account-group-standalone-late-403-b"
		policy := CredentialResultPolicy{}

		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a := claudeLoginAuth("standalone-late-403-a", accountUUID, base)
		b := claudeLoginAuth("standalone-late-403-b", accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           modelA,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry5m,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, policy)

		wantUntil := t1.Add(30 * time.Minute)
		b.nonQuotaCooldownUntil = wantUntil
		b.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"}
		b.StatusMessage = "payment_required"
		b.credentialRetryAfter = time.Time{}

		ApplyAccountGroupQuotaRelease(a, []*Auth{b}, modelA, false, 0, t2, t1.Add(time.Second), t2, policy)
		if !b.Unavailable || b.Status != StatusError ||
			!b.NextRetryAfter.Equal(wantUntil) ||
			!b.credentialRetryAfter.Equal(wantUntil) ||
			b.LastError == nil || b.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("standalone model release lost pre-existing nonQuotaCooldownUntil: unavailable=%v status=%s next=%v credRetry=%v lastErr=%+v",
				b.Unavailable, b.Status, b.NextRetryAfter, b.credentialRetryAfter, b.LastError)
		}
		for _, model := range []string{modelA, modelB} {
			if blocked, _, next := isAuthBlockedForModel(b, model, t2); !blocked || !next.Equal(wantUntil) {
				t.Fatalf("after standalone release %s blocked=%v next=%v, want blocked until %v", model, blocked, next, wantUntil)
			}
		}
	})
}

func TestWeightedRoundRobinReserveCandidatesGroupsAccountLogins(t *testing.T) {
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	accountA := uuid.NewString()
	accountB := uuid.NewString()

	newPool := func() (*Auth, *Auth, *Auth) {
		aPrimary := claudeLoginAuth("wrr-reserve-a1", accountA, base)
		aStandby := claudeLoginAuth("wrr-reserve-a2", accountA, base.Add(time.Minute))
		b1 := claudeLoginAuth("wrr-reserve-b1", accountB, base.Add(2*time.Minute))
		return aPrimary, aStandby, b1
	}

	t.Run("unbound reservations balance by account and skip standby", func(t *testing.T) {
		aPrimary, aStandby, b1 := newPool()
		candidates := []*Auth{aPrimary, aStandby, b1}
		selector := &WeightedRoundRobinSelector{}
		counts := make(map[string]int)
		for range 6 {
			id, finish := selector.ReserveCandidates("claude:test-model", candidates, "")
			if id == "" || finish == nil {
				t.Fatalf("ReserveCandidates returned empty (%q, finish set %t)", id, finish != nil)
			}
			finish(true)
			counts[id]++
		}
		if counts[aPrimary.ID] != 3 || counts[b1.ID] != 3 || counts[aStandby.ID] != 0 {
			t.Fatalf("reservation counts = %v, want {%s:3 %s:3 %s:0}", counts, aPrimary.ID, b1.ID, aStandby.ID)
		}
	})

	t.Run("bound standby reservation returns standby and charges account leader", func(t *testing.T) {
		aPrimary, aStandby, b1 := newPool()
		candidates := []*Auth{aPrimary, aStandby, b1}
		selector := &WeightedRoundRobinSelector{}

		id, finish := selector.ReserveCandidates("claude:test-model", candidates, aStandby.ID)
		if id != aStandby.ID || finish == nil {
			t.Fatalf("bound ReserveCandidates = (%q, finish set %t), want (%q, finish set true)", id, finish != nil, aStandby.ID)
		}
		finish(true)

		nextID, nextFinish := selector.ReserveCandidates("claude:test-model", candidates, "")
		if nextID != b1.ID || nextFinish == nil {
			t.Fatalf("next unbound ReserveCandidates = (%q, finish set %t), want (%q, finish set true)", nextID, nextFinish != nil, b1.ID)
		}
		nextFinish(true)
	})

	t.Run("zero-weight primary promotes standby and rejects zero-weight bound", func(t *testing.T) {
		aPrimary, aStandby, b1 := newPool()
		aPrimary.Attributes = map[string]string{AttributeWeight: "0"}
		candidates := []*Auth{aPrimary, aStandby, b1}
		selector := &WeightedRoundRobinSelector{}

		if id, finish := selector.ReserveCandidates("claude:test-model", candidates, aPrimary.ID); id != "" || finish != nil {
			t.Fatalf("zero-weight bound ReserveCandidates = (%q, finish set %t), want (\"\", finish set false)", id, finish != nil)
		}

		counts := make(map[string]int)
		for range 4 {
			id, finish := selector.ReserveCandidates("claude:test-model", candidates, "")
			if id == "" || finish == nil {
				t.Fatalf("ReserveCandidates returned empty (%q, finish set %t)", id, finish != nil)
			}
			finish(true)
			counts[id]++
		}
		if counts[aStandby.ID] != 2 || counts[b1.ID] != 2 || counts[aPrimary.ID] != 0 {
			t.Fatalf("reservation counts = %v, want {%s:2 %s:2 %s:0}", counts, aStandby.ID, b1.ID, aPrimary.ID)
		}
	})
}

func TestAccountGroupCredentialQuotaPreservesDisabledModelState(t *testing.T) {
	modelDisabled := "claude-account-group-disabled-model-" + uuid.NewString()
	modelEnabled := "claude-account-group-enabled-model-" + uuid.NewString()
	manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, modelDisabled, modelEnabled)
	now := time.Now()

	manager.mu.Lock()
	standbySeed := manager.auths[pool.aStandby]
	standbySeed.ModelStates = map[string]*ModelState{
		modelDisabled: {
			Status:        StatusDisabled,
			Unavailable:   true,
			StatusMessage: "disabled by operator",
		},
		modelEnabled: {
			Status: StatusActive,
		},
	}
	seedSnap := standbySeed.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuthResult(seedSnap, []string{modelDisabled, modelEnabled}, false)
	}

	markAccountGroupQuota(manager, pool.aPrimary, true, modelEnabled, 5*time.Minute)

	standby := mustAccountGroupAuth(t, manager, pool.aStandby)
	if !standby.Quota.Exceeded || standby.Quota.Reason != "credential_quota" {
		t.Fatalf("expected credential_quota on standby, got %+v", standby.Quota)
	}
	stDisabled := existingModelState(standby, modelDisabled)
	if stDisabled == nil || stDisabled.Status != StatusDisabled || !stDisabled.Unavailable ||
		stDisabled.credentialQuotaPropagated || stDisabled.Quota.Exceeded || !stDisabled.NextRetryAfter.IsZero() {
		t.Fatalf("disabled model state mutated by credential quota propagation: %+v", stDisabled)
	}
	stEnabled := existingModelState(standby, modelEnabled)
	if stEnabled == nil || stEnabled.Status != StatusError || stEnabled.Quota.Reason != "credential_quota" {
		t.Fatalf("expected enabled model state wrapped with credential_quota, got %+v", stEnabled)
	}

	if blocked, reason, next := isAuthBlockedForModel(standby, modelDisabled, now); !blocked || reason != blockReasonDisabled || !next.IsZero() {
		t.Fatalf("disabled model during cooldown = (blocked=%v, reason=%v, next=%v), want (true, disabled, zero)", blocked, reason, next)
	}
	if blocked, reason, next := isAuthBlockedForModel(standby, modelEnabled, now); !blocked || reason != blockReasonCooldown || !next.After(now) {
		t.Fatalf("enabled model during cooldown = (blocked=%v, reason=%v, next=%v), want (true, cooldown, >now)", blocked, reason, next)
	}

	afterExpiry := now.Add(10 * time.Minute)
	if blocked, reason, next := isAuthBlockedForModel(standby, modelDisabled, afterExpiry); !blocked || reason != blockReasonDisabled || !next.IsZero() {
		t.Fatalf("disabled model after cooldown expiry = (blocked=%v, reason=%v, next=%v), want (true, disabled, zero)", blocked, reason, next)
	}
	if blocked, reason, next := isAuthBlockedForModel(standby, modelEnabled, afterExpiry); blocked || reason != blockReasonNone || !next.IsZero() {
		t.Fatalf("enabled model after cooldown expiry = (blocked=%v, reason=%v, next=%v), want (false, none, zero)", blocked, reason, next)
	}

	manager.MarkResult(context.Background(), Result{
		AuthID:            pool.aPrimary,
		Provider:          "claude",
		Model:             modelEnabled,
		ExecutionSeq:      manager.NextExecutionSeq(),
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	})

	afterVerify := mustAccountGroupAuth(t, manager, pool.aStandby)
	if afterVerify.Quota.Exceeded {
		t.Fatalf("expected standby credential_quota cleared after OperatorVerify, got %+v", afterVerify.Quota)
	}
	if stDisabledAfter := existingModelState(afterVerify, modelDisabled); stDisabledAfter == nil || stDisabledAfter.Status != StatusDisabled {
		t.Fatalf("disabled model lost StatusDisabled after OperatorVerify: %+v", stDisabledAfter)
	}
	if blocked, reason, next := isAuthBlockedForModel(afterVerify, modelDisabled, now); !blocked || reason != blockReasonDisabled || !next.IsZero() {
		t.Fatalf("disabled model after OperatorVerify = (blocked=%v, reason=%v, next=%v), want (true, disabled, zero)", blocked, reason, next)
	}
	if blocked, reason, next := isAuthBlockedForModel(afterVerify, modelEnabled, now); blocked || reason != blockReasonNone || !next.IsZero() {
		t.Fatalf("enabled model after OperatorVerify = (blocked=%v, reason=%v, next=%v), want (false, none, zero)", blocked, reason, next)
	}
}

func TestAccountGroupRecoveryBeforeQuotaPropagationCompletes(t *testing.T) {
	model := "claude-account-group-pre-prop-" + uuid.NewString()
	base := time.Date(2026, time.January, 3, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	t5 := base.Add(50 * time.Second)
	retryAfter := 5 * time.Minute

	newPair := func() (*Auth, *Auth) {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		a := claudeLoginAuth("pre-prop-a", accountID, base)
		b := claudeLoginAuth("pre-prop-b", accountID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgID
		b.Metadata["organization_uuid"] = orgID
		return a, b
	}

	t.Run("standalone credential quota recovery before propagation", func(t *testing.T) {
		a, b := newPair()
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t0,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, t1, CredentialResultPolicy{})
		staleA := a.Clone()

		// Non-verify success on clean B must not release A's credential quota or stamp a credential reset fence.
		_, nonVerifyReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    false,
			CompletedResponse: true,
			StartedAt:         t2,
			ObservedAt:        t3,
		}, t3, CredentialResultPolicy{})
		if len(nonVerifyReleased) != 0 || !a.Quota.Exceeded || !b.QuotaResetAt.IsZero() {
			t.Fatalf("non-verify success unexpectedly released credential quota: released=%v aQuota=%+v bReset=%v", nonVerifyReleased, a.Quota, b.QuotaResetAt)
		}

		// Pre-429 verify on clean B must not release A or block subsequent propagation.
		_, staleReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t0,
			ObservedAt:        t4,
		}, t4, CredentialResultPolicy{})
		if len(staleReleased) != 0 || !a.Quota.Exceeded || !b.QuotaResetAt.IsZero() {
			t.Fatalf("pre-429 verify unexpectedly released credential quota: released=%v aQuota=%+v bReset=%v", staleReleased, a.Quota, b.QuotaResetAt)
		}
		if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" {
			t.Fatalf("rejected pre-429 verify should leave B holding the shared quota: %+v", b.Quota)
		}

		// B now holds the shared quota and has observed results up to t3, so only a verify started after that releases it.
		// Post-429 OperatorVerify on B releases A, stamps B's fence, and blocks stale propagation.
		_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
			StartedAt:         t4,
			ObservedAt:        t5,
		}, t5, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != a {
			t.Fatalf("post-429 credential verify released = %v, want [a]", released)
		}
		if a.Quota.Exceeded || !b.QuotaResetAt.Equal(t4) || !b.CredentialObservedAt.Equal(t5) {
			t.Fatalf("unexpected post-verify state: aQuota=%+v bReset=%v bObs=%v", a.Quota, b.QuotaResetAt, b.CredentialObservedAt)
		}
		if recooled := ApplyAccountGroupQuotaCooldown(staleA, []*Auth{b}, model, true, t5, CredentialResultPolicy{}); len(recooled) != 0 || b.Quota.Exceeded {
			t.Fatalf("stale credential quota propagated onto verified B: recooled=%v bQuota=%+v", recooled, b.Quota)
		}
	})

	t.Run("standalone model quota recovery before propagation", func(t *testing.T) {
		a, b := newPair()
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:     a.ID,
			Provider:   "claude",
			Model:      model,
			Success:    false,
			RetryAfter: &retryAfter,
			StartedAt:  t0,
			ObservedAt: t1,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, t1, CredentialResultPolicy{})
		staleA := a.Clone()

		// Pre-429 success on clean B must not release A's model quota or stamp B's fence.
		_, staleReleased := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t0,
			ObservedAt: t3,
		}, t3, CredentialResultPolicy{})
		if stA := existingModelState(a, model); len(staleReleased) != 0 || stA == nil || !stA.Quota.Exceeded {
			t.Fatalf("pre-429 model success unexpectedly released A: released=%v stA=%+v", staleReleased, stA)
		}
		if stB := existingModelState(b, model); stB != nil && !stB.QuotaResetFenceAt.IsZero() {
			t.Fatalf("pre-429 model success unexpectedly stamped B fence: %+v", stB)
		}

		// Post-429 recovery on clean B releases A's model quota and fences delayed stale propagation.
		_, released := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t2,
			ObservedAt: t4,
		}, t4, CredentialResultPolicy{})
		if len(released) != 1 || released[0] != a {
			t.Fatalf("post-429 model recovery released = %v, want [a]", released)
		}
		stA := existingModelState(a, model)
		stB := existingModelState(b, model)
		if stA == nil || stA.Quota.Exceeded || stB == nil || !stB.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("unexpected post-recovery model states: stA=%+v stB=%+v", stA, stB)
		}
		if recooled := ApplyAccountGroupQuotaCooldown(staleA, []*Auth{b}, model, false, t4, CredentialResultPolicy{}); len(recooled) != 0 {
			t.Fatalf("stale model quota propagated onto recovered B: %v", recooled)
		}
		if stB = existingModelState(b, model); stB != nil && stB.Quota.Exceeded {
			t.Fatalf("B model quota set by stale propagation: %+v", stB)
		}
	})

	t.Run("manager credential quota recovery before propagation", func(t *testing.T) {
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		now := time.Now()
		quotaSeq := manager.NextExecutionSeq()

		manager.mu.Lock()
		a := manager.auths[pool.aPrimary]
		applyCredentialResult(context.Background(), a, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    quotaSeq,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account limit"},
		}, canonicalModelKey(model), now, nil, CredentialResultPolicy{}, false, func() uint64 { return quotaSeq })
		staleA := a.Clone()
		manager.mu.Unlock()

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterA := mustAccountGroupAuth(t, manager, pool.aPrimary)
		afterB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterA.Quota.Exceeded {
			t.Fatalf("expected primary credential quota cleared before propagation, got %+v", afterA.Quota)
		}
		if afterB.quotaResetSeq != verifySeq {
			t.Fatalf("expected standby quotaResetSeq=%d, got %d", verifySeq, afterB.quotaResetSeq)
		}

		manager.coolAccountGroupSiblings(context.Background(), staleA, canonicalModelKey(model), model, true)
		finalB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if finalB.Quota.Exceeded {
			t.Fatalf("delayed stale credential propagation cooled verified standby: %+v", finalB.Quota)
		}
	})

	t.Run("manager model quota recovery before propagation", func(t *testing.T) {
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		now := time.Now()
		quotaSeq := manager.NextExecutionSeq()
		modelKey := canonicalModelKey(model)

		manager.mu.Lock()
		a := manager.auths[pool.aPrimary]
		applyCredentialResult(context.Background(), a, Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: quotaSeq,
			Success:      false,
			RetryAfter:   &retryAfter,
			Error:        &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model limit"},
		}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return quotaSeq })
		staleA := a.Clone()
		manager.mu.Unlock()

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterA := mustAccountGroupAuth(t, manager, pool.aPrimary)
		afterB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if stA := existingModelState(afterA, modelKey); stA != nil && stA.Quota.Exceeded {
			t.Fatalf("expected primary model quota cleared before propagation, got %+v", stA)
		}
		if stB := existingModelState(afterB, modelKey); stB == nil || stB.quotaResetSeq != verifySeq {
			t.Fatalf("expected standby model quotaResetSeq=%d, got %+v", verifySeq, stB)
		}

		manager.coolAccountGroupSiblings(context.Background(), staleA, modelKey, model, false)
		finalB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if stB := existingModelState(finalB, modelKey); stB != nil && stB.Quota.Exceeded {
			t.Fatalf("delayed stale model propagation cooled verified standby: %+v", stB)
		}
	})
}

func TestSchedulingMetadataPreservesClaudeAccountGroupFields(t *testing.T) {
	base := time.Date(2026, time.January, 4, 12, 0, 0, 0, time.UTC)
	accountA := uuid.NewString()
	accountB := uuid.NewString()
	orgA := uuid.NewString()
	orgB := uuid.NewString()
	loginPrimary := base.Format(time.RFC3339Nano)
	loginStandby := base.Add(time.Minute).Format(time.RFC3339Nano)
	loginB := base.Add(2 * time.Minute).Format(time.RFC3339Nano)

	// Give the earlier login a later ID so login-order ranking depends on logged_in_at surviving projection.
	aPrimary := claudeLoginAuth("sched-meta-a-2", " "+accountA+" ", base)
	aPrimary.Metadata["organization_uuid"] = " " + orgA + " "
	aPrimary.Metadata[MetadataKeyLoginAt] = " " + loginPrimary + " "
	aPrimary.Metadata["access_token"] = "secret-access"
	aPrimary.Metadata["id_token"] = "secret-id"

	aStandby := claudeLoginAuth("sched-meta-a-1", accountA, base.Add(time.Minute))
	aStandby.Metadata["organization_uuid"] = orgA
	aStandby.Metadata[MetadataKeyLoginAt] = loginStandby

	b1 := claudeLoginAuth("sched-meta-b-1", accountB, base.Add(2*time.Minute))
	b1.Metadata["organization_uuid"] = orgB
	b1.Metadata[MetadataKeyLoginAt] = loginB

	proj := func(orig *Auth) *Auth {
		return &Auth{
			ID:       orig.ID,
			Provider: orig.Provider,
			Status:   orig.Status,
			Metadata: orig.SchedulingMetadata(),
		}
	}

	projPrimary := proj(aPrimary)
	projStandby := proj(aStandby)
	projB := proj(b1)

	if got := projPrimary.Metadata["account_uuid"]; got != accountA {
		t.Fatalf("projected account_uuid = %v, want %q", got, accountA)
	}
	if got := projPrimary.Metadata["organization_uuid"]; got != orgA {
		t.Fatalf("projected organization_uuid = %v, want %q", got, orgA)
	}
	if got := projPrimary.Metadata[MetadataKeyLoginAt]; got != loginPrimary {
		t.Fatalf("projected %s = %v, want %q", MetadataKeyLoginAt, got, loginPrimary)
	}
	if _, ok := projPrimary.Metadata[claudeRenewalHintKey]; !ok {
		t.Fatalf("projected metadata missing %s", claudeRenewalHintKey)
	}
	for _, secretKey := range []string{"access_token", "refresh_token", "id_token"} {
		if _, leaked := projPrimary.Metadata[secretKey]; leaked {
			t.Fatalf("projected metadata leaked secret key %q", secretKey)
		}
	}

	if AccountGroupKey(projPrimary) != AccountGroupKey(aPrimary) || AccountGroupKey(projStandby) != AccountGroupKey(aStandby) || AccountGroupKey(projB) != AccountGroupKey(b1) {
		t.Fatalf("projected AccountGroupKey mismatch: (%q,%q,%q) vs (%q,%q,%q)",
			AccountGroupKey(projPrimary), AccountGroupKey(projStandby), AccountGroupKey(projB),
			AccountGroupKey(aPrimary), AccountGroupKey(aStandby), AccountGroupKey(b1))
	}
	if !AccountLoginBefore(projPrimary, projStandby) || AccountLoginBefore(projStandby, projPrimary) {
		t.Fatalf("projected AccountLoginBefore failed to preserve login order between %s and %s", projPrimary.ID, projStandby.ID)
	}

	candidates := []*Auth{projPrimary, projStandby, projB}

	wrr := &WeightedRoundRobinSelector{}
	wrrCounts := make(map[string]int)
	for range 4 {
		id, finish := wrr.ReserveCandidates("claude:test-model", candidates, "")
		if id == "" || finish == nil {
			t.Fatalf("ReserveCandidates returned empty (%q, finish set %t)", id, finish != nil)
		}
		finish(true)
		wrrCounts[id]++
	}
	if wrrCounts[projPrimary.ID] != 2 || wrrCounts[projB.ID] != 2 || wrrCounts[projStandby.ID] != 0 {
		t.Fatalf("projected ReserveCandidates counts = %v, want {%s:2 %s:2 %s:0}", wrrCounts, projPrimary.ID, projB.ID, projStandby.ID)
	}

	rr := &RoundRobinSelector{}
	rrCounts := make(map[string]int)
	for range 4 {
		picked, errPick := rr.Pick(context.Background(), "claude", accountGroupTestModel, cliproxyexecutor.Options{}, candidates)
		if errPick != nil || picked == nil {
			t.Fatalf("RoundRobinSelector.Pick failed: picked=%v err=%v", picked, errPick)
		}
		rrCounts[picked.ID]++
	}
	if rrCounts[projPrimary.ID] != 2 || rrCounts[projB.ID] != 2 || rrCounts[projStandby.ID] != 0 {
		t.Fatalf("projected RoundRobinSelector.Pick counts = %v, want {%s:2 %s:2 %s:0}", rrCounts, projPrimary.ID, projB.ID, projStandby.ID)
	}
}

func TestAccountGroupCopiedQuotaDoesNotAdvanceNonQuotaExpiryFence(t *testing.T) {
	retryShort := 2 * time.Second
	retryLong := 5 * time.Minute

	t.Run("model-scoped 503 preserves expiry watermark across copied 429 release", func(t *testing.T) {
		model := "claude-nonquota-fence-model-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		modelKey := canonicalModelKey(model)

		seq503 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq503,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "temporary 503"},
		})

		pinnedReqSeq := manager.NextExecutionSeq()
		seq429 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq429,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		})

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		stAfter := existingModelState(afterRelease, modelKey)
		if stAfter == nil || !stAfter.Unavailable || stAfter.Quota.Exceeded ||
			stAfter.cooldownRecordedSeq != seq503 || stAfter.quotaRecordedSeq != 0 || stAfter.nonQuotaCooldownRecordedSeq != seq503 {
			t.Fatalf("standby model state after copied quota release = %+v, want unavailable non-quota seq=%d quotaSeq=0", stAfter, seq503)
		}

		expired := time.Now().Add(-time.Second)
		manager.mu.Lock()
		stB := existingModelState(manager.auths[pool.aStandby], modelKey)
		stB.NextRetryAfter = expired
		stB.nonQuotaCooldownUntil = expired
		stB.nonCapacityCooldownUntil = expired
		stB.nonAuthNonQuotaCooldownUntil = expired
		stB.nonAuthNonCapacityCooldownUntil = expired
		bClone := manager.auths[pool.aStandby].Clone()
		manager.mu.Unlock()

		pre503Err := Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        modelKey,
			ExecutionSeq: seq503,
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 forbidden"},
		}
		if !isStaleExecutionForAvailability(bClone, existingModelState(bClone, modelKey), pre503Err, time.Now(), CredentialResultPolicy{}) {
			t.Fatalf("pre-503 failure (seq=%d) was not discarded as stale after 503 expiry", seq503)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: pinnedReqSeq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "token forbidden"},
		})

		finalB := mustAccountGroupAuth(t, manager, pool.aStandby)
		stFinal := existingModelState(finalB, modelKey)
		if stFinal == nil || !stFinal.Unavailable || stFinal.LastError == nil || stFinal.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("pending post-503 403 was dropped: %+v", stFinal)
		}
	})

	t.Run("credential-scoped 503 preserves expiry watermark across copied 429 release", func(t *testing.T) {
		model := "claude-nonquota-fence-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		seq503 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: seq503,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "auth 503"},
		})

		pinnedReqSeq := manager.NextExecutionSeq()
		seq429 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			CredentialScope: true,
			ExecutionSeq:    seq429,
			Success:         false,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !afterRelease.Unavailable || afterRelease.Quota.Exceeded ||
			afterRelease.cooldownRecordedSeq != seq503 || afterRelease.quotaRecordedSeq != 0 || afterRelease.nonQuotaCooldownRecordedSeq != seq503 {
			t.Fatalf("standby auth state after copied credential quota release = (unavail=%v quota=%+v cooldownSeq=%d quotaSeq=%d nonQuotaSeq=%d), want seq=%d",
				afterRelease.Unavailable, afterRelease.Quota, afterRelease.cooldownRecordedSeq, afterRelease.quotaRecordedSeq, afterRelease.nonQuotaCooldownRecordedSeq, seq503)
		}

		expired := time.Now().Add(-time.Second)
		manager.mu.Lock()
		b := manager.auths[pool.aStandby]
		b.NextRetryAfter = expired
		b.credentialRetryAfter = expired
		b.nonAuthCredentialRetryAfter = expired
		b.nonQuotaCooldownUntil = expired
		bClone := b.Clone()
		manager.mu.Unlock()

		pre503Err := Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: seq503,
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 forbidden"},
		}
		if !isStaleExecutionForAvailability(bClone, nil, pre503Err, time.Now(), CredentialResultPolicy{}) {
			t.Fatalf("pre-503 auth failure (seq=%d) was not discarded as stale after 503 expiry", seq503)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: pinnedReqSeq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "token forbidden"},
		})

		finalB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !finalB.Unavailable || finalB.LastError == nil || finalB.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("pending post-503 auth 403 was dropped: unavail=%v lastErr=%+v", finalB.Unavailable, finalB.LastError)
		}
	})
}

func TestAccountGroupPreservesQuotaAcrossReporterRemoval(t *testing.T) {
	retryLong := 5 * time.Minute

	seedAcceptedQuota := func(t *testing.T, manager *Manager, authID, model string, credentialScope bool, quotaSeq uint64) *Auth {
		t.Helper()
		now := time.Now()
		modelKey := canonicalModelKey(model)
		manager.mu.Lock()
		defer manager.mu.Unlock()
		a := manager.auths[authID]
		applyCredentialResult(context.Background(), a, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    quotaSeq,
			Success:         false,
			CredentialScope: credentialScope,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
		}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return quotaSeq })
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(a, modelKey, credentialScope, now); ok {
			manager.recordAccountGroupQuotaLocked(accountGroupKey(a), modelKey, credentialScope, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
		return a.Clone()
	}

	t.Run("credential quota propagates after reporter removal", func(t *testing.T) {
		model := "claude-remove-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		quotaSeq := manager.NextExecutionSeq()
		staleA := seedAcceptedQuota(t, manager, pool.aPrimary, model, true, quotaSeq)

		if !manager.RemoveIf(context.Background(), pool.aPrimary, nil) {
			t.Fatalf("RemoveIf(%s) returned false", pool.aPrimary)
		}
		if standby := mustAccountGroupAuth(t, manager, pool.aStandby); standby.Quota.Exceeded {
			t.Fatalf("standby unexpectedly cooled before propagation sweep: %+v", standby.Quota)
		}

		manager.coolAccountGroupSiblings(context.Background(), staleA, canonicalModelKey(model), model, true)
		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !standby.Quota.Exceeded || standby.Quota.Reason != "credential_quota" {
			t.Fatalf("standby did not inherit accepted credential quota after reporter removal: %+v", standby.Quota)
		}
	})

	t.Run("model quota propagates after reporter removal", func(t *testing.T) {
		model := "claude-remove-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		quotaSeq := manager.NextExecutionSeq()
		staleA := seedAcceptedQuota(t, manager, pool.aPrimary, model, false, quotaSeq)

		if !manager.RemoveIf(context.Background(), pool.aPrimary, nil) {
			t.Fatalf("RemoveIf(%s) returned false", pool.aPrimary)
		}
		manager.coolAccountGroupSiblings(context.Background(), staleA, modelKey, model, false)
		standby := mustAccountGroupAuth(t, manager, pool.aStandby)
		stB := existingModelState(standby, modelKey)
		if stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("standby did not inherit accepted model quota after reporter removal: %+v", stB)
		}
	})

	t.Run("verified recovery fences stale snapshot after reporter removal", func(t *testing.T) {
		model := "claude-remove-fence-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		quotaSeq := manager.NextExecutionSeq()
		staleA := seedAcceptedQuota(t, manager, pool.aPrimary, model, true, quotaSeq)
		group := accountGroupKey(staleA)

		if !manager.RemoveIf(context.Background(), pool.aPrimary, nil) {
			t.Fatalf("RemoveIf(%s) returned false", pool.aPrimary)
		}

		// Pre-429 verify must not clear the retained group quota.
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      quotaSeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
		manager.mu.RLock()
		stillActive := manager.accountGroupQuotas[group] != nil && manager.accountGroupQuotas[group].credential.cooldown.Exceeded
		manager.mu.RUnlock()
		if !stillActive {
			t.Fatal("pre-429 verify cleared retained account-group quota")
		}

		// Post-429 verify clears the retained group quota and fences stale propagation.
		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})
		manager.mu.RLock()
		afterVerify := manager.accountGroupQuotas[group] != nil && manager.accountGroupQuotas[group].credential.cooldown.Exceeded
		manager.mu.RUnlock()
		if afterVerify {
			t.Fatal("post-429 verify did not clear retained account-group quota")
		}

		afterStandby := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterStandby.quotaResetSeq != verifySeq {
			t.Fatalf("standby quotaResetSeq = %d, want %d", afterStandby.quotaResetSeq, verifySeq)
		}
		manager.coolAccountGroupSiblings(context.Background(), staleA, modelKey, model, true)
		if finalB := mustAccountGroupAuth(t, manager, pool.aStandby); finalB.Quota.Exceeded {
			t.Fatalf("stale snapshot cooled verified standby after reporter removal: %+v", finalB.Quota)
		}
	})

	t.Run("newly registered sibling inherits retained quota until verified recovery", func(t *testing.T) {
		model := "claude-remove-join-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)
		standbyBefore := mustAccountGroupAuth(t, manager, pool.aStandby)
		accountA := standbyBefore.Metadata["account_uuid"].(string)
		orgA, _ := standbyBefore.Metadata["organization_uuid"].(string)

		quotaSeq := manager.NextExecutionSeq()
		_ = seedAcceptedQuota(t, manager, pool.aPrimary, model, true, quotaSeq)
		if !manager.RemoveIf(context.Background(), pool.aPrimary, nil) {
			t.Fatalf("RemoveIf(%s) returned false", pool.aPrimary)
		}

		third := claudeLoginAuth(pool.aPrimary+"-third", accountA, time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC))
		if orgA != "" {
			third.Metadata["organization_uuid"] = orgA
		}
		if _, errReg := manager.Register(WithSkipPersist(context.Background()), third); errReg != nil {
			t.Fatalf("Register(third): %v", errReg)
		}
		if got := mustAccountGroupAuth(t, manager, third.ID); !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" {
			t.Fatalf("newly registered sibling did not inherit retained quota: %+v", got.Quota)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		fourth := claudeLoginAuth(pool.aPrimary+"-fourth", accountA, time.Date(2026, time.January, 6, 0, 0, 0, 0, time.UTC))
		if orgA != "" {
			fourth.Metadata["organization_uuid"] = orgA
		}
		if _, errReg := manager.Register(WithSkipPersist(context.Background()), fourth); errReg != nil {
			t.Fatalf("Register(fourth): %v", errReg)
		}
		if got := mustAccountGroupAuth(t, manager, fourth.ID); got.Quota.Exceeded {
			t.Fatalf("newly registered sibling inherited cleared quota after verified recovery: %+v", got.Quota)
		}
	})
}

func TestAccountGroupResetQuotaFencesRetainedGroupQuotaOnReloadAndJoin(t *testing.T) {
	cases := []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-reset-retained-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountID := uuid.NewString()
			orgID := uuid.NewString()
			base := time.Date(2026, time.January, 7, 12, 0, 0, 0, time.UTC)
			retryAfter := 5 * time.Minute

			login := claudeLoginAuth("reset-retained-"+uuid.NewString(), accountID, base)
			login.Metadata["organization_uuid"] = orgID
			reloadStore := &antigravityReloadTestStore{items: []*Auth{login.Clone()}}
			manager := NewManager(reloadStore, &RoundRobinSelector{}, nil)
			if errLoad := manager.Load(ctx); errLoad != nil {
				t.Fatalf("initial Load: %v", errLoad)
			}

			quotaSeq := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          login.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    quotaSeq,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})
			staleSnap := mustAccountGroupAuth(t, manager, login.ID)

			if _, _, errReset := manager.ResetQuota(ctx, login.ID); errReset != nil {
				t.Fatalf("ResetQuota: %v", errReset)
			}
			afterReset := mustAccountGroupAuth(t, manager, login.ID)
			if afterReset.Unavailable || afterReset.Quota.Exceeded {
				t.Fatalf("login remained unavailable after ResetQuota: unavail=%v quota=%+v", afterReset.Unavailable, afterReset.Quota)
			}

			// Reload from the clean backing store (no runtime cooldowns or reset fences).
			if errReload := manager.Load(ctx); errReload != nil {
				t.Fatalf("reload Load: %v", errReload)
			}
			reloaded := mustAccountGroupAuth(t, manager, login.ID)
			if reloaded.Unavailable || reloaded.Quota.Exceeded {
				t.Fatalf("reload resurrected reset quota: unavail=%v quota=%+v", reloaded.Unavailable, reloaded.Quota)
			}
			if !tc.credentialScope {
				if st := existingModelState(reloaded, modelKey); st != nil && st.Quota.Exceeded {
					t.Fatalf("reload resurrected reset model quota: %+v", st)
				}
			}

			second := claudeLoginAuth(login.ID+"-second", accountID, base.Add(time.Minute))
			second.Metadata["organization_uuid"] = orgID
			if _, errReg := manager.Register(WithSkipPersist(ctx), second); errReg != nil {
				t.Fatalf("Register(second): %v", errReg)
			}
			if joined := mustAccountGroupAuth(t, manager, second.ID); joined.Quota.Exceeded {
				t.Fatalf("new sibling inherited reset quota: %+v", joined.Quota)
			} else if !tc.credentialScope {
				if st := existingModelState(joined, modelKey); st != nil && st.Quota.Exceeded {
					t.Fatalf("new sibling inherited reset model quota: %+v", st)
				}
			}

			// A delayed stale snapshot from before ResetQuota must remain fenced out.
			manager.coolAccountGroupSiblings(ctx, staleSnap, modelKey, model, tc.credentialScope)
			afterStale := mustAccountGroupAuth(t, manager, second.ID)
			if afterStale.Quota.Exceeded {
				t.Fatalf("stale pre-reset snapshot cooled sibling: %+v", afterStale.Quota)
			}
			if !tc.credentialScope {
				if st := existingModelState(afterStale, modelKey); st != nil && st.Quota.Exceeded {
					t.Fatalf("stale pre-reset model snapshot cooled sibling: %+v", st)
				}
			}

			// A post-reset 429 must still cool both logins normally.
			postResetSeq := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          login.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    postResetSeq,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "new quota limit"},
			})
			gotPrimary := mustAccountGroupAuth(t, manager, login.ID)
			gotSecond := mustAccountGroupAuth(t, manager, second.ID)
			if tc.credentialScope {
				if !gotPrimary.Quota.Exceeded || !gotSecond.Quota.Exceeded {
					t.Fatalf("post-reset credential 429 did not cool both logins: primary=%+v second=%+v", gotPrimary.Quota, gotSecond.Quota)
				}
			} else {
				stPrimary := existingModelState(gotPrimary, modelKey)
				stSecond := existingModelState(gotSecond, modelKey)
				if stPrimary == nil || !stPrimary.Quota.Exceeded || stSecond == nil || !stSecond.Quota.Exceeded {
					t.Fatalf("post-reset model 429 did not cool both logins: primary=%+v second=%+v", stPrimary, stSecond)
				}
			}
		})
	}
}

func TestAccountGroupQuotaFeedbackChecksGroupRecoveryFenceBeforeReducing(t *testing.T) {
	base := time.Date(2026, time.January, 8, 12, 0, 0, 0, time.UTC)
	retryAfter := 5 * time.Minute

	newPair := func(prefix string) (a, b *Auth) {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		a = claudeLoginAuth(prefix+"-a-"+uuid.NewString(), accountID, base)
		b = claudeLoginAuth(prefix+"-b-"+uuid.NewString(), accountID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgID
		b.Metadata["organization_uuid"] = orgID
		return a, b
	}

	t.Run("manager retained-only credential", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-pre-reduce-cred-retained-" + uuid.NewString()
		a, b := newPair("pre-reduce-cred-retained")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.mu.Lock()
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), "", true, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		manager.mu.Unlock()

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify 429"},
		})
		gotB := mustAccountGroupAuth(t, manager, b.ID)
		if gotB.Quota.Exceeded || gotB.quotaRecordedSeq != 0 {
			t.Fatalf("retained group fence did not reject stale credential 429: quota=%+v recordedSeq=%d", gotB.Quota, gotB.quotaRecordedSeq)
		}

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq4,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify 429"},
		})
		gotB = mustAccountGroupAuth(t, manager, b.ID)
		gotA := mustAccountGroupAuth(t, manager, a.ID)
		if !gotB.Quota.Exceeded || !gotA.Quota.Exceeded {
			t.Fatalf("post-verify credential 429 did not cool both logins: a=%+v b=%+v", gotA.Quota, gotB.Quota)
		}
	})

	t.Run("manager delayed sweep credential", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-pre-reduce-cred-sweep-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a, b := newPair("pre-reduce-cred-sweep")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
		})
		bBefore := mustAccountGroupAuth(t, manager, b.ID)
		if !bBefore.Quota.Exceeded || bBefore.quotaRecordedSeq != seq1 {
			t.Fatalf("sibling b missing initial quota seq1=%d: quota=%+v recordedSeq=%d", seq1, bBefore.Quota, bBefore.quotaRecordedSeq)
		}

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		// Simulate verify on a clearing a and recording the group reset fence while releaseAccountGroupSiblingQuota is still delayed before reaching b.
		manager.mu.Lock()
		liveA := manager.auths[a.ID]
		eff := applyCredentialResult(ctx, liveA, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      seq3,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		}, modelKey, time.Now(), nil, CredentialResultPolicy{}, false, manager.currentExecutionSeq)
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), "", true, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		aSnap := liveA.Clone()
		manager.mu.Unlock()
		if !eff.releasedCredentialQuota {
			t.Fatalf("verify did not release credential quota on a")
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify 429"},
		})
		gotB := mustAccountGroupAuth(t, manager, b.ID)
		if !gotB.Quota.Exceeded || gotB.quotaRecordedSeq != seq1 {
			t.Fatalf("stale credential 429 modified sibling b recordedSeq: got=%d want=%d quota=%+v", gotB.quotaRecordedSeq, seq1, gotB.Quota)
		}

		manager.releaseAccountGroupSiblingQuota(ctx, aSnap, seq3, time.Time{}, time.Time{})
		gotB = mustAccountGroupAuth(t, manager, b.ID)
		if gotB.Quota.Exceeded || gotB.Unavailable {
			t.Fatalf("resumed credential sibling sweep failed to clear b: unavail=%v quota=%+v", gotB.Unavailable, gotB.Quota)
		}

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq4,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify 429"},
		})
		gotB = mustAccountGroupAuth(t, manager, b.ID)
		gotA := mustAccountGroupAuth(t, manager, a.ID)
		if !gotB.Quota.Exceeded || !gotA.Quota.Exceeded {
			t.Fatalf("post-verify credential 429 did not cool both logins: a=%+v b=%+v", gotA.Quota, gotB.Quota)
		}
	})

	t.Run("manager retained-only model", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-pre-reduce-model-retained-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		otherModel := "claude-pre-reduce-model-other-" + uuid.NewString()
		otherModelKey := canonicalModelKey(otherModel)
		a, b := newPair("pre-reduce-model-retained")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.mu.Lock()
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		manager.mu.Unlock()

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify model 429"},
		})
		if stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey); stB != nil && (stB.Quota.Exceeded || stB.quotaRecordedSeq != 0) {
			t.Fatalf("retained group fence did not reject stale model 429: %+v", stB)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "other model 429"},
		})
		stOtherB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), otherModelKey)
		stOtherA := existingModelState(mustAccountGroupAuth(t, manager, a.ID), otherModelKey)
		if stOtherB == nil || !stOtherB.Quota.Exceeded || stOtherA == nil || !stOtherA.Quota.Exceeded {
			t.Fatalf("unrelated model 429 was fenced by %s recovery: a=%+v b=%+v", modelKey, stOtherA, stOtherB)
		}

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq4,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify model 429"},
		})
		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		stA := existingModelState(mustAccountGroupAuth(t, manager, a.ID), modelKey)
		if stB == nil || !stB.Quota.Exceeded || stA == nil || !stA.Quota.Exceeded {
			t.Fatalf("post-verify model 429 did not cool both logins: a=%+v b=%+v", stA, stB)
		}
	})

	t.Run("manager delayed sweep model", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-pre-reduce-model-sweep-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		otherModel := "claude-pre-reduce-model-sweep-other-" + uuid.NewString()
		otherModelKey := canonicalModelKey(otherModel)
		a, b := newPair("pre-reduce-model-sweep")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota limit"},
		})
		stBBefore := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stBBefore == nil || !stBBefore.Quota.Exceeded || stBBefore.quotaRecordedSeq != seq1 {
			t.Fatalf("sibling b missing initial model quota seq1=%d: %+v", seq1, stBBefore)
		}

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.mu.Lock()
		liveA := manager.auths[a.ID]
		eff := applyCredentialResult(ctx, liveA, Result{
			AuthID:       a.ID,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq3,
			Success:      true,
		}, modelKey, time.Now(), nil, CredentialResultPolicy{}, false, manager.currentExecutionSeq)
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		aSnap := liveA.Clone()
		manager.mu.Unlock()
		if !eff.releasedModelQuota {
			t.Fatalf("verify did not release model quota on a")
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify model 429"},
		})
		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || !stB.Quota.Exceeded || stB.quotaRecordedSeq != seq1 {
			t.Fatalf("stale model 429 modified sibling b recordedSeq: got=%+v want=%d", stB, seq1)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "other model 429"},
		})
		stOtherB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), otherModelKey)
		stOtherA := existingModelState(mustAccountGroupAuth(t, manager, a.ID), otherModelKey)
		if stOtherB == nil || !stOtherB.Quota.Exceeded || stOtherA == nil || !stOtherA.Quota.Exceeded {
			t.Fatalf("unrelated model 429 was fenced by %s recovery: a=%+v b=%+v", modelKey, stOtherA, stOtherB)
		}

		manager.releaseAccountGroupSiblingModelQuota(ctx, aSnap, modelKey, model, seq3, time.Time{}, time.Time{})
		if stB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey); stB != nil && stB.Quota.Exceeded {
			t.Fatalf("resumed model sibling sweep failed to clear b: %+v", stB)
		}
		stOtherB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), otherModelKey)
		stOtherA = existingModelState(mustAccountGroupAuth(t, manager, a.ID), otherModelKey)
		if stOtherB == nil || !stOtherB.Quota.Exceeded || stOtherA == nil || !stOtherA.Quota.Exceeded {
			t.Fatalf("unrelated model cooldown did not survive %s sibling sweep: a=%+v b=%+v", modelKey, stOtherA, stOtherB)
		}

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq4,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify model 429"},
		})
		stB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		stA := existingModelState(mustAccountGroupAuth(t, manager, a.ID), modelKey)
		if stB == nil || !stB.Quota.Exceeded || stA == nil || !stA.Quota.Exceeded {
			t.Fatalf("post-verify model 429 did not cool both logins: a=%+v b=%+v", stA, stB)
		}
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "standalone credential", credentialScope: true},
		{name: "standalone model", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "claude-pre-reduce-standalone-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			t0 := base.Add(-10 * time.Second)
			t1 := base
			t2 := base.Add(10 * time.Second)
			t3 := base.Add(20 * time.Second)
			t4 := base.Add(30 * time.Second)
			a, b := newPair("pre-reduce-standalone")

			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t0,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "initial 429"},
			}, t0, CredentialResultPolicy{})
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t2,
				ObservedAt:        t3,
			}, t3, CredentialResultPolicy{})

			if tc.credentialScope {
				if !a.QuotaResetAt.Equal(t2) {
					t.Fatalf("a.QuotaResetAt = %v, want %v", a.QuotaResetAt, t2)
				}
			} else {
				stA := existingModelState(a, modelKey)
				if stA == nil || !stA.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("a model QuotaResetFenceAt = %+v, want %v", stA, t2)
				}
			}

			_, staleChanged := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify 429"},
			}, t4, CredentialResultPolicy{})
			if len(staleChanged) != 0 {
				t.Fatalf("stale pre-verify 429 changed peers: %v", staleChanged)
			}
			if tc.credentialScope {
				if b.Quota.Exceeded {
					t.Fatalf("stale pre-verify credential 429 cooled b: %+v", b.Quota)
				}
			} else {
				if stB := existingModelState(b, modelKey); stB != nil && stB.Quota.Exceeded {
					t.Fatalf("stale pre-verify model 429 cooled b: %+v", stB)
				}
			}

			_, freshChanged := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t4,
				ObservedAt:      t4,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify 429"},
			}, t4.Add(time.Second), CredentialResultPolicy{})
			if len(freshChanged) != 1 || freshChanged[0] != a {
				t.Fatalf("post-verify 429 changed = %v, want [a]", freshChanged)
			}
			if tc.credentialScope {
				if !b.Quota.Exceeded || !a.Quota.Exceeded {
					t.Fatalf("post-verify credential 429 did not cool both logins: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else {
				stB := existingModelState(b, modelKey)
				stA := existingModelState(a, modelKey)
				if stB == nil || !stB.Quota.Exceeded || stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("post-verify model 429 did not cool both logins: a=%+v b=%+v", stA, stB)
				}
			}
		})
	}
}

func TestAccountGroupInheritanceAppliesGroupRecoveryFencesBeforePeerQuotas(t *testing.T) {
	base := time.Date(2026, time.January, 9, 12, 0, 0, 0, time.UTC)
	retryAfter := 5 * time.Minute

	newGroup := func(prefix string) (accountID, orgID string, makeAuth func(label string, offset time.Duration) *Auth) {
		accountID = uuid.NewString()
		orgID = uuid.NewString()
		makeAuth = func(label string, offset time.Duration) *Auth {
			auth := claudeLoginAuth(prefix+"-"+label+"-"+uuid.NewString(), accountID, base.Add(offset))
			auth.Metadata["organization_uuid"] = orgID
			return auth
		}
		return accountID, orgID, makeAuth
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager delayed sweep credential", credentialScope: true},
		{name: "manager delayed sweep model", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-inherit-fence-sweep-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			_, _, makeAuth := newGroup("inherit-fence-sweep")
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)
			c := makeAuth("c", 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})
			staleASnap := mustAccountGroupAuth(t, manager, a.ID)

			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()
			manager.mu.Lock()
			liveA := manager.auths[a.ID]
			eff := applyCredentialResult(ctx, liveA, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
			}, modelKey, time.Now(), nil, CredentialResultPolicy{}, false, manager.currentExecutionSeq)
			if tc.credentialScope {
				manager.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), "", true, seq3, seq3, time.Time{}, time.Time{}, time.Now())
			} else {
				manager.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
			}
			manager.mu.Unlock()
			if tc.credentialScope && !eff.releasedCredentialQuota {
				t.Fatalf("verify did not release credential quota on a")
			}
			if !tc.credentialScope && !eff.releasedModelQuota {
				t.Fatalf("verify did not release model quota on a")
			}

			if _, errReg := manager.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, manager, c.ID)
			if tc.credentialScope {
				if gotC.Quota.Exceeded || gotC.quotaResetSeq != seq3 {
					t.Fatalf("joining login c inherited stale credential quota or missed fence: quota=%+v resetSeq=%d want=%d", gotC.Quota, gotC.quotaResetSeq, seq3)
				}
			} else {
				stC := existingModelState(gotC, modelKey)
				if stC == nil || stC.Quota.Exceeded || stC.quotaResetSeq != seq3 {
					t.Fatalf("joining login c inherited stale model quota or missed fence: state=%+v wantSeq=%d", stC, seq3)
				}
			}

			manager.MarkResult(ctx, Result{
				AuthID:          c.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "late pre-verify 429"},
			})
			manager.coolAccountGroupSiblings(ctx, staleASnap, modelKey, model, tc.credentialScope)
			gotC = mustAccountGroupAuth(t, manager, c.ID)
			if tc.credentialScope {
				if gotC.Quota.Exceeded {
					t.Fatalf("stale pre-verify 429 or snapshot cooled c: %+v", gotC.Quota)
				}
			} else {
				if stC := existingModelState(gotC, modelKey); stC != nil && stC.Quota.Exceeded {
					t.Fatalf("stale pre-verify model 429 or snapshot cooled c: %+v", stC)
				}
			}

			seq4 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          c.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq4,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify 429"},
			})
			gotC = mustAccountGroupAuth(t, manager, c.ID)
			gotA := mustAccountGroupAuth(t, manager, a.ID)
			if tc.credentialScope {
				if !gotC.Quota.Exceeded || !gotA.Quota.Exceeded {
					t.Fatalf("post-verify credential 429 did not cool c and a: c=%+v a=%+v", gotC.Quota, gotA.Quota)
				}
			} else {
				stC := existingModelState(gotC, modelKey)
				stA := existingModelState(gotA, modelKey)
				if stC == nil || !stC.Quota.Exceeded || stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("post-verify model 429 did not cool c and a: c=%+v a=%+v", stC, stA)
				}
			}
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager retained-only fence on join credential", credentialScope: true},
		{name: "manager retained-only fence on join model", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-inherit-fence-retained-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			_, _, makeAuth := newGroup("inherit-fence-retained")
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)
			c := makeAuth("c", 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			seq3 := manager.NextExecutionSeq()
			manager.mu.Lock()
			if tc.credentialScope {
				manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), "", true, seq3, seq3, time.Time{}, time.Time{}, time.Now())
			} else {
				manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
			}
			manager.mu.Unlock()

			if _, errReg := manager.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, manager, c.ID)
			if tc.credentialScope {
				if gotC.Quota.Exceeded || gotC.quotaResetSeq != seq3 {
					t.Fatalf("retained group fence did not block stale credential inheritance: quota=%+v resetSeq=%d want=%d", gotC.Quota, gotC.quotaResetSeq, seq3)
				}
			} else {
				stC := existingModelState(gotC, modelKey)
				if stC == nil || stC.Quota.Exceeded || stC.quotaResetSeq != seq3 {
					t.Fatalf("retained group fence did not block stale model inheritance: state=%+v wantSeq=%d", stC, seq3)
				}
			}
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "standalone InheritAccountGroupQuotaCooldowns and ReconcileAccountGroupQuotaCooldowns credential", credentialScope: true},
		{name: "standalone InheritAccountGroupQuotaCooldowns and ReconcileAccountGroupQuotaCooldowns model", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "claude-inherit-fence-standalone-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			t0 := base.Add(-10 * time.Second)
			t1 := base
			t2 := base.Add(10 * time.Second)
			t3 := base.Add(20 * time.Second)
			t4 := base.Add(30 * time.Second)
			_, _, makeAuth := newGroup("inherit-fence-standalone")
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)
			c := makeAuth("c", 2*time.Minute)
			c2 := makeAuth("c2", 3*time.Minute)

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t0,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "initial 429"},
			}, t0, CredentialResultPolicy{})
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t2,
				ObservedAt:        t3,
			}, t3, CredentialResultPolicy{})

			// List stale peer b before recovered peer a to ensure recovery fences are folded before copying quotas.
			_ = InheritAccountGroupQuotaCooldowns(c, []*Auth{b, a}, t3, CredentialResultPolicy{})
			if tc.credentialScope {
				if c.Quota.Exceeded || !c.QuotaResetAt.Equal(t2) {
					t.Fatalf("InheritAccountGroupQuotaCooldowns copied stale credential quota or missed fence: quota=%+v resetAt=%v want=%v", c.Quota, c.QuotaResetAt, t2)
				}
			} else {
				stC := existingModelState(c, modelKey)
				if stC == nil || stC.Quota.Exceeded || !stC.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("InheritAccountGroupQuotaCooldowns copied stale model quota or missed fence: state=%+v wantFence=%v", stC, t2)
				}
			}

			_, staleChanged := ApplyCredentialResultToAccountGroup(c, []*Auth{a, b}, Result{
				AuthID:          c.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify 429"},
			}, t4, CredentialResultPolicy{})
			if len(staleChanged) != 0 {
				t.Fatalf("stale pre-verify 429 after inheritance changed peers: %v", staleChanged)
			}
			if tc.credentialScope {
				if c.Quota.Exceeded {
					t.Fatalf("stale pre-verify credential 429 cooled c: %+v", c.Quota)
				}
			} else {
				if stC := existingModelState(c, modelKey); stC != nil && stC.Quota.Exceeded {
					t.Fatalf("stale pre-verify model 429 cooled c: %+v", stC)
				}
			}

			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(c2, []*Auth{b, a}, t3, CredentialResultPolicy{})
			if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != b {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (memberChanged=%v changedPeers=%v), want (true, [b])", memberChanged, changedPeers)
			}
			if tc.credentialScope {
				if b.Quota.Exceeded || !b.QuotaResetAt.Equal(t2) {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns did not clear stale credential quota on b: quota=%+v resetAt=%v want=%v", b.Quota, b.QuotaResetAt, t2)
				}
			} else {
				stB := existingModelState(b, modelKey)
				if stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns did not clear stale model quota on b: state=%+v wantFence=%v", stB, t2)
				}
			}
			if tc.credentialScope {
				if c2.Quota.Exceeded || !c2.QuotaResetAt.Equal(t2) {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns copied stale credential quota or missed fence: quota=%+v resetAt=%v want=%v", c2.Quota, c2.QuotaResetAt, t2)
				}
			} else {
				stC2 := existingModelState(c2, modelKey)
				if stC2 == nil || stC2.Quota.Exceeded || !stC2.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns copied stale model quota or missed fence: state=%+v wantFence=%v", stC2, t2)
				}
			}
		})
	}
}

func TestAccountGroupQuotaReleaseRetainsExpiredIndependentNonQuotaFence(t *testing.T) {
	retryShort := 2 * time.Minute
	retryLong := 30 * time.Minute

	t.Run("auth-only 503 expires before credential quota release", func(t *testing.T) {
		model := "claude-expired-nonquota-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		pre503Seq := manager.NextExecutionSeq()
		seq503 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: seq503,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "auth 503"},
		})

		post503Seq := manager.NextExecutionSeq()
		seq429 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			CredentialScope: true,
			ExecutionSeq:    seq429,
			Success:         false,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		expired := time.Now().Add(-time.Second)
		manager.mu.Lock()
		b := manager.auths[pool.aStandby]
		b.nonQuotaCooldownUntil = expired
		b.credentialRetryAfter = expired
		b.nonAuthCredentialRetryAfter = expired
		manager.mu.Unlock()

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		afterRelease := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterRelease.Unavailable || afterRelease.Quota.Exceeded ||
			afterRelease.cooldownRecordedSeq != 0 || afterRelease.quotaRecordedSeq != 0 || afterRelease.cooldownExpiredSeq != seq503 {
			t.Fatalf("standby after credential quota release = (unavail=%v quota=%+v cooldownSeq=%d quotaSeq=%d expiredSeq=%d), want expiredSeq=%d",
				afterRelease.Unavailable, afterRelease.Quota, afterRelease.cooldownRecordedSeq, afterRelease.quotaRecordedSeq, afterRelease.cooldownExpiredSeq, seq503)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: pre503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 forbidden"},
		})
		afterStale := mustAccountGroupAuth(t, manager, pool.aStandby)
		if afterStale.Unavailable || afterStale.Quota.Exceeded || afterStale.LastError != nil {
			t.Fatalf("stale pre-503 auth 403 blocked standby: unavail=%v quota=%+v err=%+v", afterStale.Unavailable, afterStale.Quota, afterStale.LastError)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: post503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "post-503 forbidden"},
		})
		afterFresh := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !afterFresh.Unavailable || afterFresh.LastError == nil || afterFresh.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("post-503 auth 403 was dropped: unavail=%v err=%+v", afterFresh.Unavailable, afterFresh.LastError)
		}
	})

	t.Run("model 503 expires before model quota release", func(t *testing.T) {
		model := "claude-expired-nonquota-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		pre503Seq := manager.NextExecutionSeq()
		seq503 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq503,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model 503"},
		})

		post503Seq := manager.NextExecutionSeq()
		seq429 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aPrimary,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq429,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		})

		expired := time.Now().Add(-time.Second)
		manager.mu.Lock()
		stB := existingModelState(manager.auths[pool.aStandby], modelKey)
		if stB != nil {
			stB.nonQuotaCooldownUntil = expired
			stB.nonCapacityCooldownUntil = expired
			stB.nonAuthNonQuotaCooldownUntil = expired
			stB.nonAuthNonCapacityCooldownUntil = expired
		}
		manager.mu.Unlock()

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stAfter := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stAfter == nil || stAfter.Unavailable || stAfter.Quota.Exceeded || stAfter.cooldownExpiredSeq != seq503 {
			t.Fatalf("standby model state after release = %+v, want expiredSeq=%d", stAfter, seq503)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: pre503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 model forbidden"},
		})
		if stStale := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey); stStale != nil && stStale.Unavailable {
			t.Fatalf("stale pre-503 model 403 blocked standby: %+v", stStale)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: post503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "post-503 model forbidden"},
		})
		stFresh := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stFresh == nil || !stFresh.Unavailable || stFresh.LastError == nil || stFresh.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("post-503 model 403 was dropped: %+v", stFresh)
		}
	})

	t.Run("model 503 expires under credential quota wrap before release", func(t *testing.T) {
		model := "claude-expired-nonquota-wrap-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		pre503Seq := manager.NextExecutionSeq()
		seq503 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq503,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model 503"},
		})

		post503Seq := manager.NextExecutionSeq()
		seq429 := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			CredentialScope: true,
			ExecutionSeq:    seq429,
			Success:         false,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		expired := time.Now().Add(-time.Second)
		manager.mu.Lock()
		stB := existingModelState(manager.auths[pool.aStandby], modelKey)
		hasShadow := stB != nil && stB.credentialQuotaShadow != nil
		if stB != nil {
			stB.nonQuotaCooldownUntil = expired
			stB.nonCapacityCooldownUntil = expired
			stB.nonAuthNonQuotaCooldownUntil = expired
			stB.nonAuthNonCapacityCooldownUntil = expired
			if shadow := stB.credentialQuotaShadow; shadow != nil {
				shadow.NextRetryAfter = expired
				shadow.nonQuotaCooldownUntil = expired
				shadow.nonCapacityCooldownUntil = expired
				shadow.nonAuthNonQuotaCooldownUntil = expired
				shadow.nonAuthNonCapacityCooldownUntil = expired
			}
		}
		manager.mu.Unlock()
		if !hasShadow {
			t.Fatalf("expected credential quota wrap shadow on standby model %s", modelKey)
		}

		verifySeq := manager.NextExecutionSeq()
		manager.MarkResult(context.Background(), Result{
			AuthID:            pool.aPrimary,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      verifySeq,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stAfter := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stAfter == nil || stAfter.Unavailable || stAfter.Quota.Exceeded || stAfter.cooldownExpiredSeq != seq503 {
			t.Fatalf("wrapped standby model state after release = %+v, want expiredSeq=%d", stAfter, seq503)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: pre503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 wrapped model forbidden"},
		})
		if stStale := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey); stStale != nil && stStale.Unavailable {
			t.Fatalf("stale pre-503 wrapped model 403 blocked standby: %+v", stStale)
		}

		manager.MarkResult(context.Background(), Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: post503Seq,
			Success:      false,
			RetryAfter:   &retryLong,
			Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "post-503 wrapped model forbidden"},
		})
		stFresh := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stFresh == nil || !stFresh.Unavailable || stFresh.LastError == nil || stFresh.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("post-503 wrapped model 403 was dropped: %+v", stFresh)
		}
	})
}

func TestAccountGroupCredentialQuotaFeedbackChecksPeerModelRecoveryFence(t *testing.T) {
	base := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
	retryAfter := 5 * time.Minute

	newPair := func(prefix string) (a, b *Auth) {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		a = claudeLoginAuth(prefix+"-a-"+uuid.NewString(), accountID, base)
		b = claudeLoginAuth(prefix+"-b-"+uuid.NewString(), accountID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgID
		b.Metadata["organization_uuid"] = orgID
		return a, b
	}

	t.Run("manager delayed sweep", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-cred-peer-model-fence-sweep-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a, b := newPair("cred-peer-model-sweep")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		})

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.mu.Lock()
		liveA := manager.auths[a.ID]
		eff := applyCredentialResult(ctx, liveA, Result{
			AuthID:       a.ID,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq3,
			Success:      true,
		}, modelKey, time.Now(), nil, CredentialResultPolicy{}, false, manager.currentExecutionSeq)
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		aSnap := liveA.Clone()
		manager.mu.Unlock()
		if !eff.releasedModelQuota {
			t.Fatalf("verify did not release model quota on a")
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify cred 429"},
		})
		gotB := mustAccountGroupAuth(t, manager, b.ID)
		gotA := mustAccountGroupAuth(t, manager, a.ID)
		now := time.Now()
		if hasActiveAuthQuotaCooldown(gotB, now) || hasActiveAuthQuotaCooldown(gotA, now) {
			t.Fatalf("stale credential-scoped 429 for recovered model cooled account: a=%+v b=%+v", gotA.Quota, gotB.Quota)
		}
		if stB := existingModelState(gotB, modelKey); stB == nil || !stB.Quota.Exceeded || stB.quotaRecordedSeq != seq1 {
			t.Fatalf("stale credential-scoped 429 mutated sibling b model state: got=%+v wantSeq=%d", stB, seq1)
		}

		manager.releaseAccountGroupSiblingModelQuota(ctx, aSnap, modelKey, model, seq3, time.Time{}, time.Time{})
		if stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey); stB == nil || stB.Quota.Exceeded {
			t.Fatalf("resumed model sibling sweep failed to clear b: %+v", stB)
		}

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq4,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify cred 429"},
		})
		gotB = mustAccountGroupAuth(t, manager, b.ID)
		gotA = mustAccountGroupAuth(t, manager, a.ID)
		now = time.Now()
		if !hasActiveAuthQuotaCooldown(gotB, now) || !hasActiveAuthQuotaCooldown(gotA, now) {
			t.Fatalf("post-verify credential-scoped 429 did not cool both logins: a=%+v b=%+v", gotA.Quota, gotB.Quota)
		}
	})

	t.Run("manager retained-only fence", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-cred-peer-model-fence-retained-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		otherModel := "claude-cred-peer-model-fence-other-" + uuid.NewString()
		a, b := newPair("cred-peer-model-retained")
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.mu.Lock()
		manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), modelKey, false, seq3, seq3, time.Time{}, time.Time{}, time.Now())
		manager.mu.Unlock()

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify cred 429"},
		})
		gotB := mustAccountGroupAuth(t, manager, b.ID)
		gotA := mustAccountGroupAuth(t, manager, a.ID)
		now := time.Now()
		if hasActiveAuthQuotaCooldown(gotB, now) || hasActiveAuthQuotaCooldown(gotA, now) {
			t.Fatalf("retained model fence did not reject stale credential-scoped 429: a=%+v b=%+v", gotA.Quota, gotB.Quota)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "other model cred 429"},
		})
		gotB = mustAccountGroupAuth(t, manager, b.ID)
		gotA = mustAccountGroupAuth(t, manager, a.ID)
		now = time.Now()
		if !hasActiveAuthQuotaCooldown(gotB, now) || !hasActiveAuthQuotaCooldown(gotA, now) {
			t.Fatalf("unrelated model credential-scoped 429 was fenced by %s recovery: a=%+v b=%+v", modelKey, gotA.Quota, gotB.Quota)
		}
	})

	t.Run("standalone ApplyCredentialResultToAccountGroup", func(t *testing.T) {
		model := "claude-cred-peer-model-fence-standalone-" + uuid.NewString()
		otherModel := "claude-cred-peer-model-fence-standalone-other-" + uuid.NewString()
		t0 := base.Add(-10 * time.Second)
		t1 := base
		t2 := base.Add(10 * time.Second)
		t3 := base.Add(20 * time.Second)
		t4 := base.Add(30 * time.Second)

		recoverModel := func(a *Auth) {
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t0,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
			}, t0, CredentialResultPolicy{})
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:     a.ID,
				Provider:   "claude",
				Model:      model,
				Success:    true,
				StartedAt:  t2,
				ObservedAt: t3,
			}, t3, CredentialResultPolicy{})
		}

		a, b := newPair("cred-peer-model-standalone")
		recoverModel(a)
		_, staleChanged := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t1,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale cred 429"},
		}, t4, CredentialResultPolicy{})
		if len(staleChanged) != 0 || b.Quota.Exceeded || a.Quota.Exceeded {
			t.Fatalf("stale credential-scoped 429 bypassed peer model fence: changed=%v a=%+v b=%+v", staleChanged, a.Quota, b.Quota)
		}

		_, freshChanged := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t4,
			ObservedAt:      t4,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "post-verify cred 429"},
		}, t4.Add(time.Second), CredentialResultPolicy{})
		if len(freshChanged) != 1 || freshChanged[0] != a || !b.Quota.Exceeded || !a.Quota.Exceeded {
			t.Fatalf("post-verify credential-scoped 429 did not cool both logins: changed=%v a=%+v b=%+v", freshChanged, a.Quota, b.Quota)
		}

		a2, b2 := newPair("cred-peer-model-standalone-other")
		recoverModel(a2)
		_, otherChanged := ApplyCredentialResultToAccountGroup(b2, []*Auth{a2}, Result{
			AuthID:          b2.ID,
			Provider:        "claude",
			Model:           otherModel,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			StartedAt:       t1,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "other model cred 429"},
		}, t4, CredentialResultPolicy{})
		if len(otherChanged) != 1 || otherChanged[0] != a2 || !b2.Quota.Exceeded || !a2.Quota.Exceeded {
			t.Fatalf("unrelated model credential-scoped 429 was fenced by model recovery: changed=%v a2=%+v b2=%+v", otherChanged, a2.Quota, b2.Quota)
		}
	})
}

func TestAccountGroupDisableCoolingExemptionDoesNotResetGroupQuota(t *testing.T) {
	base := time.Date(2026, time.January, 11, 12, 0, 0, 0, time.UTC)
	retryAfter := 5 * time.Minute

	newGroup := func(prefix string) func(label string, offset time.Duration, explicitCooling bool) *Auth {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		return func(label string, offset time.Duration, explicitCooling bool) *Auth {
			auth := claudeLoginAuth(prefix+"-"+label+"-"+uuid.NewString(), accountID, base.Add(offset))
			auth.Metadata["organization_uuid"] = orgID
			if explicitCooling {
				auth.Metadata["disable_cooling"] = false
			}
			return auth
		}
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("global disable-cooling clears default sibling without fencing explicit override/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-cooling-exempt-live-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("cooling-exempt-live")
			a := makeAuth("a", 0, true)
			b := makeAuth("b", time.Minute, false)
			c := makeAuth("c", 2*time.Minute, true)
			d := makeAuth("d", 3*time.Minute, false)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			_ = manager.SetConfigSnapshot(&internalconfig.Config{DisableCooling: true})

			gotB := mustAccountGroupAuth(t, manager, b.ID)
			gotA := mustAccountGroupAuth(t, manager, a.ID)
			if gotB.Unavailable || gotB.Quota.Exceeded {
				t.Fatalf("default sibling b was not cleared under global disable-cooling: unavail=%v quota=%+v", gotB.Unavailable, gotB.Quota)
			}
			if tc.credentialScope {
				if !gotA.Quota.Exceeded {
					t.Fatalf("explicitly cooled login a lost credential quota: %+v", gotA.Quota)
				}
			} else {
				if stB := existingModelState(gotB, modelKey); stB != nil && stB.Quota.Exceeded {
					t.Fatalf("default sibling b retained model quota under global disable-cooling: %+v", stB)
				}
				if stA := existingModelState(gotA, modelKey); stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("explicitly cooled login a lost model quota: %+v", stA)
				}
			}

			if _, errReg := manager.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, manager, c.ID)
			if tc.credentialScope {
				if !gotC.Quota.Exceeded || gotC.quotaResetSeq != 0 {
					t.Fatalf("new explicitly cooled login c did not inherit credential quota or got false reset fence: quota=%+v resetSeq=%d", gotC.Quota, gotC.quotaResetSeq)
				}
			} else {
				stC := existingModelState(gotC, modelKey)
				if stC == nil || !stC.Quota.Exceeded || stC.quotaResetSeq != 0 {
					t.Fatalf("new explicitly cooled login c did not inherit model quota or got false reset fence: %+v", stC)
				}
			}

			if _, errReg := manager.Register(WithSkipPersist(ctx), d); errReg != nil {
				t.Fatalf("Register(d): %v", errReg)
			}
			gotD := mustAccountGroupAuth(t, manager, d.ID)
			if gotD.Quota.Exceeded {
				t.Fatalf("default login d unexpectedly inherited quota under global disable-cooling: %+v", gotD.Quota)
			}
			if !tc.credentialScope {
				if stD := existingModelState(gotD, modelKey); stD != nil && stD.Quota.Exceeded {
					t.Fatalf("default login d unexpectedly inherited model quota under global disable-cooling: %+v", stD)
				}
			}
		})

		t.Run("RestoreCooldownStates with cooling-exempt sibling preserves group quota for cooling-enabled logins/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-cooling-exempt-restore-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("cooling-exempt-restore")
			a := makeAuth("a", 0, true)
			b := makeAuth("b", time.Minute, false)
			aFresh := a.Clone()
			bFresh := b.Clone()
			c := makeAuth("c", 2*time.Minute, true)

			cooldownStore := NewFileCooldownStateStore(t.TempDir())
			initial := NewManager(nil, &RoundRobinSelector{}, nil)
			initial.SetCooldownStateStore(cooldownStore)
			if _, errReg := initial.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("initial Register(a): %v", errReg)
			}
			if _, errReg := initial.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("initial Register(b): %v", errReg)
			}
			initial.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    initial.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			restarted := NewManager(nil, &RoundRobinSelector{}, nil)
			restarted.SetCooldownStateStore(cooldownStore)
			_ = restarted.SetConfigSnapshot(&internalconfig.Config{DisableCooling: true})
			if _, errReg := restarted.Register(WithSkipPersist(ctx), aFresh); errReg != nil {
				t.Fatalf("restarted Register(aFresh): %v", errReg)
			}
			if _, errReg := restarted.Register(WithSkipPersist(ctx), bFresh); errReg != nil {
				t.Fatalf("restarted Register(bFresh): %v", errReg)
			}
			if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
				t.Fatalf("RestoreCooldownStates: %v", errRestore)
			}

			gotB := mustAccountGroupAuth(t, restarted, bFresh.ID)
			gotA := mustAccountGroupAuth(t, restarted, aFresh.ID)
			if gotB.Unavailable || gotB.Quota.Exceeded {
				t.Fatalf("default sibling b was not cleared on RestoreCooldownStates: unavail=%v quota=%+v", gotB.Unavailable, gotB.Quota)
			}
			if tc.credentialScope {
				if !gotA.Quota.Exceeded {
					t.Fatalf("explicitly cooled login a lost credential quota on RestoreCooldownStates: %+v", gotA.Quota)
				}
			} else {
				if stB := existingModelState(gotB, modelKey); stB != nil && stB.Quota.Exceeded {
					t.Fatalf("default sibling b retained model quota on RestoreCooldownStates: %+v", stB)
				}
				if stA := existingModelState(gotA, modelKey); stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("explicitly cooled login a lost model quota on RestoreCooldownStates: %+v", stA)
				}
			}

			if _, errReg := restarted.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("restarted Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, restarted, c.ID)
			if tc.credentialScope {
				if !gotC.Quota.Exceeded || gotC.quotaResetSeq != 0 {
					t.Fatalf("new explicitly cooled login c did not inherit restored credential quota or got false reset fence: quota=%+v resetSeq=%d", gotC.Quota, gotC.quotaResetSeq)
				}
			} else {
				stC := existingModelState(gotC, modelKey)
				if stC == nil || !stC.Quota.Exceeded || stC.quotaResetSeq != 0 {
					t.Fatalf("new explicitly cooled login c did not inherit restored model quota or got false reset fence: %+v", stC)
				}
			}
		})
	}
}

func TestAccountGroupRecoveryFencePreservesTransientRateLimit(t *testing.T) {
	retryAfter := 2 * time.Minute

	newGroup := func(prefix string, base time.Time) func(label string, offset time.Duration) *Auth {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		return func(label string, offset time.Duration) *Auth {
			auth := claudeLoginAuth(prefix+"-"+label+"-"+uuid.NewString(), accountID, base.Add(offset))
			auth.Metadata["organization_uuid"] = orgID
			return auth
		}
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential recovery", credentialScope: true},
		{name: "model recovery", credentialScope: false},
	} {
		t.Run("standalone ApplyCredentialResultToAccountGroup/"+tc.name, func(t *testing.T) {
			base := time.Date(2026, time.January, 12, 12, 0, 0, 0, time.UTC)
			t0 := base.Add(-10 * time.Second)
			t1 := base
			t2 := base.Add(10 * time.Second)
			t3 := base.Add(20 * time.Second)
			t4 := base.Add(30 * time.Second)
			model := "claude-transient-fence-standalone-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("transient-fence-standalone", base)
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)
			b2 := makeAuth("b2", 2*time.Minute)

			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				StartedAt:       t0,
				ObservedAt:      t0,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			}, t0, CredentialResultPolicy{})
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t2,
				ObservedAt:        t3,
			}, t3, CredentialResultPolicy{})

			_, changed := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryAfter,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeTransientRateLimit, Message: "transient capacity"},
			}, t4, CredentialResultPolicy{})
			if len(changed) != 0 {
				t.Fatalf("transient 429 unexpectedly propagated to peers: %v", changed)
			}
			stB := existingModelState(b, modelKey)
			if stB == nil || !stB.Unavailable || !stB.NextRetryAfter.After(t4) {
				t.Fatalf("transient 429 was suppressed by recovery fence: %+v", stB)
			}
			if a.Unavailable {
				t.Fatalf("transient 429 affected recovered peer a: unavail=%v", a.Unavailable)
			}
			if stA := existingModelState(a, modelKey); stA != nil && stA.Unavailable {
				t.Fatalf("transient 429 affected recovered peer a model state: %+v", stA)
			}

			_, quotaChanged := ApplyCredentialResultToAccountGroup(b2, []*Auth{a}, Result{
				AuthID:          b2.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryAfter,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			}, t4, CredentialResultPolicy{})
			if len(quotaChanged) != 0 || b2.Unavailable || existingModelState(b2, modelKey) != nil {
				t.Fatalf("stale quota 429 was not fenced: changed=%v unavail=%v model=%+v", quotaChanged, b2.Unavailable, existingModelState(b2, modelKey))
			}
		})

		for _, sequenced := range []bool{false, true} {
			mode := "timestamped"
			if sequenced {
				mode = "sequenced"
			}
			t.Run("manager MarkResult/"+mode+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				now := time.Now()
				t1 := now.Add(-20 * time.Second)
				t2 := now.Add(-10 * time.Second)
				t3 := now.Add(-5 * time.Second)
				model := "claude-transient-fence-mgr-" + uuid.NewString()
				modelKey := canonicalModelKey(model)
				targetModelKey := ""
				if !tc.credentialScope {
					targetModelKey = modelKey
				}
				makeAuth := newGroup("transient-fence-mgr", now.Add(-time.Hour))
				a := makeAuth("a", 0)
				b := makeAuth("b", time.Minute)
				c := makeAuth("c", 2*time.Minute)

				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				for _, auth := range []*Auth{a, b, c} {
					if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
						t.Fatalf("Register(%s): %v", auth.ID, errReg)
					}
				}

				var seq2, seq3 uint64
				if sequenced {
					seq2 = manager.NextExecutionSeq()
					seq3 = manager.NextExecutionSeq()
				}
				manager.mu.Lock()
				if sequenced {
					manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), targetModelKey, tc.credentialScope, seq3, seq3, time.Time{}, time.Time{}, now)
				} else {
					manager.releaseAccountGroupQuotaLocked(accountGroupKey(a), targetModelKey, tc.credentialScope, 0, 0, t3, t2, now)
				}
				manager.mu.Unlock()

				transientRes := Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					ExecutionSeq:    seq2,
					Success:         false,
					CredentialScope: false,
					RetryAfter:      &retryAfter,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeTransientRateLimit, Message: "transient capacity"},
				}
				quotaRes := Result{
					AuthID:          c.ID,
					Provider:        "claude",
					Model:           model,
					ExecutionSeq:    seq2,
					Success:         false,
					CredentialScope: false,
					RetryAfter:      &retryAfter,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
				}
				if !sequenced {
					transientRes.StartedAt = t1
					transientRes.ObservedAt = t1
					quotaRes.StartedAt = t1
					quotaRes.ObservedAt = t1
				}

				manager.MarkResult(ctx, transientRes)
				stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
				if stB == nil || !stB.Unavailable || !stB.NextRetryAfter.After(now) {
					t.Fatalf("transient 429 was suppressed by manager recovery fence: %+v", stB)
				}
				if gotA := mustAccountGroupAuth(t, manager, a.ID); gotA.Unavailable {
					t.Fatalf("transient 429 affected peer a: unavail=%v", gotA.Unavailable)
				}

				manager.MarkResult(ctx, quotaRes)
				gotC := mustAccountGroupAuth(t, manager, c.ID)
				if gotC.Unavailable || existingModelState(gotC, modelKey) != nil {
					t.Fatalf("stale quota 429 was not fenced: unavail=%v model=%+v", gotC.Unavailable, existingModelState(gotC, modelKey))
				}
			})
		}

		t.Run("manager MarkResult/propagated verify/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now()
			model := "claude-transient-fence-prop-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("transient-fence-prop", now.Add(-time.Hour))
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)
			c := makeAuth("c", 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b, c} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
			})

			gotB := mustAccountGroupAuth(t, manager, b.ID)
			if tc.credentialScope {
				if gotB.quotaResetSeq != seq3 {
					t.Fatalf("sibling b did not receive propagated credential quotaResetSeq=%d: got %d", seq3, gotB.quotaResetSeq)
				}
			} else if stB := existingModelState(gotB, modelKey); stB == nil || stB.quotaResetSeq != seq3 {
				t.Fatalf("sibling b did not receive propagated model quotaResetSeq=%d: got %+v", seq3, stB)
			}

			manager.MarkResult(ctx, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeTransientRateLimit, Message: "transient capacity"},
			})
			stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
			if stB == nil || !stB.Unavailable || !stB.NextRetryAfter.After(now) {
				t.Fatalf("transient 429 was suppressed by propagated verify fence: %+v", stB)
			}
			if gotA := mustAccountGroupAuth(t, manager, a.ID); gotA.Unavailable {
				t.Fatalf("transient 429 affected verified peer a: unavail=%v", gotA.Unavailable)
			}

			manager.MarkResult(ctx, Result{
				AuthID:          c.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})
			gotC := mustAccountGroupAuth(t, manager, c.ID)
			if stC := existingModelState(gotC, modelKey); gotC.Unavailable || (stC != nil && stC.Unavailable) {
				t.Fatalf("stale quota 429 was not fenced by propagated verify: unavail=%v model=%+v", gotC.Unavailable, stC)
			}
		})
	}
}

func TestAccountGroupIndependentModelExpiryDoesNotAdvanceQuotaFence(t *testing.T) {
	retryShort := 2 * time.Minute
	retryLong := 5 * time.Minute

	t.Run("model-level 503 expiry after expired copied quota does not fence peer 429", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-indep-expiry-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		})

		expiredQuota := time.Now().Add(-2 * time.Second)
		manager.mu.Lock()
		for _, id := range []string{pool.aPrimary, pool.aStandby} {
			if st := existingModelState(manager.auths[id], modelKey); st != nil {
				st.Quota.NextRecoverAt = expiredQuota
				st.NextRetryAfter = expiredQuota
			}
		}
		// The group's retained copy of the quota expires at the same moment as the per-login copies.
		for _, gs := range manager.accountGroupQuotas {
			if entry := gs.models[modelKey]; entry != nil {
				entry.cooldown.NextRecoverAt = expiredQuota
			}
		}
		manager.mu.Unlock()

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq3,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model 503"},
		})

		expired503 := time.Now().Add(-time.Second)
		manager.mu.Lock()
		if stB := existingModelState(manager.auths[pool.aStandby], modelKey); stB != nil {
			stB.NextRetryAfter = expired503
			stB.nonQuotaCooldownUntil = expired503
			stB.nonCapacityCooldownUntil = expired503
			stB.nonAuthNonQuotaCooldownUntil = expired503
			stB.nonAuthNonCapacityCooldownUntil = expired503
		}
		manager.mu.Unlock()

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq4,
			Success:      true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stB == nil || stB.quotaResetSeq != seq1 || stB.cooldownExpiredSeq != seq3 {
			t.Fatalf("standby model watermarks after 503 expiry = %+v, want quotaResetSeq=%d cooldownExpiredSeq=%d", stB, seq1, seq3)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "peer model quota after seq1"},
		})
		stA := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
		stB = existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stA == nil || !stA.Quota.Exceeded || stB == nil || !stB.Quota.Exceeded {
			t.Fatalf("genuine peer model 429 (seq2=%d) was fenced by sibling 503 expiry (seq3=%d): a=%+v b=%+v", seq2, seq3, stA, stB)
		}
	})

	t.Run("auth-level 503 expiry after expired copied credential quota does not fence peer 429", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-indep-expiry-cred-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		expiredQuota := time.Now().Add(-2 * time.Second)
		manager.mu.Lock()
		for _, id := range []string{pool.aPrimary, pool.aStandby} {
			if a := manager.auths[id]; a != nil {
				a.Quota.NextRecoverAt = expiredQuota
				a.NextRetryAfter = expiredQuota
			}
		}
		manager.mu.Unlock()

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: seq3,
			Success:      false,
			RetryAfter:   &retryShort,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "auth 503"},
		})

		expired503 := time.Now().Add(-time.Second)
		manager.mu.Lock()
		if b := manager.auths[pool.aStandby]; b != nil {
			b.NextRetryAfter = expired503
			b.credentialRetryAfter = expired503
			b.nonAuthCredentialRetryAfter = expired503
			b.nonQuotaCooldownUntil = expired503
		}
		manager.mu.Unlock()

		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:       pool.aStandby,
			Provider:     "claude",
			ExecutionSeq: seq4,
			Success:      true,
		})

		gotB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if gotB.quotaResetSeq != seq1 || gotB.cooldownExpiredSeq != seq3 {
			t.Fatalf("standby auth watermarks after 503 expiry = (quotaResetSeq=%d cooldownExpiredSeq=%d), want (%d, %d)", gotB.quotaResetSeq, gotB.cooldownExpiredSeq, seq1, seq3)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "peer cred quota after seq1"},
		})
		gotA := mustAccountGroupAuth(t, manager, pool.aPrimary)
		gotB = mustAccountGroupAuth(t, manager, pool.aStandby)
		if !gotA.Quota.Exceeded || !gotB.Quota.Exceeded {
			t.Fatalf("genuine peer credential 429 (seq2=%d) was fenced by sibling 503 expiry (seq3=%d): a=%+v b=%+v", seq2, seq3, gotA.Quota, gotB.Quota)
		}
	})
}

func TestAccountGroupReporterCloudflareChallengeNotSharedAsQuotaDuration(t *testing.T) {
	retryOneMinute := time.Minute

	t.Run("manager model-scoped 429 on challenge-blocked reporter shares only quota window", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-cf-reporter-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		for range 9 {
			manager.MarkResult(ctx, Result{
				AuthID:       pool.aPrimary,
				Provider:     "claude",
				Model:        model,
				ExecutionSeq: manager.NextExecutionSeq(),
				Success:      false,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			})
		}
		cfBefore := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
		if cfBefore == nil || !cfBefore.Quota.Exceeded || cfBefore.Quota.Reason != "cloudflare challenge" || !cfBefore.Quota.NextRecoverAt.After(time.Now().Add(3*time.Minute)) {
			t.Fatalf("expected >3m cloudflare challenge cooldown on reporter, got %+v", cfBefore)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryOneMinute,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		})

		now := time.Now()
		stA := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
		if stA == nil || !stA.Quota.Exceeded || stA.Quota.Reason != "quota" || !stA.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) {
			t.Fatalf("reporter quota state absorbed challenge duration: %+v", stA)
		}
		if !stA.NextRetryAfter.After(now.Add(3 * time.Minute)) {
			t.Fatalf("reporter lost longer challenge retry deadline: %+v", stA)
		}
		if stA.NonQuota == nil || stA.NonQuota.Challenge.Reason != "cloudflare challenge" || !stA.NonQuota.Challenge.NextRecoverAt.After(now.Add(3*time.Minute)) {
			t.Fatalf("reporter did not retain challenge in NonQuota: %+v", stA.NonQuota)
		}

		stB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" ||
			!stB.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) || !stB.NextRetryAfter.Before(now.Add(2*time.Minute)) {
			t.Fatalf("healthy sibling inherited challenge duration: %+v", stB)
		}
	})

	t.Run("standalone ApplyCredentialResultToAccountGroup separates challenge from shared model quota", func(t *testing.T) {
		base := time.Date(2026, time.January, 13, 12, 0, 0, 0, time.UTC)
		t0 := base
		t1 := base.Add(5 * time.Second)
		wantQuotaUntil := t1.Add(retryOneMinute)
		model := "claude-cf-reporter-standalone-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		a := claudeLoginAuth("cf-standalone-a-"+uuid.NewString(), accountID, base)
		b := claudeLoginAuth("cf-standalone-b-"+uuid.NewString(), accountID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgID
		b.Metadata["organization_uuid"] = orgID

		for range 9 {
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:   a.ID,
				Provider: "claude",
				Model:    model,
				Success:  false,
				Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			}, t0, CredentialResultPolicy{})
		}
		cfBefore := existingModelState(a, modelKey)
		if cfBefore == nil || !cfBefore.Quota.Exceeded || cfBefore.Quota.Reason != "cloudflare challenge" || !cfBefore.Quota.NextRecoverAt.After(t0.Add(3*time.Minute)) {
			t.Fatalf("expected >3m cloudflare challenge cooldown on a, got %+v", cfBefore)
		}
		challengeUntil := cfBefore.Quota.NextRecoverAt

		_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryOneMinute,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
		}, t1, CredentialResultPolicy{})
		stA := existingModelState(a, modelKey)
		if stA == nil || !stA.Quota.NextRecoverAt.Equal(wantQuotaUntil) || !stA.NextRetryAfter.Equal(challengeUntil) {
			t.Fatalf("reporter state = %+v, want quotaUntil=%v retryAfter=%v", stA, wantQuotaUntil, challengeUntil)
		}
		stB := existingModelState(b, modelKey)
		if len(changed) != 1 || changed[0] != b || stB == nil || !stB.Quota.NextRecoverAt.Equal(wantQuotaUntil) || !stB.NextRetryAfter.Equal(wantQuotaUntil) {
			t.Fatalf("sibling state = (changed=%v state=%+v), want [b] with deadline %v", changed, stB, wantQuotaUntil)
		}
	})

	t.Run("manager credential-scoped 429 on challenge-blocked reporter shares only quota window", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-cf-reporter-cred-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		for range 9 {
			manager.MarkResult(ctx, Result{
				AuthID:       pool.aPrimary,
				Provider:     "claude",
				Model:        model,
				ExecutionSeq: manager.NextExecutionSeq(),
				Success:      false,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			})
		}
		cfBefore := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
		if cfBefore == nil || !cfBefore.Quota.Exceeded || cfBefore.Quota.Reason != "cloudflare challenge" || !cfBefore.Quota.NextRecoverAt.After(time.Now().Add(3*time.Minute)) {
			t.Fatalf("expected >3m cloudflare challenge cooldown on reporter, got %+v", cfBefore)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryOneMinute,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		now := time.Now()
		gotB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !gotB.Quota.Exceeded || gotB.Quota.Reason != "credential_quota" || !gotB.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) {
			t.Fatalf("healthy sibling inherited challenge duration in credential quota: %+v", gotB.Quota)
		}
		stA := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
		if stA == nil || !stA.NextRetryAfter.After(now.Add(3*time.Minute)) {
			t.Fatalf("reporter lost longer challenge retry deadline: %+v", stA)
		}
	})
}

func TestAccountGroupFileSnapshotPreservesNonQuotaRecordedSeq(t *testing.T) {
	base := time.Date(2026, time.January, 14, 12, 0, 0, 0, time.UTC)
	retryShort := 2 * time.Minute
	retryLong := 30 * time.Minute

	for _, tc := range []struct {
		name             string
		expireBeforeDrop bool
	}{
		{name: "active 503 survives file snapshot beneath copied credential quota", expireBeforeDrop: false},
		{name: "503 expiring after file snapshot and before verify promotes cooldownExpiredSeq", expireBeforeDrop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-snapshot-nonquota-seq-" + uuid.NewString()
			accountID := uuid.NewString()
			orgID := uuid.NewString()
			a := claudeLoginAuth("snapshot-a-"+uuid.NewString(), accountID, base)
			b := claudeLoginAuth("snapshot-b-"+uuid.NewString(), accountID, base.Add(time.Minute))
			a.Metadata["organization_uuid"] = orgID
			b.Metadata["organization_uuid"] = orgID

			reloadStore := &antigravityReloadTestStore{items: []*Auth{a.Clone(), b.Clone()}}
			manager := NewManager(reloadStore, &RoundRobinSelector{}, nil)
			if errLoad := manager.Load(ctx); errLoad != nil {
				t.Fatalf("initial Load: %v", errLoad)
			}

			pre503Seq := manager.NextExecutionSeq()
			seq503 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:       b.ID,
				Provider:     "claude",
				ExecutionSeq: seq503,
				Success:      false,
				RetryAfter:   &retryShort,
				Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "auth 503"},
			})

			post503Seq := manager.NextExecutionSeq()
			seq429 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				CredentialScope: true,
				ExecutionSeq:    seq429,
				Success:         false,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
			})

			for _, login := range []*Auth{a, b} {
				snapshot := login.Clone()
				snapshot.BindFileSnapshot(login.ID+".json", []byte(login.ID))
				if _, errReload := manager.Update(WithSkipPersist(ctx), snapshot); errReload != nil {
					t.Fatalf("file snapshot reload: %v", errReload)
				}
			}
			bReload := mustAccountGroupAuth(t, manager, b.ID)
			if bReload.nonQuotaCooldownRecordedSeq != seq503 || bReload.quotaRecordedSeq != seq429 {
				t.Fatalf("file snapshot lost recorded sequences: nonQuotaSeq=%d (want %d) quotaSeq=%d (want %d)",
					bReload.nonQuotaCooldownRecordedSeq, seq503, bReload.quotaRecordedSeq, seq429)
			}

			expireB503 := func(clearNextRetry bool) {
				expired := time.Now().Add(-time.Second)
				manager.mu.Lock()
				liveB := manager.auths[b.ID]
				if liveB != nil {
					if clearNextRetry {
						liveB.NextRetryAfter = expired
					}
					liveB.nonQuotaCooldownUntil = expired
					liveB.credentialRetryAfter = expired
					liveB.nonAuthCredentialRetryAfter = expired
				}
				manager.mu.Unlock()
			}

			if tc.expireBeforeDrop {
				expireB503(false)
			}

			verifySeq := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      verifySeq,
				Success:           true,
				OperatorVerify:    true,
				CompletedResponse: true,
			})

			bAfter := mustAccountGroupAuth(t, manager, b.ID)
			if tc.expireBeforeDrop {
				if bAfter.Unavailable || bAfter.Quota.Exceeded || bAfter.cooldownExpiredSeq != seq503 {
					t.Fatalf("standby after reload+expiry+verify = (unavail=%v quota=%+v expiredSeq=%d), want expiredSeq=%d",
						bAfter.Unavailable, bAfter.Quota, bAfter.cooldownExpiredSeq, seq503)
				}
			} else {
				if !bAfter.Unavailable || bAfter.Quota.Exceeded ||
					bAfter.cooldownRecordedSeq != seq503 || bAfter.quotaRecordedSeq != 0 || bAfter.nonQuotaCooldownRecordedSeq != seq503 {
					t.Fatalf("standby after reload+verify = (unavail=%v quota=%+v cooldownSeq=%d quotaSeq=%d nonQuotaSeq=%d), want seq=%d",
						bAfter.Unavailable, bAfter.Quota, bAfter.cooldownRecordedSeq, bAfter.quotaRecordedSeq, bAfter.nonQuotaCooldownRecordedSeq, seq503)
				}
				expireB503(true)
			}

			manager.MarkResult(ctx, Result{
				AuthID:       b.ID,
				Provider:     "claude",
				ExecutionSeq: pre503Seq,
				Success:      false,
				RetryAfter:   &retryLong,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 forbidden"},
			})
			afterStale := mustAccountGroupAuth(t, manager, b.ID)
			if tc.expireBeforeDrop {
				if afterStale.Unavailable || afterStale.Quota.Exceeded || afterStale.LastError != nil {
					t.Fatalf("stale pre-503 auth 403 blocked standby after reload: unavail=%v quota=%+v err=%+v",
						afterStale.Unavailable, afterStale.Quota, afterStale.LastError)
				}
			} else if afterStale.NextRetryAfter.After(time.Now()) || (afterStale.LastError != nil && afterStale.LastError.HTTPStatus == http.StatusForbidden) {
				t.Fatalf("stale pre-503 auth 403 blocked standby after reload: nextRetry=%v err=%+v",
					afterStale.NextRetryAfter, afterStale.LastError)
			}

			manager.MarkResult(ctx, Result{
				AuthID:       b.ID,
				Provider:     "claude",
				ExecutionSeq: post503Seq,
				Success:      false,
				RetryAfter:   &retryLong,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "post-503 forbidden"},
			})
			afterFresh := mustAccountGroupAuth(t, manager, b.ID)
			if !afterFresh.Unavailable || afterFresh.LastError == nil || afterFresh.LastError.HTTPStatus != http.StatusForbidden {
				t.Fatalf("post-503 auth 403 was dropped after reload: unavail=%v err=%+v",
					afterFresh.Unavailable, afterFresh.LastError)
			}
		})
	}
}

func TestAccountGroupInheritCooldownsWhenCoolingEnabled(t *testing.T) {
	base := time.Date(2026, time.January, 13, 12, 0, 0, 0, time.UTC)
	retryAfter := 5 * time.Minute

	newGroup := func(prefix string) func(label string, offset time.Duration, disableCooling *bool) *Auth {
		accountID := uuid.NewString()
		orgID := uuid.NewString()
		return func(label string, offset time.Duration, disableCooling *bool) *Auth {
			auth := claudeLoginAuth(prefix+"-"+label+"-"+uuid.NewString(), accountID, base.Add(offset))
			auth.Metadata["organization_uuid"] = orgID
			if disableCooling != nil {
				auth.Metadata["disable_cooling"] = *disableCooling
			}
			return auth
		}
	}
	boolPtr := func(v bool) *bool { return &v }

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("per-login disable_cooling true to false via Manager.Update/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-inherit-enable-update-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("inherit-enable-update")
			a := makeAuth("a", 0, nil)
			b := makeAuth("b", time.Minute, boolPtr(true))

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			gotBBefore := mustAccountGroupAuth(t, manager, b.ID)
			if gotBBefore.Unavailable || gotBBefore.Quota.Exceeded {
				t.Fatalf("cooling-exempt login b unexpectedly inherited quota: unavail=%v quota=%+v", gotBBefore.Unavailable, gotBBefore.Quota)
			}
			if stB := existingModelState(gotBBefore, modelKey); stB != nil && stB.Quota.Exceeded {
				t.Fatalf("cooling-exempt login b unexpectedly inherited model quota: %+v", stB)
			}

			updatedB := gotBBefore.Clone()
			updatedB.Metadata["disable_cooling"] = false
			if _, errUpd := manager.Update(WithSkipPersist(ctx), updatedB); errUpd != nil {
				t.Fatalf("Update(b): %v", errUpd)
			}

			gotBAfter := mustAccountGroupAuth(t, manager, b.ID)
			if tc.credentialScope {
				if !gotBAfter.Unavailable || !gotBAfter.Quota.Exceeded || gotBAfter.Quota.Reason != "credential_quota" || !gotBAfter.Quota.NextRecoverAt.After(time.Now()) {
					t.Fatalf("login b did not inherit credential quota after enabling cooling: unavail=%v quota=%+v", gotBAfter.Unavailable, gotBAfter.Quota)
				}
			} else if stB := existingModelState(gotBAfter, modelKey); stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" || !stB.Quota.NextRecoverAt.After(time.Now()) {
				t.Fatalf("login b did not inherit model quota after enabling cooling: %+v", stB)
			}
		})

		t.Run("global disable-cooling true to false via SetConfigSnapshot/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-inherit-enable-global-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("inherit-enable-global")
			a := makeAuth("a", 0, boolPtr(false))
			b := makeAuth("b", time.Minute, nil)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}
			_ = manager.SetConfigSnapshot(&internalconfig.Config{DisableCooling: true})

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			})

			gotBBefore := mustAccountGroupAuth(t, manager, b.ID)
			if gotBBefore.Unavailable || gotBBefore.Quota.Exceeded {
				t.Fatalf("default login b unexpectedly cooled under global disable-cooling: unavail=%v quota=%+v", gotBBefore.Unavailable, gotBBefore.Quota)
			}
			if stB := existingModelState(gotBBefore, modelKey); stB != nil && stB.Quota.Exceeded {
				t.Fatalf("default login b unexpectedly cooled model under global disable-cooling: %+v", stB)
			}

			if changed := manager.SetConfigSnapshot(&internalconfig.Config{DisableCooling: false}); !changed {
				t.Fatal("SetConfigSnapshot(DisableCooling: false) reported no cooldown change")
			}

			gotBAfter := mustAccountGroupAuth(t, manager, b.ID)
			if gotBAfter.Generation <= gotBBefore.Generation {
				t.Fatalf("login b generation did not advance: before=%d after=%d", gotBBefore.Generation, gotBAfter.Generation)
			}
			if tc.credentialScope {
				if !gotBAfter.Unavailable || !gotBAfter.Quota.Exceeded || gotBAfter.Quota.Reason != "credential_quota" || !gotBAfter.Quota.NextRecoverAt.After(time.Now()) {
					t.Fatalf("login b did not inherit credential quota after disabling global disable-cooling: unavail=%v quota=%+v", gotBAfter.Unavailable, gotBAfter.Quota)
				}
			} else if stB := existingModelState(gotBAfter, modelKey); stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" || !stB.Quota.NextRecoverAt.After(time.Now()) {
				t.Fatalf("login b did not inherit model quota after disabling global disable-cooling: %+v", stB)
			}
		})
	}
}

func TestAccountGroupExpiredModelWrapPreservesQuotaOnlyWatermark(t *testing.T) {
	retryShort := 2 * time.Minute
	retryLong := 5 * time.Minute

	for _, tc := range []struct {
		name               string
		hasPriorModelState bool
	}{
		{name: "no prior model state on sibling", hasPriorModelState: false},
		{name: "existing model state on sibling", hasPriorModelState: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-wrap-watermark-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

			if tc.hasPriorModelState {
				seq0 := manager.NextExecutionSeq()
				manager.MarkResult(ctx, Result{
					AuthID:       pool.aStandby,
					Provider:     "claude",
					Model:        model,
					ExecutionSeq: seq0,
					Success:      true,
				})
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: true,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
			})

			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          pool.aStandby,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq3,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryShort,
				Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model unavailable"},
			})

			wrappedB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
			if wrappedB == nil || !wrappedB.credentialQuotaPropagated || wrappedB.credentialQuotaWrapSeq != seq1 || wrappedB.cooldownRecordedSeq != seq3 || wrappedB.credentialQuotaShadow == nil {
				t.Fatalf("standby model state missing expected wrap watermark (wrapSeq=%d cooldownSeq=%d): %+v", seq1, seq3, wrappedB)
			}

			expired := time.Now().Add(-2 * time.Second)
			manager.mu.Lock()
			for _, id := range []string{pool.aPrimary, pool.aStandby} {
				auth := manager.auths[id]
				auth.Quota.NextRecoverAt = expired
				auth.NextRetryAfter = expired
				if st := existingModelState(auth, modelKey); st != nil {
					st.Quota.NextRecoverAt = expired
					st.NextRetryAfter = expired
					st.nonQuotaCooldownUntil = expired
					if st.credentialQuotaShadow != nil {
						st.credentialQuotaShadow.NextRetryAfter = expired
						st.credentialQuotaShadow.nonQuotaCooldownUntil = expired
					}
				}
			}
			manager.mu.Unlock()

			seq4 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          pool.aStandby,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq4,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryShort,
				Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "post-expiry 503"},
			})

			normalizedB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
			if normalizedB == nil || normalizedB.credentialQuotaWrapResetSeq != seq1 || normalizedB.quotaResetSeq != 0 || normalizedB.cooldownExpiredSeq != seq3 {
				t.Fatalf("expired wrap normalization = %+v, want credentialQuotaWrapResetSeq=%d quotaResetSeq=0 cooldownExpiredSeq=%d", normalizedB, seq1, seq3)
			}

			manager.MarkResult(ctx, Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota"},
			})

			stA := existingModelState(mustAccountGroupAuth(t, manager, pool.aPrimary), modelKey)
			if stA == nil || !stA.Unavailable || !stA.Quota.Exceeded || stA.Quota.Reason != "quota" {
				t.Fatalf("genuine seq2 model quota did not cool primary: %+v", stA)
			}
			gotB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
			if gotB == nil || !gotB.Unavailable || !gotB.Quota.Exceeded || gotB.Quota.Reason != "quota" || gotB.credentialQuotaWrapResetSeq != seq1 || gotB.quotaResetSeq != 0 {
				t.Fatalf("genuine seq2 model quota did not cool standby with credentialQuotaWrapResetSeq=%d: %+v", seq1, gotB)
			}
		})
	}
}

func TestAccountGroupRecoveryFenceImportClearsSupersededQuotas(t *testing.T) {
	base := time.Date(2026, time.January, 14, 12, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(10 * time.Second)
	t2 := base.Add(20 * time.Second)
	t3 := base.Add(30 * time.Second)
	t4 := base.Add(40 * time.Second)
	t5 := base.Add(50 * time.Second)
	retryLong := 2 * time.Hour
	retryShort := 30 * time.Minute
	policy := CredentialResultPolicy{}

	newPair := func(prefix string) (accountUUID, orgUUID string, a, b *Auth) {
		accountUUID = uuid.NewString()
		orgUUID = uuid.NewString()
		a = claudeLoginAuth(prefix+"-a-"+uuid.NewString(), accountUUID, base)
		b = claudeLoginAuth(prefix+"-b-"+uuid.NewString(), accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID
		return accountUUID, orgUUID, a, b
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		for _, withIndependent := range []bool{false, true} {
			suffix := "plain quota"
			if withIndependent {
				suffix = "with independent non-quota"
			}
			t.Run("restored pre-verification quota/"+tc.name+"/"+suffix, func(t *testing.T) {
				accountUUID, orgUUID, a, b := newPair("fence-import")
				model := "claude-fence-import-" + uuid.NewString()
				modelKey := canonicalModelKey(model)

				if withIndependent {
					indepErr := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model unavailable"}
					if tc.credentialScope {
						indepErr = &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"}
					}
					ApplyCredentialFeedback(b, Result{
						AuthID:          b.ID,
						Provider:        "claude",
						Model:           model,
						Success:         false,
						CredentialScope: tc.credentialScope,
						RetryAfter:      &retryShort,
						StartedAt:       t0,
						ObservedAt:      t0,
						Error:           indepErr,
					}, t0, policy)
				}
				ApplyCredentialFeedback(b, Result{
					AuthID:          b.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryLong,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-verify quota"},
				}, t1, policy)

				records := CredentialCooldowns(b, t1, false)
				encoded, errMarshal := json.Marshal(records)
				if errMarshal != nil {
					t.Fatalf("json.Marshal(records): %v", errMarshal)
				}
				var decoded []CooldownStateRecord
				if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
					t.Fatalf("json.Unmarshal(records): %v", errUnmarshal)
				}
				restoredB := claudeLoginAuth(b.ID, accountUUID, base.Add(time.Minute))
				restoredB.Metadata["organization_uuid"] = orgUUID
				RestoreCredentialCooldowns(restoredB, decoded, t1, false)

				ApplyCredentialFeedback(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryLong,
					StartedAt:       t0,
					ObservedAt:      t1,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-verify quota"},
				}, t1, policy)
				ApplyCredentialFeedback(a, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: tc.credentialScope,
					StartedAt:         t2,
					ObservedAt:        t3,
				}, t3, policy)

				memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(restoredB, []*Auth{a}, t4, policy)
				if !memberChanged || len(changedPeers) != 0 {
					t.Fatalf("reconcile = (memberChanged=%v, changedPeers=%d), want (true, 0)", memberChanged, len(changedPeers))
				}
				if tc.credentialScope {
					if restoredB.Quota.Exceeded || !restoredB.QuotaResetAt.Equal(t2) {
						t.Fatalf("restoredB credential quota not cleared with fence %v: quota=%+v resetAt=%v", t2, restoredB.Quota, restoredB.QuotaResetAt)
					}
					if withIndependent {
						if !restoredB.Unavailable || !restoredB.nonQuotaCooldownUntil.After(t4) {
							t.Fatalf("restoredB lost independent credential failure: unavail=%v nonQuotaUntil=%v", restoredB.Unavailable, restoredB.nonQuotaCooldownUntil)
						}
					} else if restoredB.Unavailable {
						t.Fatalf("restoredB stayed unavailable after plain quota strip: %+v", restoredB.LastError)
					}
				} else {
					stB := existingModelState(restoredB, modelKey)
					if stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) {
						t.Fatalf("restoredB model quota not cleared with fence %v: %+v", t2, stB)
					}
					if withIndependent {
						if !stB.Unavailable || !stB.nonQuotaCooldownUntil.After(t4) || stB.NonQuota == nil || stB.NonQuota.Error == nil || stB.NonQuota.Error.StatusCode() != http.StatusServiceUnavailable {
							t.Fatalf("restoredB lost independent model 503: %+v", stB)
						}
					} else if stB.Unavailable {
						t.Fatalf("restoredB model stayed unavailable after plain quota strip: %+v", stB)
					}
				}
			})
		}

		t.Run("newer quota preserved and propagated/"+tc.name, func(t *testing.T) {
			_, _, a, b := newPair("fence-import-newer")
			model := "claude-fence-import-newer-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			ApplyCredentialFeedback(a, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				StartedAt:       t0,
				ObservedAt:      t1,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "older quota"},
			}, t1, policy)
			ApplyCredentialFeedback(a, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
				StartedAt:         t2,
				ObservedAt:        t3,
			}, t3, policy)
			ApplyCredentialFeedback(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				StartedAt:       t3.Add(time.Second),
				ObservedAt:      t4,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "newer quota"},
			}, t4, policy)

			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t5, policy)
			if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != a {
				t.Fatalf("reconcile = (memberChanged=%v, changedPeers=%v), want (true, [a])", memberChanged, changedPeers)
			}
			if tc.credentialScope {
				if !b.Quota.Exceeded || !a.Quota.Exceeded || !b.QuotaResetAt.Equal(t2) {
					t.Fatalf("newer credential quota not preserved/propagated: b=%+v bReset=%v a=%+v", b.Quota, b.QuotaResetAt, a.Quota)
				}
			} else {
				stB := existingModelState(b, modelKey)
				stA := existingModelState(a, modelKey)
				if stB == nil || !stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) || stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("newer model quota not preserved/propagated: b=%+v a=%+v", stB, stA)
				}
			}
		})
	}

	t.Run("wrapped model shadow stripped while newer credential quota propagates", func(t *testing.T) {
		_, _, a, b := newPair("fence-import-shadow")
		model := "claude-fence-import-shadow-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		ApplyCredentialFeedback(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			StartedAt:       t0,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "older model quota"},
		}, t1, policy)
		ApplyCredentialFeedback(a, Result{
			AuthID:     a.ID,
			Provider:   "claude",
			Model:      model,
			Success:    true,
			StartedAt:  t2,
			ObservedAt: t3,
		}, t3, policy)

		ApplyCredentialFeedback(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			StartedAt:       t0,
			ObservedAt:      t1,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "older model quota"},
		}, t1, policy)
		ApplyCredentialFeedback(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryLong,
			StartedAt:       t3.Add(time.Second),
			ObservedAt:      t4,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "newer credential quota"},
		}, t4, policy)

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t5, policy)
		if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != a {
			t.Fatalf("reconcile = (memberChanged=%v, changedPeers=%v), want (true, [a])", memberChanged, changedPeers)
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.credentialQuotaShadow != nil || !stB.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("superseded model shadow not stripped with fence %v: %+v", t2, stB)
		}
		if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !a.Quota.Exceeded || a.Quota.Reason != "credential_quota" {
			t.Fatalf("newer credential quota lost or not propagated: b=%+v a=%+v", b.Quota, a.Quota)
		}
	})
}

func TestAccountGroupIdentityChangeDiscardsOldAccountQuota(t *testing.T) {
	base := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)

	newLogin := func(id, accountUUID, orgUUID string, offset time.Duration) *Auth {
		auth := claudeLoginAuth(id, accountUUID, base.Add(offset))
		auth.Metadata["organization_uuid"] = orgUUID
		return auth
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("fresh replacement auth switches account/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-identity-switch-acct-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, orgA := uuid.NewString(), uuid.NewString()
			accountB, orgB := uuid.NewString(), uuid.NewString()
			a1 := newLogin("identity-a1-"+uuid.NewString(), accountA, orgA, 0)
			b1 := newLogin("identity-b1-"+uuid.NewString(), accountB, orgB, time.Minute)
			a2 := newLogin("identity-a2-"+uuid.NewString(), accountA, orgA, 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, b1} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			retryHour := time.Hour
			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account A quota"},
			})

			replacement := newLogin(a1.ID, accountB, orgB, 3*time.Minute)
			if _, errUpd := manager.Update(WithSkipPersist(ctx), replacement); errUpd != nil {
				t.Fatalf("Update(replacement): %v", errUpd)
			}

			gotA1 := mustAccountGroupAuth(t, manager, a1.ID)
			gotB1 := mustAccountGroupAuth(t, manager, b1.ID)
			for label, got := range map[string]*Auth{"a1": gotA1, "b1": gotB1} {
				if got.Unavailable || got.Quota.Exceeded {
					t.Fatalf("%s unexpectedly carried old account quota: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && (st.Unavailable || st.Quota.Exceeded) {
					t.Fatalf("%s unexpectedly carried old account model quota: %+v", label, st)
				}
			}

			if _, errReg := manager.Register(WithSkipPersist(ctx), a2); errReg != nil {
				t.Fatalf("Register(a2): %v", errReg)
			}
			gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
			if tc.credentialScope {
				if !gotA2.Unavailable || !gotA2.Quota.Exceeded || gotA2.Quota.Reason != "credential_quota" {
					t.Fatalf("new account A login a2 did not inherit retained quota: unavail=%v quota=%+v", gotA2.Unavailable, gotA2.Quota)
				}
			} else if stA2 := existingModelState(gotA2, modelKey); stA2 == nil || !stA2.Unavailable || !stA2.Quota.Exceeded || stA2.Quota.Reason != "quota" {
				t.Fatalf("new account A login a2 did not inherit retained model quota: %+v", stA2)
			}
		})

		t.Run("cloned auth switches organization/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-identity-switch-org-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, org1, org2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
			a1 := newLogin("identity-org-a1-"+uuid.NewString(), accountA, org1, 0)
			b1 := newLogin("identity-org-b1-"+uuid.NewString(), accountA, org2, time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, b1} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			retryHour := time.Hour
			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "org1 quota"},
			})

			switched := mustAccountGroupAuth(t, manager, a1.ID)
			switched.Metadata["organization_uuid"] = org2
			if _, errUpd := manager.Update(WithSkipPersist(ctx), switched); errUpd != nil {
				t.Fatalf("Update(switched org): %v", errUpd)
			}

			gotA1 := mustAccountGroupAuth(t, manager, a1.ID)
			gotB1 := mustAccountGroupAuth(t, manager, b1.ID)
			for label, got := range map[string]*Auth{"a1": gotA1, "b1": gotB1} {
				if got.Unavailable || got.Quota.Exceeded {
					t.Fatalf("%s unexpectedly carried org1 quota into org2: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && (st.Unavailable || st.Quota.Exceeded) {
					t.Fatalf("%s unexpectedly carried org1 model quota into org2: %+v", label, st)
				}
			}
		})

		t.Run("replacement inherits new account active quota instead of old account quota/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-identity-switch-inherit-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, orgA := uuid.NewString(), uuid.NewString()
			accountB, orgB := uuid.NewString(), uuid.NewString()
			a1 := newLogin("identity-inh-a1-"+uuid.NewString(), accountA, orgA, 0)
			b1 := newLogin("identity-inh-b1-"+uuid.NewString(), accountB, orgB, time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, b1} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			retryTwoHours := 2 * time.Hour
			retryShort := 15 * time.Minute
			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryTwoHours,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account A long quota"},
			})
			manager.MarkResult(ctx, Result{
				AuthID:          b1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryShort,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account B short quota"},
			})

			replacement := newLogin(a1.ID, accountB, orgB, 2*time.Minute)
			if _, errUpd := manager.Update(WithSkipPersist(ctx), replacement); errUpd != nil {
				t.Fatalf("Update(replacement): %v", errUpd)
			}

			now := time.Now()
			cutoff := now.Add(time.Hour)
			gotA1 := mustAccountGroupAuth(t, manager, a1.ID)
			gotB1 := mustAccountGroupAuth(t, manager, b1.ID)
			if tc.credentialScope {
				if !gotA1.Quota.Exceeded || !gotA1.Quota.NextRecoverAt.After(now) || !gotA1.Quota.NextRecoverAt.Before(cutoff) {
					t.Fatalf("a1 did not inherit account B's short credential quota: %+v (cutoff=%v)", gotA1.Quota, cutoff)
				}
				if !gotB1.Quota.Exceeded || !gotB1.Quota.NextRecoverAt.Before(cutoff) {
					t.Fatalf("b1 credential quota was unexpectedly extended by account A: %+v (cutoff=%v)", gotB1.Quota, cutoff)
				}
			} else {
				stA1 := existingModelState(gotA1, modelKey)
				stB1 := existingModelState(gotB1, modelKey)
				if stA1 == nil || !stA1.Quota.Exceeded || !stA1.Quota.NextRecoverAt.After(now) || !stA1.Quota.NextRecoverAt.Before(cutoff) {
					t.Fatalf("a1 did not inherit account B's short model quota: %+v (cutoff=%v)", stA1, cutoff)
				}
				if stB1 == nil || !stB1.Quota.Exceeded || !stB1.Quota.NextRecoverAt.Before(cutoff) {
					t.Fatalf("b1 model quota was unexpectedly extended by account A: %+v (cutoff=%v)", stB1, cutoff)
				}
			}
		})
	}
}

func TestAccountGroupExpiredCredentialWrapUsesIndependentNonQuotaSeq(t *testing.T) {
	retryShort := 2 * time.Minute
	retryLong := 5 * time.Minute

	expireAuthAndModel := func(manager *Manager, modelKey string, ids ...string) {
		expired := time.Now().Add(-2 * time.Second)
		manager.mu.Lock()
		for _, id := range ids {
			auth := manager.auths[id]
			auth.Quota.NextRecoverAt = expired
			auth.NextRetryAfter = expired
			if st := existingModelState(auth, modelKey); st != nil {
				st.Quota.NextRecoverAt = expired
				st.NextRetryAfter = expired
				st.nonQuotaCooldownUntil = expired
				if st.credentialQuotaShadow != nil {
					st.credentialQuotaShadow.NextRetryAfter = expired
					st.credentialQuotaShadow.nonQuotaCooldownUntil = expired
				}
			}
		}
		manager.mu.Unlock()
	}

	t.Run("model 503 wrapped by later credential quota expires naturally", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-wrap-expired-indep-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		seq0 := manager.NextExecutionSeq()
		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model unavailable"},
		})

		seq2 := manager.NextExecutionSeq()
		seq3 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq3,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryLong,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		wrappedB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if wrappedB == nil || !wrappedB.credentialQuotaPropagated || wrappedB.credentialQuotaWrapSeq != seq3 || wrappedB.quotaRecordedSeq != 0 || wrappedB.credentialQuotaShadow == nil {
			t.Fatalf("standby missing expected credential wrap (wrapSeq=%d): %+v", seq3, wrappedB)
		}

		expireAuthAndModel(manager, modelKey, pool.aPrimary, pool.aStandby)

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq0,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "pre-503 forbidden"},
		})
		stAfterStale := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stAfterStale != nil && (stAfterStale.NextRetryAfter.After(time.Now()) || (stAfterStale.LastError != nil && stAfterStale.LastError.HTTPStatus == http.StatusForbidden)) {
			t.Fatalf("stale pre-503 403 was not fenced: %+v", stAfterStale)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aStandby,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "post-503 forbidden"},
		})
		stB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
		if stB == nil || !stB.Unavailable || stB.LastError == nil || stB.LastError.HTTPStatus != http.StatusForbidden || !stB.NextRetryAfter.After(time.Now()) || stB.credentialQuotaWrapResetSeq != seq3 || stB.quotaResetSeq != 0 || stB.cooldownExpiredSeq != seq1 {
			t.Fatalf("valid post-503 403 rejected or watermarks wrong (want credentialQuotaWrapResetSeq=%d quotaResetSeq=0 cooldownExpiredSeq=%d): %+v", seq3, seq1, stB)
		}
	})

	for _, tc := range []struct {
		name      string
		quotaFail bool
	}{
		{name: "accepts seq2 403", quotaFail: false},
		{name: "fences seq2 quota 429", quotaFail: true},
	} {
		t.Run("pure credential wrap without independent non-quota expires naturally/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-wrap-expired-pure-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

			seq0 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:       pool.aStandby,
				Provider:     "claude",
				Model:        model,
				ExecutionSeq: seq0,
				Success:      true,
			})

			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          pool.aPrimary,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq3,
				Success:         false,
				CredentialScope: true,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
			})

			expireAuthAndModel(manager, modelKey, pool.aPrimary, pool.aStandby)

			if tc.quotaFail {
				manager.MarkResult(ctx, Result{
					AuthID:          pool.aStandby,
					Provider:        "claude",
					Model:           model,
					ExecutionSeq:    seq2,
					Success:         false,
					CredentialScope: false,
					RetryAfter:      &retryLong,
					Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "pre-wrap quota"},
				})
				gotB := mustAccountGroupAuth(t, manager, pool.aStandby)
				stB := existingModelState(gotB, modelKey)
				if gotB.Quota.NextRecoverAt.After(time.Now()) || (stB != nil && (stB.NextRetryAfter.After(time.Now()) || stB.Quota.NextRecoverAt.After(time.Now()))) {
					t.Fatalf("stale pre-wrap quota 429 was not fenced: authQuota=%+v model=%+v", gotB.Quota, stB)
				}
			} else {
				manager.MarkResult(ctx, Result{
					AuthID:          pool.aStandby,
					Provider:        "claude",
					Model:           model,
					ExecutionSeq:    seq2,
					Success:         false,
					CredentialScope: false,
					RetryAfter:      &retryShort,
					Error:           &Error{HTTPStatus: http.StatusForbidden, Message: "post-seq0 forbidden"},
				})
				stB := existingModelState(mustAccountGroupAuth(t, manager, pool.aStandby), modelKey)
				if stB == nil || !stB.Unavailable || stB.LastError == nil || stB.LastError.HTTPStatus != http.StatusForbidden || !stB.NextRetryAfter.After(time.Now()) {
					t.Fatalf("model 403 was wrongly fenced by pure credential wrap expiry: %+v", stB)
				}
			}
		})
	}
}

func TestAccountGroupSequenceOnlyRecoveryFenceReportsChangedPeers(t *testing.T) {
	base := time.Date(2026, time.January, 16, 12, 0, 0, 0, time.UTC)
	now := base.Add(10 * time.Minute)
	retryLong := 2 * time.Hour
	policy := CredentialResultPolicy{}

	newGroup := func(prefix string) func(label string, offset time.Duration) *Auth {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		return func(label string, offset time.Duration) *Auth {
			auth := claudeLoginAuth(prefix+"-"+label+"-"+uuid.NewString(), accountUUID, base.Add(offset))
			auth.Metadata["organization_uuid"] = orgUUID
			return auth
		}
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("ApplyAccountGroupQuotaRelease reports healthy peer fence mutation/"+tc.name, func(t *testing.T) {
			model := "claude-seq-fence-rel-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("seq-fence-rel")
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)

			changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b}, model, tc.credentialScope, 3, time.Time{}, time.Time{}, now, policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("first release changed = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if b.quotaResetSeq != 3 {
					t.Fatalf("b.quotaResetSeq = %d, want 3", b.quotaResetSeq)
				}
			} else if stB := existingModelState(b, modelKey); stB == nil || stB.quotaResetSeq != 3 {
				t.Fatalf("b model quotaResetSeq = %+v, want 3", stB)
			}

			repeat := ApplyAccountGroupQuotaRelease(a, []*Auth{b}, model, tc.credentialScope, 3, time.Time{}, time.Time{}, now, policy)
			if len(repeat) != 0 {
				t.Fatalf("repeated release changed = %v, want empty", repeat)
			}

			if !tc.credentialScope {
				bExisting := makeAuth("b-existing", 2*time.Minute)
				bExisting.ModelStates = map[string]*ModelState{modelKey: {Status: StatusActive}}
				changedExisting := ApplyAccountGroupQuotaRelease(a, []*Auth{bExisting}, model, false, 3, time.Time{}, time.Time{}, now, policy)
				if len(changedExisting) != 1 || changedExisting[0] != bExisting {
					t.Fatalf("existing healthy model state release changed = %v, want [bExisting]", changedExisting)
				}
				if st := existingModelState(bExisting, modelKey); st == nil || st.quotaResetSeq != 3 {
					t.Fatalf("bExisting model quotaResetSeq = %+v, want 3", st)
				}
				if repeatExisting := ApplyAccountGroupQuotaRelease(a, []*Auth{bExisting}, model, false, 3, time.Time{}, time.Time{}, now, policy); len(repeatExisting) != 0 {
					t.Fatalf("repeated existing healthy model state release changed = %v, want empty", repeatExisting)
				}
			}
		})

		t.Run("ApplyCredentialResultToAccountGroup returns peer holding fence after verifier removed/"+tc.name, func(t *testing.T) {
			model := "claude-seq-fence-combined-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("seq-fence-combined")
			a := makeAuth("a", 0)
			b := makeAuth("b", time.Minute)

			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota limit"},
			}, now, policy)

			_, changedPeers := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: tc.credentialScope,
			}, now.Add(time.Second), policy)
			if len(changedPeers) != 1 || changedPeers[0] != b {
				t.Fatalf("verify changedPeers = %v, want [b]", changedPeers)
			}

			committedB := b.Clone()
			ApplyCredentialResultToAccountGroup(committedB, nil, Result{
				AuthID:          committedB.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    2,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale pre-verify quota"},
			}, now.Add(2*time.Second), policy)
			if committedB.Unavailable || committedB.Quota.Exceeded {
				t.Fatalf("stale seq2 quota 429 was not fenced after verifier removal: unavail=%v quota=%+v", committedB.Unavailable, committedB.Quota)
			}
			if stB := existingModelState(committedB, modelKey); stB != nil && (stB.Unavailable || stB.Quota.Exceeded) {
				t.Fatalf("stale seq2 model quota 429 was not fenced after verifier removal: %+v", stB)
			}
		})

		t.Run("Inherit and Reconcile report sequence-only fence import/"+tc.name, func(t *testing.T) {
			model := "claude-seq-fence-import-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			makeAuth := newGroup("seq-fence-import")
			a := makeAuth("a", 0)
			if tc.credentialScope {
				a.quotaResetSeq = 3
			} else {
				a.ModelStates = map[string]*ModelState{modelKey: {Status: StatusActive, quotaResetSeq: 3}}
			}

			c := makeAuth("c", time.Minute)
			if !InheritAccountGroupQuotaCooldowns(c, []*Auth{a}, now, policy) {
				t.Fatal("InheritAccountGroupQuotaCooldowns returned false for sequence-only fence import")
			}
			if tc.credentialScope {
				if c.quotaResetSeq != 3 {
					t.Fatalf("c.quotaResetSeq = %d, want 3", c.quotaResetSeq)
				}
			} else if stC := existingModelState(c, modelKey); stC == nil || stC.quotaResetSeq != 3 {
				t.Fatalf("c model quotaResetSeq = %+v, want 3", stC)
			}
			if InheritAccountGroupQuotaCooldowns(c, []*Auth{a}, now, policy) {
				t.Fatal("repeated InheritAccountGroupQuotaCooldowns returned true for unchanged fence")
			}

			d := makeAuth("d", 2*time.Minute)
			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(d, []*Auth{a}, now, policy)
			if !memberChanged || len(changedPeers) != 0 {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (true, [])", memberChanged, changedPeers)
			}
			if tc.credentialScope {
				if d.quotaResetSeq != 3 {
					t.Fatalf("d.quotaResetSeq = %d, want 3", d.quotaResetSeq)
				}
			} else if stD := existingModelState(d, modelKey); stD == nil || stD.quotaResetSeq != 3 {
				t.Fatalf("d model quotaResetSeq = %+v, want 3", stD)
			}
			if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(d, []*Auth{a}, now, policy); memberChanged2 || len(changedPeers2) != 0 {
				t.Fatalf("repeated ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
			}
		})
	}
}

func TestAccountGroupAuthOnlyCloudflareChallengeNotSharedAsQuotaDuration(t *testing.T) {
	retryOneMinute := time.Minute
	policy := CredentialResultPolicy{}

	t.Run("manager MarkResult auth-only 429 on challenge-blocked reporter shares only quota window", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-cf-auth-only-mgr-" + uuid.NewString()
		manager, pool := newAccountGroupManager(t, &RoundRobinSelector{}, model)

		for range 9 {
			manager.MarkResult(ctx, Result{
				AuthID:       pool.aPrimary,
				Provider:     "claude",
				ExecutionSeq: manager.NextExecutionSeq(),
				Success:      false,
				Error:        &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			})
		}
		now := time.Now()
		cfBefore := mustAccountGroupAuth(t, manager, pool.aPrimary)
		if len(cfBefore.ModelStates) != 0 || !cfBefore.Quota.Exceeded || cfBefore.Quota.Reason != "cloudflare challenge" || !cfBefore.Quota.NextRecoverAt.After(now.Add(3*time.Minute)) {
			t.Fatalf("expected >3m auth-only cloudflare challenge cooldown on reporter, got models=%d quota=%+v", len(cfBefore.ModelStates), cfBefore.Quota)
		}

		manager.MarkResult(ctx, Result{
			AuthID:          pool.aPrimary,
			Provider:        "claude",
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryOneMinute,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		})

		now = time.Now()
		gotA := mustAccountGroupAuth(t, manager, pool.aPrimary)
		if !gotA.Quota.Exceeded || gotA.Quota.Reason != "credential_quota" || !gotA.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) {
			t.Fatalf("reporter auth quota absorbed challenge duration: %+v", gotA.Quota)
		}
		if !gotA.NextRetryAfter.After(now.Add(3*time.Minute)) || !gotA.nonQuotaCooldownUntil.After(now.Add(3*time.Minute)) || !gotA.credentialRetryAfter.After(now.Add(3*time.Minute)) {
			t.Fatalf("reporter lost longer challenge deadline: nextRetry=%v nonQuota=%v credRetry=%v", gotA.NextRetryAfter, gotA.nonQuotaCooldownUntil, gotA.credentialRetryAfter)
		}

		gotB := mustAccountGroupAuth(t, manager, pool.aStandby)
		if !gotB.Quota.Exceeded || gotB.Quota.Reason != "credential_quota" || !gotB.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) || !gotB.NextRetryAfter.Before(now.Add(2*time.Minute)) {
			t.Fatalf("sibling cooled beyond genuine 1m quota window: quota=%+v nextRetry=%v", gotB.Quota, gotB.NextRetryAfter)
		}

		manager.MarkResult(ctx, Result{
			AuthID:            pool.aStandby,
			Provider:          "claude",
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		now = time.Now()
		bAfter := mustAccountGroupAuth(t, manager, pool.aStandby)
		if bAfter.Unavailable || bAfter.Quota.Exceeded {
			t.Fatalf("sibling did not recover after operator verify: unavail=%v quota=%+v", bAfter.Unavailable, bAfter.Quota)
		}
		aAfter := mustAccountGroupAuth(t, manager, pool.aPrimary)
		if aAfter.Quota.Exceeded || !aAfter.Unavailable || !aAfter.NextRetryAfter.After(now.Add(3*time.Minute)) || aAfter.LastError == nil || aAfter.LastError.Message != "cf-mitigated: challenge" {
			t.Fatalf("reporter did not clear quota while keeping challenge block: unavail=%v quota=%+v nextRetry=%v err=%+v", aAfter.Unavailable, aAfter.Quota, aAfter.NextRetryAfter, aAfter.LastError)
		}
	})

	t.Run("standalone ApplyCredentialResultToAccountGroup shares only quota window", func(t *testing.T) {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		now := time.Now()
		a := claudeLoginAuth("cf-auth-only-a-"+uuid.NewString(), accountUUID, now.Add(-time.Hour))
		b := claudeLoginAuth("cf-auth-only-b-"+uuid.NewString(), accountUUID, now.Add(-30*time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID

		for range 9 {
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:   a.ID,
				Provider: "claude",
				Success:  false,
				Error:    &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"},
			}, now, policy)
		}
		if len(a.ModelStates) != 0 || !a.Quota.Exceeded || a.Quota.Reason != "cloudflare challenge" || !a.Quota.NextRecoverAt.After(now.Add(3*time.Minute)) {
			t.Fatalf("expected >3m auth-only cloudflare challenge cooldown on a, got models=%d quota=%+v", len(a.ModelStates), a.Quota)
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryOneMinute,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account quota"},
		}, now, policy)

		if !a.Quota.Exceeded || a.Quota.Reason != "credential_quota" || !a.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) {
			t.Fatalf("standalone reporter quota absorbed challenge duration: %+v", a.Quota)
		}
		if !a.NextRetryAfter.After(now.Add(3*time.Minute)) || !a.nonQuotaCooldownUntil.After(now.Add(3*time.Minute)) || !a.credentialRetryAfter.After(now.Add(3*time.Minute)) {
			t.Fatalf("standalone reporter lost longer challenge deadline: nextRetry=%v nonQuota=%v credRetry=%v", a.NextRetryAfter, a.nonQuotaCooldownUntil, a.credentialRetryAfter)
		}
		if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !b.Quota.NextRecoverAt.Before(now.Add(2*time.Minute)) || !b.NextRetryAfter.Before(now.Add(2*time.Minute)) {
			t.Fatalf("standalone sibling cooled beyond genuine 1m quota window: quota=%+v nextRetry=%v", b.Quota, b.NextRetryAfter)
		}
	})
}

func TestAccountGroupSequenceOnlyQuotaCopyReportsChangedPeers(t *testing.T) {
	base := time.Date(2026, time.January, 17, 12, 0, 0, 0, time.UTC)
	now := base.Add(10 * time.Minute)
	policy := CredentialResultPolicy{}

	newPair := func(prefix string) (a, b *Auth) {
		accountUUID := uuid.NewString()
		orgUUID := uuid.NewString()
		a = claudeLoginAuth(prefix+"-a-"+uuid.NewString(), accountUUID, base)
		b = claudeLoginAuth(prefix+"-b-"+uuid.NewString(), accountUUID, base.Add(time.Minute))
		a.Metadata["organization_uuid"] = orgUUID
		b.Metadata["organization_uuid"] = orgUUID
		return a, b
	}

	t.Run("credential scope", func(t *testing.T) {
		a, b := newPair("seq-copy-cred")
		model := "claude-seq-copy-cred-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		recoverAt := now.Add(time.Hour)
		a.Unavailable = true
		a.Status = StatusError
		a.NextRetryAfter = recoverAt
		a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt}
		a.cooldownRecordedSeq = 1
		a.quotaRecordedSeq = 1
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusActive}}

		if initial := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, true, now, policy); len(initial) != 1 || initial[0] != b {
			t.Fatalf("initial copy = %v, want [b]", initial)
		}
		a.cooldownRecordedSeq = 3
		a.quotaRecordedSeq = 3

		changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, true, now, policy)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("sequence-only credential copy = %v, want [b]", changed)
		}
		if stB := existingModelState(b, modelKey); b.quotaRecordedSeq != 3 || stB == nil || stB.credentialQuotaWrapSeq != 3 {
			t.Fatalf("peer missing advanced seq watermarks: authQuotaSeq=%d model=%+v", b.quotaRecordedSeq, stB)
		}
		if repeat := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, true, now, policy); len(repeat) != 0 {
			t.Fatalf("repeated credential copy = %v, want empty", repeat)
		}

		committedB := b.Clone()
		if released := ApplyAccountGroupQuotaRelease(a, []*Auth{committedB}, model, true, 2, time.Time{}, time.Time{}, now.Add(time.Second), policy); len(released) != 0 || !committedB.Quota.Exceeded {
			t.Fatalf("stale seq2 release cleared committed peer quota: released=%v quota=%+v", released, committedB.Quota)
		}
	})

	t.Run("model scope", func(t *testing.T) {
		a, b := newPair("seq-copy-model")
		model := "claude-seq-copy-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		recoverAt := now.Add(time.Hour)
		stA := &ModelState{
			Status:              StatusError,
			Unavailable:         true,
			NextRetryAfter:      recoverAt,
			Quota:               QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: recoverAt},
			cooldownRecordedSeq: 1,
			quotaRecordedSeq:    1,
		}
		a.ModelStates = map[string]*ModelState{modelKey: stA}

		if initial := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy); len(initial) != 1 || initial[0] != b {
			t.Fatalf("initial copy = %v, want [b]", initial)
		}
		stA.cooldownRecordedSeq = 3
		stA.quotaRecordedSeq = 3

		changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("sequence-only model copy = %v, want [b]", changed)
		}
		if stB := existingModelState(b, modelKey); stB == nil || stB.quotaRecordedSeq != 3 {
			t.Fatalf("peer missing advanced model seq watermark: %+v", stB)
		}
		if repeat := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy); len(repeat) != 0 {
			t.Fatalf("repeated model copy = %v, want empty", repeat)
		}

		committedB := b.Clone()
		if released := ApplyAccountGroupQuotaRelease(a, []*Auth{committedB}, model, false, 2, time.Time{}, time.Time{}, now.Add(time.Second), policy); len(released) != 0 || !existingModelState(committedB, modelKey).Quota.Exceeded {
			t.Fatalf("stale seq2 model release cleared committed peer quota: released=%v model=%+v", released, existingModelState(committedB, modelKey))
		}
	})

	t.Run("wrapped model shadow", func(t *testing.T) {
		a, b := newPair("seq-copy-shadow")
		model := "claude-seq-copy-shadow-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		credRecoverAt := now.Add(2 * time.Hour)
		modelRecoverAt := now.Add(time.Hour)
		b.Unavailable = true
		b.Status = StatusError
		b.NextRetryAfter = credRecoverAt
		b.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: credRecoverAt}
		b.cooldownRecordedSeq = 1
		b.quotaRecordedSeq = 1

		stA := &ModelState{
			Status:              StatusError,
			Unavailable:         true,
			NextRetryAfter:      modelRecoverAt,
			Quota:               QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: modelRecoverAt},
			cooldownRecordedSeq: 1,
			quotaRecordedSeq:    1,
		}
		a.ModelStates = map[string]*ModelState{modelKey: stA}

		if initial := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy); len(initial) != 1 || initial[0] != b {
			t.Fatalf("initial shadow copy = %v, want [b]", initial)
		}
		stA.cooldownRecordedSeq = 3
		stA.quotaRecordedSeq = 3

		changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("sequence-only wrapped shadow copy = %v, want [b]", changed)
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.credentialQuotaShadow == nil || stB.credentialQuotaShadow.quotaRecordedSeq != 3 || stB.cooldownRecordedSeq != 3 {
			t.Fatalf("peer missing advanced wrapped shadow seq watermarks: %+v", stB)
		}
		if repeat := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy); len(repeat) != 0 {
			t.Fatalf("repeated wrapped shadow copy = %v, want empty", repeat)
		}

		committedB := b.Clone()
		if released := ApplyAccountGroupQuotaRelease(a, []*Auth{committedB}, model, false, 2, time.Time{}, time.Time{}, now.Add(time.Second), policy); len(released) != 0 || !existingModelState(committedB, modelKey).credentialQuotaShadow.Quota.Exceeded {
			t.Fatalf("stale seq2 model release cleared committed shadow quota: released=%v model=%+v", released, existingModelState(committedB, modelKey))
		}
	})
}

func TestAccountGroupIndependentModelQuotaSurvivesCredentialRecoveryFence(t *testing.T) {
	t.Run("manager sequenced path", func(t *testing.T) {
		ctx := context.Background()
		accountUUID := uuid.NewString()
		model := "claude-cred-fence-model-" + uuid.NewString()
		otherModel := "claude-cred-fence-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		base := time.Date(2026, time.January, 20, 12, 0, 0, 0, time.UTC)

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		a := claudeLoginAuth("cred-fence-a-"+uuid.NewString(), accountUUID, base)
		c := claudeLoginAuth("cred-fence-c-"+uuid.NewString(), accountUUID, base.Add(time.Minute))
		d := claudeLoginAuth("cred-fence-d-"+uuid.NewString(), accountUUID, base.Add(2*time.Minute))
		e := claudeLoginAuth("cred-fence-e-"+uuid.NewString(), accountUUID, base.Add(3*time.Minute))

		if _, errReg := manager.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}

		retry2h := 2 * time.Hour
		retry30m := 30 * time.Minute
		quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

		seq1 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		})

		seq2 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		})

		seq3 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			ExecutionSeq:      seq3,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		gotA := mustAccountGroupAuth(t, manager, a.ID)
		if gotA.Quota.Reason == "credential_quota" || gotA.quotaResetSeq < seq3 {
			t.Fatalf("a after credential verify = quota:%+v quotaResetSeq:%d, want cleared with fence >= %d", gotA.Quota, gotA.quotaResetSeq, seq3)
		}
		if stA := existingModelState(gotA, modelKey); stA == nil || !stA.Quota.Exceeded || stA.Quota.Reason != "quota" {
			t.Fatalf("a lost independent model quota on credential verify: %+v", stA)
		}

		// Joining while A is still loaded imports the credential fence and keeps the surviving model quota.
		if _, errReg := manager.Register(WithSkipPersist(ctx), c); errReg != nil {
			t.Fatalf("Register(c): %v", errReg)
		}
		gotC := mustAccountGroupAuth(t, manager, c.ID)
		if gotC.Quota.Reason == "credential_quota" || gotC.quotaResetSeq < seq3 {
			t.Fatalf("c after join = quota:%+v quotaResetSeq:%d, want cleared with fence >= %d", gotC.Quota, gotC.quotaResetSeq, seq3)
		}
		if stC := existingModelState(gotC, modelKey); stC == nil || !stC.Quota.Exceeded || stC.Quota.Reason != "quota" {
			t.Fatalf("c did not inherit surviving independent model quota: %+v", stC)
		}
		now := time.Now()
		staleCred := QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}
		if applied := applySiblingCredentialQuota(gotC.Clone(), staleCred, quotaErr, "stale", seq2, time.Time{}, now); applied {
			t.Fatalf("stale pre-verify credential quota bypassed credential recovery fence on c")
		}

		// Joining after all active members are removed exercises retained group-quota lookup.
		if !manager.RemoveIf(ctx, a.ID, nil) || !manager.RemoveIf(ctx, c.ID, nil) {
			t.Fatalf("failed to remove a and c")
		}
		if _, errReg := manager.Register(WithSkipPersist(ctx), d); errReg != nil {
			t.Fatalf("Register(d): %v", errReg)
		}
		gotD := mustAccountGroupAuth(t, manager, d.ID)
		if gotD.Quota.Reason == "credential_quota" || gotD.quotaResetSeq < seq3 {
			t.Fatalf("d after retained join = quota:%+v quotaResetSeq:%d, want cleared with fence >= %d", gotD.Quota, gotD.quotaResetSeq, seq3)
		}
		if stD := existingModelState(gotD, modelKey); stD == nil || !stD.Quota.Exceeded || stD.Quota.Reason != "quota" {
			t.Fatalf("d did not inherit retained independent model quota: %+v", stD)
		}

		// A model-level verify does fence and release the model quota for subsequent joins.
		seq4 := manager.NextExecutionSeq()
		manager.MarkResult(ctx, Result{
			AuthID:            d.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      seq4,
			Success:           true,
			CompletedResponse: true,
		})
		if _, errReg := manager.Register(WithSkipPersist(ctx), e); errReg != nil {
			t.Fatalf("Register(e): %v", errReg)
		}
		gotE := mustAccountGroupAuth(t, manager, e.ID)
		if stE := existingModelState(gotE, modelKey); stE != nil && stE.Quota.Exceeded {
			t.Fatalf("e inherited model quota after model verify: %+v", stE)
		}
	})

	t.Run("standalone timestamped path", func(t *testing.T) {
		accountUUID := uuid.NewString()
		model := "claude-cred-fence-ts-" + uuid.NewString()
		otherModel := "claude-cred-fence-ts-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		base := time.Date(2026, time.January, 20, 12, 0, 0, 0, time.UTC)
		t1 := base
		t2 := base.Add(time.Minute)
		t3 := base.Add(2 * time.Minute)
		now := base.Add(3 * time.Minute)
		retry2h := 2 * time.Hour
		retry30m := 30 * time.Minute
		quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
		policy := CredentialResultPolicy{}

		a := claudeLoginAuth("cred-fence-ts-a-"+uuid.NewString(), accountUUID, base)
		c := claudeLoginAuth("cred-fence-ts-c-"+uuid.NewString(), accountUUID, base.Add(time.Minute))
		d := claudeLoginAuth("cred-fence-ts-d-"+uuid.NewString(), accountUUID, base.Add(2*time.Minute))
		e := claudeLoginAuth("cred-fence-ts-e-"+uuid.NewString(), accountUUID, base.Add(3*time.Minute))

		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t1,
			ObservedAt:      t1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, now, policy)
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			StartedAt:       t2,
			ObservedAt:      t2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, now, policy)
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			StartedAt:         t3,
			ObservedAt:        t3,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		}, now, policy)

		if a.Quota.Reason == "credential_quota" || !a.QuotaResetAt.Equal(t3) {
			t.Fatalf("a after verify = quota:%+v resetAt:%v, want cleared with resetAt=%v", a.Quota, a.QuotaResetAt, t3)
		}
		if stA := existingModelState(a, modelKey); stA == nil || !stA.Quota.Exceeded || stA.Quota.Reason != "quota" {
			t.Fatalf("a lost independent model quota on verify: %+v", stA)
		}

		if changed := InheritAccountGroupQuotaCooldowns(c, []*Auth{a}, now, policy); !changed {
			t.Fatalf("InheritAccountGroupQuotaCooldowns returned false")
		}
		if c.Quota.Reason == "credential_quota" || !c.QuotaResetAt.Equal(t3) {
			t.Fatalf("c after inherit = quota:%+v resetAt:%v, want cleared with resetAt=%v", c.Quota, c.QuotaResetAt, t3)
		}
		if stC := existingModelState(c, modelKey); stC == nil || !stC.Quota.Exceeded || stC.Quota.Reason != "quota" {
			t.Fatalf("c did not inherit surviving model quota: %+v", stC)
		}
		staleCred := QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}
		if applied := applySiblingCredentialQuota(c.Clone(), staleCred, quotaErr, "stale", 0, t2, now); applied {
			t.Fatalf("stale pre-verify credential quota bypassed timestamp fence on c")
		}

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(d, []*Auth{a}, now, policy)
		if !memberChanged || len(changedPeers) != 0 {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (true, [])", memberChanged, changedPeers)
		}
		if d.Quota.Reason == "credential_quota" || !d.QuotaResetAt.Equal(t3) {
			t.Fatalf("d after reconcile = quota:%+v resetAt:%v, want cleared with resetAt=%v", d.Quota, d.QuotaResetAt, t3)
		}
		if stD := existingModelState(d, modelKey); stD == nil || !stD.Quota.Exceeded || stD.Quota.Reason != "quota" {
			t.Fatalf("d did not inherit surviving model quota on reconcile: %+v", stD)
		}

		changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{e}, model, false, now, policy)
		if len(changed) != 1 || changed[0] != e {
			t.Fatalf("ApplyAccountGroupQuotaCooldown = %v, want [e]", changed)
		}
		if e.Quota.Reason == "credential_quota" {
			t.Fatalf("e unexpectedly received credential quota: %+v", e.Quota)
		}
		if stE := existingModelState(e, modelKey); stE == nil || !stE.Quota.Exceeded || stE.Quota.Reason != "quota" {
			t.Fatalf("e did not receive surviving model quota: %+v", stE)
		}
	})
}

func TestAccountGroupStandaloneFeedbackPreservesCallerSequenceWatermarks(t *testing.T) {
	now := time.Date(2026, time.January, 21, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("account group/"+tc.name, func(t *testing.T) {
			accountUUID := uuid.NewString()
			model := "claude-standalone-seq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("standalone-seq-a-"+uuid.NewString(), accountUUID, now)
			b := claudeLoginAuth("standalone-seq-b-"+uuid.NewString(), accountUUID, now.Add(time.Minute))

			_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    3,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, now, policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("seq3 quota changed peers = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.quotaRecordedSeq != 3 || b.quotaRecordedSeq != 3 || !a.Quota.Exceeded || !b.Quota.Exceeded {
					t.Fatalf("seq3 credential watermarks missing: a=(seq:%d quota:%+v) b=(seq:%d quota:%+v)", a.quotaRecordedSeq, a.Quota, b.quotaRecordedSeq, b.Quota)
				}
			} else {
				stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey)
				if stA == nil || stB == nil || stA.quotaRecordedSeq != 3 || stB.quotaRecordedSeq != 3 || !stA.Quota.Exceeded || !stB.Quota.Exceeded {
					t.Fatalf("seq3 model watermarks missing: a=%+v b=%+v", stA, stB)
				}
			}

			// Out-of-order older failure must not regress the recorded sequence watermark below 3.
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, now.Add(time.Second), policy)
			if tc.credentialScope {
				if a.quotaRecordedSeq != 3 || b.quotaRecordedSeq != 3 {
					t.Fatalf("seq1 failure regressed credential watermarks: a=%d b=%d", a.quotaRecordedSeq, b.quotaRecordedSeq)
				}
			} else {
				stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey)
				if stA.quotaRecordedSeq != 3 || stB.quotaRecordedSeq != 3 {
					t.Fatalf("seq1 failure regressed model watermarks: a=%d b=%d", stA.quotaRecordedSeq, stB.quotaRecordedSeq)
				}
			}

			// Earlier verify at seq2 must keep both reporter and peer cooled.
			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      2,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(2*time.Second), policy)
			if len(changed) != 0 {
				t.Fatalf("seq2 verify unexpectedly changed peers: %v", changed)
			}
			if tc.credentialScope {
				if !a.Quota.Exceeded || !b.Quota.Exceeded {
					t.Fatalf("seq2 verify cleared seq3 credential quota: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else {
				if !existingModelState(a, modelKey).Quota.Exceeded || !existingModelState(b, modelKey).Quota.Exceeded {
					t.Fatalf("seq2 verify cleared seq3 model quota: a=%+v b=%+v", existingModelState(a, modelKey), existingModelState(b, modelKey))
				}
			}

			if released := ApplyAccountGroupQuotaRelease(a, []*Auth{b}, modelKey, tc.credentialScope, 2, time.Time{}, time.Time{}, now.Add(3*time.Second), policy); len(released) != 0 {
				t.Fatalf("direct seq2 release unexpectedly cleared peers: %v", released)
			}

			// Newer verify at seq4 clears both reporter and peer and records quotaResetSeq = 4.
			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(4*time.Second), policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("seq4 verify changed peers = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.Quota.Exceeded || b.Quota.Exceeded || a.quotaResetSeq != 4 || b.quotaResetSeq != 4 {
					t.Fatalf("seq4 verify did not clear credential quota with resetSeq=4: a=(reset:%d quota:%+v) b=(reset:%d quota:%+v)", a.quotaResetSeq, a.Quota, b.quotaResetSeq, b.Quota)
				}
			} else {
				stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey)
				if stA.Quota.Exceeded || stB.Quota.Exceeded || stA.quotaResetSeq != 4 || stB.quotaResetSeq != 4 {
					t.Fatalf("seq4 verify did not clear model quota with resetSeq=4: a=%+v b=%+v", stA, stB)
				}
			}
		})

		t.Run("single credential/"+tc.name, func(t *testing.T) {
			model := "claude-single-seq-" + uuid.NewString()
			a := claudeLoginAuth("single-seq-a-"+uuid.NewString(), uuid.NewString(), now)

			ApplyCredentialResult(a, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    3,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, now, policy)
			ApplyCredentialResult(a, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      2,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(time.Second), policy)
			if tc.credentialScope {
				if !a.Quota.Exceeded || a.quotaRecordedSeq != 3 {
					t.Fatalf("single credential seq2 verify cleared seq3 quota: seq=%d quota=%+v", a.quotaRecordedSeq, a.Quota)
				}
			} else if stA := existingModelState(a, model); stA == nil || !stA.Quota.Exceeded || stA.quotaRecordedSeq != 3 {
				t.Fatalf("single credential seq2 verify cleared seq3 model quota: %+v", stA)
			}

			ApplyCredentialResult(a, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(2*time.Second), policy)
			if tc.credentialScope {
				if a.Quota.Exceeded || a.quotaResetSeq != 4 {
					t.Fatalf("single credential seq4 verify did not clear quota with resetSeq=4: reset=%d quota=%+v", a.quotaResetSeq, a.Quota)
				}
			} else if stA := existingModelState(a, model); stA == nil || stA.Quota.Exceeded || stA.quotaResetSeq != 4 {
				t.Fatalf("single credential seq4 verify did not clear model quota with resetSeq=4: %+v", stA)
			}
		})
	}
}

func TestAccountGroupMovedReporterUsesRetainedQuotaForOldGroup(t *testing.T) {
	base := time.Date(2026, time.January, 22, 12, 0, 0, 0, time.UTC)
	newLogin := func(id, accountUUID, orgUUID string, offset time.Duration) *Auth {
		auth := claudeLoginAuth(id, accountUUID, base.Add(offset))
		auth.Metadata["organization_uuid"] = orgUUID
		return auth
	}
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account A quota"}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("retained quota cools old group sibling/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-moved-reporter-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, orgA := uuid.NewString(), uuid.NewString()
			accountB, orgB := uuid.NewString(), uuid.NewString()
			a1 := newLogin("moved-a1-"+uuid.NewString(), accountA, orgA, 0)
			a2 := newLogin("moved-a2-"+uuid.NewString(), accountA, orgA, time.Minute)
			b1 := newLogin("moved-b1-"+uuid.NewString(), accountB, orgB, 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, a2, b1} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			// Capture a1's pre-move snapshot and clear a2 to simulate a delayed sibling propagation sweep.
			manager.mu.Lock()
			reporterSnapshot := manager.auths[a1.ID].Clone()
			standby := manager.auths[a2.ID]
			standby.Quota = QuotaState{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			manager.mu.Unlock()

			replacement := newLogin(a1.ID, accountB, orgB, 3*time.Minute)
			if _, errUpd := manager.Update(WithSkipPersist(ctx), replacement); errUpd != nil {
				t.Fatalf("Update(replacement): %v", errUpd)
			}

			manager.coolAccountGroupSiblings(ctx, reporterSnapshot, modelKey, "", tc.credentialScope)

			gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
			if tc.credentialScope {
				if !gotA2.Unavailable || !gotA2.Quota.Exceeded || gotA2.Quota.Reason != "credential_quota" {
					t.Fatalf("old-group sibling a2 did not receive retained credential quota: unavail=%v quota=%+v", gotA2.Unavailable, gotA2.Quota)
				}
			} else if stA2 := existingModelState(gotA2, modelKey); stA2 == nil || !stA2.Unavailable || !stA2.Quota.Exceeded || stA2.Quota.Reason != "quota" {
				t.Fatalf("old-group sibling a2 did not receive retained model quota: %+v", stA2)
			}

			for label, id := range map[string]string{"a1": a1.ID, "b1": b1.ID} {
				got := mustAccountGroupAuth(t, manager, id)
				if got.Unavailable || got.Quota.Exceeded {
					t.Fatalf("new-group login %s unexpectedly cooled: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && (st.Unavailable || st.Quota.Exceeded) {
					t.Fatalf("new-group login %s unexpectedly received model quota: %+v", label, st)
				}
			}
		})

		t.Run("old group verify fences delayed sweep/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-moved-reporter-verify-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, orgA := uuid.NewString(), uuid.NewString()
			accountB, orgB := uuid.NewString(), uuid.NewString()
			a1 := newLogin("moved-ver-a1-"+uuid.NewString(), accountA, orgA, 0)
			a2 := newLogin("moved-ver-a2-"+uuid.NewString(), accountA, orgA, time.Minute)
			b1 := newLogin("moved-ver-b1-"+uuid.NewString(), accountB, orgB, 2*time.Minute)

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, a2, b1} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			manager.mu.Lock()
			reporterSnapshot := manager.auths[a1.ID].Clone()
			standby := manager.auths[a2.ID]
			standby.Quota = QuotaState{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			manager.mu.Unlock()

			replacement := newLogin(a1.ID, accountB, orgB, 3*time.Minute)
			if _, errUpd := manager.Update(WithSkipPersist(ctx), replacement); errUpd != nil {
				t.Fatalf("Update(replacement): %v", errUpd)
			}

			manager.MarkResult(ctx, Result{
				AuthID:            a2.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      manager.NextExecutionSeq(),
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})

			manager.coolAccountGroupSiblings(ctx, reporterSnapshot, modelKey, "", tc.credentialScope)

			gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
			if gotA2.Quota.Exceeded {
				t.Fatalf("delayed sweep re-cooled verified old-group sibling a2: %+v", gotA2.Quota)
			}
			if stA2 := existingModelState(gotA2, modelKey); stA2 != nil && stA2.Quota.Exceeded {
				t.Fatalf("delayed sweep re-cooled verified old-group model quota on a2: %+v", stA2)
			}
		})
	}
}

func TestAccountGroupDisabledReporterUsesRetainedQuota(t *testing.T) {
	base := time.Date(2026, time.January, 23, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account A quota"}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("disabled reporter cools sibling/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-disabled-reporter-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA := uuid.NewString()
			a1 := claudeLoginAuth("disabled-a1-"+uuid.NewString(), accountA, base)
			a2 := claudeLoginAuth("disabled-a2-"+uuid.NewString(), accountA, base.Add(time.Minute))

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, a2} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			manager.mu.Lock()
			reporterSnapshot := manager.auths[a1.ID].Clone()
			standby := manager.auths[a2.ID]
			standby.Quota = QuotaState{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			manager.mu.Unlock()

			disabledA1 := reporterSnapshot.Clone()
			disabledA1.Disabled = true
			disabledA1.Status = StatusDisabled
			if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledA1); errUpd != nil {
				t.Fatalf("Update(disabledA1): %v", errUpd)
			}

			gotA1 := mustAccountGroupAuth(t, manager, a1.ID)
			if gotA1.Quota.Exceeded {
				t.Fatalf("disabled reporter retained local quota unexpectedly: %+v", gotA1.Quota)
			}

			manager.coolAccountGroupSiblings(ctx, reporterSnapshot, modelKey, "", tc.credentialScope)

			gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
			if tc.credentialScope {
				if !gotA2.Unavailable || !gotA2.Quota.Exceeded || gotA2.Quota.Reason != "credential_quota" {
					t.Fatalf("sibling a2 did not inherit retained credential quota after reporter disabled: unavail=%v quota=%+v", gotA2.Unavailable, gotA2.Quota)
				}
			} else if stA2 := existingModelState(gotA2, modelKey); stA2 == nil || !stA2.Unavailable || !stA2.Quota.Exceeded || stA2.Quota.Reason != "quota" {
				t.Fatalf("sibling a2 did not inherit retained model quota after reporter disabled: %+v", stA2)
			}
		})

		t.Run("verify fences delayed sweep after reporter disabled/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-disabled-reporter-verify-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA := uuid.NewString()
			a1 := claudeLoginAuth("disabled-ver-a1-"+uuid.NewString(), accountA, base)
			a2 := claudeLoginAuth("disabled-ver-a2-"+uuid.NewString(), accountA, base.Add(time.Minute))

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a1, a2} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			manager.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    manager.NextExecutionSeq(),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			manager.mu.Lock()
			reporterSnapshot := manager.auths[a1.ID].Clone()
			standby := manager.auths[a2.ID]
			standby.Quota = QuotaState{}
			standby.ModelStates = nil
			standby.Unavailable = false
			standby.Status = StatusActive
			standby.LastError = nil
			standby.StatusMessage = ""
			manager.mu.Unlock()

			disabledA1 := reporterSnapshot.Clone()
			disabledA1.Disabled = true
			disabledA1.Status = StatusDisabled
			if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledA1); errUpd != nil {
				t.Fatalf("Update(disabledA1): %v", errUpd)
			}

			manager.MarkResult(ctx, Result{
				AuthID:            a2.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      manager.NextExecutionSeq(),
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})

			manager.coolAccountGroupSiblings(ctx, reporterSnapshot, modelKey, "", tc.credentialScope)

			gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
			if gotA2.Quota.Exceeded {
				t.Fatalf("delayed sweep re-cooled verified sibling a2 after reporter disabled: %+v", gotA2.Quota)
			}
			if stA2 := existingModelState(gotA2, modelKey); stA2 != nil && stA2.Quota.Exceeded {
				t.Fatalf("delayed sweep re-cooled verified model quota on a2 after reporter disabled: %+v", stA2)
			}
		})
	}

	t.Run("disabled model on reporter cools sibling", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-model-reporter-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a1 := claudeLoginAuth("disabled-mod-a1-"+uuid.NewString(), accountA, base)
		a2 := claudeLoginAuth("disabled-mod-a2-"+uuid.NewString(), accountA, base.Add(time.Minute))

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a1, a2} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a1.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		manager.mu.Lock()
		reporterSnapshot := manager.auths[a1.ID].Clone()
		standby := manager.auths[a2.ID]
		standby.Quota = QuotaState{}
		standby.ModelStates = nil
		standby.Unavailable = false
		standby.Status = StatusActive
		standby.LastError = nil
		standby.StatusMessage = ""
		manager.mu.Unlock()

		disabledModelA1 := reporterSnapshot.Clone()
		disabledModelA1.ModelStates = map[string]*ModelState{
			modelKey: {Status: StatusDisabled},
		}
		if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledModelA1); errUpd != nil {
			t.Fatalf("Update(disabledModelA1): %v", errUpd)
		}

		manager.coolAccountGroupSiblings(ctx, reporterSnapshot, modelKey, "", false)

		gotA2 := mustAccountGroupAuth(t, manager, a2.ID)
		if stA2 := existingModelState(gotA2, modelKey); stA2 == nil || !stA2.Unavailable || !stA2.Quota.Exceeded || stA2.Quota.Reason != "quota" {
			t.Fatalf("sibling a2 did not inherit retained model quota after reporter model disabled: %+v", stA2)
		}
	})
}

func TestAccountGroupInheritCooldownsWhenModelReenabled(t *testing.T) {
	base := time.Date(2026, time.January, 24, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

	t.Run("live peer model quota", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-reenable-model-live-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("reenable-live-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("reenable-live-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusDisabled}}

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		if stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey); stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded {
			t.Fatalf("disabled model on b unexpectedly cooled: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		reenabledB.ModelStates[modelKey] = &ModelState{Status: StatusActive, Unavailable: false}
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("re-enabled model on b did not inherit live peer model quota: %+v", stB)
		}
	})

	t.Run("retained group model quota after peer removal", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-reenable-model-ret-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("reenable-ret-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("reenable-ret-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusDisabled}}

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		if !manager.RemoveIf(ctx, a.ID, nil) {
			t.Fatalf("RemoveIf(%s) returned false", a.ID)
		}

		reenabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		reenabledB.ModelStates[modelKey] = &ModelState{Status: StatusActive, Unavailable: false}
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("re-enabled model on b did not inherit retained group model quota: %+v", stB)
		}
	})

	t.Run("active credential quota wraps re-enabled model", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-reenable-model-cred-" + uuid.NewString()
		otherModel := "claude-reenable-model-cred-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("reenable-cred-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("reenable-cred-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusDisabled}}

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		gotB := mustAccountGroupAuth(t, manager, b.ID)
		if !gotB.Quota.Exceeded || gotB.Quota.Reason != "credential_quota" {
			t.Fatalf("b did not inherit credential quota: %+v", gotB.Quota)
		}
		if stB := existingModelState(gotB, modelKey); stB == nil || stB.Status != StatusDisabled {
			t.Fatalf("disabled model on b changed unexpectedly: %+v", stB)
		}

		reenabledB := gotB.Clone()
		reenabledB.ModelStates[modelKey] = &ModelState{Status: StatusActive, Unavailable: false}
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "credential_quota" || !stB.credentialQuotaPropagated {
			t.Fatalf("re-enabled model on b was not wrapped with active credential quota: %+v", stB)
		}
	})
}

func TestAccountGroupStandaloneFeedbackObservationWatermark(t *testing.T) {
	now := time.Date(2026, time.January, 25, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("account group/"+tc.name, func(t *testing.T) {
			accountUUID := uuid.NewString()
			model := "claude-standalone-obs-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("standalone-obs-a-"+uuid.NewString(), accountUUID, now)
			b := claudeLoginAuth("standalone-obs-b-"+uuid.NewString(), accountUUID, now.Add(time.Minute))

			// Request 1 dispatched at seq 1, verify 2 dispatched at seq 2, then request 1 fails at obs 2.
			_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    1,
				ObservedSeq:     2,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, now, policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("obs2 quota changed peers = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.quotaRecordedSeq != 2 || a.cooldownRecordedSeq != 2 || b.quotaRecordedSeq != 2 || b.cooldownRecordedSeq != 2 {
					t.Fatalf("obs2 credential watermarks missing: a=(q:%d c:%d) b=(q:%d c:%d)", a.quotaRecordedSeq, a.cooldownRecordedSeq, b.quotaRecordedSeq, b.cooldownRecordedSeq)
				}
			} else {
				stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey)
				if stA == nil || stB == nil || stA.quotaRecordedSeq != 2 || stA.cooldownRecordedSeq != 2 || stB.quotaRecordedSeq != 2 || stB.cooldownRecordedSeq != 2 {
					t.Fatalf("obs2 model watermarks missing: a=%+v b=%+v", stA, stB)
				}
			}

			// Verify dispatched at seq 2 was already in flight when obs 2 was recorded, so both stay cooled.
			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      2,
				ObservedSeq:       2,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(time.Second), policy)
			if len(changed) != 0 {
				t.Fatalf("in-flight seq2 verify unexpectedly changed peers: %v", changed)
			}
			if tc.credentialScope {
				if !a.Quota.Exceeded || !b.Quota.Exceeded {
					t.Fatalf("in-flight seq2 verify cleared obs2 credential quota: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else if !existingModelState(a, modelKey).Quota.Exceeded || !existingModelState(b, modelKey).Quota.Exceeded {
				t.Fatalf("in-flight seq2 verify cleared obs2 model quota: a=%+v b=%+v", existingModelState(a, modelKey), existingModelState(b, modelKey))
			}

			// Verify dispatched at seq 3 (observed at 4) clears both and fences at dispatch seq 3, not obs 4.
			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      3,
				ObservedSeq:       4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, now.Add(2*time.Second), policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("seq3 verify changed peers = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.Quota.Exceeded || b.Quota.Exceeded || a.quotaResetSeq != 3 || b.quotaResetSeq != 3 {
					t.Fatalf("seq3 verify did not clear credential quota with resetSeq=3: a=(reset:%d quota:%+v) b=(reset:%d quota:%+v)", a.quotaResetSeq, a.Quota, b.quotaResetSeq, b.Quota)
				}
			} else {
				stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey)
				if stA.Quota.Exceeded || stB.Quota.Exceeded || stA.quotaResetSeq != 3 || stB.quotaResetSeq != 3 {
					t.Fatalf("seq3 verify did not clear model quota with resetSeq=3: a=%+v b=%+v", stA, stB)
				}
			}

			// A later failure dispatched at seq 4 (after verify 3) must be accepted rather than fenced by obs 4.
			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    4,
				ObservedSeq:     4,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, now.Add(3*time.Second), policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("seq4 quota after seq3 verify was unexpectedly fenced: changed=%v", changed)
			}
			if tc.credentialScope {
				if !a.Quota.Exceeded || !b.Quota.Exceeded {
					t.Fatalf("seq4 credential quota was not applied: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else if !existingModelState(a, modelKey).Quota.Exceeded || !existingModelState(b, modelKey).Quota.Exceeded {
				t.Fatalf("seq4 model quota was not applied: a=%+v b=%+v", existingModelState(a, modelKey), existingModelState(b, modelKey))
			}
		})

		for _, entry := range []struct {
			name  string
			apply func(*Auth, Result, time.Time)
		}{
			{name: "ApplyCredentialResult", apply: func(a *Auth, r Result, ts time.Time) {
				ApplyCredentialResult(a, r, ts, policy)
			}},
			{name: "ApplyCredentialFeedback", apply: func(a *Auth, r Result, ts time.Time) {
				ApplyCredentialFeedback(a, r, ts, policy)
			}},
		} {
			t.Run(entry.name+"/"+tc.name, func(t *testing.T) {
				model := "claude-single-obs-" + uuid.NewString()
				a := claudeLoginAuth("single-obs-a-"+uuid.NewString(), uuid.NewString(), now)

				entry.apply(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					ExecutionSeq:    1,
					ObservedSeq:     2,
					Success:         false,
					CredentialScope: tc.credentialScope,
					RetryAfter:      &retryHour,
					Error:           quotaErr,
				}, now)
				entry.apply(a, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					ExecutionSeq:      2,
					ObservedSeq:       2,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: true,
				}, now.Add(time.Second))
				if tc.credentialScope {
					if !a.Quota.Exceeded || a.quotaRecordedSeq != 2 {
						t.Fatalf("%s seq2 verify cleared obs2 credential quota: seq=%d quota=%+v", entry.name, a.quotaRecordedSeq, a.Quota)
					}
				} else if stA := existingModelState(a, model); stA == nil || !stA.Quota.Exceeded || stA.quotaRecordedSeq != 2 {
					t.Fatalf("%s seq2 verify cleared obs2 model quota: %+v", entry.name, stA)
				}

				entry.apply(a, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					ExecutionSeq:      3,
					ObservedSeq:       4,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: true,
				}, now.Add(2*time.Second))
				if tc.credentialScope {
					if a.Quota.Exceeded || a.quotaResetSeq != 3 {
						t.Fatalf("%s seq3 verify did not clear credential quota with resetSeq=3: reset=%d quota=%+v", entry.name, a.quotaResetSeq, a.Quota)
					}
				} else if stA := existingModelState(a, model); stA == nil || stA.Quota.Exceeded || stA.quotaResetSeq != 3 {
					t.Fatalf("%s seq3 verify did not clear model quota with resetSeq=3: %+v", entry.name, stA)
				}
			})
		}
	}
}

func TestApplyCredentialFeedbackSurfacesSequenceWatermarkAdvances(t *testing.T) {
	now := time.Date(2026, time.January, 26, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retry30m := 30 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}
	model := "claude-feedback-seq-" + uuid.NewString()
	a := claudeLoginAuth("feedback-seq-a-"+uuid.NewString(), uuid.NewString(), now)

	first := ApplyCredentialFeedback(a, Result{
		AuthID:          a.ID,
		Provider:        "claude",
		Model:           model,
		ExecutionSeq:    1,
		ObservedSeq:     1,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retryHour,
		Error:           quotaErr,
	}, now, policy)
	if !first.SchedulingChanged || !first.ObservationAdvanced || !first.RequiresAuthority {
		t.Fatalf("first seq1 quota feedback = %+v, want all true", first)
	}

	// Second model-scoped 429 within the unchanged reset window advances watermarks only.
	second := ApplyCredentialFeedback(a, Result{
		AuthID:          a.ID,
		Provider:        "claude",
		Model:           model,
		ExecutionSeq:    2,
		ObservedSeq:     3,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retry30m,
		Error:           quotaErr,
	}, now, policy)
	if second.SchedulingChanged || !second.ObservationAdvanced || !second.RequiresAuthority {
		t.Fatalf("second seq2/obs3 quota feedback = %+v, want scheduling=false observation=true authority=true", second)
	}
	if st := existingModelState(a, model); st == nil || st.quotaRecordedSeq != 3 || st.cooldownRecordedSeq != 3 {
		t.Fatalf("model state missing advanced watermarks: %+v", st)
	}

	repeat := ApplyCredentialFeedback(a, Result{
		AuthID:          a.ID,
		Provider:        "claude",
		Model:           model,
		ExecutionSeq:    2,
		ObservedSeq:     3,
		Success:         false,
		CredentialScope: false,
		RetryAfter:      &retry30m,
		Error:           quotaErr,
	}, now, policy)
	if repeat.ObservationAdvanced || repeat.RequiresAuthority {
		t.Fatalf("repeated seq2/obs3 quota feedback unexpectedly advanced: %+v", repeat)
	}

	retained := ApplyCredentialFeedback(a, Result{
		AuthID:            a.ID,
		Provider:          "claude",
		Model:             model,
		ExecutionSeq:      2,
		ObservedSeq:       3,
		Success:           true,
		CompletedResponse: true,
	}, now.Add(time.Second), policy)
	if retained.SchedulingChanged || retained.ObservationAdvanced || retained.RequiresAuthority {
		t.Fatalf("in-flight seq2 verify = %+v, want all false", retained)
	}
	if st := existingModelState(a, model); st == nil || !st.Quota.Exceeded {
		t.Fatalf("in-flight seq2 verify cleared model quota: %+v", st)
	}

	cleared := ApplyCredentialFeedback(a, Result{
		AuthID:            a.ID,
		Provider:          "claude",
		Model:             model,
		ExecutionSeq:      4,
		ObservedSeq:       4,
		Success:           true,
		CompletedResponse: true,
	}, now.Add(2*time.Second), policy)
	if !cleared.SchedulingChanged || !cleared.ObservationAdvanced || !cleared.RequiresAuthority {
		t.Fatalf("seq4 verify feedback = %+v, want all true", cleared)
	}
	if st := existingModelState(a, model); st == nil || st.Quota.Exceeded || st.quotaResetSeq != 4 {
		t.Fatalf("seq4 verify did not clear model quota with resetSeq=4: %+v", st)
	}

	for _, credScope := range []bool{false, true} {
		stale := ApplyCredentialFeedback(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    2,
			ObservedSeq:     2,
			Success:         false,
			CredentialScope: credScope,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, now.Add(3*time.Second), policy)
		if stale != (CredentialFeedback{}) {
			t.Fatalf("stale seq2 replay (credScope=%v) = %+v, want zero", credScope, stale)
		}
		if st := existingModelState(a, model); st == nil || st.Quota.Exceeded {
			t.Fatalf("stale seq2 replay (credScope=%v) re-cooled model: %+v", credScope, st)
		}
	}
}

func TestMergeCredentialModelFeedbackPreservesCopiedQuotaCooldownSeq(t *testing.T) {
	now := time.Date(2026, time.January, 27, 12, 0, 0, 0, time.UTC)
	retry2h := 2 * time.Hour
	retry30m := 30 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	t.Run("unwrapped copied model quota", func(t *testing.T) {
		accountUUID := uuid.NewString()
		model := "claude-merge-copied-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("merge-copied-a-"+uuid.NewString(), accountUUID, now)
		b := claudeLoginAuth("merge-copied-b-"+uuid.NewString(), accountUUID, now.Add(time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    3,
			ObservedSeq:     3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, now, policy)

		t1 := now.Add(time.Second)
		local := b.Clone()
		local.ModelStates[modelKey] = &ModelState{Status: StatusActive, UpdatedAt: t1}

		if changed := MergeCredentialModelFeedback(b, local, now.Add(2*time.Second), false, false); !changed {
			t.Fatalf("MergeCredentialModelFeedback returned false")
		}
		dst := existingModelState(b, modelKey)
		if dst == nil || !dst.Quota.Exceeded || dst.quotaRecordedSeq != 3 || dst.cooldownRecordedSeq != 3 {
			t.Fatalf("merged copied model quota lost cooldown fence: %+v", dst)
		}

		ApplyCredentialResult(b, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      2,
			ObservedSeq:       3,
			Success:           true,
			CompletedResponse: true,
		}, now.Add(3*time.Second), policy)
		if dst = existingModelState(b, modelKey); dst == nil || !dst.Quota.Exceeded {
			t.Fatalf("in-flight seq2 success cleared copied seq3 model quota: %+v", dst)
		}

		ApplyCredentialResult(b, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      4,
			ObservedSeq:       4,
			Success:           true,
			CompletedResponse: true,
		}, now.Add(4*time.Second), policy)
		if dst = existingModelState(b, modelKey); dst == nil || dst.Quota.Exceeded {
			t.Fatalf("seq4 success did not clear copied seq3 model quota: %+v", dst)
		}
	})

	t.Run("wrapped copied model quota shadow", func(t *testing.T) {
		accountUUID := uuid.NewString()
		model := "claude-merge-shadow-" + uuid.NewString()
		otherModel := "claude-merge-shadow-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("merge-shadow-a-"+uuid.NewString(), accountUUID, now)
		b := claudeLoginAuth("merge-shadow-b-"+uuid.NewString(), accountUUID, now.Add(time.Minute))

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    3,
			ObservedSeq:     3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, now, policy)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    2,
			ObservedSeq:     2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, now, policy)
		if changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, now, policy); len(changed) != 1 || changed[0] != b {
			t.Fatalf("ApplyAccountGroupQuotaCooldown = %v, want [b]", changed)
		}

		t1 := now.Add(time.Second)
		local := b.Clone()
		local.ModelStates[modelKey] = &ModelState{
			Status:                    StatusError,
			Unavailable:               true,
			credentialQuotaPropagated: true,
			Quota:                     b.Quota.Clone(),
			credentialQuotaShadow:     &ModelState{Status: StatusActive, UpdatedAt: t1},
		}

		if changed := MergeCredentialModelFeedback(b, local, now.Add(2*time.Second), false, false); !changed {
			t.Fatalf("MergeCredentialModelFeedback returned false")
		}
		dst := existingModelState(b, modelKey)
		if dst == nil || dst.credentialQuotaShadow == nil || !dst.credentialQuotaShadow.Quota.Exceeded ||
			dst.credentialQuotaShadow.quotaRecordedSeq != 3 || dst.credentialQuotaShadow.cooldownRecordedSeq != 3 ||
			dst.cooldownRecordedSeq < 3 || dst.credentialQuotaWrapSeq < 2 {
			t.Fatalf("merged wrapped shadow lost cooldown fence: %+v", dst)
		}

		afterCred := now.Add(45 * time.Minute)
		ApplyCredentialResult(b, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      2,
			ObservedSeq:       3,
			Success:           true,
			CompletedResponse: true,
		}, afterCred, policy)
		if !hasActiveModelCooldown(b, existingModelState(b, modelKey), afterCred) {
			t.Fatalf("in-flight seq2 success cleared wrapped seq3 shadow quota: %+v", existingModelState(b, modelKey))
		}

		ApplyCredentialResult(b, Result{
			AuthID:            b.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      4,
			ObservedSeq:       4,
			Success:           true,
			CompletedResponse: true,
		}, afterCred.Add(time.Second), policy)
		if hasActiveModelCooldown(b, existingModelState(b, modelKey), afterCred.Add(time.Second)) {
			t.Fatalf("seq4 success did not clear wrapped seq3 shadow quota: %+v", existingModelState(b, modelKey))
		}
	})
}

func TestAccountGroupCredentialReleaseUnwrapsDisabledModels(t *testing.T) {
	base := time.Date(2026, time.January, 28, 12, 0, 0, 0, time.UTC)
	retry2h := 2 * time.Hour
	retry30m := 30 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

	t.Run("pure credential wrapper stripped on verify", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-unwrap-pure-" + uuid.NewString()
		otherModel := "claude-disabled-unwrap-pure-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("unwrap-pure-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("unwrap-pure-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusActive}}

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		})

		disabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		disabledB.ModelStates[modelKey].Status = StatusDisabled
		if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledB); errUpd != nil {
			t.Fatalf("Update(disabledB): %v", errUpd)
		}

		manager.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded || !stB.NextRetryAfter.IsZero() || stB.credentialQuotaPropagated || stB.Unavailable {
			t.Fatalf("disabled model kept released credential wrapper after verify: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusActive || stB.Unavailable || stB.Quota.Exceeded || !stB.NextRetryAfter.IsZero() {
			t.Fatalf("re-enabled model remained blocked after released wrapper: %+v", stB)
		}
	})

	t.Run("independent model shadow preserved under disabled status", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-unwrap-shadow-" + uuid.NewString()
		otherModel := "claude-disabled-unwrap-shadow-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("unwrap-shadow-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("unwrap-shadow-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		})
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    manager.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		})

		disabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		disabledB.ModelStates[modelKey].Status = StatusDisabled
		if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledB); errUpd != nil {
			t.Fatalf("Update(disabledB): %v", errUpd)
		}

		manager.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			ExecutionSeq:      manager.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.credentialQuotaPropagated || stB.credentialQuotaShadow != nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("disabled model did not preserve independent shadow after verify: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || !stB.Unavailable || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("re-enabled model lost independent model quota: %+v", stB)
		}
	})

	t.Run("expired credential wrapper stripped on model re-enable", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-unwrap-exp-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		b := claudeLoginAuth("unwrap-exp-b-"+uuid.NewString(), accountA, base)

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := manager.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}

		now := time.Now()
		manager.mu.Lock()
		liveB := manager.auths[b.ID]
		liveB.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(-time.Minute)}
		liveB.ModelStates = map[string]*ModelState{
			modelKey: {
				Status:                    StatusDisabled,
				Unavailable:               true,
				NextRetryAfter:            now.Add(time.Hour),
				credentialQuotaPropagated: true,
				Quota:                     QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)},
			},
		}
		reenabledB := liveB.Clone()
		manager.mu.Unlock()

		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusActive || stB.Unavailable || stB.Quota.Exceeded || stB.credentialQuotaPropagated || !stB.NextRetryAfter.IsZero() {
			t.Fatalf("re-enabled model retained expired credential wrapper: %+v", stB)
		}
	})
}

func TestAccountGroupModelReleaseClearsDisabledModelQuota(t *testing.T) {
	base := time.Date(2026, time.January, 29, 12, 0, 0, 0, time.UTC)
	retry2h := 2 * time.Hour
	retryHour := time.Hour
	retry30m := 30 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	unavailableErr := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"}
	policy := CredentialResultPolicy{}

	t.Run("unsequenced direct model quota cleared while preserving disabled status", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-model-rel-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("mod-rel-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("mod-rel-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		// Unsequenced model-scoped 429 cools both A and B.
		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		disabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		disabledB.ModelStates[modelKey].Status = StatusDisabled
		if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledB); errUpd != nil {
			t.Fatalf("Update(disabledB): %v", errUpd)
		}

		// Unsequenced verification on A clears B's copied model quota while keeping StatusDisabled.
		manager.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded || !stB.NextRetryAfter.IsZero() || stB.Unavailable {
			t.Fatalf("disabled model kept released direct model quota: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := manager.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}

		if stA := existingModelState(mustAccountGroupAuth(t, manager, a.ID), modelKey); stA != nil && (stA.Unavailable || stA.Quota.Exceeded) {
			t.Fatalf("re-enabling disabled model on b re-cooled recovered model on a: %+v", stA)
		}
		if stB = existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey); stB == nil || stB.Status != StatusActive || stB.Unavailable || stB.Quota.Exceeded {
			t.Fatalf("re-enabled model on b remained blocked: %+v", stB)
		}
	})

	t.Run("independent non-quota failure preserved under disabled status", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-disabled-model-503-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		accountA := uuid.NewString()
		a := claudeLoginAuth("mod-rel-503-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("mod-rel-503-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		manager.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		manager.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry30m,
			Error:           unavailableErr,
		})

		disabledB := mustAccountGroupAuth(t, manager, b.ID).Clone()
		disabledB.ModelStates[modelKey].Status = StatusDisabled
		if _, errUpd := manager.Update(WithSkipPersist(ctx), disabledB); errUpd != nil {
			t.Fatalf("Update(disabledB): %v", errUpd)
		}

		manager.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, manager, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded || !stB.Unavailable || !stB.NextRetryAfter.After(time.Now()) {
			t.Fatalf("disabled model did not preserve independent 503 after quota release: %+v", stB)
		}
	})

	t.Run("wrapped shadow model quota cleared on disabled model", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-disabled-model-shadow-" + uuid.NewString()
		otherModel := "claude-disabled-model-shadow-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("mod-rel-sh-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("mod-rel-sh-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    1,
			ObservedSeq:     1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, base, policy)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    2,
			ObservedSeq:     2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, base, policy)
		if changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, base, policy); len(changed) != 1 || changed[0] != b {
			t.Fatalf("ApplyAccountGroupQuotaCooldown = %v, want [b]", changed)
		}
		b.ModelStates[modelKey].Status = StatusDisabled

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      3,
			ObservedSeq:       3,
			Success:           true,
			CompletedResponse: true,
		}, base.Add(time.Second), policy)

		stB := existingModelState(b, modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.credentialQuotaShadow != nil || !stB.Quota.Exceeded || stB.Quota.Reason != "credential_quota" || !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" {
			t.Fatalf("disabled wrapped model did not clear shadow while preserving outer credential quota: b=%+v model=%+v", b.Quota, stB)
		}
	})

	t.Run("healthy third peer verify clears disabled sibling model quota", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-disabled-model-third-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("mod-rel-3-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("mod-rel-3-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("mod-rel-3-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, base, policy)
		b.ModelStates[modelKey].Status = StatusDisabled

		_, changed := ApplyCredentialResultToAccountGroup(c, []*Auth{b}, Result{
			AuthID:            c.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			CompletedResponse: true,
		}, base.Add(time.Second), policy)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("healthy peer verify changed = %v, want [b]", changed)
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded || !stB.NextRetryAfter.IsZero() || stB.Unavailable {
			t.Fatalf("healthy peer verify did not clear disabled sibling model quota: %+v", stB)
		}
	})
}

func TestAccountGroupVerifyChecksAcceptedPeerAndRetainedQuotas(t *testing.T) {
	base := time.Date(2026, time.January, 30, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential scope", credentialScope: true},
		{name: "model scope", credentialScope: false},
	} {
		t.Run("manager delayed sibling sweep/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-peer-verify-delay-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA := uuid.NewString()
			a := claudeLoginAuth("peer-ver-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("peer-ver-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			c := claudeLoginAuth("peer-ver-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()

			// Record a newer seq3 quota on B without propagating to A yet.
			now := time.Now()
			manager.mu.Lock()
			liveB := manager.auths[b.ID]
			applyCredentialResult(ctx, liveB, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return seq3 })
			if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(liveB, modelKey, tc.credentialScope, now); ok {
				manager.recordAccountGroupQuotaLocked(accountGroupKey(liveB), modelKey, tc.credentialScope, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
			}
			bSnap := liveB.Clone()
			manager.mu.Unlock()

			// Deliver A's seq3 verification; B's accepted seq3 quota must block clearing A.
			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})

			gotA := mustAccountGroupAuth(t, manager, a.ID)
			gotB := mustAccountGroupAuth(t, manager, b.ID)
			if tc.credentialScope {
				if !gotA.Quota.Exceeded || gotA.quotaRecordedSeq != seq3 || gotA.quotaResetSeq != 0 {
					t.Fatalf("a cleared credential quota despite peer seq3 quota: quota=%+v rec=%d reset=%d", gotA.Quota, gotA.quotaRecordedSeq, gotA.quotaResetSeq)
				}
				if !gotB.Quota.Exceeded || gotB.quotaRecordedSeq != seq3 {
					t.Fatalf("b lost seq3 credential quota: quota=%+v rec=%d", gotB.Quota, gotB.quotaRecordedSeq)
				}
			} else {
				stA, stB := existingModelState(gotA, modelKey), existingModelState(gotB, modelKey)
				if stA == nil || !stA.Quota.Exceeded || stA.quotaRecordedSeq != seq3 || stA.quotaResetSeq != 0 {
					t.Fatalf("a cleared model quota despite peer seq3 quota: %+v", stA)
				}
				if stB == nil || !stB.Quota.Exceeded || stB.quotaRecordedSeq != seq3 {
					t.Fatalf("b lost seq3 model quota: %+v", stB)
				}
			}

			manager.coolAccountGroupSiblings(ctx, bSnap, modelKey, "", tc.credentialScope)
			if _, errReg := manager.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, manager, c.ID)
			if tc.credentialScope {
				if !gotC.Quota.Exceeded || gotC.quotaResetSeq != 0 {
					t.Fatalf("c did not inherit seq3 credential quota without reset fence: quota=%+v reset=%d", gotC.Quota, gotC.quotaResetSeq)
				}
			} else if stC := existingModelState(gotC, modelKey); stC == nil || !stC.Quota.Exceeded || stC.quotaResetSeq != 0 {
				t.Fatalf("c did not inherit seq3 model quota without reset fence: %+v", stC)
			}

			seq4 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})
			for label, id := range map[string]string{"a": a.ID, "b": b.ID, "c": c.ID} {
				got := mustAccountGroupAuth(t, manager, id)
				if tc.credentialScope {
					if got.Quota.Exceeded {
						t.Fatalf("seq4 verify did not clear credential quota on %s: %+v", label, got.Quota)
					}
				} else if st := existingModelState(got, modelKey); st != nil && st.Quota.Exceeded {
					t.Fatalf("seq4 verify did not clear model quota on %s: %+v", label, st)
				}
			}
		})

		t.Run("manager retained group quota after peer removal/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-peer-verify-ret-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA := uuid.NewString()
			a := claudeLoginAuth("peer-ret-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("peer-ret-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := manager.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			seq2 := manager.NextExecutionSeq()
			seq3 := manager.NextExecutionSeq()

			now := time.Now()
			manager.mu.Lock()
			liveB := manager.auths[b.ID]
			applyCredentialResult(ctx, liveB, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return seq3 })
			if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(liveB, modelKey, tc.credentialScope, now); ok {
				manager.recordAccountGroupQuotaLocked(accountGroupKey(liveB), modelKey, tc.credentialScope, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
			}
			manager.mu.Unlock()

			if !manager.RemoveIf(ctx, b.ID, nil) {
				t.Fatalf("RemoveIf(%s) returned false", b.ID)
			}

			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})
			gotA := mustAccountGroupAuth(t, manager, a.ID)
			if tc.credentialScope {
				if !gotA.Quota.Exceeded || gotA.quotaRecordedSeq != seq3 || gotA.quotaResetSeq != 0 {
					t.Fatalf("a cleared credential quota despite retained seq3 quota: quota=%+v rec=%d reset=%d", gotA.Quota, gotA.quotaRecordedSeq, gotA.quotaResetSeq)
				}
			} else if stA := existingModelState(gotA, modelKey); stA == nil || !stA.Quota.Exceeded || stA.quotaRecordedSeq != seq3 || stA.quotaResetSeq != 0 {
				t.Fatalf("a cleared model quota despite retained seq3 quota: %+v", stA)
			}

			seq4 := manager.NextExecutionSeq()
			manager.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			})
			gotA = mustAccountGroupAuth(t, manager, a.ID)
			if tc.credentialScope {
				if gotA.Quota.Exceeded {
					t.Fatalf("seq4 verify did not clear retained credential quota on a: %+v", gotA.Quota)
				}
			} else if stA := existingModelState(gotA, modelKey); stA != nil && stA.Quota.Exceeded {
				t.Fatalf("seq4 verify did not clear retained model quota on a: %+v", stA)
			}
		})

		t.Run("standalone sequence-only/"+tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-peer-verify-sa-seq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("peer-sa-seq-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("peer-sa-seq-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    1,
				ObservedSeq:     1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, base, policy)
			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    2,
				ObservedSeq:     3,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, base.Add(time.Second), policy)

			_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      3,
				ObservedSeq:       3,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, base.Add(2*time.Second), policy)
			if len(changed) != 0 {
				t.Fatalf("seq3 verify unexpectedly changed peers: %v", changed)
			}
			if tc.credentialScope {
				if !a.Quota.Exceeded || !b.Quota.Exceeded || a.quotaResetSeq != 0 {
					t.Fatalf("seq3 verify cleared seq3 credential quota: a=(quota:%+v reset:%d) b=%+v", a.Quota, a.quotaResetSeq, b.Quota)
				}
			} else if stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey); !stA.Quota.Exceeded || !stB.Quota.Exceeded || stA.quotaResetSeq != 0 {
				t.Fatalf("seq3 verify cleared seq3 model quota: a=%+v b=%+v", stA, stB)
			}

			_, changed = ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      4,
				ObservedSeq:       4,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, base.Add(3*time.Second), policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("seq4 verify changed = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.Quota.Exceeded || b.Quota.Exceeded {
					t.Fatalf("seq4 verify did not clear credential quotas: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else if existingModelState(a, modelKey).Quota.Exceeded || existingModelState(b, modelKey).Quota.Exceeded {
				t.Fatalf("seq4 verify did not clear model quotas: a=%+v b=%+v", existingModelState(a, modelKey), existingModelState(b, modelKey))
			}
		})

		t.Run("standalone timestamped/"+tc.name, func(t *testing.T) {
			t1 := base
			t2 := base.Add(time.Minute)
			t3 := base.Add(2 * time.Minute)
			t4 := base.Add(3 * time.Minute)
			t5 := base.Add(4 * time.Minute)
			accountA := uuid.NewString()
			model := "claude-peer-verify-sa-ts-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("peer-sa-ts-a-"+uuid.NewString(), accountA, t1)
			b := claudeLoginAuth("peer-sa-ts-b-"+uuid.NewString(), accountA, t2)

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				StartedAt:       t1,
				ObservedAt:      t1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t1, policy)
			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				StartedAt:       t2,
				ObservedAt:      t3,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t3, policy)

			// StartedAt t2 <= peer ObservedAt t3 must keep both cooled even with ObservedAt t4 or zero ObservedAt.
			for _, obs := range []time.Time{t4, {}} {
				ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					StartedAt:         t2,
					ObservedAt:        obs,
					Success:           true,
					OperatorVerify:    tc.credentialScope,
					CompletedResponse: true,
				}, t4, policy)
				if tc.credentialScope {
					if !a.Quota.Exceeded || !b.Quota.Exceeded || !a.QuotaResetAt.IsZero() {
						t.Fatalf("timestamped verify (obs=%v) cleared credential quota: a=(quota:%+v reset:%v) b=%+v", obs, a.Quota, a.QuotaResetAt, b.Quota)
					}
				} else if stA, stB := existingModelState(a, modelKey), existingModelState(b, modelKey); !stA.Quota.Exceeded || !stB.Quota.Exceeded || !stA.QuotaResetAt.IsZero() {
					t.Fatalf("timestamped verify (obs=%v) cleared model quota: a=%+v b=%+v", obs, stA, stB)
				}
			}

			_, changed := ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				StartedAt:         t4,
				ObservedAt:        t5,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, t5, policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("post-quota timestamped verify changed = %v, want [b]", changed)
			}
			if tc.credentialScope {
				if a.Quota.Exceeded || b.Quota.Exceeded {
					t.Fatalf("post-quota verify did not clear credential quotas: a=%+v b=%+v", a.Quota, b.Quota)
				}
			} else if existingModelState(a, modelKey).Quota.Exceeded || existingModelState(b, modelKey).Quota.Exceeded {
				t.Fatalf("post-quota verify did not clear model quotas: a=%+v b=%+v", existingModelState(a, modelKey), existingModelState(b, modelKey))
			}
		})
	}
}

func TestAccountGroupCopiedQuotaFiltersLoginLocalErrors(t *testing.T) {
	base := time.Date(2026, time.January, 30, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retry2h := 2 * time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login a"}
	policy := CredentialResultPolicy{}

	t.Run("model 429 followed by independent 403 does not poison inherited reset", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-copy-filter-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("copy-filter-m-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("copy-filter-m-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       base,
			ObservedAt:      base,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, base, policy)
		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       base.Add(time.Second),
			ObservedAt:      base.Add(time.Second),
			Success:         false,
			CredentialScope: false,
			Error:           local403,
		}, base.Add(time.Second), policy)

		if !InheritAccountGroupQuotaCooldowns(b, []*Auth{a}, base.Add(2*time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" || stB.LastError != nil || stB.StatusMessage != "quota" {
			t.Fatalf("unexpected inherited model state on b: %+v", stB)
		}
		ResetCredentialQuota(b, []string{model}, base.Add(3*time.Second))
		stAfter := existingModelState(b, modelKey)
		if stAfter != nil && (stAfter.Unavailable || stAfter.Status != StatusActive || !stAfter.NextRetryAfter.IsZero() || stAfter.LastError != nil) {
			t.Fatalf("ResetCredentialQuota left b model blocked: %+v", stAfter)
		}

		ctx := context.Background()
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		mgrA := claudeLoginAuth("copy-filter-mm-a-"+uuid.NewString(), accountA, base)
		mgrB := claudeLoginAuth("copy-filter-mm-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		if _, errReg := mgr.Register(WithSkipPersist(ctx), mgrA); errReg != nil {
			t.Fatalf("Register(mgrA): %v", errReg)
		}
		mgr.MarkResult(ctx, Result{
			AuthID:          mgrA.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    mgr.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		mgr.MarkResult(ctx, Result{
			AuthID:          mgrA.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    mgr.NextExecutionSeq(),
			Success:         false,
			CredentialScope: false,
			Error:           local403,
		})
		if _, errReg := mgr.Register(WithSkipPersist(ctx), mgrB); errReg != nil {
			t.Fatalf("Register(mgrB): %v", errReg)
		}
		gotB := mustAccountGroupAuth(t, mgr, mgrB.ID)
		gotStB := existingModelState(gotB, modelKey)
		if gotStB == nil || !gotStB.Quota.Exceeded || gotStB.Quota.Reason != "quota" || gotStB.LastError != nil || gotStB.StatusMessage != "quota" {
			t.Fatalf("unexpected manager-registered model state on b: %+v", gotStB)
		}
		if _, _, errReset := mgr.ResetQuota(ctx, mgrB.ID); errReset != nil {
			t.Fatalf("ResetQuota(mgrB): %v", errReset)
		}
		resetB := mustAccountGroupAuth(t, mgr, mgrB.ID)
		if resetSt := existingModelState(resetB, modelKey); resetSt != nil && (resetSt.Unavailable || resetSt.Status != StatusActive || !resetSt.NextRetryAfter.IsZero() || resetSt.LastError != nil) {
			t.Fatalf("Manager.ResetQuota left b model blocked: %+v", resetSt)
		}
	})

	t.Run("wrapped shadow model 429 with independent 403 excludes login-local error", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-copy-filter-shadow-" + uuid.NewString()
		otherModel := "claude-copy-filter-shadow-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("copy-filter-s-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("copy-filter-s-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       base,
			ObservedAt:      base,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, base, policy)
		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			StartedAt:       base.Add(time.Second),
			ObservedAt:      base.Add(time.Second),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, base.Add(time.Second), policy)
		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       base.Add(2 * time.Second),
			ObservedAt:      base.Add(2 * time.Second),
			Success:         false,
			CredentialScope: false,
			Error:           local403,
		}, base.Add(2*time.Second), policy)

		if !InheritAccountGroupQuotaCooldowns(b, []*Auth{a}, base.Add(3*time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.credentialQuotaShadow == nil || stB.credentialQuotaShadow.LastError != nil || stB.credentialQuotaShadow.StatusMessage != "quota" {
			t.Fatalf("unexpected wrapped shadow inherited onto b: %+v", stB)
		}
		if b.LastError != nil || b.StatusMessage != "credential_quota" {
			t.Fatalf("unexpected credential error inherited onto b: err=%+v msg=%q", b.LastError, b.StatusMessage)
		}
		ResetCredentialQuota(b, nil, base.Add(4*time.Second))
		if b.Unavailable || b.Status != StatusActive || !b.NextRetryAfter.IsZero() || b.LastError != nil {
			t.Fatalf("ResetCredentialQuota left wrapped b blocked: %+v", b)
		}
		if stAfter := existingModelState(b, modelKey); stAfter != nil && (stAfter.Unavailable || stAfter.Status != StatusActive || stAfter.credentialQuotaShadow != nil || !stAfter.NextRetryAfter.IsZero()) {
			t.Fatalf("ResetCredentialQuota left wrapped b model blocked: %+v", stAfter)
		}
	})

	t.Run("credential 429 followed by auth or model 403 does not poison inherited credential quota", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			model string
		}{
			{name: "auth 403", model: ""},
			{name: "model 403", model: "claude-copy-filter-cred-model-" + uuid.NewString()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				accountA := uuid.NewString()
				a := claudeLoginAuth("copy-filter-c-a-"+uuid.NewString(), accountA, base)
				b := claudeLoginAuth("copy-filter-c-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

				ApplyCredentialResult(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           "",
					StartedAt:       base,
					ObservedAt:      base,
					Success:         false,
					CredentialScope: true,
					RetryAfter:      &retryHour,
					Error:           quotaErr,
				}, base, policy)
				ApplyCredentialResult(a, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           tc.model,
					StartedAt:       base.Add(time.Second),
					ObservedAt:      base.Add(time.Second),
					Success:         false,
					CredentialScope: false,
					Error:           local403,
				}, base.Add(time.Second), policy)

				if !InheritAccountGroupQuotaCooldowns(b, []*Auth{a}, base.Add(2*time.Second), policy) {
					t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
				}
				if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || b.LastError != nil || b.StatusMessage != "credential_quota" {
					t.Fatalf("unexpected inherited credential quota on b: quota=%+v err=%+v msg=%q", b.Quota, b.LastError, b.StatusMessage)
				}
				ResetCredentialQuota(b, nil, base.Add(3*time.Second))
				if b.Unavailable || b.Status != StatusActive || !b.NextRetryAfter.IsZero() || b.LastError != nil {
					t.Fatalf("ResetCredentialQuota left b blocked: unavail=%v status=%v next=%v err=%+v", b.Unavailable, b.Status, b.NextRetryAfter, b.LastError)
				}
			})
		}
	})

	t.Run("force cooldown 429 strips force code when copied to sibling", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-copy-filter-force-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("copy-filter-f-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("copy-filter-f-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		force429 := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: http.StatusTooManyRequests, Message: "forced quota limit"}

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       base,
			ObservedAt:      base,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           force429,
		}, base, policy)

		if !InheritAccountGroupQuotaCooldowns(b, []*Auth{a}, base.Add(time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.LastError == nil || stB.LastError.Code != "" || stB.LastError.HTTPStatus != http.StatusTooManyRequests || stB.StatusMessage != "forced quota limit" {
			t.Fatalf("force code leaked into copied model state: %+v", stB)
		}
		if stB.forceCooldownUntil.After(base) || stB.quotaForceCooldownUntil.After(base) {
			t.Fatalf("force deadlines leaked into copied model state: force=%v quotaForce=%v", stB.forceCooldownUntil, stB.quotaForceCooldownUntil)
		}
		ResetCredentialQuota(b, []string{model}, base.Add(2*time.Second))
		if stAfter := existingModelState(b, modelKey); stAfter != nil && (stAfter.Unavailable || stAfter.Status != StatusActive || !stAfter.NextRetryAfter.IsZero()) {
			t.Fatalf("ResetCredentialQuota left copied force-429 model blocked: %+v", stAfter)
		}
	})
}

func TestAccountGroupInheritRecoveryFencesFromDisabledModelsAndPeers(t *testing.T) {
	base := time.Date(2026, time.January, 30, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retry30m := 30 * time.Minute
	retry2h := 2 * time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name      string
		sequenced bool
	}{
		{name: "timestamped", sequenced: false},
		{name: "sequenced", sequenced: true},
	} {
		t.Run("disabled model recovery fence blocks stale quota snapshot/"+tc.name, func(t *testing.T) {
			t0 := base
			t1 := base.Add(time.Second)
			t2 := base.Add(2 * time.Second)
			t3 := base.Add(3 * time.Second)
			accountA := uuid.NewString()
			model := "claude-disabled-fence-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("dis-fence-a-"+uuid.NewString(), accountA, t0)
			b := claudeLoginAuth("dis-fence-b-"+uuid.NewString(), accountA, t0.Add(time.Minute))
			c := claudeLoginAuth("dis-fence-c-"+uuid.NewString(), accountA, t0.Add(2*time.Minute))
			c2 := claudeLoginAuth("dis-fence-c2-"+uuid.NewString(), accountA, t0.Add(3*time.Minute))

			failRes := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			verifyRes := Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				CompletedResponse: true,
			}
			if tc.sequenced {
				failRes.ExecutionSeq = 1
				failRes.ObservedSeq = 1
				verifyRes.ExecutionSeq = 2
				verifyRes.ObservedSeq = 2
			} else {
				failRes.StartedAt = t0
				failRes.ObservedAt = t0
				verifyRes.StartedAt = t1
				verifyRes.ObservedAt = t2
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, failRes, t0, policy)
			staleA := a.Clone()
			b.ModelStates[modelKey].Status = StatusDisabled

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, verifyRes, t2, policy)
			stB := existingModelState(b, modelKey)
			if stB == nil || stB.Status != StatusDisabled || stB.Quota.Exceeded {
				t.Fatalf("expected disabled cleared model on b, got %+v", stB)
			}
			if tc.sequenced {
				if stB.quotaResetSeq != 2 {
					t.Fatalf("b disabled model quotaResetSeq = %d, want 2", stB.quotaResetSeq)
				}
			} else if !stB.QuotaResetFenceAt.Equal(t1) {
				t.Fatalf("b disabled model QuotaResetFenceAt = %v, want %v", stB.QuotaResetFenceAt, t1)
			}

			for _, peerOrder := range [][]*Auth{{staleA, b}, {b, staleA}} {
				target := c.Clone()
				if !InheritAccountGroupQuotaCooldowns(target, peerOrder, t3, policy) {
					t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
				}
				stC := existingModelState(target, modelKey)
				if stC == nil || stC.Status != StatusActive || stC.Quota.Exceeded {
					t.Fatalf("target inherited stale quota or disabled status: %+v", stC)
				}
				if tc.sequenced {
					if stC.quotaResetSeq != 2 {
						t.Fatalf("target quotaResetSeq = %d, want 2", stC.quotaResetSeq)
					}
				} else if !stC.QuotaResetFenceAt.Equal(t1) {
					t.Fatalf("target QuotaResetFenceAt = %v, want %v", stC.QuotaResetFenceAt, t1)
				}
			}

			staleAForC2 := staleA.Clone()
			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(c2, []*Auth{staleAForC2, b}, t3, policy)
			if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != staleAForC2 {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (true, [staleAForC2])", memberChanged, changedPeers)
			}
			if stStaleForC2 := existingModelState(staleAForC2, modelKey); stStaleForC2 == nil || stStaleForC2.Status != StatusActive || stStaleForC2.Quota.Exceeded {
				t.Fatalf("staleAForC2 retained superseded quota or became disabled: %+v", stStaleForC2)
			}
			if stC2 := existingModelState(c2, modelKey); stC2 == nil || stC2.Status != StatusActive || stC2.Quota.Exceeded {
				t.Fatalf("c2 inherited stale quota or disabled status: %+v", stC2)
			}

			staleCopy := staleA.Clone()
			staleChanged, _ := ReconcileAccountGroupQuotaCooldowns(staleCopy, []*Auth{b}, t3, policy)
			if !staleChanged {
				t.Fatal("ReconcileAccountGroupQuotaCooldowns did not clear staleA from disabled b fence")
			}
			if stStale := existingModelState(staleCopy, modelKey); stStale == nil || stStale.Status != StatusActive || stStale.Quota.Exceeded {
				t.Fatalf("staleA retained superseded quota or became disabled: %+v", stStale)
			}
		})
	}

	t.Run("wrapped shadow model quota cleared on disabled model supplies fence", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-disabled-shadow-fence-" + uuid.NewString()
		otherModel := "claude-disabled-shadow-fence-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("dis-sh-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("dis-sh-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("dis-sh-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    1,
			ObservedSeq:     1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, base, policy)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    2,
			ObservedSeq:     2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, base, policy)
		if changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, base, policy); len(changed) != 1 || changed[0] != b {
			t.Fatalf("ApplyAccountGroupQuotaCooldown = %v, want [b]", changed)
		}
		staleA := a.Clone()
		b.ModelStates[modelKey].Status = StatusDisabled

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      3,
			ObservedSeq:       3,
			Success:           true,
			CompletedResponse: true,
		}, base.Add(time.Second), policy)

		if !InheritAccountGroupQuotaCooldowns(c, []*Auth{staleA, b}, base.Add(2*time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
		}
		stC := existingModelState(c, modelKey)
		if stC == nil || stC.Status == StatusDisabled || stC.credentialQuotaShadow != nil || stC.quotaResetSeq != 3 || stC.Quota.Reason != "credential_quota" {
			t.Fatalf("unexpected model state on c after disabled-shadow fence inheritance: %+v", stC)
		}
		ResetCredentialQuota(c, nil, base.Add(3*time.Second))
		if stAfter := existingModelState(c, modelKey); stAfter != nil && (stAfter.Unavailable || stAfter.Status != StatusActive || stAfter.Quota.Exceeded || stAfter.credentialQuotaShadow != nil) {
			t.Fatalf("ResetCredentialQuota left stale shadow quota on c: %+v", stAfter)
		}
	})

	t.Run("disabled model without recovery fence is not inherited", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-disabled-no-fence-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		b := claudeLoginAuth("dis-nofence-b-"+uuid.NewString(), accountA, base)
		c := claudeLoginAuth("dis-nofence-c-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{modelKey: {Status: StatusDisabled}}

		if InheritAccountGroupQuotaCooldowns(c, []*Auth{b}, base.Add(time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned true for unfenced disabled model")
		}
		if stC := existingModelState(c, modelKey); stC != nil {
			t.Fatalf("unexpected model state created on c: %+v", stC)
		}
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential", credentialScope: true},
		{name: "model", credentialScope: false},
	} {
		t.Run("disabled peer auth carrying sole recovery fence blocks stale quota/"+tc.name, func(t *testing.T) {
			t0 := base
			t1 := base.Add(time.Second)
			t2 := base.Add(2 * time.Second)
			t3 := base.Add(3 * time.Second)
			accountA := uuid.NewString()
			model := "claude-disabled-peer-fence-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("dis-peer-a-"+uuid.NewString(), accountA, t0)
			b := claudeLoginAuth("dis-peer-b-"+uuid.NewString(), accountA, t0.Add(time.Minute))
			c := claudeLoginAuth("dis-peer-c-"+uuid.NewString(), accountA, t0.Add(2*time.Minute))
			c2 := claudeLoginAuth("dis-peer-c2-"+uuid.NewString(), accountA, t0.Add(3*time.Minute))

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				StartedAt:       t0,
				ObservedAt:      t0,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t0, policy)
			staleA := a.Clone()
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				StartedAt:         t1,
				ObservedAt:        t2,
				Success:           true,
				OperatorVerify:    tc.credentialScope,
				CompletedResponse: true,
			}, t2, policy)
			b.Disabled = true
			b.Status = StatusDisabled
			bSnapshot := b.Clone()

			if !InheritAccountGroupQuotaCooldowns(c, []*Auth{staleA, b}, t3, policy) {
				t.Fatal("InheritAccountGroupQuotaCooldowns returned false")
			}
			if c.Disabled || c.Status == StatusDisabled || c.Quota.Exceeded {
				t.Fatalf("c inherited disabled state or stale quota from disabled peer: disabled=%v status=%v quota=%+v", c.Disabled, c.Status, c.Quota)
			}
			if tc.credentialScope {
				if !c.QuotaResetAt.Equal(t1) {
					t.Fatalf("c.QuotaResetAt = %v, want %v", c.QuotaResetAt, t1)
				}
			} else if stC := existingModelState(c, modelKey); stC == nil || stC.Status != StatusActive || stC.Quota.Exceeded || !stC.QuotaResetFenceAt.Equal(t1) {
				t.Fatalf("unexpected model state on c: %+v", stC)
			}

			if changed := ApplyAccountGroupQuotaCooldown(staleA, []*Auth{b, c2}, model, tc.credentialScope, t3, policy); len(changed) != 0 {
				t.Fatalf("ApplyAccountGroupQuotaCooldown bypassed disabled peer fence: %v", changed)
			}
			if c2.Quota.Exceeded || (existingModelState(c2, modelKey) != nil && existingModelState(c2, modelKey).Quota.Exceeded) {
				t.Fatalf("c2 was cooled despite disabled peer fence: quota=%+v model=%+v", c2.Quota, existingModelState(c2, modelKey))
			}
			if b.Disabled != bSnapshot.Disabled || b.Status != bSnapshot.Status || !b.QuotaResetAt.Equal(bSnapshot.QuotaResetAt) {
				t.Fatalf("disabled peer b was mutated: got=%+v want=%+v", b, bSnapshot)
			}
		})
	}
}

func TestAccountGroupResetQuotaReleasesSiblingCopies(t *testing.T) {
	base := time.Date(2026, time.January, 30, 12, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retry30m := 30 * time.Minute
	retry2h := 2 * time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login b"}
	cfChallenge := &Error{HTTPStatus: http.StatusForbidden, Message: "cf-mitigated: challenge"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential", credentialScope: true},
		{name: "model", credentialScope: false},
	} {
		t.Run("unsequenced MarkResult ResetQuota clears sibling and survives metadata update/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-reset-unseq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			a := claudeLoginAuth("reset-unseq-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("reset-unseq-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			c := claudeLoginAuth("reset-unseq-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			// Legacy unsequenced feedback carries zero ExecutionSeq, StartedAt, and ObservedAt.
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			if _, _, errReset := mgr.ResetQuota(ctx, a.ID); errReset != nil {
				t.Fatalf("ResetQuota(a): %v", errReset)
			}

			gotB := mustAccountGroupAuth(t, mgr, b.ID)
			if gotB.Quota.Exceeded || gotB.Unavailable {
				t.Fatalf("sibling b stayed cooled after ResetQuota(a): unavail=%v quota=%+v", gotB.Unavailable, gotB.Quota)
			}
			if stB := existingModelState(gotB, modelKey); stB != nil && (stB.Quota.Exceeded || stB.Unavailable) {
				t.Fatalf("sibling b model stayed cooled after ResetQuota(a): %+v", stB)
			}

			// An unrelated metadata edit on b must not re-cool a via propagateAccountGroupActiveQuotas.
			editedB := gotB.Clone()
			editedB.Attributes = map[string]string{"note": "metadata edit"}
			if _, errUpd := mgr.Update(WithSkipPersist(ctx), editedB); errUpd != nil {
				t.Fatalf("Update(b): %v", errUpd)
			}
			gotA := mustAccountGroupAuth(t, mgr, a.ID)
			if gotA.Quota.Exceeded || gotA.Unavailable {
				t.Fatalf("metadata edit on b resurrected pre-reset quota on a: unavail=%v quota=%+v", gotA.Unavailable, gotA.Quota)
			}
			if stA := existingModelState(gotA, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
				t.Fatalf("metadata edit on b resurrected pre-reset model quota on a: %+v", stA)
			}

			if _, errReg := mgr.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			gotC := mustAccountGroupAuth(t, mgr, c.ID)
			if gotC.Quota.Exceeded || gotC.Unavailable {
				t.Fatalf("newly registered c inherited reset quota: unavail=%v quota=%+v", gotC.Unavailable, gotC.Quota)
			}

			// A subsequent post-reset unsequenced 429 must still cool both a and b.
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			for _, id := range []string{a.ID, b.ID} {
				after := mustAccountGroupAuth(t, mgr, id)
				if tc.credentialScope {
					if !after.Quota.Exceeded || after.Quota.Reason != "credential_quota" {
						t.Fatalf("post-reset unsequenced credential 429 did not cool %s: %+v", id, after.Quota)
					}
				} else if st := existingModelState(after, modelKey); st == nil || !st.Quota.Exceeded || st.Quota.Reason != "quota" {
					t.Fatalf("post-reset unsequenced model 429 did not cool %s: %+v", id, st)
				}
			}
		})
	}

	t.Run("ResetQuota preserves independent sibling failures and clears disabled model quota", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		modelQuota := "claude-reset-indep-quota-" + uuid.NewString()
		model403 := "claude-reset-indep-403-" + uuid.NewString()
		modelCF := "claude-reset-indep-cf-" + uuid.NewString()
		modelDisabled := "claude-reset-indep-disabled-" + uuid.NewString()
		keyDisabled := canonicalModelKey(modelDisabled)
		key403 := canonicalModelKey(model403)
		keyCF := canonicalModelKey(modelCF)

		a := claudeLoginAuth("reset-indep-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("reset-indep-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		// Record independent model 403, Cloudflare challenge, and auth-level 403 on b.
		mgr.MarkResult(ctx, Result{AuthID: b.ID, Provider: "claude", Model: model403, Success: false, Error: local403})
		mgr.MarkResult(ctx, Result{AuthID: b.ID, Provider: "claude", Model: modelCF, Success: false, Error: cfChallenge})
		mgr.MarkResult(ctx, Result{AuthID: b.ID, Provider: "claude", Model: "", Success: false, Error: local403})

		// Record a model quota on a (copied to b) and a credential quota on a (wrapping b), then disable modelDisabled on b.
		mgr.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: modelDisabled, Success: false, CredentialScope: false, RetryAfter: &retryHour, Error: quotaErr})
		mgr.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: modelQuota, Success: false, CredentialScope: true, RetryAfter: &retryHour, Error: quotaErr})
		mgr.mu.Lock()
		if stDis := existingModelState(mgr.auths[b.ID], keyDisabled); stDis != nil {
			stDis.Status = StatusDisabled
		}
		mgr.mu.Unlock()

		if _, _, errReset := mgr.ResetQuota(ctx, a.ID); errReset != nil {
			t.Fatalf("ResetQuota(a): %v", errReset)
		}

		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if gotB.Quota.Exceeded && gotB.Quota.Reason == "credential_quota" {
			t.Fatalf("sibling b kept credential_quota after ResetQuota(a): %+v", gotB.Quota)
		}
		if !gotB.Unavailable || !gotB.credentialRetryAfter.After(time.Now()) {
			t.Fatalf("sibling b lost independent auth 403 retry after ResetQuota(a): unavail=%v credRetry=%v", gotB.Unavailable, gotB.credentialRetryAfter)
		}
		if st403 := existingModelState(gotB, key403); st403 == nil || !st403.Unavailable || st403.LastError == nil || st403.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("sibling b lost independent model 403 after ResetQuota(a): %+v", st403)
		}
		if stCF := existingModelState(gotB, keyCF); stCF == nil || !stCF.Unavailable || stCF.Quota.Reason != "cloudflare challenge" {
			t.Fatalf("sibling b lost independent Cloudflare challenge after ResetQuota(a): %+v", stCF)
		}
		if stDis := existingModelState(gotB, keyDisabled); stDis == nil || stDis.Status != StatusDisabled || stDis.Quota.Exceeded || !stDis.NextRetryAfter.IsZero() || stDis.Unavailable {
			t.Fatalf("disabled model on b did not clear copied quota and retry deadline while preserving StatusDisabled: %+v", stDis)
		}
	})

	t.Run("resetSiblingQuota preserves newer post-reset sequenced and timestamped quotas", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-reset-newer-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		// Sequenced: pre-reset credential quota (seq 2) + post-reset shadowed model quota (seq 5), reset at seq 3.
		seqB := claudeLoginAuth("reset-seq-b-"+uuid.NewString(), accountA, base)
		ApplyCredentialResult(seqB, Result{
			AuthID:          seqB.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    2,
			ObservedSeq:     2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, base, policy)
		ApplyCredentialResult(seqB, Result{
			AuthID:          seqB.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    5,
			ObservedSeq:     5,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, base.Add(time.Second), policy)
		if !resetSiblingQuota(seqB, nil, 3, base.Add(2*time.Second)) {
			t.Fatal("resetSiblingQuota did not release pre-reset credential quota")
		}
		if seqB.Quota.Reason == "credential_quota" {
			t.Fatalf("pre-reset credential quota survived resetSiblingQuota: %+v", seqB.Quota)
		}
		if stSeq := existingModelState(seqB, modelKey); stSeq == nil || !stSeq.Quota.Exceeded || stSeq.Quota.Reason != "quota" || stSeq.quotaRecordedSeq != 5 {
			t.Fatalf("post-reset seq-5 model quota was cleared by seq-3 reset: %+v", stSeq)
		}

		// Timestamped: pre-reset credential quota (t0) + post-reset shadowed model quota (t2), reset at t1.
		tsB := claudeLoginAuth("reset-ts-b-"+uuid.NewString(), accountA, base)
		t0 := base
		t1 := base.Add(time.Minute)
		t2 := base.Add(2 * time.Minute)
		ApplyCredentialResult(tsB, Result{
			AuthID:          tsB.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t0,
			ObservedAt:      t0,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		}, t0, policy)
		ApplyCredentialResult(tsB, Result{
			AuthID:          tsB.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t2,
			ObservedAt:      t2,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, t2, policy)
		if !resetSiblingQuota(tsB, nil, 0, t1) {
			t.Fatal("resetSiblingQuota did not release pre-reset timestamped credential quota")
		}
		if tsB.Quota.Reason == "credential_quota" {
			t.Fatalf("pre-reset timestamped credential quota survived resetSiblingQuota: %+v", tsB.Quota)
		}
		if stTS := existingModelState(tsB, modelKey); stTS == nil || !stTS.Quota.Exceeded || stTS.Quota.Reason != "quota" || !stTS.QuotaObservedAt.Equal(t2) {
			t.Fatalf("post-reset t2 model quota was cleared by t1 reset: %+v", stTS)
		}
	})

	t.Run("unauthorized peer stale unsequenced quota is not inherited", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-unauth-stale-" + uuid.NewString()
		b := claudeLoginAuth("unauth-stale-b-"+uuid.NewString(), accountA, base)
		c := claudeLoginAuth("unauth-stale-c-"+uuid.NewString(), accountA, base.Add(time.Minute))
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, base, policy)
		b.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized"}
		b.Status = StatusError
		b.Unavailable = true
		b.NextRefreshAfter = time.Time{}
		b.NextRetryAfter = time.Time{}

		if InheritAccountGroupQuotaCooldowns(c, []*Auth{b}, base.Add(time.Second), policy) {
			t.Fatal("InheritAccountGroupQuotaCooldowns copied stale quota from terminally unauthorized peer")
		}
		if c.Quota.Exceeded || c.Unavailable {
			t.Fatalf("c inherited stale quota from unauthorized peer: unavail=%v quota=%+v", c.Unavailable, c.Quota)
		}
	})

	t.Run("standalone ResetAccountGroupCredentialQuota full and named model reset", func(t *testing.T) {
		accountA := uuid.NewString()
		otherAccount := uuid.NewString()
		model1 := "claude-sa-reset-m1-" + uuid.NewString()
		model2 := "claude-sa-reset-m2-" + uuid.NewString()
		key1 := canonicalModelKey(model1)
		key2 := canonicalModelKey(model2)

		a := claudeLoginAuth("sa-reset-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("sa-reset-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		disabled := claudeLoginAuth("sa-reset-dis-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
		disabled.Disabled = true
		disabled.Status = StatusDisabled
		unauth := claudeLoginAuth("sa-reset-unauth-"+uuid.NewString(), accountA, base.Add(3*time.Minute))
		unauth.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized"}
		unauth.Status = StatusError
		unauth.Unavailable = true
		other := claudeLoginAuth("sa-reset-other-"+uuid.NewString(), otherAccount, base)

		for _, m := range []string{model1, model2} {
			ApplyCredentialResultToAccountGroup(a, []*Auth{b, other}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           m,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, base, policy)
		}
		ApplyCredentialResult(b, Result{AuthID: b.ID, Provider: "claude", Model: model1, Success: false, Error: local403}, base, policy)
		ApplyCredentialResult(other, Result{AuthID: other.ID, Provider: "claude", Model: model1, Success: false, RetryAfter: &retryHour, Error: quotaErr}, base, policy)
		disabled.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: base.Add(retryHour)}
		unauth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: base.Add(retryHour)}

		peers := []*Auth{b, disabled, unauth, other}
		reset1, changed1 := ResetAccountGroupCredentialQuota(a, peers, []string{model1}, 0, base.Add(time.Second))
		if len(reset1.Models) != 1 || len(changed1) != 1 || changed1[0] != b {
			t.Fatalf("named ResetAccountGroupCredentialQuota = (%+v, %v), want model1 and [b]", reset1, changed1)
		}
		if stB1 := existingModelState(b, key1); stB1 == nil || stB1.Quota.Exceeded || !stB1.Unavailable || stB1.LastError == nil || stB1.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("named reset did not preserve independent 403 on b.model1: %+v", stB1)
		}
		if stB2 := existingModelState(b, key2); stB2 == nil || !stB2.Quota.Exceeded {
			t.Fatalf("named reset cleared unrelated b.model2: %+v", stB2)
		}
		if stOther := existingModelState(other, key1); stOther == nil || !stOther.Quota.Exceeded {
			t.Fatalf("named reset touched other-group peer: %+v", stOther)
		}
		if !disabled.Quota.Exceeded || !unauth.Quota.Exceeded {
			t.Fatalf("named reset touched disabled or unauthorized peer: dis=%+v unauth=%+v", disabled.Quota, unauth.Quota)
		}

		resetAll, changedAll := ResetAccountGroupCredentialQuota(a, peers, nil, 0, base.Add(2*time.Second))
		if len(resetAll.Models) == 0 || len(changedAll) != 1 || changedAll[0] != b {
			t.Fatalf("full ResetAccountGroupCredentialQuota = (%+v, %v), want model2 cleared and [b]", resetAll, changedAll)
		}
		if stB2 := existingModelState(b, key2); stB2 != nil && (stB2.Quota.Exceeded || stB2.Unavailable) {
			t.Fatalf("full reset did not clear b.model2: %+v", stB2)
		}
		if !disabled.Quota.Exceeded || !unauth.Quota.Exceeded {
			t.Fatalf("full reset touched disabled or unauthorized peer: dis=%+v unauth=%+v", disabled.Quota, unauth.Quota)
		}
	})
}

func TestAccountGroupResetQuotaReportsFenceOnlyPeerMutations(t *testing.T) {
	base := time.Date(2026, time.January, 30, 14, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	t.Run("full reset reports healthy peers and fences delayed pre-reset quotas after target removal", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-reset-fence-full-" + uuid.NewString()
		key := canonicalModelKey(model)

		target := claudeLoginAuth("rf-full-target-"+uuid.NewString(), accountA, base)
		healthyNoModels := claudeLoginAuth("rf-full-bare-"+uuid.NewString(), accountA, base.Add(time.Minute))
		healthyWithModel := claudeLoginAuth("rf-full-model-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
		healthyWithModel.ModelStates = map[string]*ModelState{
			key: {Status: StatusActive},
		}

		_, changed := ResetAccountGroupCredentialQuota(target, []*Auth{healthyNoModels, healthyWithModel}, nil, 0, t2)
		if len(changed) != 2 {
			t.Fatalf("ResetAccountGroupCredentialQuota changedPeers = %d, want 2", len(changed))
		}
		if !target.QuotaResetAt.Equal(t2) {
			t.Fatalf("target.QuotaResetAt = %v, want %v", target.QuotaResetAt, t2)
		}
		if !healthyNoModels.QuotaResetAt.Equal(t2) {
			t.Fatalf("healthyNoModels.QuotaResetAt = %v, want %v", healthyNoModels.QuotaResetAt, t2)
		}
		if !healthyWithModel.QuotaResetAt.Equal(t2) {
			t.Fatalf("healthyWithModel.QuotaResetAt = %v, want %v", healthyWithModel.QuotaResetAt, t2)
		}
		if st := existingModelState(healthyWithModel, key); st == nil || !st.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("healthyWithModel model fence = %+v, want %v", st, t2)
		}

		// Repeating the reset at the same timestamp must be an idempotent no-op.
		_, changedAgain := ResetAccountGroupCredentialQuota(target, []*Auth{healthyNoModels, healthyWithModel}, nil, 0, t2)
		if len(changedAgain) != 0 {
			t.Fatalf("idempotent ResetAccountGroupCredentialQuota changedPeers = %d, want 0", len(changedAgain))
		}

		// Commit only changedPeers and remove target; delayed pre-reset 429s must stay fenced.
		committed := []*Auth{healthyNoModels.Clone(), healthyWithModel.Clone()}
		lateReporter := claudeLoginAuth("rf-full-late-"+uuid.NewString(), accountA, base.Add(3*time.Minute))
		ApplyCredentialResultToAccountGroup(lateReporter, committed, Result{
			AuthID:          lateReporter.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			ObservedAt:      t1,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		for idx, peer := range committed {
			if peer.Quota.Exceeded || peer.Unavailable {
				t.Fatalf("committed peer %d accepted delayed pre-reset credential 429: unavail=%v quota=%+v", idx, peer.Unavailable, peer.Quota)
			}
		}

		ApplyCredentialResultToAccountGroup(lateReporter, committed, Result{
			AuthID:          lateReporter.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			ObservedAt:      t1,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		if st := existingModelState(committed[1], key); st != nil && (st.Quota.Exceeded || st.Unavailable) {
			t.Fatalf("committed peer accepted delayed pre-reset model 429: %+v", st)
		}
	})

	t.Run("selective full reset reports healthy auth and model fences while preserving newer model quota", func(t *testing.T) {
		accountA := uuid.NewString()
		model1 := "claude-reset-fence-sel-1-" + uuid.NewString()
		model2 := "claude-reset-fence-sel-2-" + uuid.NewString()
		key1 := canonicalModelKey(model1)
		key2 := canonicalModelKey(model2)

		target := claudeLoginAuth("rf-sel-target-"+uuid.NewString(), accountA, base)
		peer := claudeLoginAuth("rf-sel-peer-"+uuid.NewString(), accountA, base.Add(time.Minute))
		peer.ModelStates = map[string]*ModelState{
			key1: {Status: StatusActive},
			key2: {
				Status:          StatusError,
				Unavailable:     true,
				NextRetryAfter:  t3.Add(retryHour),
				QuotaObservedAt: t3,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t3.Add(retryHour),
				},
				LastError: quotaErr,
			},
		}

		_, changed := ResetAccountGroupCredentialQuota(target, []*Auth{peer}, nil, 0, t2)
		if len(changed) != 1 || changed[0] != peer {
			t.Fatalf("selective ResetAccountGroupCredentialQuota changedPeers = %v, want [peer]", changed)
		}
		if !peer.QuotaResetAt.Equal(t2) {
			t.Fatalf("peer.QuotaResetAt = %v, want %v", peer.QuotaResetAt, t2)
		}
		if st1 := existingModelState(peer, key1); st1 == nil || !st1.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("peer model1 fence = %+v, want %v", st1, t2)
		}
		if st2 := existingModelState(peer, key2); st2 == nil || !st2.Quota.Exceeded || !st2.QuotaObservedAt.Equal(t3) {
			t.Fatalf("selective reset dropped newer peer model2 quota: %+v", st2)
		}
	})

	t.Run("named model reset reports healthy, missing, and shadowless wrapped peers", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-reset-fence-named-" + uuid.NewString()
		key := canonicalModelKey(model)

		target := claudeLoginAuth("rf-named-target-"+uuid.NewString(), accountA, base)
		healthyExisting := claudeLoginAuth("rf-named-exist-"+uuid.NewString(), accountA, base.Add(time.Minute))
		healthyExisting.ModelStates = map[string]*ModelState{
			key: {Status: StatusActive},
		}
		healthyMissing := claudeLoginAuth("rf-named-miss-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
		wrappedNoShadow := claudeLoginAuth("rf-named-wrap-"+uuid.NewString(), accountA, base.Add(3*time.Minute))
		wrappedNoShadow.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: t3.Add(retryHour)}
		wrappedNoShadow.QuotaObservedAt = t3
		wrappedNoShadow.Unavailable = true
		wrappedNoShadow.Status = StatusError
		wrappedNoShadow.NextRetryAfter = t3.Add(retryHour)
		wrappedNoShadow.LastError = quotaErr
		wrappedNoShadow.ModelStates = map[string]*ModelState{
			key: {
				Status:                    StatusError,
				Unavailable:               true,
				NextRetryAfter:            t3.Add(retryHour),
				credentialQuotaPropagated: true,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: t3.Add(retryHour),
				},
				LastError: quotaErr,
			},
		}

		peers := []*Auth{healthyExisting, healthyMissing, wrappedNoShadow}
		_, changed := ResetAccountGroupCredentialQuota(target, peers, []string{model}, 0, t2)
		if len(changed) != 3 {
			t.Fatalf("named ResetAccountGroupCredentialQuota changedPeers = %d, want 3", len(changed))
		}
		if stT := existingModelState(target, key); stT == nil || !stT.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("target missing model fence = %+v, want %v", stT, t2)
		}
		for idx, peer := range peers {
			st := existingModelState(peer, key)
			if st == nil || !st.QuotaResetFenceAt.Equal(t2) {
				t.Fatalf("peer %d model fence = %+v, want %v", idx, st, t2)
			}
		}
		if !wrappedNoShadow.Quota.Exceeded || wrappedNoShadow.Quota.Reason != "credential_quota" {
			t.Fatalf("named model reset cleared newer credential_quota wrapper: %+v", wrappedNoShadow.Quota)
		}

		_, changedAgain := ResetAccountGroupCredentialQuota(target, peers, []string{model}, 0, t2)
		if len(changedAgain) != 0 {
			t.Fatalf("idempotent named ResetAccountGroupCredentialQuota changedPeers = %d, want 0", len(changedAgain))
		}

		committed := []*Auth{healthyExisting.Clone(), healthyMissing.Clone()}
		lateReporter := claudeLoginAuth("rf-named-late-"+uuid.NewString(), accountA, base.Add(4*time.Minute))
		ApplyCredentialResultToAccountGroup(lateReporter, committed, Result{
			AuthID:          lateReporter.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			ObservedAt:      t1,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		for idx, peer := range committed {
			if st := existingModelState(peer, key); st != nil && (st.Quota.Exceeded || st.Unavailable) {
				t.Fatalf("committed peer %d accepted delayed pre-reset model 429: %+v", idx, st)
			}
		}
	})
}

func TestAccountGroupUnsequencedDelayedSweepRevalidatesAgainstCurrentQuota(t *testing.T) {
	base := time.Date(2026, time.January, 30, 15, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retryMin := time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential", credentialScope: true},
		{name: "model", credentialScope: false},
	} {
		for _, mode := range []struct {
			name         string
			clearSibling bool
			remove       bool
			disable      bool
		}{
			{name: "live reporter keeping replacement"},
			{name: "live reporter cleared sibling", clearSibling: true},
			{name: "removed reporter retained quota", clearSibling: true, remove: true},
			{name: "disabled reporter retained quota", clearSibling: true, disable: true},
		} {
			t.Run(scope.name+"/"+mode.name, func(t *testing.T) {
				ctx := context.Background()
				accountA := uuid.NewString()
				model := "claude-unseq-revalidate-" + uuid.NewString()
				modelKey := canonicalModelKey(model)
				a := claudeLoginAuth("unseq-rev-a-"+uuid.NewString(), accountA, base)
				b := claudeLoginAuth("unseq-rev-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

				mgr := NewManager(nil, &RoundRobinSelector{}, nil)
				for _, auth := range []*Auth{a, b} {
					if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
						t.Fatalf("Register(%s): %v", auth.ID, errReg)
					}
				}

				// Record legacy unsequenced 1h 429 and pause before its sibling sweep.
				mgr.MarkResult(ctx, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: scope.credentialScope,
					RetryAfter:      &retryHour,
					Error:           quotaErr,
				})
				staleSnap := mustAccountGroupAuth(t, mgr, a.ID).Clone()

				// Reset the group and record a replacement legacy unsequenced 1m 429.
				if _, _, errReset := mgr.ResetQuota(ctx, a.ID); errReset != nil {
					t.Fatalf("ResetQuota(a): %v", errReset)
				}
				mgr.MarkResult(ctx, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: scope.credentialScope,
					RetryAfter:      &retryMin,
					Error:           quotaErr,
				})

				gotA := mustAccountGroupAuth(t, mgr, a.ID)
				var expectedRecover time.Time
				if scope.credentialScope {
					expectedRecover = gotA.Quota.NextRecoverAt
				} else if stA := existingModelState(gotA, modelKey); stA != nil {
					expectedRecover = stA.Quota.NextRecoverAt
				}
				if expectedRecover.IsZero() || !expectedRecover.Before(time.Now().Add(30*time.Minute)) {
					t.Fatalf("expected active 1m replacement quota on reporter a, got %v", expectedRecover)
				}

				if mode.clearSibling {
					mgr.mu.Lock()
					standby := mgr.auths[b.ID]
					standby.Quota = QuotaState{}
					standby.ModelStates = nil
					standby.Unavailable = false
					standby.Status = StatusActive
					standby.LastError = nil
					standby.StatusMessage = ""
					standby.NextRetryAfter = time.Time{}
					mgr.mu.Unlock()
				}
				if mode.remove {
					if !mgr.RemoveIf(ctx, a.ID, nil) {
						t.Fatalf("RemoveIf(%s) returned false", a.ID)
					}
				} else if mode.disable {
					disabledA := gotA.Clone()
					disabledA.Disabled = true
					disabledA.Status = StatusDisabled
					if _, errUpd := mgr.Update(WithSkipPersist(ctx), disabledA); errUpd != nil {
						t.Fatalf("Update(disabledA): %v", errUpd)
					}
				}

				// Resuming the obsolete 1h sweep must propagate only the current 1m quota.
				mgr.coolAccountGroupSiblings(ctx, staleSnap, modelKey, "", scope.credentialScope)

				gotB := mustAccountGroupAuth(t, mgr, b.ID)
				var gotRecover time.Time
				var exceeded bool
				if scope.credentialScope {
					exceeded = gotB.Quota.Exceeded
					gotRecover = gotB.Quota.NextRecoverAt
				} else if stB := existingModelState(gotB, modelKey); stB != nil {
					exceeded = stB.Quota.Exceeded
					gotRecover = stB.Quota.NextRecoverAt
				}
				if !exceeded || !gotRecover.Equal(expectedRecover) {
					t.Fatalf("sibling b quota = (exceeded=%v recover=%v), want (true %v)", exceeded, gotRecover, expectedRecover)
				}
			})
		}
	}
}

func TestAccountGroupDelayedReleaseRevalidatesAgainstCurrentQuota(t *testing.T) {
	base := time.Date(2026, time.January, 30, 16, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retryMin := time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential", credentialScope: true},
		{name: "model", credentialScope: false},
	} {
		for _, mode := range []struct {
			name           string
			replacementOn  string
			removeReporter bool
			expectCleared  bool
		}{
			{name: "no replacement clears sibling", expectCleared: true},
			{name: "replacement on live reporter keeps sibling quota", replacementOn: "a"},
			{name: "replacement on removed reporter keeps sibling quota", replacementOn: "a", removeReporter: true},
			{name: "replacement on sibling keeps sibling quota", replacementOn: "b"},
		} {
			t.Run("verify/"+scope.name+"/"+mode.name, func(t *testing.T) {
				ctx := context.Background()
				accountA := uuid.NewString()
				model := "claude-delayed-rel-" + uuid.NewString()
				modelKey := canonicalModelKey(model)
				a := claudeLoginAuth("dr-a-"+uuid.NewString(), accountA, base)
				b := claudeLoginAuth("dr-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

				mgr := NewManager(nil, &RoundRobinSelector{}, nil)
				for _, auth := range []*Auth{a, b} {
					if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
						t.Fatalf("Register(%s): %v", auth.ID, errReg)
					}
				}

				mgr.MarkResult(ctx, Result{
					AuthID:          a.ID,
					Provider:        "claude",
					Model:           model,
					Success:         false,
					CredentialScope: scope.credentialScope,
					RetryAfter:      &retryHour,
					Error:           quotaErr,
				})

				// Pause legacy unsequenced verify after releasing reporter a and group state.
				mgr.mu.Lock()
				liveA := mgr.auths[a.ID]
				eff := applyCredentialResult(ctx, liveA, Result{
					AuthID:            a.ID,
					Provider:          "claude",
					Model:             model,
					Success:           true,
					OperatorVerify:    scope.credentialScope,
					CompletedResponse: true,
				}, modelKey, time.Now(), nil, CredentialResultPolicy{}, false, mgr.currentExecutionSeq)
				if scope.credentialScope {
					mgr.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), "", true, 0, 0, time.Time{}, time.Time{}, time.Now())
				} else {
					mgr.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, 0, 0, time.Time{}, time.Time{}, time.Now())
				}
				aSnap := liveA.Clone()
				mgr.mu.Unlock()
				if scope.credentialScope && !eff.releasedCredentialQuota {
					t.Fatalf("expected credential quota release on a")
				}
				if !scope.credentialScope && !eff.releasedModelQuota {
					t.Fatalf("expected model quota release on a")
				}

				var expectedRecover time.Time
				if mode.replacementOn != "" {
					targetID := a.ID
					if mode.replacementOn == "b" {
						targetID = b.ID
					}
					mgr.MarkResult(ctx, Result{
						AuthID:          targetID,
						Provider:        "claude",
						Model:           model,
						Success:         false,
						CredentialScope: scope.credentialScope,
						RetryAfter:      &retryMin,
						Error:           quotaErr,
					})
					gotB := mustAccountGroupAuth(t, mgr, b.ID)
					if scope.credentialScope {
						expectedRecover = gotB.Quota.NextRecoverAt
					} else if st := existingModelState(gotB, modelKey); st != nil {
						expectedRecover = st.Quota.NextRecoverAt
					}
					if expectedRecover.IsZero() {
						t.Fatalf("expected active quota on sibling b after replacement 429 on %s", targetID)
					}
					if mode.removeReporter {
						if !mgr.RemoveIf(ctx, a.ID, nil) {
							t.Fatalf("RemoveIf(%s) returned false", a.ID)
						}
					}
				}

				if scope.credentialScope {
					mgr.releaseAccountGroupSiblingQuota(ctx, aSnap, 0, time.Time{}, time.Time{})
				} else {
					mgr.releaseAccountGroupSiblingModelQuota(ctx, aSnap, modelKey, model, 0, time.Time{}, time.Time{})
				}

				gotB := mustAccountGroupAuth(t, mgr, b.ID)
				var exceeded bool
				var gotRecover time.Time
				if scope.credentialScope {
					exceeded = gotB.Quota.Exceeded
					gotRecover = gotB.Quota.NextRecoverAt
				} else if stB := existingModelState(gotB, modelKey); stB != nil {
					exceeded = stB.Quota.Exceeded
					gotRecover = stB.Quota.NextRecoverAt
				}
				if mode.expectCleared {
					if exceeded {
						t.Fatalf("delayed unsequenced release did not clear b: recover=%v", gotRecover)
					}
					return
				}
				if !exceeded || !gotRecover.Equal(expectedRecover) {
					t.Fatalf("delayed unsequenced release clobbered replacement quota on b: exceeded=%v recover=%v want=%v", exceeded, gotRecover, expectedRecover)
				}
			})
		}
	}

	t.Run("reset/preserves replacement credential quota", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model := "claude-delayed-reset-cred-" + uuid.NewString()
		a := claudeLoginAuth("drr-cred-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("drr-cred-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		resetTime := time.Now()
		mgr.mu.Lock()
		liveA := mgr.auths[a.ID]
		ResetCredentialQuota(liveA, nil, resetTime)
		liveA.QuotaResetAt = resetTime
		mgr.resetAccountGroupQuotaLocked(accountGroupKey(liveA), 0, resetTime)
		aSnap := liveA.Clone()
		mgr.mu.Unlock()

		beforeReplacement := time.Now()
		mgr.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryMin,
			Error:           quotaErr,
		})
		expectedRecover := mustAccountGroupAuth(t, mgr, b.ID).Quota.NextRecoverAt
		if !expectedRecover.Before(beforeReplacement.Add(10 * time.Minute)) {
			t.Fatalf("post-reset credential 429 on b retained stale 1h deadline: %v", expectedRecover)
		}

		mgr.resetAccountGroupSiblingQuotas(ctx, aSnap, 0, resetTime)

		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if !gotB.Quota.Exceeded || !gotB.Quota.NextRecoverAt.Equal(expectedRecover) {
			t.Fatalf("delayed reset sweep cleared replacement credential quota on b: quota=%+v want=%v", gotB.Quota, expectedRecover)
		}
	})

	t.Run("reset/preserves replacement model quota and clears unrelated model", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model1 := "claude-delayed-reset-m1-" + uuid.NewString()
		model2 := "claude-delayed-reset-m2-" + uuid.NewString()
		key1 := canonicalModelKey(model1)
		key2 := canonicalModelKey(model2)
		a := claudeLoginAuth("drr-mod-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("drr-mod-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		for _, m := range []string{model1, model2} {
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           m,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
		}
		resetTime := time.Now()
		mgr.mu.Lock()
		liveA := mgr.auths[a.ID]
		ResetCredentialQuota(liveA, nil, resetTime)
		liveA.QuotaResetAt = resetTime
		mgr.resetAccountGroupQuotaLocked(accountGroupKey(liveA), 0, resetTime)
		aSnap := liveA.Clone()
		mgr.mu.Unlock()

		beforeReplacement := time.Now()
		mgr.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryMin,
			Error:           quotaErr,
		})
		expectedRecover := existingModelState(mustAccountGroupAuth(t, mgr, b.ID), key1).Quota.NextRecoverAt
		if !expectedRecover.Before(beforeReplacement.Add(10 * time.Minute)) {
			t.Fatalf("post-reset model1 429 on b retained stale 1h deadline: %v", expectedRecover)
		}

		mgr.resetAccountGroupSiblingQuotas(ctx, aSnap, 0, resetTime)

		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if st1 := existingModelState(gotB, key1); st1 == nil || !st1.Quota.Exceeded || !st1.Quota.NextRecoverAt.Equal(expectedRecover) {
			t.Fatalf("delayed reset sweep cleared replacement model1 quota on b: %+v want=%v", st1, expectedRecover)
		}
		if st2 := existingModelState(gotB, key2); st2 != nil && st2.Quota.Exceeded {
			t.Fatalf("delayed reset sweep kept unrelated model2 quota on b: %+v", st2)
		}
	})
}

func TestAccountGroupResetQuotaWrapperPreservesExecutionClock(t *testing.T) {
	base := time.Date(2026, time.January, 30, 17, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login"}

	for _, activeOnly := range []bool{false, true} {
		name := "activeOnly=false"
		if activeOnly {
			name = "activeOnly=true"
		}
		t.Run(name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-wrap-clock-" + uuid.NewString()
			key := canonicalModelKey(model)

			seedCredQuota := func(id string, offset time.Duration) *Auth {
				auth := claudeLoginAuth(id, accountA, base.Add(offset))
				auth.Quota = QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: t1.Add(time.Hour),
				}
				auth.QuotaObservedAt = t1
				auth.Unavailable = true
				auth.Status = StatusError
				auth.NextRetryAfter = t1.Add(time.Hour)
				auth.LastError = quotaErr
				return auth
			}
			a := seedCredQuota("wc-a-"+uuid.NewString(), 0)
			b := seedCredQuota("wc-b-"+uuid.NewString(), time.Minute)

			makeLocal403 := func(auth *Auth) *Auth {
				local := auth.Clone()
				local.Quota = QuotaState{}
				local.ModelStates = map[string]*ModelState{
					key: {
						Status:         StatusError,
						Unavailable:    true,
						NextRetryAfter: t1.Add(30 * time.Minute),
						UpdatedAt:      t1,
						LastError:      local403,
					},
				}
				return local
			}
			localA := makeLocal403(a)
			localB := makeLocal403(b)

			ResetAccountGroupCredentialQuota(a, []*Auth{b}, []string{model}, 0, t2)

			for label, auth := range map[string]*Auth{"target": a, "peer": b} {
				st := existingModelState(auth, key)
				if st == nil {
					t.Fatalf("%s missing materialized model state", label)
				}
				if !st.AccountEventAt.Equal(t2) {
					t.Fatalf("%s AccountEventAt = %v, want %v", label, st.AccountEventAt, t2)
				}
				if !st.UpdatedAt.IsZero() {
					t.Fatalf("%s UpdatedAt = %v, want zero", label, st.UpdatedAt)
				}
				if !st.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("%s QuotaResetFenceAt = %v, want %v", label, st.QuotaResetFenceAt, t2)
				}
				if !st.credentialQuotaPropagated {
					t.Fatalf("%s expected credentialQuotaPropagated=true", label)
				}
			}

			if !MergeCredentialModelFeedback(a, localA, t2, false, activeOnly) {
				t.Fatalf("MergeCredentialModelFeedback discarded independent 403 on target")
			}
			if !MergeCredentialModelFeedback(b, localB, t2, false, activeOnly) {
				t.Fatalf("MergeCredentialModelFeedback discarded independent 403 on peer")
			}
			for label, auth := range map[string]*Auth{"target": a, "peer": b} {
				st := existingModelState(auth, key)
				if st == nil || st.credentialQuotaShadow == nil || st.credentialQuotaShadow.LastError == nil || st.credentialQuotaShadow.LastError.HTTPStatus != http.StatusForbidden {
					t.Fatalf("%s shadow lost independent 403 after merge: %+v", label, st)
				}
			}

			ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 0, t3)
			for label, auth := range map[string]*Auth{"target": a, "peer": b} {
				st := existingModelState(auth, key)
				if st == nil || !st.Unavailable || st.LastError == nil || st.LastError.HTTPStatus != http.StatusForbidden {
					t.Fatalf("%s lost independent 403 after releasing credential_quota: %+v", label, st)
				}
			}
		})
	}
}

func TestAccountGroupRestoredQuotaMetadataUpdatePreservesUnknownSequence(t *testing.T) {
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "credential", credentialScope: true},
		{name: "model", credentialScope: false},
	} {
		t.Run("restored/"+scope.name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Now().UTC().Add(-time.Hour)
			accountUUID := uuid.NewString()
			orgUUID := uuid.NewString()
			model := "claude-restored-meta-seq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			models := []*registry.ModelInfo{{ID: model}}
			reg := registry.GetGlobalRegistry()

			a := claudeLoginAuth("rms-a-"+uuid.NewString(), accountUUID, base)
			b := claudeLoginAuth("rms-b-"+uuid.NewString(), accountUUID, base.Add(time.Minute))
			for _, auth := range []*Auth{a, b} {
				auth.Metadata["organization_uuid"] = orgUUID
				reg.RegisterClient(auth.ID, "claude", models)
				authID := auth.ID
				t.Cleanup(func() { reg.UnregisterClient(authID) })
			}

			cooldownStore := NewFileCooldownStateStore(t.TempDir())
			initial := NewManager(&antigravityReloadTestStore{}, &RoundRobinSelector{}, nil)
			initial.SetCooldownStateStore(cooldownStore)
			for _, auth := range []*Auth{a, b} {
				if _, errReg := initial.Register(ctx, auth.Clone()); errReg != nil {
					t.Fatalf("initial.Register(%s): %v", auth.ID, errReg)
				}
			}
			initial.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			records, errLoad := cooldownStore.Load(ctx)
			if errLoad != nil {
				t.Fatalf("cooldownStore.Load: %v", errLoad)
			}
			if len(records) == 0 {
				t.Fatal("expected persisted cooldown records")
			}

			reloadStore := &antigravityReloadTestStore{items: []*Auth{a.Clone(), b.Clone()}}
			restarted := NewManager(reloadStore, &RoundRobinSelector{}, nil)
			restarted.SetCooldownStateStore(cooldownStore)
			if errLoadAuths := restarted.Load(ctx); errLoadAuths != nil {
				t.Fatalf("restarted.Load: %v", errLoadAuths)
			}
			if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
				t.Fatalf("restarted.RestoreCooldownStates: %v", errRestore)
			}
			assertAccountGroupBlocked(t, restarted, a.ID, model, true)
			assertAccountGroupBlocked(t, restarted, b.ID, model, true)

			checkZeroSeq := func(stage string) {
				t.Helper()
				gotA := mustAccountGroupAuth(t, restarted, a.ID)
				if scope.credentialScope {
					if gotA.quotaRecordedSeq != 0 || gotA.cooldownRecordedSeq != 0 {
						t.Fatalf("%s: a gained sequence watermark on credential quota: quotaSeq=%d cooldownSeq=%d", stage, gotA.quotaRecordedSeq, gotA.cooldownRecordedSeq)
					}
					return
				}
				stA := existingModelState(gotA, modelKey)
				if stA == nil || !stA.Quota.Exceeded {
					t.Fatalf("%s: expected active restored model quota on a, got %+v", stage, stA)
				}
				if stA.quotaRecordedSeq != 0 || stA.cooldownRecordedSeq != 0 {
					t.Fatalf("%s: a gained sequence watermark on model quota: quotaSeq=%d cooldownSeq=%d", stage, stA.quotaRecordedSeq, stA.cooldownRecordedSeq)
				}
			}
			checkZeroSeq("after restore")

			verifySeq := restarted.NextExecutionSeq()

			editedB := mustAccountGroupAuth(t, restarted, b.ID).Clone()
			editedB.Attributes = map[string]string{"note": "metadata edit"}
			if _, errUpd := restarted.Update(WithSkipPersist(ctx), editedB); errUpd != nil {
				t.Fatalf("restarted.Update(b): %v", errUpd)
			}
			checkZeroSeq("after metadata update on b")

			restarted.MarkResult(ctx, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      verifySeq,
				Success:           true,
				OperatorVerify:    scope.credentialScope,
				CompletedResponse: true,
			})
			for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
				got := mustAccountGroupAuth(t, restarted, id)
				if got.Quota.Exceeded || got.Unavailable {
					t.Fatalf("verification did not clear %s after metadata update on b: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && st.Quota.Exceeded {
					t.Fatalf("verification did not clear %s model quota after metadata update on b: %+v", label, st)
				}
			}
		})
	}

	t.Run("auth-only 429 stamps source sequence and observed timestamp directly", func(t *testing.T) {
		ctx := context.Background()
		base := time.Now().UTC().Add(-time.Minute)
		obs := base.Add(15 * time.Second)
		accountUUID := uuid.NewString()
		a := claudeLoginAuth("ao-seq-a-"+uuid.NewString(), accountUUID, base)
		b := claudeLoginAuth("ao-seq-b-"+uuid.NewString(), accountUUID, base.Add(time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		// Seed an active non-quota auth cooldown on a so authQuotaRecordedSeq cannot rely on cooldownRecordedSeq.
		seq1 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:       a.ID,
			Provider:     "claude",
			Model:        "",
			ExecutionSeq: seq1,
			Success:      false,
			Error:        &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "temporary outage"},
		})

		seq2 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           "",
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: false,
			ObservedAt:      obs,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		gotA := mustAccountGroupAuth(t, mgr, a.ID)
		if gotA.quotaRecordedSeq != seq2 || !gotA.QuotaObservedAt.Equal(obs) {
			t.Fatalf("a auth-only 429 = (quotaSeq=%d obs=%v), want (%d %v)", gotA.quotaRecordedSeq, gotA.QuotaObservedAt, seq2, obs)
		}
		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if !gotB.Quota.Exceeded || gotB.quotaRecordedSeq != seq2 || !gotB.QuotaObservedAt.Equal(obs) {
			t.Fatalf("b copied auth-only 429 = (exceeded=%v quotaSeq=%d obs=%v), want (true %d %v)", gotB.Quota.Exceeded, gotB.quotaRecordedSeq, gotB.QuotaObservedAt, seq2, obs)
		}
	})
}

func TestAccountGroupDisabledModelDoesNotResurrectExpiredNonQuotaFailure(t *testing.T) {
	base := time.Date(2026, time.January, 30, 18, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retry30m := 30 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	err503 := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"}
	tosErr := &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "tos_violation"}

	t.Run("direct model quota release drops expired 503 on disabled model", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model := "claude-disabled-exp-503-dir-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("de503-dir-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("de503-dir-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		mgr.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry30m,
			Error:           err503,
		})

		disabledB := mustAccountGroupAuth(t, mgr, b.ID).Clone()
		disabledB.ModelStates[modelKey].Status = StatusDisabled
		if _, errUpd := mgr.Update(WithSkipPersist(ctx), disabledB); errUpd != nil {
			t.Fatalf("Update(disabledB): %v", errUpd)
		}

		now := time.Now()
		mgr.mu.Lock()
		stLive := mgr.auths[b.ID].ModelStates[modelKey]
		stLive.nonQuotaCooldownUntil = now.Add(-time.Minute)
		stLive.Quota.NextRecoverAt = now.Add(time.Hour)
		stLive.NextRetryAfter = stLive.Quota.NextRecoverAt
		mgr.mu.Unlock()

		mgr.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Unavailable || !stB.NextRetryAfter.IsZero() || stB.LastError != nil {
			t.Fatalf("disabled model resurrected expired 503 after direct quota release: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, mgr, b.ID).Clone()
		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := mgr.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}
		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if blocked, reason, next := isAuthBlockedForModel(gotB, model, time.Now()); blocked {
			t.Fatalf("re-enabled model remained blocked after expired 503: reason=%v next=%v", reason, next)
		}
	})

	t.Run("credential wrap release drops expired 503 on disabled model", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model := "claude-disabled-exp-503-wrap-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("de503-wrap-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("de503-wrap-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    mgr.NextExecutionSeq(),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		now := time.Now()
		mgr.mu.Lock()
		liveB := mgr.auths[b.ID]
		if liveB.ModelStates == nil {
			liveB.ModelStates = make(map[string]*ModelState)
		}
		liveB.ModelStates[modelKey] = &ModelState{
			Status:                    StatusDisabled,
			Unavailable:               true,
			credentialQuotaPropagated: true,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: now.Add(time.Hour),
			},
			NextRetryAfter: now.Add(time.Hour),
			LastError:      err503,
			StatusMessage:  "upstream unavailable",
			credentialQuotaShadow: &ModelState{
				Status:                StatusError,
				Unavailable:           true,
				NextRetryAfter:        now.Add(-time.Minute),
				nonQuotaCooldownUntil: now.Add(-time.Minute),
				LastError:             err503,
				StatusMessage:         "upstream unavailable",
			},
		}
		mgr.mu.Unlock()

		mgr.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             model,
			ExecutionSeq:      mgr.NextExecutionSeq(),
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Unavailable || !stB.NextRetryAfter.IsZero() || stB.LastError != nil {
			t.Fatalf("disabled model resurrected expired 503 after credential wrap release: %+v", stB)
		}

		reenabledB := mustAccountGroupAuth(t, mgr, b.ID).Clone()
		reenabledB.ModelStates[modelKey].Status = StatusActive
		if _, errUpd := mgr.Update(WithSkipPersist(ctx), reenabledB); errUpd != nil {
			t.Fatalf("Update(reenabledB): %v", errUpd)
		}
		gotB := mustAccountGroupAuth(t, mgr, b.ID)
		if blocked, reason, next := isAuthBlockedForModel(gotB, model, time.Now()); blocked {
			t.Fatalf("re-enabled model remained blocked after credential wrap release: reason=%v next=%v", reason, next)
		}
	})

	t.Run("standalone reset drops expired 503 on disabled model", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-disabled-exp-503-reset-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("de503-rst-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("de503-rst-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b.ModelStates = map[string]*ModelState{
			modelKey: {
				Status:                StatusDisabled,
				Unavailable:           true,
				NextRetryAfter:        base.Add(time.Hour),
				nonQuotaCooldownUntil: base.Add(30 * time.Minute),
				LastError:             err503,
				StatusMessage:         "upstream unavailable",
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: base.Add(time.Hour),
				},
			},
		}

		resetAt := base.Add(40 * time.Minute)
		ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 0, resetAt)
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.Status != StatusDisabled || stB.Unavailable || !stB.NextRetryAfter.IsZero() || stB.LastError != nil {
			t.Fatalf("standalone reset resurrected expired 503 on disabled model: %+v", stB)
		}

		stB.Status = StatusActive
		if blocked, reason, next := isAuthBlockedForModel(b, model, resetAt); blocked {
			t.Fatalf("re-enabled model remained blocked after standalone reset: reason=%v next=%v", reason, next)
		}
	})

	t.Run("indefinite tos_violation survives across disabled model quota stripping paths", func(t *testing.T) {
		model := "claude-disabled-tos-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		now := base.Add(10 * time.Minute)

		makeState := func(reason string, wrapped bool) *ModelState {
			return &ModelState{
				Status:                    StatusDisabled,
				Unavailable:               true,
				NextRetryAfter:            now.Add(time.Hour),
				LastError:                 tosErr,
				StatusMessage:             "tos_violation",
				credentialQuotaPropagated: wrapped,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        reason,
					NextRecoverAt: now.Add(time.Hour),
				},
			}
		}

		dirAuth := claudeLoginAuth("tos-dir-"+uuid.NewString(), uuid.NewString(), base)
		dirState := makeState("quota", false)
		dirAuth.ModelStates = map[string]*ModelState{modelKey: dirState}
		stripDirectModelQuota(dirAuth, dirState, 0, time.Time{}, now)
		if dirState.Status != StatusDisabled || !dirState.Unavailable || dirState.StatusMessage != "tos_violation" {
			t.Fatalf("stripDirectModelQuota dropped tos_violation: %+v", dirState)
		}

		wrapState := makeState("credential_quota", true)
		releaseDisabledModelWrap(wrapState, now)
		if wrapState.Status != StatusDisabled || !wrapState.Unavailable || wrapState.StatusMessage != "tos_violation" {
			t.Fatalf("releaseDisabledModelWrap dropped tos_violation: %+v", wrapState)
		}

		stripState := makeState("quota", false)
		stripModelQuota(stripState, now)
		if stripState.Status != StatusDisabled || !stripState.Unavailable || stripState.StatusMessage != "tos_violation" || !stripState.NextRetryAfter.IsZero() {
			t.Fatalf("stripModelQuota dropped tos_violation: %+v", stripState)
		}
	})
}

func TestAccountGroupCredentialWrapReleaseDoesNotFenceIndependentModelQuota(t *testing.T) {
	base := time.Date(2026, time.January, 30, 19, 0, 0, 0, time.UTC)
	retry2h := 2 * time.Hour
	retry30m := 30 * time.Minute
	retryShort := 2 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	err503 := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"}

	t.Run("verified credential wrap release allows delayed seq1 model quota and inheritance", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model := "claude-wrap-rel-indep-" + uuid.NewString()
		otherModel := "claude-wrap-rel-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("wri-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("wri-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("wri-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
		d := claudeLoginAuth("wri-d-"+uuid.NewString(), accountA, base.Add(3*time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		seq0 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:       b.ID,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq0,
			Success:      true,
		})

		// Pause A's seq1 model quota sweep before it reaches B.
		seq1 := mgr.NextExecutionSeq()
		now := time.Now()
		mgr.mu.Lock()
		liveA := mgr.auths[a.ID]
		applyCredentialResult(ctx, liveA, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return seq1 })
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(liveA, modelKey, false, now); ok {
			mgr.recordAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
		staleASnap := liveA.Clone()
		mgr.mu.Unlock()

		// Wrap B's healthy model M state with a seq2 credential quota, then release it at seq3.
		seq2 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		})
		seq3 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			ExecutionSeq:      seq3,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		})

		stB := existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey)
		if stB == nil || stB.credentialQuotaWrapResetSeq != seq2 || stB.quotaResetSeq != 0 {
			t.Fatalf("after credential wrap release, b model state = %+v, want credentialQuotaWrapResetSeq=%d quotaResetSeq=0", stB, seq2)
		}

		// Resuming A's delayed seq1 model-M sweep must still cool B.
		mgr.coolAccountGroupSiblings(ctx, staleASnap, modelKey, model, false)
		if stB = existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey); stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("delayed seq1 model quota was fenced on b after credential wrap release: %+v", stB)
		}

		// Newly admitted C must inherit A's active seq1 model-M quota via Manager.Register.
		if _, errReg := mgr.Register(WithSkipPersist(ctx), c); errReg != nil {
			t.Fatalf("Register(c): %v", errReg)
		}
		if stC := existingModelState(mustAccountGroupAuth(t, mgr, c.ID), modelKey); stC == nil || !stC.Quota.Exceeded || stC.Quota.Reason != "quota" {
			t.Fatalf("newly registered c did not inherit seq1 model quota: %+v", stC)
		}

		// Standalone inheritance must likewise copy A's seq1 model-M quota despite B's wrap watermark.
		if !InheritAccountGroupQuotaCooldowns(d, []*Auth{mustAccountGroupAuth(t, mgr, a.ID), mustAccountGroupAuth(t, mgr, b.ID)}, time.Now(), CredentialResultPolicy{}) {
			t.Fatal("InheritAccountGroupQuotaCooldowns returned false for active seq1 model quota")
		}
		if stD := existingModelState(d, modelKey); stD == nil || !stD.Quota.Exceeded || stD.Quota.Reason != "quota" {
			t.Fatalf("standalone inherit did not copy seq1 model quota onto d: %+v", stD)
		}
	})

	t.Run("natural credential wrap expiry allows delayed seq1 model quota and inheritance", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model := "claude-wrap-exp-indep-" + uuid.NewString()
		otherModel := "claude-wrap-exp-other-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		a := claudeLoginAuth("wei-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("wei-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("wei-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		seq0 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:       b.ID,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: seq0,
			Success:      true,
		})

		seq1 := mgr.NextExecutionSeq()
		now := time.Now()
		mgr.mu.Lock()
		liveA := mgr.auths[a.ID]
		applyCredentialResult(ctx, liveA, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retry2h,
			Error:           quotaErr,
		}, modelKey, now, nil, CredentialResultPolicy{}, false, func() uint64 { return seq1 })
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(liveA, modelKey, false, now); ok {
			mgr.recordAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
		staleASnap := liveA.Clone()
		mgr.mu.Unlock()

		seq2 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			ExecutionSeq:    seq2,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry30m,
			Error:           quotaErr,
		})

		// Expire the seq2 credential wrapper while keeping A's seq1 model-M shadow active.
		expired := time.Now().Add(-2 * time.Second)
		mgr.mu.Lock()
		for _, id := range []string{a.ID, b.ID} {
			auth := mgr.auths[id]
			auth.Quota.NextRecoverAt = expired
			auth.NextRetryAfter = expired
			if st := existingModelState(auth, modelKey); st != nil {
				st.Quota.NextRecoverAt = expired
				st.NextRetryAfter = expired
			}
		}
		mgr.mu.Unlock()

		seq3 := mgr.NextExecutionSeq()
		mgr.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    seq3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryShort,
			Error:           err503,
		})

		stB := existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey)
		if stB == nil || stB.credentialQuotaWrapResetSeq != seq2 || stB.quotaResetSeq != 0 {
			t.Fatalf("after natural credential wrap expiry, b model state = %+v, want credentialQuotaWrapResetSeq=%d quotaResetSeq=0", stB, seq2)
		}

		mgr.coolAccountGroupSiblings(ctx, staleASnap, modelKey, model, false)
		if stB = existingModelState(mustAccountGroupAuth(t, mgr, b.ID), modelKey); stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("delayed seq1 model quota was fenced on b after natural wrap expiry: %+v", stB)
		}

		if _, errReg := mgr.Register(WithSkipPersist(ctx), c); errReg != nil {
			t.Fatalf("Register(c): %v", errReg)
		}
		if stC := existingModelState(mustAccountGroupAuth(t, mgr, c.ID), modelKey); stC == nil || !stC.Quota.Exceeded || stC.Quota.Reason != "quota" {
			t.Fatalf("newly registered c did not inherit seq1 model quota after wrap expiry: %+v", stC)
		}
	})
}

func TestAccountGroupStandaloneResetAcceptsSequenceWatermark(t *testing.T) {
	base := time.Date(2026, time.January, 30, 18, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	t.Run("full reset fences pre-reset sequence-only failures on target, peers, and new logins", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-sa-seq-reset-full-" + uuid.NewString()

		a := claudeLoginAuth("sa-seq-full-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("sa-seq-full-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("sa-seq-full-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    1,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)
		if !a.Quota.Exceeded || !b.Quota.Exceeded {
			t.Fatalf("expected seq 1 quota to cool both a and b: a=%+v b=%+v", a.Quota, b.Quota)
		}

		_, changed := ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 2, t2)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("full reset changedPeers = %v, want [b]", changed)
		}
		if a.quotaResetSeq != 2 || b.quotaResetSeq != 2 {
			t.Fatalf("quotaResetSeq a=%d b=%d, want 2 on both", a.quotaResetSeq, b.quotaResetSeq)
		}
		if a.Quota.Exceeded || a.Unavailable || b.Quota.Exceeded || b.Unavailable {
			t.Fatalf("expected a and b active after full reset: a=%+v b=%+v", a.Quota, b.Quota)
		}

		_, changedAgain := ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 2, t2)
		if len(changedAgain) != 0 {
			t.Fatalf("idempotent full reset changedPeers = %d, want 0", len(changedAgain))
		}

		seq2Result := func(authID string) Result {
			return Result{
				AuthID:          authID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    2,
				Success:         false,
				CredentialScope: true,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, seq2Result(a.ID), t3, policy)
		if a.Quota.Exceeded || a.Unavailable || b.Quota.Exceeded || b.Unavailable {
			t.Fatalf("seq 2 failure re-cooled a or b with peer slice: a=%+v b=%+v", a.Quota, b.Quota)
		}

		ApplyCredentialResultToAccountGroup(a, nil, seq2Result(a.ID), t3, policy)
		if a.Quota.Exceeded || a.Unavailable {
			t.Fatalf("seq 2 failure re-cooled target a without peers: %+v", a.Quota)
		}

		ApplyCredentialResultToAccountGroup(b, nil, seq2Result(b.ID), t3, policy)
		if b.Quota.Exceeded || b.Unavailable {
			t.Fatalf("seq 2 failure re-cooled peer b without peers: %+v", b.Quota)
		}

		ApplyCredentialResultToAccountGroup(c, []*Auth{a, b}, seq2Result(c.ID), t3, policy)
		if c.Quota.Exceeded || c.Unavailable || a.Quota.Exceeded || b.Quota.Exceeded {
			t.Fatalf("seq 2 failure on new peer c was not fenced: c=%+v a=%+v b=%+v", c.Quota, a.Quota, b.Quota)
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    3,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		if !a.Quota.Exceeded || !b.Quota.Exceeded || a.quotaRecordedSeq != 3 || b.quotaRecordedSeq != 3 {
			t.Fatalf("expected seq 3 quota to cool both a and b: a=(%+v,seq=%d) b=(%+v,seq=%d)", a.Quota, a.quotaRecordedSeq, b.Quota, b.quotaRecordedSeq)
		}

		ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 2, t2)
		if !b.Quota.Exceeded || b.quotaRecordedSeq != 3 {
			t.Fatalf("delayed seq 2 reset cleared newer seq 3 quota on b: quota=%+v seq=%d", b.Quota, b.quotaRecordedSeq)
		}
	})

	t.Run("named model reset fences only targeted models and reports sequence-only fence advances", func(t *testing.T) {
		accountA := uuid.NewString()
		model1 := "claude-sa-seq-reset-m1-" + uuid.NewString()
		model2 := "claude-sa-seq-reset-m2-" + uuid.NewString()
		modelMissing := "claude-sa-seq-reset-miss-" + uuid.NewString()
		key1 := canonicalModelKey(model1)
		key2 := canonicalModelKey(model2)
		keyMissing := canonicalModelKey(modelMissing)

		a := claudeLoginAuth("sa-seq-named-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("sa-seq-named-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("sa-seq-named-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model1,
			ExecutionSeq:    1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)

		_, changed := ResetAccountGroupCredentialQuota(a, []*Auth{b}, []string{model1}, 2, t2)
		if len(changed) != 1 || changed[0] != b {
			t.Fatalf("named reset changedPeers = %v, want [b]", changed)
		}
		if a.quotaResetSeq != 0 || b.quotaResetSeq != 0 {
			t.Fatalf("named reset unexpectedly advanced auth quotaResetSeq: a=%d b=%d", a.quotaResetSeq, b.quotaResetSeq)
		}
		stA1 := existingModelState(a, key1)
		stB1 := existingModelState(b, key1)
		if stA1 == nil || stA1.quotaResetSeq != 2 || stA1.Quota.Exceeded || stA1.Unavailable {
			t.Fatalf("unexpected target model1 state after named reset: %+v", stA1)
		}
		if stB1 == nil || stB1.quotaResetSeq != 2 || stB1.Quota.Exceeded || stB1.Unavailable {
			t.Fatalf("unexpected peer model1 state after named reset: %+v", stB1)
		}

		_, changedMissing := ResetAccountGroupCredentialQuota(a, []*Auth{b}, []string{modelMissing}, 2, t2)
		if len(changedMissing) != 1 || changedMissing[0] != b {
			t.Fatalf("missing named reset changedPeers = %v, want [b]", changedMissing)
		}
		stAM := existingModelState(a, keyMissing)
		stBM := existingModelState(b, keyMissing)
		if stAM == nil || stAM.quotaResetSeq != 2 || !stAM.QuotaResetFenceAt.Equal(t2) || !stAM.UpdatedAt.IsZero() {
			t.Fatalf("unexpected target missing model state after named reset: %+v", stAM)
		}
		if stBM == nil || stBM.quotaResetSeq != 2 || !stBM.QuotaResetFenceAt.Equal(t2) || !stBM.UpdatedAt.IsZero() {
			t.Fatalf("unexpected peer missing model state after named reset: %+v", stBM)
		}

		seq2ModelResult := func(authID, model string) Result {
			return Result{
				AuthID:          authID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    2,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, seq2ModelResult(a.ID, model1), t3, policy)
		ApplyCredentialResultToAccountGroup(a, nil, seq2ModelResult(a.ID, model1), t3, policy)
		ApplyCredentialResultToAccountGroup(b, nil, seq2ModelResult(b.ID, model1), t3, policy)
		ApplyCredentialResultToAccountGroup(c, []*Auth{a, b}, seq2ModelResult(c.ID, model1), t3, policy)
		for label, auth := range map[string]*Auth{"a": a, "b": b, "c": c} {
			if st := existingModelState(auth, key1); st != nil && (st.Quota.Exceeded || st.Unavailable) {
				t.Fatalf("seq 2 model1 failure re-cooled %s: %+v", label, st)
			}
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, seq2ModelResult(a.ID, modelMissing), t3, policy)
		for label, auth := range map[string]*Auth{"a": a, "b": b} {
			if st := existingModelState(auth, keyMissing); st != nil && (st.Quota.Exceeded || st.Unavailable) {
				t.Fatalf("seq 2 modelMissing failure re-cooled %s: %+v", label, st)
			}
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, seq2ModelResult(a.ID, model2), t3, policy)
		for label, auth := range map[string]*Auth{"a": a, "b": b} {
			if st := existingModelState(auth, key2); st == nil || !st.Quota.Exceeded {
				t.Fatalf("expected unrelated model2 seq 2 failure to cool %s: %+v", label, st)
			}
		}

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model1,
			ExecutionSeq:    3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		for label, auth := range map[string]*Auth{"a": a, "b": b} {
			if st := existingModelState(auth, key1); st == nil || !st.Quota.Exceeded {
				t.Fatalf("expected model1 seq 3 failure to cool %s: %+v", label, st)
			}
		}

		h1 := claudeLoginAuth("sa-seq-healthy-1-"+uuid.NewString(), accountA, base)
		h2 := claudeLoginAuth("sa-seq-healthy-2-"+uuid.NewString(), accountA, base.Add(time.Minute))
		h1.QuotaResetAt = t2
		h2.QuotaResetAt = t2
		h1.ModelStates = map[string]*ModelState{key1: {Status: StatusActive, QuotaResetFenceAt: t2}}
		h2.ModelStates = map[string]*ModelState{key1: {Status: StatusActive, QuotaResetFenceAt: t2}}

		_, changedFullSeq := ResetAccountGroupCredentialQuota(h1, []*Auth{h2}, nil, 4, t2)
		if len(changedFullSeq) != 1 || changedFullSeq[0] != h2 || h1.quotaResetSeq != 4 || h2.quotaResetSeq != 4 {
			t.Fatalf("sequence-only full reset = (changed=%v, h1=%d, h2=%d), want [h2] and 4", changedFullSeq, h1.quotaResetSeq, h2.quotaResetSeq)
		}
		if _, changedFullSeqAgain := ResetAccountGroupCredentialQuota(h1, []*Auth{h2}, nil, 4, t2); len(changedFullSeqAgain) != 0 {
			t.Fatalf("idempotent sequence-only full reset changedPeers = %d, want 0", len(changedFullSeqAgain))
		}

		_, changedModelSeq := ResetAccountGroupCredentialQuota(h1, []*Auth{h2}, []string{model1}, 5, t2)
		if len(changedModelSeq) != 1 || changedModelSeq[0] != h2 ||
			h1.ModelStates[key1].quotaResetSeq != 5 || h2.ModelStates[key1].quotaResetSeq != 5 {
			t.Fatalf("sequence-only model reset = (changed=%v, h1=%d, h2=%d), want [h2] and 5", changedModelSeq, h1.ModelStates[key1].quotaResetSeq, h2.ModelStates[key1].quotaResetSeq)
		}
		if _, changedModelSeqAgain := ResetAccountGroupCredentialQuota(h1, []*Auth{h2}, []string{model1}, 5, t2); len(changedModelSeqAgain) != 0 {
			t.Fatalf("idempotent sequence-only model reset changedPeers = %d, want 0", len(changedModelSeqAgain))
		}
	})
}

func TestAccountGroupFullResetFencesPreviouslyUnseenModels(t *testing.T) {
	base := time.Date(2026, time.January, 30, 19, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login"}
	policy := CredentialResultPolicy{}

	t.Run("timestamp-based full reset clears unseen model on rejoining peer and preserves independent 403", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-full-reset-unseen-ts-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("fr-ts-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("fr-ts-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b3 := claudeLoginAuth("fr-ts-b3-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
		if !a.FullQuotaResetAt.Equal(t2) || !a.QuotaResetAt.Equal(t2) {
			t.Fatalf("expected full reset watermarks at %v, got full=%v quota=%v", t2, a.FullQuotaResetAt, a.QuotaResetAt)
		}

		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t1,
			ObservedAt:      t1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)
		ApplyCredentialResult(b, Result{
			AuthID:     b.ID,
			Provider:   "claude",
			Model:      model,
			StartedAt:  t1.Add(100 * time.Millisecond),
			ObservedAt: t1.Add(100 * time.Millisecond),
			Success:    false,
			Error:      local403,
		}, t1.Add(100*time.Millisecond), policy)
		staleB := b.Clone()

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t3, policy)
		if !memberChanged || len(changedPeers) != 0 {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns(b, [a]) = (%v, %v), want (true, [])", memberChanged, changedPeers)
		}
		if !b.FullQuotaResetAt.Equal(t2) {
			t.Fatalf("b.FullQuotaResetAt = %v, want %v", b.FullQuotaResetAt, t2)
		}
		stB := existingModelState(b, modelKey)
		if stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) || !stB.Unavailable || stB.LastError == nil || stB.LastError.HTTPStatus != http.StatusForbidden {
			t.Fatalf("rejoining b did not clear quota while preserving 403 and fence: %+v", stB)
		}
		if stA := existingModelState(a, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
			t.Fatalf("stale model quota re-cooled reset peer a: %+v", stA)
		}

		if copied := ApplyAccountGroupQuotaCooldown(staleB, []*Auth{a}, model, false, t3, policy); len(copied) != 0 {
			t.Fatalf("ApplyAccountGroupQuotaCooldown copied stale model quota past full reset: %v", copied)
		}
		if stA := existingModelState(a, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
			t.Fatalf("direct ApplyAccountGroupQuotaCooldown re-cooled reset peer a: %+v", stA)
		}

		ApplyCredentialResult(b3, Result{
			AuthID:          b3.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t3,
			ObservedAt:      t3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		memberChanged3, changedPeers3 := ReconcileAccountGroupQuotaCooldowns(b3, []*Auth{a}, t3, policy)
		if !memberChanged3 || len(changedPeers3) != 1 || changedPeers3[0] != a {
			t.Fatalf("newer b3 reconcile = (%v, %v), want (true, [a])", memberChanged3, changedPeers3)
		}
		if stB3 := existingModelState(b3, modelKey); stB3 == nil || !stB3.Quota.Exceeded {
			t.Fatalf("newer post-reset model quota on b3 was cleared: %+v", stB3)
		}
		if stA := existingModelState(a, modelKey); stA == nil || !stA.Quota.Exceeded {
			t.Fatalf("newer post-reset model quota on b3 did not copy onto a: %+v", stA)
		}
	})

	t.Run("sequence-only full reset clears unseen model on rejoining peer", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-full-reset-unseen-seq-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("fr-seq-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("fr-seq-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		b3 := claudeLoginAuth("fr-seq-b3-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ResetAccountGroupCredentialQuota(a, nil, nil, 2, t2)
		if a.fullQuotaResetSeq != 2 || a.quotaResetSeq != 2 {
			t.Fatalf("expected full reset seq 2 on a, got full=%d quota=%d", a.fullQuotaResetSeq, a.quotaResetSeq)
		}

		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t3, policy)
		if !memberChanged || len(changedPeers) != 0 {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns(b, [a]) = (%v, %v), want (true, [])", memberChanged, changedPeers)
		}
		if b.fullQuotaResetSeq != 2 {
			t.Fatalf("b.fullQuotaResetSeq = %d, want 2", b.fullQuotaResetSeq)
		}
		if stB := existingModelState(b, modelKey); stB == nil || stB.Quota.Exceeded || stB.quotaResetSeq != 2 {
			t.Fatalf("rejoining b did not clear seq 1 model quota with seq 2 fence: %+v", stB)
		}
		if stA := existingModelState(a, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
			t.Fatalf("seq 1 model quota re-cooled reset peer a: %+v", stA)
		}

		ApplyCredentialResult(b3, Result{
			AuthID:          b3.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		memberChanged3, changedPeers3 := ReconcileAccountGroupQuotaCooldowns(b3, []*Auth{a}, t3, policy)
		if !memberChanged3 || len(changedPeers3) != 1 || changedPeers3[0] != a {
			t.Fatalf("seq 3 reconcile = (%v, %v), want (true, [a])", memberChanged3, changedPeers3)
		}
		if stA := existingModelState(a, modelKey); stA == nil || !stA.Quota.Exceeded || stA.quotaRecordedSeq != 3 {
			t.Fatalf("seq 3 model quota did not copy onto a: %+v", stA)
		}
	})

	for _, sequenced := range []bool{false, true} {
		name := "credential-quota verification does not fence independent model quota/timestamp"
		if sequenced {
			name = "credential-quota verification does not fence independent model quota/sequence"
		}
		t.Run(name, func(t *testing.T) {
			accountA := uuid.NewString()
			otherModel := "claude-verify-other-" + uuid.NewString()
			model := "claude-verify-model-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("fr-ver-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("fr-ver-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			failCred := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           otherModel,
				Success:         false,
				CredentialScope: true,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			verifyCred := Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             otherModel,
				Success:           true,
				OperatorVerify:    true,
				CompletedResponse: true,
			}
			failModel := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			if sequenced {
				failCred.ExecutionSeq = 1
				verifyCred.ExecutionSeq = 2
				failModel.ExecutionSeq = 1
			} else {
				failCred.StartedAt = t0
				failCred.ObservedAt = t0
				verifyCred.StartedAt = t2
				verifyCred.ObservedAt = t2
				failModel.StartedAt = t1
				failModel.ObservedAt = t1
			}

			ApplyCredentialResultToAccountGroup(a, nil, failCred, t0, policy)
			ApplyCredentialResultToAccountGroup(a, nil, verifyCred, t2, policy)
			if !a.FullQuotaResetAt.IsZero() || a.fullQuotaResetSeq != 0 {
				t.Fatalf("credential verification unexpectedly set full reset watermarks: at=%v seq=%d", a.FullQuotaResetAt, a.fullQuotaResetSeq)
			}

			ApplyCredentialResult(b, failModel, t1, policy)
			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t3, policy)
			if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != a {
				t.Fatalf("reconcile = (%v, %v), want (true, [a])", memberChanged, changedPeers)
			}
			if stB := existingModelState(b, modelKey); stB == nil || !stB.Quota.Exceeded {
				t.Fatalf("credential verification cleared independent model quota on b: %+v", stB)
			}
			if stA := existingModelState(a, modelKey); stA == nil || !stA.Quota.Exceeded {
				t.Fatalf("independent model quota on b did not copy onto a: %+v", stA)
			}
		})
	}

	for _, removeBeforeJoin := range []bool{false, true} {
		name := "manager ResetQuota fences unseen model on join/peer present"
		if removeBeforeJoin {
			name = "manager ResetQuota fences unseen model on join/peer removed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-mgr-full-reset-unseen-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := claudeLoginAuth("fr-mgr-a-"+uuid.NewString(), accountA, base)
			if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			preResetObs := time.Now().UTC().Add(-time.Minute)
			future := time.Now().UTC().Add(retryHour)
			if _, _, errReset := mgr.ResetQuota(ctx, a.ID); errReset != nil {
				t.Fatalf("ResetQuota(a): %v", errReset)
			}
			liveA := mustAccountGroupAuth(t, mgr, a.ID)
			if liveA.FullQuotaResetAt.IsZero() {
				t.Fatalf("Manager.ResetQuota did not set FullQuotaResetAt on a")
			}
			if removeBeforeJoin {
				mgr.Remove(WithSkipPersist(ctx), a.ID)
			}

			b := claudeLoginAuth("fr-mgr-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			b.Status = StatusError
			b.Unavailable = true
			b.NextRetryAfter = future
			b.ModelStates = map[string]*ModelState{
				modelKey: {
					Status:          StatusError,
					Unavailable:     true,
					NextRetryAfter:  future,
					QuotaObservedAt: preResetObs,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "quota",
						NextRecoverAt: future,
					},
					LastError: quotaErr,
				},
			}
			if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}
			liveB := mustAccountGroupAuth(t, mgr, b.ID)
			if stB := existingModelState(liveB, modelKey); stB == nil || stB.Quota.Exceeded || stB.Unavailable {
				t.Fatalf("joining b retained pre-reset model quota: %+v", stB)
			}
			if !removeBeforeJoin {
				if stA := existingModelState(mustAccountGroupAuth(t, mgr, a.ID), modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
					t.Fatalf("joining b re-cooled reset peer a: %+v", stA)
				}
			}
		})
	}
}

func TestAccountGroupReconcilePropagatesRecoveryFencesToPeers(t *testing.T) {
	base := time.Date(2026, time.January, 30, 20, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login"}
	policy := CredentialResultPolicy{}

	for _, sequenced := range []bool{false, true} {
		name := "verified model recovery fence clears stale peers and preserves independent 403/timestamp"
		if sequenced {
			name = "verified model recovery fence clears stale peers and preserves independent 403/sequence"
		}
		t.Run(name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reconcile-peer-fence-m-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rpf-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rpf-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			c := claudeLoginAuth("rpf-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
			disabled := claudeLoginAuth("rpf-dis-"+uuid.NewString(), accountA, base.Add(3*time.Minute))
			disabled.Disabled = true
			disabled.Status = StatusDisabled
			unauth := claudeLoginAuth("rpf-unauth-"+uuid.NewString(), accountA, base.Add(4*time.Minute))
			unauth.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized"}
			unauth.Status = StatusError
			unauth.Unavailable = true

			disabled.ModelStates = map[string]*ModelState{
				modelKey: {
					Status:          StatusError,
					Unavailable:     true,
					NextRetryAfter:  t1.Add(retryHour),
					QuotaObservedAt: t1,
					Quota:           QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: t1.Add(retryHour)},
					LastError:       quotaErr,
				},
			}
			unauth.ModelStates = map[string]*ModelState{
				modelKey: {
					Status:          StatusError,
					Unavailable:     true,
					NextRetryAfter:  t1.Add(retryHour),
					QuotaObservedAt: t1,
					Quota:           QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: t1.Add(retryHour)},
					LastError:       quotaErr,
				},
			}

			failA := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			failB := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			err403B := Result{
				AuthID:     b.ID,
				Provider:   "claude",
				Model:      model,
				Success:    false,
				RetryAfter: &retryHour,
				Error:      local403,
			}
			verifyA := Result{
				AuthID:   a.ID,
				Provider: "claude",
				Model:    model,
				Success:  true,
			}
			if sequenced {
				failA.ExecutionSeq = 1
				failB.ExecutionSeq = 1
				err403B.ExecutionSeq = 1
				verifyA.ExecutionSeq = 2
			} else {
				failA.StartedAt = t1
				failA.ObservedAt = t1
				failB.StartedAt = t1
				failB.ObservedAt = t1
				err403B.StartedAt = t1.Add(100 * time.Millisecond)
				err403B.ObservedAt = t1.Add(100 * time.Millisecond)
				verifyA.StartedAt = t2
				verifyA.ObservedAt = t2
			}

			ApplyCredentialResult(a, failA, t1, policy)
			ApplyCredentialResult(b, failB, t1, policy)
			ApplyCredentialResult(b, err403B, t1.Add(100*time.Millisecond), policy)
			ApplyCredentialResultToAccountGroup(a, nil, verifyA, t2, policy)

			peers := []*Auth{b, c, disabled, unauth}
			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, peers, t3, policy)
			if memberChanged || len(changedPeers) != 2 || changedPeers[0] != b || changedPeers[1] != c {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [b c])", memberChanged, changedPeers)
			}
			stB := existingModelState(b, modelKey)
			if stB == nil || stB.Quota.Exceeded || !stB.Unavailable || stB.LastError == nil || stB.LastError.HTTPStatus != http.StatusForbidden {
				t.Fatalf("b did not clear quota while preserving independent 403: %+v", stB)
			}
			stC := existingModelState(c, modelKey)
			if stC == nil || stC.Quota.Exceeded {
				t.Fatalf("c did not receive model recovery fence: %+v", stC)
			}
			if sequenced {
				if stB.quotaResetSeq != 2 || stC.quotaResetSeq != 2 {
					t.Fatalf("expected quotaResetSeq=2 on b and c, got b=%d c=%d", stB.quotaResetSeq, stC.quotaResetSeq)
				}
			} else if !stB.QuotaResetFenceAt.Equal(t2) || !stC.QuotaResetFenceAt.Equal(t2) {
				t.Fatalf("expected QuotaResetFenceAt=%v on b and c, got b=%v c=%v", t2, stB.QuotaResetFenceAt, stC.QuotaResetFenceAt)
			}
			if !disabled.ModelStates[modelKey].Quota.Exceeded || !unauth.ModelStates[modelKey].Quota.Exceeded {
				t.Fatalf("reconcile touched disabled or unauthorized peer: dis=%+v unauth=%+v", disabled.ModelStates[modelKey], unauth.ModelStates[modelKey])
			}

			if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(a, peers, t3, policy); memberChanged2 || len(changedPeers2) != 0 {
				t.Fatalf("idempotent reconcile = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
			}
		})
	}

	t.Run("verified credential recovery fence clears stale peer credential quota while inheriting independent model quota", func(t *testing.T) {
		accountA := uuid.NewString()
		otherModel := "claude-reconcile-cred-other-" + uuid.NewString()
		model := "claude-reconcile-cred-model-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("rpf-cred-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rpf-cred-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			StartedAt:       t0,
			ObservedAt:      t0,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t0, policy)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t1,
			ObservedAt:      t1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:            a.ID,
			Provider:          "claude",
			Model:             otherModel,
			StartedAt:         t2,
			ObservedAt:        t2,
			Success:           true,
			OperatorVerify:    true,
			CompletedResponse: true,
		}, t2, policy)

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy)
		if !memberChanged || len(changedPeers) != 1 || changedPeers[0] != b {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (true, [b])", memberChanged, changedPeers)
		}
		if b.Quota.Reason == "credential_quota" || !b.QuotaResetAt.Equal(t2) {
			t.Fatalf("b credential quota not cleared with fence %v: quota=%+v resetAt=%v", t2, b.Quota, b.QuotaResetAt)
		}
		if stB := existingModelState(b, modelKey); stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" {
			t.Fatalf("b lost independent model quota on reconcile: %+v", stB)
		}
		if stA := existingModelState(a, modelKey); stA == nil || !stA.Quota.Exceeded || stA.Quota.Reason != "quota" {
			t.Fatalf("a did not inherit surviving independent model quota from b: %+v", stA)
		}
		if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy); memberChanged2 || len(changedPeers2) != 0 {
			t.Fatalf("idempotent reconcile = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
		}
	})

	t.Run("full reset fence on member with unseen model clears stale peer model quota", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-reconcile-full-unseen-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("rpf-full-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rpf-full-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t1,
			ObservedAt:      t1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy)
		if memberChanged || len(changedPeers) != 1 || changedPeers[0] != b {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [b])", memberChanged, changedPeers)
		}
		if !b.FullQuotaResetAt.Equal(t2) {
			t.Fatalf("b.FullQuotaResetAt = %v, want %v", b.FullQuotaResetAt, t2)
		}
		if stB := existingModelState(b, modelKey); stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("b stale model quota not cleared by full reset fence: %+v", stB)
		}
		if stA := existingModelState(a, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
			t.Fatalf("a was re-cooled by stale b model quota: %+v", stA)
		}
	})

	t.Run("disabled member propagates recorded recovery fence without exporting active quotas", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-reconcile-dis-m1-" + uuid.NewString()
		otherModel := "claude-reconcile-dis-m2-" + uuid.NewString()
		modelKey := canonicalModelKey(model)
		otherKey := canonicalModelKey(otherModel)

		a := claudeLoginAuth("rpf-dis-member-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rpf-dis-member-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model,
			StartedAt:       t0,
			ObservedAt:      t0,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t0, policy)
		ApplyCredentialResultToAccountGroup(a, nil, Result{
			AuthID:     a.ID,
			Provider:   "claude",
			Model:      model,
			StartedAt:  t2,
			ObservedAt: t2,
			Success:    true,
		}, t2, policy)
		ApplyCredentialResult(a, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           otherModel,
			StartedAt:       t3,
			ObservedAt:      t3,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t3, policy)
		a.Disabled = true
		a.Status = StatusDisabled

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy)
		if memberChanged || len(changedPeers) != 1 || changedPeers[0] != b {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [b])", memberChanged, changedPeers)
		}
		if stB := existingModelState(b, modelKey); stB == nil || stB.Quota.Exceeded || !stB.QuotaResetFenceAt.Equal(t2) {
			t.Fatalf("disabled member fence did not clear stale b model quota: %+v", stB)
		}
		if stBOther := existingModelState(b, otherKey); stBOther != nil {
			t.Fatalf("disabled member exported active unrelated quota onto b: %+v", stBOther)
		}
	})
}

func TestAccountGroupApplyResetFencesBeforeMergingSiblingQuota(t *testing.T) {
	base := time.Date(2026, time.January, 30, 21, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	retryTenMin := 10 * time.Minute
	retryMinute := time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager post-reset shorter model quota strips stale 1h sibling quota before delayed reset sweep", credentialScope: false},
		{name: "manager post-reset shorter credential quota strips stale 1h sibling credential quota", credentialScope: true},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-reset-before-merge-mgr-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := claudeLoginAuth("rbm-mgr-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rbm-mgr-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}

			seq1 := mgr.NextExecutionSeq()
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			staleB := mustAccountGroupAuth(t, mgr, b.ID)

			resetSnap, _, errReset := mgr.ResetQuota(ctx, a.ID)
			if errReset != nil {
				t.Fatalf("ResetQuota(a): %v", errReset)
			}
			liveAAfterReset := mustAccountGroupAuth(t, mgr, a.ID)
			resetSeq := liveAAfterReset.fullQuotaResetSeq
			resetAt := liveAAfterReset.FullQuotaResetAt

			// Restore B's pre-reset snapshot to simulate a post-reset 429 reaching B before the delayed reset sweep.
			mgr.mu.Lock()
			mgr.auths[b.ID] = staleB
			mgr.mu.Unlock()

			seq2 := mgr.NextExecutionSeq()
			beforePostReset := time.Now()
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			})

			checkShort := func(stage string) {
				t.Helper()
				liveB := mustAccountGroupAuth(t, mgr, b.ID)
				if scope.credentialScope {
					if !liveB.Quota.Exceeded || liveB.Quota.Reason != "credential_quota" || liveB.quotaRecordedSeq != seq2 {
						t.Fatalf("%s: unexpected credential quota on b: quota=%+v seq=%d wantSeq=%d", stage, liveB.Quota, liveB.quotaRecordedSeq, seq2)
					}
					if !liveB.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
						t.Fatalf("%s: b retained stale 1h credential deadline: recoverAt=%v beforePostReset=%v", stage, liveB.Quota.NextRecoverAt, beforePostReset)
					}
					return
				}
				stB := existingModelState(liveB, modelKey)
				if stB == nil || !stB.Quota.Exceeded || stB.Quota.Reason != "quota" || stB.quotaRecordedSeq != seq2 {
					t.Fatalf("%s: unexpected model quota on b: state=%+v wantSeq=%d", stage, stB, seq2)
				}
				if !stB.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
					t.Fatalf("%s: b retained stale 1h model deadline: recoverAt=%v beforePostReset=%v", stage, stB.Quota.NextRecoverAt, beforePostReset)
				}
			}

			checkShort("after post-reset 1m propagation")
			mgr.resetAccountGroupSiblingQuotas(ctx, resetSnap, resetSeq, resetAt)
			checkShort("after delayed reset sweep")

			aSnap := mustAccountGroupAuth(t, mgr, a.ID)
			bSnap := mustAccountGroupAuth(t, mgr, b.ID)
			ReconcileAccountGroupQuotaCooldowns(aSnap, []*Auth{bSnap}, time.Now(), policy)
			if scope.credentialScope {
				if !aSnap.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
					t.Fatalf("reconcile re-cooled a with stale 1h credential deadline: %+v", aSnap.Quota)
				}
			} else if stA := existingModelState(aSnap, modelKey); stA == nil || !stA.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
				t.Fatalf("reconcile re-cooled a with stale 1h model deadline: %+v", stA)
			}
		})
	}

	for _, sequenced := range []bool{false, true} {
		name := "standalone wrapped shadow strips stale 1h model shadow before merging post-reset 1m shadow/timestamp"
		if sequenced {
			name = "standalone wrapped shadow strips stale 1h model shadow before merging post-reset 1m shadow/sequence"
		}
		t.Run(name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reset-before-merge-shadow-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rbm-sh-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rbm-sh-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			shadow := &ModelState{
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: t1.Add(retryHour),
				LastError:      quotaErr,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t1.Add(retryHour),
				},
			}
			aState := &ModelState{
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: t3.Add(retryMinute),
				LastError:      quotaErr,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: t3.Add(retryMinute),
				},
			}
			b.Quota = QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: t3.Add(retryTenMin),
			}
			b.Unavailable = true
			b.Status = StatusError
			b.NextRetryAfter = t3.Add(retryTenMin)
			b.LastError = quotaErr
			if sequenced {
				shadow.cooldownRecordedSeq = 1
				shadow.quotaRecordedSeq = 1
				aState.QuotaResetFenceAt = t2
				aState.quotaResetSeq = 2
				aState.cooldownRecordedSeq = 3
				aState.quotaRecordedSeq = 3
				b.cooldownRecordedSeq = 3
				b.quotaRecordedSeq = 3
			} else {
				shadow.QuotaObservedAt = t1
				aState.QuotaResetFenceAt = t2
				aState.QuotaObservedAt = t3
				b.QuotaObservedAt = t3
			}
			a.ModelStates = map[string]*ModelState{modelKey: aState}
			b.ModelStates = map[string]*ModelState{
				modelKey: {
					Status:                    StatusError,
					Unavailable:               true,
					NextRetryAfter:            t1.Add(retryHour),
					credentialQuotaPropagated: true,
					credentialQuotaShadow:     shadow,
					Quota: QuotaState{
						Exceeded:      true,
						Reason:        "credential_quota",
						NextRecoverAt: t3.Add(retryTenMin),
					},
					LastError: quotaErr,
				},
			}

			changed := ApplyAccountGroupQuotaCooldown(a, []*Auth{b}, model, false, t3, policy)
			if len(changed) != 1 || changed[0] != b {
				t.Fatalf("ApplyAccountGroupQuotaCooldown = %v, want [b]", changed)
			}
			if !b.Quota.Exceeded || b.Quota.Reason != "credential_quota" || !b.Quota.NextRecoverAt.Equal(t3.Add(retryTenMin)) {
				t.Fatalf("b lost active credential_quota wrapper: %+v", b.Quota)
			}
			stB := existingModelState(b, modelKey)
			if stB == nil || stB.credentialQuotaShadow == nil || !stB.credentialQuotaShadow.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
				t.Fatalf("b shadow retained stale 1h deadline instead of 1m: %+v", stB)
			}
			if sequenced && stB.credentialQuotaShadow.quotaRecordedSeq != 3 {
				t.Fatalf("b shadow quotaRecordedSeq = %d, want 3", stB.credentialQuotaShadow.quotaRecordedSeq)
			}
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
		sequenced       bool
	}{
		{name: "standalone/credential/timestamp", credentialScope: true, sequenced: false},
		{name: "standalone/credential/sequence", credentialScope: true, sequenced: true},
		{name: "standalone/model/timestamp", credentialScope: false, sequenced: false},
		{name: "standalone/model/sequence", credentialScope: false, sequenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reset-before-merge-sa-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rbm-sa-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rbm-sa-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			fail1h := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			fail1m := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			}
			var resetSeq uint64
			if tc.sequenced {
				fail1h.ExecutionSeq = 1
				resetSeq = 2
				fail1m.ExecutionSeq = 3
			} else {
				fail1h.StartedAt = t1
				fail1h.ObservedAt = t1
				fail1m.StartedAt = t3
				fail1m.ObservedAt = t3
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, fail1h, t1, policy)
			ResetAccountGroupCredentialQuota(a, nil, nil, resetSeq, t2)
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, fail1m, t3, policy)

			checkPeer := func(stage string) {
				t.Helper()
				if tc.credentialScope {
					if !b.Quota.Exceeded || !b.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
						t.Fatalf("%s: b retained stale credential deadline: %+v", stage, b.Quota)
					}
					if tc.sequenced && b.quotaRecordedSeq != 3 {
						t.Fatalf("%s: b.quotaRecordedSeq = %d, want 3", stage, b.quotaRecordedSeq)
					}
					return
				}
				stB := existingModelState(b, modelKey)
				if stB == nil || !stB.Quota.Exceeded || !stB.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
					t.Fatalf("%s: b retained stale model deadline: %+v", stage, stB)
				}
				if tc.sequenced && stB.quotaRecordedSeq != 3 {
					t.Fatalf("%s: b model quotaRecordedSeq = %d, want 3", stage, stB.quotaRecordedSeq)
				}
			}

			checkPeer("after ApplyCredentialResultToAccountGroup")
			ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, resetSeq, t2)
			checkPeer("after delayed standalone reset")
		})
	}
}

func TestAccountGroupReconcilePropagatesPeerQuotasWhenMemberCannotRelay(t *testing.T) {
	base := time.Date(2026, time.January, 30, 22, 0, 0, 0, time.UTC)
	t0 := base
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, reverseOrder := range []bool{false, true} {
		name := "member with disabled model reconciles active peer model quota/b then c"
		if reverseOrder {
			name = "member with disabled model reconciles active peer model quota/c then b"
		}
		t.Run(name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-relay-dis-model-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rdm-a-"+uuid.NewString(), accountA, base)
			a.ModelStates = map[string]*ModelState{modelKey: {Status: StatusDisabled}}
			b := claudeLoginAuth("rdm-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			c := claudeLoginAuth("rdm-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))
			disabled := claudeLoginAuth("rdm-dis-"+uuid.NewString(), accountA, base.Add(3*time.Minute))
			disabled.Disabled = true
			disabled.Status = StatusDisabled
			unauth := claudeLoginAuth("rdm-unauth-"+uuid.NewString(), accountA, base.Add(4*time.Minute))
			unauth.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized"}
			unauth.Status = StatusError
			unauth.Unavailable = true

			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				StartedAt:       t1,
				ObservedAt:      t1,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t1, policy)

			peers := []*Auth{b, c, disabled, unauth}
			if reverseOrder {
				peers = []*Auth{c, b, disabled, unauth}
			}
			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, peers, t2, policy)
			if memberChanged || len(changedPeers) != 1 || changedPeers[0] != c {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [c])", memberChanged, changedPeers)
			}
			if stA := existingModelState(a, modelKey); stA == nil || stA.Status != StatusDisabled || stA.Quota.Exceeded {
				t.Fatalf("member disabled model state changed unexpectedly: %+v", stA)
			}
			if stC := existingModelState(c, modelKey); stC == nil || !stC.Quota.Exceeded || stC.Quota.Reason != "quota" {
				t.Fatalf("healthy peer c did not receive active model quota from b: %+v", stC)
			}
			if existingModelState(disabled, modelKey) != nil || existingModelState(unauth, modelKey) != nil {
				t.Fatalf("reconcile touched disabled or unauthorized peer")
			}
			if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(a, peers, t2, policy); memberChanged2 || len(changedPeers2) != 0 {
				t.Fatalf("idempotent reconcile = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
			}
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "disabled member reconciles active peer model quota without exporting its own", credentialScope: false},
		{name: "disabled member reconciles active peer credential quota without exporting its own", credentialScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-relay-dis-m-" + uuid.NewString()
			fencedModel := "claude-relay-dis-fence-" + uuid.NewString()
			otherModel := "claude-relay-dis-other-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			fencedKey := canonicalModelKey(fencedModel)
			otherKey := canonicalModelKey(otherModel)

			a := claudeLoginAuth("rdl-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rdl-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			c := claudeLoginAuth("rdl-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

			ApplyCredentialResultToAccountGroup(a, []*Auth{c}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           fencedModel,
				StartedAt:       t0,
				ObservedAt:      t0,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t0, policy)
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:     a.ID,
				Provider:   "claude",
				Model:      fencedModel,
				StartedAt:  t2,
				ObservedAt: t2,
				Success:    true,
			}, t2, policy)
			ApplyCredentialResult(a, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           otherModel,
				StartedAt:       t3,
				ObservedAt:      t3,
				Success:         false,
				CredentialScope: false,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t3, policy)
			a.Disabled = true
			a.Status = StatusDisabled

			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				StartedAt:       t1,
				ObservedAt:      t1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t1, policy)

			memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b, c}, t3, policy)
			if memberChanged || len(changedPeers) != 2 || changedPeers[0] != b || changedPeers[1] != c {
				t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (false, [b c])", memberChanged, changedPeers)
			}
			if stBFenced := existingModelState(b, fencedKey); stBFenced == nil || !stBFenced.QuotaResetFenceAt.Equal(t2) {
				t.Fatalf("peer b did not receive fencedModel fence from disabled member a: %+v", stBFenced)
			}
			stCFenced := existingModelState(c, fencedKey)
			if stCFenced == nil || !stCFenced.QuotaResetFenceAt.Equal(t2) {
				t.Fatalf("peer c did not receive fencedModel fence from disabled member a: %+v", stCFenced)
			}
			if tc.credentialScope {
				if !c.Quota.Exceeded || c.Quota.Reason != "credential_quota" {
					t.Fatalf("peer c did not receive credential_quota from b: %+v", c.Quota)
				}
				if stCFenced.credentialQuotaShadow != nil {
					t.Fatalf("peer c retained stale fencedModel shadow under credential_quota: %+v", stCFenced)
				}
			} else {
				if stCModel := existingModelState(c, modelKey); stCModel == nil || !stCModel.Quota.Exceeded || stCModel.Quota.Reason != "quota" {
					t.Fatalf("peer c did not receive active model quota from b: %+v", stCModel)
				}
				if stCFenced.Quota.Exceeded {
					t.Fatalf("peer c retained stale fencedModel quota: %+v", stCFenced)
				}
			}
			if existingModelState(b, otherKey) != nil || existingModelState(c, otherKey) != nil {
				t.Fatalf("disabled member a exported active unrelated otherModel quota")
			}
			if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b, c}, t3, policy); memberChanged2 || len(changedPeers2) != 0 {
				t.Fatalf("idempotent reconcile = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
			}
		})
	}
}

func TestAccountGroupApplyResetFencesBeforeReducingFreshReporterQuota(t *testing.T) {
	base := time.Date(2026, time.January, 30, 23, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	t4 := base.Add(4 * time.Second)
	retryHour := time.Hour
	retryThirtyMin := 30 * time.Minute
	retryTenMin := 10 * time.Minute
	retryMinute := time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	local403 := &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden on login b"}
	local503 := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "model unavailable on login b"}
	policy := CredentialResultPolicy{}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager sequenced post-reset pinned 1m model 429 on b", credentialScope: false},
		{name: "manager sequenced post-reset pinned 1m credential 429 on b", credentialScope: true},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-reset-reporter-mgr-seq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := claudeLoginAuth("rrm-seq-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rrm-seq-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			for _, auth := range []*Auth{a, b} {
				if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := mgr.NextExecutionSeq()
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			staleB := mustAccountGroupAuth(t, mgr, b.ID)

			resetSnap, _, errReset := mgr.ResetQuota(ctx, a.ID)
			if errReset != nil {
				t.Fatalf("ResetQuota(a): %v", errReset)
			}
			liveAAfterReset := mustAccountGroupAuth(t, mgr, a.ID)
			resetSeq := liveAAfterReset.fullQuotaResetSeq
			resetAt := liveAAfterReset.FullQuotaResetAt

			// Restore B's pre-reset snapshot to simulate a post-reset 429 reaching B before the delayed reset sweep.
			mgr.mu.Lock()
			mgr.auths[b.ID] = staleB
			mgr.mu.Unlock()

			seq2 := mgr.NextExecutionSeq()
			beforePostReset := time.Now()
			mgr.MarkResult(ctx, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq2,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			})

			checkBothShort := func(stage string) {
				t.Helper()
				for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
					got := mustAccountGroupAuth(t, mgr, id)
					if scope.credentialScope {
						if !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" || got.quotaRecordedSeq != seq2 {
							t.Fatalf("%s: unexpected credential quota on %s: quota=%+v seq=%d wantSeq=%d", stage, label, got.Quota, got.quotaRecordedSeq, seq2)
						}
						if !got.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
							t.Fatalf("%s: %s retained stale 1h credential deadline: recoverAt=%v beforePostReset=%v", stage, label, got.Quota.NextRecoverAt, beforePostReset)
						}
						continue
					}
					st := existingModelState(got, modelKey)
					if st == nil || !st.Quota.Exceeded || st.Quota.Reason != "quota" || st.quotaRecordedSeq != seq2 {
						t.Fatalf("%s: unexpected model quota on %s: state=%+v wantSeq=%d", stage, label, st, seq2)
					}
					if !st.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
						t.Fatalf("%s: %s retained stale 1h model deadline: recoverAt=%v beforePostReset=%v", stage, label, st.Quota.NextRecoverAt, beforePostReset)
					}
				}
			}

			checkBothShort("after post-reset 1m 429 on b")
			mgr.resetAccountGroupSiblingQuotas(ctx, resetSnap, resetSeq, resetAt)
			checkBothShort("after delayed reset sweep")
		})
	}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager unsequenced post-reset 1m model 429 on b", credentialScope: false},
		{name: "manager unsequenced post-reset 1m credential 429 on b", credentialScope: true},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-reset-reporter-mgr-unseq-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := claudeLoginAuth("rrm-unseq-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rrm-unseq-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			for _, auth := range []*Auth{a, b} {
				if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			staleB := mustAccountGroupAuth(t, mgr, b.ID)

			resetSnap, _, errReset := mgr.ResetQuota(ctx, a.ID)
			if errReset != nil {
				t.Fatalf("ResetQuota(a): %v", errReset)
			}
			liveAAfterReset := mustAccountGroupAuth(t, mgr, a.ID)
			resetSeq := liveAAfterReset.fullQuotaResetSeq
			resetAt := liveAAfterReset.FullQuotaResetAt

			mgr.mu.Lock()
			mgr.auths[b.ID] = staleB
			mgr.mu.Unlock()

			beforePostReset := time.Now()
			mgr.MarkResult(ctx, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			})

			checkBothShort := func(stage string) {
				t.Helper()
				for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
					got := mustAccountGroupAuth(t, mgr, id)
					if scope.credentialScope {
						if !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" {
							t.Fatalf("%s: unexpected credential quota on %s: quota=%+v", stage, label, got.Quota)
						}
						if !got.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
							t.Fatalf("%s: %s retained stale 1h credential deadline: recoverAt=%v beforePostReset=%v", stage, label, got.Quota.NextRecoverAt, beforePostReset)
						}
						continue
					}
					st := existingModelState(got, modelKey)
					if st == nil || !st.Quota.Exceeded || st.Quota.Reason != "quota" {
						t.Fatalf("%s: unexpected model quota on %s: state=%+v", stage, label, st)
					}
					if !st.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
						t.Fatalf("%s: %s retained stale 1h model deadline: recoverAt=%v beforePostReset=%v", stage, label, st.Quota.NextRecoverAt, beforePostReset)
					}
				}
			}

			checkBothShort("after unsequenced post-reset 1m 429 on b")
			mgr.resetAccountGroupSiblingQuotas(ctx, resetSnap, resetSeq, resetAt)
			checkBothShort("after delayed reset sweep")
		})
	}

	t.Run("manager model-scoped 1m 429 on b unwraps pre-reset credential 1h quota", func(t *testing.T) {
		ctx := context.Background()
		accountA := uuid.NewString()
		model1 := "claude-reset-unwrap-m1-" + uuid.NewString()
		model2 := "claude-reset-unwrap-m2-" + uuid.NewString()
		key1 := canonicalModelKey(model1)
		key2 := canonicalModelKey(model2)
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)

		a := claudeLoginAuth("rrm-unwrap-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rrm-unwrap-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		a.ModelStates = map[string]*ModelState{
			key1: {Status: StatusActive},
			key2: {Status: StatusActive},
		}
		b.ModelStates = map[string]*ModelState{
			key1: {Status: StatusActive},
			key2: {Status: StatusActive},
		}
		for _, auth := range []*Auth{a, b} {
			if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
				t.Fatalf("Register(%s): %v", auth.ID, errReg)
			}
		}

		mgr.MarkResult(ctx, Result{
			AuthID:          a.ID,
			Provider:        "claude",
			Model:           model1,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})
		staleB := mustAccountGroupAuth(t, mgr, b.ID)

		resetSnap, _, errReset := mgr.ResetQuota(ctx, a.ID)
		if errReset != nil {
			t.Fatalf("ResetQuota(a): %v", errReset)
		}
		liveAAfterReset := mustAccountGroupAuth(t, mgr, a.ID)
		resetSeq := liveAAfterReset.fullQuotaResetSeq
		resetAt := liveAAfterReset.FullQuotaResetAt

		mgr.mu.Lock()
		mgr.auths[b.ID] = staleB
		mgr.mu.Unlock()

		beforePostReset := time.Now()
		mgr.MarkResult(ctx, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model1,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryMinute,
			Error:           quotaErr,
		})

		checkUnwrapped := func(stage string) {
			t.Helper()
			for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
				got := mustAccountGroupAuth(t, mgr, id)
				// The auth-level "quota" reason is only the summary of the model quotas.
				if got.Quota.Reason == "credential_quota" {
					t.Fatalf("%s: %s retained credential quota after model-scoped 1m 429: %+v", stage, label, got.Quota)
				}
				if st2 := existingModelState(got, key2); st2 != nil && (st2.Quota.Exceeded || st2.Unavailable) {
					t.Fatalf("%s: %s kept unrelated model2 blocked: %+v", stage, label, st2)
				}
				st1 := existingModelState(got, key1)
				if st1 == nil || !st1.Quota.Exceeded || st1.Quota.Reason != "quota" {
					t.Fatalf("%s: %s missing model1 1m quota: %+v", stage, label, st1)
				}
				if !st1.Quota.NextRecoverAt.Before(beforePostReset.Add(retryTenMin)) {
					t.Fatalf("%s: %s retained stale 1h model1 deadline: recoverAt=%v beforePostReset=%v", stage, label, st1.Quota.NextRecoverAt, beforePostReset)
				}
			}
		}

		checkUnwrapped("after model-scoped 1m 429 on b")
		mgr.resetAccountGroupSiblingQuotas(ctx, resetSnap, resetSeq, resetAt)
		checkUnwrapped("after delayed reset sweep")
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
		sequenced       bool
	}{
		{name: "standalone model timestamped", credentialScope: false, sequenced: false},
		{name: "standalone model sequenced", credentialScope: false, sequenced: true},
		{name: "standalone credential timestamped", credentialScope: true, sequenced: false},
		{name: "standalone credential sequenced", credentialScope: true, sequenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reset-reporter-sa-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rr-sa-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rr-sa-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			fail1hOnA := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			fail1mOnB := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			}
			var resetSeq uint64
			if tc.sequenced {
				fail1hOnA.ExecutionSeq = 1
				resetSeq = 2
				fail1mOnB.ExecutionSeq = 3
			} else {
				fail1hOnA.StartedAt = t1
				fail1hOnA.ObservedAt = t1
				fail1mOnB.StartedAt = t3
				fail1mOnB.ObservedAt = t3
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, fail1hOnA, t1, policy)
			ResetAccountGroupCredentialQuota(a, nil, nil, resetSeq, t2)
			resetSnapA := a.Clone()
			_, changedPeers := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, fail1mOnB, t3, policy)
			if len(changedPeers) != 1 || changedPeers[0] != a {
				t.Fatalf("ApplyCredentialResultToAccountGroup(b) changedPeers = %v, want [a]", changedPeers)
			}

			checkBoth := func(stage string) {
				t.Helper()
				for label, got := range map[string]*Auth{"a": a, "b": b} {
					if tc.credentialScope {
						if !got.Quota.Exceeded || !got.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
							t.Fatalf("%s: %s credential quota = %+v, want %v", stage, label, got.Quota, t3.Add(retryMinute))
						}
						if tc.sequenced && got.quotaRecordedSeq != 3 {
							t.Fatalf("%s: %s quotaRecordedSeq = %d, want 3", stage, label, got.quotaRecordedSeq)
						}
						continue
					}
					st := existingModelState(got, modelKey)
					if st == nil || !st.Quota.Exceeded || !st.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
						t.Fatalf("%s: %s model quota = %+v, want %v", stage, label, st, t3.Add(retryMinute))
					}
					if tc.sequenced && st.quotaRecordedSeq != 3 {
						t.Fatalf("%s: %s model quotaRecordedSeq = %d, want 3", stage, label, st.quotaRecordedSeq)
					}
				}
			}

			checkBoth("after ApplyCredentialResultToAccountGroup(b)")
			ResetAccountGroupCredentialQuota(resetSnapA, []*Auth{b}, nil, resetSeq, t2)
			checkBoth("after delayed standalone reset")
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "independent 30m 503 survives stripping pre-reset model 1h quota", credentialScope: false},
		{name: "independent 30m 403 survives stripping pre-reset credential 1h quota", credentialScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reset-reporter-indep-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rr-indep-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rr-indep-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			indepErr := local503
			if tc.credentialScope {
				indepErr = local403
			}
			ApplyCredentialFeedback(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryThirtyMin,
				StartedAt:       base,
				ObservedAt:      base,
				Error:           indepErr,
			}, base, policy)
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           quotaErr,
			}, t1, policy)
			ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
			ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryMinute,
				StartedAt:       t3,
				ObservedAt:      t3,
				Error:           quotaErr,
			}, t3, policy)

			if tc.credentialScope {
				if !b.Quota.Exceeded || !b.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
					t.Fatalf("b credential quota = %+v, want %v", b.Quota, t3.Add(retryMinute))
				}
				if !b.Unavailable || !b.credentialRetryAfter.Equal(base.Add(retryThirtyMin)) {
					t.Fatalf("b lost independent 30m 403 retry: unavail=%v credRetry=%v", b.Unavailable, b.credentialRetryAfter)
				}
				if !a.Quota.Exceeded || !a.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
					t.Fatalf("a credential quota = %+v, want %v", a.Quota, t3.Add(retryMinute))
				}
				return
			}
			stB := existingModelState(b, modelKey)
			if stB == nil || !stB.Quota.Exceeded || !stB.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
				t.Fatalf("b model quota = %+v, want %v", stB, t3.Add(retryMinute))
			}
			if !stB.Unavailable || !stB.nonQuotaCooldownUntil.Equal(base.Add(retryThirtyMin)) || !stB.NextRetryAfter.Equal(base.Add(retryThirtyMin)) {
				t.Fatalf("b lost independent 30m 503 cooldown: %+v", stB)
			}
			stA := existingModelState(a, modelKey)
			if stA == nil || !stA.Quota.Exceeded || !stA.Quota.NextRecoverAt.Equal(t3.Add(retryMinute)) {
				t.Fatalf("a model quota = %+v, want %v", stA, t3.Add(retryMinute))
			}
		})
	}

	for _, scope := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "post-verify 1m model 429 on b with delayed release sweep", credentialScope: false},
		{name: "post-verify 1m credential 429 on b with delayed release sweep", credentialScope: true},
	} {
		t.Run("manager/"+scope.name, func(t *testing.T) {
			ctx := context.Background()
			accountA := uuid.NewString()
			model := "claude-verify-reporter-mgr-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := claudeLoginAuth("vrm-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("vrm-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
			for _, auth := range []*Auth{a, b} {
				if _, errReg := mgr.Register(WithSkipPersist(ctx), auth); errReg != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errReg)
				}
			}

			seq1 := mgr.NextExecutionSeq()
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			seq2 := mgr.NextExecutionSeq()
			mgr.mu.Lock()
			liveA := mgr.auths[a.ID]
			eff := applyCredentialResult(ctx, liveA, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				ExecutionSeq:      seq2,
				Success:           true,
				OperatorVerify:    scope.credentialScope,
				CompletedResponse: true,
			}, modelKey, time.Now(), nil, policy, false, mgr.currentExecutionSeq)
			if scope.credentialScope {
				mgr.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), "", true, seq2, seq2, time.Time{}, time.Time{}, time.Now())
			} else {
				mgr.releaseAccountGroupQuotaLocked(accountGroupKey(liveA), modelKey, false, seq2, seq2, time.Time{}, time.Time{}, time.Now())
			}
			aSnap := liveA.Clone()
			mgr.mu.Unlock()
			if scope.credentialScope && !eff.releasedCredentialQuota {
				t.Fatalf("verify did not release credential quota on a")
			}
			if !scope.credentialScope && !eff.releasedModelQuota {
				t.Fatalf("verify did not release model quota on a")
			}

			seq3 := mgr.NextExecutionSeq()
			beforePostVerify := time.Now()
			mgr.MarkResult(ctx, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq3,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryMinute,
				Error:           quotaErr,
			})

			if scope.credentialScope {
				mgr.releaseAccountGroupSiblingQuota(ctx, aSnap, seq2, time.Time{}, time.Time{})
			} else {
				mgr.releaseAccountGroupSiblingModelQuota(ctx, aSnap, modelKey, model, seq2, time.Time{}, time.Time{})
			}

			for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
				got := mustAccountGroupAuth(t, mgr, id)
				if scope.credentialScope {
					if !got.Quota.Exceeded || got.quotaRecordedSeq != seq3 || !got.Quota.NextRecoverAt.Before(beforePostVerify.Add(retryTenMin)) {
						t.Fatalf("%s retained stale pre-verify credential quota: quota=%+v seq=%d wantSeq=%d", label, got.Quota, got.quotaRecordedSeq, seq3)
					}
					continue
				}
				st := existingModelState(got, modelKey)
				if st == nil || !st.Quota.Exceeded || st.quotaRecordedSeq != seq3 || !st.Quota.NextRecoverAt.Before(beforePostVerify.Add(retryTenMin)) {
					t.Fatalf("%s retained stale pre-verify model quota: state=%+v wantSeq=%d", label, st, seq3)
				}
			}
		})

		t.Run("standalone/"+scope.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-verify-reporter-sa-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("vrsa-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("vrsa-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryHour,
				StartedAt:       t1,
				ObservedAt:      t1,
				Error:           quotaErr,
			}, t1, policy)
			ApplyCredentialResultToAccountGroup(a, nil, Result{
				AuthID:            a.ID,
				Provider:          "claude",
				Model:             model,
				Success:           true,
				OperatorVerify:    scope.credentialScope,
				CompletedResponse: true,
				StartedAt:         t2,
				ObservedAt:        t3,
			}, t3, policy)
			_, changedPeers := ApplyCredentialResultToAccountGroup(b, []*Auth{a}, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: scope.credentialScope,
				RetryAfter:      &retryMinute,
				StartedAt:       t4,
				ObservedAt:      t4,
				Error:           quotaErr,
			}, t4, policy)
			if len(changedPeers) != 1 || changedPeers[0] != a {
				t.Fatalf("ApplyCredentialResultToAccountGroup(b) changedPeers = %v, want [a]", changedPeers)
			}
			ApplyAccountGroupQuotaRelease(a, []*Auth{b}, modelKey, scope.credentialScope, 0, t3, t2, t3, policy)

			for label, got := range map[string]*Auth{"a": a, "b": b} {
				if scope.credentialScope {
					if !got.Quota.Exceeded || !got.Quota.NextRecoverAt.Equal(t4.Add(retryMinute)) {
						t.Fatalf("%s retained stale pre-verify credential quota: %+v", label, got.Quota)
					}
					continue
				}
				st := existingModelState(got, modelKey)
				if st == nil || !st.Quota.Exceeded || !st.Quota.NextRecoverAt.Equal(t4.Add(retryMinute)) {
					t.Fatalf("%s retained stale pre-verify model quota: %+v", label, st)
				}
			}
		})
	}
}

func TestAccountGroupReconcileAppliesFencesBeforeInheritingQuotas(t *testing.T) {
	base := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	retryHour := time.Hour
	retryTenMin := 10 * time.Minute
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"}
	policy := CredentialResultPolicy{}

	for _, tc := range []struct {
		name            string
		credentialScope bool
		fullReset       bool
		reverseOrder    bool
	}{
		{name: "standalone full reset model a then b", credentialScope: false, fullReset: true, reverseOrder: false},
		{name: "standalone full reset model b then a", credentialScope: false, fullReset: true, reverseOrder: true},
		{name: "standalone full reset credential a then b", credentialScope: true, fullReset: true, reverseOrder: false},
		{name: "standalone full reset credential b then a", credentialScope: true, fullReset: true, reverseOrder: true},
		{name: "standalone verify model a then b", credentialScope: false, fullReset: false, reverseOrder: false},
		{name: "standalone verify model b then a", credentialScope: false, fullReset: false, reverseOrder: true},
		{name: "standalone verify credential a then b", credentialScope: true, fullReset: false, reverseOrder: false},
		{name: "standalone verify credential b then a", credentialScope: true, fullReset: false, reverseOrder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-reconcile-fences-first-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("rff-a-"+uuid.NewString(), accountA, base)
			b := claudeLoginAuth("rff-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

			// Legacy untracked quota on b carries zero execution sequence and zero observed timestamp.
			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t1, policy)

			if tc.fullReset {
				ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
			} else if tc.credentialScope {
				a.QuotaResetAt = t2
			} else {
				a.ModelStates = map[string]*ModelState{
					modelKey: {
						Status:            StatusActive,
						QuotaResetFenceAt: t2,
					},
				}
			}

			var memberChanged bool
			var changedPeers []*Auth
			if tc.reverseOrder {
				memberChanged, changedPeers = ReconcileAccountGroupQuotaCooldowns(b, []*Auth{a}, t3, policy)
				if !memberChanged || len(changedPeers) != 0 {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns(b, [a]) = (%v, %v), want (true, [])", memberChanged, changedPeers)
				}
			} else {
				memberChanged, changedPeers = ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy)
				if memberChanged || len(changedPeers) != 1 || changedPeers[0] != b {
					t.Fatalf("ReconcileAccountGroupQuotaCooldowns(a, [b]) = (%v, %v), want (false, [b])", memberChanged, changedPeers)
				}
			}

			for label, got := range map[string]*Auth{"a": a, "b": b} {
				if tc.credentialScope {
					if got.Quota.Exceeded || got.Unavailable {
						t.Fatalf("%s stayed cooled after reconcile: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
					}
					if tc.fullReset && !got.FullQuotaResetAt.Equal(t2) {
						t.Fatalf("%s FullQuotaResetAt = %v, want %v", label, got.FullQuotaResetAt, t2)
					}
					if !got.QuotaResetAt.Equal(t2) {
						t.Fatalf("%s QuotaResetAt = %v, want %v", label, got.QuotaResetAt, t2)
					}
					continue
				}
				if got.Quota.Exceeded || got.Unavailable {
					t.Fatalf("%s remained unavailable after model fence reconcile: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && (st.Quota.Exceeded || st.Unavailable) {
					t.Fatalf("%s model stayed cooled after reconcile: %+v", label, st)
				}
				if tc.fullReset {
					if !got.FullQuotaResetAt.Equal(t2) {
						t.Fatalf("%s FullQuotaResetAt = %v, want %v", label, got.FullQuotaResetAt, t2)
					}
				} else if st := existingModelState(got, modelKey); st == nil || !st.QuotaResetFenceAt.Equal(t2) {
					t.Fatalf("%s model QuotaResetFenceAt = %+v, want %v", label, st, t2)
				}
			}

			if memberChanged2, changedPeers2 := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy); memberChanged2 || len(changedPeers2) != 0 {
				t.Fatalf("idempotent reconcile = (%v, %v), want (false, [])", memberChanged2, changedPeers2)
			}
		})
	}

	t.Run("standalone three-member reconcile clears stale quota and propagates post-reset quota", func(t *testing.T) {
		accountA := uuid.NewString()
		staleModel := "claude-rff-stale-" + uuid.NewString()
		freshModel := "claude-rff-fresh-" + uuid.NewString()
		staleKey := canonicalModelKey(staleModel)
		freshKey := canonicalModelKey(freshModel)

		a := claudeLoginAuth("rff3-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rff3-b-"+uuid.NewString(), accountA, base.Add(time.Minute))
		c := claudeLoginAuth("rff3-c-"+uuid.NewString(), accountA, base.Add(2*time.Minute))

		ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           staleModel,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)
		ApplyCredentialResult(c, Result{
			AuthID:          c.ID,
			Provider:        "claude",
			Model:           freshModel,
			Success:         false,
			CredentialScope: false,
			StartedAt:       t3,
			ObservedAt:      t3,
			RetryAfter:      &retryTenMin,
			Error:           quotaErr,
		}, t3, policy)

		memberChanged, changedPeers := ReconcileAccountGroupQuotaCooldowns(a, []*Auth{b, c}, t3, policy)
		if !memberChanged || len(changedPeers) != 2 || changedPeers[0] != b || changedPeers[1] != c {
			t.Fatalf("ReconcileAccountGroupQuotaCooldowns = (%v, %v), want (true, [b c])", memberChanged, changedPeers)
		}
		for label, got := range map[string]*Auth{"a": a, "b": b, "c": c} {
			if stStale := existingModelState(got, staleKey); stStale != nil && (stStale.Quota.Exceeded || stStale.Unavailable) {
				t.Fatalf("%s retained stale pre-reset model quota: %+v", label, stStale)
			}
			if stFresh := existingModelState(got, freshKey); stFresh == nil || !stFresh.Quota.Exceeded || !stFresh.Quota.NextRecoverAt.Equal(t3.Add(retryTenMin)) {
				t.Fatalf("%s missing post-reset fresh model quota: %+v", label, stFresh)
			}
		}
	})

	t.Run("standalone InheritAccountGroupQuotaCooldowns skips peer untracked quota fenced by target", func(t *testing.T) {
		accountA := uuid.NewString()
		model := "claude-rff-inherit-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("rffi-a-"+uuid.NewString(), accountA, base)
		b := claudeLoginAuth("rffi-b-"+uuid.NewString(), accountA, base.Add(time.Minute))

		ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
		ApplyCredentialResult(b, Result{
			AuthID:          b.ID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: false,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		}, t1, policy)

		if changed := InheritAccountGroupQuotaCooldowns(a, []*Auth{b}, t3, policy); changed {
			t.Fatalf("InheritAccountGroupQuotaCooldowns(a, [b]) = true, want false")
		}
		if stA := existingModelState(a, modelKey); stA != nil && (stA.Quota.Exceeded || stA.Unavailable) {
			t.Fatalf("a inherited peer untracked pre-reset quota despite full reset fence: %+v", stA)
		}
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
		aIDFirst        bool
	}{
		{name: "manager reconcile model a.ID < b.ID", credentialScope: false, aIDFirst: true},
		{name: "manager reconcile model b.ID < a.ID", credentialScope: false, aIDFirst: false},
		{name: "manager reconcile credential a.ID < b.ID", credentialScope: true, aIDFirst: true},
		{name: "manager reconcile credential b.ID < a.ID", credentialScope: true, aIDFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountA := uuid.NewString()
			model := "claude-rff-mgr-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			aID := "rffm-1-a-" + uuid.NewString()
			bID := "rffm-2-b-" + uuid.NewString()
			if !tc.aIDFirst {
				aID = "rffm-2-a-" + uuid.NewString()
				bID = "rffm-1-b-" + uuid.NewString()
			}
			a := claudeLoginAuth(aID, accountA, base)
			b := claudeLoginAuth(bID, accountA, base.Add(time.Minute))

			ResetAccountGroupCredentialQuota(a, nil, nil, 0, t2)
			ApplyCredentialResult(b, Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}, t1, policy)

			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			mgr.mu.Lock()
			mgr.auths[a.ID] = a
			mgr.auths[b.ID] = b
			mgr.reconcileAccountGroupCooldownsLocked(t3)
			mgr.mu.Unlock()

			for label, id := range map[string]string{"a": a.ID, "b": b.ID} {
				got := mustAccountGroupAuth(t, mgr, id)
				if got.Quota.Exceeded || got.Unavailable {
					t.Fatalf("%s stayed cooled after manager reconcile: unavail=%v quota=%+v", label, got.Unavailable, got.Quota)
				}
				if st := existingModelState(got, modelKey); st != nil && (st.Quota.Exceeded || st.Unavailable) {
					t.Fatalf("%s model stayed cooled after manager reconcile: %+v", label, st)
				}
			}
		})
	}
}

func TestAccountGroupIdentityChangeClearsDisabledModelUnavailability(t *testing.T) {
	base := time.Date(2026, time.January, 31, 1, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	quotaErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "old account quota"}

	newLogin := func(id, accountUUID, orgUUID string, offset time.Duration) *Auth {
		auth := claudeLoginAuth(id, accountUUID, base.Add(offset))
		auth.Metadata["organization_uuid"] = orgUUID
		return auth
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
		switchOrgOnly   bool
	}{
		{name: "account switch/model scope", credentialScope: false, switchOrgOnly: false},
		{name: "account switch/credential scope", credentialScope: true, switchOrgOnly: false},
		{name: "org switch/model scope", credentialScope: false, switchOrgOnly: true},
		{name: "org switch/credential scope", credentialScope: true, switchOrgOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			model := "claude-id-dis-model-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			accountA, orgA := uuid.NewString(), uuid.NewString()
			accountB, orgB := uuid.NewString(), uuid.NewString()
			if tc.switchOrgOnly {
				accountB = accountA
			}
			a1 := newLogin("id-dis-m-"+uuid.NewString(), accountA, orgA, 0)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			if _, errReg := mgr.Register(WithSkipPersist(ctx), a1); errReg != nil {
				t.Fatalf("Register(a1): %v", errReg)
			}

			mgr.MarkResult(ctx, Result{
				AuthID:          a1.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    mgr.NextExecutionSeq(),
				ObservedAt:      base.Add(time.Second),
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			disabledModel := mustAccountGroupAuth(t, mgr, a1.ID)
			stBefore := existingModelState(disabledModel, modelKey)
			if stBefore == nil || !stBefore.Unavailable || !stBefore.Quota.Exceeded {
				t.Fatalf("expected active quota before disabling model, got %+v", stBefore)
			}
			stBefore.Status = StatusDisabled
			if _, errUpd := mgr.Update(WithSkipPersist(ctx), disabledModel); errUpd != nil {
				t.Fatalf("Update(disabled model): %v", errUpd)
			}

			moved := mustAccountGroupAuth(t, mgr, a1.ID)
			moved.Metadata["account_uuid"] = accountB
			moved.Metadata["organization_uuid"] = orgB
			if _, errUpd := mgr.Update(WithSkipPersist(ctx), moved); errUpd != nil {
				t.Fatalf("Update(moved identity): %v", errUpd)
			}

			gotMoved := mustAccountGroupAuth(t, mgr, a1.ID)
			stMoved := existingModelState(gotMoved, modelKey)
			if stMoved == nil {
				t.Fatalf("expected disabled model state to be retained after identity change")
			}
			if stMoved.Status != StatusDisabled || stMoved.Unavailable || stMoved.Quota.Exceeded ||
				!stMoved.NextRetryAfter.IsZero() || stMoved.LastError != nil || stMoved.StatusMessage != "" ||
				!stMoved.LastObservedAt.IsZero() || stMoved.credentialQuotaPropagated || stMoved.credentialQuotaShadow != nil {
				t.Fatalf("disabled model retained stale old-account state after identity change: %+v", stMoved)
			}

			// Re-enable the retained model state by changing only Status back to StatusActive.
			reenabled := gotMoved.Clone()
			existingModelState(reenabled, modelKey).Status = StatusActive
			if _, errUpd := mgr.Update(WithSkipPersist(ctx), reenabled); errUpd != nil {
				t.Fatalf("Update(reenabled model): %v", errUpd)
			}

			gotReenabled := mustAccountGroupAuth(t, mgr, a1.ID)
			stReenabled := existingModelState(gotReenabled, modelKey)
			if stReenabled == nil || stReenabled.Status != StatusActive || stReenabled.Unavailable {
				t.Fatalf("re-enabled model became indefinitely blocked after identity change: %+v", stReenabled)
			}
			assertAccountGroupBlocked(t, mgr, a1.ID, model, false)
		})
	}

	t.Run("disabled auth holding active quota clears unavailability on account switch", func(t *testing.T) {
		ctx := context.Background()
		model := "claude-id-dis-auth-" + uuid.NewString()
		accountA, orgA := uuid.NewString(), uuid.NewString()
		accountB, orgB := uuid.NewString(), uuid.NewString()
		a1 := newLogin("id-dis-a-"+uuid.NewString(), accountA, orgA, 0)
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		if _, errReg := mgr.Register(WithSkipPersist(ctx), a1); errReg != nil {
			t.Fatalf("Register(a1): %v", errReg)
		}

		mgr.MarkResult(ctx, Result{
			AuthID:          a1.ID,
			Provider:        "claude",
			Model:           model,
			ExecutionSeq:    mgr.NextExecutionSeq(),
			ObservedAt:      base.Add(time.Second),
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryHour,
			Error:           quotaErr,
		})

		moved := mustAccountGroupAuth(t, mgr, a1.ID)
		moved.Disabled = true
		moved.Status = StatusDisabled
		moved.Metadata["account_uuid"] = accountB
		moved.Metadata["organization_uuid"] = orgB
		if _, errUpd := mgr.Update(WithSkipPersist(ctx), moved); errUpd != nil {
			t.Fatalf("Update(disabled moved auth): %v", errUpd)
		}

		gotMoved := mustAccountGroupAuth(t, mgr, a1.ID)
		if !gotMoved.Disabled || gotMoved.Status != StatusDisabled || gotMoved.Unavailable ||
			gotMoved.LastError != nil || gotMoved.Quota.Exceeded || gotMoved.StatusMessage != "" {
			t.Fatalf("disabled auth retained old-account unavailability after identity change: disabled=%v status=%s unavail=%v err=%+v quota=%+v msg=%q",
				gotMoved.Disabled, gotMoved.Status, gotMoved.Unavailable, gotMoved.LastError, gotMoved.Quota, gotMoved.StatusMessage)
		}

		reenabled := gotMoved.Clone()
		reenabled.Disabled = false
		reenabled.Status = StatusActive
		if _, errUpd := mgr.Update(WithSkipPersist(ctx), reenabled); errUpd != nil {
			t.Fatalf("Update(reenabled auth): %v", errUpd)
		}
		assertAccountGroupBlocked(t, mgr, a1.ID, model, false)
	})
}

func TestAccountGroupSDKReleaseRevalidatesAgainstNewerPeerQuota(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	t1 := base.Add(time.Second)
	t2 := base.Add(2 * time.Second)
	t3 := base.Add(3 * time.Second)
	t4 := base.Add(4 * time.Second)
	t5 := base.Add(5 * time.Second)
	retryHour := time.Hour
	retryLong := 2 * time.Hour
	quotaErr := &Error{Code: "rate_limit_error", Message: "quota exceeded", HTTPStatus: http.StatusTooManyRequests}
	policy := CredentialResultPolicy{}

	assertQuotaActive := func(t *testing.T, label string, got *Auth, modelKey string, credentialScope bool, wantUntil time.Time, wantSeq uint64) {
		t.Helper()
		if credentialScope {
			if !got.Quota.Exceeded || !got.Quota.NextRecoverAt.Equal(wantUntil) {
				t.Fatalf("%s credential quota = %+v, want %v", label, got.Quota, wantUntil)
			}
			if wantSeq > 0 && got.quotaRecordedSeq != wantSeq {
				t.Fatalf("%s quotaRecordedSeq = %d, want %d", label, got.quotaRecordedSeq, wantSeq)
			}
			return
		}
		st := existingModelState(got, modelKey)
		if st == nil || !st.Quota.Exceeded || !st.Quota.NextRecoverAt.Equal(wantUntil) {
			t.Fatalf("%s model quota = %+v, want %v", label, st, wantUntil)
		}
		if wantSeq > 0 && st.quotaRecordedSeq != wantSeq {
			t.Fatalf("%s model quotaRecordedSeq = %d, want %d", label, st.quotaRecordedSeq, wantSeq)
		}
	}

	assertQuotaCleared := func(t *testing.T, label string, got *Auth, modelKey string, credentialScope bool) {
		t.Helper()
		if credentialScope {
			if got.Quota.Exceeded {
				t.Fatalf("%s credential quota unexpectedly active: %+v", label, got.Quota)
			}
			return
		}
		if st := existingModelState(got, modelKey); st != nil && st.Quota.Exceeded {
			t.Fatalf("%s model quota unexpectedly active: %+v", label, st.Quota)
		}
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
		sequenced       bool
		newerOnReporter bool
	}{
		{name: "standalone sequenced credential peer newer", credentialScope: true, sequenced: true},
		{name: "standalone sequenced model peer newer", credentialScope: false, sequenced: true},
		{name: "standalone timestamped credential peer newer", credentialScope: true, sequenced: false},
		{name: "standalone timestamped model peer newer", credentialScope: false, sequenced: false},
		{name: "standalone sequenced credential reporter newer", credentialScope: true, sequenced: true, newerOnReporter: true},
		{name: "standalone timestamped model reporter newer", credentialScope: false, sequenced: false, newerOnReporter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := uuid.NewString()
			model := "claude-sdk-rel-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("sdk-rel-a-"+uuid.NewString(), account, base)
			b := claudeLoginAuth("sdk-rel-b-"+uuid.NewString(), account, base.Add(time.Minute))
			c := claudeLoginAuth("sdk-rel-c-"+uuid.NewString(), account, base.Add(2*time.Minute))

			failInitial := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			failNewer := Result{
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				Error:           quotaErr,
			}
			var releaseSeq uint64
			var releaseObs, releaseStart, newerAt time.Time
			var wantSeq uint64
			if tc.sequenced {
				failInitial.ExecutionSeq = 1
				releaseSeq = 2
				failNewer.ExecutionSeq = 3
				wantSeq = 3
				newerAt = t3
			} else {
				failInitial.StartedAt = t1
				failInitial.ObservedAt = t1
				releaseStart = t2
				releaseObs = t3
				failNewer.StartedAt = t4
				failNewer.ObservedAt = t4
				newerAt = t4
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b, c}, failInitial, t1, policy)
			if tc.newerOnReporter {
				failNewer.AuthID = a.ID
				applyCredentialResult(context.Background(), a, failNewer, modelKey, newerAt, nil, policy, false, func() uint64 { return standaloneObservationSeq(failNewer) })
			} else {
				failNewer.AuthID = b.ID
				applyCredentialResult(context.Background(), b, failNewer, modelKey, newerAt, nil, policy, false, func() uint64 { return standaloneObservationSeq(failNewer) })
			}

			changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b, c}, model, tc.credentialScope, releaseSeq, releaseObs, releaseStart, t5, policy)
			if len(changed) != 0 {
				t.Fatalf("ApplyAccountGroupQuotaRelease changed = %v, want empty", changed)
			}
			if tc.newerOnReporter {
				assertQuotaActive(t, "a", a, modelKey, tc.credentialScope, newerAt.Add(retryLong), wantSeq)
				assertQuotaActive(t, "b", b, modelKey, tc.credentialScope, t1.Add(retryHour), map[bool]uint64{true: 1, false: 0}[tc.sequenced])
			} else {
				assertQuotaActive(t, "b", b, modelKey, tc.credentialScope, newerAt.Add(retryLong), wantSeq)
			}
			assertQuotaActive(t, "c", c, modelKey, tc.credentialScope, t1.Add(retryHour), map[bool]uint64{true: 1, false: 0}[tc.sequenced])
		})
	}

	t.Run("standalone release clears all peers when no newer quota exists", func(t *testing.T) {
		account := uuid.NewString()
		model := "claude-sdk-rel-clear-" + uuid.NewString()
		modelKey := canonicalModelKey(model)

		a := claudeLoginAuth("sdk-rel-ca-"+uuid.NewString(), account, base)
		b := claudeLoginAuth("sdk-rel-cb-"+uuid.NewString(), account, base.Add(time.Minute))
		c := claudeLoginAuth("sdk-rel-cc-"+uuid.NewString(), account, base.Add(2*time.Minute))

		ApplyCredentialResultToAccountGroup(a, []*Auth{b, c}, Result{
			AuthID:       a.ID,
			Provider:     "claude",
			Model:        model,
			ExecutionSeq: 1,
			Success:      false,
			RetryAfter:   &retryHour,
			Error:        quotaErr,
		}, t1, policy)

		changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b, c}, model, false, 2, t2, t2, t3, policy)
		if len(changed) != 2 {
			t.Fatalf("ApplyAccountGroupQuotaRelease changed = %d, want 2", len(changed))
		}
		assertQuotaCleared(t, "b", b, modelKey, false)
		assertQuotaCleared(t, "c", c, modelKey, false)
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
		sequenced       bool
	}{
		{name: "standalone delayed reset sequenced credential", credentialScope: true, sequenced: true},
		{name: "standalone delayed reset sequenced model", credentialScope: false, sequenced: true},
		{name: "standalone delayed reset timestamped credential", credentialScope: true, sequenced: false},
		{name: "standalone delayed reset timestamped model", credentialScope: false, sequenced: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := uuid.NewString()
			model := "claude-sdk-reset-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			a := claudeLoginAuth("sdk-rst-a-"+uuid.NewString(), account, base)
			b := claudeLoginAuth("sdk-rst-b-"+uuid.NewString(), account, base.Add(time.Minute))
			c := claudeLoginAuth("sdk-rst-c-"+uuid.NewString(), account, base.Add(2*time.Minute))

			failInitial := Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			}
			failPostReset := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				Error:           quotaErr,
			}
			var resetSeq, wantSeq uint64
			if tc.sequenced {
				failInitial.ExecutionSeq = 1
				resetSeq = 2
				failPostReset.ExecutionSeq = 3
				wantSeq = 3
			} else {
				failInitial.StartedAt = t1
				failInitial.ObservedAt = t1
				failPostReset.StartedAt = t3
				failPostReset.ObservedAt = t3
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b, c}, failInitial, t1, policy)
			ResetAccountGroupCredentialQuota(a, nil, nil, resetSeq, t2)
			resetSnapA := a.Clone()
			applyCredentialResult(context.Background(), b, failPostReset, modelKey, t3, nil, policy, false, func() uint64 { return standaloneObservationSeq(failPostReset) })

			_, changedPeers := ResetAccountGroupCredentialQuota(resetSnapA, []*Auth{b, c}, nil, resetSeq, t2)
			// The peers keep their quotas but gain the full reset watermark, so both need persisting.
			if tc.credentialScope && (len(changedPeers) != 2 || !b.FullQuotaResetAt.Equal(t2) || !c.FullQuotaResetAt.Equal(t2)) {
				t.Fatalf("ResetAccountGroupCredentialQuota changedPeers = %v, want [b c] carrying the full reset fence", changedPeers)
			}
			assertQuotaActive(t, "b", b, modelKey, tc.credentialScope, t3.Add(retryLong), wantSeq)
			assertQuotaActive(t, "c", c, modelKey, tc.credentialScope, t1.Add(retryHour), map[bool]uint64{true: 1, false: 0}[tc.sequenced])
		})
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "manager release checks peer quota when retained cache is empty credential", credentialScope: true},
		{name: "manager release checks peer quota when retained cache is empty model", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account := uuid.NewString()
			org := uuid.NewString()
			model := "claude-mgr-rel-peer-" + uuid.NewString()
			modelKey := canonicalModelKey(model)

			newLogin := func(id string, offset time.Duration) *Auth {
				return &Auth{
					ID:        id,
					Provider:  "claude",
					Status:    StatusActive,
					CreatedAt: base.Add(offset),
					Metadata: map[string]any{
						"account_uuid":      account,
						"organization_uuid": org,
					},
				}
			}

			a := newLogin("mgr-rp-a-"+uuid.NewString(), 0)
			b := newLogin("mgr-rp-b-"+uuid.NewString(), time.Minute)
			c := newLogin("mgr-rp-c-"+uuid.NewString(), 2*time.Minute)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, login := range []*Auth{a, b, c} {
				if _, errReg := mgr.Register(WithSkipPersist(ctx), login); errReg != nil {
					t.Fatalf("Register(%s): %v", login.ID, errReg)
				}
			}

			// The recorded watermark is the manager's dispatch counter, so allocate the sequence reported below.
			seq1 := mgr.NextExecutionSeq()
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    seq1,
				ObservedAt:      t1,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})

			// The manager times cooldowns from its own clock, so take the copied deadline as recorded.
			initialC := mustAccountGroupAuth(t, mgr, c.ID)
			wantC := initialC.Quota.NextRecoverAt
			if !tc.credentialScope {
				wantC = existingModelState(initialC, modelKey).Quota.NextRecoverAt
			}

			mgr.mu.Lock()
			applyCredentialResult(ctx, mgr.auths[b.ID], Result{
				AuthID:          b.ID,
				Provider:        "claude",
				Model:           model,
				ExecutionSeq:    3,
				ObservedAt:      t3,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryLong,
				Error:           quotaErr,
			}, modelKey, t3, nil, CredentialResultPolicy{}, false, func() uint64 { return 3 })
			delete(mgr.accountGroupQuotas, AccountGroupKey(a))
			reporterSnap := mgr.auths[a.ID].Clone()
			mgr.mu.Unlock()

			if tc.credentialScope {
				mgr.releaseAccountGroupSiblingQuota(ctx, reporterSnap, 2, t2, t2)
			} else {
				mgr.releaseAccountGroupSiblingModelQuota(ctx, reporterSnap, modelKey, model, 2, t2, t2)
			}

			gotB := mustAccountGroupAuth(t, mgr, b.ID)
			gotC := mustAccountGroupAuth(t, mgr, c.ID)
			assertQuotaActive(t, "b", gotB, modelKey, tc.credentialScope, t3.Add(retryLong), 3)
			assertQuotaActive(t, "c", gotC, modelKey, tc.credentialScope, wantC, 1)
		})
	}
}

func TestAccountGroupRetainedQuotaHonorsIncomingResetFences(t *testing.T) {
	base := time.Date(2026, time.January, 31, 2, 0, 0, 0, time.UTC)
	retryHour := time.Hour
	retryMinute := time.Minute
	quotaErr := &Error{Code: "rate_limit_error", Message: "quota exceeded", HTTPStatus: http.StatusTooManyRequests}

	newLogin := func(id, accountUUID, orgUUID string, offset time.Duration) *Auth {
		auth := claudeLoginAuth(id, accountUUID, base.Add(offset))
		auth.Metadata["organization_uuid"] = orgUUID
		return auth
	}

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "full reset clears untracked retained credential quota", credentialScope: true},
		{name: "full reset clears untracked retained model quota", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account, org := uuid.NewString(), uuid.NewString()
			model := "claude-ret-full-" + uuid.NewString()
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := newLogin("ret-full-a-"+uuid.NewString(), account, org, 0)
			if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			if !mgr.RemoveIf(ctx, a.ID, nil) {
				t.Fatalf("RemoveIf(a) returned false")
			}

			b := newLogin("ret-full-b-"+uuid.NewString(), account, org, time.Minute)
			ResetAccountGroupCredentialQuota(b, nil, nil, 0, time.Now().Add(time.Second))
			if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}
			assertAccountGroupBlocked(t, mgr, b.ID, model, false)

			c := newLogin("ret-full-c-"+uuid.NewString(), account, org, 2*time.Minute)
			if _, errReg := mgr.Register(WithSkipPersist(ctx), c); errReg != nil {
				t.Fatalf("Register(c): %v", errReg)
			}
			assertAccountGroupBlocked(t, mgr, c.ID, model, false)
		})
	}

	t.Run("named model reset clears only matching untracked retained model quota", func(t *testing.T) {
		ctx := context.Background()
		account, org := uuid.NewString(), uuid.NewString()
		model1 := "claude-ret-m1-" + uuid.NewString()
		model2 := "claude-ret-m2-" + uuid.NewString()
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)

		a := newLogin("ret-nm-a-"+uuid.NewString(), account, org, 0)
		if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		for _, m := range []string{model1, model2} {
			mgr.MarkResult(ctx, Result{
				AuthID:     a.ID,
				Provider:   "claude",
				Model:      m,
				Success:    false,
				RetryAfter: &retryHour,
				Error:      quotaErr,
			})
		}
		if !mgr.RemoveIf(ctx, a.ID, nil) {
			t.Fatalf("RemoveIf(a) returned false")
		}

		b := newLogin("ret-nm-b-"+uuid.NewString(), account, org, time.Minute)
		ResetAccountGroupCredentialQuota(b, nil, []string{model1}, 0, time.Now().Add(time.Second))
		if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}
		assertAccountGroupBlocked(t, mgr, b.ID, model1, false)
		assertAccountGroupBlocked(t, mgr, b.ID, model2, true)
	})

	for _, tc := range []struct {
		name            string
		credentialScope bool
	}{
		{name: "incoming verify fence clears untracked retained credential quota", credentialScope: true},
		{name: "incoming verify fence clears untracked retained model quota", credentialScope: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account, org := uuid.NewString(), uuid.NewString()
			model := "claude-ret-ver-" + uuid.NewString()
			modelKey := canonicalModelKey(model)
			mgr := NewManager(nil, &RoundRobinSelector{}, nil)

			a := newLogin("ret-ver-a-"+uuid.NewString(), account, org, 0)
			if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
				t.Fatalf("Register(a): %v", errReg)
			}
			mgr.MarkResult(ctx, Result{
				AuthID:          a.ID,
				Provider:        "claude",
				Model:           model,
				Success:         false,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryHour,
				Error:           quotaErr,
			})
			if !mgr.RemoveIf(ctx, a.ID, nil) {
				t.Fatalf("RemoveIf(a) returned false")
			}

			b := newLogin("ret-ver-b-"+uuid.NewString(), account, org, time.Minute)
			fenceAt := time.Now().Add(time.Second)
			if tc.credentialScope {
				b.QuotaResetAt = fenceAt
			} else {
				b.ModelStates = map[string]*ModelState{
					modelKey: {
						Status:            StatusActive,
						QuotaResetFenceAt: fenceAt,
					},
				}
			}
			if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
				t.Fatalf("Register(b): %v", errReg)
			}
			assertAccountGroupBlocked(t, mgr, b.ID, model, false)
		})
	}

	t.Run("post-reset unsequenced quota on previously unseen model survives RemoveIf", func(t *testing.T) {
		ctx := context.Background()
		account, org := uuid.NewString(), uuid.NewString()
		modelUnseen := "claude-ret-unseen-" + uuid.NewString()
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)

		a := newLogin("ret-unseen-a-"+uuid.NewString(), account, org, 0)
		if _, errReg := mgr.Register(WithSkipPersist(ctx), a); errReg != nil {
			t.Fatalf("Register(a): %v", errReg)
		}
		if _, _, errReset := mgr.ResetQuota(ctx, a.ID); errReset != nil {
			t.Fatalf("ResetQuota(a): %v", errReset)
		}
		resetSnap := mustAccountGroupAuth(t, mgr, a.ID)

		mgr.MarkResult(ctx, Result{
			AuthID:     a.ID,
			Provider:   "claude",
			Model:      modelUnseen,
			Success:    false,
			RetryAfter: &retryMinute,
			Error:      quotaErr,
		})
		if !mgr.RemoveIf(ctx, a.ID, nil) {
			t.Fatalf("RemoveIf(a) returned false")
		}

		b := newLogin("ret-unseen-b-"+uuid.NewString(), account, org, time.Minute)
		b.fullQuotaResetSeq = resetSnap.fullQuotaResetSeq
		b.FullQuotaResetAt = resetSnap.FullQuotaResetAt
		if _, errReg := mgr.Register(WithSkipPersist(ctx), b); errReg != nil {
			t.Fatalf("Register(b): %v", errReg)
		}
		assertAccountGroupBlocked(t, mgr, b.ID, modelUnseen, true)
	})
}

func TestAccountGroupExpiredNonQuotaFailureKeepsQuotaProvenanceUnknown(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	quotaUntil := base.Add(time.Hour)
	failedAt := base.Add(time.Second)
	retryAfter := time.Minute
	succeededAt := failedAt.Add(retryAfter + time.Second)
	policy := CredentialResultPolicy{}
	model := "claude-expired-503"
	modelKey := canonicalModelKey(model)

	for _, tc := range []struct {
		name            string
		credentialScope bool
		observed        bool
		unsequenced     bool
	}{
		{name: "sequence-only credential quota", credentialScope: true},
		{name: "sequence-only model quota"},
		{name: "observed credential quota", credentialScope: true, observed: true},
		{name: "observed model quota", observed: true},
		{name: "timestamp-only credential quota", credentialScope: true, observed: true, unsequenced: true},
		{name: "timestamp-only model quota", observed: true, unsequenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := uuid.NewString()
			restored := func(id string, createdAt time.Time) *Auth {
				auth := claudeLoginAuth(id+"-"+uuid.NewString(), account, createdAt)
				auth.Status = StatusError
				auth.Unavailable = true
				auth.NextRetryAfter = quotaUntil
				if tc.credentialScope {
					auth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: quotaUntil}
					return auth
				}
				auth.ModelStates = map[string]*ModelState{modelKey: {
					Status:         StatusError,
					Unavailable:    true,
					NextRetryAfter: quotaUntil,
					Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: quotaUntil},
				}}
				return auth
			}
			quotaActive := func(auth *Auth, now time.Time) bool {
				if tc.credentialScope {
					return hasActiveAuthQuotaCooldown(auth, now)
				}
				return modelStateHasActiveModelQuota(existingModelState(auth, modelKey), now)
			}
			a := restored("expired-503-a", base)
			b := restored("expired-503-b", base.Add(time.Minute))

			failure := Result{
				AuthID:          b.ID,
				Provider:        "claude",
				ExecutionSeq:    2,
				CredentialScope: tc.credentialScope,
				RetryAfter:      &retryAfter,
				Error:           &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "temporary 503"},
			}
			success := Result{AuthID: a.ID, Provider: "claude", Model: model, Success: true, ExecutionSeq: 1, OperatorVerify: true, CompletedResponse: true}
			if !tc.credentialScope {
				failure.Model = model
			}
			if tc.observed {
				failure.StartedAt = failedAt
				failure.ObservedAt = failedAt
				success.StartedAt = base
				success.ObservedAt = succeededAt
			}
			if tc.unsequenced {
				failure.ExecutionSeq = 0
				success.ExecutionSeq = 0
			}
			ApplyCredentialResultToAccountGroup(b, []*Auth{a}, failure, failedAt, policy)
			if !quotaActive(b, succeededAt) {
				t.Fatalf("peer quota did not survive the independent failure: %+v", b)
			}

			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, success, succeededAt, policy)
			if quotaActive(a, succeededAt) {
				t.Errorf("verified login kept its quota: auth %+v, model %+v", a.Quota, existingModelState(a, modelKey))
			}
			if quotaActive(b, succeededAt) {
				t.Errorf("peer kept the quota the verification disproved: auth %+v, model %+v", b.Quota, existingModelState(b, modelKey))
			}
		})
	}
}
