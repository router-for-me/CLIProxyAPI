package antigravity

import "testing"

func TestNormalizeBusinessAICodeLocation(t *testing.T) {
	for raw, want := range map[string]string{
		"eu":                "eu",
		" EU ":              "eu",
		"global":            "global",
		"us":                "us",
		"europe-west4":      "europe-west4",
		"":                  "",
		"eu.evil.com":       "",
		"eu/x":              "",
		"e u":               "",
		"-eu":               "",
		"eu-":               "",
		"eu\n":              "eu",
		"eu\r\nHost: x":     "",
		"eu?alt=sse":        "",
		"businessaicode.eu": "",
	} {
		if got := NormalizeBusinessAICodeLocation(raw); got != want {
			t.Errorf("NormalizeBusinessAICodeLocation(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestBusinessAICodeEndpointForLocation(t *testing.T) {
	for location, want := range map[string]string{
		"global": "https://businessaicode.googleapis.com",
		"eu":     "https://businessaicode.eu.rep.googleapis.com",
		"US":     "https://businessaicode.us.rep.googleapis.com",
		"":       "",
		"eu.x":   "",
	} {
		if got := BusinessAICodeEndpointForLocation(location); got != want {
			t.Errorf("BusinessAICodeEndpointForLocation(%q) = %q, want %q", location, got, want)
		}
	}
}

func TestBusinessAICodeResourcePath(t *testing.T) {
	cases := []struct {
		project, location, path, want string
	}{
		{"pj-1", "eu", "/v1alpha:generateContent", "/v1alpha/projects/pj-1/locations/eu:generateContent"},
		{"projects/pj-1", "eu", "/v1alpha:streamGenerateContent", "/v1alpha/projects/pj-1/locations/eu:streamGenerateContent"},
		{"pj-1", "global", "/v1alpha:fetchConfig", "/v1alpha/projects/pj-1/locations/global:fetchConfig"},
		{"pj-1", "", "/v1alpha:generateContent", "/v1alpha:generateContent"},
		{"", "eu", "/v1alpha:generateContent", "/v1alpha:generateContent"},
		{"pj/1", "eu", "/v1alpha:generateContent", "/v1alpha:generateContent"},
		{"pj-1", "eu", "/v1internal:generateContent", "/v1internal:generateContent"},
		{"pj-1", "eu", "/v1alpha:", "/v1alpha:"},
		{"pj?x", "eu", "/v1alpha:fetchConfig", "/v1alpha/projects/pj%3Fx/locations/eu:fetchConfig"},
	}
	for _, tc := range cases {
		if got := BusinessAICodeResourcePath(tc.project, tc.location, tc.path); got != tc.want {
			t.Errorf("BusinessAICodeResourcePath(%q, %q, %q) = %q, want %q", tc.project, tc.location, tc.path, got, tc.want)
		}
	}
}

func TestShouldOmitAntigravityUserProjectHeaderOnRegionalBusinessHost(t *testing.T) {
	cases := []struct {
		authMode, targetURL string
		wantOmit            bool
	}{
		{"business_licensed_enterprise", "https://businessaicode.eu.rep.googleapis.com/v1alpha:fetchLicenses", false},
		{"business_licensed_enterprise", "https://businessaicode.us.rep.googleapis.com/v1alpha:fetchLicenses", false},
		{"business_licensed_enterprise", "https://aiplatform.eu.rep.googleapis.com/v1/x", true},
		{"business_licensed_enterprise", "https://businessaicode.global.rep.googleapis.com/v1alpha:fetchLicenses", true},
		{"business_licensed_enterprise", "https://cloudcode-pa.googleapis.com/v1internal:generateContent", true},
		{"", "https://businessaicode.eu.rep.googleapis.com/v1alpha:fetchLicenses", true},
		{"business_agent_platform_paygo", "https://businessaicode.eu.rep.googleapis.com/v1alpha:fetchLicenses", true},
	}
	for _, tc := range cases {
		if got := ShouldOmitAntigravityUserProjectHeader(tc.authMode, tc.targetURL); got != tc.wantOmit {
			t.Errorf("ShouldOmitAntigravityUserProjectHeader(%q, %q) = %v, want %v", tc.authMode, tc.targetURL, got, tc.wantOmit)
		}
	}
}
