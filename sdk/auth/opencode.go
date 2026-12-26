package auth

import (
	"context"
	"fmt"
	"strings"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// OpenCodeAuthenticator implements the OpenCode device-code OAuth flow.
type OpenCodeAuthenticator struct{}

// NewOpenCodeAuthenticator constructs a new OpenCode authenticator.
func NewOpenCodeAuthenticator() Authenticator {
	return OpenCodeAuthenticator{}
}

// Provider returns the provider key for OpenCode.
func (OpenCodeAuthenticator) Provider() string {
	return opencodeauth.ProviderID
}

// RefreshLead returns how long before expiry renewal should start.
func (OpenCodeAuthenticator) RefreshLead() *time.Duration {
	lead := opencodeauth.RefreshLead
	return &lead
}

// Login runs the OpenCode device flow and returns a persistable credential record.
func (a OpenCodeAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}
	server := ""
	if opts.Metadata != nil {
		server = strings.TrimSpace(opts.Metadata["server"])
	}
	normalized, errServer := opencodeauth.NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	explicitOrgID := ""
	if opts.Metadata != nil {
		explicitOrgID = strings.TrimSpace(opts.Metadata["org_id"])
	}
	authSvc := opencodeauth.NewOpenCodeAuth(cfg)
	fmt.Println("Starting OpenCode authentication...")
	deviceCode, errStart := authSvc.StartDeviceFlow(ctx, normalized)
	if errStart != nil {
		return nil, fmt.Errorf("opencode: failed to start device flow: %w", errStart)
	}
	verificationURL := strings.TrimSpace(deviceCode.VerificationURIComplete)
	if verificationURL == "" {
		verificationURL = strings.TrimSpace(deviceCode.VerificationURI)
	}
	if errVerify := opencodeauth.ValidateVerificationURL(normalized, verificationURL); errVerify != nil {
		return nil, fmt.Errorf("opencode: invalid verification URL: %w", errVerify)
	}
	fmt.Printf("\nTo authenticate, please visit:\n%s\n\n", verificationURL)
	if code := strings.TrimSpace(deviceCode.UserCode); code != "" {
		fmt.Printf("User code: %s\n\n", code)
	}
	if !opts.NoBrowser {
		if browser.IsAvailable() {
			if errOpen := browser.OpenURL(verificationURL); errOpen != nil {
				log.Warnf("Failed to open browser automatically: %v", errOpen)
			} else {
				fmt.Println("Browser opened automatically.")
			}
		}
	}
	fmt.Println("Waiting for authorization...")
	if deviceCode.ExpiresIn > 0 {
		fmt.Printf("(This will timeout in %d seconds if not authorized)\n", deviceCode.ExpiresIn)
	}
	bundle, errWait := authSvc.WaitForAuthorization(ctx, normalized, deviceCode, explicitOrgID)
	if errWait != nil {
		return nil, fmt.Errorf("opencode: %w", errWait)
	}
	record, errBuild := BuildOpenCodeLoginRecord(bundle)
	if errBuild != nil {
		return nil, errBuild
	}
	fmt.Println("\nOpenCode authentication successful!")
	return record, nil
}

