package cliproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// Business AICode rejects a token limited to the AICode scope, so the catalog
// probe must request, and only accept, the scope of the route it probes.
func TestAcquireAntigravityAICodeAccessTokenForBusinessScope(t *testing.T) {
	if got := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(antigravity.BusinessAICodeAPIEndpoint)); got != antigravity.BusinessAICodeScope {
		t.Fatalf("Business AICode token scope = %q, want %q", got, antigravity.BusinessAICodeScope)
	}
	if got := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(antigravity.AICodeAPIEndpoint)); got != antigravity.AICodeScope {
		t.Fatalf("consumer AICode token scope = %q, want %q", got, antigravity.AICodeScope)
	}

	for _, tc := range []struct {
		name         string
		grantedScope string
		wantStatus   sdkauth.AntigravityProbeStatus
		wantToken    string
	}{
		{"granted business scope", antigravity.BusinessAICodeScope, sdkauth.AntigravityProbeStatusSuccess, "business-probe-tok"},
		{"granted the consumer scope instead", antigravity.AICodeScope, sdkauth.AntigravityProbeStatusScopeInsufficient, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)

			var requestedScope string
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestedScope = r.PostFormValue("scope")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"business-probe-tok","expires_in":3600,"scope":"`+tc.grantedScope+`"}`)
			}))
			t.Cleanup(tokenSrv.Close)
			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			token, status, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), "business-scope-"+tc.name, "rt-business", "direct", antigravity.BusinessAICodeScope, "antigravity/2.36.0")
			if requestedScope != antigravity.BusinessAICodeScope {
				t.Fatalf("requested scope = %q, want %q", requestedScope, antigravity.BusinessAICodeScope)
			}
			if status != tc.wantStatus || token != tc.wantToken {
				t.Fatalf("acquire = (%q, %v), want (%q, %v)", token, status, tc.wantToken, tc.wantStatus)
			}
		})
	}
}

// A credential switched from the consumer route keeps its probe cache key, so
// the token cached for the consumer scope must not be replayed to Business
// AICode, which rejects it and would start the shared scope cooldown.
func TestAcquireAntigravityAICodeAccessTokenIgnoresTokenCachedForAnotherScope(t *testing.T) {
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)

	var requestedScopes []string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := r.PostFormValue("scope")
		requestedScopes = append(requestedScopes, scope)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"minted-for-route","expires_in":3600,"scope":"`+scope+`"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	const credKey = "route-switch-cred"
	antigravityAICodeTokenCacheMu.Lock()
	antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
		accessToken: "consumer-scope-tok",
		expiresAt:   antigravityNowFunc().Add(time.Hour),
	})
	antigravityAICodeTokenCacheMu.Unlock()

	// The consumer route still reads its own cached token.
	if token, status, _ := acquireAntigravityAICodeAccessToken(t.Context(), credKey, "rt-switch", "direct"); token != "consumer-scope-tok" || status != sdkauth.AntigravityProbeStatusSuccess {
		t.Fatalf("consumer acquire = (%q, %v), want the cached consumer token", token, status)
	}
	token, status, errAcquire := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", antigravity.BusinessAICodeScope)
	if errAcquire != nil || status != sdkauth.AntigravityProbeStatusSuccess || token != "minted-for-route" {
		t.Fatalf("business acquire = (%q, %v, %v), want a fresh token", token, status, errAcquire)
	}
	if len(requestedScopes) != 1 || requestedScopes[0] != antigravity.BusinessAICodeScope {
		t.Fatalf("requested scopes = %q, want one %q mint", requestedScopes, antigravity.BusinessAICodeScope)
	}
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		t.Fatal("route switch must not start the scope cooldown")
	}
	// The business token is reused for the business route.
	if cached, _, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", antigravity.BusinessAICodeScope); cached != "minted-for-route" || len(requestedScopes) != 1 {
		t.Fatalf("second business acquire = %q after %d mints, want the cached business token", cached, len(requestedScopes))
	}
}
