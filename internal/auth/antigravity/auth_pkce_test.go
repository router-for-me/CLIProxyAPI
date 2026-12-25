package antigravity

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
)

func TestAntigravityAuthURLAndExchangePKCES256(t *testing.T) {
	if AICodeScope != "https://www.googleapis.com/auth/aicode" {
		t.Fatalf("AICodeScope = %q, want %q", AICodeScope, "https://www.googleapis.com/auth/aicode")
	}
	if AICodeAPIEndpoint != "https://aicode.googleapis.com" {
		t.Fatalf("AICodeAPIEndpoint = %q, want %q", AICodeAPIEndpoint, "https://aicode.googleapis.com")
	}
	if AICodeAPIVersion != "v1alpha" {
		t.Fatalf("AICodeAPIVersion = %q, want %q", AICodeAPIVersion, "v1alpha")
	}
	if BusinessAICodeAPIEndpoint != "https://businessaicode.googleapis.com" {
		t.Fatalf("BusinessAICodeAPIEndpoint = %q, want %q", BusinessAICodeAPIEndpoint, "https://businessaicode.googleapis.com")
	}

	pkce, errPKCE := GeneratePKCECodes()
	if errPKCE != nil {
		t.Fatalf("GeneratePKCECodes() error: %v", errPKCE)
	}
	if pkce == nil {
		t.Fatal("GeneratePKCECodes() returned nil")
	}
	if len(pkce.CodeVerifier) < 43 || len(pkce.CodeVerifier) > 128 {
		t.Fatalf("CodeVerifier length = %d, want [43, 128]", len(pkce.CodeVerifier))
	}
	if strings.ContainsAny(pkce.CodeVerifier, "+/=") {
		t.Fatalf("CodeVerifier contains non-base64url characters: %q", pkce.CodeVerifier)
	}
	expectedDigest := sha256.Sum256([]byte(pkce.CodeVerifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(expectedDigest[:])
	if pkce.CodeChallenge != expectedChallenge {
		t.Fatalf("CodeChallenge = %q, want %q", pkce.CodeChallenge, expectedChallenge)
	}

	pkce2, errPKCE2 := GeneratePKCECodes()
	if errPKCE2 != nil {
		t.Fatalf("second GeneratePKCECodes() error: %v", errPKCE2)
	}
	if pkce2.CodeVerifier == pkce.CodeVerifier {
		t.Fatal("expected distinct PKCE verifiers across calls")
	}

	const redirectURI = "http://localhost:51121/oauth-callback"
	const state = "state-pkce-123"

	authSvc := NewAntigravityAuth(nil, nil)
	rawAuthURL := authSvc.BuildAuthURLWithPKCE(state, redirectURI, pkce.CodeChallenge)
	parsedURL, errParse := url.Parse(rawAuthURL)
	if errParse != nil {
		t.Fatalf("url.Parse(BuildAuthURLWithPKCE) error: %v", errParse)
	}
	q := parsedURL.Query()
	if got := q.Get("code_challenge"); got != pkce.CodeChallenge {
		t.Fatalf("code_challenge = %q, want %q", got, pkce.CodeChallenge)
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Fatalf("code_challenge_method = %q, want S256", got)
	}
	if got := q.Get("access_type"); got != "offline" {
		t.Fatalf("access_type = %q, want offline", got)
	}
	if got := q.Get("prompt"); got != "consent" {
		t.Fatalf("prompt = %q, want consent", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Fatalf("response_type = %q, want code", got)
	}
	if got := q.Get("client_id"); got != ClientID {
		t.Fatalf("client_id = %q, want %q", got, ClientID)
	}
	if got := q.Get("redirect_uri"); got != redirectURI {
		t.Fatalf("redirect_uri = %q, want %q", got, redirectURI)
	}
	if got := q.Get("state"); got != state {
		t.Fatalf("state = %q, want %q", got, state)
	}

	scopeSet := make(map[string]struct{})
	for _, s := range strings.Fields(q.Get("scope")) {
		scopeSet[s] = struct{}{}
	}
	wantScopes := []string{
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
		AICodeScope,
		"https://www.googleapis.com/auth/cclog",
		"https://www.googleapis.com/auth/experimentsandconfigs",
	}
	if len(scopeSet) != len(wantScopes) {
		t.Fatalf("scope count = %d (%v), want %d", len(scopeSet), scopeSet, len(wantScopes))
	}
	for _, want := range wantScopes {
		if _, ok := scopeSet[want]; !ok {
			t.Fatalf("missing required scope %q in %q", want, q.Get("scope"))
		}
	}

	// Backward-compatible wrapper must omit PKCE parameters.
	legacyURL, errLegacy := url.Parse(authSvc.BuildAuthURL(state, ""))
	if errLegacy != nil {
		t.Fatalf("url.Parse(BuildAuthURL) error: %v", errLegacy)
	}
	if got := legacyURL.Query().Get("code_challenge"); got != "" {
		t.Fatalf("legacy BuildAuthURL code_challenge = %q, want empty", got)
	}
	if got := legacyURL.Query().Get("code_challenge_method"); got != "" {
		t.Fatalf("legacy BuildAuthURL code_challenge_method = %q, want empty", got)
	}
	if got := legacyURL.Query().Get("redirect_uri"); got != redirectURI {
		t.Fatalf("legacy BuildAuthURL default redirect_uri = %q, want %q", got, redirectURI)
	}

	var capturedForm url.Values
	var capturedURL string
	var capturedContentType string
	exchangeClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			capturedURL = req.URL.String()
			capturedContentType = req.Header.Get("Content-Type")
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errForm := url.ParseQuery(string(body))
			if errForm != nil {
				return nil, errForm
			}
			capturedForm = form
			return jsonResponse(`{"access_token":"at-pkce","refresh_token":"rt-pkce","expires_in":3600,"token_type":"Bearer"}`), nil
		}),
	}
	exchangeSvc := NewAntigravityAuth(nil, exchangeClient)
	tok, errExchange := exchangeSvc.ExchangeCodeForTokensWithPKCE(context.Background(), "auth-code-xyz", redirectURI, pkce.CodeVerifier)
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokensWithPKCE() error: %v", errExchange)
	}
	if capturedURL != TokenEndpoint {
		t.Fatalf("token endpoint = %q, want %q", capturedURL, TokenEndpoint)
	}
	if capturedContentType != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q, want application/x-www-form-urlencoded", capturedContentType)
	}
	if got := capturedForm.Get("code"); got != "auth-code-xyz" {
		t.Fatalf("form code = %q, want auth-code-xyz", got)
	}
	if got := capturedForm.Get("client_id"); got != ClientID {
		t.Fatalf("form client_id = %q, want %q", got, ClientID)
	}
	if got := capturedForm.Get("client_secret"); got != ClientSecret {
		t.Fatalf("form client_secret = %q, want %q", got, ClientSecret)
	}
	if got := capturedForm.Get("redirect_uri"); got != redirectURI {
		t.Fatalf("form redirect_uri = %q, want %q", got, redirectURI)
	}
	if got := capturedForm.Get("grant_type"); got != "authorization_code" {
		t.Fatalf("form grant_type = %q, want authorization_code", got)
	}
	if got := capturedForm.Get("code_verifier"); got != pkce.CodeVerifier {
		t.Fatalf("form code_verifier = %q, want %q", got, pkce.CodeVerifier)
	}
	if tok.AccessToken != "at-pkce" || tok.RefreshToken != "rt-pkce" || tok.ExpiresIn != 3600 {
		t.Fatalf("unexpected TokenResponse: %+v", tok)
	}

	// Backward-compatible ExchangeCodeForTokens omits code_verifier.
	capturedForm = nil
	if _, errLegacyEx := exchangeSvc.ExchangeCodeForTokens(context.Background(), "auth-code-legacy", redirectURI); errLegacyEx != nil {
		t.Fatalf("ExchangeCodeForTokens() error: %v", errLegacyEx)
	}
	if _, hasVerifier := capturedForm["code_verifier"]; hasVerifier {
		t.Fatalf("legacy ExchangeCodeForTokens unexpectedly sent code_verifier: %v", capturedForm)
	}
}

