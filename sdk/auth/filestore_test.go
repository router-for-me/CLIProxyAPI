package auth

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestExtractAccessToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		metadata map[string]any
		expected string
	}{
		{
			"antigravity top-level access_token",
			map[string]any{"access_token": "tok-abc"},
			"tok-abc",
		},
		{
			"gemini nested token.access_token",
			map[string]any{
				"token": map[string]any{"access_token": "tok-nested"},
			},
			"tok-nested",
		},
		{
			"top-level takes precedence over nested",
			map[string]any{
				"access_token": "tok-top",
				"token":        map[string]any{"access_token": "tok-nested"},
			},
			"tok-top",
		},
		{
			"empty metadata",
			map[string]any{},
			"",
		},
		{
			"whitespace-only access_token",
			map[string]any{"access_token": "   "},
			"",
		},
		{
			"wrong type access_token",
			map[string]any{"access_token": 12345},
			"",
		},
		{
			"token is not a map",
			map[string]any{"token": "not-a-map"},
			"",
		},
		{
			"nested whitespace-only",
			map[string]any{
				"token": map[string]any{"access_token": "  "},
			},
			"",
		},
		{
			"fallback to nested when top-level empty",
			map[string]any{
				"access_token": "",
				"token":        map[string]any{"access_token": "tok-fallback"},
			},
			"tok-fallback",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractAccessToken(tt.metadata)
			if got != tt.expected {
				t.Errorf("extractAccessToken() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestFileTokenStoreSaveExistingMetadataSetsFileAttributes(t *testing.T) {
	tests := []struct {
		name          string
		existingToken string
		savedToken    string
	}{
		{name: "unchanged content", existingToken: "token", savedToken: "token"},
		{name: "overwritten content", existingToken: "old-token", savedToken: "new-token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			fileName := "antigravity-user.json"
			path := filepath.Join(baseDir, fileName)
			existing := []byte(`{"type":"antigravity","access_token":"` + tt.existingToken + `","disabled":false}`)
			if errWrite := os.WriteFile(path, existing, 0o600); errWrite != nil {
				t.Fatalf("write existing auth file: %v", errWrite)
			}

			store := NewFileTokenStore()
			store.SetBaseDir(baseDir)
			auth := &cliproxyauth.Auth{
				ID:       fileName,
				FileName: fileName,
				Metadata: map[string]any{
					"type":         "antigravity",
					"access_token": tt.savedToken,
				},
			}

			savedPath, errSave := store.Save(context.Background(), auth)
			if errSave != nil {
				t.Fatalf("Save() error = %v", errSave)
			}
			if savedPath != path {
				t.Fatalf("Save() path = %q, want %q", savedPath, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributePath]; got != path {
				t.Errorf("path attribute = %q, want %q", got, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributeSource]; got != path {
				t.Errorf("source attribute = %q, want %q", got, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributeSourceBackend]; got != cliproxyauth.AuthSourceFile {
				t.Errorf("source backend attribute = %q, want %q", got, cliproxyauth.AuthSourceFile)
			}
			persisted, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatalf("read saved auth file: %v", errRead)
			}
			expected := []byte(`{"type":"antigravity","access_token":"` + tt.savedToken + `","disabled":false}`)
			if !jsonEqual(persisted, expected) {
				t.Errorf("saved auth file = %s, want JSON equal to %s", persisted, expected)
			}
		})
	}
}

func TestFileTokenStoreNormalizesLegacyCredentialMetadata(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		baseDir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)
		auth := &cliproxyauth.Auth{
			ID:       "legacy-save.json",
			FileName: "legacy-save.json",
			Metadata: map[string]any{
				"type":            "codex",
				"request-retry":   2,
				"request_retry":   0,
				"disable-cooling": true,
			},
		}

		path, errSave := store.Save(context.Background(), auth)
		if errSave != nil {
			t.Fatalf("Save() error = %v", errSave)
		}
		persisted, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatalf("read saved auth file: %v", errRead)
		}
		want := []byte(`{"type":"codex","request_retry":0,"disable_cooling":true,"disabled":false}`)
		if !jsonEqual(persisted, want) {
			t.Fatalf("saved auth file = %s, want JSON equal to %s", persisted, want)
		}
	})

	t.Run("list", func(t *testing.T) {
		baseDir := t.TempDir()
		path := filepath.Join(baseDir, "legacy-list.json")
		if errWrite := os.WriteFile(path, []byte(`{"type":"codex","request-retry":2,"disable-cooling":true}`), 0o600); errWrite != nil {
			t.Fatalf("write legacy auth file: %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)

		auths, errList := store.List(context.Background())
		if errList != nil {
			t.Fatalf("List() error = %v", errList)
		}
		if len(auths) != 1 {
			t.Fatalf("List() len = %d, want 1", len(auths))
		}
		if got := auths[0].Metadata["request_retry"]; got != float64(2) {
			t.Fatalf("listed request_retry = %#v, want 2", got)
		}
		if got := auths[0].Metadata["disable_cooling"]; got != true {
			t.Fatalf("listed disable_cooling = %#v, want true", got)
		}
		for _, legacy := range []string{"request-retry", "disable-cooling"} {
			if _, exists := auths[0].Metadata[legacy]; exists {
				t.Fatalf("listed metadata retained %q: %#v", legacy, auths[0].Metadata)
			}
		}
	})
}

func TestFileTokenStoreSaveRejectsInvalidWeight(t *testing.T) {
	baseDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auth := &cliproxyauth.Auth{
		ID:       "invalid.json",
		FileName: "invalid.json",
		Metadata: map[string]any{
			"type":                       "test",
			cliproxyauth.AttributeWeight: 1.5,
		},
	}

	if _, errSave := store.Save(context.Background(), auth); errSave == nil {
		t.Fatal("Save() accepted an invalid weight")
	}
	if _, errStat := os.Stat(filepath.Join(baseDir, auth.FileName)); !os.IsNotExist(errStat) {
		t.Fatalf("invalid auth file was persisted: %v", errStat)
	}
}

func TestFileTokenStoreListSkipsInvalidPluginSourceWeight(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "plugin.json")
	if errWrite := os.WriteFile(path, []byte(`{"type":"plugin","weight":"invalid"}`), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	parserCalled := false
	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		parserCalled = true
		return []*cliproxyauth.Auth{{ID: "plugin.json", Provider: "plugin"}}, true, nil
	}))
	t.Cleanup(func() {
		RegisterPluginAuthParser(nil)
	})

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if parserCalled {
		t.Fatal("plugin parser was called for an invalid persisted source")
	}
	if len(auths) != 0 {
		t.Fatalf("List() returned invalid plugin auths: %#v", auths)
	}
}

