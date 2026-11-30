package claude

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeLoginMetadataRecordsLoginTime(t *testing.T) {
	loggedInAt := time.Date(2026, time.March, 4, 5, 6, 7, 8, time.FixedZone("plus-two", 2*60*60))
	storage := &ClaudeTokenStorage{
		Email:            "user@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Example",
		OrganizationType: "claude_max",
		RateLimitTier:    "default_claude_max_20x",
		DeviceIDs:        []string{"device-a"},
	}

	metadata := LoginMetadata(storage, loggedInAt)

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
	if deviceIDs, _ := metadata[ClaudeDeviceIDsMetadataKey].([]string); len(deviceIDs) != 1 || deviceIDs[0] != "device-a" {
		t.Fatalf("metadata[%q] = %#v, want the storage device IDs", ClaudeDeviceIDsMetadataKey, metadata[ClaudeDeviceIDsMetadataKey])
	}
	if coreauth.IsAuthTokenPayloadKey(coreauth.MetadataKeyLoginAt) {
		t.Fatalf("%q must survive metadata merges, but it is treated as a token payload key", coreauth.MetadataKeyLoginAt)
	}

	bare := LoginMetadata(&ClaudeTokenStorage{Email: "user@example.com"}, loggedInAt)
	for _, key := range []string{"account_uuid", "organization_uuid", "organization_name", "organization_type", "rate_limit_tier", ClaudeDeviceIDsMetadataKey} {
		if _, present := bare[key]; present {
			t.Fatalf("metadata without identity unexpectedly has %q", key)
		}
	}
}
