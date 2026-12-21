package auth

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type persistedRestoreRecord struct {
	authID           string
	sessionKey       string
	aliasSessionKeys []string
	provider         string
	model            string
	crossAccount     bool
	lastActiveAt     time.Time
	expiresAt        time.Time
}

type fakePersistedBindingStore struct {
	mu      sync.Mutex
	records map[string]persistedRestoreRecord
}

func newFakePersistedBindingStore() *fakePersistedBindingStore {
	return &fakePersistedBindingStore{records: make(map[string]persistedRestoreRecord)}
}

func (s *fakePersistedBindingStore) upsert(event pluginapi.SessionBindingRestoreEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[event.BindingKey] = persistedRestoreRecord{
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

func (s *fakePersistedBindingStore) lookup(key string) (persistedRestoreRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	return rec, ok
}

func (s *fakePersistedBindingStore) release(event pluginapi.SessionBindingRestoreReleaseEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bindingSet := make(map[string]struct{}, len(event.BindingKeys))
	for _, bk := range event.BindingKeys {
		bindingSet[bk] = struct{}{}
	}
	sessionSet := make(map[string]struct{}, len(event.SessionKeys))
	for _, sk := range event.SessionKeys {
		sessionSet[sk] = struct{}{}
	}
	excludeModelSet := make(map[string]struct{}, len(event.ExcludeModels))
	for _, m := range event.ExcludeModels {
		excludeModelSet[m] = struct{}{}
	}
	for k, rec := range s.records {
		if event.AuthID != "" && rec.authID == event.AuthID {
			if _, protected := excludeModelSet[rec.model]; !protected {
				delete(s.records, k)
			}
			continue
		}
		if _, match := bindingSet[k]; match {
			delete(s.records, k)
			continue
		}
		if _, match := sessionSet[rec.sessionKey]; match {
			delete(s.records, k)
			continue
		}
		for _, aliasKey := range rec.aliasSessionKeys {
			if _, match := sessionSet[aliasKey]; match {
				delete(s.records, k)
				break
			}
		}
	}
}

func (s *fakePersistedBindingStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

type fakeAdvisorAndRestorerPlugin struct {
	store             *fakePersistedBindingStore
	advisorPreferred  string
	advisorEnabled    bool
	restorerEnabled   bool
	fullScheduler     bool
	fullSchedulerAuth string

	mu                sync.Mutex
	advisorCalls      int
	advisorOutcomes   []string
	lookupCalls       int
	committedEvents   []pluginapi.SessionBindingRestoreEvent
	restoredEvents    []pluginapi.SessionBindingRestoreEvent
	releaseEvents     []pluginapi.SessionBindingRestoreReleaseEvent
	lookupHook        func(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error)
	confirmHook       func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool)
	overrideExpiresAt *time.Time
}

func (f *fakeAdvisorAndRestorerPlugin) HasScheduler() bool { return f.fullScheduler }

func (f *fakeAdvisorAndRestorerPlugin) PickAuth(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if !f.fullScheduler {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: f.fullSchedulerAuth}, true, nil
}

var (
	_ PluginScheduler                    = (*fakeAdvisorAndRestorerPlugin)(nil)
	_ PluginSessionBindingAdvisor        = (*fakeAdvisorAndRestorerPlugin)(nil)
	_ PluginSessionBindingOutcomeAdvisor = (*fakeAdvisorAndRestorerPlugin)(nil)
	_ PluginSessionBindingRestorer       = (*fakeAdvisorAndRestorerPlugin)(nil)
)

func (f *fakeAdvisorAndRestorerPlugin) HasSessionBindingAdvisor() bool {
	return f.advisorEnabled && !f.fullScheduler
}

func (f *fakeAdvisorAndRestorerPlugin) AdviseSessionBinding(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	resp, handled, _, err := f.AdviseSessionBindingWithOutcome(ctx, req)
	return resp, handled, err
}

func (f *fakeAdvisorAndRestorerPlugin) AdviseSessionBindingWithOutcome(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
	if !f.HasSessionBindingAdvisor() {
		return pluginapi.SchedulerPickResponse{}, false, nil, nil
	}
	f.mu.Lock()
	f.advisorCalls++
	preferred := f.advisorPreferred
	f.mu.Unlock()
	report := func(result string, _ string) {
		f.mu.Lock()
		f.advisorOutcomes = append(f.advisorOutcomes, result)
		f.mu.Unlock()
	}
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: preferred}, true, report, nil
}

func (f *fakeAdvisorAndRestorerPlugin) HasSessionBindingRestorer() bool {
	return f.restorerEnabled && !f.fullScheduler
}

func (f *fakeAdvisorAndRestorerPlugin) LookupSessionBindingRestore(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, func(time.Time, time.Time, bool, func() bool), error) {
	f.mu.Lock()
	f.lookupCalls++
	hook := f.lookupHook
	confirmHook := f.confirmHook
	overrideExp := f.overrideExpiresAt
	f.mu.Unlock()

	makeConfirm := func(authID string) func(time.Time, time.Time, bool, func() bool) {
		var confirmOnce sync.Once
		return func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool) {
			confirmOnce.Do(func() {
				if confirmHook != nil {
					confirmHook(observedAt, expiresAt, crossAccount, stillValid)
				}
				if stillValid != nil && !stillValid() {
					return
				}
				evt := pluginapi.SessionBindingRestoreEvent{
					Kind:             pluginapi.SessionBindingRestoreEventRestored,
					BindingKey:       req.BindingKey,
					SessionKey:       req.SessionKey,
					AliasSessionKeys: append([]string(nil), req.AliasSessionKeys...),
					Provider:         req.Provider,
					Model:            req.Model,
					AuthID:           authID,
					AffinityTTL:      req.AffinityTTL,
					ObservedAt:       observedAt,
					ExpiresAt:        expiresAt,
					HostStartedAt:    req.HostStartedAt,
					CrossAccount:     crossAccount,
					Committed:        true,
				}
				f.store.upsert(evt)
				f.mu.Lock()
				f.restoredEvents = append(f.restoredEvents, evt)
				f.mu.Unlock()
			})
		}
	}

	if hook != nil {
		resp, handled, errHook := hook(ctx, req)
		if errHook != nil || !handled || !resp.Handled {
			return resp, handled, nil, errHook
		}
		return resp, true, makeConfirm(resp.AuthID), nil
	}

	rec, ok := f.store.lookup(req.BindingKey)
	if !ok {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}
	exp := rec.expiresAt
	if overrideExp != nil {
		exp = *overrideExp
	}
	resp := pluginapi.SessionBindingRestoreLookupResponse{
		Handled:      true,
		AuthID:       rec.authID,
		LastActiveAt: rec.lastActiveAt,
		ExpiresAt:    exp,
		CrossAccount: rec.crossAccount,
	}
	return resp, true, makeConfirm(rec.authID), nil
}

func (f *fakeAdvisorAndRestorerPlugin) ObserveSessionBindingCommitted(event pluginapi.SessionBindingRestoreEvent, stillValid func() bool) {
	if stillValid != nil && !stillValid() {
		return
	}
	f.store.upsert(event)
	f.mu.Lock()
	f.committedEvents = append(f.committedEvents, event)
	f.mu.Unlock()
}

func (f *fakeAdvisorAndRestorerPlugin) ReleaseSessionBindingRestore(_ context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) {
	f.store.release(event)
	f.mu.Lock()
	f.releaseEvents = append(f.releaseEvents, event)
	f.mu.Unlock()
}

func (f *fakeAdvisorAndRestorerPlugin) stats() (advisorCalls int, advisorOutcomes []string, lookupCalls int, committed int, restored int, releases int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	outcomesCopy := append([]string(nil), f.advisorOutcomes...)
	return f.advisorCalls, outcomesCopy, f.lookupCalls, len(f.committedEvents), len(f.restoredEvents), len(f.releaseEvents)
}

func newRestoreTestAuth(id string) *Auth {
	return &Auth{
		ID:       id,
		Provider: "claude",
		Status:   StatusActive,
	}
}

func newExplicitSessionOpts(sessionID string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		Headers:  http.Header{"X-Session-Id": []string{sessionID}},
		Metadata: map[string]any{},
	}
}

func newRestoreTestManager(t *testing.T, ttl time.Duration, rebindOn string, nowFunc func() time.Time, startedAt time.Time, plugin PluginScheduler, authIDs ...string) (*Manager, *SessionAffinitySelector) {
	t.Helper()
	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      ttl,
		Fallback: &FillFirstSelector{},
		RebindOn: rebindOn,
	})
	if nowFunc != nil {
		sel.setNowFuncForTest(nowFunc, startedAt)
	}
	t.Cleanup(sel.Stop)
	mgr := NewManager(nil, sel, nil)
	mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
	if plugin != nil {
		mgr.SetPluginScheduler(plugin)
	}
	for _, id := range authIDs {
		if _, errReg := mgr.Register(context.Background(), newRestoreTestAuth(id)); errReg != nil {
			t.Fatalf("Register(%s) error = %v", id, errReg)
		}
		registerTestAdvisorModel(t, id, "claude", "claude-sonnet-4-5")
	}
	return mgr, sel
}

type restoreTestClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newRestoreTestClock(start time.Time) *restoreTestClock {
	return &restoreTestClock{cur: start}
}

func (c *restoreTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *restoreTestClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
	return c.cur
}

func TestSessionBindingRestore_Issue9130_RestartRestoresReturningChatOnce(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-b",
		advisorEnabled:   true,
		restorerEnabled:  true,
	}
	mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

	// Pre-restart: new explicit chat binds to auth-b via advisor and commits on success.
	opts1 := newExplicitSessionOpts("returning-chat-1")
	auth1, _, errPick1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
	if errPick1 != nil {
		t.Fatalf("pre-restart pick error = %v", errPick1)
	}
	if auth1.ID != "auth-b" {
		t.Fatalf("pre-restart auth = %q, want auth-b", auth1.ID)
	}
	mgr1.MarkResult(context.Background(), Result{
		AuthID:   auth1.ID,
		Provider: "claude",
		Model:    "claude-sonnet-4-5",
		Options:  opts1,
		Success:  true,
	})
	if store.count() != 1 {
		t.Fatalf("persisted binding count after pre-restart success = %d, want 1", store.count())
	}

	// Simulate proxy restart 2 minutes later: fresh in-memory cache, advisor now prefers auth-a.
	clock.Advance(2 * time.Minute)
	plugin2 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-a",
		advisorEnabled:   true,
		restorerEnabled:  true,
	}
	mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

	// Returning explicit chat restores to auth-b without consulting advisor or recording advisor outcome.
	clock.Advance(30 * time.Second)
	opts2 := newExplicitSessionOpts("returning-chat-1")
	auth2, _, errPick2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts2, nil)
	if errPick2 != nil {
		t.Fatalf("post-restart returning pick error = %v", errPick2)
	}
	if auth2.ID != "auth-b" {
		t.Fatalf("post-restart returning auth = %q, want auth-b", auth2.ID)
	}
	if _, hasSelectionID := opts2.Metadata[cliproxyexecutor.SelectionIDMetadataKey]; hasSelectionID {
		t.Fatalf("restored pick unexpectedly attached advisor selection ID metadata: %+v", opts2.Metadata)
	}

	advCalls, advOutcomes, lookups, _, restored, _ := plugin2.stats()
	if advCalls != 0 {
		t.Fatalf("advisor calls for restored chat = %d, want 0", advCalls)
	}
	if len(advOutcomes) != 0 {
		t.Fatalf("advisor outcomes for restored chat = %v, want empty", advOutcomes)
	}
	if lookups != 1 {
		t.Fatalf("restore lookup calls = %d, want 1", lookups)
	}
	if restored != 1 {
		t.Fatalf("confirmed restore notifications = %d, want 1", restored)
	}

	// Subsequent warm hit stays on auth-b with no additional restore lookup or advisor outcome.
	clock.Advance(10 * time.Second)
	opts3 := newExplicitSessionOpts("returning-chat-1")
	auth3, _, errPick3 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts3, nil)
	if errPick3 != nil {
		t.Fatalf("warm hit pick error = %v", errPick3)
	}
	if auth3.ID != "auth-b" {
		t.Fatalf("warm hit auth = %q, want auth-b", auth3.ID)
	}
	advCalls, advOutcomes, lookups, _, restored, _ = plugin2.stats()
	if advCalls != 0 || len(advOutcomes) != 0 || lookups != 1 || restored != 1 {
		t.Fatalf("after warm hit: advCalls=%d advOutcomes=%v lookups=%d restored=%d, want 0/[]/1/1", advCalls, advOutcomes, lookups, restored)
	}

	// Brand-new chat after restart falls through to advisor and picks auth-a with one applied outcome.
	optsNew := newExplicitSessionOpts("brand-new-chat-2")
	authNew, _, errPickNew := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsNew, nil)
	if errPickNew != nil {
		t.Fatalf("new chat pick error = %v", errPickNew)
	}
	if authNew.ID != "auth-a" {
		t.Fatalf("new chat auth = %q, want auth-a", authNew.ID)
	}
	advCalls, advOutcomes, lookups, _, restored, _ = plugin2.stats()
	if advCalls != 1 || len(advOutcomes) != 1 || advOutcomes[0] != pluginapi.SessionBindingOutcomeApplied {
		t.Fatalf("new chat advisor state: calls=%d outcomes=%v, want 1/[applied]", advCalls, advOutcomes)
	}
	if lookups != 2 || restored != 1 {
		t.Fatalf("after new chat: lookups=%d restored=%d, want 2/1", lookups, restored)
	}
}

func TestSessionBindingRestore_Issue9130_OpaqueKeyScopingAndNoRawLeak(t *testing.T) {
	rawSession := "super-secret-session-uuid-9130"
	rawCaller := "sk-live-secret-caller-token"

	k1 := ExplicitSessionBindingKey(rawCaller, "claude", "claude-sonnet-4-5", rawSession)
	k1Again := ExplicitSessionBindingKey(rawCaller, "claude", "claude-sonnet-4-5", rawSession)
	if k1 == "" || k1 != k1Again {
		t.Fatalf("ExplicitSessionBindingKey not deterministic: %q vs %q", k1, k1Again)
	}
	if strings.Contains(k1, rawSession) || strings.Contains(k1, rawCaller) {
		t.Fatalf("binding key leaked raw identity: %q", k1)
	}
	sk := ExplicitSessionKey(rawSession)
	if sk == "" || strings.Contains(sk, rawSession) {
		t.Fatalf("session key empty or leaked raw session: %q", sk)
	}

	// Changing any scoping dimension must yield a distinct key.
	diffCaller := ExplicitSessionBindingKey("other-caller", "claude", "claude-sonnet-4-5", rawSession)
	diffProvider := ExplicitSessionBindingKey(rawCaller, "codex", "claude-sonnet-4-5", rawSession)
	diffModel := ExplicitSessionBindingKey(rawCaller, "claude", "claude-opus-4-1", rawSession)
	diffSession := ExplicitSessionBindingKey(rawCaller, "claude", "claude-sonnet-4-5", "other-session")
	for name, other := range map[string]string{
		"caller":   diffCaller,
		"provider": diffProvider,
		"model":    diffModel,
		"session":  diffSession,
	} {
		if other == k1 {
			t.Fatalf("binding key collision when %s differs: %q", name, other)
		}
	}

	// Length-prefixed encoding must prevent delimiter-boundary collisions.
	boundaryA := ExplicitSessionBindingKey("a:b", "c", "m", "s")
	boundaryB := ExplicitSessionBindingKey("a", "b:c", "m", "s")
	if boundaryA == boundaryB {
		t.Fatalf("delimiter collision between %q and %q", boundaryA, boundaryB)
	}

	// ExplicitSessionReleaseKeys expands canonical prefixes so raw-ID invalidation matches prefixed keys.
	releaseKeys := ExplicitSessionReleaseKeys("chat-42")
	wantHeaderKey := ExplicitSessionKey("header:chat-42")
	foundHeaderKey := false
	for _, rk := range releaseKeys {
		if strings.Contains(rk, "chat-42") {
			t.Fatalf("release key leaked raw session ID: %q", rk)
		}
		if rk == wantHeaderKey {
			foundHeaderKey = true
		}
	}
	if !foundHeaderKey {
		t.Fatalf("ExplicitSessionReleaseKeys(chat-42) did not include header-prefixed key %q: %v", wantHeaderKey, releaseKeys)
	}
}

func TestSessionBindingRestore_Issue9130_OneOffFallbackPreservesSavedAssignment(t *testing.T) {
	clock := newRestoreTestClock(time.Now().UTC().Truncate(time.Second))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-b",
		advisorEnabled:   true,
		restorerEnabled:  true,
	}
	mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnQuota, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

	// Commit explicit session to auth-b.
	opts1 := newExplicitSessionOpts("chat-oneoff")
	auth1, _, errPick1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
	if errPick1 != nil || auth1.ID != "auth-b" {
		t.Fatalf("initial pick = (%v, %v), want auth-b", auth1, errPick1)
	}
	mgr1.MarkResult(context.Background(), Result{
		AuthID:   "auth-b",
		Provider: "claude",
		Model:    "claude-sonnet-4-5",
		Options:  opts1,
		Success:  true,
	})

	// Put auth-b in transient non-quota cooldown so rebind-on: quota preserves the binding and fails over once to auth-a.
	clock.Advance(time.Minute)
	mgr1.mu.Lock()
	if b := mgr1.auths["auth-b"]; b != nil {
		b.ModelStates = map[string]*ModelState{
			"claude-sonnet-4-5": {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: clock.Now().Add(10 * time.Minute),
			},
		}
	}
	mgr1.mu.Unlock()

	optsFallback := newExplicitSessionOpts("chat-oneoff")
	authFallback, _, errFallback := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsFallback, nil)
	if errFallback != nil || authFallback.ID != "auth-a" {
		t.Fatalf("one-off fallback pick = (%v, %v), want auth-a", authFallback, errFallback)
	}
	// One-off fallback succeeds on auth-a; this MUST NOT overwrite persisted auth-b.
	mgr1.MarkResult(context.Background(), Result{
		AuthID:   "auth-a",
		Provider: "claude",
		Model:    "claude-sonnet-4-5",
		Options:  optsFallback,
		Success:  true,
	})

	_, _, _, committedCount, _, _ := plugin1.stats()
	if committedCount != 1 {
		t.Fatalf("committed event count = %d, want 1 (one-off fallback must not emit committed)", committedCount)
	}

	// Restart proxy with auth-b healthy again; returning chat MUST restore to auth-b.
	clock.Advance(2 * time.Minute)
	plugin2 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-a",
		advisorEnabled:   true,
		restorerEnabled:  true,
	}
	mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnQuota, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")
	authRestored, _, errRestored := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-oneoff"), nil)
	if errRestored != nil || authRestored.ID != "auth-b" {
		t.Fatalf("post-restart pick after one-off fallback = (%v, %v), want auth-b", authRestored, errRestored)
	}
}

