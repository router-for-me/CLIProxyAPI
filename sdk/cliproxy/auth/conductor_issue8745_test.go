package auth

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue8745ResultHook struct {
	NoopHook
	mu      sync.Mutex
	results []Result
}

func (h *issue8745ResultHook) OnResult(_ context.Context, result Result) {
	h.mu.Lock()
	h.results = append(h.results, result)
	h.mu.Unlock()
}

func (h *issue8745ResultHook) Results() []Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Result, len(h.results))
	copy(out, h.results)
	return out
}

type issue8745Executor struct {
	id            string
	mu            sync.Mutex
	execCalls     []string
	prepareCalls  []string
	failFirstID   string
	failRemaining int
	failErr       error
	onFail        func(authID string)
}

func (e *issue8745Executor) Identifier() string { return e.id }

func (e *issue8745Executor) ShouldPrepareRequestAuth(*Auth) bool { return true }

func (e *issue8745Executor) PrepareRequestAuth(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.prepareCalls = append(e.prepareCalls, auth.ID)
	e.mu.Unlock()
	return auth, nil
}

func (e *issue8745Executor) nextError(authID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.execCalls = append(e.execCalls, authID)
	if e.failFirstID == "" {
		e.failFirstID = authID
	}
	if authID == e.failFirstID && e.failRemaining > 0 {
		e.failRemaining--
		onFail := e.onFail
		err := e.failErr
		if onFail != nil {
			e.mu.Unlock()
			onFail(authID)
			e.mu.Lock()
		}
		return err
	}
	return nil
}

