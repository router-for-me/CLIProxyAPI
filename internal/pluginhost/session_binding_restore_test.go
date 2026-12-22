package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type sessionBindingRestorerStub struct {
	lookupFn  func(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error)
	eventFn   func(context.Context, pluginapi.SessionBindingRestoreEvent) error
	releaseFn func(context.Context, pluginapi.SessionBindingRestoreReleaseEvent) error
}

func (s *sessionBindingRestorerStub) LookupSessionBindingRestore(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
	if s == nil || s.lookupFn == nil {
		return pluginapi.SessionBindingRestoreLookupResponse{}, nil
	}
	return s.lookupFn(ctx, req)
}

func (s *sessionBindingRestorerStub) ObserveSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreEvent) error {
	if s == nil || s.eventFn == nil {
		return nil
	}
	return s.eventFn(ctx, event)
}

func (s *sessionBindingRestorerStub) ReleaseSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
	if s == nil || s.releaseFn == nil {
		return nil
	}
	return s.releaseFn(ctx, event)
}

type sessionBindingRestorerRegisterRPCClient struct {
	schemaVersion uint32
	advisor       bool
	observer      bool
	restorer      bool
	scheduler     bool
}

func (c *sessionBindingRestorerRegisterRPCClient) Call(_ context.Context, method string, _ []byte) ([]byte, error) {
	if method == pluginabi.MethodPluginRegister {
		reg := map[string]any{
			"schema_version": c.schemaVersion,
			"metadata": pluginapi.Metadata{
				Name:             "restore-probe",
				Version:          "0.1.0",
				Author:           "tester",
				GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			},
			"capabilities": map[string]any{
				"scheduler":                        c.scheduler,
				"session_binding_advisor":          c.advisor,
				"session_binding_outcome_observer": c.observer,
				"session_binding_restorer":         c.restorer,
			},
		}
		return marshalRPCResult(reg)
	}
	return marshalRPCResult(rpcEmptyResponse{})
}

func (c *sessionBindingRestorerRegisterRPCClient) Shutdown() {}

type rpcPersistedRestoreStore struct {
	mu      sync.Mutex
	records map[string]rpcPersistedRestoreRecord
}

type rpcPersistedRestoreRecord struct {
	authID           string
	sessionKey       string
	aliasSessionKeys []string
	provider         string
	model            string
	crossAccount     bool
	lastActiveAt     time.Time
	expiresAt        time.Time
}

func newRPCPersistedRestoreStore() *rpcPersistedRestoreStore {
	return &rpcPersistedRestoreStore{records: make(map[string]rpcPersistedRestoreRecord)}
}

func (s *rpcPersistedRestoreStore) upsert(event pluginapi.SessionBindingRestoreEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[event.BindingKey] = rpcPersistedRestoreRecord{
		authID:           event.AuthID,
		sessionKey:       event.SessionKey,
		aliasSessionKeys: append([]string(nil), event.AliasSessionKeys...),
		provider:         event.Provider,
		model:            event.Model,
		crossAccount:     event.CrossAccount,
		lastActiveAt:     event.ObservedAt,
		expiresAt:        event.ExpiresAt,
	}
}

func (s *rpcPersistedRestoreStore) lookup(bindingKey string) (rpcPersistedRestoreRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[bindingKey]
	return rec, ok
}

func (s *rpcPersistedRestoreStore) release(event pluginapi.SessionBindingRestoreReleaseEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bindingKeys := make(map[string]struct{}, len(event.BindingKeys))
	for _, bk := range event.BindingKeys {
		bindingKeys[bk] = struct{}{}
	}
	keys := make(map[string]struct{}, len(event.SessionKeys))
	for _, k := range event.SessionKeys {
		keys[k] = struct{}{}
	}
	excludeModels := make(map[string]struct{}, len(event.ExcludeModels))
	for _, m := range event.ExcludeModels {
		excludeModels[m] = struct{}{}
	}
	for bk, rec := range s.records {
		if event.AuthID != "" && rec.authID == event.AuthID {
			if _, protected := excludeModels[rec.model]; !protected {
				delete(s.records, bk)
			}
			continue
		}
		if _, hit := bindingKeys[bk]; hit {
			delete(s.records, bk)
			continue
		}
		if _, hit := keys[rec.sessionKey]; hit {
			delete(s.records, bk)
			continue
		}
		for _, ak := range rec.aliasSessionKeys {
			if _, hit := keys[ak]; hit {
				delete(s.records, bk)
				break
			}
		}
	}
}

func TestRPCSessionBindingRestoreCapabilitiesAndSchemaGating(t *testing.T) {
	t.Run("rpcCapabilitiesFromPlugin exposes session_binding_restorer independently and keeps validPlugin true", func(t *testing.T) {
		restorerOnly := validTestPlugin("restorer-only")
		restorerOnly.Capabilities = pluginapi.Capabilities{
			SessionBindingRestorer: &sessionBindingRestorerStub{},
		}
		if !validPlugin(restorerOnly) {
			t.Fatal("validPlugin(restorer-only) = false, want true")
		}
		caps := rpcCapabilitiesFromPlugin(restorerOnly)
		if !caps.SessionBindingRestorer || caps.Scheduler || caps.SessionBindingAdvisor {
			t.Fatalf("rpcCapabilitiesFromPlugin(restorer-only) = %+v", caps)
		}
		raw, errMarshal := json.Marshal(caps)
		if errMarshal != nil {
			t.Fatalf("Marshal() error = %v", errMarshal)
		}
		var decoded map[string]any
		if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
			t.Fatalf("Unmarshal() error = %v", errUnmarshal)
		}
		if decoded["session_binding_restorer"] != true {
			t.Fatalf("session_binding_restorer = %#v, want true", decoded["session_binding_restorer"])
		}
	})

	t.Run("schema v15 ignores session_binding_restorer while keeping advisor and outcome observer intact", func(t *testing.T) {
		client := &sessionBindingRestorerRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingOutcomeObserver,
			advisor:       true,
			observer:      true,
			restorer:      true,
		}
		registered, errReg := registerRPCPlugin(context.Background(), New(), "schema15-plugin", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingAdvisor == nil || registered.Capabilities.SessionBindingOutcomeObserver == nil {
			t.Fatalf("schema v15 advisor/observer should remain active: %+v", registered.Capabilities)
		}
		if registered.Capabilities.SessionBindingRestorer != nil {
			t.Fatal("schema v15 SessionBindingRestorer != nil, want nil")
		}
	})

	t.Run("schema v16 opt-out leaves restorer nil", func(t *testing.T) {
		client := &sessionBindingRestorerRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingRestore,
			advisor:       true,
			observer:      true,
			restorer:      false,
		}
		registered, errReg := registerRPCPlugin(context.Background(), New(), "schema16-optout", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingRestorer != nil {
			t.Fatal("schema v16 opt-out SessionBindingRestorer != nil, want nil")
		}
	})

	t.Run("schema v16 opt-in activates restorer without enabling full scheduler or blocking host.affinity.lookup", func(t *testing.T) {
		client := &sessionBindingRestorerRegisterRPCClient{
			schemaVersion: pluginabi.SchemaVersionSessionBindingRestore,
			advisor:       true,
			observer:      true,
			restorer:      true,
		}
		host := New()
		registered, errReg := registerRPCPlugin(context.Background(), host, "schema16-restorer", client, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		if registered.Capabilities.SessionBindingRestorer == nil {
			t.Fatal("schema v16 opt-in SessionBindingRestorer = nil, want non-nil")
		}
		host.RegisterPluginWithPriorityForTest("schema16-restorer", 10, registered)

		if host.HasScheduler() {
			t.Fatal("HasScheduler() = true for restorer-only plugin, want false")
		}
		if !host.HasSessionBindingRestorer() {
			t.Fatal("HasSessionBindingRestorer() = false, want true")
		}

		// Adding a full custom scheduler disables native session binding restorer.
		schedPlugin := validTestPlugin("full-scheduler")
		schedPlugin.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "auth-a"}, nil
		})
		host.RegisterPluginWithPriorityForTest("full-scheduler", 20, schedPlugin)

		if !host.HasScheduler() {
			t.Fatal("HasScheduler() = false after adding scheduler, want true")
		}
		if host.HasSessionBindingRestorer() {
			t.Fatal("HasSessionBindingRestorer() = true while full scheduler is active, want false")
		}
	})
}

