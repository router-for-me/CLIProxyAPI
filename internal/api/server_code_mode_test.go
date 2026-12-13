package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodepolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestCodeModeBrokerIgnoresExpiredLoginAndBindsCaller(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	for id, expiry := range map[string]time.Time{"expired": time.Now().Add(-time.Hour), "active": time.Now().Add(time.Hour)} {
		if _, err := m.Register(coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
			ID: id, Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{
				"access_token": id + "-fixture", "account_uuid": id, "organization_uuid": "org",
				"expired": expiry.Format(time.RFC3339),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	b := newCodeModeBroker(m)
	var verified atomic.Int32
	b.verify = func(_ context.Context, cred codemodepolicy.Credential) (codemodepolicy.Proof, error) {
		if cred.Account != "active" {
			t.Errorf("probed expired account: %s", cred.Account)
		}
		verified.Add(1)
		return codemodepolicy.Proof{Policy: json.RawMessage(`{"restrictions":{},"defaults":{},"compliance_taints":[]}`),
			ExpiresAt: time.Now().Add(time.Minute)}, nil
	}
	e := gin.New()
	e.POST("/lease", b.lease)
	e.POST("/messages", b.restrict, func(c *gin.Context) {
		if !coreauth.CodeModeRestricted(c.Request.Context()) || c.GetHeader(codeModeTokenHeader) != "" {
			t.Error("did not consume the lease header as a scoped approval")
		}
		c.Status(http.StatusNoContent)
	})
	request := func(path, principal, addr, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.RemoteAddr = addr
		r = r.WithContext(coreusage.WithAPIKey(r.Context(), principal))
		if token != "" {
			r.Header.Set(codeModeTokenHeader, token)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	if got := request("/lease", "caller", "192.0.2.1:42", ""); got.Code != http.StatusForbidden {
		t.Fatalf("remote lease status = %d", got.Code)
	}
	got := request("/lease", "caller", "127.0.0.1:42", "")
	var lease struct{ Token, Scope string }
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &lease) != nil || lease.Token == "" || lease.Scope == "" {
		t.Fatalf("active login could not get approval: status %d", got.Code)
	}
	if got := request("/lease?scope="+lease.Scope, "caller", "127.0.0.1:42", ""); got.Code != http.StatusOK || verified.Load() != 1 {
		t.Fatalf("scope renewal did not use fresh cached proof: %d / %d", got.Code, verified.Load())
	}
	for caller, want := range map[string]int{"other": http.StatusServiceUnavailable, "caller": http.StatusNoContent} {
		if got := request("/messages", caller, "127.0.0.1:42", lease.Token); got.Code != want {
			t.Fatalf("lease use by %s = %d; want %d", caller, got.Code, want)
		}
	}
}