func TestFileTokenStoreListExpandsPluginMultiAuths(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "geminicli.json")
	if errWrite := os.WriteFile(path, []byte(`{"type":"gemini-cli","weight":3,"headers":{"X-Test":"value"}}`), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(ctx context.Context, req pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		if req.Provider != "gemini-cli" || req.Path != path || req.FileName != "geminicli.json" {
			t.Fatalf("ParseAuths request = %#v, want file context", req)
		}
		return []*cliproxyauth.Auth{
			{
				ID:       "geminicli.json",
				Provider: "gemini-cli",
				Metadata: map[string]any{
					"type": "gemini-cli",
					"headers": map[string]any{
						"X-Test": "value",
					},
				},
			},
			nil,
			{
				ID:       "geminicli-project-a.json",
				Provider: "gemini-cli",
				Metadata: map[string]any{
					"type":       "gemini-cli",
					"project_id": "project-a",
					"headers": map[string]any{
						"X-Test": "value",
					},
				},
			},
		}, true, nil
	}))
	t.Cleanup(func() {
		RegisterPluginAuthParser(nil)
	})

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if len(auths) != 2 {
		t.Fatalf("List() len = %d, want two plugin auths", len(auths))
	}
	if firstIndex, secondIndex := auths[0].EnsureIndex(), auths[1].EnsureIndex(); firstIndex == "" || firstIndex == secondIndex {
		t.Fatalf("auth indexes = %q/%q, want distinct non-empty indexes", firstIndex, secondIndex)
	}
	for _, auth := range auths {
		if !cliproxyauth.IsPluginVirtualAuth(auth) {
			t.Fatalf("auth attributes = %#v, want plugin virtual marker", auth.Attributes)
		}
		if auth.Attributes[cliproxyauth.AttributeVirtualSource] != path {
			t.Fatalf("virtual_source = %q, want %q", auth.Attributes[cliproxyauth.AttributeVirtualSource], path)
		}
		if auth.Attributes["path"] != path || auth.Attributes["source"] != path {
			t.Fatalf("auth attributes = %#v, want source path", auth.Attributes)
		}
		if gotHeader := auth.Attributes["header:X-Test"]; gotHeader != "value" {
			t.Fatalf("header:X-Test = %q, want value", gotHeader)
		}
		if gotWeight := auth.Attributes[cliproxyauth.AttributeWeight]; gotWeight != "3" {
			t.Fatalf("weight = %q, want 3", gotWeight)
		}
	}
	if gotProject := auths[1].Metadata["project_id"]; gotProject != "project-a" {
		t.Fatalf("project_id = %#v, want project-a", gotProject)
	}
}

