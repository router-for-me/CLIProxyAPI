package synthesizer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestFileTokenStoreSetsDefaultOAuthAttrForNativeFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meta-dca.json")
	if errWrite := os.WriteFile(path, []byte(`{"type":"meta","dca_token":"dca:legacy-token"}`), 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	loaded, errList := store.List(context.Background())
	if errList != nil || len(loaded) != 1 {
		t.Fatalf("store.List() count=%d err=%v", len(loaded), errList)
	}
	if got := loaded[0].Attributes[coreauth.AttributeAuthKind]; got != coreauth.AuthKindOAuth {
		t.Fatalf("FileTokenStore native meta DCA Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
	}
	loaded[0].Attributes[coreauth.AttributeAPIKey] = "sk-minted-from-dca"
	if got := loaded[0].AuthKind(); got != coreauth.AuthKindOAuth {
		t.Fatalf("AuthKind() after minting derived api_key = %q, want %q", got, coreauth.AuthKindOAuth)
	}
}

type rawMetadataOnlyPluginParser struct{}

func (rawMetadataOnlyPluginParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "acme" {
		return nil, false, nil
	}
	return &coreauth.Auth{
		ID:       req.FileName,
		Provider: "acme",
		Metadata: map[string]any{"type": "acme", "access_token": "static-from-plugin"},
	}, true, nil
}

func TestPluginAuthInheritsRawFileAuthKindWhenOmittedByPlugin(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"type":"acme","auth_kind":"apikey","access_token":"static-from-plugin"}`)
	path := filepath.Join(dir, "acme-raw-kind.json")
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	sdkauth.RegisterPluginAuthParser(rawMetadataOnlyPluginParser{})
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	loaded, errList := store.List(context.Background())
	if errList != nil || len(loaded) != 1 {
		t.Fatalf("FileTokenStore.List() count=%d err=%v", len(loaded), errList)
	}
	if loaded[0].AuthKind() != coreauth.AuthKindAPIKey || loaded[0].Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindAPIKey {
		t.Fatalf("FileTokenStore plugin omitted auth_kind = (kind=%q attr=%q), want apikey/apikey", loaded[0].AuthKind(), loaded[0].Attributes[coreauth.AttributeAuthKind])
	}

	synth, errSynth := SynthesizeAuthFile(&SynthesisContext{
		Config:           &config.Config{},
		Now:              time.Now().UTC(),
		PluginAuthParser: rawMetadataOnlyPluginParser{},
	}, path, raw)
	if errSynth != nil || len(synth) != 1 {
		t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(synth), errSynth)
	}
	if synth[0].AuthKind() != coreauth.AuthKindAPIKey || synth[0].Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindAPIKey {
		t.Fatalf("SynthesizeAuthFile plugin omitted auth_kind = (kind=%q attr=%q), want apikey/apikey", synth[0].AuthKind(), synth[0].Attributes[coreauth.AttributeAuthKind])
	}
}

type rawCodexMetadataOnlyPluginParser struct{}

func (rawCodexMetadataOnlyPluginParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "codex" {
		return nil, false, nil
	}
	return &coreauth.Auth{
		ID:       req.FileName,
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "tok"},
	}, true, nil
}

func TestPluginCodexInheritsRawFileUseSIWCWhenOmittedByPlugin(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true,"access_token":"tok"}`)
	path := filepath.Join(dir, "codex-siwc-plugin.json")
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	sdkauth.RegisterPluginAuthParser(rawCodexMetadataOnlyPluginParser{})
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	loaded, errList := store.List(context.Background())
	if errList != nil || len(loaded) != 1 {
		t.Fatalf("FileTokenStore.List() count=%d err=%v", len(loaded), errList)
	}
	if !coreauth.IsCodexUseSIWC(loaded[0]) || loaded[0].AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("FileTokenStore codex plugin omitted use_siwc = (siwc=%t kind=%q), want (true, oauth)", coreauth.IsCodexUseSIWC(loaded[0]), loaded[0].AuthKind())
	}

	synth, errSynth := SynthesizeAuthFile(&SynthesisContext{
		Config:           &config.Config{},
		Now:              time.Now().UTC(),
		PluginAuthParser: rawCodexMetadataOnlyPluginParser{},
	}, path, raw)
	if errSynth != nil || len(synth) != 1 {
		t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(synth), errSynth)
	}
	if !coreauth.IsCodexUseSIWC(synth[0]) || synth[0].AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("SynthesizeAuthFile codex plugin omitted use_siwc = (siwc=%t kind=%q), want (true, oauth)", coreauth.IsCodexUseSIWC(synth[0]), synth[0].AuthKind())
	}
	// Underlying raw auth_kind=apikey must still be preserved in Metadata so turning off use_siwc restores apikey.
	for label, auth := range map[string]*coreauth.Auth{"filestore": loaded[0], "synthesizer": synth[0]} {
		if got, _ := auth.Metadata[coreauth.AttributeAuthKind].(string); got != coreauth.AuthKindAPIKey {
			t.Fatalf("%s lost underlying raw Metadata[auth_kind] under SIWC: got %q, want apikey", label, got)
		}
		auth.Metadata["use_siwc"] = false
		delete(auth.Attributes, coreauth.AttributeAuthKind)
		if got := auth.AuthKind(); got != coreauth.AuthKindAPIKey {
			t.Fatalf("%s disabling use_siwc did not restore apikey: got %q", label, got)
		}
	}

	// Plugin setting auth_kind=apikey only in Attributes must also retain Metadata[auth_kind]=apikey under SIWC.
	attrOnlyAuth := &coreauth.Auth{
		ID:         "codex-attr-only.json",
		Provider:   "codex",
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "codex", "access_token": "static"},
	}
	coreauth.InheritFileAuthKind(attrOnlyAuth, map[string]any{"type": "codex", "auth_kind": "apikey", "use_siwc": true})
	attrOnlyAuth.Attributes[coreauth.AttributeAuthKind] = coreauth.ResolveFileAuthKind(attrOnlyAuth)
	if attrOnlyAuth.AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("attr-only codex under SIWC AuthKind() = %q, want oauth", attrOnlyAuth.AuthKind())
	}
	attrOnlyAuth.Metadata["use_siwc"] = false
	delete(attrOnlyAuth.Attributes, coreauth.AttributeAuthKind)
	if got := attrOnlyAuth.AuthKind(); got != coreauth.AuthKindAPIKey {
		t.Fatalf("attr-only codex after turning off SIWC AuthKind() = %q, want apikey (meta=%v)", got, attrOnlyAuth.Metadata)
	}

	// File explicitly declaring auth_kind=oauth wins over plugin Attributes[api_key] when plugin omits auth_kind.
	oauthWithAPIKeyAttr := &coreauth.Auth{
		ID:         "plugin-oauth-minted.json",
		Provider:   "acme",
		Attributes: map[string]string{coreauth.AttributeAPIKey: "sk-minted-exec-token"},
		Metadata:   map[string]any{"type": "acme", "refresh_token": "rt-1"},
	}
	coreauth.InheritFileAuthKind(oauthWithAPIKeyAttr, map[string]any{"type": "acme", "auth_kind": "oauth"})
	if got := coreauth.ResolveFileAuthKind(oauthWithAPIKeyAttr); got != coreauth.AuthKindOAuth {
		t.Fatalf("explicit file auth_kind=oauth overridden by plugin Attributes[api_key]: got %q, want oauth", got)
	}

	// Explicit Attributes[use_siwc]=false must override raw Metadata[use_siwc]=true.
	siwcFalseOverride := &coreauth.Auth{
		ID:         "codex-siwc-false.json",
		Provider:   "codex",
		Attributes: map[string]string{"use_siwc": "false"},
		Metadata:   map[string]any{"type": "codex", "auth_kind": "apikey", "use_siwc": true, "access_token": "static"},
	}
	if coreauth.IsCodexUseSIWC(siwcFalseOverride) || siwcFalseOverride.AuthKind() != coreauth.AuthKindAPIKey {
		t.Fatalf("Attributes[use_siwc]=false did not override Metadata[use_siwc]=true: siwc=%t kind=%q", coreauth.IsCodexUseSIWC(siwcFalseOverride), siwcFalseOverride.AuthKind())
	}

	// Custom unrecognized plugin Attributes[auth_kind]="setup_token" must not block inheriting file auth_kind="apikey".
	customAttrAuth := &coreauth.Auth{
		ID:         "plugin-setup-apikey.json",
		Provider:   "acme",
		Attributes: map[string]string{coreauth.AttributeAuthKind: "setup_token"},
		Metadata:   map[string]any{"type": "acme", "access_token": "tok-1"},
	}
	coreauth.InheritFileAuthKind(customAttrAuth, map[string]any{"type": "acme", "auth_kind": "apikey"})
	if got := customAttrAuth.AuthKind(); got != coreauth.AuthKindAPIKey {
		t.Fatalf("custom setup_token attr blocked file auth_kind=apikey: AuthKind() = %q, want apikey (meta=%v)", got, customAttrAuth.Metadata)
	}
	if gotAttr := customAttrAuth.Attributes[coreauth.AttributeAuthKind]; gotAttr != "setup_token" {
		t.Fatalf("custom setup_token attr lost: got %q, want setup_token", gotAttr)
	}

	// Plugin setting Attributes[auth_kind]="apikey" without repeating Metadata[auth_kind] must still preserve raw file auth_kind in Metadata for export/save.
	attrOnlySaveAuth := &coreauth.Auth{
		ID:         "plugin-attr-save.json",
		Provider:   "acme",
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "acme"},
	}
	coreauth.InheritFileAuthKind(attrOnlySaveAuth, map[string]any{"type": "acme", "auth_kind": "apikey"})
	if gotMeta, _ := attrOnlySaveAuth.Metadata[coreauth.AttributeAuthKind].(string); gotMeta != "apikey" {
		t.Fatalf("raw file auth_kind dropped from Metadata when plugin set Attributes[auth_kind]: got %q, want apikey", gotMeta)
	}
}