func TestSessionBindingRestore_Issue9130_ExpiryAndRestoreWindow(t *testing.T) {
	t.Run("expired by shorter host TTL after restart is rejected", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-short-ttl")
		auth1, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil || auth1.ID != "auth-b" {
			t.Fatalf("pre-restart pick = (%v, %v), want auth-b", auth1, err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		// Advance 20 minutes and restart with a shorter 15m TTL (even though plugin's stored ExpiresAt is +60m).
		clock.Advance(20 * time.Minute)
		plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr2, _ := newRestoreTestManager(t, 15*time.Minute, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		auth2, _, err2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-short-ttl"), nil)
		if err2 != nil || auth2.ID != "auth-a" {
			t.Fatalf("expired under shorter host TTL pick = (%v, %v), want auth-a", auth2, err2)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("restored count = %d, want 0", restored)
		}
	})

	t.Run("expired by plugin ExpiresAt is rejected", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-plugin-exp")
		auth1, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil || auth1.ID != "auth-b" {
			t.Fatalf("pre-restart pick = (%v, %v), want auth-b", auth1, err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(5 * time.Minute)
		pastExpiry := clock.Now().Add(-time.Second)
		plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true, overrideExpiresAt: &pastExpiry}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		auth2, _, err2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-plugin-exp"), nil)
		if err2 != nil || auth2.ID != "auth-a" {
			t.Fatalf("expired by plugin ExpiresAt pick = (%v, %v), want auth-a", auth2, err2)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("restored count = %d, want 0", restored)
		}
	})

	t.Run("restore window closes naturally after host uptime reaches TTL", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, 30*time.Minute, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-window")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr2, _ := newRestoreTestManager(t, 30*time.Minute, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		// Advance clock past host TTL so the restart restore window has closed completely.
		clock.Advance(30 * time.Minute)
		auth2, _, err2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-window"), nil)
		if err2 != nil || auth2.ID != "auth-a" {
			t.Fatalf("post-window pick = (%v, %v), want auth-a", auth2, err2)
		}
		_, _, lookups, _, restored, _ := plugin2.stats()
		if lookups != 0 || restored != 0 {
			t.Fatalf("post-window lookups=%d restored=%d, want 0/0", lookups, restored)
		}
	})
}

func TestSessionBindingRestore_Issue9130_AccountRemovalAndInFlightCooldownRecheck(t *testing.T) {
	t.Run("removed account after restart is rejected", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-removed-auth")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		// Restart without auth-b registered.
		clock.Advance(time.Minute)
		plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a")

		auth2, _, err2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-removed-auth"), nil)
		if err2 != nil || auth2.ID != "auth-a" {
			t.Fatalf("pick with removed auth-b = (%v, %v), want auth-a", auth2, err2)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("restored count = %d, want 0", restored)
		}
	})

	t.Run("account becoming disabled or cooled down during lookup is rejected on recheck", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-inflight-cooldown")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		var mgr2 *Manager
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}
		mgr2, _ = newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		var (
			pickedAuth *Auth
			pickErr    error
			wg         sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			pickedAuth, _, pickErr = mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-inflight-cooldown"), nil)
		}()

		<-enteredLookup
		// Mark auth-b as quota-cooled down in-flight during lookup (without calling Unregister).
		mgr2.mu.Lock()
		if b := mgr2.auths["auth-b"]; b != nil {
			b.ModelStates = map[string]*ModelState{
				"claude-sonnet-4-5": {
					Status:         StatusActive,
					Unavailable:    true,
					NextRetryAfter: clock.Now().Add(10 * time.Minute),
				},
			}
		}
		mgr2.mu.Unlock()
		close(releaseLookup)
		wg.Wait()

		if pickErr != nil || pickedAuth == nil || pickedAuth.ID != "auth-a" {
			t.Fatalf("pick after in-flight cooldown = (%v, %v), want auth-a", pickedAuth, pickErr)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("restored count = %d, want 0", restored)
		}
	})

	t.Run("unregister auth emits release and clears persisted records", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-unregister")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})
		if store.count() != 1 {
			t.Fatalf("store.count() = %d, want 1", store.count())
		}

		mgr1.Remove(context.Background(), "auth-b")
		if store.count() != 0 {
			t.Fatalf("store.count() after Unregister(auth-b) = %d, want 0", store.count())
		}
	})
}

func TestSessionBindingRestore_Issue9130_Exclusions(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()

	t.Run("count_tokens and pinned requests skip restore and committed learning", func(t *testing.T) {
		plugin := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")

		// count_tokens request
		ctOpts := newExplicitSessionOpts("chat-count-tokens")
		ctOpts.Metadata[countTokensOperationMetadataKey] = true
		authCT, _, errCT := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", ctOpts, nil)
		if errCT != nil || authCT == nil {
			t.Fatalf("count_tokens pick = (%v, %v)", authCT, errCT)
		}
		mgr.MarkResult(context.Background(), Result{AuthID: authCT.ID, Provider: "claude", Model: "claude-sonnet-4-5", Options: ctOpts, Success: true})

		// pinned request
		pinOpts := newExplicitSessionOpts("chat-pinned")
		pinOpts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "auth-a"
		authPin, _, errPin := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", pinOpts, nil)
		if errPin != nil || authPin.ID != "auth-a" {
			t.Fatalf("pinned pick = (%v, %v), want auth-a", authPin, errPin)
		}
		mgr.MarkResult(context.Background(), Result{AuthID: "auth-a", Provider: "claude", Model: "claude-sonnet-4-5", Options: pinOpts, Success: true})

		_, _, lookups, committed, restored, _ := plugin.stats()
		if lookups != 0 || committed != 0 || restored != 0 {
			t.Fatalf("count_tokens/pinned stats: lookups=%d committed=%d restored=%d, want 0/0/0", lookups, committed, restored)
		}
	})

	t.Run("implicit non-explicit session skips restore and committed learning", func(t *testing.T) {
		plugin := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")

		implicitOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello implicit prefix"}]}`),
			Metadata:        map[string]any{},
		}
		authImp, _, errImp := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", implicitOpts, nil)
		if errImp != nil || authImp == nil {
			t.Fatalf("implicit pick = (%v, %v)", authImp, errImp)
		}
		mgr.MarkResult(context.Background(), Result{AuthID: authImp.ID, Provider: "claude", Model: "claude-sonnet-4-5", Options: implicitOpts, Success: true})

		_, _, lookups, committed, restored, _ := plugin.stats()
		if lookups != 0 || committed != 0 || restored != 0 {
			t.Fatalf("implicit session stats: lookups=%d committed=%d restored=%d, want 0/0/0", lookups, committed, restored)
		}
	})

	t.Run("full custom scheduler skips native restorer", func(t *testing.T) {
		plugin := &fakeAdvisorAndRestorerPlugin{
			store:             store,
			advisorEnabled:    true,
			restorerEnabled:   true,
			fullScheduler:     true,
			fullSchedulerAuth: "auth-a",
		}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")
		authPicked, _, errPick := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-full-sched"), nil)
		if errPick != nil || authPicked.ID != "auth-a" {
			t.Fatalf("full scheduler pick = (%v, %v), want auth-a", authPicked, errPick)
		}
		_, _, lookups, committed, restored, _ := plugin.stats()
		if lookups != 0 || committed != 0 || restored != 0 {
			t.Fatalf("full scheduler stats: lookups=%d committed=%d restored=%d, want 0/0/0", lookups, committed, restored)
		}
	})
}

