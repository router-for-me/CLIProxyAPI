package helps

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityAICodeHostAndURLResolution(t *testing.T) {
	const defaultCCPA = "https://daily-cloudcode-pa.googleapis.com"

	for _, tc := range []struct {
		url        string
		isAICode   bool
		isBusiness bool
	}{
		{url: "https://aicode.googleapis.com", isAICode: true, isBusiness: false},
		{url: "https://aicode.googleapis.com.", isAICode: true, isBusiness: false},
		{url: "https://businessaicode.googleapis.com/", isAICode: true, isBusiness: true},
		{url: "https://businessaicode.googleapis.com.", isAICode: true, isBusiness: true},
		{url: "https://preprod-aicode.sandbox.googleapis.com", isAICode: true, isBusiness: false},
		{url: "https://preprod-aicode.sandbox.googleapis.com.:443", isAICode: true, isBusiness: false},
		{url: "https://autopush-aicode.sandbox.googleapis.com:443", isAICode: true, isBusiness: false},
		{url: "https://daily-cloudcode-pa.googleapis.com", isAICode: false, isBusiness: false},
		{url: "https://enterprise.example.com", isAICode: false, isBusiness: false},
	} {
		if got := IsAntigravityAICodeHost(tc.url); got != tc.isAICode {
			t.Fatalf("IsAntigravityAICodeHost(%q) = %v, want %v", tc.url, got, tc.isAICode)
		}
		if got := IsAntigravityBusinessAICodeHost(tc.url); got != tc.isBusiness {
			t.Fatalf("IsAntigravityBusinessAICodeHost(%q) = %v, want %v", tc.url, got, tc.isBusiness)
		}
	}

	// ResolveAntigravityAICodeBaseURL honors env override > custom AICode host > default personal endpoint.
	if base, biz := ResolveAntigravityAICodeBaseURL("https://businessaicode.googleapis.com/", "https://aicode.googleapis.com"); base != "https://businessaicode.googleapis.com" || !biz {
		t.Fatalf("env override = (%q, %v), want (businessaicode, true)", base, biz)
	}
	if base, biz := ResolveAntigravityAICodeBaseURL("", "https://businessaicode.googleapis.com/"); base != "https://businessaicode.googleapis.com" || !biz {
		t.Fatalf("custom businessaicode = (%q, %v), want (businessaicode, true)", base, biz)
	}
	if base, biz := ResolveAntigravityAICodeBaseURL("", "https://preprod-aicode.sandbox.googleapis.com"); base != "https://preprod-aicode.sandbox.googleapis.com" || biz {
		t.Fatalf("custom preprod-aicode = (%q, %v), want (preprod-aicode, false)", base, biz)
	}
	if base, biz := ResolveAntigravityAICodeBaseURL("", "https://enterprise.example.com"); base != antigravity.AICodeAPIEndpoint || biz {
		t.Fatalf("non-aicode custom base = (%q, %v), want (%q, false)", base, biz, antigravity.AICodeAPIEndpoint)
	}

	// ResolveAntigravityCCPAFallbackBaseURL must NEVER return an AICode host
	// (including trailing DNS root dots or a matching custom AICODE_ENDPOINT_URL).
	for _, aicodeHost := range []string{
		"https://aicode.googleapis.com",
		"https://aicode.googleapis.com.",
		"https://businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com.",
		"https://preprod-aicode.sandbox.googleapis.com",
		"https://preprod-aicode.sandbox.googleapis.com.:443",
	} {
		if got := ResolveAntigravityCCPAFallbackBaseURL(aicodeHost, "", "", defaultCCPA); got != defaultCCPA {
			t.Fatalf("ResolveAntigravityCCPAFallbackBaseURL(explicit=%q) = %q, want %q", aicodeHost, got, defaultCCPA)
		}
		if got := ResolveAntigravityCCPAFallbackBaseURL("", aicodeHost, "", defaultCCPA); got != defaultCCPA {
			t.Fatalf("ResolveAntigravityCCPAFallbackBaseURL(custom=%q) = %q, want %q", aicodeHost, got, defaultCCPA)
		}
	}
	for _, tc := range []struct {
		name   string
		custom string
		target string
		want   string
	}{
		{
			name:   "matching_custom_aicode_endpoint_url",
			custom: "https://custom-aicode-gw.internal:8443",
			target: "https://custom-aicode-gw.internal:8443",
			want:   defaultCCPA,
		},
		{
			name:   "matching_custom_aicode_endpoint_url_trailing_dot_and_case",
			custom: "https://CUSTOM-AICODE-GW.INTERNAL.",
			target: "https://custom-aicode-gw.internal:8443",
			want:   defaultCCPA,
		},
		{
			name:   "distinct_non_aicode_enterprise_host",
			custom: "https://enterprise.example.com/",
			target: "https://custom-aicode-gw.internal",
			want:   "https://enterprise.example.com",
		},
	} {
		if got := ResolveAntigravityCCPAFallbackBaseURL("", tc.custom, tc.target, defaultCCPA); got != tc.want {
			t.Fatalf("%s: ResolveAntigravityCCPAFallbackBaseURL = %q, want %q", tc.name, got, tc.want)
		}
	}

	if got := FormatAntigravityRequestURL("https://aicode.googleapis.com/", "/v1alpha:streamGenerateContent", true, ""); got != "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse" {
		t.Fatalf("FormatAntigravityRequestURL(stream) = %q", got)
	}
	if got := FormatAntigravityRequestURL("https://aicode.googleapis.com", "/v1alpha:generateContent", false, "json"); got != "https://aicode.googleapis.com/v1alpha:generateContent?$alt=json" {
		t.Fatalf("FormatAntigravityRequestURL(alt) = %q", got)
	}
}

