package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPluginQuotaVerificationURL(t *testing.T) {
	const expected = "https://accounts.google.com/v3/signin/continue?a=mock&b=test"
	for _, tc := range []struct{ name, message, want string }{
		{"plain", "failed: Verify your account to continue. " + expected, expected},
		{"escaped", `VALIDATION_REQUIRED "https:\/\/accounts.google.com\/v3\/signin\/continue?a=mock\u0026b=test"`, expected},
		{"actual wording", "Please verify your account in your browser to continue: " + expected, expected},
		{"other error", "upstream unavailable: " + expected, ""},
		{"wrong path", "VALIDATION_REQUIRED https://accounts.google.com/other?a=test", ""},
		{"missing query", "VALIDATION_REQUIRED https://accounts.google.com/v3/signin/continue", ""},
		{"lookalike", "VALIDATION_REQUIRED https://accounts.google.com.example.test/v3/signin/continue?a=test", ""},
		{"userinfo", "VALIDATION_REQUIRED https://other@accounts.google.com/v3/signin/continue?a=test", ""},
		{"plaintext", "VALIDATION_REQUIRED http://accounts.google.com/v3/signin/continue?a=test", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pluginQuotaVerificationURL(tc.message); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPluginQuotaVerificationResponse(t *testing.T) {
	const link = "https://accounts.google.com/v3/signin/continue?a=mock"
	for _, tc := range []struct {
		name, method, pluginID, provider, message string
		want                                      int
	}{
		{"verified challenge", http.MethodPost, "cliproxy-antigravity", "agy", "VALIDATION_REQUIRED " + link, 403},
		{"GET unchanged", http.MethodGet, "cliproxy-antigravity", "agy", "VALIDATION_REQUIRED " + link, 502},
		{"other plugin unchanged", http.MethodPost, "other-plugin", "agy", "VALIDATION_REQUIRED " + link, 502},
		{"other provider unchanged", http.MethodPost, "cliproxy-antigravity", "other", "VALIDATION_REQUIRED " + link, 502},
		{"generic error unchanged", http.MethodPost, "cliproxy-antigravity", "agy", "upstream timeout", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			auth := &coreauth.Auth{ID: "test-auth", FileName: "test-auth.json", Provider: tc.provider}
			index := auth.EnsureIndex()
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			host := pluginhost.New()
			host.RegisterPluginForTest(tc.pluginID, pluginapi.Plugin{
				Metadata: pluginapi.Metadata{Name: tc.pluginID},
				Capabilities: pluginapi.Capabilities{QuotaProvider: &mockQuotaProvider{
					identifier: tc.provider,
					fetchFn: func(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
						return pluginapi.QuotaFetchResponse{}, errors.New(tc.message)
					},
				}},
			})
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
			h.SetPluginHost(host)
			r := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(r)
			c.Params = gin.Params{{Key: "id", Value: tc.pluginID}}
			route := "/v8/management/plugins/" + tc.pluginID + "/quota"
			if tc.method == http.MethodGet {
				c.Request = httptest.NewRequest(tc.method, route+"?auth_index="+index, nil)
				h.GetPluginQuota(c)
			} else {
				c.Request = httptest.NewRequest(tc.method, route, strings.NewReader(`{"auth_index":"`+index+`"}`))
				c.Request.Header.Set("Content-Type", "application/json")
				h.FetchPluginQuota(c)
			}
			if r.Code != tc.want {
				t.Fatalf("got %d, want %d: %s", r.Code, tc.want, r.Body.String())
			}
			var got map[string]string
			if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if tc.want == http.StatusForbidden {
				if got["error"] != "Verify your account to continue" || got["code"] != "agy_validation_required" || got["verification_url"] != link || r.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("unexpected verification response: %+v, header %v", got, r.Header())
				}
			} else if got["code"] != "" || got["verification_url"] != "" {
				t.Fatalf("unexpected verification fields in gateway error: %+v", got)
			}
		})
	}
}
