package executor

import (
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const codexRouteRateLimitBody = `{"error":{"type":"rate_limit_error","code":"route_rate_limit_exceeded","message":"Rate limit exceeded"}}`

func assertCodexRouteRateLimitTransient(t *testing.T, err error, wantRetryAfter time.Duration) {
	t.Helper()
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v, want 429", err)
	}
	var transient cliproxyexecutor.TransientRateLimitError
	if !errors.As(err, &transient) || transient == nil || !transient.IsTransientRateLimit() {
		t.Fatalf("route rate limit must be transient, err=%v", err)
	}
	var scoped interface{ IsCredentialScoped() bool }
	if errors.As(err, &scoped) && scoped.IsCredentialScoped() {
		t.Fatalf("route rate limit must not be credential scoped, err=%v", err)
	}
	var retry interface{ RetryAfter() *time.Duration }
	if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != wantRetryAfter {
		t.Fatalf("RetryAfter = %v, want %s", retry.RetryAfter(), wantRetryAfter)
	}
}

func TestCodexRouteRateLimitHTTPIsTransient(t *testing.T) {
	err := newCodexStatusErrWithHeaders(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"11"}},
		[]byte(codexRouteRateLimitBody),
	)
	assertCodexRouteRateLimitTransient(t, err, 11*time.Second)
}

func TestCodexRouteRateLimitWebsocketIsTransient(t *testing.T) {
	payload := `{"type":"error","status":429,"headers":{"Retry-After":"11"},"error":{"type":"rate_limit_error","code":"route_rate_limit_exceeded","message":"Rate limit exceeded"}}`
	err, ok := parseCodexWebsocketError([]byte(payload))
	if !ok {
		t.Fatal("route rate limit websocket error was not recognized")
	}
	assertCodexRouteRateLimitTransient(t, err, 11*time.Second)
}

func TestCodexGenericRateLimitRemainsNonTransient(t *testing.T) {
	err := newCodexStatusErr(http.StatusTooManyRequests, []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Too many requests"}}`))
	var transient cliproxyexecutor.TransientRateLimitError
	if errors.As(err, &transient) && transient.IsTransientRateLimit() {
		t.Fatal("generic rate_limit_exceeded must retain its existing handling")
	}
}
