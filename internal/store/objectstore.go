package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	objectStoreConfigKey  = "config/config.yaml"
	objectStoreAuthPrefix = "auths"
)

// ObjectStoreConfig captures configuration for the object storage-backed token store.
type ObjectStoreConfig struct {
	OptionalConfig bool
	Endpoint       string
	Bucket         string
	AccessKey      string
	SecretKey      string
	Region         string
	Prefix         string
	LocalRoot      string
	UseSSL         bool
	PathStyle      bool
	// AllowUnconditional enables single-instance compatibility mode for S3-compatible
	// backends that do not support conditional PUT headers (If-None-Match / If-Match).
	// When enabled, config uploads use unconditional PUT and the Codex refresh journal
	// falls back to a local file journal under the store workspace.
	AllowUnconditional bool
}

// ObjectTokenStore persists configuration and authentication metadata using an S3-compatible object storage backend.
// Files are mirrored to a local workspace so existing file-based flows continue to operate.
type ObjectTokenStore struct {
	client            *minio.Client
	cfg               ObjectStoreConfig
	spoolRoot         string
	configPath        string
	configMirror      remoteConfigMirror
	authDir           string
	mu                sync.Mutex
	putObjectFn       func(ctx context.Context, key string, data []byte, contentType string) error
	deleteObjectFn    func(ctx context.Context, key string) error
	refreshProbeMu    sync.Mutex
	refreshProbeReady bool
	refreshClaims     sync.Map
}

// NewObjectTokenStore initializes an object storage backed token store.
func NewObjectTokenStore(cfg ObjectStoreConfig) (*ObjectTokenStore, error) {
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	cfg.AccessKey = strings.TrimSpace(cfg.AccessKey)
	cfg.SecretKey = strings.TrimSpace(cfg.SecretKey)
	cfg.Prefix = strings.Trim(cfg.Prefix, "/")

	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("object store: endpoint is required")
	}
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("object store: bucket is required")
	}
	if cfg.AccessKey == "" {
		return nil, fmt.Errorf("object store: access key is required")
	}
	if cfg.SecretKey == "" {
		return nil, fmt.Errorf("object store: secret key is required")
	}

	root := strings.TrimSpace(cfg.LocalRoot)
	if root == "" {
		if cwd, err := os.Getwd(); err == nil {
			root = filepath.Join(cwd, "objectstore")
		} else {
			root = filepath.Join(os.TempDir(), "objectstore")
		}
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("object store: resolve spool directory: %w", err)
	}

	configDir := filepath.Join(absRoot, "config")
	authDir := filepath.Join(absRoot, "auths")

	if err = os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("object store: create config directory: %w", err)
	}
	if err = os.MkdirAll(authDir, 0o700); err != nil {
		return nil, fmt.Errorf("object store: create auth directory: %w", err)
	}

	options := &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: cfg.Region,
	}
	if cfg.PathStyle {
		options.BucketLookup = minio.BucketLookupPath
	}

	client, err := minio.New(cfg.Endpoint, options)
	if err != nil {
		return nil, fmt.Errorf("object store: create client: %w", err)
	}

	return &ObjectTokenStore{
		client:     client,
		cfg:        cfg,
		spoolRoot:  absRoot,
		configPath: filepath.Join(configDir, "config.yaml"),
		authDir:    authDir,
	}, nil
}

// SetBaseDir implements the optional interface used by authenticators; it is a no-op because
// the object store controls its own workspace.
func (s *ObjectTokenStore) SetBaseDir(string) {}

// ConfigPath returns the managed configuration file path inside the spool directory.
func (s *ObjectTokenStore) ConfigPath() string {
	if s == nil {
		return ""
	}
	return s.configPath
}

// AuthDir returns the local directory containing mirrored auth files.
func (s *ObjectTokenStore) AuthDir() string {
	if s == nil {
		return ""
	}
	return s.authDir
}

// Bootstrap ensures the target bucket exists and synchronizes data from the object storage backend.
func (s *ObjectTokenStore) Bootstrap(ctx context.Context, exampleConfigPath string) error {
	_, err := s.BootstrapConfig(ctx, exampleConfigPath)
	return err
}