func TestSessionBindingRestore_Issue9130_CancellationAndAbstention(t *testing.T) {
	t.Run("parent request cancellation stops immediately without fallback", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		ctx, cancel := context.WithCancel(context.Background())

		plugin := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(callCtx context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				cancel()
				<-callCtx.Done()
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, callCtx.Err()
			},
		}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")

		auth, _, errPick := mgr.pickNext(ctx, "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-cancel"), nil)
		if !errors.Is(errPick, context.Canceled) {
			t.Fatalf("pick error = %v, want context.Canceled", errPick)
		}
		if auth != nil {
			t.Fatalf("pick auth = %v, want nil on cancellation", auth)
		}
		advCalls, _, _, _, restored, releases := plugin.stats()
		if advCalls != 0 || restored != 0 || releases != 0 {
			t.Fatalf("after cancel: advCalls=%d restored=%d releases=%d, want 0/0/0", advCalls, restored, releases)
		}
	})

	t.Run("lookup error or abstention falls back to normal selection without release", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, errors.New("temporary lookup failure")
			},
		}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")

		auth, _, errPick := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-err"), nil)
		if errPick != nil || auth.ID != "auth-a" {
			t.Fatalf("fallback pick = (%v, %v), want auth-a", auth, errPick)
		}
		advCalls, _, _, _, restored, releases := plugin.stats()
		if advCalls != 1 || restored != 0 || releases != 0 {
			t.Fatalf("after lookup error: advCalls=%d restored=%d releases=%d, want 1/0/0", advCalls, restored, releases)
		}
	})
}

func TestSessionBindingRestore_Issue9130_ConcurrentFirstRequestsAndLiveBindingWins(t *testing.T) {
	t.Run("concurrent first requests restore once with zero duplicate confirmations", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-concurrent-restore")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		var arrived atomic.Int32
		bothEntered := make(chan struct{})
		releaseBoth := make(chan struct{})
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				if arrived.Add(1) == 2 {
					close(bothEntered)
				}
				<-releaseBoth
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		var (
			wg      sync.WaitGroup
			results [2]string
			errs    [2]error
		)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				a, _, errP := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-concurrent-restore"), nil)
				errs[idx] = errP
				if a != nil {
					results[idx] = a.ID
				}
			}(i)
		}
		<-bothEntered
		close(releaseBoth)
		wg.Wait()

		for i := range 2 {
			if errs[i] != nil || results[i] != "auth-b" {
				t.Fatalf("concurrent request %d = (%q, %v), want auth-b", i, results[i], errs[i])
			}
		}
		advCalls, advOutcomes, _, _, restored, _ := plugin2.stats()
		if advCalls != 0 || len(advOutcomes) != 0 || restored != 1 {
			t.Fatalf("concurrent restore stats: advCalls=%d advOutcomes=%v restored=%d, want 0/[]/1", advCalls, advOutcomes, restored)
		}
	})

	t.Run("live concurrent binding wins over late restore lookup", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-live-wins")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		var callNum atomic.Int32
		slowEntered := make(chan struct{})
		releaseSlow := make(chan struct{})
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				n := callNum.Add(1)
				if n == 1 {
					rec, _ := store.lookup(req.BindingKey)
					close(slowEntered)
					<-releaseSlow
					return pluginapi.SessionBindingRestoreLookupResponse{
						Handled:      true,
						AuthID:       rec.authID,
						LastActiveAt: rec.lastActiveAt,
						ExpiresAt:    rec.expiresAt,
					}, true, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, false, nil
			},
		}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		var (
			slowAuth *Auth
			slowErr  error
			wg       sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			slowAuth, _, slowErr = mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-live-wins"), nil)
		}()

		<-slowEntered
		fastAuth, _, fastErr := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-live-wins"), nil)
		if fastErr != nil || fastAuth.ID != "auth-a" {
			t.Fatalf("fast live binding pick = (%v, %v), want auth-a", fastAuth, fastErr)
		}

		close(releaseSlow)
		wg.Wait()

		if slowErr != nil || slowAuth == nil || slowAuth.ID != "auth-a" {
			t.Fatalf("late restore pick = (%v, %v), want adopted live auth-a", slowAuth, slowErr)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("confirmed restores = %d, want 0 when live binding wins", restored)
		}
	})
}

func TestSessionBindingRestore_Issue9130_ReleaseDuringLookupAndSecondRestart(t *testing.T) {
	t.Run("explicit release during lookup prevents resurrection now and across second restart", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-release-race")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})
		if store.count() != 1 {
			t.Fatalf("persisted store count = %d, want 1", store.count())
		}

		// Restart #1: returning request enters lookup and pauses after reading persisted auth-b.
		clock.Advance(time.Minute)
		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

		var (
			picked2 *Auth
			err2    error
			opts2   = newExplicitSessionOpts("chat-release-race")
			wg      sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked2, _, err2 = mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts2, nil)
		}()

		<-enteredLookup
		invRes := mgr2.InvalidateSessionAffinity("chat-release-race")
		if !invRes.Active {
			t.Fatalf("InvalidateSessionAffinity returned Active=false")
		}
		if store.count() != 0 {
			t.Fatalf("persisted store count after InvalidateSessionAffinity = %d, want 0", store.count())
		}
		close(releaseLookup)
		wg.Wait()

		if err2 != nil || picked2 == nil || picked2.ID != "auth-a" {
			t.Fatalf("pick after release during lookup = (%v, %v), want auth-a", picked2, err2)
		}
		mgr2.MarkResult(context.Background(), Result{AuthID: picked2.ID, Provider: "claude", Model: "claude-sonnet-4-5", Options: opts2, Success: true})

		_, _, _, committed2, restored2, releases2 := plugin2.stats()
		if restored2 != 0 || committed2 != 0 || releases2 != 1 {
			t.Fatalf("restart #1 stats: restored=%d committed=%d releases=%d, want 0/0/1", restored2, committed2, releases2)
		}
		if store.count() != 0 {
			t.Fatalf("persisted store count after pre-release completion = %d, want 0", store.count())
		}

		// Restart #2: returning session must NOT resurrect auth-b.
		clock.Advance(time.Minute)
		plugin3 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr3, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin3, "auth-a", "auth-b")

		picked3, _, err3 := mgr3.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-release-race"), nil)
		if err3 != nil || picked3.ID != "auth-a" {
			t.Fatalf("restart #2 pick = (%v, %v), want auth-a", picked3, err3)
		}
		_, _, _, _, restored3, _ := plugin3.stats()
		if restored3 != 0 {
			t.Fatalf("restart #2 restored = %d, want 0", restored3)
		}
	})

	t.Run("explicit release while memory cache is empty clears persisted record before restart", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-empty-cache-release")
		_, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		// Restart #1: immediately invalidate while in-memory cache is empty.
		clock.Advance(time.Minute)
		plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")
		mgr2.InvalidateSessionAffinity("chat-empty-cache-release")
		if store.count() != 0 {
			t.Fatalf("store.count() after empty-cache invalidation = %d, want 0", store.count())
		}

		// Restart #2: must not resurrect auth-b.
		clock.Advance(time.Minute)
		plugin3 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
		mgr3, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin3, "auth-a", "auth-b")
		picked3, _, err3 := mgr3.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-empty-cache-release"), nil)
		if err3 != nil || picked3.ID != "auth-a" {
			t.Fatalf("restart #2 pick after empty-cache invalidation = (%v, %v), want auth-a", picked3, err3)
		}
	})
}

func TestSessionBindingRestore_Issue9130_PluginReloadDoesNotStartNewRestorePeriod(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	pluginA := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
	mgr, sel := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), pluginA, "auth-a", "auth-b")

	// Create a binding AFTER host startup (T0 + 5m) and commit it.
	clock.Advance(5 * time.Minute)
	optsPostStart := newExplicitSessionOpts("chat-created-after-start")
	auth1, _, err1 := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsPostStart, nil)
	if err1 != nil || auth1.ID != "auth-b" {
		t.Fatalf("post-start pick = (%v, %v), want auth-b", auth1, err1)
	}
	mgr.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: optsPostStart, Success: true})

	// Simulate cache eviction without process restart, then reload plugin with advisor preferring auth-a.
	sel.cache.mu.Lock()
	clear(sel.cache.entries)
	sel.cache.mu.Unlock()

	pluginReloaded := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
	mgr.SetPluginScheduler(pluginReloaded)

	// Because LastActiveAt (T0+5m) > HostStartedAt (T0), host MUST NOT treat this as a pre-restart restore.
	clock.Advance(time.Minute)
	authAfterReload, _, errAfterReload := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-created-after-start"), nil)
	if errAfterReload != nil || authAfterReload.ID != "auth-a" {
		t.Fatalf("pick after plugin reload for post-start binding = (%v, %v), want auth-a", authAfterReload, errAfterReload)
	}
	_, _, _, _, restored, _ := pluginReloaded.stats()
	if restored != 0 {
		t.Fatalf("restored count for post-start binding = %d, want 0", restored)
	}

	// Advance past TTL from original startup and reload plugin again; reload must NOT reopen restore window.
	clock.Advance(60 * time.Minute)
	pluginReloaded2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
	mgr.SetPluginScheduler(pluginReloaded2)

	_, _, errLate := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-after-window-reload"), nil)
	if errLate != nil {
		t.Fatalf("late pick error = %v", errLate)
	}
	_, _, lookupsLate, _, restoredLate, _ := pluginReloaded2.stats()
	if lookupsLate != 0 || restoredLate != 0 {
		t.Fatalf("after TTL + plugin reload: lookups=%d restored=%d, want 0/0", lookupsLate, restoredLate)
	}
}

