package antigravity

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestNormalizeLoginAuthMode(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"  ", "", true},
		{"personal_consumer", AuthModePersonalConsumer, true},
		{" Business_Licensed_Enterprise ", AuthModeBusinessLicensedEnterprise, true},
		{"business_agent_platform_paygo", "", false},
		{"enterprise", "", false},
	} {
		got, ok := NormalizeLoginAuthMode(tc.raw)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeLoginAuthMode(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestFetchEnterpriseLoginProjectVerifiesLicenceOnBusinessAICode(t *testing.T) {
	var tokenForm url.Values
	var licenceReq *http.Request
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case TokenEndpoint:
			body, _ := io.ReadAll(req.Body)
			tokenForm, _ = url.ParseQuery(string(body))
			return jsonResponse(`{"access_token":"business-token","expires_in":3600,"scope":"` + BusinessAICodeScope + `"}`), nil
		case "https://businessaicode.googleapis.com/v1beta:fetchLicenses":
			licenceReq = req
			// Shape returned by the live service for a licensed account.
			return jsonResponse(`{"licenses":[{"userTier":"gcp-ge-plus-tier","tierDisplayName":"Gemini Enterprise Plus","projectId":"acme-gemini-prod","location":"europe","source":"GEMINI_ENTERPRISE_CLASSIC"}]}`), nil
		}
		t.Fatalf("unexpected request to %s", req.URL)
		return nil, nil
	})}

	project, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "", "projects/acme-gemini-prod")
	if err != nil {
		t.Fatalf("FetchEnterpriseLoginProject error = %v", err)
	}
	want := LoginProject{ID: "acme-gemini-prod", PaidTier: "gcp-ge-plus-tier", AuthMode: AuthModeBusinessLicensedEnterprise, LicenseLocation: "europe"}
	if project != want {
		t.Fatalf("project = %+v, want %+v", project, want)
	}
	// Business AICode answers an AICode-only token with ACCESS_TOKEN_SCOPE_INSUFFICIENT.
	if tokenForm.Get("grant_type") != "refresh_token" || tokenForm.Get("refresh_token") != "refresh-1" || tokenForm.Get("scope") != "https://www.googleapis.com/auth/cloud-platform" {
		t.Fatalf("token exchange form = %v, want a refresh grant limited to the cloud-platform scope", tokenForm)
	}
	if licenceReq == nil {
		t.Fatal("licence endpoint was not called")
	}
	if got := licenceReq.Header.Get("Authorization"); got != "Bearer business-token" {
		t.Fatalf("licence Authorization = %q, want the Business AICode token", got)
	}
	if got := licenceReq.Header.Get("X-Goog-User-Project"); got != "acme-gemini-prod" {
		t.Fatalf("licence X-Goog-User-Project = %q, want acme-gemini-prod", got)
	}
}

// A refresh token is only redeemable by the OAuth client that issued it, so the
// licence check must exchange with the client the login used.
func TestFetchEnterpriseLoginProjectExchangesWithIssuingOAuthClient(t *testing.T) {
	for _, tc := range []struct {
		oauthClient  string
		wantClientID string
	}{
		{"", ClientID},
		{OAuthClientConsumer, ClientID},
		{OAuthClientUnified, UnifiedClientID},
	} {
		var tokenForm url.Values
		client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == TokenEndpoint {
				body, _ := io.ReadAll(req.Body)
				tokenForm, _ = url.ParseQuery(string(body))
				return jsonResponse(`{"access_token":"business-token","expires_in":3600,"scope":"` + BusinessAICodeScope + `"}`), nil
			}
			return jsonResponse(`{"licenses":[{"userTier":"gcp-ge-plus-tier","projectId":"acme-gemini-prod","location":"europe"}]}`), nil
		})}
		if _, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", tc.oauthClient, "acme-gemini-prod"); err != nil {
			t.Fatalf("FetchEnterpriseLoginProject(oauth client %q) error = %v", tc.oauthClient, err)
		}
		if got := tokenForm.Get("client_id"); got != tc.wantClientID {
			t.Errorf("oauth client %q: token exchange client_id = %q, want %q", tc.oauthClient, got, tc.wantClientID)
		}
		if got := tokenForm.Get("scope"); got != BusinessAICodeScope {
			t.Errorf("oauth client %q: token exchange scope = %q, want %q", tc.oauthClient, got, BusinessAICodeScope)
		}
	}
}