// BuildOpenCodeLoginRecord converts a completed device login into a credential record.
func BuildOpenCodeLoginRecord(bundle *opencodeauth.AuthBundle) (*coreauth.Auth, error) {
	if bundle == nil || bundle.TokenData == nil {
		return nil, fmt.Errorf("opencode token storage missing token data")
	}
	token := bundle.TokenData
	server, errServer := opencodeauth.NormalizeServer(bundle.Server)
	if errServer != nil {
		return nil, errServer
	}
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, fmt.Errorf("opencode token storage missing access token")
	}
	expired := ""
	if token.ExpiresAt > 0 {
		expired = time.Unix(token.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	now := time.Now().UTC()
	userID := strings.TrimSpace(bundle.Identity.ID)
	email := strings.TrimSpace(bundle.Identity.Email)
	orgID := strings.TrimSpace(bundle.Organization.ID)
	orgName := strings.TrimSpace(bundle.Organization.Name)
	fileName := opencodeauth.CredentialFileName(server, userID, orgID)
	label := email
	if label == "" {
		label = "OpenCode User"
	}
	storage := &opencodeauth.TokenStorage{
		Type:         opencodeauth.ProviderID,
		AuthKind:     "oauth",
		AccessToken:  strings.TrimSpace(token.AccessToken),
		RefreshToken: strings.TrimSpace(token.RefreshToken),
		TokenType:    strings.TrimSpace(token.TokenType),
		Scope:        strings.TrimSpace(token.Scope),
		ExpiresIn:    token.ExpiresIn,
		Expired:      expired,
		LastRefresh:  now.Format(time.RFC3339),
		Email:        email,
		UserID:       userID,
		OrgID:        orgID,
		OrgName:      orgName,
		Server:       server,
	}
	metadata := map[string]any{
		"type":          opencodeauth.ProviderID,
		"auth_kind":     "oauth",
		"access_token":  storage.AccessToken,
		"refresh_token": storage.RefreshToken,
		"token_type":    storage.TokenType,
		"scope":         storage.Scope,
		"expires_in":    storage.ExpiresIn,
		"timestamp":     now.UnixMilli(),
		"last_refresh":  storage.LastRefresh,
		"email":         email,
		"user_id":       userID,
		"org_id":        orgID,
		"org_name":      orgName,
		"server":        server,
	}
	if expired != "" {
		metadata["expired"] = expired
	}
	attributes := map[string]string{
		"auth_kind": "oauth",
		"server":    server,
		"org_id":    orgID,
		"org_name":  orgName,
		"user_id":   userID,
	}
	if email != "" {
		attributes["email"] = email
	}
	return &coreauth.Auth{
		ID:         fileName,
		Provider:   opencodeauth.ProviderID,
		FileName:   fileName,
		Label:      label,
		Storage:    storage,
		Metadata:   metadata,
		Attributes: attributes,
	}, nil
}

// OpenCodeServer resolves the normalized console server for a credential.
func OpenCodeServer(auth *coreauth.Auth) string {
	normalized, err := ResolveOpenCodeServer(auth)
	if err != nil {
		return ""
	}
	return normalized
}

// ResolveOpenCodeServer strictly resolves the normalized console server for a credential.
func ResolveOpenCodeServer(auth *coreauth.Auth) (string, error) {
	raw := ""
	if auth != nil {
		if auth.Attributes != nil {
			raw = strings.TrimSpace(auth.Attributes["server"])
		}
		if raw == "" && auth.Metadata != nil {
			if value, exists := auth.Metadata["server"]; exists && value != nil {
				if str, ok := value.(string); ok {
					raw = strings.TrimSpace(str)
				} else {
					return "", fmt.Errorf("opencode: invalid server value")
				}
			}
		}
		if raw == "" {
			if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
				raw = strings.TrimSpace(storage.Server)
			}
		}
	}
	if raw == "" {
		return opencodeauth.DefaultConsoleServer, nil
	}
	normalized, err := opencodeauth.NormalizeServer(raw)
	if err != nil {
		return "", err
	}
	return normalized, nil
}

// OpenCodeOrgID resolves the organization ID bound to a credential.
func OpenCodeOrgID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes["org_id"]); value != "" {
			return value
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["org_id"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
		return strings.TrimSpace(storage.OrgID)
	}
	return ""
}

// OpenCodeOrgName resolves the organization display name bound to a credential.
func OpenCodeOrgName(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes["org_name"]); value != "" {
			return value
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["org_name"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
		return strings.TrimSpace(storage.OrgName)
	}
	return ""
}

// OpenCodeAccessToken returns the credential access token.
func OpenCodeAccessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["access_token"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
		return strings.TrimSpace(storage.AccessToken)
	}
	return ""
}

// OpenCodeRefreshToken returns the credential refresh token.
func OpenCodeRefreshToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["refresh_token"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
		return strings.TrimSpace(storage.RefreshToken)
	}
	return ""
}

// OpenCodeCredentialKey identifies one credential partition for diagnostics and tests.
func OpenCodeCredentialKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	userID := ""
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["user_id"].(string); ok {
			userID = strings.TrimSpace(value)
		}
	}
	server, err := ResolveOpenCodeServer(auth)
	if err != nil {
		return ""
	}
	return server + "\x00" + userID + "\x00" + OpenCodeOrgID(auth)
}
