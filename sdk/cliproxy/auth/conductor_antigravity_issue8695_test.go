package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestIssue8695_AntigravityQuota429And402NotTerminalPolicyStop(t *testing.T) {
	cfg := &internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	}
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(cfg)

	nonTerminalCases := []struct {
		name string
		err  error
	}{
		{
			name: "http_402_payment_required",
			err: &Error{
				HTTPStatus: http.StatusPaymentRequired,
				Message:    `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
			},
		},
		{
			name: "http_429_QUOTA_EXHAUSTED",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			},
		},
		{
			name: "http_429_QUOTA_ENDPOINT_EXHAUSTED",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Endpoint quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_ENDPOINT_EXHAUSTED"}]}}`,
			},
		},
		{
			name: "http_429_QUOTA_PRODUCT_EXHAUSTED",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Product quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_PRODUCT_EXHAUSTED"}]}}`,
			},
		},
		{
			name: "http_429_QUOTA_RECIPE_EXHAUSTED",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Recipe quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_RECIPE_EXHAUSTED"}]}}`,
			},
		},
		{
			name: "http_429_hard_quota_text",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You have exhausted your daily quota on this model."}}`,
			},
		},
	}

	for _, tc := range nonTerminalCases {
		t.Run("non_terminal/"+tc.name, func(t *testing.T) {
			if isAntigravityTerminalPolicyStopError("antigravity", tc.err) {
				t.Fatalf("isAntigravityTerminalPolicyStopError(%s) = true, want false", tc.name)
			}
			if !shouldAttemptAntigravityCreditsFallbackForProvider(manager, "antigravity", tc.err, []string{"antigravity"}) {
				t.Fatalf("shouldAttemptAntigravityCreditsFallbackForProvider(%s) = false, want true", tc.name)
			}
		})
	}

	terminalCases := []struct {
		name string
		err  error
	}{
		{
			name: "http_403_tos_violation",
			err: &Error{
				HTTPStatus: http.StatusForbidden,
				Message:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Terms of service violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			},
		},
		{
			name: "http_403_validation_required",
			err: &Error{
				HTTPStatus: http.StatusForbidden,
				Message:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Validation required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			},
		},
		{
			name: "http_403_location_not_eligible",
			err: &Error{
				HTTPStatus: http.StatusForbidden,
				Message:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`,
			},
		},
		{
			name: "http_401_terminal_unauthorized",
			err: antigravityPolicyStopStatusErr{
				code:                 http.StatusUnauthorized,
				msg:                  "invalid credentials",
				terminalUnauthorized: true,
			},
		},
		{
			name: "http_400_scope_insufficient",
			err: &Error{
				HTTPStatus: http.StatusBadRequest,
				Message:    `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Request had insufficient authentication scopes.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
		},
		{
			name: "http_429_strict_denial_ai_policy_required",
			err: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
		},
	}

	for _, tc := range terminalCases {
		t.Run("terminal/"+tc.name, func(t *testing.T) {
			if !isAntigravityTerminalPolicyStopError("antigravity", tc.err) {
				t.Fatalf("isAntigravityTerminalPolicyStopError(%s) = false, want true", tc.name)
			}
			if shouldAttemptAntigravityCreditsFallbackForProvider(manager, "antigravity", tc.err, []string{"antigravity"}) {
				t.Fatalf("shouldAttemptAntigravityCreditsFallbackForProvider(%s) = true, want false", tc.name)
			}
		})
	}
}