func TestSessionBindingRestore_Issue9130_ConfirmStillValidAfterRelease(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
	mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

	opts1 := newExplicitSessionOpts("chat-confirm-fence")
	if _, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil); err1 != nil {
		t.Fatalf("pre-restart pick error = %v", err1)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

	clock.Advance(time.Minute)
	var capturedStillValid func() bool
	plugin2 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-a",
		advisorEnabled:   true,
		restorerEnabled:  true,
		confirmHook: func(_, _ time.Time, _ bool, stillValid func() bool) {
			capturedStillValid = stillValid
		},
	}
	mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

	auth2, _, err2 := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-confirm-fence"), nil)
	if err2 != nil || auth2.ID != "auth-b" {
		t.Fatalf("restore pick = (%v, %v), want auth-b", auth2, err2)
	}
	if capturedStillValid == nil {
		t.Fatal("confirmRestore received nil stillValid fence")
	}
	if !capturedStillValid() {
		t.Fatal("stillValid() = false immediately after restore, want true")
	}

	mgr2.InvalidateSessionAffinity("chat-confirm-fence")
	if capturedStillValid() {
		t.Fatal("stillValid() = true after explicit session invalidation, want false")
	}
}

func TestSessionBindingRestore_Issue9130_LateMissAdoptsConcurrentLiveBindingWithoutAdvisor(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()

	var callNum atomic.Int32
	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           store,
		advisorEnabled:  false,
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			if callNum.Add(1) == 1 {
				close(slowEntered)
				<-releaseSlow
				return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, false, nil
			}
			return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, false, nil
		},
	}

	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      time.Hour,
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	sel.setNowFuncForTest(clock.Now, clock.Now())
	t.Cleanup(sel.Stop)
	mgr := NewManager(nil, sel, nil)
	mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
	mgr.SetPluginScheduler(plugin)
	for _, id := range []string{"auth-a", "auth-b"} {
		if _, errReg := mgr.Register(context.Background(), newRestoreTestAuth(id)); errReg != nil {
			t.Fatalf("Register(%s) error = %v", id, errReg)
		}
		registerTestAdvisorModel(t, id, "claude", "claude-sonnet-4-5")
	}

	var (
		slowAuth *Auth
		slowErr  error
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		slowAuth, _, slowErr = mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-miss-race"), nil)
	}()

	<-slowEntered
	fastAuth, _, fastErr := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-miss-race"), nil)
	if fastErr != nil || fastAuth == nil {
		t.Fatalf("fast pick = (%v, %v), want non-nil", fastAuth, fastErr)
	}

	close(releaseSlow)
	wg.Wait()

	if slowErr != nil || slowAuth == nil || slowAuth.ID != fastAuth.ID {
		t.Fatalf("late miss pick = (%v, %v), want adopted live %q", slowAuth, slowErr, fastAuth.ID)
	}
	warmAuth, _, warmErr := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-miss-race"), nil)
	if warmErr != nil || warmAuth.ID != fastAuth.ID {
		t.Fatalf("warm pick after late miss = (%v, %v), want live binding %q preserved", warmAuth, warmErr, fastAuth.ID)
	}
}

func TestSessionBindingRestore_Issue9130_AliasModelCooldownAndFreshCandidateRefresh(t *testing.T) {
	t.Run("prefixed route model rechecks effective upstream model cooldown", func(t *testing.T) {
		clock := newRestoreTestClock(time.Now().UTC().Truncate(time.Second))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}

		setupPrefixedManager := func(plugin PluginScheduler) *Manager {
			sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				TTL:      time.Hour,
				Fallback: &FillFirstSelector{},
				RebindOn: SessionAffinityRebindOnAny,
			})
			sel.setNowFuncForTest(clock.Now, clock.Now())
			t.Cleanup(sel.Stop)
			mgr := NewManager(nil, sel, nil)
			mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
			mgr.SetPluginScheduler(plugin)
			for _, id := range []string{"auth-a", "auth-b"} {
				a := newRestoreTestAuth(id)
				a.Prefix = "team"
				if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
				registerTestAdvisorModel(t, id, "claude", "claude-sonnet-4-5")
			}
			return mgr
		}

		mgr1 := setupPrefixedManager(plugin1)
		opts1 := newExplicitSessionOpts("chat-prefixed-cooldown")
		auth1, _, err1 := mgr1.pickNext(context.Background(), "claude", "team/claude-sonnet-4-5", opts1, nil)
		if err1 != nil || auth1.ID != "auth-b" {
			t.Fatalf("pre-restart pick = (%v, %v), want auth-b", auth1, err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", RouteModel: "team/claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}
		mgr2 := setupPrefixedManager(plugin2)

		var (
			picked2 *Auth
			err2    error
			wg      sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked2, _, err2 = mgr2.pickNext(context.Background(), "claude", "team/claude-sonnet-4-5", newExplicitSessionOpts("chat-prefixed-cooldown"), nil)
		}()

		<-enteredLookup
		// Cool down the effective upstream model ("claude-sonnet-4-5"), NOT the prefixed route model.
		mgr2.mu.Lock()
		if b := mgr2.auths["auth-b"]; b != nil {
			b.ModelStates = map[string]*ModelState{
				"claude-sonnet-4-5": {
					Status:         StatusActive,
					Unavailable:    true,
					NextRetryAfter: clock.Now().Add(10 * time.Minute),
				},
			}
		}
		mgr2.mu.Unlock()
		close(releaseLookup)
		wg.Wait()

		if err2 != nil || picked2 == nil || picked2.ID != "auth-a" {
			t.Fatalf("pick after upstream alias model cooldown = (%v, %v), want auth-a", picked2, err2)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("restored count = %d, want 0", restored)
		}
	})

	t.Run("lookup miss refreshes candidates and avoids account disabled during lookup", func(t *testing.T) {
		clock := newRestoreTestClock(time.Now().UTC().Truncate(time.Second))
		store := newFakePersistedBindingStore()
		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin := &fakeAdvisorAndRestorerPlugin{
			store:           store,
			advisorEnabled:  false,
			restorerEnabled: true,
			lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				close(enteredLookup)
				<-releaseLookup
				return pluginapi.SessionBindingRestoreLookupResponse{Handled: false}, false, nil
			},
		}
		mgr, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin, "auth-a", "auth-b")

		var (
			picked *Auth
			errP   error
			wg     sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked, _, errP = mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-stale-cand"), nil)
		}()

		<-enteredLookup
		// Disable auth-a (which FillFirstSelector would have picked from the stale pre-lookup snapshot).
		mgr.mu.Lock()
		if a := mgr.auths["auth-a"]; a != nil {
			a.Disabled = true
			a.Status = StatusDisabled
		}
		mgr.mu.Unlock()
		close(releaseLookup)
		wg.Wait()

		if errP != nil || picked == nil || picked.ID != "auth-b" {
			t.Fatalf("pick after disabling top candidate during lookup = (%v, %v), want auth-b", picked, errP)
		}
	})
}

func TestSessionBindingRestore_Issue9130_InvalidateDisabledAuthPerModelPolicy(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}

	newPerModelMgr := func(plugin PluginScheduler) *Manager {
		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			TTL:            time.Hour,
			Fallback:       &FillFirstSelector{},
			RebindOn:       SessionAffinityRebindOnAny,
			RebindOnModels: []string{"claude-opus-4-1"},
		})
		sel.setNowFuncForTest(clock.Now, clock.Now())
		t.Cleanup(sel.Stop)
		mgr := NewManager(nil, sel, nil)
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
		mgr.SetPluginScheduler(plugin)
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"auth-a", "auth-b"} {
			if _, errReg := mgr.Register(context.Background(), newRestoreTestAuth(id)); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
			reg.RegisterClient(id, "claude", []*registry.ModelInfo{
				{ID: "claude-sonnet-4-5"},
				{ID: "claude-opus-4-1"},
			})
			authID := id
			t.Cleanup(func() { reg.UnregisterClient(authID) })
		}
		return mgr
	}

	mgr1 := newPerModelMgr(plugin1)
	optsProtected := newExplicitSessionOpts("chat-protected")
	optsUnprotected := newExplicitSessionOpts("chat-unprotected")
	if _, _, errP := mgr1.pickNext(context.Background(), "claude", "claude-opus-4-1", optsProtected, nil); errP != nil {
		t.Fatalf("protected pick error = %v", errP)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-opus-4-1", Options: optsProtected, Success: true})

	if _, _, errU := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsUnprotected, nil); errU != nil {
		t.Fatalf("unprotected pick error = %v", errU)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: optsUnprotected, Success: true})
	if store.count() != 2 {
		t.Fatalf("store.count() before disable = %d, want 2", store.count())
	}

	// Automatically disabling auth-b (Claude account_on_hold) triggers InvalidateDisabledAuth.
	mgr1.mu.Lock()
	disabledSnap := mgr1.auths["auth-b"]
	disabledSnap.Disabled = true
	disabledSnap.Status = StatusDisabled
	disabledSnap.StatusMessage = claudeAccountOnHoldCode
	disabledSnapCopy := disabledSnap.Clone()
	mgr1.mu.Unlock()
	mgr1.invalidateDisabledSessionAffinity(disabledSnapCopy)

	// Unprotected sonnet binding must be released, while protected opus binding survives.
	if store.count() != 1 {
		t.Fatalf("store.count() after auto-disable = %d, want 1 (protected opus only)", store.count())
	}
	plugin1.mu.Lock()
	var gotExclude []string
	if len(plugin1.releaseEvents) > 0 {
		gotExclude = append([]string(nil), plugin1.releaseEvents[len(plugin1.releaseEvents)-1].ExcludeModels...)
	}
	plugin1.mu.Unlock()
	if len(gotExclude) != 1 || gotExclude[0] != "claude-opus-4-1" {
		t.Fatalf("release ExcludeModels = %v, want [claude-opus-4-1]", gotExclude)
	}

	// Restart with auth-b healthy again: protected opus restores to auth-b, unprotected sonnet does NOT.
	clock.Advance(time.Minute)
	plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
	mgr2 := newPerModelMgr(plugin2)

	authProt, _, errProt := mgr2.pickNext(context.Background(), "claude", "claude-opus-4-1", newExplicitSessionOpts("chat-protected"), nil)
	if errProt != nil || authProt.ID != "auth-b" {
		t.Fatalf("post-restart protected opus pick = (%v, %v), want auth-b", authProt, errProt)
	}
	authUnprot, _, errUnprot := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-unprotected"), nil)
	if errUnprot != nil || authUnprot.ID != "auth-a" {
		t.Fatalf("post-restart unprotected sonnet pick = (%v, %v), want auth-a", authUnprot, errUnprot)
	}
}

