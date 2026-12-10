package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// stubKiroRefresh keeps the executor's "is it expired" decision but mints the
// new token locally instead of calling the Kiro auth service.
type stubKiroRefresh struct {
	*executor.KiroExecutor
	calls atomic.Int32
}

func (s *stubKiroRefresh) PrepareRequestAuth(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	s.calls.Add(1)
	updated := auth.Clone()
	updated.Metadata["access_token"] = "fresh-access"
	updated.Metadata["expired"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return updated, nil
}

type kiroLimitsRedirect struct {
	target *url.URL
	seen   []string
	auth   []string
}

func (rt *kiroLimitsRedirect) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.seen = append(rt.seen, req.URL.String())
	rt.auth = append(rt.auth, req.Header.Get("Authorization"))
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = rt.target.Scheme, rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func setupKiroLimits(t *testing.T, expired time.Time, upstream http.HandlerFunc) (*Handler, *memoryAuthStore, *stubKiroRefresh, *kiroLimitsRedirect) {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	rt := &kiroLimitsRedirect{target: target}
	refresher := &stubKiroRefresh{KiroExecutor: executor.NewKiroExecutor(&config.Config{})}

	prevPreparer, prevClient := newKiroLimitsPreparer, newKiroLimitsClient
	newKiroLimitsPreparer = func(*config.Config) coreauth.RequestAuthPreparer { return refresher }
	newKiroLimitsClient = func(*Handler, *coreauth.Auth) *http.Client { return &http.Client{Transport: rt} }
	t.Cleanup(func() { newKiroLimitsPreparer, newKiroLimitsClient = prevPreparer, prevClient })

	store := &memoryAuthStore{}
	manager := coreauth.NewManager(store, nil, nil)
	if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), &coreauth.Auth{
		ID: "kiro-a.json", FileName: "kiro-a.json", Provider: "kiro",
		Metadata: map[string]any{
			"type": "kiro", "access_token": "stale-access", "refresh_token": "refresh",
			"auth_method": "social", "expired": expired.UTC().Format(time.RFC3339),
			"profile_arn": "arn:aws:codewhisperer:eu-central-1:1:profile/X",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), &coreauth.Auth{
		ID: "claude-a.json", FileName: "claude-a.json", Provider: "claude", Metadata: map[string]any{"type": "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	return &Handler{cfg: &config.Config{}, authManager: manager, tokenStore: store}, store, refresher, rt
}

func callKiroLimits(h *Handler, name string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials/kiro-limits?name="+url.QueryEscape(name), nil)
	h.GetKiroLimits(c)
	return rec
}

const kiroLimitsUpstream = `{"nextDateReset":1767225600,"usageBreakdownList":[{"resourceType":"CREDIT",
  "currentUsageWithPrecision":1100.5,"usageLimitWithPrecision":1000,"currentOveragesWithPrecision":150.5,
  "overageCapWithPrecision":500,"nextDateReset":1767225600}]}`

func TestGetKiroLimitsRefreshesExpiredTokenAndPersistsIt(t *testing.T) {
	h, store, refresher, rt := setupKiroLimits(t, time.Now().Add(-time.Hour), func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(kiroLimitsUpstream))
	})
	rec := callKiroLimits(h, "kiro-a.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	for path, want := range map[string]float64{
		"plan_used": 950, "plan_limit": 1000, "remaining_percent": 5, "overage_used": 150.5, "overage_cap": 500,
	} {
		if got := ojson.GetBytes(body, path).Float(); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if got := ojson.GetBytes(body, "reset_at").String(); got != "2026-01-01T00:00:00Z" {
		t.Errorf("reset_at = %q", got)
	}
	if refresher.calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", refresher.calls.Load())
	}
	if len(rt.seen) != 1 || rt.seen[0] != "https://q.eu-central-1.amazonaws.com/" || rt.auth[0] != "Bearer fresh-access" {
		t.Fatalf("upstream calls = %v with auth %v", rt.seen, rt.auth)
	}
	live, _ := h.authManager.GetByID("kiro-a.json")
	if live.Metadata["access_token"] != "fresh-access" {
		t.Errorf("manager kept access_token %v", live.Metadata["access_token"])
	}
	saved, _ := store.List(context.Background())
	persisted := false
	for _, a := range saved {
		if a.ID == "kiro-a.json" && a.Metadata["access_token"] == "fresh-access" {
			persisted = true
		}
	}
	if !persisted {
		t.Error("refreshed token was not persisted to the store")
	}
}

func TestGetKiroLimitsUsesValidTokenWithoutRefresh(t *testing.T) {
	h, _, refresher, rt := setupKiroLimits(t, time.Now().Add(time.Hour), func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(kiroLimitsUpstream))
	})
	if rec := callKiroLimits(h, "kiro-a.json"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if refresher.calls.Load() != 0 || rt.auth[0] != "Bearer stale-access" {
		t.Fatalf("refresh calls = %d, auth = %v", refresher.calls.Load(), rt.auth)
	}
}

func TestGetKiroLimitsErrors(t *testing.T) {
	h, _, _, _ := setupKiroLimits(t, time.Now().Add(time.Hour), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"denied"}`))
	})
	cases := []struct {
		name string
		want int
	}{
		{"", http.StatusBadRequest},
		{"missing.json", http.StatusNotFound},
		{"claude-a.json", http.StatusBadRequest},
		{"kiro-a.json", http.StatusBadGateway},
	}
	for _, tc := range cases {
		rec := callKiroLimits(h, tc.name)
		if rec.Code != tc.want {
			t.Errorf("%q: status = %d, want %d (body %s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		if ojson.GetBytes(rec.Body.Bytes(), "error").String() == "" {
			t.Errorf("%q: response has no error message", tc.name)
		}
	}
}
