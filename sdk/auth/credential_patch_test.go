package auth

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestSyncAuthFilePriorityAttributeTracksFileSource(t *testing.T) {
	auth := &coreauth.Auth{
		Attributes: map[string]string{coreauth.AttributeSourceBackend: coreauth.AuthSourceFile},
		Metadata:   map[string]any{"priority": float64(1)},
	}
	syncAuthFilePriorityAttribute(auth)
	if auth.Attributes[coreauth.AttributeFilePriority] != "true" {
		t.Fatal("added file priority not marked as inherited")
	}
	delete(auth.Metadata, "priority")
	syncAuthFilePriorityAttribute(auth)
	if _, inherited := auth.Attributes[coreauth.AttributeFilePriority]; inherited {
		t.Fatal("removed file priority still marked as inherited")
	}
}

func TestNormalizeAuthFilePatchFieldsCanonicalizesLegacyRoots(t *testing.T) {
	fields := map[string]json.RawMessage{
		"request-retry":             json.RawMessage(`2`),
		" disable-cooling ":         json.RawMessage(`true`),
		"fingerprint-profile.value": json.RawMessage(`"x"`),
		"provider-specific":         json.RawMessage(`"preserved"`),
	}

	normalized, errNormalize := normalizeAuthFilePatchFields(fields)
	if errNormalize != nil {
		t.Fatalf("normalizeAuthFilePatchFields() error = %v", errNormalize)
	}
	for _, key := range []string{"request_retry", "disable_cooling", "fingerprint_profile.value", "provider-specific"} {
		if _, exists := normalized[key]; !exists {
			t.Fatalf("normalized fields missing %q: %#v", key, normalized)
		}
	}

	canonicalWins, errCanonicalWins := normalizeAuthFilePatchFields(map[string]json.RawMessage{
		"request-retry": json.RawMessage(`2`),
		"request_retry": json.RawMessage(`3`),
	})
	if errCanonicalWins != nil {
		t.Fatalf("normalizeAuthFilePatchFields() canonical precedence error = %v", errCanonicalWins)
	}
	if got := string(canonicalWins["request_retry"]); got != "3" {
		t.Fatalf("normalized request_retry = %s, want canonical value 3", got)
	}

	_, errNestedDuplicate := normalizeAuthFilePatchFields(map[string]json.RawMessage{
		"disable_cooling.value":   json.RawMessage(`true`),
		"disable_cooling . value": json.RawMessage(`false`),
	})
	if errNestedDuplicate == nil {
		t.Fatal("normalizeAuthFilePatchFields() accepted equivalent nested paths")
	}
}

func credentialPatchForTest(t *testing.T, body string) *CredentialFieldPatch {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatal(err)
	}
	patch, err := ParseCredentialFieldPatch(fields)
	if err != nil {
		t.Fatal(err)
	}
	return patch
}

func TestCredentialPatchPlanPrecedenceAndRepair(t *testing.T) {
	auth := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{"plan_type": "free"}, Attributes: map[string]string{"plan_type": "pro"}}
	RestoreOAuthRoutingMetadata(auth)
	if auth.Attributes["plan_type"] != "free" {
		t.Fatal("stale plan not repaired")
	}
	token := makeTestCodexJWT("plus", "fixture")
	legacy := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{"id_token": token}, Attributes: map[string]string{"plan_type": "free"}}
	RestoreOAuthRoutingMetadata(legacy)
	if legacy.Attributes["plan_type"] != "plus" {
		t.Fatal("stale token-derived plan not repaired")
	}
	credentialPatchForTest(t, `{"id_token":"`+token+`"}`).Apply(auth)
	if auth.Attributes["plan_type"] != "free" {
		t.Fatal("token overrode explicit plan")
	}
	credentialPatchForTest(t, `{"plan_type":null}`).Apply(auth)
	if auth.Attributes["plan_type"] != "plus" {
		t.Fatal("clear did not fall back to ID token")
	}
	credentialPatchForTest(t, `{"id_token":null}`).Apply(auth)
	if _, ok := auth.Attributes["plan_type"]; ok {
		t.Fatal("cleared token left stale plan")
	}
	credentialPatchForTest(t, `{"plan_type":"pro","id_token":"`+token+`"}`).Apply(auth)
	if auth.Attributes["plan_type"] != "pro" {
		t.Fatal("explicit plan lost in combined patch")
	}
}