func TestSessionBindingRestore_Issue9130_AntigravityCrossAccountAndVerifiedAlias(t *testing.T) {
	clock := newRestoreTestClock(time.Now().UTC().Truncate(time.Second))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "ag-a", advisorEnabled: true, restorerEnabled: true}

	newAGManager := func(plugin PluginScheduler) *Manager {
		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			TTL:      time.Hour,
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnAny,
		})
		sel.setNowFuncForTest(clock.Now, clock.Now())
		t.Cleanup(sel.Stop)
		mgr := NewManager(nil, sel, nil)
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
		mgr.SetPluginScheduler(plugin)
		for _, id := range []string{"ag-a", "ag-b", "ag-c"} {
			if _, errReg := mgr.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
			registerTestAdvisorModel(t, id, "antigravity", "claude-sonnet-4-5")
		}
		return mgr
	}

	mgr1 := newAGManager(plugin1)
	cascadeRaw := "cascade-uuid-ag-9130"
	fnvHasher := fnv.New64a()
	_, _ = fnvHasher.Write([]byte(cascadeRaw))
	fnvRaw := strconv.FormatInt(int64(fnvHasher.Sum64()), 10)
	agBody := `{"sessionId":"` + fnvRaw + `","labels":{"cascade_id":"` + cascadeRaw + `"}}`
	agOpts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			Metadata:        map[string]any{},
			OriginalRequest: []byte(agBody),
		}
	}

	// Bind initially to ag-a and commit.
	opts1 := agOpts()
	a1, _, err1 := mgr1.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", opts1, nil)
	if err1 != nil || a1.ID != "ag-a" {
		t.Fatalf("initial AG pick = (%v, %v), want ag-a", a1, err1)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "ag-a", Provider: "antigravity", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

	// Put ag-a in quota cooldown so session fails over once to ag-b (setting CrossAccount = true).
	clock.Advance(time.Minute)
	mgr1.mu.Lock()
	mgr1.auths["ag-a"].ModelStates = map[string]*ModelState{
		"claude-sonnet-4-5": {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: clock.Now().Add(10 * time.Minute),
			Quota:          QuotaState{Exceeded: true, NextRecoverAt: clock.Now().Add(10 * time.Minute)},
		},
	}
	mgr1.mu.Unlock()
	plugin1.mu.Lock()
	plugin1.advisorPreferred = "ag-b"
	plugin1.mu.Unlock()

	optsFailover := agOpts()
	a2, _, err2 := mgr1.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", optsFailover, nil)
	if err2 != nil || a2.ID != "ag-b" {
		t.Fatalf("AG cross-account failover pick = (%v, %v), want ag-b", a2, err2)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "ag-b", Provider: "antigravity", Model: "claude-sonnet-4-5", Options: optsFailover, Success: true})

	// Verify persisted record captured CrossAccount=true and verified FNV AliasSessionKeys.
	plugin1.mu.Lock()
	lastCommit := plugin1.committedEvents[len(plugin1.committedEvents)-1]
	plugin1.mu.Unlock()
	if !lastCommit.CrossAccount {
		t.Fatal("last committed AG failover event has CrossAccount=false, want true")
	}
	wantAliasKey := ExplicitSessionKey("session:" + fnvRaw)
	foundAliasKey := false
	for _, ak := range lastCommit.AliasSessionKeys {
		if ak == wantAliasKey {
			foundAliasKey = true
			break
		}
	}
	if !foundAliasKey {
		t.Fatalf("committed AG AliasSessionKeys = %v, want verified FNV key %q", lastCommit.AliasSessionKeys, wantAliasKey)
	}

	// Restart proxy: returning chat restores to ag-b with CrossAccount preserved.
	clock.Advance(time.Minute)
	plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "ag-c", advisorEnabled: true, restorerEnabled: true}
	mgr2 := newAGManager(plugin2)
	optsRestore := agOpts()
	a3, _, err3 := mgr2.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", optsRestore, nil)
	if err3 != nil || a3.ID != "ag-b" {
		t.Fatalf("post-restart AG restore pick = (%v, %v), want ag-b", a3, err3)
	}

	// Now ag-b hits quota cooldown: because CrossAccount was restored, Antigravity MUST refuse a second failover to ag-c.
	mgr2.mu.Lock()
	mgr2.auths["ag-b"].ModelStates = map[string]*ModelState{
		"claude-sonnet-4-5": {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: clock.Now().Add(10 * time.Minute),
			Quota:          QuotaState{Exceeded: true, NextRecoverAt: clock.Now().Add(10 * time.Minute)},
		},
	}
	mgr2.mu.Unlock()

	a4, _, err4 := mgr2.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", agOpts(), nil)
	if err4 == nil || a4 != nil {
		t.Fatalf("second AG cross-account failover after restore = (%v, %v), want error refusing failover", a4, err4)
	}

	// Empty-cache release via the verified FNV alias clears the persisted cascade record.
	plugin3 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "ag-c", advisorEnabled: true, restorerEnabled: true}
	mgr3 := newAGManager(plugin3)
	mgr3.InvalidateSessionAffinity(fnvRaw)
	if store.count() != 0 {
		t.Fatalf("store.count() after empty-cache FNV alias invalidation = %d, want 0", store.count())
	}
}

func TestSessionBindingRestore_Issue9130_SetSelectorHotReloadPreservesProcessStartedAt(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
	mgr, _ := newRestoreTestManager(t, 30*time.Minute, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")
	// Anchor process startedAt to the test clock T0.
	mgr.mu.Lock()
	mgr.startedAt = clock.Now()
	mgr.mu.Unlock()

	// Persist a pre-restart record dated before T0.
	t0 := clock.Now()
	store.upsert(pluginapi.SessionBindingRestoreEvent{
		Kind:          pluginapi.SessionBindingRestoreEventCommitted,
		BindingKey:    ExplicitSessionBindingKey("", "claude", "claude-sonnet-4-5", "header:chat-hotreload-sel"),
		SessionKey:    ExplicitSessionKey("header:chat-hotreload-sel"),
		Provider:      "claude",
		Model:         "claude-sonnet-4-5",
		AuthID:        "auth-b",
		AffinityTTL:   30 * time.Minute,
		ObservedAt:    t0.Add(-2 * time.Minute),
		ExpiresAt:     t0.Add(time.Hour),
		HostStartedAt: t0.Add(-5 * time.Minute),
		Committed:     true,
	})

	// Advance past TTL from process startup, then hot-reload selector via SetSelector.
	clock.Advance(31 * time.Minute)
	newSel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      30 * time.Minute,
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	// Attach test clock only to the cache (without overriding startedAt) to verify SetSelector inheritance.
	newSel.cache.mu.Lock()
	newSel.cache.nowFunc = clock.Now
	newSel.cache.mu.Unlock()
	t.Cleanup(newSel.Stop)

	mgr.SetSelector(newSel)
	if !newSel.hostStartedAt().Equal(t0) {
		t.Fatalf("newSel.hostStartedAt() = %v, want inherited process startedAt %v", newSel.hostStartedAt(), t0)
	}

	plugin2 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
	mgr.SetPluginScheduler(plugin2)

	picked, _, errPick := mgr.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-hotreload-sel"), nil)
	if errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("pick after SetSelector hot reload past TTL = (%v, %v), want auth-a", picked, errPick)
	}
	_, _, lookups, _, restored, _ := plugin2.stats()
	if lookups != 0 || restored != 0 {
		t.Fatalf("SetSelector hot reload reopened restore window: lookups=%d restored=%d, want 0/0", lookups, restored)
	}
}

