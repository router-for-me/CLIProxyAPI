package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type testBindingAdvisorScheduler struct {
	mu                sync.Mutex
	fullActive        bool
	fullCalls         int
	fullPick          func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
	advisorActive     bool
	advisorCalls      int
	advisorReqs       []pluginapi.SchedulerPickRequest
	lastAdvisorGinVal any
	onHasScheduler    func()
	onHasAdvisor      func()
	advise            func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
}

func (s *testBindingAdvisorScheduler) HasScheduler() bool {
	s.mu.Lock()
	hook := s.onHasScheduler
	active := s.fullActive
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return active
}

func (s *testBindingAdvisorScheduler) PickAuth(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.mu.Lock()
	s.fullCalls++
	fn := s.fullPick
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return pluginapi.SchedulerPickResponse{}, false, nil
}

func (s *testBindingAdvisorScheduler) HasSessionBindingAdvisor() bool {
	s.mu.Lock()
	hook := s.onHasAdvisor
	active := s.advisorActive
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return active
}

func (s *testBindingAdvisorScheduler) AdviseSessionBinding(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.mu.Lock()
	s.advisorCalls++
	s.advisorReqs = append(s.advisorReqs, req)
	if ctx != nil {
		s.lastAdvisorGinVal = ctx.Value("gin")
	} else {
		s.lastAdvisorGinVal = nil
	}
	fn := s.advise
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return pluginapi.SchedulerPickResponse{}, false, nil
}

func registerTestAdvisorModel(t *testing.T, authID, provider, model string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
}

func TestSessionBindingAdvisor_Issue9109_NewBindingAndWarmHit(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

	authA := &Auth{
		ID:         "issue9109-auth-a",
		Provider:   "claude",
		Attributes: map[string]string{"priority": "10", "secret_note": "do-not-leak"},
		Metadata:   map[string]any{"internal": "secret"},
	}
	authB := &Auth{
		ID:         "issue9109-auth-b",
		Provider:   "claude",
		Attributes: map[string]string{"priority": "5"},
	}
	for _, a := range []*Auth{authA, authB} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
	}

	preferred := authA.ID
	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{
				Handled: true,
				AuthID:  preferred,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	// Existing session starts on auth-a.
	existingOpts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-existing"}, "Authorization": {"Bearer secret"}},
		Metadata: map[string]any{"custom_secret": "nope"},
	}
	pickedExisting, _, errExisting := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", existingOpts, nil)
	if errExisting != nil || pickedExisting == nil || pickedExisting.ID != authA.ID {
		t.Fatalf("pickNext(existing) = (%v, %v), want %s", pickedExisting, errExisting, authA.ID)
	}
	if advisor.advisorCalls != 1 {
		t.Fatalf("advisor calls after existing bind = %d, want 1", advisor.advisorCalls)
	}

	// Forecast now favors lower-priority auth-b for new sessions.
	preferred = authB.ID

	// Existing session on auth-a stays on auth-a while usable without calling the advisor.
	pickedExistingWarm, _, errExistingWarm := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", existingOpts, nil)
	if errExistingWarm != nil || pickedExistingWarm == nil || pickedExistingWarm.ID != authA.ID {
		t.Fatalf("pickNext(existing warm) = (%v, %v), want %s", pickedExistingWarm, errExistingWarm, authA.ID)
	}
	if advisor.advisorCalls != 1 {
		t.Fatalf("advisor calls after existing warm hit = %d, want 1", advisor.advisorCalls)
	}

	// New session consults advisor across priorities and binds to lower-priority auth-b.
	newOpts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-new-1"}, "Authorization": {"Bearer secret"}},
		Metadata: map[string]any{"custom_secret": "nope"},
	}
	reqCtx := context.WithValue(context.Background(), "gin", "secret-gin-context")
	pickedNew, _, errPick := manager.pickNext(reqCtx, "claude", "claude-sonnet-4-5", newOpts, nil)
	if errPick != nil || pickedNew == nil || pickedNew.ID != authB.ID {
		t.Fatalf("pickNext(new) = (%v, %v), want %s", pickedNew, errPick, authB.ID)
	}
	if advisor.fullCalls != 0 {
		t.Fatalf("full scheduler calls = %d, want 0", advisor.fullCalls)
	}
	if advisor.advisorCalls != 2 {
		t.Fatalf("advisor calls after new bind = %d, want 2", advisor.advisorCalls)
	}
	if advisor.lastAdvisorGinVal != nil {
		t.Fatalf("advisor received leaked context value gin=%#v, want nil", advisor.lastAdvisorGinVal)
	}

	gotReq := advisor.advisorReqs[1]
	if gotReq.Provider != "" || len(gotReq.Providers) != 0 || gotReq.Model != "" || gotReq.Stream {
		t.Fatalf("advisor req leaked extra fields = (%q, %v, %q, %v), want empty/false", gotReq.Provider, gotReq.Providers, gotReq.Model, gotReq.Stream)
	}
	if len(gotReq.Options.Headers) != 0 || len(gotReq.Options.Metadata) != 0 {
		t.Fatalf("advisor req leaked options: %#v", gotReq.Options)
	}
	if len(gotReq.Candidates) != 2 {
		t.Fatalf("advisor req candidates len = %d, want 2 across priorities", len(gotReq.Candidates))
	}
	priorities := make(map[string]int, len(gotReq.Candidates))
	for _, cand := range gotReq.Candidates {
		if cand.Provider != "claude" || cand.Status != "" || len(cand.Attributes) != 0 || len(cand.Metadata) != 0 {
			t.Fatalf("advisor candidate leaked or mismatched fields: %#v", cand)
		}
		priorities[cand.ID] = cand.Priority
	}
	if priorities[authA.ID] != 10 || priorities[authB.ID] != 5 {
		t.Fatalf("advisor candidate priorities = %#v, want A=10 B=5", priorities)
	}

	// Reversing the advisor hint must not disturb the bound session on auth-b or re-invoke the advisor.
	preferred = authA.ID
	pickedWarm, _, errWarm := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", newOpts, nil)
	if errWarm != nil || pickedWarm == nil || pickedWarm.ID != authB.ID {
		t.Fatalf("pickNext(warm after reversal) = (%v, %v), want %s", pickedWarm, errWarm, authB.ID)
	}
	if advisor.advisorCalls != 2 {
		t.Fatalf("advisor calls after warm hit = %d, want 2", advisor.advisorCalls)
	}

	// Native affinity lookup remains supported when only the binding advisor is active.
	foundA, statusA := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-existing")
	if statusA != "bound" || foundA == nil || foundA.ID != authA.ID {
		t.Fatalf("LookupSessionAffinity(existing) = (%v, %q), want (%s, bound)", foundA, statusA, authA.ID)
	}
	foundB, statusB := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-new-1")
	if statusB != "bound" || foundB == nil || foundB.ID != authB.ID {
		t.Fatalf("LookupSessionAffinity(new) = (%v, %q), want (%s, bound)", foundB, statusB, authB.ID)
	}
}

