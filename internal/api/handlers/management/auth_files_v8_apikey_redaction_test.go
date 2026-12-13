package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type pluginAPIKeyRedactionParser struct {
	secret string
}

func (p pluginAPIKeyRedactionParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return &coreauth.Auth{
		ID:       req.FileName,
		FileName: req.FileName,
		Provider: "acme",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: p.secret,
		},
		Metadata: map[string]any{
			"type": "acme",
		},
	}, true, nil
}

func TestV8CredentialsListRedactsPluginAPIKeyAccount(t *testing.T) {
	const secret = "sk-plugin-super-secret-value"
	authDir := t.TempDir()
	pluginFile := filepath.Join(authDir, "acme-apikey.json")
	raw := []byte(`{"type":"acme"}`)
	if errWrite := os.WriteFile(pluginFile, raw, 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	auths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
		Config:           &config.Config{AuthDir: authDir},
		AuthDir:          authDir,
		Now:              time.Now().UTC(),
		PluginAuthParser: pluginAPIKeyRedactionParser{secret: secret},
	}, pluginFile, raw)
	if errSynth != nil || len(auths) != 1 {
		t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
	}

	oauthFile := filepath.Join(authDir, "kimi-oauth.json")
	if errWrite := os.WriteFile(oauthFile, []byte(`{"type":"kimi","email":"user@example.com"}`), 0o600); errWrite != nil {
		t.Fatalf("WriteFile(oauth) error = %v", errWrite)
	}
	oauthAuth := &coreauth.Auth{
		ID:       "kimi-oauth.json",
		FileName: "kimi-oauth.json",
		Provider: "kimi",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind: coreauth.AuthKindOAuth,
			coreauth.AttributePath:     oauthFile,
			coreauth.AttributeSource:   oauthFile,
		},
		Metadata: map[string]any{
			"type":         "kimi",
			"email":        "user@example.com",
			"access_token": "oauth-access-token",
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	if _, errReg := manager.Register(context.Background(), auths[0]); errReg != nil {
		t.Fatalf("Register(plugin) error = %v", errReg)
	}
	if _, errReg := manager.Register(context.Background(), oauthAuth); errReg != nil {
		t.Fatalf("Register(oauth) error = %v", errReg)
	}

	h := NewHandler(&config.Config{AuthDir: authDir}, "", manager)
	router := newV8AndV0AuthRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v8/management/credentials status = %d body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("GET /v8/management/credentials leaked plaintext plugin API key in response: %s", rec.Body.String())
	}

	var pluginSeen, oauthSeen bool
	for _, item := range ojson.GetBytes(rec.Body.Bytes(), "files").Array() {
		switch item.Get("id").String() {
		case "acme-apikey.json":
			pluginSeen = true
			if got := item.Get("account_type").String(); got != "api_key" {
				t.Errorf("plugin account_type = %q, want api_key", got)
			}
			if item.Get("account").Exists() {
				t.Errorf("plugin credential unexpectedly exposed account field: %q", item.Get("account").String())
			}
		case "kimi-oauth.json":
			oauthSeen = true
			if got := item.Get("account_type").String(); got != "oauth" {
				t.Errorf("oauth account_type = %q, want oauth", got)
			}
			if got := item.Get("account").String(); got != "user@example.com" {
				t.Errorf("oauth account = %q, want user@example.com", got)
			}
		}
	}
	if !pluginSeen || !oauthSeen {
		t.Fatalf("missing entries: pluginSeen=%t oauthSeen=%t", pluginSeen, oauthSeen)
	}

	// Deprecated v0 auth-files route must also not start leaking newly classified plugin API keys.
	v0Rec := httptest.NewRecorder()
	router.ServeHTTP(v0Rec, httptest.NewRequest(http.MethodGet, "/v0/management/auth-files", nil))
	if v0Rec.Code != http.StatusOK {
		t.Fatalf("GET /v0/management/auth-files status = %d", v0Rec.Code)
	}
	if strings.Contains(v0Rec.Body.String(), secret) {
		t.Fatalf("GET /v0/management/auth-files leaked plaintext plugin API key: %s", v0Rec.Body.String())
	}

	// /observability/usage/api-keys must exclude file-backed plugin API keys while keeping config API keys.
	configAuth := &coreauth.Auth{
		ID:       "codex-config-key",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:      coreauth.AuthKindAPIKey,
			coreauth.AttributeAPIKey:        "sk-config-visible",
			coreauth.AttributeSource:        "config:codex",
			coreauth.AttributeSourceBackend: coreauth.AuthSourceConfig,
			"base_url":                      "https://codex.example.com",
		},
	}
	if _, errReg := manager.Register(context.Background(), configAuth); errReg != nil {
		t.Fatalf("Register(config) error = %v", errReg)
	}
	const runtimeOnlySecret = "sk-plugin-runtime-only-secret"
	runtimeOnlyPlugin := &coreauth.Auth{
		ID:       "acme-runtime-only.json",
		FileName: "acme-runtime-only.json",
		Provider: "acme",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:      coreauth.AuthKindAPIKey,
			coreauth.AttributeAPIKey:        runtimeOnlySecret,
			coreauth.AttributePath:          filepath.Join(authDir, "acme-runtime-only.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "acme-runtime-only.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
			"runtime_only":                  "true",
		},
		Metadata: map[string]any{"type": "acme"},
	}
	if _, errReg := manager.Register(context.Background(), runtimeOnlyPlugin); errReg != nil {
		t.Fatalf("Register(runtimeOnlyPlugin) error = %v", errReg)
	}
	router.GET("/v8/management/observability/usage/api-keys", h.GetAPIKeyUsage)
	usageRec := httptest.NewRecorder()
	router.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/api-keys", nil))
	if usageRec.Code != http.StatusOK {
		t.Fatalf("GET /observability/usage/api-keys status = %d", usageRec.Code)
	}
	if strings.Contains(usageRec.Body.String(), secret) || strings.Contains(usageRec.Body.String(), runtimeOnlySecret) {
		t.Fatalf("GET /observability/usage/api-keys leaked file-backed plugin API key: %s", usageRec.Body.String())
	}
	if !strings.Contains(usageRec.Body.String(), "https://codex.example.com|sk-config-visible") {
		t.Fatalf("GET /observability/usage/api-keys lost config API key entry: %s", usageRec.Body.String())
	}
}
