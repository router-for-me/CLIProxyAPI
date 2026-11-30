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
	metadata := map[string]any{"email": "user@example.com"}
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
}
