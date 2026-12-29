package auth

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestClearDisabledCooldownStates_AppliesRegistryProjectionsForNonDevinAuths_Issue8876(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("disable-cooling via SetConfig clears stale registry projections for non-Devin auth", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		authID := "issue8876-clear-codex"
		primaryModel := "issue8876-clear-codex-primary"
		siblingModel := "issue8876-clear-codex-sibling"

		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{
			{ID: primaryModel},
			{ID: siblingModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "codex",
			Model:           primaryModel,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})

		for _, modelID := range []string{primaryModel, siblingModel} {
			if !reg.IsModelSuspendedForClient(authID, modelID) || !reg.IsModelQuotaExceededForClient(authID, modelID) {
				t.Fatalf("precondition failed: expected %s suspended and quota-exceeded before disable-cooling", modelID)
			}
			if got := reg.GetModelCount(modelID); got != 0 {
				t.Fatalf("precondition failed: GetModelCount(%s) = %d, want 0", modelID, got)
			}
		}

		// Enable disable-cooling directly via SetConfig without calling SetOAuthModelAlias or ReconcileRegistryModelStates.
		m.SetConfig(&internalconfig.Config{DisableCooling: true})

		for _, modelID := range []string{primaryModel, siblingModel} {
			if reg.IsModelSuspendedForClient(authID, modelID) {
				t.Fatalf("expected %s to be unsuspended in ModelRegistry after SetConfig(DisableCooling=true)", modelID)
			}
			if reg.IsModelQuotaExceededForClient(authID, modelID) {
				t.Fatalf("expected %s quota-exceeded flag cleared in ModelRegistry after SetConfig(DisableCooling=true)", modelID)
			}
			if got := reg.GetModelCount(modelID); got != 1 {
				t.Fatalf("GetModelCount(%s) = %d, want 1 after SetConfig(DisableCooling=true)", modelID, got)
			}
		}
	})

	t.Run("disable-cooling via SetConfigSnapshot clears ordinary cooldown while keeping force cooldown projected", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		authID := "issue8876-clear-claude-force"
		ordinaryModel := "issue8876-clear-claude-ordinary"
		forceModel := "issue8876-clear-claude-force-model"

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
			{ID: ordinaryModel},
			{ID: forceModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		ordinaryRetry := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "claude",
			Model:      ordinaryModel,
			Success:    false,
			RetryAfter: &ordinaryRetry,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "quota exceeded",
			},
		})
		forceRetry := 1 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "claude",
			Model:      forceModel,
			Success:    false,
			RetryAfter: &forceRetry,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       ErrorCodeForceCooldown,
				Message:    "forced cooldown",
			},
		})

		if !reg.IsModelSuspendedForClient(authID, ordinaryModel) || !reg.IsModelSuspendedForClient(authID, forceModel) {
			t.Fatal("precondition failed: expected both models suspended before SetConfigSnapshot")
		}

		if cleared := m.SetConfigSnapshot(&internalconfig.Config{DisableCooling: true}); !cleared {
			t.Fatal("expected SetConfigSnapshot(DisableCooling=true) to report cleared cooldowns")
		}

		if reg.IsModelSuspendedForClient(authID, ordinaryModel) {
			t.Fatalf("expected %s to be unsuspended in ModelRegistry after SetConfigSnapshot", ordinaryModel)
		}
		if reg.IsModelQuotaExceededForClient(authID, ordinaryModel) {
			t.Fatalf("expected %s quota-exceeded flag cleared in ModelRegistry after SetConfigSnapshot", ordinaryModel)
		}
		if got := reg.GetModelCount(ordinaryModel); got != 1 {
			t.Fatalf("GetModelCount(%s) = %d, want 1", ordinaryModel, got)
		}
		if !reg.IsModelSuspendedForClient(authID, forceModel) {
			t.Fatalf("expected %s force cooldown to remain suspended in ModelRegistry", forceModel)
		}
		if got := reg.GetModelCount(forceModel); got != 0 {
			t.Fatalf("GetModelCount(%s) = %d, want 0 while force cooldown is active", forceModel, got)
		}
	})

	t.Run("disabled auth cooldown cleanup clears stale QuotaExceeded while keeping disabled suspension", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		authID := "issue8876-clear-disabled-antigravity"
		modelID := "issue8876-clear-disabled-model"

		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{
			{ID: modelID},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: "antigravity", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "antigravity",
			Model:      modelID,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "quota exceeded",
			},
		})

		if !reg.IsModelQuotaExceededForClient(authID, modelID) || !reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatal("precondition failed: expected model quota-exceeded and suspended")
		}

		// Simulate an auth marked disabled while still holding residual cooldown state prior to config reload.
		m.mu.Lock()
		m.auths[authID].Disabled = true
		m.auths[authID].Status = StatusDisabled
		m.mu.Unlock()

		m.SetConfig(&internalconfig.Config{})

		if reg.IsModelQuotaExceededForClient(authID, modelID) {
			t.Fatalf("expected stale QuotaExceeded flag cleared in ModelRegistry for disabled auth %s", authID)
		}
		if !reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatalf("expected disabled auth %s to remain suspended in ModelRegistry", authID)
		}
	})
}

