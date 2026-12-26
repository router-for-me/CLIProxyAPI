package management

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestApplyOAuthOwnerToRecordPersistsOwner(t *testing.T) {
	dir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(dir)

	record := &coreauth.Auth{
		ID:       "claude-user@example.com.json",
		FileName: "claude-user@example.com.json",
		Provider: "claude",
		Storage:  &claude.ClaudeTokenStorage{AccessToken: "token", Email: "user@example.com"},
		Metadata: map[string]any{"email": "user@example.com"},
	}
	applyOAuthOwnerToRecord("alice", record)
	applyOAuthOwnerToRecord("alice", record) // idempotent: no double prefix

	if record.ID != "alice-claude-user@example.com.json" || record.FileName != record.ID {
		t.Fatalf("record ID/FileName = %q/%q", record.ID, record.FileName)
	}
	if coreauth.AuthOwner(record) != "alice" {
		t.Fatalf("AuthOwner() = %q, want alice", coreauth.AuthOwner(record))
	}
	if _, errSave := store.Save(context.Background(), record); errSave != nil {
		t.Fatalf("Save() error = %v", errSave)
	}
	raw, errRead := os.ReadFile(filepath.Join(dir, "alice-claude-user@example.com.json"))
	if errRead != nil {
		t.Fatalf("read saved file: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(raw, &saved); errUnmarshal != nil {
		t.Fatalf("unmarshal saved file: %v", errUnmarshal)
	}
	if saved[coreauth.MetadataKeyOwner] != "alice" {
		t.Fatalf("saved owner = %v, want alice (file: %s)", saved[coreauth.MetadataKeyOwner], raw)
	}
}

func TestBindOAuthSessionOwnerScopesSession(t *testing.T) {
	state := "user-portal-owner-test-state"
	RegisterOAuthSessionWithProxy(state, "anthropic", "")
	t.Cleanup(func() { CancelOAuthSession(state) })
	oauthSessions.SetOwner(state, "alice")
	if owner := GetOAuthSessionOwner(state); owner != "alice" {
		t.Fatalf("GetOAuthSessionOwner() = %q, want alice", owner)
	}
}

func TestStateFromRedirectURL(t *testing.T) {
	if got := stateFromRedirectURL("http://localhost:54545/callback?code=abc&state=s%2B1"); got != "s+1" {
		t.Fatalf("stateFromRedirectURL() = %q", got)
	}
}

func TestApplyOAuthOwnerToRecordPrefixesOwnerMatchingProviderName(t *testing.T) {
	record := &coreauth.Auth{ID: "claude-user@example.com.json", FileName: "claude-user@example.com.json", Provider: "claude"}
	applyOAuthOwnerToRecord("claude", record)
	if record.ID != "claude-claude-user@example.com.json" || record.FileName != record.ID {
		t.Fatalf("record ID/FileName = %q/%q, want owner namespace", record.ID, record.FileName)
	}
}
