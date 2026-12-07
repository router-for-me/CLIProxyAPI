package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestIssue8866DiscoverProjectIDSingleflightMarksUpstreamAttemptOnCoalescedWaiters(t *testing.T) {
	statusCases := []struct {
		name       string
		statusCode int
		body       string
	}{
		{
			name:       "http_403_validation_required",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"verification needed","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
		},
		{
			name:       "http_429_rate_limited",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`,
		},
		{
			name:       "http_503_unavailable_with_retry_info",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":503,"status":"UNAVAILABLE","message":"backend busy","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"25s"}]}}`,
		},
	}

	for _, tc := range statusCases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)

			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{}, 1)
				release := make(chan struct{})
				var releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }

				var calls atomic.Int32
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.Contains(req.URL.Path, "loadCodeAssist") {
						return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
					}
					calls.Add(1)
					select {
					case started <- struct{}{}:
					default:
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-release:
						return &http.Response{
							StatusCode: tc.statusCode,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
							Request:    req,
						}, nil
					}
				})

				exec := NewAntigravityExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					ID:                "cred-issue8866-" + tc.name,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"refresh_token": "rt-issue8866-" + tc.name,
						"access_token":  "broad-issue8866-" + tc.name,
					},
				}

				ctxLeader := cliproxyexecutor.WithUpstreamAttemptTracker(
					context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
				)
				ctxWaiter := cliproxyexecutor.WithUpstreamAttemptTracker(
					context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
				)

				type callResult struct {
					projectID string
					err       error
				}
				leaderCh := make(chan callResult, 1)
				waiterCh := make(chan callResult, 1)
				var wg sync.WaitGroup
				defer func() {
					unblock()
					wg.Wait()
				}()

				wg.Add(1)
				go func() {
					defer wg.Done()
					pid, errProj := exec.discoverProjectIDForV1Internal(ctxLeader, auth, "broad-issue8866-"+tc.name)
					leaderCh <- callResult{projectID: pid, err: errProj}
				}()

				<-started

				wg.Add(1)
				go func() {
					defer wg.Done()
					pid, errProj := exec.discoverProjectIDForV1Internal(ctxWaiter, auth, "broad-issue8866-"+tc.name)
					waiterCh <- callResult{projectID: pid, err: errProj}
				}()
				synctest.Wait()

				if got := calls.Load(); got != 1 {
					t.Errorf("singleflight loadCodeAssist calls = %d, want 1", got)
				}

				unblock()
				synctest.Wait()

				resLeader := <-leaderCh
				resWaiter := <-waiterCh
				if resLeader.err == nil || antigravityStatusCodeFromError(resLeader.err) != tc.statusCode {
					t.Errorf("leader error = %v (status=%d), want status %d", resLeader.err, antigravityStatusCodeFromError(resLeader.err), tc.statusCode)
				}
				if resWaiter.err == nil || antigravityStatusCodeFromError(resWaiter.err) != tc.statusCode {
					t.Errorf("waiter error = %v (status=%d), want status %d", resWaiter.err, antigravityStatusCodeFromError(resWaiter.err), tc.statusCode)
				}
				if !cliproxyexecutor.UpstreamAttempted(ctxLeader) {
					t.Errorf("UpstreamAttempted(ctxLeader) = false, want true")
				}
				if !cliproxyexecutor.UpstreamAttempted(ctxWaiter) {
					t.Errorf("UpstreamAttempted(ctxWaiter) = false, want true for coalesced singleflight waiter")
				}
			})
		})
	}

	t.Run("http_200_empty_project_id_marks_both_leader_and_waiter", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }

			var loadCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "loadCodeAssist") {
					loadCalls.Add(1)
					select {
					case started <- struct{}{}:
					default:
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-release:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
							Request:    req,
						}, nil
					}
				}
				if strings.Contains(req.URL.Path, "onboardUser") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{}}`)),
						Request:    req,
					}, nil
				}
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			})

			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:                "cred-issue8866-empty-200",
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"refresh_token": "rt-issue8866-empty-200",
					"access_token":  "broad-issue8866-empty-200",
				},
			}

			ctxLeader := cliproxyexecutor.WithUpstreamAttemptTracker(
				context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
			)
			ctxWaiter := cliproxyexecutor.WithUpstreamAttemptTracker(
				context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
			)

			resLeaderCh := make(chan error, 1)
			resWaiterCh := make(chan error, 1)
			var wg sync.WaitGroup
			defer func() {
				unblock()
				wg.Wait()
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errProj := exec.discoverProjectIDForV1Internal(ctxLeader, auth, "broad-issue8866-empty-200")
				resLeaderCh <- errProj
			}()

			<-started

			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errProj := exec.discoverProjectIDForV1Internal(ctxWaiter, auth, "broad-issue8866-empty-200")
				resWaiterCh <- errProj
			}()
			synctest.Wait()

			unblock()
			synctest.Wait()

			errLeader := <-resLeaderCh
			errWaiter := <-resWaiterCh
			if loadCalls.Load() != 1 {
				t.Errorf("loadCodeAssist calls = %d, want 1", loadCalls.Load())
			}
			if !errors.Is(errLeader, antigravity.ErrProjectIDNotFound) || !errors.Is(errWaiter, antigravity.ErrProjectIDNotFound) {
				t.Errorf("errors = (%v, %v), want both wrapping ErrProjectIDNotFound", errLeader, errWaiter)
			}
			if !cliproxyexecutor.UpstreamAttempted(ctxLeader) {
				t.Errorf("UpstreamAttempted(ctxLeader) = false, want true")
			}
			if !cliproxyexecutor.UpstreamAttempted(ctxWaiter) {
				t.Errorf("UpstreamAttempted(ctxWaiter) = false, want true")
			}
		})
	})

	t.Run("leader_cancel_does_not_mark_canceled_leader_while_waiter_receives_upstream_mark", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }

			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-release:
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"}]}}`)),
						Request:    req,
					}, nil
				}
			})

			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:                "cred-issue8866-leader-cancel",
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"refresh_token": "rt-issue8866-leader-cancel",
					"access_token":  "broad-issue8866-leader-cancel",
				},
			}

			ctxLeaderBase, cancelLeader := context.WithCancel(
				context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
			)
			defer cancelLeader()
			ctxLeader := cliproxyexecutor.WithUpstreamAttemptTracker(ctxLeaderBase)
			ctxWaiter := cliproxyexecutor.WithUpstreamAttemptTracker(
				context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
			)

			leaderErrCh := make(chan error, 1)
			waiterErrCh := make(chan error, 1)
			var wg sync.WaitGroup
			defer func() {
				unblock()
				wg.Wait()
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errProj := exec.discoverProjectIDForV1Internal(ctxLeader, auth, "broad-issue8866-leader-cancel")
				leaderErrCh <- errProj
			}()

			<-started

			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errProj := exec.discoverProjectIDForV1Internal(ctxWaiter, auth, "broad-issue8866-leader-cancel")
				waiterErrCh <- errProj
			}()
			synctest.Wait()

			cancelLeader()
			synctest.Wait()

			errLeader := <-leaderErrCh
			if !errors.Is(errLeader, context.Canceled) {
				t.Errorf("canceled leader err = %v, want context.Canceled", errLeader)
			}

			unblock()
			synctest.Wait()

			errWaiter := <-waiterErrCh
			if antigravityStatusCodeFromError(errWaiter) != http.StatusServiceUnavailable {
				t.Errorf("waiter err = %v, want status 503", errWaiter)
			}
			if cliproxyexecutor.UpstreamAttempted(ctxLeader) {
				t.Errorf("UpstreamAttempted(canceled ctxLeader) = true, want false")
			}
			if !cliproxyexecutor.UpstreamAttempted(ctxWaiter) {
				t.Errorf("UpstreamAttempted(ctxWaiter) = false, want true")
			}
		})
	})

	t.Run("local_missing_access_token_does_not_mark_upstream_attempt", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var calls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, fmt.Errorf("unexpected HTTP call: %s", req.URL.String())
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:                "cred-issue8866-no-token",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"refresh_token": "rt-issue8866-no-token",
			},
		}

		ctx := cliproxyexecutor.WithUpstreamAttemptTracker(
			context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)),
		)
		_, errProj := exec.discoverProjectIDForV1Internal(ctx, auth, "")
		if errProj == nil || antigravityStatusCodeFromError(errProj) != http.StatusServiceUnavailable {
			t.Fatalf("discoverProjectIDForV1Internal(empty token) = %v, want 503 missing project_id", errProj)
		}
		if calls.Load() != 0 {
			t.Fatalf("HTTP calls = %d, want 0", calls.Load())
		}
		if cliproxyexecutor.UpstreamAttempted(ctx) {
			t.Fatal("UpstreamAttempted(ctx) = true for local missing access_token without upstream HTTP call, want false")
		}
	})
}