// BootstrapConfig synchronizes the workspace and returns the winning config snapshot.
func (s *ObjectTokenStore) BootstrapConfig(ctx context.Context, exampleConfigPath string) (*config.Config, error) {
	if s == nil {
		return nil, fmt.Errorf("object store: not initialized")
	}
	if errEnsure := s.ensureBucket(ctx); errEnsure != nil {
		return nil, errEnsure
	}
	cfg, errConfig := s.syncConfigFromBucket(ctx, exampleConfigPath)
	if errConfig != nil {
		return nil, errConfig
	}
	if errAuth := s.syncAuthFromBucket(ctx); errAuth != nil {
		return nil, errAuth
	}
	return cfg, nil
}

// Save persists authentication metadata to disk and uploads it to the object storage backend.
func (s *ObjectTokenStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("object store: auth is nil")
	}
	cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
		return "", fmt.Errorf("object store: %w", errWeight)
	}

	origFileName := strings.TrimSpace(auth.FileName)
	path, err := s.resolveAuthPath(auth)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("object store: missing file path attribute for %s", auth.ID)
	}

	// Runtime updates must not recreate a disabled credential whose source file
	// was deliberately removed. Login and migration callers explicitly mark the
	// save when creating a missing disabled credential is intentional.
	if auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx) {
		if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
			return "", nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("object store: create auth directory: %w", err)
	}

	if handled, errCodex := cliproxyauth.StageCodexAuthFile(ctx, path, auth); handled {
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
			if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
				setter.SetMetadata(auth.Metadata)
			}
			if err = auth.Storage.SaveTokenToFile(path); err != nil {
				return "", err
			}
		case auth.Metadata != nil:
			auth.Metadata["disabled"] = auth.Disabled
			raw, errMarshal := json.Marshal(auth.Metadata)
			if errMarshal != nil {
				return "", fmt.Errorf("object store: marshal metadata: %w", errMarshal)
			}
			contentsMatch := false
			if existing, errRead := os.ReadFile(path); errRead == nil {
				contentsMatch = jsonEqual(existing, raw)
			} else if errRead != nil && !errors.Is(errRead, fs.ErrNotExist) {
				return "", fmt.Errorf("object store: read existing metadata: %w", errRead)
			}
			if !contentsMatch {
				tmp := path + ".tmp"
				if errWrite := os.WriteFile(tmp, raw, 0o600); errWrite != nil {
					return "", fmt.Errorf("object store: write temp auth file: %w", errWrite)
				}
				if errRename := os.Rename(tmp, path); errRename != nil {
					return "", fmt.Errorf("object store: rename auth file: %w", errRename)
				}
			}
		default:
			return "", fmt.Errorf("object store: nothing to persist for %s", auth.ID)
		}
	}

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributePath] = path
	auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceObjectStore

	if fileName := strings.TrimSpace(auth.FileName); fileName == "" {
		auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, s.authDir, auth.ID)
	} else if !filepath.IsAbs(fileName) && strings.HasSuffix(strings.ToLower(path), ".json") && !strings.HasSuffix(strings.ToLower(fileName), ".json") {
		auth.FileName = cliproxyauth.EnsureAuthJSONFileName(fileName)
	}

	if err = s.uploadAuth(ctx, path); err != nil {
		return "", err
	}
	auth.CommitCodexRefresh()
	if legacyPath := cliproxyauth.LegacyExtensionlessAuthPath(auth, path, s.authDir, origFileName); legacyPath != "" {
		remoteDeleted := true
		if s.client != nil || s.deleteObjectFn != nil {
			if errDelLegacy := s.deleteAuthObject(ctx, legacyPath); errDelLegacy != nil {
				remoteDeleted = false
				log.WithError(errDelLegacy).Warnf("object store: failed to remove legacy extensionless auth object %s", legacyPath)
			}
		}
		if remoteDeleted {
			_ = os.Remove(legacyPath)
		}
	}
	return path, nil
}

// List enumerates auth JSON files from the mirrored workspace.
func (s *ObjectTokenStore) List(_ context.Context) ([]*cliproxyauth.Auth, error) {
	dir := strings.TrimSpace(s.AuthDir())
	if dir == "" {
		return nil, fmt.Errorf("object store: auth directory not configured")
	}
	entries := make([]*cliproxyauth.Auth, 0, 32)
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
		auth, err := s.readAuthFile(path, dir)
		if err != nil {
			log.WithError(err).Warnf("object store: skip auth %s", path)
			return nil
		}
		if auth != nil {
			entries = append(entries, auth)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("object store: walk auth directory: %w", err)
	}
	return entries, nil
}

