package auth

import (
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ClaudeTokenStorage is the persisted OAuth token storage structure for Claude credentials.
type ClaudeTokenStorage = claudeauth.ClaudeTokenStorage

// ClaudeLoginMetadata builds the credential metadata persisted for a completed Claude OAuth login: account identity and plan tier fields from grant, a defensive copy of deviceIDs, and loggedInAt in UTC under coreauth.MetadataKeyLoginAt so multiple logins of one account rank in login order. When loggedInAt is zero, time.Now() is used.
func ClaudeLoginMetadata(grant *ClaudeGrant, deviceIDs []string, loggedInAt time.Time) map[string]any {
	if loggedInAt.IsZero() {
		loggedInAt = time.Now()
	}
	metadata := map[string]any{
		coreauth.MetadataKeyLoginAt: loggedInAt.UTC().Format(time.RFC3339Nano),
	}
	if grant != nil {
		metadata["email"] = grant.Email
		if grant.AccountUUID != "" {
			metadata["account_uuid"] = grant.AccountUUID
		}
		if grant.OrganizationUUID != "" {
			metadata["organization_uuid"] = grant.OrganizationUUID
		}
		if grant.OrganizationName != "" {
			metadata["organization_name"] = grant.OrganizationName
		}
		if grant.OrganizationType != "" {
			metadata["organization_type"] = grant.OrganizationType
		}
		if grant.RateLimitTier != "" {
			metadata["rate_limit_tier"] = grant.RateLimitTier
		}
	}
	if len(deviceIDs) > 0 {
		metadata[claudeauth.ClaudeDeviceIDsMetadataKey] = append([]string(nil), deviceIDs...)
	}
	return metadata
}

// ClaudeLoginMetadataFromStorage returns the credential metadata persisted for storage using the same rules as ClaudeLoginMetadata.
func ClaudeLoginMetadataFromStorage(storage *ClaudeTokenStorage, loggedInAt time.Time) map[string]any {
	if storage == nil {
		return ClaudeLoginMetadata(nil, nil, loggedInAt)
	}
	return ClaudeLoginMetadata(&ClaudeGrant{
		Email:            storage.Email,
		AccountUUID:      storage.AccountUUID,
		OrganizationUUID: storage.OrganizationUUID,
		OrganizationName: storage.OrganizationName,
		OrganizationType: storage.OrganizationType,
		RateLimitTier:    storage.RateLimitTier,
	}, storage.DeviceIDs, loggedInAt)
}
