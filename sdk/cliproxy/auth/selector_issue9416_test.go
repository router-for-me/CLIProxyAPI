package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func issue9416Pick(t *testing.T, selector *SessionAffinitySelector, provider, model string, opts cliproxyexecutor.Options, candidates []*Auth, want string) {
	t.Helper()
	auth, errPick := selector.Pick(context.Background(), provider, model, opts, candidates)
	if errPick != nil {
		t.Fatalf("Pick(%q, %q) error = %v", provider, model, errPick)
	}
	if auth == nil || auth.ID != want {
		t.Fatalf("Pick(%q, %q) auth = %v, want %s", provider, model, auth, want)
	}
}

func issue9416Selector(t *testing.T, subagentAffinity bool) *SessionAffinitySelector {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &FillFirstSelector{},
		TTL:              time.Minute,
		SubagentAffinity: &subagentAffinity,
	})
	t.Cleanup(selector.Stop)
	return selector
}

// Issue #9416: a Codex subagent on a different model must inherit the
// parent's credential instead of binding to another account.
func TestIssue9416CodexCrossModelSubagentInheritsParent(t *testing.T) {
	t.Parallel()
	for _, route := range []struct{ name, parent, child string }{
		{name: "codex", parent: "codex", child: "codex"},
		{name: "mixed_child", parent: "codex", child: "mixed"},
		{name: "mixed_parent", parent: "mixed", child: "codex"},
	} {
		t.Run(route.name, func(t *testing.T) {
			selector := issue9416Selector(t, true)
			authA := &Auth{ID: "auth-a", Provider: "codex"}
			authB := &Auth{ID: "auth-b", Provider: "codex"}
			parentOpts := cliproxyexecutor.Options{
				Headers:  http.Header{"Session_id": []string{"main-thread"}},
				Metadata: map[string]any{},
			}
			// Parent binds to auth-b; the fallback would pick auth-a.
			issue9416Pick(t, selector, route.parent, "gpt-parent", parentOpts, []*Auth{authB}, "auth-b")
			childOpts := cliproxyexecutor.Options{
				Headers: http.Header{
					"Session_id":               []string{"child-thread"},
					"X-Codex-Parent-Thread-Id": []string{"main-thread"},
					"X-Openai-Subagent":        []string{"collab_spawn"},
				},
				Metadata: map[string]any{},
			}
			issue9416Pick(t, selector, route.child, "gpt-child", childOpts, []*Auth{authA, authB}, "auth-b")
		})
	}
}

// Issue #9416: switching models mid-session must keep the same credential.
func TestIssue9416CodexModelSwitchKeepsCredential(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	authA := &Auth{ID: "auth-a", Provider: "codex"}
	authB := &Auth{ID: "auth-b", Provider: "codex"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authB}, "auth-b")
	issue9416Pick(t, selector, "codex", "gpt-child", opts, []*Auth{authA, authB}, "auth-b")
	// Switching back also stays on the session credential.
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA, authB}, "auth-b")
}

// Cross-model inheritance must not apply to forks or when subagent
// affinity is disabled.
func TestIssue9416CodexCrossModelGuards(t *testing.T) {
	t.Parallel()
	t.Run("fork", func(t *testing.T) {
		selector := issue9416Selector(t, true)
		authA := &Auth{ID: "auth-a", Provider: "codex"}
		authB := &Auth{ID: "auth-b", Provider: "codex"}
		parentOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"Session_id": []string{"main-thread"}},
			Metadata: map[string]any{},
		}
		issue9416Pick(t, selector, "codex", "gpt-parent", parentOpts, []*Auth{authB}, "auth-b")
		forkOpts := cliproxyexecutor.Options{
			Headers: http.Header{
				"Session_id":               []string{"fork-thread"},
				"X-Codex-Parent-Thread-Id": []string{"main-thread"},
				"X-Openai-Subagent":        []string{"collab_spawn"},
			},
			OriginalRequest: []byte(`{"forked_from_thread_id":"main-thread"}`),
			Metadata:        map[string]any{},
		}
		issue9416Pick(t, selector, "codex", "gpt-child", forkOpts, []*Auth{authA, authB}, "auth-a")
	})
	t.Run("subagent_affinity_disabled", func(t *testing.T) {
		selector := issue9416Selector(t, false)
		authA := &Auth{ID: "auth-a", Provider: "codex"}
		authB := &Auth{ID: "auth-b", Provider: "codex"}
		parentOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"Session_id": []string{"main-thread"}},
			Metadata: map[string]any{},
		}
		issue9416Pick(t, selector, "codex", "gpt-parent", parentOpts, []*Auth{authB}, "auth-b")
		childOpts := cliproxyexecutor.Options{
			Headers: http.Header{
				"Session_id":               []string{"child-thread"},
				"X-Codex-Parent-Thread-Id": []string{"main-thread"},
				"X-Openai-Subagent":        []string{"collab_spawn"},
			},
			Metadata: map[string]any{},
		}
		issue9416Pick(t, selector, "codex", "gpt-child", childOpts, []*Auth{authA, authB}, "auth-a")
	})
}