func TestSessionBindingAdvisor_Issue9109_SkipsNonBindingScenarios(t *testing.T) {
	setup := func(t *testing.T) (*Manager, *SessionAffinitySelector, *testBindingAdvisorScheduler, *Auth, *Auth) {
		t.Helper()
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "skip-auth-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "skip-auth-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)
		return manager, selector, advisor, authA, authB
	}

	t.Run("skips count_tokens even with session header", func(t *testing.T) {
		manager, _, advisor, authA, _ := setup(t)
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-count"}},
			Metadata: map[string]any{},
		}
		setCountTokensOperationMetadata(&opts, true)

		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("pickNext(count_tokens) = (%v, %v), want %s", picked, errPick, authA.ID)
		}
		if advisor.advisorCalls != 0 {
			t.Fatalf("advisor calls on count_tokens = %d, want 0", advisor.advisorCalls)
		}
	})

	t.Run("skips request with no identifiable session", func(t *testing.T) {
		manager, _, advisor, authA, _ := setup(t)
		opts := cliproxyexecutor.Options{Metadata: map[string]any{}}

		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("pickNext(no-session) = (%v, %v), want %s", picked, errPick, authA.ID)
		}
		if advisor.advisorCalls != 0 {
			t.Fatalf("advisor calls on sessionless request = %d, want 0", advisor.advisorCalls)
		}
	})

	t.Run("skips pick when only one candidate is eligible", func(t *testing.T) {
		manager, _, advisor, authA, authB := setup(t)
		// Put auth-b into cooldown so auth-a is the only option.
		bCopy := authB.Clone()
		bCopy.Quota.Exceeded = true
		bCopy.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), bCopy); errUpd != nil {
			t.Fatalf("update authB cooldown: %v", errUpd)
		}

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-single"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("pickNext(single option) = (%v, %v), want %s", picked, errPick, authA.ID)
		}
		if advisor.advisorCalls != 0 {
			t.Fatalf("advisor calls on single-candidate pick = %d, want 0", advisor.advisorCalls)
		}
	})

	t.Run("skips pinned request and honors pin", func(t *testing.T) {
		manager, _, advisor, authA, _ := setup(t)
		opts := cliproxyexecutor.Options{
			Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-pinned"}},
			Metadata: map[string]any{
				cliproxyexecutor.PinnedAuthMetadataKey: authA.ID,
			},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("pickNext(pinned) = (%v, %v), want %s", picked, errPick, authA.ID)
		}
		if advisor.advisorCalls != 0 {
			t.Fatalf("advisor calls on pinned pick = %d, want 0", advisor.advisorCalls)
		}
	})

	t.Run("skips subagent parent inheritance hit", func(t *testing.T) {
		manager, _, advisor, authA, authB := setup(t)
		// Seed parent session on auth-b via advisor (1 call).
		parentOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"parent-sess"}},
			Metadata: map[string]any{},
		}
		pickedParent, _, errParent := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", parentOpts, nil)
		if errParent != nil || pickedParent == nil || pickedParent.ID != authB.ID {
			t.Fatalf("pickNext(parent) = (%v, %v), want %s", pickedParent, errParent, authB.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after parent bind = %d, want 1", advisor.advisorCalls)
		}

		// Advisor now wants auth-a, but subagent should inherit parent's usable auth-b without consulting advisor.
		advisor.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
		}
		subagentOpts := cliproxyexecutor.Options{
			Headers: http.Header{
				"X-Claude-Code-Session-Id": {"parent-sess"},
				"X-Claude-Code-Agent-Id":   {"sub-1"},
			},
			Metadata: map[string]any{},
		}
		pickedSubagent, _, errSub := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", subagentOpts, nil)
		if errSub != nil || pickedSubagent == nil || pickedSubagent.ID != authB.ID {
			t.Fatalf("pickNext(subagent) = (%v, %v), want %s", pickedSubagent, errSub, authB.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after parent inheritance hit = %d, want 1", advisor.advisorCalls)
		}
	})

	t.Run("skips alias hit", func(t *testing.T) {
		manager, _, advisor, authA, authB := setup(t)
		// Bind canonical session via Claude header + cascade_id body alias.
		body := []byte(`{"labels":{"cascade_id":"alias-cascade-1"}}`)
		opts1 := cliproxyexecutor.Options{
			Headers:         http.Header{"X-Claude-Code-Session-Id": {"primary-alias-sess"}},
			OriginalRequest: body,
			Metadata:        map[string]any{},
		}
		picked1, _, err1 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		if err1 != nil || picked1 == nil || picked1.ID != authB.ID {
			t.Fatalf("pickNext(alias seed) = (%v, %v), want %s", picked1, err1, authB.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after alias seed = %d, want 1", advisor.advisorCalls)
		}

		// Follow-up arriving only with the cascade_id alias must hit the existing binding with zero advisor calls.
		advisor.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
		}
		opts2 := cliproxyexecutor.Options{
			OriginalRequest: body,
			Metadata:        map[string]any{},
		}
		picked2, _, err2 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts2, nil)
		if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
			t.Fatalf("pickNext(alias follow-up) = (%v, %v), want %s", picked2, err2, authB.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after alias hit = %d, want 1", advisor.advisorCalls)
		}
	})

	t.Run("skips when native session affinity is disabled", func(t *testing.T) {
		manager, _, advisor, authA, _ := setup(t)
		manager.SetSelector(&FillFirstSelector{})
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-no-affinity"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("pickNext(no affinity) = (%v, %v), want %s", picked, errPick, authA.ID)
		}
		if advisor.advisorCalls != 0 {
			t.Fatalf("advisor calls without session affinity = %d, want 0", advisor.advisorCalls)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_RebindPolicyAndReplacement(t *testing.T) {
	t.Run("rebind-on quota skips advisor on transient failover and consults advisor on quota replacement", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "rebind-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "rebind-b", Provider: "claude", Attributes: map[string]string{"priority": "8"}}
		authC := &Auth{ID: "rebind-c", Provider: "claude", Attributes: map[string]string{"priority": "3"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		preferred := authA.ID
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: preferred}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-rebind"}},
			Metadata: map[string]any{},
		}
		// Initial bind to auth-a.
		picked1, _, err1 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if err1 != nil || picked1 == nil || picked1.ID != authA.ID {
			t.Fatalf("initial bind = (%v, %v), want %s", picked1, err1, authA.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after initial bind = %d, want 1", advisor.advisorCalls)
		}

		// Advisor now prefers lowest-priority auth-c.
		preferred = authC.ID

		// Make auth-a transiently unavailable (503, not quota): binding must be preserved on auth-a,
		// advisor must NOT be called, and normal fallback picks highest-priority auth-b.
		aTransient := authA.Clone()
		aTransient.Unavailable = true
		aTransient.NextRetryAfter = time.Now().Add(time.Minute)
		aTransient.LastError = &Error{Code: "upstream_503", HTTPStatus: http.StatusServiceUnavailable}
		if _, errUpd := manager.Update(context.Background(), aTransient); errUpd != nil {
			t.Fatalf("update transient auth-a: %v", errUpd)
		}
		pickedTransient, _, errTransient := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errTransient != nil || pickedTransient == nil || pickedTransient.ID != authB.ID {
			t.Fatalf("transient failover = (%v, %v), want %s", pickedTransient, errTransient, authB.ID)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls during transient failover = %d, want 1", advisor.advisorCalls)
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-rebind"); status != "bound" || bound == nil || bound.ID != authA.ID {
			t.Fatalf("binding after transient failover = (%v, %q), want (%s, bound)", bound, status, authA.ID)
		}

		// Now mark auth-a quota-exhausted: binding is replaced -> advisor MUST be consulted with [auth-b, auth-c] -> rebinds to auth-c.
		aQuota := authA.Clone()
		aQuota.Quota.Exceeded = true
		aQuota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), aQuota); errUpd != nil {
			t.Fatalf("update quota auth-a: %v", errUpd)
		}
		pickedReplaced, _, errReplaced := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errReplaced != nil || pickedReplaced == nil || pickedReplaced.ID != authC.ID {
			t.Fatalf("quota replacement = (%v, %v), want %s", pickedReplaced, errReplaced, authC.ID)
		}
		if advisor.advisorCalls != 2 {
			t.Fatalf("advisor calls after quota replacement = %d, want 2", advisor.advisorCalls)
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-rebind"); status != "bound" || bound == nil || bound.ID != authC.ID {
			t.Fatalf("binding after quota replacement = (%v, %q), want (%s, bound)", bound, status, authC.ID)
		}
	})

	t.Run("rebind-on never refuses failover without consulting advisor even when advisor host is attached", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "never-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "never-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-never"}},
			Metadata: map[string]any{},
		}
		if picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil); errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("initial bind = (%v, %v), want %s", picked, errPick, authA.ID)
		}

		// Cool down BOTH auths to also verify canInspectUnavailableAffinity stays enabled when only advisor is active.
		for _, a := range []*Auth{authA, authB} {
			cooled := a.Clone()
			cooled.Quota.Exceeded = true
			cooled.Quota.NextRecoverAt = time.Now().Add(time.Hour)
			if _, errUpd := manager.Update(context.Background(), cooled); errUpd != nil {
				t.Fatalf("cooldown %s: %v", a.ID, errUpd)
			}
		}

		_, _, errFailover := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errFailover == nil {
			t.Fatal("pickNext(rebind-on never) error = nil, want refusal error")
		}
		var authErr *Error
		if !errors.As(errFailover, &authErr) || authErr.Code != "session_auth_unavailable" {
			t.Fatalf("pickNext(rebind-on never) error = %v, want session_auth_unavailable", errFailover)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls after rebind-on never refusal = %d, want 1", advisor.advisorCalls)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_LCPPrefixBindingAndHit(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

	authA := &Auth{ID: "lcp-auth-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
	authB := &Auth{ID: "lcp-auth-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
	authC := &Auth{ID: "lcp-auth-c", Provider: "openai", Attributes: map[string]string{"priority": "1"}}
	for _, a := range []*Auth{authA, authB, authC} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
	}

	preferred := authB.ID
	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: preferred}, true, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Start a conversation about quota forecasting."}]}`)
	opts1 := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn1,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp",
		},
	}
	picked1, _, err1 := manager.pickNext(context.Background(), "openai", "gpt-5", opts1, nil)
	if err1 != nil || picked1 == nil || picked1.ID != authB.ID {
		t.Fatalf("pickNext(LCP turn1) = (%v, %v), want %s", picked1, err1, authB.ID)
	}
	if got := opts1.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey]; got == nil || got == "" {
		t.Fatalf("turn1 did not use LCP affinity path: metadata=%#v", opts1.Metadata)
	}
	if advisor.advisorCalls != 1 {
		t.Fatalf("advisor calls after LCP miss = %d, want 1", advisor.advisorCalls)
	}

	// Follow-up turn extending the same conversation prefix must hit LCP binding without calling advisor.
	preferred = authA.ID
	turn2 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Start a conversation about quota forecasting."},{"role":"assistant","content":"Sure!"},{"role":"user","content":"Continue with step two."}]}`)
	opts2 := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn2,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp",
		},
	}
	picked2, _, err2 := manager.pickNext(context.Background(), "openai", "gpt-5", opts2, nil)
	if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
		t.Fatalf("pickNext(LCP turn2 warm hit) = (%v, %v), want %s", picked2, err2, authB.ID)
	}
	if advisor.advisorCalls != 1 {
		t.Fatalf("advisor calls after LCP warm hit = %d, want 1", advisor.advisorCalls)
	}

	// Forking from the shared prefix must inherit auth-b without consulting the advisor.
	turnFork := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Start a conversation about quota forecasting."},{"role":"assistant","content":"Sure!"},{"role":"user","content":"Forked alternate branch."}]}`)
	optsFork := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turnFork,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp",
		},
	}
	pickedFork, _, errFork := manager.pickNext(context.Background(), "openai", "gpt-5", optsFork, nil)
	if errFork != nil || pickedFork == nil || pickedFork.ID != authB.ID {
		t.Fatalf("pickNext(LCP fork hit) = (%v, %v), want %s", pickedFork, errFork, authB.ID)
	}
	if advisor.advisorCalls != 1 {
		t.Fatalf("advisor calls after LCP fork hit = %d, want 1", advisor.advisorCalls)
	}

	// Quota-exhaust auth-b: LCP replacement binding must consult advisor with remaining [auth-a, auth-c] and rebind to auth-c.
	preferred = authC.ID
	bQuota := authB.Clone()
	bQuota.Quota.Exceeded = true
	bQuota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
	if _, errUpd := manager.Update(context.Background(), bQuota); errUpd != nil {
		t.Fatalf("cooldown authB: %v", errUpd)
	}
	turn3 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Start a conversation about quota forecasting."},{"role":"assistant","content":"Sure!"},{"role":"user","content":"Continue with step two."},{"role":"assistant","content":"Done."},{"role":"user","content":"Step three."}]}`)
	opts3 := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn3,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp",
		},
	}
	picked3, _, err3 := manager.pickNext(context.Background(), "openai", "gpt-5", opts3, nil)
	if err3 != nil || picked3 == nil || picked3.ID != authC.ID {
		t.Fatalf("pickNext(LCP quota replacement) = (%v, %v), want %s", picked3, err3, authC.ID)
	}
	if advisor.advisorCalls != 2 {
		t.Fatalf("advisor calls after LCP replacement = %d, want 2", advisor.advisorCalls)
	}
}

