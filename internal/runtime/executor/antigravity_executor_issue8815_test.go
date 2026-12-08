package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type issue8815WarnLogHook struct {
	mu      sync.Mutex
	entries []issue8815LogEntry
}

type issue8815LogEntry struct {
	message string
	reason  string
	authID  string
}

func (h *issue8815WarnLogHook) Levels() []log.Level {
	return []log.Level{log.WarnLevel}
}

func (h *issue8815WarnLogHook) Fire(entry *log.Entry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason, _ := entry.Data["reason"].(string)
	authID, _ := entry.Data["auth_id"].(string)
	h.entries = append(h.entries, issue8815LogEntry{
		message: entry.Message,
		reason:  reason,
		authID:  authID,
	})
	return nil
}

func (h *issue8815WarnLogHook) matchingShadowTOS(authID string) []issue8815LogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []issue8815LogEntry
	for _, e := range h.entries {
		if e.authID == authID && strings.Contains(e.message, "dark-launch fetchQuotaStatus shadow probe observed 403 TOS_VIOLATION") {
			out = append(out, e)
		}
	}
	return out
}

func attachIssue8815WarnHook(t *testing.T) *issue8815WarnLogHook {
	t.Helper()
	hook := &issue8815WarnLogHook{}
	logger := log.StandardLogger()
	origHooks := logger.ReplaceHooks(make(log.LevelHooks))
	nextHooks := make(log.LevelHooks, len(origHooks)+len(hook.Levels()))
	for level, existing := range origHooks {
		nextHooks[level] = append([]log.Hook(nil), existing...)
	}
	for _, level := range hook.Levels() {
		nextHooks[level] = append(nextHooks[level], hook)
	}
	logger.ReplaceHooks(nextHooks)
	t.Cleanup(func() {
		logger.ReplaceHooks(origHooks)
	})
	return hook
}

func makeIssue8815Auth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":  "broad-tok-" + id,
			"refresh_token": "refresh-tok-" + id,
			"expired":       time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			"project_id":    "proj-" + id,
		},
	}
}

