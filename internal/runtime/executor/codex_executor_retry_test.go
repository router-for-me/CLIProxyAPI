package executor

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexQuotaErrorCredentialScope(t *testing.T) {
	quota := `{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":3600}`
	for _, test := range []struct {
		name string
		path string
		body string
		want bool
	}{
		{name: "http usage limit", path: "http", body: `{"error":` + quota + `}`, want: true},
		{name: "http top-level usage limit", path: "http", body: quota, want: true},
		{name: "http usage limit without reset", path: "http", body: `{"error":{"type":"usage_limit_reached"}}`, want: true},
		{name: "sse error", path: "terminal", body: `{"type":"error","error":` + quota + `}`, want: true},
		{name: "sse response failed", path: "terminal", body: `{"type":"response.failed","response":{"error":` + quota + `}}`, want: true},
		{name: "websocket error", path: "websocket", body: `{"type":"error","status":429,"error":` + quota + `}`, want: true},
		{name: "websocket body error", path: "websocket", body: `{"type":"error","status":429,"body":{"error":` + quota + `}}`, want: true},
		{name: "model capacity", path: "http", body: `{"error":{"message":"Selected model is at capacity. Please try a different model."}}`},
		{name: "transient rate limit", path: "http", body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`},
		{name: "websocket connection limit", path: "websocket", body: `{"type":"error","status":429,"error":{"code":"websocket_connection_limit_reached"}}`},
		{name: "generic provider error", path: "generic", body: `{"error":` + quota + `}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			switch test.path {
			case "http":
				err = newCodexStatusErr(http.StatusTooManyRequests, []byte(test.body))
			case "terminal":
				terminalErr, _, ok := codexTerminalStreamErr([]byte(test.body))
				if !ok {
					t.Fatal("terminal error was not recognized")
				}
				err = terminalErr
			case "websocket":
				var ok bool
				err, ok = parseCodexWebsocketError([]byte(test.body))
				if !ok {
					t.Fatal("websocket error was not recognized")
				}
			default:
				err = statusErr{code: http.StatusTooManyRequests, msg: test.body}
			}
			var scoped interface{ IsCredentialScoped() bool }
			got := errors.As(err, &scoped) && scoped.IsCredentialScoped()
			if got != test.want {
				t.Errorf("credential scope = %t, want %t; actual error type %T", got, test.want, err)
			}
			failure := auth.UsageFailureFromError("codex", err, nil)
			if failure.CredentialScope != test.want {
				t.Errorf("reported credential scope = %t, want %t", failure.CredentialScope, test.want)
			}
			if test.want && strings.Contains(test.body, "resets_in_seconds") {
				if failure.RetryAfter == nil || *failure.RetryAfter != time.Hour {
					t.Errorf("reported retry = %v, want 1h", failure.RetryAfter)
				}
				var retry interface{ RetryAfter() *time.Duration }
				if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != time.Hour {
					t.Errorf("real Codex quota error must preserve its one-hour reset: %v", err)
				}
			}
		})
	}
}

