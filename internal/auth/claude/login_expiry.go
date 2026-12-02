package claude

import "time"

// RefreshTokenExpiresAtMetadataKey stores when a Claude login ends.
const RefreshTokenExpiresAtMetadataKey = "refresh_token_expires_at"

// refreshTokenExpiry converts Anthropic's refresh_token_expires_in into an
// RFC3339 timestamp. It returns "" when the response carries no lifetime.
func refreshTokenExpiry(expiresIn int, now time.Time) string {
	if expiresIn <= 0 {
		return ""
	}
	return now.Add(time.Duration(expiresIn) * time.Second).UTC().Format(time.RFC3339)
}