func TestIssue8815AICodeCreditsProbeStatusAwareTOS(t *testing.T) {
	const (
		wrapped403TOS                = `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/issue8815","appeal_url_link_text":"Submit Appeal"}}]}}}`
		omittedCode403ContactSupport = `{"error":{"message":"Terms violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION_CONTACT_SUPPORT","metadata":{"appeal_url":"https://support.google.com/appeal/tos","appeal_url_link_text":"Contact Support"}}]}}`
		flat403TOS                   = `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/issue8815-flat","appeal_url_link_text":"Submit Appeal"}}]}`
		flatInBand403TOS             = `{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}`
		omittedStatusInBand403TOS    = `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION_CONTACT_SUPPORT"}]}}`
		untyped403TOS                = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}`
		typed500TOS                  = `{"error":{"code":500,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	)

	t.Run("updateAntigravityCreditsBalanceViaAICode", func(t *testing.T) {
		cases := []struct {
			name       string
			httpStatus int
			body       string
			wantPause  bool
		}{
			{name: "http403_response_error_wrapped", httpStatus: http.StatusForbidden, body: wrapped403TOS, wantPause: true},
			{name: "http403_omitted_code_status_contact_support", httpStatus: http.StatusForbidden, body: omittedCode403ContactSupport, wantPause: true},
			{name: "http403_flat_top_level_details", httpStatus: http.StatusForbidden, body: flat403TOS, wantPause: true},
			{name: "http200_inband_response_error_403", httpStatus: http.StatusOK, body: wrapped403TOS, wantPause: true},
			{name: "http200_inband_flat_403", httpStatus: http.StatusOK, body: flatInBand403TOS, wantPause: true},
			{name: "http403_untyped_legacy_details_ignored", httpStatus: http.StatusForbidden, body: untyped403TOS, wantPause: false},
			{name: "http500_non403_typed_tos_ignored", httpStatus: http.StatusInternalServerError, body: typed500TOS, wantPause: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				resetAntigravityCreditsRetryState()
				t.Cleanup(func() {
					resetAntigravityAICodeCaches()
					resetAntigravityCreditsRetryState()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
						TOSPauseWindow:     "1h",
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := makeIssue8815Auth("aicode-update-" + tc.name)
				setAICodeCachedToken(antigravityAICodeCacheKey(auth), "aicode-cached-tok", antigravityNow().Add(time.Hour))

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus" {
						t.Fatalf("unexpected URL: %s", req.URL.String())
					}
					return &http.Response{
						StatusCode: tc.httpStatus,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				done := exec.updateAntigravityCreditsBalanceViaAICode(
					ctx,
					auth,
					cliproxyauth.AntigravityModelSelection{},
					false,
					func() bool { return true },
					func(fn func()) { fn() },
					func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
						t.Fatal("TOS refusal must not publish credits")
					},
				)
				if !done {
					t.Fatal("updateAntigravityCreditsBalanceViaAICode() = false, want true")
				}
				if gotPause := antigravityInTOSPause(cfg, auth); gotPause != tc.wantPause {
					t.Fatalf("antigravityInTOSPause() = %v, want %v", gotPause, tc.wantPause)
				}
			})
		}
	})

	t.Run("shadowProbeAntigravityCreditsViaAICode", func(t *testing.T) {
		cases := []struct {
			name       string
			httpStatus int
			body       string
			wantWarn   bool
			wantReason string
		}{
			{name: "http403_response_error_wrapped", httpStatus: http.StatusForbidden, body: wrapped403TOS, wantWarn: true, wantReason: "TOS_VIOLATION"},
			{name: "http403_omitted_code_status_contact_support", httpStatus: http.StatusForbidden, body: omittedCode403ContactSupport, wantWarn: true, wantReason: "TOS_VIOLATION_CONTACT_SUPPORT"},
			{name: "http403_flat_top_level_details", httpStatus: http.StatusForbidden, body: flat403TOS, wantWarn: true, wantReason: "TOS_VIOLATION"},
			{name: "http200_inband_response_error_403", httpStatus: http.StatusOK, body: wrapped403TOS, wantWarn: true, wantReason: "TOS_VIOLATION"},
			{name: "http200_inband_flat_403", httpStatus: http.StatusOK, body: flatInBand403TOS, wantWarn: true, wantReason: "TOS_VIOLATION"},
			{name: "http403_untyped_legacy_details_ignored", httpStatus: http.StatusForbidden, body: untyped403TOS, wantWarn: false},
			{name: "http500_non403_typed_tos_ignored", httpStatus: http.StatusInternalServerError, body: typed500TOS, wantWarn: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				resetAntigravityCreditsRetryState()
				t.Cleanup(func() {
					resetAntigravityAICodeCaches()
					resetAntigravityCreditsRetryState()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				hook := attachIssue8815WarnHook(t)
				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
						TOSPauseWindow:     "1h",
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := makeIssue8815Auth("aicode-shadow-" + tc.name)
				setAICodeCachedToken(antigravityAICodeCacheKey(auth), "aicode-cached-tok", antigravityNow().Add(time.Hour))

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus" {
						t.Fatalf("unexpected URL: %s", req.URL.String())
					}
					return &http.Response{
						StatusCode: tc.httpStatus,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				res := exec.shadowProbeAntigravityCreditsViaAICode(ctx, auth, cliproxyauth.AntigravityModelSelection{}, false, func(fn func()) { fn() })
				if res.err == nil {
					t.Fatal("shadowProbeAntigravityCreditsViaAICode() err = nil, want non-nil error")
				}
				if antigravityInTOSPause(cfg, auth) {
					t.Fatal("read-only shadow probe must never arm production TOS pause")
				}
				matches := hook.matchingShadowTOS(auth.ID)
				if tc.wantWarn {
					if len(matches) != 1 {
						t.Fatalf("shadow TOS warning count = %d, want 1", len(matches))
					}
					if matches[0].reason != tc.wantReason {
						t.Fatalf("shadow TOS warning reason = %q, want %q", matches[0].reason, tc.wantReason)
					}
				} else if len(matches) != 0 {
					t.Fatalf("shadow TOS warning count = %d, want 0", len(matches))
				}
			})
		}
	})

	t.Run("loadCodeAssist_inband_403_TOS", func(t *testing.T) {
		cases := []struct {
			name      string
			body      string
			wantPause bool
		}{
			{name: "inband_response_error_403", body: wrapped403TOS, wantPause: true},
			{name: "inband_omitted_status_403_contact_support", body: omittedStatusInBand403TOS, wantPause: true},
			{name: "inband_flat_403", body: flatInBand403TOS, wantPause: true},
			{name: "inband_untyped_403_ignored", body: untyped403TOS, wantPause: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				resetAntigravityCreditsRetryState()
				t.Cleanup(func() {
					resetAntigravityAICodeCaches()
					resetAntigravityCreditsRetryState()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				cfg := &config.Config{
					QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
						TOSPauseWindow:     "1h",
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := makeIssue8815Auth("loadcodeassist-" + tc.name)

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/v1internal:loadCodeAssist") {
						t.Fatalf("unexpected URL: %s", req.URL.String())
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				if shadowLaunch := exec.updateAntigravityCreditsBalanceForTaskWithShadow(ctx, auth, "broad-tok", nil); shadowLaunch != nil {
					t.Fatal("in-band RPC error must not return a shadowLaunch callback")
				}
				if gotPause := antigravityInTOSPause(cfg, auth); gotPause != tc.wantPause {
					t.Fatalf("antigravityInTOSPause() = %v, want %v", gotPause, tc.wantPause)
				}
			})
		}
	})
}

func TestIssue8815FlatDetails429ModelCapacityExhausted(t *testing.T) {
	flatUntypedCapacity := []byte(`{"code":429,"details":[{"reason":"MODEL_CAPACITY_EXHAUSTED"}]}`)
	flatTypedCapacity := []byte(`{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}`)
	arrayWrappedFlatCapacity := []byte(`[{"code":429,"details":[{"reason":"MODEL_CAPACITY_EXHAUSTED"}]}]`)
	flatMixedRateLimitAndCapacity := []byte(`{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}`)
	truncatedFlatMixedQuotaAndCapacity := []byte(`{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"reason":"MODEL_CAPACITY_EXHAUSTED"`)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "flat_untyped", body: flatUntypedCapacity},
		{name: "flat_typed", body: flatTypedCapacity},
		{name: "array_wrapped_flat", body: arrayWrappedFlatCapacity},
	} {
		t.Run("hasAntigravityModelCapacityExhausted/"+tc.name, func(t *testing.T) {
			if !hasAntigravityModelCapacityExhausted(tc.body) {
				t.Fatalf("hasAntigravityModelCapacityExhausted(%s) = false, want true", tc.body)
			}
		})
	}

	exec := NewAntigravityExecutor(&config.Config{})
	auth := makeIssue8815Auth("flat-429-continuation")

	t.Run("continuation_allows_flat_model_capacity_exhausted", func(t *testing.T) {
		for _, body := range [][]byte{flatUntypedCapacity, flatTypedCapacity, arrayWrappedFlatCapacity} {
			if okRetry, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, body); !okRetry {
				t.Fatalf("shouldAntigravityContinuationLegRetry(429, %s) = false, want true", body)
			}
			if antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, body) {
				t.Fatalf("antigravityContinuationReadErrorRetryBlocked(429, %s) = true, want false", body)
			}
		}
	})

	t.Run("continuation_blocks_mixed_flat_non_capacity_and_capacity", func(t *testing.T) {
		for _, body := range [][]byte{flatMixedRateLimitAndCapacity, truncatedFlatMixedQuotaAndCapacity} {
			if okRetry, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, body); okRetry {
				t.Fatalf("shouldAntigravityContinuationLegRetry(429, %s) = true, want false", body)
			}
			if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, body) {
				t.Fatalf("antigravityContinuationReadErrorRetryBlocked(429, %s) = false, want true", body)
			}
		}
	})

	t.Run("non_errorinfo_typed_flat_detail_is_rejected", func(t *testing.T) {
		otherDetail := []byte(`{"code":429,"details":[{"@type":"type.googleapis.com/example.OtherDetail","reason":"MODEL_CAPACITY_EXHAUSTED"}]}`)
		if hasAntigravityModelCapacityExhausted(otherDetail) {
			t.Fatalf("hasAntigravityModelCapacityExhausted(%s) = true, want false", otherDetail)
		}
		if okRetry, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, otherDetail); okRetry {
			t.Fatalf("shouldAntigravityContinuationLegRetry(429, %s) = true, want false", otherDetail)
		}
		if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, otherDetail) {
			t.Fatalf("antigravityContinuationReadErrorRetryBlocked(429, %s) = false, want true", otherDetail)
		}
	})
}
