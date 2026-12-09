package logging

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestWithFreshResponseHeadersHolderIsolatesAttempts(t *testing.T) {
	requestCtx := WithResponseHeadersHolder(context.Background())
	SetResponseHeaders(requestCtx, http.Header{"X-Upstream-Attempt": []string{"request"}})

	firstAttemptCtx := WithFreshResponseHeadersHolder(requestCtx)
	if headers := GetResponseHeaders(firstAttemptCtx); len(headers) != 0 {
		t.Fatalf("fresh attempt inherited request headers: %#v", headers)
	}
	SetResponseHeaders(firstAttemptCtx, http.Header{"X-Upstream-Attempt": []string{"first"}})

	secondAttemptCtx := WithFreshResponseHeadersHolder(firstAttemptCtx)
	if headers := GetResponseHeaders(secondAttemptCtx); len(headers) != 0 {
		t.Fatalf("second attempt inherited first attempt headers: %#v", headers)
	}
	SetResponseHeaders(secondAttemptCtx, http.Header{"X-Upstream-Attempt": []string{"second"}})

	if got := GetResponseHeaders(requestCtx).Get("X-Upstream-Attempt"); got != "request" {
		t.Fatalf("request holder = %q, want request", got)
	}
	if got := GetResponseHeaders(firstAttemptCtx).Get("X-Upstream-Attempt"); got != "first" {
		t.Fatalf("first attempt holder = %q, want first", got)
	}
	if got := GetResponseHeaders(secondAttemptCtx).Get("X-Upstream-Attempt"); got != "second" {
		t.Fatalf("second attempt holder = %q, want second", got)
	}
}

func TestResponseHeaderReceiptTimesStayWithTheirOwnEvent(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	SetResponseHeaders(ctx, http.Header{"X-Codex-Primary-Reset-After-Seconds": {"5"}})
	holder := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	old := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	holder.mu.Lock()
	holder.observed["X-Codex-Primary-Reset-After-Seconds"] = old
	holder.mu.Unlock()
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Secondary-Reset-After-Seconds": {"60"}})
	headers, times := GetResponseHeaderObservations(ctx)
	if headers.Get("X-Codex-Primary-Reset-After-Seconds") != "5" || !times["X-Codex-Primary-Reset-After-Seconds"].Equal(old) || !times["X-Codex-Secondary-Reset-After-Seconds"].After(old) {
		t.Fatal("unrelated event moved the original receipt time")
	}
	delete(times, "X-Codex-Primary-Reset-After-Seconds")
	_, again := GetResponseHeaderObservations(ctx)
	if !again["X-Codex-Primary-Reset-After-Seconds"].Equal(old) {
		t.Fatal("receipt metadata is mutable through getter")
	}
}
