package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type businessLicenseProbeRoundTripper func(*http.Request) (*http.Response, error)

func (f businessLicenseProbeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestProbeAntigravityAICodeControlPlaneBusinessLicense(t *testing.T) {
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)
	t.Setenv("AICODE_ENDPOINT_URL", "")

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a license must not exchange a downscoped auth/aicode token")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(tokenSrv.Close)
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	const host = "https://businessaicode.eu.rep.googleapis.com"
	var mu sync.Mutex
	var seen []string
	rt := businessLicenseProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, req.URL.String())
		mu.Unlock()
		if got := req.Header.Get("Authorization"); got != "Bearer broad-tok" {
			t.Errorf("%s: Authorization = %q, want the credential's OAuth token", req.URL, got)
		}
		if got := req.Header.Get("X-Goog-User-Project"); got != "pj-1" {
			t.Errorf("%s: X-Goog-User-Project = %q, want pj-1", req.URL, got)
		}
		body := ""
		switch req.URL.String() {
		case host + "/v1alpha:fetchLicenses":
			body = `{"licenses":[{"userTier":"gcp-ge-standard-tier","projectId":"pj-1","location":"eu"}]}`
		case host + "/v1alpha/projects/pj-1/locations/eu:fetchConfig?entitlement.user_tier=gcp-ge-standard-tier":
			body = `{
				"availableExperiences":[{
					"name":"gemini-3.8-flash-medium",
					"model":{"modelId":"gemini-3.8-flash","displayName":"Gemini 3.8 Flash","inputTokenLimit":1048576,"outputTokenLimit":65536},
					"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M319"}
				}],
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["gemini-3.8-flash-medium"],"defaultExperience":"gemini-3.8-flash-medium"}}
			}`
		default:
			t.Errorf("unexpected URL: %s", req.URL)
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	cfg := &config.Config{}
	cfg.Antigravity.ConnectionPool.Enabled = new(true)
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	svc := &Service{cfg: cfg}
	auth := &coreauth.Auth{
		ID:       "probe-business-license",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":    "broad-tok",
			"refresh_token":   "rt-probe-business-license",
			"project_id":      "pj-1",
			"auth_mode":       "business_licensed_enterprise",
			"aicode_location": "eu",
		},
	}
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cfgResp, licResp, endpoint, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(ctx, auth, cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.37.0")
	if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess {
		t.Fatalf("outcome = %v, license outcome = %v, want success", outcome, licOutcome)
	}
	if endpoint != host {
		t.Fatalf("endpoint = %q, want %q", endpoint, host)
	}
	if got := licResp.PrimaryUserTier(); got != "gcp-ge-standard-tier" {
		t.Fatalf("license tier = %q", got)
	}
	if cfgResp == nil || len(cfgResp.AvailableExperiences) != 1 || cfgResp.AvailableExperiences[0].Name != "gemini-3.8-flash-medium" {
		t.Fatalf("config = %+v, want the license's experience", cfgResp)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("requests = %v, want fetchLicenses then fetchConfig only", seen)
	}
}
