package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestClaudeCooldownStatusCode_WriteErrorAndCommittedStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("configured 529 renders overloaded_error with Retry-After and retry hint", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		handler := NewClaudeCodeAPIHandler(base)
		handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      coreauth.NewModelCooldownError("claude-sonnet-4-6", "claude", 120*time.Second),
		})

		if rec.Code != 529 {
			t.Fatalf("status = %d, want 529; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "120" {
			t.Fatalf("Retry-After = %q, want 120", got)
		}
		if gotType := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String(); gotType != "overloaded_error" {
			t.Fatalf("error.type = %q, want overloaded_error; body=%s", gotType, rec.Body.String())
		}
		if gotMsg := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.message").String(); !strings.Contains(gotMsg, "(retry after 2m0s)") {
			t.Fatalf("error.message = %q, want (retry after 2m0s)", gotMsg)
		}
	})

	t.Run("configured 529 in committed SSE stream renders overloaded_error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Header("Content-Type", "text/event-stream")
		if _, errWrite := c.Writer.Write([]byte(": keep-alive\n\n")); errWrite != nil {
			t.Fatalf("write keep-alive: %v", errWrite)
		}
		c.Writer.Flush()

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		handler := NewClaudeCodeAPIHandler(base)
		errs := make(chan *interfaces.ErrorMessage, 1)
		errs <- &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      coreauth.NewModelCooldownError("claude-sonnet-4-6", "claude", 90*time.Second),
		}
		close(errs)
		handler.forwardClaudeStream(c, c.Writer, func(error) {}, nil, errs)

		body := rec.Body.String()
		_, event, found := strings.Cut(body, "event: error\ndata: ")
		if !found {
			t.Fatalf("body = %q, want SSE error event", body)
		}
		event = strings.TrimSpace(event)
		if gotType := ojson.Get(event, "error.type").String(); gotType != "overloaded_error" {
			t.Fatalf("SSE error.type = %q, want overloaded_error; event=%s", gotType, event)
		}
		if gotMsg := ojson.Get(event, "error.message").String(); !strings.Contains(gotMsg, "(retry after 1m30s)") {
			t.Fatalf("SSE error.message = %q, want (retry after 1m30s)", gotMsg)
		}
	})

	t.Run("configured 529 leaves ordinary non-cooldown 429 untouched", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		handler := NewClaudeCodeAPIHandler(base)
		handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      errors.New(`{"type":"error","error":{"type":"rate_limit_error","message":"upstream rate limited"}}`),
		})

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		if gotType := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String(); gotType != "rate_limit_error" {
			t.Fatalf("error.type = %q, want rate_limit_error", gotType)
		}
	})
}

