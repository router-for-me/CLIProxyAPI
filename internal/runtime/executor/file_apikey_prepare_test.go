package executor

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestMetaExecutorDoesNotPrepareOrRefreshExplicitFileAPIKey(t *testing.T) {
	var mintCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_key":"LLM|unexpected-minted"}`))
	}))
	defer server.Close()
	t.Setenv("META_MINT_URL", server.URL)

	exec := NewMetaExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "meta-file-apikey.json",
		Provider: "meta",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributePath:          "/auths/meta-file-apikey.json",
			cliproxyauth.AttributeSource:        "/auths/meta-file-apikey.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "meta",
			"auth_kind":    "apikey",
			"dca_token":    "dca:stray-oauth-token",
			"access_token": "dca:stray-oauth-token",
		},
	}

	if exec.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = true for explicit file apikey Meta credential, want false")
	}
	if _, errEnsure := exec.ensureAuth(context.Background(), auth); errEnsure == nil {
		t.Fatal("ensureAuth() succeeded for Meta apikey credential without static key, want 401 error")
	}
	if _, errRefresh := exec.Refresh(context.Background(), auth); errRefresh == nil {
		t.Fatal("Refresh() succeeded for Meta apikey credential, want error")
	}
	if got := mintCalls.Load(); got != 0 {
		t.Fatalf("Meta file apikey credential triggered %d upstream DCA mint calls, want 0", got)
	}
}

func TestAntigravityExecutorDoesNotRefreshExplicitFileAPIKey(t *testing.T) {
	exec := NewAntigravityExecutor(&config.Config{})
	staticAuth := &cliproxyauth.Auth{
		ID:       "ag-static.json",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributePath:          "/auths/ag-static.json",
			cliproxyauth.AttributeSource:        "/auths/ag-static.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":          "antigravity",
			"auth_kind":     "apikey",
			"access_token":  "static-ag-token",
			"refresh_token": "stray-refresh-token",
		},
	}
	if antigravityNeedsAccessTokenRefresh(staticAuth, exec.cfg) {
		t.Fatal("antigravityNeedsAccessTokenRefresh() = true for file apikey credential, want false")
	}
	tok, updated, refreshed, errTok := exec.ensureAccessTokenWithOptions(context.Background(), staticAuth, false)
	if errTok != nil || tok != "static-ag-token" || updated != nil || refreshed {
		t.Fatalf("ensureAccessTokenWithOptions(static) = (%q, %v, %t, %v), want (static-ag-token, nil, false, nil)", tok, updated, refreshed, errTok)
	}

	emptyKeyAuth := staticAuth.Clone()
	delete(emptyKeyAuth.Metadata, "access_token")
	if _, _, _, errMissing := exec.ensureAccessTokenWithOptions(context.Background(), emptyKeyAuth, false); errMissing == nil {
		t.Fatal("ensureAccessTokenWithOptions(missing key) = nil, want unauthorized error without refresh")
	}

	// 401 refresh retry and AICode exchange must also refuse API-key credentials even with a stray refresh_token.
	if exec.shouldAttemptAntigravity401RefreshRetry(context.Background(), staticAuth, "application/json", []byte(`{"error":{"code":401}}`), false) {
		t.Fatal("shouldAttemptAntigravity401RefreshRetry() = true for file apikey credential, want false")
	}
	if _, _, err401 := exec.forceRefreshAntigravityTokenOn401(context.Background(), staticAuth, false, "static-ag-token"); err401 == nil {
		t.Fatal("forceRefreshAntigravityTokenOn401() succeeded for file apikey credential, want error")
	}
	if _, errAI := exec.ensureAICodeAccessTokenWithRejectedAndFlags(context.Background(), staticAuth, "", nil); errAI == nil {
		t.Fatal("ensureAICodeAccessTokenWithRejectedAndFlags() succeeded for file apikey credential, want error")
	}
}

