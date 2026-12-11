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
	if len(frames) != 2 || !frames[0].ObservedAt.Equal(at) || frames[0].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "3600" || frames[1].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "7200" || frames[1].Headers.Get("X-Codex-Primary-Used-Percent") != "" {
		t.Fatal("reset-only frame lost its original receipt or synthesized usage")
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
			if len(frames) != 2 || !frames[0].ObservedAt.Equal(at) || !frames[1].ObservedAt.After(at) || frames[0].Headers.Get(resetKey) != resetValue || frames[1].Headers.Get("X-Codex-Primary-Used-Percent") != "100" {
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
	if len(frames) != 2 || !frames[0].ObservedAt.Equal(at) || !frames[1].ObservedAt.After(at) || frames[1].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "" {
		t.Fatal("new exhaustion inherited an already-passed reset")
	}
}

func TestQuotaWindowHistoryHonorsExplicitResetWithoutDuration(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Reset-After-Seconds": {"7200"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 2 || !frames[0].ObservedAt.Equal(at) || !frames[1].ObservedAt.After(at) || frames[1].Headers.Get("X-Codex-Primary-Reset-After-Seconds") != "7200" {
		t.Fatal("explicit new reset was ignored because duration was absent")
	}
}

func TestQuotaWindowHistoryRecoveryWithoutResetIsNotExhaustion(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	at := time.Now().Add(-time.Minute)
	SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}, at)
	MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Window-Minutes": {"300"}})
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) != 2 || frames[1].Headers.Get("X-Codex-Primary-Used-Percent") != "20" {
		t.Fatal("healthy usage-only frame retained old exhaustion")
	}
}

func TestQuotaWindowHistoryIsBoundedAndPreservesOriginalFrames(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	holder := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	base := time.Now().Truncate(time.Second)
	for i := 0; i < 100; i++ {
		headers := http.Header{"X-Codex-Primary-Used-Percent": {"30"}}
		if i%3 == 0 {
			headers.Set("X-Codex-Primary-Window-Minutes", "300")
		}
		if i%3 == 1 {
			headers.Set("X-Codex-Primary-Reset-After-Seconds", "3600")
		}
		holder.recordQuotaWindows(headers, base.Add(time.Duration(i)*time.Second))
	}
	frames := GetQuotaWindowObservations(ctx)
	if len(frames) > 3 {
		t.Fatalf("unbounded retained history: %d", len(frames))
	}
	for i, frame := range frames {
		if frame.Headers.Get("X-Codex-Primary-Used-Percent") != "30" {
			t.Fatal("history synthesized usage")
		}
		if i > 0 && frame.ObservedAt.Before(frames[i-1].ObservedAt) {
			t.Fatal("frames not ordered by original receipt")
		}
	}
	if !frames[len(frames)-1].ObservedAt.Equal(base.Add(99 * time.Second)) {
		t.Fatal("latest usage lost")
	}
	frames[len(frames)-1].Headers.Set("X-Codex-Primary-Used-Percent", "100")
	if GetQuotaWindowObservations(ctx)[len(frames)-1].Headers.Get("X-Codex-Primary-Used-Percent") != "30" {
		t.Fatal("history exposes mutable frames")
	}
}

func TestQuotaWindowHistoryDenialBasisRemainsBounded(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	holder := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	frames := []http.Header{
		{"X-Codex-Primary-Used-Percent": {"20"}},
		{"X-Codex-Primary-Window-Minutes": {"300"}},
		{"X-Codex-Primary-Reset-After-Seconds": {"30"}},
		{"X-Codex-Allowed": {"false"}},
	}
	for cycle := 0; cycle < 100; cycle++ {
		for i, h := range frames {
			holder.recordQuotaWindows(h, base.Add(time.Duration(cycle*4+i)*time.Second))
		}
		if got := len(GetQuotaWindowObservations(ctx)); got > 11 {
			t.Fatalf("history grew to %d frames", got)
		}
	}
	original := GetQuotaWindowObservations(ctx)
	holder.recordQuotaWindows(http.Header{"X-Codex-Primary-Used-Percent": {"30"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}, base.Add(400*time.Second))
	retained := GetQuotaWindowObservations(ctx)
	if len(retained) != len(original)+1 {
		t.Fatal("full update discarded the original denial basis")
	}
	holder.recordQuotaWindows(http.Header{"X-Codex-Allowed": {"true"}}, base.Add(401*time.Second))
	if len(GetQuotaWindowObservations(ctx)) != 2 {
		t.Fatal("new status retained old denial history")
	}
	SetResponseHeaders(ctx, http.Header{"Retry-After": {"30"}})
	if len(GetQuotaWindowObservations(ctx)) != 0 {
		t.Fatal("replacement response retained status history")
	}
}