func TestClaudeCooldownStatusCode_PoolExhaustionAndSubsequentCooldownRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "issue-6180-claude-cooldown-model"
	retryAfter := 2 * time.Hour

	for _, tc := range []struct {
		name      string
		path      string
		streaming bool
	}{
		{name: "messages_non_stream", path: "/v1/messages", streaming: false},
		{name: "messages_stream", path: "/v1/messages", streaming: true},
		{name: "count_tokens", path: "/v1/messages/count_tokens", streaming: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			makeErr := func() error {
				return &issue7521UpstreamError{
					status:     http.StatusTooManyRequests,
					body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limit reached. Please try again later."}}`,
					retryAfter: retryAfter,
					headers:    http.Header{"Retry-After": {"7200"}},
				}
			}

			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&issue7521ClaudeExecutor{
				executeFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
					upstreamCalls.Add(1)
					return coreexecutor.Response{}, makeErr()
				},
				streamFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					upstreamCalls.Add(1)
					chunks := make(chan coreexecutor.StreamChunk, 1)
					chunks <- coreexecutor.StreamChunk{Err: makeErr()}
					close(chunks)
					return &coreexecutor.StreamResult{Chunks: chunks}, nil
				},
				countFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
					upstreamCalls.Add(1)
					return coreexecutor.Response{}, makeErr()
				},
			})

			reg := registry.GetGlobalRegistry()
			authID := "issue-6180-auth-" + tc.name
			auth := &coreauth.Auth{
				ID:         authID,
				Provider:   "claude",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "key-6180"},
			}
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("register auth: %v", errReg)
			}
			reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				reg.UnregisterClient(authID)
			})

			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, manager)
			handler := NewClaudeCodeAPIHandler(base)
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)
			router.POST("/v1/messages/count_tokens", handler.ClaudeCountTokens)

			send := func() *httptest.ResponseRecorder {
				body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(tc.streaming) + `}`
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			// First request exhausts the last eligible credential and puts the pool into cooldown
			// (poolCooldownTerminalError). It must already return 529 + overloaded_error so Claude Code retries.
			first := send()
			if first.Code != 529 {
				t.Fatalf("first request status = %d, want 529; body=%s", first.Code, first.Body.String())
			}
			if gotType := ojson.GetBytesNoCopy(first.Body.Bytes(), "error.type").String(); gotType != "overloaded_error" {
				t.Fatalf("first request error.type = %q, want overloaded_error; body=%s", gotType, first.Body.String())
			}
			if seconds, errParse := strconv.ParseInt(first.Header().Get("Retry-After"), 10, 64); errParse != nil || seconds <= 0 {
				t.Fatalf("first request Retry-After = %q, want positive integer", first.Header().Get("Retry-After"))
			}
			if gotMsg := ojson.GetBytesNoCopy(first.Body.Bytes(), "error.message").String(); !strings.Contains(gotMsg, "(retry after ") {
				t.Fatalf("first request error.message = %q, want retry-after suffix", gotMsg)
			}
			if calls := upstreamCalls.Load(); calls != 1 {
				t.Fatalf("upstream calls after first request = %d, want 1", calls)
			}

			// Second request hits local cooldown (modelCooldownError) without probing upstream.
			second := send()
			if second.Code != 529 {
				t.Fatalf("second request status = %d, want 529; body=%s", second.Code, second.Body.String())
			}
			if gotType := ojson.GetBytesNoCopy(second.Body.Bytes(), "error.type").String(); gotType != "overloaded_error" {
				t.Fatalf("second request error.type = %q, want overloaded_error; body=%s", gotType, second.Body.String())
			}
			if seconds, errParse := strconv.ParseInt(second.Header().Get("Retry-After"), 10, 64); errParse != nil || seconds <= 0 {
				t.Fatalf("second request Retry-After = %q, want positive integer", second.Header().Get("Retry-After"))
			}
			if calls := upstreamCalls.Load(); calls != 1 {
				t.Fatalf("upstream calls after cooled retry = %d, want 1 (no upstream probe during cooldown)", calls)
			}

			// Hot-reloading back to 0 restores the default 429 + rate_limit_error behavior immediately.
			base.UpdateClients(&sdkconfig.SDKConfig{CooldownStatusCode: 0})
			third := send()
			if third.Code != http.StatusTooManyRequests {
				t.Fatalf("third request after reload to 0 status = %d, want 429; body=%s", third.Code, third.Body.String())
			}
			if gotType := ojson.GetBytesNoCopy(third.Body.Bytes(), "error.type").String(); gotType != "rate_limit_error" {
				t.Fatalf("third request after reload to 0 error.type = %q, want rate_limit_error; body=%s", gotType, third.Body.String())
			}
		})
	}
}

// issue6180FastDirectResponseError mirrors claudeFastDirectResponseError:
// it wraps a RequestTerminatedError (producing DirectResponse=true) while
// marking authoritative unified quota rejections as credential-scoped.
type issue6180FastDirectResponseError struct {
	response         *coreexecutor.RequestTerminatedError
	retryAfter       *time.Duration
	credentialScoped bool
}

func (e *issue6180FastDirectResponseError) Error() string {
	if e == nil || e.response == nil {
		return ""
	}
	return fmt.Sprintf("claude Fast upstream request failed with status %d", e.response.HTTPStatus)
}

func (e *issue6180FastDirectResponseError) Unwrap() error { return e.response }

func (e *issue6180FastDirectResponseError) IsRequestScoped() bool {
	return e != nil && !e.credentialScoped
}

func (e *issue6180FastDirectResponseError) IsCredentialScoped() bool {
	return e != nil && e.credentialScoped
}

func (e *issue6180FastDirectResponseError) RetryAfter() *time.Duration {
	if e == nil {
		return nil
	}
	return e.retryAfter
}

