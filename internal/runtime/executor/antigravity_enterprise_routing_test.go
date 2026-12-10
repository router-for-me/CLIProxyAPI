package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A credential created by an enterprise login carries only auth_mode and a
// project in its metadata. It must reach Business AICode without any
// service-wide endpoint mode or administrator endpoint.
func TestAntigravityEnterpriseLoginCredentialRoutesToBusinessAICode(t *testing.T) {
	makeEnterpriseAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       id,
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":         "broad-tok",
				"refresh_token":        "rt-" + id,
				"project_id":           "acme-gemini-prod",
				"auth_mode":            "business_licensed_enterprise",
				"paid_tier":            "enterprise-tier",
				"aicode_scope_granted": true,
				"expired":              time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}
	run := func(t *testing.T, id string) (string, string, []byte) {
		t.Helper()
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		var inferenceURL, projectHeader string
		var inferenceBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			inferenceURL = req.URL.String()
			projectHeader = req.Header.Get("X-Goog-User-Project")
			inferenceBody, _ = io.ReadAll(req.Body)
			body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
			if strings.Contains(inferenceURL, "v1internal") {
				body = `{"response":` + body + `}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		// The default configuration leaves aicode-endpoint-mode at v1internal.
		exec := NewAntigravityExecutor(&config.Config{})
		if _, errExec := exec.Execute(ctx, makeEnterpriseAuth(id), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		return inferenceURL, projectHeader, inferenceBody
	}

	t.Run("default mode uses Business AICode with the licence project", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		gotURL, gotProject, gotBody := run(t, "enterprise-default")
		if gotURL != "https://businessaicode.googleapis.com/v1alpha:generateContent" {
			t.Fatalf("inference URL = %q, want Business AICode v1alpha", gotURL)
		}
		if gotProject != "acme-gemini-prod" {
			t.Fatalf("X-Goog-User-Project = %q, want acme-gemini-prod", gotProject)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "parent").String(); got != "projects/acme-gemini-prod" {
			t.Fatalf("parent = %q, want projects/acme-gemini-prod (body=%s)", got, string(gotBody))
		}
	})

	t.Run("USE_AICODE=false keeps the administrator override", func(t *testing.T) {
		t.Setenv("USE_AICODE", "false")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		gotURL, gotProject, _ := run(t, "enterprise-env-off")
		if !strings.HasPrefix(gotURL, "https://daily-cloudcode-pa.googleapis.com/v1internal:") {
			t.Fatalf("inference URL = %q, want the v1internal endpoint", gotURL)
		}
		if gotProject != "" {
			t.Fatalf("X-Goog-User-Project = %q, want it omitted on cloudcode-pa", gotProject)
		}
	})
}