func TestFileAPIKeyClassificationAcrossLoaders(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		metadata map[string]any
		wantKind string
	}{
		{
			name:     "kimi explicit apikey",
			provider: "kimi",
			metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "apikey",
				"access_token": "placeholder-static-credential",
			},
			wantKind: coreauth.AuthKindAPIKey,
		},
		{
			name:     "copilot explicit apikey",
			provider: "copilot",
			metadata: map[string]any{
				"type":         "copilot",
				"auth_kind":    "apikey",
				"access_token": "placeholder-static-credential",
			},
			wantKind: coreauth.AuthKindAPIKey,
		},
		{
			name:     "codex explicit api_key alias",
			provider: "codex",
			metadata: map[string]any{
				"type":         "codex",
				"auth_kind":    "api_key",
				"access_token": "placeholder-static-credential",
			},
			wantKind: coreauth.AuthKindAPIKey,
		},
		{
			name:     "kimi explicit api-key alias",
			provider: "kimi",
			metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "api-key",
				"access_token": "placeholder-static-credential",
			},
			wantKind: coreauth.AuthKindAPIKey,
		},
		{
			name:     "codex use_siwc overrides apikey",
			provider: "codex",
			metadata: map[string]any{
				"type":         "codex",
				"auth_kind":    "apikey",
				"use_siwc":     true,
				"access_token": "placeholder-static-credential",
			},
			wantKind: coreauth.AuthKindOAuth,
		},
		{
			name:     "kimi without explicit auth_kind defaults to oauth",
			provider: "kimi",
			metadata: map[string]any{
				"type":         "kimi",
				"access_token": "placeholder-oauth-token",
			},
			wantKind: coreauth.AuthKindOAuth,
		},
		{
			name:     "explicit oauth2 normalizes to oauth",
			provider: "kimi",
			metadata: map[string]any{
				"type":      "kimi",
				"auth_kind": "oauth2",
			},
			wantKind: coreauth.AuthKindOAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "cred.json")
			raw, errMarshal := json.Marshal(tc.metadata)
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}

			store := sdkauth.NewFileTokenStore()
			store.SetBaseDir(dir)
			stored, errList := store.List(t.Context())
			if errList != nil || len(stored) != 1 {
				t.Fatalf("store.List: count=%d err=%v", len(stored), errList)
			}

			sctx := &SynthesisContext{
				Config:            &config.Config{},
				AuthDir:           dir,
				Now:               time.Now(),
				StrictFileParsing: true,
			}
			synthesized, errSynthesize := SynthesizeAuthFile(sctx, path, raw)
			if errSynthesize != nil || len(synthesized) != 1 {
				t.Fatalf("SynthesizeAuthFile: count=%d err=%v", len(synthesized), errSynthesize)
			}
			scanned, errScan := NewFileSynthesizer().Synthesize(sctx)
			if errScan != nil || len(scanned) != 1 {
				t.Fatalf("FileSynthesizer.Synthesize: count=%d err=%v", len(scanned), errScan)
			}

			if got := stored[0].AuthKind(); got != tc.wantKind {
				t.Errorf("stored AuthKind()=%q, want %q", got, tc.wantKind)
			}
			if got := synthesized[0].AuthKind(); got != tc.wantKind {
				t.Errorf("synthesized AuthKind()=%q, want %q", got, tc.wantKind)
			}
			if got := synthesized[0].Attributes[coreauth.AttributeAuthKind]; got != tc.wantKind {
				t.Errorf("synthesized Attributes[auth_kind]=%q, want %q", got, tc.wantKind)
			}
			if got := scanned[0].AuthKind(); got != tc.wantKind {
				t.Errorf("scanned AuthKind()=%q, want %q", got, tc.wantKind)
			}
			if tc.wantKind == coreauth.AuthKindAPIKey {
				check := (coreauth.RefreshPolicy{}).CredentialCheck(synthesized[0], time.Now(), time.Minute, true, coreauth.RefreshCapabilities{})
				if !check.Next.IsZero() {
					t.Errorf("CredentialCheck().Next = %v, want zero for apikey", check.Next)
				}
			}
		})
	}
}

