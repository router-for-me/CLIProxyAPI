package auth

import (
	"context"
	"net/http"
	"strings"

	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
)

const (
	// MetadataKeyOwner is the credential file field naming the access user that owns the credential.
	MetadataKeyOwner = "owner"
	// AttributeOwner mirrors MetadataKeyOwner into the immutable attribute map used during selection.
	AttributeOwner = "owner"
)

// CredentialOwnerScope restricts credential selection to the credentials owned by one access user.
type CredentialOwnerScope struct {
	// User is the access user name. Empty means the request is not bound to a user.
	User string
	// AllowShared lets the user fall back to credentials that have no owner.
	AllowShared bool
}

type credentialOwnerScopeContextKey struct{}

// WithCredentialOwnerScope attaches an owner scope to ctx.
func WithCredentialOwnerScope(ctx context.Context, scope CredentialOwnerScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, credentialOwnerScopeContextKey{}, scope)
}

// CredentialOwnerScopeFromContext returns the owner scope from ctx, falling back to the
// access metadata stored on the request's gin context by client authentication.
func CredentialOwnerScopeFromContext(ctx context.Context) CredentialOwnerScope {
	if ctx == nil {
		return CredentialOwnerScope{}
	}
	if scope, ok := ctx.Value(credentialOwnerScopeContextKey{}).(CredentialOwnerScope); ok {
		return scope
	}
	ginCtx, ok := ctx.Value("gin").(interface{ Get(string) (any, bool) })
	if !ok || ginCtx == nil {
		return CredentialOwnerScope{}
	}
	return CredentialOwnerScopeFromAccessMetadata(ginCtx.Get("accessMetadata"))
}

// CredentialOwnerScopeFromAccessMetadata builds a scope from client access metadata.
func CredentialOwnerScopeFromAccessMetadata(raw any, exists bool) CredentialOwnerScope {
	if !exists {
		return CredentialOwnerScope{}
	}
	metadata, ok := raw.(map[string]string)
	if !ok {
		return CredentialOwnerScope{}
	}
	return CredentialOwnerScope{
		User:        strings.TrimSpace(metadata[sdkaccess.MetadataKeyUser]),
		AllowShared: strings.EqualFold(metadata[sdkaccess.MetadataKeyAllowShared], "true"),
	}
}

// Allows reports whether a request in this scope may use auth.
// Owned credentials are only usable by their owner, so a request without a
// scope never reaches another user's accounts.
func (s CredentialOwnerScope) Allows(auth *Auth) bool {
	owner := AuthOwner(auth)
	if owner != "" {
		return s.User != "" && strings.EqualFold(owner, s.User)
	}
	return s.User == "" || s.AllowShared
}

// AuthOwner returns the access user owning auth, or "" for shared credentials.
func AuthOwner(auth *Auth) string {
	return authAttribute(auth, AttributeOwner)
}

// NormalizeOwner trims an owner name and rejects values unsafe for file names.
func NormalizeOwner(owner string) string {
	owner = strings.TrimSpace(owner)
	if owner == "" || strings.ContainsAny(owner, `/\:*?"<>|`) || strings.Contains(owner, "..") {
		return ""
	}
	return owner
}

// InheritFileOwner copies the owner declared in raw auth file metadata onto a
// plugin-parsed credential. The owner is host-managed, so the file wins over
// whatever the plugin returned.
func InheritFileOwner(auth *Auth, fileMeta map[string]any) {
	if auth == nil {
		return
	}
	owner, _ := fileMeta[MetadataKeyOwner].(string)
	if owner = NormalizeOwner(owner); owner == "" {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any, 1)
	}
	auth.Metadata[MetadataKeyOwner] = owner
}

// ApplyAuthOwnerMetadata copies the credential file owner into the auth attributes.
func ApplyAuthOwnerMetadata(auth *Auth) {
	if auth == nil {
		return
	}
	owner := ""
	if raw, ok := auth.Metadata[MetadataKeyOwner].(string); ok {
		owner = NormalizeOwner(raw)
	}
	if owner == "" {
		if auth.Attributes != nil {
			delete(auth.Attributes, AttributeOwner)
		}
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[AttributeOwner] = owner
}

// homeSelectionOwnerAuth fills the owner attribute from metadata when a Home
// selection carries a credential that was not normalized locally.
func homeSelectionOwnerAuth(auth *Auth) *Auth {
	if auth == nil || AuthOwner(auth) != "" {
		return auth
	}
	ApplyAuthOwnerMetadata(auth)
	return auth
}

func credentialOwnerMismatchError() error {
	return &Error{Code: "credential_owner_mismatch", Message: "selected credential is not available to this user", HTTPStatus: http.StatusForbidden}
}
