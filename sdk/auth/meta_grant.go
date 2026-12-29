package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/sync/singleflight"
)

var metaRefreshGroup singleflight.Group

// RefreshMeta mints an execution key and updates the associated subscription fields.
func RefreshMeta(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, dcaToken string, client *http.Client) (*cliproxyauth.Auth, error) {
	mintRes, err, _ := metaRefreshGroup.Do(dcaToken, func() (any, error) {
		authSvc := metaauth.NewMetaAuthWithProxyURL(cfg, auth.ProxyURL)
		if client != nil {
			authSvc.SetHTTPClient(client)
		}
		return authSvc.MintAPIKey(ctx, dcaToken)
	})
	if err != nil {
		return nil, fmt.Errorf("meta executor: mint API key failed: %w", err)
	}

	minted, ok := mintRes.(*metaauth.MintedKeyResponse)
	if !ok || minted == nil || minted.APIKey == "" {
		return nil, fmt.Errorf("meta executor: mint API key returned empty key")
	}

	baseURL, _ := MetaCredentials(auth)
	if mintedURL := strings.TrimSpace(minted.BaseURL); mintedURL != "" {
		baseURL = mintedURL
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["base_url"] = baseURL
	auth.Metadata["api_key"] = minted.APIKey
	auth.Metadata["access_token"] = minted.APIKey
	auth.Metadata["dca_token"] = dcaToken
	delete(auth.Metadata, "expired")
	if minted.UserEmail != "" {
		auth.Metadata["email"] = minted.UserEmail
	}
	if minted.UserFullName != "" {
		auth.Metadata["name"] = minted.UserFullName
	}
	if minted.SubsTierName != "" {
		auth.Metadata["subs_tier_name"] = minted.SubsTierName
	} else {
		delete(auth.Metadata, "subs_tier_name")
	}
	if minted.SubsTierID != "" {
		auth.Metadata["subs_tier_id"] = minted.SubsTierID
	} else {
		delete(auth.Metadata, "subs_tier_id")
	}
	auth.Metadata["is_subs_active"] = minted.IsSubsActive
	auth.Metadata["has_payment_method"] = minted.HasPaymentMethod
	auth.Metadata["type"] = "meta"
	nowStr := time.Now().Format(time.RFC3339)
	auth.Metadata["last_refresh"] = nowStr

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAuthKind]) == "" {
		auth.Attributes[cliproxyauth.AttributeAuthKind] = cliproxyauth.AuthKindOAuth
	}
	auth.Attributes["base_url"] = baseURL
	auth.Attributes["dca_token"] = dcaToken
	auth.Attributes["api_key"] = minted.APIKey
	auth.Attributes["access_token"] = minted.APIKey

	// Auth.Clone does not clone Storage. Keep the candidate isolated from live
	// login storage; file-loaded records already persist through Metadata.
	if existing, ok := auth.Storage.(*metaauth.MetaTokenStorage); ok && existing != nil {
		storage := *existing
		storage.APIKey = minted.APIKey
		storage.AccessToken = minted.APIKey
		storage.DCAToken = dcaToken
		storage.Expired = ""
		storage.BaseURL = baseURL
		storage.LastRefresh = nowStr
		storage.Metadata = auth.Metadata
		if minted.UserEmail != "" {
			storage.Email = minted.UserEmail
		}
		if minted.UserFullName != "" {
			storage.Name = minted.UserFullName
		}
		auth.Storage = &storage
	}
	// Only the manager may accept and persist the candidate.
	auth.LastRefreshedAt = time.Now()

	return auth, nil
}

func MetaCredentials(a *cliproxyauth.Auth) (baseURL, token string) {
	baseURL = metaauth.DefaultAPIBaseURL
	if a == nil {
		return baseURL, ""
	}

	if a.Attributes != nil {
		if b := strings.TrimSpace(a.Attributes["base_url"]); b != "" {
			baseURL = b
		}
		if k := strings.TrimSpace(a.Attributes["api_key"]); k != "" && !strings.HasPrefix(k, "dca:") {
			token = k
		} else if t := strings.TrimSpace(a.Attributes["access_token"]); t != "" && !strings.HasPrefix(t, "dca:") {
			token = t
		}
	}
	if a.Metadata != nil {
		if baseURL == metaauth.DefaultAPIBaseURL {
			if b, ok := a.Metadata["base_url"].(string); ok && strings.TrimSpace(b) != "" {
				baseURL = strings.TrimSpace(b)
			} else if b, ok := a.Metadata["api_base_url"].(string); ok && strings.TrimSpace(b) != "" {
				baseURL = strings.TrimSpace(b)
			}
		}
		if token == "" {
			if k, ok := a.Metadata["api_key"].(string); ok && strings.TrimSpace(k) != "" && !strings.HasPrefix(strings.TrimSpace(k), "dca:") {
				token = strings.TrimSpace(k)
			} else if t, ok := a.Metadata["access_token"].(string); ok && strings.TrimSpace(t) != "" && !strings.HasPrefix(strings.TrimSpace(t), "dca:") {
				token = strings.TrimSpace(t)
			}
		}
	}
	if token == "" && a.Storage != nil {
		if ms, ok := a.Storage.(*metaauth.MetaTokenStorage); ok && ms != nil {
			if ms.APIKey != "" {
				token = ms.APIKey
			} else if ms.AccessToken != "" && !strings.HasPrefix(ms.AccessToken, "dca:") {
				token = ms.AccessToken
			}
			if ms.BaseURL != "" && baseURL == metaauth.DefaultAPIBaseURL {
				baseURL = ms.BaseURL
			}
		}
	}
	return baseURL, token
}

func isMetaStaticAPIKeyAuth(a *cliproxyauth.Auth) bool {
	if a == nil {
		return false
	}
	if cliproxyauth.IsConfigAPIKeyAuth(a) || cliproxyauth.IsExplicitAPIKeyAuth(a) {
		return true
	}
	// Plugin credentials carrying a custom non-oauth auth_kind (e.g. "setup_token")
	// alongside a static Attributes["api_key"] classify as API keys and must not
	// mint DCA grants, while bare legacy Meta OAuth structs with minted api_key
	// remain refreshable.
	return a.AuthKind() == cliproxyauth.AuthKindAPIKey &&
		a.Attributes != nil &&
		strings.TrimSpace(a.Attributes[cliproxyauth.AttributeAuthKind]) != ""
}

func MetaDCAToken(a *cliproxyauth.Auth) string {
	if a == nil || isMetaStaticAPIKeyAuth(a) {
		return ""
	}
	if a.Attributes != nil {
		if d := strings.TrimSpace(a.Attributes["dca_token"]); d != "" {
			return d
		}
		if t := strings.TrimSpace(a.Attributes["access_token"]); strings.HasPrefix(t, "dca:") {
			return t
		}
	}
	if a.Metadata != nil {
		if d, ok := a.Metadata["dca_token"].(string); ok && strings.TrimSpace(d) != "" {
			return strings.TrimSpace(d)
		}
		if t, ok := a.Metadata["access_token"].(string); ok && strings.HasPrefix(strings.TrimSpace(t), "dca:") {
			return strings.TrimSpace(t)
		}
	}
	if a.Storage != nil {
		if ms, ok := a.Storage.(*metaauth.MetaTokenStorage); ok && ms != nil {
			if ms.DCAToken != "" {
				return ms.DCAToken
			}
			if strings.HasPrefix(ms.AccessToken, "dca:") {
				return ms.AccessToken
			}
		}
	}
	return ""
}