func TestPluginFileAuthKeepsCredentialKind(t *testing.T) {
	cases := []struct {
		name           string
		raw            string
		pluginAuth     func() *coreauth.Auth
		wantKind       string
		wantAttrKind   string
		wantExclusions string
	}{
		{
			name: "plugin api_key attribute with exclusions",
			raw:  `{"type":"acme","excluded_models":["skip-a"]}`,
			pluginAuth: func() *coreauth.Auth {
				return &coreauth.Auth{
					ID:         "acme.json",
					Provider:   "acme",
					Attributes: map[string]string{coreauth.AttributeAPIKey: "sk-plugin"},
				}
			},
			wantKind:       coreauth.AuthKindAPIKey,
			wantAttrKind:   coreauth.AuthKindAPIKey,
			wantExclusions: "skip-a",
		},
		{
			name: "plugin api_key attribute without exclusions",
			raw:  `{"type":"acme"}`,
			pluginAuth: func() *coreauth.Auth {
				return &coreauth.Auth{
					ID:         "acme.json",
					Provider:   "acme",
					Attributes: map[string]string{coreauth.AttributeAPIKey: "sk-plugin"},
				}
			},
			wantKind:     coreauth.AuthKindAPIKey,
			wantAttrKind: coreauth.AuthKindAPIKey,
		},
		{
			name: "plugin explicit metadata auth_kind apikey",
			raw:  `{"type":"acme","auth_kind":"apikey"}`,
			pluginAuth: func() *coreauth.Auth {
				return &coreauth.Auth{
					ID:       "acme.json",
					Provider: "acme",
					Metadata: map[string]any{"auth_kind": "apikey", "access_token": "static-tok"},
				}
			},
			wantKind:     coreauth.AuthKindAPIKey,
			wantAttrKind: coreauth.AuthKindAPIKey,
		},
		{
			name: "plugin custom setup_token attribute preserved",
			raw:  `{"type":"acme"}`,
			pluginAuth: func() *coreauth.Auth {
				return &coreauth.Auth{
					ID:         "acme.json",
					Provider:   "acme",
					Attributes: map[string]string{coreauth.AttributeAuthKind: "setup_token"},
					Metadata:   map[string]any{"access_token": "tok"},
				}
			},
			wantKind:     coreauth.AuthKindOAuth,
			wantAttrKind: "setup_token",
		},
		{
			name: "plugin unknown kind falls back to oauth",
			raw:  `{"type":"acme"}`,
			pluginAuth: func() *coreauth.Auth {
				return &coreauth.Auth{
					ID:       "acme.json",
					Provider: "acme",
				}
			},
			wantKind:     coreauth.AuthKindOAuth,
			wantAttrKind: coreauth.AuthKindOAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "acme.json")
			ctx := &SynthesisContext{
				Config:  &config.Config{},
				AuthDir: dir,
				Now:     time.Now(),
				PluginAuthParser: multiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
					return []*coreauth.Auth{tc.pluginAuth()}, true, nil
				}),
			}
			auths, errSynthesize := SynthesizeAuthFile(ctx, path, []byte(tc.raw))
			if errSynthesize != nil || len(auths) != 1 {
				t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynthesize)
			}
			if got := auths[0].AuthKind(); got != tc.wantKind {
				t.Errorf("AuthKind() = %q, want %q", got, tc.wantKind)
			}
			if got := auths[0].Attributes[coreauth.AttributeAuthKind]; got != tc.wantAttrKind {
				t.Errorf("Attributes[auth_kind] = %q, want %q", got, tc.wantAttrKind)
			}
			if got := auths[0].Attributes["excluded_models"]; got != tc.wantExclusions {
				t.Errorf("Attributes[excluded_models] = %q, want %q", got, tc.wantExclusions)
			}
		})
	}
}

