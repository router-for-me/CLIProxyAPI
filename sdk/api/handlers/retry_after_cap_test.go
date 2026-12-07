package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

func TestFilterUpstreamHeadersCapsRetryAfter(t *testing.T) {
	src := http.Header{}
	src.Set("Retry-After", "324267")
	src.Set("Retry-After-Ms", "324267000")
	filtered := FilterUpstreamHeaders(src)
	if got := filtered.Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
	if got := filtered.Get("Retry-After-Ms"); got != "600000" {
		t.Fatalf("Retry-After-Ms = %q, want 600000", got)
	}
	if got := src.Get("Retry-After"); got != "324267" {
		t.Fatalf("source header mutated to %q", got)
	}
}

func TestWriteUpstreamHeadersCapsRetryAfter(t *testing.T) {
	dst := http.Header{}
	WriteUpstreamHeaders(dst, http.Header{"Retry-After": {"86400"}})
	if got := dst.Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
	dst = http.Header{}
	WriteUpstreamHeaders(dst, http.Header{"Retry-After": {"5"}})
	if got := dst.Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q, want 5", got)
	}
}

func TestWriteErrorResponseCapsPassthroughRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, nil)
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Addon:      http.Header{"Retry-After": {"324267"}},
	})
	if got := recorder.Header().Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
}

func TestWriteDirectErrorResponseCapsRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	handler := NewBaseAPIHandlers(nil, nil)
	handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
		StatusCode:     http.StatusServiceUnavailable,
		DirectResponse: true,
		Headers:        http.Header{"Retry-After": {"324267"}},
		Body:           []byte(`{"error":"busy"}`),
	})
	if got := recorder.Header().Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
}

func TestWriteErrorResponseModelCooldownRetryAfter(t *testing.T) {
	cases := []struct {
		resetIn time.Duration
		want    string
	}{
		{resetIn: 90 * time.Hour, want: "600"},
		{resetIn: 5 * time.Second, want: "5"},
	}
	for _, tc := range cases {
		gin.SetMode(gin.TestMode)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		handler := NewBaseAPIHandlers(nil, nil)
		handler.WriteErrorResponse(c, &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      coreauth.NewModelCooldownError("gpt-6.2-sol", "codex", tc.resetIn),
		})
		if got := recorder.Header().Get("Retry-After"); got != tc.want {
			t.Fatalf("resetIn %v: Retry-After = %q, want %s", tc.resetIn, got, tc.want)
		}
	}
}
