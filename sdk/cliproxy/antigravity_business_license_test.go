package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type businessLicenseProbeRoundTripper func(*http.Request) (*http.Response, error)

func (f businessLicenseProbeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

const businessLicenseEUHost = "https://businessaicode.eu.rep.googleapis.com"

// businessLicenseUpstream serves fetchLicenses and fetchConfig of an eu license
// on project pj-1 and answers 401 to any bearer that accept rejects.
func businessLicenseUpstream(t *testing.T, accept func(bearer string) bool, calls *atomic.Int32) http.RoundTripper {
	t.Helper()
	return businessLicenseProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if got := req.Header.Get("X-Goog-User-Project"); got != "pj-1" {
			t.Errorf("%s: X-Goog-User-Project = %q, want pj-1", req.URL, got)
		}
		if !accept(req.Header.Get("Authorization")) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)),
			}, nil
		}
		body := ""
		switch req.URL.String() {
		case businessLicenseEUHost + "/v1alpha:fetchLicenses":
			body = `{"licenses":[{"userTier":"gcp-ge-standard-tier","projectId":"pj-1","location":"eu"}]}`
		case businessLicenseEUHost + "/v1alpha/projects/pj-1/locations/eu:fetchConfig?entitlement.user_tier=gcp-ge-standard-tier":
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
}

// failBusinessLicenseTokenExchange fails the test when a license asks for a
// downscoped auth/aicode token.
func failBusinessLicenseTokenExchange(t *testing.T) {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a license must not exchange a downscoped auth/aicode token")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(tokenSrv.Close)
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
}

func newBusinessLicenseProbeService(mode string) (*Service, *config.Config) {
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = mode
	cfg.Antigravity.ConnectionPool.Enabled = new(true)
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	return &Service{cfg: cfg}, cfg
}

func newBusinessLicenseProbeAuth(id string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":    "broad-tok",
			"refresh_token":   "rt-" + id,
			"project_id":      "pj-1",
			"auth_mode":       "business_licensed_enterprise",
			"aicode_location": "eu",
			"expired":         time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

func TestProbeAntigravityAICodeControlPlaneBusinessLicense(t *testing.T) {
	for _, authMode := range []string{"business_licensed_enterprise", ""} {
		t.Run("auth_mode="+authMode, func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)
			t.Setenv("AICODE_ENDPOINT_URL", "")
			failBusinessLicenseTokenExchange(t)

			var calls atomic.Int32
			var mu sync.Mutex
			var seen []string
			rt := businessLicenseUpstream(t, func(bearer string) bool {
				mu.Lock()
				seen = append(seen, bearer)
				mu.Unlock()
				return bearer == "Bearer broad-tok"
			}, &calls)
			svc, cfg := newBusinessLicenseProbeService("")
			auth := newBusinessLicenseProbeAuth("probe-business-license")
			if authMode == "" {
				delete(auth.Metadata, "auth_mode")
			}
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
			cfgResp, licResp, endpoint, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(ctx, auth, cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.37.0")
			if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess {
				t.Fatalf("outcome = %v, license outcome = %v, want success", outcome, licOutcome)
			}
			if endpoint != businessLicenseEUHost {
				t.Fatalf("endpoint = %q, want %q", endpoint, businessLicenseEUHost)
			}
			if got := licResp.PrimaryUserTier(); got != "gcp-ge-standard-tier" {
				t.Fatalf("license tier = %q", got)
			}
			if cfgResp == nil || len(cfgResp.AvailableExperiences) != 1 || cfgResp.AvailableExperiences[0].Name != "gemini-3.8-flash-medium" {
				t.Fatalf("config = %+v, want the license's experience", cfgResp)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 2 || seen[0] != "Bearer broad-tok" || seen[1] != "Bearer broad-tok" {
				t.Fatalf("bearers = %v, want fetchLicenses then fetchConfig with the credential's OAuth token", seen)
			}
		})
	}
}

func TestAntigravityBusinessLicenseCatalogDoesNotNeedTheAICodeScope(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	failBusinessLicenseTokenExchange(t)

	var calls atomic.Int32
	rt := businessLicenseUpstream(t, func(bearer string) bool { return bearer == "Bearer broad-tok" }, &calls)
	svc, _ := newBusinessLicenseProbeService(internalconfig.AntigravityAICodeEndpointModeV1Alpha)
	auth := newBusinessLicenseProbeAuth("license-no-aicode-scope")
	auth.Metadata["aicode_scope_granted"] = false

	hints := svc.fetchAntigravityModelCapabilityHintsForAuth(context.WithValue(t.Context(), "cliproxy.roundtripper", rt), auth)
	if hints.strictAICodeDenial || len(hints.ModelIDs) == 0 {
		t.Fatalf("hints = %+v (calls=%d), want the license catalog", hints, calls.Load())
	}
}

func TestAntigravityBusinessLicenseCatalog401RetriesWithARefreshedToken(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	failBusinessLicenseTokenExchange(t)
	now := time.Now()
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = time.Now })

	var calls atomic.Int32
	rt := businessLicenseUpstream(t, func(bearer string) bool { return bearer == "Bearer fresh-tok" }, &calls)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	svc, _ := newBusinessLicenseProbeService(internalconfig.AntigravityAICodeEndpointModeV1Alpha)
	auth := newBusinessLicenseProbeAuth("license-401")
	auth.Metadata["access_token"] = "revoked-tok"
	auth.Metadata["aicode_user_tier"] = "gcp-ge-standard-tier"

	// A catalog published before the bearer was revoked.
	cacheKey := svc.antigravityCapabilityKey(auth)
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[cacheKey] = antigravityCapabilityCacheEntry{
		hints:    antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{"gemini-3.8-flash": {}}},
		lastUsed: now,
	}
	antigravityCapabilityMu.Unlock()

	hints := svc.fetchAntigravityModelCapabilityHintsForAuth(ctx, auth)
	if hints.strictAICodeDenial || len(hints.ModelIDs) == 0 {
		t.Fatalf("after a 401 hints = %+v, want the published catalog kept", hints)
	}
	afterRevoked := calls.Load()
	if afterRevoked != 1 {
		t.Fatalf("calls = %d, want one fetchConfig", afterRevoked)
	}

	// The rejected bearer waits for its backoff.
	svc.fetchAntigravityModelCapabilityHintsForAuth(ctx, auth)
	if calls.Load() != afterRevoked {
		t.Fatalf("the rejected bearer was not throttled: calls=%d", calls.Load())
	}

	// A refreshed bearer retries at once.
	refreshed := auth.Clone()
	refreshed.Metadata["access_token"] = "fresh-tok"
	hints = svc.fetchAntigravityModelCapabilityHintsForAuth(ctx, refreshed)
	if calls.Load() == afterRevoked || hints.strictAICodeDenial || len(hints.ModelIDs) == 0 {
		t.Fatalf("the refreshed bearer did not recover at once: calls=%d hints=%+v", calls.Load(), hints)
	}
}