func TestSessionBindingRestoreLookupTimeoutParentCancelAndMinimalPayload(t *testing.T) {
	t.Run("bounded lookup timeout degrades cleanly without blocking selection", func(t *testing.T) {
		host := New()
		host.sessionBindingRestoreLookupTimeout = 30 * time.Millisecond

		var gotReq pluginapi.SessionBindingRestoreLookupRequest
		plugin := validTestPlugin("slow-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				gotReq = req
				<-ctx.Done()
				return pluginapi.SessionBindingRestoreLookupResponse{}, ctx.Err()
			},
		}
		host.RegisterPluginWithPriorityForTest("slow-restorer", 10, plugin)

		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		resp, handled, confirm, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:key1",
			SessionKey:    "sbs1:sess1",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: now.Add(-time.Minute),
			Now:           now,
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-b", Provider: "claude", Priority: 2, Attributes: map[string]string{"secret": "do-not-leak"}, Metadata: map[string]any{"token": "secret"}},
			},
		})
		if errLookup != nil || handled || resp.Handled || confirm != nil {
			t.Fatalf("timed-out lookup = (%+v, handled=%v, confirm=%v, err=%v), want clean degradation", resp, handled, confirm != nil, errLookup)
		}
		if len(gotReq.Candidates) != 1 || gotReq.Candidates[0].ID != "auth-b" || len(gotReq.Candidates[0].Attributes) != 0 || len(gotReq.Candidates[0].Metadata) != 0 {
			t.Fatalf("lookup request was not stripped to minimal candidates: %+v", gotReq.Candidates)
		}
	})

	t.Run("parent request cancellation propagates immediately", func(t *testing.T) {
		host := New()
		host.sessionBindingRestoreLookupTimeout = 5 * time.Second

		entered := make(chan struct{})
		plugin := validTestPlugin("cancel-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(ctx context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				close(entered)
				<-ctx.Done()
				return pluginapi.SessionBindingRestoreLookupResponse{}, ctx.Err()
			},
		}
		host.RegisterPluginWithPriorityForTest("cancel-restorer", 10, plugin)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-entered
			cancel()
		}()

		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		_, handled, confirm, errLookup := host.LookupSessionBindingRestore(ctx, pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:key2",
			SessionKey:    "sbs1:sess2",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: now.Add(-time.Minute),
			Now:           now,
			Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-b", Provider: "claude"}},
		})
		if !errors.Is(errLookup, context.Canceled) || handled || confirm != nil {
			t.Fatalf("canceled lookup = (handled=%v, confirm=%v, err=%v), want context.Canceled", handled, confirm != nil, errLookup)
		}
	})
}

