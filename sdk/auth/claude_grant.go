package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshClaude applies the OAuth rotation and optional profile updates together.
func RefreshClaude(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, client *http.Client, exchange func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error)) (*cliproxyauth.Auth, error) {
	refreshToken := strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "refresh_token"))
	if refreshToken == "" {
		refreshToken = strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "refreshToken"))
	}
	if refreshToken == "" {
		return auth, nil
	}
	var td *claudeauth.ClaudeTokenData
	var err error
	if exchange != nil {
		td, err = exchange(ctx, auth, refreshToken)
	} else {
		accessToken := strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "access_token"))
		if accessToken == "" {
			accessToken = strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "accessToken"))
		}
		svc := NewClaudeGrantClient(cfg, auth.ProxyURL, client)
		if codexauth.RefreshJournalFromContext(ctx) == nil {
			journalSet := false
			if store := GetTokenStore(); store != nil {
				_, isFileStore := store.(*FileTokenStore)
				if resolver, okResolver := store.(interface {
					RefreshJournalFor(*cliproxyauth.Auth) (codexauth.RefreshJournal, error)
				}); okResolver {
					if !isFileStore || cfg == nil || strings.TrimSpace(cfg.AuthDir) == "" {
						if journal, errJournal := resolver.RefreshJournalFor(auth); errJournal == nil && journal != nil {
							svc.SetRefreshJournal(journal)
							journalSet = true
						}
					}
				} else if journal, okJournal := store.(codexauth.RefreshJournal); okJournal {
					svc.SetRefreshJournal(journal)
					journalSet = true
				}
			}
			if !journalSet && (cfg == nil || strings.TrimSpace(cfg.AuthDir) == "") {
				if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
					svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: filepath.Dir(path)})
				}
			}
		}
		td, err = svc.RefreshTokensForCredential(ctx, refreshToken, accessToken, 3)
	}
	if err != nil {
		// Another instance holds the claim for this grant. While the current access token still works, wait for its receipt instead of reporting a recovery state; once the token has expired, a stuck claim must become visible.
		var outcome *codexauth.RefreshOutcomeUnknownError
		if errors.As(err, &outcome) && outcome.Stage == "pending" && auth.HasValidAccessToken(time.Now()) {
			return nil, fmt.Errorf("%w: refresh in progress on another instance", claudeauth.ErrClaudeRefreshDeferred)
		}
		return nil, err
	}
	claudeauth.EnsureMetadataMap(&auth.Metadata)
	claudeauth.StoreMetadataValue(&auth.Metadata, "access_token", td.AccessToken)
	claudeauth.StoreMetadataString(&auth.Metadata, "refresh_token", td.RefreshToken)
	// Profile fields are optional when token rotation succeeds but the follow-up
	// profile lookup fails. Never erase the previously resolved credential identity.
	claudeauth.StoreMetadataString(&auth.Metadata, "email", td.Email)
	claudeauth.StoreMetadataString(&auth.Metadata, "account_uuid", td.AccountUUID)
	claudeauth.StoreMetadataString(&auth.Metadata, "organization_uuid", td.OrganizationUUID)
	claudeauth.StoreMetadataString(&auth.Metadata, "organization_name", td.OrganizationName)
	SyncClaudePlanMetadata(auth, td.OrganizationType, td.RateLimitTier, td.ProfileResolved)
	claudeauth.StoreMetadataValue(&auth.Metadata, "expired", td.Expire)
	claudeauth.StoreMetadataValue(&auth.Metadata, "type", "claude")
	claudeauth.StoreMetadataValue(&auth.Metadata, "last_refresh", time.Now().Format(time.RFC3339))
	return auth, nil
}

func SyncClaudePlanMetadata(auth *cliproxyauth.Auth, orgType, rateLimitTier string, authoritative bool) {
	if auth == nil {
		return
	}
	orgType = strings.TrimSpace(orgType)
	rateLimitTier = strings.TrimSpace(rateLimitTier)
	if authoritative {
		claudeauth.SyncMetadataString(&auth.Metadata, "organization_type", orgType)
		claudeauth.SyncMetadataString(&auth.Metadata, "rate_limit_tier", rateLimitTier)
		syncClaudePlanAttributes(auth, orgType, rateLimitTier, true, false)
		syncClaudeStoragePlanMetadata(auth, orgType, rateLimitTier, true, false)
		return
	}

	prevOrgType := strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "organization_type"))
	clearStaleTier := orgType != "" && prevOrgType != "" && orgType != prevOrgType && rateLimitTier == ""
	if orgType != "" {
		claudeauth.StoreMetadataString(&auth.Metadata, "organization_type", orgType)
	}
	if rateLimitTier != "" {
		claudeauth.StoreMetadataString(&auth.Metadata, "rate_limit_tier", rateLimitTier)
	} else if clearStaleTier {
		claudeauth.DeleteMetadataKey(&auth.Metadata, "rate_limit_tier")
	}
	syncClaudePlanAttributes(auth, orgType, rateLimitTier, false, clearStaleTier)
	syncClaudeStoragePlanMetadata(auth, orgType, rateLimitTier, false, clearStaleTier)
}

func syncClaudePlanAttributes(auth *cliproxyauth.Auth, orgType, rateLimitTier string, authoritative, clearStaleTier bool) {
	if auth == nil || len(auth.Attributes) == 0 {
		return
	}
	if _, hasOrg := auth.Attributes["organization_type"]; hasOrg {
		if authoritative {
			if orgType != "" {
				auth.Attributes["organization_type"] = orgType
			} else {
				delete(auth.Attributes, "organization_type")
			}
		} else if orgType != "" {
			auth.Attributes["organization_type"] = orgType
		}
	}
	if _, hasTier := auth.Attributes["rate_limit_tier"]; hasTier {
		if authoritative {
			if rateLimitTier != "" {
				auth.Attributes["rate_limit_tier"] = rateLimitTier
			} else {
				delete(auth.Attributes, "rate_limit_tier")
			}
		} else if rateLimitTier != "" {
			auth.Attributes["rate_limit_tier"] = rateLimitTier
		} else if clearStaleTier {
			delete(auth.Attributes, "rate_limit_tier")
		}
	}
}

func syncClaudeStoragePlanMetadata(auth *cliproxyauth.Auth, orgType, rateLimitTier string, authoritative, clearStaleTier bool) {
	if auth == nil {
		return
	}
	storage, ok := auth.Storage.(*claudeauth.ClaudeTokenStorage)
	if !ok || storage == nil {
		return
	}
	if !authoritative && orgType == "" && rateLimitTier == "" && !clearStaleTier {
		return
	}
	cloned := *storage
	if authoritative {
		cloned.OrganizationType = orgType
		cloned.RateLimitTier = rateLimitTier
	} else {
		if orgType != "" {
			cloned.OrganizationType = orgType
		}
		if rateLimitTier != "" {
			cloned.RateLimitTier = rateLimitTier
		} else if clearStaleTier {
			cloned.RateLimitTier = ""
		}
	}
	auth.Storage = &cloned
}

// NewClaudeGrantClient preserves the provider's OAuth transport unless the caller supplies a client.
func NewClaudeGrantClient(cfg *config.Config, proxy string, client *http.Client) *claudeauth.ClaudeAuth {
	svc := claudeauth.NewClaudeAuthWithProxyURL(cfg, proxy)
	if client != nil {
		svc.SetHTTPClient(client)
	}
	return svc
}

type ClaudeGrant = claudeauth.ClaudeTokenData
type ClaudePKCE = claudeauth.PKCECodes
