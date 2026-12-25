package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestClaudeCooldownMessageMatchesRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name       string
		duration   time.Duration
		header     string
		retryAfter string
	}{
		{name: "reported delay", duration: 8250 * time.Second, header: "8250", retryAfter: "2h17m30s"},
		{name: "backoff delay", duration: 1024 * time.Second, header: "1024", retryAfter: "17m4s"},
		{name: "round up fractional second", duration: 60*time.Second + 100*time.Millisecond, header: "61", retryAfter: "1m1s"},
		{name: "largest duration", duration: time.Duration(1<<63 - 1), header: "9223372037", retryAfter: "9223372037s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
			handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
				StatusCode: http.StatusTooManyRequests,
				Error:      coreauth.NewModelCooldownError("claude-sonnet-4-5-20250929", "claude", tt.duration),
			})

			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", recorder.Code)
			}
			if got := recorder.Header().Get("Retry-After"); got != tt.header {
				t.Fatalf("Retry-After = %q, want %q", got, tt.header)
			}
			if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.type").String(); got != "rate_limit_error" {
				t.Fatalf("error.type = %q, want rate_limit_error", got)
			}
			message := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String()
			if !strings.Contains(message, "cooling down") || !strings.Contains(message, "(retry after "+tt.retryAfter+")") {
				t.Fatalf("error.message = %q, want cooldown message with (retry after %s)", message, tt.retryAfter)
			}
			if strings.Contains(message, "reset after") {
				t.Fatalf("error.message = %q, must not label proxy cooldown as reset after", message)
			}
		})
	}
}

func TestClaudeCooldownMessageInCommittedStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Header("Content-Type", "text/event-stream")
	if _, errWrite := c.Writer.Write([]byte(": keep-alive\n\n")); errWrite != nil {
		t.Fatalf("write keep-alive: %v", errWrite)
	}
	c.Writer.Flush()

	handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
	errs := make(chan *interfaces.ErrorMessage, 1)
	errs <- &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      coreauth.NewModelCooldownError("claude-sonnet-4-5-20250929", "claude", 8250*time.Second),
	}
	close(errs)
	handler.forwardClaudeStream(c, c.Writer, func(error) {}, nil, errs)

	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, "event: error\ndata: ") {
		t.Fatalf("status = %d, body = %q; want a terminal SSE error", recorder.Code, body)
	}
	_, event, _ := strings.Cut(body, "event: error\ndata: ")
	message := ojson.Get(strings.TrimSpace(event), "error.message").String()
	if !strings.Contains(message, "cooling down") || !strings.Contains(message, "(retry after 2h17m30s)") {
		t.Fatalf("SSE error.message = %q, want cooldown message with (retry after 2h17m30s)", message)
	}
	if strings.Contains(message, "reset after") {
		t.Fatalf("SSE error.message = %q, must not label proxy cooldown as reset after", message)
	}
}

func TestClaudeCooldownLeavesOrdinary429MessageUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil))
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      errors.New(`{"error":{"type":"rate_limit_error","message":"upstream quota exceeded"}}`),
		Addon:      http.Header{"Retry-After": {"300"}},
	})
	if got := recorder.Header().Get("Retry-After"); got != "300" {
		t.Fatalf("Retry-After = %q, want passed-through 300", got)
	}
	if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); got != "upstream quota exceeded" {
		t.Fatalf("error.message = %q, want original upstream message", got)
	}
}

func TestClaudeCooldownTrustedRetryAfterWinsOverPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil))
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      coreauth.NewModelCooldownError("claude-model", "claude", 60*time.Second+100*time.Millisecond),
		Addon:      http.Header{"Retry-After": {"300"}},
	})
	if got := recorder.Header().Get("Retry-After"); got != "61" {
		t.Fatalf("Retry-After = %q, want trusted 61", got)
	}
	if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); !strings.Contains(got, "(retry after 1m1s)") || strings.Contains(got, "reset after") {
		t.Fatalf("error.message = %q, want trusted retry delay without reset after", got)
	}
}