func TestFileTokenStoreListAppliesSourcePriorityToPluginAuths(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		raw          string
		want         string
		wantMetadata any
	}{
		{name: "number", raw: `{"type":"plugin","priority":1}`, want: "1", wantMetadata: float64(1)},
		{name: "string", raw: `{"type":"plugin","priority":" 2 "}`, want: "2", wantMetadata: " 2 "},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			baseDir := t.TempDir()
			path := filepath.Join(baseDir, "plugin.json")
			if errWrite := os.WriteFile(path, []byte(testCase.raw), 0o600); errWrite != nil {
				t.Fatalf("write auth file: %v", errWrite)
			}
			RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
				return []*cliproxyauth.Auth{
					{ID: "first", Provider: "plugin", Metadata: map[string]any{"project_id": "first"}},
					{ID: "second", Provider: "plugin", Metadata: map[string]any{"project_id": "second"}},
				}, true, nil
			}))
			t.Cleanup(func() { RegisterPluginAuthParser(nil) })

			store := NewFileTokenStore()
			store.SetBaseDir(baseDir)
			auths, errList := store.List(context.Background())
			if errList != nil {
				t.Fatalf("List() error = %v", errList)
			}
			if len(auths) != 2 {
				t.Fatalf("List() len = %d, want 2", len(auths))
			}
			for _, auth := range auths {
				if got := auth.Attributes["priority"]; got != testCase.want {
					t.Errorf("auth %s priority attribute = %q, want %q", auth.ID, got, testCase.want)
				}
				if got := auth.Attributes[cliproxyauth.AttributeFilePriority]; got != "true" {
					t.Errorf("auth %s file priority marker = %q, want true", auth.ID, got)
				}
				if got := auth.Metadata["priority"]; got != testCase.wantMetadata {
					t.Errorf("auth %s priority metadata = %v, want %v", auth.ID, got, testCase.wantMetadata)
				}
			}
		})
	}
}

func TestFileTokenStoreListAppliesSourceDisabledToPluginMultiAuths(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "geminicli.json")
	if errWrite := os.WriteFile(path, []byte(`{"type":"gemini-cli","disabled":true}`), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		return []*cliproxyauth.Auth{
			{ID: "geminicli.json", Provider: "gemini-cli", Metadata: map[string]any{"type": "gemini-cli"}},
			{ID: "geminicli-project-a.json", Provider: "gemini-cli", Metadata: map[string]any{"type": "gemini-cli", "project_id": "project-a"}},
		}, true, nil
	}))
	t.Cleanup(func() {
		RegisterPluginAuthParser(nil)
	})

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if len(auths) != 2 {
		t.Fatalf("List() len = %d, want two plugin auths", len(auths))
	}
	for _, auth := range auths {
		if !auth.Disabled || auth.Status != cliproxyauth.StatusDisabled {
			t.Fatalf("auth %s disabled/status = %v/%s, want disabled", auth.ID, auth.Disabled, auth.Status)
		}
		if got, _ := auth.Metadata["disabled"].(bool); !got {
			t.Fatalf("auth %s metadata disabled = %#v, want true", auth.ID, auth.Metadata["disabled"])
		}
	}
}

