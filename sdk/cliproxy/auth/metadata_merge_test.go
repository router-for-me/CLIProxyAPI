package auth

import (
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestMergeExistingAuthMetadataPreservesDisabledState(t *testing.T) {
	target := &Auth{Metadata: map[string]any{"type": "claude"}}
	MergeExistingAuthMetadata(target, map[string]any{"disabled": true, "prefix": "team"})

	if !target.Disabled {
		t.Fatal("Disabled = false, want true")
	}
	if disabled, _ := target.Metadata["disabled"].(bool); !disabled {
		t.Fatalf("metadata disabled = %v, want true", target.Metadata["disabled"])
	}
	if target.Metadata["prefix"] != "team" {
		t.Fatalf("prefix = %v, want team", target.Metadata["prefix"])
	}
}

func TestMergeExistingAuthMetadataKeepsExplicitDisabledState(t *testing.T) {
	target := &Auth{Metadata: map[string]any{"disabled": false}}
	MergeExistingAuthMetadata(target, map[string]any{"disabled": true})

	if target.Disabled {
		t.Fatal("Disabled = true, want explicit false state")
	}
	if disabled, _ := target.Metadata["disabled"].(bool); disabled {
		t.Fatalf("metadata disabled = %v, want false", target.Metadata["disabled"])
	}
}

type dummyMetadataStorage struct {
	meta map[string]any
}

func (d *dummyMetadataStorage) SetMetadata(m map[string]any) {
	d.meta = m
}

func (d *dummyMetadataStorage) SaveTokenToFile(_ string) error {
	return nil
}

func TestMergeRefreshedAuth(t *testing.T) {
	t.Run("nil current returns clone of updated or base", func(t *testing.T) {
		base := &Auth{ID: "base"}
		updated := &Auth{ID: "updated"}

		got := MergeRefreshedAuth(base, nil, updated)
		if got == nil || got.ID != "updated" {
			t.Fatalf("expected updated clone, got %#v", got)
		}

		got = MergeRefreshedAuth(base, nil, nil)
		if got == nil || got.ID != "base" {
			t.Fatalf("expected base clone, got %#v", got)
		}

		got = MergeRefreshedAuth(nil, nil, nil)
		if got != nil {
			t.Fatalf("expected nil, got %#v", got)
		}
	})

	t.Run("nil updated returns clone of current", func(t *testing.T) {
		current := &Auth{ID: "current"}
		got := MergeRefreshedAuth(nil, current, nil)
		if got == nil || got.ID != "current" {
			t.Fatalf("expected current clone, got %#v", got)
		}
	})

	t.Run("preserves concurrent proxy_url and merges refreshed token", func(t *testing.T) {
		base := &Auth{
			ID:       "auth1",
			Metadata: map[string]any{"access_token": "token-old", "type": "antigravity"},
		}
		current := &Auth{
			ID:       "auth1",
			ProxyURL: "http://127.0.0.1:8080",
			Metadata: map[string]any{
				"access_token": "token-old",
				"type":         "antigravity",
				"proxy_url":    "http://127.0.0.1:8080",
				"user_note":    "important",
			},
		}
		updated := &Auth{
			ID: "auth1",
			Metadata: map[string]any{
				"access_token": "token-new",
				"type":         "antigravity",
				"expired":      "2030-01-01T00:00:00Z",
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("merged is nil")
		}

		if merged.ProxyURL != "http://127.0.0.1:8080" {
			t.Fatalf("ProxyURL = %q, want http://127.0.0.1:8080", merged.ProxyURL)
		}
		if got, _ := merged.Metadata["proxy_url"].(string); got != "http://127.0.0.1:8080" {
			t.Fatalf("Metadata[proxy_url] = %q, want http://127.0.0.1:8080", got)
		}
		if got, _ := merged.Metadata["user_note"].(string); got != "important" {
			t.Fatalf("Metadata[user_note] = %q, want important", got)
		}
		if got, _ := merged.Metadata["access_token"].(string); got != "token-new" {
			t.Fatalf("Metadata[access_token] = %q, want token-new", got)
		}
		if got, _ := merged.Metadata["expired"].(string); got != "2030-01-01T00:00:00Z" {
			t.Fatalf("Metadata[expired] = %q, want 2030-01-01T00:00:00Z", got)
		}
	})

	t.Run("preserves concurrent note edit while executor adds project_id", func(t *testing.T) {
		base := &Auth{
			ID: "auth2",
			Metadata: map[string]any{
				"access_token": "tok1",
				"note":         "original-note",
			},
		}
		current := &Auth{
			ID: "auth2",
			Metadata: map[string]any{
				"access_token": "tok1",
				"note":         "concurrently-updated-note",
			},
		}
		updated := &Auth{
			ID: "auth2",
			Metadata: map[string]any{
				"access_token": "tok2",
				"note":         "original-note",
				"project_id":   "discovered-proj-123",
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if got, _ := merged.Metadata["note"].(string); got != "concurrently-updated-note" {
			t.Fatalf("Metadata[note] = %q, want concurrently-updated-note", got)
		}
		if got, _ := merged.Metadata["project_id"].(string); got != "discovered-proj-123" {
			t.Fatalf("Metadata[project_id] = %q, want discovered-proj-123", got)
		}
		if got, _ := merged.Metadata["access_token"].(string); got != "tok2" {
			t.Fatalf("Metadata[access_token] = %q, want tok2", got)
		}
	})

	t.Run("propagates storage and runtime", func(t *testing.T) {
		storage := &dummyMetadataStorage{}
		base := &Auth{ID: "auth3"}
		current := &Auth{ID: "auth3"}
		updated := &Auth{
			ID:       "auth3",
			Storage:  storage,
			Runtime:  "mock-runtime",
			Metadata: map[string]any{"access_token": "tok-stored"},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.Storage != storage {
			t.Fatalf("Storage = %#v, want %#v", merged.Storage, storage)
		}
		if merged.Runtime != "mock-runtime" {
			t.Fatalf("Runtime = %v, want mock-runtime", merged.Runtime)
		}
	})

	t.Run("merges attributes and prefix", func(t *testing.T) {
		base := &Auth{
			ID:         "auth4",
			Prefix:     "old-prefix",
			Attributes: map[string]string{"shared": "base", "removed_by_exec": "true"},
		}
		current := &Auth{
			ID:         "auth4",
			Prefix:     "concurrent-prefix",
			Attributes: map[string]string{"shared": "base", "added_by_user": "custom"},
		}
		updated := &Auth{
			ID:         "auth4",
			Prefix:     "old-prefix",
			Attributes: map[string]string{"shared": "updated-by-exec"},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.Prefix != "concurrent-prefix" {
			t.Fatalf("Prefix = %q, want concurrent-prefix", merged.Prefix)
		}
		expectedAttrs := map[string]string{
			"shared":        "updated-by-exec",
			"added_by_user": "custom",
		}
		if !reflect.DeepEqual(merged.Attributes, expectedAttrs) {
			t.Fatalf("Attributes = %#v, want %#v", merged.Attributes, expectedAttrs)
		}
	})

	t.Run("stale registration epoch returns clone of current", func(t *testing.T) {
		base := &Auth{
			ID:                "auth5",
			RegistrationEpoch: 1,
			Metadata:          map[string]any{"access_token": "old-epoch-1-token"},
		}
		current := &Auth{
			ID:                "auth5",
			RegistrationEpoch: 2,
			Metadata:          map[string]any{"access_token": "new-epoch-2-token"},
		}
		updated := &Auth{
			ID:                "auth5",
			RegistrationEpoch: 1,
			Metadata:          map[string]any{"access_token": "refreshed-epoch-1-token"},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("merged is nil")
		}
		if merged.RegistrationEpoch != 2 {
			t.Fatalf("RegistrationEpoch = %d, want 2", merged.RegistrationEpoch)
		}
		if got, _ := merged.Metadata["access_token"].(string); got != "new-epoch-2-token" {
			t.Fatalf("Metadata[access_token] = %q, want new-epoch-2-token", got)
		}
	})

	t.Run("concurrently cleared proxy_url is not resurrected", func(t *testing.T) {
		base := &Auth{
			ID:       "auth6",
			ProxyURL: "http://proxy.old:8080",
			Metadata: map[string]any{
				"access_token": "tok-old",
				"proxy_url":    "http://proxy.old:8080",
			},
		}
		current := &Auth{
			ID:       "auth6",
			ProxyURL: "",
			Metadata: map[string]any{
				"access_token": "tok-old",
			},
		}
		updated := &Auth{
			ID:       "auth6",
			ProxyURL: "http://proxy.old:8080", // executor didn't touch ProxyURL, it inherited from base
			Metadata: map[string]any{
				"access_token": "tok-new",
				"proxy_url":    "http://proxy.old:8080",
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("merged is nil")
		}
		if merged.ProxyURL != "" {
			t.Fatalf("ProxyURL = %q, want empty (should not resurrect)", merged.ProxyURL)
		}
		if _, exists := merged.Metadata["proxy_url"]; exists {
			t.Fatalf("Metadata[proxy_url] should not exist, got %v", merged.Metadata["proxy_url"])
		}
		if got, _ := merged.Metadata["access_token"].(string); got != "tok-new" {
			t.Fatalf("Metadata[access_token] = %q, want tok-new", got)
		}
	})

	t.Run("single canonical proxy arbitration when both exist and only struct field modified", func(t *testing.T) {
		base := &Auth{ID: "auth7a", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		current := &Auth{ID: "auth7a", ProxyURL: "http://user-new:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		updated := &Auth{ID: "auth7a", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.ProxyURL != "http://user-new:8080" {
			t.Fatalf("ProxyURL = %q, want http://user-new:8080", merged.ProxyURL)
		}
		if got, _ := merged.Metadata["proxy_url"].(string); got != "http://user-new:8080" {
			t.Fatalf("Metadata[proxy_url] = %q, want http://user-new:8080", got)
		}
	})

	t.Run("single canonical proxy arbitration when both exist and only metadata modified", func(t *testing.T) {
		base := &Auth{ID: "auth8a", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		current := &Auth{ID: "auth8a", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://user-new:8080"}}
		updated := &Auth{ID: "auth8a", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.ProxyURL != "http://user-new:8080" {
			t.Fatalf("ProxyURL = %q, want http://user-new:8080", merged.ProxyURL)
		}
		if got, _ := merged.Metadata["proxy_url"].(string); got != "http://user-new:8080" {
			t.Fatalf("Metadata[proxy_url] = %q, want http://user-new:8080", got)
		}
	})

	t.Run("single canonical proxy arbitration when both exist and struct cleared", func(t *testing.T) {
		base := &Auth{ID: "auth7b", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		current := &Auth{ID: "auth7b", ProxyURL: "", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		updated := &Auth{ID: "auth7b", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.ProxyURL != "" {
			t.Fatalf("ProxyURL = %q, want empty", merged.ProxyURL)
		}
		if _, exists := merged.Metadata["proxy_url"]; exists {
			t.Fatalf("Metadata[proxy_url] should not exist, got %v", merged.Metadata["proxy_url"])
		}
	})

	t.Run("single canonical proxy arbitration when both exist and metadata cleared", func(t *testing.T) {
		base := &Auth{ID: "auth8b", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}
		current := &Auth{ID: "auth8b", ProxyURL: "http://old:8080", Metadata: map[string]any{}}
		updated := &Auth{ID: "auth8b", ProxyURL: "http://old:8080", Metadata: map[string]any{"proxy_url": "http://old:8080"}}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.ProxyURL != "" {
			t.Fatalf("ProxyURL = %q, want empty", merged.ProxyURL)
		}
		if _, exists := merged.Metadata["proxy_url"]; exists {
			t.Fatalf("Metadata[proxy_url] should not exist, got %v", merged.Metadata["proxy_url"])
		}
	})

	t.Run("merges executor disabled status", func(t *testing.T) {
		base := &Auth{ID: "auth-dis", Status: StatusActive, Disabled: false}
		current := &Auth{ID: "auth-dis", Status: StatusActive, Disabled: false}
		updated := &Auth{ID: "auth-dis", Status: StatusDisabled, Disabled: true}

		merged := MergeRefreshedAuth(base, current, updated)
		if !merged.Disabled {
			t.Fatal("Disabled = false, want true (executor disabled)")
		}
		if merged.Status != StatusDisabled {
			t.Fatalf("Status = %v, want StatusDisabled", merged.Status)
		}
		if disabledMeta, ok := merged.Metadata["disabled"].(bool); !ok || !disabledMeta {
			t.Fatalf("Metadata[disabled] = %v, want true", merged.Metadata["disabled"])
		}
	})

	t.Run("executor disabled takes precedence over concurrent 503 error", func(t *testing.T) {
		base := &Auth{ID: "auth-dis-503", Status: StatusActive, Disabled: false}
		current := &Auth{
			ID:            "auth-dis-503",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: "upstream 503",
			LastError:     &Error{Message: "upstream 503"},
		}
		updated := &Auth{ID: "auth-dis-503", Status: StatusDisabled, Disabled: true}

		merged := MergeRefreshedAuth(base, current, updated)
		if !merged.Disabled {
			t.Fatal("Disabled = false, want true")
		}
		if merged.Status != StatusDisabled {
			t.Fatalf("Status = %v, want StatusDisabled (disabled must take precedence over concurrent 503)", merged.Status)
		}
		if disabledMeta, ok := merged.Metadata["disabled"].(bool); !ok || !disabledMeta {
			t.Fatalf("Metadata[disabled] = %v, want true", merged.Metadata["disabled"])
		}
	})

	t.Run("preserves new concurrent 503 error on current during refresh", func(t *testing.T) {
		base := &Auth{
			ID:     "auth9",
			Status: StatusActive,
		}
		current := &Auth{
			ID:            "auth9",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: "upstream 503",
			LastError:     &Error{Message: "upstream 503"},
		}
		updated := &Auth{
			ID:     "auth9",
			Status: StatusActive,
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged.Status != StatusError {
			t.Fatalf("Status = %v, want StatusError (concurrent 503 must be preserved)", merged.Status)
		}
		if !merged.Unavailable {
			t.Fatal("Unavailable = false, want true")
		}
		if merged.StatusMessage != "upstream 503" {
			t.Fatalf("StatusMessage = %q, want upstream 503", merged.StatusMessage)
		}
	})

	t.Run("MergePreparedAuth does not modify lifecycle fields", func(t *testing.T) {
		base := &Auth{
			ID:            "auth10",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: "cooling_503",
			LastError:     &Error{Message: "cooling_503"},
		}
		current := base.Clone()
		updated := &Auth{
			ID:     "auth10",
			Status: StatusActive,
			Metadata: map[string]any{
				"project_id": "discovered-project",
			},
		}

		merged := MergePreparedAuth(base, current, updated)
		if merged.Status != StatusError {
			t.Fatalf("Status = %v, want StatusError", merged.Status)
		}
		if !merged.Unavailable {
			t.Fatal("Unavailable = false, want true")
		}
		if merged.LastError == nil || merged.LastError.Message != "cooling_503" {
			t.Fatalf("LastError = %v, want cooling_503", merged.LastError)
		}
		if got, _ := merged.Metadata["project_id"].(string); got != "discovered-project" {
			t.Fatalf("project_id = %q, want discovered-project", got)
		}
	})
}

func TestMergeExistingAuthMetadataMetaDoesNotRestoreOldKey(t *testing.T) {
	// A new device login can succeed while API key minting fails.
	// Its DCA credential must not inherit the previous login's API key.
	auth := &Auth{Provider: "meta", Metadata: map[string]any{"access_token": "dca:new", "dca_token": "dca:new"}}
	MergeExistingAuthMetadata(auth, map[string]any{"api_key": "LLM|old", "dca_expired": "old expiry", "dca_expires_at": 42, "priority": 3})
	for _, key := range []string{"api_key", "dca_expired", "dca_expires_at"} {
		if _, exists := auth.Metadata[key]; exists {
			t.Fatalf("restored old Meta credential field %s", key)
		}
	}
	if auth.Metadata["priority"] != 3 || auth.Metadata["dca_token"] != "dca:new" {
		t.Fatalf("incorrect merged metadata: %#v", auth.Metadata)
	}
}

func TestMergeRefreshedAndExistingAuthMetadataPreservesSIWC(t *testing.T) {
	// 1. MergeExistingAuthMetadata must preserve siwc and use_siwc when re-logging into Codex
	target := &Auth{
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "new-outer-access",
			"refresh_token": "new-outer-refresh",
		},
	}
	existingMap := map[string]any{
		"access_token":  "old-outer-access",
		"refresh_token": "old-outer-refresh",
		"use_siwc":      true,
		"siwc": map[string]any{
			"access_token":  "siwc-access-1",
			"refresh_token": "siwc-refresh-1",
			"client_id":     "oaiapp_1",
			"device_id":     "e61bbe28-07ef-466d-8e5d-a344f94ab305",
		},
	}
	MergeExistingAuthMetadata(target, existingMap)
	if target.Metadata["access_token"] != "new-outer-access" {
		t.Fatalf("outer access_token overwritten: %v", target.Metadata["access_token"])
	}
	if target.Metadata["use_siwc"] != true {
		t.Fatalf("use_siwc not preserved: %v", target.Metadata["use_siwc"])
	}
	siwcPreserved, ok := target.Metadata["siwc"].(map[string]any)
	if !ok || siwcPreserved["access_token"] != "siwc-access-1" || siwcPreserved["device_id"] != "e61bbe28-07ef-466d-8e5d-a344f94ab305" {
		t.Fatalf("siwc not preserved: %#v", target.Metadata["siwc"])
	}

	// 2. MergeRefreshedAuth and CredentialsChanged when only SIWC is refreshed
	base := &Auth{
		ID:       "codex-1",
		Provider: "codex",
		Metadata: map[string]any{
			"access_token":  "outer-1",
			"refresh_token": "outer-ref-1",
			"use_siwc":      true,
			"siwc": map[string]any{
				"access_token":  "siwc-1",
				"refresh_token": "siwc-ref-1",
				"client_id":     "oaiapp_1",
				"device_id":     "e61bbe28-07ef-466d-8e5d-a344f94ab305",
			},
		},
	}
	current := base.Clone()
	updated := base.Clone()
	updated.Metadata["siwc"] = map[string]any{
		"access_token":  "siwc-2",
		"refresh_token": "siwc-ref-2",
		"expired":       "2026-10-12T10:00:00Z",
	}

	if !CredentialsChanged(base, updated) {
		t.Fatal("expected CredentialsChanged=true when SIWC tokens change")
	}

	merged := MergeRefreshedAuth(base, current, updated)
	if merged.Metadata["access_token"] != "outer-1" || merged.Metadata["use_siwc"] != true {
		t.Fatalf("outer or use_siwc lost after SIWC refresh merge: %#v", merged.Metadata)
	}
	mergedSIWC, ok := merged.Metadata["siwc"].(map[string]any)
	if !ok {
		t.Fatalf("merged siwc missing: %#v", merged.Metadata["siwc"])
	}
	if mergedSIWC["access_token"] != "siwc-2" || mergedSIWC["refresh_token"] != "siwc-ref-2" {
		t.Fatalf("merged siwc tokens not updated: %#v", mergedSIWC)
	}
	if mergedSIWC["client_id"] != "oaiapp_1" || mergedSIWC["device_id"] != "e61bbe28-07ef-466d-8e5d-a344f94ab305" {
		t.Fatalf("merged siwc lost client_id or device_id: %#v", mergedSIWC)
	}
}

func TestMergeExistingAuthMetadataPortalAttributionDeterministic(t *testing.T) {
	// When target initially has neither oauth_provider nor portal, both fields from existingMap
	// must be preserved deterministically regardless of map iteration order.
	for i := 0; i < 20; i++ {
		target := &Auth{
			Provider: "zcode",
			Metadata: map[string]any{"access_token": "new-tok"},
		}
		MergeExistingAuthMetadata(target, map[string]any{
			"oauth_provider": "zcode-bigmodel",
			"portal":         "zcode-bigmodel",
		})
		if target.Metadata["oauth_provider"] != "zcode-bigmodel" || target.Metadata["portal"] != "zcode-bigmodel" {
			t.Fatalf("iteration %d: expected both oauth_provider and portal preserved, got %#v", i, target.Metadata)
		}
	}

	// When target explicitly defines a new oauth_provider, stale portal from existingMap is skipped.
	reloginTarget := &Auth{
		Provider: "zcode",
		Metadata: map[string]any{"oauth_provider": "zcode-zai", "access_token": "new-tok"},
	}
	MergeExistingAuthMetadata(reloginTarget, map[string]any{
		"oauth_provider": "zcode-bigmodel",
		"portal":         "zcode-bigmodel",
	})
	if reloginTarget.Metadata["oauth_provider"] != "zcode-zai" {
		t.Fatalf("expected oauth_provider=zcode-zai, got %#v", reloginTarget.Metadata["oauth_provider"])
	}
	if _, hasPortal := reloginTarget.Metadata["portal"]; hasPortal {
		t.Fatalf("expected stale portal to be skipped when target defines oauth_provider, got %#v", reloginTarget.Metadata["portal"])
	}
}

func TestMergeExistingAuthMetadataClaudeDoesNotRestoreStalePlanTier(t *testing.T) {
	target := &Auth{
		Provider: "claude",
		Metadata: map[string]any{
			"email":        "user@example.com",
			"access_token": "new-tok",
		},
	}
	MergeExistingAuthMetadata(target, map[string]any{
		"organization_type": "claude_max",
		"rate_limit_tier":   "default_claude_max_20x",
		"priority":          5,
		"note":              "keep-note",
		"prefix":            "team",
	})

	if _, exists := target.Metadata["organization_type"]; exists {
		t.Fatalf("expected stale organization_type to be skipped on Claude relogin, got %#v", target.Metadata["organization_type"])
	}
	if _, exists := target.Metadata["rate_limit_tier"]; exists {
		t.Fatalf("expected stale rate_limit_tier to be skipped on Claude relogin, got %#v", target.Metadata["rate_limit_tier"])
	}
	if target.Metadata["priority"] != 5 || target.Metadata["note"] != "keep-note" || target.Metadata["prefix"] != "team" {
		t.Fatalf("expected operator metadata preserved, got %#v", target.Metadata)
	}
}

func TestMergeExistingAuthMetadataAntigravityDoesNotRestoreStaleOAuthClient(t *testing.T) {
	target := &Auth{
		Provider: "antigravity",
		Metadata: map[string]any{
			"email":        "user@example.com",
			"access_token": "new-tok",
		},
	}
	MergeExistingAuthMetadata(target, map[string]any{
		"oauth_client":  "unified",
		"unified":       true,
		"client_id":     "884354919052-36trc1jjb3tguiac32ov6cod268c5blh.apps.googleusercontent.com",
		"account_track": "business",
		"priority":      3,
	})
	if _, exists := target.Metadata["oauth_client"]; exists {
		t.Fatalf("expected stale oauth_client to be skipped on Antigravity relogin, got %#v", target.Metadata["oauth_client"])
	}
	if _, exists := target.Metadata["unified"]; exists {
		t.Fatalf("expected stale unified flag to be skipped on Antigravity relogin, got %#v", target.Metadata["unified"])
	}
	if _, exists := target.Metadata["client_id"]; exists {
		t.Fatalf("expected stale client_id to be skipped on Antigravity relogin, got %#v", target.Metadata["client_id"])
	}
	if _, exists := target.Metadata["account_track"]; exists {
		t.Fatalf("expected stale account_track to be skipped on Antigravity relogin, got %#v", target.Metadata["account_track"])
	}
	if target.Metadata["priority"] != 3 {
		t.Fatalf("expected operator priority preserved, got %#v", target.Metadata["priority"])
	}
}

func TestMergeRefreshedAuthPreservesActiveCredentialRetryAfterAndForceCooldown_Issue8711(t *testing.T) {
	now := time.Now()
	future := now.Add(10 * time.Minute)
	expired := now.Add(-time.Minute)

	t.Run("active credentialRetryAfter preserves cooldown state and TOS metadata", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-cred-retry-8711",
			Provider:      "antigravity",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: "validation_required",
			LastError:     &Error{HTTPStatus: http.StatusForbidden, Code: "validation_required", Message: "VALIDATION_REQUIRED"},
			Metadata: map[string]any{
				"access_token":                  "old-token",
				antigravityTOSDisabledReasonKey: antigravityTOSDisabledReason,
				antigravityTOSViolationMetaKey:  true,
				antigravityTOSAppealURLMetaKey:  "https://example.com/appeal",
			},
		}
		current := base.Clone()
		current.NextRetryAfter = expired
		current.credentialRetryAfter = future

		// Refresh snapshot contains only the refreshed token and omits TOS metadata.
		updated := &Auth{
			ID:          base.ID,
			Provider:    base.Provider,
			Status:      StatusActive,
			Unavailable: false,
			Metadata: map[string]any{
				"access_token": "new-token",
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if gotTok, _ := merged.Metadata["access_token"].(string); gotTok != "new-token" {
			t.Fatalf("Metadata[access_token] = %q, want new-token", gotTok)
		}
		if !merged.Unavailable {
			t.Fatal("merged.Unavailable = false, want true while credentialRetryAfter is active")
		}
		if merged.Status != StatusError {
			t.Fatalf("merged.Status = %q, want %q", merged.Status, StatusError)
		}
		if merged.StatusMessage != "validation_required" {
			t.Fatalf("merged.StatusMessage = %q, want validation_required", merged.StatusMessage)
		}
		if merged.LastError == nil || merged.LastError.Message != "VALIDATION_REQUIRED" {
			t.Fatalf("merged.LastError = %+v, want VALIDATION_REQUIRED preserved", merged.LastError)
		}
		if merged.Metadata[antigravityTOSDisabledReasonKey] != antigravityTOSDisabledReason {
			t.Fatalf("Metadata[%s] = %v, want %q preserved", antigravityTOSDisabledReasonKey, merged.Metadata[antigravityTOSDisabledReasonKey], antigravityTOSDisabledReason)
		}
		if tos, _ := merged.Metadata[antigravityTOSViolationMetaKey].(bool); !tos {
			t.Fatalf("Metadata[%s] = %v, want true preserved", antigravityTOSViolationMetaKey, merged.Metadata[antigravityTOSViolationMetaKey])
		}
		if merged.Metadata[antigravityTOSAppealURLMetaKey] != "https://example.com/appeal" {
			t.Fatalf("Metadata[%s] = %v, want appeal URL preserved", antigravityTOSAppealURLMetaKey, merged.Metadata[antigravityTOSAppealURLMetaKey])
		}
	})

	t.Run("active seeded force cooldown preserves cooldown state and TOS metadata", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-force-8711",
			Provider:      "antigravity",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: ErrorCodeForceCooldown,
			LastError:     &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeForceCooldown, Message: "force cooldown"},
			Metadata: map[string]any{
				"access_token":                  "old-token",
				antigravityTOSDisabledReasonKey: antigravityTOSDisabledReason,
				antigravityTOSViolationMetaKey:  true,
				antigravityTOSAppealURLMetaKey:  "https://example.com/appeal",
			},
		}
		current := base.Clone()
		current.NextRetryAfter = time.Time{}
		current.forceCooldownSeeded = true
		current.forceCooldownUntil = future

		updated := base.Clone()
		updated.Status = StatusActive
		updated.Unavailable = false
		updated.Metadata["access_token"] = "new-token"

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if !merged.Unavailable {
			t.Fatal("merged.Unavailable = false, want true while force cooldown is active")
		}
		if merged.Status != StatusError {
			t.Fatalf("merged.Status = %q, want %q", merged.Status, StatusError)
		}
		if merged.StatusMessage != ErrorCodeForceCooldown {
			t.Fatalf("merged.StatusMessage = %q, want %q", merged.StatusMessage, ErrorCodeForceCooldown)
		}
		if merged.LastError == nil || merged.LastError.Code != ErrorCodeForceCooldown {
			t.Fatalf("merged.LastError = %+v, want force_cooldown preserved", merged.LastError)
		}
		if merged.Metadata[antigravityTOSDisabledReasonKey] != antigravityTOSDisabledReason {
			t.Fatalf("Metadata[%s] = %v, want %q preserved", antigravityTOSDisabledReasonKey, merged.Metadata[antigravityTOSDisabledReasonKey], antigravityTOSDisabledReason)
		}
		if tos, _ := merged.Metadata[antigravityTOSViolationMetaKey].(bool); !tos {
			t.Fatalf("Metadata[%s] = %v, want true preserved", antigravityTOSViolationMetaKey, merged.Metadata[antigravityTOSViolationMetaKey])
		}
	})

	t.Run("unseeded force cooldown error preserves state even when Unavailable is false", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-unseeded-force-8711",
			Provider:      "antigravity",
			Status:        StatusError,
			Unavailable:   false,
			StatusMessage: ErrorCodeForceCooldown,
			LastError:     &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeForceCooldown, Message: "force cooldown"},
			Metadata: map[string]any{
				"access_token":                 "old-token",
				antigravityTOSViolationMetaKey: true,
			},
		}
		current := base.Clone()
		current.NextRetryAfter = future

		updated := base.Clone()
		updated.Status = StatusActive
		updated.Metadata["access_token"] = "new-token"
		updated.ModelStates = map[string]*ModelState{
			"gemini-3-flash": {Status: StatusActive},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if merged.Status != StatusError {
			t.Fatalf("merged.Status = %q, want %q", merged.Status, StatusError)
		}
		if merged.StatusMessage != ErrorCodeForceCooldown {
			t.Fatalf("merged.StatusMessage = %q, want %q", merged.StatusMessage, ErrorCodeForceCooldown)
		}
		if merged.LastError == nil || merged.LastError.Code != ErrorCodeForceCooldown {
			t.Fatalf("merged.LastError = %+v, want force_cooldown preserved", merged.LastError)
		}
		if tos, _ := merged.Metadata[antigravityTOSViolationMetaKey].(bool); !tos {
			t.Fatalf("Metadata[%s] = %v, want true preserved", antigravityTOSViolationMetaKey, merged.Metadata[antigravityTOSViolationMetaKey])
		}
		if gotForce := effectiveAuthForceUntil(merged); !gotForce.Equal(future) {
			t.Fatalf("effectiveAuthForceUntil(merged) = %v, want %v preserved after adding first ModelState", gotForce, future)
		}
	})

	t.Run("unseeded force cooldown with expired credential_quota preserves deadline after adding first ModelState", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-unseeded-force-expired-quota-8711",
			Provider:      "antigravity",
			Status:        StatusError,
			Unavailable:   false,
			StatusMessage: ErrorCodeForceCooldown,
			LastError:     &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeForceCooldown, Message: "force cooldown"},
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: expired,
			},
			Metadata: map[string]any{
				"access_token":                 "old-token",
				antigravityTOSViolationMetaKey: true,
			},
		}
		current := base.Clone()
		current.NextRetryAfter = future

		updated := &Auth{
			ID:       base.ID,
			Provider: base.Provider,
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token": "new-token",
			},
			ModelStates: map[string]*ModelState{
				"gemini-3-flash": {Status: StatusActive},
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if merged.Status != StatusError || merged.StatusMessage != ErrorCodeForceCooldown {
			t.Fatalf("merged status=%q statusMessage=%q, want %q / %q", merged.Status, merged.StatusMessage, StatusError, ErrorCodeForceCooldown)
		}
		if tos, _ := merged.Metadata[antigravityTOSViolationMetaKey].(bool); !tos {
			t.Fatalf("Metadata[%s] = %v, want true preserved", antigravityTOSViolationMetaKey, merged.Metadata[antigravityTOSViolationMetaKey])
		}
		if gotForce := effectiveAuthForceUntil(merged); !gotForce.Equal(future) {
			t.Fatalf("effectiveAuthForceUntil(merged) = %v, want %v preserved after adding first ModelState with expired credential_quota", gotForce, future)
		}
	})

	t.Run("concurrent re-enable preserves TOS metadata while force cooldown is active", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-reenable-active-force-8711",
			Provider:      "antigravity",
			Disabled:      true,
			Status:        StatusDisabled,
			Unavailable:   true,
			StatusMessage: ErrorCodeForceCooldown,
			LastError:     &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeForceCooldown, Message: "force cooldown"},
			Metadata: map[string]any{
				"access_token":                  "old-token",
				"disabled":                      true,
				antigravityTOSDisabledReasonKey: antigravityTOSDisabledReason,
				antigravityTOSViolationMetaKey:  true,
				antigravityTOSAppealURLMetaKey:  "https://example.com/appeal",
				antigravityTOSAppealTextMetaKey: "Submit Appeal",
			},
		}
		current := base.Clone()
		current.Disabled = false
		current.Status = StatusError
		current.Unavailable = true
		current.Metadata["disabled"] = false
		current.forceCooldownSeeded = true
		current.forceCooldownUntil = future

		updated := &Auth{
			ID:       base.ID,
			Provider: base.Provider,
			Disabled: true,
			Status:   StatusDisabled,
			Metadata: map[string]any{
				"access_token": "new-token",
			},
		}

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if merged.Disabled {
			t.Fatal("merged.Disabled = true, want false after concurrent re-enable")
		}
		if !merged.Unavailable || merged.Status != StatusError {
			t.Fatalf("merged unavailable=%v status=%q, want true / %q", merged.Unavailable, merged.Status, StatusError)
		}
		if merged.Metadata[antigravityTOSDisabledReasonKey] != antigravityTOSDisabledReason {
			t.Fatalf("Metadata[%s] = %v, want %q preserved", antigravityTOSDisabledReasonKey, merged.Metadata[antigravityTOSDisabledReasonKey], antigravityTOSDisabledReason)
		}
		if tos, _ := merged.Metadata[antigravityTOSViolationMetaKey].(bool); !tos {
			t.Fatalf("Metadata[%s] = %v, want true preserved", antigravityTOSViolationMetaKey, merged.Metadata[antigravityTOSViolationMetaKey])
		}
		if merged.Metadata[antigravityTOSAppealURLMetaKey] != "https://example.com/appeal" {
			t.Fatalf("Metadata[%s] = %v, want appeal URL preserved", antigravityTOSAppealURLMetaKey, merged.Metadata[antigravityTOSAppealURLMetaKey])
		}
		if merged.Metadata[antigravityTOSAppealTextMetaKey] != "Submit Appeal" {
			t.Fatalf("Metadata[%s] = %v, want appeal text preserved", antigravityTOSAppealTextMetaKey, merged.Metadata[antigravityTOSAppealTextMetaKey])
		}
	})

	t.Run("concurrent re-enable clears TOS metadata once force cooldown has expired", func(t *testing.T) {
		base := &Auth{
			ID:            "auth-reenable-expired-force-8711",
			Provider:      "antigravity",
			Disabled:      true,
			Status:        StatusDisabled,
			Unavailable:   true,
			StatusMessage: ErrorCodeForceCooldown,
			LastError:     &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeForceCooldown, Message: "force cooldown"},
			Metadata: map[string]any{
				"access_token":                  "old-token",
				"disabled":                      true,
				antigravityTOSDisabledReasonKey: antigravityTOSDisabledReason,
				antigravityTOSViolationMetaKey:  true,
				antigravityTOSAppealURLMetaKey:  "https://example.com/appeal",
				antigravityTOSAppealTextMetaKey: "Submit Appeal",
			},
		}
		current := base.Clone()
		current.Disabled = false
		current.Status = StatusActive
		current.Unavailable = true
		current.Metadata["disabled"] = false
		current.forceCooldownSeeded = true
		current.forceCooldownUntil = expired

		updated := base.Clone()
		updated.Metadata["access_token"] = "new-token"

		merged := MergeRefreshedAuth(base, current, updated)
		if merged == nil {
			t.Fatal("MergeRefreshedAuth returned nil")
		}
		if merged.Disabled || merged.Unavailable || merged.Status != StatusActive {
			t.Fatalf("merged disabled=%v unavailable=%v status=%q, want false / false / %q", merged.Disabled, merged.Unavailable, merged.Status, StatusActive)
		}
		if merged.LastError != nil || merged.StatusMessage != "" {
			t.Fatalf("merged lastError=%+v statusMessage=%q, want cleared", merged.LastError, merged.StatusMessage)
		}
		for _, key := range []string{antigravityTOSDisabledReasonKey, antigravityTOSViolationMetaKey, antigravityTOSAppealURLMetaKey, antigravityTOSAppealTextMetaKey} {
			if _, exists := merged.Metadata[key]; exists {
				t.Fatalf("Metadata[%s] = %v, want cleared after re-enable with expired cooldown", key, merged.Metadata[key])
			}
		}
	})
}

func TestMergeRefreshedAuthClonesUpdatedModelState_Issue8711(t *testing.T) {
	future := time.Now().Add(5 * time.Minute)
	base := &Auth{
		ID:          "auth-modelstate-clone-8711",
		Status:      StatusActive,
		ModelStates: map[string]*ModelState{},
	}
	current := base.Clone()
	updState := &ModelState{
		Status:         StatusError,
		Unavailable:    true,
		StatusMessage:  "rate limited",
		NextRetryAfter: future,
		LastError:      &Error{HTTPStatus: http.StatusTooManyRequests, Code: "rate_limit", Message: "429"},
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "quota",
			NextRecoverAt: future,
		},
	}
	updated := base.Clone()
	updated.ModelStates = map[string]*ModelState{
		"gemini-3-flash": updState,
		"nil-model":      nil,
	}

	merged := MergeRefreshedAuth(base, current, updated)
	if merged == nil {
		t.Fatal("MergeRefreshedAuth returned nil")
	}
	mergedState := merged.ModelStates["gemini-3-flash"]
	if mergedState == nil {
		t.Fatal("expected merged.ModelStates[gemini-3-flash] to be populated")
	}
	if mergedState == updState {
		t.Fatal("merged.ModelStates[gemini-3-flash] aliases caller-owned updState pointer")
	}

	// Mutating caller-owned updated state must not affect merged state.
	updState.Unavailable = false
	updState.Status = StatusActive
	updState.StatusMessage = "mutated"
	updState.LastError.Message = "mutated-error"

	if !mergedState.Unavailable || mergedState.Status != StatusError || mergedState.StatusMessage != "rate limited" {
		t.Fatalf("mergedState mutated through aliased pointer: %+v", mergedState)
	}
	if mergedState.LastError == nil || mergedState.LastError.Message != "429" {
		t.Fatalf("mergedState.LastError mutated through aliased pointer: %+v", mergedState.LastError)
	}
}