// Delete removes an auth file locally and remotely.
func (s *ObjectTokenStore) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("object store: id is empty")
	}
	path, err := s.resolveDeletePath(id)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("object store: delete auth file: %w", err)
	}
	if err = s.deleteAuthObject(ctx, path); err != nil {
		return err
	}
	return nil
}

// PersistAuthFiles uploads the provided auth files to the object storage backend.
func (s *ObjectTokenStore) PersistAuthFiles(ctx context.Context, _ string, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		abs := trimmed
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(s.authDir, trimmed)
		}
		if err := s.uploadAuth(ctx, abs); err != nil {
			return err
		}
	}
	return nil
}

// PersistConfig uploads the local configuration file to the object storage backend.
func (s *ObjectTokenStore) PersistConfig(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if errPersist := s.configMirror.persist(ctx, s.configPath, s.cfg.OptionalConfig, s.writeConfigVersion); errPersist != nil {
		return fmt.Errorf("object store: %w", errPersist)
	}
	return nil
}

func (s *ObjectTokenStore) ensureBucket(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.cfg.Bucket)
	if err != nil {
		return fmt.Errorf("object store: check bucket: %w", err)
	}
	if exists {
		return nil
	}
	if err = s.client.MakeBucket(ctx, s.cfg.Bucket, minio.MakeBucketOptions{Region: s.cfg.Region}); err != nil && minio.ToErrorResponse(err).Code != "BucketAlreadyOwnedByYou" {
		return fmt.Errorf("object store: create bucket: %w", err)
	}
	return nil
}

func (s *ObjectTokenStore) syncConfigFromBucket(ctx context.Context, example string) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, errSync := s.configMirror.sync(ctx, s.configPath, example, s.cfg.OptionalConfig, s.readConfigVersion, s.writeConfigVersion)
	if errSync != nil {
		return nil, fmt.Errorf("object store: synchronize config: %w", errSync)
	}
	return cfg, nil
}

func (s *ObjectTokenStore) readConfigVersion(ctx context.Context) (_ *remoteConfigVersion, err error) {
	core := minio.Core{Client: s.client}
	body, _, headers, errGet := core.GetObject(ctx, s.cfg.Bucket, s.prefixedKey(objectStoreConfigKey), minio.GetObjectOptions{})
	if isObjectNotFound(errGet) {
		return nil, nil
	}
	if errGet != nil {
		return nil, fmt.Errorf("fetch config: %w", errGet)
	}
	defer func() { err = errors.Join(err, body.Close()) }()
	etag, errETag := objectConfigETag(headers.Get("ETag"))
	if errETag != nil && !s.cfg.AllowUnconditional {
		return nil, errETag
	}
	data, errRead := io.ReadAll(body)
	if errRead != nil {
		return nil, fmt.Errorf("read config response: %w", errRead)
	}
	return &remoteConfigVersion{data: data, etag: etag}, nil
}

func objectConfigETag(value string) (string, error) {
	etag := strings.TrimSpace(value)
	if len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"' {
		etag = etag[1 : len(etag)-1]
	} else if strings.HasPrefix(etag, "W/") {
		etag = ""
	}
	if etag == "" || strings.ContainsAny(etag, "\" \t") {
		return "", errors.New("config response requires a nonempty strong ETag")
	}
	// Always quote the value so If-Match never uses a wildcard.
	return "\"" + etag + "\"", nil
}

