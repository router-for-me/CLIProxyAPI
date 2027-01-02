package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ErrAntigravityLoginRecovery indicates that an existing Antigravity credential
// cannot be safely reused without explicit targeted recovery.
var ErrAntigravityLoginRecovery = errors.New("antigravity: existing credential identity is ambiguous or cannot be verified; use explicit credential recovery")

// ErrAntigravityEnterpriseLoginRequired indicates that a login which named no
// account type verified a consumer project for an account whose stored
// credential is an enterprise subscription. Saving it would keep the enterprise
// route but point it at a project whose licence was never checked.
var ErrAntigravityEnterpriseLoginRequired = errors.New("antigravity: this account is stored as an enterprise subscription; sign in again with the enterprise auth mode and its project")

var (
	antigravityLoginSaveMu      sync.Mutex
	errAntigravityLoginRecovery = ErrAntigravityLoginRecovery
)

type antigravityManagedSaveKey struct{}
type antigravityLegacyProofKey struct{}
type antigravityExpectedSnapshotKey struct{}

type antigravityLegacyProof struct {
	id, accessToken string
	snapshotJSON    []byte
}

type antigravityExpectedSnapshot struct {
	id           string
	snapshotJSON []byte
}

// VerifyAntigravityExistingRuntimeOwner verifies that an in-memory runtime auth
// entry for the same credential slot belongs to the Antigravity login being
// persisted under saveCtx. An unbound runtime entry is accepted only when
// saveCtx carries a verified legacy bearer proof for the exact same ID and
// access token.
func VerifyAntigravityExistingRuntimeOwner(saveCtx context.Context, candidate, existing *coreauth.Auth) error {
	if existing == nil {
		return nil
	}
	if candidate == nil {
		return ErrAntigravityLoginRecovery
	}
	binding := metadataStringValue(candidate.Metadata, antigravity.LoginAccountBindingKey)
	if binding == "" {
		return ErrAntigravityLoginRecovery
	}
	provider := strings.TrimSpace(existing.Provider)
	metaType := metadataStringValue(existing.Metadata, "type")
	if (provider != "" && !strings.EqualFold(provider, "antigravity")) ||
		(metaType != "" && !strings.EqualFold(metaType, "antigravity")) ||
		(provider == "" && metaType == "") {
		return ErrAntigravityLoginRecovery
	}
	if existing.Metadata != nil {
		if rawBinding, present := existing.Metadata[antigravity.LoginAccountBindingKey]; present {
			existingBinding, okStr := rawBinding.(string)
			if !okStr {
				return ErrAntigravityLoginRecovery
			}
			existingBinding = strings.TrimSpace(existingBinding)
			if existingBinding != "" {
				if existingBinding == binding {
					return nil
				}
				return ErrAntigravityLoginRecovery
			}
		}
	}
	if saveCtx == nil {
		return ErrAntigravityLoginRecovery
	}
	proof, hasProof := saveCtx.Value(antigravityLegacyProofKey{}).(antigravityLegacyProof)
	if !hasProof || proof.id == "" || proof.accessToken == "" || proof.id != candidate.ID || proof.id != existing.ID {
		return ErrAntigravityLoginRecovery
	}
	if coreauth.AntigravityAccessToken(existing) != proof.accessToken {
		return ErrAntigravityLoginRecovery
	}
	return nil
}

// SaveAntigravityLogin prepares and persists an Antigravity login record under the
// login save lock, running an optional beforeSave hook after existing-credential
// resolution and before store persistence.
func SaveAntigravityLogin(
	ctx context.Context,
	store coreauth.Store,
	cfg *config.Config,
	record *coreauth.Auth,
	proxy string,
	fetchIdentity func(context.Context, string) (string, string, error),
	beforeSave func(context.Context, *coreauth.Auth) error,
) (string, error) {
	_, path, errSave := saveAntigravityLoginRecord(ctx, store, cfg, record, proxy, fetchIdentity, beforeSave)
	return path, errSave
}

