package auth

import (
	"errors"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// OAuthReauthorizationPolicy is chosen by the host, never by the login response.
type OAuthReauthorizationPolicy uint8

const (
	// OAuthRequireSameAccount requires a known provider-specific account ID.
	OAuthRequireSameAccount OAuthReauthorizationPolicy = iota
	// OAuthFileCompatibility retains standalone CPA's legacy file matching,
	// including explicit Kimi recovery without a stable account identifier.
	OAuthFileCompatibility
)

func (p OAuthReauthorizationPolicy) valid() bool {
	return p == OAuthRequireSameAccount || p == OAuthFileCompatibility
}

// Reauthorization errors contain no account details or credential material.
var (
	ErrOAuthInvalidTarget       = errors.New("invalid OAuth reauthorization target")
	ErrOAuthIdentityUnavailable = errors.New("OAuth account identity unavailable")
	ErrOAuthProviderMismatch    = errors.New("OAuth provider does not match target")
	ErrOAuthAccountMismatch     = errors.New("OAuth account does not match target")
	ErrOAuthIncompleteGrant     = errors.New("incomplete OAuth grant")
)

// OAuthReauthorizationTarget is a token-free snapshot of a trusted credential.
// Hosts bind it to a single login session and control access, expiry and storage.
type OAuthReauthorizationTarget struct {
	OAuthIdentity
	AuthID   string
	FileName string
	Path     string
	Policy   OAuthReauthorizationPolicy
}

// PrepareOAuthReauthorization captures the original destination and identity.
// It does not start a login, read files or retain a pointer to the credential.
func PrepareOAuthReauthorization(current *coreauth.Auth, policy OAuthReauthorizationPolicy) (OAuthReauthorizationTarget, error) {
	if current == nil || strings.TrimSpace(current.ID) == "" || !policy.valid() {
		return OAuthReauthorizationTarget{}, ErrOAuthInvalidTarget
	}
	target := OAuthReauthorizationTarget{
		OAuthIdentity: ResolveOAuthIdentity(current, policy),
		AuthID:        current.ID,
		Policy:        policy,
	}
	if policy == OAuthRequireSameAccount {
		if current.AuthKind() == coreauth.AuthKindAPIKey {
			return OAuthReauthorizationTarget{}, ErrOAuthInvalidTarget
		}
		if target.AccountID == "" {
			return OAuthReauthorizationTarget{}, ErrOAuthIdentityUnavailable
		}
	} else {
		target.FileName = strings.TrimSpace(current.FileName)
		if target.FileName == "" {
			target.FileName = current.ID
		}
		target.Path = strings.TrimSpace(current.Attributes[coreauth.AttributePath])
	}
	return target, nil
}

// Apply checks a trusted, completed OAuth login and binds it to the original ID.
// It only changes the new login and its storage, and only on success. The host
// must recheck the destination, merge existing settings and persist the result.
// sameProvider may be nil. Only file compatibility accepts provider aliases.
func (t OAuthReauthorizationTarget) Apply(login *coreauth.Auth, sameProvider func(string, string) bool) error {
	if login == nil || strings.TrimSpace(t.AuthID) == "" || !t.Policy.valid() {
		return ErrOAuthInvalidTarget
	}
	id := ResolveOAuthIdentity(login, t.Policy)
	if t.Policy == OAuthFileCompatibility {
		if t.Provider != "" && id.Provider != "" && !strings.EqualFold(t.Provider, id.Provider) &&
			(sameProvider == nil || !sameProvider(t.Provider, id.Provider)) {
			return ErrOAuthProviderMismatch
		}
		return t.applyFileLogin(login, id)
	}
	if t.Provider != id.Provider {
		return ErrOAuthProviderMismatch
	}
	if id.AccountID == "" || t.AccountID == "" {
		return ErrOAuthIdentityUnavailable
	}
	if !t.matchesIdentity(id) {
		return ErrOAuthAccountMismatch
	}
	if !completeOAuthLogin(login) {
		return ErrOAuthIncompleteGrant
	}
	login.ID = t.AuthID
	return nil
}

func completeOAuthLogin(login *coreauth.Auth) bool {
	provider, ok := LookupOAuthProvider(login.Provider)
	if !ok {
		return false
	}
	fields, err := LoginCredentialMetadata(login)
	if err != nil {
		return false
	}
	view := &coreauth.Auth{Provider: login.Provider, Metadata: fields, Attributes: login.Attributes}
	if view.AuthKind() == coreauth.AuthKindAPIKey {
		return false
	}
	if provider.Name == "devin" {
		return metadataStringValue(fields, "session_token") != ""
	}
	return view.HasAccessToken() && (provider.RefreshFamily == "" || BuiltInRefreshReason(view) == "")
}

func (t OAuthReauthorizationTarget) matchesIdentity(id OAuthIdentity) bool {
	if t.OrganizationID != "" && !strings.EqualFold(t.OrganizationID, id.OrganizationID) {
		return false
	}
	if t.Policy == OAuthFileCompatibility && strings.EqualFold(t.Provider, "xai") && (t.Email != "" || t.AccountID != "") {
		// xAI may omit one field. Require at least one common field and no conflicts.
		email := t.Email != "" && id.Email != ""
		subject := t.AccountID != "" && id.AccountID != ""
		return (email || subject) && (!email || strings.EqualFold(t.Email, id.Email)) &&
			(!subject || t.AccountID == id.AccountID)
	}
	if t.Email != "" && !strings.EqualFold(t.Email, id.Email) {
		return false
	}
	if t.Policy == OAuthFileCompatibility {
		return t.AccountID == "" || strings.EqualFold(t.AccountID, id.AccountID)
	}
	return t.AccountID == id.AccountID
}

func (t OAuthReauthorizationTarget) matchesFileLogin(login *coreauth.Auth, id OAuthIdentity) bool {
	if !t.matchesIdentity(id) {
		return false
	}
	if t.AccountID != "" || t.Email != "" {
		return true
	}
	if id.AccountID == "" && id.Email == "" {
		return strings.EqualFold(t.Provider, "kimi") || strings.EqualFold(t.Provider, "kimi-ai")
	}
	name := strings.TrimSpace(login.FileName)
	if name == "" {
		name = strings.TrimSpace(login.ID)
	}
	name = coreauth.EnsureAuthJSONFileName(name)
	return t.FileName == "" || name == t.FileName || name == t.AuthID
}

func (t OAuthReauthorizationTarget) applyFileLogin(login *coreauth.Auth, id OAuthIdentity) error {
	if !t.matchesFileLogin(login, id) {
		return ErrOAuthAccountMismatch
	}
	if strings.EqualFold(id.Provider, "xai") {
		t.restoreXAIIdentity(login, id)
	}
	login.ID = t.AuthID
	login.FileName = t.FileName
	if login.FileName == "" || (t.Path == "" && strings.ContainsAny(t.AuthID, "/\\")) {
		login.FileName = t.AuthID
	}
	if login.Attributes == nil {
		login.Attributes = make(map[string]string)
	}
	if t.Path != "" {
		login.Attributes[coreauth.AttributePath] = t.Path
		login.Attributes[coreauth.AttributeSource] = t.Path
	} else {
		delete(login.Attributes, coreauth.AttributePath)
		login.Attributes[coreauth.AttributeSource] = login.FileName
	}
	return nil
}

func (t OAuthReauthorizationTarget) restoreXAIIdentity(login *coreauth.Auth, id OAuthIdentity) {
	storage, _ := login.Storage.(*xai.TokenStorage)
	if id.Email == "" && t.Email != "" {
		if login.Metadata == nil {
			login.Metadata = make(map[string]any)
		}
		login.Metadata["email"] = t.Email
		if storage != nil {
			storage.Email = t.Email
		}
		if login.Label == "" || login.Label == "xAI" {
			login.Label = t.Email
		}
	}
	if id.AccountID == "" && t.AccountID != "" {
		if login.Metadata == nil {
			login.Metadata = make(map[string]any)
		}
		login.Metadata["sub"] = t.AccountID
		if storage != nil {
			storage.Subject = t.AccountID
		}
	}
}

// ApplyPlugin binds a single result from a host-approved plugin portal. The
// portal and the provider on the resulting credential may have different names.
func (t OAuthReauthorizationTarget) ApplyPlugin(provider string, records []*coreauth.Auth) error {
	if t.Policy != OAuthFileCompatibility || strings.TrimSpace(t.AuthID) == "" || len(records) != 1 || records[0] == nil {
		return ErrOAuthInvalidTarget
	}
	record := records[0]
	if err := t.applyFileLogin(record, ResolveOAuthIdentity(record, t.Policy)); err != nil {
		return err
	}
	if portal := strings.ToLower(strings.TrimSpace(provider)); portal != "" {
		if record.Metadata == nil {
			record.Metadata = make(map[string]any)
		}
		record.Metadata["oauth_provider"] = portal
		record.Attributes["oauth_provider"] = portal
		if setter, ok := record.Storage.(interface{ SetMetadata(map[string]any) }); ok {
			setter.SetMetadata(record.Metadata)
		}
	}
	return nil
}