func TestCredentialPatchMatchesFileRouting(t *testing.T) {
	patch := credentialPatchForTest(t, `{"prefix":"/team/","weight":9,"plan_type":"pro","websockets":true,"http-to-websockets":true,"using-api":false,"headers":{"X-Test":"a"},"model-aliases":[{"name":"a","alias":"b"}],"excluded-models":["Model-A","model-a"],"custom":{"values":["original"]}}`)
	a := &coreauth.Auth{Provider: "codex"}
	patch.Apply(a)
	raw, errMarshal := json.Marshal(a.Metadata)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	metadata, excluded, err := DecodeOAuthFileMetadata(raw, true)
	b := &coreauth.Auth{Provider: a.Provider, Metadata: metadata}
	if err != nil {
		t.Fatal(err)
	}
	if errApply := ApplyOAuthFileMetadata(b, b.Metadata, false); errApply != nil {
		t.Fatal(errApply)
	}
	ApplyAuthExcludedModelsMeta(b, excluded, "")
	if !reflect.DeepEqual(a.Attributes, b.Attributes) || a.Prefix != b.Prefix || a.Prefix != "team" {
		t.Errorf("patch attributes %v, file attributes %v", a.Attributes, b.Attributes)
	}
	a.Metadata["custom"].(map[string]any)["values"].([]any)[0] = "mutated"
	patch.Apply(b)
	if b.Metadata["custom"].(map[string]any)["values"].([]any)[0] != "original" {
		t.Fatal("patch aliases a previous credential")
	}
}

func TestCredentialPatchValidationAndLegacyReads(t *testing.T) {
	for _, weight := range []string{"1.5", "1.00000000000000001", "1.0", "1e0", strconv.Itoa(config.MaxCredentialWeight + 1), `"7"`, "true", "[]", "{}"} {
		if _, _, err := DecodeOAuthFileMetadata([]byte(`{"weight":`+weight+`}`), true); err == nil {
			t.Fatalf("upload accepted invalid weight %s", weight)
		}
		if _, err := ParseCredentialFieldPatch(map[string]json.RawMessage{"note": json.RawMessage(`"ok"`), "weight": json.RawMessage(weight)}); err == nil {
			t.Fatalf("accepted invalid weight %s", weight)
		}
	}
	data := []byte(`{"weight":"7","model-aliases":[null,{"name":"a","alias":"b"}]}`)
	if _, _, err := DecodeOAuthFileMetadata(data, true); err == nil {
		t.Fatal("strict import accepted a legacy string weight")
	}
	legacy, _, err := DecodeOAuthFileMetadata(data, false)
	if err != nil {
		t.Fatal(err)
	}
	a := &coreauth.Auth{Metadata: legacy}
	if errApply := ApplyOAuthFileMetadata(a, legacy, false); errApply != nil || a.Attributes["weight"] != "7" || a.Attributes["model_aliases"] == "" {
		t.Fatalf("legacy read lost usable settings: %v", errApply)
	}
}

