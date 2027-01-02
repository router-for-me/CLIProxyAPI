package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// claudeLoginExchangeStub completes the Claude token exchange locally with a fixed account identity.
type claudeLoginExchangeStub struct {
	*claude.ClaudeAuth
	tokenData claude.ClaudeTokenData
}

func (s *claudeLoginExchangeStub) ExchangeCodeForTokens(context.Context, string, string, *claude.PKCECodes) (*claude.ClaudeAuthBundle, error) {
	return &claude.ClaudeAuthBundle{TokenData: s.tokenData, LastRefresh: time.Now().UTC().Format(time.RFC3339)}, nil
}

// TestStartOAuthV8ClaudeStampsLoginTime checks that a Claude login completed through the management OAuth flow records its login time, replacing the time of an earlier login saved under the same credential file, so several logins of one account rank in login order.
func TestStartOAuthV8ClaudeStampsLoginTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokenData := claude.ClaudeTokenData{
		AccessToken:      "access-token",
		RefreshToken:     "refresh-token",
		Email:            "user@example.com",
		AccountUUID:      "account-uuid",
		OrganizationUUID: "organization-uuid",
		Expire:           time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	originalFactory := newClaudeOAuthService
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		return &claudeLoginExchangeStub{ClaudeAuth: claude.NewClaudeAuthWithProxyURL(cfg, proxyURL), tokenData: tokenData}
	}
	defer func() { newClaudeOAuthService = originalFactory }()

	authDir := t.TempDir()
	fileName := claude.CredentialFileName(tokenData.Email, tokenData.OrganizationUUID, tokenData.AccountUUID)
	const earlierLogin = "2020-01-01T00:00:00Z"
	earlier := ojson.NewDocString(`{"type":"claude"}`)
	for key, value := range map[string]string{"email": tokenData.Email, "account_uuid": tokenData.AccountUUID, "organization_uuid": tokenData.OrganizationUUID, coreauth.MetadataKeyLoginAt: earlierLogin} {
		if errSet := earlier.Set(key, value); errSet != nil {
			t.Fatalf("set earlier credential field %s: %v", key, errSet)
		}
	}
	if errWrite := os.WriteFile(filepath.Join(authDir, fileName), earlier.Bytes(), 0o600); errWrite != nil {
		t.Fatalf("write earlier credential: %v", errWrite)
	}

	persisted := make(chan *coreauth.Auth, 1)
	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	handler.SetPostAuthPersistHook(func(_ context.Context, auth *coreauth.Auth) error {
		persisted <- auth.Clone()
		return nil
	})
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", handler.StartOAuthV8)

	request := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"claude"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("auth URL status = %d, want 200: %s", response.Code, response.Body.String())
	}
	state := ojson.GetBytesNoCopy(response.Body.Bytes(), "state").String()
	if state == "" {
		t.Fatalf("auth URL response has no state: %s", response.Body.String())
	}
	defer CancelOAuthSession(state)

	loginStarted := time.Now().UTC()
	if _, errWrite := WriteOAuthCallbackFileForPendingSession(authDir, "anthropic", state, "callback-code", ""); errWrite != nil {
		t.Fatalf("write callback file: %v", errWrite)
	}
	var saved *coreauth.Auth
	select {
	case saved = <-persisted:
	case <-time.After(10 * time.Second):
		t.Fatal("Claude login was not persisted")
	}

	raw, errRead := os.ReadFile(filepath.Join(authDir, fileName))
	if errRead != nil {
		t.Fatalf("read saved credential: %v", errRead)
	}
	stamped := ojson.GetBytesNoCopy(raw, coreauth.MetadataKeyLoginAt).String()
	loggedInAt, errParse := time.Parse(time.RFC3339Nano, stamped)
	if errParse != nil {
		t.Fatalf("saved %s = %q, want an RFC 3339 login time: %v", coreauth.MetadataKeyLoginAt, stamped, errParse)
	}
	if loggedInAt.Before(loginStarted) {
		t.Fatalf("saved %s = %s, want the time of this login (at or after %s), not the earlier login", coreauth.MetadataKeyLoginAt, stamped, loginStarted.Format(time.RFC3339Nano))
	}
	if got, _ := saved.Metadata[coreauth.MetadataKeyLoginAt].(string); got != stamped {
		t.Fatalf("persisted auth %s = %q, want the saved %q", coreauth.MetadataKeyLoginAt, got, stamped)
	}
}

func TestRequestAnthropicTokenV0DoesNotStampLoginTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokenData := claude.ClaudeTokenData{
		AccessToken:      "access-token",
		RefreshToken:     "refresh-token",
		Email:            "v0@example.com",
		AccountUUID:      "v0-account-uuid",
		OrganizationUUID: "v0-organization-uuid",
		Expire:           time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	originalFactory := newClaudeOAuthService
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		return &claudeLoginExchangeStub{ClaudeAuth: claude.NewClaudeAuthWithProxyURL(cfg, proxyURL), tokenData: tokenData}
	}
	defer func() { newClaudeOAuthService = originalFactory }()

	authDir := t.TempDir()
	fileName := claude.CredentialFileName(tokenData.Email, tokenData.OrganizationUUID, tokenData.AccountUUID)
	persisted := make(chan *coreauth.Auth, 1)
	handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	handler.SetPostAuthPersistHook(func(_ context.Context, auth *coreauth.Auth) error {
		persisted <- auth.Clone()
		return nil
	})
	router := gin.New()
	router.GET("/v0/management/anthropic-auth-url", handler.RequestAnthropicToken)

	request := httptest.NewRequest(http.MethodGet, "/v0/management/anthropic-auth-url", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("auth URL status = %d, want 200: %s", response.Code, response.Body.String())
	}
	state := ojson.GetBytesNoCopy(response.Body.Bytes(), "state").String()
	if state == "" {
		t.Fatalf("auth URL response has no state: %s", response.Body.String())
	}
	defer CancelOAuthSession(state)

	if _, errWrite := WriteOAuthCallbackFileForPendingSession(authDir, "anthropic", state, "callback-code", ""); errWrite != nil {
		t.Fatalf("write callback file: %v", errWrite)
	}
	var saved *coreauth.Auth
	select {
	case saved = <-persisted:
	case <-time.After(10 * time.Second):
		t.Fatal("Claude login was not persisted")
	}

	raw, errRead := os.ReadFile(filepath.Join(authDir, fileName))
	if errRead != nil {
		t.Fatalf("read saved credential: %v", errRead)
	}
	if ojson.GetBytesNoCopy(raw, coreauth.MetadataKeyLoginAt).Exists() {
		t.Fatalf("v0 saved credential unexpectedly contains %s: %s", coreauth.MetadataKeyLoginAt, string(raw))
	}
	if _, exists := saved.Metadata[coreauth.MetadataKeyLoginAt]; exists {
		t.Fatalf("v0 persisted auth metadata unexpectedly contains %s: %+v", coreauth.MetadataKeyLoginAt, saved.Metadata)
	}
	if got, _ := saved.Metadata["email"].(string); got != tokenData.Email {
		t.Fatalf("v0 email = %q, want %q", got, tokenData.Email)
	}
	if got, _ := saved.Metadata["account_uuid"].(string); got != tokenData.AccountUUID {
		t.Fatalf("v0 account_uuid = %q, want %q", got, tokenData.AccountUUID)
	}
	if got, _ := saved.Metadata["organization_uuid"].(string); got != tokenData.OrganizationUUID {
		t.Fatalf("v0 organization_uuid = %q, want %q", got, tokenData.OrganizationUUID)
	}
}
