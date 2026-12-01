package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	defaultConfigTable   = "config_store"
	defaultAuthTable     = "auth_store"
	defaultCooldownTable = "cooldown_store"
	defaultConfigKey     = "config"
)

// PostgresStoreConfig captures configuration required to initialize a Postgres-backed store.
type PostgresStoreConfig struct {
	OptionalConfig bool
	DSN            string
	Schema         string
	ConfigTable    string
	AuthTable      string
	CooldownTable  string
	SpoolDir       string
}

// PostgresStore persists configuration and authentication metadata using PostgreSQL as backend
// while mirroring data to a local workspace so existing file-based workflows continue to operate.
type PostgresStore struct {
	db                 *sql.DB
	cfg                PostgresStoreConfig
	spoolRoot          string
	configPath         string
	configMirror       remoteConfigMirror
	authDir            string
	cooldownStore      *postgresCooldownStateStore
	mu                 sync.Mutex
	persistAuthFn      func(ctx context.Context, relID string, data []byte) error
	deleteAuthFn       func(ctx context.Context, relID string) (int64, error)
	refreshSchemaMu    sync.Mutex
	refreshSchemaReady bool
	refreshClaims      sync.Map
}

// NewPostgresStore establishes a connection to PostgreSQL and prepares the local workspace.
func NewPostgresStore(ctx context.Context, cfg PostgresStoreConfig) (*PostgresStore, error) {
	trimmedDSN := strings.TrimSpace(cfg.DSN)
	if trimmedDSN == "" {
		return nil, fmt.Errorf("postgres store: DSN is required")
	}
	cfg.DSN = trimmedDSN
	if cfg.ConfigTable == "" {
		cfg.ConfigTable = defaultConfigTable
	}
	if cfg.AuthTable == "" {
		cfg.AuthTable = defaultAuthTable
	}
	if cfg.CooldownTable == "" {
		cfg.CooldownTable = defaultCooldownTable
	}

	spoolRoot := strings.TrimSpace(cfg.SpoolDir)
	if spoolRoot == "" {
		if cwd, err := os.Getwd(); err == nil {
			spoolRoot = filepath.Join(cwd, "pgstore")
		} else {
			spoolRoot = filepath.Join(os.TempDir(), "pgstore")
		}
	}
	absSpool, err := filepath.Abs(spoolRoot)
	if err != nil {
		return nil, fmt.Errorf("postgres store: resolve spool directory: %w", err)
	}
	configDir := filepath.Join(absSpool, "config")
	authDir := filepath.Join(absSpool, "auths")
	if err = os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("postgres store: create config directory: %w", err)
	}
	if err = os.MkdirAll(authDir, 0o700); err != nil {
		return nil, fmt.Errorf("postgres store: create auth directory: %w", err)
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("postgres store: open database connection: %w", err)
	}
	if err = db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres store: ping database: %w", err)
	}

	store := &PostgresStore{
		db:         db,
		cfg:        cfg,
		spoolRoot:  absSpool,
		configPath: filepath.Join(configDir, "config.yaml"),
		authDir:    authDir,
	}
	store.cooldownStore = &postgresCooldownStateStore{store: store}
	return store, nil
}

