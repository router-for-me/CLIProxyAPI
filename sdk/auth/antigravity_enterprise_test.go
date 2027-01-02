package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestBuildAntigravityLoginAuthRecordsAuthMode(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}

	enterprise := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", antigravity.LoginProject{
		ID:       "acme-gemini-prod",
		PaidTier: "enterprise-tier",
		AuthMode: antigravity.AuthModeBusinessLicensedEnterprise,
	})
	if enterprise == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil for an enterprise login")
	}
	if got, _ := enterprise.Metadata["auth_mode"].(string); got != antigravity.AuthModeBusinessLicensedEnterprise {
		t.Fatalf("Metadata[auth_mode] = %q, want %q", got, antigravity.AuthModeBusinessLicensedEnterprise)
	}
	if got, _ := enterprise.Metadata["project_id"].(string); got != "acme-gemini-prod" {
		t.Fatalf("Metadata[project_id] = %q, want acme-gemini-prod", got)
	}

	consumer := BuildAntigravityLoginAuth(token, "user@example.com", "10002", antigravity.LoginProject{ID: "consumer-proj-1"})
	if consumer == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil for a consumer login")
	}
	if _, present := consumer.Metadata["auth_mode"]; present {
		t.Fatal("a login without a chosen mode must not write auth_mode")
	}
	if _, present := consumer.Metadata["quota_project"]; present {
		t.Fatal("a consumer login must leave a stored quota_project untouched")
	}
}

// aicode_scope_granted records the auth/aicode scope only. Verifying an
// enterprise licence proves the cloud-platform grant and must not be recorded
// as an auth/aicode grant; the Business AICode route is checked against the
// persisted scope string instead.
func TestBuildAntigravityLoginAuthRecordsOnlyTheAICodeScope(t *testing.T) {
	enterprise := antigravity.LoginProject{ID: "acme-gemini-prod", AuthMode: antigravity.AuthModeBusinessLicensedEnterprise}
	for _, tc := range []struct {
		name, scope string
		project     antigravity.LoginProject
		want        bool
	}{
		{"enterprise login without scope", "", enterprise, false},
		{"enterprise login with cloud-platform only", antigravity.BusinessAICodeScope, enterprise, false},
		{"enterprise login with both scopes", antigravity.BusinessAICodeScope + " " + antigravity.AICodeScope, enterprise, true},
		{"consumer login without scope", "", antigravity.LoginProject{ID: "consumer-proj-1"}, false},
		{"consumer login with auth/aicode", antigravity.AICodeScope, antigravity.LoginProject{ID: "consumer-proj-1"}, true},
	} {
		token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600, Scope: tc.scope}
		record := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", tc.project)
		if record == nil {
			t.Fatalf("%s: BuildAntigravityLoginAuth() returned nil", tc.name)
		}
		if got, _ := record.Metadata["aicode_scope_granted"].(bool); got != tc.want {
			t.Errorf("%s: aicode_scope_granted = %v, want %v", tc.name, got, tc.want)
		}
		if got, _ := record.Metadata["scope"].(string); got != tc.scope {
			t.Errorf("%s: scope = %q, want %q", tc.name, got, tc.scope)
		}
	}
}

// A stored quota_project outranks project_id. An enterprise login writes an
// empty value so the save merge cannot restore a project it never verified.
func TestBuildAntigravityLoginAuthClearsStaleEnterpriseQuotaProject(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}
	record := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", antigravity.LoginProject{
		ID:       "new-project",
		AuthMode: antigravity.AuthModeBusinessLicensedEnterprise,
	})
	if record == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil")
	}
	coreauth.MergeExistingAuthMetadata(record, map[string]any{"quota_project": "old-project", "priority": float64(4)})
	if got := coreauth.ResolveAntigravityAICodeQuotaProject(record); got != "new-project" {
		t.Fatalf("quota project after merge = %q, want the verified new-project", got)
	}
	if got, _ := record.Metadata["priority"].(float64); got != 4 {
		t.Fatalf("priority = %v, want operator metadata preserved", record.Metadata["priority"])
	}
}