// A mixed pool without Codex candidates must not inherit a Codex parent binding.
func TestIssue9416MixedPoolWithoutCodexCandidatesIsolated(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	authB := &Auth{ID: "auth-b", Provider: "codex"}
	parentOpts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", parentOpts, []*Auth{authB}, "auth-b")
	openAIA := &Auth{ID: "auth-openai-a", Provider: "openai"}
	openAIB := &Auth{ID: "auth-openai-b", Provider: "openai"}
	childOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"Session_id":               []string{"child-thread"},
			"X-Codex-Parent-Thread-Id": []string{"main-thread"},
			"X-Openai-Subagent":        []string{"collab_spawn"},
		},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "mixed", "gpt-child", childOpts, []*Auth{openAIA, openAIB}, "auth-openai-a")
}

// PR #9421 review: LookupAffinity must apply the Codex cross-model policy so
// it reports the credential routing will use after a later model bound B.
func TestIssue9416LookupAffinityCodexCrossModel(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	authA := &Auth{ID: "auth-a", Provider: "codex"}
	authB := &Auth{ID: "auth-b", Provider: "codex"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA}, "auth-a")
	// auth-a is ineligible for the second model, so the session binds auth-b.
	issue9416Pick(t, selector, "codex", "gpt-child", opts, []*Auth{authB}, "auth-b")
	if gotID, status := selector.LookupAffinity("codex", "gpt-parent", "main-thread"); status != "bound" || gotID != "auth-b" {
		t.Fatalf("LookupAffinity(codex, gpt-parent) = (%q, %q), want (auth-b, bound)", gotID, status)
	}
	// Routing agrees with the lookup.
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA, authB}, "auth-b")
}

// PR #9421 review: independent Codex and Antigravity bindings for one session
// must not aggregate into cross-account failover history for the latest
// provider in a mixed pool.
func TestIssue9416CrossAccountScopedToRealProvider(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	codexAuth := &Auth{ID: "auth-codex", Provider: "codex"}
	agAuth := &Auth{ID: "auth-ag", Provider: "antigravity"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{codexAuth}, "auth-codex")
	issue9416Pick(t, selector, "antigravity", "claude-sonnet", opts, []*Auth{agAuth}, "auth-ag")
	providers := map[string]struct{}{"codex": {}, "antigravity": {}}
	authID, crossAccount := selector.cache.latestSessionAuthWithState("codex:main-thread", providers)
	if authID != "auth-ag" || crossAccount {
		t.Fatalf("latestSessionAuthWithState = (%q, %v), want (auth-ag, false)", authID, crossAccount)
	}
}

// PR #9421 review: with a per-model rebind-never entry for model X, routing
// keeps X's exact binding A even after model Y bound B, so LookupAffinity
// must report A for X (exact-model precedence), not the latest B.
func TestIssue9416LookupAffinityExactModelPrecedencePerModelNever(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	selector.SetRebindOnModels([]string{"gpt-parent"})
	authA := &Auth{ID: "auth-a", Provider: "codex"}
	authB := &Auth{ID: "auth-b", Provider: "codex"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA}, "auth-a")
	// auth-a is ineligible for the second model, so the session binds auth-b.
	issue9416Pick(t, selector, "codex", "gpt-child", opts, []*Auth{authB}, "auth-b")
	if gotID, status := selector.LookupAffinity("codex", "gpt-parent", "main-thread"); status != "bound" || gotID != "auth-a" {
		t.Fatalf("LookupAffinity(codex, gpt-parent) = (%q, %q), want (auth-a, bound)", gotID, status)
	}
	// Routing agrees with the lookup for the protected model.
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA, authB}, "auth-a")
}

