package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type homeLCPFailover429Err struct{}

func (homeLCPFailover429Err) Error() string {
	return `{"type":"error","error":{"type":"rate_limit_error"}}`
}
func (homeLCPFailover429Err) StatusCode() int { return http.StatusTooManyRequests }

type homeLCPFailover502Err struct{}

func (homeLCPFailover502Err) Error() string   { return `{"type":"error","error":{"type":"api_error"}}` }
func (homeLCPFailover502Err) StatusCode() int { return http.StatusBadGateway }

type homeLCPFailoverDispatcher struct {
	homeVertexDispatchStub
	provider string
	model    string
	pool     []string
	cooling  map[string]bool
	pinned   []string
	excluded [][]string
	mu2      sync.Mutex
}

func (d *homeLCPFailoverDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, excluded []string, pinned string) ([]byte, error) {
	d.mu2.Lock()
	defer d.mu2.Unlock()
	d.pinned = append(d.pinned, pinned)
	d.excluded = append(d.excluded, slices.Clone(excluded))
	pick := ""
	if pinned != "" {
		if d.cooling[pinned] {
			return json.Marshal(map[string]any{
				"error": map[string]any{
					"type":           "model_cooldown",
					"message":        "All credentials for model " + d.model + " are cooling down via provider " + d.provider,
					"retryable":      true,
					"retry_after_ms": 60000,
				},
			})
		}
		if slices.Contains(excluded, pinned) {
			return nil, errors.New("pinned auth excluded")
		}
		pick = pinned
	} else {
		for _, id := range d.pool {
			if !slices.Contains(excluded, id) && !d.cooling[id] {
				pick = id
				break
			}
		}
	}
	if pick == "" {
		return nil, errors.New("no auth available")
	}
	return json.Marshal(homeAuthDispatchResponse{
		Auth: Auth{ID: pick, Provider: d.provider, Status: StatusActive},
	})
}

type homeLCPStreamExecutor struct {
	schedulerTestExecutor
	mu       sync.Mutex
	onStream func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

func (e *homeLCPStreamExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	fn := e.onStream
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, auth, req, opts)
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func buildClaudeTurnPayload(n int) []byte {
	msgs := `{"role":"user","content":"first"}`
	for i := 1; i < n; i++ {
		msgs += `,{"role":"assistant","content":"ack"},{"role":"user","content":"next"}`
	}
	return []byte(`{"messages":[` + msgs + `]}`)
}

func buildGeminiTurnPayload(n int) []byte {
	contents := `{"role":"user","parts":[{"text":"first"}]}`
	for i := 1; i < n; i++ {
		contents += `,{"role":"model","parts":[{"text":"ack"}]},{"role":"user","parts":[{"text":"next"}]}`
	}
	return []byte(`{"contents":[` + contents + `]}`)
}

func TestHomeLCPSessionFailsOverAfter429(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		model    string
		format   sdktranslator.Format
		payload  func(int) []byte
	}{
		{
			name:     "claude",
			provider: "claude",
			model:    "claude-sonnet-4-6",
			format:   sdktranslator.FormatClaude,
			payload:  buildClaudeTurnPayload,
		},
		{
			name:     "vertex_gemini",
			provider: "vertex",
			model:    "gemini-2.5-pro",
			format:   sdktranslator.FormatGemini,
			payload:  buildGeminiTurnPayload,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			defer selector.Stop()
			manager := NewManager(nil, selector, nil)
			manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			dispatcher := &homeLCPFailoverDispatcher{
				provider: tc.provider,
				model:    tc.model,
				pool:     []string{"cred-a", "cred-b"},
				cooling:  map[string]bool{},
			}
			manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

			var mu sync.Mutex
			limited := map[string]bool{}
			var executed []string
			manager.RegisterExecutor(&homeCaptureExecutor{
				schedulerTestExecutor: schedulerTestExecutor{provider: tc.provider},
				onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					mu.Lock()
					defer mu.Unlock()
					executed = append(executed, auth.ID)
					if limited[auth.ID] {
						dispatcher.mu2.Lock()
						dispatcher.cooling[auth.ID] = true
						dispatcher.mu2.Unlock()
						return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
					}
					return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
				},
			})

			turn := func(n int) error {
				_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
					Model:   tc.model,
					Payload: tc.payload(n),
				}, cliproxyexecutor.Options{
					SourceFormat: tc.format,
					Headers:      http.Header{"Authorization": {"Bearer caller-a"}},
				})
				return errExec
			}

			for n := 1; n <= 2; n++ {
				if errTurn := turn(n); errTurn != nil {
					t.Fatalf("turn %d failed: %v", n, errTurn)
				}
			}
			if executed[len(executed)-1] != "cred-a" {
				t.Fatalf("session did not settle on cred-a: executed=%v pins=%v", executed, dispatcher.pinned)
			}

			mu.Lock()
			limited["cred-a"] = true
			mu.Unlock()

			err3 := turn(3)
			start4 := len(dispatcher.pinned)
			err4 := turn(4)
			if err3 != nil {
				t.Errorf("turn 3 (429 on bound credential, healthy credential available) failed: %v", err3)
			}
			if err4 != nil {
				t.Errorf("turn 4 failed: %v", err4)
			}
			if !slices.Contains(executed, "cred-b") {
				t.Errorf("cred-b was never tried: executed=%v pins=%v excluded=%v", executed, dispatcher.pinned, dispatcher.excluded)
			}
			for _, p := range dispatcher.pinned[start4:] {
				if p == "cred-a" {
					t.Errorf("turn 4 was still pinned to rate-limited cred-a: pins=%v", dispatcher.pinned)
				}
			}
			if got := dispatcher.pinned[len(dispatcher.pinned)-1]; got != "cred-b" {
				t.Errorf("turn 4 pinned = %q, want cred-b (rebound after failover)", got)
			}
		})
	}
}