// Business AICode binds the licence location in the request path, so the login
// must keep the location the licence check returned.
func TestBuildAntigravityLoginAuthRecordsLicenseLocation(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}
	for _, tc := range []struct {
		name     string
		location string
		want     string
	}{
		{"licence location", "europe", "europe"},
		{"missing location", "", antigravity.DefaultBusinessLicenseLocation},
		{"unsafe location", "../v1internal", antigravity.DefaultBusinessLicenseLocation},
	} {
		record := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", antigravity.LoginProject{
			ID:              "acme-gemini-prod",
			AuthMode:        antigravity.AuthModeBusinessLicensedEnterprise,
			LicenseLocation: tc.location,
		})
		if record == nil {
			t.Fatalf("%s: BuildAntigravityLoginAuth() returned nil", tc.name)
		}
		if got, _ := record.Metadata["license_location"].(string); got != tc.want {
			t.Errorf("%s: license_location = %q, want %q", tc.name, got, tc.want)
		}
		if got := coreauth.AntigravityLicenseLocation(record); got != tc.want {
			t.Errorf("%s: AntigravityLicenseLocation = %q, want %q", tc.name, got, tc.want)
		}
	}

	consumer := BuildAntigravityLoginAuth(token, "user@example.com", "10002", antigravity.LoginProject{ID: "consumer-proj-1"})
	if _, present := consumer.Metadata["license_location"]; present {
		t.Fatal("a consumer login must not write license_location")
	}
}