func TestSessionBindingAdvisor_Issue9109_FallbackAndCancellation(t *testing.T) {
	setup := func(t *testing.T, adviseFn func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)) (*Manager, *testBindingAdvisorScheduler) {
		t.Helper()
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		for _, a := range []*Auth{
			{ID: "fb-auth-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}},
			{ID: "fb-auth-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}},
		} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise:        adviseFn,
		}
		manager.SetPluginScheduler(advisor)
		return manager, advisor
	}

	fallbackCases := []struct {
		name   string
		advise func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
	}{
		{
			name: "abstain",
			advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
			},
		},
		{
			name: "invalid unknown id",
			advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "non-existent"}, true, nil
			},
		},
		{
			name: "reject ignored",
			advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectReason: "nope"}, true, nil
			},
		},
		{
			name: "delegate ignored",
			advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin}, true, nil
			},
		},
		{
			name: "plugin error",
			advise: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{}, false, errors.New("forecast backend unavailable")
			},
		},
	}

	for _, tc := range fallbackCases {
		t.Run(tc.name, func(t *testing.T) {
			manager, advisor := setup(t, tc.advise)
			opts := cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-" + tc.name}},
				Metadata: map[string]any{},
			}
			picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
			if errPick != nil || picked == nil || picked.ID != "fb-auth-a" {
				t.Fatalf("pickNext(%s) = (%v, %v), want fb-auth-a", tc.name, picked, errPick)
			}
			if advisor.advisorCalls != 1 {
				t.Fatalf("advisor calls = %d, want 1", advisor.advisorCalls)
			}
			if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-"+tc.name); status != "bound" || bound == nil || bound.ID != "fb-auth-a" {
				t.Fatalf("LookupSessionAffinity() = (%v, %q), want (fb-auth-a, bound)", bound, status)
			}
		})
	}

	t.Run("honors request cancellation without fallback or binding write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		manager, advisor := setup(t, func(callCtx context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			cancel()
			return pluginapi.SchedulerPickResponse{}, false, callCtx.Err()
		})
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-canceled"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(ctx, "claude", "claude-sonnet-4-5", opts, nil)
		if !errors.Is(errPick, context.Canceled) || picked != nil {
			t.Fatalf("pickNext(canceled) = (%v, %v), want (nil, context.Canceled)", picked, errPick)
		}
		if advisor.advisorCalls != 1 {
			t.Fatalf("advisor calls = %d, want 1", advisor.advisorCalls)
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-canceled"); status != "unbound" || bound != nil {
			t.Fatalf("LookupSessionAffinity(canceled) = (%v, %q), want (nil, unbound)", bound, status)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_MixedProviderAndWeightedAccounting(t *testing.T) {
	t.Run("mixed provider new binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authClaude := &Auth{ID: "mix-claude", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authOpenAI := &Auth{ID: "mix-openai", Provider: "openai", Attributes: map[string]string{"priority": "2"}}
		for _, a := range []*Auth{authClaude, authOpenAI} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, a.Provider, "shared-model")
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authOpenAI.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-mixed"}},
			Metadata: map[string]any{},
		}
		picked, _, providerKey, errPick := manager.pickNextMixed(context.Background(), []string{"claude", "openai"}, "shared-model", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authOpenAI.ID || providerKey != "openai" {
			t.Fatalf("pickNextMixed() = (%v, %q, %v), want (%s, openai, nil)", picked, providerKey, errPick, authOpenAI.ID)
		}
		if len(advisor.advisorReqs) != 1 {
			t.Fatalf("advisor req count = %d, want 1", len(advisor.advisorReqs))
		}
		gotReq := advisor.advisorReqs[0]
		if gotReq.Provider != "" || len(gotReq.Providers) != 0 || gotReq.Model != "" {
			t.Fatalf("mixed advisor req leaked extra fields = (%q, %v, %q), want empty", gotReq.Provider, gotReq.Providers, gotReq.Model)
		}
		candProviders := make([]string, 0, len(gotReq.Candidates))
		for _, cand := range gotReq.Candidates {
			candProviders = append(candProviders, cand.Provider)
		}
		if !slices.Contains(candProviders, "claude") || !slices.Contains(candProviders, "openai") {
			t.Fatalf("mixed advisor candidate providers = %v, want claude and openai", candProviders)
		}
	})

	t.Run("weighted fallback charges advised lower-tier candidate in its own tier", func(t *testing.T) {
		weighted := &WeightedRoundRobinSelector{}
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: weighted,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "w-high", Provider: "claude", Attributes: map[string]string{"priority": "10", "weight": "5"}}
		authB := &Auth{ID: "w-low-1", Provider: "claude", Attributes: map[string]string{"priority": "5", "weight": "1"}}
		authC := &Auth{ID: "w-low-2", Provider: "claude", Attributes: map[string]string{"priority": "5", "weight": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-weighted-1"}},
			Metadata: map[string]any{},
		}
		picked1, _, err1 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if err1 != nil || picked1 == nil || picked1.ID != authB.ID {
			t.Fatalf("pickNext(weighted advised) = (%v, %v), want %s", picked1, err1, authB.ID)
		}

		// Cool down high-priority authA and abstain on next session: weighted accounting must have
		// charged w-low-1 in tier 5 so the next unbound low-tier session favors under-served w-low-2.
		aCooled := authA.Clone()
		aCooled.Quota.Exceeded = true
		aCooled.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), aCooled); errUpd != nil {
			t.Fatalf("cooldown authA: %v", errUpd)
		}
		advisor.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
		}
		opts2 := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-weighted-2"}},
			Metadata: map[string]any{},
		}
		picked2, _, err2 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts2, nil)
		if err2 != nil || picked2 == nil || picked2.ID != authC.ID {
			t.Fatalf("pickNext(weighted next after advised charge) = (%v, %v), want %s", picked2, err2, authC.ID)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_FullSchedulerPrecedenceAndHardExclusions(t *testing.T) {
	setup := func(t *testing.T) (*Manager, *testBindingAdvisorScheduler) {
		t.Helper()
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		for _, a := range []*Auth{
			{ID: "prec-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}},
			{ID: "prec-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}},
			{ID: "prec-c", Provider: "claude", Attributes: map[string]string{"priority": "1"}},
		} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		sched := &testBindingAdvisorScheduler{
			fullActive:    true,
			advisorActive: true,
		}
		manager.SetPluginScheduler(sched)
		return manager, sched
	}

	t.Run("full scheduler handles request and suppresses advisor and affinity lookup", func(t *testing.T) {
		manager, sched := setup(t)
		sched.fullPick = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "prec-a"}, true, nil
		}
		sched.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "prec-c"}, true, nil
		}

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-prec-1"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != "prec-a" {
			t.Fatalf("pickNext() = (%v, %v), want prec-a", picked, errPick)
		}
		if sched.fullCalls != 1 || sched.advisorCalls != 0 {
			t.Fatalf("calls (full=%d, advisor=%d), want (1, 0)", sched.fullCalls, sched.advisorCalls)
		}
		if found, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-prec-1"); status != "unsupported" || found != nil {
			t.Fatalf("LookupSessionAffinity() = (%v, %q), want (nil, unsupported)", found, status)
		}
	})

	t.Run("hard exclusions from full scheduler remain authoritative over advisor", func(t *testing.T) {
		manager, sched := setup(t)
		sched.fullPick = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{
				Handled:           false,
				ExcludeCandidates: []string{"prec-a"},
			}, false, nil
		}
		sched.advise = func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, cand := range req.Candidates {
				if cand.ID == "prec-a" {
					t.Errorf("hard-excluded candidate prec-a was offered to advisor")
				}
			}
			// Try suggesting the excluded ID; host must reject it and fall back to prec-b.
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "prec-a"}, true, nil
		}

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-hard-excl"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != "prec-b" {
			t.Fatalf("pickNext() = (%v, %v), want prec-b", picked, errPick)
		}
		if sched.advisorCalls != 1 {
			t.Fatalf("advisor calls = %d, want 1", sched.advisorCalls)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_SchedulerStateChecksOutsideManagerLock(t *testing.T) {
	setup := func(t *testing.T, providers []string) (*Manager, *Auth, *testBindingAdvisorScheduler) {
		t.Helper()
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		var firstAuth *Auth
		for idx, prov := range providers {
			manager.RegisterExecutor(&schedulerTestExecutor{provider: prov})
			a1 := &Auth{ID: prov + "-lock-a", Provider: prov, Attributes: map[string]string{"priority": "10"}}
			a2 := &Auth{ID: prov + "-lock-b", Provider: prov, Attributes: map[string]string{"priority": "5"}}
			if idx == 0 {
				firstAuth = a1
			}
			for _, a := range []*Auth{a1, a2} {
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("register %s: %v", a.ID, errReg)
				}
				registerTestAdvisorModel(t, a.ID, prov, "lock-model")
			}
		}

		// Calling manager.Update acquires m.mu.Lock() (write lock), which deadlocks
		// if HasScheduler or HasSessionBindingAdvisor is ever invoked while m.mu.RLock() is held.
		mutateManager := func() {
			updated := firstAuth.Clone()
			if updated.Metadata == nil {
				updated.Metadata = map[string]any{}
			}
			updated.Metadata["touched"] = true
			if _, errUpd := manager.Update(context.Background(), updated); errUpd != nil {
				t.Errorf("manager.Update inside scheduler state hook failed: %v", errUpd)
			}
		}

		advisor := &testBindingAdvisorScheduler{
			advisorActive:  true,
			onHasScheduler: mutateManager,
			onHasAdvisor:   mutateManager,
			advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[len(req.Candidates)-1].ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)
		return manager, firstAuth, advisor
	}

	t.Run("single provider rebind-on never does not deadlock", func(t *testing.T) {
		manager, _, _ := setup(t, []string{"claude"})
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-lock-single"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "lock-model", opts, nil)
		if errPick != nil || picked == nil {
			t.Fatalf("pickNext(single) = (%v, %v), want non-nil auth", picked, errPick)
		}
	})

	t.Run("mixed provider rebind-on never does not deadlock", func(t *testing.T) {
		manager, _, _ := setup(t, []string{"claude", "openai"})
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-lock-mixed"}},
			Metadata: map[string]any{},
		}
		picked, _, _, errPick := manager.pickNextMixed(context.Background(), []string{"claude", "openai"}, "lock-model", opts, nil)
		if errPick != nil || picked == nil {
			t.Fatalf("pickNextMixed() = (%v, %v), want non-nil auth", picked, errPick)
		}
	})
}