func TestClaudeCooldownStatusCode_FastModeUnifiedQuotaExhaustion(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "issue-6180-claude-fast-model"
	cooldownDur := 2 * time.Hour

	for _, tc := range []struct {
		name             string
		streaming        bool
		credentialScoped bool
		wantStatus       int
		wantErrType      string
	}{
		{name: "unified_quota_non_stream", streaming: false, credentialScoped: true, wantStatus: 529, wantErrType: "overloaded_error"},
		{name: "unified_quota_stream", streaming: true, credentialScoped: true, wantStatus: 529, wantErrType: "overloaded_error"},
		{name: "entitlement_direct_429_preserved", streaming: false, credentialScoped: false, wantStatus: http.StatusTooManyRequests, wantErrType: "rate_limit_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			makeFastErr := func() error {
				d := cooldownDur
				return &issue6180FastDirectResponseError{
					response: &coreexecutor.RequestTerminatedError{
						HTTPStatus: http.StatusTooManyRequests,
						Header: http.Header{
							"Content-Type":     {"application/json"},
							"X-Upstream-Trace": {"fast-trace-1"},
							"Retry-After":      {"99999"},
						},
						Body: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fast mode rate limit reached."}}`),
					},
					retryAfter:       &d,
					credentialScoped: tc.credentialScoped,
				}
			}

			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&issue7521ClaudeExecutor{
				executeFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
					upstreamCalls.Add(1)
					return coreexecutor.Response{}, makeFastErr()
				},
				streamFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					upstreamCalls.Add(1)
					chunks := make(chan coreexecutor.StreamChunk, 1)
					chunks <- coreexecutor.StreamChunk{Err: makeFastErr()}
					close(chunks)
					return &coreexecutor.StreamResult{Chunks: chunks}, nil
				},
			})

			reg := registry.GetGlobalRegistry()
			authID := "issue-6180-fast-auth-" + tc.name
			auth := &coreauth.Auth{
				ID:         authID,
				Provider:   "claude",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "key-fast"},
			}
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("register auth: %v", errReg)
			}
			reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				reg.UnregisterClient(authID)
			})

			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529, PassthroughHeaders: true}, manager)
			handler := NewClaudeCodeAPIHandler(base)
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)

			body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(tc.streaming) + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if gotType := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String(); gotType != tc.wantErrType {
				t.Fatalf("error.type = %q, want %q; body=%s", gotType, tc.wantErrType, rec.Body.String())
			}
			if tc.credentialScoped {
				seconds, errParse := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
				if errParse != nil || seconds <= 0 || seconds > 7210 {
					t.Fatalf("Retry-After = %q, want trusted pool cooldown near 7200s (not raw 99999)", rec.Header().Get("Retry-After"))
				}
				if gotMsg := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.message").String(); !strings.Contains(gotMsg, "Fast mode rate limit reached.") || !strings.Contains(gotMsg, "(retry after ") {
					t.Fatalf("error.message = %q, want upstream message with retry-after suffix", gotMsg)
				}
				if gotTrace := rec.Header().Get("X-Upstream-Trace"); gotTrace != "fast-trace-1" {
					t.Fatalf("X-Upstream-Trace = %q, want fast-trace-1 preserved", gotTrace)
				}
			} else {
				if gotMsg := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.message").String(); gotMsg != "Fast mode rate limit reached." {
					t.Fatalf("entitlement error.message = %q, want verbatim upstream message", gotMsg)
				}
			}
			if calls := upstreamCalls.Load(); calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls)
			}
		})
	}
}

type issue6180HomeDispatcher struct {
	calls            atomic.Int32
	provider         string
	exhaustedPayload []byte
}

func (*issue6180HomeDispatcher) HeartbeatOK() bool { return true }

func (d *issue6180HomeDispatcher) RPopAuth(_ context.Context, _ string, _ string, _ http.Header, _ int) ([]byte, error) {
	if d.calls.Add(1) == 1 {
		return json.Marshal(map[string]any{
			"auth": map[string]any{
				"id":         "issue-6180-home-auth-a",
				"provider":   d.provider,
				"status":     string(coreauth.StatusActive),
				"attributes": map[string]string{"api_key": "home-key"},
			},
		})
	}
	return d.exhaustedPayload, nil
}

