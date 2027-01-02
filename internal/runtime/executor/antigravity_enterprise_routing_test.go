package executor

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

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
			body := `{"licenses":[{"userTier":"enterprise-tier","projectId":"acme-gemini-prod","location":"europe"}]}`
			if req.URL.String() == antigravity.TokenEndpoint {
				body = `{"access_token":"business-verify","expires_in":3600,"scope":"` + antigravity.BusinessAICodeScope + `"}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
		project, errProject := antigravity.NewAntigravityAuth(nil, verifyClient).FetchEnterpriseLoginProject(t.Context(), "rt-"+id, "", "acme-gemini-prod")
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
	run := func(t *testing.T, id string, prepare func(*cliproxyauth.Auth)) (string, string, string, []byte) {
		t.Helper()
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		var inferenceURL, projectHeader, tokenScope string
		var inferenceBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				form, _ := io.ReadAll(req.Body)
				if values, errParse := url.ParseQuery(string(form)); errParse == nil {
					tokenScope = values.Get("scope")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(aicodeTokenGrantEcho(form, "route-tok"))),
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
		return inferenceURL, projectHeader, tokenScope, inferenceBody
	}

	t.Run("default mode uses Business AICode with the licence project", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		gotURL, gotProject, gotScope, gotBody := run(t, "enterprise-default", nil)
		// Business AICode binds the licence project and location in the path.
		if want := "https://businessaicode.googleapis.com/v1beta/projects/acme-gemini-prod/locations/europe:generateContent"; gotURL != want {
			t.Fatalf("inference URL = %q, want %q", gotURL, want)
		}
		// The host rejects a token limited to the AICode scope.
		if gotScope != antigravity.BusinessAICodeScope {
			t.Fatalf("route token scope = %q, want %q", gotScope, antigravity.BusinessAICodeScope)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "entitlement.userTier").String(); got != "enterprise-tier" {
			t.Fatalf("entitlement.userTier = %q, want enterprise-tier (body=%s)", got, string(gotBody))
		}
		if gotProject != "acme-gemini-prod" {
			t.Fatalf("X-Goog-User-Project = %q, want acme-gemini-prod", gotProject)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "parent").String(); got != "projects/acme-gemini-prod" {
			t.Fatalf("parent = %q, want projects/acme-gemini-prod (body=%s)", got, string(gotBody))
		}
	})

	// A credential switched from the consumer route keeps its cache key, so the
	// token cached for the consumer scope must not be replayed to Business AICode.
	t.Run("a token cached for the consumer scope is not reused", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		_, _, gotScope, _ := run(t, "enterprise-warm-consumer", func(auth *cliproxyauth.Auth) {
			setAICodeCachedToken(antigravityAICodeCacheKey(auth), "consumer-scope-tok", antigravityNow().Add(time.Hour))
		})
		if gotScope != antigravity.BusinessAICodeScope {
			t.Fatalf("route token scope = %q, want a fresh %q mint", gotScope, antigravity.BusinessAICodeScope)
		}
	})

	t.Run("USE_AICODE=false keeps the administrator override", func(t *testing.T) {
		t.Setenv("USE_AICODE", "false")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		gotURL, gotProject, _, _ := run(t, "enterprise-env-off", nil)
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
		gotURL, _, _, _ := run(t, "enterprise-home", func(auth *cliproxyauth.Auth) {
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

// aicodeTokenGrantEcho returns a token endpoint grant for the scope the
// exchange requested, so one stub serves both the consumer AICode scope and
// the scope Business AICode requires.
func aicodeTokenGrantEcho(form []byte, accessToken string) string {
	scope := ""
	if values, errParse := url.ParseQuery(string(form)); errParse == nil {
		scope = values.Get("scope")
	}
	return `{"access_token":"` + accessToken + `","expires_in":3600,"scope":"` + scope + `"}`
}
