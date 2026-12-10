package logging

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestQuotaWindowHistorySurvivesPartialFramesAndIsolatesAttempts(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	full := http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}
	SetResponseHeadersAt(ctx, full, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Reset-After-Seconds": {"7200"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 1 || !frames[0].ObservedAt.Equal(at) || frames[0].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "3600" {
		t.Fatal("partial frame changed complete history")
	}
	frames[0].Headers.Set("X-Codex-Primary-Used-Percent", "20")
	if GetQuotaWindowObservations(ctx)[0].Headers.Get("X-Codex-Primary-Used-Percent") != "100" {
		t.Fatal("history getter exposed mutable headers")
	}
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"NaN"}, "X-Codex-Primary-Window-Minutes": {"300"}})
	if GetQuotaWindowObservations(ctx)[0].Headers.Get("X-Codex-Primary-Used-Percent") != "100" {
		t.Fatal("invalid frame erased valid usage")
	}
	if len(GetQuotaWindowObservations(WithFreshResponseHeadersHolder(ctx))) != 0 {
		t.Fatal("new attempt inherited quota history")
	}
	SetResponseHeaders(ctx, http.Header{"Retry-After": {"30"}})
	if len(GetQuotaWindowObservations(ctx)) != 0 {
		t.Fatal("replacement response retained prior history")
	}
}