func (*issue6180HomeDispatcher) AbortAmbiguousDispatch() {}

func TestClaudeCooldownStatusCode_HomeFirstExhaustion(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "issue-6180-home-claude-model"
	for _, tc := range []struct {
		name             string
		streaming        bool
		exhaustedPayload string
		wantStatus       int
		wantErrType      string
		wantRetryAfter   string
	}{
		{
			name:             "home_model_cooldown_non_stream",
			streaming:        false,
			exhaustedPayload: `{"error":{"type":"model_cooldown","message":"remaining Home credentials are cooling down","retryable":true,"retry_after_ms":5000}}`,
			wantStatus:       529,
			wantErrType:      "overloaded_error",
			wantRetryAfter:   "5",
		},
		{
			name:             "home_model_cooldown_stream",
			streaming:        true,
			exhaustedPayload: `{"error":{"type":"model_cooldown","message":"remaining Home credentials are cooling down","retryable":true,"retry_after_ms":5000}}`,
			wantStatus:       529,
			wantErrType:      "overloaded_error",
			wantRetryAfter:   "5",
		},
		{
			name:             "home_auth_unavailable_not_treated_as_cooldown",
			streaming:        false,
			exhaustedPayload: `{"error":{"type":"auth_unavailable","message":"no credentials available"}}`,
			wantStatus:       http.StatusTooManyRequests,
			wantErrType:      "rate_limit_error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeUpstream429 := func() error {
				return &issue7521UpstreamError{
					status:     http.StatusTooManyRequests,
					body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Upstream rate limited."}}`,
					retryAfter: 1500 * time.Millisecond,
				}
			}

			dispatcher := &issue6180HomeDispatcher{
				provider:         "claude",
				exhaustedPayload: []byte(tc.exhaustedPayload),
			}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			manager.SetRetryConfig(0, time.Second, 2)
			manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
			manager.RegisterExecutor(&issue7521ClaudeExecutor{
				executeFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
					return coreexecutor.Response{}, makeUpstream429()
				},
				streamFn: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					chunks := make(chan coreexecutor.StreamChunk, 1)
					chunks <- coreexecutor.StreamChunk{Err: makeUpstream429()}
					close(chunks)
					return &coreexecutor.StreamResult{Chunks: chunks}, nil
				},
			})

			reg := registry.GetGlobalRegistry()
			regID := "issue-6180-home-reg-" + tc.name
			reg.RegisterClient(regID, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				reg.UnregisterClient(regID)
			})

			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, manager)
			handler := NewClaudeCodeAPIHandler(base)
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)

			body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(tc.streaming) + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if gotType := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String(); gotType != tc.wantErrType {
				t.Fatalf("error.type = %q, want %q; body=%s", gotType, tc.wantErrType, rec.Body.String())
			}
			if tc.wantRetryAfter != "" {
				if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
					t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
				}
				if gotMsg := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.message").String(); !strings.Contains(gotMsg, "(retry after 5s)") {
					t.Fatalf("error.message = %q, want (retry after 5s)", gotMsg)
				}
			}
		})
	}
}

func TestClaudeCooldownStatusCode_ConcurrentReloadConsistency(t *testing.T) {
	gin.SetMode(gin.TestMode)

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 0}, nil)
	handler := NewClaudeCodeAPIHandler(base)
	errMsg := &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      coreauth.NewModelCooldownError("claude-sonnet-4-6", "claude", 60*time.Second),
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			code := 0
			if i%2 == 1 {
				code = 529
			}
			base.UpdateClients(&sdkconfig.SDKConfig{CooldownStatusCode: code})
		}
	}()

	for i := 0; i < 500; i++ {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		handler.WriteErrorResponse(c, errMsg)

		gotType := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String()
		switch rec.Code {
		case http.StatusTooManyRequests:
			if gotType != "rate_limit_error" {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("mismatched response under reload: status=429 error.type=%q", gotType)
			}
		case 529:
			if gotType != "overloaded_error" {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("mismatched response under reload: status=529 error.type=%q", gotType)
			}
		default:
			stop.Store(true)
			wg.Wait()
			t.Fatalf("unexpected status = %d", rec.Code)
		}
	}
	stop.Store(true)
	wg.Wait()
}