func TestFetchEnterpriseLoginProjectRejectsInvalidProjectBeforeAnyRequest(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request to %s", req.URL)
		return nil, nil
	})}
	for _, projectID := range []string{"", "default-cli-project", "Acme_Project", "projects/a/b"} {
		if _, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "", projectID); err == nil {
			t.Errorf("FetchEnterpriseLoginProject(%q) error = nil, want invalid project error", projectID)
		}
	}
}

func TestFetchEnterpriseLoginProjectFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tokenBody     string
		licenceStatus int
		licenceBody   string
		wantStatus    int
	}{
		{name: "token with an unusable scope", tokenBody: `{"access_token":"aicode-only","expires_in":3600,"scope":"` + AICodeScope + `"}`},
		{name: "licence denied", licenceStatus: http.StatusForbidden, licenceBody: `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`, wantStatus: http.StatusForbidden},
		{name: "in-band licence error", licenceStatus: http.StatusOK, licenceBody: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`, wantStatus: http.StatusForbidden},
		{name: "no licence", licenceStatus: http.StatusOK, licenceBody: `{"licenses":[]}`},
		{name: "free tier only", licenceStatus: http.StatusOK, licenceBody: `{"licenses":[{"userTier":"free-tier"}]}`},
		{name: "redirect is not followed", licenceStatus: http.StatusTemporaryRedirect, licenceBody: `{}`, wantStatus: http.StatusTemporaryRedirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			licenceCalls := 0
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == TokenEndpoint {
					body := tc.tokenBody
					if body == "" {
						body = `{"access_token":"business-token","expires_in":3600,"scope":"` + BusinessAICodeScope + `"}`
					}
					return jsonResponse(body), nil
				}
				licenceCalls++
				if licenceCalls > 1 {
					t.Fatal("licence response redirect was followed")
				}
				resp := jsonResponse(tc.licenceBody)
				resp.StatusCode = tc.licenceStatus
				resp.Header.Set("Location", "https://example.test/elsewhere")
				return resp, nil
			})}
			_, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "", "acme-gemini-prod")
			if err == nil {
				t.Fatal("FetchEnterpriseLoginProject error = nil, want failure")
			}
			var statusErr *HTTPStatusError
			if tc.wantStatus != 0 && (!errors.As(err, &statusErr) || statusErr.StatusCode() != tc.wantStatus) {
				t.Fatalf("error = %v, want HTTPStatusError with status %d", err, tc.wantStatus)
			}
			if strings.Contains(err.Error(), "refresh-1") || strings.Contains(err.Error(), "aicode-only") || strings.Contains(err.Error(), "business-token") {
				t.Fatalf("error leaks a token: %v", err)
			}
		})
	}
}

// A licence that names another project is never proof for the requested one,
// and a tier that is not a JSON string is not a tier.
func TestFetchEnterpriseLoginProjectRejectsLicenceForAnotherProject(t *testing.T) {
	for _, tc := range []struct{ name, licenceBody string }{
		{"licence bound to a different project", `{"licenses":[{"projectId":"project-a","location":"us","userTier":"paid-a"}]}`},
		{"top-level tier beside another project's licence", `{"userTier":"paid-a","licenses":[{"projectId":"project-a","userTier":"paid-a"}]}`},
		{"boolean tier on the requested project", `{"licenses":[{"projectId":"project-b","userTier":true}]}`},
		{"boolean top-level tier", `{"userTier":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == TokenEndpoint {
					return jsonResponse(`{"access_token":"business-token","expires_in":3600,"scope":"` + BusinessAICodeScope + `"}`), nil
				}
				return jsonResponse(tc.licenceBody), nil
			})}
			project, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "", "project-b")
			if err == nil || project != (LoginProject{}) {
				t.Fatalf("FetchEnterpriseLoginProject = (%+v, %v), want no project and an error", project, err)
			}
		})
	}
}