func TestClaudeCooldownSkipsZeroDelayAndOtherStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name     string
		status   int
		duration time.Duration
	}{
		{name: "zero delay", status: http.StatusTooManyRequests},
		{name: "other status", status: http.StatusServiceUnavailable, duration: time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
			handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
				StatusCode: tt.status,
				Error:      coreauth.NewModelCooldownError("claude-model", "claude", tt.duration),
			})
			if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); strings.Contains(got, "retry after") || strings.Contains(got, "reset after") {
				t.Fatalf("error.message = %q, want no retry or reset hint", got)
			}
		})
	}
}

func TestClaudeCooldownDirectResponseIsUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	body := `{"type":"error","error":{"type":"rate_limit_error","message":"original response"}}`
	handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode:     http.StatusTooManyRequests,
		Error:          coreauth.NewModelCooldownError("claude-model", "claude", time.Minute),
		DirectResponse: true,
		Body:           []byte(body),
	})
	if got := recorder.Body.String(); got != body {
		t.Fatalf("direct response = %q, want %q", got, body)
	}
}

func TestClaudeCooldownMessagesRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	chunks := make(chan coreexecutor.StreamChunk)
	close(chunks)
	executor := &preFTKeepAliveClaudeExecutor{chunks: chunks}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	const model = "issue-7285-cooldown-model"
	const authID = "issue-7285-cooldown-auth"
	next := time.Now().Add(8250 * time.Second)
	auth := &coreauth.Auth{
		ID:             authID,
		Provider:       executor.Identifier(),
		Status:         coreauth.StatusActive,
		Unavailable:    true,
		NextRetryAfter: next,
		Quota:          coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: next},
		LastError:      &coreauth.Error{Code: "rate_limit_error", Message: "upstream quota exceeded", HTTPStatus: http.StatusTooManyRequests},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, executor.Identifier(), []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})
	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/messages", handler.ClaudeMessages)

	for _, streaming := range []bool{false, true} {
		t.Run(strconv.FormatBool(streaming), func(t *testing.T) {
			requestBody := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(streaming) + `}`
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429; body=%s", recorder.Code, recorder.Body.String())
			}
			seconds, errSeconds := strconv.ParseInt(recorder.Header().Get("Retry-After"), 10, 64)
			if errSeconds != nil || seconds <= 0 {
				t.Fatalf("Retry-After = %q, want positive seconds", recorder.Header().Get("Retry-After"))
			}
			message := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String()
			if !strings.Contains(message, "upstream quota exceeded") || !strings.Contains(message, "(retry after "+(time.Duration(seconds)*time.Second).String()+")") {
				t.Fatalf("error.message = %q, want upstream cause and retry hint matching Retry-After %d", message, seconds)
			}
			if strings.Contains(message, "reset after") {
				t.Fatalf("error.message = %q, must not label proxy cooldown as reset after", message)
			}
		})
	}
}

type cooldownClaudeTestExecutor struct {
	preFTKeepAliveClaudeExecutor
}

func (*cooldownClaudeTestExecutor) Identifier() string { return "claude" }

