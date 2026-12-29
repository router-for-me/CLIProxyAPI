package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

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
