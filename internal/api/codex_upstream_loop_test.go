package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexUpstreamLoop(t *testing.T) {
	// Model a reverse proxy routing the configured base URL back to this API.
	// A sentinel handler keeps the test bounded even without loop detection.
	router := gin.New()
	router.POST("/prefix/v1/responses", AuthMiddleware(nil), func(c *gin.Context) {
		c.Status(http.StatusTeapot)
	})
	server := httptest.NewServer(router)
	defer server.Close()

	t.Run("another proxy", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/prefix/v1/responses", nil)
		r.Header.Set("X-CPA-Proxy-Hop", "d625f2e1-811e-43ed-8958-9d7bede12163")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusTeapot {
			t.Fatalf("unrelated proxy hop returned HTTP %d", w.Code)
		}
	})

	exec := executor.NewCodexExecutor(&config.Config{})
	req := coreexecutor.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","input":"hello"}`)}
	for _, tc := range []struct {
		name string
		key  string
		want int
	}{
		{"custom API key", "test-key", http.StatusLoopDetected},
		{"OAuth", "", http.StatusTeapot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cred := &auth.Auth{Provider: "codex", Attributes: map[string]string{
				"base_url": server.URL + "/prefix/v1",
				"api_key":  tc.key,
			}}
			if tc.key == "" {
				cred.Metadata = map[string]any{"type": "codex", "access_token": "test-token"}
			}
			opts := coreexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: true}
			_, err := exec.ExecuteStream(t.Context(), cred, req, opts)
			var status interface{ StatusCode() int }
			if !errors.As(err, &status) || status.StatusCode() != tc.want {
				t.Fatalf("ExecuteStream error = %v, want HTTP %d", err, tc.want)
			}
		})
	}
}
