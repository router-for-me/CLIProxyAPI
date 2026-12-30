package auth

import (
	"context"
	"errors"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

type skipPersistContextKey struct{}
type deferAPIKeyModelAliasRebuildContextKey struct{}
type authCreationIntentContextKey struct{}
type codexDiskOuterProtectionContextKey struct{}
type codexFieldPatchIntentContextKey struct{}

// WithAuthCreationIntent returns a derived context that allows a token store to
// create a missing disabled credential. It is intended only for the immediate
// persistence performed by login and credential migration flows.
func WithAuthCreationIntent(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authCreationIntentContextKey{}, true)
}

// HasAuthCreationIntent reports whether the current save is part of a login or
// credential migration flow that may intentionally create a disabled record.
func HasAuthCreationIntent(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(authCreationIntentContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

// CodexFieldPatchIntent records explicit outer-credential or auth_kind edits
// performed by an operator field patch together with the pre-edit baseline so
// Codex disk persistence can distinguish intentional edits from stale snapshots.
type CodexFieldPatchIntent struct {
	ExplicitOuterCredentialEdit bool
	ExplicitOuterKeys           map[string]struct{}
	OuterBaseline               map[string]any
	AllowAuthKindTransition     bool
	ExpectedDiskAPIKeyOnly      bool
	TransitionBaseline          map[string]any
	ExplicitRefreshKeys         map[string]struct{}
}

// ConfigureFromPatch populates the intent by comparing the pre-patch and
// post-patch metadata snapshots.
func (i *CodexFieldPatchIntent) ConfigureFromPatch(beforeMeta, afterMeta map[string]any, touchedOuterCredential bool) {
	if i == nil {
		return
	}
	beforeAPIKeyOnly := codex.IsAPIKeyOnlyMetadata(beforeMeta)
	afterAPIKeyOnly := codex.IsAPIKeyOnlyMetadata(afterMeta)
	if beforeAPIKeyOnly != afterAPIKeyOnly {
		i.AllowAuthKindTransition = true
		i.ExpectedDiskAPIKeyOnly = beforeAPIKeyOnly
		i.TransitionBaseline = CloneMetadata(beforeMeta)
	} else {
		i.AllowAuthKindTransition = false
		i.ExpectedDiskAPIKeyOnly = false
		i.TransitionBaseline = nil
	}
	if touchedOuterCredential {
		i.ExplicitOuterCredentialEdit = true
		i.OuterBaseline = CloneMetadata(beforeMeta)
	} else {
		i.ExplicitOuterCredentialEdit = false
		i.OuterBaseline = nil
	}
}

// WithCodexFieldPatchIntent attaches a mutable CodexFieldPatchIntent carrier to
// ctx so a Manager.Modify callback can record its exact pre-edit baseline before
// persistence runs.
func WithCodexFieldPatchIntent(ctx context.Context) (context.Context, *CodexFieldPatchIntent) {
	if ctx == nil {
		ctx = context.Background()
	}
	intent := &CodexFieldPatchIntent{}
	return context.WithValue(ctx, codexFieldPatchIntentContextKey{}, intent), intent
}

// CodexFieldPatchIntentFromContext returns the CodexFieldPatchIntent attached to ctx, if any.
func CodexFieldPatchIntentFromContext(ctx context.Context) *CodexFieldPatchIntent {
	if ctx == nil {
		return nil
	}
	intent, _ := ctx.Value(codexFieldPatchIntentContextKey{}).(*CodexFieldPatchIntent)
	return intent
}

// WithCodexDiskOuterProtection marks a non-credential runtime save so even bare
// access-token-only disk rotations without refresh_token or last_refresh are
// protected from being overwritten by a stale runtime snapshot.
func WithCodexDiskOuterProtection(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexDiskOuterProtectionContextKey{}, true)
}

// HasCodexDiskOuterProtection reports whether ctx requested strict protection of
// bare access-token-only Codex credentials on disk.
func HasCodexDiskOuterProtection(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, ok := ctx.Value(codexDiskOuterProtectionContextKey{}).(bool)
	return ok && enabled
}

// WithSkipPersist returns a derived context that disables persistence for Manager Update/Register calls.
// It is intended for code paths that are reacting to file watcher events, where the file on disk is
// already the source of truth and persisting again would create a write-back loop.
func WithSkipPersist(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipPersistContextKey{}, true)
}

// WithoutSkipPersist returns a derived context that re-enables persistence even
// when the parent context was marked with WithSkipPersist.
func WithoutSkipPersist(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if !shouldSkipPersist(ctx) {
		return ctx
	}
	return context.WithValue(ctx, skipPersistContextKey{}, false)
}

