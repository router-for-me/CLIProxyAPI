package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func codexUsageSignals(primaryReset, secondaryReset time.Time, primaryUsed, secondaryUsed string) map[string]string {
	return map[string]string{
		"X-Codex-Plan-Type":                "pro",
		"X-Codex-Primary-Used-Percent":     primaryUsed,
		"X-Codex-Primary-Window-Minutes":   "300",
		"X-Codex-Primary-Reset-At":         strconv.FormatInt(primaryReset.Unix(), 10),
		"X-Codex-Secondary-Used-Percent":   secondaryUsed,
		"X-Codex-Secondary-Window-Minutes": "10080",
		"X-Codex-Secondary-Reset-At":       strconv.FormatInt(secondaryReset.Unix(), 10),
	}
}

func getCodexUsage(t *testing.T, server *Server, path, apiKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

var codexUsagePaths = []string{"/backend-api/wham/usage", "/api/codex/usage"}

func TestCodexUsageRequiresClientAPIKey(t *testing.T) {
	server := newTestServer(t)
	for _, path := range codexUsagePaths {
		for _, key := range []string{"", "wrong-key"} {
			if rec := getCodexUsage(t, server, path, key); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s key %q: status = %d, want 401; body=%s", path, key, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestCodexUsageWithoutQuotaDataReturnsNullLimits(t *testing.T) {
	server := newTestServer(t)
	// A fresh Codex credential and a Claude credential with quota data must
	// both be ignored.
	registerOAuthUsageAuth(t, server, &auth.Auth{ID: "codex-fresh", Provider: "codex"})
	now := time.Now()
	registerOAuthUsageAuth(t, server, &auth.Auth{ID: "claude-a", Provider: "claude", Quota: auth.QuotaState{
		ObservedAt: now, Signals: claudeUsageSignals(now.Add(time.Hour), now.Add(48*time.Hour), "0.5", "0.5"),
	}})

	for _, path := range codexUsagePaths {
		rec := getCodexUsage(t, server, path, "test-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body=%s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.Bytes()
		if got := ojson.GetBytesNoCopy(body, "plan_type").String(); got != "unknown" {
			t.Fatalf("%s: plan_type = %q, want unknown; body=%s", path, got, body)
		}
		if value := ojson.GetBytesNoCopy(body, "rate_limit"); value.Type != ojson.Null {
			t.Fatalf("%s: rate_limit = %s, want null", path, value.Raw)
		}
	}
}

func TestCodexUsageReportsPreferredCodexCredential(t *testing.T) {
	server := newTestServer(t)
	now := time.Now()
	soonWeekly := now.Add(30 * time.Hour).Truncate(time.Second)
	primaryReset := now.Add(2 * time.Hour).Truncate(time.Second)
	registerOAuthUsageAuth(t, server, &auth.Auth{ID: "codex-late", Provider: "codex", Quota: auth.QuotaState{
		ObservedAt: now, Signals: codexUsageSignals(now.Add(time.Hour), now.Add(5*24*time.Hour), "90", "90"),
	}})
	soon := codexUsageSignals(primaryReset, soonWeekly, "8", "41.4")
	soon["X-Codex-Credits-Has-Credits"] = "true"
	soon["X-Codex-Credits-Unlimited"] = "false"
	soon["X-Codex-Credits-Balance"] = "12.5"
	registerOAuthUsageAuth(t, server, &auth.Auth{ID: "codex-soon", Provider: "codex", Quota: auth.QuotaState{
		ObservedAt: now.Add(-time.Minute), Signals: soon,
	}})

	rec := getCodexUsage(t, server, "/backend-api/wham/usage", "test-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	checks := map[string]int64{
		"rate_limit.primary_window.used_percent":           8,
		"rate_limit.primary_window.limit_window_seconds":   300 * 60,
		"rate_limit.primary_window.reset_at":               primaryReset.Unix(),
		"rate_limit.secondary_window.used_percent":         41,
		"rate_limit.secondary_window.limit_window_seconds": 10080 * 60,
		"rate_limit.secondary_window.reset_at":             soonWeekly.Unix(),
	}
	for path, want := range checks {
		if got := ojson.GetBytesNoCopy(body, path).Int(); got != want {
			t.Fatalf("%s = %d, want %d; body=%s", path, got, want, body)
		}
	}
	if got := ojson.GetBytesNoCopy(body, "rate_limit.primary_window.reset_after_seconds").Int(); got <= 0 || got > int64(2*time.Hour/time.Second) {
		t.Fatalf("primary reset_after_seconds = %d, want within (0, 7200]", got)
	}
	if got := ojson.GetBytesNoCopy(body, "plan_type").String(); got != "pro" {
		t.Fatalf("plan_type = %q, want pro", got)
	}
	if !ojson.GetBytesNoCopy(body, "rate_limit.allowed").Bool() || ojson.GetBytesNoCopy(body, "rate_limit.limit_reached").Bool() {
		t.Fatalf("rate_limit flags = %s, want allowed", ojson.GetBytesNoCopy(body, "rate_limit").Raw)
	}
	if got := ojson.GetBytesNoCopy(body, "credits.balance").String(); got != "12.5" {
		t.Fatalf("credits.balance = %q, want 12.5; body=%s", got, body)
	}
	if !ojson.GetBytesNoCopy(body, "credits.has_credits").Bool() {
		t.Fatalf("credits.has_credits = false, want true")
	}
}

func TestCodexUsagePayloadElapsedWindowsAndPlanFallback(t *testing.T) {
	now := time.Now()
	signals := codexUsageSignals(now.Add(-time.Minute), now.Add(-time.Minute), "100", "100")
	delete(signals, "X-Codex-Plan-Type")
	signals["X-Codex-Limit-Reached"] = "true"
	codex := &auth.Auth{ID: "codex-a", Provider: "codex", Status: auth.StatusActive,
		Attributes: map[string]string{"plan_type": "Plus"},
		Quota:      auth.QuotaState{ObservedAt: now.Add(-time.Hour), Signals: signals},
	}
	payload := codexUsagePayload([]*auth.Auth{codex}, now)
	if payload["plan_type"] != "plus" {
		t.Fatalf("plan_type = %v, want plus", payload["plan_type"])
	}
	rateLimit, ok := payload["rate_limit"].(gin.H)
	if !ok {
		t.Fatalf("rate_limit = %#v", payload["rate_limit"])
	}
	// Both windows rolled over after the snapshot, so the stale
	// limit-reached flag must not block the client.
	if rateLimit["limit_reached"] != false || rateLimit["allowed"] != true {
		t.Fatalf("rate_limit flags = %#v, want allowed", rateLimit)
	}
	// The next reset of an elapsed window is unknown, so it is left out.
	if _, ok := rateLimit["primary_window"]; ok {
		t.Fatalf("elapsed primary_window = %#v, want omitted", rateLimit["primary_window"])
	}
}

func TestCodexUsagePayloadKeepsUpstreamDisallowed(t *testing.T) {
	now := time.Now()
	signals := codexUsageSignals(now.Add(time.Hour), now.Add(48*time.Hour), "40", "60")
	signals["X-Codex-Allowed"] = "false"
	signals["X-Codex-Limit-Reached"] = "false"
	codex := &auth.Auth{ID: "codex-a", Provider: "codex", Status: auth.StatusActive, Quota: auth.QuotaState{
		ObservedAt: now, Signals: signals,
	}}
	rateLimit, ok := codexUsagePayload([]*auth.Auth{codex}, now)["rate_limit"].(gin.H)
	if !ok || rateLimit["allowed"] != false || rateLimit["limit_reached"] != false {
		t.Fatalf("rate_limit = %#v, want allowed=false, limit_reached=false", rateLimit)
	}
}

func TestCodexUsagePayloadReportsReachedLimit(t *testing.T) {
	now := time.Now()
	codex := &auth.Auth{ID: "codex-a", Provider: "codex", Status: auth.StatusActive, Quota: auth.QuotaState{
		ObservedAt: now, Signals: codexUsageSignals(now.Add(time.Hour), now.Add(48*time.Hour), "100", "60"),
	}}
	rateLimit, ok := codexUsagePayload([]*auth.Auth{codex}, now)["rate_limit"].(gin.H)
	if !ok || rateLimit["limit_reached"] != true || rateLimit["allowed"] != false {
		t.Fatalf("rate_limit = %#v, want limit reached", rateLimit)
	}
}

func TestCodexUsagePayloadNearLimitStaysAllowed(t *testing.T) {
	now := time.Now()
	codex := &auth.Auth{ID: "codex-a", Provider: "codex", Status: auth.StatusActive, Quota: auth.QuotaState{
		ObservedAt: now, Signals: codexUsageSignals(now.Add(time.Hour), now.Add(48*time.Hour), "99.6", "60"),
	}}
	rateLimit, ok := codexUsagePayload([]*auth.Auth{codex}, now)["rate_limit"].(gin.H)
	if !ok || rateLimit["limit_reached"] != false || rateLimit["allowed"] != true {
		t.Fatalf("rate_limit = %#v, want allowed below 100%%", rateLimit)
	}
	if used := rateLimit["primary_window"].(gin.H)["used_percent"]; used != int64(100) {
		t.Fatalf("primary used_percent = %v, want 100", used)
	}
}