func TestHomeLCPSessionStreamFailsOverAfter429(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPFailoverDispatcher{
		provider: "claude",
		model:    "claude-sonnet-4-6",
		pool:     []string{"cred-a", "cred-b"},
		cooling:  map[string]bool{},
	}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var mu sync.Mutex
	limited := map[string]bool{}
	var executed []string
	manager.RegisterExecutor(&homeLCPStreamExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
		onStream: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			mu.Lock()
			defer mu.Unlock()
			executed = append(executed, auth.ID)
			if limited[auth.ID] {
				dispatcher.mu2.Lock()
				dispatcher.cooling[auth.ID] = true
				dispatcher.mu2.Unlock()
				return nil, homeLCPFailover429Err{}
			}
			ch := make(chan cliproxyexecutor.StreamChunk, 1)
			ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
			close(ch)
			return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
		},
	})

	turn := func(n int) error {
		stream, errStream := manager.ExecuteStream(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Stream:       true,
			Headers:      http.Header{"Authorization": {"Bearer caller-stream"}},
		})
		if errStream != nil {
			return errStream
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("stream turn %d failed: %v", n, errTurn)
		}
	}

	mu.Lock()
	limited["cred-a"] = true
	mu.Unlock()

	if err3 := turn(3); err3 != nil {
		t.Fatalf("stream turn 3 failed after 429: %v", err3)
	}
	start4 := len(dispatcher.pinned)
	if err4 := turn(4); err4 != nil {
		t.Fatalf("stream turn 4 failed: %v", err4)
	}
	if !slices.Contains(executed, "cred-b") {
		t.Fatalf("cred-b was never tried on stream: executed=%v", executed)
	}
	for _, p := range dispatcher.pinned[start4:] {
		if p != "cred-b" {
			t.Fatalf("stream turn 4 pinned = %q, want cred-b", p)
		}
	}
}