func TestSessionBindingAdvisor_Issue9109_SlowAdvisorDoesNotOverwriteConcurrentBinding(t *testing.T) {
	t.Run("explicit fill-first rebind-on never adopts concurrent binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "race-exp-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "race-exp-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				if myCall == 1 {
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		optsA := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-never"}},
			Metadata: map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Request B arrives while Request A is blocked in advisor and binds the session to authA.
		optsB := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-never"}},
			Metadata: map[string]any{},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(reqB) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authA.ID {
			t.Fatalf("pickNext(reqA after concurrent bind) = (%v, %v), want adopted %s", resA.auth, resA.err, authA.ID)
		}
		if xa, _ := optsA.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
			t.Fatalf("reqA should not mark CrossAccountFailover when adopting clean concurrent binding")
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-race-never"); status != "bound" || bound == nil || bound.ID != authA.ID {
			t.Fatalf("LookupSessionAffinity() = (%v, %q), want (%s, bound)", bound, status, authA.ID)
		}
	})

	t.Run("explicit rebind-on never refuses failover when concurrently bound auth is excluded for slow request", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "race-excl-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "race-excl-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "race-excl-c", Provider: "claude", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				if myCall == 1 {
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		optsA := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-never-excl"}},
			Metadata: map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			// Request A already excluded authA via tried map, leaving [authB, authC].
			picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsA, map[string]struct{}{authA.ID: {}})
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Request B binds the session to authA while Request A is blocked in advisor.
		optsB := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-never-excl"}},
			Metadata: map[string]any{},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(reqB) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.auth != nil || resA.err == nil {
			t.Fatalf("pickNext(reqA with excluded concurrently bound auth under never) = (%v, %v), want (nil, error)", resA.auth, resA.err)
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-race-never-excl"); status != "bound" || bound == nil || bound.ID != authA.ID {
			t.Fatalf("LookupSessionAffinity() = (%v, %q), want preserved (%s, bound)", bound, status, authA.ID)
		}
	})

	t.Run("explicit weighted adoption rolls back speculative reservation and charges adopted auth", func(t *testing.T) {
		weighted := &WeightedRoundRobinSelector{}
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: weighted,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "race-w-a", Provider: "claude", Attributes: map[string]string{"priority": "10", "weight": "1"}}
		authB := &Auth{ID: "race-w-b", Provider: "claude", Attributes: map[string]string{"priority": "10", "weight": "1"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				if myCall == 1 {
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
				if myCall == 2 {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
				}
				// Abstain on follow-up unbound session so weighted selector decides.
				return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		optsA := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-w"}},
			Metadata: map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		optsB := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-w"}},
			Metadata: map[string]any{},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(reqB) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authA.ID {
			t.Fatalf("pickNext(reqA) = (%v, %v), want adopted %s", resA.auth, resA.err, authA.ID)
		}

		// Both reqB and reqA ran on authA (2 picks on authA, 0 on authB).
		// With equal weights 1:1, the next two unbound picks must both favor under-served authB
		// (proving authB was NOT charged by reqA's speculative reservation).
		for i := 0; i < 2; i++ {
			nextOpts := cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-race-w-check-" + string(rune('1'+i))}},
				Metadata: map[string]any{},
			}
			pickedNext, _, errNext := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", nextOpts, nil)
			if errNext != nil || pickedNext == nil || pickedNext.ID != authB.ID {
				t.Fatalf("pickNext(balance check %d) = (%v, %v), want %s", i, pickedNext, errNext, authB.ID)
			}
		}
	})

	t.Run("LCP prefix fill-first rebind-on never adopts concurrent binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "race-lcp-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "race-lcp-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				if myCall == 1 {
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Concurrent LCP binding test."}]}`)
		optsA := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn1,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-race",
			},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		optsB := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn1,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-race",
			},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "openai", "gpt-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(LCP reqB) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authA.ID {
			t.Fatalf("pickNext(LCP reqA after concurrent bind) = (%v, %v), want adopted %s", resA.auth, resA.err, authA.ID)
		}
		if xa, _ := optsA.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
			t.Fatalf("LCP reqA should not mark CrossAccountFailover when adopting clean concurrent binding")
		}

		// Follow-up turn extending the prefix must still route to authA with zero new advisor calls.
		turn2 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Concurrent LCP binding test."},{"role":"assistant","content":"Ack."},{"role":"user","content":"Follow-up turn."}]}`)
		optsFollow := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn2,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-race",
			},
		}
		pickedFollow, _, errFollow := manager.pickNext(context.Background(), "openai", "gpt-5", optsFollow, nil)
		if errFollow != nil || pickedFollow == nil || pickedFollow.ID != authA.ID {
			t.Fatalf("pickNext(LCP follow-up) = (%v, %v), want %s", pickedFollow, errFollow, authA.ID)
		}
		advisor.mu.Lock()
		gotCalls := advisor.advisorCalls
		advisor.mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("advisor calls = %d, want 2 (no third call on follow-up hit)", gotCalls)
		}
	})

	t.Run("explicit fallback key (prompt_cache_key + conversation) adopts concurrent conversation binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "race-fb-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "race-fb-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				if myCall == 1 {
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		// Request A carries both prompt_cache_key (primary) and conversation.id (fallback key).
		optsA := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-race-1","conversation":{"id":"conv-race-shared"}}`),
			Metadata:        map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Request B carries only conversation.id and binds it to authA while Request A is blocked.
		optsB := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-race-shared"}}`),
			Metadata:        map[string]any{},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "openai", "gpt-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(reqB conversation) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authA.ID {
			t.Fatalf("pickNext(reqA after concurrent fallback bind) = (%v, %v), want adopted %s", resA.auth, resA.err, authA.ID)
		}
		if xa, _ := optsA.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
			t.Fatalf("reqA should not mark CrossAccountFailover when adopting concurrent conversation binding")
		}

		// Follow-up conversation-only request must still hit authA with zero new advisor calls.
		optsCheck := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-race-shared"}}`),
			Metadata:        map[string]any{},
		}
		pickedCheck, _, errCheck := manager.pickNext(context.Background(), "openai", "gpt-5", optsCheck, nil)
		if errCheck != nil || pickedCheck == nil || pickedCheck.ID != authA.ID {
			t.Fatalf("pickNext(conversation check) = (%v, %v), want %s", pickedCheck, errCheck, authA.ID)
		}
		advisor.mu.Lock()
		gotCalls := advisor.advisorCalls
		advisor.mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("advisor calls = %d, want 2", gotCalls)
		}
	})

	t.Run("LCP dual-namespace mixed Antigravity and Claude replacement does not clobber concurrent model namespace binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "antigravity"})
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		ag1 := &Auth{ID: "dual-ag-1", Provider: "antigravity", Attributes: map[string]string{"priority": "10"}}
		ag2 := &Auth{ID: "dual-ag-2", Provider: "antigravity", Attributes: map[string]string{"priority": "5"}}
		cl1 := &Auth{ID: "dual-cl-1", Provider: "claude", Attributes: map[string]string{"priority": "2"}}
		for _, a := range []*Auth{ag1, ag2, cl1} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, a.Provider, "claude-sonnet-4-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				switch myCall {
				case 1:
					// Initial bind goes to ag1 (writes both agNamespace and model namespace).
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ag1.ID}, true, nil
				case 2:
					// Request A replacement wants ag2 (primaryTargetNS=agNamespace, mirror=model namespace).
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ag2.ID}, true, nil
				default:
					// Request B replacement binds model namespace to cl1 (non-AG).
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: cl1.ID}, true, nil
				}
			},
		}
		manager.SetPluginScheduler(advisor)

		providers := []string{"antigravity", "claude"}
		turn1 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"System."},{"role":"user","content":"Dual namespace race test."}]}`)
		optsSeed := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn1,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		pickedSeed, _, _, errSeed := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsSeed, nil)
		if errSeed != nil || pickedSeed == nil || pickedSeed.ID != ag1.ID {
			t.Fatalf("pickNextMixed(seed) = (%v, %v), want %s", pickedSeed, errSeed, ag1.ID)
		}

		// Quota-exhaust ag1 so replacement is triggered.
		ag1Quota := ag1.Clone()
		ag1Quota.Quota.Exceeded = true
		ag1Quota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), ag1Quota); errUpd != nil {
			t.Fatalf("quota exhaust ag1: %v", errUpd)
		}

		turn2 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"System."},{"role":"user","content":"Dual namespace race test."},{"role":"assistant","content":"Ok."},{"role":"user","content":"Turn two."}]}`)
		optsA := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn2,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, _, errPick := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Request B rebinds the model namespace to non-Antigravity cl1 while Request A is blocked.
		optsB := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn2,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		pickedB, _, _, errB := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != cl1.ID {
			t.Fatalf("pickNextMixed(reqB) = (%v, %v), want %s", pickedB, errB, cl1.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != cl1.ID {
			t.Fatalf("pickNextMixed(reqA after concurrent model-ns bind) = (%v, %v), want adopted %s", resA.auth, resA.err, cl1.ID)
		}

		// Follow-up turn must still resolve to cl1 (not overwritten by ag2).
		turn3 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"System."},{"role":"user","content":"Dual namespace race test."},{"role":"assistant","content":"Ok."},{"role":"user","content":"Turn two."},{"role":"assistant","content":"Done."},{"role":"user","content":"Turn three."}]}`)
		optsFollow := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn3,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		pickedFollow, _, _, errFollow := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsFollow, nil)
		if errFollow != nil || pickedFollow == nil || pickedFollow.ID != cl1.ID {
			t.Fatalf("pickNextMixed(follow-up) = (%v, %v), want %s", pickedFollow, errFollow, cl1.ID)
		}

		// Consecutive rebind when both namespaces hold distinct quota-exhausted bindings
		// (agNamespace still has ag1, model namespace has cl1): must converge cleanly without
		// ping-ponging and persist the new binding to ag2.
		cl2 := &Auth{ID: "dual-cl-2", Provider: "claude", Attributes: map[string]string{"priority": "1"}}
		if _, errReg := manager.Register(context.Background(), cl2); errReg != nil {
			t.Fatalf("register %s: %v", cl2.ID, errReg)
		}
		registerTestAdvisorModel(t, cl2.ID, cl2.Provider, "claude-sonnet-4-5")

		cl1Quota := cl1.Clone()
		cl1Quota.Quota.Exceeded = true
		cl1Quota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), cl1Quota); errUpd != nil {
			t.Fatalf("quota exhaust cl1: %v", errUpd)
		}

		advisor.mu.Lock()
		advisor.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ag2.ID}, true, nil
		}
		advisor.mu.Unlock()

		turn4 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"System."},{"role":"user","content":"Dual namespace race test."},{"role":"assistant","content":"Ok."},{"role":"user","content":"Turn two."},{"role":"assistant","content":"Done."},{"role":"user","content":"Turn three."},{"role":"assistant","content":"Next."},{"role":"user","content":"Turn four."}]}`)
		optsRebind2 := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn4,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		pickedRebind2, _, _, errRebind2 := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsRebind2, nil)
		if errRebind2 != nil || pickedRebind2 == nil || pickedRebind2.ID != ag2.ID {
			t.Fatalf("pickNextMixed(second rebind across distinct dead bindings) = (%v, %v), want %s", pickedRebind2, errRebind2, ag2.ID)
		}

		// Verify the binding was actually persisted (follow-up turn hits ag2 with zero new advisor calls).
		advisor.mu.Lock()
		callsBeforeVerify := advisor.advisorCalls
		advisor.advise = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: cl2.ID}, true, nil
		}
		advisor.mu.Unlock()

		turn5 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"System."},{"role":"user","content":"Dual namespace race test."},{"role":"assistant","content":"Ok."},{"role":"user","content":"Turn two."},{"role":"assistant","content":"Done."},{"role":"user","content":"Turn three."},{"role":"assistant","content":"Next."},{"role":"user","content":"Turn four."},{"role":"assistant","content":"Persisted."},{"role":"user","content":"Turn five."}]}`)
		optsVerify := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn5,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-dual-ns",
			},
		}
		pickedVerify, _, _, errVerify := manager.pickNextMixed(context.Background(), providers, "claude-sonnet-4-5", optsVerify, nil)
		if errVerify != nil || pickedVerify == nil || pickedVerify.ID != ag2.ID {
			t.Fatalf("pickNextMixed(verify persisted second rebind) = (%v, %v), want %s", pickedVerify, errVerify, ag2.ID)
		}
		advisor.mu.Lock()
		callsAfterVerify := advisor.advisorCalls
		advisor.mu.Unlock()
		if callsAfterVerify != callsBeforeVerify {
			t.Fatalf("advisor calls after persisted second rebind = %d, want %d", callsAfterVerify, callsBeforeVerify)
		}
	})

	t.Run("explicit dual concurrent bindings preserve both primary and fallback bindings without overwrite", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "dual-exp-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "dual-exp-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "dual-exp-c", Provider: "openai", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				switch myCall {
				case 1:
					// Request A carries both prompt_cache_key and conversation.id and blocks.
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, nil
				case 2:
					// Request B binds prompt_cache_key -> authA.
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
				default:
					// Request C binds conversation.id -> authB.
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
			},
		}
		manager.SetPluginScheduler(advisor)

		optsA := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-dual-preserve","conversation":{"id":"conv-dual-preserve"}}`),
			Metadata:        map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Request B binds prompt_cache_key -> authA.
		optsB := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-dual-preserve"}`),
			Metadata:        map[string]any{},
		}
		pickedB, _, errB := manager.pickNext(context.Background(), "openai", "gpt-5", optsB, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authA.ID {
			t.Fatalf("pickNext(reqB pck) = (%v, %v), want %s", pickedB, errB, authA.ID)
		}

		// Request C binds conversation.id -> authB.
		optsC := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-dual-preserve"}}`),
			Metadata:        map[string]any{},
		}
		pickedC, _, errC := manager.pickNext(context.Background(), "openai", "gpt-5", optsC, nil)
		if errC != nil || pickedC == nil || pickedC.ID != authB.ID {
			t.Fatalf("pickNext(reqC conv) = (%v, %v), want %s", pickedC, errC, authB.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authA.ID {
			t.Fatalf("pickNext(reqA adopting pck) = (%v, %v), want %s", resA.auth, resA.err, authA.ID)
		}

		// Both concurrent bindings must survive untouched: pck -> authA and conv -> authB.
		pickedCheckPCK, _, errCheckPCK := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-dual-preserve"}`),
			Metadata:        map[string]any{},
		}, nil)
		if errCheckPCK != nil || pickedCheckPCK == nil || pickedCheckPCK.ID != authA.ID {
			t.Fatalf("pickNext(check pck) = (%v, %v), want preserved %s", pickedCheckPCK, errCheckPCK, authA.ID)
		}

		pickedCheckConv, _, errCheckConv := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-dual-preserve"}}`),
			Metadata:        map[string]any{},
		}, nil)
		if errCheckConv != nil || pickedCheckConv == nil || pickedCheckConv.ID != authB.ID {
			t.Fatalf("pickNext(check conv) = (%v, %v), want preserved %s", pickedCheckConv, errCheckConv, authB.ID)
		}
	})

	t.Run("explicit consecutive rebind across distinct dead primary and fallback bindings converges", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		auth1 := &Auth{ID: "rebind-exp-1", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		auth2 := &Auth{ID: "rebind-exp-2", Provider: "openai", Attributes: map[string]string{"priority": "8"}}
		auth3 := &Auth{ID: "rebind-exp-3", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		auth4 := &Auth{ID: "rebind-exp-4", Provider: "openai", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{auth1, auth2, auth3, auth4} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		preferred := auth1.ID
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: preferred}, true, nil
			},
		}
		manager.SetPluginScheduler(advisor)

		// Bind pck -> auth1 and conv -> auth2 separately.
		if p, _, errP := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-dead-pair"}`),
			Metadata:        map[string]any{},
		}, nil); errP != nil || p == nil || p.ID != auth1.ID {
			t.Fatalf("seed pck = (%v, %v), want %s", p, errP, auth1.ID)
		}
		preferred = auth2.ID
		if p, _, errP := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-dead-pair"}}`),
			Metadata:        map[string]any{},
		}, nil); errP != nil || p == nil || p.ID != auth2.ID {
			t.Fatalf("seed conv = (%v, %v), want %s", p, errP, auth2.ID)
		}

		// Quota-exhaust both auth1 and auth2.
		for _, dead := range []*Auth{auth1, auth2} {
			q := dead.Clone()
			q.Quota.Exceeded = true
			q.Quota.NextRecoverAt = time.Now().Add(time.Hour)
			if _, errUpd := manager.Update(context.Background(), q); errUpd != nil {
				t.Fatalf("quota exhaust %s: %v", dead.ID, errUpd)
			}
		}

		// Request carrying both pck and conv must converge and rebind both to auth3.
		preferred = auth3.ID
		pRebind, _, errRebind := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-dead-pair","conversation":{"id":"conv-dead-pair"}}`),
			Metadata:        map[string]any{},
		}, nil)
		if errRebind != nil || pRebind == nil || pRebind.ID != auth3.ID {
			t.Fatalf("rebind across distinct dead primary+fallback = (%v, %v), want %s", pRebind, errRebind, auth3.ID)
		}

		// Reversing hint must still hit persisted auth3 on both pck and conv with zero new advisor calls.
		preferred = auth4.ID
		callsBefore := advisor.advisorCalls
		for _, payload := range []string{
			`{"prompt_cache_key":"pck-dead-pair"}`,
			`{"conversation":{"id":"conv-dead-pair"}}`,
		} {
			pCheck, _, errCheck := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
				OriginalRequest: []byte(payload),
				Metadata:        map[string]any{},
			}, nil)
			if errCheck != nil || pCheck == nil || pCheck.ID != auth3.ID {
				t.Fatalf("follow-up %s = (%v, %v), want persisted %s", payload, pCheck, errCheck, auth3.ID)
			}
		}
		if advisor.advisorCalls != callsBefore {
			t.Fatalf("advisor calls after persisted rebind = %d, want %d", advisor.advisorCalls, callsBefore)
		}
	})

	t.Run("explicit adoption of concurrent fallback binding replaces quota-exhausted primary binding", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "adopt-rep-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "adopt-rep-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "adopt-rep-c", Provider: "openai", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		reqAEntered := make(chan struct{})
		releaseReqA := make(chan struct{})
		var callSeq sync.Mutex
		calls := 0
		advisor := &testBindingAdvisorScheduler{
			advisorActive: true,
			advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				callSeq.Lock()
				calls++
				myCall := calls
				callSeq.Unlock()
				switch myCall {
				case 1:
					// Seed pck -> authA.
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil
				case 2:
					// Request A (pck + conv) replacing quota-exhausted authA blocks wanting authC.
					close(reqAEntered)
					<-releaseReqA
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, nil
				default:
					// Request B binds conv -> authB while Request A is blocked.
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				}
			},
		}
		manager.SetPluginScheduler(advisor)

		// Step 1: bind prompt_cache_key -> authA.
		if p, _, errP := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-adopt-replace"}`),
			Metadata:        map[string]any{},
		}, nil); errP != nil || p == nil || p.ID != authA.ID {
			t.Fatalf("seed pck = (%v, %v), want %s", p, errP, authA.ID)
		}

		// Step 2: quota-exhaust authA so primary binding is replaceable under rebind-on: quota.
		aQuota := authA.Clone()
		aQuota.Quota.Exceeded = true
		aQuota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), aQuota); errUpd != nil {
			t.Fatalf("quota exhaust authA: %v", errUpd)
		}

		// Step 3: Request A carries both pck and conv, enters replacement advisor.
		optsA := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"prompt_cache_key":"pck-adopt-replace","conversation":{"id":"conv-adopt-replace"}}`),
			Metadata:        map[string]any{},
		}
		type pickRes struct {
			auth *Auth
			err  error
		}
		doneA := make(chan pickRes, 1)
		go func() {
			picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", optsA, nil)
			doneA <- pickRes{auth: picked, err: errPick}
		}()

		<-reqAEntered

		// Step 4: Request B concurrently binds conversation.id -> authB.
		pickedB, _, errB := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"conversation":{"id":"conv-adopt-replace"}}`),
			Metadata:        map[string]any{},
		}, nil)
		if errB != nil || pickedB == nil || pickedB.ID != authB.ID {
			t.Fatalf("pickNext(reqB conv) = (%v, %v), want %s", pickedB, errB, authB.ID)
		}

		close(releaseReqA)
		resA := <-doneA
		if resA.err != nil || resA.auth == nil || resA.auth.ID != authB.ID {
			t.Fatalf("pickNext(reqA adopting conv->authB) = (%v, %v), want %s", resA.auth, resA.err, authB.ID)
		}

		// Step 5: both pck-only and conv-only follow-ups must hit authB with zero new advisor calls.
		advisor.mu.Lock()
		callsBeforeFollow := advisor.advisorCalls
		advisor.mu.Unlock()
		for _, payload := range []string{
			`{"prompt_cache_key":"pck-adopt-replace"}`,
			`{"conversation":{"id":"conv-adopt-replace"}}`,
		} {
			pFollow, _, errFollow := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
				OriginalRequest: []byte(payload),
				Metadata:        map[string]any{},
			}, nil)
			if errFollow != nil || pFollow == nil || pFollow.ID != authB.ID {
				t.Fatalf("follow-up %s = (%v, %v), want %s", payload, pFollow, errFollow, authB.ID)
			}
		}
		advisor.mu.Lock()
		callsAfterFollow := advisor.advisorCalls
		advisor.mu.Unlock()
		if callsAfterFollow != callsBeforeFollow {
			t.Fatalf("advisor calls after follow-ups = %d, want %d (primary binding was not updated)", callsAfterFollow, callsBeforeFollow)
		}
	})
}

