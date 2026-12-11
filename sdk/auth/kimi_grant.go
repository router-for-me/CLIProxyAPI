package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	kimiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshKimi rotates either Kimi device grant with the host's transport.
func RefreshKimi(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, httpClient *http.Client) (*cliproxyauth.Auth, error) {
	// Expect refresh_token in metadata for OAuth-based accounts
	var refreshToken string
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["refresh_token"].(string); ok && strings.TrimSpace(v) != "" {
			refreshToken = v
		}
	}
	if strings.TrimSpace(refreshToken) == "" {
		// Nothing to refresh
		return auth, nil
	}

	domain := kimiauth.ResolveKimiDomainFromAuth(auth)
	client := kimiauth.NewDeviceFlowClientWithDomainDeviceIDAndProxyURL(cfg, domain, KimiDeviceID(auth), auth.ProxyURL)
	if httpClient != nil {
		client.SetHTTPClient(httpClient)
	}
	td, err := client.RefreshToken(ctx, refreshToken)
	if err != nil {
		return nil, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.ExpiresAt > 0 {
		exp := time.Unix(td.ExpiresAt, 0).UTC().Format(time.RFC3339)
		auth.Metadata["expired"] = exp
	}
	if currentType, ok := auth.Metadata["type"].(string); !ok || currentType == "" {
		if kimiauth.IsKimiAIDomain(domain) {
			auth.Metadata["type"] = "kimi-ai"
		} else {
			auth.Metadata["type"] = "kimi"
		}
	}
	if _, ok := auth.Metadata["domain"]; !ok {
		auth.Metadata["domain"] = domain
	}
	if _, ok := auth.Metadata["base_url"]; !ok {
		auth.Metadata["base_url"] = KimiBaseURL(auth)
	}
	if storage, ok := auth.Storage.(*kimiauth.KimiTokenStorage); ok && storage != nil {
		newStorage := *storage
		newStorage.AccessToken = td.AccessToken
		if td.RefreshToken != "" {
			newStorage.RefreshToken = td.RefreshToken
		}
		if td.ExpiresAt > 0 {
			newStorage.Expired = time.Unix(td.ExpiresAt, 0).UTC().Format(time.RFC3339)
		}
		if newStorage.Domain == "" {
			newStorage.Domain = domain
		}
		if newStorage.BaseURL == "" {
			newStorage.BaseURL = KimiBaseURL(auth)
		}
		auth.Storage = &newStorage
	}
	now := time.Now().Format(time.RFC3339)
	auth.Metadata["last_refresh"] = now
	return auth, nil
}

func resolveKimiDeviceIDFromAuth(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}

	deviceIDRaw, ok := auth.Metadata["device_id"]
	if !ok {
		return ""
	}

	deviceID, ok := deviceIDRaw.(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(deviceID)
}

func resolveKimiDeviceIDFromStorage(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}

	storage, ok := auth.Storage.(*kimiauth.KimiTokenStorage)
	if !ok || storage == nil {
		return ""
	}

	return strings.TrimSpace(storage.DeviceID)
}

func KimiDeviceID(auth *cliproxyauth.Auth) string {
	deviceID := resolveKimiDeviceIDFromAuth(auth)
	if deviceID != "" {
		return deviceID
	}
	return resolveKimiDeviceIDFromStorage(auth)
}

func KimiBaseURL(auth *cliproxyauth.Auth) string {
	if auth != nil {
		if auth.Attributes != nil {
			if raw := strings.TrimRight(strings.TrimSpace(auth.Attributes["base_url"]), "/"); raw != "" {
				return raw
			}
		}
		if auth.Metadata != nil {
			if raw, ok := auth.Metadata["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
				return strings.TrimRight(strings.TrimSpace(raw), "/")
			}
		}
		if kimiauth.IsKimiAIAuth(auth) {
			return kimiauth.KimiAIAPIBaseURL
		}
	}
	return kimiauth.KimiAPIBaseURL
}

const KimiDefaultDomain = kimiauth.KimiDefaultDomain
const KimiAIDomain = kimiauth.KimiAIDomain

func KimiCredentialDomain(provider string, attrs map[string]string, meta map[string]any) string {
	return kimiauth.ResolveKimiDomainFromAuth(&cliproxyauth.Auth{Provider: provider, Attributes: attrs, Metadata: meta})
}
