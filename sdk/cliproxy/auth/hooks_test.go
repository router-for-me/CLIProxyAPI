package auth

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type lifecycleTestHook struct {
	NoopHook
	registered func(*Auth)
	updated    func(*Auth)
	result     func()
}

func (h lifecycleTestHook) OnAuthRegistered(_ context.Context, a *Auth) {
	if h.registered != nil {
		h.registered(a)
	}
}
func (h lifecycleTestHook) OnAuthUpdated(_ context.Context, a *Auth) {
	if h.updated != nil {
		h.updated(a)
	}
}
func (h lifecycleTestHook) OnResult(context.Context, Result) {
	if h.result != nil {
		h.result()
	}
}

func TestAddHookPreservesOriginalHookAndIsolatesAuthSnapshots(t *testing.T) {
	ctx := context.Background()
	var primary, observer [3]int
	m := NewManager(nil, nil, lifecycleTestHook{
		registered: func(a *Auth) { primary[0]++; a.Provider = "mutated" },
		updated:    func(a *Auth) { primary[1]++; a.Provider = "mutated" },
		result:     func() { primary[2]++ },
	})
	check := func(a *Auth) {
		if a.Provider != "original" {
			t.Fatal("hook mutation leaked")
		}
	}
	remove := m.AddHook(lifecycleTestHook{
		registered: func(a *Auth) { observer[0]++; check(a) },
		updated:    func(a *Auth) { observer[1]++; check(a) },
		result:     func() { observer[2]++ },
	})
	a, err := m.Register(ctx, &Auth{ID: t.Name(), Provider: "original"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.UpdateRefreshedAuth(ctx, a, a.Clone()); err != nil {
		t.Fatal(err)
	}
	m.hook.OnResult(ctx, Result{})
	if primary != [3]int{1, 1, 1} || observer != primary {
		t.Fatalf("lost callbacks: primary=%v observer=%v", primary, observer)
	}
	remove()
	remove()
	if _, err = m.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	m.hook.OnResult(ctx, Result{})
	if primary != [3]int{1, 2, 2} || observer != [3]int{1, 1, 1} {
		t.Fatalf("unsubscribe replaced original hook: primary=%v observer=%v", primary, observer)
	}
}

func TestAddHookSupportsReentrantRemovalAndConcurrentDispatch(t *testing.T) {
	m := NewManager(nil, nil, nil)
	var remove func()
	calls := 0
	remove = m.AddHook(lifecycleTestHook{updated: func(*Auth) { calls++; remove() }})
	m.hook.OnAuthUpdated(context.Background(), &Auth{})
	m.hook.OnAuthUpdated(context.Background(), &Auth{})
	if calls != 1 {
		t.Fatal("reentrant unsubscribe failed")
	}
	var originalCalls atomic.Int64
	m = NewManager(nil, nil, lifecycleTestHook{result: func() { originalCalls.Add(1) }})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				stop := m.AddHook(NoopHook{})
				m.hook.OnResult(context.Background(), Result{})
				stop()
			}
		})
	}
	wg.Wait()
	if originalCalls.Load() != 800 {
		t.Fatal("concurrent subscriptions lost primary events")
	}
}

type streamResultBodyHook struct {
	NoopHook
	body string
}

func (h *streamResultBodyHook) OnResult(_ context.Context, res Result) {
	h.body = string(res.Options.OriginalRequest)
}

type metadataResultHook struct{ streamResultBodyHook }

func (*metadataResultHook) NeedsOriginalRequestOnResult() bool { return false }

func TestCodexStreamResultSnapshotsConsumersBeforeReleasingOriginal(t *testing.T) {
	m := NewManager(nil, nil, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	const original = `{"model":"original"}`
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: []byte(original)}
	start := func(seq uint64) (chan cliproxyexecutor.StreamChunk, *cliproxyexecutor.StreamResult) {
		remaining := make(chan cliproxyexecutor.StreamChunk)
		return remaining, m.wrapStreamResult(t.Context(), a, "codex", "model", "model", nil, nil, remaining, OAuthModelAliasResult{}, false, opts, seq)
	}
	current, removed := &metadataResultHook{}, &metadataResultHook{}
	current.body, removed.body = "not called", "not called"
	defer m.AddHook(current)()
	unsubscribe := m.AddHook(removed)
	remaining, result := start(1)
	unsubscribe()
	observer := &streamResultBodyHook{body: "not called"}
	policy := &streamResultBodyHook{body: "not called"}
	defer m.AddHook(observer)()
	m.SetResultPolicy(ResultPolicyFunc(func(ctx context.Context, res Result) Result {
		policy.OnResult(ctx, res)
		return res
	}))
	close(remaining)
	for range result.Chunks {
	}
	if current.body != "" || removed.body != "not called" {
		t.Errorf("existing consumers: current=%q removed=%q", current.body, removed.body)
	}
	if observer.body != "not called" || policy.body != "not called" {
		t.Errorf("late consumers received an earlier result: observer=%q policy=%q", observer.body, policy.body)
	}
	remaining, result = start(2)
	close(remaining)
	for range result.Chunks {
	}
	if observer.body != original || policy.body != original {
		t.Fatalf("next stream: observer=%q policy=%q", observer.body, policy.body)
	}
}

func TestCodexStreamResultPreservesOriginalForConsumers(t *testing.T) {
	for _, consumer := range []string{"primary", "observer", "policy"} {
		t.Run(consumer, func(t *testing.T) {
			h := &streamResultBodyHook{}
			var primary Hook
			if consumer == "primary" {
				primary = h
			}
			m := NewManager(nil, nil, primary)
			if consumer == "observer" {
				defer m.AddHook(h)()
			}
			if consumer == "policy" {
				m.SetResultPolicy(ResultPolicyFunc(func(ctx context.Context, res Result) Result {
					h.OnResult(ctx, res)
					return res
				}))
			}
			a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex"})
			if err != nil {
				t.Fatal(err)
			}
			const original = `{"model":"original"}`
			opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: []byte(original)}
			remaining := make(chan cliproxyexecutor.StreamChunk)
			close(remaining)
			result := m.wrapStreamResult(t.Context(), a, "codex", "model", "model", nil, nil, remaining, OAuthModelAliasResult{}, false, opts, 1)
			for range result.Chunks {
			}
			if h.body != original {
				t.Fatalf("result original = %q, want %q", h.body, original)
			}
		})
	}
}