type recordedBindingOutcome struct {
	result      string
	selectionID string
}

var _ PluginSessionBindingOutcomeAdvisor = (*testOutcomeAdvisorScheduler)(nil)

type testOutcomeAdvisorScheduler struct {
	*testBindingAdvisorScheduler
	mu            sync.Mutex
	adviseOutcome func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error)
	outcomes      []recordedBindingOutcome
}

func (s *testOutcomeAdvisorScheduler) AdviseSessionBindingWithOutcome(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
	s.mu.Lock()
	fn := s.adviseOutcome
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	resp, handled, errAdvise := s.AdviseSessionBinding(ctx, req)
	if errAdvise != nil || !handled || !resp.Handled {
		return resp, handled, nil, errAdvise
	}
	return resp, handled, func(result string, selectionID string) {
		s.mu.Lock()
		s.outcomes = append(s.outcomes, recordedBindingOutcome{result: result, selectionID: selectionID})
		s.mu.Unlock()
	}, nil
}

func TestAdviseSessionBindingHostCommit(t *testing.T) {
	first := &Auth{ID: "first", Provider: "Claude", Attributes: map[string]string{"priority": "5"}, Metadata: map[string]any{"private": true}}
	second := &Auth{ID: "second", Provider: "codex"}
	candidates := []*Auth{nil, first, {}, second}
	s := &testOutcomeAdvisorScheduler{testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true}}
	s.advise = func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		if len(req.Candidates) != 2 || req.Candidates[0].Provider != "claude" || req.Candidates[0].Priority != 5 ||
			req.Candidates[0].Attributes != nil || req.Candidates[0].Metadata != nil {
			t.Fatal("advisor received unfiltered candidate data")
		}
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: " second "}, true, nil
	}
	meta := map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "first"}
	request := SessionBindingRequest{Candidates: candidates, Metadata: meta}
	if a, err := AdviseSessionBinding(t.Context(), s, request); err != nil || a.Called {
		t.Fatalf("unexpected pinned advice: %+v %v", a, err)
	}
	delete(meta, cliproxyexecutor.PinnedAuthMetadataKey)
	request.PreserveBinding = true
	if preserved, errPreserve := AdviseSessionBinding(t.Context(), s, request); errPreserve != nil || preserved.Called {
		t.Fatalf("unexpected preserved binding advice: %+v %v", preserved, errPreserve)
	}
	request.PreserveBinding = false
	a, err := AdviseSessionBinding(t.Context(), s, request)
	if err != nil || !a.Called || a.Auth != second || len(s.outcomes) != 0 {
		t.Fatalf("expected speculative selection: %+v %v", a, err)
	}
	copyAdvice := a
	a.Finish(meta, SessionBindingOutcome{Superseded: true, PropagateSelectionID: true})
	copyAdvice.Finish(meta, SessionBindingOutcome{Bound: true})
	if len(s.outcomes) != 1 || s.outcomes[0].result != pluginapi.SessionBindingOutcomeSuperseded ||
		s.outcomes[0].selectionID == "" || meta[cliproxyexecutor.SelectionIDMetadataKey] != s.outcomes[0].selectionID {
		t.Fatalf("unexpected terminal outcomes: %+v", s.outcomes)
	}
	s.advise = func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		req.Candidates[0].ID = "excluded"
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "excluded"}, true, nil
	}
	rejected, errReject := AdviseSessionBinding(t.Context(), s, request)
	if errReject != nil || !rejected.Called || rejected.Auth != nil {
		t.Fatal("accepted a recommendation outside the original candidate set")
	}
	rejected.Finish(meta, SessionBindingOutcome{})
	if len(s.outcomes) != 1 {
		t.Fatal("invalid recommendation reported an outcome")
	}
}