// PR #9421 review: a mixed Codex/Claude pool where no Codex credential
// supports model Y binds Y to Claude B. The retry peek must not return the
// older Codex A binding for Y when Codex is not model-eligible.
func TestIssue9416PeekScopedToModelEligibleProviders(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	codexA := &Auth{ID: "auth-codex-a", Provider: "codex"}
	claudeB := &Auth{ID: "auth-claude-b", Provider: "claude"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{codexA}, "auth-codex-a")
	// No Codex candidate supports claude-child, so the mixed pool binds Claude.
	issue9416Pick(t, selector, "mixed", "claude-child", opts, []*Auth{claudeB}, "auth-claude-b")
	eligible := map[string]struct{}{"claude": {}}
	gotID, present := selector.peekRequestBindingForEligibleProviders([]string{"codex", "claude"}, eligible, "claude-child", opts)
	if !present || gotID != "auth-claude-b" {
		t.Fatalf("peekRequestBindingForEligibleProviders = (%q, %v), want (auth-claude-b, true)", gotID, present)
	}
}

// PR #9421 review: availableAffinityProviders must exclude a requested
// provider whose credentials do not support the model, matching routing's
// candidate filtering before Pick.
func TestIssue9416AvailableAffinityProviders(t *testing.T) {
	codexID := "issue9416-codex-auth"
	claudeID := "issue9416-claude-auth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: "gpt-parent"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	registry.GetGlobalRegistry().RegisterClient(claudeID, "claude", []*registry.ModelInfo{{ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(claudeID) })
	manager := &Manager{
		executors: map[string]ProviderExecutor{"codex": schedulerTestExecutor{}, "claude": schedulerTestExecutor{}},
		auths: map[string]*Auth{
			codexID:  {ID: codexID, Provider: "codex", Status: StatusActive},
			claudeID: {ID: claudeID, Provider: "claude", Status: StatusActive},
		},
	}
	eligible := manager.availableAffinityProviders(context.Background(), []string{"codex", "claude"}, "claude-child", authSelectionEligibility{}, nil, "", time.Now())
	if _, ok := eligible["codex"]; ok {
		t.Fatalf("availableAffinityProviders includes codex for claude-child: %v", eligible)
	}
	if _, ok := eligible["claude"]; !ok {
		t.Fatalf("availableAffinityProviders missing claude for claude-child: %v", eligible)
	}
}

// PR #9421 review follow-up: exact-model precedence in LookupAffinity only
// applies to the requested provider's namespace. An exact entry bound via a
// mixed pool must not suppress Codex cross-model inheritance (or turn the
// lookup unbound when the caller filter excludes that credential).
func TestIssue9416LookupAffinityMixedExactDoesNotSuppressCodex(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	selector.SetRebindOnModels([]string{"gpt-parent"})
	codexA := &Auth{ID: "auth-codex-a", Provider: "codex"}
	claudeB := &Auth{ID: "auth-claude-b", Provider: "claude"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{codexA}, "auth-codex-a")
	issue9416Pick(t, selector, "mixed", "claude-child", opts, []*Auth{claudeB}, "auth-claude-b")
	excludeClaude := func(authID string) bool { return authID != "auth-claude-b" }
	gotID, status := selector.LookupAffinity("codex", "claude-child", "main-thread", excludeClaude)
	if status != "bound" || gotID != "auth-codex-a" {
		t.Fatalf("LookupAffinity(codex, claude-child, excludeClaude) = (%q, %q), want (auth-codex-a, bound)", gotID, status)
	}
}

// PR #9421 review: exact-model precedence must not suppress ambiguity for
// providers that never use cross-model affinity. With an unrelated
// per-model rebind-never entry configured, different exact bindings under
// the real-provider and mixed namespaces still report ambiguous.
func TestIssue9416LookupAffinityAmbiguityPreservedForModelScopedProvider(t *testing.T) {
	t.Parallel()
	selector := issue9416Selector(t, true)
	selector.SetRebindOnModels([]string{"unrelated-model"})
	claudeA := &Auth{ID: "auth-claude-a", Provider: "claude"}
	claudeB := &Auth{ID: "auth-claude-b", Provider: "claude"}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "claude", "claude-child", opts, []*Auth{claudeA}, "auth-claude-a")
	issue9416Pick(t, selector, "mixed", "claude-child", opts, []*Auth{claudeB}, "auth-claude-b")
	gotID, status := selector.LookupAffinity("claude", "claude-child", "main-thread")
	if status != "ambiguous" || gotID != "" {
		t.Fatalf("LookupAffinity(claude, claude-child) = (%q, %q), want (\"\", ambiguous)", gotID, status)
	}
}

