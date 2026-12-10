package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A credential created by an enterprise login carries only auth_mode and a
// project in its metadata. It must reach Business AICode without any
// service-wide endpoint mode or administrator endpoint.
//
// The credential is the record the login itself saves: licence verification
// followed by the login builder, from an authorization response without scope.
func TestAntigravityEnterpriseLoginCredentialRoutesToBusinessAICode(t *testing.T) {
	makeEnterpriseAuth := func(t *testing.T, id string) *cliproxyauth.Auth {
		t.Helper()
		verifyClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"licenses":[{"userTier":"enterprise-tier"}]}`
			if req.URL.String() == antigravity.TokenEndpoint {
				body = `{"access_token":"aicode-verify","expires_in":3600,"scope":"` + antigravity.AICodeScope + `"}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
		project, errProject := antigravity.NewAntigravityAuth(nil, verifyClient).FetchEnterpriseLoginProject(t.Context(), "rt-"+id, "acme-gemini-prod")
		if errProject != nil {
			t.Fatalf("FetchEnterpriseLoginProject error: %v", errProject)
		}
		scopeless := &antigravity.TokenResponse{AccessToken: "broad-tok", RefreshToken: "rt-" + id, ExpiresIn: 3600}
		auth := sdkauth.BuildAntigravityLoginAuth(scopeless, "admin@acme.example", "10001", project)
		if auth == nil {
			t.Fatal("BuildAntigravityLoginAuth() returned nil")
		}
		auth.ID = id
		return auth
	}
	run := func(t *testing.T, id string, prepare func(*cliproxyauth.Auth)) (string, string, []byte) {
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
		auth := makeEnterpriseAuth(t, id)
		if prepare != nil {
			prepare(auth)
		}
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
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
		gotURL, gotProject, gotBody := run(t, "enterprise-default", nil)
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
		gotURL, gotProject, _ := run(t, "enterprise-env-off", nil)
		if !strings.HasPrefix(gotURL, "https://daily-cloudcode-pa.googleapis.com/v1internal:") {
			t.Fatalf("inference URL = %q, want the v1internal endpoint", gotURL)
		}
		if gotProject != "" {
			t.Fatalf("X-Goog-User-Project = %q, want it omitted on cloudcode-pa", gotProject)
		}
	})

	// CLIProxyAPIHome resolves the route from the service-wide mode only, so a
	// credential it dispatches must not take the local enterprise default.
	t.Run("Home-dispatched credential keeps the service-wide route", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		gotURL, _, _ := run(t, "enterprise-home", func(auth *cliproxyauth.Auth) {
			if auth.Attributes == nil {
				auth.Attributes = map[string]string{}
			}
			auth.Attributes[cliproxyauth.AntigravityModelEnumHomeScopeAttribute] = "home-registration-1"
		})
		if !strings.HasPrefix(gotURL, "https://daily-cloudcode-pa.googleapis.com/v1internal:") {
			t.Fatalf("inference URL = %q, want the service-wide v1internal endpoint", gotURL)
		}
	})
}
