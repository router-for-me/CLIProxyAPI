package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshXAI rotates an xAI grant using its discovered token endpoint.
func RefreshXAI(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, client *http.Client) (*cliproxyauth.Auth, error) {
	refreshToken := grantString(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}
	tokenEndpoint := grantString(auth.Metadata, "token_endpoint")
	svc := xaiauth.NewXAIAuthWithProxyURL(cfg, auth.ProxyURL)
	if client != nil {
		svc.SetHTTPClient(client)
	}
	td, err := svc.RefreshTokens(ctx, refreshToken, tokenEndpoint)
	if err != nil {
		return nil, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["type"] = "xai"
	auth.Metadata["auth_kind"] = "oauth"
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.IDToken != "" {
		auth.Metadata["id_token"] = td.IDToken
	}
	if td.TokenType != "" {
		auth.Metadata["token_type"] = td.TokenType
	}
	if td.ExpiresIn > 0 {
		auth.Metadata["expires_in"] = td.ExpiresIn
	}
	if td.Expire != "" {
		auth.Metadata["expired"] = td.Expire
	}
	if td.Email != "" {
		auth.Metadata["email"] = td.Email
	}
	if td.Subject != "" {
		auth.Metadata["sub"] = td.Subject
	}
	if tokenEndpoint != "" {
		auth.Metadata["token_endpoint"] = tokenEndpoint
	}
	if grantString(auth.Metadata, "base_url") == "" {
		auth.Metadata["base_url"] = xaiauth.DefaultAPIBaseURL
	}
	auth.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["auth_kind"] = "oauth"
	if strings.TrimSpace(auth.Attributes["base_url"]) == "" {
		auth.Attributes["base_url"] = xaiauth.DefaultAPIBaseURL
	}
	return auth, nil
}

func grantString(meta map[string]any, key string) string {
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

func BuildXAIAuthorizationURL(endpoint, redirect, challenge, state, nonce string) (string, error) {
	endpoint, errEndpoint := xaiauth.ValidateOAuthEndpoint(endpoint, "authorization_endpoint")
	if errEndpoint != nil {
		return "", errEndpoint
	}
	if strings.TrimSpace(redirect) == "" {
		return "", fmt.Errorf("xai authorize URL: redirect URI is required")
	}
	if strings.TrimSpace(challenge) == "" {
		return "", fmt.Errorf("xai authorize URL: code challenge is required")
	}
	if strings.TrimSpace(state) == "" {
		return "", fmt.Errorf("xai authorize URL: state is required")
	}
	if strings.TrimSpace(nonce) == "" {
		return "", fmt.Errorf("xai authorize URL: nonce is required")
	}
	values := url.Values{
		"response_type":         {"code"},
		"client_id":             {xaiauth.ClientID},
		"redirect_uri":          {strings.TrimSpace(redirect)},
		"scope":                 {xaiauth.Scope},
		"code_challenge":        {strings.TrimSpace(challenge)},
		"code_challenge_method": {"S256"},
		"state":                 {strings.TrimSpace(state)},
		"nonce":                 {strings.TrimSpace(nonce)},
		"plan":                  {"generic"},
		"referrer":              {"cli-proxy-api"},
	}
	return endpoint + "?" + values.Encode(), nil
}
func NewXAIBrowserLogin(cfg *config.Config) *xaiauth.XAIAuth { return xaiauth.NewXAIAuth(cfg) }

func CompleteXAIBrowserCode(ctx context.Context, svc *xaiauth.XAIAuth, code, redirect, verifier, endpoint string) (*cliproxyauth.Auth, error) {
	bundle, err := svc.ExchangeBrowserCode(ctx, code, redirect, verifier, endpoint)
	if err != nil {
		return nil, err
	}
	return buildXAILoginRecord(svc, bundle)
}