func TestIssue8695_AntigravityMultiAccountFailoverOnQuota429And402(t *testing.T) {
	quota429Err := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
	}
	payment402Err := antigravityPolicyStopStatusErr{
		code:             http.StatusPaymentRequired,
		msg:              `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
		credentialScoped: true,
	}

	for _, tc := range []struct {
		name string
		errA error
	}{
		{name: "429_quota_exhausted", errA: quota429Err},
		{name: "402_payment_required", errA: payment402Err},
	} {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				model := "claude-sonnet-4-6-issue8695-failover-" + tc.name + "-" + mode
				var mu sync.Mutex
				var calls []string
				exec := &issue7658CreditsExecutor{
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == "ag-8695-a-"+tc.name+"-"+mode {
							return cliproxyexecutor.Response{}, tc.errA
						}
						return cliproxyexecutor.Response{Payload: []byte("ok-sibling-b")}, nil
					},
					streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == "ag-8695-a-"+tc.name+"-"+mode {
							return nil, tc.errA
						}
						ch := make(chan cliproxyexecutor.StreamChunk, 1)
						ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-sibling-b")}
						close(ch)
						return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
					},
				}

				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(&internalconfig.Config{
					QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
				})
				manager.SetRetryConfig(1, 0, 0)
				manager.RegisterExecutor(exec)

				reg := registry.GetGlobalRegistry()
				authAID := "ag-8695-a-" + tc.name + "-" + mode
				authBID := "ag-8695-b-" + tc.name + "-" + mode
				for _, id := range []string{authAID, authBID} {
					reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
					cid := id
					t.Cleanup(func() { reg.UnregisterClient(cid) })
					if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
						t.Fatalf("Register(%s) error = %v", id, errReg)
					}
				}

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

				if errRun != nil || string(payload) != "ok-sibling-b" {
					t.Fatalf("result = (%q, %v), want ok-sibling-b via failover", string(payload), errRun)
				}
				mu.Lock()
				gotCalls := append([]string(nil), calls...)
				mu.Unlock()
				if len(gotCalls) != 2 || gotCalls[0] != authAID+":credits=false" || gotCalls[1] != authBID+":credits=false" {
					t.Fatalf("calls = %v, want [%s:credits=false %s:credits=false]", gotCalls, authAID, authBID)
				}
			})
		}
	}
}

func TestIssue8695_AntigravityCreditsFallbackReachableAfterQuota429AndCreditsLoopFailover(t *testing.T) {
	quota429Err := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
	}
	payment402Err := &Error{
		HTTPStatus: http.StatusPaymentRequired,
		Message:    `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run("multi_account_quota_429_falls_back_to_credits/"+mode, func(t *testing.T) {
			model := "claude-sonnet-4-6-issue8695-credits-multi-" + mode
			authAID := "ag-8695-cm-a-" + mode
			authBID := "ag-8695-cm-b-" + mode

			var mu sync.Mutex
			var calls []string
			exec := &issue7658CreditsExecutor{
				executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					credits := AntigravityCreditsRequested(ctx)
					mu.Lock()
					calls = append(calls, auth.ID+":credits="+boolStr(credits))
					mu.Unlock()
					if !credits {
						return cliproxyexecutor.Response{}, quota429Err
					}
					if auth.ID == authAID {
						return cliproxyexecutor.Response{}, payment402Err
					}
					return cliproxyexecutor.Response{Payload: []byte("ok-credits-b")}, nil
				},
				streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					credits := AntigravityCreditsRequested(ctx)
					mu.Lock()
					calls = append(calls, auth.ID+":credits="+boolStr(credits))
					mu.Unlock()
					if !credits {
						return nil, quota429Err
					}
					if auth.ID == authAID {
						return nil, payment402Err
					}
					ch := make(chan cliproxyexecutor.StreamChunk, 1)
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-credits-b")}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				},
			}

			manager := NewManager(nil, &FillFirstSelector{}, nil)
			manager.SetConfig(&internalconfig.Config{
				QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
			})
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(exec)

			reg := registry.GetGlobalRegistry()
			for _, id := range []string{authAID, authBID} {
				reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				cid := id
				t.Cleanup(func() {
					reg.UnregisterClient(cid)
					SetAntigravityCreditsHint(cid, AntigravityCreditsHint{})
				})
				if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
			}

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

			if errRun != nil || string(payload) != "ok-credits-b" {
				t.Fatalf("result = (%q, %v), want ok-credits-b via credits fallback", string(payload), errRun)
			}
			mu.Lock()
			gotCalls := append([]string(nil), calls...)
			mu.Unlock()
			wantCalls := []string{
				authAID + ":credits=false",
				authBID + ":credits=false",
				authAID + ":credits=true",
				authBID + ":credits=true",
			}
			if len(gotCalls) != len(wantCalls) {
				t.Fatalf("calls = %v, want %v", gotCalls, wantCalls)
			}
			for i := range wantCalls {
				if gotCalls[i] != wantCalls[i] {
					t.Fatalf("calls = %v, want %v", gotCalls, wantCalls)
				}
			}
		})

		t.Run("credits_loop_continues_past_429_quota_exhausted/"+mode, func(t *testing.T) {
			model := "claude-sonnet-4-6-issue8695-credits-loop-" + mode
			authAID := "ag-8695-cl-a-" + mode
			authBID := "ag-8695-cl-b-" + mode

			exec := &issue7658CreditsExecutor{
				executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					if auth.ID == authAID {
						return cliproxyexecutor.Response{}, quota429Err
					}
					return cliproxyexecutor.Response{Payload: []byte("ok-credits-loop-b")}, nil
				},
				streamFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					if auth.ID == authAID {
						return nil, quota429Err
					}
					ch := make(chan cliproxyexecutor.StreamChunk, 1)
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok-credits-loop-b")}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				},
			}

			manager := NewManager(nil, &FillFirstSelector{}, nil)
			manager.SetConfig(&internalconfig.Config{
				QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
			})
			manager.RegisterExecutor(exec)

			reg := registry.GetGlobalRegistry()
			cooldownUntil := time.Now().Add(time.Hour)
			var candidates []creditsCandidateEntry
			for _, id := range []string{authAID, authBID} {
				a := &Auth{
					ID:       id,
					Provider: "antigravity",
					Status:   StatusActive,
					ModelStates: map[string]*ModelState{
						model: {
							Status:         StatusActive,
							Unavailable:    true,
							NextRetryAfter: cooldownUntil,
							Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: cooldownUntil},
							LastError:      quota429Err,
						},
					},
				}
				reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				cid := id
				t.Cleanup(func() { reg.UnregisterClient(cid) })
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
				candidates = append(candidates, creditsCandidateEntry{
					auth:        a.Clone(),
					executor:    exec,
					provider:    "antigravity",
					targetModel: model,
				})
			}

			if stream {
				res, okStream, errStream := manager.tryAntigravityCreditsExecuteStreamCandidates(context.Background(), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true}, model, candidates)
				if errStream != nil || !okStream || res == nil {
					t.Fatalf("tryAntigravityCreditsExecuteStreamCandidates() = (%v, %v, %v), want success on second candidate", res != nil, okStream, errStream)
				}
				var payload []byte
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("unexpected chunk error: %v", chunk.Err)
					}
					payload = append(payload, chunk.Payload...)
				}
				if string(payload) != "ok-credits-loop-b" {
					t.Fatalf("payload = %q, want ok-credits-loop-b", string(payload))
				}
			} else {
				resp, okExec, errExec := manager.tryAntigravityCreditsExecuteCandidates(context.Background(), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}, model, candidates)
				if errExec != nil || !okExec || string(resp.Payload) != "ok-credits-loop-b" {
					t.Fatalf("tryAntigravityCreditsExecuteCandidates() = (%q, %v, %v), want ok-credits-loop-b", string(resp.Payload), okExec, errExec)
				}
			}
		})
	}
}