func TestFileTokenStoreListPluginHandledEmptySuppressesBuiltin(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "codex.json")
	if errWrite := os.WriteFile(path, []byte(`{"type":"codex","access_token":"token"}`), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		return nil, true, nil
	}))
	t.Cleanup(func() {
		RegisterPluginAuthParser(nil)
	})

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if len(auths) != 0 {
		t.Fatalf("List() len = %d, want plugin-handled empty result", len(auths))
	}
}

type fileStoreMultiAuthParserFunc func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error)

func (f fileStoreMultiAuthParserFunc) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*cliproxyauth.Auth, bool, error) {
	return nil, false, nil
}

func (f fileStoreMultiAuthParserFunc) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
	return f(ctx, req)
}

func TestFileTokenStoreSaveReadModifyWritePreservesSIWC(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "codex-siwc.json"
	path := filepath.Join(baseDir, fileName)
	onDisk := []byte(`{"type":"codex","access_token":"outer-disk","refresh_token":"outer-ref-disk","use_siwc":true,"siwc":{"access_token":"siwc-disk","refresh_token":"siwc-ref-disk","client_id":"oaiapp_disk","device_id":"e61bbe28-07ef-466d-8e5d-a344f94ab305"}}`)
	if errWrite := os.WriteFile(path, onDisk, 0o600); errWrite != nil {
		t.Fatalf("write initial file: %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	// Save an Auth whose in-memory Metadata only updated outer tokens and forgot siwc/use_siwc
	authOuter := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "outer-new",
			"refresh_token": "outer-ref-new",
		},
	}
	var original map[string]any
	if errUnmarshal := json.Unmarshal(onDisk, &original); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	authOuter.CodexRefreshPatch = codex.NewCredentialRefreshPatch(original, authOuter.Metadata, true, false)
	if _, errSave := store.Save(context.Background(), authOuter); errSave != nil {
		t.Fatalf("Save outer error: %v", errSave)
	}
	if authOuter.Metadata["use_siwc"] != true {
		t.Fatalf("in-memory Metadata should be synced with disk use_siwc, got %v", authOuter.Metadata["use_siwc"])
	}
	siwcMem, ok := authOuter.Metadata["siwc"].(map[string]any)
	if !ok || siwcMem["access_token"] != "siwc-disk" || siwcMem["client_id"] != "oaiapp_disk" {
		t.Fatalf("in-memory Metadata should be synced with disk siwc, got %#v", authOuter.Metadata["siwc"])
	}

	// Now save an Auth that updates only siwc.access_token and siwc.refresh_token
	authSIWC := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type": "codex",
			"siwc": map[string]any{
				"access_token":  "siwc-new",
				"refresh_token": "siwc-ref-new",
			},
		},
	}
	authSIWC.CodexRefreshPatch = codex.NewCredentialRefreshPatch(authOuter.Metadata, authSIWC.Metadata, false, true)
	if _, errSave := store.Save(context.Background(), authSIWC); errSave != nil {
		t.Fatalf("Save siwc error: %v", errSave)
	}
	if authSIWC.Metadata["access_token"] != "outer-new" || authSIWC.Metadata["use_siwc"] != true {
		t.Fatalf("outer or use_siwc lost on disk/memory: %#v", authSIWC.Metadata)
	}
	siwcFinal, ok := authSIWC.Metadata["siwc"].(map[string]any)
	if !ok || siwcFinal["access_token"] != "siwc-new" || siwcFinal["client_id"] != "oaiapp_disk" || siwcFinal["device_id"] != "e61bbe28-07ef-466d-8e5d-a344f94ab305" {
		t.Fatalf("siwcFinal unexpected: %#v", siwcFinal)
	}
}