func TestIssue8866MissingAntigravityProjectIDErrorClassificationParity(t *testing.T) {
	t.Run("408_and_503_parse_body_retry_delay_without_retry_after_header", func(t *testing.T) {
		cases := []struct {
			name       string
			statusCode int
			body       string
			wantDelay  time.Duration
		}{
			{
				name:       "408_retry_info",
				statusCode: http.StatusRequestTimeout,
				body:       `{"error":{"code":408,"status":"DEADLINE_EXCEEDED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"19s"}]}}`,
				wantDelay:  19 * time.Second,
			},
			{
				name:       "503_retry_info",
				statusCode: http.StatusServiceUnavailable,
				body:       `{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"42s"}]}}`,
				wantDelay:  42 * time.Second,
			},
			{
				name:       "429_retry_info_control",
				statusCode: http.StatusTooManyRequests,
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"37s"}]}}`,
				wantDelay:  37 * time.Second,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cause := &antigravity.HTTPStatusError{
					StatusCodeValue: tc.statusCode,
					Message:         fmt.Sprintf("request failed with status %d", tc.statusCode),
					Body:            []byte(tc.body),
				}
				got := missingAntigravityProjectIDError(cause)
				if got.StatusCode() != tc.statusCode {
					t.Fatalf("StatusCode() = %d, want %d", got.StatusCode(), tc.statusCode)
				}
				if got.RetryAfter() == nil || *got.RetryAfter() != tc.wantDelay {
					t.Fatalf("RetryAfter() = %v, want %v", got.RetryAfter(), tc.wantDelay)
				}
			})
		}

		// Explicit header Retry-After on 503 must take precedence over body delay.
		headerDelay := 11 * time.Second
		causeWithHeader := &antigravity.HTTPStatusError{
			StatusCodeValue: http.StatusServiceUnavailable,
			Message:         "request failed with status 503",
			RetryAfterValue: &headerDelay,
			Body:            []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"42s"}]}}`),
		}
		gotWithHeader := missingAntigravityProjectIDError(causeWithHeader)
		if gotWithHeader.RetryAfter() == nil || *gotWithHeader.RetryAfter() != headerDelay {
			t.Fatalf("RetryAfter(with header) = %v, want %v", gotWithHeader.RetryAfter(), headerDelay)
		}
	})

	t.Run("403_validation_required_sets_typed_flag_and_error_code", func(t *testing.T) {
		valBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"verification needed","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`)
		cause := &antigravity.HTTPStatusError{
			StatusCodeValue: http.StatusForbidden,
			Message:         "request failed with status 403",
			Body:            valBody,
		}
		got := prepareAntigravityProjectIDError(cause)
		if got.StatusCode() != http.StatusForbidden {
			t.Fatalf("StatusCode() = %d, want 403", got.StatusCode())
		}
		if !got.validationRequired {
			t.Fatal("validationRequired = false, want true")
		}
		if got.ErrorCode() != "validation_required" {
			t.Fatalf("ErrorCode() = %q, want %q", got.ErrorCode(), "validation_required")
		}
		if !got.IsCredentialScoped() || !got.IsRequestStop() || got.IsTerminalTOSViolation() {
			t.Fatalf("flags = (cred=%v stop=%v tos=%v), want (true, true, false)", got.IsCredentialScoped(), got.IsRequestStop(), got.IsTerminalTOSViolation())
		}
		resErr := cliproxyauth.ResultErrorFromError(got)
		if resErr == nil || resErr.Code != "validation_required" {
			t.Fatalf("ResultErrorFromError() = %+v, want Code=validation_required", resErr)
		}
	})

	t.Run("401_credential_terminal_policy_sets_terminalUnauthorized_and_requestStop", func(t *testing.T) {
		for _, reason := range []string{"BILLING_DISABLED", "API_KEY_INVALID", "ACCOUNT_SUSPENDED"} {
			t.Run(reason, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q}]}}`, reason))
				cause := &antigravity.HTTPStatusError{
					StatusCodeValue: http.StatusUnauthorized,
					Message:         "request failed with status 401",
					Body:            body,
				}
				got := prepareAntigravityProjectIDError(cause)
				if !got.IsTerminalUnauthorized() {
					t.Fatalf("%s: IsTerminalUnauthorized() = false, want true", reason)
				}
				if !got.IsRequestStop() {
					t.Fatalf("%s: IsRequestStop() = false, want true", reason)
				}
				if !got.IsCredentialScoped() || got.IsRequestScoped() {
					t.Fatalf("%s: scope = (cred=%v req=%v), want (true, false)", reason, got.IsCredentialScoped(), got.IsRequestScoped())
				}
				resErr := cliproxyauth.ResultErrorFromError(got)
				if resErr == nil || resErr.Code != cliproxyauth.ErrorCodeTerminalUnauthorized {
					t.Fatalf("%s: ResultErrorFromError() = %+v, want Code=%q", reason, resErr, cliproxyauth.ErrorCodeTerminalUnauthorized)
				}
			})
		}

		t.Run("401_ACCESS_TOKEN_EXPIRED_remains_refreshable", func(t *testing.T) {
			body := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Access token expired.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)
			cause := &antigravity.HTTPStatusError{
				StatusCodeValue: http.StatusUnauthorized,
				Message:         "request failed with status 401",
				Body:            body,
			}
			got := prepareAntigravityProjectIDError(cause)
			if got.IsTerminalUnauthorized() || got.IsRequestStop() {
				t.Fatalf("401 ACCESS_TOKEN_EXPIRED = (termUnauth=%v stop=%v), want (false, false)", got.IsTerminalUnauthorized(), got.IsRequestStop())
			}
		})

		t.Run("401_request_only_policy_does_not_set_terminalUnauthorized", func(t *testing.T) {
			body := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`)
			cause := &antigravity.HTTPStatusError{
				StatusCodeValue: http.StatusUnauthorized,
				Message:         "request failed with status 401",
				Body:            body,
			}
			got := prepareAntigravityProjectIDError(cause)
			if got.IsTerminalUnauthorized() {
				t.Fatal("401 AI_POLICY_REQUIRED: IsTerminalUnauthorized() = true, want false")
			}
			if !got.IsRequestStop() || !got.IsRequestScoped() || got.IsCredentialScoped() {
				t.Fatalf("401 AI_POLICY_REQUIRED = (stop=%v req=%v cred=%v), want (true, true, false)", got.IsRequestStop(), got.IsRequestScoped(), got.IsCredentialScoped())
			}
		})
	})

	t.Run("non_401_credential_terminal_policy_sets_requestStop_except_ACCESS_TOKEN_EXPIRED", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			statusCode int
			reason     string
			wantStop   bool
		}{
			{name: "403_BILLING_DISABLED", statusCode: http.StatusForbidden, reason: "BILLING_DISABLED", wantStop: true},
			{name: "402_MONETIZATION_DENIED", statusCode: http.StatusPaymentRequired, reason: "MONETIZATION_DENIED", wantStop: true},
			{name: "503_INELIGIBLE_ACCOUNT", statusCode: http.StatusServiceUnavailable, reason: "INELIGIBLE_ACCOUNT", wantStop: true},
			{name: "403_ACCESS_TOKEN_EXPIRED", statusCode: http.StatusForbidden, reason: "ACCESS_TOKEN_EXPIRED", wantStop: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"error":{"code":%d,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q}]}}`, tc.statusCode, tc.reason))
				cause := &antigravity.HTTPStatusError{
					StatusCodeValue: tc.statusCode,
					Message:         fmt.Sprintf("request failed with status %d", tc.statusCode),
					Body:            body,
				}
				got := prepareAntigravityProjectIDError(cause)
				if !got.IsCredentialScoped() {
					t.Fatalf("%s: IsCredentialScoped() = false, want true", tc.name)
				}
				if got.IsTerminalUnauthorized() {
					t.Fatalf("%s: IsTerminalUnauthorized() = true, want false", tc.name)
				}
				if got.IsRequestStop() != tc.wantStop {
					t.Fatalf("%s: IsRequestStop() = %v, want %v", tc.name, got.IsRequestStop(), tc.wantStop)
				}
			})
		}
	})

	t.Run("preserves_preclassified_statusErr_cause_flags_without_shadowing", func(t *testing.T) {
		valCause := statusErr{
			code:               http.StatusForbidden,
			msg:                "redacted validation error",
			credentialScoped:   true,
			validationRequired: true,
			requestStop:        true,
		}
		gotVal := missingAntigravityProjectIDError(valCause)
		if !gotVal.validationRequired || gotVal.ErrorCode() != "validation_required" || !gotVal.IsRequestStop() {
			t.Fatalf("wrapped validation statusErr = (val=%v code=%q stop=%v), want (true, validation_required, true)", gotVal.validationRequired, gotVal.ErrorCode(), gotVal.IsRequestStop())
		}

		unauthCause := statusErr{
			code:                 http.StatusUnauthorized,
			msg:                  "redacted terminal unauthorized",
			credentialScoped:     true,
			terminalUnauthorized: true,
			requestStop:          true,
		}
		gotUnauth := missingAntigravityProjectIDError(unauthCause)
		if !gotUnauth.IsTerminalUnauthorized() || !gotUnauth.IsRequestStop() {
			t.Fatalf("wrapped terminalUnauthorized statusErr = (termUnauth=%v stop=%v), want (true, true)", gotUnauth.IsTerminalUnauthorized(), gotUnauth.IsRequestStop())
		}
	})

	t.Run("control_403_TOS_VIOLATION_unaffected", func(t *testing.T) {
		tosBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/appeal-8866","appeal_url_link_text":"Appeal"}}]}}`)
		cause := &antigravity.HTTPStatusError{
			StatusCodeValue: http.StatusForbidden,
			Message:         "request failed with status 403",
			Body:            tosBody,
		}
		got := prepareAntigravityProjectIDError(cause)
		if !got.IsTerminalTOSViolation() || got.validationRequired || !got.IsCredentialScoped() || !got.IsRequestStop() || got.ErrorCode() != "tos_violation" {
			t.Fatalf("403 TOS_VIOLATION = (tos=%v val=%v cred=%v stop=%v code=%q), want (true, false, true, true, tos_violation)",
				got.IsTerminalTOSViolation(), got.validationRequired, got.IsCredentialScoped(), got.IsRequestStop(), got.ErrorCode())
		}
	})
}