// Close releases the underlying database connection.
func (s *PostgresStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// EnsureSchema creates the required tables (and schema when provided).
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("postgres store: not initialized")
	}
	// PostgreSQL's IF NOT EXISTS does not serialize simultaneous CREATEs.
	tx, errBegin := s.db.BeginTx(ctx, nil)
	if errBegin != nil {
		return fmt.Errorf("postgres store: begin schema initialization: %w", errBegin)
	}
	defer func() {
		if errRollback := tx.Rollback(); errRollback != nil && !errors.Is(errRollback, sql.ErrTxDone) {
			log.Warnf("postgres store: rollback schema initialization: %v", errRollback)
		}
	}()
	if _, errLock := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext('cliproxyapi:store-schema')::bigint)"); errLock != nil {
		return fmt.Errorf("postgres store: lock schema initialization: %w", errLock)
	}
	if schema := strings.TrimSpace(s.cfg.Schema); schema != "" {
		query := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", quoteIdentifier(schema))
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("postgres store: create schema: %w", err)
		}
	}
	configTable := s.fullTableName(s.cfg.ConfigTable)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			id TEXT PRIMARY KEY,
			content TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`, configTable)); err != nil {
		return fmt.Errorf("postgres store: create config table: %w", err)
	}
	authTable := s.fullTableName(s.cfg.AuthTable)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			id TEXT PRIMARY KEY,
			content JSONB NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`, authTable)); err != nil {
		return fmt.Errorf("postgres store: create auth table: %w", err)
	}
	cooldownTable := s.fullTableName(s.cfg.CooldownTable)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			auth_id TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			content JSONB NOT NULL,
			deleted BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (auth_id, model)
		)
	`, cooldownTable)); err != nil {
		return fmt.Errorf("postgres store: create cooldown table: %w", err)
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return fmt.Errorf("postgres store: commit schema initialization: %w", errCommit)
	}
	return s.ensureRefreshSchema(ctx)
}

// Bootstrap synchronizes configuration and auth records between PostgreSQL and the local workspace.
func (s *PostgresStore) Bootstrap(ctx context.Context, exampleConfigPath string) error {
	_, err := s.BootstrapConfig(ctx, exampleConfigPath)
	return err
}

// BootstrapConfig synchronizes the workspace and returns the winning config snapshot.
func (s *PostgresStore) BootstrapConfig(ctx context.Context, exampleConfigPath string) (*config.Config, error) {
	if errEnsure := s.EnsureSchema(ctx); errEnsure != nil {
		return nil, errEnsure
	}
	cfg, errConfig := s.syncConfigFromDatabase(ctx, exampleConfigPath)
	if errConfig != nil {
		return nil, errConfig
	}
	if errAuth := s.syncAuthFromDatabase(ctx); errAuth != nil {
		return nil, errAuth
	}
	return cfg, nil
}

// ConfigPath returns the managed configuration file path inside the spool directory.
func (s *PostgresStore) ConfigPath() string {
	if s == nil {
		return ""
	}
	return s.configPath
}

// AuthDir returns the local directory containing mirrored auth files.
func (s *PostgresStore) AuthDir() string {
	if s == nil {
		return ""
	}
	return s.authDir
}

// WorkDir exposes the root spool directory used for mirroring.
func (s *PostgresStore) WorkDir() string {
	if s == nil {
		return ""
	}
	return s.spoolRoot
}

// SetBaseDir implements the optional interface used by authenticators; it is a no-op because
// the Postgres-backed store controls its own workspace.
func (s *PostgresStore) SetBaseDir(string) {}

// Save persists authentication metadata to disk and PostgreSQL.
func (s *PostgresStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("postgres store: auth is nil")
	}
	cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
		return "", fmt.Errorf("postgres store: %w", errWeight)
	}

	origFileName := strings.TrimSpace(auth.FileName)
	path, err := s.resolveAuthPath(auth)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("postgres store: missing file path attribute for %s", auth.ID)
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
		return "", fmt.Errorf("postgres store: create auth directory: %w", err)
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
				return "", fmt.Errorf("postgres store: marshal metadata: %w", errMarshal)
			}
			contentsMatch := false
			if existing, errRead := os.ReadFile(path); errRead == nil {
				contentsMatch = jsonEqual(existing, raw)
			} else if errRead != nil && !errors.Is(errRead, fs.ErrNotExist) {
				return "", fmt.Errorf("postgres store: read existing metadata: %w", errRead)
			}
			if !contentsMatch {
				tmp := path + ".tmp"
				if errWrite := os.WriteFile(tmp, raw, 0o600); errWrite != nil {
					return "", fmt.Errorf("postgres store: write temp auth file: %w", errWrite)
				}
				if errRename := os.Rename(tmp, path); errRename != nil {
					return "", fmt.Errorf("postgres store: rename auth file: %w", errRename)
				}
			}
		default:
			return "", fmt.Errorf("postgres store: nothing to persist for %s", auth.ID)
		}
	}

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributePath] = path
	auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourcePostgres

	if fileName := strings.TrimSpace(auth.FileName); fileName == "" {
		auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, s.authDir, auth.ID)
	} else if !filepath.IsAbs(fileName) && strings.HasSuffix(strings.ToLower(path), ".json") && !strings.HasSuffix(strings.ToLower(fileName), ".json") {
		auth.FileName = cliproxyauth.EnsureAuthJSONFileName(fileName)
	}

	relID, err := s.relativeAuthID(path)
	if err != nil {
		return "", err
	}
	if err = s.upsertAuthRecord(ctx, relID, path); err != nil {
		if errors.Is(err, cliproxyauth.ErrStaleCredentialWrite) {
			// The mirror now holds the skipped content; restore the stored record.
			if errRestore := s.restoreAuthMirror(ctx, relID, path); errRestore != nil {
				return "", errors.Join(err, errRestore)
			}
		}
		return "", err
	}
	auth.CommitCodexRefresh()
	if legacyPath := cliproxyauth.LegacyExtensionlessAuthPath(auth, path, s.authDir, origFileName); legacyPath != "" {
		remoteDeleted := true
		if s.db != nil || s.deleteAuthFn != nil {
			if legacyRelID, errLegacyRel := s.relativeAuthID(legacyPath); errLegacyRel == nil && legacyRelID != "" && legacyRelID != relID {
				if errDelLegacy := s.deleteAuthRecord(ctx, legacyRelID); errDelLegacy != nil {
					remoteDeleted = false
					log.WithError(errDelLegacy).Warnf("postgres store: failed to remove legacy extensionless auth record %s", legacyRelID)
				}
			}
		}
		if remoteDeleted {
			_ = os.Remove(legacyPath)
		}
	} else if s.db != nil || s.deleteAuthFn != nil {
		// Clean up a matching DB-only legacy extensionless row when no local mirror file exists.
		if candPath := cliproxyauth.LegacyExtensionlessCandidatePath(auth, path, s.authDir, origFileName); candPath != "" && !cliproxyauth.AuthFileExistsNotDir(candPath) {
			if legacyRelID, errLegacyRel := s.relativeAuthID(candPath); errLegacyRel == nil && legacyRelID != "" && legacyRelID != relID {
				if errDelLegacy := s.deleteMatchingLegacyAuthRecord(ctx, legacyRelID, cliproxyauth.ExpectedAuthProvider(auth)); errDelLegacy != nil {
					log.WithError(errDelLegacy).Warnf("postgres store: failed to remove legacy extensionless auth record %s", legacyRelID)
				}
			}
		}
	}
	return path, nil
}

// List enumerates all auth records stored in PostgreSQL.
func (s *PostgresStore) List(ctx context.Context) ([]*cliproxyauth.Auth, error) {
	query := fmt.Sprintf("SELECT id, content, created_at, updated_at FROM %s ORDER BY id", s.fullTableName(s.cfg.AuthTable))
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("postgres store: list auth: %w", err)
	}
	defer rows.Close()

	auths := make([]*cliproxyauth.Auth, 0, 32)
	for rows.Next() {
		var (
			id        string
			payload   string
			createdAt time.Time
			updatedAt time.Time
		)
		if err = rows.Scan(&id, &payload, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("postgres store: scan auth row: %w", err)
		}
		path, errPath := s.absoluteAuthPath(id)
		if errPath != nil {
			log.WithError(errPath).Warnf("postgres store: skipping auth %s outside spool", id)
			continue
		}
		metadata := make(map[string]any)
		if err = json.Unmarshal([]byte(payload), &metadata); err != nil {
			log.WithError(err).Warnf("postgres store: skipping auth %s with invalid json", id)
			continue
		}
		cliproxyauth.NormalizeCredentialMetadata(metadata)
		if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
			log.WithError(errWeight).Warnf("postgres store: skipping auth %s with invalid weight", id)
			continue
		}
		provider := strings.TrimSpace(valueAsString(metadata["type"]))
		if provider == "" {
			provider = "unknown"
		}
		attr := map[string]string{
			cliproxyauth.AttributePath:          path,
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourcePostgres,
		}
		if email := strings.TrimSpace(valueAsString(metadata["email"])); email != "" {
			attr["email"] = email
		}
		lastRefreshedAt, _ := cliproxyauth.LastRefreshTimestampFromMetadata(metadata)
		auth := &cliproxyauth.Auth{
			ID:               normalizeAuthID(id),
			Provider:         provider,
			FileName:         normalizeAuthID(id),
			Label:            labelFor(metadata),
			Status:           cliproxyauth.StatusActive,
			Attributes:       attr,
			Metadata:         metadata,
			CreatedAt:        createdAt,
			UpdatedAt:        updatedAt,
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
		auths = append(auths, auth)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres store: iterate auth rows: %w", err)
	}
	return auths, nil
}

// Delete removes an auth file and the corresponding database record.
func (s *PostgresStore) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("postgres store: id is empty")
	}
	exactPath, fallbackJSONPath, err := cliproxyauth.ResolveDeleteAuthPath(id, s.authDir, false)
	if err != nil {
		return fmt.Errorf("postgres store: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if cliproxyauth.AuthFileExistsNotDir(exactPath) || fallbackJSONPath == "" {
		if errRemove := os.Remove(exactPath); errRemove != nil && !errors.Is(errRemove, fs.ErrNotExist) {
			return fmt.Errorf("postgres store: delete auth file: %w", errRemove)
		}
		relID, errRel := s.relativeAuthID(exactPath)
		if errRel != nil {
			return errRel
		}
		return s.deleteAuthRecord(ctx, relID)
	}

	exactRelID, errExactRel := s.relativeAuthID(exactPath)
	if errExactRel != nil {
		return errExactRel
	}
	affected, errExactDel := s.deleteAuthRecordAffected(ctx, exactRelID)
	if errExactDel != nil {
		return errExactDel
	}
	if affected > 0 {
		return nil
	}

	if errRemove := os.Remove(fallbackJSONPath); errRemove != nil && !errors.Is(errRemove, fs.ErrNotExist) {
		return fmt.Errorf("postgres store: delete auth file: %w", errRemove)
	}
	fallbackRelID, errFallbackRel := s.relativeAuthID(fallbackJSONPath)
	if errFallbackRel != nil {
		return errFallbackRel
	}
	return s.deleteAuthRecord(ctx, fallbackRelID)
}

// PersistAuthFiles stores the provided auth file changes in PostgreSQL.
func (s *PostgresStore) PersistAuthFiles(ctx context.Context, _ string, paths ...string) error {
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
		relID, err := s.relativeAuthID(trimmed)
		if err != nil {
			// Attempt to resolve absolute path under authDir.
			abs := trimmed
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(s.authDir, trimmed)
			}
			relID, err = s.relativeAuthID(abs)
			if err != nil {
				log.WithError(err).Warnf("postgres store: ignoring auth path %s", trimmed)
				continue
			}
			trimmed = abs
		}
		if err = s.syncAuthFile(ctx, relID, trimmed); err != nil {
			return err
		}
	}
	return nil
}

// PersistConfig mirrors the local configuration file to PostgreSQL.
func (s *PostgresStore) PersistConfig(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if errPersist := s.configMirror.persist(ctx, s.configPath, s.cfg.OptionalConfig, s.writeConfigVersion); errPersist != nil {
		return fmt.Errorf("postgres store: %w", errPersist)
	}
	return nil
}

// syncConfigFromDatabase mirrors the winning config or conditionally seeds the database.
func (s *PostgresStore) syncConfigFromDatabase(ctx context.Context, example string) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, errSync := s.configMirror.sync(ctx, s.configPath, example, s.cfg.OptionalConfig, s.readConfigVersion, s.writeConfigVersion)
	if errSync != nil {
		return nil, fmt.Errorf("postgres store: synchronize config: %w", errSync)
	}
	return cfg, nil
}

func (s *PostgresStore) readConfigVersion(ctx context.Context) (*remoteConfigVersion, error) {
	query := fmt.Sprintf("SELECT content FROM %s WHERE id = $1", s.fullTableName(s.cfg.ConfigTable))
	var content string
	err := s.db.QueryRowContext(ctx, query, defaultConfigKey).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &remoteConfigVersion{data: []byte(content)}, nil
}

func (s *PostgresStore) writeConfigVersion(ctx context.Context, previous *remoteConfigVersion, data []byte) (*remoteConfigVersion, error) {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("PostgreSQL TEXT requires UTF-8 config without NUL bytes; save the YAML as UTF-8")
	}
	table := s.fullTableName(s.cfg.ConfigTable)
	var result sql.Result
	var err error
	if previous == nil {
		result, err = s.db.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO %s (id, content) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING
		`, table), defaultConfigKey, string(data))
	} else {
		result, err = s.db.ExecContext(ctx, fmt.Sprintf(`
			UPDATE %s SET content = $2, updated_at = NOW() WHERE id = $1 AND content COLLATE "C" = $3
		`, table), defaultConfigKey, string(data), string(previous.data))
	}
	if err != nil {
		return nil, err
	}
	rows, errRows := result.RowsAffected()
	if errRows != nil || rows != 1 {
		return nil, errRows
	}
	return &remoteConfigVersion{data: data}, nil
}