func TestFileTokenStoreSaveAllowsDeletingNonCredentialMetadata(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "codex-proxy.json"
	path := filepath.Join(baseDir, fileName)
	onDisk := []byte(`{"type":"codex","access_token":"outer-1","proxy_url":"http://old-proxy:8080","use_siwc":true,"siwc":{"access_token":"siwc-1","refresh_token":"siwc-ref-1","client_id":"oaiapp_1"}}`)
	if errWrite := os.WriteFile(path, onDisk, 0o600); errWrite != nil {
		t.Fatalf("write initial file: %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	// Operator clears proxy_url from Metadata and saves
	auth := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-1",
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token":  "siwc-1",
				"refresh_token": "siwc-ref-1",
				"client_id":     "oaiapp_1",
			},
		},
	}
	if _, errSave := store.Save(context.Background(), auth); errSave != nil {
		t.Fatalf("Save error: %v", errSave)
	}
	if _, exists := auth.Metadata["proxy_url"]; exists {
		t.Fatalf("deleted proxy_url was resurrected in memory: %v", auth.Metadata["proxy_url"])
	}
}

func TestFileTokenStoreSaveReplacesAuthFileAtomically(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "antigravity-atomic.json"
	path := filepath.Join(baseDir, fileName)
	initialRaw := []byte(`{"type":"antigravity","access_token":"old-token","refresh_token":"old-refresh","disabled":false}`)
	if errWrite := os.WriteFile(path, initialRaw, 0o600); errWrite != nil {
		t.Fatalf("seed auth file: %v", errWrite)
	}

	var beforeInfo os.FileInfo
	var oldFile *os.File
	if runtime.GOOS != "windows" {
		var errStatBefore error
		beforeInfo, errStatBefore = os.Stat(path)
		if errStatBefore != nil {
			t.Fatalf("stat before save: %v", errStatBefore)
		}
		var errOpenOld error
		oldFile, errOpenOld = os.Open(path)
		if errOpenOld != nil {
			t.Fatalf("open existing auth file: %v", errOpenOld)
		}
		defer func() {
			if errClose := oldFile.Close(); errClose != nil {
				t.Errorf("close old file handle: %v", errClose)
			}
		}()
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auth := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Metadata: map[string]any{
			"type":          "antigravity",
			"access_token":  "new-token",
			"refresh_token": "new-refresh",
		},
	}

	if _, errSave := store.Save(context.Background(), auth); errSave != nil {
		t.Fatalf("Save() error = %v", errSave)
	}

	afterInfo, errStatAfter := os.Stat(path)
	if errStatAfter != nil {
		t.Fatalf("stat after save: %v", errStatAfter)
	}
	if runtime.GOOS != "windows" {
		if os.SameFile(beforeInfo, afterInfo) {
			t.Fatalf("Save() overwrote existing auth file in place instead of atomic rename")
		}
		if gotPerm := afterInfo.Mode().Perm(); gotPerm != 0o600 {
			t.Fatalf("saved auth file mode = %o, want 0600", gotPerm)
		}
		oldContent, errReadOld := io.ReadAll(oldFile)
		if errReadOld != nil {
			t.Fatalf("read old file handle: %v", errReadOld)
		}
		if string(oldContent) != string(initialRaw) {
			t.Fatalf("existing file handle saw mutated content %q, want original %q", oldContent, initialRaw)
		}
	}

	persisted, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read saved auth file: %v", errRead)
	}
	want := []byte(`{"type":"antigravity","access_token":"new-token","refresh_token":"new-refresh","disabled":false}`)
	if !jsonEqual(persisted, want) {
		t.Fatalf("saved auth file = %s, want JSON equal to %s", persisted, want)
	}

	entries, errReadDir := os.ReadDir(baseDir)
	if errReadDir != nil {
		t.Fatalf("read base dir: %v", errReadDir)
	}
	if len(entries) != 1 || entries[0].Name() != fileName {
		t.Fatalf("unexpected files left in auth dir: %v", entries)
	}
}

