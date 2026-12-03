package auth

import (
	"net/http"
	"testing"
	"time"
)

// A sustained provider Retry-After stream (OpenAI capacity rejections ship
// 300s+ hints) must not outlive the operator's transient cooldown intent when
// an explicit hint cap is configured. Without a cap the hint wins verbatim.
func TestTransientHintCapClampsLongRetryAfterHints(t *testing.T) {
	prevSeconds := transientErrorCooldownSeconds.Load()
	prevCap := transientHintCapSeconds.Load()
	t.Cleanup(func() {
		transientErrorCooldownSeconds.Store(prevSeconds)
		transientHintCapSeconds.Store(prevCap)
	})

	now := time.Now()
	hint := 300 * time.Second

	SetTransientErrorCooldownSeconds(15)
	SetTransientHintCapSeconds(0) // legacy: honor the hint verbatim
	got := transientRateLimitRetryAfter(now, &hint, false)
	if d := got.Sub(now); d != hint {
		t.Fatalf("without cap, hint must win verbatim: got %v want %v", d, hint)
	}

	SetTransientHintCapSeconds(15)
	got = transientRateLimitRetryAfter(now, &hint, false)
	if d := got.Sub(now); d != 15*time.Second {
		t.Fatalf("cap must clamp a longer hint: got %v want 15s", d)
	}

	short := 8 * time.Second
	got = transientRateLimitRetryAfter(now, &short, false)
	if d := got.Sub(now); d != short {
		t.Fatalf("cap must not shorten a smaller hint: got %v want %v", d, short)
	}

	SetTransientHintCapSeconds(0)
	zero := time.Duration(0)
	got = transientRateLimitRetryAfter(now, &zero, false)
	if !got.IsZero() {
		t.Fatalf("zero hint must clear the cooldown, got %v", got.Sub(now))
	}
	if transientRateLimitRetryAfter(now, &hint, true) != (time.Time{}) {
		t.Fatal("disable-cooling must bypass the hint entirely")
	}
	_ = http.StatusOK
}