func (e *issue8745Executor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errNext := e.nextError(auth.ID); errNext != nil {
		return cliproxyexecutor.Response{}, errNext
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *issue8745Executor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if errNext := e.nextError(auth.ID); errNext != nil {
		return nil, errNext
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue8745Executor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue8745Executor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errNext := e.nextError(auth.ID); errNext != nil {
		return cliproxyexecutor.Response{}, errNext
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":10}`)}, nil
}

func (e *issue8745Executor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *issue8745Executor) snapshot() (firstID string, execCalls, prepareCalls []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	execCalls = append([]string(nil), e.execCalls...)
	prepareCalls = append([]string(nil), e.prepareCalls...)
	return e.failFirstID, execCalls, prepareCalls
}

func TestIssue8745_BoundAntigravityMidRequestFailureDoesNotReplayOrBlameSibling(t *testing.T) {
	const model = "gemini-2.5-pro"
	boundPayload := []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-bound-1"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
	unboundPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)

	err503 := &Error{
		Code:       "service_unavailable",
		Message:    "No capacity available",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}
	err403Validation := &Error{
		Code:       "permission_denied",
		Message:    "Verify your account to continue. VALIDATION_REQUIRED",
		HTTPStatus: http.StatusForbidden,
	}

	type opSpec struct {
		name string
		run  func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error
	}
	ops := []opSpec{
		{
			name: "execute",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExec := m.Execute(ctx, []string{"antigravity"}, req, opts)
				return errExec
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				res, errStream := m.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
				if errStream != nil {
					return errStream
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						return chunk.Err
					}
				}
				return nil
			},
		},
		{
			name: "count",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errCount := m.ExecuteCount(ctx, []string{"antigravity"}, req, opts)
				return errCount
			},
		},
	}

	cases := []struct {
		name           string
		useAffinity    bool
		disableCooling bool
		failCount      int
		failErr        error
		payload        []byte
		wantSuccess    bool
		wantErrSubstr  string
		wantSiblingRun bool
	}{
		{
			name:          "round_robin_503",
			failCount:     10,
			failErr:       err503,
			payload:       boundPayload,
			wantErrSubstr: "No capacity available",
		},
		{
			name:          "session_affinity_503",
			useAffinity:   true,
			failCount:     10,
			failErr:       err503,
			payload:       boundPayload,
			wantErrSubstr: "No capacity available",
		},
		{
			name:          "session_affinity_403_validation",
			useAffinity:   true,
			failCount:     10,
			failErr:       err403Validation,
			payload:       boundPayload,
			wantErrSubstr: "VALIDATION_REQUIRED",
		},
		{
			name:           "session_affinity_later_round_same_auth_success",
			useAffinity:    true,
			disableCooling: true,
			failCount:      1,
			failErr:        err503,
			payload:        boundPayload,
			wantSuccess:    true,
		},
		{
			name:           "unbound_allows_ordinary_failover",
			failCount:      10,
			failErr:        err503,
			payload:        unboundPayload,
			wantSuccess:    true,
			wantSiblingRun: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range ops {
				t.Run(op.name, func(t *testing.T) {
					var selector Selector = &RoundRobinSelector{}
					if tc.useAffinity {
						affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
							Fallback: &RoundRobinSelector{},
							RebindOn: SessionAffinityRebindOnQuota,
						})
						defer affinity.Stop()
						selector = affinity
					}
					hook := &issue8745ResultHook{}
					m := NewManager(nil, selector, hook)
					m.SetRetryConfig(2, 0, 0)
					if tc.disableCooling {
						m.SetConfig(&internalconfig.Config{DisableCooling: true})
					} else {
						m.SetConfig(&internalconfig.Config{DisableCooling: false})
					}

					exec := &issue8745Executor{
						id:            "antigravity",
						failRemaining: tc.failCount,
						failErr:       tc.failErr,
					}
					m.RegisterExecutor(exec)

					reg := registry.GetGlobalRegistry()
					ids := []string{
						"issue8745-" + tc.name + "-" + op.name + "-a",
						"issue8745-" + tc.name + "-" + op.name + "-b",
						"issue8745-" + tc.name + "-" + op.name + "-c",
					}
					for _, id := range ids {
						reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
						t.Cleanup(func() { reg.UnregisterClient(id) })
						if _, errReg := m.Register(WithSkipPersist(t.Context()), &Auth{
							ID:       id,
							Provider: "antigravity",
							Status:   StatusActive,
							Metadata: map[string]any{"refresh_token": "grant-" + id, "access_token": "tok-" + id},
						}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", id, errReg)
						}
					}

					req := cliproxyexecutor.Request{Model: model, Payload: tc.payload}
					opts := cliproxyexecutor.Options{
						OriginalRequest: tc.payload,
						Headers:         http.Header{"X-Session-Id": {"session-" + tc.name + "-" + op.name}},
					}
					errRun := op.run(t.Context(), m, req, opts)

					if tc.wantSuccess {
						if errRun != nil {
							t.Fatalf("unexpected error = %v, want nil", errRun)
						}
					} else {
						if errRun == nil {
							t.Fatalf("expected error containing %q, got nil", tc.wantErrSubstr)
						}
						if strings.Contains(errRun.Error(), "cannot be replayed") {
							t.Fatalf("error was masked by replay error: %v", errRun)
						}
						if !strings.Contains(errRun.Error(), tc.wantErrSubstr) {
							t.Fatalf("error = %v, want substring %q", errRun, tc.wantErrSubstr)
						}
					}

					firstID, execCalls, prepareCalls := exec.snapshot()
					if firstID == "" {
						t.Fatal("expected first credential to be attempted")
					}
					if tc.wantSiblingRun {
						if len(execCalls) < 2 {
							t.Fatalf("expected failover to sibling credential, execCalls=%v", execCalls)
						}
						return
					}

					for _, calledID := range execCalls {
						if calledID != firstID {
							t.Fatalf("sibling credential %q executed unexpectedly; execCalls=%v", calledID, execCalls)
						}
					}
					for _, preparedID := range prepareCalls {
						if preparedID != firstID {
							t.Fatalf("sibling credential %q prepared unexpectedly; prepareCalls=%v", preparedID, prepareCalls)
						}
					}
					for _, res := range hook.Results() {
						if res.AuthID != firstID {
							t.Fatalf("unexpected OnResult recorded for sibling credential %q: %+v", res.AuthID, res)
						}
					}
					for _, id := range ids {
						if id == firstID {
							continue
						}
						sibling, ok := m.GetByID(id)
						if !ok || sibling == nil {
							t.Fatalf("missing sibling auth %q", id)
						}
						if sibling.Failed != 0 {
							t.Fatalf("sibling credential %q Failed = %d, want 0", id, sibling.Failed)
						}
					}
				})
			}
		})
	}
}