func TestCodexFileAPIKeyDoesNotInheritUnrelatedConfigBySharedBaseURL(t *testing.T) {
	disableMode := config.DisableImageGenerationAll
	cfg := &config.Config{
		CodexKey: []config.CodexKey{{
			APIKey:                 "sk-config-codex",
			BaseURL:                "https://codex.shared.example/v1",
			DisableImageGeneration: &disableMode,
			Models:                 []config.CodexModel{{Name: "gpt-5", IsCompat: true}},
		}},
	}
	fileAuth := &cliproxyauth.Auth{
		ID:       "codex-file.json",
		FileName: "codex-file.json",
		Provider: "codex",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributePath:          "/auths/codex-file.json",
			cliproxyauth.AttributeSource:        "/auths/codex-file.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
			"base_url":                          "https://codex.shared.example/v1",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"auth_kind":    "apikey",
			"access_token": "file-codex-token",
		},
	}
	if entry := resolveCodexKeyConfig(cfg, fileAuth); entry != nil {
		t.Fatalf("resolveCodexKeyConfig(file auth with shared base_url) = %+v, want nil", entry)
	}
	if mode, ok := helps.ResolveCodexCredentialDisableImageGenerationMode(cfg, fileAuth); ok || mode != config.DisableImageGenerationOff {
		t.Fatalf("ResolveCodexCredentialDisableImageGenerationMode(file auth) = (%v, %t), want (off, false)", mode, ok)
	}
}