func TestRestoreCooldownStates_AppliesRegistryProjectionsForAllRestoredAuths_Issue8876(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("projects restored cooldowns for non-Devin and un-rescoped Devin auths without manual reconcile", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		codexID := "issue8876-restore-codex"
		codexPrimary := "issue8876-restore-codex-primary"
		codexSibling := "issue8876-restore-codex-sibling"

		claudeID := "issue8876-restore-claude"
		claudeCooled := "issue8876-restore-claude-cooled"
		claudeHealthy := "issue8876-restore-claude-healthy"

		devinID := "issue8876-restore-devin"
		devinMetered := "issue8876-restore-devin-metered"
		devinFree := "issue8876-restore-devin-free"

		type authSpec struct {
			id       string
			provider string
			models   []*registry.ModelInfo
		}
		specs := []authSpec{
			{
				id:       codexID,
				provider: "codex",
				models:   []*registry.ModelInfo{{ID: codexPrimary}, {ID: codexSibling}},
			},
			{
				id:       claudeID,
				provider: "claude",
				models:   []*registry.ModelInfo{{ID: claudeCooled}, {ID: claudeHealthy}},
			},
			{
				id:       devinID,
				provider: "devin",
				models:   []*registry.ModelInfo{{ID: devinMetered}, {ID: devinFree}},
			},
		}

		for _, spec := range specs {
			reg.RegisterClient(spec.id, spec.provider, spec.models)
			t.Cleanup(func() { reg.UnregisterClient(spec.id) })
			if _, errReg := m1.Register(ctx, &Auth{ID: spec.id, Provider: spec.provider, Status: StatusActive}); errReg != nil {
				t.Fatalf("m1.Register(%s) error = %v", spec.id, errReg)
			}
		}

		retry3h := 3 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:          codexID,
			Provider:        "codex",
			Model:           codexPrimary,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry3h,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})
		m1.MarkResult(ctx, Result{
			AuthID:     claudeID,
			Provider:   "claude",
			Model:      claudeCooled,
			Success:    false,
			RetryAfter: &retry3h,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "rate limit reached",
			},
		})
		weeklyDelay := 72 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:          devinID,
			Provider:        "devin",
			Model:           devinMetered,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &weeklyDelay,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "devin upstream error (failed_precondition): Your weekly usage quota has been exhausted.",
			},
		})

		// Simulate restart: clean registry entries, re-register credentials & models, then restore cooldowns.
		for _, spec := range specs {
			reg.UnregisterClient(spec.id)
		}
		restarted := NewManager(nil, nil, nil)
		restarted.SetCooldownStateStore(store)
		for _, spec := range specs {
			if _, errReg := restarted.Register(ctx, &Auth{ID: spec.id, Provider: spec.provider, Status: StatusActive}); errReg != nil {
				t.Fatalf("restarted.Register(%s) error = %v", spec.id, errReg)
			}
			reg.RegisterClient(spec.id, spec.provider, spec.models)
		}

		if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}

		// Verify projections are immediately applied without calling ReconcileRegistryModelStates.
		for _, modelID := range []string{codexPrimary, codexSibling} {
			if !reg.IsModelSuspendedForClient(codexID, modelID) {
				t.Fatalf("expected codex model %s suspended in ModelRegistry after RestoreCooldownStates", modelID)
			}
			if !reg.IsModelQuotaExceededForClient(codexID, modelID) {
				t.Fatalf("expected codex model %s quota-exceeded in ModelRegistry after RestoreCooldownStates", modelID)
			}
			if got := reg.GetModelCount(modelID); got != 0 {
				t.Fatalf("GetModelCount(%s) = %d, want 0 after RestoreCooldownStates", modelID, got)
			}
		}

		if !reg.IsModelSuspendedForClient(claudeID, claudeCooled) || !reg.IsModelQuotaExceededForClient(claudeID, claudeCooled) {
			t.Fatalf("expected claude model %s suspended and quota-exceeded after RestoreCooldownStates", claudeCooled)
		}
		if got := reg.GetModelCount(claudeCooled); got != 0 {
			t.Fatalf("GetModelCount(%s) = %d, want 0 after RestoreCooldownStates", claudeCooled, got)
		}
		if reg.IsModelSuspendedForClient(claudeID, claudeHealthy) || reg.IsModelQuotaExceededForClient(claudeID, claudeHealthy) {
			t.Fatalf("expected healthy claude model %s to remain unsuspended after RestoreCooldownStates", claudeHealthy)
		}
		if got := reg.GetModelCount(claudeHealthy); got != 1 {
			t.Fatalf("GetModelCount(%s) = %d, want 1 for healthy sibling model", claudeHealthy, got)
		}

		for _, modelID := range []string{devinMetered, devinFree} {
			if !reg.IsModelSuspendedForClient(devinID, modelID) {
				t.Fatalf("expected un-rescoped devin model %s suspended in ModelRegistry after RestoreCooldownStates", modelID)
			}
			if !reg.IsModelQuotaExceededForClient(devinID, modelID) {
				t.Fatalf("expected un-rescoped devin model %s quota-exceeded in ModelRegistry after RestoreCooldownStates", modelID)
			}
			if got := reg.GetModelCount(modelID); got != 0 {
				t.Fatalf("GetModelCount(%s) = %d, want 0 after RestoreCooldownStates", modelID, got)
			}
		}
	})

	t.Run("projects restored force cooldown under disable-cooling without manual reconcile", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		authID := "issue8876-restore-gemini-force"
		modelID := "issue8876-restore-gemini-force-model"

		reg.RegisterClient(authID, "gemini", []*registry.ModelInfo{{ID: modelID}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m1.Register(ctx, &Auth{ID: authID, Provider: "gemini", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register error = %v", errReg)
		}

		forceRetry := 1 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "gemini",
			Model:      modelID,
			Success:    false,
			RetryAfter: &forceRetry,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       ErrorCodeForceCooldown,
				Message:    "forced cooldown",
			},
		})

		reg.UnregisterClient(authID)

		restarted := NewManager(nil, nil, nil)
		restarted.SetConfig(&internalconfig.Config{DisableCooling: true})
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: authID, Provider: "gemini", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register error = %v", errReg)
		}
		reg.RegisterClient(authID, "gemini", []*registry.ModelInfo{{ID: modelID}})

		if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}

		if !reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatalf("expected force-cooled model %s suspended in ModelRegistry after RestoreCooldownStates under disable-cooling", modelID)
		}
		if got := reg.GetModelCount(modelID); got != 0 {
			t.Fatalf("GetModelCount(%s) = %d, want 0", modelID, got)
		}
	})

	t.Run("control: rescoped Devin credential projects metered cooldown and releases free sibling", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		authID := "issue8876-restore-devin-rescoped"
		metered := "issue8876-restore-devin-rescoped-metered"
		freeModel := "issue8876-restore-devin-rescoped-free"

		reg.RegisterClient(authID, "devin", []*registry.ModelInfo{{ID: metered}, {ID: freeModel}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m1.Register(ctx, &Auth{ID: authID, Provider: "devin", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register error = %v", errReg)
		}

		weeklyDelay := 72 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "devin",
			Model:           metered,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &weeklyDelay,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "devin upstream error (failed_precondition): Your weekly usage quota has been exhausted.",
			},
		})

		reg.UnregisterClient(authID)

		restarted := NewManager(nil, nil, nil)
		restarted.SetConfig(&internalconfig.Config{Devin: internalconfig.DevinConfig{ModelLevelCooling: true}})
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: authID, Provider: "devin", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register error = %v", errReg)
		}
		reg.RegisterClient(authID, "devin", []*registry.ModelInfo{{ID: metered}, {ID: freeModel}})

		if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}

		if !reg.IsModelSuspendedForClient(authID, metered) || !reg.IsModelQuotaExceededForClient(authID, metered) {
			t.Fatalf("expected metered model %s suspended and quota-exceeded after Devin rescope", metered)
		}
		if got := reg.GetModelCount(metered); got != 0 {
			t.Fatalf("GetModelCount(%s) = %d, want 0", metered, got)
		}
		if reg.IsModelSuspendedForClient(authID, freeModel) || reg.IsModelQuotaExceededForClient(authID, freeModel) {
			t.Fatalf("expected free sibling %s unsuspended and not quota-exceeded after Devin rescope", freeModel)
		}
		if got := reg.GetModelCount(freeModel); got != 1 {
			t.Fatalf("GetModelCount(%s) = %d, want 1", freeModel, got)
		}
	})
}