func TestHomeLCPSessionFailoverRespectsRebindPolicy(t *testing.T) {
	t.Run("rebind_never_keeps_pin", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		dispatcher := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

		var mu sync.Mutex
		limited := map[string]bool{}
		var executed []string
		manager.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				executed = append(executed, auth.ID)
				if limited[auth.ID] {
					dispatcher.mu2.Lock()
					dispatcher.cooling[auth.ID] = true
					dispatcher.mu2.Unlock()
					return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		turn := func(n int) error {
			_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: buildClaudeTurnPayload(n),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-never"}},
			})
			return errExec
		}

		for n := 1; n <= 2; n++ {
			if errTurn := turn(n); errTurn != nil {
				t.Fatalf("turn %d failed: %v", n, errTurn)
			}
		}
		mu.Lock()
		limited["cred-a"] = true
		mu.Unlock()

		if err3 := turn(3); err3 == nil {
			t.Fatal("rebind-on=never turn 3 unexpectedly succeeded")
		}
		if slices.Contains(executed, "cred-b") {
			t.Fatalf("rebind-on=never must not fail over to cred-b: executed=%v", executed)
		}
		start4 := len(dispatcher.pinned)
		if err4 := turn(4); err4 == nil {
			t.Fatal("rebind-on=never turn 4 unexpectedly succeeded")
		}
		if len(dispatcher.pinned[start4:]) == 0 || dispatcher.pinned[start4] != "cred-a" {
			t.Fatalf("rebind-on=never turn 4 pins = %v, want cred-a", dispatcher.pinned[start4:])
		}
	})

	t.Run("rebind_on_models_keeps_pin_only_for_listed_model", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:       &RoundRobinSelector{},
			RebindOn:       SessionAffinityRebindOnAny,
			RebindOnModels: []string{"claude-sonnet-4-6"},
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		dispatcher := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

		var mu sync.Mutex
		limited := map[string]bool{}
		var executed []string
		manager.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				executed = append(executed, auth.ID)
				if limited[auth.ID] {
					dispatcher.mu2.Lock()
					dispatcher.cooling[auth.ID] = true
					dispatcher.mu2.Unlock()
					return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		turn := func(model, caller string, n int) error {
			_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: buildClaudeTurnPayload(n),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer " + caller}},
			})
			return errExec
		}

		// Listed model stays pinned.
		for n := 1; n <= 2; n++ {
			if errTurn := turn("claude-sonnet-4-6", "caller-listed", n); errTurn != nil {
				t.Fatalf("listed turn %d failed: %v", n, errTurn)
			}
		}
		mu.Lock()
		limited["cred-a"] = true
		mu.Unlock()
		if err3 := turn("claude-sonnet-4-6", "caller-listed", 3); err3 == nil {
			t.Fatal("listed model turn 3 unexpectedly succeeded")
		}
		if slices.Contains(executed, "cred-b") {
			t.Fatalf("listed model must not fail over to cred-b: executed=%v", executed)
		}

		// Unlisted model fails over cleanly.
		mu.Lock()
		limited["cred-a"] = false
		executed = nil
		mu.Unlock()
		dispatcher.mu2.Lock()
		dispatcher.cooling["cred-a"] = false
		dispatcher.mu2.Unlock()

		for n := 1; n <= 2; n++ {
			if errTurn := turn("claude-haiku-4-5", "caller-unlisted", n); errTurn != nil {
				t.Fatalf("unlisted turn %d failed: %v", n, errTurn)
			}
		}
		mu.Lock()
		limited["cred-a"] = true
		mu.Unlock()
		if err3 := turn("claude-haiku-4-5", "caller-unlisted", 3); err3 != nil {
			t.Fatalf("unlisted model turn 3 failed: %v", err3)
		}
		if !slices.Contains(executed, "cred-b") {
			t.Fatalf("unlisted model did not fail over to cred-b: executed=%v", executed)
		}
	})

	t.Run("rebind_quota_rebinds_on_429_and_keeps_pin_on_502", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnQuota,
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		dispatcher := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

		var mu sync.Mutex
		var failMode string
		var executed []string
		manager.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu.Lock()
				mode := failMode
				executed = append(executed, auth.ID)
				mu.Unlock()
				if auth.ID == "cred-a" {
					switch mode {
					case "502":
						return cliproxyexecutor.Response{}, homeLCPFailover502Err{}
					case "429":
						dispatcher.mu2.Lock()
						dispatcher.cooling[auth.ID] = true
						dispatcher.mu2.Unlock()
						return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
					}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		turn := func(n int) error {
			_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: buildClaudeTurnPayload(n),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-quota"}},
			})
			return errExec
		}

		for n := 1; n <= 2; n++ {
			if errTurn := turn(n); errTurn != nil {
				t.Fatalf("turn %d failed: %v", n, errTurn)
			}
		}

		// Transient 502 must preserve binding to cred-a on subsequent healthy turn.
		mu.Lock()
		failMode = "502"
		mu.Unlock()
		_ = turn(3)

		mu.Lock()
		failMode = ""
		mu.Unlock()
		start4 := len(dispatcher.pinned)
		if err4 := turn(4); err4 != nil {
			t.Fatalf("turn 4 after transient 502 failed: %v", err4)
		}
		if len(dispatcher.pinned[start4:]) == 0 || dispatcher.pinned[start4] != "cred-a" {
			t.Fatalf("turn 4 after transient 502 pins = %v, want preserved cred-a", dispatcher.pinned[start4:])
		}

		// Quota 429 must release route and rebind to cred-b.
		mu.Lock()
		failMode = "429"
		mu.Unlock()
		if err5 := turn(5); err5 != nil {
			t.Fatalf("turn 5 after quota 429 failed: %v", err5)
		}
		start6 := len(dispatcher.pinned)
		if err6 := turn(6); err6 != nil {
			t.Fatalf("turn 6 after quota failover failed: %v", err6)
		}
		if len(dispatcher.pinned[start6:]) == 0 || dispatcher.pinned[start6] != "cred-b" {
			t.Fatalf("turn 6 after quota 429 pins = %v, want cred-b", dispatcher.pinned[start6:])
		}
	})
}

func TestHomeLCPSessionFailsOverWhenBoundCredentialExternallyCooled(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPFailoverDispatcher{
		provider: "claude",
		model:    "claude-sonnet-4-6",
		pool:     []string{"cred-a", "cred-b"},
		cooling:  map[string]bool{},
	}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var mu sync.Mutex
	var executed []string
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
		onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			mu.Lock()
			executed = append(executed, auth.ID)
			mu.Unlock()
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-external-cool"}},
		})
		return errExec
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("turn %d failed: %v", n, errTurn)
		}
	}

	// Simulate another session/node cooling cred-a in Home before turn 3 arrives here.
	dispatcher.mu2.Lock()
	dispatcher.cooling["cred-a"] = true
	dispatcher.mu2.Unlock()

	if err3 := turn(3); err3 != nil {
		t.Fatalf("turn 3 when bound cred-a externally cooled failed: %v", err3)
	}
	if !slices.Contains(executed, "cred-b") {
		t.Fatalf("cred-b was never tried after external cooldown: executed=%v pins=%v", executed, dispatcher.pinned)
	}
	start4 := len(dispatcher.pinned)
	if err4 := turn(4); err4 != nil {
		t.Fatalf("turn 4 failed: %v", err4)
	}
	if len(dispatcher.pinned[start4:]) == 0 || dispatcher.pinned[start4] != "cred-b" {
		t.Fatalf("turn 4 pins = %v, want cred-b", dispatcher.pinned[start4:])
	}

	t.Run("rebind_never_keeps_pin_on_external_cooldown", func(t *testing.T) {
		neverSelector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		defer neverSelector.Stop()
		neverMgr := NewManager(nil, neverSelector, nil)
		neverMgr.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		neverDisp := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		neverMgr.PublishHomeDispatch(neverDisp, executionregistry.New(), 1)
		var neverExec []string
		neverMgr.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				neverExec = append(neverExec, auth.ID)
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})
		neverTurn := func(n int) error {
			_, errExec := neverMgr.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: buildClaudeTurnPayload(n),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-external-never"}},
			})
			return errExec
		}
		for n := 1; n <= 2; n++ {
			if errTurn := neverTurn(n); errTurn != nil {
				t.Fatalf("turn %d failed: %v", n, errTurn)
			}
		}
		neverDisp.mu2.Lock()
		neverDisp.cooling["cred-a"] = true
		neverDisp.mu2.Unlock()
		if err3 := neverTurn(3); err3 == nil {
			t.Fatal("rebind-on=never unexpectedly succeeded when cred-a was externally cooled")
		}
		if slices.Contains(neverExec, "cred-b") {
			t.Fatalf("rebind-on=never failed over to cred-b on external cooldown: executed=%v", neverExec)
		}
	})
}

