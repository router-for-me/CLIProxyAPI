package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// ErrCodexPluginParse keeps failed ownership checks out of native discovery
// without exposing the plugin's error text in storage or watcher logs.
var ErrCodexPluginParse = errors.New("plugin failed to parse Codex credential")

// PluginAuthParser parses auth JSON owned by plugin providers.
type PluginAuthParser interface {
	ParseAuth(context.Context, pluginapi.AuthParseRequest) (*cliproxyauth.Auth, bool, error)
}

// PluginMultiAuthParser expands one auth JSON payload into multiple plugin auth records.
// Returning handled=true with an empty slice means the plugin intentionally suppresses built-in parsing.
type PluginMultiAuthParser interface {
	ParseAuths(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error)
}

type pluginAuthParserHolder struct {
	parser PluginAuthParser
}

var pluginAuthParserValue atomic.Value

// RegisterPluginAuthParser registers the current plugin auth parser.
func RegisterPluginAuthParser(parser PluginAuthParser) {
	pluginAuthParserValue.Store(pluginAuthParserHolder{parser: parser})
}

func currentPluginAuthParser() PluginAuthParser {
	value := pluginAuthParserValue.Load()
	if value == nil {
		return nil
	}
	holder, ok := value.(pluginAuthParserHolder)
	if !ok {
		return nil
	}
	return holder.parser
}

// FileTokenStore persists token records and auth metadata using the filesystem as backing storage.
type FileTokenStore struct {
	mu      sync.Mutex
	dirLock sync.RWMutex
	baseDir string
}

// NewFileTokenStore creates a token store that saves credentials to disk through the
// TokenStorage implementation embedded in the token record.
func NewFileTokenStore() *FileTokenStore {
	return &FileTokenStore{}
}

// SetBaseDir updates the default directory used for auth JSON persistence when no explicit path is provided.
func (s *FileTokenStore) SetBaseDir(dir string) {
	s.dirLock.Lock()
	s.baseDir = strings.TrimSpace(dir)
	s.dirLock.Unlock()
}

// Save persists token storage and metadata to the resolved auth file path.
func (s *FileTokenStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
		return "", fmt.Errorf("auth filestore: %w", errWeight)
	}

	origFileName := strings.TrimSpace(auth.FileName)
	path, err := s.resolveAuthPath(auth)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("auth filestore: missing file path attribute for %s", auth.ID)
	}

	// Runtime updates must not recreate a disabled credential whose source file
	// was deliberately removed. Login and migration callers explicitly mark the
	// save when creating a missing disabled credential is intentional.
	if auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx) {
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			return "", nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if binding, _ := auth.Metadata[antigravity.LoginAccountBindingKey].(string); binding != "" && cliproxyauth.HasAuthCreationIntent(ctx) {
		if errOwner := checkAntigravityFileLoginSave(ctx, path, binding, auth); errOwner != nil {
			return "", errOwner
		}
	}

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("auth filestore: create dir failed: %w", err)
	}

	// metadataSetter is a private interface for TokenStorage implementations that support metadata injection.
	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	if handled, errCodex := cliproxyauth.PersistCodexAuthFile(ctx, path, auth); handled {
		if errCodex != nil {
			return "", errCodex
		}
	} else {
		switch {
		case auth.Storage != nil:
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["disabled"] = auth.Disabled
			if setter, ok := auth.Storage.(metadataSetter); ok {
				setter.SetMetadata(auth.Metadata)
			}
			if err = auth.Storage.SaveTokenToFile(path); err != nil {
				return "", err
			}
		case auth.Metadata != nil:
			auth.Metadata["disabled"] = auth.Disabled
			raw, errMarshal := json.Marshal(auth.Metadata)
			if errMarshal != nil {
				return "", fmt.Errorf("auth filestore: marshal metadata failed: %w", errMarshal)
			}
			if existing, errRead := os.ReadFile(path); errRead == nil {
				if jsonEqual(existing, raw) {
					break
				}
			} else if !os.IsNotExist(errRead) {
				return "", fmt.Errorf("auth filestore: read existing failed: %w", errRead)
			}
			if errWrite := misc.WriteFileAtomic(path, raw, 0o600); errWrite != nil {
				return "", fmt.Errorf("auth filestore: write file failed: %w", errWrite)
			}
		default:
			return "", fmt.Errorf("auth filestore: nothing to persist for %s", auth.ID)
		}
	}

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributePath] = path
	auth.Attributes[cliproxyauth.AttributeSource] = path
	auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile

	baseDir := s.baseDirSnapshot()
	if legacyPath := cliproxyauth.LegacyExtensionlessAuthPath(auth, path, baseDir, origFileName); legacyPath != "" {
		_ = os.Remove(legacyPath)
	}

	if fileName := strings.TrimSpace(auth.FileName); fileName == "" {
		auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, baseDir, auth.ID)
	} else if !filepath.IsAbs(fileName) && strings.HasSuffix(strings.ToLower(path), ".json") && !strings.HasSuffix(strings.ToLower(fileName), ".json") {
		auth.FileName = cliproxyauth.EnsureAuthJSONFileName(fileName)
	}

	return path, nil
}