type issue8876BlockingAuthStore struct {
	armed       atomic.Bool
	saveOnce    sync.Once
	saveEntered chan struct{}
	releaseSave chan struct{}
}

func (s *issue8876BlockingAuthStore) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *issue8876BlockingAuthStore) Delete(context.Context, string) error  { return nil }
func (s *issue8876BlockingAuthStore) Save(_ context.Context, auth *Auth) (string, error) {
	if s.armed.Load() {
		s.saveOnce.Do(func() { close(s.saveEntered) })
		<-s.releaseSave
	}
	if auth == nil {
		return "", nil
	}
	return auth.ID, nil
}

func TestApplyAuthRegistryProjections_ConcurrencyInvariants_Issue8876(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("same-ID Register replacement is mutually exclusive with projection validate-and-commit", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		authID := "issue8876-concurrent-replace-mutex"
		modelID := "issue8876-concurrent-replace-mutex-model"

		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m1.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register error = %v", errReg)
		}

		retryAfter := 2 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "codex",
			Model:      modelID,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})

		reg.UnregisterClient(authID)

		authStore := &issue8876BlockingAuthStore{
			saveEntered: make(chan struct{}),
			releaseSave: make(chan struct{}),
		}
		restarted := NewManager(authStore, nil, nil)
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register error = %v", errReg)
		}
		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		authStore.armed.Store(true)

		enteredCommit := make(chan struct{})
		releaseCommit := make(chan struct{})
		restarted.beforeApplyRegistryProjectionsHook = func(id string, _ uint64, retry int) {
			if id == authID && retry == 0 {
				close(enteredCommit)
				<-releaseCommit
			}
		}

		restoreDone := make(chan error, 1)
		go func() {
			restoreDone <- restarted.RestoreCooldownStates(ctx)
		}()

		<-enteredCommit

		replaceDone := make(chan error, 1)
		go func() {
			// Re-register the same auth ID while reusing the existing ModelRegistry catalog (regEpoch unchanged).
			_, errReplace := restarted.Register(ctx, &Auth{
				ID:       authID,
				Provider: "codex",
				Status:   StatusActive,
				Metadata: map[string]any{"access_token": "tok-replacement"},
			})
			replaceDone <- errReplace
		}()

		// Deterministically wait until Register queues on m.mu.Lock() behind the projection RLock
		// and confirm it cannot enter Save (which only runs after Register acquires m.mu.Lock()).
		deadline := time.Now().Add(5 * time.Second)
		stableBlockedChecks := 0
		for stableBlockedChecks < 64 {
			select {
			case <-authStore.saveEntered:
				close(authStore.releaseSave)
				close(releaseCommit)
				<-restoreDone
				<-replaceDone
				t.Fatal("Register acquired m.mu.Lock() and entered Save while projection validate-and-commit was in progress")
			case errReplace := <-replaceDone:
				close(releaseCommit)
				<-restoreDone
				t.Fatalf("Register completed before projection validate-and-commit finished (err=%v)", errReplace)
			default:
			}
			if restarted.mu.TryRLock() {
				restarted.mu.RUnlock()
				stableBlockedChecks = 0
				if time.Now().After(deadline) {
					close(authStore.releaseSave)
					close(releaseCommit)
					<-restoreDone
					<-replaceDone
					t.Fatal("timed out waiting for concurrent Register to contend on m.mu.Lock()")
				}
				runtime.Gosched()
				continue
			}
			stableBlockedChecks++
			runtime.Gosched()
		}

		close(releaseCommit)
		// Only after projection commit releases m.mu.RLock() should Register enter Save.
		select {
		case <-authStore.saveEntered:
		case <-time.After(5 * time.Second):
			close(authStore.releaseSave)
			t.Fatal("timed out waiting for Register to proceed after projection commit released m.mu")
		}
		close(authStore.releaseSave)

		if errRestore := <-restoreDone; errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}
		if errReplace := <-replaceDone; errReplace != nil {
			t.Fatalf("replacement Register error = %v", errReplace)
		}
	})

	t.Run("stale snapshot after same-ID Register replacement reusing catalog neither overwrites nor poisons generation", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		authID := "issue8876-stale-after-replace"
		modelID := "issue8876-stale-after-replace-model"

		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register initial error = %v", errReg)
		}

		// Bump Generation on epoch 1 well above a replacement's initial Generation (1).
		retryAfter := 2 * time.Hour
		for i := 0; i < 4; i++ {
			m.MarkResult(ctx, Result{
				AuthID:     authID,
				Provider:   "codex",
				Model:      modelID,
				Success:    false,
				RetryAfter: &retryAfter,
				Error: &Error{
					HTTPStatus: http.StatusTooManyRequests,
					Code:       "usage_limit_reached",
					Message:    "quota exceeded",
				},
			})
		}
		staleSnap, okStale := m.GetByID(authID)
		if !okStale || staleSnap == nil || staleSnap.Generation < 5 {
			t.Fatalf("unexpected stale snapshot: %+v", staleSnap)
		}

		// Reset catalog cleanly, then replace credential with the same ID reusing that catalog.
		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		replaced, errReplace := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive})
		if errReplace != nil {
			t.Fatalf("replacement Register error = %v", errReplace)
		}

		// Applying the stale epoch-1 snapshot must be ignored.
		m.applyAuthRegistryProjections(staleSnap, time.Now())
		if reg.IsModelSuspendedForClient(authID, modelID) || reg.IsModelQuotaExceededForClient(authID, modelID) {
			t.Fatal("stale snapshot from previous RegistrationEpoch overwrote replacement credential in ModelRegistry")
		}

		// Verify the replacement credential's low Generation (2 < staleSnap.Generation) still projects cleanly.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "codex",
			Model:             modelID,
			CredentialVersion: replaced.CredentialVersion,
			RegistrationEpoch: replaced.RegistrationEpoch,
			Success:           false,
			RetryAfter:        &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})
		if !reg.IsModelSuspendedForClient(authID, modelID) || !reg.IsModelQuotaExceededForClient(authID, modelID) {
			t.Fatal("replacement credential low-generation projection was rejected after stale snapshot")
		}
	})

	t.Run("retries and projects onto updated catalog when RegisterClient advances catalog epoch mid-projection", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		authID := "issue8876-catalog-epoch-retry"
		modelA := "issue8876-catalog-epoch-retry-a"
		modelB := "issue8876-catalog-epoch-retry-b"

		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelA}, {ID: modelB}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m1.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register error = %v", errReg)
		}

		retryAfter := 3 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "codex",
			Model:           modelA,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})

		reg.UnregisterClient(authID)

		restarted := NewManager(nil, nil, nil)
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register error = %v", errReg)
		}
		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelA}})

		var attempts atomic.Int32
		restarted.beforeApplyRegistryProjectionsHook = func(id string, _ uint64, retry int) {
			if id != authID {
				return
			}
			attempts.Add(1)
			if retry == 0 {
				// Advance the catalog epoch and add modelB right before ApplyClientModelProjections.
				reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelA}, {ID: modelB}})
			}
		}

		if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}

		if got := attempts.Load(); got != 2 {
			t.Fatalf("projection attempts = %d, want 2 after catalog epoch change", got)
		}
		for _, modelID := range []string{modelA, modelB} {
			if !reg.IsModelSuspendedForClient(authID, modelID) {
				t.Fatalf("expected %s suspended in ModelRegistry after catalog-epoch retry", modelID)
			}
			if !reg.IsModelQuotaExceededForClient(authID, modelID) {
				t.Fatalf("expected %s quota-exceeded in ModelRegistry after catalog-epoch retry", modelID)
			}
			if got := reg.GetModelCount(modelID); got != 0 {
				t.Fatalf("GetModelCount(%s) = %d, want 0 after catalog-epoch retry", modelID, got)
			}
		}
	})

	t.Run("does not retry or overwrite when same catalog epoch already has newer generation projection", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		authID := "issue8876-newer-gen-stop"
		modelID := "issue8876-newer-gen-stop-model"

		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m1.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register error = %v", errReg)
		}

		retryAfter := 3 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "codex",
			Model:      modelID,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})

		reg.UnregisterClient(authID)

		restarted := NewManager(nil, nil, nil)
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register error = %v", errReg)
		}
		reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
		epoch := reg.ClientRegistrationEpoch(authID)
		if !reg.ApplyClientModelProjections(authID, epoch, 100, []registry.ClientModelProjection{
			{ModelID: modelID, Suspended: false, QuotaExceeded: false},
		}) {
			t.Fatal("failed to pre-seed higher generation projection")
		}

		var attempts atomic.Int32
		restarted.beforeApplyRegistryProjectionsHook = func(id string, _ uint64, _ int) {
			if id == authID {
				attempts.Add(1)
			}
		}

		if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
			t.Fatalf("RestoreCooldownStates error = %v", errRestore)
		}

		if got := attempts.Load(); got != 1 {
			t.Fatalf("projection attempts = %d, want 1 when newer generation already won at same epoch", got)
		}
		if reg.IsModelSuspendedForClient(authID, modelID) || reg.IsModelQuotaExceededForClient(authID, modelID) {
			t.Fatal("older generation restore overwrote newer generation projection at same catalog epoch")
		}
		if got := reg.GetModelCount(modelID); got != 1 {
			t.Fatalf("GetModelCount(%s) = %d, want 1", modelID, got)
		}
	})

	t.Run("RestoreCooldownStates reports error when final catalog-epoch retry fails and still projects unaffected auths", func(t *testing.T) {
		store := NewFileCooldownStateStore(t.TempDir())
		m1 := NewManager(nil, nil, nil)
		m1.SetCooldownStateStore(store)

		churnID := "issue8876-exhaust-churn-codex"
		churnModel := "issue8876-exhaust-churn-model"
		otherID := "issue8876-exhaust-other-claude"
		otherModel := "issue8876-exhaust-other-model"

		reg.RegisterClient(churnID, "codex", []*registry.ModelInfo{{ID: churnModel}})
		reg.RegisterClient(otherID, "claude", []*registry.ModelInfo{{ID: otherModel}})
		t.Cleanup(func() {
			reg.UnregisterClient(churnID)
			reg.UnregisterClient(otherID)
		})
		if _, errReg := m1.Register(ctx, &Auth{ID: churnID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register(%s) error = %v", churnID, errReg)
		}
		if _, errReg := m1.Register(ctx, &Auth{ID: otherID, Provider: "claude", Status: StatusActive}); errReg != nil {
			t.Fatalf("m1.Register(%s) error = %v", otherID, errReg)
		}

		retryAfter := 3 * time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:     churnID,
			Provider:   "codex",
			Model:      churnModel,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "usage_limit_reached",
				Message:    "quota exceeded",
			},
		})
		m1.MarkResult(ctx, Result{
			AuthID:     otherID,
			Provider:   "claude",
			Model:      otherModel,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "rate limited",
			},
		})

		reg.UnregisterClient(churnID)
		reg.UnregisterClient(otherID)

		restarted := NewManager(nil, nil, nil)
		restarted.SetCooldownStateStore(store)
		if _, errReg := restarted.Register(ctx, &Auth{ID: churnID, Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register(%s) error = %v", churnID, errReg)
		}
		if _, errReg := restarted.Register(ctx, &Auth{ID: otherID, Provider: "claude", Status: StatusActive}); errReg != nil {
			t.Fatalf("restarted.Register(%s) error = %v", otherID, errReg)
		}
		reg.RegisterClient(churnID, "codex", []*registry.ModelInfo{{ID: churnModel}})
		reg.RegisterClient(otherID, "claude", []*registry.ModelInfo{{ID: otherModel}})

		var attempts atomic.Int32
		restarted.beforeApplyRegistryProjectionsHook = func(id string, _ uint64, _ int) {
			if id != churnID {
				return
			}
			attempts.Add(1)
			// Advance the catalog epoch on every attempt, including the final retry.
			reg.RegisterClient(churnID, "codex", []*registry.ModelInfo{{ID: churnModel}})
		}

		errRestore := restarted.RestoreCooldownStates(ctx)
		if errRestore == nil {
			t.Fatal("expected RestoreCooldownStates to report an error when catalog-epoch retries are exhausted")
		}
		if !strings.Contains(errRestore.Error(), churnID) {
			t.Fatalf("RestoreCooldownStates error = %q, want auth ID %q included", errRestore.Error(), churnID)
		}
		if got := int(attempts.Load()); got != maxAuthRegistryProjectionRetries {
			t.Fatalf("projection attempts = %d, want %d", got, maxAuthRegistryProjectionRetries)
		}
		if !reg.IsModelSuspendedForClient(otherID, otherModel) || !reg.IsModelQuotaExceededForClient(otherID, otherModel) {
			t.Fatalf("expected unaffected auth %s to still be projected into ModelRegistry", otherID)
		}
	})

	t.Run("clearDisabledCooldownStates schedules resync after exhausting catalog-epoch retries", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		authID := "issue8876-clear-exhaust-resync"
		ordinaryModel := "issue8876-clear-exhaust-ordinary"
		forceModel := "issue8876-clear-exhaust-force"

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
			{ID: ordinaryModel},
			{ID: forceModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		if _, errReg := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		ordinaryRetry := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "claude",
			Model:      ordinaryModel,
			Success:    false,
			RetryAfter: &ordinaryRetry,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit",
				Message:    "quota exceeded",
			},
		})
		forceRetry := 1 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "claude",
			Model:      forceModel,
			Success:    false,
			RetryAfter: &forceRetry,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       ErrorCodeForceCooldown,
				Message:    "forced cooldown",
			},
		})

		const totalChurnAttempts = 2 * maxAuthRegistryProjectionRetries
		var attempts atomic.Int32
		resyncAttempted := make(chan struct{})
		var resyncOnce sync.Once
		m.beforeApplyRegistryProjectionsHook = func(id string, _ uint64, _ int) {
			if id != authID {
				return
			}
			n := int(attempts.Add(1))
			if n <= totalChurnAttempts {
				// Churn the catalog epoch across both the synchronous round and the first
				// background resync round (20 consecutive conflicts, wiping suspension flags).
				reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
					{ID: ordinaryModel},
					{ID: forceModel},
				})
				return
			}
			resyncOnce.Do(func() { close(resyncAttempted) })
		}

		m.SetConfig(&internalconfig.Config{DisableCooling: true})

		select {
		case <-resyncAttempted:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected scheduled resync to keep retrying past %d consecutive catalog-epoch conflicts (attempts=%d)", totalChurnAttempts, attempts.Load())
		}

		// Wait until the resync releases m.mu.RLock after ApplyClientModelProjections.
		m.mu.Lock()
		m.mu.Unlock()

		if !reg.IsModelSuspendedForClient(authID, forceModel) {
			t.Fatalf("expected force-cooled model %s to be re-projected as suspended once catalog stabilized", forceModel)
		}
		if got := reg.GetModelCount(forceModel); got != 0 {
			t.Fatalf("GetModelCount(%s) = %d, want 0", forceModel, got)
		}
		if reg.IsModelSuspendedForClient(authID, ordinaryModel) || reg.IsModelQuotaExceededForClient(authID, ordinaryModel) {
			t.Fatalf("expected ordinary model %s to remain cleared after resync", ordinaryModel)
		}
		if got := reg.GetModelCount(ordinaryModel); got != 1 {
			t.Fatalf("GetModelCount(%s) = %d, want 1", ordinaryModel, got)
		}
	})
}