func TestSessionBindingAdvisor_Issue9120_ExplicitConcurrentSameBAndWarmHit(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

	authA := &Auth{ID: "outcome-exp-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
	authB := &Auth{ID: "outcome-exp-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
	for _, a := range []*Auth{authA, authB} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
	}

	req1Entered := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var callMu sync.Mutex
	calls := 0
	var req1Outcome, req2Outcome recordedBindingOutcome
	var req1Got, req2Got bool
	advisor := &testOutcomeAdvisorScheduler{
		testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true},
	}
	advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
		callMu.Lock()
		calls++
		seq := calls
		callMu.Unlock()
		if seq == 1 {
			close(req1Entered)
			<-releaseReq1
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, func(result string, selectionID string) {
				callMu.Lock()
				req1Outcome = recordedBindingOutcome{result: result, selectionID: selectionID}
				req1Got = true
				callMu.Unlock()
			}, nil
		}
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, func(result string, selectionID string) {
			callMu.Lock()
			req2Outcome = recordedBindingOutcome{result: result, selectionID: selectionID}
			req2Got = true
			callMu.Unlock()
		}, nil
	}
	manager.SetPluginScheduler(advisor)

	opts1 := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-issue9120-exp"}},
		Metadata: map[string]any{},
	}
	type pickRes struct {
		auth *Auth
		err  error
	}
	done1 := make(chan pickRes, 1)
	go func() {
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts1, nil)
		done1 <- pickRes{auth: picked, err: errPick}
	}()

	select {
	case <-req1Entered:
	case res1 := <-done1:
		t.Fatalf("AdviseSessionBindingWithOutcome was not invoked; req1 finished early with auth=%v err=%v", res1.auth, res1.err)
	}

	// Second request finishes first and creates the binding to authB.
	opts2 := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-issue9120-exp"}},
		Metadata: map[string]any{},
	}
	picked2, _, err2 := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts2, nil)
	if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
		t.Fatalf("pickNext(req2) = (%v, %v), want %s", picked2, err2, authB.ID)
	}

	// First request resumes and adopts the concurrent binding to authB.
	close(releaseReq1)
	res1 := <-done1
	if res1.err != nil || res1.auth == nil || res1.auth.ID != authB.ID {
		t.Fatalf("pickNext(req1) = (%v, %v), want %s", res1.auth, res1.err, authB.ID)
	}

	// Warm follow-up skips advisor and emits no event.
	optsWarm := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-issue9120-exp"}},
		Metadata: map[string]any{},
	}
	pickedWarm, _, errWarm := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", optsWarm, nil)
	if errWarm != nil || pickedWarm == nil || pickedWarm.ID != authB.ID {
		t.Fatalf("pickNext(warm) = (%v, %v), want %s", pickedWarm, errWarm, authB.ID)
	}

	callMu.Lock()
	defer callMu.Unlock()
	if calls != 2 {
		t.Fatalf("advisor calls = %d, want 2 (warm hit must stay silent)", calls)
	}
	if !req2Got || req2Outcome.result != pluginapi.SessionBindingOutcomeApplied {
		t.Fatalf("req2 outcome = (%v, %+v), want applied", req2Got, req2Outcome)
	}
	if !req1Got || req1Outcome.result != pluginapi.SessionBindingOutcomeSuperseded {
		t.Fatalf("req1 outcome = (%v, %+v), want superseded", req1Got, req1Outcome)
	}
	selID2, _ := opts2.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	selID1, _ := opts1.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	selIDWarm, _ := optsWarm.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	if selID2 == "" || req2Outcome.selectionID != selID2 {
		t.Fatalf("req2 selection_id = (%q, meta=%q), want matching non-empty ID", req2Outcome.selectionID, selID2)
	}
	if selID1 == "" || req1Outcome.selectionID != selID1 || selID1 == selID2 {
		t.Fatalf("req1 selection_id = (%q, meta=%q, req2=%q), want distinct matching non-empty ID", req1Outcome.selectionID, selID1, selID2)
	}
	if selIDWarm != "" {
		t.Fatalf("warm follow-up selection_id = %q, want empty", selIDWarm)
	}
}

