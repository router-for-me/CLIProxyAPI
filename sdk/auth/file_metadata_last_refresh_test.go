package auth

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestApplyOAuthFileMetadataLastRefresh(t *testing.T) {
	want := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	a := &coreauth.Auth{Provider: "codex"}
	metadata := map[string]any{"type": "codex", "last_refresh": want.Format(time.RFC3339)}
	if err := ApplyOAuthFileMetadata(a, metadata, false); err != nil {
		t.Fatalf("ApplyOAuthFileMetadata: %v", err)
	}
	if !a.LastRefreshedAt.Equal(want) {
		t.Fatalf("LastRefreshedAt = %v, want %v", a.LastRefreshedAt, want)
	}

	// An older timestamp in the file must not move the value backwards.
	older := map[string]any{"type": "codex", "last_refresh": want.Add(-time.Hour).Format(time.RFC3339)}
	if err := ApplyOAuthFileMetadata(a, older, false); err != nil {
		t.Fatalf("ApplyOAuthFileMetadata older: %v", err)
	}
	if !a.LastRefreshedAt.Equal(want) {
		t.Fatalf("LastRefreshedAt moved backwards to %v", a.LastRefreshedAt)
	}
}
