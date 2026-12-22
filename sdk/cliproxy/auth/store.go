package auth

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// Store abstracts persistence of Auth state across restarts.
type Store interface {
	// List returns all auth records stored in the backend.
	List(ctx context.Context) ([]*Auth, error)
	// Save persists the provided auth record, replacing any existing one with same ID.
	// It may enrich exported fields, but must not change ID, RegistrationEpoch,
	// CredentialVersion or Generation. The manager merges these changes even on non-fatal save errors.
	// Do not retain auth or mutate shared nested values in place: replace metadata
	// values, pointers, Storage and Runtime instead. Auth.Clone shares these objects.
	// Acknowledge a Codex rotation with CommitCodexRefresh only after the
	// authoritative write succeeds and Metadata reflects the stored version.
	// Save may call manager read APIs, but must not synchronously mutate the
	// manager or call Load (the reload barrier remains held until publication).
	Save(ctx context.Context, auth *Auth) (string, error)
	// Delete removes the auth record identified by id.
	Delete(ctx context.Context, id string) error
}

// EnsureAuthJSONFileName normalizes a persisted auth filename so it ends with
// the .json extension expected by stores, watchers, and management endpoints.
func EnsureAuthJSONFileName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	if strings.HasSuffix(trimmed, "/") || strings.HasSuffix(trimmed, "\\") {
		return trimmed
	}
	base := filepath.Base(trimmed)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return trimmed
	}
	if strings.HasSuffix(strings.ToLower(trimmed), ".json") {
		return trimmed
	}
	return trimmed + ".json"
}

// ResolvePersistedAuthFileName derives the persisted auth filename from a saved
// path relative to baseDir when inside baseDir, falling back to the base name
// or normalized fallbackID.
func ResolvePersistedAuthFileName(path, baseDir, fallbackID string) string {
	path = strings.TrimSpace(path)
	baseDir = strings.TrimSpace(baseDir)
	if path != "" {
		if baseDir != "" {
			if rel, errRel := filepath.Rel(baseDir, path); errRel == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return rel
			}
		}
		if base := filepath.Base(path); base != "" && base != "." && base != ".." && base != string(filepath.Separator) {
			return base
		}
	}
	return EnsureAuthJSONFileName(fallbackID)
}

// ResolveDeleteAuthPath resolves the exact target path for an auth ID and an
// optional .json fallback path when the ID omits the extension. Callers should
// delete exactPath when it exists (preserving exact legacy deletions) and fall
// back to fallbackJSONPath when only the normalized .json file exists.
func ResolveDeleteAuthPath(id, baseDir string, requireDir bool) (exactPath string, fallbackJSONPath string, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", fmt.Errorf("id is empty")
	}
	baseDir = strings.TrimSpace(baseDir)
	switch {
	case filepath.IsAbs(id):
		exactPath = id
	case baseDir == "":
		if !requireDir && strings.ContainsRune(id, os.PathSeparator) {
			exactPath = id
		} else {
			return "", "", fmt.Errorf("directory not configured")
		}
	default:
		if strings.ContainsRune(id, os.PathSeparator) {
			cleanDir := filepath.Clean(baseDir)
			cleanID := filepath.Clean(id)
			if cleanDir != "." && strings.HasPrefix(cleanID, cleanDir+string(os.PathSeparator)) {
				exactPath = id
			} else {
				exactPath = filepath.Join(baseDir, filepath.FromSlash(id))
			}
		} else {
			exactPath = filepath.Join(baseDir, filepath.FromSlash(id))
		}
	}
	if normalized := EnsureAuthJSONFileName(exactPath); normalized != "" && normalized != exactPath {
		fallbackJSONPath = normalized
	}
	return exactPath, fallbackJSONPath, nil
}

// AuthFileExistsNotDir reports whether path exists on disk and is not a directory.
func AuthFileExistsNotDir(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	info, errStat := os.Lstat(path)
	return errStat == nil && !info.IsDir()
}

