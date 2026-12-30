package auth_test

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type enterpriseSDKTransport func(*http.Request) (*http.Response, error)

func (f enterpriseSDKTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// newEnterpriseSDKClient stubs Google for an account that holds a licence for
// acme-gemini-prod only. Consumer onboarding is an unexpected request.
func newEnterpriseSDKClient(t *testing.T, seen *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: enterpriseSDKTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch req.URL.Host + req.URL.Path {
		case "oauth2.googleapis.com/token":
			raw, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errParse := url.ParseQuery(string(raw))
			if errParse != nil {
				return nil, errParse
			}
			*seen = append(*seen, form.Get("grant_type"))
			body = `{"access_token":"login-token","refresh_token":"login-refresh","expires_in":3600,"token_type":"Bearer"}`
			if form.Get("grant_type") == "refresh_token" {
				body = `{"access_token":"scoped-token","expires_in":3600,"token_type":"Bearer","scope":"` + form.Get("scope") + `"}`
			}
		case "www.googleapis.com/oauth2/v2/userinfo":
			*seen = append(*seen, "userinfo")
			body = `{"email":"admin@acme.example","id":"10001","verified_email":true}`
		case "businessaicode.googleapis.com/v1beta:fetchLicenses":
			*seen = append(*seen, "licences")
			body = `{"licenses":[{"userTier":"enterprise-tier","projectId":"acme-gemini-prod","location":"europe"}]}`
		default:
			*seen = append(*seen, "unexpected:"+req.URL.Host+req.URL.Path)
			status, body = http.StatusNotFound, `{}`
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
}

func enterpriseSDKOptions(projectID string) *sdkauth.LoginOptions {
	return &sdkauth.LoginOptions{
		ProjectID: projectID,
		Metadata:  map[string]string{sdkauth.AntigravityAuthModeMetadataKey: sdkauth.AntigravityAuthModeBusinessLicensedEnterprise},
	}
}

func requireEnterpriseSDKRecord(t *testing.T, record *coreauth.Auth, errLogin error, seen []string) {
	t.Helper()
	if errLogin != nil || record == nil {
		t.Fatalf("enterprise completion = (%v, %v), requests %q", record, errLogin, seen)
	}
	if !slices.Contains(seen, "licences") || slices.ContainsFunc(seen, func(s string) bool { return strings.HasPrefix(s, "unexpected:") }) {
		t.Fatalf("requests = %q, want a licence check and no consumer onboarding", seen)
	}
	for key, want := range map[string]any{
		"auth_mode":        sdkauth.AntigravityAuthModeBusinessLicensedEnterprise,
		"project_id":       "acme-gemini-prod",
		"paid_tier":        "enterprise-tier",
		"license_location": "europe",
	} {
		if got := record.Metadata[key]; got != want {
			t.Errorf("Metadata[%s] = %v, want %v", key, got, want)
		}
	}
}

// An SDK embedder that owns the OAuth callback must be able to finish an
// enterprise login with either OAuth client, without internal imports.
func TestSDKCompleteAntigravityOAuthWithEnterpriseOptions(t *testing.T) {
	for name, complete := range map[string]func(*testing.T, *sdkauth.LoginOptions, *http.Client) (*coreauth.Auth, error){
		"legacy client": func(t *testing.T, opts *sdkauth.LoginOptions, client *http.Client) (*coreauth.Auth, error) {
			return sdkauth.CompleteAntigravityOAuthWithOptions(t.Context(), "auth-code", "", "verifier", opts, client)
		},
		"unified client": func(t *testing.T, opts *sdkauth.LoginOptions, client *http.Client) (*coreauth.Auth, error) {
			return sdkauth.CompleteAntigravityUnifiedOAuthWithOptions(t.Context(), "auth-code", "", "verifier", opts, client)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			record, errLogin := complete(t, enterpriseSDKOptions("projects/acme-gemini-prod"), newEnterpriseSDKClient(t, &seen))
			requireEnterpriseSDKRecord(t, record, errLogin, seen)

			seen = nil
			if record, errLogin = complete(t, enterpriseSDKOptions("other-project"), newEnterpriseSDKClient(t, &seen)); errLogin == nil || record != nil {
				t.Fatalf("completion without a licence = (%v, %v), want an error and no record", record, errLogin)
			}

			// Options that cannot succeed must not spend the authorization code.
			seen = nil
			if _, errLogin = complete(t, enterpriseSDKOptions(""), newEnterpriseSDKClient(t, &seen)); errLogin == nil || len(seen) != 0 {
				t.Fatalf("completion without a project: error = %v, requests = %q; want an error before any request", errLogin, seen)
			}
		})
	}
}

// The account type chosen at the start of a browser login must survive the
// host's session storage and decide how the login completes.
func TestSDKBrowserLoginCompletesEnterpriseLogin(t *testing.T) {
	if _, errBegin := sdkauth.BeginBrowserLoginWithOptions(t.Context(), nil, "antigravity", "state", false, enterpriseSDKOptions("")); errBegin == nil {
		t.Fatal("BeginBrowserLoginWithOptions accepted an enterprise login without a project")
	}
	login, errBegin := sdkauth.BeginBrowserLoginWithOptions(t.Context(), nil, "antigravity", "state", false, enterpriseSDKOptions("projects/acme-gemini-prod"))
	if errBegin != nil {
		t.Fatalf("BeginBrowserLoginWithOptions error: %v", errBegin)
	}
	if strings.Contains(login.URL, "acme-gemini-prod") {
		t.Fatal("the authorization URL must not carry the enterprise project")
	}
	stored, errMarshal := json.Marshal(login.SessionData)
	if errMarshal != nil {
		t.Fatalf("marshal session data: %v", errMarshal)
	}
	var restored map[string]any
	if errUnmarshal := json.Unmarshal(stored, &restored); errUnmarshal != nil {
		t.Fatalf("unmarshal session data: %v", errUnmarshal)
	}

	var seen []string
	record, errComplete := sdkauth.CompleteBrowserLogin(t.Context(), nil, login.SessionProvider, "state", "auth-code", restored, newEnterpriseSDKClient(t, &seen))
	requireEnterpriseSDKRecord(t, record, errComplete, seen)

	consumer, errConsumer := sdkauth.BeginBrowserLogin(t.Context(), nil, "antigravity", "state", false)
	if errConsumer != nil {
		t.Fatalf("BeginBrowserLogin error: %v", errConsumer)
	}
	for _, key := range []string{sdkauth.AntigravityAuthModeMetadataKey, "project_id"} {
		if _, present := consumer.SessionData[key]; present {
			t.Errorf("a login without options must not record %s", key)
		}
	}
}

// A complete endpoint override decides which host answers, so it also decides
// whether the Business licence rule applies to the response.
func TestSDKFetchAICodeLicensesClassifiesTheOverriddenEndpoint(t *testing.T) {
	const consumer, business = sdkauth.AntigravityAICodeBaseURL, "https://businessaicode.googleapis.com"
	const free = `{"licenses":[{"userTier":"free-tier"}]}`
	const otherFirst = `{"licenses":[{"userTier":"tier-a","projectId":"project-a"},{"userTier":"tier-b","projectId":"project-b"}]}`
	const otherOnly = `{"licenses":[{"userTier":"tier-a","projectId":"project-a"}]}`
	for _, tc := range []struct {
		name, base, target, body, wantTier string
	}{
		{"consumer override keeps a free tier", business, consumer, free, "free-tier"},
		{"consumer override keeps the first licence", business, consumer, otherFirst, "tier-a"},
		{"business override selects the credential project", consumer, business, otherFirst, "tier-b"},
		{"business override refuses another project", consumer, business, otherOnly, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: enterpriseSDKTransport(func(req *http.Request) (*http.Response, error) {
				if got := req.URL.String(); got != tc.target+"/custom" {
					t.Errorf("request URL = %q, want the override", got)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			parsed, status, errFetch := sdkauth.FetchAICodeLicenses(t.Context(), sdkauth.AICodeProbeRequest{
				BaseURL: tc.base, EndpointURL: tc.target + "/custom",
				AccessToken: "fixture", QuotaProject: "project-b", HTTPClient: client,
			})
			if tc.wantTier == "" {
				if parsed != nil || !errors.Is(errFetch, sdkauth.ErrAICodeNoLicenseForProject) {
					t.Fatalf("FetchAICodeLicenses = (%+v, %v), want ErrAICodeNoLicenseForProject", parsed, errFetch)
				}
				return
			}
			if errFetch != nil || status != sdkauth.AntigravityProbeStatusSuccess || parsed.PrimaryUserTier() != tc.wantTier {
				t.Fatalf("FetchAICodeLicenses = (%+v, %v, %v), want tier %q", parsed, status, errFetch, tc.wantTier)
			}
		})
	}
}
