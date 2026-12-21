package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshOpenCode rotates an OpenCode refresh token while preserving its organization binding.
func RefreshOpenCode(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, client *http.Client) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, fmt.Errorf("opencode: missing auth record")
	}
	refreshToken := OpenCodeRefreshToken(auth)
	if refreshToken == "" {
		return auth, nil
	}
	server, errServer := ResolveOpenCodeServer(auth)
	if errServer != nil {
		return nil, errServer
	}
	svc := opencodeauth.NewOpenCodeAuthWithProxyURL(cfg, auth.ProxyURL)
	if client != nil {
		svc.SetHTTPClient(client)
	}
	token, errToken := svc.RefreshToken(ctx, server, refreshToken)
	if errToken != nil {
		var refreshErr *opencodeauth.RefreshError
		if errors.As(errToken, &refreshErr) && refreshErr != nil {
			return nil, &cliproxyauth.Error{
				Code:       refreshErr.Code,
				Message:    refreshErr.Message,
				HTTPStatus: refreshErr.HTTPStatus,
				Retryable:  refreshErr.Retryable,
			}
		}
		return nil, errToken
	}
	storedOrgID := OpenCodeOrgID(auth)
	if returned := strings.TrimSpace(token.OrgID); returned != "" && storedOrgID != "" && returned != storedOrgID {
		return nil, fmt.Errorf("opencode: refresh token organization changed")
	}
	now := time.Now().UTC()
	expired := ""
	if token.ExpiresAt > 0 {
		expired = time.Unix(token.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["type"] = opencodeauth.ProviderID
	if strings.TrimSpace(grantString(auth.Metadata, "auth_kind")) == "" {
		auth.Metadata["auth_kind"] = "oauth"
	}
	auth.Metadata["access_token"] = strings.TrimSpace(token.AccessToken)
	if replacement := strings.TrimSpace(token.RefreshToken); replacement != "" {
		auth.Metadata["refresh_token"] = replacement
	}
	if tokenType := strings.TrimSpace(token.TokenType); tokenType != "" {
		auth.Metadata["token_type"] = tokenType
	}
	if scope := strings.TrimSpace(token.Scope); scope != "" {
		auth.Metadata["scope"] = scope
	}
	if token.ExpiresIn > 0 {
		auth.Metadata["expires_in"] = token.ExpiresIn
	}
	if expired != "" {
		auth.Metadata["expired"] = expired
	}
	auth.Metadata["last_refresh"] = now.Format(time.RFC3339)
	if strings.TrimSpace(grantString(auth.Metadata, "org_id")) == "" {
		if token.OrgID != "" {
			auth.Metadata["org_id"] = strings.TrimSpace(token.OrgID)
		} else if storedOrgID != "" {
			auth.Metadata["org_id"] = storedOrgID
		}
	}
	if strings.TrimSpace(grantString(auth.Metadata, "server")) == "" {
		auth.Metadata["server"] = server
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if strings.TrimSpace(auth.Attributes["auth_kind"]) == "" {
		auth.Attributes["auth_kind"] = "oauth"
	}
	if strings.TrimSpace(auth.Attributes["server"]) == "" {
		auth.Attributes["server"] = server
	}
	if orgID := OpenCodeOrgID(auth); orgID != "" && strings.TrimSpace(auth.Attributes["org_id"]) == "" {
		auth.Attributes["org_id"] = orgID
	}
	if storage, ok := auth.Storage.(*opencodeauth.TokenStorage); ok && storage != nil {
		next := *storage
		next.Type = opencodeauth.ProviderID
		next.AuthKind = "oauth"
		next.AccessToken = strings.TrimSpace(token.AccessToken)
		if replacement := strings.TrimSpace(token.RefreshToken); replacement != "" {
			next.RefreshToken = replacement
		}
		if tokenType := strings.TrimSpace(token.TokenType); tokenType != "" {
			next.TokenType = tokenType
		}
		if scope := strings.TrimSpace(token.Scope); scope != "" {
			next.Scope = scope
		}
		if token.ExpiresIn > 0 {
			next.ExpiresIn = token.ExpiresIn
		}
		if expired != "" {
			next.Expired = expired
		}
		next.LastRefresh = now.Format(time.RFC3339)
		next.Server = server
		if token.OrgID != "" && strings.TrimSpace(next.OrgID) == "" {
			next.OrgID = strings.TrimSpace(token.OrgID)
		}
		if strings.TrimSpace(next.Email) == "" {
			if value, ok := auth.Metadata["email"].(string); ok {
				next.Email = strings.TrimSpace(value)
			}
		}
		if strings.TrimSpace(next.UserID) == "" {
			if value, ok := auth.Metadata["user_id"].(string); ok {
				next.UserID = strings.TrimSpace(value)
			}
		}
		auth.Storage = &next
	}
	auth.LastRefreshedAt = now
	return auth, nil
}