type singleMetaPluginParser struct{}

func (singleMetaPluginParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "meta" {
		return nil, false, nil
	}
	return &coreauth.Auth{
		ID:       req.FileName,
		FileName: req.FileName,
		Provider: "meta",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: "sk-meta-plugin-static",
		},
		Metadata: map[string]any{
			"type":      "meta",
			"dca_token": "dca:should-not-mint-for-plugin-apikey",
		},
	}, true, nil
}

func TestMetaPluginAPIKeyParityBetweenFileTokenStoreAndSynthesizeAuthFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meta-plugin.json")
	raw := []byte(`{"type":"meta","dca_token":"dca:should-not-mint-for-plugin-apikey"}`)
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	parser := singleMetaPluginParser{}
	sdkauth.RegisterPluginAuthParser(parser)
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })

	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	storeAuths, errList := store.List(context.Background())
	if errList != nil || len(storeAuths) != 1 {
		t.Fatalf("FileTokenStore.List() count=%d err=%v", len(storeAuths), errList)
	}

	synthAuths, errSynth := SynthesizeAuthFile(&SynthesisContext{
		Config:           &config.Config{},
		AuthDir:          dir,
		Now:              time.Now(),
		PluginAuthParser: parser,
	}, path, raw)
	if errSynth != nil || len(synthAuths) != 1 {
		t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(synthAuths), errSynth)
	}

	for label, loaded := range map[string]*coreauth.Auth{
		"FileTokenStore.List": storeAuths[0],
		"SynthesizeAuthFile":  synthAuths[0],
	} {
		if !coreauth.IsExplicitAPIKeyAuth(loaded) {
			t.Errorf("%s: IsExplicitAPIKeyAuth() = false (attrs=%v), want true", label, loaded.Attributes)
		}
		if reason := sdkauth.BuiltInRefreshReason(loaded); reason != "api_key_credential" {
			t.Errorf("%s: BuiltInRefreshReason() = %q, want api_key_credential", label, reason)
		}
		if tok := sdkauth.MetaDCAToken(loaded); tok != "" {
			t.Errorf("%s: MetaDCAToken() = %q, want empty", label, tok)
		}
	}
}

