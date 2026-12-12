package managementv8

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestDeleteSessionAffinityHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Fallback: &coreauth.FillFirstSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	manager := coreauth.NewManager(nil, selector, nil)
	authA := &coreauth.Auth{ID: "claude-a.json", FileName: "claude-a.json", Provider: "claude", Status: coreauth.StatusActive}
	if _, errReg := manager.Register(context.Background(), authA); errReg != nil {
		t.Fatal(errReg)
	}
	authA.EnsureIndex()

	h := NewHandler(manager)
	engine := gin.New()
	engine.DELETE("/v8/management/routing/session-affinity", h.DeleteSessionAffinity)

	doDelete := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/v8/management/routing/session-affinity"+query, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	// Missing parameters -> 400.
	if rec := doDelete(""); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty query status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	// Empty session_id -> 400.
	if rec := doDelete("?session_id="); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty session_id status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	// Control characters or oversized session_id -> 400.
	if rec := doDelete("?session_id=%0a"); rec.Code != http.StatusBadRequest {
		t.Fatalf("control-char session_id status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doDelete("?session_id=" + strings.Repeat("a", 257)); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized session_id status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	// Empty auth_index -> 400.
	if rec := doDelete("?auth_index="); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty auth_index status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	// Mutually exclusive parameters -> 400.
	if rec := doDelete("?session_id=abc&auth_index=" + authA.Index); rec.Code != http.StatusBadRequest {
		t.Fatalf("both session_id and auth_index status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doDelete("?session_id=abc&name=claude-a.json"); rec.Code != http.StatusBadRequest {
		t.Fatalf("both session_id and name status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	// Unknown credential -> 404.
	if rec := doDelete("?auth_index=missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing auth_index status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doDelete("?name=missing.json"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing name status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	// Idempotent 200 when session_id has no binding.
	rec := doDelete("?session_id=unbound-session")
	if rec.Code != http.StatusOK {
		t.Fatalf("unbound session status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal response failed: %v", errUnmarshal)
	}
	if payload["status"] != "ok" || payload["active"] != true || payload["removed"] != float64(0) {
		t.Fatalf("unexpected unbound response: %#v", payload)
	}

	// Bind a session and release via credential name.
	opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"metadata":{"user_id":"user_1_session_aaaaaaaa-1111-2222-3333-444444444444"}}`),
	}
	if _, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", opts, []*coreauth.Auth{authA}); errPick != nil {
		t.Fatalf("Pick failed: %v", errPick)
	}
	rec = doDelete("?name=claude-a.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("release by name status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	payload = nil
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal response failed: %v", errUnmarshal)
	}
	if payload["status"] != "ok" || payload["auth_index"] != authA.Index || payload["removed"] != float64(1) {
		t.Fatalf("unexpected release-by-name response: %#v", payload)
	}

	// When session affinity is inactive (bare FillFirstSelector), returns 200 with active=false.
	manager.SetSelector(&coreauth.FillFirstSelector{})
	rec = doDelete("?session_id=any-session")
	if rec.Code != http.StatusOK {
		t.Fatalf("inactive selector status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	payload = nil
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal response failed: %v", errUnmarshal)
	}
	if payload["active"] != false || payload["removed"] != float64(0) {
		t.Fatalf("unexpected inactive selector response: %#v", payload)
	}

	// Nil auth manager -> 503.
	hNil := NewHandler(nil)
	engineNil := gin.New()
	engineNil.DELETE("/v8/management/routing/session-affinity", hNil.DeleteSessionAffinity)
	reqNil := httptest.NewRequest(http.MethodDelete, "/v8/management/routing/session-affinity?session_id=abc", nil)
	recNil := httptest.NewRecorder()
	engineNil.ServeHTTP(recNil, reqNil)
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil authManager status = %d, want 503; body=%s", recNil.Code, recNil.Body.String())
	}
}
