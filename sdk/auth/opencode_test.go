package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestBuildOpenCodeLoginRecordUsesCredentialPartition(t *testing.T) {
	now := time.Now()
	bundle := &opencodeauth.AuthBundle{
		TokenData: &opencodeauth.TokenData{
			AccessToken:  "access",
			RefreshToken: "refresh",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
			ExpiresAt:    now.Add(time.Hour).Unix(),
		},
		Identity:     opencodeauth.Identity{ID: "user-1", Email: "user@example.com"},
		Organization: opencodeauth.Organization{ID: "org-a", Name: "Alpha"},
		Server:       "https://console.opencode.ai",
	}
	first, err := BuildOpenCodeLoginRecord(bundle)
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildOpenCodeLoginRecord(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.FileName != second.FileName {
		t.Fatalf("deterministic filename mismatch: %q vs %q", first.ID, second.ID)
	}
	if first.Provider != opencodeauth.ProviderID || first.Metadata["server"] != "https://opencode.ai/console" {
		t.Fatalf("record = provider=%q metadata=%#v", first.Provider, first.Metadata)
	}
	if first.Metadata["org_id"] != "org-a" || first.Metadata["user_id"] != "user-1" || first.Metadata["email"] != "user@example.com" {
		t.Fatalf("identity metadata = %#v", first.Metadata)
	}
	if first.Attributes["server"] != "https://opencode.ai/console" || OpenCodeOrgID(first) != "org-a" {
		t.Fatalf("attributes = %#v", first.Attributes)
	}
	bundle.Organization = opencodeauth.Organization{ID: "org-b", Name: "Beta"}
	otherOrg, err := BuildOpenCodeLoginRecord(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if otherOrg.FileName == first.FileName {
		t.Fatal("different organizations must use different credential files")
	}
}

func TestRefreshOpenCodeRejectsOrgDriftAndPreservesReplacementToken(t *testing.T) {
	var returnedRefresh string
	var returnedOrg string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/device/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"` + returnedRefresh + `","org_id":"` + returnedOrg + `","token_type":"Bearer","expires_in":120}`))
	}))
	defer server.Close()

	auth := &coreauth.Auth{
		ID:       "opencode-test",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"access_token":  "old-access",
			"refresh_token": "old-refresh",
			"org_id":        "org-a",
			"server":        server.URL,
		},
		Attributes: map[string]string{"server": server.URL, "org_id": "org-a"},
		Storage:    &opencodeauth.TokenStorage{AccessToken: "old-access", RefreshToken: "old-refresh", OrgID: "org-a", Server: server.URL},
	}
	returnedRefresh = "new-refresh"
	returnedOrg = "org-a"
	updated, err := RefreshOpenCode(context.Background(), nil, auth, server.Client())
	if err != nil {
		t.Fatalf("RefreshOpenCode() error = %v", err)
	}
	if updated.Metadata["access_token"] != "new-access" || updated.Metadata["refresh_token"] != "new-refresh" {
		t.Fatalf("updated metadata = %#v", updated.Metadata)
	}
	storage, ok := updated.Storage.(*opencodeauth.TokenStorage)
	if !ok || storage.AccessToken != "new-access" || storage.RefreshToken != "new-refresh" || storage.OrgID != "org-a" {
		t.Fatalf("updated storage = %#v", updated.Storage)
	}

	// Empty replacement refresh token keeps the previous one.
	returnedRefresh = ""
	preserved, err := RefreshOpenCode(context.Background(), nil, updated, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if preserved.Metadata["refresh_token"] != "new-refresh" {
		t.Fatalf("empty replacement dropped refresh token: %#v", preserved.Metadata)
	}

	returnedOrg = "org-b"
	if _, err := RefreshOpenCode(context.Background(), nil, updated, server.Client()); err == nil {
		t.Fatal("expected organization drift rejection")
	}
	returnedOrg = "ORG-A"
	if _, err := RefreshOpenCode(context.Background(), nil, updated, server.Client()); err == nil {
		t.Fatal("expected case-variant organization drift rejection")
	}
}

func TestRefreshOpenCodeMapsInvalidGrantToTerminalUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer server.Close()
	auth := &coreauth.Auth{
		ID:       "opencode-invalid",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"refresh_token": "secret-refresh",
			"org_id":        "org-a",
			"server":        server.URL,
		},
		Attributes: map[string]string{"server": server.URL, "org_id": "org-a"},
	}
	_, err := RefreshOpenCode(context.Background(), nil, auth, server.Client())
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr.Code != "invalid_grant" || authErr.HTTPStatus != http.StatusUnauthorized || authErr.Retryable {
		t.Fatalf("error = %#v", err)
	}
	if !coreauth.IsTerminalCredentialRefresh(auth, err) {
		t.Fatalf("invalid_grant should be terminal refresh error: %v", err)
	}
	if strings.Contains(err.Error(), "secret-refresh") {
		t.Fatalf("error leaked refresh token: %v", err)
	}
}

func TestResolveOpenCodeServerStrictValidation(t *testing.T) {
	auth := &coreauth.Auth{Provider: opencodeauth.ProviderID}
	server, err := ResolveOpenCodeServer(auth)
	if err != nil || server != opencodeauth.DefaultConsoleServer {
		t.Fatalf("ResolveOpenCodeServer(empty) = %q, %v", server, err)
	}
	auth.Attributes = map[string]string{"server": "https://console.opencode.ai"}
	server, err = ResolveOpenCodeServer(auth)
	if err != nil || server != "https://opencode.ai/console" {
		t.Fatalf("ResolveOpenCodeServer(canonical) = %q, %v", server, err)
	}
	auth.Attributes["server"] = "https://user:pass@opencode.ai/console"
	if _, errResolve := ResolveOpenCodeServer(auth); errResolve == nil {
		t.Fatal("expected malformed server error")
	}
	if got := OpenCodeServer(auth); got != "" {
		t.Fatalf("OpenCodeServer(malformed) = %q, want empty", got)
	}
}

func TestStrictMetadataAndPatchRejectMalformedOpenCodeServer(t *testing.T) {
	for _, raw := range []string{`"ftp://opencode.ai"`, `123`} {
		if _, _, err := DecodeOAuthFileMetadata([]byte(`{"type":"opencode","server":`+raw+`}`), true); err == nil {
			t.Fatalf("strict decode accepted malformed OpenCode server %s", raw)
		}
		metadata, _, err := DecodeOAuthFileMetadata([]byte(`{"type":"opencode","server":`+raw+`}`), false)
		if err != nil {
			t.Fatalf("non-strict decode rejected metadata before projection: %v", err)
		}
		auth := &coreauth.Auth{Provider: opencodeauth.ProviderID, Metadata: metadata}
		if errApply := ApplyOAuthFileMetadata(auth, metadata, false); errApply == nil {
			t.Fatalf("OpenCode load accepted malformed server %s", raw)
		}
		if server, exists := auth.Attributes["server"]; exists {
			t.Fatalf("malformed server %s projected to %q", raw, server)
		}
	}
	if _, _, err := DecodeOAuthFileMetadata([]byte(`{"type":"opencode","server":"https://console.opencode.ai"}`), true); err != nil {
		t.Fatalf("strict decode rejected valid OpenCode server: %v", err)
	}

	otherMeta, _, err := DecodeOAuthFileMetadata([]byte(`{"type":"codex","server":123}`), true)
	if err != nil {
		t.Fatalf("non-OpenCode strict decode rejected server metadata: %v", err)
	}
	other := &coreauth.Auth{Provider: "codex", Metadata: otherMeta}
	if errApply := ApplyOAuthFileMetadata(other, otherMeta, false); errApply != nil {
		t.Fatalf("non-OpenCode load rejected server metadata: %v", errApply)
	}
	if _, exists := other.Metadata["server"]; !exists {
		t.Fatal("non-OpenCode server metadata was altered")
	}

	nestedPatch, errNested := ParseCredentialFieldPatch(map[string]json.RawMessage{"server.host": json.RawMessage(`"evil.example"`)})
	if errNested != nil {
		t.Fatalf("ParseCredentialFieldPatch rejected generic nested server field: %v", errNested)
	}
	if errValidate := nestedPatch.ValidateForAuth(&coreauth.Auth{Provider: opencodeauth.ProviderID, Metadata: map[string]any{}}); errValidate == nil {
		t.Fatal("OpenCode patch validation accepted nested server field")
	}
	codexNested := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{}}
	if errValidate := nestedPatch.ValidateForAuth(codexNested); errValidate != nil {
		t.Fatalf("non-OpenCode patch rejected nested server field: %v", errValidate)
	}
	nestedPatch.Apply(codexNested)
	serverMap, okServerMap := codexNested.Metadata["server"].(map[string]any)
	if !okServerMap || serverMap["host"] != "evil.example" {
		t.Fatalf("non-OpenCode nested server patch = %#v", codexNested.Metadata["server"])
	}
	for _, raw := range []string{`"ftp://opencode.ai"`, `123`} {
		patch, err := ParseCredentialFieldPatch(map[string]json.RawMessage{"server": json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("ParseCredentialFieldPatch rejected generic server patch %s: %v", raw, err)
		}
		openCodeAuth := &coreauth.Auth{Provider: opencodeauth.ProviderID}
		if errValidate := patch.ValidateForAuth(openCodeAuth); errValidate == nil {
			t.Fatalf("OpenCode patch validation accepted malformed server %s", raw)
		}
		codexAuth := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{}}
		if errValidate := patch.ValidateForAuth(codexAuth); errValidate != nil {
			t.Fatalf("non-OpenCode patch was rejected by OpenCode server rules: %v", errValidate)
		}
		patch.Apply(codexAuth)
		if _, exists := codexAuth.Metadata["server"]; !exists {
			t.Fatalf("non-OpenCode server patch %s was dropped", raw)
		}
	}
	for _, raw := range []string{`"https://console.opencode.ai"`, `null`} {
		patch, err := ParseCredentialFieldPatch(map[string]json.RawMessage{"server": json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("ParseCredentialFieldPatch rejected valid server %s: %v", raw, err)
		}
		if errValidate := patch.ValidateForAuth(&coreauth.Auth{Provider: opencodeauth.ProviderID}); errValidate != nil {
			t.Fatalf("OpenCode patch validation rejected valid server %s: %v", raw, errValidate)
		}
	}
}

func TestBuiltInOpenCodeRefreshCapability(t *testing.T) {
	provider, ok := LookupOAuthProvider(opencodeauth.ProviderID)
	if !ok || provider.RefreshFamily != "opencode" {
		t.Fatalf("opencode provider registration = %#v ok=%v", provider, ok)
	}
	auth := &coreauth.Auth{
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{"type": opencodeauth.ProviderID, "refresh_token": "refresh"},
	}
	if reason := BuiltInRefreshReason(auth); reason != "" {
		t.Fatalf("BuiltInRefreshReason() = %q, want empty", reason)
	}
	auth.Metadata = map[string]any{"type": opencodeauth.ProviderID}
	if reason := BuiltInRefreshReason(auth); reason != "missing_refresh_token" {
		t.Fatalf("BuiltInRefreshReason() = %q, want missing_refresh_token", reason)
	}
}

func TestApplyOAuthFileMetadataProjectsOpenCodeRouting(t *testing.T) {
	metadata := map[string]any{
		"type":          opencodeauth.ProviderID,
		"access_token":  "access",
		"refresh_token": "refresh",
		"org_id":        "org-a",
		"org_name":      "Alpha",
		"user_id":       "user-a",
		"server":        "https://console.opencode.ai/",
	}
	auth := &coreauth.Auth{ID: "opencode-test.json", Provider: opencodeauth.ProviderID, Metadata: metadata}
	if err := ApplyOAuthFileMetadata(auth, metadata, false); err != nil {
		t.Fatal(err)
	}
	if auth.Attributes["server"] != "https://opencode.ai/console" || auth.Attributes["org_id"] != "org-a" || auth.Attributes["org_name"] != "Alpha" || auth.Attributes["user_id"] != "user-a" {
		t.Fatalf("attributes = %#v", auth.Attributes)
	}
	provider, _ := OAuthFileProvider(metadata)
	canonical, label := OAuthFileIdentity(provider, metadata)
	if canonical != opencodeauth.ProviderID {
		t.Fatalf("canonical provider = %q", canonical)
	}
	if label != opencodeauth.ProviderID {
		t.Fatalf("label = %q, want provider fallback", label)
	}
	metadata["email"] = "user@example.com"
	_, label = OAuthFileIdentity(provider, metadata)
	if label != "user@example.com" {
		t.Fatalf("label with email = %q", label)
	}
}