func TestCodexQuotaErrorModelLevelCooling(t *testing.T) {
	quota := `{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":3600}`
	for _, test := range []struct {
		name string
		path string
		body string
	}{
		{name: "http usage limit", path: "http", body: `{"error":` + quota + `}`},
		{name: "http top-level usage limit", path: "http", body: quota},
		{name: "http usage limit without reset", path: "http", body: `{"error":{"type":"usage_limit_reached"}}`},
		{name: "sse error", path: "terminal", body: `{"type":"error","error":` + quota + `}`},
		{name: "sse response failed", path: "terminal", body: `{"type":"response.failed","response":{"error":` + quota + `}}`},
		{name: "websocket error", path: "websocket", body: `{"type":"error","status":429,"error":` + quota + `}`},
		{name: "websocket body error", path: "websocket", body: `{"type":"error","status":429,"body":{"error":` + quota + `}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			switch test.path {
			case "http":
				err = newCodexStatusErrWithCooling(http.StatusTooManyRequests, []byte(test.body), true)
			case "terminal":
				terminalErr, _, ok := codexTerminalStreamErrWithCooling([]byte(test.body), true)
				if !ok {
					t.Fatal("terminal error was not recognized")
				}
				err = terminalErr
			case "websocket":
				var ok bool
				err, ok = parseCodexWebsocketErrorWithCooling([]byte(test.body), true)
				if !ok {
					t.Fatal("websocket error was not recognized")
				}
			}
			var scoped interface{ IsCredentialScoped() bool }
			if errors.As(err, &scoped) && scoped.IsCredentialScoped() {
				t.Errorf("expected credential scope = false for model-level cooling, got true; err = %v", err)
			}
			if strings.Contains(test.body, "resets_in_seconds") {
				var retry interface{ RetryAfter() *time.Duration }
				if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != time.Hour {
					t.Errorf("model-level quota error must still preserve its retry reset: %v", err)
				}
			}
		})
	}
}

func TestParseCodexRetryAfterQuotaLayouts(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, layout := range []string{"nested", "top-level"} {
		for _, test := range []struct {
			name string
			body string
			want time.Duration
		}{
			{name: "relative reset", body: `{"type":"usage_limit_reached","resets_in_seconds":3600}`, want: time.Hour},
			{name: "absolute reset wins", body: `{"type":"usage_limit_reached","resets_at":1700000300,"resets_in_seconds":1}`, want: 5 * time.Minute},
			{name: "expired absolute reset falls back", body: `{"type":"usage_limit_reached","resets_at":1699999940,"resets_in_seconds":77}`, want: 77 * time.Second},
			{name: "relative reset within cap unaffected", body: `{"type":"usage_limit_reached","resets_in_seconds":21600}`, want: 6 * time.Hour},
			{name: "relative reset above cap is capped", body: `{"type":"usage_limit_reached","resets_in_seconds":21601}`, want: 6 * time.Hour},
			{name: "long secondary window reset is capped", body: `{"type":"usage_limit_reached","resets_in_seconds":244741}`, want: 6 * time.Hour},
			{name: "absolute reset above cap is capped", body: `{"type":"usage_limit_reached","resets_at":1700100000}`, want: 6 * time.Hour},
			{name: "absolute reset overflow is capped", body: `{"type":"usage_limit_reached","resets_at":9223372036854775807}`, want: 6 * time.Hour},
			{name: "subscription sharing reset above six hours is unchanged", body: `{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":25200}`, want: 7 * time.Hour},
			{name: "relative reset overflow is capped", body: `{"type":"usage_limit_reached","resets_in_seconds":9223372036854775807}`, want: 6 * time.Hour},
			{name: "code-only relative reset above cap is capped", body: `{"code":"usage_limit_reached","resets_in_seconds":244741}`, want: 6 * time.Hour},
			{name: "code-only absolute reset above cap is capped", body: `{"code":"usage_limit_reached","resets_at":1700100000}`, want: 6 * time.Hour},
			{name: "type matching agrees with quota classification", body: `{"type":" USAGE_LIMIT_REACHED ","resets_in_seconds":30}`, want: 30 * time.Second},
			{name: "missing reset", body: `{"type":"usage_limit_reached"}`},
			{name: "expired reset", body: `{"type":"usage_limit_reached","resets_at":1699999940}`},
			{name: "nonpositive reset", body: `{"type":"usage_limit_reached","resets_at":0,"resets_in_seconds":-1}`},
			{name: "transient limit", body: `{"type":"rate_limit_error","resets_in_seconds":30}`},
		} {
			t.Run(layout+"/"+test.name, func(t *testing.T) {
				body := []byte(test.body)
				if layout == "nested" {
					body = []byte(`{"error":` + test.body + `}`)
				}
				got := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
				if test.want == 0 {
					if got != nil {
						t.Fatalf("retryAfter = %v, want nil", *got)
					}
					return
				}
				if got == nil || *got != test.want {
					t.Fatalf("retryAfter = %v, want %v", got, test.want)
				}
			})
		}
	}
}

func TestParseCodexRetryAfter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("resets_in_seconds", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":123}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 123*time.Second {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 123*time.Second)
		}
	})

	t.Run("prefers resets_at", func(t *testing.T) {
		resetAt := now.Add(5 * time.Minute).Unix()
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":` + itoa(resetAt) + `,"resets_in_seconds":1}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 5*time.Minute {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 5*time.Minute)
		}
	})

	t.Run("fallback when resets_at is past", func(t *testing.T) {
		resetAt := now.Add(-1 * time.Minute).Unix()
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":` + itoa(resetAt) + `,"resets_in_seconds":77}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 77*time.Second {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 77*time.Second)
		}
	})

	t.Run("non-429 status code", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":30}}`)
		if got := parseCodexRetryAfter(http.StatusBadRequest, body, now); got != nil {
			t.Fatalf("expected nil for non-429, got %v", *got)
		}
	})

	t.Run("non usage_limit_reached error type", func(t *testing.T) {
		body := []byte(`{"error":{"type":"server_error","resets_in_seconds":30}}`)
		if got := parseCodexRetryAfter(http.StatusTooManyRequests, body, now); got != nil {
			t.Fatalf("expected nil for non-usage_limit_reached, got %v", *got)
		}
	})
}

