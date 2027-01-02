package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestKimiAndKimiAIOAuthRoutes(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	server := newTestServer(t)

	for _, provider := range []string{"kimi", "kimi-ai"} {
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider="+provider, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unprotected %s login route: %d", provider, rec.Code)
		}
	}
}
