package auth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

func businessLicenseProbeClient(t *testing.T, seenURL *string, body string) *http.Client {
	t.Helper()
	return &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
		*seenURL = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
}

func TestAICodeProbesAddressTheBusinessLicenseResource(t *testing.T) {
	const configBody = `{"availableExperiences":[{"name":"gemini-3.8-flash-medium","model":{"modelId":"gemini-3.8-flash"}}]}`
	cases := []struct {
		name     string
		baseURL  string
		location string
		wantURL  string
	}{
		{
			name:     "eu license",
			baseURL:  "https://businessaicode.eu.rep.googleapis.com",
			location: "eu",
			wantURL:  "https://businessaicode.eu.rep.googleapis.com/v1alpha/projects/pj-1/locations/eu:fetchConfig?entitlement.user_tier=gcp-ge-standard-tier",
		},
		{
			name:     "global license",
			baseURL:  antigravity.BusinessAICodeAPIEndpoint,
			location: "global",
			wantURL:  "https://businessaicode.googleapis.com/v1alpha/projects/pj-1/locations/global:fetchConfig?entitlement.user_tier=gcp-ge-standard-tier",
		},
		{
			name:    "business endpoint without location keeps the collection path",
			baseURL: antigravity.BusinessAICodeAPIEndpoint,
			wantURL: "https://businessaicode.googleapis.com/v1alpha:fetchConfig",
		},
		{
			name:     "another business endpoint ignores the location",
			baseURL:  antigravity.BusinessAICodeAPIEndpoint,
			location: "eu",
			wantURL:  "https://businessaicode.googleapis.com/v1alpha:fetchConfig",
		},
		{
			name:     "consumer endpoint ignores a location",
			baseURL:  antigravity.AICodeAPIEndpoint,
			location: "eu",
			wantURL:  "https://aicode.googleapis.com/v1alpha:fetchConfig",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seenURL string
			_, status, errFetch := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
				BaseURL:      tc.baseURL,
				AccessToken:  "tok",
				QuotaProject: "pj-1",
				Location:     tc.location,
				UserTier:     "gcp-ge-standard-tier",
				HTTPClient:   businessLicenseProbeClient(t, &seenURL, configBody),
			})
			if errFetch != nil || status != AntigravityProbeStatusSuccess {
				t.Fatalf("FetchAICodeConfig = (status=%v, err=%v)", status, errFetch)
			}
			if seenURL != tc.wantURL {
				t.Fatalf("URL = %q, want %q", seenURL, tc.wantURL)
			}
		})
	}

	t.Run("fetchQuotaStatus", func(t *testing.T) {
		for _, tc := range []struct {
			location, wantURL string
		}{
			{location: "eu", wantURL: "https://businessaicode.eu.rep.googleapis.com/v1alpha/projects/pj-1/locations/eu:fetchQuotaStatus?entitlement.user_tier=gcp-ge-standard-tier"},
			{location: "", wantURL: "https://businessaicode.eu.rep.googleapis.com/v1alpha:fetchQuotaStatus?parent=projects%2Fpj-1"},
		} {
			var seenURL string
			if _, _, errFetch := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
				BaseURL:      "https://businessaicode.eu.rep.googleapis.com",
				AccessToken:  "tok",
				QuotaProject: "pj-1",
				Location:     tc.location,
				UserTier:     "gcp-ge-standard-tier",
				HTTPClient: businessLicenseProbeClient(t, &seenURL, `{"groups":[{"displayName":"Gemini Enterprise Quota",`+
					`"buckets":[{"bucketId":"gemini-enterprise-weekly","window":"weekly","resetTime":"2026-12-09T15:38:48Z","remainingFraction":0.99996}]}],"overageInfo":{}}`),
			}); errFetch != nil {
				t.Fatalf("FetchAICodeQuotaStatus(location=%q) error: %v", tc.location, errFetch)
			}
			if seenURL != tc.wantURL {
				t.Fatalf("location=%q: URL = %q, want %q", tc.location, seenURL, tc.wantURL)
			}
		}
	})
}

func TestFetchAICodeLicensesSelectsTheRequestedLicense(t *testing.T) {
	const body = `{"licenses":[
		{"userTier":"us-tier","projectId":"pj-1","location":"us"},
		{"userTier":"other-project-tier","projectId":"pj-2","location":"eu"},
		{"userTier":"gcp-ge-standard-tier","projectId":"pj-1","location":"eu"}
	]}`
	for _, tc := range []struct {
		name, location, want string
	}{
		{name: "requested license", location: "eu", want: "gcp-ge-standard-tier"},
		{name: "no location keeps the first license", location: "", want: "us-tier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seenURL string
			resp, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
				BaseURL:      "https://businessaicode.eu.rep.googleapis.com",
				AccessToken:  "tok",
				QuotaProject: "projects/pj-1",
				Location:     tc.location,
				HTTPClient:   businessLicenseProbeClient(t, &seenURL, body),
			})
			if errFetch != nil || status != AntigravityProbeStatusSuccess {
				t.Fatalf("FetchAICodeLicenses = (status=%v, err=%v)", status, errFetch)
			}
			if seenURL != "https://businessaicode.eu.rep.googleapis.com/v1alpha:fetchLicenses" {
				t.Fatalf("URL = %q, want the collection-level fetchLicenses", seenURL)
			}
			if got := resp.PrimaryUserTier(); got != tc.want {
				t.Fatalf("PrimaryUserTier() = %q, want %q", got, tc.want)
			}
			if len(resp.Licenses) != 3 {
				t.Fatalf("Licenses = %+v, want all three licenses", resp.Licenses)
			}
		})
	}

	t.Run("no license on the requested project and location", func(t *testing.T) {
		var seenURL string
		resp, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
			BaseURL:      "https://businessaicode.eu.rep.googleapis.com",
			AccessToken:  "tok",
			QuotaProject: "pj-1",
			Location:     "eu",
			HTTPClient: businessLicenseProbeClient(t, &seenURL, `{"licenses":[
				{"userTier":"us-tier","projectId":"pj-1","location":"us"},
				{"userTier":"other-project-tier","projectId":"pj-2","location":"eu"}
			]}`),
		})
		if errFetch == nil || status != AntigravityProbeStatusForbidden {
			t.Fatalf("FetchAICodeLicenses = (tier=%q, status=%v, err=%v), want a forbidden status and no license", resp.PrimaryUserTier(), status, errFetch)
		}
	})
}

func TestAICodeLicenseProbeNamesItsProjectWithoutAuthMode(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, wantHeader string
	}{
		{name: "license endpoint", baseURL: "https://businessaicode.eu.rep.googleapis.com", wantHeader: "pj-1"},
		{name: "another endpoint keeps the auth mode policy", baseURL: antigravity.BusinessAICodeAPIEndpoint, wantHeader: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seenHeader []string
			client := &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				seenHeader = req.Header.Values("X-Goog-User-Project")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"licenses":[{"userTier":"gcp-ge-standard-tier","projectId":"pj-1","location":"eu"}]}`)),
				}, nil
			})}
			if _, _, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
				BaseURL:      tc.baseURL,
				AccessToken:  "tok",
				QuotaProject: "pj-1",
				Location:     "eu",
				HTTPClient:   client,
			}); errFetch != nil && tc.wantHeader != "" {
				t.Fatalf("FetchAICodeLicenses error: %v", errFetch)
			}
			if got := strings.Join(seenHeader, ","); got != tc.wantHeader {
				t.Fatalf("X-Goog-User-Project = %q, want %q", got, tc.wantHeader)
			}
		})
	}
}
