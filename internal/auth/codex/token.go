// Package codex provides authentication and token management functionality
// for OpenAI's Codex AI services. It handles OAuth2 token storage, serialization,
// and retrieval for maintaining authenticated sessions with the Codex API.
package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	log "github.com/sirupsen/logrus"
)

// ErrAuthKindMismatch is returned when a non-creation Codex credential save
// detects that the auth_kind or pre-transition credential baseline changed on disk.
var ErrAuthKindMismatch = errors.New("codex auth_kind mismatch between runtime and disk")

var codexFileLocks sync.Map

func lockForFilePath(authFilePath string) *sync.Mutex {
	cleaned := canonicalLockPath(authFilePath)
	if actual, ok := codexFileLocks.Load(cleaned); ok {
		return actual.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := codexFileLocks.LoadOrStore(cleaned, mu)
	return actual.(*sync.Mutex)
}

func canonicalLockPath(authFilePath string) string {
	cleaned := filepath.Clean(strings.TrimSpace(authFilePath))
	if abs, errAbs := filepath.Abs(cleaned); errAbs == nil && strings.TrimSpace(abs) != "" {
		cleaned = filepath.Clean(abs)
	}
	if real, errEval := filepath.EvalSymlinks(cleaned); errEval == nil && strings.TrimSpace(real) != "" {
		cleaned = filepath.Clean(real)
	} else if parent, errParent := filepath.EvalSymlinks(filepath.Dir(cleaned)); errParent == nil && strings.TrimSpace(parent) != "" {
		cleaned = filepath.Clean(filepath.Join(parent, filepath.Base(cleaned)))
	}
	return cleaned
}

// WithFileLock executes fn while holding both an in-process mutex and an inter-process lockfile for authFilePath.
func WithFileLock(authFilePath string, fn func() error) error {
	mu := lockForFilePath(authFilePath)
	mu.Lock()
	defer mu.Unlock()

	if errDir := os.MkdirAll(filepath.Dir(authFilePath), 0o700); errDir != nil {
		return fmt.Errorf("failed to create credential directory: %w", errDir)
	}
	releaseLockFile, errLock := acquireInterProcessLockFile(authFilePath)
	if errLock != nil {
		return errLock
	}
	defer releaseLockFile()

	return fn()
}

var syncTempCredentialFile = func(tmpFile *os.File) error {
	return tmpFile.Sync()
}

// WriteJSONFileAtomic writes data as JSON to authFilePath atomically via a temporary file in the same directory.
func WriteJSONFileAtomic(authFilePath string, data map[string]any) error {
	return CommitJSONFileAtomic(authFilePath, data, nil)
}

// CommitJSONFileAtomic prepares the local file before committing the same bytes
// remotely. Only a successful commit makes the new file visible to the watcher.
func CommitJSONFileAtomic(authFilePath string, data map[string]any, commit func([]byte) error) error {
	dir := filepath.Dir(authFilePath)
	tmpFile, errTmp := os.CreateTemp(dir, filepath.Base(authFilePath)+".tmp.*")
	if errTmp != nil {
		return fmt.Errorf("failed to create temp credential file: %w", errTmp)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if errChmod := tmpFile.Chmod(0o600); errChmod != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to chmod temp credential file: %w", errChmod)
	}
	raw, errMarshal := json.Marshal(data)
	if errMarshal != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to marshal token data: %w", errMarshal)
	}
	if _, errWrite := tmpFile.Write(raw); errWrite != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write token to temp file: %w", errWrite)
	}
	if errSync := syncTempCredentialFile(tmpFile); errSync != nil {
		if errClose := tmpFile.Close(); errClose != nil {
			log.Errorf("codex token storage: close temp token file after sync error: %v", errClose)
		}
		return fmt.Errorf("failed to sync temp credential file: %w", errSync)
	}
	if errClose := tmpFile.Close(); errClose != nil {
		log.Errorf("codex token storage: close temp token file error: %v", errClose)
		return fmt.Errorf("failed to close temp credential file: %w", errClose)
	}
	if commit != nil {
		if errCommit := commit(raw); errCommit != nil {
			return errCommit
		}
	}
	if errRename := os.Rename(tmpPath, authFilePath); errRename != nil {
		return fmt.Errorf("failed to replace credential file: %w", errRename)
	}
	cleanupTmp = false
	return nil
}