func saveAntigravityLoginRecord(
	ctx context.Context,
	store coreauth.Store,
	cfg *config.Config,
	record *coreauth.Auth,
	proxy string,
	fetchIdentity func(context.Context, string) (string, string, error),
	beforeSave func(context.Context, *coreauth.Auth) error,
) (*coreauth.Auth, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if store == nil {
		return nil, "", fmt.Errorf("antigravity: token store unavailable")
	}
	if record == nil {
		return nil, "", fmt.Errorf("antigravity: token record is nil")
	}
	antigravityLoginSaveMu.Lock()
	defer antigravityLoginSaveMu.Unlock()

	if setter, ok := store.(interface{ SetBaseDir(string) }); ok && cfg != nil {
		setter.SetBaseDir(cfg.AuthDir)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, antigravity.OAuthLoginTimeout)
	defer cancel()
	preparedCtx, errPrepare := prepareAntigravityLoginSaveWithConfig(lookupCtx, store, cfg, record, fetchIdentity)
	if errPrepare != nil {
		return nil, "", errPrepare
	}
	applyLoginProxyToRecord(record, proxy)
	if errCtx := preparedCtx.Err(); errCtx != nil {
		return nil, "", errCtx
	}
	// The credential lookup deadline must not become a persistence deadline.
	saveCtx := context.WithValue(ctx, antigravityManagedSaveKey{}, true)
	if proof, ok := preparedCtx.Value(antigravityLegacyProofKey{}).(antigravityLegacyProof); ok {
		saveCtx = context.WithValue(saveCtx, antigravityLegacyProofKey{}, proof)
	}
	if expected, ok := preparedCtx.Value(antigravityExpectedSnapshotKey{}).(antigravityExpectedSnapshot); ok {
		saveCtx = context.WithValue(saveCtx, antigravityExpectedSnapshotKey{}, expected)
	}
	if errTarget := checkAntigravityNonFileStoreTarget(saveCtx, store, cfg, record); errTarget != nil {
		return nil, "", errTarget
	}
	if beforeSave != nil {
		if errBefore := beforeSave(saveCtx, record); errBefore != nil {
			return nil, "", errBefore
		}
		if errTarget := checkAntigravityNonFileStoreTarget(saveCtx, store, cfg, record); errTarget != nil {
			return nil, "", errTarget
		}
	}
	path, errSave := store.Save(coreauth.WithAuthCreationIntent(saveCtx), record)
	return record, path, errSave
}

func (m *Manager) saveAntigravityLogin(ctx context.Context, cfg *config.Config, record *coreauth.Auth, proxy string) (*coreauth.Auth, string, error) {
	identity := antigravity.NewAntigravityAuth(cfg, nil)
	return saveAntigravityLoginRecord(ctx, m.store, cfg, record, proxy, identity.FetchLoginIdentity, nil)
}

func prepareAntigravityLoginSave(ctx context.Context, store coreauth.Store, record *coreauth.Auth, fetchIdentity func(context.Context, string) (string, string, error)) (context.Context, error) {
	return prepareAntigravityLoginSaveWithConfig(ctx, store, nil, record, fetchIdentity)
}

