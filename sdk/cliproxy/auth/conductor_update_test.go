package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestManager_UpdatePreservesQuotaSnapshotForSameAccount(t *testing.T) {
	m := NewManager(nil, nil, nil)
	observed := time.Now().UTC()
	buckets := []pluginapi.QuotaBucket{{Window: "daily", ResetTime: observed.Add(time.Hour).Format(time.RFC3339)}}
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "quota-auth", Provider: "claude", Metadata: map[string]any{"account_uuid": "same", "organization_uuid": "org", "base_url": "https://example.test"},
		QuotaBuckets: buckets, QuotaSnapshotAt: observed,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	snapshotPath := filepath.Join(t.TempDir(), "quota-auth.json")
	snapshotData := []byte(`{"provider":"claude"}`)
	if errWrite := os.WriteFile(snapshotPath, snapshotData, 0o600); errWrite != nil {
		t.Fatalf("write auth snapshot: %v", errWrite)
	}
	updated, errUpdate := m.Update(context.Background(), &Auth{
		ID: "quota-auth", Provider: "claude", Metadata: map[string]any{"account_uuid": "same", "organization_uuid": "org", "base_url": "https://example.test"},
		fileSnapshotPath: snapshotPath, fileSnapshotDigest: canonicalAuthFileDigest(snapshotData),
	})
	if errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}
	if !updated.QuotaSnapshotAt.Equal(observed) || len(updated.QuotaBuckets) != 1 || updated.QuotaBuckets[0].Window != "daily" {
		t.Fatalf("updated quota snapshot = (%v, %+v), want original observation and bucket", updated.QuotaSnapshotAt, updated.QuotaBuckets)
	}
}

func TestQuotaSnapshotIdentityRejectsOtherOrganizationAndUnknownRotation(t *testing.T) {
	base := &Auth{Provider: "claude", Metadata: map[string]any{
		"account_uuid": "account-a", "organization_uuid": "organization-a",
	}}
	if !QuotaSnapshotIdentityMatches(base, base.Clone()) {
		t.Fatal("matching Claude account and organization identity should preserve snapshots")
	}
	changed := base.Clone()
	changed.Metadata["organization_uuid"] = "organization-b"
	if QuotaSnapshotIdentityMatches(base, changed) {
		t.Fatal("changed Claude organization must not preserve snapshots")
	}
	anonymous := &Auth{Provider: "workbuddy", Metadata: map[string]any{"access_token": "old"}}
	rotated := anonymous.Clone()
	rotated.Metadata["access_token"] = "new"
	if QuotaSnapshotIdentityMatches(anonymous, rotated) {
		t.Fatal("a rotated secret without a recorded account must not preserve snapshots")
	}
}

func TestManager_UpdatePreservesQuotaSnapshotForConfigBackedIdentityChange(t *testing.T) {
	m := NewManager(nil, nil, nil)
	observed := time.Now().UTC()
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "config-quota-auth", Provider: "workbuddy", Metadata: map[string]any{"account_id": "same"},
		QuotaBuckets: []pluginapi.QuotaBucket{{Window: "daily"}}, QuotaSnapshotAt: observed,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	updated, errUpdate := m.Update(context.Background(), &Auth{
		ID: "config-quota-auth", Provider: "workbuddy", Metadata: map[string]any{"account_id": "same"},
		Attributes: map[string]string{"priority": "10"},
	})
	if errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}
	if !updated.QuotaSnapshotAt.Equal(observed) || len(updated.QuotaBuckets) != 1 {
		t.Fatalf("config update lost quota snapshot: (%v, %+v)", updated.QuotaSnapshotAt, updated.QuotaBuckets)
	}
}

