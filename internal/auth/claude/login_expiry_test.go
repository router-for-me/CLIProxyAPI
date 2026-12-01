package claude

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func loginExpiryAuth(t *testing.T, refreshBody string) *ClaudeAuth {
	t.Helper()
	return &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := refreshBody
				if req.URL.String() == ProfileURL {
					body = `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}
}

func TestRefreshTokensRecordsLoginExpiry(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	before := time.Now()
	auth := loginExpiryAuth(t, `{"access_token":"a","refresh_token":"r2","expires_in":3600,"refresh_token_expires_in":86400}`)
	td, errRefresh := auth.RefreshTokens(t.Context(), "r1")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	got, errParse := time.Parse(time.RFC3339, td.RefreshExpire)
	if errParse != nil {
		t.Fatalf("RefreshExpire = %q, want RFC3339: %v", td.RefreshExpire, errParse)
	}
	want := before.Add(24 * time.Hour)
	if got.Before(want.Add(-2*time.Second)) || got.After(want.Add(2*time.Minute)) {
		t.Fatalf("RefreshExpire = %s, want about %s", got, want)
	}
}

func TestRefreshTokensWithoutLoginExpiryLeavesItEmpty(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	auth := loginExpiryAuth(t, `{"access_token":"a","refresh_token":"r2","expires_in":3600}`)
	td, errRefresh := auth.RefreshTokens(t.Context(), "r1")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if td.RefreshExpire != "" {
		t.Fatalf("RefreshExpire = %q, want empty when Anthropic omits it", td.RefreshExpire)
	}
}

func TestUpdateTokenStorageKeepsLoginExpiryWhenRefreshOmitsIt(t *testing.T) {
	storage := &ClaudeTokenStorage{RefreshExpire: "2099-01-01T00:00:00Z"}
	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{AccessToken: "a", RefreshToken: "r"})
	if storage.RefreshExpire != "2099-01-01T00:00:00Z" {
		t.Fatalf("RefreshExpire = %q, want preserved", storage.RefreshExpire)
	}

	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{AccessToken: "a", RefreshToken: "r", RefreshExpire: "2100-01-01T00:00:00Z"})
	if storage.RefreshExpire != "2100-01-01T00:00:00Z" {
		t.Fatalf("RefreshExpire = %q, want updated", storage.RefreshExpire)
	}
}

func TestCreateTokenStorageWritesLoginExpiry(t *testing.T) {
	storage := (&ClaudeAuth{}).CreateTokenStorage(&ClaudeAuthBundle{TokenData: ClaudeTokenData{RefreshExpire: "2099-01-01T00:00:00Z"}})
	if storage.RefreshExpire != "2099-01-01T00:00:00Z" {
		t.Fatalf("RefreshExpire = %q, want copied from token data", storage.RefreshExpire)
	}
}
