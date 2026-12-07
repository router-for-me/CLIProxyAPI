package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestV1AlphaExportRequiresIndependentBearer(t *testing.T) {
	auth := &coreauth.Auth{Provider: "antigravity", Metadata: map[string]any{
		"access_token": "ordinary-bearer", "expired": time.Now().Add(time.Hour).Format(time.RFC3339),
		"scope": antigravity.AICodeScope + " https://www.googleapis.com/auth/cloud-platform", "aicode_scope_granted": true,
	}}
	if !auth.HasValidAccessToken(time.Now()) {
		t.Fatal("fixture must have a valid ordinary access token")
	}
	if models, err := fetchModels(t.Context(), auth, &config.Config{}, config.AntigravityAICodeEndpointModeV1Alpha); models != nil || err == nil || !strings.Contains(err.Error(), "separately verified single-scope") {
		t.Fatalf("expected a closed v1alpha export, got models=%v error=%v", models, err)
	}
}

func TestLoadCredentialRejectsTraversalSymlinksAndOversizedFiles(t *testing.T) {
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	if err := os.WriteFile(path, []byte(`{"type":"antigravity","access_token":"fixture","base_url":"https://untrusted.invalid","proxy_url":"https://untrusted.invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := loadCredential(dir, "account.json")
	if err != nil || auth.ProxyURL != "" || coreauth.AntigravityAdminModelBaseURL(auth) != "" {
		t.Fatalf("credential loaded with an untrusted route, or failed: %v", err)
	}
	if errLink := os.Symlink(path, filepath.Join(dir, "alias.json")); errLink == nil {
		if _, errLoad := loadCredential(dir, "alias.json"); errLoad == nil {
			t.Fatal("accepted symbolic link")
		}
	}
	if errTruncate := os.Truncate(path, maxAuthFileBytes+1); errTruncate != nil {
		t.Fatal(errTruncate)
	}
	for _, name := range []string{"../account.json", "account.json", "other/model.json", "account.txt"} {
		if _, errLoad := loadCredential(dir, name); errLoad == nil {
			t.Fatalf("accepted credential %q", name)
		}
	}
}

type exportTestTransport func(*http.Request) (*http.Response, error)

func (f exportTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestModelEntriesUseAuthorizedDescriptorsAndExclusions(t *testing.T) {
	dir := t.TempDir()
	const name = "antigravity-legacy@example.test.json"
	credential := `{"type":"antigravity","access_token":"fixture-bearer","expired":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","base_url":"https://untrusted.invalid","excluded_models":["EXCLUD*"]}`
	if errWrite := os.WriteFile(filepath.Join(dir, name), []byte(credential), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	configPath := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("{}"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	calls := 0
	http.DefaultTransport = exportTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodPost || req.URL.String() != sdkauth.AntigravityModelBaseURLDaily+sdkauth.AntigravityModelsPath || req.Header.Get("Authorization") != "Bearer fixture-bearer" {
			t.Errorf("unexpected export request: %s %s", req.Method, req.URL)
		}
		const body = `{"models":{"new-model":{"enabled":true,"display_name":"New Model","max_tokens":4000},"hidden":{"is_internal":true},"disabled":{"disabled":true},"not-enabled":{"enabled":false},"excluded":{}},"webSearchModelIds":["capability-only"]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	output := filepath.Join(dir, "models.json")
	if errRun := run(configPath, dir, name, config.AntigravityAICodeEndpointModeV1Internal, output, false); errRun != nil {
		t.Fatal(errRun)
	}
	raw, errRead := os.ReadFile(output)
	if errRead != nil {
		t.Fatal(errRead)
	}
	models := ojson.ParseBytes(raw).Get("models").Array()
	if calls != 1 || len(models) != 1 || models[0].Get("id").Str != "new-model" || models[0].Get("display_name").Str != "New Model" || models[0].Get("context_length").Int() != 4000 {
		t.Fatalf("calls=%d, unexpected export: %s", calls, raw)
	}
}
