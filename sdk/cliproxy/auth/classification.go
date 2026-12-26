package auth

import (
	"strings"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

const (
	AuthKindAPIKey = "apikey"
	AuthKindOAuth  = "oauth"

	AuthSourceConfig      = "config"
	AuthSourceFile        = "file"
	AuthSourceGit         = "git"
	AuthSourceMemory      = "memory"
	AuthSourceObjectStore = "objectstore"
	AuthSourcePostgres    = "postgres"

	AttributeAPIKey                      = "api_key"
	AttributeAuthKind                    = "auth_kind"
	AttributeCodexAlphaSearch            = "codex_alpha_search"
	AttributeCodexDisableCloaking        = "codex_disable_cloaking"
	AttributeCodexDisableImageGeneration = "codex_disable_image_generation"
	AttributeConfigIndex                 = "config_index"
	AttributeConfiguredAccountID         = "configured_account_id"
	AttributeHTTPToWebsockets            = "http_to_websockets"
	AttributePath                        = "path"
	AttributeProviderKey                 = "provider_key"
	AttributeProviderName                = "provider_name"
	AttributeRuntimeOnly                 = "runtime_only"
	AttributeSource                      = "source"
	AttributeSourceBackend               = "source_backend"
	AttributeWeight                      = "weight"
)

// ConfiguredAccountID returns the optional operator-configured logical account
// identifier for configured API keys.
func (a *Auth) ConfiguredAccountID() string {
	return authAttribute(a, AttributeConfiguredAccountID)
}

// AuthKind returns the credential kind using explicit metadata first and legacy
// field-shape fallbacks second.
func (a *Auth) AuthKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a.authKindLocked()
}

func (a *Auth) authKindLocked() string {
	if a == nil {
		return ""
	}
	if isCodexUseSIWCLocked(a) {
		return AuthKindOAuth
	}
	if kind := explicitAuthKindLocked(a); kind != "" {
		return kind
	}
	if authAttributeLocked(a, AttributeAPIKey) != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadataLocked(a) {
		return AuthKindOAuth
	}
	return ""
}

// AuthSourceKind returns where the Auth entry came from at runtime.
func (a *Auth) AuthSourceKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()

	if a == nil {
		return ""
	}
	if strings.EqualFold(authAttributeLocked(a, AttributeRuntimeOnly), "true") {
		return AuthSourceMemory
	}
	if source := normalizeAuthSourceKind(authAttributeLocked(a, AttributeSourceBackend)); source != "" {
		return source
	}
	source := authAttributeLocked(a, AttributeSource)
	if source != "" {
		sourceLower := strings.ToLower(source)
		if strings.HasPrefix(sourceLower, AuthSourceConfig+":") {
			return AuthSourceConfig
		}
		if normalized := normalizeAuthSourceKind(source); normalized != "" {
			return normalized
		}
		return AuthSourceFile
	}
	if authAttributeLocked(a, AttributePath) != "" {
		return AuthSourceFile
	}
	if strings.TrimSpace(a.FileName) != "" {
		return AuthSourceFile
	}
	return ""
}

// ResolveFileAuthKind resolves the canonical auth_kind attribute for a
// file-backed credential (plugin-parsed or native), defaulting to OAuth when
// none is detected. Unrecognized non-empty Attributes["auth_kind"] values
// (such as "setup_token") return "" so callers leave them intact.
func ResolveFileAuthKind(a *Auth) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()

	if a == nil {
		return AuthKindOAuth
	}
	if isCodexUseSIWCLocked(a) {
		return AuthKindOAuth
	}
	if a.Attributes != nil {
		if raw := strings.TrimSpace(a.Attributes[AttributeAuthKind]); raw != "" {
			switch strings.ToLower(raw) {
			case AuthKindAPIKey, "api_key", "api-key":
				return AuthKindAPIKey
			case AuthKindOAuth, "oauth2":
				return AuthKindOAuth
			default:
				return ""
			}
		}
	}
	if kind := a.authKindLocked(); kind != "" {
		return kind
	}
	return AuthKindOAuth
}