func TestAntigravityAICodeQuotaProjectAndCacheKey(t *testing.T) {
	hdrs := http.Header{}
	hdrs.Set("x-goog-user-project", "hdr-proj")

	authAttr := &cliproxyauth.Auth{
		ID:                "a1",
		RegistrationEpoch: 3,
		Attributes:        map[string]string{"quota_project": "attr-proj"},
		Metadata:          map[string]any{"quota_project": "meta-proj", "refresh_token": "rt-1"},
	}
	if got := AntigravityAICodeQuotaProject(authAttr, hdrs, "legacy-proj"); got != "attr-proj" {
		t.Fatalf("quota project attr priority = %q, want attr-proj", got)
	}
	authMeta := &cliproxyauth.Auth{Metadata: map[string]any{"quota_project": "meta-proj"}}
	if got := AntigravityAICodeQuotaProject(authMeta, hdrs, "legacy-proj"); got != "meta-proj" {
		t.Fatalf("quota project meta priority = %q, want meta-proj", got)
	}
	if got := AntigravityAICodeQuotaProject(&cliproxyauth.Auth{}, hdrs, "legacy-proj"); got != "hdr-proj" {
		t.Fatalf("quota project header priority = %q, want hdr-proj", got)
	}
	if got := AntigravityAICodeQuotaProject(&cliproxyauth.Auth{}, nil, "legacy-proj"); got != "legacy-proj" {
		t.Fatalf("quota project legacy fallback = %q, want legacy-proj", got)
	}
	if got := AntigravityAICodeQuotaProject(&cliproxyauth.Auth{}, nil, ""); got != "" {
		t.Fatalf("quota project empty = %q, want empty", got)
	}

	k1 := AntigravityAICodeCacheKey(authAttr, "")
	authEpoch4 := authAttr.Clone()
	authEpoch4.RegistrationEpoch = 4
	k2 := AntigravityAICodeCacheKey(authEpoch4, "")
	if k1 == "" || k2 == "" || k1 == k2 {
		t.Fatalf("cache keys must be non-empty and isolated by RegistrationEpoch: k1=%q k2=%q", k1, k2)
	}
	if got := AntigravityAICodeCacheKey(nil, ""); got != "" {
		t.Fatalf("nil auth cache key = %q, want empty", got)
	}

	// QuotaProject strips optional projects/ prefix and rejects CR/LF injection.
	prefixedAuth := &cliproxyauth.Auth{
		Attributes: map[string]string{"quota_project": "projects/attr-prefixed"},
	}
	if got := AntigravityAICodeQuotaProject(prefixedAuth, nil, "projects/legacy"); got != "attr-prefixed" {
		t.Fatalf("prefixed attr quota_project = %q, want attr-prefixed", got)
	}
	crLFAuth := &cliproxyauth.Auth{
		Attributes: map[string]string{"quota_project": "bad\r\ninject"},
		Metadata:   map[string]any{"quota_project": "PROJECTS/meta-clean"},
	}
	if got := AntigravityAICodeQuotaProject(crLFAuth, nil, "legacy"); got != "meta-clean" {
		t.Fatalf("CRLF attr fallback quota_project = %q, want meta-clean", got)
	}
	prefixedHdrs := http.Header{}
	prefixedHdrs.Set("X-Goog-User-Project", "projects/hdr-clean")
	if got := AntigravityAICodeQuotaProject(&cliproxyauth.Auth{}, prefixedHdrs, "projects/legacy"); got != "hdr-clean" {
		t.Fatalf("prefixed header quota_project = %q, want hdr-clean", got)
	}
	if got := AntigravityAICodeQuotaProject(&cliproxyauth.Auth{}, nil, "projects/legacy-clean"); got != "legacy-clean" {
		t.Fatalf("prefixed legacy quota_project = %q, want legacy-clean", got)
	}
}

