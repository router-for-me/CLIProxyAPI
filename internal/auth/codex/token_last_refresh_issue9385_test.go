package codex

import (
	"testing"
)

func TestMergeCodexCredentialsFromDiskIgnoresInvalidRefreshTimestampsWithoutToken_Issue9385(t *testing.T) {
	cases := []struct {
		name    string
		diskMap map[string]any
	}{
		{
			name:    "zero_rfc3339_alias",
			diskMap: map[string]any{"type": "codex", "lastRefresh": "0001-01-01T00:00:00Z"},
		},
		{
			name:    "garbage_string_alias",
			diskMap: map[string]any{"type": "codex", "lastRefresh": "not-a-timestamp"},
		},
		{
			name:    "out_of_range_microsecond_timestamp",
			diskMap: map[string]any{"type": "codex", "lastRefresh": float64(1700000000000000)},
		},
		{
			name:    "valid_last_refresh_without_tokens",
			diskMap: map[string]any{"type": "codex", "last_refresh": "2026-12-28T01:00:00Z"},
		},
		{
			name:    "valid_alias_lastRefresh_without_tokens",
			diskMap: map[string]any{"type": "codex", "lastRefresh": "2026-12-28T01:00:00Z"},
		},
		{
			name:    "valid_numeric_lastRefresh_without_tokens",
			diskMap: map[string]any{"type": "codex", "lastRefresh": float64(1766883600)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			incoming := map[string]any{
				"type":          "codex",
				"access_token":  "valid-access",
				"refresh_token": "valid-refresh",
				"last_refresh":  "2026-12-28T02:00:00Z",
			}
			merged := MergeCodexCredentialsFromDisk(tc.diskMap, incoming)
			if gotAT, _ := merged["access_token"].(string); gotAT != "valid-access" {
				t.Fatalf("access_token = %q, want valid-access preserved", gotAT)
			}
			if gotRT, _ := merged["refresh_token"].(string); gotRT != "valid-refresh" {
				t.Fatalf("refresh_token = %q, want valid-refresh preserved", gotRT)
			}
		})
	}

	t.Run("non_oauth_disk_does_not_inject_last_refresh_or_apikey_oauth_fields", func(t *testing.T) {
		// Disk with only last_refresh must not poison incoming OAuth credential missing last_refresh.
		incoming := map[string]any{
			"type":          "codex",
			"access_token":  "new-at",
			"refresh_token": "new-rt",
		}
		merged := MergeCodexCredentialsFromDisk(map[string]any{
			"type":         "codex",
			"last_refresh": "2026-12-28T01:00:00Z",
			"lastRefresh":  "2026-12-28T01:00:00Z",
		}, incoming)
		if _, hasLR := merged["last_refresh"]; hasLR {
			t.Fatalf("non-OAuth disk leaked last_refresh into incoming: %#v", merged)
		}
		if _, hasAlias := merged["lastRefresh"]; hasAlias {
			t.Fatalf("non-OAuth disk leaked lastRefresh alias into incoming: %#v", merged)
		}

		// API-key-only disk must not backfill OAuth tokens into incoming.
		apiKeyDisk := map[string]any{
			"type":         "codex",
			"auth_kind":    "api_key",
			"api_key":      "sk-test",
			"access_token": "stale-oauth-at",
			"last_refresh": "2026-12-28T01:00:00Z",
		}
		incomingOAuth := map[string]any{
			"type":          "codex",
			"refresh_token": "new-rt",
		}
		mergedFromAPIKey := MergeCodexCredentialsFromDisk(apiKeyDisk, incomingOAuth)
		if _, hasAT := mergedFromAPIKey["access_token"]; hasAT {
			t.Fatalf("api_key-only disk backfilled access_token: %#v", mergedFromAPIKey)
		}
		if _, hasLR := mergedFromAPIKey["last_refresh"]; hasLR {
			t.Fatalf("api_key-only disk backfilled last_refresh: %#v", mergedFromAPIKey)
		}

		// Incoming explicit API-key-only credential must never inherit OAuth outer, last_refresh, siwc, or use_siwc=true from disk.
		oauthDiskWithSIWC := map[string]any{
			"type":          "codex",
			"access_token":  "disk-oauth-at",
			"refresh_token": "disk-oauth-rt",
			"last_refresh":  "2026-12-28T01:00:00Z",
			"use_siwc":      true,
			"siwc": map[string]any{
				"access_token":  "disk-siwc-at",
				"refresh_token": "disk-siwc-rt",
			},
		}
		incomingAPIKey := map[string]any{
			"type":      "codex",
			"auth_kind": "api_key",
			"api_key":   "sk-live",
		}
		mergedAPIKey := MergeCodexCredentialsFromDisk(oauthDiskWithSIWC, incomingAPIKey)
		for _, forbidden := range []string{"access_token", "refresh_token", "last_refresh", "siwc", "use_siwc"} {
			if _, exists := mergedAPIKey[forbidden]; exists {
				t.Fatalf("incoming api_key-only credential inherited %q from OAuth/SIWC disk: %#v", forbidden, mergedAPIKey)
			}
		}
		if !IsAPIKeyOnlyMetadata(mergedAPIKey) {
			t.Fatalf("incoming api_key-only credential changed auth_kind after merge: %#v", mergedAPIKey)
		}
	})

	t.Run("disk_oauth_adoption_replaces_expiry_and_token_aliases", func(t *testing.T) {
		disk := map[string]any{
			"type":          "codex",
			"access_token":  "disk-at",
			"refresh_token": "disk-rt",
			"expired":       "2026-12-29T00:00:00Z",
		}
		incoming := map[string]any{
			"type":          "codex",
			"access_token":  "old-at",
			"accessToken":   "old-camel-at",
			"refresh_token": "old-rt",
			"refreshToken":  "old-camel-rt",
			"idToken":       "old-camel-id",
			"expires_at":    "2030-01-01T00:00:00Z",
			"expiresAt":     "2030-01-01T00:00:00Z",
			"issued_at":     "2026-12-27T00:00:00Z",
			"issuedAt":      "2026-12-27T00:00:00Z",
			"lastRefresh":   "2026-12-28T01:00:00Z",
		}
		merged := MergeCodexCredentialsFromDisk(disk, incoming)
		for _, staleKey := range []string{"accessToken", "refreshToken", "idToken", "expires_at", "expiresAt", "issued_at", "issuedAt", "lastRefresh"} {
			if _, exists := merged[staleKey]; exists {
				t.Fatalf("stale alias %q survived disk OAuth adoption: %#v", staleKey, merged)
			}
		}
		if gotExp, _ := merged["expired"].(string); gotExp != "2026-12-29T00:00:00Z" {
			t.Fatalf("expired = %q, want 2026-12-29T00:00:00Z", gotExp)
		}
	})

	t.Run("access_token_only_disk_adoption_and_patch_compatibility", func(t *testing.T) {
		// Access-token-only disk snapshot with valid last_refresh is authoritative.
		mergedWithLR := MergeCodexCredentialsFromDisk(
			map[string]any{
				"type":         "codex",
				"access_token": "disk-rotated-at",
				"last_refresh": "2026-12-28T12:00:00Z",
			},
			map[string]any{
				"type":         "codex",
				"access_token": "stale-mem-at",
				"last_refresh": "2026-12-28T01:00:00Z",
			},
		)
		if gotAT, _ := mergedWithLR["access_token"].(string); gotAT != "disk-rotated-at" {
			t.Fatalf("access_token = %q, want disk-rotated-at", gotAT)
		}
		if gotLR, _ := mergedWithLR["last_refresh"].(string); gotLR != "2026-12-28T12:00:00Z" {
			t.Fatalf("last_refresh = %q, want 2026-12-28T12:00:00Z", gotLR)
		}

		// Access-token-only disk snapshot without last_refresh still wins when incoming carried refresh_token.
		mergedOverOAuth := MergeCodexCredentialsFromDisk(
			map[string]any{
				"type":         "codex",
				"access_token": "disk-access-only",
			},
			map[string]any{
				"type":          "codex",
				"access_token":  "stale-mem-at",
				"refresh_token": "stale-mem-rt",
				"last_refresh":  "2026-12-28T01:00:00Z",
			},
		)
		if gotAT, _ := mergedOverOAuth["access_token"].(string); gotAT != "disk-access-only" {
			t.Fatalf("access_token = %q, want disk-access-only", gotAT)
		}
		if _, hasRT := mergedOverOAuth["refresh_token"]; hasRT {
			t.Fatalf("stale refresh_token survived disk adoption: %#v", mergedOverOAuth)
		}
		if _, hasLR := mergedOverOAuth["last_refresh"]; hasLR {
			t.Fatalf("stale last_refresh survived disk adoption without last_refresh: %#v", mergedOverOAuth)
		}

		// Direct field PATCH on an access-token-only file without refresh_token or last_refresh keeps incoming token.
		mergedPatch := MergeCodexCredentialsFromDisk(
			map[string]any{
				"type":         "codex",
				"email":        "user@example.com",
				"access_token": "token-old",
				"id_token":     "id-tok",
			},
			map[string]any{
				"type":         "codex",
				"email":        "user@example.com",
				"access_token": "token-fresh",
				"id_token":     "id-tok",
			},
		)
		if gotAT, _ := mergedPatch["access_token"].(string); gotAT != "token-fresh" {
			t.Fatalf("patched access_token = %q, want token-fresh", gotAT)
		}

		// Corrupt last_refresh on access-token-only disk must not hijack incoming token or leak corrupt last_refresh.
		mergedCorrupt := MergeCodexCredentialsFromDisk(
			map[string]any{
				"type":         "codex",
				"access_token": "token-old",
				"last_refresh": "not-a-timestamp",
			},
			map[string]any{
				"type":         "codex",
				"access_token": "token-fresh",
			},
		)
		if gotAT, _ := mergedCorrupt["access_token"].(string); gotAT != "token-fresh" {
			t.Fatalf("access_token with corrupt disk last_refresh = %q, want token-fresh", gotAT)
		}
		if _, hasLR := mergedCorrupt["last_refresh"]; hasLR {
			t.Fatalf("corrupt disk last_refresh leaked into incoming: %#v", mergedCorrupt)
		}

		// Management PATCH adding refresh_token to an access-token-only file with unchanged access_token keeps refresh_token.
		mergedAddRT := MergeCodexCredentialsFromDisk(
			map[string]any{
				"type":         "codex",
				"access_token": "token-same",
			},
			map[string]any{
				"type":          "codex",
				"access_token":  "token-same",
				"refresh_token": "rt-added-by-patch",
			},
		)
		if gotRT, _ := mergedAddRT["refresh_token"].(string); gotRT != "rt-added-by-patch" {
			t.Fatalf("added refresh_token = %q, want rt-added-by-patch", gotRT)
		}
	})

	t.Run("refresh_patch_version_check_recognizes_camelcase_aliases_and_cleans_siwc_timestamps", func(t *testing.T) {
		before := map[string]any{
			"type":          "codex",
			"access_token":  "at-1",
			"refresh_token": "rt-1",
			"siwc": map[string]any{
				"access_token":      "siwc-at-1",
				"refresh_token":     "siwc-rt-1",
				"issued_at":         "2026-12-27T00:00:00Z",
				"issuedAt":          "2026-12-27T00:00:00Z",
				"lastRefresh":       "2026-12-27T00:00:00Z",
				"last_refreshed_at": "2026-12-27T00:00:00Z",
				"lastRefreshedAt":   "2026-12-27T00:00:00Z",
			},
		}
		after := map[string]any{
			"type":          "codex",
			"access_token":  "at-2",
			"refresh_token": "rt-2",
			"siwc": map[string]any{
				"access_token":  "siwc-at-2",
				"refresh_token": "siwc-rt-2",
				"last_refresh":  "2026-12-28T00:00:00Z",
			},
		}
		patch := NewCredentialRefreshPatch(before, after, true, true)

		// Concurrent camelCase disk rotation on outer must NOT be overwritten by stale outer patch.
		camelRotatedDisk := map[string]any{
			"type":         "codex",
			"accessToken":  "at-camel-concurrent",
			"refreshToken": "rt-camel-concurrent",
			"siwc": map[string]any{
				"access_token":      "siwc-at-1",
				"refresh_token":     "siwc-rt-1",
				"issued_at":         "2026-12-27T00:00:00Z",
				"issuedAt":          "2026-12-27T00:00:00Z",
				"lastRefresh":       "2026-12-27T00:00:00Z",
				"last_refreshed_at": "2026-12-27T00:00:00Z",
				"lastRefreshedAt":   "2026-12-27T00:00:00Z",
			},
		}
		applied := patch.Apply(camelRotatedDisk)
		if gotCamelAT, _ := applied["accessToken"].(string); gotCamelAT != "at-camel-concurrent" {
			t.Fatalf("stale outer patch overwrote concurrent camelCase accessToken: %#v", applied)
		}
		if _, leakedSnakeAT := applied["access_token"]; leakedSnakeAT {
			t.Fatalf("stale outer patch wrote snake_case access_token over camelCase rotation: %#v", applied)
		}
		// SIWC partition matched baseline -> updated to siwc-at-2 and stale timestamp aliases removed.
		siwcAfter, _ := applied["siwc"].(map[string]any)
		if gotSIWCAT, _ := siwcAfter["access_token"].(string); gotSIWCAT != "siwc-at-2" {
			t.Fatalf("siwc access_token = %q, want siwc-at-2", gotSIWCAT)
		}
		for _, removed := range []string{"issued_at", "issuedAt", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"} {
			if _, exists := siwcAfter[removed]; exists {
				t.Fatalf("stale SIWC timestamp key %q survived patch Apply: %#v", removed, siwcAfter)
			}
		}
	})
}

