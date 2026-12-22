package pluginhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostAuthCallbacksRedactPluginAPIKeyAccount(t *testing.T) {
	const secret = "sk-plugin-callback-secret"
	authDir := t.TempDir()
	pluginPath := filepath.Join(authDir, "acme-apikey.json")
	if errWrite := os.WriteFile(pluginPath, []byte(`{"type":"acme"}`), 0o600); errWrite != nil {
		t.Fatalf("WriteFile(plugin) error = %v", errWrite)
	}
	oauthPath := filepath.Join(authDir, "kimi-oauth.json")
	if errWrite := os.WriteFile(oauthPath, []byte(`{"type":"kimi","email":"u@example.com"}`), 0o600); errWrite != nil {
		t.Fatalf("WriteFile(oauth) error = %v", errWrite)
	}

	pluginAuth := &coreauth.Auth{
		ID:       "acme-apikey.json",
		Provider: "acme",
		FileName: "acme-apikey.json",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey,
			coreauth.AttributeAPIKey:   secret,
			coreauth.AttributePath:     pluginPath,
			coreauth.AttributeSource:   pluginPath,
		},
		Metadata: map[string]any{"type": "acme"},
	}
	pluginAuth.EnsureIndex()

	oauthAuth := &coreauth.Auth{
		ID:       "kimi-oauth.json",
		Provider: "kimi",
		FileName: "kimi-oauth.json",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind: coreauth.AuthKindOAuth,
			coreauth.AttributePath:     oauthPath,
			coreauth.AttributeSource:   oauthPath,
		},
		Metadata: map[string]any{"type": "kimi", "email": "u@example.com", "access_token": "tok"},
	}
	oauthAuth.EnsureIndex()

	host := New()
	host.runtimeConfig = &config.Config{AuthDir: authDir}
	host.SetAuthManager(coreauth.NewManager(nil, nil, nil))
	if _, errReg := host.currentAuthManager().Register(context.Background(), pluginAuth); errReg != nil {
		t.Fatalf("Register(plugin) error = %v", errReg)
	}
	if _, errReg := host.currentAuthManager().Register(context.Background(), oauthAuth); errReg != nil {
		t.Fatalf("Register(oauth) error = %v", errReg)
	}

	rawList, errList := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthList, nil)
	if errList != nil {
		t.Fatalf("host.auth.list error = %v", errList)
	}
	if strings.Contains(string(rawList), secret) {
		t.Fatalf("host.auth.list leaked plaintext plugin API key: %s", string(rawList))
	}
	listResp, errDecodeList := decodeRPCEnvelope[rpcHostAuthListResponse](rawList)
	if errDecodeList != nil {
		t.Fatalf("decode list response: %v", errDecodeList)
	}
	var sawPlugin, sawOAuth bool
	for _, entry := range listResp.Files {
		switch entry.ID {
		case "acme-apikey.json":
			sawPlugin = true
			if entry.AccountType != "api_key" || entry.Account != "" {
				t.Errorf("plugin list entry = (type=%q account=%q), want (api_key, empty)", entry.AccountType, entry.Account)
			}
		case "kimi-oauth.json":
			sawOAuth = true
			if entry.AccountType != "oauth" || entry.Account != "u@example.com" {
				t.Errorf("oauth list entry = (type=%q account=%q), want (oauth, u@example.com)", entry.AccountType, entry.Account)
			}
		}
	}
	if !sawPlugin || !sawOAuth {
		t.Fatalf("missing list entries: sawPlugin=%t sawOAuth=%t", sawPlugin, sawOAuth)
	}

	reqBytes, errMarshal := json.Marshal(rpcHostAuthGetRequest{AuthIndex: pluginAuth.Index})
	if errMarshal != nil {
		t.Fatalf("marshal runtime request: %v", errMarshal)
	}
	rawRuntime, errRuntime := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthGetRuntime, reqBytes)
	if errRuntime != nil {
		t.Fatalf("host.auth.get_runtime error = %v", errRuntime)
	}
	if strings.Contains(string(rawRuntime), secret) {
		t.Fatalf("host.auth.get_runtime leaked plaintext plugin API key: %s", string(rawRuntime))
	}
	runtimeResp, errDecodeRuntime := decodeRPCEnvelope[pluginapi.HostAuthGetRuntimeResponse](rawRuntime)
	if errDecodeRuntime != nil {
		t.Fatalf("decode runtime response: %v", errDecodeRuntime)
	}
	if runtimeResp.Auth.AccountType != "api_key" || runtimeResp.Auth.Account != "" {
		t.Fatalf("runtime entry = (type=%q account=%q), want (api_key, empty)", runtimeResp.Auth.AccountType, runtimeResp.Auth.Account)
	}
}