func TestSessionBindingRestoreOrderedQueueAndReloadSafety(t *testing.T) {
	t.Run("release waits behind in-flight committed write and stale queued writes are dropped", func(t *testing.T) {
		host := New()
		t.Cleanup(func() { host.ShutdownAll() })

		firstWriteEntered := make(chan struct{})
		allowFirstWriteFinish := make(chan struct{})

		var (
			mu       sync.Mutex
			order    []string
			seqs     []uint64
			store    = newRPCPersistedRestoreStore()
			writeCnt atomic.Int32
		)
		plugin := validTestPlugin("ordered-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			eventFn: func(_ context.Context, event pluginapi.SessionBindingRestoreEvent) error {
				if writeCnt.Add(1) == 1 {
					close(firstWriteEntered)
					<-allowFirstWriteFinish
				}
				store.upsert(event)
				mu.Lock()
				order = append(order, "event:"+event.BindingKey)
				seqs = append(seqs, event.Sequence)
				mu.Unlock()
				return nil
			},
			releaseFn: func(_ context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
				store.release(event)
				mu.Lock()
				order = append(order, "release:"+event.SessionKeys[0])
				seqs = append(seqs, event.Sequence)
				mu.Unlock()
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("ordered-restorer", 10, plugin)

		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		// 1) Enqueue first committed write and wait until it is executing inside the plugin.
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:k1",
			SessionKey:    "sbs1:s1",
			Provider:      "claude",
			AuthID:        "auth-b",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: now.Add(-time.Minute),
			Committed:     true,
		}, nil)
		<-firstWriteEntered

		// 2) Enqueue a second committed write whose stillValid turns false once released.
		var releasedFlag atomic.Bool
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:k1-stale",
			SessionKey:    "sbs1:s1",
			Provider:      "claude",
			AuthID:        "auth-b",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: now.Add(-time.Minute),
			Committed:     true,
		}, func() bool { return !releasedFlag.Load() })

		// 3) Trigger release synchronously in a goroutine; release flips stillValid and must run AFTER write #1.
		releasedFlag.Store(true)
		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
				SessionKeys: []string{"sbs1:s1"},
				ReleasedAt:  now.Add(time.Second),
			})
		}()

		// Let write #1 complete; write #2 must be skipped by stillValid(), then release runs and clears store.
		close(allowFirstWriteFinish)
		<-releaseDone

		mu.Lock()
		gotOrder := append([]string(nil), order...)
		gotSeqs := append([]uint64(nil), seqs...)
		mu.Unlock()

		if len(gotOrder) != 2 || gotOrder[0] != "event:sbr1:k1" || gotOrder[1] != "release:sbs1:s1" {
			t.Fatalf("delivery order = %v, want [event:sbr1:k1 release:sbs1:s1]", gotOrder)
		}
		if len(gotSeqs) != 2 || gotSeqs[1] <= gotSeqs[0] {
			t.Fatalf("sequences = %v, want strictly increasing", gotSeqs)
		}
		if _, stillPresent := store.lookup("sbr1:k1"); stillPresent {
			t.Fatal("record sbr1:k1 survived ordered release, want deleted")
		}
		if _, stalePresent := store.lookup("sbr1:k1-stale"); stalePresent {
			t.Fatal("stale write sbr1:k1-stale was not skipped by stillValid()")
		}
	})

	t.Run("confirmRestore after plugin reload does not deliver to replacement instance", func(t *testing.T) {
		host := New()
		t.Cleanup(func() { host.ShutdownAll() })

		var v1Events, v2Events atomic.Int32
		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		startedAt := now.Add(-time.Minute)

		v1 := validTestPlugin("reloading-restorer")
		v1.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		v1.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       "auth-b",
					LastActiveAt: startedAt.Add(-2 * time.Minute),
					ExpiresAt:    now.Add(time.Hour),
				}, nil
			},
			eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
				v1Events.Add(1)
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("reloading-restorer", 10, v1)

		resp, handled, confirm, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:reload",
			SessionKey:    "sbs1:reload",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: startedAt,
			Now:           now,
			Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-b", Provider: "claude"}},
		})
		if errLookup != nil || !handled || !resp.Handled || confirm == nil {
			t.Fatalf("lookup = (%+v, handled=%v, confirm=%v, err=%v)", resp, handled, confirm != nil, errLookup)
		}

		// Replace plugin instance with a newer generation before confirm is invoked.
		v2 := validTestPlugin("reloading-restorer")
		v2.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		v2.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
				v2Events.Add(1)
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("reloading-restorer", 10, v2)

		confirm(now, now.Add(time.Hour), false, nil)
		// Release acts as a deterministic barrier on the plugin's delivery queue.
		host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: []string{"sbs1:barrier"},
			ReleasedAt:  now,
		})

		if v1Events.Load() != 0 || v2Events.Load() != 0 {
			t.Fatalf("stale confirm delivered across generation change: v1=%d v2=%d, want 0/0", v1Events.Load(), v2Events.Load())
		}
	})

	t.Run("confirmRestore skips stale restored event when stillValid flips false before delivery", func(t *testing.T) {
		host := New()
		t.Cleanup(func() { host.ShutdownAll() })

		firstEntered := make(chan struct{})
		allowFirstFinish := make(chan struct{})
		var (
			writeCount atomic.Int32
			mu         sync.Mutex
			delivered  []string
		)
		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		startedAt := now.Add(-time.Minute)

		plugin := validTestPlugin("confirm-fence-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       "auth-b",
					LastActiveAt: startedAt.Add(-time.Minute),
					ExpiresAt:    now.Add(time.Hour),
				}, nil
			},
			eventFn: func(_ context.Context, event pluginapi.SessionBindingRestoreEvent) error {
				if writeCount.Add(1) == 1 {
					close(firstEntered)
					<-allowFirstFinish
				}
				mu.Lock()
				delivered = append(delivered, event.Kind+":"+event.BindingKey)
				mu.Unlock()
				return nil
			},
			releaseFn: func(_ context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
				mu.Lock()
				delivered = append(delivered, "release:"+event.SessionKeys[0])
				mu.Unlock()
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("confirm-fence-restorer", 10, plugin)

		_, handled, confirm, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:fenced",
			SessionKey:    "sbs1:fenced",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: startedAt,
			Now:           now,
			Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-b", Provider: "claude"}},
		})
		if errLookup != nil || !handled || confirm == nil {
			t.Fatalf("lookup = (handled=%v, confirm=%v, err=%v)", handled, confirm != nil, errLookup)
		}

		// Occupy worker with an unrelated committed write so confirmRestore queues behind it.
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:blocker",
			SessionKey:    "sbs1:blocker",
			Provider:      "claude",
			AuthID:        "auth-a",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: startedAt,
			Committed:     true,
		}, nil)
		<-firstEntered

		var valid atomic.Bool
		valid.Store(true)
		confirm(now, now.Add(time.Hour), false, valid.Load)
		valid.Store(false)

		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
				SessionKeys: []string{"sbs1:fenced"},
				ReleasedAt:  now.Add(time.Second),
			})
		}()

		close(allowFirstFinish)
		<-releaseDone

		mu.Lock()
		got := append([]string(nil), delivered...)
		mu.Unlock()
		if len(got) != 2 || got[0] != "committed:sbr1:blocker" || got[1] != "release:sbs1:fenced" {
			t.Fatalf("delivered = %v, want stale restored event skipped before release", got)
		}
	})

	t.Run("release waits for physical completion of timed-out write behind guardedPluginClient", func(t *testing.T) {
		firstEntered := make(chan struct{}, 1)
		firstTimedOut := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		unblockFirst := func() { releaseOnce.Do(func() { close(releaseFirst) }) }

		var (
			mu       sync.Mutex
			order    []string
			writeNum atomic.Int32
			store    = newRPCPersistedRestoreStore()
		)
		basePlugin := validTestPlugin("guarded-fifo-restorer")
		basePlugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		basePlugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			eventFn: func(ctx context.Context, event pluginapi.SessionBindingRestoreEvent) error {
				if writeNum.Add(1) == 1 {
					firstEntered <- struct{}{}
					<-ctx.Done()
					firstTimedOut <- struct{}{}
					<-releaseFirst
				}
				store.upsert(event)
				mu.Lock()
				order = append(order, "event:"+event.BindingKey)
				mu.Unlock()
				return nil
			},
			releaseFn: func(_ context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
				store.release(event)
				mu.Lock()
				order = append(order, "release:"+event.SessionKeys[0])
				mu.Unlock()
				return nil
			},
		}

		rawClient := newTestSymbolLookup(&testPlugin{registerResult: basePlugin})
		rawClient.schemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		guarded := newGuardedPluginClient(rawClient)
		t.Cleanup(func() {
			unblockFirst()
			guarded.Shutdown()
		})

		host := New()
		t.Cleanup(host.ShutdownAll)
		host.sessionBindingRestoreNotifyTimeout = 25 * time.Millisecond
		rpcPlugin, errReg := registerRPCPlugin(context.Background(), host, "guarded-fifo-restorer", guarded, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin error = %v", errReg)
		}
		host.RegisterPluginWithPriorityForTest("guarded-fifo-restorer", 10, rpcPlugin)

		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:slow-write",
			SessionKey:    "sbs1:slow-sess",
			Provider:      "claude",
			AuthID:        "auth-b",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: now.Add(-time.Minute),
			Committed:     true,
		}, nil)

		<-firstEntered
		<-firstTimedOut

		// Enqueue release after the write RPC has timed out from the host's perspective,
		// while the underlying plugin call is still physically executing.
		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
				SessionKeys: []string{"sbs1:slow-sess"},
				ReleasedAt:  now.Add(time.Second),
			})
		}()

		unblockFirst()
		<-releaseDone

		mu.Lock()
		gotOrder := append([]string(nil), order...)
		mu.Unlock()
		if len(gotOrder) != 2 || gotOrder[0] != "event:sbr1:slow-write" || gotOrder[1] != "release:sbs1:slow-sess" {
			t.Fatalf("physical FIFO order after write timeout = %v, want [event:sbr1:slow-write release:sbs1:slow-sess]", gotOrder)
		}
		if _, present := store.lookup("sbr1:slow-write"); present {
			t.Fatal("timed-out write resurrected binding after subsequent release")
		}
	})

	t.Run("release survives short caller deadline and ShutdownAllContext drains pending releases", func(t *testing.T) {
		host := New()

		firstEntered := make(chan struct{})
		allowFirstFinish := make(chan struct{})
		releaseDelivered := make(chan struct{}, 1)

		plugin := validTestPlugin("drain-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
				close(firstEntered)
				<-allowFirstFinish
				return nil
			},
			releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
				releaseDelivered <- struct{}{}
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("drain-restorer", 10, plugin)

		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:drain-blocker",
			SessionKey:    "sbs1:drain-blocker",
			Provider:      "claude",
			AuthID:        "auth-a",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: now.Add(-time.Minute),
			Committed:     true,
		}, nil)
		<-firstEntered

		// Caller cancels immediately while the release is still queued behind the slow write.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: []string{"sbs1:drain-target"},
			ReleasedAt:  now.Add(time.Second),
		})

		// Unblock the write and verify ShutdownAllContext waits for the queued release to drain.
		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)
			host.ShutdownAllContext(context.Background())
		}()
		close(allowFirstFinish)
		<-shutdownDone

		select {
		case <-releaseDelivered:
		default:
			t.Fatal("queued release was not drained before ShutdownAllContext completed")
		}
	})

	t.Run("same-plugin configGeneration change invalidates stale confirmRestore", func(t *testing.T) {
		host := New()
		t.Cleanup(func() { host.ShutdownAll() })

		var eventCalls atomic.Int32
		now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
		startedAt := now.Add(-time.Minute)

		plugin := validTestPlugin("reconfig-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       "auth-b",
					LastActiveAt: startedAt.Add(-time.Minute),
					ExpiresAt:    now.Add(time.Hour),
				}, nil
			},
			eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
				eventCalls.Add(1)
				return nil
			},
		}
		host.RegisterPluginWithPriorityForTest("reconfig-restorer", 10, plugin)

		_, handled, confirm, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:reconfig",
			SessionKey:    "sbs1:reconfig",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: startedAt,
			Now:           now,
			Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-b", Provider: "claude"}},
		})
		if errLookup != nil || !handled || confirm == nil {
			t.Fatalf("lookup = (handled=%v, confirm=%v, err=%v)", handled, confirm != nil, errLookup)
		}

		// Simulate same-instance in-place reconfigure advancing configGeneration.
		host.mu.Lock()
		if lp := host.loaded["reconfig-restorer"]; lp != nil {
			lp.configGeneration++
			records := []capabilityRecord{{
				id:               lp.id,
				path:             lp.path,
				version:          lp.version,
				configGeneration: lp.configGeneration,
				meta:             lp.plugin.Metadata,
				plugin:           lp.plugin,
				priority:         lp.priority,
				loaded:           lp,
			}}
			host.rebuildActivePluginMapsLocked(records)
			host.snapshot.Store(&Snapshot{enabled: true, records: records, quotaSupportedProviders: make(map[string][]string)})
		}
		host.mu.Unlock()

		confirm(now, now.Add(time.Hour), false, nil)
		host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: []string{"sbs1:barrier"},
			ReleasedAt:  now,
		})
		if eventCalls.Load() != 0 {
			t.Fatalf("stale confirm delivered across configGeneration change: calls=%d, want 0", eventCalls.Load())
		}
	})
}