func TestNewCodexStatusErrTreatsCapacityAsRetryableRateLimit(t *testing.T) {
	body := []byte(`{"error":{"message":"Selected model is at capacity. Please try a different model."}}`)

	err := newCodexStatusErr(http.StatusBadRequest, body)

	if got := err.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want %d", got, http.StatusTooManyRequests)
	}
	if err.RetryAfter() != nil {
		t.Fatalf("expected nil explicit retryAfter for capacity fallback, got %v", *err.RetryAfter())
	}
}

func TestNewCodexStatusErrTreatsUsageLimitAsRetryableRateLimit(t *testing.T) {
	body := []byte(`{"error":{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":120}}`)

	err := newCodexStatusErr(http.StatusBadRequest, body)

	if got := err.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want %d", got, http.StatusTooManyRequests)
	}
	retryAfter := err.RetryAfter()
	if retryAfter == nil {
		t.Fatalf("expected retryAfter from usage_limit_reached, got nil")
	}
	if *retryAfter != 120*time.Second {
		t.Fatalf("retryAfter = %v, want %v", *retryAfter, 120*time.Second)
	}
}

func TestIsCodexUsageLimitError(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		want bool
	}{
		{
			name: "nested usage_limit_reached",
			body: []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":30}}`),
			want: true,
		},
		{
			name: "top-level usage_limit_reached",
			body: []byte(`{"type":"usage_limit_reached"}`),
			want: true,
		},
		{
			name: "transient rate limit is excluded",
			body: []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`),
			want: false,
		},
		{
			name: "empty body",
			body: nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCodexUsageLimitError(tc.body); got != tc.want {
				t.Fatalf("isCodexUsageLimitError = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewCodexStatusErrClassifiesKnownCodexFailures(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       []byte
		wantStatus int
		wantType   string
		wantCode   string
	}{
		{
			name:       "context length status",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       []byte(`{"error":{"message":"context length exceeded","type":"invalid_request_error","code":"context_length_exceeded"}}`),
			wantStatus: http.StatusRequestEntityTooLarge,
			wantType:   "invalid_request_error",
			wantCode:   "context_too_large",
		},
		{
			name:       "thinking signature",
			statusCode: http.StatusBadRequest,
			body:       []byte(`{"error":{"message":"Invalid signature in thinking block","type":"invalid_request_error","code":"invalid_request_error"}}`),
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "thinking_signature_invalid",
		},
		{
			name:       "previous response missing",
			statusCode: http.StatusBadRequest,
			body:       []byte(`{"error":{"message":"No response found for previous_response_id resp_123","type":"invalid_request_error","code":"previous_response_not_found"}}`),
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "previous_response_not_found",
		},
		{
			name:       "auth unavailable",
			statusCode: http.StatusUnauthorized,
			body:       []byte(`{"error":{"message":"invalid or expired token","type":"authentication_error","code":"invalid_api_key"}}`),
			wantStatus: http.StatusUnauthorized,
			wantType:   "authentication_error",
			wantCode:   "auth_unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := newCodexStatusErr(tc.statusCode, tc.body)

			if got := err.StatusCode(); got != tc.wantStatus {
				t.Fatalf("status code = %d, want %d", got, tc.wantStatus)
			}
			assertCodexErrorCode(t, err.Error(), tc.wantType, tc.wantCode)
		})
	}
}

func TestNewCodexStatusErrPreservesUnclassifiedErrors(t *testing.T) {
	body := []byte(`{"error":{"message":"documentation mentions too many tokens, but this is a billing configuration failure","type":"server_error","code":"billing_config_error"}}`)

	err := newCodexStatusErr(http.StatusBadGateway, body)

	if got := err.StatusCode(); got != http.StatusBadGateway {
		t.Fatalf("status code = %d, want %d", got, http.StatusBadGateway)
	}
	if got := err.Error(); got != string(body) {
		t.Fatalf("error body = %s, want original %s", got, string(body))
	}
}

func assertCodexErrorCode(t *testing.T, raw string, wantType string, wantCode string) {
	t.Helper()

	var payload struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("error body is not valid JSON: %v; body=%s", err, raw)
	}
	if payload.Error.Type != wantType {
		t.Fatalf("error.type = %q, want %q; body=%s", payload.Error.Type, wantType, raw)
	}
	if payload.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q; body=%s", payload.Error.Code, wantCode, raw)
	}
}

func TestCodexBillingQuotaErrorClassificationAndCredentialScope(t *testing.T) {
	const billingErrObj = `{"type":"insufficient_quota","code":"credit_balance_exhausted","message":"Your credit balance is too low to access the API.","param":null}`
	const codeOnlyErrObj = `{"type":"billing_error","code":"credit_balance_exhausted","message":"Credit balance exhausted."}`
	const quotaCodeObj = `{"code":"insufficient_quota","message":"You exceeded your current quota."}`

	for _, modelLevelCooling := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{name: "http_429_insufficient_quota", path: "http", body: `{"error":` + billingErrObj + `}`},
			{name: "http_200_terminal_error", path: "terminal", body: `{"type":"error","sequence_number":2,"error":` + billingErrObj + `}`},
			{name: "http_200_terminal_code_only", path: "terminal", body: `{"type":"error","sequence_number":2,"error":` + codeOnlyErrObj + `}`},
			{name: "http_200_terminal_quota_code", path: "terminal", body: `{"type":"error","sequence_number":2,"error":` + quotaCodeObj + `}`},
			{name: "http_200_response_failed", path: "terminal", body: `{"type":"response.failed","sequence_number":2,"response":{"error":` + billingErrObj + `}}`},
			{name: "websocket_status_429_error", path: "websocket", body: `{"type":"error","status":429,"error":` + billingErrObj + `}`},
			{name: "websocket_status_402_error", path: "websocket", body: `{"type":"error","status":402,"error":` + billingErrObj + `}`},
			{name: "websocket_body_error", path: "websocket", body: `{"type":"error","status":429,"body":{"error":` + billingErrObj + `}}`},
		} {
			t.Run(tc.name+"/model_level_cooling="+strconv.FormatBool(modelLevelCooling), func(t *testing.T) {
				var err error
				switch tc.path {
				case "http":
					err = newCodexStatusErrWithCooling(http.StatusTooManyRequests, []byte(tc.body), modelLevelCooling)
				case "terminal":
					terminalErr, _, ok := codexTerminalFailureErrWithCooling([]byte(tc.body), modelLevelCooling)
					if !ok {
						t.Fatal("terminal billing quota error was not recognized")
					}
					err = terminalErr
				case "websocket":
					var ok bool
					err, ok = parseCodexWebsocketErrorWithCooling([]byte(tc.body), modelLevelCooling)
					if !ok {
						t.Fatal("websocket billing quota error was not recognized")
					}
				}
				var status interface{ StatusCode() int }
				if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("status code = %v, want 429; err=%v", err, err)
				}
				var scoped interface{ IsCredentialScoped() bool }
				if !errors.As(err, &scoped) || !scoped.IsCredentialScoped() {
					t.Fatalf("billing quota error must always be credential scoped (modelLevelCooling=%t); err=%T %v", modelLevelCooling, err, err)
				}
				var transient interface{ IsTransientRateLimit() bool }
				if errors.As(err, &transient) && transient.IsTransientRateLimit() {
					t.Fatalf("billing quota error must not be classified as transient rate limit: %v", err)
				}
			})
		}
	}

	negative := []string{
		`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Rate limit reached"}}`,
		`{"error":{"type":"invalid_request_error","code":"invalid_value","message":"Your credit balance is too low to access the API."}}`,
		`{"error":{"type":"authentication_error","code":"invalid_api_key","message":"Incorrect API key"}}`,
		`{"error":{"type":"usage_limit_reached","message":"You have hit your usage limit"}}`,
	}
	for _, body := range negative {
		if isCodexBillingQuotaError([]byte(body)) {
			t.Fatalf("isCodexBillingQuotaError unexpectedly matched %s", body)
		}
	}
}

