package executor

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// peerJournalStore reports every grant as already claimed by another instance and answers reads with a fixed receipt.
type peerJournalStore struct {
	receipt []byte
}

func (peerJournalStore) List(context.Context) ([]*cliproxyauth.Auth, error)       { return nil, nil }
func (peerJournalStore) Save(context.Context, *cliproxyauth.Auth) (string, error) { return "", nil }
func (peerJournalStore) Delete(context.Context, string) error                     { return nil }
func (peerJournalStore) RefreshClaim(context.Context, string) (bool, error)       { return false, nil }
func (s peerJournalStore) RefreshRead(context.Context, string) ([]byte, error) {
	return s.receipt, nil
}
func (peerJournalStore) RefreshComplete(context.Context, string, []byte) error { return nil }
func (peerJournalStore) RefreshRelease(context.Context, string) error          { return nil }

func registerClaudeTestTokenStore(t *testing.T, store cliproxyauth.Store) {
	t.Helper()
	previous := sdkauth.GetTokenStore()
	sdkauth.RegisterTokenStore(store)
	t.Cleanup(func() { sdkauth.RegisterTokenStore(previous) })
}

// offlineClaudeOAuth fails every OAuth request and counts refresh exchanges, so a test proves that no grant reached the upstream.
func offlineClaudeOAuth(refreshCalls *int32) context.Context {
	return claudeauth.WithOAuthHTTPClient(context.Background(), &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == claudeauth.RefreshTokenURL {
			atomic.AddInt32(refreshCalls, 1)
		}
		return nil, errors.New("offline test transport")
	})})
}

func claudeRefreshTestAuth(expired time.Time) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "claude-refresh", Provider: "claude", Metadata: map[string]any{
		"type": "claude", "access_token": "access-0", "refresh_token": "refresh-0", "expired": expired.Format(time.RFC3339),
	}}
}

func TestClaudeExecutorRefreshAdoptsStoreJournalReceipt(t *testing.T) {
	newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	registerClaudeTestTokenStore(t, peerJournalStore{receipt: []byte(`{"value":{"access_token":"access-1","refresh_token":"refresh-1","expired":"` + newExpiry + `"}}`)})
	var refreshCalls int32
	executor := NewClaudeExecutor(&config.Config{})
	updated, errRefresh := executor.Refresh(offlineClaudeOAuth(&refreshCalls), claudeRefreshTestAuth(time.Now().Add(time.Minute)))
	if errRefresh != nil {
		t.Fatal(errRefresh)
	}
	if got := updated.Metadata["access_token"]; got != "access-1" {
		t.Fatalf("access_token = %v, want the receipt's token", got)
	}
	if got := updated.Metadata["refresh_token"]; got != "refresh-1" {
		t.Fatalf("refresh_token = %v, want the receipt's token", got)
	}
	if got := updated.Metadata["expired"]; got != newExpiry {
		t.Fatalf("expired = %v, want %s", got, newExpiry)
	}
	if got := atomic.LoadInt32(&refreshCalls); got != 0 {
		t.Fatalf("adopting a receipt sent %d refresh exchanges", got)
	}
}

func TestClaudeExecutorRefreshPeerPendingDefersWhileAccessValid(t *testing.T) {
	registerClaudeTestTokenStore(t, peerJournalStore{receipt: []byte(codex.PendingRefreshReceipt)})
	var refreshCalls int32
	executor := NewClaudeExecutor(&config.Config{})

	_, errValid := executor.Refresh(offlineClaudeOAuth(&refreshCalls), claudeRefreshTestAuth(time.Now().Add(time.Minute)))
	if !errors.Is(errValid, claudeauth.ErrClaudeRefreshDeferred) || codex.IsRefreshOutcomeUnknown(errValid) {
		t.Fatalf("pending peer claim with a valid access token: error=%v, want a plain deferral", errValid)
	}

	_, errExpired := executor.Refresh(offlineClaudeOAuth(&refreshCalls), claudeRefreshTestAuth(time.Now().Add(-time.Minute)))
	if !codex.IsRefreshOutcomeUnknown(errExpired) || errors.Is(errExpired, claudeauth.ErrClaudeRefreshDeferred) {
		t.Fatalf("pending peer claim with an expired access token: error=%v, want outcome unknown", errExpired)
	}
	if got := atomic.LoadInt32(&refreshCalls); got != 0 {
		t.Fatalf("a pending peer claim sent %d refresh exchanges", got)
	}
}
