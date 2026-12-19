package configaccess

import (
	"context"
	"net/http"
	"strings"

	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// Register ensures the config-access provider is available to the access manager.
func Register(cfg *sdkconfig.SDKConfig) {
	if cfg == nil {
		sdkaccess.UnregisterProvider(sdkaccess.AccessProviderTypeConfigAPIKey)
		return
	}

	keys := normalizeKeys(cfg.APIKeys)
	users := userKeys(cfg.AccessUsers)
	// Configured users keep authentication on even if all their keys were
	// dropped as conflicts; otherwise requests without a key would pass.
	if len(keys) == 0 && len(users) == 0 && len(cfg.AccessUsers) == 0 {
		sdkaccess.UnregisterProvider(sdkaccess.AccessProviderTypeConfigAPIKey)
		return
	}

	sdkaccess.RegisterProvider(
		sdkaccess.AccessProviderTypeConfigAPIKey,
		newProviderWithUsers(sdkaccess.DefaultAccessProviderName, keys, users, len(cfg.AccessUsers) > 0),
	)
}

type accessUser struct {
	name        string
	allowShared bool
}

type provider struct {
	name  string
	keys  map[string]struct{}
	users map[string]accessUser
	// enforce rejects requests even when no key is usable.
	enforce bool
}

func newProvider(name string, keys []string) *provider {
	return newProviderWithUsers(name, keys, nil, false)
}

func newProviderWithUsers(name string, keys []string, users map[string]accessUser, enforce bool) *provider {
	providerName := strings.TrimSpace(name)
	if providerName == "" {
		providerName = sdkaccess.DefaultAccessProviderName
	}
	keySet := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		keySet[key] = struct{}{}
	}
	return &provider{name: providerName, keys: keySet, users: users, enforce: enforce}
}

// userKeys maps every user API key to its user. A key claimed by two users is
// dropped, so it never grants access to someone else's credentials. Plain
// api-keys are checked first and stay unscoped.
func userKeys(users []sdkconfig.AccessUser) map[string]accessUser {
	if len(users) == 0 {
		return nil
	}
	out := make(map[string]accessUser)
	conflicts := make(map[string]struct{})
	for _, user := range users {
		name := strings.TrimSpace(user.Name)
		if name == "" {
			continue
		}
		for _, key := range normalizeKeys(user.APIKeys) {
			if existing, exists := out[key]; exists && existing.name != name {
				conflicts[key] = struct{}{}
				continue
			}
			out[key] = accessUser{name: name, allowShared: user.AllowShared}
		}
	}
	for key := range conflicts {
		delete(out, key)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (p *provider) Identifier() string {
	if p == nil || p.name == "" {
		return sdkaccess.DefaultAccessProviderName
	}
	return p.name
}

func (p *provider) Authenticate(_ context.Context, r *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	if p == nil {
		return nil, sdkaccess.NewNotHandledError()
	}
	if len(p.keys) == 0 && len(p.users) == 0 && !p.enforce {
		return nil, sdkaccess.NewNotHandledError()
	}
	authHeader := r.Header.Get("Authorization")
	authHeaderGoogle := r.Header.Get("X-Goog-Api-Key")
	authHeaderAnthropic := r.Header.Get("X-Api-Key")
	queryKey := ""
	queryAuthToken := ""
	if r.URL != nil {
		queryKey = r.URL.Query().Get("key")
		queryAuthToken = r.URL.Query().Get("auth_token")
	}
	if authHeader == "" && authHeaderGoogle == "" && authHeaderAnthropic == "" && queryKey == "" && queryAuthToken == "" {
		return nil, sdkaccess.NewNoCredentialsError()
	}

	apiKey := extractBearerToken(authHeader)

	candidates := []struct {
		value  string
		source string
	}{
		{apiKey, "authorization"},
		{authHeaderGoogle, "x-goog-api-key"},
		{authHeaderAnthropic, "x-api-key"},
		{queryKey, "query-key"},
		{queryAuthToken, "query-auth-token"},
	}

	for _, candidate := range candidates {
		if candidate.value == "" {
			continue
		}
		if _, ok := p.keys[candidate.value]; ok {
			return &sdkaccess.Result{
				Provider:  p.Identifier(),
				Principal: candidate.value,
				Metadata: map[string]string{
					"source": candidate.source,
				},
			}, nil
		}
		if user, ok := p.users[candidate.value]; ok {
			metadata := map[string]string{
				"source":                  candidate.source,
				sdkaccess.MetadataKeyUser: user.name,
			}
			if user.allowShared {
				metadata[sdkaccess.MetadataKeyAllowShared] = "true"
			}
			return &sdkaccess.Result{
				Provider:  p.Identifier(),
				Principal: candidate.value,
				Metadata:  metadata,
			}, nil
		}
	}

	return nil, sdkaccess.NewInvalidCredentialError()
}

func extractBearerToken(header string) string {
	if header == "" {
		return ""
	}
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 {
		return header
	}
	if strings.ToLower(parts[0]) != "bearer" {
		return header
	}
	return strings.TrimSpace(parts[1])
}

func normalizeKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			continue
		}
		if _, exists := seen[trimmedKey]; exists {
			continue
		}
		seen[trimmedKey] = struct{}{}
		normalized = append(normalized, trimmedKey)
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}