func TestIssue8745_PrepareReplayErrorDoesNotMarkResultOrMaskPriorUpstreamError(t *testing.T) {
	const model = "gemini-2.5-pro"
	boundPayload := []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-cross-provider"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
	errOpenAI503 := &Error{
		Code:       "service_unavailable",
		Message:    "openai upstream 503",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}

	hook := &issue8745ResultHook{}
	m := NewManager(nil, &FillFirstSelector{}, hook)
	m.SetRetryConfig(0, 0, 0)
	m.SetConfig(&internalconfig.Config{DisableCooling: false})

	openaiExec := &issue8745Executor{
		id:            "openai",
		failRemaining: 10,
		failErr:       errOpenAI503,
	}
	agExec := &issue8745Executor{
		id: "antigravity",
	}
	m.RegisterExecutor(openaiExec)
	m.RegisterExecutor(agExec)

	reg := registry.GetGlobalRegistry()
	openaiID := "issue8745-mixed-openai"
	agID := "issue8745-mixed-antigravity"
	reg.RegisterClient(openaiID, "openai", []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient(agID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient(openaiID)
		reg.UnregisterClient(agID)
	})

	if _, errReg := m.Register(WithSkipPersist(t.Context()), &Auth{
		ID:         openaiID,
		Provider:   "openai",
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "10"},
	}); errReg != nil {
		t.Fatalf("Register(openai) error = %v", errReg)
	}
	if _, errReg := m.Register(WithSkipPersist(t.Context()), &Auth{
		ID:         agID,
		Provider:   "antigravity",
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "1"},
		Metadata:   map[string]any{"refresh_token": "grant-ag", "access_token": "tok-ag"},
	}); errReg != nil {
		t.Fatalf("Register(antigravity) error = %v", errReg)
	}

	type opSpec struct {
		name string
		run  func(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error
	}
	ops := []opSpec{
		{
			name: "execute",
			run: func(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExec := m.Execute(ctx, []string{"openai", "antigravity"}, req, opts)
				return errExec
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				res, errStream := m.ExecuteStream(ctx, []string{"openai", "antigravity"}, req, opts)
				if errStream != nil {
					return errStream
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						return chunk.Err
					}
				}
				return nil
			},
		},
		{
			name: "count",
			run: func(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errCount := m.ExecuteCount(ctx, []string{"openai", "antigravity"}, req, opts)
				return errCount
			},
		},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			// Reset cooldown on openai auth so each subtest exercises the openai -> antigravity failover path.
			m.MarkResult(t.Context(), Result{AuthID: openaiID, Provider: "openai", Model: model, Success: true})
			req := cliproxyexecutor.Request{Model: model, Payload: boundPayload}
			opts := cliproxyexecutor.Options{OriginalRequest: boundPayload}
			errRun := op.run(t.Context(), req, opts)
			if errRun == nil {
				t.Fatal("expected error, got nil")
			}
			if strings.Contains(errRun.Error(), "cannot be replayed") {
				t.Fatalf("prior upstream error was masked by replay error: %v", errRun)
			}
			if !strings.Contains(errRun.Error(), "openai upstream 503") {
				t.Fatalf("error = %v, want openai upstream 503", errRun)
			}

			agAuth, ok := m.GetByID(agID)
			if !ok || agAuth == nil {
				t.Fatalf("missing antigravity auth %q", agID)
			}
			if agAuth.Failed != 0 {
				t.Fatalf("antigravity auth Failed = %d, want 0", agAuth.Failed)
			}
			for _, res := range hook.Results() {
				if res.AuthID == agID {
					t.Fatalf("unexpected OnResult recorded for rejected antigravity auth: %+v", res)
				}
			}
		})
	}
}