func TestManager_UpdatePreservesQuotaSnapshotForAttributeAccount(t *testing.T) {
	m := NewManager(nil, nil, nil)
	observed := time.Now().UTC()
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "attribute-quota-auth", Provider: "workbuddy", Attributes: map[string]string{"account_id": "same"},
		QuotaBuckets: []pluginapi.QuotaBucket{{Window: "daily"}}, QuotaSnapshotAt: observed,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	updated, errUpdate := m.Update(context.Background(), &Auth{
		ID: "attribute-quota-auth", Provider: "workbuddy", Attributes: map[string]string{"account_id": "same", "priority": "10"},
	})
	if errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}
	if !updated.QuotaSnapshotAt.Equal(observed) || len(updated.QuotaBuckets) != 1 {
		t.Fatalf("attribute account update lost quota snapshot: (%v, %+v)", updated.QuotaSnapshotAt, updated.QuotaBuckets)
	}
}

func TestManager_ResetQuotaInvalidatesQuotaSnapshot(t *testing.T) {
	m := NewManager(nil, nil, nil)
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "reset-quota-auth", Provider: "workbuddy", Metadata: map[string]any{"account_id": "same"},
		QuotaBuckets: []pluginapi.QuotaBucket{{Window: "daily"}}, QuotaSnapshotAt: time.Now().UTC().Add(-time.Minute),
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	beforeReset, ok := m.GetByID("reset-quota-auth")
	if !ok {
		t.Fatal("registered auth missing")
	}
	reset, _, errReset := m.ResetQuota(context.Background(), "reset-quota-auth")
	if errReset != nil || len(reset.QuotaBuckets) != 0 {
		t.Fatalf("reset kept the quota snapshot: %+v, err=%v", reset, errReset)
	}
	updated, errUpdate := m.Update(context.Background(), beforeReset)
	if errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}
	if len(updated.QuotaBuckets) != 0 {
		t.Fatalf("update from an older copy restored the reset snapshot: %+v", updated.QuotaBuckets)
	}
}

func TestManager_UpdateClearsCopiedQuotaSnapshotWhenIdentityChanges(t *testing.T) {
	m := NewManager(nil, nil, nil)
	observed := time.Now().UTC()
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "replaced-quota-auth", Provider: "workbuddy", Metadata: map[string]any{"account_id": "old"},
		QuotaBuckets: []pluginapi.QuotaBucket{{Window: "daily"}}, QuotaSnapshotAt: observed,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	current, ok := m.GetByID("replaced-quota-auth")
	if !ok {
		t.Fatal("registered auth missing")
	}
	current.Metadata["account_id"] = "new"
	updated, errUpdate := m.Update(context.Background(), current)
	if errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}
	if !updated.QuotaSnapshotAt.IsZero() || len(updated.QuotaBuckets) != 0 {
		t.Fatalf("identity replacement retained quota snapshot: (%v, %+v)", updated.QuotaSnapshotAt, updated.QuotaBuckets)
	}
}

func TestManager_RegisterCanonicalizesThinkingSuffixModelStates(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	now := time.Now()
	laterRetry := now.Add(2 * time.Hour)

	registered, errRegister := manager.Register(context.Background(), &Auth{
		ID:       "auth-thinking-states",
		Provider: "gemini",
		ModelStates: map[string]*ModelState{
			"gemini-3.1-pro-preview(high)": {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: now.Add(time.Hour),
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: now.Add(time.Hour),
					BackoffLevel:  1,
				},
				UpdatedAt: now,
			},
			"gemini-3.1-pro-preview(low)": {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: laterRetry,
				Quota: QuotaState{
					Exceeded:      true,
					NextRecoverAt: laterRetry,
					BackoffLevel:  2,
				},
				UpdatedAt: now.Add(time.Minute),
			},
		},
	})
	if errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	if len(registered.ModelStates) != 1 {
		t.Fatalf("len(ModelStates) = %d, want 1: %+v", len(registered.ModelStates), registered.ModelStates)
	}
	state := registered.ModelStates["gemini-3.1-pro-preview"]
	if state == nil || !state.Unavailable || !state.NextRetryAfter.Equal(laterRetry) {
		t.Fatalf("canonical model state = %+v, want unavailable until %v", state, laterRetry)
	}
	if state.Quota.BackoffLevel != 2 || !state.Quota.NextRecoverAt.Equal(laterRetry) {
		t.Fatalf("canonical model quota = %+v, want latest cooldown", state.Quota)
	}
}

