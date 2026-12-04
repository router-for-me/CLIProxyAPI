package auth

import "testing"

func TestResolveAntigravityAICodeLocation(t *testing.T) {
	cases := []struct {
		name string
		auth *Auth
		want string
	}{
		{name: "nil", auth: nil, want: ""},
		{name: "none", auth: &Auth{Metadata: map[string]any{"project_id": "pj-1"}}, want: ""},
		{name: "metadata", auth: &Auth{Metadata: map[string]any{"aicode_location": " EU "}}, want: "eu"},
		{name: "attribute wins", auth: &Auth{Attributes: map[string]string{"aicode_location": "us"}, Metadata: map[string]any{"aicode_location": "eu"}}, want: "us"},
		{name: "invalid attribute falls back", auth: &Auth{Attributes: map[string]string{"aicode_location": "eu.evil"}, Metadata: map[string]any{"aicode_location": "global"}}, want: "global"},
		{name: "invalid", auth: &Auth{Metadata: map[string]any{"aicode_location": "eu/x"}}, want: ""},
		{name: "not a string", auth: &Auth{Metadata: map[string]any{"aicode_location": 1}}, want: ""},
	}
	for _, tc := range cases {
		if got := ResolveAntigravityAICodeLocation(tc.auth); got != tc.want {
			t.Errorf("%s: ResolveAntigravityAICodeLocation() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestResolveAntigravityCustomAICodeBaseURLFromLicenseLocation(t *testing.T) {
	cases := []struct {
		name         string
		auth         *Auth
		wantURL      string
		wantExplicit bool
	}{
		{name: "no location keeps the default", auth: &Auth{Metadata: map[string]any{"project_id": "pj-1"}}, wantURL: "", wantExplicit: false},
		{name: "eu", auth: &Auth{Metadata: map[string]any{"aicode_location": "eu"}}, wantURL: "https://businessaicode.eu.rep.googleapis.com", wantExplicit: true},
		{name: "global", auth: &Auth{Metadata: map[string]any{"aicode_location": "global"}}, wantURL: "https://businessaicode.googleapis.com", wantExplicit: true},
		{
			name:         "administrator base_url wins",
			auth:         &Auth{Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com"}, Metadata: map[string]any{"aicode_location": "eu"}},
			wantURL:      "https://businessaicode.googleapis.com",
			wantExplicit: true,
		},
		{name: "metadata base_url is still ignored", auth: &Auth{Metadata: map[string]any{"base_url": "https://businessaicode.googleapis.com"}}, wantURL: "", wantExplicit: false},
	}
	for _, tc := range cases {
		gotURL, gotExplicit := ResolveAntigravityCustomAICodeBaseURL(tc.auth)
		if gotURL != tc.wantURL || gotExplicit != tc.wantExplicit {
			t.Errorf("%s: ResolveAntigravityCustomAICodeBaseURL() = (%q, %v), want (%q, %v)", tc.name, gotURL, gotExplicit, tc.wantURL, tc.wantExplicit)
		}
	}
}