type rpcStubExecutor struct{}

func (e *rpcStubExecutor) Identifier() string { return "claude" }
func (e *rpcStubExecutor) Execute(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte("{}")}, nil
}
func (e *rpcStubExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("unused")
}
func (e *rpcStubExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}
func (e *rpcStubExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte("{}")}, nil
}
func (e *rpcStubExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestSessionBindingRestoreEndToEndOverRPC(t *testing.T) {
	store := newRPCPersistedRestoreStore()

	buildHostAndManager := func(t *testing.T, advisorPreferred string) (*Host, *coreauth.Manager, *atomic.Int32, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		var (
			advisorCalls   atomic.Int32
			outcomeCalls   atomic.Int32
			committedCalls atomic.Int32
			restoredCalls  atomic.Int32
		)

		plugin := validTestPlugin("e2e-restorer")
		plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			advisorCalls.Add(1)
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: advisorPreferred}, nil
		})
		plugin.Capabilities.SessionBindingOutcomeObserver = sessionBindingOutcomeObserverFunc(func(_ context.Context, _ pluginapi.SessionBindingOutcomeEvent) error {
			outcomeCalls.Add(1)
			return nil
		})
		plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
			lookupFn: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
				rec, ok := store.lookup(req.BindingKey)
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, nil
			},
			eventFn: func(_ context.Context, event pluginapi.SessionBindingRestoreEvent) error {
				store.upsert(event)
				switch event.Kind {
				case pluginapi.SessionBindingRestoreEventCommitted:
					committedCalls.Add(1)
				case pluginapi.SessionBindingRestoreEventRestored:
					restoredCalls.Add(1)
				}
				return nil
			},
			releaseFn: func(_ context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
				store.release(event)
				return nil
			},
		}

		host := New()
		t.Cleanup(func() { host.ShutdownAll() })
		lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
		lookup.schemaVersion = pluginabi.SchemaVersionSessionBindingRestore
		registered, errReg := registerRPCPlugin(context.Background(), host, "e2e-restorer", lookup, pluginabi.MethodPluginRegister, nil)
		if errReg != nil {
			t.Fatalf("registerRPCPlugin() error = %v", errReg)
		}
		host.RegisterPluginWithPriorityForTest("e2e-restorer", 10, registered)

		sel := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
			TTL:      time.Hour,
			Fallback: &coreauth.FillFirstSelector{},
		})
		mgr := coreauth.NewManager(nil, sel, nil)
		mgr.RegisterExecutor(&rpcStubExecutor{})
		mgr.SetPluginScheduler(host)
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"auth-a", "auth-b"} {
			if _, errAdd := mgr.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive}); errAdd != nil {
				t.Fatalf("Register(%s) error = %v", id, errAdd)
			}
			reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-4-5"}})
			authID := id
			t.Cleanup(func() { reg.UnregisterClient(authID) })
		}

		return host, mgr, &advisorCalls, &outcomeCalls, &committedCalls, &restoredCalls
	}

	// Process 1: bind chat-rpc-1 to auth-b via advisor, complete successfully, sync via FIFO release barrier.
	host1, mgr1, adv1, _, comm1, _ := buildHostAndManager(t, "auth-b")
	opts1 := coreexecutor.Options{
		Headers:  http.Header{"X-Session-Id": []string{"chat-rpc-1"}},
		Metadata: map[string]any{},
	}
	if _, errExec1 := mgr1.Execute(context.Background(), []string{"claude"}, coreexecutor.Request{Model: "claude-sonnet-4-5"}, opts1); errExec1 != nil {
		t.Fatalf("process 1 Execute() error = %v", errExec1)
	}
	// Release an unrelated session key as a deterministic FIFO barrier to ensure the preceding committed event reached the plugin over RPC.
	host1.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:sync-barrier"},
		ReleasedAt:  time.Now(),
	})
	if adv1.Load() != 1 || comm1.Load() != 1 {
		t.Fatalf("process 1 counts: advisor=%d committed=%d, want 1/1", adv1.Load(), comm1.Load())
	}

	// Process 2 (restarted): advisor now prefers auth-a, but returning chat-rpc-1 restores to auth-b over RPC.
	host2, mgr2, adv2, out2, comm2, rest2 := buildHostAndManager(t, "auth-a")
	opts2 := coreexecutor.Options{
		Headers:  http.Header{"X-Session-Id": []string{"chat-rpc-1"}},
		Metadata: map[string]any{},
	}
	if _, errExec2 := mgr2.Execute(context.Background(), []string{"claude"}, coreexecutor.Request{Model: "claude-sonnet-4-5"}, opts2); errExec2 != nil {
		t.Fatalf("process 2 Execute() error = %v", errExec2)
	}
	host2.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:sync-barrier-2"},
		ReleasedAt:  time.Now(),
	})
	if adv2.Load() != 0 || out2.Load() != 0 || rest2.Load() != 1 || comm2.Load() != 1 {
		t.Fatalf("process 2 after restore: advisor=%d outcomes=%d restored=%d committed=%d, want 0/0/1/1",
			adv2.Load(), out2.Load(), rest2.Load(), comm2.Load())
	}

	// Explicit session release clears persisted binding over RPC; Process 3 does not resurrect auth-b.
	mgr2.InvalidateSessionAffinity("chat-rpc-1")
	host3, mgr3, adv3, _, _, rest3 := buildHostAndManager(t, "auth-a")
	opts3 := coreexecutor.Options{
		Headers:  http.Header{"X-Session-Id": []string{"chat-rpc-1"}},
		Metadata: map[string]any{},
	}
	if _, errExec3 := mgr3.Execute(context.Background(), []string{"claude"}, coreexecutor.Request{Model: "claude-sonnet-4-5"}, opts3); errExec3 != nil {
		t.Fatalf("process 3 Execute() error = %v", errExec3)
	}
	host3.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:sync-barrier-3"},
		ReleasedAt:  time.Now(),
	})
	if adv3.Load() != 1 || rest3.Load() != 0 {
		t.Fatalf("process 3 after explicit release: advisor=%d restored=%d, want 1/0", adv3.Load(), rest3.Load())
	}
}