// syncAuthFromDatabase populates the local auth directory from PostgreSQL data.
func (s *PostgresStore) syncAuthFromDatabase(ctx context.Context) error {
	query := fmt.Sprintf("SELECT id, content FROM %s", s.fullTableName(s.cfg.AuthTable))
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("postgres store: load auth from database: %w", err)
	}
	defer rows.Close()

	if err = os.RemoveAll(s.authDir); err != nil {
		return fmt.Errorf("postgres store: reset auth directory: %w", err)
	}
	if err = os.MkdirAll(s.authDir, 0o700); err != nil {
		return fmt.Errorf("postgres store: recreate auth directory: %w", err)
	}

	for rows.Next() {
		var (
			id      string
			payload string
		)
		if err = rows.Scan(&id, &payload); err != nil {
			return fmt.Errorf("postgres store: scan auth row: %w", err)
		}
		path, errPath := s.absoluteAuthPath(id)
		if errPath != nil {
			log.WithError(errPath).Warnf("postgres store: skipping auth %s outside spool", id)
			continue
		}
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("postgres store: create auth subdir: %w", err)
		}
		if err = os.WriteFile(path, []byte(payload), 0o600); err != nil {
			return fmt.Errorf("postgres store: write auth file: %w", err)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("postgres store: iterate auth rows: %w", err)
	}
	return nil
}

