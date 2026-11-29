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

func TestAntigravityArrayWrappedRPCErrorsParsed(t *testing.T) {
	t.Run("isAntigravityValidationRequiredError unwraps array-wrapped 403", func(t *testing.T) {
		errWrapped := &Error{
			HTTPStatus: http.StatusForbidden,
			Message:    `  [{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Account needs verification","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}]`,
		}
		if !isAntigravityValidationRequiredError(errWrapped) {
			t.Fatal("isAntigravityValidationRequiredError(array) = false, want true")
		}

		errOther403 := &Error{
			HTTPStatus: http.StatusForbidden,
			Message:    `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Some other denial","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_REASON"}]}}]`,
		}
		if isAntigravityValidationRequiredError(errOther403) {
			t.Fatal("isAntigravityValidationRequiredError(other 403 array) = true, want false")
		}
	})

	t.Run("isAntigravityCreditsQuota429 unwraps array-wrapped 429", func(t *testing.T) {
		quotaErr := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource limit reached","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}]`,
		}
		if !isAntigravityCreditsQuota429(quotaErr, nil) {
			t.Fatal("isAntigravityCreditsQuota429(array QUOTA_EXHAUSTED) = false, want true")
		}

		creditsErr := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Credits empty","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"}]}}]`,
		}
		if !isAntigravityCreditsQuota429(creditsErr, nil) {
			t.Fatal("isAntigravityCreditsQuota429(array INSUFFICIENT_G1_CREDITS_BALANCE) = false, want true")
		}

		shortDelay := 30 * time.Second
		rateLimitShortErr := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Too fast","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}]`,
		}
		if isAntigravityCreditsQuota429(rateLimitShortErr, &shortDelay) {
			t.Fatal("isAntigravityCreditsQuota429(array short RATE_LIMIT_EXCEEDED) = true, want false")
		}

		longDelay := 10 * time.Minute
		if !isAntigravityCreditsQuota429(rateLimitShortErr, &longDelay) {
			t.Fatal("isAntigravityCreditsQuota429(array long RATE_LIMIT_EXCEEDED) = false, want true")
		}

		statusOnlyLongErr := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Busy right now"}}]`,
		}
		if !isAntigravityCreditsQuota429(statusOnlyLongErr, &longDelay) {
			t.Fatal("isAntigravityCreditsQuota429(array RESOURCE_EXHAUSTED with long retryAfter) = false, want true")
		}
	})

	t.Run("isAntigravityCreditsCapacity503 unwraps array-wrapped 503", func(t *testing.T) {
		cap503 := &Error{
			HTTPStatus: http.StatusServiceUnavailable,
			Message:    `[{"error":{"code":503,"status":"UNAVAILABLE","message":"Try later","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"CAPACITY_EXHAUSTED"}]}}]`,
		}
		// Ensure structured JSON path (error.details) matches even if message text has no keywords.
		if !isAntigravityCreditsCapacity503(cap503) {
			t.Fatal("isAntigravityCreditsCapacity503(array CAPACITY_EXHAUSTED) = false, want true")
		}

		// Use status-only array body without lowercase fallback keyword match on "model_capacity_exhausted"
		// by verifying a non-capacity array body returns false and a RESOURCE_EXHAUSTED status matches.
		nonCap503 := &Error{
			HTTPStatus: http.StatusServiceUnavailable,
			Message:    `[{"error":{"code":503,"status":"UNAVAILABLE","message":"Backend maintenance","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BACKEND_MAINTENANCE"}]}}]`,
		}
		if isAntigravityCreditsCapacity503(nonCap503) {
			t.Fatal("isAntigravityCreditsCapacity503(array non-capacity 503) = true, want false")
		}

		// Verify unwrapGoogleRPCErrorObjectString unwraps array-wrapped objects directly.
		wrapped := `  [{"error":{"code":503,"status":"RESOURCE_EXHAUSTED"}}]`
		unwrapped := unwrapGoogleRPCErrorObjectString(wrapped)
		if unwrapped != `{"error":{"code":503,"status":"RESOURCE_EXHAUSTED"}}` {
			t.Fatalf("unwrapGoogleRPCErrorObjectString() = %q, want unwrapped object", unwrapped)
		}
	})
}

type policyStopTestExecutor struct {
	mu       sync.Mutex
	provider string
	calls    []string
	err      error
	errByID  map[string]error
}

func (e *policyStopTestExecutor) Identifier() string {
	if e.provider != "" {
		return e.provider
	}
	return "antigravity"
}

func (e *policyStopTestExecutor) errFor(auth *Auth) error {
	if auth != nil && e.errByID != nil {
		if err, ok := e.errByID[auth.ID]; ok {
			return err
		}
	}
	return e.err
}

func (e *policyStopTestExecutor) record(auth *Auth) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if auth != nil {
		e.calls = append(e.calls, auth.ID)
	}
}