func TestEnterpriseLicensePrefersTheRequestedProject(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantTier, wantLocation string
	}{
		{"licence bound to the project wins",
			`{"licenses":[{"userTier":"other-tier","projectId":"other-project","location":"us"},{"userTier":"gcp-ge-plus-tier","projectId":"projects/acme-gemini-prod","location":"europe"}]}`,
			"gcp-ge-plus-tier", "europe"},
		{"first usable licence when none is bound",
			`{"licenses":[{"userTier":"free-tier"},{"userTier":"first-tier","location":"us"},{"userTier":"second-tier","location":"europe"}]}`,
			"first-tier", "us"},
		{"missing location defaults to global", `{"licenses":[{"userTier":"gcp-ge-plus-tier","projectId":"acme-gemini-prod"}]}`, "gcp-ge-plus-tier", "global"},
		{"unsafe location defaults to global", `{"licenses":[{"userTier":"gcp-ge-plus-tier","location":"us/../x"}]}`, "gcp-ge-plus-tier", "global"},
		{"top-level tier is the last resort", `{"userTier":"top-tier","licenses":[{"userTier":"free-tier"}]}`, "top-tier", "global"},
		{"free tier bound to the project is skipped",
			`{"licenses":[{"userTier":"Free-Tier","projectId":"acme-gemini-prod"},{"userTier":"paid-tier","projectId":"projects/acme-gemini-prod","location":"us"}]}`,
			"paid-tier", "us"},
		{"free top-level tier is no licence", `{"userTier":"free-tier","licenses":[{"userTier":"free-tier"}]}`, "", ""},
		{"no usable licence", `{"licenses":[{"userTier":"free-tier"},{"userTier":"bad tier"}]}`, "", ""},
		{"another project's licence is not proof", `{"licenses":[{"userTier":"other-tier","projectId":"other-project","location":"us"}]}`, "", ""},
		{"unbound licence beside another project's licence is not proof",
			`{"licenses":[{"userTier":"other-tier","projectId":"other-project"},{"userTier":"loose-tier"}]}`, "", ""},
		{"top-level tier beside another project's licence is not proof",
			`{"userTier":"top-tier","licenses":[{"userTier":"other-tier","projectId":"other-project"}]}`, "", ""},
		{"project of another JSON type still names a project", `{"licenses":[{"userTier":"other-tier","projectId":42}]}`, "", ""},
		{"non-string tier is not a tier", `{"userTier":true,"licenses":[{"userTier":true,"projectId":"acme-gemini-prod"},{"userTier":7}]}`, "", ""},
		{"non-string location defaults to global", `{"licenses":[{"userTier":"gcp-ge-plus-tier","projectId":"acme-gemini-prod","location":7}]}`, "gcp-ge-plus-tier", "global"},
		{"not an object", `[]`, "", ""},
	} {
		tier, location := enterpriseLicense([]byte(tc.body), "acme-gemini-prod")
		if tier != tc.wantTier || location != tc.wantLocation {
			t.Errorf("%s: enterpriseLicense = (%q, %q), want (%q, %q)", tc.name, tier, location, tc.wantTier, tc.wantLocation)
		}
	}
}

// Login and the catalog refresh hand SelectBusinessLicense the tiers a response
// carries. The rule for a usable tier lives in the selection, so neither caller
// can accept a free or malformed tier the other refuses.
func TestSelectBusinessLicenseAcceptsOnlyUsableTiers(t *testing.T) {
	for raw, want := range map[string]string{
		" gcp-ge-plus-tier ": "gcp-ge-plus-tier",
		"free-tier":          "",
		"FREE-TIER":          "",
		"bad tier":           "",
		"":                   "",
	} {
		if got := UsableBusinessLicenseTier(raw); got != want {
			t.Errorf("UsableBusinessLicenseTier(%q) = %q, want %q", raw, got, want)
		}
	}
	for _, tc := range []struct {
		name        string
		licenses    []BusinessLicense
		accountTier string
		wantTier    string
	}{
		{"free tier before a paid unbound licence", []BusinessLicense{{UserTier: "free-tier"}, {UserTier: " paid-tier "}}, "", "paid-tier"},
		{"free tier bound to the project", []BusinessLicense{{ProjectID: "acme-gemini-prod", UserTier: "free-tier"}, {ProjectID: "acme-gemini-prod", UserTier: "paid-tier"}}, "", "paid-tier"},
		{"account tier after a free licence", []BusinessLicense{{UserTier: "free-tier"}}, "top-tier", "top-tier"},
		{"free account tier", []BusinessLicense{{UserTier: "bad tier"}}, "free-tier", ""},
		{"free tier bound to the project is still a named project", []BusinessLicense{{ProjectID: "acme-gemini-prod", UserTier: "free-tier"}}, "top-tier", ""},
	} {
		selected, ok := SelectBusinessLicense(tc.licenses, tc.accountTier, "acme-gemini-prod")
		if ok != (tc.wantTier != "") || selected.UserTier != tc.wantTier {
			t.Errorf("%s: SelectBusinessLicense = (%q, %v), want %q", tc.name, selected.UserTier, ok, tc.wantTier)
		}
	}
}

