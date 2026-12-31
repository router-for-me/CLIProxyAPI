package auth

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestPayloadProviderPinsRequestAcrossRetries(t *testing.T) {
	m := NewManager(nil, nil, nil)
	pin := func(ctx context.Context) *config.PayloadConfig {
		var opts executor.Options
		m.PinPayloadSnapshot(ctx, &opts)
		return opts.PayloadSnapshot
	}
	if pin(t.Context()) != nil {
		t.Fatal("unregistered provider replaced executor rules")
	}
	m.SetConfig(&config.Config{Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{Params: []string{"first"}}}}})
	calls := 0
	m.SetPayloadProvider(func() *config.PayloadConfig {
		calls++
		return nil
	})
	ctx := WithFreshRequestContinuitySession(t.Context())
	first := pin(ctx)
	m.SetConfig(&config.Config{})
	if first == nil || len(first.Filter) != 1 || pin(ctx) != first || calls != 1 {
		t.Fatal("static fallback was not pinned for the whole request")
	}
	empty := &config.PayloadConfig{}
	m.SetPayloadProvider(func() *config.PayloadConfig { return empty })
	if pin(ctx) != first || pin(WithFreshRequestContinuitySession(ctx)) != empty {
		t.Fatal("provider replacement crossed request boundaries")
	}
	m.SetPayloadProvider(nil)
	if pin(ctx) != first || pin(t.Context()) != nil {
		t.Fatal("removal must only affect new requests")
	}
}

func TestPayloadProviderIsolation(t *testing.T) {
	a, b := NewManager(nil, nil, nil), NewManager(nil, nil, nil)
	rules := &config.PayloadConfig{}
	a.SetPayloadProvider(func() *config.PayloadConfig { return rules })
	for _, managers := range [][]*Manager{{a, b}, {b, a}} {
		ctx := WithFreshRequestContinuitySession(t.Context())
		for _, m := range managers {
			var opts executor.Options
			m.PinPayloadSnapshot(ctx, &opts)
			if (m == a && opts.PayloadSnapshot != rules) || (m == b && opts.PayloadSnapshot != nil) {
				t.Fatal("payload snapshot crossed manager boundaries")
			}
		}
	}
}

func TestPayloadProviderCredentialRetry(t *testing.T) {
	for _, name := range []string{"execute", "count"} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			first := &config.PayloadConfig{}
			var loads, attempts int
			m.SetPayloadProvider(func() *config.PayloadConfig {
				loads++
				return first
			})
			attempt := func(_ context.Context, _ *Auth, _ executor.Request, opts executor.Options) (executor.Response, error) {
				attempts++
				if opts.PayloadSnapshot != first {
					t.Fatal("credential retry did not use the original payload snapshot")
				}
				if attempts == 1 {
					m.SetPayloadProvider(func() *config.PayloadConfig { return &config.PayloadConfig{} })
					return executor.Response{}, &Error{HTTPStatus: 500, Message: "try another credential"}
				}
				return executor.Response{}, nil
			}
			exec := &mockCustomErrorExecutor{identifier: "payload-test", executeFn: attempt, countFn: attempt}
			m.RegisterExecutor(exec)
			req := executor.Request{Model: "payload-test-model"}
			registerRetryRoundLocalAuths(t, m, exec.Identifier(), req.Model, map[string]int{"payload-a": 1, "payload-b": 1})
			execute := m.Execute
			if name == "count" {
				execute = m.ExecuteCount
			}
			if _, err := execute(t.Context(), []string{exec.Identifier()}, req, executor.Options{}); err != nil {
				t.Fatal(err)
			}
			if attempts != 2 || loads != 1 {
				t.Fatalf("attempts = %d, provider calls = %d, want 2 and 1", attempts, loads)
			}
		})
	}
}

func TestPayloadProviderConcurrentPublication(t *testing.T) {
	m := NewManager(nil, nil, nil)
	a, b := &config.PayloadConfig{}, &config.PayloadConfig{}
	var current atomic.Pointer[config.PayloadConfig]
	current.Store(a)
	var calls atomic.Int32
	m.SetPayloadProvider(func() *config.PayloadConfig {
		calls.Add(1)
		return current.Load()
	})
	const requests = 100
	var wg sync.WaitGroup
	for i := range requests {
		ctx := WithFreshRequestContinuitySession(t.Context())
		var first atomic.Pointer[config.PayloadConfig]
		for range 4 {
			wg.Go(func() {
				var opts executor.Options
				m.PinPayloadSnapshot(ctx, &opts)
				first.CompareAndSwap(nil, opts.PayloadSnapshot)
				if opts.PayloadSnapshot == nil || opts.PayloadSnapshot != first.Load() {
					t.Error("concurrent attempts observed different snapshots")
				}
			})
		}
		if i%2 == 0 {
			current.Store(b)
		} else {
			current.Store(a)
		}
	}
	wg.Wait()
	if calls.Load() != requests {
		t.Fatalf("provider called %d times for %d requests", calls.Load(), requests)
	}
}

func BenchmarkPinPayloadSnapshot(b *testing.B) {
	m := NewManager(nil, nil, nil)
	var current atomic.Pointer[config.PayloadConfig]
	current.Store(&config.PayloadConfig{})
	for _, name := range []string{"disabled", "enabled", "fallback"} {
		b.Run(name, func(b *testing.B) {
			if name == "enabled" {
				m.SetPayloadProvider(current.Load)
			} else if name == "fallback" {
				m.SetPayloadProvider(func() *config.PayloadConfig { return nil })
			}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				var opts executor.Options
				m.PinPayloadSnapshot(ctx, &opts)
			}
		})
	}
}
