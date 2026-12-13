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
	"github.com/MoeForge/moego/regexp"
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
			if !strings.Contains(message, "cooling down") || !strings.Contains(message, "(reset after "+tt.retryAfter+")") {
				t.Fatalf("error.message = %q, want cooldown message with (reset after %s)", message, tt.retryAfter)
			}
			if strings.Contains(message, "retry after") {
				t.Fatalf("error.message = %q, must not label proxy cooldown as retry after", message)
			}
			wantSeconds, _ := strconv.ParseInt(recorder.Header().Get("Retry-After"), 10, 64)
			if got, ok := t3ResetSeconds(message); !ok || got != wantSeconds {
				t.Fatalf("T3 reset = %ds (parsed=%v), want Retry-After %ds (message %q)", got, ok, wantSeconds, message)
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
	if !strings.Contains(message, "cooling down") || !strings.Contains(message, "(reset after 2h17m30s)") {
		t.Fatalf("SSE error.message = %q, want cooldown message with (reset after 2h17m30s)", message)
	}
	if strings.Contains(message, "retry after") {
		t.Fatalf("SSE error.message = %q, must not label proxy cooldown as retry after", message)
	}
	if got, ok := t3ResetSeconds(message); !ok || got != 8250 {
		t.Fatalf("T3 reset = %ds (parsed=%v), want 8250s (message %q)", got, ok, message)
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
	if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); !strings.Contains(got, "(reset after 1m1s)") || strings.Contains(got, "retry after") {
		t.Fatalf("error.message = %q, want trusted reset delay without retry after", got)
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
			if !strings.Contains(message, "upstream quota exceeded") || !strings.Contains(message, "(reset after "+(time.Duration(seconds)*time.Second).String()+")") {
				t.Fatalf("error.message = %q, want upstream cause and retry hint matching Retry-After %d", message, seconds)
			}
			if strings.Contains(message, "retry after") {
				t.Fatalf("error.message = %q, must not label proxy cooldown as retry after", message)
			}
		})
	}
}

// T3 Code parses the Claude CLI result text for a 429, which is
// "API Error: Request rejected (429) · " followed by error.message. These are
// its patterns, verbatim and in the order it applies them.
const t3CLIResultPrefix = "API Error: Request rejected (429) · All credentials for model "

var (
	t3CooldownPattern          = regexp.MustCompile(`^API Error: Request rejected \(429\) \x{00B7} All credentials for model [^\s()]+ are cooling down(?: via provider [^\s()]+)? \(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)
	t3CooldownLastErrorPattern = regexp.MustCompile(`^API Error: Request rejected \(429\) \x{00B7} All credentials for model [^\s()]+ are cooling down(?: via provider [^\s()]+)? \(last error: [\s\S]*\) \(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)$`)
	t3GenericResetPattern      = regexp.MustCompile(`\(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)
)

// t3ResetSeconds returns the reset delay T3 Code derives from error.message.
func t3ResetSeconds(message string) (int64, bool) {
	result := "API Error: Request rejected (429) · " + message
	var match []string
	if strings.HasPrefix(result, t3CLIResultPrefix) {
		if match = t3CooldownPattern.FindStringSubmatch(result); match == nil {
			match = t3CooldownLastErrorPattern.FindStringSubmatch(result)
		}
	} else {
		match = t3GenericResetPattern.FindStringSubmatch(result)
	}
	if match == nil {
		return 0, false
	}
	var total int64
	for i, unit := range []int64{3600, 60, 1} {
		if value, errParse := strconv.ParseInt(match[i+1], 10, 64); errParse == nil {
			total += value * unit
		}
	}
	return total, total > 0
}

func TestClaudeCooldownMessageIsT3ParsableForAnyModelName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name      string
		model     string
		provider  string
		wantModel string
	}{
		{name: "plain", model: "claude-opus-5-5", wantModel: "claude-opus-5-5"},
		{name: "thinking suffix", model: "claude-opus-5-5(high)", wantModel: "claude-opus-5-5[high]"},
		{name: "alias with spaces", model: "my opus alias", wantModel: "my_opus_alias"},
		{name: "empty model", model: "", wantModel: "requested_model"},
		{name: "via provider", model: "claude-opus-5-5(8192)", provider: "claude", wantModel: "claude-opus-5-5[8192]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{})
			handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
				StatusCode: http.StatusTooManyRequests,
				Error:      coreauth.NewModelCooldownError(tt.model, tt.provider, 3*time.Hour+16*time.Minute+16*time.Second),
			})
			message := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String()
			if !strings.HasPrefix(message, "All credentials for model "+tt.wantModel+" are cooling down") {
				t.Fatalf("error.message = %q, want model shown as %q", message, tt.wantModel)
			}
			if got, ok := t3ResetSeconds(message); !ok || got != 11776 {
				t.Fatalf("T3 reset = %ds (parsed=%v), want 11776s (message %q)", got, ok, message)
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

				// T3 Code derives the usage-limit reset time (and auto-resume) by
				// parsing this message; keep the "(reset after ...)" suffix in
				// sync with Retry-After.
				message := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String()
				if got, ok := t3ResetSeconds(message); !ok || got != seconds {
					t.Fatalf("T3 reset = %ds (parsed=%v), want Retry-After %ds (message %q)", got, ok, seconds, message)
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
	wantMessage := "Rate limit reached. Your quota will reset after 2h. (reset after 17m4s)"
	if got := ojson.GetBytesNoCopy(recorder.Body.Bytes(), "error.message").String(); got != wantMessage {
		t.Fatalf("error.message = %q, want %q", got, wantMessage)
	}
}