// InheritFileAuthKind copies an explicit auth_kind declared in raw file metadata
// onto a plugin-parsed credential when the plugin did not specify an auth_kind
// or static api_key itself (and Codex SIWC is not active).
func InheritFileAuthKind(a *Auth, fileMeta map[string]any) {
	baseauth.MetadataMu.Lock()
	defer baseauth.MetadataMu.Unlock()

	if a == nil || len(fileMeta) == 0 {
		return
	}
	if rawSIWC, hasFileSIWC := fileMeta["use_siwc"]; hasFileSIWC {
		provider := strings.TrimSpace(a.Provider)
		if provider == "" {
			provider, _ = fileMeta["type"].(string)
			provider = strings.TrimSpace(provider)
		}
		if provider == "" || strings.EqualFold(provider, "codex") {
			hasAttrSIWC := a.Attributes != nil && strings.TrimSpace(a.Attributes["use_siwc"]) != ""
			_, hasMetaSIWC := a.Metadata["use_siwc"]
			if !hasAttrSIWC && !hasMetaSIWC {
				if a.Metadata == nil {
					a.Metadata = make(map[string]any, 1)
				}
				a.Metadata["use_siwc"] = rawSIWC
			}
		}
	}
	rawFileKind, _ := fileMeta[AttributeAuthKind].(string)
	rawFileKind = strings.TrimSpace(rawFileKind)
	if rawFileKind != "" && authMetadataStringLocked(a, AttributeAuthKind) == "" {
		if a.Metadata == nil {
			a.Metadata = make(map[string]any, 1)
		}
		a.Metadata[AttributeAuthKind] = rawFileKind
	}
	if a.Attributes != nil {
		attrKind := strings.TrimSpace(a.Attributes[AttributeAuthKind])
		if attrKind != "" && isCodexUseSIWCLocked(a) {
			if strings.TrimSpace(a.Attributes["siwc_prev_auth_kind"]) == "" {
				a.Attributes["siwc_prev_auth_kind"] = attrKind
			}
			if !strings.EqualFold(attrKind, AuthKindOAuth) && authMetadataStringLocked(a, AttributeAuthKind) == "" {
				if a.Metadata == nil {
					a.Metadata = make(map[string]any, 1)
				}
				a.Metadata[AttributeAuthKind] = attrKind
			}
		}
	}
	if normalizeAuthKind(rawFileKind) == AuthKindAPIKey && !isCodexUseSIWCLocked(a) && explicitAuthKindLocked(a) == AuthKindOAuth {
		if a.Attributes == nil {
			a.Attributes = make(map[string]string, 1)
		}
		a.Attributes["plugin_oauth_override"] = "true"
	}
}

// IsExplicitAPIKeyAuth reports whether auth explicitly declares an API-key auth_kind
// (excluding Codex SIWC credentials, which always classify as OAuth).
func IsExplicitAPIKeyAuth(a *Auth) bool {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a != nil && !isCodexUseSIWCLocked(a) && explicitAuthKindLocked(a) == AuthKindAPIKey
}

func explicitAuthKind(a *Auth) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return explicitAuthKindLocked(a)
}

func explicitAuthKindLocked(a *Auth) string {
	if a == nil {
		return ""
	}
	if kind := normalizeAuthKind(authAttributeLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if kind := normalizeAuthKind(authMetadataStringLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	return ""
}

func normalizeAuthKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AuthKindAPIKey, "api_key", "api-key":
		return AuthKindAPIKey
	case AuthKindOAuth, "oauth2":
		return AuthKindOAuth
	default:
		return ""
	}
}

func normalizeAuthSourceKind(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case AuthSourceConfig:
		return AuthSourceConfig
	case AuthSourceFile, "filesystem":
		return AuthSourceFile
	case AuthSourceGit:
		return AuthSourceGit
	case AuthSourceMemory, "runtime", "runtime_only":
		return AuthSourceMemory
	case AuthSourceObjectStore, "object-store":
		return AuthSourceObjectStore
	case AuthSourcePostgres, "postgresql", "database", "db":
		return AuthSourcePostgres
	default:
		return ""
	}
}

func authHasOAuthMetadataLocked(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataStringLocked(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	if siwc, ok := auth.Metadata["siwc"].(map[string]any); ok && len(siwc) > 0 {
		return true
	}
	if sa, ok := auth.Metadata["service_account"].(map[string]any); ok && len(sa) > 0 {
		return true
	}
	return false
}

func authAttribute(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authAttributeLocked(auth, key)
}

func authAttributeLocked(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataString(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authMetadataStringLocked(auth, key)
}

func authMetadataStringLocked(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	switch value := auth.Metadata[key].(type) {
	case string:
		return strings.TrimSpace(value)
	default:
		return ""
	}
}

// CodexModelsForPlan selects a catalog lazily so hosts can use their own
// model registries without maintaining separate plan mappings.
func CodexModelsForPlan[T any](plan string, pro, plus, team, free func() []T) []T {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "plus":
		return plus()
	case "team", "business", "go":
		return team()
	case "free":
		return free()
	default:
		return pro()
	}
}
