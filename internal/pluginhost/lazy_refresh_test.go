package pluginhost

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const lazyRefreshPluginProvider = "plugin-provider"

func lazyRefreshHost(refresh func(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error), parse func(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error)) *Host {
	return newHostWithRecords(capabilityRecord{
		id: "auth-plugin",
		plugin: pluginapi.Plugin{
			Capabilities: pluginapi.Capabilities{
				AuthProvider: fakeAuthProvider{
					identifier:  lazyRefreshPluginProvider,
					refreshAuth: refresh,
					parseAuth:   parse,
				},
			},
		},
	})
}

func lazyExpiredAuth(t *testing.T) *coreauth.Auth {
	t.Helper()
	return &coreauth.Auth{
		ID:       "auth-1",
		Provider: lazyRefreshPluginProvider,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		},
		RefreshPolicy: &coreauth.RefreshPolicy{Mode: pluginapi.AuthRefreshPolicyLazy},
	}
}

func TestParseAuthRestoresPersistedLazyRefreshPolicy(t *testing.T) {
	raw := []byte(fmt.Sprintf(`{"access_token":"a","refresh_token":"r","expires_at":%q,"host_refresh_policy":{"mode":"lazy","expiry_margin_seconds":90}}`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)))
	host := lazyRefreshHost(nil, func(_ context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
		return pluginapi.AuthParseResponse{
			Handled: true,
			Auth: pluginapi.AuthData{
				ID:          "auth-1",
				Provider:    lazyRefreshPluginProvider,
				StorageJSON: req.RawJSON,
				Metadata: map[string]any{
					"access_token":  "a",
					"refresh_token": "r",
					"expires_at":    time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
				},
			},
		}, nil
	})

	auths, handled, errParse := host.ParseAuths(context.Background(), pluginapi.AuthParseRequest{
		Provider: lazyRefreshPluginProvider,
		FileName: "auth-1.json",
		RawJSON:  raw,
	})
	if errParse != nil || !handled || len(auths) != 1 {
		t.Fatalf("ParseAuths() = (%d, %t, %v), want one parsed auth", len(auths), handled, errParse)
	}
	policy := auths[0].RefreshPolicy
	if policy == nil || policy.Mode != pluginapi.AuthRefreshPolicyLazy || policy.ExpiryMarginSeconds != 90 {
		t.Fatalf("RefreshPolicy = %#v, want the persisted lazy policy after restart", policy)
	}
	if !auths[0].LazyRefreshDue(time.Now()) {
		t.Fatal("restored credential with an expired token must be due for lazy refresh")
	}
}

func TestRefreshAuthPreservesLazyRefreshPolicyAndRotatedToken(t *testing.T) {
	host := lazyRefreshHost(func(_ context.Context, req pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
		if req.AuthID != "auth-1" {
			t.Fatalf("RefreshAuth request auth = %q, want auth-1", req.AuthID)
		}
		return pluginapi.AuthRefreshResponse{
			Auth: pluginapi.AuthData{
				ID:       "auth-1",
				Provider: lazyRefreshPluginProvider,
				Metadata: map[string]any{
					"access_token":  "rotated-token",
					"refresh_token": "refresh-2",
					"expires_at":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		}, nil
	}, nil)

	auth := lazyExpiredAuth(t)
	refreshed, handled, errRefresh := host.RefreshAuth(context.Background(), auth)
	if errRefresh != nil || !handled || refreshed == nil {
		t.Fatalf("RefreshAuth() = (%v, %t, %v), want a refreshed credential", refreshed, handled, errRefresh)
	}
	if refreshed.RefreshPolicy == nil || refreshed.RefreshPolicy.Mode != pluginapi.AuthRefreshPolicyLazy {
		t.Fatalf("RefreshPolicy = %#v, want the policy preserved across rotation", refreshed.RefreshPolicy)
	}
	if token, _ := refreshed.Metadata["access_token"].(string); token != "rotated-token" {
		t.Fatalf("access_token = %q, want the rotated token", token)
	}
	if refreshed.LazyRefreshDue(time.Now()) {
		t.Fatal("credential with a fresh token must not be due for lazy refresh")
	}
	if storedRefreshPolicy(storageJSONFromAuth(refreshed)) == nil {
		t.Fatal("persisted storage must keep host_refresh_policy so the opt-in survives restart")
	}
}

func TestPrepareRequestAuthRefreshesDueLazyCredential(t *testing.T) {
	refreshCalls := 0
	host := lazyRefreshHost(func(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
		refreshCalls++
		return pluginapi.AuthRefreshResponse{
			Auth: pluginapi.AuthData{
				ID:       "auth-1",
				Provider: lazyRefreshPluginProvider,
				Metadata: map[string]any{
					"access_token":  "rotated-token",
					"refresh_token": "refresh-1",
					"expires_at":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		}, nil
	}, nil)
	executor := NewPluginRefreshCompatExecutor(&stubCompatExecutor{id: lazyRefreshPluginProvider}, host, &config.Config{})
	preparer, ok := executor.(coreauth.RequestAuthPreparer)
	if !ok {
		t.Fatal("plugin refresh executor must implement coreauth.RequestAuthPreparer")
	}

	auth := lazyExpiredAuth(t)
	prepared, errPrepare := preparer.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	if refreshCalls != 1 {
		t.Fatalf("plugin RefreshAuth calls = %d, want 1", refreshCalls)
	}
	if prepared == nil || !prepared.HasValidAccessToken(time.Now()) {
		t.Fatalf("prepared auth = %#v, want a usable access token", prepared)
	}

	if preparer.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("freshly refreshed credential must not prepare again")
	}
	if _, errAgain := preparer.PrepareRequestAuth(context.Background(), prepared); errAgain != nil {
		t.Fatalf("PrepareRequestAuth() on a fresh credential error = %v", errAgain)
	}
	if refreshCalls != 1 {
		t.Fatalf("plugin RefreshAuth calls after fresh prepare = %d, want 1", refreshCalls)
	}
}

func TestPrepareRequestAuthRejectsExpiredRefreshResult(t *testing.T) {
	host := lazyRefreshHost(func(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
		return pluginapi.AuthRefreshResponse{
			Auth: pluginapi.AuthData{
				ID:       "auth-1",
				Provider: lazyRefreshPluginProvider,
				Metadata: map[string]any{
					"access_token":  "still-expired-token",
					"refresh_token": "refresh-1",
					"expires_at":    time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
				},
			},
		}, nil
	}, nil)
	executor := NewPluginRefreshCompatExecutor(&stubCompatExecutor{id: lazyRefreshPluginProvider}, host, &config.Config{})
	preparer := executor.(coreauth.RequestAuthPreparer)

	_, errPrepare := preparer.PrepareRequestAuth(context.Background(), lazyExpiredAuth(t))
	if errPrepare == nil {
		t.Fatal("PrepareRequestAuth() error = nil, want a rejection for an expired refresh result")
	}
}