func TestFormatAntigravityBusinessParent(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "my-proj-123", want: "projects/my-proj-123"},
		{in: "projects/my-proj-123", want: "projects/my-proj-123"},
		{in: "PROJECTS/my-proj-123", want: "projects/my-proj-123"},
		{in: "  projects/my-proj-123  ", want: "projects/my-proj-123"},
		{in: "  projects/ my-proj-123  ", want: ""},
		{in: "proj-a\r\n", want: ""},
		{in: "projects/", want: ""},
		{in: "", want: ""},
		{in: "bad\r\nproj", want: ""},
		{in: "projects/projects/p", want: ""},
		{in: "projects/a/b", want: ""},
		{in: "a/b", want: ""},
		{in: "proj with space", want: ""},
		{in: "projects/proj\t1", want: ""},
		{in: "proj\x00id", want: ""},
		{in: "proj\x7fid", want: ""},
	} {
		if got := FormatAntigravityBusinessParent(tc.in); got != tc.want {
			t.Fatalf("FormatAntigravityBusinessParent(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveAntigravityAICodeBaseURLWithPreprod(t *testing.T) {
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", "", false); base != antigravity.AICodeAPIEndpoint || preprod {
		t.Fatalf("default = (%q, %v), want (%q, false)", base, preprod, antigravity.AICodeAPIEndpoint)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", "", true); base != antigravity.AICodePreprodAPIEndpoint || !preprod {
		t.Fatalf("preprod = (%q, %v), want (%q, true)", base, preprod, antigravity.AICodePreprodAPIEndpoint)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("https://businessaicode.googleapis.com/", "", true); base != "https://businessaicode.googleapis.com" || preprod {
		t.Fatalf("env overrides preprod = (%q, %v), want (businessaicode, false)", base, preprod)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("https://preprod-aicode.sandbox.googleapis.com/", "", false); base != "https://preprod-aicode.sandbox.googleapis.com" || !preprod {
		t.Fatalf("env preprod = (%q, %v), want (preprod, true)", base, preprod)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", "https://businessaicode.googleapis.com/", true); base != "https://businessaicode.googleapis.com" || preprod {
		t.Fatalf("custom business overrides preprod = (%q, %v), want (businessaicode, false)", base, preprod)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", "https://preprod-aicode.sandbox.googleapis.com/", false); base != "https://preprod-aicode.sandbox.googleapis.com" || !preprod {
		t.Fatalf("custom preprod = (%q, %v), want (preprod, true)", base, preprod)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", "https://enterprise.example.com", true); base != antigravity.AICodePreprodAPIEndpoint || !preprod {
		t.Fatalf("non-aicode custom falls through to preprod = (%q, %v), want (%q, true)", base, preprod, antigravity.AICodePreprodAPIEndpoint)
	}

	// Unsafe credential base_url (including cleartext http://businessaicode.googleapis.com)
	// must be excluded from CCPA fallback AND rejected as an AICode Bearer target.
	for _, unsafeURL := range []string{
		"http://businessaicode.googleapis.com",
		"http://aicode.googleapis.com",
		"https://user:pass@businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com/path",
		"https://businessaicode.googleapis.com?q=1",
		"https://businessaicode.googleapis.com#frag",
	} {
		if !IsAntigravityAICodeHost(unsafeURL) {
			t.Fatalf("IsAntigravityAICodeHost(%q) = false, want true for CCPA exclusion", unsafeURL)
		}
		if gotCCPA := ResolveAntigravityCCPAFallbackBaseURL("", unsafeURL, antigravity.AICodeAPIEndpoint, antigravity.DailyAPIEndpoint); gotCCPA != antigravity.DailyAPIEndpoint {
			t.Fatalf("ResolveAntigravityCCPAFallbackBaseURL(%q) = %q, want %q", unsafeURL, gotCCPA, antigravity.DailyAPIEndpoint)
		}
		if base, biz := ResolveAntigravityAICodeBaseURL("", unsafeURL); base != antigravity.AICodeAPIEndpoint || biz {
			t.Fatalf("ResolveAntigravityAICodeBaseURL(%q) = (%q, %v), want (%q, false)", unsafeURL, base, biz, antigravity.AICodeAPIEndpoint)
		}
		if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprod("", unsafeURL, true); base != antigravity.AICodePreprodAPIEndpoint || !preprod {
			t.Fatalf("ResolveAntigravityAICodeBaseURLWithPreprod(%q, preprod=true) = (%q, %v), want (%q, true)", unsafeURL, base, preprod, antigravity.AICodePreprodAPIEndpoint)
		}
	}

	// Invalid quota_project candidates are skipped consistently across attributes, metadata, headers, and raw project_id.
	for _, bad := range []string{"projects/", "projects/projects/p", "projects/ proj-a", "proj-a\r\n"} {
		auth := &cliproxyauth.Auth{
			Attributes: map[string]string{"quota_project": bad},
			Metadata:   map[string]any{"quota_project": bad, "project_id": "projects/clean-proj"},
		}
		if got := AntigravityAICodeQuotaProject(auth, http.Header{"X-Goog-User-Project": []string{bad}}, "clean-proj"); got != "clean-proj" {
			t.Fatalf("AntigravityAICodeQuotaProject(bad=%q) = %q, want clean-proj", bad, got)
		}
		authBadProject := &cliproxyauth.Auth{
			Metadata: map[string]any{"project_id": bad},
		}
		if got := AntigravityAICodeQuotaProject(authBadProject, nil, strings.TrimSpace(bad)); got != "" {
			t.Fatalf("AntigravityAICodeQuotaProject(bad raw project_id=%q) = %q, want empty", bad, got)
		}
	}

	// Legacy quotaProject / projectId / project aliases match Home precedence.
	for _, aliasKey := range []string{"quotaProject", "projectId", "project"} {
		legacyAuth := &cliproxyauth.Auth{
			Metadata: map[string]any{aliasKey: "projects/legacy-proj-1"},
		}
		if got := AntigravityAICodeQuotaProject(legacyAuth, nil, ""); got != "legacy-proj-1" {
			t.Fatalf("AntigravityAICodeQuotaProject(%s) = %q, want legacy-proj-1", aliasKey, got)
		}
	}

	// Invalid administrator endpoints and URL metadata are not accepted.
	skipAuth := &cliproxyauth.Auth{
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if base, biz := ResolveAntigravityAICodeBaseURLForAuth("", skipAuth); base != antigravity.AICodeAPIEndpoint || biz {
		t.Fatalf("metadata overrode the default endpoint: (%q, %v)", base, biz)
	}
	if base, preprod := ResolveAntigravityAICodeBaseURLWithPreprodForAuth("", skipAuth, true); base != antigravity.AICodePreprodAPIEndpoint || !preprod {
		t.Fatalf("metadata overrode the preprod endpoint: (%q, %v)", base, preprod)
	}
	crlfAuth := &cliproxyauth.Auth{
		Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if base, biz := ResolveAntigravityAICodeBaseURLForAuth("", crlfAuth); base != antigravity.AICodeAPIEndpoint || biz {
		t.Fatalf("ResolveAntigravityAICodeBaseURLForAuth(crlf only) = (%q, %v), want (%q, false)", base, biz, antigravity.AICodeAPIEndpoint)
	}
}

func TestAntigravityAICodeExperienceDefaultAndUserTierWithSelection(t *testing.T) {
	surface := &cliproxyauth.AntigravityAICodeSurfaceConfig{
		ImageGenerationExperiences: &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-img-default"},
		CommitMessageExperiences:   &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-commit-default"},
		WebSearchExperiences:       &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-search-default"},
		AgentExperiences:           &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-agent-default"},
	}
	sel := cliproxyauth.AntigravityModelSelection{
		ID:                  "gemini-4-carbon-high",
		AICodeExperience:    "exp-catalog-model",
		AICodeSurfaceConfig: surface,
		AICodeUserTier:      "g1-ultra-tier",
	}

	// Experience priority: auth attr/meta > selection.AICodeExperience > "" (never surface default directly).
	authAttr := &cliproxyauth.Auth{Attributes: map[string]string{"aicode_experience": "exp-attr"}}
	if got := AntigravityAICodeExperienceWithSelection(authAttr, sel); got != "exp-attr" {
		t.Fatalf("attr priority = %q, want exp-attr", got)
	}
	if got := AntigravityAICodeExperienceWithSelection(&cliproxyauth.Auth{}, sel); got != "exp-catalog-model" {
		t.Fatalf("catalog priority = %q, want exp-catalog-model", got)
	}
	selUnmapped := cliproxyauth.AntigravityModelSelection{ID: "unmapped-model", AICodeSurfaceConfig: surface}
	if got := AntigravityAICodeExperienceWithSelection(&cliproxyauth.Auth{}, selUnmapped); got != "" {
		t.Fatalf("unmapped experience = %q, want empty (surface default is credit-fallback only)", got)
	}

	// DefaultExperience resolves per requestType from SurfaceConfig.
	if got := AntigravityAICodeDefaultExperience(selUnmapped, "image_gen"); got != "exp-img-default" {
		t.Fatalf("default image_gen = %q, want exp-img-default", got)
	}
	if got := AntigravityAICodeDefaultExperience(selUnmapped, "web_search"); got != "exp-search-default" {
		t.Fatalf("default web_search = %q, want exp-search-default", got)
	}
	if got := AntigravityAICodeDefaultExperience(selUnmapped, "generate_commit_message"); got != "exp-commit-default" {
		t.Fatalf("default commit = %q, want exp-commit-default", got)
	}
	if got := AntigravityAICodeDefaultExperience(selUnmapped, "agent"); got != "exp-agent-default" {
		t.Fatalf("default agent = %q, want exp-agent-default", got)
	}
	if got := AntigravityAICodeDefaultExperience(cliproxyauth.AntigravityModelSelection{}, "agent"); got != "" {
		t.Fatalf("nil surface config = %q, want empty", got)
	}

	// UserTier priority: explicit auth attr/aicode_user_tier meta > selection.AICodeUserTier > legacy meta.
	authTierAttr := &cliproxyauth.Auth{
		Attributes: map[string]string{"aicode_user_tier": "tier-attr"},
		Metadata:   map[string]any{"paid_tier": "tier-legacy"},
	}
	if got := AntigravityAICodeUserTierWithSelection(authTierAttr, sel); got != "tier-attr" {
		t.Fatalf("tier attr priority = %q, want tier-attr", got)
	}
	authLegacyMeta := &cliproxyauth.Auth{
		Metadata: map[string]any{"paid_tier": "tier-legacy"},
	}
	if got := AntigravityAICodeUserTierWithSelection(authLegacyMeta, sel); got != "g1-ultra-tier" {
		t.Fatalf("live selection tier should beat legacy paid_tier: got %q, want g1-ultra-tier", got)
	}
	if got := AntigravityAICodeUserTierWithSelection(authLegacyMeta, cliproxyauth.AntigravityModelSelection{}); got != "tier-legacy" {
		t.Fatalf("legacy fallback tier = %q, want tier-legacy", got)
	}
	if got := AntigravityAICodeUserTierWithSelection(nil, sel); got != "g1-ultra-tier" {
		t.Fatalf("nil auth selection tier = %q, want g1-ultra-tier", got)
	}
}

func TestAntigravityAICodeUserTierRejectsFreeTier(t *testing.T) {
	freeMeta := &cliproxyauth.Auth{
		Metadata: map[string]any{"paid_tier": "free-tier"},
	}
	if got := AntigravityAICodeUserTier(freeMeta); got != "" {
		t.Fatalf("AntigravityAICodeUserTier(free-tier) = %q, want empty", got)
	}
	if got := AntigravityAICodeUserTierWithSelection(freeMeta, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("AntigravityAICodeUserTierWithSelection(free-tier) = %q, want empty", got)
	}

	freeAttrWithSelection := &cliproxyauth.Auth{
		Attributes: map[string]string{"paid_tier": " FREE-TIER "},
		Metadata:   map[string]any{"aicode_user_tier": "free-tier"},
	}
	sel := cliproxyauth.AntigravityModelSelection{AICodeUserTier: "g1-ultra-tier"}
	if got := AntigravityAICodeUserTierWithSelection(freeAttrWithSelection, sel); got != "g1-ultra-tier" {
		t.Fatalf("AntigravityAICodeUserTierWithSelection(free attr + paid selection) = %q, want g1-ultra-tier", got)
	}
	if got := AntigravityAICodeUserTierWithSelection(freeMeta, cliproxyauth.AntigravityModelSelection{AICodeUserTier: "free-tier"}); got != "" {
		t.Fatalf("AntigravityAICodeUserTierWithSelection(free selection) = %q, want empty", got)
	}
}

func TestAntigravityAICodeCacheKeyBindingIsolation(t *testing.T) {
	// Unbound credentials (no refresh_token, no signature grant, no access_token)
	// must NEVER fall back to bare id:<id> / index:<idx> keys.
	unbound := &cliproxyauth.Auth{
		ID:                "same-id",
		Index:             "same-index",
		RegistrationEpoch: 7,
		Attributes: map[string]string{
			cliproxyauth.AttributePath:   "/tmp/auth.json",
			cliproxyauth.AttributeSource: "source-a",
		},
		Metadata: map[string]any{},
	}
	if got := AntigravityAICodeCacheKey(unbound, ""); got != "" {
		t.Fatalf("unbound auth cache key = %q, want empty", got)
	}

	// Two credentials sharing identical ID, Index, and RegistrationEpoch with NO
	// grant scope and different nested Metadata["token"]["access_token"] must
	// produce distinct cache keys incorporating the full access_token SHA-256.
	nestedA := &cliproxyauth.Auth{
		ID:                "same-id",
		Index:             "same-index",
		RegistrationEpoch: 7,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-access-token-a",
			},
		},
	}
	nestedB := &cliproxyauth.Auth{
		ID:                "same-id",
		Index:             "same-index",
		RegistrationEpoch: 7,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-access-token-b",
			},
		},
	}
	keyA := AntigravityAICodeCacheKey(nestedA, "")
	keyB := AntigravityAICodeCacheKey(nestedB, "")
	wantDigestA := cliproxyauth.AccessTokenSHA256(nestedA)
	wantDigestB := cliproxyauth.AccessTokenSHA256(nestedB)
	if keyA == "" || keyB == "" || keyA == keyB {
		t.Fatalf("nested token cache keys must be non-empty and distinct: keyA=%q keyB=%q", keyA, keyB)
	}
	if !strings.Contains(keyA, "access_sha256:"+wantDigestA) {
		t.Fatalf("keyA = %q, want access_sha256:%s", keyA, wantDigestA)
	}
	if !strings.Contains(keyB, "access_sha256:"+wantDigestB) {
		t.Fatalf("keyB = %q, want access_sha256:%s", keyB, wantDigestB)
	}

	// Explicit grant scope takes precedence over access_token digest and isolates distinct grants.
	keyGrant1 := AntigravityAICodeCacheKey(nestedA, "grant-scope-1")
	keyGrant2 := AntigravityAICodeCacheKey(nestedA, "grant-scope-2")
	if keyGrant1 == keyGrant2 || !strings.Contains(keyGrant1, "grant:grant-scope-1") || !strings.Contains(keyGrant2, "grant:grant-scope-2") {
		t.Fatalf("grant keys not isolated: k1=%q k2=%q", keyGrant1, keyGrant2)
	}

	// refresh_token (including []byte) takes precedence over grant and access_token digest.
	refreshAuth := nestedA.Clone()
	refreshAuth.Metadata["refresh_token"] = []byte("rt-secret-bytes")
	keyRefresh := AntigravityAICodeCacheKey(refreshAuth, "grant-scope-1")
	if !strings.Contains(keyRefresh, "|refresh:") || keyRefresh == keyGrant1 {
		t.Fatalf("refresh_token key = %q, want refresh: binding distinct from grant key %q", keyRefresh, keyGrant1)
	}
}

func TestShouldOmitAntigravityUserProjectHeader_PaygoAndEnterprise(t *testing.T) {
	paygoAuth := &cliproxyauth.Auth{
		ID:       "paygo-auth",
		Provider: "antigravity",
		Metadata: map[string]any{"auth_mode": AntigravityAuthModeBusinessAgentPlatformPaygo},
	}
	for _, target := range []string{
		"https://businessaicode.googleapis.com/v1alpha:generateContent",
		"https://aicode.googleapis.com/v1alpha:generateContent",
		"https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent",
		"https://proxy.example.com/v1alpha:generateContent",
	} {
		if !ShouldOmitAntigravityUserProjectHeader(paygoAuth, target) {
			t.Fatalf("ShouldOmitAntigravityUserProjectHeader(paygo, %q) = false, want true", target)
		}
	}

	enterpriseAuth := &cliproxyauth.Auth{
		ID:       "enterprise-auth",
		Provider: "antigravity",
		Metadata: map[string]any{"auth_mode": AntigravityAuthModeBusinessLicensedEnterprise},
	}
	if ShouldOmitAntigravityUserProjectHeader(enterpriseAuth, "https://businessaicode.googleapis.com/v1alpha:generateContent") {
		t.Fatal("ShouldOmitAntigravityUserProjectHeader(enterprise, businessaicode) = true, want false")
	}
	if !ShouldOmitAntigravityUserProjectHeader(enterpriseAuth, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent") {
		t.Fatal("ShouldOmitAntigravityUserProjectHeader(enterprise, cloudcode-pa) = false, want true")
	}
}

func TestAntigravityBusinessAICodeLocation(t *testing.T) {
	license := &cliproxyauth.Auth{Metadata: map[string]any{"aicode_location": "eu"}}
	for _, tc := range []struct {
		name    string
		auth    *cliproxyauth.Auth
		baseURL string
		want    string
	}{
		{name: "regional business host", auth: license, baseURL: "https://businessaicode.eu.rep.googleapis.com", want: "eu"},
		{name: "regional business host with a path", auth: license, baseURL: "https://businessaicode.eu.rep.googleapis.com/v1alpha:generateContent", want: "eu"},
		{name: "global business host for an eu license", auth: license, baseURL: antigravity.BusinessAICodeAPIEndpoint, want: ""},
		{name: "other regional business host", auth: license, baseURL: "https://businessaicode.us.rep.googleapis.com", want: ""},
		{name: "non-Google host naming businessaicode", auth: license, baseURL: "https://businessaicode.example.com", want: ""},
		{name: "non-Google host with the license host as prefix", auth: license, baseURL: "https://businessaicode.eu.rep.googleapis.com.example.com", want: ""},
		{name: "plain http", auth: license, baseURL: "http://businessaicode.eu.rep.googleapis.com", want: ""},
		{name: "consumer host", auth: license, baseURL: antigravity.AICodeAPIEndpoint, want: ""},
		{name: "no location", auth: &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "pj-1"}}, baseURL: antigravity.BusinessAICodeAPIEndpoint, want: ""},
		{name: "nil auth", auth: nil, baseURL: antigravity.BusinessAICodeAPIEndpoint, want: ""},
	} {
		if got := AntigravityBusinessAICodeLocation(tc.auth, tc.baseURL); got != tc.want {
			t.Errorf("%s: AntigravityBusinessAICodeLocation() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