func TestSessionBindingAdvisor_Issue9120_LCPConcurrentSameBAndWarmHit(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

	authA := &Auth{ID: "outcome-lcp-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
	authB := &Auth{ID: "outcome-lcp-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
	for _, a := range []*Auth{authA, authB} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
	}

	req1Entered := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var callMu sync.Mutex
	calls := 0
	var req1Outcome, req2Outcome recordedBindingOutcome
	var req1Got, req2Got bool
	advisor := &testOutcomeAdvisorScheduler{
		testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true},
	}
	advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
		callMu.Lock()
		calls++
		seq := calls
		callMu.Unlock()
		if seq == 1 {
			close(req1Entered)
			<-releaseReq1
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, func(result string, selectionID string) {
				callMu.Lock()
				req1Outcome = recordedBindingOutcome{result: result, selectionID: selectionID}
				req1Got = true
				callMu.Unlock()
			}, nil
		}
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, func(result string, selectionID string) {
			callMu.Lock()
			req2Outcome = recordedBindingOutcome{result: result, selectionID: selectionID}
			req2Got = true
			callMu.Unlock()
		}, nil
	}
	manager.SetPluginScheduler(advisor)

	turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Race LCP same B recommendation."}]}`)
	opts1 := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn1,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-9120",
		},
	}
	type pickRes struct {
		auth *Auth
		err  error
	}
	done1 := make(chan pickRes, 1)
	go func() {
		picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", opts1, nil)
		done1 <- pickRes{auth: picked, err: errPick}
	}()

	select {
	case <-req1Entered:
	case res1 := <-done1:
		t.Fatalf("req1 finished early without entering advisor: auth=%v err=%v", res1.auth, res1.err)
	}

	// Second request finishes first and creates the LCP binding to authB.
	opts2 := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn1,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-9120",
		},
	}
	picked2, _, err2 := manager.pickNext(context.Background(), "openai", "gpt-5", opts2, nil)
	if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
		t.Fatalf("pickNext(LCP req2) = (%v, %v), want %s", picked2, err2, authB.ID)
	}

	// First request resumes and adopts the concurrent LCP binding to authB.
	close(releaseReq1)
	res1 := <-done1
	if res1.err != nil || res1.auth == nil || res1.auth.ID != authB.ID {
		t.Fatalf("pickNext(LCP req1) = (%v, %v), want %s", res1.auth, res1.err, authB.ID)
	}

	// Warm LCP follow-up extending the same prefix skips advisor and emits no event.
	turn2 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Race LCP same B recommendation."},{"role":"assistant","content":"Done."},{"role":"user","content":"Follow up."}]}`)
	optsWarm := cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAI,
		OriginalRequest: turn2,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-9120",
		},
	}
	pickedWarm, _, errWarm := manager.pickNext(context.Background(), "openai", "gpt-5", optsWarm, nil)
	if errWarm != nil || pickedWarm == nil || pickedWarm.ID != authB.ID {
		t.Fatalf("pickNext(LCP warm) = (%v, %v), want %s", pickedWarm, errWarm, authB.ID)
	}

	callMu.Lock()
	defer callMu.Unlock()
	if calls != 2 {
		t.Fatalf("advisor calls = %d, want 2 (warm LCP hit must stay silent)", calls)
	}
	if !req2Got || req2Outcome.result != pluginapi.SessionBindingOutcomeApplied {
		t.Fatalf("LCP req2 outcome = (%v, %+v), want applied", req2Got, req2Outcome)
	}
	if !req1Got || req1Outcome.result != pluginapi.SessionBindingOutcomeSuperseded {
		t.Fatalf("LCP req1 outcome = (%v, %+v), want superseded", req1Got, req1Outcome)
	}
	selID2, _ := opts2.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	selID1, _ := opts1.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	selIDWarm, _ := optsWarm.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	if selID2 == "" || req2Outcome.selectionID != selID2 {
		t.Fatalf("LCP req2 selection_id = (%q, meta=%q), want matching non-empty ID", req2Outcome.selectionID, selID2)
	}
	if selID1 == "" || req1Outcome.selectionID != selID1 || selID1 == selID2 {
		t.Fatalf("LCP req1 selection_id = (%q, meta=%q, req2=%q), want distinct matching non-empty ID", req1Outcome.selectionID, selID1, selID2)
	}
	if selIDWarm != "" {
		t.Fatalf("LCP warm follow-up selection_id = %q, want empty", selIDWarm)
	}
}

