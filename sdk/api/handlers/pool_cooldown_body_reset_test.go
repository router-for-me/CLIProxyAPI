package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type poolBodyResetStatusError struct {
	body       string
	retryAfter time.Duration
}

func (e poolBodyResetStatusError) StatusCode() int { return http.StatusTooManyRequests }
func (e poolBodyResetStatusError) Error() string   { return e.body }
func (e poolBodyResetStatusError) RetryAfter() *time.Duration {
	d := e.retryAfter
	return &d
}

type poolBodyResetExecutor struct {
	errs map[string]error
}

func (e *poolBodyResetExecutor) Identifier() string { return "claude" }

func (e *poolBodyResetExecutor) Execute(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	return coreexecutor.Response{}, e.errs[auth.ID]
}

func (e *poolBodyResetExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "not implemented"}
}

func (e *poolBodyResetExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *poolBodyResetExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "not implemented"}
}

func (e *poolBodyResetExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "not implemented"}
}

// TestPoolCooldownTerminalErrorBodyCarriesPoolEarliestResetThroughHandler drives
// a real Manager so the terminal error is a genuine poolCooldownTerminalError,
// then checks the HTTP body written by WriteErrorResponse.
func TestPoolCooldownTerminalErrorBodyCarriesPoolEarliestResetThroughHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "claude-sonnet-4-6-pool-body-reset"
	now := time.Now()
	shortHint := 90 * time.Minute
	longHint := 3 * time.Hour
	body := func(d time.Duration) string {
		return `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":` +
			strconv.FormatInt(now.Add(d).Unix(), 10) + `,"resets_in_seconds":` + strconv.FormatInt(int64(d.Seconds()), 10) + `}}`
	}
	exec := &poolBodyResetExecutor{errs: map[string]error{
		"pool-body-a": poolBodyResetStatusError{body: body(shortHint), retryAfter: shortHint},
		"pool-body-b": poolBodyResetStatusError{body: body(longHint), retryAfter: longHint},
	}}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(2, 30*time.Second, 0)
	manager.RegisterExecutor(exec)
	for _, id := range []string{"pool-body-a", "pool-body-b"} {
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		authID := id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
			ID: id, Provider: "claude", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "key-" + id},
		}); errReg != nil {
			t.Fatalf("Register(%s): %v", id, errReg)
		}
	}

	handler := NewBaseAPIHandlers(nil, manager)
	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "claude", model, []byte(`{"model":"`+model+`"}`), "")
	if errMsg == nil || errMsg.Error == nil {
		t.Fatal("expected terminal 429 error message")
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	handler.WriteErrorResponse(c, errMsg)

	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	retryAfter, errParse := strconv.Atoi(recorder.Header().Get("Retry-After"))
	if errParse != nil {
		t.Fatalf("Retry-After = %q", recorder.Header().Get("Retry-After"))
	}
	got := recorder.Body.String()
	resetsIn := ojson.Get(got, "error.resets_in_seconds").Int()
	if want := int64(shortHint.Seconds()); resetsIn > want || resetsIn < want-10 {
		t.Fatalf("resets_in_seconds = %d, want about %d (pool earliest); body=%s", resetsIn, want, got)
	}
	resetsAt := ojson.Get(got, "error.resets_at").Int()
	if want := now.Add(shortHint).Unix(); resetsAt < want-10 || resetsAt > want+10 {
		t.Fatalf("resets_at = %d, want about %d; body=%s", resetsAt, want, got)
	}
	// WriteErrorResponse computes the Retry-After header before the body, so the
	// header can exceed the body value by one when a whole-second boundary falls
	// between the two clock reads. Exact ceil is pinned by the auth unit tests.
	if d := int64(retryAfter) - resetsIn; d != 0 && d != 1 {
		t.Fatalf("Retry-After %d and body resets_in_seconds %d differ by %d, want 0 or 1", retryAfter, resetsIn, d)
	}
	if ojson.Get(got, "error.type").String() != "usage_limit_reached" {
		t.Fatalf("type changed; body=%s", got)
	}
}