func TestRefreshPatchPreservesUnchangedTokenWhenDiskOnlyHasCamelCaseAlias_Issue9385(t *testing.T) {
	before := map[string]any{
		"type":          "codex",
		"access_token":  "at-1",
		"refresh_token": "rt-1",
		"siwc": map[string]any{
			"access_token":  "siwc-at-1",
			"refresh_token": "siwc-rt-1",
		},
	}
	after := map[string]any{
		"type":          "codex",
		"access_token":  "at-2",
		"refresh_token": "rt-1",
		"siwc": map[string]any{
			"access_token":  "siwc-at-2",
			"refresh_token": "siwc-rt-1",
		},
	}
	disk := map[string]any{
		"type":         "codex",
		"access_token": "at-1",
		"refreshToken": "rt-1",
		"siwc": map[string]any{
			"access_token": "siwc-at-1",
			"refreshToken": "siwc-rt-1",
		},
	}

	patch := NewCredentialRefreshPatch(before, after, true, true)
	applied := patch.Apply(disk)

	if gotRT, _ := applied["refresh_token"].(string); gotRT != "rt-1" {
		t.Fatalf("outer refresh_token = %q, want rt-1 preserved when disk held camelCase alias (%#v)", gotRT, applied)
	}
	if _, hasAlias := applied["refreshToken"]; hasAlias {
		t.Fatalf("stale outer camelCase refreshToken should be cleaned up once canonical refresh_token is written: %#v", applied)
	}
	siwcAfter, _ := applied["siwc"].(map[string]any)
	if gotSIWCRT, _ := siwcAfter["refresh_token"].(string); gotSIWCRT != "siwc-rt-1" {
		t.Fatalf("siwc refresh_token = %q, want siwc-rt-1 preserved when disk held camelCase alias (%#v)", gotSIWCRT, siwcAfter)
	}
	if _, hasAlias := siwcAfter["refreshToken"]; hasAlias {
		t.Fatalf("stale siwc camelCase refreshToken should be cleaned up once canonical refresh_token is written: %#v", siwcAfter)
	}

	// Disk with an empty canonical key alongside a non-empty camelCase alias must also preserve the token.
	diskEmptyCanonical := map[string]any{
		"type":          "codex",
		"access_token":  "at-1",
		"refresh_token": "",
		"refreshToken":  "rt-1",
		"siwc": map[string]any{
			"access_token":  "siwc-at-1",
			"refresh_token": "   ",
			"refreshToken":  "siwc-rt-1",
		},
	}
	appliedEmpty := patch.Apply(diskEmptyCanonical)
	if gotRT, _ := appliedEmpty["refresh_token"].(string); gotRT != "rt-1" {
		t.Fatalf("outer refresh_token with empty canonical key = %q, want rt-1 (%#v)", gotRT, appliedEmpty)
	}
	if _, hasAlias := appliedEmpty["refreshToken"]; hasAlias {
		t.Fatalf("outer refreshToken alias should be cleaned up: %#v", appliedEmpty)
	}
	siwcEmpty, _ := appliedEmpty["siwc"].(map[string]any)
	if gotSIWCRT, _ := siwcEmpty["refresh_token"].(string); gotSIWCRT != "siwc-rt-1" {
		t.Fatalf("siwc refresh_token with whitespace canonical key = %q, want siwc-rt-1 (%#v)", gotSIWCRT, siwcEmpty)
	}
	if _, hasAlias := siwcEmpty["refreshToken"]; hasAlias {
		t.Fatalf("siwc refreshToken alias should be cleaned up: %#v", siwcEmpty)
	}

	// Legacy "api-key" disk alias must match normalized "api_key" baseline.
	if !SameAPIKeyCredentialVersion(
		map[string]any{"auth_kind": "apikey", "api-key": "sk-legacy-1"},
		map[string]any{"auth_kind": "apikey", "api_key": "sk-legacy-1"},
	) {
		t.Fatal("SameAPIKeyCredentialVersion() = false for legacy api-key vs normalized api_key, want true")
	}
}