func (s *ObjectTokenStore) writeConfigVersion(ctx context.Context, previous *remoteConfigVersion, data []byte) (_ *remoteConfigVersion, err error) {
	headers := make(http.Header)
	if !s.cfg.AllowUnconditional {
		if previous == nil {
			// The SDK's SetMatchETagExcept quotes the wildcard as a literal ETag.
			headers.Set("If-None-Match", "*")
		} else {
			headers.Set("If-Match", previous.etag)
		}
	}
	headers.Set("Content-Type", "application/x-yaml")
	resp, errDo := s.singleAttemptObjectRequest(ctx, http.MethodPut, s.prefixedKey(objectStoreConfigKey), headers, data)
	if errDo != nil {
		// Request errors may include the presigned URL, which must not be logged.
		return nil, errors.Join(errors.New("config upload outcome unknown"), ctx.Err())
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			err = errors.Join(err, errClose)
		}
	}()
	if !s.cfg.AllowUnconditional && (resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict) {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if !s.cfg.AllowUnconditional && resp.StatusCode == http.StatusBadRequest {
			return nil, fmt.Errorf("config upload returned HTTP %d (backend may not support S3 conditional PUT; for single-instance deployments set OBJECTSTORE_ALLOW_UNCONDITIONAL=true)", resp.StatusCode)
		}
		return nil, fmt.Errorf("config upload returned HTTP %d", resp.StatusCode)
	}
	// A subsequent GET could return another writer's version, not this PUT's.
	etag, errETag := objectConfigETag(resp.Header.Get("ETag"))
	if errETag != nil {
		if s.cfg.AllowUnconditional {
			return &remoteConfigVersion{data: data}, nil
		}
		return nil, fmt.Errorf("config upload succeeded but the version is unknown: %w", errETag)
	}
	return &remoteConfigVersion{data: data, etag: etag}, nil
}

func (s *ObjectTokenStore) syncAuthFromBucket(ctx context.Context) error {
	// NOTE: We intentionally do NOT use os.RemoveAll here.
	// Wiping the directory triggers file watcher delete events, which then
	// propagate deletions to the remote object store (race condition).
	// Instead, we just ensure the directory exists and overwrite files incrementally.
	if err := os.MkdirAll(s.authDir, 0o700); err != nil {
		return fmt.Errorf("object store: create auth directory: %w", err)
	}

	prefix := s.prefixedKey(objectStoreAuthPrefix + "/")
	objectCh := s.client.ListObjects(ctx, s.cfg.Bucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})
	for object := range objectCh {
		if object.Err != nil {
			return fmt.Errorf("object store: list auth objects: %w", object.Err)
		}
		rel := strings.TrimPrefix(object.Key, prefix)
		if rel == "" || strings.HasSuffix(rel, "/") {
			continue
		}
		relPath := filepath.FromSlash(rel)
		if filepath.IsAbs(relPath) {
			log.WithField("key", object.Key).Warn("object store: skip auth outside mirror")
			continue
		}
		cleanRel := filepath.Clean(relPath)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
			log.WithField("key", object.Key).Warn("object store: skip auth outside mirror")
			continue
		}
		local := filepath.Join(s.authDir, cleanRel)
		if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
			return fmt.Errorf("object store: prepare auth subdir: %w", err)
		}
		reader, errGet := s.client.GetObject(ctx, s.cfg.Bucket, object.Key, minio.GetObjectOptions{})
		if errGet != nil {
			return fmt.Errorf("object store: download auth %s: %w", object.Key, errGet)
		}
		data, errRead := io.ReadAll(reader)
		_ = reader.Close()
		if errRead != nil {
			return fmt.Errorf("object store: read auth %s: %w", object.Key, errRead)
		}
		if errWrite := os.WriteFile(local, data, 0o600); errWrite != nil {
			return fmt.Errorf("object store: write auth %s: %w", local, errWrite)
		}
	}
	return nil
}

func (s *ObjectTokenStore) uploadAuth(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	rel, err := filepath.Rel(s.authDir, path)
	if err != nil {
		return fmt.Errorf("object store: resolve auth relative path: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s.deleteAuthObject(ctx, path)
		}
		return fmt.Errorf("object store: read auth file: %w", err)
	}
	if len(data) == 0 {
		return s.deleteAuthObject(ctx, path)
	}
	key := objectStoreAuthPrefix + "/" + filepath.ToSlash(rel)
	if !s.cfg.AllowUnconditional {
		if _, expected := cliproxyauth.PersistExpectedTokens(ctx); expected {
			return s.putAuthIfUnrotated(ctx, key, path, data)
		}
	}
	return s.putObject(ctx, key, data, "application/json")
}

