package auth

import (
	"strings"
	"time"
)

// MetadataKeyLoginAt is the credential metadata key holding the RFC 3339 UTC time at which the login that produced the credential completed. Credentials created before the key existed do not carry it.
const MetadataKeyLoginAt = "logged_in_at"

// AuthLoginTime returns the login time recorded in the credential metadata and whether a valid one is present.
func AuthLoginTime(auth *Auth) (time.Time, bool) {
	if auth == nil {
		return time.Time{}, false
	}
	raw, ok := auth.Metadata[MetadataKeyLoginAt].(string)
	if !ok {
		return time.Time{}, false
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if errParse != nil {
		return time.Time{}, false
	}
	return parsed, true
}