type pluginAPIKeyWithMetadataAuthKindParser struct {
	authKind string
}

func (p pluginAPIKeyWithMetadataAuthKindParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "acme" {
		return nil, false, nil
	}
	return &coreauth.Auth{
		ID:       req.FileName,
		FileName: req.FileName,
		Provider: "acme",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: "sk-derived-or-minted",
		},
		Metadata: map[string]any{
			"type":      "acme",
			"auth_kind": p.authKind,
		},
	}, true, nil
}

func TestPluginAuthKindParityWhenAPIKeyAndExplicitOAuthCoexist(t *testing.T) {
	for _, metaKind := range []string{"oauth", "oauth2"} {
		t.Run(metaKind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "acme.json")
			raw := []byte(`{"type":"acme","auth_kind":"` + metaKind + `"}`)
			if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
				t.Fatalf("WriteFile() error = %v", errWrite)
			}

			parser := pluginAPIKeyWithMetadataAuthKindParser{authKind: metaKind}
			sdkauth.RegisterPluginAuthParser(parser)
			t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })

			store := sdkauth.NewFileTokenStore()
			store.SetBaseDir(dir)
			storeAuths, errList := store.List(context.Background())
			if errList != nil || len(storeAuths) != 1 {
				t.Fatalf("FileTokenStore.List() count=%d err=%v", len(storeAuths), errList)
			}

			synthAuths, errSynth := SynthesizeAuthFile(&SynthesisContext{
				Config:           &config.Config{},
				AuthDir:          dir,
				Now:              time.Now(),
				PluginAuthParser: parser,
			}, path, raw)
			if errSynth != nil || len(synthAuths) != 1 {
				t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(synthAuths), errSynth)
			}

			if storeAuths[0].AuthKind() != coreauth.AuthKindOAuth || storeAuths[0].Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindOAuth {
				t.Fatalf("FileTokenStore.List() = (kind=%q attr=%q), want oauth/oauth", storeAuths[0].AuthKind(), storeAuths[0].Attributes[coreauth.AttributeAuthKind])
			}
			if synthAuths[0].AuthKind() != coreauth.AuthKindOAuth || synthAuths[0].Attributes[coreauth.AttributeAuthKind] != coreauth.AuthKindOAuth {
				t.Fatalf("SynthesizeAuthFile() = (kind=%q attr=%q), want oauth/oauth", synthAuths[0].AuthKind(), synthAuths[0].Attributes[coreauth.AttributeAuthKind])
			}
		})
	}
}