func TestHomeLCPSessionReplayIdenticalPayloadFailsOverAfter429(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPFailoverDispatcher{
		provider: "claude",
		model:    "claude-sonnet-4-6",
		pool:     []string{"cred-a", "cred-b"},
		cooling:  map[string]bool{},
	}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var mu sync.Mutex
	limited := map[string]bool{}
	var executed []string
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
		onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			executed = append(executed, auth.ID)
			if limited[auth.ID] {
				dispatcher.mu2.Lock()
				dispatcher.cooling[auth.ID] = true
				dispatcher.mu2.Unlock()
				return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
			}
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	send := func(payload []byte) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-replay"}},
		})
		return errExec
	}

	// Build two successful trajectories under the same session on cred-a.
	if errTurn1 := send(buildClaudeTurnPayload(1)); errTurn1 != nil {
		t.Fatalf("turn 1 failed: %v", errTurn1)
	}
	payload2 := buildClaudeTurnPayload(2)
	if errTurn2 := send(payload2); errTurn2 != nil {
		t.Fatalf("turn 2 failed: %v", errTurn2)
	}

	// Replay the exact same turn 2 payload while cred-a is rate-limited.
	mu.Lock()
	limited["cred-a"] = true
	mu.Unlock()
	if errReplay := send(payload2); errReplay != nil {
		t.Fatalf("replayed turn 2 failed after 429: %v", errReplay)
	}
	if !slices.Contains(executed, "cred-b") {
		t.Fatalf("replayed turn 2 did not fail over to cred-b: executed=%v", executed)
	}

	start3 := len(dispatcher.pinned)
	if errTurn3 := send(buildClaudeTurnPayload(3)); errTurn3 != nil {
		t.Fatalf("turn 3 after replay failover failed: %v", errTurn3)
	}
	if len(dispatcher.pinned[start3:]) == 0 || dispatcher.pinned[start3] != "cred-b" {
		t.Fatalf("turn 3 pins = %v, want cred-b", dispatcher.pinned[start3:])
	}
}

func TestHomeLCPSessionForkAndCompactionFailOverPreservingParent(t *testing.T) {
	t.Run("fork_fails_over_without_unbinding_parent", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		dispatcher := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

		var mu sync.Mutex
		failForkOnA := false
		var executed []string
		manager.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				executed = append(executed, auth.ID)
				if failForkOnA && auth.ID == "cred-a" {
					return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		send := func(payload []byte) error {
			_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-fork"}},
			})
			return errExec
		}

		parent2 := []byte(`{"messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
		if err1 := send([]byte(`{"messages":[{"role":"user","content":"u1"}]}`)); err1 != nil {
			t.Fatalf("parent turn 1 failed: %v", err1)
		}
		if err2 := send(parent2); err2 != nil {
			t.Fatalf("parent turn 2 failed: %v", err2)
		}

		// Divergent fork from turn 1 fails with 429 on cred-a and must fail over to cred-b.
		mu.Lock()
		failForkOnA = true
		mu.Unlock()
		forkPayload := []byte(`{"messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2-fork"}]}`)
		if errFork := send(forkPayload); errFork != nil {
			t.Fatalf("fork failed after 429 on cred-a: %v", errFork)
		}
		if executed[len(executed)-1] != "cred-b" {
			t.Fatalf("fork did not fail over to cred-b: executed=%v", executed)
		}

		// Parent session must remain bound to cred-a.
		mu.Lock()
		failForkOnA = false
		mu.Unlock()
		startParent3 := len(dispatcher.pinned)
		parent3 := []byte(`{"messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},{"role":"user","content":"u3"}]}`)
		if errParent3 := send(parent3); errParent3 != nil {
			t.Fatalf("parent turn 3 failed: %v", errParent3)
		}
		if len(dispatcher.pinned[startParent3:]) == 0 || dispatcher.pinned[startParent3] != "cred-a" {
			t.Fatalf("parent turn 3 pins = %v, want preserved cred-a", dispatcher.pinned[startParent3:])
		}
	})

	t.Run("compaction_fails_over_without_unbinding_parent", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		dispatcher := &homeLCPFailoverDispatcher{
			provider: "claude",
			model:    "claude-sonnet-4-6",
			pool:     []string{"cred-a", "cred-b"},
			cooling:  map[string]bool{},
		}
		manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

		var mu sync.Mutex
		failCompactionOnA := false
		var executed []string
		manager.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				executed = append(executed, auth.ID)
				if failCompactionOnA && auth.ID == "cred-a" {
					return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		send := func(payload []byte) error {
			_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-compact"}},
			})
			return errExec
		}

		parentFull := []byte(`{"messages":[{"role":"user","content":"c1"},{"role":"assistant","content":"r1"},{"role":"user","content":"c2"},{"role":"assistant","content":"r2"},{"role":"user","content":"c3"},{"role":"assistant","content":"r3"},{"role":"user","content":"c4"}]}`)
		if errParent := send(parentFull); errParent != nil {
			t.Fatalf("parent full turn failed: %v", errParent)
		}

		// Compaction replaces early history with a summary while preserving trailing overlap.
		mu.Lock()
		failCompactionOnA = true
		mu.Unlock()
		compacted := []byte(`{"messages":[{"role":"user","content":"summary"},{"role":"assistant","content":"r2"},{"role":"user","content":"c3"},{"role":"assistant","content":"r3"},{"role":"user","content":"c4"},{"role":"assistant","content":"r4"},{"role":"user","content":"c5"}]}`)
		if errCompact := send(compacted); errCompact != nil {
			t.Fatalf("compaction turn failed after 429 on cred-a: %v", errCompact)
		}
		if executed[len(executed)-1] != "cred-b" {
			t.Fatalf("compaction did not fail over to cred-b: executed=%v", executed)
		}

		// Original parent trajectory remains bound to cred-a.
		mu.Lock()
		failCompactionOnA = false
		mu.Unlock()
		startParentNext := len(dispatcher.pinned)
		parentNext := []byte(`{"messages":[{"role":"user","content":"c1"},{"role":"assistant","content":"r1"},{"role":"user","content":"c2"},{"role":"assistant","content":"r2"},{"role":"user","content":"c3"},{"role":"assistant","content":"r3"},{"role":"user","content":"c4"},{"role":"assistant","content":"r4"},{"role":"user","content":"c5-parent"}]}`)
		if errParentNext := send(parentNext); errParentNext != nil {
			t.Fatalf("parent continuation failed: %v", errParentNext)
		}
		if len(dispatcher.pinned[startParentNext:]) == 0 || dispatcher.pinned[startParentNext] != "cred-a" {
			t.Fatalf("parent continuation pins = %v, want preserved cred-a", dispatcher.pinned[startParentNext:])
		}
	})
}