// ExpectedAuthProvider returns the normalized provider name from auth.Provider
// or auth.Metadata["type"].
func ExpectedAuthProvider(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if provider := strings.TrimSpace(auth.Provider); provider != "" {
		return provider
	}
	if auth.Metadata != nil {
		if rawType, ok := auth.Metadata["type"].(string); ok {
			return strings.TrimSpace(rawType)
		}
	}
	return ""
}

// IsMatchingLegacyExtensionlessAuthFile reports whether legacyPath is a regular
// non-.json file containing a valid JSON auth object whose type matches
// expectedProvider (or is non-empty when expectedProvider is empty).
func IsMatchingLegacyExtensionlessAuthFile(legacyPath, expectedProvider string) bool {
	legacyPath = strings.TrimSpace(legacyPath)
	if legacyPath == "" || strings.HasSuffix(strings.ToLower(legacyPath), ".json") {
		return false
	}
	info, errStat := os.Lstat(legacyPath)
	if errStat != nil || !info.Mode().IsRegular() {
		return false
	}
	raw, errRead := os.ReadFile(legacyPath)
	if errRead != nil || len(raw) == 0 {
		return false
	}
	var obj map[string]any
	if errUnmarshal := json.Unmarshal(raw, &obj); errUnmarshal != nil || obj == nil {
		return false
	}
	rawType, _ := obj["type"].(string)
	rawType = strings.TrimSpace(rawType)
	if rawType == "" {
		return false
	}
	if expectedProvider = strings.TrimSpace(expectedProvider); expectedProvider != "" {
		return strings.EqualFold(rawType, expectedProvider)
	}
	return true
}

// LegacyExtensionlessAuthPath returns the path to a verified legacy
// extensionless auth file superseded by savedPath, or empty if none applies.
func LegacyExtensionlessAuthPath(auth *Auth, savedPath, baseDir, originalFileName string) string {
	savedPath = strings.TrimSpace(savedPath)
	if auth == nil || savedPath == "" || !strings.HasSuffix(strings.ToLower(savedPath), ".json") {
		return ""
	}
	expectedProvider := ExpectedAuthProvider(auth)
	baseDir = strings.TrimSpace(baseDir)
	cleanSaved := filepath.Clean(savedPath)

	checkCandidate := func(cand string) string {
		cand = strings.TrimSpace(cand)
		if cand == "" || filepath.Clean(cand) == cleanSaved {
			return ""
		}
		if IsMatchingLegacyExtensionlessAuthFile(cand, expectedProvider) {
			return cand
		}
		return ""
	}

	resolveRelative := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasSuffix(strings.ToLower(raw), ".json") {
			return ""
		}
		if filepath.IsAbs(raw) {
			return raw
		}
		if baseDir == "" {
			return ""
		}
		cand := filepath.Join(baseDir, filepath.FromSlash(raw))
		rel, errRel := filepath.Rel(baseDir, cand)
		if errRel != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		return cand
	}

	if matched := checkCandidate(resolveRelative(auth.ID)); matched != "" {
		return matched
	}
	if matched := checkCandidate(resolveRelative(originalFileName)); matched != "" {
		return matched
	}

	return ""
}

var pluginAuthIdentityKeys = []string{"account_id", "account_uuid", "sub", "user_id", "uid", "user_name"}