func prepareAntigravityLoginSaveWithConfig(ctx context.Context, store coreauth.Store, cfg *config.Config, record *coreauth.Auth, fetchIdentity func(context.Context, string) (string, string, error)) (context.Context, error) {
	binding := metadataStringValue(record.Metadata, antigravity.LoginAccountBindingKey)
	if binding == "" {
		return ctx, errAntigravityLoginRecovery
	}
	entries, errList := store.List(ctx)
	if errList != nil {
		// A fresh file store need not create its auth directory before login.
		fileStore, isFileStore := store.(*FileTokenStore)
		var pathErr *os.PathError
		if !isFileStore || !errors.As(errList, &pathErr) || !os.IsNotExist(pathErr) || pathErr.Path != fileStore.baseDirSnapshot() {
			return ctx, fmt.Errorf("%w: could not enumerate stored credentials", errAntigravityLoginRecovery)
		}
	}
	email := antigravity.NormalizeCredentialEmail(metadataStringValue(record.Metadata, "email"))
	legacyName := antigravity.CredentialFileName(email)
	var previous *coreauth.Auth
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		name := entry.FileName
		if name == "" {
			name = entry.ID
		}
		sameName := strings.EqualFold(name, record.FileName) || strings.EqualFold(entry.ID, record.ID)
		legacySlot := legacyName != "" && strings.EqualFold(filepath.Base(name), legacyName)
		isAntigravity := strings.EqualFold(strings.TrimSpace(entry.Provider), "antigravity")
		if !isAntigravity && !sameName && !legacySlot {
			continue
		}
		oldBinding := metadataStringValue(entry.Metadata, antigravity.LoginAccountBindingKey)
		sameEmail := email != "" && strings.EqualFold(email, antigravity.NormalizeCredentialEmail(metadataStringValue(entry.Metadata, "email")))
		if !sameName && !legacySlot && oldBinding != binding && !(isAntigravity && oldBinding == "" && sameEmail) {
			continue
		}
		if !isAntigravity || previous != nil || !filepath.IsLocal(name) || (oldBinding != "" && oldBinding != binding) {
			return ctx, errAntigravityLoginRecovery
		}
		if oldBinding == "" {
			// Email and filename only locate a possible match. Prove ownership
			// using the legacy bearer at Google's fixed, non-redirecting userInfo.
			if raw, present := entry.Metadata[antigravity.LoginAccountBindingKey]; present && raw != "" {
				return ctx, errAntigravityLoginRecovery
			}
			oldAccess := coreauth.AntigravityAccessToken(entry)
			if oldAccess == "" || sameName || fetchIdentity == nil {
				return ctx, errAntigravityLoginRecovery
			}
			if fileStore, ok := store.(*FileTokenStore); ok {
				oldMetadata, errRead := antigravity.ReadLoginCredentialFile(filepath.Join(fileStore.baseDirSnapshot(), name))
				if errRead != nil || coreauth.AntigravityAccessToken(&coreauth.Auth{Metadata: oldMetadata}) != oldAccess {
					return ctx, errAntigravityLoginRecovery
				}
			}
			_, oldSubject, errIdentity := fetchIdentity(ctx, oldAccess)
			if errIdentity != nil || antigravity.LoginAccountBinding(oldSubject) != binding {
				return ctx, errAntigravityLoginRecovery
			}
			refreshedEntry, snapshotJSON, errRefresh := refreshVerifiedLegacyAntigravityEntry(ctx, store, cfg, entry, name, oldAccess)
			if errRefresh != nil {
				return ctx, errRefresh
			}
			entry = refreshedEntry
			ctx = context.WithValue(ctx, antigravityLegacyProofKey{}, antigravityLegacyProof{
				id:           entry.ID,
				accessToken:  oldAccess,
				snapshotJSON: snapshotJSON,
			})
		} else {
			refreshedEntry, snapshotJSON, errRefresh := refreshVerifiedBoundAntigravityEntry(store, cfg, entry, name, binding)
			if errRefresh != nil {
				return ctx, errRefresh
			}
			entry = refreshedEntry
			if len(snapshotJSON) > 0 {
				ctx = context.WithValue(ctx, antigravityExpectedSnapshotKey{}, antigravityExpectedSnapshot{
					id:           entry.ID,
					snapshotJSON: snapshotJSON,
				})
			}
		}
		previous = entry
	}
	if previous != nil {
		if value, hasDisabled := previous.Metadata["disabled"]; hasDisabled {
			if _, ok := value.(bool); !ok {
				return ctx, errAntigravityLoginRecovery
			}
		}
		// The merge below restores the stored auth_mode when the login named
		// none. For an enterprise credential that would route the consumer
		// project this login verified to Business AICode.
		if metadataStringValue(record.Metadata, "auth_mode") == "" && coreauth.IsAntigravityEnterpriseAuth(previous) {
			return ctx, ErrAntigravityEnterpriseLoginRequired
		}
		record.ID, record.FileName = previous.ID, previous.FileName
		if record.FileName == "" {
			record.FileName = previous.ID
		}
		if record.Attributes != nil {
			delete(record.Attributes, coreauth.AttributePath)
			delete(record.Attributes, coreauth.AttributeSource)
		}
		coreauth.MergeExistingAuthMetadata(record, previous.Metadata)
		if record.Disabled || previous.Disabled || previous.Status == coreauth.StatusDisabled {
			record.Status = coreauth.StatusDisabled
			record.Disabled = true
			record.Metadata["disabled"] = true
		}
		record.ProxyURL = metadataStringValue(record.Metadata, "proxy_url")
		if record.ProxyURL == "" && previous.ProxyURL != "" {
			applyLoginProxyToRecord(record, previous.ProxyURL)
		}
	}
	if metadataStringValue(record.Metadata, "paid_tier") == "" {
		delete(record.Metadata, "paid_tier")
	}
	return ctx, nil
}

func resolveAntigravityLocalDirs(store coreauth.Store, cfg *config.Config) []string {
	if fileStore, ok := store.(*FileTokenStore); ok {
		if dir := strings.TrimSpace(fileStore.baseDirSnapshot()); dir != "" {
			return []string{dir}
		}
		return nil
	}
	if dirProvider, ok := store.(interface{ AuthDir() string }); ok {
		if dir := strings.TrimSpace(dirProvider.AuthDir()); dir != "" {
			return []string{dir}
		}
	}
	if cfg != nil {
		if dir := strings.TrimSpace(cfg.AuthDir); dir != "" {
			return []string{dir}
		}
	}
	return nil
}