func TestSessionBindingRestore_ReleaseQueueNeverDropsAndIntersectsModels(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var firstOnce sync.Once

	var (
		mu             sync.Mutex
		deliveredAuths = make(map[string]pluginapi.SessionBindingRestoreReleaseEvent)
		releaseCalls   int
	)
	plugin := validTestPlugin("burst-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, ev pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			mu.Lock()
			releaseCalls++
			if ev.AuthID != "" {
				deliveredAuths[ev.AuthID] = ev
			}
			mu.Unlock()
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("burst-restorer", 10, plugin)

	now := time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Enqueue first blocking release.
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-block",
		ReleasedAt: now,
	})
	<-firstEntered

	// Enqueue a heavy burst of interleaved releases across 200 distinct auths (5 rounds each
	// with overlapping ExcludeModels) plus 1000 session-only releases: all must coalesce by
	// target within bounded capacity and deliver with zero drops.
	const distinctAuths = 200
	for round := 0; round < 5; round++ {
		for i := 0; i < distinctAuths; i++ {
			exclude := []string{"model-keep", "model-r" + strconv.Itoa(round)}
			host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
				AuthID:        "auth-" + strconv.Itoa(i),
				ExcludeModels: exclude,
				ReleasedAt:    now.Add(time.Duration(round*distinctAuths+i) * time.Millisecond),
			})
		}
	}
	for i := 0; i < 1000; i++ {
		host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: []string{"sbs1:burst-" + strconv.Itoa(i)},
			ReleasedAt:  now.Add(time.Duration(i) * time.Millisecond),
		})
	}

	close(allowFirst)
	// Final synchronous barrier waits for the entire FIFO queue to drain.
	host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:burst-barrier"},
		ReleasedAt:  now.Add(2 * time.Second),
	})

	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < distinctAuths; i++ {
		id := "auth-" + strconv.Itoa(i)
		ev, ok := deliveredAuths[id]
		if !ok {
			t.Fatalf("coalesced release for %q was dropped (delivered=%d/%d)", id, len(deliveredAuths), distinctAuths+1)
		}
		if len(ev.ExcludeModels) != 1 || ev.ExcludeModels[0] != "model-keep" {
			t.Fatalf("coalesced ExcludeModels for %q = %v, want [model-keep]", id, ev.ExcludeModels)
		}
	}
}

func TestSessionBindingRestore_ReleaseBacklogOverflowIsBoundedAndFailsClosed(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var firstOnce sync.Once
	var lookupCalls atomic.Int32

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)

	plugin := validTestPlugin("overflow-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
			lookupCalls.Add(1)
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       "auth-stale",
				LastActiveAt: startedAt.Add(-time.Minute),
				ExpiresAt:    now.Add(time.Hour),
			}, nil
		},
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("overflow-restorer", 10, plugin)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-block",
		ReleasedAt: now,
	})
	<-firstEntered

	for i := 0; i < maxPendingSessionBindingRestoreReleases+25; i++ {
		host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
			AuthID:     "auth-distinct-" + strconv.Itoa(i),
			ReleasedAt: now,
		})
	}

	host.mu.Lock()
	st := host.sessionBindingRestoreStates["overflow-restorer"]
	host.mu.Unlock()
	st.mu.Lock()
	queueLen := len(st.queue)
	overflowed := st.releaseBacklogOverflow
	st.mu.Unlock()
	if queueLen > maxPendingSessionBindingRestoreReleases {
		t.Fatalf("queue grew beyond bound: len=%d max=%d", queueLen, maxPendingSessionBindingRestoreReleases)
	}
	if !overflowed {
		t.Fatal("expected releaseBacklogOverflow latch to be set")
	}

	close(allowFirst)

	_, handled, _, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
		BindingKey:    "sbr1:overflow",
		SessionKey:    "sbs1:overflow",
		Provider:      "claude",
		AffinityTTL:   time.Hour,
		HostStartedAt: startedAt,
		Now:           now,
		Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-stale", Provider: "claude"}},
	})
	if errLookup != nil || handled || lookupCalls.Load() != 0 {
		t.Fatalf("lookup after overflow = (handled=%v, calls=%d, err=%v), want fail-closed (false, 0, nil)", handled, lookupCalls.Load(), errLookup)
	}
}

func TestSessionBindingRestore_CoalescedSessionKeyOverflowIsBoundedAndFailsClosed(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var firstOnce sync.Once
	var lookupCalls atomic.Int32

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)

	plugin := validTestPlugin("key-overflow-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
			lookupCalls.Add(1)
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       "auth-stale",
				LastActiveAt: startedAt.Add(-time.Minute),
				ExpiresAt:    now.Add(time.Hour),
			}, nil
		},
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("key-overflow-restorer", 10, plugin)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-block",
		ReleasedAt: now,
	})
	<-firstEntered

	// Flood distinct session-only releases (which all target the same coalesced bucket)
	// beyond maxPendingSessionBindingRestoreReleaseKeys.
	const batchSize = 64
	for base := 0; base < maxPendingSessionBindingRestoreReleaseKeys+batchSize; base += batchSize {
		keys := make([]string, batchSize)
		for j := 0; j < batchSize; j++ {
			keys[j] = "sbs1:flood-" + strconv.Itoa(base+j)
		}
		host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: keys,
			ReleasedAt:  now,
		})
	}

	host.mu.Lock()
	st := host.sessionBindingRestoreStates["key-overflow-restorer"]
	host.mu.Unlock()
	st.mu.Lock()
	keyCount := st.totalReleaseKeyCountLocked()
	overflowed := st.releaseBacklogOverflow
	st.mu.Unlock()
	if keyCount > maxPendingSessionBindingRestoreReleaseKeys {
		t.Fatalf("coalesced release key count exceeded bound: got=%d max=%d", keyCount, maxPendingSessionBindingRestoreReleaseKeys)
	}
	if !overflowed {
		t.Fatal("expected releaseBacklogOverflow latch after coalesced key saturation")
	}

	close(allowFirst)

	_, handled, _, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
		BindingKey:    "sbr1:key-overflow",
		SessionKey:    "sbs1:key-overflow",
		Provider:      "claude",
		AffinityTTL:   time.Hour,
		HostStartedAt: startedAt,
		Now:           now,
		Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-stale", Provider: "claude"}},
	})
	if errLookup != nil || handled || lookupCalls.Load() != 0 {
		t.Fatalf("lookup after coalesced key overflow = (handled=%v, calls=%d, err=%v), want fail-closed (false, 0, nil)", handled, lookupCalls.Load(), errLookup)
	}
}