// ResolveExistingPluginAuthFileName checks whether authDir already contains a
// canonical .json file belonging to the same plugin provider and account (such
// as <provider>-<id>.json written by the plugin itself) when record.FileName
// was omitted. Returning empty means no unambiguous existing file was found.
func ResolveExistingPluginAuthFileName(authDir string, record *Auth) string {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" || record == nil {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(ExpectedAuthProvider(record)))
	if provider == "" {
		return ""
	}
	recEmail, recAccountID := extractAuthIdentity(record)
	bareID := strings.TrimSpace(record.ID)

	// 1. Check canonical <provider>-<id>.json when ID is a bare relative identifier.
	if bareID != "" && !filepath.IsAbs(bareID) && !strings.ContainsAny(bareID, "/\\") {
		lowerID := strings.ToLower(bareID)
		if !strings.HasPrefix(lowerID, provider+"-") {
			prefixed := provider + "-" + EnsureAuthJSONFileName(bareID)
			if matchesExistingPluginAuthFile(filepath.Join(authDir, prefixed), provider, recEmail, recAccountID, bareID, false) {
				return prefixed
			}
		}
	}

	// 2. Fall back to scanning top-level .json files for a unique provider + identity match.
	entries, errReadDir := os.ReadDir(authDir)
	if errReadDir != nil {
		return ""
	}
	matchedName := ""
	for _, entry := range entries {
		if entry == nil || entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		if !matchesExistingPluginAuthFile(filepath.Join(authDir, name), provider, recEmail, recAccountID, bareID, true) {
			continue
		}
		if matchedName != "" {
			return ""
		}
		matchedName = name
	}
	return matchedName
}

func matchesExistingPluginAuthFile(fullPath, provider, recEmail, recAccountID, bareID string, requireIdentity bool) bool {
	info, errStat := os.Lstat(fullPath)
	if errStat != nil || !info.Mode().IsRegular() {
		return false
	}
	raw, errRead := os.ReadFile(fullPath)
	if errRead != nil || len(raw) == 0 {
		return false
	}
	var obj map[string]any
	if errUnmarshal := json.Unmarshal(raw, &obj); errUnmarshal != nil || obj == nil {
		return false
	}
	fileType, _ := obj["type"].(string)
	if !strings.EqualFold(strings.TrimSpace(fileType), provider) {
		return false
	}
	fileEmail := strings.TrimSpace(identityFieldFromRawJSON(raw, obj, "email"))
	fileAccountID := firstIdentityFieldFromRawJSON(raw, obj, pluginAuthIdentityKeys)

	// Reject explicit identity conflicts.
	if recAccountID != "" && fileAccountID != "" && recAccountID != fileAccountID {
		return false
	}
	if recEmail != "" && fileEmail != "" && !strings.EqualFold(recEmail, fileEmail) {
		return false
	}
	if !requireIdentity {
		return true
	}
	if fileAccountID != "" {
		if recAccountID != "" && fileAccountID == recAccountID {
			return true
		}
		if recAccountID == "" && bareID != "" && !strings.ContainsAny(bareID, "/\\") && fileAccountID == bareID {
			return true
		}
	}
	if recEmail != "" && fileEmail != "" && strings.EqualFold(recEmail, fileEmail) {
		return true
	}
	return false
}

func extractAuthIdentity(record *Auth) (email string, accountID string) {
	if record == nil {
		return "", ""
	}
	if record.Storage != nil {
		if rawer, ok := record.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 && ojson.ValidBytes(raw) {
				email = strings.TrimSpace(identityFieldFromRawJSON(raw, nil, "email"))
				accountID = firstIdentityFieldFromRawJSON(raw, nil, pluginAuthIdentityKeys)
			}
		}
	}
	if record.Metadata != nil {
		if email == "" {
			email = strings.TrimSpace(identityFieldValue(record.Metadata, "email"))
		}
		if accountID == "" {
			accountID = firstIdentityFieldValue(record.Metadata, pluginAuthIdentityKeys)
		}
	}
	if record.Attributes != nil {
		if email == "" {
			email = strings.TrimSpace(record.Attributes["email"])
		}
		if accountID == "" {
			for _, key := range pluginAuthIdentityKeys {
				if v := strings.TrimSpace(record.Attributes[key]); v != "" {
					accountID = v
					break
				}
			}
		}
	}
	return email, accountID
}

func identityFieldFromRawJSON(raw []byte, fallback map[string]any, key string) string {
	if len(raw) > 0 {
		res := ojson.GetBytes(raw, key)
		switch res.Type {
		case ojson.String:
			if v := strings.TrimSpace(res.String()); v != "" {
				return v
			}
		case ojson.Number:
			if v := strings.TrimSpace(res.Raw); v != "" {
				return v
			}
		}
	}
	return identityFieldValue(fallback, key)
}