// checkAntigravityFileLoginSave runs under the store's save lock to recheck any
// legacy identity proof against the credential being replaced.
func checkAntigravityFileLoginSave(ctx context.Context, path, binding string, auth *cliproxyauth.Auth) error {
	if proof, ok := ctx.Value(antigravityLegacyProofKey{}).(antigravityLegacyProof); ok {
		existing, errRead := antigravity.ReadLoginCredentialFile(path)
		existingBinding, hasBinding := existing[antigravity.LoginAccountBindingKey]
		if errRead != nil || existing == nil || proof.id != auth.ID || proof.accessToken == "" ||
			!strings.EqualFold(metadataStringValue(existing, "type"), "antigravity") ||
			cliproxyauth.AntigravityAccessToken(&cliproxyauth.Auth{Metadata: existing}) != proof.accessToken ||
			(hasBinding && existingBinding != "") ||
			!matchesAntigravitySnapshot(existing, proof.snapshotJSON) {
			return errAntigravityLoginRecovery
		}
		return nil
	}
	if expected, ok := ctx.Value(antigravityExpectedSnapshotKey{}).(antigravityExpectedSnapshot); ok {
		existing, errRead := antigravity.ReadLoginCredentialFile(path)
		if errRead != nil || existing == nil || expected.id != auth.ID ||
			!strings.EqualFold(metadataStringValue(existing, "type"), "antigravity") ||
			metadataStringValue(existing, antigravity.LoginAccountBindingKey) != binding ||
			!matchesAntigravitySnapshot(existing, expected.snapshotJSON) {
			return errAntigravityLoginRecovery
		}
		return nil
	}
	isCanonical := filepath.Base(path) == "antigravity-"+binding+".json"
	if isCanonical {
		// Ordinary login paths that save directly must not fork an email-named
		// credential. Targeted recovery saves to the selected file instead.
		if legacy := antigravity.CredentialFileName(metadataStringValue(auth.Metadata, "email")); legacy != "" {
			if _, errStat := os.Lstat(filepath.Join(filepath.Dir(path), legacy)); !os.IsNotExist(errStat) {
				return errAntigravityLoginRecovery
			}
		}
	}
	// Keep targeted recovery compatibility on the direct store path. Managed
	// ordinary logins must have a matching binding or independently proven bearer.
	managed, _ := ctx.Value(antigravityManagedSaveKey{}).(bool)
	return antigravity.CheckLoginCredentialFile(path, auth.Metadata, !managed && !isCanonical)
}

func matchesAntigravitySnapshot(existing map[string]any, snapshotJSON []byte) bool {
	if len(snapshotJSON) == 0 {
		return true
	}
	var expected any
	if errUnmarshal := json.Unmarshal(snapshotJSON, &expected); errUnmarshal != nil {
		return false
	}
	return deepEqualJSON(existing, expected)
}