type homeLCPSchedulerRejectDispatcher struct {
	homeVertexDispatchStub
	mu2                sync.Mutex
	rejectNext         bool
	cooldownThenReject bool
	pinnedCalls        []string
}

func (d *homeLCPSchedulerRejectDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pinned string) ([]byte, error) {
	d.mu2.Lock()
	defer d.mu2.Unlock()
	d.pinnedCalls = append(d.pinnedCalls, pinned)
	if d.cooldownThenReject {
		if pinned == "cred-a" {
			return []byte(`{"error":{"type":"model_cooldown","message":"cred-a cooling","retryable":true,"retry_after_ms":60000}}`), nil
		}
		return []byte(`{"error":{"type":"scheduler_rejected","message":"unpinned plugin policy rejected"}}`), nil
	}
	if d.rejectNext {
		return []byte(`{"error":{"type":"scheduler_rejected","message":"plugin policy rejected"}}`), nil
	}
	pick := pinned
	if pick == "" {
		pick = "cred-a"
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: pick, Provider: "claude", Status: StatusActive}})
}

func TestHomeLCPSessionSchedulerRejectedPreservesBindingAndDoesNotRedispatch(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPSchedulerRejectDispatcher{}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-sched-reject"}},
		})
		return errExec
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("turn %d failed: %v", n, errTurn)
		}
	}

	dispatcher.mu2.Lock()
	dispatcher.rejectNext = true
	beforeReject := len(dispatcher.pinnedCalls)
	dispatcher.mu2.Unlock()

	err3 := turn(3)
	var authErr *Error
	if !errors.As(err3, &authErr) || authErr == nil || authErr.Code != "auth_unavailable" || authErr.Message != "plugin policy rejected" {
		t.Fatalf("turn 3 err = %v, want unwrapped scheduler_rejected auth_unavailable error", err3)
	}
	dispatcher.mu2.Lock()
	rejectCalls := slices.Clone(dispatcher.pinnedCalls[beforeReject:])
	dispatcher.rejectNext = false
	beforeTurn4 := len(dispatcher.pinnedCalls)
	dispatcher.mu2.Unlock()

	if len(rejectCalls) != 1 || rejectCalls[0] != "cred-a" {
		t.Fatalf("scheduler_rejected dispatches = %v, want single pinned call [cred-a]", rejectCalls)
	}
	if err4 := turn(4); err4 != nil {
		t.Fatalf("turn 4 failed: %v", err4)
	}
	dispatcher.mu2.Lock()
	turn4Calls := slices.Clone(dispatcher.pinnedCalls[beforeTurn4:])
	dispatcher.mu2.Unlock()
	if len(turn4Calls) == 0 || turn4Calls[0] != "cred-a" {
		t.Fatalf("turn 4 pins after scheduler_rejected = %v, want preserved cred-a", turn4Calls)
	}

	// If pinned dispatch returns model_cooldown and the unpinned retry returns
	// scheduler_rejected, the terminal scheduler_rejected error must not be
	// overwritten by the earlier model_cooldown error.
	dispatcher.mu2.Lock()
	dispatcher.cooldownThenReject = true
	dispatcher.mu2.Unlock()
	err5 := turn(5)
	var cooldown *homeDispatchRetryAfterError
	if errors.As(err5, &cooldown) {
		t.Fatalf("turn 5 returned model_cooldown %v instead of unpinned scheduler_rejected", err5)
	}
	var rejectErr *Error
	if !errors.As(err5, &rejectErr) || rejectErr == nil || rejectErr.Code != "auth_unavailable" || rejectErr.Message != "unpinned plugin policy rejected" {
		t.Fatalf("turn 5 err = %v, want unwrapped scheduler_rejected error", err5)
	}
}

