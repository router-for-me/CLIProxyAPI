package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// quotaCooldownErr mimics the auth manager's all-credentials-cooling error.
type quotaCooldownErr struct {
	quota   bool
	retryIn int
}

func (e quotaCooldownErr) Error() string         { return "cooling down" }
func (e quotaCooldownErr) IsModelCooldown() bool { return true }
func (e quotaCooldownErr) IsQuotaCooldown() bool { return e.quota }
func (e quotaCooldownErr) SafeResponseHeaders() http.Header {
	h := http.Header{}
	h.Set("Retry-After", strconv.Itoa(e.retryIn))
	return h
}

func TestAlignUsageLimitResetUsesTrustedEarliestDeadline(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	// Body of the last credential tried: resets in 14h on a weekly window.
	body := []byte(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":1800050400,"resets_in_seconds":50400,"limit_window_minutes":10080}}`)
	err := coreauth.NewModelCooldownError("gpt-6-luna", "codex", 2*time.Hour)

	got := alignUsageLimitReset(http.StatusTooManyRequests, body, err, now)

	if v := ojson.GetBytes(got, "error.resets_at").Int(); v != now.Unix()+7200 {
		t.Fatalf("resets_at = %d, want earliest %d; body %s", v, now.Unix()+7200, got)
	}
	if v := ojson.GetBytes(got, "error.resets_in_seconds").Int(); v != 7200 {
		t.Fatalf("resets_in_seconds = %d, want 7200", v)
	}
	if ojson.GetBytes(got, "error.limit_window_minutes").Exists() {
		t.Fatalf("window of another credential must be dropped: %s", got)
	}
	if v := ojson.GetBytes(got, "error.plan_type").String(); v != "plus" {
		t.Fatalf("plan_type = %q, want preserved", v)
	}
}

func TestAlignUsageLimitResetMarksQuotaCooldown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"error":{"code":"model_cooldown","message":"All credentials for model gpt-6-luna are cooling down","reset_seconds":7200}}`)

	got := alignUsageLimitReset(http.StatusTooManyRequests, body, quotaCooldownErr{quota: true, retryIn: 7200}, now)

	if v := ojson.GetBytes(got, "error.type").String(); v != "usage_limit_reached" {
		t.Fatalf("type = %q, want usage_limit_reached; body %s", v, got)
	}
	if v := ojson.GetBytes(got, "error.resets_at").Int(); v != now.Unix()+7200 {
		t.Fatalf("resets_at = %d, want %d", v, now.Unix()+7200)
	}
	if v := ojson.GetBytes(got, "error.code").String(); v != "model_cooldown" {
		t.Fatalf("code = %q, want preserved", v)
	}
}

func TestAlignUsageLimitResetLeavesOtherErrorsAlone(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cooldown := []byte(`{"error":{"code":"model_cooldown","message":"cooling down"}}`)
	cases := []struct {
		name   string
		status int
		body   []byte
		err    error
	}{
		{"transient cooldown is not a usage limit", http.StatusTooManyRequests, cooldown, quotaCooldownErr{quota: false, retryIn: 30}},
		{"no trusted deadline", http.StatusTooManyRequests, []byte(`{"error":{"type":"usage_limit_reached","resets_at":1}}`), errors.New("upstream")},
		{"not a 429", http.StatusServiceUnavailable, cooldown, quotaCooldownErr{quota: true, retryIn: 30}},
		{"other error type", http.StatusTooManyRequests, []byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`), quotaCooldownErr{quota: true, retryIn: 30}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := alignUsageLimitReset(tc.status, tc.body, tc.err, now); string(got) != string(tc.body) {
				t.Fatalf("body changed: %s", got)
			}
		})
	}
}