func TestClaudeCooldownMessagesRoute_PassthroughUnifiedRateLimitHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	chunks := make(chan coreexecutor.StreamChunk)
	close(chunks)
	executor := &cooldownClaudeTestExecutor{preFTKeepAliveClaudeExecutor: preFTKeepAliveClaudeExecutor{chunks: chunks}}
	manager := coreauth.NewManager(nil, coreauth.NewSessionAffinitySelector(&coreauth.RoundRobinSelector{}), nil)
	manager.RegisterExecutor(executor)
	const model = "issue-7417-cooldown-route-model"
	const authID = "issue-7417-cooldown-route-auth"
	next := time.Now().Add(7823 * time.Second)
	auth := &coreauth.Auth{
		ID:             authID,
		Provider:       executor.Identifier(),
		Status:         coreauth.StatusActive,
		Unavailable:    true,
		NextRetryAfter: next,
		Quota: coreauth.QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: next,
			Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status":    "rejected",
				"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
				"Anthropic-Ratelimit-Unified-Reset":     strconv.FormatInt(next.Add(-10*time.Second).Unix(), 10),
			},
		},
		LastError: &coreauth.Error{Code: "rate_limit_error", Message: "upstream quota exceeded", HTTPStatus: http.StatusTooManyRequests},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, executor.Identifier(), []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	for _, passthrough := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			name := "passthrough_" + strconv.FormatBool(passthrough) + "_stream_" + strconv.FormatBool(streaming)
			t.Run(name, func(t *testing.T) {
				handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: passthrough}, manager))
				router := gin.New()
				router.POST("/v1/messages", handler.ClaudeMessages)

				requestBody := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(streaming) + `}`
				request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()

				before := time.Now().Unix()
				router.ServeHTTP(recorder, request)
				after := time.Now().Unix()

				if recorder.Code != http.StatusTooManyRequests {
					t.Fatalf("status = %d, want 429; body=%s", recorder.Code, recorder.Body.String())
				}
				seconds, errSeconds := strconv.ParseInt(recorder.Header().Get("Retry-After"), 10, 64)
				if errSeconds != nil || seconds <= 0 {
					t.Fatalf("Retry-After = %q, want positive seconds", recorder.Header().Get("Retry-After"))
				}

				if !passthrough {
					if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "" {
						t.Fatalf("passthrough=false leaked Anthropic-Ratelimit-Unified-Status = %q", got)
					}
					return
				}

				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Representative-Claim"); got != "five_hour" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Representative-Claim = %q, want five_hour", got)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Overage-Status"); got != "rejected" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Overage-Status = %q, want rejected", got)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-5h-Status"); got != "rejected" {
					t.Fatalf("Anthropic-Ratelimit-Unified-5h-Status = %q, want rejected", got)
				}
				resetAt, errReset := strconv.ParseInt(recorder.Header().Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
				if errReset != nil || resetAt < before+seconds || resetAt > after+seconds {
					t.Fatalf("Anthropic-Ratelimit-Unified-Reset = %q, want unix epoch in [%d, %d]", recorder.Header().Get("Anthropic-Ratelimit-Unified-Reset"), before+seconds, after+seconds)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-5h-Reset"); got != strconv.FormatInt(resetAt, 10) {
					t.Fatalf("Anthropic-Ratelimit-Unified-5h-Reset = %q, want %d", got, resetAt)
				}
			})
		}
	}
}

type stubCooldownErrorWithBody struct {
	body       string
	retryAfter string
}

func (e *stubCooldownErrorWithBody) Error() string { return e.body }
func (e *stubCooldownErrorWithBody) IsModelCooldown() bool {
	return true
}
func (e *stubCooldownErrorWithBody) SafeResponseHeaders() http.Header {
	return http.Header{"Retry-After": []string{e.retryAfter}}
}

func TestClaudeCooldownPreservesUpstreamResetTextWhileAppendingRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error: &stubCooldownErrorWithBody{
			body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limit reached. Your quota will reset after 2h."}}`,
			retryAfter: "1024",
		},
	})

	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	if got := recorder.Header().Get("Retry-After"); got != "1024" {
		t.Fatalf("Retry-After = %q, want 1024", got)
	}
	wantMessage := "Rate limit reached. Your quota will reset after 2h. (retry after 17m4s)"
	if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); got != wantMessage {
		t.Fatalf("error.message = %q, want %q", got, wantMessage)
	}
}

