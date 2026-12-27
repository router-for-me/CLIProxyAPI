package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newModelAliasesPatchTestHandler(t *testing.T) (*Handler, *coreauth.Manager, *coreauth.Auth) {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	record := &coreauth.Auth{
		ID:       "credential.json",
		FileName: "credential.json",
		Provider: "codex",
		Attributes: map[string]string{
			"auth_kind":     "oauth",
			"model_aliases": `[{"name":"stale-upstream","alias":"stale-public"}]`,
		},
		Metadata: map[string]any{
			"model-aliases": []any{map[string]any{"name": "legacy-upstream", "alias": "legacy-public"}},
		},
	}
	if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
		t.Fatal(errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager)
	return h, manager, record
}

func patchModelAliasesFields(h *Handler, fields string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"credential.json",`+fields+`}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PatchAuthFileFields(c)
	return rec
}

func TestPatchAuthFileFieldsModelAliasesRuntime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name   string
		fields string
		want   []config.OAuthModelAlias
	}{
		{
			name:   "canonical set",
			fields: `"model_aliases":[{"name":" demo-upstream ","alias":" demo-public ","fork":true}]`,
			want:   []config.OAuthModelAlias{{Name: "demo-upstream", Alias: "demo-public", Fork: true}},
		},
		{
			name:   "legacy alias key",
			fields: `"model-aliases":[{"name":"demo-upstream","alias":"demo-legacy"}]`,
			want:   []config.OAuthModelAlias{{Name: "demo-upstream", Alias: "demo-legacy"}},
		},
		{
			name:   "canonical wins over legacy",
			fields: `"model_aliases":[],"model-aliases":[{"name":"demo-upstream","alias":"demo-legacy"}]`,
			want:   nil,
		},
		{
			name:   "empty array clears",
			fields: `"model_aliases":[]`,
			want:   nil,
		},
		{
			name:   "null clears",
			fields: `"model_aliases":null`,
			want:   nil,
		},
		{
			name:   "sanitized empty clears",
			fields: `"model_aliases":[{"name":"same","alias":"same"}]`,
			want:   nil,
		},
		{
			name:   "models alias projection",
			fields: `"model_aliases":[],"models":[{"name":"vertex-upstream","alias":"vertex-public"}]`,
			want:   []config.OAuthModelAlias{{Name: "vertex-upstream", Alias: "vertex-public"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, manager, record := newModelAliasesPatchTestHandler(t)
			hookCalled := false
			check := func(auth *coreauth.Auth) {
				t.Helper()
				got := coreauth.OAuthModelAliasesFromAttributes(auth.Attributes)
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("OAuthModelAliasesFromAttributes() = %+v, want %+v", got, tc.want)
				}
				if len(tc.want) == 0 {
					if raw, exists := auth.Attributes["model_aliases"]; exists {
						t.Errorf("stale model_aliases attribute retained: %q", raw)
					}
				}
			}
			h.postAuthPersistHook = func(_ context.Context, auth *coreauth.Auth) error {
				hookCalled = true
				check(auth)
				return nil
			}

			rec := patchModelAliasesFields(h, tc.fields)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			updated, ok := manager.GetByID(record.ID)
			if !ok {
				t.Fatal("updated auth missing")
			}
			check(updated)
			if !hookCalled {
				t.Error("post-persist hook not called")
			}
			if _, exists := updated.Metadata["model-aliases"]; exists {
				t.Error("legacy model-aliases key retained in metadata")
			}
		})
	}
}

func TestPatchAuthFileFieldsModelAliasesRestoresPluginDefaultOnClear(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	record := &coreauth.Auth{
		ID:       "credential.json",
		FileName: "credential.json",
		Provider: "acme",
		Attributes: map[string]string{
			"auth_kind":            "oauth",
			"model_aliases":        `[{"name":"demo-upstream","alias":"file-override"}]`,
			"plugin_model_aliases": `[{"name":"demo-upstream","alias":"plugin-public"}]`,
		},
		Metadata: map[string]any{
			"model_aliases": []any{map[string]any{"name": "demo-upstream", "alias": "file-override"}},
		},
	}
	if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
		t.Fatal(errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager)
	want := []config.OAuthModelAlias{{Name: "demo-upstream", Alias: "plugin-public"}}
	hookCalled := false
	h.postAuthPersistHook = func(_ context.Context, auth *coreauth.Auth) error {
		hookCalled = true
		if got := coreauth.OAuthModelAliasesFromAttributes(auth.Attributes); !reflect.DeepEqual(got, want) {
			t.Errorf("hook OAuthModelAliasesFromAttributes() = %+v, want %+v", got, want)
		}
		return nil
	}

	rec := patchModelAliasesFields(h, `"model_aliases":[]`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !hookCalled {
		t.Fatal("post-persist hook not called")
	}
	updated, ok := manager.GetByID(record.ID)
	if !ok {
		t.Fatal("updated auth missing")
	}
	if got := coreauth.OAuthModelAliasesFromAttributes(updated.Attributes); !reflect.DeepEqual(got, want) {
		t.Fatalf("updated OAuthModelAliasesFromAttributes() = %+v, want %+v", got, want)
	}
}

func TestPatchAuthFileFieldsRejectsInvalidModelAliases(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, fields := range []string{
		`"model_aliases":123`,
		`"model_aliases":"bad"`,
		`"model_aliases":{}`,
		`"model_aliases":["bad"]`,
		`"model_aliases":[null]`,
		`"model_aliases":[{"name":"upstream","alias":"public","force-mapping":"true"}]`,
		`"model-aliases":[{"name":"valid","alias":"first"},{"name":"bad","alias":"second","fork":1}]`,
		`"model_aliases.0":"bad"`,
		`"model-aliases":123`,
	} {
		t.Run(fields, func(t *testing.T) {
			h, manager, record := newModelAliasesPatchTestHandler(t)
			before, _ := manager.GetByID(record.ID)
			beforeAttr := before.Attributes["model_aliases"]
			h.postAuthPersistHook = func(context.Context, *coreauth.Auth) error {
				t.Fatal("postAuthPersistHook must not run on invalid model_aliases")
				return nil
			}
			rec := patchModelAliasesFields(h, fields)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body = %s, want 400", rec.Code, rec.Body.String())
			}
			after, _ := manager.GetByID(record.ID)
			if after.Attributes["model_aliases"] != beforeAttr {
				t.Fatalf("model_aliases attribute mutated on error: got %q want %q", after.Attributes["model_aliases"], beforeAttr)
			}
		})
	}
}

func TestUploadAuthFileV8RejectsInvalidModelAliasesBeforeReplacement(t *testing.T) {
	dir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	router := newV8AndV0AuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager))
	const name = "aliases.json"
	const original = `{"type":"claude","model_aliases":[{"name":"upstream","alias":"public","force-mapping":true}]}`
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body      string
		multipart bool
	}{
		{`{"type":"claude","model_aliases":{"name":"upstream","alias":"public"}}`, false},
		{`{"type":"claude","model-aliases":[{"name":"upstream","alias":"public","force-mapping":"true"}]}`, true},
	} {
		rec := performUploadRequest(t, router, "/v8/management/credentials", tc.multipart, map[string]string{name: tc.body}, []string{name})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model_aliases") {
			t.Errorf("upload status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != original || len(manager.List()) != 0 {
			t.Fatalf("rejected upload changed file or runtime, read error = %v", err)
		}
	}
}
