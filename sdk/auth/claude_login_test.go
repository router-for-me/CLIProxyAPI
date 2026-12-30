package auth

import (
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeLoginMetadataRecordsLoginTime(t *testing.T) {
	loggedInAt := time.Date(2026, time.March, 4, 5, 6, 7, 8, time.FixedZone("plus-two", 2*60*60))
	deviceIDs := []string{"device-a"}
	storage := &ClaudeTokenStorage{
		Email:            "user@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Example",
		OrganizationType: "claude_max",
		RateLimitTier:    "default_claude_max_20x",
		DeviceIDs:        deviceIDs,
	}

	metadata := ClaudeLoginMetadataFromStorage(storage, loggedInAt)
	deviceIDs[0] = "mutated"

	raw, ok := metadata[coreauth.MetadataKeyLoginAt].(string)
	if !ok {
		t.Fatalf("metadata[%q] = %#v, want an RFC 3339 string", coreauth.MetadataKeyLoginAt, metadata[coreauth.MetadataKeyLoginAt])
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, raw)
	if errParse != nil {
		t.Fatalf("parse login time %q: %v", raw, errParse)
	}
	if !parsed.Equal(loggedInAt) || parsed.Location() != time.UTC {
		t.Fatalf("login time = %v, want %v in UTC", parsed, loggedInAt.UTC())
	}
	if got, ok := coreauth.AuthLoginTime(&coreauth.Auth{Metadata: metadata}); !ok || !got.Equal(loggedInAt) {
		t.Fatalf("AuthLoginTime() = %v, %v, want %v, true", got, ok, loggedInAt)
	}

	for key, want := range map[string]string{
		"email":             storage.Email,
		"account_uuid":      storage.AccountUUID,
		"organization_uuid": storage.OrganizationUUID,
		"organization_name": storage.OrganizationName,
		"organization_type": storage.OrganizationType,
		"rate_limit_tier":   storage.RateLimitTier,
	} {
		if got, _ := metadata[key].(string); got != want {
			t.Fatalf("metadata[%q] = %q, want %q", key, got, want)
		}
	}
	if gotIDs, _ := metadata[claudeauth.ClaudeDeviceIDsMetadataKey].([]string); len(gotIDs) != 1 || gotIDs[0] != "device-a" {
		t.Fatalf("metadata[%q] = %#v, want defensive copy [device-a]", claudeauth.ClaudeDeviceIDsMetadataKey, metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	}
	if coreauth.IsAuthTokenPayloadKey(coreauth.MetadataKeyLoginAt) {
		t.Fatalf("%q must survive metadata merges, but it is treated as a token payload key", coreauth.MetadataKeyLoginAt)
	}

	bare := ClaudeLoginMetadataFromStorage(&ClaudeTokenStorage{Email: "user@example.com"}, loggedInAt)
	for _, key := range []string{"account_uuid", "organization_uuid", "organization_name", "organization_type", "rate_limit_tier", claudeauth.ClaudeDeviceIDsMetadataKey} {
		if _, present := bare[key]; present {
			t.Fatalf("metadata without identity unexpectedly has %q", key)
		}
	}

	grantMeta := ClaudeLoginMetadata(&ClaudeGrant{
		Email:            "grant@example.com",
		AccountUUID:      "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		OrganizationUUID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		OrganizationName: "Grant Org",
		OrganizationType: "claude_pro",
		RateLimitTier:    "default_claude_pro",
	}, []string{"device-b"}, time.Time{})
	if got, _ := grantMeta["email"].(string); got != "grant@example.com" {
		t.Fatalf("grant email = %q, want grant@example.com", got)
	}
	if got, _ := grantMeta["account_uuid"].(string); got != "cccccccc-cccc-4ccc-8ccc-cccccccccccc" {
		t.Fatalf("grant account_uuid = %q", got)
	}
	if got, ok := coreauth.AuthLoginTime(&coreauth.Auth{Metadata: grantMeta}); !ok || got.IsZero() {
		t.Fatalf("zero loggedInAt did not default to current UTC time: (%v, %v)", got, ok)
	}

	nilMeta := ClaudeLoginMetadata(nil, nil, loggedInAt)
	if _, hasEmail := nilMeta["email"]; hasEmail {
		t.Fatalf("nil grant unexpectedly set email: %+v", nilMeta)
	}
	if got, ok := coreauth.AuthLoginTime(&coreauth.Auth{Metadata: nilMeta}); !ok || !got.Equal(loggedInAt) {
		t.Fatalf("nil grant AuthLoginTime() = %v, %v, want %v, true", got, ok, loggedInAt)
	}
}