func TestClaudeQuotaExhaustionKeepsUnifiedHeaders(t *testing.T) {
	next := time.Now().Add(time.Hour)
	a := &coreauth.Auth{ID: "quota", Provider: "claude", Unavailable: true, NextRetryAfter: next,
		Quota: coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: next,
			Signals: map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-5h-Status": "rejected"}},
		LastError: &coreauth.Error{Code: "quota_exhausted", HTTPStatus: 429}}
	_, err := (&coreauth.RoundRobinSelector{}).Pick(t.Context(), "claude", "claude-test", coreexecutor.Options{}, []*coreauth.Auth{a})
	if err == nil {
		t.Fatal("expected cooldown")
	}
	msg := handlers.ExecutionErrorMessage(err)
	msg.Addon.Set("Retry-After", "900")
	msg.Addon.Set("Retry-After-Ms", "900000")
	msg.Addon.Set("X-Should-Retry", "true")
	h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	h.WriteErrorResponse(c, msg)
	if w.Code != 429 || ojson.Get(w.Body.String(), "error.type").String() != "rate_limit_error" ||
		ojson.Get(w.Body.String(), "error.retryable").Raw != "false" || ojson.Get(w.Body.String(), "error.resets_at").Int() <= 0 ||
		w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" || w.Header().Get("Retry-After-Ms") != "" ||
		w.Header().Get("Anthropic-Ratelimit-Unified-5h-Status") != "rejected" || w.Header().Get("Anthropic-Ratelimit-Unified-Reset") == "" {
		t.Fatalf("unexpected Claude response: %d %v %s", w.Code, w.Header(), w.Body.String())
	}

	// Committed SSE error must also preserve retryable:false and resets_at.
	sseRec := httptest.NewRecorder()
	sseCtx, _ := gin.CreateTestContext(sseRec)
	sseCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	sseCtx.Header("Content-Type", "text/event-stream")
	_, _ = sseCtx.Writer.Write([]byte(": keep-alive\n\n"))
	sseCtx.Writer.Flush()
	errs := make(chan *interfaces.ErrorMessage, 1)
	errs <- msg
	close(errs)
	h.forwardClaudeStream(sseCtx, sseCtx.Writer, func(error) {}, nil, errs)
	_, event, ok := strings.Cut(sseRec.Body.String(), "event: error\ndata: ")
	if !ok {
		t.Fatalf("expected SSE error event, got %q", sseRec.Body.String())
	}
	sseErr := ojson.Parse(strings.TrimSpace(event)).Get("error")
	if sseErr.Get("type").String() != "rate_limit_error" || sseErr.Get("retryable").Raw != "false" || sseErr.Get("resets_at").Int() <= 0 {
		t.Fatalf("unexpected Claude SSE terminal quota event: %s", event)
	}
}

type directQuotaTestError struct {
	body  string
	retry time.Duration
}

func (e *directQuotaTestError) Error() string              { return e.body }
func (e *directQuotaTestError) StatusCode() int            { return http.StatusTooManyRequests }
func (e *directQuotaTestError) DirectResponse() bool       { return true }
func (e *directQuotaTestError) ResponseBody() []byte       { return []byte(e.body) }
func (e *directQuotaTestError) IsCredentialScoped() bool   { return true }
func (e *directQuotaTestError) RetryAfter() *time.Duration { return &e.retry }

type wrappedTerminatedQuotaTestError struct {
	*directQuotaTestError
	terminated *coreexecutor.RequestTerminatedError
}

func (e *wrappedTerminatedQuotaTestError) Unwrap() error { return e.terminated }