func TestManager_Update_PreservesModelStates(t *testing.T) {
	m := NewManager(nil, nil, nil)

	model := "test-model"
	backoffLevel := 7

	if _, errRegister := m.Register(context.Background(), &Auth{
		ID:       "auth-1",
		Provider: "claude",
		Metadata: map[string]any{"k": "v"},
		ModelStates: map[string]*ModelState{
			model: {
				Quota: QuotaState{BackoffLevel: backoffLevel},
			},
		},
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	if _, errUpdate := m.Update(context.Background(), &Auth{
		ID:       "auth-1",
		Provider: "claude",
		Metadata: map[string]any{"k": "v2"},
	}); errUpdate != nil {
		t.Fatalf("update auth: %v", errUpdate)
	}

	updated, ok := m.GetByID("auth-1")
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	if len(updated.ModelStates) == 0 {
		t.Fatalf("expected ModelStates to be preserved")
	}
	state := updated.ModelStates[model]
	if state == nil {
		t.Fatalf("expected model state to be present")
	}
	if state.Quota.BackoffLevel != backoffLevel {
		t.Fatalf("expected BackoffLevel to be %d, got %d", backoffLevel, state.Quota.BackoffLevel)
	}
}

func TestManager_Update_DisabledExistingDoesNotInheritModelStates(t *testing.T) {
	m := NewManager(nil, nil, nil)

	// Register a disabled auth with existing ModelStates.
	if _, err := m.Register(context.Background(), &Auth{
		ID:       "auth-disabled",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
		ModelStates: map[string]*ModelState{
			"stale-model": {
				Quota: QuotaState{BackoffLevel: 5},
			},
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// Update with empty ModelStates — should NOT inherit stale states.
	if _, err := m.Update(context.Background(), &Auth{
		ID:       "auth-disabled",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
	}); err != nil {
		t.Fatalf("update auth: %v", err)
	}

	updated, ok := m.GetByID("auth-disabled")
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	if len(updated.ModelStates) != 0 {
		t.Fatalf("expected disabled auth NOT to inherit ModelStates, got %d entries", len(updated.ModelStates))
	}
}

func TestManager_Update_ActiveToDisabledDoesNotInheritModelStates(t *testing.T) {
	m := NewManager(nil, nil, nil)

	// Register an active auth with ModelStates (simulates existing live auth).
	if _, err := m.Register(context.Background(), &Auth{
		ID:       "auth-a2d",
		Provider: "claude",
		Status:   StatusActive,
		ModelStates: map[string]*ModelState{
			"stale-model": {
				Quota: QuotaState{BackoffLevel: 9},
			},
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// File watcher deletes config → synthesizes Disabled=true auth → Update.
	// Even though existing is active, incoming auth is disabled → skip inheritance.
	if _, err := m.Update(context.Background(), &Auth{
		ID:       "auth-a2d",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
	}); err != nil {
		t.Fatalf("update auth: %v", err)
	}

	updated, ok := m.GetByID("auth-a2d")
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	if len(updated.ModelStates) != 0 {
		t.Fatalf("expected active→disabled transition NOT to inherit ModelStates, got %d entries", len(updated.ModelStates))
	}
}

func TestManager_Update_DisabledToActiveDoesNotInheritStaleModelStates(t *testing.T) {
	m := NewManager(nil, nil, nil)

	// Register a disabled auth with stale ModelStates.
	if _, err := m.Register(context.Background(), &Auth{
		ID:       "auth-d2a",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
		ModelStates: map[string]*ModelState{
			"stale-model": {
				Quota: QuotaState{BackoffLevel: 4},
			},
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// Re-enable: incoming auth is active, existing is disabled → skip inheritance.
	if _, err := m.Update(context.Background(), &Auth{
		ID:       "auth-d2a",
		Provider: "claude",
		Status:   StatusActive,
	}); err != nil {
		t.Fatalf("update auth: %v", err)
	}

	updated, ok := m.GetByID("auth-d2a")
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	if len(updated.ModelStates) != 0 {
		t.Fatalf("expected disabled→active transition NOT to inherit stale ModelStates, got %d entries", len(updated.ModelStates))
	}
}

func TestManager_Update_ActiveInheritsModelStates(t *testing.T) {
	m := NewManager(nil, nil, nil)

	model := "active-model"
	backoffLevel := 3

	// Register an active auth with ModelStates.
	if _, err := m.Register(context.Background(), &Auth{
		ID:       "auth-active",
		Provider: "claude",
		Status:   StatusActive,
		ModelStates: map[string]*ModelState{
			model: {
				Quota: QuotaState{BackoffLevel: backoffLevel},
			},
		},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	// Update with empty ModelStates — both sides active → SHOULD inherit.
	if _, err := m.Update(context.Background(), &Auth{
		ID:       "auth-active",
		Provider: "claude",
		Status:   StatusActive,
	}); err != nil {
		t.Fatalf("update auth: %v", err)
	}

	updated, ok := m.GetByID("auth-active")
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	if len(updated.ModelStates) == 0 {
		t.Fatalf("expected active auth to inherit ModelStates")
	}
	state := updated.ModelStates[model]
	if state == nil {
		t.Fatalf("expected model state to be present")
	}
	if state.Quota.BackoffLevel != backoffLevel {
		t.Fatalf("expected BackoffLevel to be %d, got %d", backoffLevel, state.Quota.BackoffLevel)
	}
}

func TestManager_Update_FileSnapshotReadDoesNotHoldGlobalLock(t *testing.T) {
	dir := t.TempDir()
	slowPath := filepath.Join(dir, "slow.json")
	slowData := []byte(`{"type":"codex","prefix":"pfx-slow"}`)
	if errWrite := os.WriteFile(slowPath, slowData, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, nil, nil)
	if _, errReg := m.Register(ctx, &Auth{ID: "slow.json", Provider: "codex", Status: StatusActive}); errReg != nil {
		t.Fatal(errReg)
	}
	if _, errReg := m.Register(ctx, &Auth{ID: "other.json", Provider: "codex", Status: StatusActive}); errReg != nil {
		t.Fatal(errReg)
	}

	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	slowDone := make(chan error, 1)
	var releaseOnce sync.Once
	releaseSlowRead := func() {
		releaseOnce.Do(func() {
			close(releaseRead)
		})
	}
	origRead := readAuthSnapshotFileFunc
	t.Cleanup(func() {
		releaseSlowRead()
		<-slowDone
		readAuthSnapshotFileFunc = origRead
	})
	var startedOnce sync.Once
	readAuthSnapshotFileFunc = func(path string) ([]byte, error) {
		if path == slowPath {
			startedOnce.Do(func() {
				close(readStarted)
			})
			<-releaseRead
		}
		return origRead(path)
	}

	slowSnapshot := &Auth{
		ID:       "slow.json",
		Provider: "codex",
		Prefix:   "pfx-slow",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributePath: slowPath,
		},
	}
	slowSnapshot.BindFileSnapshot(slowPath, slowData)

	go func() {
		_, errUpdate := m.Update(ctx, slowSnapshot)
		slowDone <- errUpdate
	}()
	select {
	case <-readStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow snapshot read to start")
	}

	// While slow.json is blocked reading its snapshot file, operations on other.json
	// must not be blocked on m.mu.
	otherDone := make(chan error, 1)
	go func() {
		if _, ok := m.GetByID("other.json"); !ok {
			otherDone <- os.ErrNotExist
			return
		}
		_, errUpdate := m.Update(ctx, &Auth{
			ID:       "other.json",
			Provider: "codex",
			Prefix:   "pfx-other",
			Status:   StatusActive,
		})
		otherDone <- errUpdate
	}()
	select {
	case errOther := <-otherDone:
		if errOther != nil {
			t.Fatalf("other auth update failed while slow snapshot read was in flight: %v", errOther)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("other auth update blocked while slow snapshot read was in flight")
	}

	releaseSlowRead()
	select {
	case errSlow := <-slowDone:
		slowDone <- errSlow
		if errSlow != nil {
			t.Fatalf("slow auth update failed: %v", errSlow)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow auth update to complete")
	}
	slowAfter, _ := m.GetByID("slow.json")
	if slowAfter == nil || slowAfter.Prefix != "pfx-slow" {
		t.Fatalf("slow auth prefix = %v, want pfx-slow", slowAfter)
	}
}

type updateIsolationHookStore struct {
	onSave func(ctx context.Context, auth *Auth) error
}

func (s *updateIsolationHookStore) List(context.Context) ([]*Auth, error) {
	return nil, nil
}

func (s *updateIsolationHookStore) Save(ctx context.Context, auth *Auth) (string, error) {
	if s != nil && s.onSave != nil {
		if errSave := s.onSave(ctx, auth); errSave != nil {
			return "", errSave
		}
	}
	if auth == nil {
		return "", nil
	}
	return auth.ID, nil
}

func (s *updateIsolationHookStore) Delete(context.Context, string) error {
	return nil
}

func TestManager_Update_IsolatesExistingModelStatesBeforePersist(t *testing.T) {
	cases := []struct {
		name         string
		fileSnapshot bool
	}{
		{name: "nil_model_states", fileSnapshot: false},
		{name: "file_snapshot", fileSnapshot: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			var m *Manager
			var observedLive *Auth
			saveCalled := false
			store := &updateIsolationHookStore{
				onSave: func(ctx context.Context, _ *Auth) error {
					saveCalled = true
					live, ok := m.GetByID("auth-iso")
					if !ok || live == nil {
						return errors.New("live auth missing during save")
					}
					observedLive = live
					return nil
				},
			}
			m = NewManager(store, nil, nil)

			ctx := context.Background()
			if _, errReg := m.Register(WithSkipPersist(ctx), &Auth{
				ID:       "auth-iso",
				Provider: "codex",
				Status:   StatusActive,
				Metadata: map[string]any{"access_token": "old-token"},
				ModelStates: map[string]*ModelState{
					"gpt-5": {
						Status:         StatusError,
						StatusMessage:  "unauthorized",
						Unavailable:    true,
						NextRetryAfter: now.Add(time.Hour),
						LastError: &Error{
							Code:       "unauthorized",
							Message:    "401 unauthorized",
							HTTPStatus: 401,
						},
						UpdatedAt: now,
					},
				},
			}); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			incoming := &Auth{
				ID:       "auth-iso",
				Provider: "codex",
				Status:   StatusActive,
				Metadata: map[string]any{"access_token": "new-token"},
			}
			if tc.fileSnapshot {
				snapPath := filepath.Join(t.TempDir(), "auth-iso.json")
				snapData := []byte(`{"type":"codex","access_token":"new-token"}`)
				if errWrite := os.WriteFile(snapPath, snapData, 0o600); errWrite != nil {
					t.Fatalf("WriteFile() error = %v", errWrite)
				}
				incoming.Attributes = map[string]string{AttributePath: snapPath}
				incoming.BindFileSnapshot(snapPath, snapData)
			}

			if _, errUpdate := m.Update(ctx, incoming); errUpdate != nil {
				t.Fatalf("Update() error = %v", errUpdate)
			}
			if !saveCalled {
				t.Fatal("expected Store.Save to be called")
			}
			if observedLive == nil {
				t.Fatal("expected live auth snapshot during Store.Save")
			}
			if gotToken := observedLive.Metadata["access_token"]; gotToken != "old-token" {
				t.Fatalf("live access_token during Save = %v, want old-token", gotToken)
			}
			liveState := observedLive.ModelStates["gpt-5"]
			if liveState == nil {
				t.Fatal("live ModelStates[gpt-5] missing during Save")
			}
			if !liveState.Unavailable || liveState.Status != StatusError || liveState.LastError == nil {
				t.Fatalf("live ModelStates[gpt-5] was mutated before publish: %+v", liveState)
			}

			committed, ok := m.GetByID("auth-iso")
			if !ok || committed == nil {
				t.Fatal("committed auth missing after Update")
			}
			if gotToken := committed.Metadata["access_token"]; gotToken != "new-token" {
				t.Fatalf("committed access_token = %v, want new-token", gotToken)
			}
			committedState := committed.ModelStates["gpt-5"]
			if committedState == nil || committedState.Unavailable || committedState.Status != StatusActive || committedState.LastError != nil {
				t.Fatalf("committed ModelStates[gpt-5] = %+v, want cleared active state", committedState)
			}
		})
	}
}

func TestManager_Update_IsolatesExistingModelStatesDuringConcurrentSetConfig(t *testing.T) {
	now := time.Now()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSave := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}

	var m *Manager
	store := &updateIsolationHookStore{
		onSave: func(ctx context.Context, _ *Auth) error {
			close(entered)
			<-release
			return nil
		},
	}
	m = NewManager(store, nil, nil)

	ctx := context.Background()
	if _, errReg := m.Register(WithSkipPersist(ctx), &Auth{
		ID:             "auth-merge",
		Provider:       "devin",
		Status:         StatusError,
		Unavailable:    true,
		NextRetryAfter: now.Add(time.Hour),
		Metadata:       map[string]any{"access_token": "old-token"},
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(time.Hour),
		},
		ModelStates: map[string]*ModelState{
			"model-unauth": {
				Status:         StatusError,
				StatusMessage:  "unauthorized",
				Unavailable:    true,
				NextRetryAfter: now.Add(time.Hour),
				LastError: &Error{
					Code:       "unauthorized",
					Message:    "401 unauthorized",
					HTTPStatus: 401,
				},
				UpdatedAt: now,
			},
			"model-sibling": {
				Status:         StatusError,
				StatusMessage:  "credential quota exceeded",
				Unavailable:    true,
				NextRetryAfter: now.Add(time.Hour),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: now.Add(time.Hour),
				},
				credentialQuotaPropagated: true,
				UpdatedAt:                 now,
			},
		},
	}); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	updateDone := make(chan error, 1)
	go func() {
		_, errUpdate := m.Update(ctx, &Auth{
			ID:       "auth-merge",
			Provider: "devin",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "new-token"},
		})
		updateDone <- errUpdate
	}()
	t.Cleanup(func() {
		releaseSave()
		select {
		case <-updateDone:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for Update goroutine cleanup")
		}
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Store.Save")
	}

	concurrentCheckErr := make(chan error, 1)
	go func() {
		liveBeforeConfig, ok := m.GetByID("auth-merge")
		if !ok || liveBeforeConfig == nil {
			concurrentCheckErr <- errors.New("missing live auth during Store.Save")
			return
		}
		if st := liveBeforeConfig.ModelStates["model-unauth"]; st == nil || !st.Unavailable {
			concurrentCheckErr <- errors.New("live ModelStates[model-unauth] mutated before publish")
			return
		}
		if st := liveBeforeConfig.ModelStates["model-sibling"]; st == nil || !st.Unavailable || !st.Quota.Exceeded {
			concurrentCheckErr <- errors.New("live ModelStates[model-sibling] unexpectedly changed before SetConfig")
			return
		}
		// Mutate live existing.ModelStates while Update is unlocked in Store.Save.
		m.SetConfig(&internalconfig.Config{
			Devin: internalconfig.DevinConfig{ModelLevelCooling: true},
		})
		concurrentCheckErr <- nil
	}()

	select {
	case errCheck := <-concurrentCheckErr:
		if errCheck != nil {
			t.Fatal(errCheck)
		}
	case <-time.After(5 * time.Second):
		releaseSave()
		t.Fatal("timed out running GetByID/SetConfig while Update was paused in Store.Save")
	}

	releaseSave()
	select {
	case errUpdate := <-updateDone:
		updateDone <- errUpdate
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Update to complete")
	}

	committed, ok := m.GetByID("auth-merge")
	if !ok || committed == nil {
		t.Fatal("missing committed auth after Update")
	}
	if gotToken := committed.Metadata["access_token"]; gotToken != "new-token" {
		t.Fatalf("committed access_token = %v, want new-token", gotToken)
	}
	if st := committed.ModelStates["model-unauth"]; st == nil || st.Unavailable || st.Status != StatusActive || st.LastError != nil {
		t.Fatalf("committed ModelStates[model-unauth] = %+v, want cleared active state", st)
	}
	if st := committed.ModelStates["model-sibling"]; st == nil || st.Unavailable || st.Quota.Exceeded {
		t.Fatalf("committed ModelStates[model-sibling] = %+v, want concurrent SetConfig rescope preserved", st)
	}
}

func TestManager_Update_MetaPersistAbortLeavesExistingModelStatesUntouched(t *testing.T) {
	now := time.Now()
	store := &updateIsolationHookStore{
		onSave: func(ctx context.Context, _ *Auth) error {
			return errors.New("persist failure")
		},
	}
	m := NewManager(store, nil, nil)

	ctx := context.Background()
	base, errReg := m.Register(WithSkipPersist(ctx), &Auth{
		ID:       "meta-abort",
		Provider: "meta",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "old-token"},
		ModelStates: map[string]*ModelState{
			"meta-model": {
				Status:         StatusError,
				StatusMessage:  "unauthorized",
				Unavailable:    true,
				NextRetryAfter: now.Add(time.Hour),
				LastError: &Error{
					Code:       "unauthorized",
					Message:    "401 unauthorized",
					HTTPStatus: 401,
				},
				UpdatedAt: now,
			},
		},
	})
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	updated := base.Clone()
	updated.Metadata["access_token"] = "new-token"
	updated.ModelStates = map[string]*ModelState{}

	if _, errRefresh := m.UpdateRefreshedAuth(ctx, base, updated); errRefresh == nil {
		t.Fatal("expected UpdateRefreshedAuth to fail on meta persist error")
	}

	live, ok := m.GetByID("meta-abort")
	if !ok || live == nil {
		t.Fatal("missing live auth after aborted meta persist")
	}
	st := live.ModelStates["meta-model"]
	if st == nil || !st.Unavailable || st.Status != StatusError || st.LastError == nil {
		t.Fatalf("live ModelStates[meta-model] mutated despite aborted persist: %+v", st)
	}
}

func TestManager_Update_ClonesExistingQuotaCooldownSignals(t *testing.T) {
	now := time.Now()
	var m *Manager
	var incoming *Auth
	saveCalled := false
	var sharedCooldownSignals bool

	store := &updateIsolationHookStore{
		onSave: func(ctx context.Context, _ *Auth) error {
			saveCalled = true
			m.mu.RLock()
			live := m.auths["auth-quota"]
			if live != nil && len(live.Quota.cooldownSignals) > 0 && len(incoming.Quota.cooldownSignals) > 0 {
				livePtr := reflect.ValueOf(live.Quota.cooldownSignals).Pointer()
				incomingPtr := reflect.ValueOf(incoming.Quota.cooldownSignals).Pointer()
				sharedCooldownSignals = livePtr == incomingPtr
			}
			m.mu.RUnlock()
			return nil
		},
	}
	m = NewManager(store, nil, nil)

	ctx := context.Background()
	if _, errReg := m.Register(WithSkipPersist(ctx), &Auth{
		ID:             "auth-quota",
		Provider:       "claude",
		Status:         StatusError,
		Unavailable:    true,
		NextRetryAfter: now.Add(time.Hour),
		Metadata:       map[string]any{"access_token": "tok-1"},
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(time.Hour),
			cooldownSignals: map[string]string{
				"anthropic-ratelimit-unified-5h-status": "rejected",
			},
			cooldownEvaluated: true,
		},
	}); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	incoming = &Auth{
		ID:       "auth-quota",
		Provider: "claude",
		Label:    "updated-label",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "tok-1"},
	}
	if _, errUpdate := m.Update(ctx, incoming); errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}
	if !saveCalled {
		t.Fatal("expected Store.Save to be called")
	}
	if sharedCooldownSignals {
		t.Fatal("incoming auth.Quota.cooldownSignals aliased live existing.Quota.cooldownSignals")
	}

	committed, ok := m.GetByID("auth-quota")
	if !ok || committed == nil {
		t.Fatal("missing committed auth after Update")
	}
	if committed.Quota.cooldownSignals["anthropic-ratelimit-unified-5h-status"] != "rejected" {
		t.Fatalf("committed Quota.cooldownSignals = %v, want rejected signal preserved", committed.Quota.cooldownSignals)
	}
}

func TestManager_Update_IsolatesEmptyNonNilQuotaMaps(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, nil, nil)
	ctx := WithSkipPersist(context.Background())

	if _, errReg := m.Register(ctx, &Auth{
		ID:             "auth-empty-quota-maps",
		Provider:       "claude",
		Status:         StatusError,
		Unavailable:    true,
		NextRetryAfter: now.Add(time.Hour),
		Metadata:       map[string]any{"access_token": "tok-1"},
		Quota: QuotaState{
			Exceeded:        true,
			Reason:          "credential_quota",
			NextRecoverAt:   now.Add(time.Hour),
			ObservedAt:      now,
			Signals:         map[string]string{},
			cooldownSignals: map[string]string{},
		},
		ModelStates: map[string]*ModelState{
			"claude-sonnet": {
				Status: StatusActive,
				Quota: QuotaState{
					ObservedAt:      now,
					Signals:         map[string]string{},
					cooldownSignals: map[string]string{},
				},
				UpdatedAt: now,
			},
		},
	}); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	returned, errUpdate := m.Update(ctx, &Auth{
		ID:       "auth-empty-quota-maps",
		Provider: "claude",
		Label:    "updated-label",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "tok-1"},
	})
	if errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}

	// Writing the first key into the returned snapshot's empty maps must not leak into live manager state.
	returned.Quota.Signals["probe"] = "mutated"
	returned.Quota.cooldownSignals["probe"] = "mutated"
	returned.ModelStates["claude-sonnet"].Quota.Signals["probe"] = "mutated"
	returned.ModelStates["claude-sonnet"].Quota.cooldownSignals["probe"] = "mutated"

	live, ok := m.GetByID("auth-empty-quota-maps")
	if !ok || live == nil {
		t.Fatal("missing live auth after Update")
	}
	if len(live.Quota.Signals) != 0 {
		t.Fatalf("live Auth.Quota.Signals leaked mutation: %v", live.Quota.Signals)
	}
	if len(live.Quota.cooldownSignals) != 0 {
		t.Fatalf("live Auth.Quota.cooldownSignals leaked mutation: %v", live.Quota.cooldownSignals)
	}
	liveModel := live.ModelStates["claude-sonnet"]
	if liveModel == nil {
		t.Fatal("missing live ModelStates[claude-sonnet]")
	}
	if len(liveModel.Quota.Signals) != 0 {
		t.Fatalf("live ModelState.Quota.Signals leaked mutation: %v", liveModel.Quota.Signals)
	}
	if len(liveModel.Quota.cooldownSignals) != 0 {
		t.Fatalf("live ModelState.Quota.cooldownSignals leaked mutation: %v", liveModel.Quota.cooldownSignals)
	}
}
