package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newAntigravityBusinessLicenseTestAuth(id, location string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:                id,
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":     "broad-tok",
			"refresh_token":    "rt-" + id,
			"project_id":       "pj-license-1",
			"auth_mode":        "business_licensed_enterprise",
			"aicode_location":  location,
			"aicode_user_tier": "gcp-ge-standard-tier",
			"expired":          time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

func antigravityBusinessLicenseJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestAntigravityBusinessLicenseUsesResourcePathAndOAuthToken(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
	geminiReq := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}

	for _, tc := range []struct {
		location string
		host     string
	}{
		{location: "eu", host: "https://businessaicode.eu.rep.googleapis.com"},
		{location: "global", host: "https://businessaicode.googleapis.com"},
	} {
		t.Run("generateContent/"+tc.location, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			var seen *http.Request
			var seenBody []byte
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != tc.host+"/v1alpha/projects/pj-license-1/locations/"+tc.location+":generateContent" {
					t.Fatalf("unexpected URL: %s", req.URL.String())
				}
				seen = req.Clone(context.Background())
				seenBody, _ = io.ReadAll(req.Body)
				return antigravityBusinessLicenseJSONResponse(http.StatusOK, `{"candidates":[{"content":{"role":"model","parts":[{"text":"license ok"}]},"finishReason":"STOP"}]}`), nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			resp, errExec := NewAntigravityExecutor(cfg).Execute(ctx, newAntigravityBusinessLicenseTestAuth("license-"+tc.location, tc.location), geminiReq,
				cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
			if errExec != nil {
				t.Fatalf("Execute error: %v", errExec)
			}
			if !strings.Contains(string(resp.Payload), "license ok") {
				t.Fatalf("response = %s, want license ok", string(resp.Payload))
			}
			if got := seen.Header.Get("Authorization"); got != "Bearer broad-tok" {
				t.Fatalf("Authorization = %q, want the credential's OAuth token", got)
			}
			if got := seen.Header.Get("X-Goog-User-Project"); got != "pj-license-1" {
				t.Fatalf("X-Goog-User-Project = %q, want pj-license-1", got)
			}
			if got := ojson.GetBytesNoCopy(seenBody, "entitlement.userTier").String(); got != "gcp-ge-standard-tier" {
				t.Fatalf("entitlement.userTier = %q (body=%s)", got, string(seenBody))
			}
		})
	}

	t.Run("streamGenerateContent", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://businessaicode.eu.rep.googleapis.com/v1alpha/projects/pj-license-1/locations/eu:streamGenerateContent?alt=sse" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
			}
			if got := req.Header.Get("Authorization"); got != "Bearer broad-tok" {
				t.Fatalf("Authorization = %q, want the credential's OAuth token", got)
			}
			sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"license stream"}]},"finishReason":"STOP"}]}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		streamRes, errStream := NewAntigravityExecutor(cfg).ExecuteStream(ctx, newAntigravityBusinessLicenseTestAuth("license-stream", "eu"), geminiReq,
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), "license stream") {
			t.Fatalf("stream output = %q, want license stream", out.String())
		}
	})

	t.Run("401 renews the OAuth token, not a downscoped one", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var mu sync.Mutex
		var seenAuth []string
		var oauthScopes []string
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				body, _ := io.ReadAll(req.Body)
				mu.Lock()
				oauthScopes = append(oauthScopes, string(body))
				mu.Unlock()
				return antigravityBusinessLicenseJSONResponse(http.StatusOK, `{"access_token":"fresh-broad-tok","expires_in":3600}`), nil
			case "https://businessaicode.eu.rep.googleapis.com/v1alpha/projects/pj-license-1/locations/eu:generateContent":
				mu.Lock()
				seenAuth = append(seenAuth, req.Header.Get("Authorization"))
				mu.Unlock()
				if upstreamCalls.Add(1) == 1 {
					return antigravityBusinessLicenseJSONResponse(http.StatusUnauthorized, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`), nil
				}
				return antigravityBusinessLicenseJSONResponse(http.StatusOK, `{"candidates":[{"content":{"role":"model","parts":[{"text":"renewed"}]},"finishReason":"STOP"}]}`), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		if _, errExec := NewAntigravityExecutor(cfg).Execute(ctx, newAntigravityBusinessLicenseTestAuth("license-401", "eu"), geminiReq,
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenAuth) != 2 || seenAuth[0] != "Bearer broad-tok" || seenAuth[1] != "Bearer fresh-broad-tok" {
			t.Fatalf("Authorization headers = %v, want [Bearer broad-tok Bearer fresh-broad-tok]", seenAuth)
		}
		for _, form := range oauthScopes {
			if strings.Contains(form, "scope=") {
				t.Fatalf("token refresh asked for a downscoped token: %s", form)
			}
		}
	})

	t.Run("fetchQuotaStatus", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://businessaicode.eu.rep.googleapis.com/v1alpha/projects/pj-license-1/locations/eu:fetchQuotaStatus?entitlement.user_tier=gcp-ge-standard-tier" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
			}
			if got := req.Header.Get("Authorization"); got != "Bearer broad-tok" {
				t.Fatalf("Authorization = %q, want the credential's OAuth token", got)
			}
			quotaCalls.Add(1)
			return antigravityBusinessLicenseJSONResponse(http.StatusOK, `{"overageInfo":{"enabled":true}}`), nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(cfg)
		auth := newAntigravityBusinessLicenseTestAuth("license-quota", "eu")
		if _, _, _, errFetch := exec.fetchAntigravityAICodeQuotaStatus(ctx, auth, cliproxyauth.AntigravityModelSelection{}, false); errFetch != nil {
			t.Fatalf("fetchAntigravityAICodeQuotaStatus error: %v", errFetch)
		}
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
	})
}