func TestCodexSubscriptionSharingUsageLimitErrorClassificationAndCredentialScope(t *testing.T) {
	const (
		prodErrObj   = `{"message":"The ChatGPT user has reached their Subscription Sharing usage limit. Ask the user to try again after their usage limit resets or use an API key instead.","type":"invalid_request_error","param":null,"code":"subscription_sharing_usage_limit_exceeded"}`
		resetErrObj  = `{"message":"The ChatGPT user has reached their Subscription Sharing usage limit.","type":"invalid_request_error","param":null,"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":3600}`
		prodSSEEvent = `{"type":"error","error":` + prodErrObj + `,"sequence_number":3}`
	)

	for _, modelLevelCooling := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			path           string
			statusCode     int
			body           string
			wantRetryAfter time.Duration
		}{
			{name: "http_400_exact_error", path: "http", statusCode: http.StatusBadRequest, body: `{"error":` + prodErrObj + `}`},
			{name: "http_429_with_reset", path: "http", statusCode: http.StatusTooManyRequests, body: `{"error":` + resetErrObj + `}`, wantRetryAfter: time.Hour},
			{name: "http_top_level_with_reset", path: "http", statusCode: http.StatusBadRequest, body: resetErrObj, wantRetryAfter: time.Hour},
			{name: "sse_error_exact_production", path: "terminal", body: prodSSEEvent},
			{name: "sse_error_with_reset", path: "terminal", body: `{"type":"error","error":` + resetErrObj + `,"sequence_number":3}`, wantRetryAfter: time.Hour},
			{name: "sse_top_level_error_with_reset", path: "terminal", body: `{"type":"error","code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":3600}`, wantRetryAfter: time.Hour},
			{name: "sse_response_failed", path: "terminal", body: `{"type":"response.failed","sequence_number":3,"response":{"error":` + prodErrObj + `}}`},
			{name: "websocket_status_400_error", path: "websocket", body: `{"type":"error","status":400,"error":` + prodErrObj + `}`},
			{name: "websocket_status_429_with_reset", path: "websocket", body: `{"type":"error","status":429,"error":` + resetErrObj + `}`, wantRetryAfter: time.Hour},
			{name: "websocket_top_level_status_400_with_reset", path: "websocket", body: `{"type":"error","status":400,"code":"subscription_sharing_usage_limit_exceeded","resets_in_seconds":3600}`, wantRetryAfter: time.Hour},
			{name: "websocket_headers_inferred_status", path: "websocket", body: `{"type":"error","headers":{"retry-after":"120"},"error":` + prodErrObj + `}`, wantRetryAfter: 120 * time.Second},
			{name: "websocket_body_error_with_reset", path: "websocket", body: `{"type":"error","status":400,"body":{"error":` + resetErrObj + `}}`, wantRetryAfter: time.Hour},
		} {
			t.Run(tc.name+"/model_level_cooling="+strconv.FormatBool(modelLevelCooling), func(t *testing.T) {
				var err error
				switch tc.path {
				case "http":
					err = newCodexStatusErrWithCooling(tc.statusCode, []byte(tc.body), modelLevelCooling)
				case "terminal":
					terminalErr, _, ok := codexTerminalFailureErrWithCooling([]byte(tc.body), modelLevelCooling)
					if !ok {
						t.Fatal("terminal subscription sharing usage limit error was not recognized")
					}
					err = terminalErr
				case "websocket":
					var ok bool
					err, ok = parseCodexWebsocketErrorWithCooling([]byte(tc.body), modelLevelCooling)
					if !ok {
						t.Fatal("websocket subscription sharing usage limit error was not recognized")
					}
				}
				var status interface{ StatusCode() int }
				if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("status code = %v, want 429; err=%v", err, err)
				}
				var scoped interface{ IsCredentialScoped() bool }
				if !errors.As(err, &scoped) || !scoped.IsCredentialScoped() {
					t.Fatalf("subscription sharing usage limit must always be credential scoped (modelLevelCooling=%t); err=%T %v", modelLevelCooling, err, err)
				}
				var transient interface{ IsTransientRateLimit() bool }
				if errors.As(err, &transient) && transient.IsTransientRateLimit() {
					t.Fatalf("subscription sharing usage limit must not be classified as transient rate limit: %v", err)
				}
				var retry interface{ RetryAfter() *time.Duration }
				if tc.wantRetryAfter > 0 {
					if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != tc.wantRetryAfter {
						t.Fatalf("retryAfter = %v, want %v; err=%v", retry, tc.wantRetryAfter, err)
					}
				} else if errors.As(err, &retry) && retry.RetryAfter() != nil {
					t.Fatalf("retryAfter = %v, want nil; err=%v", *retry.RetryAfter(), err)
				}
			})
		}
	}

	t.Run("terminal_failure_status_maps_to_429", func(t *testing.T) {
		body := []byte(`{"error":` + prodErrObj + `}`)
		if got := codexTerminalFailureStatus(body); got != http.StatusTooManyRequests {
			t.Fatalf("codexTerminalFailureStatus = %d, want 429", got)
		}
	})

	t.Run("parse_retry_after_honors_resets_at_and_resets_in_seconds", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		for _, tc := range []struct {
			name string
			body string
			want time.Duration
		}{
			{
				name: "prefers_resets_at",
				body: `{"error":{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded","resets_at":1700000300,"resets_in_seconds":1}}`,
				want: 5 * time.Minute,
			},
			{
				name: "falls_back_to_resets_in_seconds_when_resets_at_past",
				body: `{"error":{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded","resets_at":1699999940,"resets_in_seconds":77}}`,
				want: 77 * time.Second,
			},
			{
				name: "case_insensitive_top_level",
				body: `{"type":"invalid_request_error","code":" SUBSCRIPTION_SHARING_USAGE_LIMIT_EXCEEDED ","resets_in_seconds":45}`,
				want: 45 * time.Second,
			},
			{
				name: "ordinary_invalid_request_error_is_ignored",
				body: `{"error":{"type":"invalid_request_error","code":"invalid_value","resets_in_seconds":45}}`,
				want: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := parseCodexRetryAfter(http.StatusTooManyRequests, []byte(tc.body), now)
				if tc.want == 0 {
					if got != nil {
						t.Fatalf("parseCodexRetryAfter = %v, want nil", *got)
					}
					return
				}
				if got == nil || *got != tc.want {
					t.Fatalf("parseCodexRetryAfter = %v, want %v", got, tc.want)
				}
			})
		}
	})

	t.Run("top_level_terminal_and_ws_preserve_resets_at", func(t *testing.T) {
		futureReset := time.Now().Add(10 * time.Minute).Unix()
		sseFrame := []byte(`{"type":"error","code":"subscription_sharing_usage_limit_exceeded","resets_at":` + itoa(futureReset) + `,"resets_in_seconds":1}`)
		terminalErr, _, ok := codexTerminalFailureErrWithCooling(sseFrame, true)
		if !ok {
			t.Fatal("expected top-level SSE error to be handled")
		}
		if terminalErr.StatusCode() != http.StatusTooManyRequests || !terminalErr.IsCredentialScoped() {
			t.Fatalf("terminalErr = (status=%d, cred=%v), want (429, true)", terminalErr.StatusCode(), terminalErr.IsCredentialScoped())
		}
		if retry := terminalErr.RetryAfter(); retry == nil || *retry < 9*time.Minute || *retry > 11*time.Minute {
			t.Fatalf("terminalErr.RetryAfter() = %v, want ~10m from resets_at", retry)
		}

		wsFrame := []byte(`{"type":"error","status":400,"code":"subscription_sharing_usage_limit_exceeded","resets_at":` + itoa(futureReset) + `,"resets_in_seconds":1}`)
		wsErr, okWS := parseCodexWebsocketErrorWithCooling(wsFrame, true)
		if !okWS {
			t.Fatal("expected top-level WS error to be handled")
		}
		var retryWS interface{ RetryAfter() *time.Duration }
		if !errors.As(wsErr, &retryWS) || retryWS.RetryAfter() == nil || *retryWS.RetryAfter() < 9*time.Minute || *retryWS.RetryAfter() > 11*time.Minute {
			t.Fatalf("wsErr.RetryAfter() = %v, want ~10m from resets_at", wsErr)
		}
	})

	t.Run("ordinary_invalid_request_error_stays_400_request_scoped", func(t *testing.T) {
		body := []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_value","message":"bad param"},"sequence_number":3}`)
		terminalErr, _, ok := codexTerminalFailureErrWithCooling(body, false)
		if !ok {
			t.Fatal("expected terminal error to be returned")
		}
		if got := terminalErr.StatusCode(); got != http.StatusBadRequest {
			t.Fatalf("status code = %d, want 400", got)
		}
		if terminalErr.IsCredentialScoped() {
			t.Fatal("ordinary invalid_request_error must not be credential scoped")
		}
	})
}

func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}
