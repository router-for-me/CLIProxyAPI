package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// An embedder exchanges a refresh token for the scope its AICode route needs
// and validates the response with the same scope, through the public SDK alone.
func TestAntigravityAICodeGrantForScopeRoundTrip(t *testing.T) {
	const (
		consumerHost = "https://aicode.googleapis.com"
		businessHost = "https://businessaicode.googleapis.com"
	)
	if got := sdkauth.AntigravityAICodeTokenScope(consumerHost); got != sdkauth.AntigravityAICodeScope {
		t.Fatalf("consumer route scope = %q, want %q", got, sdkauth.AntigravityAICodeScope)
	}
	scope := sdkauth.AntigravityAICodeTokenScope(businessHost)
	if scope != sdkauth.AntigravityBusinessAICodeScope || scope == sdkauth.AntigravityAICodeScope {
		t.Fatalf("business route scope = %q, want %q", scope, sdkauth.AntigravityBusinessAICodeScope)
	}

	req, errReq := sdkauth.NewAntigravityAICodeGrantRequestForScope(context.Background(), "https://oauth.example/token", "refresh-1", "", nil, scope)
	if errReq != nil {
		t.Fatalf("NewAntigravityAICodeGrantRequestForScope: %v", errReq)
	}
	if errForm := req.ParseForm(); errForm != nil {
		t.Fatalf("parse grant form: %v", errForm)
	}
	if got := req.PostForm.Get("scope"); got != scope {
		t.Fatalf("requested scope = %q, want %q", got, scope)
	}

	requestedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	business := []byte(`{"access_token":"business-tok","expires_in":3600,"scope":"` + scope + `"}`)
	token, expiresAt, errParse := sdkauth.ParseAntigravityAICodeGrantForScope(business, requestedAt, scope)
	if errParse != nil || token != "business-tok" || !expiresAt.Equal(requestedAt.Add(time.Hour)) {
		t.Fatalf("ParseAntigravityAICodeGrantForScope = (%q, %v, %v), want the token expiring an hour after the request", token, expiresAt, errParse)
	}

	// The scope-less parser keeps the consumer contract, and each scope refuses
	// a grant for the other: a token must never be cached for a route it cannot
	// serve.
	consumer := []byte(`{"access_token":"consumer-tok","expires_in":3600,"scope":"` + sdkauth.AntigravityAICodeScope + `"}`)
	if _, _, err := sdkauth.ParseAntigravityAICodeGrant(business, requestedAt); !errors.Is(err, sdkauth.ErrAntigravityAICodeScope) {
		t.Fatalf("ParseAntigravityAICodeGrant(business grant) = %v, want ErrAntigravityAICodeScope", err)
	}
	if _, _, err := sdkauth.ParseAntigravityAICodeGrantForScope(consumer, requestedAt, scope); !errors.Is(err, sdkauth.ErrAntigravityAICodeScope) {
		t.Fatalf("business parse of a consumer grant = %v, want ErrAntigravityAICodeScope", err)
	}
	for _, emptyScope := range []string{"", "  "} {
		if token, _, err := sdkauth.ParseAntigravityAICodeGrantForScope(consumer, requestedAt, emptyScope); err != nil || token != "consumer-tok" {
			t.Fatalf("parse with scope %q = (%q, %v), want the consumer grant", emptyScope, token, err)
		}
	}
	if token, _, err := sdkauth.ParseAntigravityAICodeGrant(consumer, requestedAt); err != nil || token != "consumer-tok" {
		t.Fatalf("ParseAntigravityAICodeGrant(consumer grant) = (%q, %v)", token, err)
	}

	// The grant must carry exactly the scope, and a usable token.
	broad := []byte(`{"access_token":"broad-tok","expires_in":3600,"scope":"` + scope + ` ` + sdkauth.AntigravityAICodeScope + `"}`)
	if _, _, err := sdkauth.ParseAntigravityAICodeGrantForScope(broad, requestedAt, scope); !errors.Is(err, sdkauth.ErrAntigravityAICodeScope) {
		t.Fatalf("multi-scope grant = %v, want ErrAntigravityAICodeScope", err)
	}
	expired := []byte(`{"access_token":"business-tok","expires_in":0,"scope":"` + scope + `"}`)
	if _, _, err := sdkauth.ParseAntigravityAICodeGrantForScope(expired, requestedAt, scope); !errors.Is(err, sdkauth.ErrAntigravityAICodeTokenInvalid) {
		t.Fatalf("grant without a lifetime = %v, want ErrAntigravityAICodeTokenInvalid", err)
	}
}
