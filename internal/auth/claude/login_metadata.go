package claude

import (
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// LoginMetadata returns the credential metadata persisted for a completed Claude OAuth login: the account identity and plan tier reported by the token exchange, the device identity assigned to the credential, and loggedInAt in UTC under coreauth.MetadataKeyLoginAt, which ranks several logins of one account in login order.
func LoginMetadata(storage *ClaudeTokenStorage, loggedInAt time.Time) map[string]any {
	metadata := map[string]any{
		"email":                     storage.Email,
		coreauth.MetadataKeyLoginAt: loggedInAt.UTC().Format(time.RFC3339Nano),
	}
	if storage.AccountUUID != "" {
		metadata["account_uuid"] = storage.AccountUUID
	}
	if storage.OrganizationUUID != "" {
		metadata["organization_uuid"] = storage.OrganizationUUID
	}
	if storage.OrganizationName != "" {
		metadata["organization_name"] = storage.OrganizationName
	}
	if storage.OrganizationType != "" {
		metadata["organization_type"] = storage.OrganizationType
	}
	if storage.RateLimitTier != "" {
		metadata["rate_limit_tier"] = storage.RateLimitTier
	}
	if len(storage.DeviceIDs) > 0 {
		metadata[ClaudeDeviceIDsMetadataKey] = append([]string(nil), storage.DeviceIDs...)
	}
	return metadata
}