func TestSessionBindingRestore_InFlightReleaseKeysCountedInUnifiedBudgetOnFailure(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var (
		firstOnce   sync.Once
		failRelease atomic.Bool
	)
	failRelease.Store(true)

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)

	plugin := validTestPlugin("inflight-budget-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			if failRelease.Load() {
				return errors.New("transient failure")
			}
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("inflight-budget-restorer", 10, plugin)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Dispatch an in-flight release carrying exactly half the key budget.
	halfKeys := make([]string, maxPendingSessionBindingRestoreReleaseKeys/2)
	for i := range halfKeys {
		halfKeys[i] = "sbs1:inflight-" + strconv.Itoa(i)
	}
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: halfKeys,
		ReleasedAt:  now,
	})
	<-firstEntered

	// Enqueue the remaining half of the key budget while the first release is still in flight.
	secondHalf := make([]string, maxPendingSessionBindingRestoreReleaseKeys/2)
	for i := range secondHalf {
		secondHalf[i] = "sbs1:queued-" + strconv.Itoa(i)
	}
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: secondHalf,
		ReleasedAt:  now.Add(time.Second),
	})

	host.mu.Lock()
	st := host.sessionBindingRestoreStates["inflight-budget-restorer"]
	host.mu.Unlock()

	st.mu.Lock()
	totalBeforeOverflow := st.totalReleaseKeyCountLocked()
	overflowBefore := st.releaseBacklogOverflow
	st.mu.Unlock()
	if totalBeforeOverflow != maxPendingSessionBindingRestoreReleaseKeys || overflowBefore {
		t.Fatalf("at exact budget: total=%d overflow=%v, want (%d, false)", totalBeforeOverflow, overflowBefore, maxPendingSessionBindingRestoreReleaseKeys)
	}

	// Let the in-flight release fail and re-enter undeliveredReleases (followed by the queued half):
	// total keys must remain conserved at <= maxPendingSessionBindingRestoreReleaseKeys with NO spurious overflow.
	close(allowFirst)
	// Wait until worker finishes the failure cycle and goes idle.
	for {
		st.mu.Lock()
		idle := !st.running
		st.mu.Unlock()
		if idle {
			break
		}
		runtime.Gosched()
	}

	st.mu.Lock()
	totalAfterFail := st.totalReleaseKeyCountLocked()
	overflowAfterFail := st.releaseBacklogOverflow
	st.mu.Unlock()
	if totalAfterFail != maxPendingSessionBindingRestoreReleaseKeys || overflowAfterFail {
		t.Fatalf("after in-flight failure re-entry: total=%d overflow=%v, want (%d, false)", totalAfterFail, overflowAfterFail, maxPendingSessionBindingRestoreReleaseKeys)
	}

	// Now adding 1 more distinct key MUST hit the unified bound and latch fail-closed without exceeding the limit.
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:over-budget-1"},
		ReleasedAt:  now.Add(2 * time.Second),
	})
	st.mu.Lock()
	totalOver := st.totalReleaseKeyCountLocked()
	overflowOver := st.releaseBacklogOverflow
	st.mu.Unlock()
	if totalOver > maxPendingSessionBindingRestoreReleaseKeys || !overflowOver {
		t.Fatalf("over unified budget: total=%d overflow=%v, want (<=%d, true)", totalOver, overflowOver, maxPendingSessionBindingRestoreReleaseKeys)
	}
}

func TestSessionBindingRestore_InFlightReleaseTaskCountConservedOnFailureReentry(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var firstOnce sync.Once

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)

	plugin := validTestPlugin("inflight-task-budget-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			return errors.New("transient failure")
		},
	}
	host.RegisterPluginWithPriorityForTest("inflight-task-budget-restorer", 10, plugin)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1 in-flight failing release + (max-2) queued distinct releases = max-1 total tasks.
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-inflight-0",
		ReleasedAt: now,
	})
	<-firstEntered

	for i := 1; i < maxPendingSessionBindingRestoreReleases-1; i++ {
		host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
			AuthID:     "auth-queued-" + strconv.Itoa(i),
			ReleasedAt: now,
		})
	}

	host.mu.Lock()
	st := host.sessionBindingRestoreStates["inflight-task-budget-restorer"]
	host.mu.Unlock()

	// Concurrently monitor totalReleaseTaskCountLocked while the failing release transfers
	// atomically from in-flight into undeliveredReleases: count must never exceed max-1.
	var maxObserved atomic.Int64
	stopProbe := make(chan struct{})
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		for {
			select {
			case <-stopProbe:
				return
			default:
				st.mu.Lock()
				cur := int64(st.totalReleaseTaskCountLocked())
				st.mu.Unlock()
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				runtime.Gosched()
			}
		}
	}()

	close(allowFirst)
	for {
		st.mu.Lock()
		idle := !st.running
		st.mu.Unlock()
		if idle {
			break
		}
		runtime.Gosched()
	}
	close(stopProbe)
	<-probeDone

	wantTotal := int64(maxPendingSessionBindingRestoreReleases - 1)
	if maxObserved.Load() > wantTotal {
		t.Fatalf("transient double-count observed during failure re-entry: maxTotal=%d, want <= %d", maxObserved.Load(), wantTotal)
	}

	// Admitting the exact max-th distinct auth release must still succeed without overflow.
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-final-slot",
		ReleasedAt: now.Add(time.Second),
	})
	for {
		st.mu.Lock()
		idle := !st.running
		st.mu.Unlock()
		if idle {
			break
		}
		runtime.Gosched()
	}
	st.mu.Lock()
	finalTasks := st.totalReleaseTaskCountLocked()
	finalOverflow := st.releaseBacklogOverflow
	st.mu.Unlock()
	if finalTasks != maxPendingSessionBindingRestoreReleases || finalOverflow {
		t.Fatalf("at exact task capacity: tasks=%d overflow=%v, want (%d, false)", finalTasks, finalOverflow, maxPendingSessionBindingRestoreReleases)
	}

	// Admitting one more distinct auth release beyond capacity must latch overflow.
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:     "auth-over-cap",
		ReleasedAt: now.Add(2 * time.Second),
	})
	st.mu.Lock()
	overTasks := st.totalReleaseTaskCountLocked()
	overOverflow := st.releaseBacklogOverflow
	st.mu.Unlock()
	if overTasks > maxPendingSessionBindingRestoreReleases || !overOverflow {
		t.Fatalf("beyond task capacity: tasks=%d overflow=%v, want (<=%d, true)", overTasks, overOverflow, maxPendingSessionBindingRestoreReleases)
	}
}

