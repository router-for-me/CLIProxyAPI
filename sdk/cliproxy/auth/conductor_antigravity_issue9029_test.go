package auth

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const issue9029ValidationRPCBody = `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com"}]}}`

type issue9029ExecutorStatusErr struct {
	code             int
	msg              string
	errCode          string
	credentialScoped bool
	requestStop      bool
	requestScoped    bool
	tosViolation     bool
}

func (e issue9029ExecutorStatusErr) Error() string                { return e.msg }
func (e issue9029ExecutorStatusErr) StatusCode() int              { return e.code }
func (e issue9029ExecutorStatusErr) ErrorCode() string            { return e.errCode }
func (e issue9029ExecutorStatusErr) IsCredentialScoped() bool     { return e.credentialScoped }
func (e issue9029ExecutorStatusErr) IsRequestStop() bool          { return e.requestStop }
func (e issue9029ExecutorStatusErr) IsRequestScoped() bool        { return e.requestScoped }
func (e issue9029ExecutorStatusErr) IsTerminalTOSViolation() bool { return e.tosViolation }

type issue9029TestExecutor struct {
	mu           sync.Mutex
	calls        []string
	prepareCheck func(auth *Auth) bool
	prepareFn    func(ctx context.Context, auth *Auth) (*Auth, error)
	executeFn    func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	streamFn     func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
	countFn      func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
}

func (e *issue9029TestExecutor) Identifier() string { return "antigravity" }

func (e *issue9029TestExecutor) record(authID string) {
	e.mu.Lock()
	e.calls = append(e.calls, authID)
	e.mu.Unlock()
}

func (e *issue9029TestExecutor) recordedCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func (e *issue9029TestExecutor) ShouldPrepareRequestAuth(auth *Auth) bool {
	if e.prepareCheck != nil {
		return e.prepareCheck(auth)
	}
	return false
}

func (e *issue9029TestExecutor) PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error) {
	if e.prepareFn != nil {
		return e.prepareFn(ctx, auth)
	}
	return auth, nil
}