func (s *PostgresStore) syncAuthFile(ctx context.Context, relID, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s.deleteAuthRecord(ctx, relID)
		}
		return fmt.Errorf("postgres store: read auth file: %w", err)
	}
	if len(data) == 0 {
		return s.deleteAuthRecord(ctx, relID)
	}
	return s.persistAuth(ctx, relID, data)
}

func (s *PostgresStore) upsertAuthRecord(ctx context.Context, relID, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("postgres store: read auth file: %w", err)
	}
	if len(data) == 0 {
		return s.deleteAuthRecord(ctx, relID)
	}
	return s.persistAuth(ctx, relID, data)
}

func (s *PostgresStore) persistAuth(ctx context.Context, relID string, data []byte) error {
	if s.persistAuthFn != nil {
		return s.persistAuthFn(ctx, relID, data)
	}
	if s.db == nil {
		return fmt.Errorf("postgres store: database not configured")
	}
	jsonPayload := json.RawMessage(data)
	if expected, ok := cliproxyauth.PersistExpectedTokens(ctx); ok {
		return s.persistAuthIfUnrotated(ctx, relID, jsonPayload, expected)
	}
	query := fmt.Sprintf(`
		INSERT INTO %s (id, content, created_at, updated_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (id)
		DO UPDATE SET content = EXCLUDED.content, updated_at = NOW()
	`, s.fullTableName(s.cfg.AuthTable))
	if _, err := s.db.ExecContext(ctx, query, relID, jsonPayload); err != nil {
		return fmt.Errorf("postgres store: upsert auth record: %w", err)
	}
	return nil
}