func TestIssue8866PrepareRequestAuthPreservesDiscoveryClassifications(t *testing.T) {
	cases := []struct {
		name         string
		statusCode   int
		body         string
		wantCode     string
		wantTermAuth bool
		wantStop     bool
		wantDelay    time.Duration
	}{
		{
			name:       "403_VALIDATION_REQUIRED",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantCode:   "validation_required",
			wantStop:   true,
		},
		{
			name:         "401_BILLING_DISABLED",
			statusCode:   http.StatusUnauthorized,
			body:         `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`,
			wantCode:     "",
			wantTermAuth: true,
			wantStop:     true,
		},
		{
			name:       "503_RetryInfo",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"28s"}]}}`,
			wantDelay:  28 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := NewAntigravityExecutor(&config.Config{})
			ctx := cliproxyexecutor.WithUpstreamAttemptTracker(
				context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    req,
					}, nil
				})),
			)

			_, errPrepare := exec.PrepareRequestAuth(ctx, &cliproxyauth.Auth{
				ID:       "prep-issue8866-" + tc.name,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "tok-issue8866-" + tc.name,
					"expired":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
			if errPrepare == nil {
				t.Fatalf("PrepareRequestAuth() = nil, want status %d error", tc.statusCode)
			}
			sErr, ok := errors.AsType[statusErr](errPrepare)
			if !ok {
				t.Fatalf("errPrepare = %T (%v), want statusErr", errPrepare, errPrepare)
			}
			if sErr.StatusCode() != tc.statusCode {
				t.Fatalf("StatusCode() = %d, want %d", sErr.StatusCode(), tc.statusCode)
			}
			if !cliproxyexecutor.UpstreamAttempted(ctx) {
				t.Fatal("UpstreamAttempted(ctx) = false, want true")
			}
			if sErr.ErrorCode() != tc.wantCode {
				t.Fatalf("ErrorCode() = %q, want %q", sErr.ErrorCode(), tc.wantCode)
			}
			if sErr.IsTerminalUnauthorized() != tc.wantTermAuth {
				t.Fatalf("IsTerminalUnauthorized() = %v, want %v", sErr.IsTerminalUnauthorized(), tc.wantTermAuth)
			}
			if sErr.IsRequestStop() != tc.wantStop {
				t.Fatalf("IsRequestStop() = %v, want %v", sErr.IsRequestStop(), tc.wantStop)
			}
			if tc.wantDelay > 0 {
				if sErr.RetryAfter() == nil || *sErr.RetryAfter() != tc.wantDelay {
					t.Fatalf("RetryAfter() = %v, want %v", sErr.RetryAfter(), tc.wantDelay)
				}
			}
		})
	}
}