func TestIssue8745_LaterRoundPrepareReplayPreservesPriorUpstreamError(t *testing.T) {
	const model = "gemini-2.5-pro"
	boundPayload := []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-later-round-replay"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
	err503 := &Error{
		Code:       "service_unavailable",
		Message:    "No capacity available",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}

	type opSpec struct {
		name string
		run  func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error
	}
	ops := []opSpec{
		{
			name: "execute",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExec := m.Execute(ctx, []string{"antigravity"}, req, opts)
				return errExec
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				res, errStream := m.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
				if errStream != nil {
					return errStream
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						return chunk.Err
					}
				}
				return nil
			},
		},
		{
			name: "count",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errCount := m.ExecuteCount(ctx, []string{"antigravity"}, req, opts)
				return errCount
			},
		},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			hook := &issue8745ResultHook{}
			m := NewManager(nil, &RoundRobinSelector{}, hook)
			m.SetRetryConfig(2, 0, 0)
			m.SetConfig(&internalconfig.Config{DisableCooling: true})

			idA := "issue8745-later-replay-" + op.name + "-a"
			idB := "issue8745-later-replay-" + op.name + "-b"
			exec := &issue8745Executor{
				id:            "antigravity",
				failRemaining: 10,
				failErr:       err503,
				onFail: func(authID string) {
					// Simulate an unverified grant replacement on the same auth ID before round 1.
					_, _ = m.Update(WithSkipPersist(context.Background()), &Auth{
						ID:       authID,
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "replaced-unverified-grant", "access_token": "replaced-tok"},
					})
				},
			}
			m.RegisterExecutor(exec)

			reg := registry.GetGlobalRegistry()
			for _, id := range []string{idA, idB} {
				reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				if _, errReg := m.Register(WithSkipPersist(t.Context()), &Auth{
					ID:       id,
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{"refresh_token": "orig-grant-" + id, "access_token": "orig-tok-" + id},
				}); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
			}

			req := cliproxyexecutor.Request{Model: model, Payload: boundPayload}
			opts := cliproxyexecutor.Options{OriginalRequest: boundPayload}
			errRun := op.run(t.Context(), m, req, opts)
			if errRun == nil {
				t.Fatal("expected error, got nil")
			}
			if strings.Contains(errRun.Error(), "cannot be replayed") {
				t.Fatalf("round 0 upstream error was masked by round 1 replay error: %v", errRun)
			}
			if !strings.Contains(errRun.Error(), "No capacity available") {
				t.Fatalf("error = %v, want No capacity available", errRun)
			}

			firstID, execCalls, prepareCalls := exec.snapshot()
			if len(execCalls) != 1 || execCalls[0] != firstID {
				t.Fatalf("execCalls = %v, want single round-0 call on %q", execCalls, firstID)
			}
			if len(prepareCalls) != 1 || prepareCalls[0] != firstID {
				t.Fatalf("prepareCalls = %v, want single round-0 prepare on %q", prepareCalls, firstID)
			}
			results := hook.Results()
			if len(results) != 1 || results[0].AuthID != firstID {
				t.Fatalf("hook results = %+v, want single round-0 failure on %q", results, firstID)
			}
		})
	}
}

func TestIssue8745_HomeNextRoundUnavailablePinnedAuthPreservesPriorUpstreamError(t *testing.T) {
	const model = "gemini-2.5-pro"
	boundPayload := []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-home-round1-unavail"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
	err503 := &Error{
		Code:       "service_unavailable",
		Message:    "No capacity available",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}

	type opSpec struct {
		name string
		run  func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error
	}
	ops := []opSpec{
		{
			name: "execute",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExec := m.Execute(ctx, []string{"antigravity"}, req, opts)
				return errExec
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				res, errStream := m.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
				if errStream != nil {
					return errStream
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						return chunk.Err
					}
				}
				return nil
			},
		},
		{
			name: "count",
			run: func(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errCount := m.ExecuteCount(ctx, []string{"antigravity"}, req, opts)
				return errCount
			},
		},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			authA := Auth{
				ID:       "issue8745-home-" + op.name + "-a",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "grant-home-a", "access_token": "tok-home-a"},
			}
			authB := Auth{
				ID:       "issue8745-home-" + op.name + "-b",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "grant-home-b", "access_token": "tok-home-b"},
			}

			disp := &antigravityContHomeDispatcher{
				auths:       []Auth{authA, authB},
				unavailable: make(map[string]bool),
			}
			exec := &issue8745Executor{
				id:            "antigravity",
				failRemaining: 10,
				failErr:       err503,
				onFail: func(authID string) {
					disp.mu.Lock()
					disp.unavailable[authID] = true
					disp.mu.Unlock()
				},
			}

			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.SetRetryConfig(2, 0, 0)
			m.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			m.PublishHomeDispatch(disp, executionregistry.New(), 1)
			m.RegisterExecutor(exec)

			req := cliproxyexecutor.Request{Model: model, Payload: boundPayload}
			opts := cliproxyexecutor.Options{OriginalRequest: boundPayload}
			errRun := op.run(t.Context(), m, req, opts)
			if errRun == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(errRun.Error(), "No capacity available") {
				t.Fatalf("error = %v, want round-0 upstream 503 No capacity available", errRun)
			}

			_, execCalls, _ := exec.snapshot()
			if len(execCalls) != 1 || execCalls[0] != authA.ID {
				t.Fatalf("execCalls = %v, want single call on %q", execCalls, authA.ID)
			}
			disp.mu.Lock()
			pinnedHistory := append([]string(nil), disp.pinnedIDs...)
			disp.mu.Unlock()
			if len(pinnedHistory) < 2 || pinnedHistory[1] != authA.ID {
				t.Fatalf("Home round-1 pinnedIDs = %v, want second dispatch pinned to %q", pinnedHistory, authA.ID)
			}
		})
	}
}