// putAuthIfUnrotated uploads the credential only while the object still holds
// the expected refresh and access tokens, or creates it when absent. The PUT is conditional
// on the ETag read, so a refresh written by another instance between the read
// and the write fails with 412 instead of being replaced. A backend that ignores
// If-Match falls back to last-writer-wins for that window. When the write is
// skipped, the local mirror is restored from the stored object.
func (s *ObjectTokenStore) putAuthIfUnrotated(ctx context.Context, key, path string, data []byte) (err error) {
	fullKey := s.prefixedKey(key)
	current, errRead := s.readAuthVersion(ctx, fullKey)
	if errRead != nil {
		return fmt.Errorf("object store: read auth %s: %w", fullKey, errRead)
	}
	headers := make(http.Header)
	if current == nil {
		// The SDK's SetMatchETagExcept quotes the wildcard as a literal ETag.
		headers.Set("If-None-Match", "*")
	} else {
		if cliproxyauth.IsStaleRefreshWrite(ctx, current.data) {
			return s.restoreStaleAuthMirror(path, current.data)
		}
		headers.Set("If-Match", current.etag)
	}
	headers.Set("Content-Type", "application/json")
	resp, errDo := s.singleAttemptObjectRequest(ctx, http.MethodPut, fullKey, headers, data)
	if errDo != nil {
		// Request errors may include the presigned URL, which must not be logged.
		return errors.Join(fmt.Errorf("object store: auth upload outcome unknown for %s", fullKey), ctx.Err())
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			err = errors.Join(err, errClose)
		}
	}()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		latest, errLatest := s.readAuthVersion(ctx, fullKey)
		if errLatest != nil || latest == nil {
			return errors.Join(cliproxyauth.ErrStaleCredentialWrite, errLatest)
		}
		return s.restoreStaleAuthMirror(path, latest.data)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("object store: auth upload returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// restoreStaleAuthMirror replaces the local mirror with the stored object and
// reports the skipped write.
func (s *ObjectTokenStore) restoreStaleAuthMirror(path string, stored []byte) error {
	if errWrite := misc.WriteFileAtomic(path, stored, 0o600); errWrite != nil {
		return errors.Join(cliproxyauth.ErrStaleCredentialWrite, fmt.Errorf("object store: restore auth mirror: %w", errWrite))
	}
	return cliproxyauth.ErrStaleCredentialWrite
}

func (s *ObjectTokenStore) readAuthVersion(ctx context.Context, fullKey string) (_ *remoteConfigVersion, err error) {
	core := minio.Core{Client: s.client}
	body, _, headers, errGet := core.GetObject(ctx, s.cfg.Bucket, fullKey, minio.GetObjectOptions{})
	if isObjectNotFound(errGet) {
		return nil, nil
	}
	if errGet != nil {
		return nil, errGet
	}
	defer func() { err = errors.Join(err, body.Close()) }()
	etag, errETag := objectConfigETag(headers.Get("ETag"))
	if errETag != nil {
		return nil, errETag
	}
	data, errReadBody := io.ReadAll(body)
	if errReadBody != nil {
		return nil, errReadBody
	}
	return &remoteConfigVersion{data: data, etag: etag}, nil
}

func (s *ObjectTokenStore) deleteAuthObject(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	rel, err := filepath.Rel(s.authDir, path)
	if err != nil {
		return fmt.Errorf("object store: resolve auth relative path: %w", err)
	}
	key := objectStoreAuthPrefix + "/" + filepath.ToSlash(rel)
	return s.deleteObject(ctx, key)
}

func (s *ObjectTokenStore) putObject(ctx context.Context, key string, data []byte, contentType string) error {
	if s.putObjectFn != nil {
		return s.putObjectFn(ctx, key, data, contentType)
	}
	if len(data) == 0 {
		return s.deleteObject(ctx, key)
	}
	if s.client == nil {
		return fmt.Errorf("object store: client not configured")
	}
	fullKey := s.prefixedKey(key)
	reader := bytes.NewReader(data)
	_, err := s.client.PutObject(ctx, s.cfg.Bucket, fullKey, reader, int64(len(data)), minio.PutObjectOptions{
		ContentType: contentType,
	})
	if err != nil {
		return fmt.Errorf("object store: put object %s: %w", fullKey, err)
	}
	return nil
}

func (s *ObjectTokenStore) deleteObject(ctx context.Context, key string) error {
	if s.deleteObjectFn != nil {
		return s.deleteObjectFn(ctx, key)
	}
	if s.client == nil {
		return fmt.Errorf("object store: client not configured")
	}
	fullKey := s.prefixedKey(key)
	err := s.client.RemoveObject(ctx, s.cfg.Bucket, fullKey, minio.RemoveObjectOptions{})
	if err != nil {
		if isObjectNotFound(err) {
			return nil
		}
		return fmt.Errorf("object store: delete object %s: %w", fullKey, err)
	}
	return nil
}

func (s *ObjectTokenStore) prefixedKey(key string) string {
	key = strings.TrimLeft(key, "/")
	if s.cfg.Prefix == "" {
		return key
	}
	return strings.TrimLeft(s.cfg.Prefix+"/"+key, "/")
}

func (s *ObjectTokenStore) resolveAuthPath(auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("object store: auth is nil")
	}
	if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes["path"]); path != "" {
			if filepath.IsAbs(path) {
				return path, nil
			}
			return filepath.Join(s.authDir, path), nil
		}
	}
	fileName := strings.TrimSpace(auth.FileName)
	if fileName == "" {
		fileName = strings.TrimSpace(auth.ID)
	}
	if fileName == "" {
		return "", fmt.Errorf("object store: auth %s missing filename", auth.ID)
	}
	if !strings.HasSuffix(strings.ToLower(fileName), ".json") {
		fileName += ".json"
	}
	return filepath.Join(s.authDir, fileName), nil
}

