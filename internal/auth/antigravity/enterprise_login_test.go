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
			return jsonResponse(`{"access_token":"aicode-only","expires_in":3600,"scope":"` + AICodeScope + `"}`), nil
		case BusinessAICodeAPIEndpoint + AICodeFetchLicensesPath:
			licenceReq = req
			return jsonResponse(`{"licenses":[{"userTier":"enterprise-tier","tierDisplayName":"Enterprise"}]}`), nil
		}
		t.Fatalf("unexpected request to %s", req.URL)
		return nil, nil
	})}

	project, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "projects/acme-gemini-prod")
	if err != nil {
		t.Fatalf("FetchEnterpriseLoginProject error = %v", err)
	}
	want := LoginProject{ID: "acme-gemini-prod", PaidTier: "enterprise-tier", AuthMode: AuthModeBusinessLicensedEnterprise, AICodeScopeVerified: true}
	if project != want {
		t.Fatalf("project = %+v, want %+v", project, want)
	}
	if tokenForm.Get("grant_type") != "refresh_token" || tokenForm.Get("refresh_token") != "refresh-1" || tokenForm.Get("scope") != AICodeScope {
		t.Fatalf("token exchange form = %v, want a refresh grant limited to the AICode scope", tokenForm)
	}
	if licenceReq == nil {
		t.Fatal("licence endpoint was not called")
	}
	if got := licenceReq.Header.Get("Authorization"); got != "Bearer aicode-only" {
		t.Fatalf("licence Authorization = %q, want the AICode-scoped token", got)
	}
	if got := licenceReq.Header.Get("X-Goog-User-Project"); got != "acme-gemini-prod" {
		t.Fatalf("licence X-Goog-User-Project = %q, want acme-gemini-prod", got)
	}
}

func TestFetchEnterpriseLoginProjectRejectsInvalidProjectBeforeAnyRequest(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request to %s", req.URL)
		return nil, nil
	})}
	for _, projectID := range []string{"", "default-cli-project", "Acme_Project", "projects/a/b"} {
		if _, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", projectID); err == nil {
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
		{name: "token without aicode scope", tokenBody: `{"access_token":"broad","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform"}`},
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
						body = `{"access_token":"aicode-only","expires_in":3600,"scope":"` + AICodeScope + `"}`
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
			_, err := NewAntigravityAuth(nil, client).FetchEnterpriseLoginProject(t.Context(), "refresh-1", "acme-gemini-prod")
			if err == nil {
				t.Fatal("FetchEnterpriseLoginProject error = nil, want failure")
			}
			var statusErr *HTTPStatusError
			if tc.wantStatus != 0 && (!errors.As(err, &statusErr) || statusErr.StatusCode() != tc.wantStatus) {
				t.Fatalf("error = %v, want HTTPStatusError with status %d", err, tc.wantStatus)
			}
			if strings.Contains(err.Error(), "refresh-1") || strings.Contains(err.Error(), "aicode-only") {
				t.Fatalf("error leaks a token: %v", err)
			}
		})
	}
}