func TestSessionBindingRestore_Issue9130_SetSelectorInvalidatesInFlightLookupAndLateConfirm(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
	mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

	opts1 := newExplicitSessionOpts("chat-set-selector-race")
	if _, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil); err1 != nil {
		t.Fatalf("pre-restart pick error = %v", err1)
	}
	mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

	clock.Advance(time.Minute)
	enteredLookup := make(chan struct{})
	releaseLookup := make(chan struct{})
	plugin2 := &fakeAdvisorAndRestorerPlugin{
		store:            store,
		advisorPreferred: "auth-a",
		advisorEnabled:   true,
		restorerEnabled:  true,
		lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			rec, ok := store.lookup(req.BindingKey)
			close(enteredLookup)
			<-releaseLookup
			if !ok {
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
			}
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       rec.authID,
				LastActiveAt: rec.lastActiveAt,
				ExpiresAt:    rec.expiresAt,
			}, true, nil
		},
	}
	mgr2, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin2, "auth-a", "auth-b")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-set-selector-race"), nil)
	}()

	<-enteredLookup
	// Replace selector with S2 while S1 lookup is in flight, then explicitly release the session on S2.
	sel2 := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      time.Hour,
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	sel2.setNowFuncForTest(clock.Now, clock.Now())
	t.Cleanup(sel2.Stop)
	mgr2.SetSelector(sel2)
	mgr2.InvalidateSessionAffinity("chat-set-selector-race")

	close(releaseLookup)
	wg.Wait()

	_, _, _, _, restored, _ := plugin2.stats()
	if restored != 0 {
		t.Fatalf("superseded selector emitted confirmRestore: restored=%d, want 0", restored)
	}
	if _, ok := store.lookup(ExplicitSessionBindingKey("", "claude", "claude-sonnet-4-5", "header:chat-set-selector-race")); ok {
		t.Fatal("superseded selector resurrected released record in store")
	}

	// Next pick on S2 must not see any restored binding for auth-b.
	plugin3 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-a", advisorEnabled: true, restorerEnabled: true}
	mgr2.SetPluginScheduler(plugin3)
	picked, _, errPick := mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-set-selector-race"), nil)
	if errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("pick on S2 after explicit release = (%v, %v), want auth-a", picked, errPick)
	}
}

func TestSessionBindingRestore_Issue9130_UsesLiveCandidateSnapshotAfterLookup(t *testing.T) {
	t.Run("weighted zero weight updated during lookup blocks restore", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		plugin1 := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}
		mgr1, _ := newRestoreTestManager(t, time.Hour, SessionAffinityRebindOnAny, clock.Now, clock.Now(), plugin1, "auth-a", "auth-b")

		opts1 := newExplicitSessionOpts("chat-zero-weight")
		if _, _, err1 := mgr1.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil); err1 != nil {
			t.Fatalf("pre-restart pick error = %v", err1)
		}
		mgr1.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "claude", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

		clock.Advance(time.Minute)
		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin2 := &fakeAdvisorAndRestorerPlugin{
			store:            store,
			advisorPreferred: "auth-a",
			advisorEnabled:   true,
			restorerEnabled:  true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}

		sel2 := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			TTL:      time.Hour,
			Fallback: &WeightedRoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnAny,
		})
		sel2.setNowFuncForTest(clock.Now, clock.Now())
		t.Cleanup(sel2.Stop)
		mgr2 := NewManager(nil, sel2, nil)
		mgr2.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
		mgr2.SetPluginScheduler(plugin2)
		for _, id := range []string{"auth-a", "auth-b"} {
			a := newRestoreTestAuth(id)
			a.Attributes = map[string]string{AttributeWeight: "10"}
			if _, errReg := mgr2.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
			registerTestAdvisorModel(t, id, "claude", "claude-sonnet-4-5")
		}

		var (
			picked  *Auth
			errPick error
			wg      sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked, _, errPick = mgr2.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newExplicitSessionOpts("chat-zero-weight"), nil)
		}()

		<-enteredLookup
		updated := newRestoreTestAuth("auth-b")
		updated.Attributes = map[string]string{AttributeWeight: "0"}
		if _, errUpd := mgr2.Update(context.Background(), updated); errUpd != nil {
			t.Fatalf("Update(auth-b weight=0) error = %v", errUpd)
		}
		close(releaseLookup)
		wg.Wait()

		if errPick != nil || picked == nil || picked.ID != "auth-a" {
			t.Fatalf("pick after weight->0 during lookup = (%v, %v), want auth-a", picked, errPick)
		}
		_, _, _, _, restored, _ := plugin2.stats()
		if restored != 0 {
			t.Fatalf("zero-weight auth was restored: restored=%d, want 0", restored)
		}
	})

	t.Run("mixed route restore returns refreshed auth snapshot", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		t0 := clock.Now()
		store.upsert(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    ExplicitSessionBindingKey("", "mixed", "claude-sonnet-4-5", "header:chat-mixed-fresh"),
			SessionKey:    ExplicitSessionKey("header:chat-mixed-fresh"),
			Provider:      "mixed",
			Model:         "claude-sonnet-4-5",
			AuthID:        "auth-b",
			AffinityTTL:   time.Hour,
			ObservedAt:    t0.Add(-2 * time.Minute),
			ExpiresAt:     t0.Add(time.Hour),
			HostStartedAt: t0.Add(-5 * time.Minute),
			Committed:     true,
		})

		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin := &fakeAdvisorAndRestorerPlugin{
			store:           store,
			restorerEnabled: true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
				}, true, nil
			},
		}

		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			TTL:      time.Hour,
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnAny,
		})
		sel.setNowFuncForTest(clock.Now, clock.Now())
		t.Cleanup(sel.Stop)
		mgr := NewManager(nil, sel, nil)
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
		mgr.SetPluginScheduler(plugin)

		a1 := newRestoreTestAuth("auth-a")
		a2 := newRestoreTestAuth("auth-b")
		a2.Label = "before-lookup"
		for _, a := range []*Auth{a1, a2} {
			if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		var (
			picked  *Auth
			errPick error
			wg      sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked, _, _, errPick = mgr.pickNextMixed(context.Background(), []string{"claude", "antigravity"}, "claude-sonnet-4-5", newExplicitSessionOpts("chat-mixed-fresh"), nil)
		}()

		<-enteredLookup
		a2Updated := newRestoreTestAuth("auth-b")
		a2Updated.Label = "after-lookup"
		if _, errUpd := mgr.Update(context.Background(), a2Updated); errUpd != nil {
			t.Fatalf("Update(auth-b) error = %v", errUpd)
		}
		close(releaseLookup)
		wg.Wait()

		if errPick != nil || picked == nil || picked.ID != "auth-b" {
			t.Fatalf("pickNextMixed restore = (%v, %v), want auth-b", picked, errPick)
		}
		if picked.Label != "after-lookup" {
			t.Fatalf("restored auth label = %q, want refreshed snapshot %q", picked.Label, "after-lookup")
		}
	})

	t.Run("mixed route restore updates binding provider and antigravity state when provider changes during lookup", func(t *testing.T) {
		clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
		store := newFakePersistedBindingStore()
		t0 := clock.Now()
		store.upsert(pluginapi.SessionBindingRestoreEvent{
			Kind:          pluginapi.SessionBindingRestoreEventCommitted,
			BindingKey:    ExplicitSessionBindingKey("", "mixed", "claude-sonnet-4-5", "header:chat-mixed-prov-switch"),
			SessionKey:    ExplicitSessionKey("header:chat-mixed-prov-switch"),
			Provider:      "mixed",
			Model:         "claude-sonnet-4-5",
			AuthID:        "auth-b",
			AffinityTTL:   time.Hour,
			ObservedAt:    t0.Add(-2 * time.Minute),
			ExpiresAt:     t0.Add(time.Hour),
			HostStartedAt: t0.Add(-5 * time.Minute),
			CrossAccount:  true,
			Committed:     true,
		})

		enteredLookup := make(chan struct{})
		releaseLookup := make(chan struct{})
		plugin := &fakeAdvisorAndRestorerPlugin{
			store:           store,
			restorerEnabled: true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				rec, ok := store.lookup(req.BindingKey)
				close(enteredLookup)
				<-releaseLookup
				if !ok {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       rec.authID,
					LastActiveAt: rec.lastActiveAt,
					ExpiresAt:    rec.expiresAt,
					CrossAccount: rec.crossAccount,
				}, true, nil
			},
		}

		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			TTL:      time.Hour,
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnAny,
		})
		sel.setNowFuncForTest(clock.Now, clock.Now())
		t.Cleanup(sel.Stop)
		mgr := NewManager(nil, sel, nil)
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
		mgr.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
		mgr.SetPluginScheduler(plugin)

		a1 := newRestoreTestAuth("auth-a")
		a2 := newRestoreTestAuth("auth-b")
		for _, a := range []*Auth{a1, a2} {
			if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		var (
			picked  *Auth
			errPick error
			wg      sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			picked, _, _, errPick = mgr.pickNextMixed(context.Background(), []string{"claude", "antigravity"}, "claude-sonnet-4-5", newExplicitSessionOpts("chat-mixed-prov-switch"), nil)
		}()

		<-enteredLookup
		// Switch auth-b from claude to antigravity while restore lookup is in flight.
		a2AG := newRestoreTestAuth("auth-b")
		a2AG.Provider = "antigravity"
		registerTestAdvisorModel(t, "auth-b", "antigravity", "claude-sonnet-4-5")
		if _, errUpd := mgr.Update(context.Background(), a2AG); errUpd != nil {
			t.Fatalf("Update(auth-b->antigravity) error = %v", errUpd)
		}
		close(releaseLookup)
		wg.Wait()

		if errPick != nil || picked == nil || picked.ID != "auth-b" || picked.Provider != "antigravity" {
			t.Fatalf("pickNextMixed restore after provider switch = (%v, %v), want auth-b/antigravity", picked, errPick)
		}

		// Verify cached binding recorded live provider "antigravity" (not stale "claude").
		cacheKey := sessionAffinityCacheKey("mixed", "header:chat-mixed-prov-switch", "claude-sonnet-4-5", "")
		sel.cache.mu.RLock()
		cachedEntry, okBound := sel.cache.entries[cacheKey]
		sel.cache.mu.RUnlock()
		if !okBound || cachedEntry.authID != "auth-b" || cachedEntry.binding.provider != "antigravity" || !cachedEntry.crossAccount {
			t.Fatalf("cached binding = (auth=%q prov=%q xa=%v ok=%v), want (auth-b, antigravity, true, true)",
				cachedEntry.authID, cachedEntry.binding.provider, cachedEntry.crossAccount, okBound)
		}
	})
}