func shouldSkipPersist(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(skipPersistContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

// WithDeferredAPIKeyModelAliasRebuild returns a derived context that defers API-key model alias table rebuilds.
// Callers that use this for a batch of Register/Update/Remove operations must call RefreshAPIKeyModelAlias once.
func WithDeferredAPIKeyModelAliasRebuild(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deferAPIKeyModelAliasRebuildContextKey{}, true)
}

func shouldDeferAPIKeyModelAliasRebuild(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(deferAPIKeyModelAliasRebuildContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

type persistExpectationContextKey struct{}

// ErrStaleCredentialWrite reports that a store skipped a credential write because
// the stored tokens are no longer the ones the writer expected. Another instance
// has updated the credential, so the writer's copy is older than the store's and
// must not replace it. The manager logs this and does not treat it as a failure,
// unless the store joined it with another error, such as a failure to restore its
// local mirror, which the manager returns.
var ErrStaleCredentialWrite = errors.New("stale credential write: the stored tokens have changed")

// CredentialTokens is the refresh and access token pair a conditional save
// expects the stored credential to still hold. Both are compared, because a
// refresh response that omits refresh_token keeps the refresh token and changes
// only the access token.
type CredentialTokens struct {
	RefreshToken string
	AccessToken  string
}

// credentialTokensFromMetadata reads the token pair from credential metadata.
// Each token is read from its snake_case key, falling back to the legacy
// camelCase key (refreshToken, accessToken) the Claude executor still accepts
// when the snake_case value is missing or empty; a refresh writes the snake_case
// keys and leaves the legacy ones behind, so the snake_case value must win.
// Values are compared exactly as stored, untrimmed, and a missing field reads as
// empty here, in credentialTokensFromJSON and in the PostgreSQL predicate.
func credentialTokensFromMetadata(metadata map[string]any) CredentialTokens {
	read := func(key, legacyKey string) string {
		if value, _ := metadata[key].(string); value != "" {
			return value
		}
		value, _ := metadata[legacyKey].(string)
		return value
	}
	return CredentialTokens{
		RefreshToken: read("refresh_token", "refreshToken"),
		AccessToken:  read("access_token", "accessToken"),
	}
}

// credentialTokensFromJSON reads the token pair from a stored credential record
// with the same rules as credentialTokensFromMetadata.
func credentialTokensFromJSON(stored []byte) CredentialTokens {
	doc := ojson.ParseBytes(stored)
	read := func(key, legacyKey string) string {
		if value := doc.Get(key).String(); value != "" {
			return value
		}
		return doc.Get(legacyKey).String()
	}
	return CredentialTokens{
		RefreshToken: read("refresh_token", "refreshToken"),
		AccessToken:  read("access_token", "accessToken"),
	}
}

// WithPersistExpectation returns a derived context telling a store to apply the
// save only if the stored credential still holds expected, or no record exists.
// The manager sets it when it writes a credential whose tokens it has not changed
// since it last read or wrote the store.
func WithPersistExpectation(ctx context.Context, expected CredentialTokens) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, persistExpectationContextKey{}, expected)
}

// PersistExpectedTokens returns the tokens the store must still hold for this
// save to apply. ok is false when the save is unconditional.
func PersistExpectedTokens(ctx context.Context) (expected CredentialTokens, ok bool) {
	if ctx == nil {
		return CredentialTokens{}, false
	}
	expected, ok = ctx.Value(persistExpectationContextKey{}).(CredentialTokens)
	return expected, ok
}

// IsStaleRefreshWrite reports whether a save carrying an expectation must be
// skipped, given the stored record's JSON. An absent record (empty stored) never
// makes a write stale; a record whose refresh or access token differs from the
// expected one always does.
func IsStaleRefreshWrite(ctx context.Context, stored []byte) bool {
	expected, ok := PersistExpectedTokens(ctx)
	if !ok || len(stored) == 0 {
		return false
	}
	return credentialTokensFromJSON(stored) != expected
}

// isStaleCredentialWriteOnly reports whether err is ErrStaleCredentialWrite with
// no other failure: the sentinel itself, the sentinel wrapped, or a join whose
// every member is. A store joins the sentinel with any failure to restore its
// local mirror, and such an error must reach the caller.
func isStaleCredentialWriteOnly(err error) bool {
	switch unwrapped := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		members := unwrapped.Unwrap()
		if len(members) == 0 {
			return false
		}
		for _, member := range members {
			if !isStaleCredentialWriteOnly(member) {
				return false
			}
		}
		return true
	default:
		if err == ErrStaleCredentialWrite {
			return true
		}
		return isStaleCredentialWriteOnly(errors.Unwrap(err))
	}
}

type requirePersistCommitContextKey struct{}

// withRequirePersistCommit marks explicit caller edits (such as Manager.Modify) so a stale-token store refusal aborts and surfaces ErrStaleCredentialWrite instead of being silently skipped like a background write-back.
func withRequirePersistCommit(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requirePersistCommitContextKey{}, true)
}

func requiresPersistCommit(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	required, _ := ctx.Value(requirePersistCommitContextKey{}).(bool)
	return required
}