func TestHomeLCPSessionCrossAccountAntigravityPreservesPinOnUpstream429(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPFailoverDispatcher{
		provider: "antigravity",
		model:    "claude-sonnet-4-6",
		pool:     []string{"ag-a", "ag-b", "ag-c"},
		cooling:  map[string]bool{},
	}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var mu sync.Mutex
	limited := map[string]bool{}
	var executed []string
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "antigravity"},
		onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			executed = append(executed, auth.ID)
			if limited[auth.ID] {
				dispatcher.mu2.Lock()
				dispatcher.cooling[auth.ID] = true
				dispatcher.mu2.Unlock()
				return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
			}
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-ag-xa"}},
		})
		return errExec
	}

	// Turn 1 settles on ag-a.
	if err1 := turn(1); err1 != nil {
		t.Fatalf("turn 1 failed: %v", err1)
	}
	// Turn 2 gets 429 on ag-a and legitimately fails over once to ag-b (now crossAccount=true).
	mu.Lock()
	limited["ag-a"] = true
	mu.Unlock()
	if err2 := turn(2); err2 != nil {
		t.Fatalf("turn 2 first failover to ag-b failed: %v", err2)
	}
	if executed[len(executed)-1] != "ag-b" {
		t.Fatalf("turn 2 did not settle on ag-b: executed=%v", executed)
	}

	// Turn 3 gets upstream 429 on cross-account ag-b: must NOT release route or fail over to ag-c.
	mu.Lock()
	limited["ag-b"] = true
	mu.Unlock()
	if err3 := turn(3); err3 == nil {
		t.Fatal("turn 3 unexpectedly succeeded on second cross-account Antigravity failover")
	}
	if slices.Contains(executed, "ag-c") {
		t.Fatalf("upstream 429 on cross-account Antigravity failed over to ag-c: executed=%v", executed)
	}
	start4 := len(dispatcher.pinned)
	if err4 := turn(4); err4 == nil {
		t.Fatal("turn 4 unexpectedly succeeded while cross-account ag-b is cooling")
	}
	if len(dispatcher.pinned[start4:]) == 0 || dispatcher.pinned[start4] != "ag-b" {
		t.Fatalf("turn 4 pins = %v, want preserved ag-b", dispatcher.pinned[start4:])
	}

	t.Run("immediate_429_on_first_cross_account_antigravity_attempt_refuses_third_account", func(t *testing.T) {
		sel2 := NewSessionAffinitySelector(&RoundRobinSelector{})
		defer sel2.Stop()
		mgr2 := NewManager(nil, sel2, nil)
		mgr2.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		disp2 := &homeLCPFailoverDispatcher{
			provider: "antigravity",
			model:    "claude-sonnet-4-6",
			pool:     []string{"ag-a", "ag-b", "ag-c"},
			cooling:  map[string]bool{},
		}
		mgr2.PublishHomeDispatch(disp2, executionregistry.New(), 1)

		var mu2 sync.Mutex
		limited2 := map[string]bool{}
		var exec2 []string
		mgr2.RegisterExecutor(&homeCaptureExecutor{
			schedulerTestExecutor: schedulerTestExecutor{provider: "antigravity"},
			onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				mu2.Lock()
				defer mu2.Unlock()
				exec2 = append(exec2, auth.ID)
				if limited2[auth.ID] {
					disp2.mu2.Lock()
					disp2.cooling[auth.ID] = true
					disp2.mu2.Unlock()
					return cliproxyexecutor.Response{}, homeLCPFailover429Err{}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			},
		})

		turn2 := func(n int) error {
			_, errExec := mgr2.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: buildClaudeTurnPayload(n),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"Authorization": {"Bearer caller-ag-xa-immediate"}},
			})
			return errExec
		}

		// Turn 1 settles on ag-a.
		if errTurn1 := turn2(1); errTurn1 != nil {
			t.Fatalf("turn 1 failed: %v", errTurn1)
		}
		// Both ag-a and ag-b return 429 on Turn 2: A->B is allowed once, but B's
		// immediate 429 must keep the route on ag-b and refuse failing over to ag-c.
		mu2.Lock()
		limited2["ag-a"] = true
		limited2["ag-b"] = true
		mu2.Unlock()
		if errTurn2 := turn2(2); errTurn2 == nil {
			t.Fatal("turn 2 unexpectedly succeeded by failing over to ag-c")
		}
		if slices.Contains(exec2, "ag-c") {
			t.Fatalf("immediate 429 on first cross-account Antigravity attempt failed over to ag-c: executed=%v", exec2)
		}
		startTurn3 := len(disp2.pinned)
		_ = turn2(3)
		if len(disp2.pinned[startTurn3:]) == 0 || disp2.pinned[startTurn3] != "ag-b" {
			t.Fatalf("turn 3 pins = %v, want preserved ag-b", disp2.pinned[startTurn3:])
		}
	})
}

