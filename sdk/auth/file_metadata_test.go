package auth

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestOAuthFileIdentity(t *testing.T) {
	for _, tc := range []struct {
		provider                string
		metadata                map[string]any
		wantProvider, wantLabel string
	}{
		{"kimi.ai", nil, "kimi-ai", "kimi-ai"},
		{"kimi", map[string]any{"domain": "kimi.ai", "email": "user@example.invalid"}, "kimi-ai", "user@example.invalid"},
		{"kimi.com", nil, "kimi", "kimi"},
		{"copilot", map[string]any{"username": "user"}, "copilot", "user"},
		{"copilot", map[string]any{"username": "user", "email": "mail@example.invalid"}, "copilot", "mail@example.invalid"},
		{"other", map[string]any{"username": "ignored"}, "other", "other"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			provider, label := OAuthFileIdentity(tc.provider, tc.metadata)
			if provider != tc.wantProvider || label != tc.wantLabel {
				t.Fatalf("unexpected provider or label: %q, %q", provider, label)
			}
		})
	}
}

func TestDecodeOAuthModelAliases(t *testing.T) {
	for _, tc := range []struct {
		name, value, wantError string
		count                  int
	}{
		{"null", `null`, "", 0},
		{"empty", `[]`, "", 0},
		{"flags", `[{"name":"upstream","alias":"public","force-mapping":true,"fork":false,"openapi":false}]`, "", 1},
		{"object", `{"name":"upstream","alias":"public"}`, "model_aliases", 0},
		{"null entry", `[null]`, "model_aliases[0]", 0},
		{"wrong flag type", `[{"name":"upstream","alias":"public","force-mapping":"private-value"}]`, "model_aliases[0].force-mapping", 0},
		{"mixed", `[{"name":"one","alias":"first"},{"alias":42},{"name":"two","alias":"second"}]`, "model_aliases[1].alias", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw any
			if err := json.Unmarshal([]byte(tc.value), &raw); err != nil {
				t.Fatal(err)
			}
			aliases, err := DecodeOAuthModelAliases(raw)
			if len(aliases) != tc.count || (err == nil) != (tc.wantError == "") {
				t.Fatalf("decoded %d aliases, error = %v", len(aliases), err)
			}
			if err != nil && (!errors.Is(err, ErrInvalidOAuthModelAliases) || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "private-value")) {
				t.Fatalf("expected a field-specific error without values, got %v", err)
			}
		})
	}
}

func TestSyncOAuthModelAttributesPreservesLegacyAndPluginDefaults(t *testing.T) {
	a := &coreauth.Auth{Provider: "custom", Metadata: map[string]any{
		"model_aliases": []any{"invalid", map[string]any{"name": "file", "alias": "public"}},
	}}
	coreauth.SetOAuthModelAliasesAttribute(a, []config.OAuthModelAlias{{Name: "operator", Alias: "public"}})
	coreauth.SetPluginOAuthModelAliasesAttribute(a, []config.OAuthModelAlias{{Name: "plugin", Alias: "public"}})
	check := func(want string) {
		t.Helper()
		got := coreauth.OAuthModelAliasesFromAttributes(a.Attributes)
		if len(got) != 1 || got[0].Name != want {
			t.Fatalf("aliases = %+v, want %q", got, want)
		}
	}
	RestoreOAuthRoutingMetadata(a)
	SyncOAuthModelAttributes(a, map[string]struct{}{"note": {}})
	check("operator")
	delete(a.Attributes, "model_aliases")
	RestoreOAuthRoutingMetadata(a)
	check("file")
	a.Metadata["model_aliases"] = nil
	SyncOAuthModelAttributes(a, map[string]struct{}{"model_aliases": {}})
	check("plugin")
}

func TestSyncOAuthModelAttributesReplacesVertexRules(t *testing.T) {
	a := &coreauth.Auth{Provider: "vertex", Attributes: map[string]string{
		"openapi": "true", "openapi_location": "operator", "vertex_model_openapi": "stale",
	}, Metadata: map[string]any{
		"openapi": false, "openapi_location": "file",
		"models": []any{"plain", map[string]any{"name": "new", "alias": "public", "openapi": false}},
	}}
	changed := map[string]struct{}{"models": {}}
	SyncOAuthModelAttributes(a, changed)
	aliases := coreauth.OAuthModelAliasesFromAttributes(a.Attributes)
	if len(aliases) != 1 || aliases[0].Name != "new" || a.Attributes["openapi_models"] != "plain,new" {
		t.Fatalf("mixed models projected incorrectly: %v", a.Attributes)
	}
	var rules []config.OAuthModelAlias
	if err := json.Unmarshal([]byte(a.Attributes["vertex_model_openapi"]), &rules); err != nil || len(rules) != 1 || rules[0].Name != "new" || rules[0].OpenAPI == nil || *rules[0].OpenAPI {
		t.Fatalf("incorrect model rules: %+v, err=%v", rules, err)
	}
	a.Metadata["models"] = nil
	SyncOAuthModelAttributes(a, changed)
	for _, key := range []string{"model_aliases", "openapi_models", "vertex_model_openapi"} {
		if _, exists := a.Attributes[key]; exists {
			t.Errorf("stale %s", key)
		}
	}
	if a.Attributes["openapi"] != "true" || a.Attributes["openapi_location"] != "operator" {
		t.Fatal("alias update replaced unrelated operator settings")
	}
}

func TestApplyOAuthFileMetadataInheritsFileOwnerForPluginCredential(t *testing.T) {
	a := &coreauth.Auth{Provider: "example", Metadata: map[string]any{"type": "example"}}
	if err := ApplyOAuthFileMetadata(a, map[string]any{"type": "example", "owner": "alice"}, true); err != nil {
		t.Fatal(err)
	}
	if got := coreauth.AuthOwner(a); got != "alice" {
		t.Fatalf("AuthOwner() = %q, want alice", got)
	}
}