func TestFileTokenStoreSaveAppendsJSONSuffixWhenFileNameMissingOrWithoutExt(t *testing.T) {
	tests := []struct {
		name         string
		authID       string
		fileName     string
		wantFileName string
	}{
		{
			name:         "empty filename falls back to id with json suffix",
			authID:       "350086000118450207",
			fileName:     "",
			wantFileName: "350086000118450207.json",
		},
		{
			name:         "extensionless filename gets json suffix",
			authID:       "step-4dfe33e3",
			fileName:     "step-4dfe33e3",
			wantFileName: "step-4dfe33e3.json",
		},
		{
			name:         "nested empty filename falls back to id with json suffix",
			authID:       filepath.Join("team", "step-4dfe33e3"),
			fileName:     "",
			wantFileName: filepath.Join("team", "step-4dfe33e3.json"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			store := NewFileTokenStore()
			store.SetBaseDir(baseDir)

			record := &cliproxyauth.Auth{
				ID:       tt.authID,
				FileName: tt.fileName,
				Provider: "xiaoyiwork",
				Metadata: map[string]any{
					"type":         "xiaoyiwork",
					"access_token": "tok-1",
				},
			}

			savedPath, errSave := store.Save(context.Background(), record)
			if errSave != nil {
				t.Fatalf("Save() error = %v", errSave)
			}
			wantPath := filepath.Join(baseDir, tt.wantFileName)
			if savedPath != wantPath {
				t.Fatalf("Save() path = %q, want %q", savedPath, wantPath)
			}
			if record.FileName != tt.wantFileName {
				t.Fatalf("record.FileName = %q, want %q", record.FileName, tt.wantFileName)
			}
			if got := record.Attributes[cliproxyauth.AttributePath]; got != wantPath {
				t.Fatalf("record path attr = %q, want %q", got, wantPath)
			}
			if _, errStat := os.Stat(filepath.Join(baseDir, tt.authID)); !os.IsNotExist(errStat) {
				t.Fatalf("extensionless file %q should not exist, stat err = %v", tt.authID, errStat)
			}
			listed, errList := store.List(context.Background())
			if errList != nil {
				t.Fatalf("List() error = %v", errList)
			}
			if len(listed) != 1 || listed[0].FileName != tt.wantFileName {
				t.Fatalf("List() = %#v, want 1 record with FileName=%q", listed, tt.wantFileName)
			}
			if errDel := store.Delete(context.Background(), tt.authID); errDel != nil {
				t.Fatalf("Delete(%q) error = %v", tt.authID, errDel)
			}
			if _, errStat := os.Stat(wantPath); !os.IsNotExist(errStat) {
				t.Fatalf("saved file %q should be deleted, stat err = %v", wantPath, errStat)
			}
		})
	}
}