func TestHomeLCPRouteReleaseChecksVersionAndGrantDeterministically(t *testing.T) {
	now := time.Now()
	var cache homeSessionAliasCache
	const key = "ctx:v1:home-lcp-route:test-version"

	v1, ok1 := cache.claimLCPRoute(key, "antigravity", "ag-a", "home:grant-1", time.Hour, now)
	if !ok1 || v1 == 0 {
		t.Fatalf("claimLCPRoute v1 = (%d, %v), want positive version", v1, ok1)
	}
	// A concurrent request re-claims the same credential and bumps the route version.
	v2, ok2 := cache.claimLCPRoute(key, "antigravity", "ag-a", "home:grant-1", time.Hour, now.Add(time.Second))
	if !ok2 || v2 <= v1 {
		t.Fatalf("claimLCPRoute v2 = (%d, %v), want version > %d", v2, ok2, v1)
	}

	// Zero version (e.g. from a transient un-claimed failover) must never act as a wildcard.
	if removed, conflicted := cache.releaseLCPRoute(key, "ag-a", "home:grant-1", 0, now.Add(2*time.Second)); removed || !conflicted {
		t.Fatalf("zero version release = (removed=%v, conflicted=%v), want (false, true)", removed, conflicted)
	}

	// Stale release with v1 must conflict and leave v2 intact.
	if removed, conflicted := cache.releaseLCPRoute(key, "ag-a", "home:grant-1", v1, now.Add(2*time.Second)); removed || !conflicted {
		t.Fatalf("stale v1 release = (removed=%v, conflicted=%v), want (false, true)", removed, conflicted)
	}
	if entry, found := cache.peekEntry(now.Add(2*time.Second), key); !found || entry.lcpRouteVersion != v2 {
		t.Fatalf("route after stale v1 release = (%+v, %v), want v2=%d preserved", entry, found, v2)
	}

	// Mismatched grant must also conflict and leave v2 intact.
	if removed, conflicted := cache.releaseLCPRoute(key, "ag-a", "home:grant-other", v2, now.Add(2*time.Second)); removed || !conflicted {
		t.Fatalf("mismatched grant release = (removed=%v, conflicted=%v), want (false, true)", removed, conflicted)
	}

	// Matching version and grant removes the route cleanly.
	if removed, conflicted := cache.releaseLCPRoute(key, "ag-a", "home:grant-1", v2, now.Add(2*time.Second)); !removed || conflicted {
		t.Fatalf("matching v2 release = (removed=%v, conflicted=%v), want (true, false)", removed, conflicted)
	}
	if _, found := cache.peekEntry(now.Add(2*time.Second), key); found {
		t.Fatal("route still present after matching v2 release")
	}

	// Manager-level deterministic check: a transient failover failure without a claimed
	// route version (version 0) must not delete a newly claimed route for the same auth.
	sel := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer sel.Stop()
	mgr := NewManager(nil, sel, nil)
	meta := map[string]any{
		cliproxyexecutor.CallerScopeMetadataKey:             "caller-zero-ver",
		cliproxyexecutor.LCPAffinitySessionIDMetadataKey:    "lcp:sess-zero-ver",
		cliproxyexecutor.SessionAffinityProviderMetadataKey: homeDefaultLCPProvider,
	}
	rk := homeLCPRouteKey(meta, "lcp:sess-zero-ver")
	claimedVer, okClaim := mgr.homeSessionAliases.claimLCPRoute(rk, "claude", "cred-b", "", time.Hour, now)
	if !okClaim || claimedVer == 0 {
		t.Fatalf("claimLCPRoute = (%d, %v), want positive version", claimedVer, okClaim)
	}
	mgr.releaseHomeLCPRouteOnFailure(Result{
		AuthID:   "cred-b",
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusTooManyRequests},
		Options:  cliproxyexecutor.Options{Metadata: meta},
	}, sel)
	if entry, found := mgr.homeSessionAliases.peekEntry(now, rk); !found || entry.authID != "cred-b" || entry.lcpRouteVersion != claimedVer {
		t.Fatalf("route after version-0 transient failure = (%+v, %v), want cred-b v%d preserved", entry, found, claimedVer)
	}
}

type homeLCPTransientDispatchDispatcher struct {
	homeVertexDispatchStub
	mu2                  sync.Mutex
	unavailablePinned    bool
	pinnedCalls          []string
	dispatchedCredential []string
}

func (d *homeLCPTransientDispatchDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, excluded []string, pinned string) ([]byte, error) {
	d.mu2.Lock()
	defer d.mu2.Unlock()
	d.pinnedCalls = append(d.pinnedCalls, pinned)
	if pinned == "cred-a" && d.unavailablePinned {
		return []byte(`{"error":{"type":"auth_unavailable","message":"transiently unavailable"}}`), nil
	}
	pick := pinned
	if pick == "" {
		if slices.Contains(excluded, "cred-a") {
			pick = "cred-b"
		} else {
			pick = "cred-a"
		}
	}
	d.dispatchedCredential = append(d.dispatchedCredential, pick)
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: pick, Provider: "claude", Status: StatusActive}})
}