func TestSessionBindingAdvisor_Issue9120_ReplacementSkippedWritesCancellationAbstentionAndParity(t *testing.T) {
	t.Run("explicit replacement reports applied", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "rep-exp-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "rep-exp-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "rep-exp-c", Provider: "claude", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		// Seed initial binding to authA without advisor.
		seedOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-rep-exp"}},
			Metadata: map[string]any{},
		}
		if picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", seedOpts, nil); errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("seed pickNext = (%v, %v), want %s", picked, errPick, authA.ID)
		}

		// Exhaust authA quota so replacement triggers advisor.
		aQuota := authA.Clone()
		aQuota.Quota.Exceeded = true
		aQuota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), aQuota); errUpd != nil {
			t.Fatalf("update authA: %v", errUpd)
		}

		advisor := &testOutcomeAdvisorScheduler{
			testBindingAdvisorScheduler: &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, nil
				},
			},
		}
		manager.SetPluginScheduler(advisor)

		repOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-rep-exp"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", repOpts, nil)
		if errPick != nil || picked == nil || picked.ID != authC.ID {
			t.Fatalf("replacement pickNext = (%v, %v), want %s", picked, errPick, authC.ID)
		}
		if len(advisor.outcomes) != 1 || advisor.outcomes[0].result != pluginapi.SessionBindingOutcomeApplied {
			t.Fatalf("replacement outcomes = %+v, want single applied", advisor.outcomes)
		}
		selID, _ := repOpts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
		if selID == "" || advisor.outcomes[0].selectionID != selID {
			t.Fatalf("replacement selection_id = (%q, meta=%q), want matching non-empty ID", advisor.outcomes[0].selectionID, selID)
		}
	})

	t.Run("LCP replacement reports applied", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "rep-lcp-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "rep-lcp-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "rep-lcp-c", Provider: "openai", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Seed LCP replacement."}]}`)
		if picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn1,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-rep-lcp"},
		}, nil); errPick != nil || picked == nil || picked.ID != authA.ID {
			t.Fatalf("seed LCP pickNext = (%v, %v), want %s", picked, errPick, authA.ID)
		}

		aQuota := authA.Clone()
		aQuota.Quota.Exceeded = true
		aQuota.Quota.NextRecoverAt = time.Now().Add(time.Hour)
		if _, errUpd := manager.Update(context.Background(), aQuota); errUpd != nil {
			t.Fatalf("update authA: %v", errUpd)
		}

		advisor := &testOutcomeAdvisorScheduler{
			testBindingAdvisorScheduler: &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, nil
				},
			},
		}
		manager.SetPluginScheduler(advisor)

		turn2 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Seed LCP replacement."},{"role":"assistant","content":"Ok."},{"role":"user","content":"Replace now."}]}`)
		repOpts := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn2,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-rep-lcp"},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", repOpts, nil)
		if errPick != nil || picked == nil || picked.ID != authC.ID {
			t.Fatalf("LCP replacement pickNext = (%v, %v), want %s", picked, errPick, authC.ID)
		}
		if len(advisor.outcomes) != 1 || advisor.outcomes[0].result != pluginapi.SessionBindingOutcomeApplied {
			t.Fatalf("LCP replacement outcomes = %+v, want single applied", advisor.outcomes)
		}
		selID, _ := repOpts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
		if selID == "" || advisor.outcomes[0].selectionID != selID {
			t.Fatalf("LCP replacement selection_id = (%q, meta=%q), want matching non-empty ID", advisor.outcomes[0].selectionID, selID)
		}
	})

	t.Run("explicit skipped write after concurrent release reports unbound", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "skip-exp-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "skip-exp-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		advisor := &testOutcomeAdvisorScheduler{
			testBindingAdvisorScheduler: &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					// Invalidate authB while advisor is running to trigger a conflict-free skipped write.
					selector.InvalidateAuth(authB.ID)
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				},
			},
		}
		manager.SetPluginScheduler(advisor)

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-skip-exp"}},
			Metadata: map[string]any{},
		}
		picked, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authB.ID {
			t.Fatalf("pickNext(skipped write) = (%v, %v), want %s", picked, errPick, authB.ID)
		}
		if len(advisor.outcomes) != 1 || advisor.outcomes[0].result != pluginapi.SessionBindingOutcomeUnbound {
			t.Fatalf("skipped explicit write outcomes = %+v, want single unbound", advisor.outcomes)
		}
		selID, _ := opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
		if selID == "" || advisor.outcomes[0].selectionID != selID {
			t.Fatalf("skipped explicit write selection_id = (%q, meta=%q), want matching non-empty ID", advisor.outcomes[0].selectionID, selID)
		}
		if bound, status := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-skip-exp"); status != "unbound" || bound != nil {
			t.Fatalf("LookupSessionAffinity() = (%v, %q), want (nil, unbound)", bound, status)
		}
	})

	t.Run("LCP skipped write after concurrent release reports unbound", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "openai"})

		authA := &Auth{ID: "skip-lcp-a", Provider: "openai", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "skip-lcp-b", Provider: "openai", Attributes: map[string]string{"priority": "5"}}
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "openai", "gpt-5")
		}

		turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Skip LCP write after release."}]}`)
		opts := cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: turn1,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-skip-lcp"},
		}
		advisor := &testOutcomeAdvisorScheduler{
			testBindingAdvisorScheduler: &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					// Invalidate authB while advisor is running to trigger a conflict-free skipped LCP write.
					selector.InvalidateAuth(authB.ID)
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				},
			},
		}
		manager.SetPluginScheduler(advisor)

		picked, _, errPick := manager.pickNext(context.Background(), "openai", "gpt-5", opts, nil)
		if errPick != nil || picked == nil || picked.ID != authB.ID {
			t.Fatalf("pickNext(LCP skipped write) = (%v, %v), want %s", picked, errPick, authB.ID)
		}
		if len(advisor.outcomes) != 1 || advisor.outcomes[0].result != pluginapi.SessionBindingOutcomeUnbound {
			t.Fatalf("LCP skipped write outcomes = %+v, want single unbound", advisor.outcomes)
		}
		selID, _ := opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
		if selID == "" || advisor.outcomes[0].selectionID != selID {
			t.Fatalf("LCP skipped write selection_id = (%q, meta=%q), want matching non-empty ID", advisor.outcomes[0].selectionID, selID)
		}
	})

	t.Run("concurrent binding unavailable under rebind-on never reports superseded without selection_id", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)
		manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

		authA := &Auth{ID: "never-exp-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
		authB := &Auth{ID: "never-exp-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
		authC := &Auth{ID: "never-exp-c", Provider: "claude", Attributes: map[string]string{"priority": "1"}}
		for _, a := range []*Auth{authA, authB, authC} {
			if _, errReg := manager.Register(context.Background(), a); errReg != nil {
				t.Fatalf("register %s: %v", a.ID, errReg)
			}
			registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
		}

		reqEntered := make(chan struct{})
		releaseReq := make(chan struct{})
		var seqMu sync.Mutex
		calls := 0
		var slowOutcome recordedBindingOutcome
		var slowGot bool
		advisor := &testOutcomeAdvisorScheduler{
			testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true},
		}
		advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
			seqMu.Lock()
			calls++
			seq := calls
			seqMu.Unlock()
			if seq == 1 {
				close(reqEntered)
				<-releaseReq
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authC.ID}, true, func(result string, selectionID string) {
					seqMu.Lock()
					slowOutcome = recordedBindingOutcome{result: result, selectionID: selectionID}
					slowGot = true
					seqMu.Unlock()
				}, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authA.ID}, true, nil, nil
		}
		manager.SetPluginScheduler(advisor)

		slowOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-never-superseded"}},
			Metadata: map[string]any{},
		}
		done := make(chan error, 1)
		go func() {
			// Exclude authA for the slow request so adopting concurrent authA is impossible under rebind-on: never.
			_, _, errPick := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", slowOpts, map[string]struct{}{authA.ID: {}})
			done <- errPick
		}()

		select {
		case <-reqEntered:
		case errEarly := <-done:
			t.Fatalf("slow request finished early: %v", errEarly)
		}

		// Concurrent request binds sess-never-superseded -> authA.
		if p, _, errBind := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-never-superseded"}},
			Metadata: map[string]any{},
		}, nil); errBind != nil || p == nil || p.ID != authA.ID {
			t.Fatalf("concurrent bind = (%v, %v), want %s", p, errBind, authA.ID)
		}

		close(releaseReq)
		if errSlow := <-done; errSlow == nil {
			t.Fatal("expected slow request to fail under rebind-on: never when concurrent bound auth is excluded")
		}
		seqMu.Lock()
		defer seqMu.Unlock()
		if !slowGot || slowOutcome.result != pluginapi.SessionBindingOutcomeSuperseded {
			t.Fatalf("slow outcome = (%v, %+v), want superseded", slowGot, slowOutcome)
		}
		if slowOutcome.selectionID != "" {
			t.Fatalf("failed pick selection_id = %q, want empty", slowOutcome.selectionID)
		}
		if selID, _ := slowOpts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string); selID != "" {
			t.Fatalf("failed pick metadata selection_id = %q, want empty", selID)
		}
	})

	t.Run("abstention invalid reply and cancellation emit no outcomes", func(t *testing.T) {
		cases := []struct {
			name    string
			cancel  bool
			resp    pluginapi.SchedulerPickResponse
			handled bool
		}{
			{name: "abstention", resp: pluginapi.SchedulerPickResponse{Handled: false}, handled: false},
			{name: "reject", resp: pluginapi.SchedulerPickResponse{Handled: true, Reject: true}, handled: true},
			{name: "delegate_builtin", resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst}, handled: true},
			{name: "unknown_auth", resp: pluginapi.SchedulerPickResponse{Handled: true, AuthID: "does-not-exist"}, handled: true},
			{name: "canceled", cancel: true, resp: pluginapi.SchedulerPickResponse{Handled: true, AuthID: "abs-b"}, handled: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &FillFirstSelector{},
					RebindOn: SessionAffinityRebindOnQuota,
				})
				t.Cleanup(selector.Stop)
				manager.SetSelector(selector)
				manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

				authA := &Auth{ID: "abs-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
				authB := &Auth{ID: "abs-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
				for _, a := range []*Auth{authA, authB} {
					if _, errReg := manager.Register(context.Background(), a); errReg != nil {
						t.Fatalf("register %s: %v", a.ID, errReg)
					}
					registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
				}

				reqCtx, cancelReq := context.WithCancel(context.Background())
				defer cancelReq()

				outcomes := 0
				advisor := &testOutcomeAdvisorScheduler{
					testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true},
				}
				advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
					if tc.cancel {
						cancelReq()
					}
					return tc.resp, tc.handled, func(string, string) { outcomes++ }, nil
				}
				manager.SetPluginScheduler(advisor)

				opts := cliproxyexecutor.Options{
					Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-" + tc.name}},
					Metadata: map[string]any{},
				}
				picked, _, errPick := manager.pickNext(reqCtx, "claude", "claude-sonnet-4-5", opts, nil)
				if tc.cancel {
					if !errors.Is(errPick, context.Canceled) {
						t.Fatalf("pickNext(canceled) err = %v, want context.Canceled", errPick)
					}
				} else if errPick != nil || picked == nil || picked.ID != authA.ID {
					t.Fatalf("pickNext(%s) = (%v, %v), want fallback %s", tc.name, picked, errPick, authA.ID)
				}
				if outcomes != 0 {
					t.Fatalf("outcomes for %s = %d, want 0", tc.name, outcomes)
				}
				if selID, _ := opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string); selID != "" {
					t.Fatalf("selection_id for %s = %q, want empty", tc.name, selID)
				}
			})
		}
	})

	t.Run("selected account and binding stay identical with outcome reporting on vs off", func(t *testing.T) {
		runScenario := func(reportingOn bool) (string, string, string, string) {
			manager := NewManager(nil, nil, nil)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &FillFirstSelector{},
				RebindOn: SessionAffinityRebindOnQuota,
			})
			t.Cleanup(selector.Stop)
			manager.SetSelector(selector)
			manager.RegisterExecutor(&schedulerTestExecutor{provider: "claude"})

			authA := &Auth{ID: "parity-a", Provider: "claude", Attributes: map[string]string{"priority": "10"}}
			authB := &Auth{ID: "parity-b", Provider: "claude", Attributes: map[string]string{"priority": "5"}}
			for _, a := range []*Auth{authA, authB} {
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("register %s: %v", a.ID, errReg)
				}
				registerTestAdvisorModel(t, a.ID, "claude", "claude-sonnet-4-5")
			}

			base := &testBindingAdvisorScheduler{
				advisorActive: true,
				advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, nil
				},
			}
			if reportingOn {
				manager.SetPluginScheduler(&testOutcomeAdvisorScheduler{testBindingAdvisorScheduler: base})
			} else {
				manager.SetPluginScheduler(base)
			}

			pExp, _, errExp := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-parity"}},
				Metadata: map[string]any{},
			}, nil)
			if errExp != nil || pExp == nil {
				t.Fatalf("explicit pickNext(reporting=%v) err=%v", reportingOn, errExp)
			}
			boundExp, statusExp := manager.LookupSessionAffinity("claude", "claude-sonnet-4-5", "sess-parity")
			if statusExp != "bound" || boundExp == nil {
				t.Fatalf("LookupSessionAffinity(reporting=%v) = (%v, %q)", reportingOn, boundExp, statusExp)
			}

			turn1 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"Parity."},{"role":"user","content":"Check LCP."}]}`)
			pLCP, _, errLCP := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{
				SourceFormat:    translator.FormatOpenAI,
				OriginalRequest: turn1,
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-parity"},
			}, nil)
			if errLCP != nil || pLCP == nil {
				t.Fatalf("LCP pickNext(reporting=%v) err=%v", reportingOn, errLCP)
			}
			turn2 := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"Parity."},{"role":"user","content":"Check LCP."},{"role":"assistant","content":"Yes."},{"role":"user","content":"Warm."}]}`)
			pLCPWarm, _, errWarm := manager.pickNext(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{
				SourceFormat:    translator.FormatOpenAI,
				OriginalRequest: turn2,
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-parity"},
			}, nil)
			if errWarm != nil || pLCPWarm == nil {
				t.Fatalf("LCP warm pickNext(reporting=%v) err=%v", reportingOn, errWarm)
			}
			return pExp.ID, boundExp.ID, pLCP.ID, pLCPWarm.ID
		}

		onExp, onBound, onLCP, onLCPWarm := runScenario(true)
		offExp, offBound, offLCP, offLCPWarm := runScenario(false)
		if onExp != offExp || onBound != offBound || onLCP != offLCP || onLCPWarm != offLCPWarm {
			t.Fatalf("reporting parity mismatch: on=(%s,%s,%s,%s) off=(%s,%s,%s,%s)", onExp, onBound, onLCP, onLCPWarm, offExp, offBound, offLCP, offLCPWarm)
		}
	})

	t.Run("panicking custom SDK outcome reporter does not break selection or binding", func(t *testing.T) {
		for _, mode := range []string{"explicit", "lcp"} {
			t.Run(mode, func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &FillFirstSelector{},
					RebindOn: SessionAffinityRebindOnQuota,
				})
				t.Cleanup(selector.Stop)
				manager.SetSelector(selector)

				provider := "claude"
				model := "claude-sonnet-4-5"
				if mode == "lcp" {
					provider = "openai"
					model = "gpt-5"
				}
				manager.RegisterExecutor(&schedulerTestExecutor{provider: provider})

				authA := &Auth{ID: "panic-rep-a-" + mode, Provider: provider, Attributes: map[string]string{"priority": "10"}}
				authB := &Auth{ID: "panic-rep-b-" + mode, Provider: provider, Attributes: map[string]string{"priority": "5"}}
				for _, a := range []*Auth{authA, authB} {
					if _, errReg := manager.Register(context.Background(), a); errReg != nil {
						t.Fatalf("register %s: %v", a.ID, errReg)
					}
					registerTestAdvisorModel(t, a.ID, provider, model)
				}

				var adviseCalls atomic.Int32
				var reporterCalls atomic.Int32
				advisor := &testOutcomeAdvisorScheduler{
					testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true},
				}
				advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
					adviseCalls.Add(1)
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authB.ID}, true, func(result string, selectionID string) {
						reporterCalls.Add(1)
						panic("custom outcome reporter panic: " + result + ":" + selectionID)
					}, nil
				}
				manager.SetPluginScheduler(advisor)

				opts1 := cliproxyexecutor.Options{Metadata: map[string]any{}}
				opts2 := cliproxyexecutor.Options{Metadata: map[string]any{}}
				if mode == "explicit" {
					opts1.Headers = http.Header{"X-Claude-Code-Session-Id": {"sess-panic-reporter"}}
					opts2.Headers = http.Header{"X-Claude-Code-Session-Id": {"sess-panic-reporter"}}
				} else {
					turn1 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"Panic reporter LCP."},{"role":"user","content":"Hello turn 1."}]}`)
					turn2 := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"Panic reporter LCP."},{"role":"user","content":"Hello turn 1."},{"role":"assistant","content":"Hi."},{"role":"user","content":"Turn 2."}]}`)
					opts1.SourceFormat = translator.FormatOpenAI
					opts1.OriginalRequest = turn1
					opts1.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "caller-panic-lcp"
					opts2.SourceFormat = translator.FormatOpenAI
					opts2.OriginalRequest = turn2
					opts2.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "caller-panic-lcp"
				}

				got1, _, err1 := manager.pickNext(context.Background(), provider, model, opts1, nil)
				if err1 != nil || got1 == nil || got1.ID != authB.ID {
					t.Fatalf("pickNext(1) = (%v, %v), want %s", got1, err1, authB.ID)
				}
				if reporterCalls.Load() != 1 {
					t.Fatalf("reporterCalls = %d, want 1", reporterCalls.Load())
				}

				got2, _, err2 := manager.pickNext(context.Background(), provider, model, opts2, nil)
				if err2 != nil || got2 == nil || got2.ID != authB.ID {
					t.Fatalf("pickNext(2 warm hit) = (%v, %v), want %s", got2, err2, authB.ID)
				}
				if adviseCalls.Load() != 1 {
					t.Fatalf("adviseCalls after warm hit = %d, want 1", adviseCalls.Load())
				}
			})
		}
	})
}