func TestCodexRefreshDoesNotOverwriteDiskFileSwitchedToAPIKey(t *testing.T) {
	// Unit-check CredentialRefreshPatch directly first.
	patch := codexauth.NewCredentialRefreshPatch(
		map[string]any{"access_token": "static-token", "refresh_token": "rt-old"},
		map[string]any{"access_token": "rotated-oauth-token", "refresh_token": "rt-new"},
		true,
		false,
	)
	apiKeyDisk := map[string]any{
		"type":          "codex",
		"auth_kind":     "apikey",
		"access_token":  "static-token",
		"refresh_token": "rt-old",
	}
	if patch.CanApplyTo(apiKeyDisk) {
		t.Fatal("CredentialRefreshPatch.CanApplyTo(apikey disk) = true, want false")
	}
	applied := patch.Apply(apiKeyDisk)
	if got, _ := applied["access_token"].(string); got != "static-token" {
		t.Fatalf("CredentialRefreshPatch.Apply(apikey disk) overwrote access_token to %q, want static-token", got)
	}
	siwcDisk := map[string]any{
		"type":          "codex",
		"auth_kind":     "apikey",
		"use_siwc":      true,
		"access_token":  "static-token",
		"refresh_token": "rt-old",
	}
	if !patch.CanApplyTo(siwcDisk) {
		t.Fatal("CredentialRefreshPatch.CanApplyTo(codex use_siwc=true) = false, want true")
	}
	for _, rawSIWC := range []any{"1", "t", "TRUE", float64(1), 1, json.Number("1")} {
		diskVariant := map[string]any{
			"type":          "codex",
			"auth_kind":     "apikey",
			"use_siwc":      rawSIWC,
			"access_token":  "static-token",
			"refresh_token": "rt-old",
		}
		if !patch.CanApplyTo(diskVariant) {
			t.Fatalf("CredentialRefreshPatch.CanApplyTo(codex use_siwc=%#v) = false, want true", rawSIWC)
		}
	}

	// End-to-end real-file concurrent switch during CodexExecutor.Refresh.
	started := make(chan struct{})
	release := make(chan struct{})
	idToken := makeTestCodexRefreshJWT("plus", "acc-switch-disk")

	mockAuthServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id_token":      idToken,
			"access_token":  "stale-rotated-oauth-token",
			"refresh_token": "stale-rotated-rt",
			"expires_in":    3600,
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer mockAuthServer.Close()

	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "proxy only supports CONNECT", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		clientConn, clientBuf, errHijack := hj.Hijack()
		if errHijack != nil {
			return
		}
		destConn, errDial := net.Dial("tcp", mockAuthServer.Listener.Addr().String())
		if errDial != nil {
			_ = clientConn.Close()
			return
		}
		if _, errWrite := clientConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); errWrite != nil {
			_ = destConn.Close()
			_ = clientConn.Close()
			return
		}
		var clientReader io.Reader = clientConn
		if clientBuf != nil && clientBuf.Reader != nil {
			clientReader = clientBuf.Reader
		}
		go func() {
			defer func() { _ = destConn.Close() }()
			defer func() { _ = clientConn.Close() }()
			_, _ = io.Copy(destConn, clientReader)
		}()
		go func() {
			defer func() { _ = destConn.Close() }()
			defer func() { _ = clientConn.Close() }()
			_, _ = io.Copy(clientConn, destConn)
		}()
	}))
	defer mockProxy.Close()

	origTransport := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	defer func() { http.DefaultTransport = origTransport }()

	authDir := t.TempDir()
	credPath := filepath.Join(authDir, "codex-switch.json")
	initialFile := map[string]any{
		"type":          "codex",
		"access_token":  "static-token-unchanged",
		"refresh_token": "rt-unchanged",
		"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
	}
	rawInitial, errMarshal := json.Marshal(initialFile)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	if errWrite := os.WriteFile(credPath, rawInitial, 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	cfg := &config.Config{AuthDir: authDir}
	exec := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "codex-switch.json",
		FileName: "codex-switch.json",
		Provider: "codex",
		ProxyURL: mockProxy.URL,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
			cliproxyauth.AttributePath:     credPath,
			cliproxyauth.AttributeSource:   credPath,
		},
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "static-token-unchanged",
			"refresh_token": "rt-unchanged",
			"expired":       initialFile["expired"],
		},
	}

	done := make(chan error, 1)
	go func() {
		_, errRef := exec.Refresh(context.Background(), auth)
		done <- errRef
	}()

	<-started

	// Externally switch the credential file on disk to auth_kind=apikey (same tokens).
	switchedFile := map[string]any{
		"type":          "codex",
		"auth_kind":     "apikey",
		"access_token":  "static-token-unchanged",
		"refresh_token": "rt-unchanged",
		"expired":       initialFile["expired"],
	}
	rawSwitched, _ := json.Marshal(switchedFile)
	if errWrite := os.WriteFile(credPath, rawSwitched, 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile(switched) error = %v", errWrite)
	}

	close(release)
	<-done

	finalBytes, errRead := os.ReadFile(credPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile(final) error = %v", errRead)
	}
	var finalJSON map[string]any
	if errUnmarshal := json.Unmarshal(finalBytes, &finalJSON); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(final) error = %v", errUnmarshal)
	}
	if got, _ := finalJSON["auth_kind"].(string); got != "apikey" {
		t.Fatalf("disk auth_kind = %q, want apikey", got)
	}
	if got, _ := finalJSON["access_token"].(string); got != "static-token-unchanged" {
		t.Fatalf("disk access_token overwritten to %q, want static-token-unchanged", got)
	}
}

func TestAntigravityExecutorAcceptsNativeMetadataAPIKey(t *testing.T) {
	agExec := NewAntigravityExecutor(&config.Config{})
	metaAPIKeyAG := &cliproxyauth.Auth{
		ID:       "ag-native-apikey.json",
		FileName: "ag-native-apikey.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":      "antigravity",
			"auth_kind": "apikey",
			"api_key":   "sk-ag-meta-apikey-9043",
		},
	}
	gotMetaToken, _, errMetaToken := agExec.ensureAccessToken(context.Background(), metaAPIKeyAG)
	if errMetaToken != nil {
		t.Fatalf("ensureAccessToken(antigravity native Metadata[api_key]) error = %v", errMetaToken)
	}
	if gotMetaToken != "sk-ag-meta-apikey-9043" {
		t.Fatalf("ensureAccessToken(antigravity native Metadata[api_key]) = %q, want sk-ag-meta-apikey-9043", gotMetaToken)
	}
}