func TestHomeLCPSessionRebindQuotaTransientDispatchAuthUnavailablePreservesPin(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPTransientDispatchDispatcher{}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-quota-dispatch"}},
		})
		return errExec
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("turn %d failed: %v", n, errTurn)
		}
	}

	// Turn 3 gets transient auth_unavailable (503) at dispatch: should fail over transiently
	// to cred-b for this request without permanently unbinding cred-a.
	dispatcher.mu2.Lock()
	dispatcher.unavailablePinned = true
	dispatcher.mu2.Unlock()
	if err3 := turn(3); err3 != nil {
		t.Fatalf("turn 3 transient dispatch failover failed: %v", err3)
	}
	dispatcher.mu2.Lock()
	lastCred3 := dispatcher.dispatchedCredential[len(dispatcher.dispatchedCredential)-1]
	dispatcher.unavailablePinned = false
	start4 := len(dispatcher.pinnedCalls)
	dispatcher.mu2.Unlock()
	if lastCred3 != "cred-b" {
		t.Fatalf("turn 3 credential = %q, want cred-b", lastCred3)
	}

	// Turn 4 must still pin back to cred-a once transient unavailability clears.
	if err4 := turn(4); err4 != nil {
		t.Fatalf("turn 4 failed: %v", err4)
	}
	dispatcher.mu2.Lock()
	pins4 := slices.Clone(dispatcher.pinnedCalls[start4:])
	dispatcher.mu2.Unlock()
	if len(pins4) == 0 || pins4[0] != "cred-a" {
		t.Fatalf("turn 4 pins = %v, want preserved cred-a", pins4)
	}
}

type homeLCPCooldownThenNotFoundDispatcher struct {
	homeVertexDispatchStub
	mu2     sync.Mutex
	cooling bool
}

func (d *homeLCPCooldownThenNotFoundDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, excluded []string, pinned string) ([]byte, error) {
	d.mu2.Lock()
	defer d.mu2.Unlock()
	if d.cooling {
		if pinned == "cred-a" {
			return []byte(`{"error":{"type":"model_cooldown","message":"cred-a cooling","retryable":true,"retry_after_ms":60000}}`), nil
		}
		return nil, home.ErrAuthNotFound
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: "cred-a", Provider: "claude", Status: StatusActive}})
}

func TestHomeLCPSessionPreservesModelCooldownWhenNoAlternativeExists(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPCooldownThenNotFoundDispatcher{}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-sole-cool"}},
		})
		return errExec
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("turn %d failed: %v", n, errTurn)
		}
	}

	dispatcher.mu2.Lock()
	dispatcher.cooling = true
	dispatcher.mu2.Unlock()

	err3 := turn(3)
	if err3 == nil {
		t.Fatal("expected error when sole credential is cooling")
	}
	var cooldown *homeDispatchRetryAfterError
	if !errors.As(err3, &cooldown) || cooldown == nil || cooldown.cause == nil || cooldown.cause.Code != "model_cooldown" {
		t.Fatalf("turn 3 err = %#v, want preserved model_cooldown error", err3)
	}
	if cooldown.RetryAfter() == nil || *cooldown.RetryAfter() != 60*time.Second {
		t.Fatalf("turn 3 RetryAfter = %v, want 60s", cooldown.RetryAfter())
	}
}

type homeLCPLegacyDispatcher struct {
	mu      sync.Mutex
	cooling bool
	calls   int
}

func (*homeLCPLegacyDispatcher) HeartbeatOK() bool       { return true }
func (*homeLCPLegacyDispatcher) AbortAmbiguousDispatch() {}
func (d *homeLCPLegacyDispatcher) RPopAuth(_ context.Context, _ string, _ string, _ http.Header, _ int) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.cooling && d.calls == 3 {
		return []byte(`{"error":{"type":"model_cooldown","message":"cred-a cooling","retryable":true,"retry_after_ms":30000}}`), nil
	}
	// Legacy dispatcher ignores excludedAuthIDList and returns cred-a again on retry.
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: "cred-a", Provider: "claude", Status: StatusActive}})
}

func TestHomeLCPSessionRejectsLocallyExcludedCredentialFromLegacyDispatcher(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeLCPLegacyDispatcher{}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var execCount int
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "claude"},
		onExecute: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			execCount++
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	turn := func(n int) error {
		_, errExec := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: buildClaudeTurnPayload(n),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Authorization": {"Bearer caller-legacy"}},
		})
		return errExec
	}

	for n := 1; n <= 2; n++ {
		if errTurn := turn(n); errTurn != nil {
			t.Fatalf("turn %d failed: %v", n, errTurn)
		}
	}
	beforeExec := execCount
	dispatcher.mu.Lock()
	dispatcher.cooling = true
	dispatcher.mu.Unlock()

	err3 := turn(3)
	if err3 == nil {
		t.Fatal("expected error when legacy dispatcher returns locally excluded cred-a")
	}
	if execCount != beforeExec {
		t.Fatalf("executor ran %d times on locally excluded cred-a, want 0", execCount-beforeExec)
	}
	var cooldown *homeDispatchRetryAfterError
	if !errors.As(err3, &cooldown) || cooldown == nil || cooldown.cause == nil || cooldown.cause.Code != "model_cooldown" {
		t.Fatalf("turn 3 err = %#v, want preserved model_cooldown error", err3)
	}
}