func TestSessionBindingRestore_DrainingRejectsLookupAndBlocksObserveAfterFailedRelease(t *testing.T) {
	host := New()

	firstRelEntered := make(chan struct{})
	allowFirstRel := make(chan struct{})
	var firstRelOnce sync.Once
	var (
		observeCalls atomic.Int32
		lookupCalls  atomic.Int32
	)

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)

	plugin := validTestPlugin("drain-fail-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstRelOnce.Do(func() {
				close(firstRelEntered)
				<-allowFirstRel
			})
			return errors.New("plugin store unavailable during drain")
		},
		eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
			observeCalls.Add(1)
			return nil
		},
		lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
			lookupCalls.Add(1)
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       "auth-stale",
				LastActiveAt: startedAt.Add(-time.Minute),
				ExpiresAt:    now.Add(time.Hour),
			}, nil
		},
	}
	host.RegisterPluginWithPriorityForTest("drain-fail-restorer", 10, plugin)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:drain-fail"},
		ReleasedAt:  now,
	})
	<-firstRelEntered

	// Queue an observe behind the failing release before shutdown starts.
	host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
		Kind:          pluginapi.SessionBindingRestoreEventCommitted,
		BindingKey:    "sbr1:drain-fail",
		SessionKey:    "sbs1:drain-fail",
		Provider:      "claude",
		AuthID:        "auth-a",
		AffinityTTL:   time.Hour,
		ObservedAt:    now.Add(time.Second),
		ExpiresAt:     now.Add(time.Hour),
		HostStartedAt: startedAt,
		Committed:     true,
	}, nil)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		host.ShutdownAllContext(context.Background())
	}()

	for {
		host.mu.Lock()
		draining := host.sessionBindingRestoreDraining
		host.mu.Unlock()
		if draining {
			break
		}
		runtime.Gosched()
	}

	// Lookup while draining must be rejected immediately without invoking the plugin.
	_, handled, _, errLookup := host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
		BindingKey:    "sbr1:drain-fail",
		SessionKey:    "sbs1:drain-fail",
		Provider:      "claude",
		AffinityTTL:   time.Hour,
		HostStartedAt: startedAt,
		Now:           now.Add(2 * time.Second),
		Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-stale", Provider: "claude"}},
	})
	if errLookup != nil || handled || lookupCalls.Load() != 0 {
		t.Fatalf("lookup while draining = (handled=%v, calls=%d, err=%v), want (false, 0, nil)", handled, lookupCalls.Load(), errLookup)
	}

	close(allowFirstRel)
	<-shutdownDone

	if observeCalls.Load() != 0 {
		t.Fatalf("queued observe overtook failed release during drain: calls=%d, want 0", observeCalls.Load())
	}
}

func TestSessionBindingRestore_HeadFlushBarrierAndStrictMonotonicSequence(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	var (
		failRelease     atomic.Bool
		blockNextRel    atomic.Bool
		flushEntered    = make(chan struct{})
		allowFlushDone  = make(chan struct{})
		flushOnce       sync.Once
		observeDone     = make(chan struct{})
		orderMu         sync.Mutex
		eventsLog       []string
		seqLog          []uint64
		lookupEnteredAt int
	)
	failRelease.Store(true)

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)

	plugin := validTestPlugin("barrier-seq-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, ev pluginapi.SessionBindingRestoreReleaseEvent) error {
			if failRelease.Load() {
				return errors.New("temporary failure")
			}
			if blockNextRel.Load() {
				flushOnce.Do(func() {
					close(flushEntered)
					<-allowFlushDone
				})
			}
			orderMu.Lock()
			eventsLog = append(eventsLog, "release")
			seqLog = append(seqLog, ev.Sequence)
			orderMu.Unlock()
			return nil
		},
		eventFn: func(_ context.Context, ev pluginapi.SessionBindingRestoreEvent) error {
			orderMu.Lock()
			eventsLog = append(eventsLog, "observe")
			seqLog = append(seqLog, ev.Sequence)
			orderMu.Unlock()
			select {
			case <-observeDone:
			default:
				close(observeDone)
			}
			return nil
		},
		lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
			orderMu.Lock()
			lookupEnteredAt = len(eventsLog)
			orderMu.Unlock()
			return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, nil
		},
	}
	host.RegisterPluginWithPriorityForTest("barrier-seq-restorer", 10, plugin)

	// 1) Initial release fails transiently -> retained in undeliveredReleases.
	host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:seq-test"},
		ReleasedAt:  now,
	})

	// 2) Plugin recovers, but next release flush will block mid-RPC while an observe triggers it.
	failRelease.Store(false)
	blockNextRel.Store(true)

	host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
		Kind:          pluginapi.SessionBindingRestoreEventCommitted,
		BindingKey:    "sbr1:seq-test",
		SessionKey:    "sbs1:seq-test",
		Provider:      "claude",
		AuthID:        "auth-a",
		AffinityTTL:   time.Hour,
		ObservedAt:    now.Add(time.Second),
		ExpiresAt:     now.Add(time.Hour),
		HostStartedAt: startedAt,
		Committed:     true,
	}, nil)
	<-flushEntered

	// 3) Launch concurrent Lookup while the head-of-queue release flush is mid-RPC:
	// lookup MUST wait until the release finishes (never see a false drained state).
	lookupFinished := make(chan struct{})
	go func() {
		defer close(lookupFinished)
		_, _, _, _ = host.LookupSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreLookupRequest{
			BindingKey:    "sbr1:seq-test",
			SessionKey:    "sbs1:seq-test",
			Provider:      "claude",
			AffinityTTL:   time.Hour,
			HostStartedAt: startedAt,
			Now:           now.Add(2 * time.Second),
			Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-a", Provider: "claude"}},
		})
	}()

	// Give the lookup goroutine a chance to enter ensureSessionBindingRestoreReleasesFlushed.
	runtime.Gosched()
	select {
	case <-lookupFinished:
		t.Fatal("LookupSessionBindingRestore returned before in-flight undelivered release flush finished")
	default:
	}

	close(allowFlushDone)
	<-lookupFinished
	<-observeDone

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(eventsLog) != 2 || eventsLog[0] != "release" || eventsLog[1] != "observe" {
		t.Fatalf("event order = %v, want [release observe]", eventsLog)
	}
	if lookupEnteredAt < 1 {
		t.Fatalf("lookup ran before release completed: lookupEnteredAt=%d", lookupEnteredAt)
	}
	if seqLog[0] == 0 || seqLog[1] <= seqLog[0] {
		t.Fatalf("non-monotonic dispatch Sequence: release=%d observe=%d", seqLog[0], seqLog[1])
	}
}

func TestSessionBindingRestore_ReentrantStillValidDoesNotDeadlock(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	observed := make(chan struct{}, 1)
	plugin := validTestPlugin("reentrant-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
			select {
			case observed <- struct{}{}:
			default:
			}
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("reentrant-restorer", 10, plugin)

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	reentrantStillValid := func() bool {
		// Re-enters h.mu via HasSessionBindingRestorer -> activeRecords.
		return host.HasSessionBindingRestorer()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    "sbr1:reentrant",
			SessionKey:    "sbs1:reentrant",
			Provider:      "claude",
			AuthID:        "auth-a",
			AffinityTTL:   time.Hour,
			ObservedAt:    now,
			ExpiresAt:     now.Add(time.Hour),
			HostStartedAt: now.Add(-time.Minute),
			Committed:     true,
		}, reentrantStillValid)
		host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
			SessionKeys: []string{"sbs1:reentrant-other"},
			ReleasedAt:  now.Add(time.Second),
		})
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("re-entrant stillValid calling Host.HasSessionBindingRestorer deadlocked")
	}
	select {
	case <-observed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected observe event to be delivered")
	}
}