// List enumerates all auth JSON files under the configured directory.
func (s *FileTokenStore) List(ctx context.Context) ([]*cliproxyauth.Auth, error) {
	dir := s.baseDirSnapshot()
	if dir == "" {
		return nil, fmt.Errorf("auth filestore: directory not configured")
	}
	entries := make([]*cliproxyauth.Auth, 0)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			return nil
		}
		auths, errReadAuths := s.readAuthFiles(path, dir)
		if errReadAuths != nil {
			return nil
		}
		if len(auths) > 0 {
			entries = append(entries, auths...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// Delete removes the auth file.
func (s *FileTokenStore) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("auth filestore: id is empty")
	}
	path, err := s.resolveDeletePath(id)
	if err != nil {
		return err
	}
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("auth filestore: delete failed: %w", err)
	}
	return nil
}

func (s *FileTokenStore) resolveDeletePath(id string) (string, error) {
	exactPath, fallbackJSONPath, err := cliproxyauth.ResolveDeleteAuthPath(id, s.baseDirSnapshot(), false)
	if err != nil {
		return "", fmt.Errorf("auth filestore: %w", err)
	}
	if cliproxyauth.AuthFileExistsNotDir(exactPath) || fallbackJSONPath == "" {
		return exactPath, nil
	}
	return fallbackJSONPath, nil
}

func (s *FileTokenStore) readAuthFiles(path, baseDir string) ([]*cliproxyauth.Auth, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	metadata := make(map[string]any)
	if err = json.Unmarshal(data, &metadata); err != nil {
		return nil, fmt.Errorf("unmarshal auth json: %w", err)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, errWeight
	}
	provider, _ := metadata["type"].(string)
	provider = strings.TrimSpace(provider)
	if strings.EqualFold(provider, "gemini") {
		return nil, nil
	}
	info, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	if parser := currentPluginAuthParser(); parser != nil {
		auths, handled, errParse := parsePluginAuthFile(parser, pluginapi.AuthParseRequest{
			Provider: provider,
			Path:     path,
			FileName: s.idFor(path, baseDir),
			RawJSON:  data,
		})
		if errParse != nil && strings.EqualFold(provider, "codex") {
			return nil, ErrCodexPluginParse
		}
		if errParse == nil && handled {
			auths = compactPluginAuths(auths)
			if len(auths) == 0 {
				return nil, nil
			}
			disabled, _ := metadata["disabled"].(bool)
			for index, auth := range auths {
				if auth == nil {
					continue
				}
				auth.PluginFileType = provider
				cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
				if len(auths) > 1 {
					cliproxyauth.MarkPluginVirtualAuth(auth, path, index)
				}
				auth.CreatedAt = info.ModTime()
				auth.UpdatedAt = info.ModTime()
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes[cliproxyauth.AttributePath] = path
				auth.Attributes[cliproxyauth.AttributeSource] = path
				auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile
				auth.Attributes[cliproxyauth.AttributePluginOwned] = "true"
				cliproxyauth.InheritFileAuthKind(auth, metadata)
				normalizePluginFileStoreAuthKind(auth)
				if disabled {
					auth.Disabled = true
					auth.Status = cliproxyauth.StatusDisabled
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any)
					}
					auth.Metadata["disabled"] = true
				}
				if p, ok := metadata["proxy_url"].(string); ok && auth.ProxyURL == "" {
					auth.ProxyURL = strings.TrimSpace(p)
				}
				if auth.Prefix == "" {
					auth.Prefix = credentialPrefix(metadata, true)
				}
				if errWeight := cliproxyauth.ApplyAuthWeightMetadata(auth, metadata); errWeight != nil {
					return nil, errWeight
				}
				cliproxyauth.ApplyAuthPriorityMetadata(auth, metadata)
				if _, inherited := auth.Attributes[cliproxyauth.AttributeFilePriority]; inherited {
					if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
						setter.SetMetadata(auth.Metadata)
					}
				}
				cliproxyauth.ApplyCustomHeadersFromMetadata(auth)
				if auth.LastRefreshedAt.IsZero() {
					if ts := auth.EffectiveLastRefreshedAt(); !ts.IsZero() {
						auth.LastRefreshedAt = ts
					} else if !cliproxyauth.IsPluginVirtualAuth(auth) {
						if ts, ok := cliproxyauth.LastRefreshTimestampFromMetadata(metadata); ok {
							auth.LastRefreshedAt = ts
						}
					}
				}
				auth.RecordCodexOuterBaseline()
			}
			return auths, nil
		}
	}
	if provider == "" {
		provider = "unknown"
	}
	info, errStat = os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	id := s.idFor(path, baseDir)
	proxyURL := ""
	if p, ok := metadata["proxy_url"].(string); ok {
		proxyURL = strings.TrimSpace(p)
	}
	lastRefreshedAt, _ := cliproxyauth.LastRefreshTimestampFromMetadata(metadata)
	auth := &cliproxyauth.Auth{
		ID:       id,
		Provider: provider,
		FileName: id,
		Label:    s.labelFor(metadata),
		Prefix:   credentialPrefix(metadata, false),
		ProxyURL: proxyURL,
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributePath:          path,
			cliproxyauth.AttributeSource:        path,
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata:         metadata,
		CreatedAt:        info.ModTime(),
		UpdatedAt:        info.ModTime(),
		LastRefreshedAt:  lastRefreshedAt,
		NextRefreshAfter: time.Time{},
	}
	if email, ok := metadata["email"].(string); ok && email != "" {
		auth.Attributes["email"] = email
	}
	if errApply := ApplyStoredAuthMetadata(auth, nil); errApply != nil {
		return nil, errApply
	}
	auth.RecordCodexOuterBaseline()
	return []*cliproxyauth.Auth{auth}, nil
}