var codexRefreshTimestampKeys = []string{
	"last_refresh",
	"lastRefresh",
	"last_refreshed_at",
	"lastRefreshedAt",
}

var codexOuterCredentialKeys = []string{
	"id_token",
	"idToken",
	"access_token",
	"accessToken",
	"refresh_token",
	"refreshToken",
	"account_id",
	"accountId",
	"last_refresh",
	"lastRefresh",
	"last_refreshed_at",
	"lastRefreshedAt",
	"email",
	"expired",
	"expire",
	"expires_at",
	"expiresAt",
	"expiry",
	"expires",
	"expires_in",
	"expiresIn",
	"timestamp",
	"issued_at",
	"issuedAt",
	"plan_type",
}

// ReplaceOuterCredentialsFromDisk authoritatively replaces all outer Codex credential,
// expiration, and refresh-timestamp fields in dst from disk without modifying SIWC fields.
func ReplaceOuterCredentialsFromDisk(dst, disk map[string]any) {
	if dst == nil || disk == nil {
		return
	}
	if val, exists := disk["type"]; exists {
		dst["type"] = val
	}
	ReplaceOuterCredentials(dst, disk)
}

// IsCodexOuterCredentialKey reports whether key is an outer Codex credential,
// expiration, or refresh-timestamp metadata field.
func IsCodexOuterCredentialKey(key string) bool {
	for _, k := range codexOuterCredentialKeys {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func isCodexRefreshTimestampKey(key string) bool {
	for _, k := range codexRefreshTimestampKeys {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func cloneStringAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		switch typed := v.(type) {
		case map[string]any:
			dst[k] = cloneStringAnyMap(typed)
		case []string:
			s := make([]string, len(typed))
			copy(s, typed)
			dst[k] = s
		case []any:
			s := make([]any, len(typed))
			copy(s, typed)
			dst[k] = s
		default:
			dst[k] = v
		}
	}
	return dst
}

// MergeWithDiskMap preserves disk credentials when saving a non-refresh snapshot.
// Explicit login replacements and refresh patches are handled separately.
func MergeWithDiskMap(diskMap, incomingMap map[string]any) map[string]any {
	merged := cloneStringAnyMap(diskMap)
	if merged == nil {
		merged = make(map[string]any)
	}
	for key, value := range incomingMap {
		if value == nil || key == "daybreak_blue" {
			continue
		}
		if key == "siwc" || key == "use_siwc" {
			if _, exists := diskMap[key]; exists {
				continue
			}
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
			if _, exists := diskMap[key]; exists {
				continue
			}
		}
		merged[key] = value
	}
	if len(diskMap) > 0 {
		ReplaceOuterCredentials(merged, diskMap)
	}
	if _, exists := diskMap["siwc"]; !exists && len(diskMap) > 0 {
		delete(merged, "siwc")
	}
	return merged
}

// ReplaceOuterCredentials adopts a complete disk grant. A field absent from
// the replacement must never be restored from the previous login.
func ReplaceOuterCredentials(target, disk map[string]any) {
	for _, key := range codexOuterCredentialKeys {
		if value, exists := disk[key]; exists {
			target[key] = value
		} else {
			delete(target, key)
		}
	}
}

// CodexDiskMergeOptions customizes how MergeCodexCredentialsFromDiskWithOptions
// arbitrates between on-disk and incoming outer credentials.
type CodexDiskMergeOptions struct {
	// DaybreakPreferenceEdit keeps the verified incoming preference and treats
	// missing credentials on disk as removals, even for access-only grants.
	DaybreakPreferenceEdit bool
	// ProtectBareAccessToken treats a non-empty access_token on disk as authoritative
	// even when disk has neither refresh_token nor a valid last_refresh timestamp.
	ProtectBareAccessToken bool
	// PreserveIncomingOuter keeps incoming outer credential fields intact instead of
	// overwriting them from disk (used for explicit field edits against a matching
	// disk baseline), while still protecting SIWC credentials on disk.
	PreserveIncomingOuter bool
	// ExplicitIncomingOuterKeys, when non-empty alongside PreserveIncomingOuter,
	// preserves only the explicitly edited outer keys from incomingMetadata while
	// continuing to adopt untouched outer fields (such as a newer last_refresh) from disk.
	ExplicitIncomingOuterKeys map[string]struct{}
}

func firstNonEmptyStringField(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := m[key].(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// HasRefreshTokenOrValidLastRefresh reports whether diskMap carries an OAuth
// refresh token or a valid last-refresh timestamp alongside an access token.
func HasRefreshTokenOrValidLastRefresh(diskMap map[string]any) bool {
	if len(diskMap) == 0 || IsAPIKeyOnlyMetadata(diskMap) {
		return false
	}
	if firstNonEmptyStringField(diskMap, "refresh_token", "refreshToken") != "" {
		return true
	}
	if firstNonEmptyStringField(diskMap, "access_token", "accessToken") != "" {
		if _, ok := baseauth.LastRefreshTimestampFromMetadata(diskMap); ok {
			return true
		}
	}
	return false
}

func hasDiskOAuthOuter(diskMap, incomingMetadata map[string]any, protectBareAccessToken bool) bool {
	if len(diskMap) == 0 || IsAPIKeyOnlyMetadata(diskMap) {
		return false
	}
	if firstNonEmptyStringField(diskMap, "refresh_token", "refreshToken") != "" {
		return true
	}
	if diskAT := firstNonEmptyStringField(diskMap, "access_token", "accessToken"); diskAT != "" {
		if protectBareAccessToken {
			return true
		}
		if _, ok := baseauth.LastRefreshTimestampFromMetadata(diskMap); ok {
			return true
		}
		if firstNonEmptyStringField(incomingMetadata, "refresh_token", "refreshToken") != "" {
			incomingAT := firstNonEmptyStringField(incomingMetadata, "access_token", "accessToken")
			if incomingAT == "" || incomingAT != diskAT {
				return true
			}
		}
	}
	return false
}

// OwnerChanged checks known workspace and member identities across grants.
// Renewal may supply a previously unknown workspace, never replace a known one.
func OwnerChanged(settings, credentials map[string]any, renewal bool) bool {
	// Workspace members can share an account ID.
	email, _ := settings["email"].(string)
	other, _ := credentials["email"].(string)
	email, other = strings.TrimSpace(email), strings.TrimSpace(other)
	from, _ := settings["account_id"].(string)
	to, _ := credentials["account_id"].(string)
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	return from != to && (!renewal || from != "") ||
		email != "" && other != "" && !strings.EqualFold(email, other)
}

// SameDaybreakOwner permits rotation for a known workspace member. If either
// identity is incomplete, only the original grant may keep the preference.
func SameDaybreakOwner(settings, credentials map[string]any) bool {
	if OwnerChanged(settings, credentials, false) {
		return false
	}
	account, _ := settings["account_id"].(string)
	member, _ := settings["email"].(string)
	other, _ := credentials["email"].(string)
	if strings.TrimSpace(account) != "" && strings.TrimSpace(member) != "" && strings.TrimSpace(other) != "" {
		return true
	}
	token, _ := settings["access_token"].(string)
	return strings.TrimSpace(token) != "" && sameCredentialVersion(settings, credentials)
}

// An ordinary save can race a preference edit from another proxy. Only the
// latest locked setting belonging to the resulting login may survive.
func preserveDaybreakPreference(merged, owner, disk map[string]any) {
	delete(merged, "daybreak_blue")
	if enabled, ok := disk["daybreak_blue"]; ok && SameDaybreakOwner(owner, disk) {
		merged["daybreak_blue"] = enabled
	}
}

// MergeCodexCredentialsFromDisk protects disk credentials during configuration
// saves while allowing intentional changes or deletions of non-credential settings.
func MergeCodexCredentialsFromDisk(diskMap, incomingMetadata map[string]any) map[string]any {
	return MergeCodexCredentialsFromDiskWithOptions(diskMap, incomingMetadata, CodexDiskMergeOptions{})
}

// MergeCodexCredentialsFromDiskWithOptions merges disk and incoming Codex credentials
// using explicit caller options for bare access-token protection and explicit outer edits.
func MergeCodexCredentialsFromDiskWithOptions(diskMap, incomingMetadata map[string]any, opts CodexDiskMergeOptions) map[string]any {
	merged := cloneStringAnyMap(incomingMetadata)
	if merged == nil {
		merged = make(map[string]any)
	}
	// Explicit API-key-only credentials must never inherit OAuth outer tokens,
	// refresh timestamps, SIWC credentials, or use_siwc toggles from disk.
	if IsAPIKeyOnlyMetadata(incomingMetadata) {
		return merged
	}
	// API-key-only disk records do not hold authoritative OAuth/SIWC credentials.
	if IsAPIKeyOnlyMetadata(diskMap) {
		return merged
	}
	authoritative := opts.DaybreakPreferenceEdit || hasDiskOAuthOuter(diskMap, incomingMetadata, opts.ProtectBareAccessToken)
	if !opts.PreserveIncomingOuter {
		if authoritative {
			ReplaceOuterCredentials(merged, diskMap)
		} else {
			for _, key := range codexOuterCredentialKeys {
				if isCodexRefreshTimestampKey(key) {
					continue
				}
				if value, exists := diskMap[key]; exists {
					if inVal, hadIn := merged[key]; !hadIn || inVal == nil || (func() bool {
						s, ok := inVal.(string)
						return ok && strings.TrimSpace(s) == ""
					}()) {
						merged[key] = value
					}
				}
			}
		}
	} else if len(opts.ExplicitIncomingOuterKeys) > 0 && authoritative {
		tokenIdentityChanged := !SameOuterCredentialVersion(diskMap, incomingMetadata)
		for _, key := range codexOuterCredentialKeys {
			if _, explicit := opts.ExplicitIncomingOuterKeys[key]; explicit {
				continue
			}
			if tokenIdentityChanged && isCodexRefreshTimestampKey(key) {
				continue
			}
			if value, exists := diskMap[key]; exists {
				merged[key] = value
			} else {
				delete(merged, key)
			}
		}
	}
	if !opts.DaybreakPreferenceEdit {
		preserveDaybreakPreference(merged, merged, diskMap)
	}
	if value, exists := diskMap["siwc"]; exists {
		if siwcMap, ok := value.(map[string]any); ok {
			merged["siwc"] = cloneStringAnyMap(siwcMap)
		} else {
			merged["siwc"] = value
		}
	} else if opts.DaybreakPreferenceEdit {
		delete(merged, "siwc")
	}
	if value, exists := diskMap["use_siwc"]; exists {
		if _, specified := incomingMetadata["use_siwc"]; !specified {
			merged["use_siwc"] = value
		}
	}
	return merged
}

// CodexTokenStorage stores OAuth2 token information for OpenAI Codex API authentication.
// It maintains compatibility with the existing auth system while adding Codex-specific fields
// for managing access tokens, refresh tokens, and user account information.
type CodexTokenStorage struct {
	// IDToken is the JWT ID token containing user claims and identity information.
	IDToken string `json:"id_token"`
	// AccessToken is the OAuth2 access token used for authenticating API requests.
	AccessToken string `json:"access_token"`
	// RefreshToken is used to obtain new access tokens when the current one expires.
	RefreshToken string `json:"refresh_token"`
	// AccountID is the OpenAI account identifier associated with this token.
	AccountID string `json:"account_id"`
	// LastRefresh is the timestamp of the last token refresh operation.
	LastRefresh string `json:"last_refresh"`
	// Email is the OpenAI account email address associated with this token.
	Email string `json:"email"`
	// Type indicates the authentication provider type, always "codex" for this storage.
	Type string `json:"type"`
	// Expire is the timestamp when the current access token expires.
	Expire string `json:"expired"`
	// PlanType indicates the ChatGPT subscription plan type, defaults to "free" if not present.
	PlanType string `json:"plan_type,omitempty"`
	// UseSIWC controls whether API requests use the Sign in with ChatGPT (SIWC) credential section.
	UseSIWC *bool `json:"use_siwc,omitempty"`
	// SIWC holds the Sign in with ChatGPT OAuth credential fields.
	SIWC map[string]any `json:"siwc,omitempty"`

	// ReplaceCredentials permits an explicit login to replace existing outer tokens.
	ReplaceCredentials bool `json:"-"`
	// ValidateLoginTarget binds a recovery login to the selected credential.
	ValidateLoginTarget func(map[string]any) bool `json:"-"`
	// RefreshPatch updates only refreshed partitions during a direct storage save.
	RefreshPatch *CredentialRefreshPatch `json:"-"`

	// Metadata holds arbitrary key-value pairs injected via hooks.
	// It is not exported to JSON directly to allow flattening during serialization.
	Metadata map[string]any `json:"-"`
}

// SetMetadata allows external callers to inject metadata into the storage before saving.
func (ts *CodexTokenStorage) SetMetadata(meta map[string]any) {
	ts.Metadata = meta
}

// SaveTokenToFile serializes the Codex token storage to a JSON file under a per-file and inter-process lock,
// reading and merging any existing JSON on disk before atomically replacing the file.
func (ts *CodexTokenStorage) SaveTokenToFile(authFilePath string) error {
	misc.LogSavingCredentials(authFilePath)
	ts.Type = "codex"

	return WithFileLock(authFilePath, func() error {
		data, errMerge := misc.MergeMetadata(ts, ts.Metadata)
		if errMerge != nil {
			return fmt.Errorf("failed to merge metadata: %w", errMerge)
		}

		existingBytes, errRead := os.ReadFile(authFilePath)
		if errRead != nil && !os.IsNotExist(errRead) {
			return fmt.Errorf("failed to read existing credentials: %w", errRead)
		}
		var diskMap map[string]any
		if errRead == nil {
			if errUnmarshal := json.Unmarshal(existingBytes, &diskMap); errUnmarshal != nil || diskMap == nil {
				return fmt.Errorf("invalid existing credential JSON")
			}
		}
		if ts.ReplaceCredentials && ts.ValidateLoginTarget != nil && !ts.ValidateLoginTarget(diskMap) {
			return fmt.Errorf("Codex recovery target changed during login")
		}
		if diskMap != nil {
			if ts.RefreshPatch != nil {
				return WriteJSONFileAtomic(authFilePath, ts.RefreshPatch.Apply(diskMap))
			}
			if !ts.ReplaceCredentials && IsAPIKeyOnlyMetadata(diskMap) != IsAPIKeyOnlyMetadata(data) {
				return ErrAuthKindMismatch
			}
			merged := MergeWithDiskMap(diskMap, data)
			if ts.ReplaceCredentials {
				if ts.ValidateLoginTarget != nil {
					// A targeted recovery cannot undo a concurrent disable.
					merged["disabled"], _ = parseCodexBoolAny(diskMap["disabled"])
				}
				preserveDaybreakPreference(merged, data, diskMap)
				for _, key := range codexOuterCredentialKeys {
					if value, exists := data[key]; exists {
						merged[key] = value
					} else if isCodexRefreshTimestampKey(key) {
						delete(merged, key)
					}
				}
			}
			data = merged
		}

		return WriteJSONFileAtomic(authFilePath, data)
	})
}