func (e *issue9029TestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.record(auth.ID)
	if e.executeFn != nil {
		return e.executeFn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
}

func (e *issue9029TestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.record(auth.ID)
	if e.streamFn != nil {
		return e.streamFn(ctx, auth, req, opts)
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-" + auth.ID)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue9029TestExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.record(auth.ID)
	if e.countFn != nil {
		return e.countFn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
}

func (e *issue9029TestExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue9029TestExecutor) HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestIssue9029_AntigravityValidationRequiredRequestScopedContinueFailover(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	errVariants := []struct {
		name string
		err  error
	}{
		{
			name: "executor_status_err_with_request_stop",
			err: issue9029ExecutorStatusErr{
				code:             http.StatusForbidden,
				msg:              issue9029ValidationRPCBody,
				errCode:          "validation_required",
				credentialScoped: true,
				requestStop:      true,
			},
		},
		{
			name: "plain_auth_error_403_validation",
			err: &Error{
				HTTPStatus: http.StatusForbidden,
				Message:    issue9029ValidationRPCBody,
			},
		},
	}

	actions := []string{RequestScopedActionContinueAndCooldown, RequestScopedActionContinue}
	modes := []string{"execute", "stream_direct", "stream_bootstrap", "count", "prepare_execute", "prepare_stream", "prepare_count"}

	for _, variant := range errVariants {
		for _, action := range actions {
			for _, mode := range modes {
				t.Run(variant.name+"/"+action+"/"+mode, func(t *testing.T) {
					model := "claude-sonnet-4-6-issue9029-" + variant.name + "-" + action + "-" + mode
					cfg := &internalconfig.Config{
						OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
							"antigravity": {
								{
									Status: http.StatusForbidden,
									Match:  []string{"VALIDATION_REQUIRED", "Verify your account to continue"},
									Action: action,
								},
							},
						},
					}

					idA := "ag-9029-a-" + variant.name + "-" + action + "-" + mode
					idB := "ag-9029-b-" + variant.name + "-" + action + "-" + mode
					idC := "ag-9029-c-" + variant.name + "-" + action + "-" + mode
					isPrepareMode := strings.HasPrefix(mode, "prepare_")

					exec := &issue9029TestExecutor{
						prepareCheck: func(auth *Auth) bool {
							return isPrepareMode && (auth.ID == idA || auth.ID == idB)
						},
						prepareFn: func(ctx context.Context, auth *Auth) (*Auth, error) {
							if auth.ID == idA || auth.ID == idB {
								return auth, variant.err
							}
							return auth, nil
						},
						executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
							if auth.ID == idA || auth.ID == idB {
								return cliproxyexecutor.Response{}, variant.err
							}
							return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
						},
						streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
							if auth.ID == idA || auth.ID == idB {
								if mode == "stream_bootstrap" {
									ch := make(chan cliproxyexecutor.StreamChunk, 1)
									ch <- cliproxyexecutor.StreamChunk{Err: variant.err}
									close(ch)
									return &cliproxyexecutor.StreamResult{
										Headers: http.Header{"Content-Type": {"text/event-stream"}},
										Chunks:  ch,
									}, nil
								}
								return nil, variant.err
							}
							ch := make(chan cliproxyexecutor.StreamChunk, 1)
							ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-" + auth.ID)}
							close(ch)
							return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
						},
						countFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
							if auth.ID == idA || auth.ID == idB {
								return cliproxyexecutor.Response{}, variant.err
							}
							return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
						},
					}

					manager := NewManager(nil, &FillFirstSelector{}, nil)
					manager.SetConfig(cfg)
					manager.SetRetryConfig(0, 0, 0)
					manager.RegisterExecutor(exec)

					reg := registry.GetGlobalRegistry()
					for _, entry := range []struct {
						id       string
						priority string
					}{
						{id: idA, priority: "100"},
						{id: idB, priority: "90"},
						{id: idC, priority: "10"},
					} {
						reg.RegisterClient(entry.id, "antigravity", []*registry.ModelInfo{{ID: model}})
						cid := entry.id
						t.Cleanup(func() { reg.UnregisterClient(cid) })
						if _, errReg := manager.Register(context.Background(), &Auth{
							ID:       entry.id,
							Provider: "antigravity",
							Status:   StatusActive,
							Attributes: map[string]string{
								AttributeAuthKind: AuthKindOAuth,
								"priority":        entry.priority,
							},
						}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", entry.id, errReg)
						}
					}

					var payload []byte
					var errRun error
					switch mode {
					case "execute", "prepare_execute":
						var resp cliproxyexecutor.Response
						resp, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
						payload = resp.Payload
					case "stream_direct", "stream_bootstrap", "prepare_stream":
						var res *cliproxyexecutor.StreamResult
						res, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
						if errRun == nil {
							for chunk := range res.Chunks {
								if chunk.Err != nil {
									errRun = chunk.Err
									break
								}
								payload = append(payload, chunk.Payload...)
							}
						}
					case "count", "prepare_count":
						var resp cliproxyexecutor.Response
						resp, errRun = manager.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
						payload = resp.Payload
					}

					if errRun != nil || string(payload) != "ok-"+idC {
						t.Fatalf("result = (%q, %v), want (%q, nil)", string(payload), errRun, "ok-"+idC)
					}

					calls := exec.recordedCalls()
					if isPrepareMode {
						if len(calls) != 1 || calls[0] != idC {
							t.Fatalf("calls = %v, want [%s] after prepare failover", calls, idC)
						}
					} else {
						if len(calls) != 3 || calls[0] != idA || calls[1] != idB || calls[2] != idC {
							t.Fatalf("calls = %v, want [%s %s %s]", calls, idA, idB, idC)
						}
					}

					for _, failedID := range []string{idA, idB} {
						snap, ok := manager.GetByID(failedID)
						if !ok || snap == nil {
							t.Fatalf("auth %s missing", failedID)
						}
						if action == RequestScopedActionContinueAndCooldown {
							if !snap.NextRetryAfter.After(time.Now()) {
								t.Fatalf("auth %s expected cooldown under continue-and-cooldown, got nextRetry=%v unavailable=%v", failedID, snap.NextRetryAfter, snap.Unavailable)
							}
						} else {
							if snap.Unavailable || !snap.NextRetryAfter.IsZero() {
								t.Fatalf("auth %s must not cool down under continue, got unavailable=%v nextRetry=%v", failedID, snap.Unavailable, snap.NextRetryAfter)
							}
						}
					}
				})
			}
		}
	}
}