// ApplyStoredAuthMetadata initializes a native credential before the watcher
// starts. Codex discovery already needs the same routing rules as file reloads.
func ApplyStoredAuthMetadata(auth *cliproxyauth.Auth, raw []byte) error {
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if kind := cliproxyauth.ResolveFileAuthKind(auth); kind != "" {
		auth.Attributes[cliproxyauth.AttributeAuthKind] = kind
	}
	if strings.EqualFold(auth.Provider, "codex") {
		// Remote stores load before the watcher. Give the registered parser
		// the same opportunity to claim the file before native discovery.
		if parser := currentPluginAuthParser(); raw != nil && parser != nil {
			path := auth.Attributes[cliproxyauth.AttributePath]
			_, handled, err := parsePluginAuthFile(parser, pluginapi.AuthParseRequest{
				Provider: auth.Provider, Path: path, FileName: filepath.Base(path), RawJSON: raw,
			})
			if err != nil {
				return ErrCodexPluginParse
			}
			if handled {
				auth.Attributes[cliproxyauth.AttributePluginOwned] = "true"
			}
		}
		if err := ApplyOAuthFileMetadata(auth, auth.Metadata, false); err != nil {
			return err
		}
		excluded, _ := ExtractExcludedModelsFromMetadata(auth.Metadata)
		ApplyAuthExcludedModelsMeta(auth, excluded, cliproxyauth.ResolveFileAuthKind(auth))
		return nil
	}
	cliproxyauth.ApplyCustomHeadersFromMetadata(auth)
	if auth.Metadata["disabled"] == true {
		auth.Disabled = true
		auth.Status = cliproxyauth.StatusDisabled
	}
	return nil
}

func (s *FileTokenStore) readAuthFile(path, baseDir string) (*cliproxyauth.Auth, error) {
	auths, errReadAuths := s.readAuthFiles(path, baseDir)
	if errReadAuths != nil || len(auths) == 0 {
		return nil, errReadAuths
	}
	return auths[0], nil
}

func parsePluginAuthFile(parser PluginAuthParser, req pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
	if parser == nil {
		return nil, false, nil
	}
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(context.Background(), req)
	}
	auth, handled, errParse := parser.ParseAuth(context.Background(), req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*cliproxyauth.Auth{auth}, true, nil
}