func applyAntigravityDiskMetadata(entry *coreauth.Auth, latest map[string]any) *coreauth.Auth {
	coreauth.NormalizeCredentialMetadata(latest)
	updated := entry.Clone()
	updated.Metadata = latest
	disabled, _ := latest["disabled"].(bool)
	updated.Disabled = disabled
	if disabled {
		updated.Status = coreauth.StatusDisabled
	} else if updated.Status == coreauth.StatusDisabled {
		updated.Status = coreauth.StatusActive
	}
	updated.ProxyURL = metadataStringValue(latest, "proxy_url")
	return updated
}

func refreshVerifiedLegacyAntigravityEntry(
	ctx context.Context,
	store coreauth.Store,
	cfg *config.Config,
	entry *coreauth.Auth,
	name string,
	oldAccess string,
) (*coreauth.Auth, []byte, error) {
	if fileStore, ok := store.(*FileTokenStore); ok {
		latestMetadata, errRead := antigravity.ReadLoginCredentialFile(filepath.Join(fileStore.baseDirSnapshot(), name))
		if errRead != nil || latestMetadata == nil ||
			!strings.EqualFold(metadataStringValue(latestMetadata, "type"), "antigravity") ||
			coreauth.AntigravityAccessToken(&coreauth.Auth{Metadata: latestMetadata}) != oldAccess {
			return nil, nil, errAntigravityLoginRecovery
		}
		if rawBinding, present := latestMetadata[antigravity.LoginAccountBindingKey]; present && rawBinding != "" {
			return nil, nil, errAntigravityLoginRecovery
		}
		snapshotJSON, errMarshal := json.Marshal(latestMetadata)
		if errMarshal != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		return applyAntigravityDiskMetadata(entry, latestMetadata), snapshotJSON, nil
	}

	// Re-enumerate non-file stores after the network identity check so concurrent
	// operator policy changes made while userInfo was in flight are not clobbered.
	latestEntries, errList := store.List(ctx)
	if errList != nil {
		return nil, nil, errAntigravityLoginRecovery
	}
	var latestEntry *coreauth.Auth
	for _, candidate := range latestEntries {
		if candidate == nil || candidate.ID != entry.ID {
			continue
		}
		if latestEntry != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		latestEntry = candidate
	}
	if latestEntry == nil ||
		!strings.EqualFold(strings.TrimSpace(latestEntry.Provider), "antigravity") ||
		coreauth.AntigravityAccessToken(latestEntry) != oldAccess {
		return nil, nil, errAntigravityLoginRecovery
	}
	if rawBinding, present := latestEntry.Metadata[antigravity.LoginAccountBindingKey]; present && rawBinding != "" {
		return nil, nil, errAntigravityLoginRecovery
	}

	for _, dir := range resolveAntigravityLocalDirs(store, cfg) {
		diskPath := filepath.Join(dir, coreauth.EnsureAuthJSONFileName(name))
		diskMetadata, errRead := antigravity.ReadLoginCredentialFile(diskPath)
		if errRead != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		if diskMetadata == nil {
			continue
		}
		if !strings.EqualFold(metadataStringValue(diskMetadata, "type"), "antigravity") ||
			coreauth.AntigravityAccessToken(&coreauth.Auth{Metadata: diskMetadata}) != oldAccess {
			return nil, nil, errAntigravityLoginRecovery
		}
		if rawBinding, present := diskMetadata[antigravity.LoginAccountBindingKey]; present && rawBinding != "" {
			return nil, nil, errAntigravityLoginRecovery
		}
		if !antigravityEntryMatchesDiskMetadata(latestEntry, diskMetadata) {
			return nil, nil, errAntigravityLoginRecovery
		}
		rawSnapshot, errMarshal := json.Marshal(diskMetadata)
		if errMarshal != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		return applyAntigravityDiskMetadata(latestEntry, diskMetadata), rawSnapshot, nil
	}
	return latestEntry, nil, nil
}