// The licence and config probes must use the paths Business AICode serves.
func TestAICodeProbesUseBusinessPaths(t *testing.T) {
	var seenURLs []string
	client := &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
		seenURLs = append(seenURLs, req.URL.String())
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{}`)),
		}, nil
	})}
	req := AICodeProbeRequest{
		BaseURL:         antigravity.BusinessAICodeAPIEndpoint,
		AuthMode:        antigravity.AuthModeBusinessLicensedEnterprise,
		AccessToken:     "business-tok",
		QuotaProject:    "projects/acme-gemini-prod",
		UserTier:        "enterprise-tier",
		LicenseLocation: "europe",
		HTTPClient:      client,
	}
	_, _, _ = FetchAICodeLicenses(context.Background(), req)
	_, _, _ = FetchAICodeConfig(context.Background(), req)
	want := []string{
		"https://businessaicode.googleapis.com/v1beta:fetchLicenses",
		"https://businessaicode.googleapis.com/v1beta/projects/acme-gemini-prod/locations/europe:fetchConfig?entitlement.userTier=enterprise-tier",
	}
	if !slices.Equal(seenURLs, want) {
		t.Fatalf("probe URLs = %q, want %q", seenURLs, want)
	}
}

// An account can hold licences for several projects. The catalog refresh must
// report the tier of the credential's own project, as the login does, and must
// never publish the tier of a licence that names another project.
func TestFetchAICodeLicensesSelectsOnlyTheCredentialProject(t *testing.T) {
	const bound = `{"licenses":[` +
		`{"userTier":"tier-a","projectId":"project-a","location":"global"},` +
		`{"userTier":"tier-b","projectId":"projects/project-b","location":"global"}]}`
	const unbound = `{"licenses":[{"userTier":"tier-u"},{"userTier":"tier-v"}]}`
	const accountWide = `{"userTier":"enterprise-tier"}`
	const accountWideUntiered = `{"user_tier":"enterprise-tier","licenses":[{"tierDisplayName":"Enterprise"}]}`
	const accountTierBesideBound = `{"userTier":"enterprise-tier","licenses":[{"userTier":"tier-a","projectId":"project-a"}]}`
	// The login accepts these shapes and skips the free tier in them, so the
	// catalog refresh must report the same tier.
	const freeBeforePaid = `{"licenses":[{"userTier":"free-tier"},{"userTier":"paid-tier"}]}`
	const freeBesideAccountTier = `{"userTier":"enterprise-tier","licenses":[{"userTier":"free-tier"}]}`
	const freeBoundBeforePaid = `{"licenses":[{"userTier":"Free-Tier","projectId":"project-c"},{"userTier":"paid-tier","projectId":"projects/project-c"}]}`
	const noUsableTier = `{"userTier":"free-tier","licenses":[{"userTier":"free-tier"},{"userTier":"bad tier"}]}`
	fetch := func(body, baseURL, quotaProject string) (*AICodeLicensesResponse, AntigravityProbeStatus, error) {
		client := &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
		return FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
			BaseURL:      baseURL,
			AuthMode:     antigravity.AuthModeBusinessLicensedEnterprise,
			AccessToken:  "business-tok",
			QuotaProject: quotaProject,
			HTTPClient:   client,
		})
	}

	for _, tc := range []struct {
		name, body, baseURL, quotaProject, wantTier string
		wantLicences                                int
	}{
		{"credential on the second project", bound, antigravity.BusinessAICodeAPIEndpoint, "projects/project-b", "tier-b", 1},
		{"credential on the first project", bound, antigravity.BusinessAICodeAPIEndpoint, "project-a", "tier-a", 1},
		{"credential on a project without a licence", bound, antigravity.BusinessAICodeAPIEndpoint, "project-c", "", 0},
		{"response that names no project is account-wide", unbound, antigravity.BusinessAICodeAPIEndpoint, "project-c", "tier-u", 1},
		{"account-wide tier without licence entries", accountWide, antigravity.BusinessAICodeAPIEndpoint, "project-c", "enterprise-tier", 0},
		{"account-wide tier beside licences without a tier", accountWideUntiered, antigravity.BusinessAICodeAPIEndpoint, "project-c", "enterprise-tier", 1},
		{"account tier is no proof once a licence names a project", accountTierBesideBound, antigravity.BusinessAICodeAPIEndpoint, "project-c", "", 0},
		{"free tier before a paid licence is skipped", freeBeforePaid, antigravity.BusinessAICodeAPIEndpoint, "project-c", "paid-tier", 1},
		{"account-wide tier outranks a free licence", freeBesideAccountTier, antigravity.BusinessAICodeAPIEndpoint, "project-c", "enterprise-tier", 1},
		{"free tier bound to the project is skipped", freeBoundBeforePaid, antigravity.BusinessAICodeAPIEndpoint, "project-c", "paid-tier", 1},
		{"free and malformed tiers are no licence", noUsableTier, antigravity.BusinessAICodeAPIEndpoint, "project-c", "", 0},
		{"consumer host keeps a free tier", freeBeforePaid, AntigravityAICodeBaseURL, "project-c", "free-tier", 2},
		{"account-wide tier on a proxied Business host", accountWide, "https://businessaicode.proxy.example", "project-c", "enterprise-tier", 0},
		{"account-wide tier on a consumer host", accountWide, AntigravityAICodeBaseURL, "project-c", "enterprise-tier", 0},
		{"credential without a project has nothing to prove", bound, antigravity.BusinessAICodeAPIEndpoint, "", "tier-a", 2},
		{"consumer host keeps the first licence", bound, AntigravityAICodeBaseURL, "project-c", "tier-a", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, status, errFetch := fetch(tc.body, tc.baseURL, tc.quotaProject)
			if tc.wantTier == "" {
				if parsed != nil || status == AntigravityProbeStatusSuccess || !errors.Is(errFetch, ErrAICodeNoLicenseForProject) {
					t.Fatalf("FetchAICodeLicenses = (%+v, %v, %v), want no licence for the project", parsed, status, errFetch)
				}
				return
			}
			if errFetch != nil || status != AntigravityProbeStatusSuccess {
				t.Fatalf("FetchAICodeLicenses = (%v, %v)", status, errFetch)
			}
			if got := parsed.PrimaryUserTier(); got != tc.wantTier || parsed.UserTier != tc.wantTier {
				t.Fatalf("tier = (%q, %q), want %q", got, parsed.UserTier, tc.wantTier)
			}
			if len(parsed.Licenses) != tc.wantLicences {
				t.Fatalf("licences = %d, want %d", len(parsed.Licenses), tc.wantLicences)
			}
		})
	}
}

func TestResolveAntigravityLoginSelection(t *testing.T) {
	enterprise := antigravity.AuthModeBusinessLicensedEnterprise
	for _, tc := range []struct {
		name, mode, projectID string
		want                  antigravityLoginSelection
		wantErr               bool
	}{
		{name: "no mode keeps the consumer flow"},
		{name: "project without a mode is not read", projectID: "acme-gemini-prod"},
		{name: "consumer", mode: " Personal_Consumer ", want: antigravityLoginSelection{authMode: antigravity.AuthModePersonalConsumer}},
		{name: "enterprise", mode: enterprise, projectID: "projects/acme-gemini-prod", want: antigravityLoginSelection{authMode: enterprise, projectID: "acme-gemini-prod"}},
		{name: "enterprise without a project", mode: enterprise, wantErr: true},
		{name: "enterprise with an invalid project", mode: enterprise, projectID: "Acme_Project", wantErr: true},
		{name: "unknown mode", mode: "business_agent_platform_paygo", projectID: "acme-gemini-prod", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := &LoginOptions{ProjectID: tc.projectID, Metadata: map[string]string{}}
			if tc.mode != "" {
				opts.Metadata[AntigravityAuthModeMetadataKey] = tc.mode
			}
			got, errResolve := resolveAntigravityLoginSelection(opts)
			if (errResolve != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("resolveAntigravityLoginSelection() = (%+v, %v), want (%+v, error=%v)", got, errResolve, tc.want, tc.wantErr)
			}
		})
	}
	if got, errResolve := resolveAntigravityLoginSelection(nil); errResolve != nil || got != (antigravityLoginSelection{}) {
		t.Fatalf("resolveAntigravityLoginSelection(nil) = (%+v, %v), want the consumer flow", got, errResolve)
	}
}

// An unusable account type must fail before the callback server or browser starts.
func TestAntigravityLoginRejectsInvalidEnterpriseOptionsBeforeOAuth(t *testing.T) {
	_, errLogin := AntigravityAuthenticator{}.Login(t.Context(), &config.Config{}, &LoginOptions{
		NoBrowser: true,
		Metadata:  map[string]string{AntigravityAuthModeMetadataKey: antigravity.AuthModeBusinessLicensedEnterprise},
	})
	if errLogin == nil || !strings.Contains(errLogin.Error(), "project ID is required") {
		t.Fatalf("Login error = %v, want the missing project error", errLogin)
	}
}

// The command-line enterprise login verifies the licence instead of running
// consumer onboarding, and saves the same record as the management login.
func TestCompleteAntigravityLoginEnterpriseVerifiesLicence(t *testing.T) {
	newClient := func(t *testing.T, licences string, seen *[]string) *http.Client {
		t.Helper()
		return &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
			body := ""
			switch {
			case req.URL.String() == antigravity.TokenEndpoint:
				raw, _ := io.ReadAll(req.Body)
				form, _ := url.ParseQuery(string(raw))
				*seen = append(*seen, "token:"+form.Get("grant_type"))
				body = `{"access_token":"login-token","refresh_token":"login-refresh","expires_in":3600,"token_type":"Bearer"}`
				if form.Get("grant_type") == "refresh_token" {
					body = `{"access_token":"business-token","expires_in":3600,"scope":"` + form.Get("scope") + `"}`
				}
			case strings.HasPrefix(req.URL.String(), antigravity.UserInfoEndpoint):
				*seen = append(*seen, "userinfo")
				body = `{"email":"admin@acme.example","id":"10001","verified_email":true}`
			case req.URL.String() == antigravity.BusinessAICodeAPIEndpoint+antigravity.BusinessAICodeFetchLicensesPath:
				*seen = append(*seen, "licences")
				body = licences
			default:
				t.Fatalf("unexpected request to %s", req.URL)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
	}
	selection := antigravityLoginSelection{authMode: antigravity.AuthModeBusinessLicensedEnterprise, projectID: "acme-gemini-prod"}

	t.Run("licensed project", func(t *testing.T) {
		var seen []string
		client := newClient(t, `{"licenses":[{"userTier":"enterprise-tier","projectId":"acme-gemini-prod","location":"europe"}]}`, &seen)
		record, errLogin := completeAntigravityLogin(t.Context(), antigravity.NewAntigravityAuth(nil, client), "auth-code", "http://localhost:51121/oauth-callback", "verifier", false, selection)
		if errLogin != nil {
			t.Fatalf("completeAntigravityLogin error: %v", errLogin)
		}
		if want := []string{"token:authorization_code", "userinfo", "token:refresh_token", "licences"}; !slices.Equal(seen, want) {
			t.Fatalf("requests = %q, want %q without consumer onboarding", seen, want)
		}
		for key, want := range map[string]any{
			"auth_mode":        antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id":       "acme-gemini-prod",
			"paid_tier":        "enterprise-tier",
			"license_location": "europe",
			"quota_project":    "",
			// The stub authorization response grants no scope, and this flag is
			// about auth/aicode only.
			"aicode_scope_granted": false,
		} {
			if got := record.Metadata[key]; got != want {
				t.Errorf("Metadata[%s] = %v, want %v", key, got, want)
			}
		}
		if tokenScope := coreauth.AntigravityAICodeTokenScope(record); tokenScope != antigravity.BusinessAICodeScope || coreauth.AntigravityAICodeGrantDeniedForScope(record, tokenScope) {
			t.Errorf("saved credential: token scope %q, denied = %v; want the Business AICode scope and no denial",
				tokenScope, coreauth.AntigravityAICodeGrantDeniedForScope(record, tokenScope))
		}
	})

	t.Run("no licence saves nothing", func(t *testing.T) {
		var seen []string
		client := newClient(t, `{"licenses":[]}`, &seen)
		record, errLogin := completeAntigravityLogin(t.Context(), antigravity.NewAntigravityAuth(nil, client), "auth-code", "http://localhost:51121/oauth-callback", "verifier", false, selection)
		if errLogin == nil || record != nil || !strings.Contains(errLogin.Error(), "enterprise licence verification failed for project acme-gemini-prod") {
			t.Fatalf("completeAntigravityLogin = (%v, %v), want a licence verification error", record, errLogin)
		}
	})

	// A licence the account holds for another project proves nothing about the
	// project being signed in to, whatever tier it carries.
	t.Run("licence for another project saves nothing", func(t *testing.T) {
		for _, body := range []string{
			`{"licenses":[{"userTier":"enterprise-tier","projectId":"some-other-project","location":"europe"}]}`,
			`{"userTier":"enterprise-tier","licenses":[{"userTier":"enterprise-tier","projectId":"some-other-project"}]}`,
			`{"licenses":[{"userTier":true,"projectId":"acme-gemini-prod"}]}`,
		} {
			var seen []string
			record, errLogin := completeAntigravityLogin(t.Context(), antigravity.NewAntigravityAuth(nil, newClient(t, body, &seen)), "auth-code", "http://localhost:51121/oauth-callback", "verifier", false, selection)
			if errLogin == nil || record != nil || !strings.Contains(errLogin.Error(), "enterprise licence verification failed for project acme-gemini-prod") {
				t.Fatalf("completeAntigravityLogin(%s) = (%v, %v), want a licence verification error and no record", body, record, errLogin)
			}
		}
	})
}

// A login that names no account type verifies a consumer project. Saving it
// over a stored enterprise credential would keep the enterprise route for a
// project whose licence was never checked, so the save is refused.
func TestSaveAntigravityLoginRefusesConsumerProjectOverEnterpriseCredential(t *testing.T) {
	const subject = "10001"
	token := &antigravity.TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600}
	stored := func() *coreauth.Auth {
		return BuildAntigravityLoginAuth(token, "admin@acme.example", subject, antigravity.LoginProject{
			ID: "acme-gemini-prod", PaidTier: "enterprise-tier", AuthMode: antigravity.AuthModeBusinessLicensedEnterprise,
		})
	}
	save := func(t *testing.T, project antigravity.LoginProject) (*antigravityLoginTestStore, error) {
		t.Helper()
		store := &antigravityLoginTestStore{previous: stored()}
		record := BuildAntigravityLoginAuth(token, "admin@acme.example", subject, project)
		_, _, errSave := NewManager(store).saveAntigravityLogin(t.Context(), &config.Config{AuthDir: t.TempDir()}, record, "")
		return store, errSave
	}

	t.Run("unspecified mode is refused", func(t *testing.T) {
		store, errSave := save(t, antigravity.LoginProject{ID: "consumer-project"})
		if !errors.Is(errSave, ErrAntigravityEnterpriseLoginRequired) {
			t.Fatalf("save error = %v, want ErrAntigravityEnterpriseLoginRequired", errSave)
		}
		if store.saved != nil {
			t.Fatal("a refused login must not replace the stored enterprise credential")
		}
	})

	t.Run("explicit consumer mode replaces the route", func(t *testing.T) {
		store, errSave := save(t, antigravity.LoginProject{ID: "consumer-project", AuthMode: antigravity.AuthModePersonalConsumer})
		if errSave != nil || store.saved == nil {
			t.Fatalf("save error = %v, saved = %v", errSave, store.saved != nil)
		}
		if mode, project := store.saved.Metadata["auth_mode"], store.saved.Metadata["project_id"]; mode != antigravity.AuthModePersonalConsumer || project != "consumer-project" {
			t.Fatalf("saved (auth_mode, project_id) = (%v, %v), want the verified consumer route", mode, project)
		}
	})

	t.Run("enterprise mode keeps the verified project", func(t *testing.T) {
		store, errSave := save(t, antigravity.LoginProject{ID: "other-licensed-project", PaidTier: "enterprise-tier", AuthMode: antigravity.AuthModeBusinessLicensedEnterprise})
		if errSave != nil || store.saved == nil {
			t.Fatalf("save error = %v, saved = %v", errSave, store.saved != nil)
		}
		if mode, project := store.saved.Metadata["auth_mode"], store.saved.Metadata["project_id"]; mode != antigravity.AuthModeBusinessLicensedEnterprise || project != "other-licensed-project" {
			t.Fatalf("saved (auth_mode, project_id) = (%v, %v), want the newly verified enterprise project", mode, project)
		}
	})
}