// persistAuthIfUnrotated writes the record only while the stored refresh and
// access tokens are still the expected ones, or creates it when no row exists.
// Tokens resolve from their snake_case keys with the legacy camelCase fallback,
// as cliproxyauth.IsStaleRefreshWrite reads them.
// Both statements are single-row atomic, so a refresh committed by another
// instance is never replaced; a conflict returns ErrStaleCredentialWrite.
func (s *PostgresStore) persistAuthIfUnrotated(ctx context.Context, relID string, payload json.RawMessage, expected cliproxyauth.CredentialTokens) error {
	table := s.fullTableName(s.cfg.AuthTable)
	updated, errUpdate := s.db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET content = $2, updated_at = NOW() WHERE id = $1 AND COALESCE(NULLIF(content->>'refresh_token', ''), content->>'refreshToken', '') = $3 AND COALESCE(NULLIF(content->>'access_token', ''), content->>'accessToken', '') = $4", table), relID, payload, expected.RefreshToken, expected.AccessToken)
	if errUpdate != nil {
		return fmt.Errorf("postgres store: conditional update auth record: %w", errUpdate)
	}
	if count, errCount := updated.RowsAffected(); errCount != nil {
		return fmt.Errorf("postgres store: conditional update auth record: %w", errCount)
	} else if count == 1 {
		return nil
	}
	inserted, errInsert := s.db.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (id, content, created_at, updated_at) VALUES ($1, $2, NOW(), NOW()) ON CONFLICT (id) DO NOTHING", table), relID, payload)
	if errInsert != nil {
		return fmt.Errorf("postgres store: insert auth record: %w", errInsert)
	}
	if count, errCount := inserted.RowsAffected(); errCount != nil {
		return fmt.Errorf("postgres store: insert auth record: %w", errCount)
	} else if count == 1 {
		return nil
	}
	return cliproxyauth.ErrStaleCredentialWrite
}