// PR #9421 review: a provider whose credentials support the model but are
// all cooling down is excluded from routing's candidates, so it must also
// be excluded from the affinity scope; otherwise the retry peek returns
// its older cross-model binding instead of the exact-model binding.
func TestIssue9416AvailableAffinityProvidersExcludesCoolingDown(t *testing.T) {
	codexID := "issue9416-cooling-codex-auth"
	claudeID := "issue9416-cooling-claude-auth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	registry.GetGlobalRegistry().RegisterClient(claudeID, "claude", []*registry.ModelInfo{{ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(claudeID) })
	manager := &Manager{
		executors: map[string]ProviderExecutor{"codex": schedulerTestExecutor{}, "claude": schedulerTestExecutor{}},
		auths: map[string]*Auth{
			codexID: {ID: codexID, Provider: "codex", Status: StatusActive, ModelStates: map[string]*ModelState{
				"claude-child": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)},
			}},
			claudeID: {ID: claudeID, Provider: "claude", Status: StatusActive},
		},
	}
	eligible := manager.availableAffinityProviders(context.Background(), []string{"codex", "claude"}, "claude-child", authSelectionEligibility{}, nil, "", time.Now())
	if _, ok := eligible["codex"]; ok {
		t.Fatalf("availableAffinityProviders includes cooling-down codex: %v", eligible)
	}
	if _, ok := eligible["claude"]; !ok {
		t.Fatalf("availableAffinityProviders missing claude: %v", eligible)
	}
}

// PR #9421 review: a mixed lookup for model Y, which no Codex credential
// supports, must report Y's exact Claude binding, not the older Codex
// cross-model binding Pick would exclude.
func TestIssue9416LookupSessionAffinityMixedExactModel(t *testing.T) {
	selector := issue9416Selector(t, true)
	codexID := "issue9416-lookup-codex-auth"
	claudeID := "issue9416-lookup-claude-auth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: "gpt-parent"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	registry.GetGlobalRegistry().RegisterClient(claudeID, "claude", []*registry.ModelInfo{{ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(claudeID) })
	codexA := &Auth{ID: codexID, Provider: "codex", Status: StatusActive}
	claudeB := &Auth{ID: claudeID, Provider: "claude", Status: StatusActive}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{codexA}, codexID)
	issue9416Pick(t, selector, "mixed", "claude-child", opts, []*Auth{claudeB}, claudeID)
	manager := &Manager{
		selector:  selector,
		executors: map[string]ProviderExecutor{"codex": schedulerTestExecutor{}, "claude": schedulerTestExecutor{}},
		auths:     map[string]*Auth{codexID: codexA, claudeID: claudeB},
	}
	found, status := manager.LookupSessionAffinity("mixed", "claude-child", "main-thread")
	if status != "bound" || found == nil || found.ID != claudeID {
		t.Fatalf("LookupSessionAffinity(mixed, claude-child) = (%v, %q), want (%s, bound)", found, status, claudeID)
	}
}