func firstIdentityFieldFromRawJSON(raw []byte, fallback map[string]any, keys []string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(identityFieldFromRawJSON(raw, fallback, key)); v != "" {
			return v
		}
	}
	return ""
}

func identityFieldValue(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return strings.TrimSpace(v.String())
	case int:
		return strconv.Itoa(v)
	case int8:
		return strconv.FormatInt(int64(v), 10)
	case int16:
		return strconv.FormatInt(int64(v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint:
		return strconv.FormatUint(uint64(v), 10)
	case uint8:
		return strconv.FormatUint(uint64(v), 10)
	case uint16:
		return strconv.FormatUint(uint64(v), 10)
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	default:
		return ""
	}
}

func firstIdentityFieldValue(m map[string]any, keys []string) string {
	if m == nil {
		return ""
	}
	for _, key := range keys {
		if v := strings.TrimSpace(identityFieldValue(m, key)); v != "" {
			return v
		}
	}
	return ""
}

// LegacyExtensionlessCandidatePath returns the candidate extensionless path
// corresponding to auth.ID or originalFileName inside baseDir (without checking
// whether the file exists on disk), or empty if not applicable.
func LegacyExtensionlessCandidatePath(auth *Auth, savedPath, baseDir, originalFileName string) string {
	savedPath = strings.TrimSpace(savedPath)
	if auth == nil || savedPath == "" || !strings.HasSuffix(strings.ToLower(savedPath), ".json") {
		return ""
	}
	baseDir = strings.TrimSpace(baseDir)
	cleanSaved := filepath.Clean(savedPath)
	resolveCandidate := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasSuffix(strings.ToLower(raw), ".json") {
			return ""
		}
		cand := raw
		if !filepath.IsAbs(cand) {
			if baseDir == "" {
				return ""
			}
			cand = filepath.Join(baseDir, filepath.FromSlash(cand))
			rel, errRel := filepath.Rel(baseDir, cand)
			if errRel != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return ""
			}
		}
		if filepath.Clean(cand) == cleanSaved {
			return ""
		}
		return cand
	}
	if cand := resolveCandidate(auth.ID); cand != "" {
		return cand
	}
	return resolveCandidate(originalFileName)
}

// OverlayAuthMetadataMaps merges legacyMap as base and canonicalMap on top so
// canonical settings take precedence while fields present only in legacyMap
// are preserved during migration.
func OverlayAuthMetadataMaps(canonicalMap, legacyMap map[string]any) map[string]any {
	if len(legacyMap) == 0 {
		return canonicalMap
	}
	if len(canonicalMap) == 0 {
		return legacyMap
	}
	merged := make(map[string]any, len(legacyMap)+len(canonicalMap))
	for k, v := range legacyMap {
		merged[k] = v
	}
	for k, v := range canonicalMap {
		merged[k] = v
	}
	return merged
}

// NormalizePluginPersistFileName populates record.FileName with a .json
// filename when a plugin login record omits FileName and explicit path,
// preferring an existing canonical file in authDir for the same provider and
// account before falling back to EnsureAuthJSONFileName(record.ID).
func NormalizePluginPersistFileName(authDir string, record *Auth) {
	if record == nil {
		return
	}
	if record.Attributes != nil && strings.TrimSpace(record.Attributes[AttributePath]) != "" {
		return
	}
	if fileName := strings.TrimSpace(record.FileName); fileName != "" {
		record.FileName = EnsureAuthJSONFileName(fileName)
		return
	}
	if existing := ResolveExistingPluginAuthFileName(authDir, record); existing != "" {
		record.FileName = existing
		return
	}
	if id := strings.TrimSpace(record.ID); id != "" {
		record.FileName = EnsureAuthJSONFileName(id)
	}
}