func TestDirectAndTerminatedTerminalQuotaNormalization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const rawBody = `{"type":"error","error":{"type":"rate_limit_error","code":"quota_exhausted","message":"plan exhausted","resets_at":9999999999}}`

	for _, kind := range []string{"direct", "terminated"} {
		t.Run(kind, func(t *testing.T) {
			retry := 2 * time.Hour
			baseDirect := &directQuotaTestError{body: rawBody, retry: retry}
			var upstream error = baseDirect
			if kind == "terminated" {
				upstream = &wrappedTerminatedQuotaTestError{
					directQuotaTestError: baseDirect,
					terminated: &coreexecutor.RequestTerminatedError{
						HTTPStatus: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       []byte(rawBody),
					},
				}
			}

			m := coreauth.NewManager(nil, nil, nil)
			m.SetRetryConfig(0, 0, 0)
			m.RegisterExecutor(&issue7521ClaudeExecutor{
				executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
					return coreexecutor.Response{}, upstream
				},
			})
			id := "direct-term-" + kind
			model := "claude-direct-term-" + kind
			if _, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive}); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

			_, err := m.Execute(t.Context(), []string{"claude"}, coreexecutor.Request{Model: model}, coreexecutor.Options{})
			if err == nil {
				t.Fatal("expected terminal quota error")
			}
			msg := handlers.ExecutionErrorMessage(err)

			// Base handler must forward the normalized pool reset (not 9999999999) and retryable:false.
			baseRec := httptest.NewRecorder()
			baseCtx, _ := gin.CreateTestContext(baseRec)
			baseCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			baseHandler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m)
			baseHandler.WriteErrorResponse(baseCtx, msg)
			baseErr := ojson.Get(baseRec.Body.String(), "error")
			maxReset := time.Now().Add(3 * time.Hour).Unix()
			if baseRec.Code != http.StatusTooManyRequests || baseRec.Header().Get("X-Should-Retry") != "false" || baseRec.Header().Get("Retry-After") != "" ||
				baseErr.Get("type").String() != "usage_limit_reached" || baseErr.Get("retryable").Raw != "false" || baseErr.Get("resets_at").Int() <= 0 || baseErr.Get("resets_at").Int() > maxReset {
				t.Fatalf("base handler response bypassed normalization: %d %v %s", baseRec.Code, baseRec.Header(), baseRec.Body.String())
			}

			// Claude handler must convert to wire-compatible rate_limit_error while keeping retryable:false and normalized resets_at.
			claudeRec := httptest.NewRecorder()
			claudeCtx, _ := gin.CreateTestContext(claudeRec)
			claudeCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			claudeHandler := NewClaudeCodeAPIHandler(baseHandler)
			claudeHandler.WriteErrorResponse(claudeCtx, msg)
			claudeErr := ojson.Get(claudeRec.Body.String(), "error")
			if claudeRec.Code != http.StatusTooManyRequests || claudeRec.Header().Get("X-Should-Retry") != "false" || claudeRec.Header().Get("Retry-After") != "" ||
				claudeErr.Get("type").String() != "rate_limit_error" || claudeErr.Get("retryable").Raw != "false" || claudeErr.Get("resets_at").Int() <= 0 || claudeErr.Get("resets_at").Int() > maxReset {
				t.Fatalf("claude handler response lost compatibility type or normalized metadata: %d %v %s", claudeRec.Code, claudeRec.Header(), claudeRec.Body.String())
			}
		})
	}
}

