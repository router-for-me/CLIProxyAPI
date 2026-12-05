package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestExampleAPIKeySafeModeBlocksPluginDataPlaneRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name    string
		method  string
		target  string
		matches bool
		want    int
	}{
		{name: "plugin route outside proxy prefixes is blocked", method: http.MethodPost, target: "/custom/tools", matches: true, want: http.StatusForbidden},
		{name: "built-in proxy prefix is blocked", method: http.MethodPost, target: "/v1/chat/completions", matches: false, want: http.StatusForbidden},
		{name: "unrelated path passes through", method: http.MethodGet, target: "/not-a-route", matches: false, want: http.StatusOK},
		{name: "plugin route cannot use the configure exemption", method: http.MethodPost, target: "/management.html?safe-mode=configure", matches: true, want: http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := &Server{
				dataPlaneRouteMatch: func(method, path string) bool {
					return tc.matches && method == tc.method && path == strings.Split(tc.target, "?")[0]
				},
			}
			server.exampleAPIKeySafeModeActive.Store(true)

			recorder := httptest.NewRecorder()
			ctx, engine := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(tc.method, tc.target, nil)
			handler := server.exampleAPIKeySafeModeMiddleware()
			engine.GET("/not-a-route", handler, func(c *gin.Context) {
				c.Status(http.StatusOK)
			})
			engine.POST("/custom/tools", handler, func(c *gin.Context) {
				c.Status(http.StatusOK)
			})
			engine.POST("/v1/chat/completions", handler, func(c *gin.Context) {
				c.Status(http.StatusOK)
			})
			engine.POST("/management.html", handler, func(c *gin.Context) {
				c.Status(http.StatusOK)
			})
			engine.HandleContext(ctx)

			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", recorder.Code, tc.want, recorder.Body.String())
			}
		})
	}
}