// restoreAuthMirror rewrites the local mirror of relID from the stored record.
func (s *PostgresStore) restoreAuthMirror(ctx context.Context, relID, path string) error {
	var content string
	query := fmt.Sprintf("SELECT content FROM %s WHERE id = $1", s.fullTableName(s.cfg.AuthTable))
	if errQuery := s.db.QueryRowContext(ctx, query, relID).Scan(&content); errQuery != nil {
		return fmt.Errorf("postgres store: read auth record for mirror: %w", errQuery)
	}
	if errWrite := misc.WriteFileAtomic(path, []byte(content), 0o600); errWrite != nil {
		return fmt.Errorf("postgres store: restore auth mirror: %w", errWrite)
	}
	return nil
}

func (s *PostgresStore) deleteAuthRecord(ctx context.Context, relID string) error {
	_, err := s.deleteAuthRecordAffected(ctx, relID)
	return err
}

func (s *PostgresStore) deleteMatchingLegacyAuthRecord(ctx context.Context, relID, expectedProvider string) error {
	if s.deleteAuthFn != nil {
		_, err := s.deleteAuthFn(ctx, relID)
		return err
	}
	if s.db == nil {
		return fmt.Errorf("postgres store: database not configured")
	}
	expectedProvider = strings.TrimSpace(expectedProvider)
	if expectedProvider != "" {
		query := fmt.Sprintf("DELETE FROM %s WHERE id = $1 AND LOWER(COALESCE(content->>'type', '')) = LOWER($2)", s.fullTableName(s.cfg.AuthTable))
		if _, err := s.db.ExecContext(ctx, query, relID, expectedProvider); err != nil {
			return fmt.Errorf("postgres store: delete legacy auth record: %w", err)
		}
		return nil
	}
	query := fmt.Sprintf("DELETE FROM %s WHERE id = $1 AND COALESCE(content->>'type', '') <> ''", s.fullTableName(s.cfg.AuthTable))
	if _, err := s.db.ExecContext(ctx, query, relID); err != nil {
		return fmt.Errorf("postgres store: delete legacy auth record: %w", err)
	}
	return nil
}

