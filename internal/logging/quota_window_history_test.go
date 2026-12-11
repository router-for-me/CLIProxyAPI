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

func TestQuotaWindowHistoryRepeatedExhaustionKeepsResetAndReceipt(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(map[bool]string{false: "absolute", true: "relative"}[relative], func(t *testing.T) {
			ctx := WithResponseHeadersHolder(context.Background())
			at := time.Now().Add(-time.Minute)
			headers := http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}}
			resetKey, resetValue := "X-Codex-Primary-Reset-At", "1893456000"
			if relative {
				resetKey, resetValue = "X-Codex-Primary-Reset-After-Seconds", "3600"
			}
			headers.Set(resetKey, resetValue)
			SetResponseHeadersAt(ctx, headers, at)
			MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
			frames := GetQuotaWindowObservations(ctx)
			if len(frames) != 1 || !frames[0].ObservedAt.Equal(at) || !frames[0].ExhaustedAt.After(at) || frames[0].Headers.Get(resetKey) != resetValue {
				t.Fatal("usage-only exhaustion erased complete reset or refreshed receipt")
			}
			MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Window-Minutes": {"300"}, resetKey: {resetValue}})
			if GetQuotaWindowObservations(ctx)[0].Headers.Get("X-Codex-Primary-Used-Percent") != "20" {
				t.Fatal("complete recovery ignored")
			}
		})
	}
}

func TestQuotaWindowHistoryDoesNotReuseAlreadyPassedReset(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"30"}}, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 1 || frames[0].ObservedAt.Equal(at) || frames[0].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "" {
		t.Fatal("new exhaustion inherited an already-passed reset")
	}
}

func TestQuotaWindowHistoryHonorsExplicitResetWithoutDuration(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Reset-After-Seconds": {"7200"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 1 || !frames[0].ObservedAt.Equal(at) || !frames[0].UpdatedAt.After(at) || frames[0].UpdateHeaders.Get("X-Codex-Primary-Reset-After-Seconds") != "7200" {
		t.Fatal("explicit new reset was ignored because duration was absent")
	}
}

func TestQuotaWindowHistoryRecoveryWithoutResetIsNotExhaustion(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Window-Minutes": {"300"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 1 || frames[0].Headers.Get("X-Codex-Primary-Used-Percent") != "20" || !frames[0].ExhaustedAt.IsZero() {
		t.Fatal("healthy usage-only frame retained old exhaustion")
	}
}
