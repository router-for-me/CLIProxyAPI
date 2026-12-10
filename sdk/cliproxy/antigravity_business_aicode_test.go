package cliproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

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