func normalizePluginFileStoreAuthKind(auth *cliproxyauth.Auth) {
	if auth == nil || auth.Attributes == nil {
		return
	}
	if kind := cliproxyauth.ResolveFileAuthKind(auth); kind != "" {
		auth.Attributes[cliproxyauth.AttributeAuthKind] = kind
	}
}

func compactPluginAuths(auths []*cliproxyauth.Auth) []*cliproxyauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

func (s *FileTokenStore) idFor(path, baseDir string) string {
	id := path
	if baseDir != "" {
		if rel, errRel := filepath.Rel(baseDir, path); errRel == nil && rel != "" {
			id = rel
		}
	}
	// On Windows, normalize ID casing to avoid duplicate auth entries caused by case-insensitive paths.
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}
	return id
}

func (s *FileTokenStore) resolveAuthPath(auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	if auth.Attributes != nil {
		if p := strings.TrimSpace(auth.Attributes["path"]); p != "" {
			return p, nil
		}
	}
	if fileName := strings.TrimSpace(auth.FileName); fileName != "" {
		fileName = cliproxyauth.EnsureAuthJSONFileName(fileName)
		if filepath.IsAbs(fileName) {
			return fileName, nil
		}
		if dir := s.baseDirSnapshot(); dir != "" {
			return filepath.Join(dir, fileName), nil
		}
		return fileName, nil
	}
	id := strings.TrimSpace(auth.ID)
	if id == "" {
		return "", fmt.Errorf("auth filestore: missing id")
	}
	id = cliproxyauth.EnsureAuthJSONFileName(id)
	if filepath.IsAbs(id) {
		return id, nil
	}
	dir := s.baseDirSnapshot()
	if dir == "" {
		return "", fmt.Errorf("auth filestore: directory not configured")
	}
	return filepath.Join(dir, id), nil
}

func (s *FileTokenStore) labelFor(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata["label"].(string); ok && v != "" {
		return v
	}
	if v, ok := metadata["email"].(string); ok && v != "" {
		return v
	}
	if project, ok := metadata["project_id"].(string); ok && project != "" {
		return project
	}
	return ""
}

func (s *FileTokenStore) baseDirSnapshot() string {
	s.dirLock.RLock()
	defer s.dirLock.RUnlock()
	return s.baseDir
}

func extractAccessToken(metadata map[string]any) string {
	if at, ok := metadata["access_token"].(string); ok {
		if v := strings.TrimSpace(at); v != "" {
			return v
		}
	}
	if tokenMap, ok := metadata["token"].(map[string]any); ok {
		if at, ok := tokenMap["access_token"].(string); ok {
			if v := strings.TrimSpace(at); v != "" {
				return v
			}
		}
	}
	return ""
}

// jsonEqual compares two JSON blobs by parsing them into Go objects and deep comparing.
func jsonEqual(a, b []byte) bool {
	var objA any
	var objB any
	if err := json.Unmarshal(a, &objA); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &objB); err != nil {
		return false
	}
	return deepEqualJSON(objA, objB)
}

func deepEqualJSON(a, b any) bool {
	switch valA := a.(type) {
	case map[string]any:
		valB, ok := b.(map[string]any)
		if !ok || len(valA) != len(valB) {
			return false
		}
		for key, subA := range valA {
			subB, ok1 := valB[key]
			if !ok1 || !deepEqualJSON(subA, subB) {
				return false
			}
		}
		return true
	case []any:
		sliceB, ok := b.([]any)
		if !ok || len(valA) != len(sliceB) {
			return false
		}
		for i := range valA {
			if !deepEqualJSON(valA[i], sliceB[i]) {
				return false
			}
		}
		return true
	case float64:
		valB, ok := b.(float64)
		if !ok {
			return false
		}
		return valA == valB
	case string:
		valB, ok := b.(string)
		if !ok {
			return false
		}
		return valA == valB
	case bool:
		valB, ok := b.(bool)
		if !ok {
			return false
		}
		return valA == valB
	case nil:
		return b == nil
	default:
		return false
	}
}
