package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestPatchGeminiKeyAllowVertexSignatures(t *testing.T) {
	h := &Handler{
		cfg: &config.Config{GeminiKey: []config.GeminiKey{{
			APIKey: "gemini-key", BaseURL: "https://vertex-backed.example.com",
		}}},
		configFilePath: writeTestConfigFile(t),
	}

	steps := []struct {
		name string
		body string
		want bool
	}{
		{name: "enable", body: `{"index":0,"value":{"allow-vertex-signatures":true}}`, want: true},
		{name: "omitted keeps value", body: `{"index":0,"value":{"prefix":"team"}}`, want: true},
		{name: "disable", body: `{"index":0,"value":{"allow-vertex-signatures":false}}`, want: false},
	}
	for _, step := range steps {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/gemini-api-key", strings.NewReader(step.body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		h.PatchGeminiKey(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body=%s", step.name, rec.Code, rec.Body.String())
		}
		if got := h.cfg.GeminiKey[0].AllowVertexSignatures; got != step.want {
			t.Fatalf("%s: AllowVertexSignatures = %v, want %v", step.name, got, step.want)
		}
	}
}