func TestClaudeFastDirectAndCommittedSSETerminalQuota(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("claude_fast_diagnostic_wrapper_both_requests_terminal", func(t *testing.T) {
		const model = "claude-fast-quota-exhausted-test"
		retry := 2 * time.Hour
		fastBody := `{"type":"error","error":{"type":"quota_exhausted","message":"fast quota exhausted"}}`
		fastErr := &issue6180FastDirectResponseError{
			response: &coreexecutor.RequestTerminatedError{
				HTTPStatus: http.StatusTooManyRequests,
				Header: http.Header{
					"Content-Type":                          {"text/plain"},
					"Retry-After":                           {"7200"},
					"Retry-After-Ms":                        {"7200000"},
					"X-Should-Retry":                        {"true"},
					"Request-Id":                            {"req_fast_terminal_123"},
					"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
					"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
					"Set-Cookie":                            {"secret=dropme"},
				},
				Body: []byte(fastBody),
			},
			retryAfter:       &retry,
			credentialScoped: true,
		}
		m := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(&issue7521ClaudeExecutor{
			executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, fastErr
			},
		})
		if _, err := m.Register(t.Context(), &coreauth.Auth{ID: "claude-fast-1", Provider: "claude", Status: coreauth.StatusActive}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient("claude-fast-1", "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("claude-fast-1") })

		router := gin.New()
		h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
		router.POST("/v1/messages", h.ClaudeMessages)

		for _, label := range []string{"first", "second"} {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			errNode := ojson.Get(rec.Body.String(), "error")
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("X-Should-Retry") != "false" ||
				rec.Header().Get("Retry-After") != "" || rec.Header().Get("Retry-After-Ms") != "" ||
				rec.Header().Get("Content-Type") != "application/json" ||
				errNode.Get("type").String() != "rate_limit_error" || errNode.Get("retryable").Raw != "false" || errNode.Get("resets_at").Int() <= 0 {
				t.Fatalf("%s request: expected terminal Claude 429, got %d %v %s", label, rec.Code, rec.Header(), rec.Body.String())
			}
			if label == "first" {
				if rec.Header().Get("Anthropic-Ratelimit-Unified-Status") != "rejected" ||
					rec.Header().Get("Anthropic-Ratelimit-Unified-5h-Status") != "rejected" ||
					rec.Header().Get("Request-Id") != "req_fast_terminal_123" ||
					rec.Header().Get("Set-Cookie") != "" {
					t.Fatalf("first direct response must preserve filtered upstream headers even with passthrough-headers=false, got %v", rec.Header())
				}
			}
		}
	})

	t.Run("committed_sse_midstream_quota_exhausted_includes_terminal_metadata", func(t *testing.T) {
		const model = "claude-sse-midstream-quota-test"
		retry := 2 * time.Hour
		midStreamErr := &directQuotaTestError{
			body:  `{"type":"error","error":{"type":"quota_exhausted","message":"mid-stream exhausted"}}`,
			retry: retry,
		}
		m := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(&issue7521ClaudeExecutor{
			streamFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				ch := make(chan coreexecutor.StreamChunk, 3)
				ch <- coreexecutor.StreamChunk{Payload: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"" + model + "\"}}\n\n")}
				ch <- coreexecutor.StreamChunk{Payload: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")}
				ch <- coreexecutor.StreamChunk{Err: midStreamErr}
				close(ch)
				return &coreexecutor.StreamResult{Chunks: ch}, nil
			},
		})
		if _, err := m.Register(t.Context(), &coreauth.Auth{ID: "claude-sse-1", Provider: "claude", Status: coreauth.StatusActive}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient("claude-sse-1", "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("claude-sse-1") })

		router := gin.New()
		h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
		router.POST("/v1/messages", h.ClaudeMessages)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, `"event: error"`) && !strings.Contains(body, "event: error") {
			t.Fatalf("expected committed SSE error event, got %s", body)
		}
		if !strings.Contains(body, `"retryable":false`) || !strings.Contains(body, `"resets_at":`) {
			t.Fatalf("committed SSE mid-stream quota error missing terminal metadata: %s", body)
		}
	})

	t.Run("direct_terminal_quota_reconciles_unified_reset_headers_to_pool_resets_at", func(t *testing.T) {
		const model = "claude-fast-pool-reset-header-sync"
		now := time.Now()
		earlyReset := now.Add(1 * time.Hour)
		lateReset := now.Add(6 * time.Hour)
		lateRetry := 6 * time.Hour
		lateResetStr := strconv.FormatInt(lateReset.Unix(), 10)

		fastErr := &issue6180FastDirectResponseError{
			response: &coreexecutor.RequestTerminatedError{
				HTTPStatus: http.StatusTooManyRequests,
				Header: http.Header{
					"Content-Type":                          {"application/json"},
					"Retry-After":                           {"21600"},
					"Request-Id":                            {"req_pool_reset_sync"},
					"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
					"Anthropic-Ratelimit-Unified-Reset":     {lateResetStr},
					"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
					"Anthropic-Ratelimit-Unified-5h-Reset":  {lateResetStr},
				},
				Body: []byte(`{"type":"error","error":{"type":"quota_exhausted","message":"fast quota exhausted"}}`),
			},
			retryAfter:       &lateRetry,
			credentialScoped: true,
		}
		m := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(&issue7521ClaudeExecutor{
			executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, fastErr
			},
		})
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:             "claude-fast-early",
			Provider:       "claude",
			Status:         coreauth.StatusActive,
			Unavailable:    true,
			NextRetryAfter: earlyReset,
			Quota: coreauth.QuotaState{
				Exceeded:           true,
				Reason:             "credential_quota",
				NextRecoverAt:      earlyReset,
				ExplicitExhaustion: true,
			},
			LastError: &coreauth.Error{Code: "quota_exhausted", HTTPStatus: http.StatusTooManyRequests},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:       "claude-fast-late",
			Provider: "claude",
			Status:   coreauth.StatusActive,
		}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient("claude-fast-early", "claude", []*registry.ModelInfo{{ID: model}})
		registry.GetGlobalRegistry().RegisterClient("claude-fast-late", "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient("claude-fast-early")
			registry.GetGlobalRegistry().UnregisterClient("claude-fast-late")
		})

		router := gin.New()
		h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
		router.POST("/v1/messages", h.ClaudeMessages)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		errNode := ojson.Get(rec.Body.String(), "error")
		bodyReset := errNode.Get("resets_at").Int()
		bodyResetStr := strconv.FormatInt(bodyReset, 10)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("X-Should-Retry") != "false" || rec.Header().Get("Retry-After") != "" ||
			bodyReset < earlyReset.Add(-5*time.Second).Unix() || bodyReset > earlyReset.Add(5*time.Second).Unix() {
			t.Fatalf("expected pool resets_at near %d, got %d %v %s", earlyReset.Unix(), rec.Code, rec.Header(), rec.Body.String())
		}
		if rec.Header().Get("Request-Id") != "req_pool_reset_sync" ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-Status") != "rejected" ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-5h-Status") != "rejected" ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-Reset") != bodyResetStr ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-5h-Reset") != bodyResetStr {
			t.Fatalf("expected unified reset headers reconciled to %s, got %v", bodyResetStr, rec.Header())
		}
	})

	t.Run("direct_terminal_quota_reconciles_multi_window_latest_reset_header", func(t *testing.T) {
		const model = "claude-fast-pool-reset-multi-window"
		now := time.Now()
		earlyReset := now.Add(1 * time.Hour)
		midResetStr := strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)
		lateResetStr := strconv.FormatInt(now.Add(6*time.Hour).Unix(), 10)
		lateRetry := 6 * time.Hour

		fastErr := &issue6180FastDirectResponseError{
			response: &coreexecutor.RequestTerminatedError{
				HTTPStatus: http.StatusTooManyRequests,
				Header: http.Header{
					"Content-Type":                          {"application/json"},
					"Retry-After":                           {"21600"},
					"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
					"Anthropic-Ratelimit-Unified-Reset":     {lateResetStr},
					"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
					"Anthropic-Ratelimit-Unified-5h-Reset":  {midResetStr},
					"Anthropic-Ratelimit-Unified-7d-Status": {"rejected"},
					"Anthropic-Ratelimit-Unified-7d-Reset":  {lateResetStr},
				},
				Body: []byte(`{"type":"error","error":{"type":"quota_exhausted","message":"fast quota exhausted"}}`),
			},
			retryAfter:       &lateRetry,
			credentialScoped: true,
		}
		m := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(&issue7521ClaudeExecutor{
			executeFn: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
				return coreexecutor.Response{}, fastErr
			},
		})
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:             "claude-fast-mw-early",
			Provider:       "claude",
			Status:         coreauth.StatusActive,
			Unavailable:    true,
			NextRetryAfter: earlyReset,
			Quota: coreauth.QuotaState{
				Exceeded:           true,
				Reason:             "credential_quota",
				NextRecoverAt:      earlyReset,
				ExplicitExhaustion: true,
			},
			LastError: &coreauth.Error{Code: "quota_exhausted", HTTPStatus: http.StatusTooManyRequests},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:       "claude-fast-mw-late",
			Provider: "claude",
			Status:   coreauth.StatusActive,
		}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient("claude-fast-mw-early", "claude", []*registry.ModelInfo{{ID: model}})
		registry.GetGlobalRegistry().RegisterClient("claude-fast-mw-late", "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient("claude-fast-mw-early")
			registry.GetGlobalRegistry().UnregisterClient("claude-fast-mw-late")
		})

		router := gin.New()
		h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
		router.POST("/v1/messages", h.ClaudeMessages)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		bodyResetStr := strconv.FormatInt(ojson.Get(rec.Body.String(), "error.resets_at").Int(), 10)
		if rec.Header().Get("Anthropic-Ratelimit-Unified-Reset") != bodyResetStr ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-7d-Reset") != bodyResetStr ||
			rec.Header().Get("Anthropic-Ratelimit-Unified-5h-Reset") != midResetStr {
			t.Fatalf("expected multi-window latest reset header (7d) and unified reset reconciled to %s while preserving 5h=%s, got %v", bodyResetStr, midResetStr, rec.Header())
		}
	})
}