func TestSessionBindingRestore_ProlongedReloadDeliversRelease(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	host.mu.Lock()
	host.sessionBindingRestoreNotifyTimeout = 15 * time.Millisecond
	host.mu.Unlock()

	delivered := make(chan pluginapi.SessionBindingRestoreReleaseEvent, 1)
	plugin := validTestPlugin("slow-reload-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, ev pluginapi.SessionBindingRestoreReleaseEvent) error {
			delivered <- ev
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("slow-reload-restorer", 10, plugin)

	waitEntered := make(chan struct{})
	host.mu.Lock()
	host.schedulerReloadWaitHook = func(_ string) {
		select {
		case <-waitEntered:
		default:
			close(waitEntered)
		}
	}
	host.mu.Unlock()

	host.beginSchedulerReload("slow-reload-restorer")
	now := time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:prolonged-reload"},
		ReleasedAt:  now,
	})
	<-waitEntered

	// Hold the reload open well beyond 2x notifyTimeout to confirm reload waiting uses
	// host lifecycle context rather than aborting after notifyTimeout.
	timer := time.NewTimer(60 * time.Millisecond)
	<-timer.C
	host.finishSchedulerReload("slow-reload-restorer")

	select {
	case ev := <-delivered:
		if len(ev.SessionKeys) != 1 || ev.SessionKeys[0] != "sbs1:prolonged-reload" {
			t.Fatalf("delivered release = %+v, want sbs1:prolonged-reload", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("release was dropped during prolonged reload")
	}
}

func TestSessionBindingRestore_TransientReleaseFailureFailsClosedAndFlushesBeforeLookup(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	var (
		failRelease atomic.Bool
		releaseErrs atomic.Int32
		released    atomic.Bool
		lookupCalls atomic.Int32
		orderMu     sync.Mutex
		orderLog    []string
	)
	failRelease.Store(true)

	now := time.Date(2026, 4, 20, 10, 5, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)

	plugin := validTestPlugin("flaky-release-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		releaseFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreReleaseEvent) error {
			if failRelease.Load() {
				releaseErrs.Add(1)
				return errors.New("transient store unavailable")
			}
			released.Store(true)
			orderMu.Lock()
			orderLog = append(orderLog, "release")
			orderMu.Unlock()
			return nil
		},
		lookupFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
			lookupCalls.Add(1)
			orderMu.Lock()
			orderLog = append(orderLog, "lookup")
			orderMu.Unlock()
			if released.Load() {
				return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, nil
			}
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       "auth-stale",
				LastActiveAt: startedAt.Add(-time.Minute),
				ExpiresAt:    now.Add(time.Hour),
			}, nil
		},
	}
	host.RegisterPluginWithPriorityForTest("flaky-release-restorer", 10, plugin)

	// 1) Release fails transiently across initial retries -> retained in undeliveredReleases.
	host.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:flaky"},
		ReleasedAt:  now,
	})
	if releaseErrs.Load() == 0 {
		t.Fatal("expected release RPC failure attempts")
	}

	// 2) Lookup while release is still failing must fail closed without calling LookupSessionBindingRestore.
	lookupReq := pluginapi.SessionBindingRestoreLookupRequest{
		BindingKey:    "sbr1:flaky",
		SessionKey:    "sbs1:flaky",
		Provider:      "claude",
		AffinityTTL:   time.Hour,
		HostStartedAt: startedAt,
		Now:           now,
		Candidates:    []pluginapi.SchedulerAuthCandidate{{ID: "auth-stale", Provider: "claude"}},
	}
	_, handled1, _, err1 := host.LookupSessionBindingRestore(context.Background(), lookupReq)
	if err1 != nil || handled1 {
		t.Fatalf("lookup while release undelivered = (handled=%v, err=%v), want (false, nil)", handled1, err1)
	}
	if lookupCalls.Load() != 0 {
		t.Fatalf("lookup called despite undelivered release: calls=%d, want 0", lookupCalls.Load())
	}

	// 3) Once plugin recovers, next Lookup flushes undelivered release FIRST, then runs Lookup.
	failRelease.Store(false)
	_, handled2, _, err2 := host.LookupSessionBindingRestore(context.Background(), lookupReq)
	if err2 != nil || handled2 {
		t.Fatalf("lookup after release recovery = (handled=%v, err=%v), want (false, nil)", handled2, err2)
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	if len(orderLog) != 2 || orderLog[0] != "release" || orderLog[1] != "lookup" {
		t.Fatalf("causal flush order = %v, want [release lookup]", orderLog)
	}
}

func TestSessionBindingRestore_ShutdownDrainsConcurrentReleaseAtomically(t *testing.T) {
	host := New()

	firstEntered := make(chan struct{})
	allowFirst := make(chan struct{})
	var firstOnce sync.Once
	var deliveredSecond atomic.Bool
	var observeDuringDrain atomic.Int32

	plugin := validTestPlugin("atomic-drain-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{
		eventFn: func(_ context.Context, _ pluginapi.SessionBindingRestoreEvent) error {
			observeDuringDrain.Add(1)
			return nil
		},
		releaseFn: func(_ context.Context, ev pluginapi.SessionBindingRestoreReleaseEvent) error {
			firstOnce.Do(func() {
				close(firstEntered)
				<-allowFirst
			})
			for _, sk := range ev.SessionKeys {
				if sk == "sbs1:second-concurrent" {
					deliveredSecond.Store(true)
				}
			}
			return nil
		},
	}
	host.RegisterPluginWithPriorityForTest("atomic-drain-restorer", 10, plugin)

	now := time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:first-blocking"},
		ReleasedAt:  now,
	})
	<-firstEntered

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		host.ShutdownAllContext(context.Background())
	}()

	// Wait until ShutdownAllContext has set sessionBindingRestoreDraining under h.mu.
	for {
		host.mu.Lock()
		draining := host.sessionBindingRestoreDraining
		host.mu.Unlock()
		if draining {
			break
		}
		runtime.Gosched()
	}

	// Enqueue an observe (must be rejected while draining) and a second release (must be drained).
	host.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
		Kind:          pluginapi.SessionBindingRestoreEventCommitted,
		BindingKey:    "sbr1:rejected-observe",
		SessionKey:    "sbs1:rejected-observe",
		Provider:      "claude",
		AuthID:        "auth-a",
		AffinityTTL:   time.Hour,
		ObservedAt:    now,
		ExpiresAt:     now.Add(time.Hour),
		HostStartedAt: now.Add(-time.Minute),
		Committed:     true,
	}, nil)
	host.ReleaseSessionBindingRestore(canceledCtx, pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: []string{"sbs1:second-concurrent"},
		ReleasedAt:  now.Add(time.Second),
	})

	close(allowFirst)
	<-shutdownDone

	if !deliveredSecond.Load() {
		t.Fatal("second release enqueued during shutdown drain was not delivered before ShutdownAllContext completed")
	}
	if observeDuringDrain.Load() != 0 {
		t.Fatalf("observe enqueued during shutdown drain was delivered: calls=%d, want 0", observeDuringDrain.Load())
	}
}

func TestSessionBindingRestore_RollbackReplacementPreservesConfigGeneration(t *testing.T) {
	host := New()
	t.Cleanup(func() { host.ShutdownAll() })

	plugin := validTestPlugin("rollback-restorer")
	plugin.SchemaVersion = pluginabi.SchemaVersionSessionBindingRestore
	plugin.Capabilities.SessionBindingRestorer = &sessionBindingRestorerStub{}
	host.RegisterPluginWithPriorityForTest("rollback-restorer", 10, plugin)

	host.mu.Lock()
	lp := host.loaded["rollback-restorer"]
	if lp == nil {
		host.mu.Unlock()
		t.Fatal("expected loaded plugin entry")
	}
	lp.configGeneration = 7
	host.mu.Unlock()

	rec, _, ok := host.rollbackReplacement(lp, runtimeItemConfig{
		ID:       lp.id,
		Priority: 10,
	})
	if !ok {
		t.Fatal("rollbackReplacement() returned ok=false, want true")
	}
	if rec.configGeneration != 7 {
		t.Fatalf("rollbackReplacement capabilityRecord.configGeneration = %d, want 7", rec.configGeneration)
	}
	if !host.sessionBindingRestorerRecordCurrent(rec) {
		t.Fatal("sessionBindingRestorerRecordCurrent() = false after rollbackReplacement, want true")
	}
}