func (e *policyStopTestExecutor) recordedCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func (e *policyStopTestExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.record(auth)
	if err := e.errFor(auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *policyStopTestExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.record(auth)
	if err := e.errFor(auth); err != nil {
		return nil, err
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: ok\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *policyStopTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *policyStopTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *policyStopTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func TestAntigravityTerminalBillingAndPolicyCodes(t *testing.T) {
	t.Run("isAntigravityCreditsQuota429 classifies all 4 new quota codes in object and array forms", func(t *testing.T) {
		reasons := []string{
			"QUOTA_EXHAUSTED",
			"QUOTA_ENDPOINT_EXHAUSTED",
			"QUOTA_PRODUCT_EXHAUSTED",
			"QUOTA_RECIPE_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
		}
		for _, reason := range reasons {
			for _, wrapped := range []bool{false, true} {
				msg := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource limit reached","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}`
				if wrapped {
					msg = "[" + msg + "]"
				}
				err429 := &Error{HTTPStatus: http.StatusTooManyRequests, Message: msg}
				if !isAntigravityCreditsQuota429(err429, nil) {
					t.Fatalf("isAntigravityCreditsQuota429(reason=%s, wrapped=%v) = false, want true", reason, wrapped)
				}
				// Explicit structured quota reasons must still classify as full quota exhaustion
				// even when a short retryDelay (120s) is present.
				shortRetry := 120 * time.Second
				if !isAntigravityCreditsQuota429(err429, &shortRetry) {
					t.Fatalf("isAntigravityCreditsQuota429(reason=%s, wrapped=%v, retryAfter=120s) = false, want true", reason, wrapped)
				}
			}
		}

		// MODEL_CAPACITY_EXHAUSTED must NEVER be misclassified as full quota exhaustion
		// even when accompanied by a long retryAfter hint (600s).
		longRetry := 600 * time.Second
		for _, wrapped := range []bool{false, true} {
			msg := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Capacity temporarily exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`
			if wrapped {
				msg = "[" + msg + "]"
			}
			capErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: msg}
			if isAntigravityCreditsQuota429(capErr, &longRetry) {
				t.Fatalf("isAntigravityCreditsQuota429(MODEL_CAPACITY_EXHAUSTED, wrapped=%v, retryAfter=600s) = true, want false", wrapped)
			}
		}

		// Non-ErrorInfo details carrying a quota reason alongside an ErrorInfo
		// MODEL_CAPACITY_EXHAUSTED must be ignored, and explicit
		// MODEL_CAPACITY_EXHAUSTED exclusion must take precedence unconditionally.
		mixedCases := []struct {
			name string
			msg  string
		}{
			{
				name: "debug_info_quota_with_error_info_capacity",
				msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Capacity temporarily exhausted","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
			},
			{
				name: "untyped_detail_quota_with_error_info_capacity",
				msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Capacity temporarily exhausted","details":[{"reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
			},
			{
				name: "error_info_quota_with_error_info_capacity_capacity_wins",
				msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Capacity temporarily exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
			},
		}
		for _, mc := range mixedCases {
			for _, wrapped := range []bool{false, true} {
				raw := mc.msg
				if wrapped {
					raw = "[" + raw + "]"
				}
				err429 := &Error{HTTPStatus: http.StatusTooManyRequests, Message: raw}
				if isAntigravityCreditsQuota429(err429, nil) {
					t.Fatalf("isAntigravityCreditsQuota429(%s, wrapped=%v, nil) = true, want false", mc.name, wrapped)
				}
				if isAntigravityCreditsQuota429(err429, &longRetry) {
					t.Fatalf("isAntigravityCreditsQuota429(%s, wrapped=%v, 600s) = true, want false", mc.name, wrapped)
				}
			}
		}

		// Non-ErrorInfo detail alone must not qualify as an explicit quota reason
		// when a short retryDelay hint is present.
		shortRetry := 30 * time.Second
		nonErrorInfoQuota := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Busy right now","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
		}
		if isAntigravityCreditsQuota429(nonErrorInfoQuota, &shortRetry) {
			t.Fatal("isAntigravityCreditsQuota429(non-ErrorInfo QUOTA_EXHAUSTED, 30s) = true, want false")
		}
	})

	t.Run("conductor Execute and ExecuteStream stop without sibling fan-out on request/pool-terminal policy codes", func(t *testing.T) {
		reasons := []string{
			"UNSUPPORTED_CLIENT",
			"AI_POLICY_REQUIRED",
			"AI_POLICY_SOFT_BLOCK_BANNER",
			"AI_POLICY_SOFT_BLOCK_CLI",
			"TOS_VIOLATION",
		}
		for _, reason := range reasons {
			for _, stream := range []bool{false, true} {
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run(reason+"/"+mode, func(t *testing.T) {
					body := `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}]`
					errCode := ""
					if reason == "TOS_VIOLATION" {
						errCode = "tos_violation"
					}
					policyErr := &Error{HTTPStatus: http.StatusForbidden, Code: errCode, Message: body}
					if !isTerminalRequestStopErrorForProvider("antigravity", policyErr) {
						t.Fatalf("isTerminalRequestStopErrorForProvider(antigravity, %s) = false, want true", reason)
					}
					if reason != "TOS_VIOLATION" {
						if isTerminalRequestStopErrorForProvider("openai", policyErr) {
							t.Fatalf("isTerminalRequestStopErrorForProvider(openai, %s) = true, want false", reason)
						}
						if isTerminalRequestStopError(policyErr) {
							t.Fatalf("isTerminalRequestStopError(unscoped %s) = true, want false", reason)
						}
					}

					exec := &policyStopTestExecutor{err: policyErr}
					manager := NewManager(nil, &FillFirstSelector{}, nil)
					manager.SetRetryConfig(2, 0, 0)
					manager.RegisterExecutor(exec)

					model := "gemini-4-argon-cond-policy-" + reason + "-" + mode
					reg := registry.GetGlobalRegistry()
					for _, id := range []string{"cond-policy-a-" + reason + "-" + mode, "cond-policy-b-" + reason + "-" + mode} {
						reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
						authID := id
						t.Cleanup(func() { reg.UnregisterClient(authID) })
						if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", id, errReg)
						}
					}

					var errRun error
					if stream {
						_, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
					} else {
						_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
					}
					if errRun == nil {
						t.Fatalf("%s/%s error = nil, want 403 policy error", reason, mode)
					}
					if calls := exec.recordedCalls(); len(calls) != 1 {
						t.Fatalf("%s/%s calls = %v, want 1 call (no sibling fan-out)", reason, mode, calls)
					}
				})
			}
		}
	})

	t.Run("built-in Antigravity policy stops override configured request-scoped continue rules", func(t *testing.T) {
		assertHealthyUncooled := func(t *testing.T, snap *Auth, model string) {
			t.Helper()
			if snap == nil {
				t.Fatal("expected non-nil auth snapshot")
			}
			if snap.Disabled || snap.Unavailable || snap.Status != StatusActive || !snap.NextRetryAfter.IsZero() {
				t.Fatalf("auth %s was unexpectedly cooled/disabled: status=%q disabled=%v unavailable=%v nextRetry=%v lastErr=%+v", snap.ID, snap.Status, snap.Disabled, snap.Unavailable, snap.NextRetryAfter, snap.LastError)
			}
			if snap.LastError != nil && snap.LastError.Code == ErrorCodeForceCooldown {
				t.Fatalf("auth %s received ForceCooldown: %+v", snap.ID, snap.LastError)
			}
			if ms := snap.ModelStates[model]; ms != nil {
				if ms.Unavailable || !ms.NextRetryAfter.IsZero() || (ms.LastError != nil && ms.LastError.Code == ErrorCodeForceCooldown) {
					t.Fatalf("auth %s model state %s was unexpectedly cooled: %+v", snap.ID, model, ms)
				}
			}
		}

		reasons := []string{
			"UNSUPPORTED_CLIENT",
			"AI_POLICY_REQUIRED",
			"AI_POLICY_SOFT_BLOCK_BANNER",
			"AI_POLICY_SOFT_BLOCK_CLI",
			"TOS_VIOLATION",
		}
		actions := []string{RequestScopedActionContinue, RequestScopedActionContinueAndCooldown}
		for _, reason := range reasons {
			for _, action := range actions {
				for _, stream := range []bool{false, true} {
					mode := "execute"
					if stream {
						mode = "stream"
					}
					t.Run(reason+"/"+action+"/"+mode, func(t *testing.T) {
						body := `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}]`
						// Raw 403 ErrorInfo without typed markers (even for TOS_VIOLATION).
						policyErr := &Error{HTTPStatus: http.StatusForbidden, Message: body}
						exec := &policyStopTestExecutor{provider: "antigravity", err: policyErr}
						cfg := &internalconfig.Config{
							OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
								"antigravity": {{Status: http.StatusForbidden, Match: []string{reason}, Action: action}},
							},
						}
						model := "gemini-4-argon-override-" + reason + "-" + action + "-" + mode
						ids := []string{"override-a-" + reason + "-" + action + "-" + mode, "override-b-" + reason + "-" + action + "-" + mode}
						// Assert the configured continue rule itself matches policyErr before testing override priority.
						matchedAction, okMatched := MatchRequestScopedErrorAction(&Auth{
							ID:         ids[0],
							Provider:   "antigravity",
							Status:     StatusActive,
							Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
						}, policyErr, cfg)
						if !okMatched || matchedAction != action {
							t.Fatalf("MatchRequestScopedErrorAction(%s) = (%q, %v), want (%q, true)", reason, matchedAction, okMatched, action)
						}

						manager := NewManager(nil, &FillFirstSelector{}, nil)
						manager.SetConfig(cfg)
						manager.SetRetryConfig(2, 0, 0)
						manager.RegisterExecutor(exec)

						reg := registry.GetGlobalRegistry()
						for _, id := range ids {
							reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
							authID := id
							t.Cleanup(func() { reg.UnregisterClient(authID) })
							if _, errReg := manager.Register(context.Background(), &Auth{
								ID:         id,
								Provider:   "antigravity",
								Status:     StatusActive,
								Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
							}); errReg != nil {
								t.Fatalf("Register(%s) error = %v", id, errReg)
							}
						}

						var errRun error
						if stream {
							_, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
						} else {
							_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
						}
						if errRun == nil {
							t.Fatalf("%s/%s/%s error = nil, want 403 policy stop error", reason, action, mode)
						}
						calls := exec.recordedCalls()
						if len(calls) != 1 {
							t.Fatalf("%s/%s/%s calls = %v, want 1 call (built-in policy stop MUST override continue rule)", reason, action, mode, calls)
						}
						snapA, _ := manager.GetByID(calls[0])
						if reason == "TOS_VIOLATION" {
							if !snapA.Disabled || snapA.Status != StatusDisabled || snapA.StatusMessage != "tos_violation" {
								t.Fatalf("TOS_VIOLATION did not disable Auth A cleanly: status=%q disabled=%v msg=%q", snapA.Status, snapA.Disabled, snapA.StatusMessage)
							}
							if snapA.LastError != nil && snapA.LastError.Code == ErrorCodeForceCooldown {
								t.Fatalf("TOS_VIOLATION must not be overwritten with ForceCooldown: %+v", snapA.LastError)
							}
						} else {
							assertHealthyUncooled(t, snapA, model)
						}
						siblingID := ids[1]
						if calls[0] == ids[1] {
							siblingID = ids[0]
						}
						snapB, _ := manager.GetByID(siblingID)
						assertHealthyUncooled(t, snapB, model)
					})
				}
			}
		}

		// Prefixed project_id discovery error message with JSON payload under continue-and-cooldown
		// must preserve request-scoped policy and never set ForceCooldown on healthy Auth A.
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run("prefixed_missing_project_id/"+mode, func(t *testing.T) {
				rawJSON := `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}]`
				prefixedErr := &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    "antigravity auth missing project_id: " + rawJSON,
				}
				cfg := &internalconfig.Config{
					OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
						"antigravity": {{Status: http.StatusForbidden, Match: []string{"UNSUPPORTED_CLIENT"}, Action: RequestScopedActionContinueAndCooldown}},
					},
				}
				model := "gemini-4-argon-prefixed-" + mode
				ids := []string{"prefixed-a-" + mode, "prefixed-b-" + mode}
				if gotAction, okMatch := MatchRequestScopedErrorAction(&Auth{
					ID:         ids[0],
					Provider:   "antigravity",
					Status:     StatusActive,
					Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
				}, prefixedErr, cfg); !okMatch || gotAction != RequestScopedActionContinueAndCooldown {
					t.Fatalf("MatchRequestScopedErrorAction(prefixed) = (%q, %v), want (%q, true)", gotAction, okMatch, RequestScopedActionContinueAndCooldown)
				}

				exec := &policyStopTestExecutor{provider: "antigravity", err: prefixedErr}
				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(cfg)
				manager.SetRetryConfig(2, 0, 0)
				manager.RegisterExecutor(exec)

				reg := registry.GetGlobalRegistry()
				for _, id := range ids {
					reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
					authID := id
					t.Cleanup(func() { reg.UnregisterClient(authID) })
					if _, errReg := manager.Register(context.Background(), &Auth{
						ID:         id,
						Provider:   "antigravity",
						Status:     StatusActive,
						Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
					}); errReg != nil {
						t.Fatalf("Register(%s) error = %v", id, errReg)
					}
				}

				var errRun error
				if stream {
					_, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
				} else {
					_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				}
				if errRun == nil {
					t.Fatalf("prefixed/%s error = nil, want 403 policy stop error", mode)
				}
				calls := exec.recordedCalls()
				if len(calls) != 1 {
					t.Fatalf("prefixed/%s calls = %v, want 1 call", mode, calls)
				}
				snapA, _ := manager.GetByID(calls[0])
				assertHealthyUncooled(t, snapA, model)
			})
		}
	})

	t.Run("raw body-based TOS and policy fallback is strictly scoped to Antigravity and Google RPC ErrorInfo", func(t *testing.T) {
		// Trusted typed stop markers remain honored globally even for non-Antigravity providers.
		typedTOS := &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
		if !isTerminalRequestStopErrorForProvider("openai", typedTOS) || !isTOSViolationErrorForProvider("openai", typedTOS) {
			t.Fatal("trusted typed tos_violation marker must remain honored globally")
		}
		typedStop := wrapRequestStopError(&Error{HTTPStatus: http.StatusForbidden, Message: "stop"})
		if !isTerminalRequestStopErrorForProvider("openai", typedStop) {
			t.Fatal("trusted typed RequestStop marker must remain honored globally")
		}

		// Non-Antigravity raw bodies (including Google RPC ErrorInfo TOS_VIOLATION and
		// raw "tos_violation" substring) must NEVER trigger Antigravity policy/TOS stop.
		openAIFailoverBodies := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "bare_reason_json",
				status: http.StatusForbidden,
				body:   `{"reason":"UNSUPPORTED_CLIENT"}`,
			},
			{
				name:   "google_rpc_unsupported_client",
				status: http.StatusForbidden,
				body:   `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}]`,
			},
			{
				name:   "google_rpc_tos_violation_untyped_code",
				status: http.StatusForbidden,
				body:   `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`,
			},
			{
				name:   "raw_tos_substring_403",
				status: http.StatusForbidden,
				body:   `{"error":{"message":"plain mention of tos_violation"}}`,
			},
			{
				name:   "raw_tos_substring_503",
				status: http.StatusServiceUnavailable,
				body:   "antigravity pool paused after TOS_VIOLATION",
			},
		}
		for _, bc := range openAIFailoverBodies {
			rawErr := &Error{HTTPStatus: bc.status, Message: bc.body}
			if isTerminalRequestStopErrorForProvider("openai", rawErr) || isAntigravityTerminalPolicyStopError("openai", rawErr) || isTOSViolationErrorForProvider("openai", rawErr) {
				t.Fatalf("non-Antigravity raw body %s unexpectedly matched terminal stop", bc.name)
			}
			for _, stream := range []bool{false, true} {
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run("openai/"+bc.name+"/"+mode, func(t *testing.T) {
					authAID := "openai-a-" + bc.name + "-" + mode
					authBID := "openai-b-" + bc.name + "-" + mode
					exec := &policyStopTestExecutor{
						provider: "openai",
						errByID: map[string]error{
							authAID: rawErr,
						},
					}
					manager := NewManager(nil, &FillFirstSelector{}, nil)
					manager.SetRetryConfig(2, 0, 0)
					manager.RegisterExecutor(exec)

					model := "gpt-test-" + bc.name + "-" + mode
					reg := registry.GetGlobalRegistry()
					for _, id := range []string{authAID, authBID} {
						reg.RegisterClient(id, "openai", []*registry.ModelInfo{{ID: model}})
						authID := id
						t.Cleanup(func() { reg.UnregisterClient(authID) })
						if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "openai", Status: StatusActive}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", id, errReg)
						}
					}

					if stream {
						streamRes, errRun := manager.ExecuteStream(context.Background(), []string{"openai"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
						if errRun != nil {
							t.Fatalf("ExecuteStream() error = %v, want failover to Auth B", errRun)
						}
						for range streamRes.Chunks {
						}
					} else {
						if _, errRun := manager.Execute(context.Background(), []string{"openai"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errRun != nil {
							t.Fatalf("Execute() error = %v, want failover to Auth B", errRun)
						}
					}
					if calls := exec.recordedCalls(); len(calls) != 2 || calls[0] != authAID || calls[1] != authBID {
						t.Fatalf("calls = %v, want [%s %s]", calls, authAID, authBID)
					}
				})
			}
		}

		// Even for Antigravity, untyped details, non-ErrorInfo @type, arbitrary
		// top-level {"reason":"UNSUPPORTED_CLIENT"}, and raw "tos_violation" text
		// without Google RPC ErrorInfo must NOT trigger policy/TOS stop.
		agNonErrorInfoBodies := []struct {
			name string
			body string
		}{
			{
				name: "bare_top_level_reason",
				body: `{"reason":"UNSUPPORTED_CLIENT"}`,
			},
			{
				name: "untyped_error_details_unsupported_client",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
			{
				name: "untyped_error_details_tos_violation",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}`,
			},
			{
				name: "non_error_info_type",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
			{
				name: "raw_tos_substring_in_message",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"unexpected tos_violation text"}}`,
			},
		}
		for _, bc := range agNonErrorInfoBodies {
			rawErr := &Error{HTTPStatus: http.StatusForbidden, Message: bc.body}
			if isAntigravityRequestTerminalPolicyErrorForProvider("antigravity", rawErr) || isAntigravityTerminalPolicyStopError("antigravity", rawErr) || isTOSViolationErrorForProvider("antigravity", rawErr) {
				t.Fatalf("Antigravity non-ErrorInfo body %s unexpectedly matched policy/TOS stop", bc.name)
			}
			t.Run("antigravity_rejects/"+bc.name, func(t *testing.T) {
				authAID := "ag-nonerr-a-" + bc.name
				authBID := "ag-nonerr-b-" + bc.name
				exec := &policyStopTestExecutor{
					provider: "antigravity",
					errByID: map[string]error{
						authAID: rawErr,
					},
				}
				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetRetryConfig(2, 0, 0)
				manager.RegisterExecutor(exec)

				model := "gemini-4-argon-nonerr-" + bc.name
				reg := registry.GetGlobalRegistry()
				for _, id := range []string{authAID, authBID} {
					reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
					authID := id
					t.Cleanup(func() { reg.UnregisterClient(authID) })
					if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
						t.Fatalf("Register(%s) error = %v", id, errReg)
					}
				}

				if _, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errRun != nil {
					t.Fatalf("Execute(%s) error = %v, want failover to Auth B", bc.name, errRun)
				}
				if calls := exec.recordedCalls(); len(calls) != 2 || calls[0] != authAID || calls[1] != authBID {
					t.Fatalf("Execute(%s) calls = %v, want [%s %s]", bc.name, calls, authAID, authBID)
				}
			})
		}
	})

	t.Run("mixed ErrorInfo details prioritize TOS_VIOLATION regardless of order and deactivate credential", func(t *testing.T) {
		orderCases := []struct {
			name string
			body string
		}{
			{
				name: "unsupported_client_before_tos_violation",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			},
			{
				name: "tos_violation_before_unsupported_client",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
		}
		for _, oc := range orderCases {
			for _, wrapped := range []bool{false, true} {
				body := oc.body
				if wrapped {
					body = "[" + body + "]"
				}
				rawErr := &Error{HTTPStatus: http.StatusForbidden, Message: body}
				if gotKind := classifyAntigravityPolicyStopForProvider("antigravity", rawErr); gotKind != antigravityPolicyStopTOS {
					t.Fatalf("%s wrapped=%v classifyAntigravityPolicyStopForProvider() = %v, want antigravityPolicyStopTOS", oc.name, wrapped, gotKind)
				}
				if !isTOSViolationErrorForProvider("antigravity", rawErr) {
					t.Fatalf("%s wrapped=%v isTOSViolationErrorForProvider() = false, want true", oc.name, wrapped)
				}
			}

			for _, stream := range []bool{false, true} {
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run(oc.name+"/"+mode, func(t *testing.T) {
					authAID := "ag-tos-prio-a-" + oc.name + "-" + mode
					authBID := "ag-tos-prio-b-" + oc.name + "-" + mode
					rawErr := &Error{HTTPStatus: http.StatusForbidden, Message: oc.body}
					exec := &policyStopTestExecutor{provider: "antigravity", err: rawErr}
					manager := NewManager(nil, &FillFirstSelector{}, nil)
					manager.SetRetryConfig(2, 0, 0)
					manager.RegisterExecutor(exec)

					model := "gemini-4-argon-tos-prio-" + oc.name + "-" + mode
					reg := registry.GetGlobalRegistry()
					for _, id := range []string{authAID, authBID} {
						reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
						authID := id
						t.Cleanup(func() { reg.UnregisterClient(authID) })
						if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", id, errReg)
						}
					}

					var errRun error
					if stream {
						_, errRun = manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
					} else {
						_, errRun = manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
					}
					if errRun == nil {
						t.Fatalf("%s/%s error = nil, want 403 TOS_VIOLATION error", oc.name, mode)
					}
					calls := exec.recordedCalls()
					if len(calls) != 1 || calls[0] != authAID {
						t.Fatalf("%s/%s calls = %v, want [%s] (zero sibling fan-out)", oc.name, mode, calls, authAID)
					}
					snapA, _ := manager.GetByID(authAID)
					if !snapA.Disabled || snapA.Status != StatusDisabled || snapA.StatusMessage != "tos_violation" {
						t.Fatalf("%s/%s Auth A was not deactivated: status=%q disabled=%v msg=%q", oc.name, mode, snapA.Status, snapA.Disabled, snapA.StatusMessage)
					}
					snapB, _ := manager.GetByID(authBID)
					if snapB.Disabled || snapB.Unavailable || snapB.Status != StatusActive {
						t.Fatalf("%s/%s Auth B was unexpectedly affected: status=%q disabled=%v unavailable=%v", oc.name, mode, snapB.Status, snapB.Disabled, snapB.Unavailable)
					}
				})
			}
		}
	})

	t.Run("upstream 503 plain text does not falsely trigger TOS pool-pause terminal stop", func(t *testing.T) {
		spoofedCases := []struct {
			name string
			body string
		}{
			{
				name: "plain_text_503",
				body: "antigravity pool paused after TOS_VIOLATION",
			},
			{
				name: "json_message_503",
				body: `{"error":{"code":503,"status":"UNAVAILABLE","message":"antigravity pool paused after TOS_VIOLATION"}}`,
			},
		}
		for _, sc := range spoofedCases {
			rawErr := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: sc.body}
			if isAntigravityTOSPoolPauseError(rawErr) || isAntigravityTerminalPolicyStopError("antigravity", rawErr) || isTerminalRequestStopErrorForProvider("antigravity", rawErr) {
				t.Fatalf("upstream 503 %s unexpectedly triggered TOS pool-pause terminal stop", sc.name)
			}
			for _, stream := range []bool{false, true} {
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run(sc.name+"/"+mode, func(t *testing.T) {
					authAID := "ag-spoof503-a-" + sc.name + "-" + mode
					authBID := "ag-spoof503-b-" + sc.name + "-" + mode
					exec := &policyStopTestExecutor{
						provider: "antigravity",
						errByID: map[string]error{
							authAID: rawErr,
						},
					}
					manager := NewManager(nil, &FillFirstSelector{}, nil)
					manager.SetRetryConfig(2, 0, 0)
					manager.RegisterExecutor(exec)

					model := "gemini-4-argon-spoof503-" + sc.name + "-" + mode
					reg := registry.GetGlobalRegistry()
					for _, id := range []string{authAID, authBID} {
						reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
						authID := id
						t.Cleanup(func() { reg.UnregisterClient(authID) })
						if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
							t.Fatalf("Register(%s) error = %v", id, errReg)
						}
					}

					if stream {
						streamRes, errRun := manager.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
						if errRun != nil {
							t.Fatalf("ExecuteStream(%s) error = %v, want failover to Auth B", sc.name, errRun)
						}
						for range streamRes.Chunks {
						}
					} else {
						if _, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errRun != nil {
							t.Fatalf("Execute(%s) error = %v, want failover to Auth B", sc.name, errRun)
						}
					}
					if calls := exec.recordedCalls(); len(calls) != 2 || calls[0] != authAID || calls[1] != authBID {
						t.Fatalf("%s/%s calls = %v, want [%s %s]", sc.name, mode, calls, authAID, authBID)
					}
				})
			}
		}

		// Dedicated local ErrorCodeAntigravityTOSPoolPaused MUST still trigger immediate terminal stop.
		localPauseErr := &Error{HTTPStatus: http.StatusServiceUnavailable, Code: ErrorCodeAntigravityTOSPoolPaused, Message: "antigravity pool paused after TOS_VIOLATION"}
		if !isAntigravityTOSPoolPauseError(localPauseErr) || !isAntigravityTerminalPolicyStopError("antigravity", localPauseErr) {
			t.Fatal("local ErrorCodeAntigravityTOSPoolPaused must trigger pool-pause terminal stop")
		}
		authAID := "ag-localpause-a"
		authBID := "ag-localpause-b"
		exec := &policyStopTestExecutor{provider: "antigravity", err: localPauseErr}
		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)
		model := "gemini-4-argon-localpause"
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{authAID, authBID} {
			reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
			authID := id
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			if _, errReg := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
		}
		if _, errRun := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errRun == nil {
			t.Fatal("Execute(local pool pause) error = nil, want 503 stop error")
		}
		if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != authAID {
			t.Fatalf("Execute(local pool pause) calls = %v, want [%s]", calls, authAID)
		}
		snapA, _ := manager.GetByID(authAID)
		if snapA.Unavailable || !snapA.NextRetryAfter.IsZero() {
			t.Fatalf("local pool pause unexpectedly cooled Auth A: unavailable=%v nextRetry=%v", snapA.Unavailable, snapA.NextRetryAfter)
		}
	})

	t.Run("mixed-provider credits fallback preserves failed attempt provider instead of hardcoding antigravity", func(t *testing.T) {
		previous := quotaCooldownDisabled.Load()
		quotaCooldownDisabled.Store(false)
		t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

		aiPolicyQuota429 := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
		}
		creditsCfg := &internalconfig.Config{
			QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
		}
		gateManager := NewManager(nil, nil, nil)
		gateManager.SetConfig(creditsCfg)

		// Unit check: OpenAI failure carrying AI_POLICY_REQUIRED ErrorInfo must NOT block
		// Antigravity credits fallback in mixed-provider routing, while an Antigravity failure must.
		if !shouldAttemptAntigravityCreditsFallback(gateManager, markUpstreamExecutionAttemptWithProvider(aiPolicyQuota429, "openai"), []string{"antigravity", "openai"}) {
			t.Fatal("shouldAttemptAntigravityCreditsFallback(openai AI_POLICY_REQUIRED, mixed) = false, want true")
		}
		if shouldAttemptAntigravityCreditsFallback(gateManager, markUpstreamExecutionAttemptWithProvider(aiPolicyQuota429, "antigravity"), []string{"antigravity", "openai"}) {
			t.Fatal("shouldAttemptAntigravityCreditsFallback(antigravity AI_POLICY_REQUIRED, mixed) = true, want false")
		}
		if shouldAttemptAntigravityCreditsFallback(gateManager, aiPolicyQuota429, []string{"antigravity"}) {
			t.Fatal("shouldAttemptAntigravityCreditsFallback(unattributed AI_POLICY_REQUIRED, antigravity-only) = true, want false")
		}
		if !shouldAttemptAntigravityCreditsFallback(gateManager, newModelCooldownErrorWithCause("claude-sonnet-4-6", "openai", 10*time.Minute, aiPolicyQuota429), []string{"antigravity", "openai"}) {
			t.Fatal("shouldAttemptAntigravityCreditsFallback(openai modelCooldownError AI_POLICY_REQUIRED, mixed) = false, want true")
		}
		if shouldAttemptAntigravityCreditsFallback(gateManager, newModelCooldownErrorWithCause("claude-sonnet-4-6", "antigravity", 10*time.Minute, aiPolicyQuota429), []string{"antigravity", "openai"}) {
			t.Fatal("shouldAttemptAntigravityCreditsFallback(antigravity modelCooldownError AI_POLICY_REQUIRED, mixed) = true, want false")
		}

		// End-to-end mixed-provider Execute and ExecuteStream: Antigravity exhausts quota (429),
		// OpenAI fails with 429 carrying AI_POLICY_REQUIRED ErrorInfo, and conductor falls back
		// to Antigravity credits and succeeds.
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run("end_to_end/"+mode, func(t *testing.T) {
				model := "claude-sonnet-4-6-mixed-policy-" + mode
				agAuthID := "ag-mixed-policy-" + mode
				openAIAuthID := "openai-mixed-policy-" + mode
				quota429 := &Error{
					HTTPStatus: http.StatusTooManyRequests,
					Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
				}
				agExec := &issue7658CreditsExecutor{
					executeFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						if AntigravityCreditsRequested(ctx) {
							return cliproxyexecutor.Response{Payload: []byte(`{"ok":"credits"}`)}, nil
						}
						return cliproxyexecutor.Response{}, quota429
					},
					streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						if AntigravityCreditsRequested(ctx) {
							ch := make(chan cliproxyexecutor.StreamChunk, 1)
							ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: credits\n\n")}
							close(ch)
							return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
						}
						return nil, quota429
					},
				}
				openAIExec := &policyStopTestExecutor{provider: "openai", err: aiPolicyQuota429}

				manager := NewManager(nil, &FillFirstSelector{}, nil)
				manager.SetConfig(creditsCfg)
				manager.SetRetryConfig(0, 0, 0)
				manager.RegisterExecutor(agExec)
				manager.RegisterExecutor(openAIExec)

				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(agAuthID, "antigravity", []*registry.ModelInfo{{ID: model}})
				reg.RegisterClient(openAIAuthID, "openai", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() {
					reg.UnregisterClient(agAuthID)
					reg.UnregisterClient(openAIAuthID)
					SetAntigravityCreditsHint(agAuthID, AntigravityCreditsHint{})
				})
				if _, errReg := manager.Register(context.Background(), &Auth{ID: agAuthID, Provider: "antigravity", Status: StatusActive}); errReg != nil {
					t.Fatalf("Register(%s) error = %v", agAuthID, errReg)
				}
				if _, errReg := manager.Register(context.Background(), &Auth{ID: openAIAuthID, Provider: "openai", Status: StatusActive}); errReg != nil {
					t.Fatalf("Register(%s) error = %v", openAIAuthID, errReg)
				}

				if stream {
					streamRes, errRun := manager.ExecuteStream(context.Background(), []string{"antigravity", "openai"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
					if errRun != nil {
						t.Fatalf("ExecuteStream() error = %v, want Antigravity credits fallback success", errRun)
					}
					for range streamRes.Chunks {
					}
				} else {
					if _, errRun := manager.Execute(context.Background(), []string{"antigravity", "openai"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errRun != nil {
						t.Fatalf("Execute() error = %v, want Antigravity credits fallback success", errRun)
					}
				}
				if credits := agExec.CreditsCalls(); len(credits) != 1 || credits[0] != agAuthID {
					t.Fatalf("creditsCalls = %v, want [%s]", credits, agAuthID)
				}
				if openAICalls := openAIExec.recordedCalls(); len(openAICalls) != 1 || openAICalls[0] != openAIAuthID {
					t.Fatalf("openAICalls = %v, want [%s]", openAICalls, openAIAuthID)
				}
			})
		}
	})

	t.Run("untyped RATE_LIMIT_EXCEEDED detail with long Retry-After cannot positively authorize credits fallback", func(t *testing.T) {
		longRetry := 600 * time.Second
		shortRetry := 30 * time.Second

		untypedCases := []struct {
			name string
			body string
		}{
			{
				name: "untyped_rate_limit_plain_message",
				body: `{"error":{"code":429,"message":"Busy right now","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			},
			{
				name: "untyped_rate_limit_phrase_message",
				body: `{"error":{"code":429,"message":"Rate limit exceeded","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			},
			{
				name: "untyped_rate_limit_non_resource_exhausted_status",
				body: `{"error":{"code":429,"status":"TOO_MANY_REQUESTS","message":"Try again later","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			},
		}
		for _, tc := range untypedCases {
			for _, wrapped := range []bool{false, true} {
				raw := tc.body
				if wrapped {
					raw = "[" + raw + "]"
				}
				err429 := &Error{HTTPStatus: http.StatusTooManyRequests, Message: raw}
				if isAntigravityCreditsQuota429(err429, &longRetry) {
					t.Fatalf("isAntigravityCreditsQuota429(%s wrapped=%v, Retry-After=600s) = true, want false", tc.name, wrapped)
				}
				if isAntigravityCreditsQuota429(err429, &shortRetry) {
					t.Fatalf("isAntigravityCreditsQuota429(%s wrapped=%v, Retry-After=30s) = true, want false", tc.name, wrapped)
				}
				if isAntigravityCreditsQuota429(err429, nil) {
					t.Fatalf("isAntigravityCreditsQuota429(%s wrapped=%v, nil) = true, want false", tc.name, wrapped)
				}
			}
		}

		// Conservative negative rejection for untyped RATE_LIMIT_EXCEEDED without long retry must remain intact.
		untypedWithQuotaMsg := &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    `{"error":{"code":"resource_exhausted","message":"Quota exceeded","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`,
		}
		if isAntigravityCreditsQuota429(untypedWithQuotaMsg, nil) || isAntigravityCreditsQuota429(untypedWithQuotaMsg, &shortRetry) {
			t.Fatal("untyped RATE_LIMIT_EXCEEDED must still reject when Retry-After is absent or short")
		}

		// Typed google.rpc.ErrorInfo RATE_LIMIT_EXCEEDED with Retry-After >= 5m remains authorized.
		for _, wrapped := range []bool{false, true} {
			raw := `{"error":{"code":429,"message":"Busy right now","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`
			if wrapped {
				raw = "[" + raw + "]"
			}
			typedErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: raw}
			if !isAntigravityCreditsQuota429(typedErr, &longRetry) {
				t.Fatalf("isAntigravityCreditsQuota429(typed ErrorInfo RATE_LIMIT_EXCEEDED wrapped=%v, 600s) = false, want true", wrapped)
			}
			if isAntigravityCreditsQuota429(typedErr, &shortRetry) {
				t.Fatalf("isAntigravityCreditsQuota429(typed ErrorInfo RATE_LIMIT_EXCEEDED wrapped=%v, 30s) = true, want false", wrapped)
			}
		}
	})
}