func TestFileTokenStoreLegacyExtensionlessMigrationAndExactDelete(t *testing.T) {
	t.Run("save migrates matching legacy file and leaves unrelated files intact", func(t *testing.T) {
		baseDir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)

		legacyPath := filepath.Join(baseDir, "123")
		if errWrite := os.WriteFile(legacyPath, []byte(`{"type":"xiaoyiwork","access_token":"old"}`), 0o600); errWrite != nil {
			t.Fatalf("seed legacy file: %v", errWrite)
		}
		unrelatedPath := filepath.Join(baseDir, "notes")
		if errWrite := os.WriteFile(unrelatedPath, []byte("plain text"), 0o600); errWrite != nil {
			t.Fatalf("seed unrelated file: %v", errWrite)
		}

		record := &cliproxyauth.Auth{
			ID:       "123",
			Provider: "xiaoyiwork",
			Metadata: map[string]any{"type": "xiaoyiwork", "access_token": "new"},
		}
		savedPath, errSave := store.Save(context.Background(), record)
		if errSave != nil {
			t.Fatalf("Save() error = %v", errSave)
		}
		wantPath := filepath.Join(baseDir, "123.json")
		if savedPath != wantPath {
			t.Fatalf("Save() path = %q, want %q", savedPath, wantPath)
		}
		if _, errStat := os.Stat(legacyPath); !os.IsNotExist(errStat) {
			t.Fatalf("legacy extensionless auth %q should be cleaned up, stat err = %v", legacyPath, errStat)
		}
		if _, errStat := os.Stat(unrelatedPath); errStat != nil {
			t.Fatalf("unrelated file %q must remain untouched: %v", unrelatedPath, errStat)
		}
	})

	t.Run("delete removes exact legacy file first when both bare and json files coexist", func(t *testing.T) {
		baseDir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)

		legacyPath := filepath.Join(baseDir, "123")
		jsonPath := filepath.Join(baseDir, "123.json")
		if errWrite := os.WriteFile(legacyPath, []byte(`{"type":"xiaoyiwork","access_token":"legacy"}`), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		if errWrite := os.WriteFile(jsonPath, []byte(`{"type":"xiaoyiwork","access_token":"canonical"}`), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}

		if errDel := store.Delete(context.Background(), "123"); errDel != nil {
			t.Fatalf("Delete(123) error = %v", errDel)
		}
		if _, errStat := os.Stat(legacyPath); !os.IsNotExist(errStat) {
			t.Fatalf("legacy file %q should be deleted, stat err = %v", legacyPath, errStat)
		}
		if _, errStat := os.Stat(jsonPath); errStat != nil {
			t.Fatalf("canonical json file %q must remain intact: %v", jsonPath, errStat)
		}

		if errDel := store.Delete(context.Background(), "123"); errDel != nil {
			t.Fatalf("second Delete(123) error = %v", errDel)
		}
		if _, errStat := os.Stat(jsonPath); !os.IsNotExist(errStat) {
			t.Fatalf("canonical json file %q should be deleted on fallback, stat err = %v", jsonPath, errStat)
		}
	})

	t.Run("absolute bare id save and delete are symmetric", func(t *testing.T) {
		baseDir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)

		absBareID := filepath.Join(baseDir, "abs-123")
		record := &cliproxyauth.Auth{
			ID:       absBareID,
			Provider: "xiaoyiwork",
			Metadata: map[string]any{"type": "xiaoyiwork", "access_token": "tok"},
		}
		savedPath, errSave := store.Save(context.Background(), record)
		if errSave != nil {
			t.Fatalf("Save() error = %v", errSave)
		}
		wantPath := absBareID + ".json"
		if savedPath != wantPath {
			t.Fatalf("Save() path = %q, want %q", savedPath, wantPath)
		}
		if errDel := store.Delete(context.Background(), record.ID); errDel != nil {
			t.Fatalf("Delete(%q) error = %v", record.ID, errDel)
		}
		if _, errStat := os.Stat(wantPath); !os.IsNotExist(errStat) {
			t.Fatalf("saved absolute json file %q should be deleted, stat err = %v", wantPath, errStat)
		}
	})
}

func TestFileStorePluginPrefixPatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vendor.json"), []byte(`{"type":"vendor","prefix":"team/project"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := currentPluginAuthParser()
	t.Cleanup(func() { RegisterPluginAuthParser(previous) })
	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(_ context.Context, req pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		return []*cliproxyauth.Auth{{ID: req.FileName, Provider: req.Provider, Metadata: map[string]any{"type": req.Provider}}}, true, nil
	}))
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	records, err := store.List(t.Context())
	if err != nil || len(records) != 1 || records[0].Prefix != "team/project" {
		t.Fatalf("plugin load failed: %v", err)
	}
	credentialPatchForTest(t, `{"prefix":"other/project"}`).Apply(records[0])
	if got := records[0].Prefix; got != "other/project" {
		t.Errorf("patched prefix=%q, want other/project", got)
	}
}