func TestCodexRefreshAllowsPluginExplicitOAuthOverrideOverDiskAPIKeyMetadata(t *testing.T) {
	raw := []byte(`{"type":"codex","auth_kind":"apikey","access_token":"old-tok","refresh_token":"old-rt","account_id":"acct-1"}`)
	var diskMap map[string]any
	if errUnmarshal := json.Unmarshal(raw, &diskMap); errUnmarshal != nil {
		t.Fatalf("Unmarshal(): %v", errUnmarshal)
	}
	patch := codexauth.NewCredentialRefreshPatchWithDiskBaseline(
		map[string]any{"access_token": "old-tok", "refresh_token": "old-rt"},
		diskMap,
		map[string]any{"access_token": "new-tok", "refresh_token": "new-rt"},
		true,
		false,
	)
	if patch.CanApplyTo(diskMap) {
		t.Fatal("default patch.CanApplyTo(disk with auth_kind=apikey) = true, want false")
	}
	patch.SetAllowDiskAPIKeyMetadata(true)
	if !patch.CanApplyTo(diskMap) {
		t.Fatal("plugin-override patch.CanApplyTo(disk with auth_kind=apikey) = false, want true")
	}
	merged := patch.Apply(diskMap)
	if merged["access_token"] != "new-tok" {
		t.Fatalf("plugin-override patch.Apply() access_token = %v, want new-tok", merged["access_token"])
	}

	// Verify Metadata[auth_kind]="oauth" plugin override over disk auth_kind="apikey" is detected by InheritFileAuthKind
	// and permitted by codexPluginOverrodeDiskAPIKey (matching Attributes[auth_kind]="oauth" behavior).
	metaOverrideAuth := &cliproxyauth.Auth{
		ID:       "codex-meta-override.json",
		FileName: "codex-meta-override.json",
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"auth_kind":     "oauth",
			"access_token":  "old-tok",
			"refresh_token": "old-rt",
		},
	}
	cliproxyauth.InheritFileAuthKind(metaOverrideAuth, diskMap)
	if !codexPluginOverrodeDiskAPIKey(metaOverrideAuth) {
		t.Fatalf("codexPluginOverrodeDiskAPIKey(plugin Metadata[auth_kind]=oauth over disk apikey) = false, want true (attrs=%v)", metaOverrideAuth.Attributes)
	}
	// Native OAuth auth whose disk file was NOT apikey must still return false so concurrent disk switches are blocked.
	nativeOAuth := &cliproxyauth.Auth{
		ID:       "codex-native-oauth.json",
		FileName: "codex-native-oauth.json",
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "tok", "refresh_token": "rt"},
	}
	cliproxyauth.InheritFileAuthKind(nativeOAuth, map[string]any{"type": "codex", "access_token": "tok", "refresh_token": "rt"})
	if codexPluginOverrodeDiskAPIKey(nativeOAuth) {
		t.Fatal("codexPluginOverrodeDiskAPIKey(native OAuth) = true, want false")
	}

	// Exercise actual CodexExecutor.Refresh() against a real disk file:
	// 1) plugin Metadata[auth_kind]=oauth over disk auth_kind=apikey must succeed when disk rotated fresh OAuth tokens.
	dir := t.TempDir()
	diskPath := filepath.Join(dir, "codex-meta-override.json")
	rotatedDisk := []byte(`{"type":"codex","auth_kind":"apikey","access_token":"rotated-fresh-tok","refresh_token":"rotated-rt","account_id":"acct-1","expired":"2099-01-01T00:00:00Z"}`)
	if errWrite := os.WriteFile(diskPath, rotatedDisk, 0o600); errWrite != nil {
		t.Fatalf("WriteFile(): %v", errWrite)
	}
	metaOverrideAuth.Attributes[cliproxyauth.AttributePath] = diskPath
	codexExec := NewCodexExecutor(&config.Config{})
	refreshed, errRefresh := codexExec.Refresh(context.Background(), metaOverrideAuth)
	if errRefresh != nil {
		t.Fatalf("CodexExecutor.Refresh(plugin Metadata[auth_kind]=oauth over disk apikey) error = %v", errRefresh)
	}
	if refreshed == nil || refreshed.Metadata["access_token"] != "rotated-fresh-tok" {
		t.Fatalf("CodexExecutor.Refresh() did not pick up rotated token: got %+v", refreshed)
	}

	// 2) native OAuth file switched on disk to auth_kind=apikey must still be rejected by CodexExecutor.Refresh().
	nativeOAuth.Attributes = map[string]string{cliproxyauth.AttributePath: diskPath}
	if _, errNative := codexExec.Refresh(context.Background(), nativeOAuth); errNative == nil {
		t.Fatal("CodexExecutor.Refresh(native OAuth switched to disk apikey) succeeded, want error")
	}

	// 3) Unrecognized Metadata[auth_kind]="setup_token" + access_token must NOT receive plugin_oauth_override.
	unknownMetaKindAuth := &cliproxyauth.Auth{
		ID:       "codex-unknown-meta.json",
		FileName: "codex-unknown-meta.json",
		Provider: "codex",
		Metadata: map[string]any{
			"type":         "codex",
			"auth_kind":    "setup_token",
			"access_token": "tok",
		},
	}
	cliproxyauth.InheritFileAuthKind(unknownMetaKindAuth, diskMap)
	if strings.EqualFold(unknownMetaKindAuth.Attributes["plugin_oauth_override"], "true") {
		t.Fatalf("unrecognized Metadata[auth_kind]=setup_token received plugin_oauth_override: attrs=%v", unknownMetaKindAuth.Attributes)
	}

	// 4) Early-return disk-rotation patch on Attributes[auth_kind]=oauth over disk apikey must preserve allowDiskAPIKeyMetadata
	// so applying the returned CodexRefreshPatch to Metadata containing auth_kind=apikey updates the rotated token.
	attrOverrideAuth := &cliproxyauth.Auth{
		ID:       "codex-attr-override.json",
		FileName: "codex-attr-override.json",
		Provider: "codex",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
			cliproxyauth.AttributePath:     diskPath,
		},
		Metadata: map[string]any{
			"type":          "codex",
			"auth_kind":     "apikey",
			"access_token":  "old-tok",
			"refresh_token": "old-rt",
			"account_id":    "acct-1",
		},
	}
	beforeAttr := attrOverrideAuth.Clone()
	refreshedAttr, errAttrRefresh := codexExec.Refresh(context.Background(), attrOverrideAuth)
	if errAttrRefresh != nil {
		t.Fatalf("CodexExecutor.Refresh(attr override early disk rotation) error = %v", errAttrRefresh)
	}
	if refreshedAttr == nil || refreshedAttr.CodexRefreshPatch == nil {
		t.Fatal("expected non-nil CodexRefreshPatch on early disk rotation")
	}
	if beforeAttr.Metadata["access_token"] != "old-tok" {
		t.Fatalf("pre-refresh clone mutated unexpectedly: got %v, want old-tok", beforeAttr.Metadata["access_token"])
	}
	mergedAttr := refreshedAttr.CodexRefreshPatch.Apply(beforeAttr.Metadata)
	if mergedAttr["access_token"] != "rotated-fresh-tok" {
		t.Fatalf("early-return CodexRefreshPatch.Apply(before.Metadata) dropped rotated token: got %v, want rotated-fresh-tok", mergedAttr["access_token"])
	}
}