func TestIssue9029_AntigravityValidationRequiredDefaultAndBuiltInPolicyStopsPreserved(t *testing.T) {
	t.Run("default_without_rule_remains_terminal", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				model := "claude-sonnet-4-6-issue9029-default-" + mode
				idA := "ag-9029-def-a-" + mode
				idB := "ag-9029-def-b-" + mode
				valErr := issue9029ExecutorStatusErr{
					code:             http.StatusForbidden,
					msg:              issue9029ValidationRPCBody,
					errCode:          "validation_required",
					credentialScoped: true,
					requestStop:      true,
				}
				exec := &issue9029TestExecutor{
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						if auth.ID == idA {
							return cliproxyexecutor.Response{}, valErr
						}
						return cliproxyexecutor.Response{Payload: []byte("should-not-run")}, nil
					},
					streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						if auth.ID == idA {
							return nil, valErr
						}
						ch := make(chan cliproxyexecutor.StreamChunk, 1)
						ch <- cliproxyexecutor.StreamChunk{Payload: []byte("should-not-run")}
						close(ch)
						return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
					},
				}

				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(&internalconfig.Config{})
				manager.SetRetryConfig(2, 0, 0)
				manager.RegisterExecutor(exec)

				reg := registry.GetGlobalRegistry()
				for _, entry := range []struct {
					id       string
					priority string
				}{
					{id: idA, priority: "100"},
					{id: idB, priority: "10"},
				} {
					reg.RegisterClient(entry.id, "antigravity", []*registry.ModelInfo{{ID: model}})
					cid := entry.id
					t.Cleanup(func() { reg.UnregisterClient(cid) })
					if _, errReg := manager.Register(context.Background(), &Auth{
						ID:       entry.id,
						Provider: "antigravity",
						Status:   StatusActive,
						Attributes: map[string]string{
							AttributeAuthKind: AuthKindOAuth,
							"priority":        entry.priority,
						},
					}); errReg != nil {
						t.Fatalf("Register(%s) error = %v", entry.id, errReg)
					}
				}

				var errRun error
				if stream {
					_, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
				} else {
					_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				}
				if errRun == nil || !strings.Contains(errRun.Error(), "VALIDATION_REQUIRED") {
					t.Fatalf("err = %v, want VALIDATION_REQUIRED", errRun)
				}
				if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != idA {
					t.Fatalf("calls = %v, want [%s] (no failover without rule)", calls, idA)
				}
			})
		}
	})

	t.Run("tos_paired_with_validation_still_stops_under_continue_rule", func(t *testing.T) {
		const pairedBody = `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`
		model := "claude-sonnet-4-6-issue9029-tos-paired"
		idA := "ag-9029-tos-a"
		idB := "ag-9029-tos-b"
		cfg := &internalconfig.Config{
			OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
				"antigravity": {
					{
						Status: http.StatusForbidden,
						Match:  []string{"VALIDATION_REQUIRED"},
						Action: RequestScopedActionContinueAndCooldown,
					},
				},
			},
		}
		exec := &issue9029TestExecutor{
			executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == idA {
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusForbidden, Message: pairedBody}
				}
				return cliproxyexecutor.Response{Payload: []byte("should-not-run")}, nil
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, entry := range []struct {
			id       string
			priority string
		}{
			{id: idA, priority: "100"},
			{id: idB, priority: "10"},
		} {
			reg.RegisterClient(entry.id, "antigravity", []*registry.ModelInfo{{ID: model}})
			cid := entry.id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
			if _, errReg := manager.Register(context.Background(), &Auth{
				ID:       entry.id,
				Provider: "antigravity",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeAuthKind: AuthKindOAuth,
					"priority":        entry.priority,
				},
			}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", entry.id, errReg)
			}
		}

		_, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if errRun == nil || !strings.Contains(errRun.Error(), "TOS_VIOLATION") {
			t.Fatalf("err = %v, want TOS_VIOLATION", errRun)
		}
		if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != idA {
			t.Fatalf("calls = %v, want [%s] (TOS_VIOLATION must never fail over)", calls, idA)
		}
	})

	t.Run("all_unverified_returns_403_without_loop_or_credits_fallback", func(t *testing.T) {
		model := "claude-sonnet-4-6-issue9029-all-fail"
		idA := "ag-9029-allfail-a"
		idB := "ag-9029-allfail-b"
		cfg := &internalconfig.Config{
			QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
			OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
				"antigravity": {
					{
						Status: http.StatusForbidden,
						Match:  []string{"VALIDATION_REQUIRED"},
						Action: RequestScopedActionContinueAndCooldown,
					},
				},
			},
		}
		valErr := issue9029ExecutorStatusErr{
			code:             http.StatusForbidden,
			msg:              issue9029ValidationRPCBody,
			errCode:          "validation_required",
			credentialScoped: true,
			requestStop:      true,
		}
		exec := &issue9029TestExecutor{
			executeFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, valErr
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, entry := range []struct {
			id       string
			priority string
		}{
			{id: idA, priority: "100"},
			{id: idB, priority: "90"},
		} {
			reg.RegisterClient(entry.id, "antigravity", []*registry.ModelInfo{{ID: model}})
			cid := entry.id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
			if _, errReg := manager.Register(context.Background(), &Auth{
				ID:       entry.id,
				Provider: "antigravity",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeAuthKind: AuthKindOAuth,
					"priority":        entry.priority,
				},
			}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", entry.id, errReg)
			}
		}

		_, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if errRun == nil || statusCodeFromError(errRun) != http.StatusForbidden || !strings.Contains(errRun.Error(), "VALIDATION_REQUIRED") {
			t.Fatalf("err = %v (status=%d), want HTTP 403 VALIDATION_REQUIRED", errRun, statusCodeFromError(errRun))
		}
		if calls := exec.recordedCalls(); len(calls) != 2 || calls[0] != idA || calls[1] != idB {
			t.Fatalf("calls = %v, want [%s %s]", calls, idA, idB)
		}
	})

	t.Run("non_overridable_guards_and_wrapper_precedence", func(t *testing.T) {
		valErr := issue9029ExecutorStatusErr{
			code:             http.StatusForbidden,
			msg:              issue9029ValidationRPCBody,
			errCode:          "validation_required",
			credentialScoped: true,
			requestStop:      true,
		}
		// Unwrapped validation error remains terminal by default.
		if !isAntigravityTerminalPolicyStopError("antigravity", valErr) || !isTerminalRequestStopErrorForProvider("antigravity", valErr) {
			t.Fatal("unwrapped 403 VALIDATION_REQUIRED must remain terminal by default")
		}
		// Continue-wrapped validation error clears stop gates, while an outer explicit stop still wins.
		continued := wrapRequestScopedContinueError(valErr)
		if isRequestStopError(continued) || isAntigravityTerminalPolicyStopError("antigravity", continued) || isTerminalRequestStopErrorForProvider("antigravity", continued) {
			t.Fatal("continue-wrapped 403 VALIDATION_REQUIRED should not trigger terminal stop gates")
		}
		reStopped := wrapRequestStopError(continued)
		if !isRequestStopError(reStopped) || !isTerminalRequestStopErrorForProvider("antigravity", reStopped) {
			t.Fatal("outer requestStopError must take precedence over inner requestScopedContinueError")
		}
		// Explicit wrapped stop, request-only stop, and policy-paired 403 must not be overridable.
		explicitWrapped := wrapRequestStopError(&Error{HTTPStatus: http.StatusForbidden, Message: issue9029ValidationRPCBody})
		if canRequestScopedContinueOverrideAntigravityStop("antigravity", explicitWrapped) {
			t.Fatal("explicit requestStopError wrapper must not be overridable")
		}
		requestOnly := issue9029ExecutorStatusErr{
			code:          http.StatusForbidden,
			msg:           issue9029ValidationRPCBody,
			requestScoped: true,
			requestStop:   true,
		}
		if canRequestScopedContinueOverrideAntigravityStop("antigravity", requestOnly) {
			t.Fatal("request-only stop must not be overridable")
		}
		mixedDenialCases := []struct {
			name string
			msg  string
		}{
			{
				name: "ai_policy_before_validation",
				msg:  `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			},
			{
				name: "top_level_details_validation_before_ai_policy",
				msg:  `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}`,
			},
			{
				name: "error_details_validation_before_unsupported_client",
				msg:  `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
			{
				name: "error_details_validation_before_account_suspended",
				msg:  `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
			},
			{
				name: "multi_object_array_validation_then_tos",
				msg:  `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}},{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`,
			},
		}
		for _, tc := range mixedDenialCases {
			t.Run(tc.name, func(t *testing.T) {
				mixedErr := &Error{HTTPStatus: http.StatusForbidden, Message: tc.msg}
				if canRequestScopedContinueOverrideAntigravityStop("antigravity", mixedErr) {
					t.Fatalf("%s must not be overridable by continue rule", tc.name)
				}
				model := "claude-sonnet-4-6-issue9029-mixed-" + tc.name
				idA := "ag-9029-mixed-a-" + tc.name
				idB := "ag-9029-mixed-b-" + tc.name
				cfg := &internalconfig.Config{
					OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
						"antigravity": {
							{
								Status: http.StatusForbidden,
								Match:  []string{"VALIDATION_REQUIRED"},
								Action: RequestScopedActionContinueAndCooldown,
							},
						},
					},
				}
				exec := &issue9029TestExecutor{
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						if auth.ID == idA {
							return cliproxyexecutor.Response{}, mixedErr
						}
						return cliproxyexecutor.Response{Payload: []byte("should-not-run")}, nil
					},
				}
				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(cfg)
				manager.SetRetryConfig(2, 0, 0)
				manager.RegisterExecutor(exec)
				reg := registry.GetGlobalRegistry()
				for _, entry := range []struct {
					id       string
					priority string
				}{
					{id: idA, priority: "100"},
					{id: idB, priority: "10"},
				} {
					reg.RegisterClient(entry.id, "antigravity", []*registry.ModelInfo{{ID: model}})
					cid := entry.id
					t.Cleanup(func() { reg.UnregisterClient(cid) })
					if _, errReg := manager.Register(context.Background(), &Auth{
						ID:       entry.id,
						Provider: "antigravity",
						Status:   StatusActive,
						Attributes: map[string]string{
							AttributeAuthKind: AuthKindOAuth,
							"priority":        entry.priority,
						},
					}); errReg != nil {
						t.Fatalf("Register(%s) error = %v", entry.id, errReg)
					}
				}
				_, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				if errRun == nil {
					t.Fatalf("%s: expected terminal error, got nil", tc.name)
				}
				if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != idA {
					t.Fatalf("%s: calls = %v, want [%s] (mixed denial must not fail over)", tc.name, calls, idA)
				}
			})
		}
	})
}

func TestIssue9029_AntigravityCreditsFallbackHonorsContinueOnValidationRequired(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "claude-sonnet-4-6"
	quota429Err := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
	}
	valErr := issue9029ExecutorStatusErr{
		code:             http.StatusForbidden,
		msg:              issue9029ValidationRPCBody,
		errCode:          "validation_required",
		credentialScoped: true,
		requestStop:      true,
	}

	for _, mode := range []string{"execute", "stream", "prepare_execute", "prepare_stream"} {
		stream := strings.HasSuffix(mode, "stream")
		isPrepare := strings.HasPrefix(mode, "prepare_")
		t.Run(mode, func(t *testing.T) {
			cfg := &internalconfig.Config{
				OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
					"antigravity": {
						{
							Status: http.StatusForbidden,
							Match:  []string{"VALIDATION_REQUIRED"},
							Action: RequestScopedActionContinueAndCooldown,
						},
					},
				},
			}
			manager, exec, authIDs := setupIssue7658CreditsManager(t, "ag-9029-credits-"+mode, model, 2, cfg, 2, nil)
			var creditsPrepareCalls []string
			var prepMu sync.Mutex
			exec.prepareCheck = func(auth *Auth) bool {
				return isPrepare && auth != nil && auth.ID == authIDs[0]
			}
			exec.prepareFn = func(ctx context.Context, auth *Auth) (*Auth, error) {
				if AntigravityCreditsRequested(ctx) && auth != nil && auth.ID == authIDs[0] {
					prepMu.Lock()
					creditsPrepareCalls = append(creditsPrepareCalls, auth.ID)
					prepMu.Unlock()
					return auth, valErr
				}
				return auth, nil
			}
			exec.executeFn = func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if !AntigravityCreditsRequested(ctx) {
					return cliproxyexecutor.Response{}, quota429Err
				}
				if auth.ID == authIDs[0] {
					return cliproxyexecutor.Response{}, valErr
				}
				return cliproxyexecutor.Response{Payload: []byte("ok-credits-" + auth.ID)}, nil
			}
			exec.streamFn = func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				if !AntigravityCreditsRequested(ctx) {
					return nil, quota429Err
				}
				if auth.ID == authIDs[0] {
					return nil, valErr
				}
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-credits-" + auth.ID)}
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			}

			// Use a plain context so normal attempts exhaust free quota (429)
			// and enter tryAntigravityCreditsExecute / tryAntigravityCreditsExecuteStream.
			var payload []byte
			var errRun error
			if stream {
				var res *cliproxyexecutor.StreamResult
				res, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
				if errRun == nil {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
							break
						}
						payload = append(payload, chunk.Payload...)
					}
				}
			} else {
				var resp cliproxyexecutor.Response
				resp, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				payload = resp.Payload
			}
			if errRun != nil || string(payload) != "ok-credits-"+authIDs[1] {
				t.Fatalf("result = (%q, %v), want (%q, nil)", string(payload), errRun, "ok-credits-"+authIDs[1])
			}
			if normalCalls := exec.NormalCalls(); len(normalCalls) != 2 {
				t.Fatalf("normalCalls = %v, want 2 quota-exhausted normal attempts before credits fallback", normalCalls)
			}
			if isPrepare {
				prepMu.Lock()
				gotPrep := append([]string(nil), creditsPrepareCalls...)
				prepMu.Unlock()
				if len(gotPrep) != 1 || gotPrep[0] != authIDs[0] {
					t.Fatalf("creditsPrepareCalls = %v, want [%s]", gotPrep, authIDs[0])
				}
				if calls := exec.CreditsCalls(); len(calls) != 1 || calls[0] != authIDs[1] {
					t.Fatalf("creditsCalls = %v, want [%s]", calls, authIDs[1])
				}
			} else {
				if calls := exec.CreditsCalls(); len(calls) != 2 || calls[0] != authIDs[0] || calls[1] != authIDs[1] {
					t.Fatalf("creditsCalls = %v, want [%s %s]", calls, authIDs[0], authIDs[1])
				}
			}
		})
	}
}

type issue9029HomeDispatcher struct {
	mu      sync.Mutex
	authIDs []string
	popped  []string
}

func (*issue9029HomeDispatcher) HeartbeatOK() bool { return true }

func (d *issue9029HomeDispatcher) RPopAuth(ctx context.Context, model string, sessionID string, headers http.Header, count int) ([]byte, error) {
	return d.RPopAuthWithConstraints(ctx, model, sessionID, headers, count, nil, "")
}

func (d *issue9029HomeDispatcher) RPopAuthWithConstraints(_ context.Context, _ string, _ string, _ http.Header, _ int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	excluded := make(map[string]struct{}, len(excludedAuthIDs))
	for _, id := range excludedAuthIDs {
		excluded[id] = struct{}{}
	}
	for _, id := range d.authIDs {
		if pinnedAuthID != "" && id != pinnedAuthID {
			continue
		}
		if _, skip := excluded[id]; skip {
			continue
		}
		d.popped = append(d.popped, id)
		return json.Marshal(homeAuthDispatchResponse{
			Auth: Auth{
				ID:       id,
				Provider: "antigravity",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeAuthKind: AuthKindOAuth,
				},
			},
		})
	}
	return nil, home.ErrAuthNotFound
}

func (*issue9029HomeDispatcher) AbortAmbiguousDispatch() {}

func TestIssue9029_AntigravityHomeExecutionHonorsContinueOnValidationRequired(t *testing.T) {
	valErr := issue9029ExecutorStatusErr{
		code:             http.StatusForbidden,
		msg:              issue9029ValidationRPCBody,
		errCode:          "validation_required",
		credentialScoped: true,
		requestStop:      true,
	}

	for _, mode := range []string{"execute", "prepare"} {
		t.Run(mode, func(t *testing.T) {
			model := "claude-sonnet-4-6-issue9029-home-" + mode
			idA := "home-ag-9029-a-" + mode
			idB := "home-ag-9029-b-" + mode
			cfg := &internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
				OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
					"antigravity": {
						{
							Status: http.StatusForbidden,
							Match:  []string{"VALIDATION_REQUIRED"},
							Action: RequestScopedActionContinueAndCooldown,
						},
					},
				},
			}
			exec := &issue9029TestExecutor{
				prepareCheck: func(auth *Auth) bool {
					return mode == "prepare" && auth != nil && auth.ID == idA
				},
				prepareFn: func(ctx context.Context, auth *Auth) (*Auth, error) {
					if auth != nil && auth.ID == idA {
						return auth, valErr
					}
					return auth, nil
				},
				executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					if auth.ID == idA {
						return cliproxyexecutor.Response{}, valErr
					}
					return cliproxyexecutor.Response{Payload: []byte("ok-home-" + auth.ID)}, nil
				},
			}

			dispatcher := &issue9029HomeDispatcher{authIDs: []string{idA, idB}}
			manager := NewManager(nil, &FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(exec)
			manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

			resp, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			if errRun != nil || string(resp.Payload) != "ok-home-"+idB {
				t.Fatalf("result = (%q, %v), want (%q, nil)", string(resp.Payload), errRun, "ok-home-"+idB)
			}
			dispatcher.mu.Lock()
			gotPopped := append([]string(nil), dispatcher.popped...)
			dispatcher.mu.Unlock()
			if len(gotPopped) != 2 || gotPopped[0] != idA || gotPopped[1] != idB {
				t.Fatalf("home dispatches = %v, want [%s %s]", gotPopped, idA, idB)
			}
		})
	}
}