func TestSessionBindingRestore_Issue9130_DynamicRebindOnNeverDoesNotUndoPriorRelease(t *testing.T) {
	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:            time.Hour,
		Fallback:       &FillFirstSelector{},
		RebindOn:       SessionAffinityRebindOnAny,
		RebindOnModels: []string{"claude-opus-4-1"},
	})
	t.Cleanup(sel.Stop)

	beforeEpoch := sel.cache.InvalidationEpoch()
	// Release disabled auth-1 while only claude-opus-4-1 is protected (claude-sonnet-4-5 is unprotected).
	sel.InvalidateDisabledAuth("auth-1")

	// Dynamically add claude-sonnet-4-5 to rebind-on: never AFTER the release occurred.
	sel.SetRebindOnModels([]string{"claude-opus-4-1", "claude-sonnet-4-5"})

	if !sel.cache.isReleasedAfterForModel("auth-1", []string{"header:s1"}, beforeEpoch, "claude-sonnet-4-5", "claude", "") {
		t.Fatal("adding claude-sonnet-4-5 to rebind-on: never retroactively undid its prior release")
	}
	if sel.cache.isReleasedAfterForModel("auth-1", []string{"header:s2"}, beforeEpoch, "claude-opus-4-1", "claude", "") {
		t.Fatal("protected claude-opus-4-1 was incorrectly marked released")
	}

	// Removing claude-opus-4-1 from rebind-on: never later must not retroactively mark the
	// untouched prior binding released either.
	sel.SetRebindOnModels(nil)
	if sel.cache.isReleasedAfterForModel("auth-1", []string{"header:s2"}, beforeEpoch, "claude-opus-4-1", "claude", "") {
		t.Fatal("clearing rebind-on: never retroactively marked previously protected model as released")
	}

	// Single atomic snapshot check: invalidateDisabledAuthWithProtectedModels returns
	// the exact protected model set used for cache invalidation.
	sel.SetRebindOnModels([]string{"claude-opus-4-1"})
	released, excluded := sel.invalidateDisabledAuthWithProtectedModels("auth-2")
	if !released || len(excluded) != 1 || excluded[0] != "claude-opus-4-1" {
		t.Fatalf("invalidateDisabledAuthWithProtectedModels = (released=%v, excluded=%v), want (true, [claude-opus-4-1])", released, excluded)
	}
}

func TestSessionBindingRestore_Issue9130_SingleIDHotHitPreservesVerifiedFNVAliases(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}

	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      time.Hour,
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	sel.setNowFuncForTest(clock.Now, clock.Now())
	t.Cleanup(sel.Stop)
	mgr := NewManager(nil, sel, nil)
	mgr.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
	mgr.SetPluginScheduler(plugin)
	for _, id := range []string{"auth-a", "auth-b"} {
		a := newRestoreTestAuth(id)
		a.Provider = "antigravity"
		if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
			t.Fatalf("Register(%s) error = %v", id, errReg)
		}
		registerTestAdvisorModel(t, id, "antigravity", "claude-sonnet-4-5")
	}

	cascadeRaw := "cascade-single-hit-alias-primary"
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(cascadeRaw))
	fnvRaw := strconv.FormatInt(int64(hasher.Sum64()), 10)
	wantAliasKey := ExplicitSessionKey("session:" + fnvRaw)

	// Turn 1: pass both canonical cascade_id and verified Antigravity FNV sessionId.
	opts1 := cliproxyexecutor.Options{
		Metadata:        map[string]any{},
		OriginalRequest: []byte(`{"sessionId":"` + fnvRaw + `","labels":{"cascade_id":"` + cascadeRaw + `"}}`),
	}
	picked1, _, err1 := mgr.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", opts1, nil)
	if err1 != nil || picked1.ID != "auth-b" {
		t.Fatalf("turn 1 pick = (%v, %v), want auth-b", picked1, err1)
	}
	mgr.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "antigravity", Model: "claude-sonnet-4-5", Options: opts1, Success: true})

	// Turn 2: warm hit sending ONLY the canonical cascade_id (no sessionId alias in request).
	opts2 := cliproxyexecutor.Options{
		Metadata:        map[string]any{},
		OriginalRequest: []byte(`{"labels":{"cascade_id":"` + cascadeRaw + `"}}`),
	}
	picked2, _, err2 := mgr.pickNext(context.Background(), "antigravity", "claude-sonnet-4-5", opts2, nil)
	if err2 != nil || picked2.ID != "auth-b" {
		t.Fatalf("turn 2 pick = (%v, %v), want auth-b", picked2, err2)
	}
	mgr.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "antigravity", Model: "claude-sonnet-4-5", Options: opts2, Success: true})

	plugin.mu.Lock()
	if len(plugin.committedEvents) < 2 {
		plugin.mu.Unlock()
		t.Fatalf("committedEvents len = %d, want >= 2", len(plugin.committedEvents))
	}
	lastEvt := plugin.committedEvents[len(plugin.committedEvents)-1]
	plugin.mu.Unlock()

	foundAlias := false
	for _, k := range lastEvt.AliasSessionKeys {
		if k == wantAliasKey {
			foundAlias = true
			break
		}
	}
	if !foundAlias {
		t.Fatalf("single-ID hot hit committed event lost verified FNV alias: got %v, want %q", lastEvt.AliasSessionKeys, wantAliasKey)
	}
}

func TestSessionBindingRestore_Issue9130_MixedRouteExplicitReleaseEmitsMixedBindingKey(t *testing.T) {
	clock := newRestoreTestClock(time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC))
	store := newFakePersistedBindingStore()
	plugin := &fakeAdvisorAndRestorerPlugin{store: store, advisorPreferred: "auth-b", advisorEnabled: true, restorerEnabled: true}

	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:      time.Hour,
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	sel.setNowFuncForTest(clock.Now, clock.Now())
	t.Cleanup(sel.Stop)
	mgr := NewManager(nil, sel, nil)
	mgr.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
	mgr.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
	mgr.SetPluginScheduler(plugin)
	for _, id := range []string{"auth-a", "auth-b"} {
		if _, errReg := mgr.Register(context.Background(), newRestoreTestAuth(id)); errReg != nil {
			t.Fatalf("Register(%s) error = %v", id, errReg)
		}
		registerTestAdvisorModel(t, id, "claude", "claude-sonnet-4-5")
	}

	opts := newExplicitSessionOpts("chat-mixed-release")
	picked, _, _, errPick := mgr.pickNextMixed(context.Background(), []string{"claude", "antigravity"}, "claude-sonnet-4-5", opts, nil)
	if errPick != nil || picked.ID != "auth-b" {
		t.Fatalf("pickNextMixed = (%v, %v), want auth-b", picked, errPick)
	}
	mgr.MarkResult(context.Background(), Result{AuthID: "auth-b", Provider: "mixed", Model: "claude-sonnet-4-5", Options: opts, Success: true})

	wantMixedBindingKey := ExplicitSessionBindingKey("", "mixed", "claude-sonnet-4-5", "header:chat-mixed-release")
	mgr.InvalidateSessionAffinity("chat-mixed-release")

	plugin.mu.Lock()
	defer plugin.mu.Unlock()
	if len(plugin.releaseEvents) == 0 {
		t.Fatal("expected release event after InvalidateSessionAffinity")
	}
	lastRel := plugin.releaseEvents[len(plugin.releaseEvents)-1]
	foundMixed := false
	for _, bk := range lastRel.BindingKeys {
		if bk == wantMixedBindingKey {
			foundMixed = true
			break
		}
	}
	if !foundMixed {
		t.Fatalf("mixed route release BindingKeys = %v, want to include %q", lastRel.BindingKeys, wantMixedBindingKey)
	}
}
