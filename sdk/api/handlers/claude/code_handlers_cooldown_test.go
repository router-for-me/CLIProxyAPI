package claude

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodelease"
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

func TestCodeModeWirePoolResetIsScopedToLeasedMessages(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(&cooldownClaudeTestExecutor{})
	model := t.Name() + "-model"
	scope := codemodelease.Scope{Organization: "fixture", Policy: sha256.Sum256([]byte("fixture policy"))}
	var members []codemodelease.Credential
	for _, wait := range []time.Duration{time.Hour, 2 * time.Hour} {
		id := model + wait.String()
		token := "fixture-" + wait.String()
		deadline := now.Add(wait)
		_, err := manager.Register(coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
			ID: id, Provider: "claude", Status: coreauth.StatusActive, Unavailable: true, NextRetryAfter: deadline,
			Metadata: map[string]any{"organization_uuid": "fixture", "access_token": token, "expired": now.Add(3 * time.Hour).Format(time.RFC3339)},
			Quota: coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: deadline, Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-5h-Status":      "rejected",
				"Anthropic-Ratelimit-Unified-5h-Reset":       strconv.FormatInt(deadline.Unix(), 10),
				"Anthropic-Ratelimit-Unified-Overage-Status": "rejected",
			}},
			LastError: &coreauth.Error{Code: "rate_limit_error", Message: "fixture quota", HTTPStatus: http.StatusTooManyRequests},
		})
		if err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		members = append(members, codemodelease.Credential{ID: codemodelease.CredentialID(id), Scope: scope, Token: codemodelease.Fingerprint(token)})
	}
	leases := codemodelease.NewRegistry()
	id, err := leases.Issue("fixture-caller", members, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	approval, err := leases.Resolve(id, "fixture-caller")
	if err != nil {
		t.Fatal(err)
	}
	handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/messages", handler.ClaudeMessages)
	for _, tc := range []struct {
		name           string
		leased, stream bool
	}{
		{"unleased stream", false, true}, {"leased stream", true, true}, {"leased nonstream", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.leased {
				ctx = manager.WithCodeModeApproval(ctx, approval, func(codemodelease.Credential) bool { return true })
			}
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"fixture"}],"stream":` + strconv.FormatBool(tc.stream) + `}`
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			want, wantRetry := "", ""
			if tc.leased {
				want = "v1;" + scope.Label() + ";" + strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
				wantRetry = "false"
			}
			if got := w.Header().Get(codemodelease.PoolResetHeader); got != want {
				t.Fatalf("reset=%q want %q", got, want)
			}
			if got := w.Header().Get("X-Should-Retry"); got != wantRetry {
				t.Fatalf("retry=%q want %q", got, wantRetry)
			}
		})
	}
}