func (s *PostgresStore) deleteAuthRecordAffected(ctx context.Context, relID string) (int64, error) {
	if s.deleteAuthFn != nil {
		return s.deleteAuthFn(ctx, relID)
	}
	if s.db == nil {
		return 0, fmt.Errorf("postgres store: database not configured")
	}
	query := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.fullTableName(s.cfg.AuthTable))
	result, err := s.db.ExecContext(ctx, query, relID)
	if err != nil {
		return 0, fmt.Errorf("postgres store: delete auth record: %w", err)
	}
	affected, errRows := result.RowsAffected()
	if errRows != nil {
		return 0, nil
	}
	return affected, nil
}

func (s *PostgresStore) resolveAuthPath(auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("postgres store: auth is nil")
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
		return filepath.Join(s.authDir, fileName), nil
	}
	id := strings.TrimSpace(auth.ID)
	if id == "" {
		return "", fmt.Errorf("postgres store: missing id")
	}
	id = cliproxyauth.EnsureAuthJSONFileName(id)
	if filepath.IsAbs(id) {
		return id, nil
	}
	return filepath.Join(s.authDir, filepath.FromSlash(id)), nil
}

func (s *PostgresStore) resolveDeletePath(id string) (string, error) {
	exactPath, fallbackJSONPath, err := cliproxyauth.ResolveDeleteAuthPath(id, s.authDir, false)
	if err != nil {
		return "", fmt.Errorf("postgres store: %w", err)
	}
	if cliproxyauth.AuthFileExistsNotDir(exactPath) || fallbackJSONPath == "" {
		return exactPath, nil
	}
	return fallbackJSONPath, nil
}

func (s *PostgresStore) relativeAuthID(path string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("postgres store: store not initialized")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.authDir, path)
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(s.authDir, clean)
	if err != nil {
		return "", fmt.Errorf("postgres store: compute relative path: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("postgres store: path %s outside managed directory", path)
	}
	return filepath.ToSlash(rel), nil
}

func (s *PostgresStore) absoluteAuthPath(id string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("postgres store: store not initialized")
	}
	clean := filepath.Clean(filepath.FromSlash(id))
	if strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("postgres store: invalid auth identifier %s", id)
	}
	path := filepath.Join(s.authDir, clean)
	rel, err := filepath.Rel(s.authDir, path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("postgres store: resolved auth path escapes auth directory")
	}
	return path, nil
}

func (s *PostgresStore) fullTableName(name string) string {
	if strings.TrimSpace(s.cfg.Schema) == "" {
		return quoteIdentifier(name)
	}
	return quoteIdentifier(s.cfg.Schema) + "." + quoteIdentifier(name)
}

func quoteIdentifier(identifier string) string {
	replaced := strings.ReplaceAll(identifier, "\"", "\"\"")
	return "\"" + replaced + "\""
}

func valueAsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return ""
	}
}

func labelFor(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v := strings.TrimSpace(valueAsString(metadata["label"])); v != "" {
		return v
	}
	if v := strings.TrimSpace(valueAsString(metadata["email"])); v != "" {
		return v
	}
	if v := strings.TrimSpace(valueAsString(metadata["project_id"])); v != "" {
		return v
	}
	return ""
}

func normalizeAuthID(id string) string {
	return filepath.ToSlash(filepath.Clean(id))
}