// Management and routing must agree even when legacy metadata and normalized
// attributes are both present and disagree.
func TestCredentialFieldsMatchRouting(t *testing.T) {
	if fields := ReadCredentialFields(nil); fields != (CredentialFields{}) {
		t.Fatalf("nil fields = %+v", fields)
	}
	a := &coreauth.Auth{
		Attributes: map[string]string{"weight": "0", "websockets": "false", "priority": "0", "note": " current "},
		Metadata:   map[string]any{"weight": "7", "priority": json.Number("4"), "websockets": true, "http-to-websockets": "false", "using-api": "true", "note": "old"},
	}
	f := ReadCredentialFields(a)
	if f.Priority == nil || *f.Priority != 0 || f.Weight == nil || *f.Weight != 0 || *f.Weight != coreauth.CandidateWeight(a) || f.Note != "current" {
		t.Fatal("lost explicit zero or attribute precedence")
	}
	if f.Websockets == nil || *f.Websockets || *f.Websockets != coreauth.AuthWebsocketsEnabled(a) ||
		f.HTTPToWebsockets == nil || *f.HTTPToWebsockets || f.UsingAPI == nil || !*f.UsingAPI {
		t.Fatal("lost explicit false or legacy flags")
	}
	a.Attributes = nil
	f = ReadCredentialFields(a)
	if f.Priority == nil || *f.Priority != 4 || f.Weight == nil || *f.Weight != 7 || f.Websockets == nil || !*f.Websockets || f.Note != "old" {
		t.Fatal("lost fallback to legacy metadata")
	}
	a.Attributes = map[string]string{"weight": "invalid"}
	if f = ReadCredentialFields(a); f.Weight != nil || coreauth.CandidateWeight(a) != 0 {
		t.Fatal("a malformed routing override must not expose a valid weight")
	}
	credentialPatchForTest(t, `{"weight":null,"http-to-websockets":null,"using_api":false}`).Apply(a)
	f = ReadCredentialFields(a)
	if f.Weight != nil || coreauth.CandidateWeight(a) != 1 || f.HTTPToWebsockets != nil || f.UsingAPI == nil || *f.UsingAPI {
		t.Fatal("cleared fields and explicit false were not distinguished")
	}
}

func TestCredentialPatchProviderSettingsMatchReload(t *testing.T) {
	for _, tc := range []struct{ provider, patch, clear string }{
		{"vertex", `{"openapi":false,"openapi-location":"us-central1","openapi-models":["first","other"]}`, `{"openapi":null,"openapi_location":null,"openapi_models":null}`},
		{"kimi", `{"domain":"kimi.ai","base-url":null}`, `{"domain":null,"base_url":"https://example.invalid"}`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			a := &coreauth.Auth{Provider: tc.provider, Metadata: map[string]any{}}
			if err := ApplyOAuthFileMetadata(a, a.Metadata, false); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{tc.patch, tc.clear} {
				credentialPatchForTest(t, body).Apply(a)
				b := &coreauth.Auth{Provider: a.Provider, Metadata: coreauth.CloneMetadata(a.Metadata)}
				if err := ApplyOAuthFileMetadata(b, b.Metadata, false); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(a.Attributes, b.Attributes) {
					t.Errorf("patch %s: attributes %v, reloaded %v", body, a.Attributes, b.Attributes)
				}
			}
		})
	}
}

func TestCredentialPatchPrefixMatchesReload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		plugin bool
		want   string
	}{
		{"single plugin", true, "team/project"},
		{"builtin", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			load := func(metadata map[string]any) *coreauth.Auth {
				a := &coreauth.Auth{Provider: "fixture", Metadata: metadata}
				if err := ApplyOAuthFileMetadata(a, metadata, tc.plugin); err != nil {
					t.Fatal(err)
				}
				return a
			}
			a := load(map[string]any{"prefix": "original"})
			// A metadata field cannot establish plugin ownership.
			credentialPatchForTest(t, `{"prefix":"/team/project/","plugin_owned":true}`).Apply(a)
			reloaded := load(coreauth.CloneMetadata(a.Metadata))
			if a.Prefix != tc.want || a.Prefix != reloaded.Prefix || coreauth.IsPluginVirtualAuth(a) {
				t.Fatalf("patched prefix=%q reloaded=%q virtual=%t, want %q and non-virtual", a.Prefix, reloaded.Prefix, coreauth.IsPluginVirtualAuth(a), tc.want)
			}
			credentialPatchForTest(t, `{"prefix":null}`).Apply(a)
			if a.Prefix != "" {
				t.Fatalf("cleared prefix = %q", a.Prefix)
			}
		})
	}
}