// PR #9421 review: token-count selection is affinity-free, so a count
// request on model Y that legitimately chose B must not have its retry
// pinned to the session's cross-model Codex A binding under
// session-affinity-rebind-on: never. A's request-retry: 0 would otherwise
// suppress B's permitted retry after a transient 503.
func TestIssue9416CountRetryNotPinnedToCrossModelAffinity(t *testing.T) {
	subagentAffinity := true
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &FillFirstSelector{},
		TTL:              time.Minute,
		SubagentAffinity: &subagentAffinity,
		RebindOn:         SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	codexAID := "issue9416-count-codex-a"
	codexBID := "issue9416-count-codex-b"
	for _, id := range []string{codexAID, codexBID} {
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "gpt-parent"}, {ID: "gpt-child"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	authA := &Auth{ID: codexAID, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"request_retry": 0}}
	authB := &Auth{ID: codexBID, Provider: "codex", Status: StatusActive}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA}, codexAID)
	manager := &Manager{
		selector:  selector,
		executors: map[string]ProviderExecutor{"codex": schedulerTestExecutor{}},
		auths:     map[string]*Auth{codexAID: authA, codexBID: authB},
	}
	err503 := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient"}
	// A regular request stays pinned to A, whose request-retry: 0 blocks retry.
	if _, shouldRetry := manager.shouldRetryAfterErrorWithAttempted(context.Background(), opts, err503, 0, []string{"codex"}, "gpt-child", 0, -1, 1, nil); shouldRetry {
		t.Fatal("regular request shouldRetry = true, want false (pinned to A with request-retry: 0)")
	}
	// The same failure from a token-count request (context marker, as
	// ExecuteCount sets it) is unbound and may retry B.
	countCtx := context.WithValue(context.Background(), countRequestContextKey{}, true)
	if _, shouldRetry := manager.shouldRetryAfterErrorWithAttempted(countCtx, opts, err503, 0, []string{"codex"}, "gpt-child", 0, -1, 1, nil); !shouldRetry {
		t.Fatal("count request shouldRetry = false, want true (affinity-free selection)")
	}
	// The metadata marker alone (as set on the count selection path) also
	// leaves the peek unbound.
	countOpts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	setCountTokensOperationMetadata(&countOpts, true)
	if gotID, present := selector.peekRequestBinding([]string{"codex"}, "gpt-child", countOpts); present || gotID != "" {
		t.Fatalf("count peekRequestBinding = (%q, %v), want (\"\", false)", gotID, present)
	}
	// Terminal-error normalization likewise must not convert a count
	// failure into a bound-session retry error.
	if normalized := manager.normalizeSessionAffinityNeverTerminalError(context.Background(), err503, []string{"codex"}, "gpt-child", opts); normalized == err503 {
		t.Fatal("regular normalize returned original error, want session_auth_retry")
	}
	if normalized := manager.normalizeSessionAffinityNeverTerminalError(countCtx, err503, []string{"codex"}, "gpt-child", opts); normalized != err503 {
		t.Fatalf("count normalize = %v, want original error", normalized)
	}
}

// PR #9421 review: the retry affinity scope must also apply next-round
// retry eligibility. Codex A (request-retry: 0) bound the session on model
// X and supports Y, but routing bound Y to Claude B while A was cooling.
// Once A recovers, the availability-only scope would pin B's retry
// decision to A and suppress the retry B's budget permits; the next round
// excludes A via requestRetryRoundExclusions and keeps Y's exact binding.
func TestIssue9416RetryAffinityExcludesRetryExhaustedProvider(t *testing.T) {
	subagentAffinity := true
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &FillFirstSelector{},
		TTL:              time.Minute,
		SubagentAffinity: &subagentAffinity,
		RebindOn:         SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	codexAID := "issue9416-retry-codex-a"
	claudeBID := "issue9416-retry-claude-b"
	registry.GetGlobalRegistry().RegisterClient(codexAID, "codex", []*registry.ModelInfo{{ID: "gpt-parent"}, {ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexAID) })
	registry.GetGlobalRegistry().RegisterClient(claudeBID, "claude", []*registry.ModelInfo{{ID: "claude-child"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(claudeBID) })
	authA := &Auth{ID: codexAID, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"request_retry": 0}}
	authB := &Auth{ID: claudeBID, Provider: "claude", Status: StatusActive}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"Session_id": []string{"main-thread"}},
		Metadata: map[string]any{},
	}
	issue9416Pick(t, selector, "codex", "gpt-parent", opts, []*Auth{authA}, codexAID)
	issue9416Pick(t, selector, "mixed", "claude-child", opts, []*Auth{authB}, claudeBID)
	manager := &Manager{
		selector:  selector,
		executors: map[string]ProviderExecutor{"codex": schedulerTestExecutor{}, "claude": schedulerTestExecutor{}},
		auths:     map[string]*Auth{codexAID: authA, claudeBID: authB},
	}
	err503 := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient"}
	if _, shouldRetry := manager.shouldRetryAfterErrorWithAttempted(context.Background(), opts, err503, 0, []string{"codex", "claude"}, "claude-child", 0, -1, 1, nil); !shouldRetry {
		t.Fatal("shouldRetry = false, want true (retry-exhausted Codex must not shadow exact Claude binding)")
	}
}
