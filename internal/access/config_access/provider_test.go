package configaccess

import (
	"context"
	"net/http/httptest"
	"testing"

	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestProviderAuthenticatesAccessUsers(t *testing.T) {
	p := newProviderWithUsers("", []string{"plain"}, userKeys([]sdkconfig.AccessUser{
		{Name: "alice", APIKeys: []string{"alice-key", "dup"}},
		{Name: "bob", APIKeys: []string{"bob-key", "dup"}, AllowShared: true},
	}), false)
	authenticate := func(key string) (*sdkaccess.Result, *sdkaccess.AuthError) {
		req := httptest.NewRequest("GET", "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		return p.Authenticate(context.Background(), req)
	}

	if res, err := authenticate("alice-key"); err != nil || res.Metadata[sdkaccess.MetadataKeyUser] != "alice" || res.Metadata[sdkaccess.MetadataKeyAllowShared] != "" {
		t.Fatalf("alice: res=%#v err=%v", res, err)
	}
	if res, err := authenticate("bob-key"); err != nil || res.Metadata[sdkaccess.MetadataKeyUser] != "bob" || res.Metadata[sdkaccess.MetadataKeyAllowShared] != "true" {
		t.Fatalf("bob: res=%#v err=%v", res, err)
	}
	if res, err := authenticate("plain"); err != nil || res.Metadata[sdkaccess.MetadataKeyUser] != "" {
		t.Fatalf("plain: res=%#v err=%v", res, err)
	}
	if _, err := authenticate("dup"); err == nil {
		t.Fatal("a key claimed by two users must not authenticate")
	}
}

func TestProviderStaysEnforcingWhenAllUserKeysConflict(t *testing.T) {
	p := newProviderWithUsers("", nil, userKeys([]sdkconfig.AccessUser{
		{Name: "alice", APIKeys: []string{"dup"}},
		{Name: "bob", APIKeys: []string{"dup"}},
	}), true)
	req := httptest.NewRequest("GET", "/v1/models", nil)
	if _, err := p.Authenticate(context.Background(), req); !sdkaccess.IsAuthErrorCode(err, sdkaccess.AuthErrorCodeNoCredentials) {
		t.Fatalf("no key: err = %v, want no credentials", err)
	}
	req.Header.Set("Authorization", "Bearer dup")
	if _, err := p.Authenticate(context.Background(), req); !sdkaccess.IsAuthErrorCode(err, sdkaccess.AuthErrorCodeInvalidCredential) {
		t.Fatalf("conflicting key: err = %v, want invalid credential", err)
	}
}