func TestAuthDataToAuthPreservesStorageJSONAuthKindAndPluginOverride(t *testing.T) {
	fromStorageOnly := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "acme",
		ID:          "acme-storage.json",
		StorageJSON: []byte(`{"type":"acme","auth_kind":"apikey","access_token":"static"}`),
		Metadata:    map[string]any{"access_token": "static"},
	}, "/auths/acme-storage.json", "acme-storage.json", "/auths")
	if fromStorageOnly == nil {
		t.Fatal("pluginAuthDataToCoreAuth() = nil")
	}
	if fromStorageOnly.AuthKind() != coreauth.AuthKindAPIKey || !coreauth.IsExplicitAPIKeyAuth(fromStorageOnly) || coreauth.ResolveFileAuthKind(fromStorageOnly) != coreauth.AuthKindAPIKey {
		t.Fatalf("StorageJSON auth_kind=apikey not preserved: kind=%q explicit=%t resolved=%q", fromStorageOnly.AuthKind(), coreauth.IsExplicitAPIKeyAuth(fromStorageOnly), coreauth.ResolveFileAuthKind(fromStorageOnly))
	}

	metaOverride := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "acme",
		ID:          "acme-meta-override.json",
		StorageJSON: []byte(`{"type":"acme","auth_kind":"apikey"}`),
		Metadata:    map[string]any{"auth_kind": "oauth", "access_token": "tok"},
	}, "/auths/acme-meta-override.json", "acme-meta-override.json", "/auths")
	if metaOverride == nil || metaOverride.AuthKind() != coreauth.AuthKindOAuth || coreauth.ResolveFileAuthKind(metaOverride) != coreauth.AuthKindOAuth {
		t.Fatalf("Metadata auth_kind=oauth did not override StorageJSON: kind=%q resolved=%q", metaOverride.AuthKind(), coreauth.ResolveFileAuthKind(metaOverride))
	}

	attrOverride := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "acme",
		ID:          "acme-attr-override.json",
		StorageJSON: []byte(`{"type":"acme","auth_kind":"apikey"}`),
		Attributes:  map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
		Metadata:    map[string]any{"access_token": "tok"},
	}, "/auths/acme-attr-override.json", "acme-attr-override.json", "/auths")
	if attrOverride == nil || attrOverride.AuthKind() != coreauth.AuthKindOAuth || coreauth.ResolveFileAuthKind(attrOverride) != coreauth.AuthKindOAuth {
		t.Fatalf("Attributes auth_kind=oauth did not override StorageJSON: kind=%q resolved=%q", attrOverride.AuthKind(), coreauth.ResolveFileAuthKind(attrOverride))
	}

	codexSIWC := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "codex",
		ID:          "codex-siwc.json",
		StorageJSON: []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true}`),
		Metadata:    map[string]any{"access_token": "tok"},
	}, "/auths/codex-siwc.json", "codex-siwc.json", "/auths")
	if codexSIWC == nil || !coreauth.IsCodexUseSIWC(codexSIWC) || codexSIWC.AuthKind() != coreauth.AuthKindOAuth || coreauth.ResolveFileAuthKind(codexSIWC) != coreauth.AuthKindOAuth {
		t.Fatalf("Codex StorageJSON use_siwc=true did not override auth_kind=apikey: siwc=%t kind=%q resolved=%q", coreauth.IsCodexUseSIWC(codexSIWC), codexSIWC.AuthKind(), coreauth.ResolveFileAuthKind(codexSIWC))
	}

	codexNumericOne := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "codex",
		ID:          "codex-siwc-num1.json",
		StorageJSON: []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":1}`),
		Metadata:    map[string]any{"access_token": "tok"},
	}, "/auths/codex-siwc-num1.json", "codex-siwc-num1.json", "/auths")
	if codexNumericOne == nil || !coreauth.IsCodexUseSIWC(codexNumericOne) || codexNumericOne.AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("Codex StorageJSON use_siwc=1 did not override auth_kind=apikey: siwc=%t kind=%q", coreauth.IsCodexUseSIWC(codexNumericOne), codexNumericOne.AuthKind())
	}

	codexNumericZero := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "codex",
		ID:          "codex-siwc-num0.json",
		StorageJSON: []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":0}`),
		Metadata:    map[string]any{"access_token": "tok"},
	}, "/auths/codex-siwc-num0.json", "codex-siwc-num0.json", "/auths")
	if codexNumericZero == nil || coreauth.IsCodexUseSIWC(codexNumericZero) || codexNumericZero.AuthKind() != coreauth.AuthKindAPIKey {
		t.Fatalf("Codex StorageJSON use_siwc=0 misclassified: siwc=%t kind=%q", coreauth.IsCodexUseSIWC(codexNumericZero), codexNumericZero.AuthKind())
	}
}

func TestPluginStorageAuthKindConcurrentWithSetMetadataNoRace(t *testing.T) {
	auth := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		Provider:    "acme",
		ID:          "acme-setup.json",
		StorageJSON: []byte(`{"type":"acme","auth_kind":"setup_token"}`),
		Attributes:  map[string]string{coreauth.AttributeAuthKind: "setup_token"},
		Metadata:    map[string]any{"type": "acme", "auth_kind": "setup_token"},
	}, "/auths/acme-setup.json", "acme-setup.json", "/auths")
	if auth == nil {
		t.Fatal("pluginAuthDataToCoreAuth() = nil")
	}
	cloned := auth.Clone()
	setter, ok := cloned.Storage.(interface{ SetMetadata(map[string]any) })
	if !ok {
		t.Fatalf("Storage %T does not implement SetMetadata", cloned.Storage)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			_ = auth.AuthKind()
			_ = coreauth.IsExplicitAPIKeyAuth(auth)
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			setter.SetMetadata(map[string]any{"type": "acme", "auth_kind": "setup_token", "updated": "yes"})
		}
	}()
	wg.Wait()
}