func refreshVerifiedBoundAntigravityEntry(
	store coreauth.Store,
	cfg *config.Config,
	entry *coreauth.Auth,
	name string,
	binding string,
) (*coreauth.Auth, []byte, error) {
	if fileStore, ok := store.(*FileTokenStore); ok {
		latestMetadata, errRead := antigravity.ReadLoginCredentialFile(filepath.Join(fileStore.baseDirSnapshot(), name))
		if errRead != nil || latestMetadata == nil ||
			!strings.EqualFold(metadataStringValue(latestMetadata, "type"), "antigravity") ||
			metadataStringValue(latestMetadata, antigravity.LoginAccountBindingKey) != binding {
			return nil, nil, errAntigravityLoginRecovery
		}
		snapshotJSON, errMarshal := json.Marshal(latestMetadata)
		if errMarshal != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		return applyAntigravityDiskMetadata(entry, latestMetadata), snapshotJSON, nil
	}
	for _, dir := range resolveAntigravityLocalDirs(store, cfg) {
		diskPath := filepath.Join(dir, coreauth.EnsureAuthJSONFileName(name))
		diskMetadata, errRead := antigravity.ReadLoginCredentialFile(diskPath)
		if errRead != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		if diskMetadata == nil {
			continue
		}
		if !strings.EqualFold(metadataStringValue(diskMetadata, "type"), "antigravity") ||
			metadataStringValue(diskMetadata, antigravity.LoginAccountBindingKey) != binding {
			return nil, nil, errAntigravityLoginRecovery
		}
		if !antigravityEntryMatchesDiskMetadata(entry, diskMetadata) {
			return nil, nil, errAntigravityLoginRecovery
		}
		rawSnapshot, errMarshal := json.Marshal(diskMetadata)
		if errMarshal != nil {
			return nil, nil, errAntigravityLoginRecovery
		}
		return applyAntigravityDiskMetadata(entry, diskMetadata), rawSnapshot, nil
	}
	return entry, nil, nil
}

func antigravityEntryMatchesDiskMetadata(entry *coreauth.Auth, diskMetadata map[string]any) bool {
	if entry == nil || diskMetadata == nil {
		return false
	}
	normDisk := make(map[string]any, len(diskMetadata))
	for k, v := range diskMetadata {
		normDisk[k] = v
	}
	coreauth.NormalizeCredentialMetadata(normDisk)
	if value, hasDisabled := normDisk["disabled"]; hasDisabled {
		disabled, ok := value.(bool)
		if !ok || entry.Disabled != disabled {
			return false
		}
	} else if entry.Disabled {
		return false
	}
	normEntry := make(map[string]any, len(entry.Metadata))
	for k, v := range entry.Metadata {
		normEntry[k] = v
	}
	coreauth.NormalizeCredentialMetadata(normEntry)
	entryJSON, errEntry := json.Marshal(normEntry)
	if errEntry != nil {
		return false
	}
	diskJSON, errDisk := json.Marshal(normDisk)
	if errDisk != nil {
		return false
	}
	return jsonEqual(entryJSON, diskJSON)
}

func checkAntigravityNonFileStoreTarget(ctx context.Context, store coreauth.Store, cfg *config.Config, record *coreauth.Auth) error {
	if _, isFileStore := store.(*FileTokenStore); isFileStore {
		return nil
	}
	binding := metadataStringValue(record.Metadata, antigravity.LoginAccountBindingKey)
	if binding == "" {
		return errAntigravityLoginRecovery
	}
	fileName := coreauth.EnsureAuthJSONFileName(strings.TrimSpace(record.FileName))
	if fileName == "" {
		fileName = coreauth.EnsureAuthJSONFileName(strings.TrimSpace(record.ID))
	}
	paths := make([]string, 0, 3)
	addPath := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		clean := filepath.Clean(candidate)
		for _, existing := range paths {
			if existing == clean {
				return
			}
		}
		paths = append(paths, clean)
	}
	if record.Attributes != nil {
		addPath(record.Attributes[coreauth.AttributePath])
	}
	if fileName != "" {
		if filepath.IsAbs(fileName) {
			addPath(fileName)
		} else {
			for _, dir := range resolveAntigravityLocalDirs(store, cfg) {
				addPath(filepath.Join(dir, fileName))
			}
		}
	}
	_, hasLegacyProof := ctx.Value(antigravityLegacyProofKey{}).(antigravityLegacyProof)
	for _, targetPath := range paths {
		if !hasLegacyProof && filepath.Base(targetPath) == "antigravity-"+binding+".json" {
			if legacy := antigravity.CredentialFileName(metadataStringValue(record.Metadata, "email")); legacy != "" {
				if _, errStat := os.Lstat(filepath.Join(filepath.Dir(targetPath), legacy)); !os.IsNotExist(errStat) {
					return errAntigravityLoginRecovery
				}
			}
		}
		_, errStat := os.Lstat(targetPath)
		if os.IsNotExist(errStat) {
			continue
		}
		if errStat != nil {
			return errAntigravityLoginRecovery
		}
		if errCheck := checkAntigravityFileLoginSave(ctx, targetPath, binding, record); errCheck != nil {
			return errCheck
		}
	}
	return nil
}