// Paths and scopes confirmed against the live Business AICode service: the flat
// /v1alpha:<method> form used by consumer AICode does not exist there.
func TestAICodeMethodPathAndTokenScopeByRoute(t *testing.T) {
	for _, tc := range []struct {
		business                        bool
		method, project, location, want string
	}{
		{false, "generateContent", "acme-gemini-prod", "europe", "/v1alpha:generateContent"},
		{true, "generateContent", "acme-gemini-prod", "global", "/v1beta/projects/acme-gemini-prod/locations/global:generateContent"},
		{true, "streamGenerateContent", "projects/acme-gemini-prod", "Europe", "/v1beta/projects/acme-gemini-prod/locations/europe:streamGenerateContent"},
		{true, "fetchQuotaStatus", "acme-gemini-prod", "", "/v1beta/projects/acme-gemini-prod/locations/global:fetchQuotaStatus"},
		{true, "fetchConfig", "acme-gemini-prod", "../other", "/v1beta/projects/acme-gemini-prod/locations/global:fetchConfig"},
		{true, "fetchConfig", "", "global", "/v1beta:fetchConfig"},
	} {
		if got := AICodeMethodPath(tc.business, tc.method, tc.project, tc.location); got != tc.want {
			t.Errorf("AICodeMethodPath(%v, %q, %q, %q) = %q, want %q", tc.business, tc.method, tc.project, tc.location, got, tc.want)
		}
	}
	if got := AICodeTokenScope(false); got != AICodeScope {
		t.Errorf("consumer token scope = %q, want %q", got, AICodeScope)
	}
	if got := AICodeTokenScope(true); got != "https://www.googleapis.com/auth/cloud-platform" {
		t.Errorf("business token scope = %q, want the cloud-platform scope", got)
	}
	// The classification follows the host label, as execution does, so an
	// administrator endpoint that fronts Business AICode is Business everywhere.
	for rawURL, want := range map[string]bool{
		"https://businessaicode.googleapis.com":        true,
		"https://businessaicode.googleapis.com/v1beta": true,
		"https://businessaicode.googleapis.com.":       true,
		"businessaicode.proxy.example":                 true,
		"https://BusinessAICode.proxy.example:8443/x":  true,
		"https://aicode.googleapis.com":                false,
		"https://daily-cloudcode-pa.googleapis.com":    false,
		"https://proxy.example/businessaicode":         false,
		"":                                             false,
	} {
		if got := IsBusinessAICodeBaseURL(rawURL); got != want {
			t.Errorf("IsBusinessAICodeBaseURL(%q) = %v, want %v", rawURL, got, want)
		}
	}
}

func TestParseAICodeTokenGrantForScopeRequiresTheExactScope(t *testing.T) {
	business := []byte(`{"access_token":"tok","expires_in":3600,"scope":"` + BusinessAICodeScope + `"}`)
	if token, _, err := ParseAICodeTokenGrantForScope(business, BusinessAICodeScope); err != nil || token != "tok" {
		t.Fatalf("business grant = (%q, %v), want the token", token, err)
	}
	if _, _, err := ParseAICodeTokenGrant(business); !errors.Is(err, ErrUnusableAICodeTokenGrant) {
		t.Fatalf("consumer parse of a business grant error = %v, want ErrUnusableAICodeTokenGrant", err)
	}
	broad := []byte(`{"access_token":"tok","expires_in":3600,"scope":"` + BusinessAICodeScope + ` ` + AICodeScope + `"}`)
	if _, _, err := ParseAICodeTokenGrantForScope(broad, BusinessAICodeScope); !errors.Is(err, ErrUnusableAICodeTokenGrant) {
		t.Fatalf("multi-scope grant error = %v, want ErrUnusableAICodeTokenGrant", err)
	}
}