func TestIssue8695_CreditsFallbackNeverDispatchesHealthyUntriedSiblingUnderMaxRetryCredentials(t *testing.T) {
	payment402Err := antigravityPolicyStopStatusErr{
		code:             http.StatusPaymentRequired,
		msg:              `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
		credentialScoped: true,
	}

	quota429OtherModelErr := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
	}

	subcases := []struct {
		name       string
		configureB func(authB *Auth, otherModel string, future time.Time)
	}{
		{
			name: "clean_healthy_sibling",
		},
		{
			name: "other_model_quota_summarized_on_auth_quota",
			configureB: func(authB *Auth, otherModel string, future time.Time) {
				authB.Quota = QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: future,
				}
				authB.NextRetryAfter = future
				authB.LastError = quota429OtherModelErr
				authB.ModelStates = map[string]*ModelState{
					otherModel: {
						Status:         StatusActive,
						Unavailable:    true,
						NextRetryAfter: future,
						Quota: QuotaState{
							Exceeded:      true,
							Reason:        "quota",
							NextRecoverAt: future,
						},
						LastError: quota429OtherModelErr,
					},
				}
			},
		},
	}

	for _, sc := range subcases {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(sc.name+"/"+mode, func(t *testing.T) {
				model := "claude-sonnet-4-6-issue8695-untried-healthy-" + sc.name + "-" + mode
				otherModel := "gemini-2.5-pro-issue8695-other-" + sc.name + "-" + mode
				authAID := "ag-8695-uh-a-" + sc.name + "-" + mode
				authBID := "ag-8695-uh-b-" + sc.name + "-" + mode

				var mu sync.Mutex
				var calls []string
				exec := &issue7658CreditsExecutor{
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == authAID {
							return cliproxyexecutor.Response{}, payment402Err
						}
						return cliproxyexecutor.Response{Payload: []byte("unexpected-credits-b")}, nil
					},
					streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == authAID {
							return nil, payment402Err
						}
						ch := make(chan cliproxyexecutor.StreamChunk, 1)
						ch <- cliproxyexecutor.StreamChunk{Payload: []byte("unexpected-credits-b")}
						close(ch)
						return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
					},
				}

				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(&internalconfig.Config{
					QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
				})
				manager.SetRetryConfig(0, 0, 1)
				manager.RegisterExecutor(exec)

				reg := registry.GetGlobalRegistry()
				authA := &Auth{ID: authAID, Provider: "antigravity", Status: StatusActive}
				authB := &Auth{ID: authBID, Provider: "antigravity", Status: StatusActive}
				if sc.configureB != nil {
					sc.configureB(authB, otherModel, time.Now().Add(30*time.Minute))
				}
				for _, a := range []*Auth{authA, authB} {
					reg.RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}, {ID: otherModel}})
					cid := a.ID
					t.Cleanup(func() {
						reg.UnregisterClient(cid)
						SetAntigravityCreditsHint(cid, AntigravityCreditsHint{})
					})
					if _, errReg := manager.Register(context.Background(), a); errReg != nil {
						t.Fatalf("Register(%s) error = %v", a.ID, errReg)
					}
				}

				var errRun error
				if stream {
					var res *cliproxyexecutor.StreamResult
					res, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
					if errRun == nil && res != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								errRun = chunk.Err
							}
						}
					}
				} else {
					_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				}

				if errRun == nil || statusCodeFromError(errRun) != http.StatusPaymentRequired {
					t.Fatalf("error = %v, want HTTP 402 without dispatching paid credits to healthy untried sibling", errRun)
				}
				mu.Lock()
				gotCalls := append([]string(nil), calls...)
				mu.Unlock()
				if len(gotCalls) != 1 || gotCalls[0] != authAID+":credits=false" {
					t.Fatalf("calls = %v, want [%s:credits=false] (healthy untried B must not be dispatched with credits)", gotCalls, authAID)
				}
			})
		}
	}
}

func TestIssue8695_CreditsFallbackExcludesCredentialQuotaAndForcedCooldownWithoutModelState(t *testing.T) {
	quota429Err := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
	}
	payment402Err := antigravityPolicyStopStatusErr{
		code:             http.StatusPaymentRequired,
		msg:              `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
		credentialScoped: true,
	}

	lockoutCases := []struct {
		name      string
		configure func(auth *Auth, future time.Time)
	}{
		{
			name: "credential_quota_without_model_state",
			configure: func(auth *Auth, future time.Time) {
				auth.Quota = QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: future,
				}
			},
		},
		{
			name: "credential_forced_cooldown_without_model_state",
			configure: func(auth *Auth, future time.Time) {
				auth.NextRetryAfter = future
				auth.forceCooldownSeeded = true
				auth.forceCooldownUntil = future
			},
		},
		{
			name: "credential_forced_cooldown_last_error_without_model_state",
			configure: func(auth *Auth, future time.Time) {
				auth.NextRetryAfter = future
				auth.LastError = &Error{
					Code:       ErrorCodeForceCooldown,
					HTTPStatus: http.StatusTooManyRequests,
					Message:    "forced credential cooldown",
				}
			},
		},
	}

	for _, lc := range lockoutCases {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(lc.name+"/"+mode, func(t *testing.T) {
				model := "claude-sonnet-4-6-issue8695-lockout-" + lc.name + "-" + mode
				authAID := "ag-8695-lo-a-" + lc.name + "-" + mode
				authBID := "ag-8695-lo-b-" + lc.name + "-" + mode

				var mu sync.Mutex
				var calls []string
				exec := &issue7658CreditsExecutor{
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == authAID {
							if AntigravityCreditsRequested(ctx) {
								return cliproxyexecutor.Response{}, payment402Err
							}
							return cliproxyexecutor.Response{}, quota429Err
						}
						return cliproxyexecutor.Response{Payload: []byte("unexpected-locked-b")}, nil
					},
					streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						mu.Lock()
						calls = append(calls, auth.ID+":credits="+boolStr(AntigravityCreditsRequested(ctx)))
						mu.Unlock()
						if auth.ID == authAID {
							if AntigravityCreditsRequested(ctx) {
								return nil, payment402Err
							}
							return nil, quota429Err
						}
						ch := make(chan cliproxyexecutor.StreamChunk, 1)
						ch <- cliproxyexecutor.StreamChunk{Payload: []byte("unexpected-locked-b")}
						close(ch)
						return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
					},
				}

				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(&internalconfig.Config{
					QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
				})
				manager.SetRetryConfig(0, 0, 0)
				manager.RegisterExecutor(exec)

				reg := registry.GetGlobalRegistry()
				future := time.Now().Add(30 * time.Minute)
				authA := &Auth{ID: authAID, Provider: "antigravity", Status: StatusActive}
				authB := &Auth{ID: authBID, Provider: "antigravity", Status: StatusActive}
				lc.configure(authB, future)

				for _, a := range []*Auth{authA, authB} {
					reg.RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
					cid := a.ID
					t.Cleanup(func() {
						reg.UnregisterClient(cid)
						SetAntigravityCreditsHint(cid, AntigravityCreditsHint{})
					})
					if _, errReg := manager.Register(context.Background(), a); errReg != nil {
						t.Fatalf("Register(%s) error = %v", a.ID, errReg)
					}
				}
				// Mark A as known-no-credits so credits fallback would try any eligible sibling.
				SetAntigravityCreditsHint(authAID, AntigravityCreditsHint{Known: true, Available: false, UpdatedAt: time.Now()})
				SetAntigravityCreditsHint(authBID, AntigravityCreditsHint{Known: true, Available: true, UpdatedAt: time.Now()})

				// Direct candidate lookup must also exclude locked-out B.
				directCandidates, errCand := manager.findAllAntigravityCreditsCandidateAuths(context.Background(), model, cliproxyexecutor.Options{})
				if errCand != nil {
					t.Fatalf("findAllAntigravityCreditsCandidateAuths() error = %v", errCand)
				}
				for _, c := range directCandidates {
					if c.auth.ID == authBID {
						t.Fatalf("findAllAntigravityCreditsCandidateAuths() unexpectedly included locked-out %s", authBID)
					}
				}

				var errRun error
				if stream {
					var res *cliproxyexecutor.StreamResult
					res, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
					if errRun == nil && res != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								errRun = chunk.Err
							}
						}
					}
				} else {
					_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				}

				if errRun == nil {
					t.Fatalf("expected error without calling locked-out sibling B, got nil")
				}
				mu.Lock()
				gotCalls := append([]string(nil), calls...)
				mu.Unlock()
				wantCalls := []string{authAID + ":credits=false", authAID + ":credits=true"}
				if len(gotCalls) != len(wantCalls) || gotCalls[0] != wantCalls[0] || gotCalls[1] != wantCalls[1] {
					t.Fatalf("calls = %v, want %v (locked-out B must never be called)", gotCalls, wantCalls)
				}
			})
		}
	}
}