func TestAntigravityUnifiedAuthURLAndExchangePKCES256(t *testing.T) {
	pkce, errPKCE := GeneratePKCECodes()
	if errPKCE != nil {
		t.Fatalf("GeneratePKCECodes() error: %v", errPKCE)
	}

	authSvc := NewAntigravityAuth(nil, nil)
	parsedURL, errParse := url.Parse(authSvc.BuildUnifiedAuthURLWithPKCE("state-unified", "", pkce.CodeChallenge))
	if errParse != nil {
		t.Fatalf("url.Parse(BuildUnifiedAuthURLWithPKCE) error: %v", errParse)
	}
	q := parsedURL.Query()
	if got := q.Get("client_id"); got != UnifiedClientID {
		t.Fatalf("client_id = %q, want %q", got, UnifiedClientID)
	}
	const wantDefaultRedirect = "http://localhost:51121/oauth-callback"
	if got := q.Get("redirect_uri"); got != wantDefaultRedirect {
		t.Fatalf("redirect_uri = %q, want %q", got, wantDefaultRedirect)
	}
	if got := q.Get("scope"); got != FlexibleAPIScope {
		t.Fatalf("scope = %q, want %q", got, FlexibleAPIScope)
	}
	if got := q.Get("code_challenge"); got != pkce.CodeChallenge {
		t.Fatalf("code_challenge = %q, want %q", got, pkce.CodeChallenge)
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Fatalf("code_challenge_method = %q, want S256", got)
	}

	var forms []url.Values
	client := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errForm := url.ParseQuery(string(body))
			if errForm != nil {
				return nil, errForm
			}
			forms = append(forms, form)
			if len(forms) == 1 {
				return jsonResponse(`{"access_token":"narrow-at","refresh_token":"unified-rt","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/flexible-api"}`), nil
			}
			return jsonResponse(`{"access_token":"broad-at","expires_in":3599,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/aicode openid"}`), nil
		}),
	}

	exchangeSvc := NewAntigravityAuth(nil, client)
	tok, errEx := exchangeSvc.ExchangeUnifiedCodeForTokensWithPKCE(context.Background(), "4/0A-code", "", pkce.CodeVerifier)
	if errEx != nil {
		t.Fatalf("ExchangeUnifiedCodeForTokensWithPKCE() error: %v", errEx)
	}
	if len(forms) != 2 {
		t.Fatalf("expected 2 token requests (code exchange + broad refresh), got %d", len(forms))
	}
	if forms[0].Get("grant_type") != "authorization_code" ||
		forms[0].Get("client_id") != UnifiedClientID ||
		forms[0].Get("client_secret") != UnifiedClientSecret ||
		forms[0].Get("redirect_uri") != wantDefaultRedirect ||
		forms[0].Get("code") != "4/0A-code" ||
		forms[0].Get("code_verifier") != pkce.CodeVerifier {
		t.Fatalf("unexpected authorization_code form: %v", forms[0])
	}
	if forms[1].Get("grant_type") != "refresh_token" ||
		forms[1].Get("client_id") != UnifiedClientID ||
		forms[1].Get("client_secret") != UnifiedClientSecret ||
		forms[1].Get("refresh_token") != "unified-rt" ||
		forms[1].Get("scope") != strings.Join(Scopes, " ") {
		t.Fatalf("unexpected broad refresh form: %v", forms[1])
	}
	if tok.AccessToken != "broad-at" || tok.RefreshToken != "unified-rt" || tok.OAuthClient != OAuthClientUnified || !HasAICodeScope(tok.Scope) {
		t.Fatalf("unexpected unified token: %+v", tok)
	}

	// Empty scope on initial exchange must also trigger broad refresh.
	emptyScopeCalls := 0
	emptyScopeClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			emptyScopeCalls++
			if emptyScopeCalls == 1 {
				return jsonResponse(`{"access_token":"no-scope-at","refresh_token":"unified-rt-2","expires_in":3600,"token_type":"Bearer"}`), nil
			}
			return jsonResponse(`{"access_token":"broad-at-2","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/aicode"}`), nil
		}),
	}
	tok2, errEx2 := NewAntigravityAuth(nil, emptyScopeClient).ExchangeUnifiedCodeForTokensWithPKCE(context.Background(), "4/0A-empty-scope", "", pkce.CodeVerifier)
	if errEx2 != nil || emptyScopeCalls != 2 || tok2.AccessToken != "broad-at-2" || !HasAICodeScope(tok2.Scope) {
		t.Fatalf("empty-scope unified exchange = (%+v, %v, calls=%d), want broad refresh", tok2, errEx2, emptyScopeCalls)
	}

	// When explicit refreshNamingScopes succeeds with HTTP 200 and omits scope (RFC 6749 §5.1),
	// the granted scope equals the explicitly requested consumer scope set.
	broadEmptyScopeCalls := 0
	broadEmptyScopeClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			broadEmptyScopeCalls++
			if broadEmptyScopeCalls == 1 {
				return jsonResponse(`{"access_token":"narrow-at-3","refresh_token":"unified-rt-3","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/flexible-api"}`), nil
			}
			return jsonResponse(`{"access_token":"broad-at-3","expires_in":3600,"token_type":"Bearer"}`), nil
		}),
	}
	tok3, errEx3 := NewAntigravityAuth(nil, broadEmptyScopeClient).ExchangeUnifiedCodeForTokensWithPKCE(context.Background(), "4/0A-broad-empty", "", pkce.CodeVerifier)
	if errEx3 != nil || broadEmptyScopeCalls != 2 || tok3.AccessToken != "broad-at-3" || tok3.Scope != strings.Join(Scopes, " ") || !HasAICodeScope(tok3.Scope) {
		t.Fatalf("broad-empty-scope unified exchange = (%+v, %v, calls=%d), want requested consumer scopes", tok3, errEx3, broadEmptyScopeCalls)
	}

	// When the token endpoint refuses auth/aicode with invalid_scope, fallback to the
	// 5-scope UnifiedBusinessScopes set (matching agy CLI's isScopeRefusal + business ScopeSet).
	var refusalForms []url.Values
	refusalClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			form, _ := url.ParseQuery(string(body))
			refusalForms = append(refusalForms, form)
			switch len(refusalForms) {
			case 1:
				return jsonResponse(`{"access_token":"narrow-at-4","refresh_token":"unified-rt-4","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/flexible-api"}`), nil
			case 2:
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_scope","error_description":"aicode blocked by org policy"}`)),
				}, nil
			default:
				return jsonResponse(`{"access_token":"biz-at-4","expires_in":3600,"token_type":"Bearer"}`), nil
			}
		}),
	}
	tok4, errEx4 := NewAntigravityAuth(nil, refusalClient).ExchangeUnifiedCodeForTokensWithPKCE(context.Background(), "4/0A-refusal", "", pkce.CodeVerifier)
	if errEx4 != nil || len(refusalForms) != 3 || tok4.AccessToken != "biz-at-4" {
		t.Fatalf("scope-refusal fallback exchange = (%+v, %v, calls=%d)", tok4, errEx4, len(refusalForms))
	}
	if refusalForms[1].Get("scope") != strings.Join(Scopes, " ") || refusalForms[2].Get("scope") != strings.Join(UnifiedBusinessScopes, " ") {
		t.Fatalf("unexpected scope progression: attempt1=%q attempt2=%q", refusalForms[1].Get("scope"), refusalForms[2].Get("scope"))
	}
	if !HasRequiredAntigravityScopes(tok4.Scope) || HasAICodeScope(tok4.Scope) {
		t.Fatalf("fallback scope = %q, want cloud-platform+email without aicode", tok4.Scope)
	}

	// Verify all 8 agy CLI isScopeRefusal error codes and AccountTrack/UnifiedRefreshScope helpers.
	for _, code := range []string{
		"org_internal",
		"access_denied",
		"invalid_scope",
		"policy_enforced",
		"restricted_client",
		"access_not_configured",
		"admin_policy_enforced",
		"insufficient_scope_authorize",
	} {
		if !IsUnifiedOAuthScopeRefusal(http.StatusBadRequest, []byte(`{"error":"`+code+`"}`)) {
			t.Fatalf("IsUnifiedOAuthScopeRefusal(400, %q) = false, want true", code)
		}
	}
	if IsUnifiedOAuthScopeRefusal(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`)) ||
		IsUnifiedOAuthScopeRefusal(http.StatusInternalServerError, []byte(`{"error":"invalid_scope"}`)) {
		t.Fatal("IsUnifiedOAuthScopeRefusal misclassified non-refusal error")
	}
	if got := AccountTrackForMetadata(map[string]any{"oauth_client": "unified", "account_track": "business"}); got != AccountTrackBusiness {
		t.Fatalf("AccountTrackForMetadata(business) = %q, want %q", got, AccountTrackBusiness)
	}
	if got := UnifiedRefreshScopeForMetadata(map[string]any{"oauth_client": "unified", "aicode_scope_granted": false}); got != strings.Join(UnifiedBusinessScopes, " ") {
		t.Fatalf("UnifiedRefreshScopeForMetadata(no aicode) = %q, want business scopes", got)
	}

	// Verify dual-client metadata resolution.
	if cid, csec := OAuthClientCredentials(nil); cid != ClientID || csec != ClientSecret {
		t.Fatalf("default credentials = (%q, %q), want consumer", cid, csec)
	}
	if cid, csec := OAuthClientCredentials(map[string]any{"oauth_client": "unified"}); cid != UnifiedClientID || csec != UnifiedClientSecret {
		t.Fatalf("unified credentials = (%q, %q), want unified", cid, csec)
	}
	if cid, csec := OAuthClientCredentials(map[string]any{"unified": true}); cid != UnifiedClientID || csec != UnifiedClientSecret {
		t.Fatalf("agy unified bool credentials = (%q, %q), want unified", cid, csec)
	}
	if cid, csec := OAuthClientCredentials(map[string]any{"oauth_client": "consumer", "unified": true}); cid != ClientID || csec != ClientSecret {
		t.Fatalf("explicit consumer override = (%q, %q), want consumer", cid, csec)
	}

	// Verify X-Aicode-Account-Track header propagation on CloudCodeProbeRequest.
	unifiedReq, errUniReq := (CloudCodeProbeRequest{
		AccessToken:  "tok",
		AccountTrack: AccountTrackForMetadata(map[string]any{"oauth_client": "unified"}),
	}).NewRequest(context.Background(), LoadCodeAssistPath, "")
	if errUniReq != nil {
		t.Fatalf("CloudCodeProbeRequest.NewRequest(unified) error: %v", errUniReq)
	}
	if got := unifiedReq.Header.Get(AccountTrackHeader); got != AccountTrackConsumer {
		t.Fatalf("unified probe %s = %q, want %q", AccountTrackHeader, got, AccountTrackConsumer)
	}
	legacyReq, errLegReq := (CloudCodeProbeRequest{
		AccessToken:  "tok",
		AccountTrack: AccountTrackForMetadata(nil),
	}).NewRequest(context.Background(), LoadCodeAssistPath, "")
	if errLegReq != nil {
		t.Fatalf("CloudCodeProbeRequest.NewRequest(legacy) error: %v", errLegReq)
	}
	if got := legacyReq.Header.Get(AccountTrackHeader); got != "" {
		t.Fatalf("legacy probe unexpectedly set %s = %q", AccountTrackHeader, got)
	}
}

func TestClaimAICodeBankedQuotaResetAuthModeAndStrictDenialPrecedence(t *testing.T) {
	t.Run("ClaimAICodeBankedQuotaReset honors configured authMode for X-Goog-User-Project omission", func(t *testing.T) {
		cases := []struct {
			name     string
			authMode string
			baseURL  string
			wantHdr  string
		}{
			{name: "paygo_omits_on_aicode", authMode: "business_agent_platform_paygo", baseURL: AICodeAPIEndpoint, wantHdr: ""},
			{name: "enterprise_omits_on_cloudcode_pa", authMode: "business_licensed_enterprise", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHdr: ""},
			{name: "enterprise_keeps_on_businessaicode", authMode: "business_licensed_enterprise", baseURL: BusinessAICodeAPIEndpoint, wantHdr: "proj-quota-1"},
			{name: "personal_keeps_on_aicode", authMode: "personal_consumer", baseURL: AICodeAPIEndpoint, wantHdr: "proj-quota-1"},
			{name: "non_aicode_google_host_omits", authMode: "personal_consumer", baseURL: "https://us-central1-aiplatform.googleapis.com", wantHdr: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var seenHeader string
				client := &http.Client{
					Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						seenHeader = req.Header.Get("X-Goog-User-Project")
						return jsonResponse(`{"ok":true}`), nil
					}),
				}
				authSvc := NewAntigravityAuth(nil, client)
				authSvc.SetAuthMode(tc.authMode)
				if _, errClaim := authSvc.ClaimAICodeBankedQuotaReset(context.Background(), "tok", tc.baseURL, "projects/proj-quota-1", "reset-1", "req-1"); errClaim != nil {
					t.Fatalf("ClaimAICodeBankedQuotaReset(%s) error: %v", tc.name, errClaim)
				}
				if seenHeader != tc.wantHdr {
					t.Fatalf("X-Goog-User-Project = %q, want %q", seenHeader, tc.wantHdr)
				}
			})
		}
	})

	t.Run("ParseGoogleInBandRPCError strict structured ErrorInfo denials override scope and location markers", func(t *testing.T) {
		body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied: ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
		parsed, ok := ParseGoogleInBandRPCError(body)
		if !ok {
			t.Fatal("ParseGoogleInBandRPCError() = false, want true")
		}
		if !parsed.HasStrictDenial || parsed.StrictDenialReason != "AI_POLICY_REQUIRED" {
			t.Fatalf("strict denial = (%v, %q), want (true, AI_POLICY_REQUIRED)", parsed.HasStrictDenial, parsed.StrictDenialReason)
		}
		if parsed.IsScopeInsufficient || parsed.IsLocationNotEligible {
			t.Fatalf("strict denial must suppress scope/location flags: %+v", parsed)
		}
	})

	t.Run("IsStrictAICodeDenialReason covers all 7 hard-billing codes and overrides LOCATION_NOT_ELIGIBLE in both orderings", func(t *testing.T) {
		hardBillingCodes := []string{
			"MONETIZATION_DENIED",
			"USER_SPEND_CAP_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		}
		for _, code := range hardBillingCodes {
			if !IsStrictAICodeDenialReason(code) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", code)
			}
			for _, billingFirst := range []bool{true, false} {
				var detailsJSON string
				if billingFirst {
					detailsJSON = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + code + `"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]`
				} else {
					detailsJSON = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + code + `"}]`
				}
				body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":` + detailsJSON + `}}`)
				parsed, ok := ParseGoogleInBandRPCError(body)
				if !ok || !parsed.HasStrictDenial || parsed.StrictDenialReason != code {
					t.Fatalf("code=%s billingFirst=%v parsed=%+v, want HasStrictDenial=true reason=%s", code, billingFirst, parsed, code)
				}
				if parsed.IsLocationNotEligible || parsed.IsScopeInsufficient {
					t.Fatalf("code=%s billingFirst=%v must suppress location/scope flags: %+v", code, billingFirst, parsed)
				}
			}
		}
	})
}
