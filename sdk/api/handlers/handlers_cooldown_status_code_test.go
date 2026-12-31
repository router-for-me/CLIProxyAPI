package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestWriteErrorResponse_ConfigurableCooldownStatusCode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("default config keeps 429 with Retry-After", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
		h.WriteErrorResponse(c, executionErrorMessage(coreauth.NewModelCooldownError("gpt-5", "codex", 45*time.Second)))

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "45" {
			t.Fatalf("Retry-After = %q, want 45", got)
		}
	})

	t.Run("configured 529 applies to model cooldown and preserves Retry-After", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		h.WriteErrorResponse(c, executionErrorMessage(coreauth.NewModelCooldownError("gpt-5", "codex", 45*time.Second)))

		if rec.Code != 529 {
			t.Fatalf("status = %d, want 529", rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "45" {
			t.Fatalf("Retry-After = %q, want 45", got)
		}
	})

	t.Run("configured 529 applies to home model_cooldown error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		h.WriteErrorResponse(c, executionErrorMessage(&coreauth.Error{
			Code:       "model_cooldown",
			Message:    "all credentials are cooling down",
			HTTPStatus: http.StatusTooManyRequests,
		}))

		if rec.Code != 529 {
			t.Fatalf("status = %d, want 529", rec.Code)
		}
	})

	t.Run("configured 529 does not rewrite ordinary non-cooldown 429", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      errors.New("ordinary rate limit"),
		})

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
	})

	t.Run("configured 529 preserves non-429 and non-cooldown DirectResponse, but converts cooldown DirectResponse", func(t *testing.T) {
		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 529}, nil)

		rec503 := httptest.NewRecorder()
		c503, _ := gin.CreateTestContext(rec503)
		c503.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(c503, &interfaces.ErrorMessage{
			StatusCode: http.StatusServiceUnavailable,
			Error:      coreauth.NewModelCooldownError("gpt-5", "codex", time.Minute),
		})
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("non-429 status = %d, want 503", rec503.Code)
		}

		recPluginDirect := httptest.NewRecorder()
		cPluginDirect, _ := gin.CreateTestContext(recPluginDirect)
		cPluginDirect.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(cPluginDirect, &interfaces.ErrorMessage{
			StatusCode:     http.StatusTooManyRequests,
			Error:          errors.New("plugin direct 429"),
			DirectResponse: true,
			Body:           []byte(`{"error":{"type":"rate_limit_error","message":"plugin direct"}}`),
		})
		if recPluginDirect.Code != http.StatusTooManyRequests {
			t.Fatalf("non-cooldown direct response status = %d, want 429", recPluginDirect.Code)
		}
		if gotType := ojson.GetBytesNoCopy(recPluginDirect.Body.Bytes(), "error.type").String(); gotType != "rate_limit_error" {
			t.Fatalf("non-cooldown direct response error.type = %q, want rate_limit_error; body=%s", gotType, recPluginDirect.Body.String())
		}

		recCooldownDirect := httptest.NewRecorder()
		cCooldownDirect, _ := gin.CreateTestContext(recCooldownDirect)
		cCooldownDirect.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(cCooldownDirect, &interfaces.ErrorMessage{
			StatusCode:     http.StatusTooManyRequests,
			Error:          coreauth.NewModelCooldownError("gpt-5", "codex", 45*time.Second),
			DirectResponse: true,
			Body:           []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fast mode rate limit reached."}}`),
		})
		if recCooldownDirect.Code != 529 {
			t.Fatalf("cooldown direct response status = %d, want 529", recCooldownDirect.Code)
		}
		if got := recCooldownDirect.Header().Get("Retry-After"); got != "45" {
			t.Fatalf("cooldown direct response Retry-After = %q, want 45", got)
		}
		if gotType := ojson.GetBytesNoCopy(recCooldownDirect.Body.Bytes(), "error.type").String(); gotType != "server_error" {
			t.Fatalf("cooldown direct response error.type = %q, want server_error; body=%s", gotType, recCooldownDirect.Body.String())
		}
		if gotCode := ojson.GetBytesNoCopy(recCooldownDirect.Body.Bytes(), "error.code").String(); gotCode != "internal_server_error" {
			t.Fatalf("cooldown direct response error.code = %q, want internal_server_error; body=%s", gotCode, recCooldownDirect.Body.String())
		}
		if gotMsg := ojson.GetBytesNoCopy(recCooldownDirect.Body.Bytes(), "error.message").String(); gotMsg != "Fast mode rate limit reached." {
			t.Fatalf("cooldown direct response error.message = %q, want Fast mode rate limit reached.; body=%s", gotMsg, recCooldownDirect.Body.String())
		}
	})

	t.Run("out of range config falls back to 429 and hot reload updates status", func(t *testing.T) {
		h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{CooldownStatusCode: 700}, nil)
		cooldownErr := executionErrorMessage(coreauth.NewModelCooldownError("gpt-5", "codex", 30*time.Second))

		recInvalid := httptest.NewRecorder()
		cInvalid, _ := gin.CreateTestContext(recInvalid)
		cInvalid.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(cInvalid, cooldownErr)
		if recInvalid.Code != http.StatusTooManyRequests {
			t.Fatalf("out-of-range status = %d, want 429", recInvalid.Code)
		}

		h.UpdateClients(&sdkconfig.SDKConfig{CooldownStatusCode: 529})
		recReloaded := httptest.NewRecorder()
		cReloaded, _ := gin.CreateTestContext(recReloaded)
		cReloaded.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(cReloaded, cooldownErr)
		if recReloaded.Code != 529 {
			t.Fatalf("reloaded status = %d, want 529", recReloaded.Code)
		}

		h.UpdateClients(&sdkconfig.SDKConfig{CooldownStatusCode: 0})
		recReset := httptest.NewRecorder()
		cReset, _ := gin.CreateTestContext(recReset)
		cReset.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.WriteErrorResponse(cReset, cooldownErr)
		if recReset.Code != http.StatusTooManyRequests {
			t.Fatalf("reset status = %d, want 429", recReset.Code)
		}
	})
}