func (s *ObjectTokenStore) resolveDeletePath(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("object store: id is empty")
	}
	var exactPath string
	if filepath.IsAbs(id) {
		exactPath = id
	} else {
		// Treat any non-absolute id (including nested like "team/foo") as relative to the mirror authDir.
		// Normalize separators and guard against path traversal.
		clean := filepath.Clean(filepath.FromSlash(id))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("object store: invalid auth identifier %s", id)
		}
		exactPath = filepath.Join(s.authDir, clean)
	}
	fallbackJSONPath := cliproxyauth.EnsureAuthJSONFileName(exactPath)
	if cliproxyauth.AuthFileExistsNotDir(exactPath) || fallbackJSONPath == "" || fallbackJSONPath == exactPath {
		return exactPath, nil
	}
	return fallbackJSONPath, nil
}

func (s *ObjectTokenStore) readAuthFile(path, baseDir string) (*cliproxyauth.Auth, error) {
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
	provider := strings.TrimSpace(valueAsString(metadata["type"]))
	if provider == "" {
		provider = "unknown"
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat auth file: %w", err)
	}
	rel, errRel := filepath.Rel(baseDir, path)
	if errRel != nil {
		rel = filepath.Base(path)
	}
	rel = normalizeAuthID(rel)
	attr := map[string]string{
		cliproxyauth.AttributePath:          path,
		cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceObjectStore,
	}
	if email := strings.TrimSpace(valueAsString(metadata["email"])); email != "" {
		attr["email"] = email
	}
	lastRefreshedAt, _ := cliproxyauth.LastRefreshTimestampFromMetadata(metadata)
	auth := &cliproxyauth.Auth{
		ID:               rel,
		Provider:         provider,
		FileName:         rel,
		Label:            labelFor(metadata),
		Status:           cliproxyauth.StatusActive,
		Attributes:       attr,
		Metadata:         metadata,
		CreatedAt:        info.ModTime(),
		UpdatedAt:        info.ModTime(),
		LastRefreshedAt:  lastRefreshedAt,
		NextRefreshAfter: time.Time{},
	}
	if kind := cliproxyauth.ResolveFileAuthKind(auth); kind != "" {
		auth.Attributes[cliproxyauth.AttributeAuthKind] = kind
	}
	cliproxyauth.ApplyCustomHeadersFromMetadata(auth)
	if disabled, ok := metadata["disabled"].(bool); ok && disabled {
		auth.Disabled = true
		auth.Status = cliproxyauth.StatusDisabled
	}
	auth.RecordCodexOuterBaseline()
	return auth, nil
}

func isObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == http.StatusNotFound {
		return true
	}
	switch resp.Code {
	case "NoSuchKey", "NotFound", "NoSuchBucket":
		return true
	}
	return false
}