func TestBuildAuthsFromFileDataMultiAuthInheritsRawFileAuthKind(t *testing.T) {
	authDir := t.TempDir()
	host := New()
	host.runtimeConfig = &config.Config{AuthDir: authDir}
	path := filepath.Join(authDir, "acme-multi.json")
	raw := []byte(`{"type":"acme","auth_kind":"apikey"}`)
	meta := map[string]any{"type": "acme", "auth_kind": "apikey"}
	parsed := []*coreauth.Auth{
		{ID: "acme.json#a", Provider: "acme", Metadata: map[string]any{"type": "acme", "access_token": "tok-a"}},
		{ID: "acme.json#b", Provider: "acme", Metadata: map[string]any{"type": "acme", "access_token": "tok-b"}},
	}
	out, errFinalize := host.finalizePluginParsedAuths(parsed, meta, path, "acme-multi.json", "acme-multi.json", raw, false, false, host.clockNow())
	if errFinalize != nil || len(out) != 2 {
		t.Fatalf("finalizePluginParsedAuths() count=%d err=%v", len(out), errFinalize)
	}
	for i, auth := range out {
		if auth.AuthKind() != coreauth.AuthKindAPIKey || auth.Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindAPIKey {
			t.Fatalf("out[%d] = (kind=%q attr=%q), want (apikey, apikey)", i, auth.AuthKind(), auth.Attributes[coreauth.AttributeAuthKind])
		}
	}

	// Native buildAuthsFromFileData must also stamp canonical Attributes[auth_kind].
	nativePath := filepath.Join(authDir, "kimi-static.json")
	nativeOut, errNative := host.buildAuthsFromFileData(context.Background(), nativePath, []byte(`{"type":"kimi","auth_kind":"apikey","access_token":"tok"}`))
	if errNative != nil || len(nativeOut) != 1 {
		t.Fatalf("buildAuthsFromFileData(native) count=%d err=%v", len(nativeOut), errNative)
	}
	if nativeOut[0].AuthKind() != coreauth.AuthKindAPIKey || nativeOut[0].Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindAPIKey {
		t.Fatalf("nativeOut[0] = (kind=%q attr=%q), want (apikey, apikey)", nativeOut[0].AuthKind(), nativeOut[0].Attributes[coreauth.AttributeAuthKind])
	}
}

func TestPluginTokenStorageSetMetadataClearsAuthKindFromRawJSON(t *testing.T) {
	rawStorage := []byte(`{"type":"acme","auth_kind":"apikey","access_token":"tok-1"}`)
	dir := t.TempDir()
	path := filepath.Join(dir, "acme-clear.json")
	auth := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		ID:          "acme-clear.json",
		Provider:    "acme",
		StorageJSON: rawStorage,
		Metadata: map[string]any{
			"type":         "acme",
			"access_token": "tok-1",
		},
	}, "acme", path, "acme-clear.json")
	if auth == nil {
		t.Fatal("pluginAuthDataToCoreAuth() returned nil")
	}
	if auth.AuthKind() != coreauth.AuthKindAPIKey {
		t.Fatalf("initial AuthKind() = %q, want apikey", auth.AuthKind())
	}

	patch, errPatch := sdkauth.ParseCredentialFieldPatch(map[string]json.RawMessage{
		"auth_kind": json.RawMessage("null"),
	})
	if errPatch != nil {
		t.Fatalf("ParseCredentialFieldPatch(auth_kind=null): %v", errPatch)
	}
	patch.Apply(auth)
	if auth.AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("post-patch AuthKind() = %q, want oauth", auth.AuthKind())
	}

	if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
		setter.SetMetadata(auth.Metadata)
	}
	if errSave := auth.Storage.SaveTokenToFile(path); errSave != nil {
		t.Fatalf("SaveTokenToFile(): %v", errSave)
	}
	savedBytes, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("ReadFile(): %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(savedBytes, &saved); errUnmarshal != nil {
		t.Fatalf("Unmarshal(saved): %v", errUnmarshal)
	}
	if _, exists := saved["auth_kind"]; exists {
		t.Fatalf("saved plugin JSON still contains stale auth_kind after PATCH null: %s", string(savedBytes))
	}

	// Reloading saved JSON must not resurrect auth_kind=apikey.
	reloaded := pluginAuthDataToCoreAuth(pluginapi.AuthData{
		ID:          "acme-clear.json",
		Provider:    "acme",
		StorageJSON: savedBytes,
		Metadata:    saved,
	}, "acme", path, "acme-clear.json")
	if reloaded == nil {
		t.Fatal("reload pluginAuthDataToCoreAuth() returned nil")
	}
	if reloaded.AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("reloaded AuthKind() = %q, want oauth", reloaded.AuthKind())
	}
}
