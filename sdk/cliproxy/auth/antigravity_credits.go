package auth

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
)

type antigravityUseCreditsContextKey struct{}

// WithAntigravityCredits returns a child context that signals the executor to
// inject enabledCreditTypes into the request payload.
func WithAntigravityCredits(ctx context.Context) context.Context {
	return context.WithValue(ctx, antigravityUseCreditsContextKey{}, true)
}

// AntigravityCreditsRequested reports whether the context carries the credits flag.
func AntigravityCreditsRequested(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(antigravityUseCreditsContextKey{}).(bool)
	return v
}

// AntigravityCreditsHintRefreshInterval defines how long a cached AI credits hint
// remains fresh before it should be re-validated.
const AntigravityCreditsHintRefreshInterval = 10 * time.Minute

// AntigravityCreditsHint stores the latest known AI credits state for one auth.
type AntigravityCreditsHint struct {
	Known           bool
	Available       bool
	CreditAmount    float64
	MinCreditAmount float64
	PaidTierID      string
	UpdatedAt       time.Time
}

// IsAntigravityCreditsHintFresh reports whether a known credits hint is still
// within AntigravityCreditsHintRefreshInterval of now.
func IsAntigravityCreditsHintFresh(hint AntigravityCreditsHint, now time.Time) bool {
	return hint.Known && !hint.UpdatedAt.IsZero() && now.Sub(hint.UpdatedAt) < AntigravityCreditsHintRefreshInterval
}

type antigravityLocalCreditsHint struct {
	scope string
	hint  AntigravityCreditsHint
}

type antigravityCreditsHintScopeState struct {
	mu                sync.Mutex
	registrationEpoch uint64
	createdAt         time.Time
	updatedAt         time.Time
	scope             string
}

var (
	antigravityCreditsHintByAuth       = cache.NewBoundedLRU[string, *atomic.Pointer[antigravityLocalCreditsHint]](4096, nil)
	antigravityCreditsHintCurrentScope = cache.NewBoundedLRU[string, *antigravityCreditsHintScopeState](4096, nil)
	antigravityCreditsNow              = time.Now
)

// SetAntigravityCreditsHint updates the latest known AI credits state for an auth registration.
func SetAntigravityCreditsHint(authID string, hint AntigravityCreditsHint, registrationEpoch ...uint64) {
	epoch := antigravityCreditsRegistrationEpoch(registrationEpoch)
	scope := antigravityCreditsRegistrationScope(epoch)
	unlock, current := lockAntigravityCreditsHintIDScope(authID, scope, epoch, time.Time{}, time.Time{})
	if !current {
		return
	}
	defer unlock()
	setAntigravityCreditsHint(authID, hint, scope)
}

// SetAntigravityCreditsHintForAuth updates the latest known AI credits state for an auth instance.
func SetAntigravityCreditsHintForAuth(auth *Auth, hint AntigravityCreditsHint) {
	_ = SetAntigravityCreditsHintForAuthBestEffort(auth, hint)
}

// SetAntigravityCreditsHintForAuthBestEffort updates the latest known AI credits state
// for an auth instance and reports whether the update was persisted.
func SetAntigravityCreditsHintForAuthBestEffort(auth *Auth, hint AntigravityCreditsHint) bool {
	unlock, current := lockAntigravityCreditsHintScope(auth)
	if !current {
		return false
	}
	defer unlock()
	return setAntigravityCreditsHint(auth.ID, hint, AntigravityCreditsScope(auth))
}

// ClearAntigravityCreditsUnavailableHintForAuth atomically clears a known
// unavailable credits hint under the auth's hint scope lock when clearFresh is
// true or the cached hint is no longer fresh.
func ClearAntigravityCreditsUnavailableHintForAuth(auth *Auth, clearFresh bool) {
	_ = ClearAntigravityCreditsUnavailableHintForAuthChecked(auth, clearFresh)
}

// ClearAntigravityCreditsUnavailableHintForAuthChecked atomically clears a known
// unavailable credits hint under the auth's hint scope lock when clearFresh is
// true or the cached hint is no longer fresh, reporting whether it was cleared.
func ClearAntigravityCreditsUnavailableHintForAuthChecked(auth *Auth, clearFresh bool) bool {
	unlock, current := lockAntigravityCreditsHintScope(auth)
	if !current {
		return false
	}
	defer unlock()
	scope := AntigravityCreditsScope(auth)
	hint, ok, err := getAntigravityCreditsHintRequired(context.Background(), auth.ID, scope)
	if err != nil || !ok || !hint.Known || hint.Available {
		return false
	}
	if clearFresh || !IsAntigravityCreditsHintFresh(hint, antigravityCreditsNow()) {
		return setAntigravityCreditsHint(auth.ID, AntigravityCreditsHint{}, scope)
	}
	return false
}

func setAntigravityCreditsHint(authID string, hint AntigravityCreditsHint, scope string) bool {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return false
	}
	if hint.UpdatedAt.IsZero() {
		hint.UpdatedAt = antigravityCreditsNow()
	}
	if _, homeMode, _ := homekv.CurrentKVClient(); homeMode {
		return homekv.KVSetJSONBestEffort(context.Background(), antigravityCreditsHintKey(authID, scope), hint, 30*time.Minute)
	}
	entry := antigravityCreditsHintByAuth.GetOrAdd(authID, func() *atomic.Pointer[antigravityLocalCreditsHint] {
		return &atomic.Pointer[antigravityLocalCreditsHint]{}
	})
	entry.Store(&antigravityLocalCreditsHint{scope: scope, hint: hint})
	return true
}

// GetAntigravityCreditsHint returns the latest known AI credits state for an auth registration.
func GetAntigravityCreditsHint(authID string, registrationEpoch ...uint64) (AntigravityCreditsHint, bool) {
	hint, ok, err := getAntigravityCreditsHintRequired(context.Background(), authID, antigravityCreditsRegistrationScope(antigravityCreditsRegistrationEpoch(registrationEpoch)))
	if err == nil {
		return hint, ok
	}
	return AntigravityCreditsHint{}, false
}

// GetAntigravityCreditsHintForAuth returns the latest known AI credits state for an auth instance.
func GetAntigravityCreditsHintForAuth(auth *Auth) (AntigravityCreditsHint, bool) {
	hint, ok, err := GetAntigravityCreditsHintForAuthRequired(context.Background(), auth)
	if err == nil {
		return hint, ok
	}
	return AntigravityCreditsHint{}, false
}

// GetAntigravityCreditsHintRequired returns the latest known AI credits state for request-time paths.
func GetAntigravityCreditsHintRequired(ctx context.Context, authID string, registrationEpoch ...uint64) (AntigravityCreditsHint, bool, error) {
	return getAntigravityCreditsHintRequired(ctx, authID, antigravityCreditsRegistrationScope(antigravityCreditsRegistrationEpoch(registrationEpoch)))
}

// GetAntigravityCreditsHintForAuthRequired returns the latest known state for request-time paths.
func GetAntigravityCreditsHintForAuthRequired(ctx context.Context, auth *Auth) (AntigravityCreditsHint, bool, error) {
	unlock, current := lockAntigravityCreditsHintScope(auth)
	if !current {
		return AntigravityCreditsHint{}, false, nil
	}
	defer unlock()
	return getAntigravityCreditsHintRequired(ctx, auth.ID, AntigravityCreditsScope(auth))
}

func getAntigravityCreditsHintRequired(ctx context.Context, authID, scope string) (AntigravityCreditsHint, bool, error) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return AntigravityCreditsHint{}, false, nil
	}
	var homeHint AntigravityCreditsHint
	homeMode, found, errGet := homekv.KVGetJSONRequired(ctx, antigravityCreditsHintKey(authID, scope), &homeHint)
	if homeMode {
		return homeHint, found, errGet
	}
	value, ok := antigravityCreditsHintByAuth.Get(authID)
	if !ok {
		return AntigravityCreditsHint{}, false, nil
	}
	hint := value.Load()
	if hint == nil || hint.scope != scope {
		return AntigravityCreditsHint{}, false, nil
	}
	return hint.hint, true, nil
}

// HasKnownAntigravityCreditsHint reports whether credits state has been discovered for an auth registration.
func HasKnownAntigravityCreditsHint(authID string, registrationEpoch ...uint64) bool {
	hint, ok := GetAntigravityCreditsHint(authID, registrationEpoch...)
	return ok && hint.Known
}

func antigravityCreditsRegistrationEpoch(registrationEpoch []uint64) uint64 {
	if len(registrationEpoch) == 0 {
		return 0
	}
	return registrationEpoch[0]
}

func antigravityCreditsRegistrationScope(registrationEpoch uint64) string {
	if registrationEpoch == 0 {
		return ""
	}
	return "epoch:" + strconv.FormatUint(registrationEpoch, 10)
}

// AntigravityCreditsScope returns a stable scope for one credential registration.
func AntigravityCreditsScope(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.RegistrationEpoch != 0 {
		return antigravityCreditsRegistrationScope(auth.RegistrationEpoch)
	}
	if _, homeMode, _ := homekv.CurrentKVClient(); !homeMode {
		if identity := AntigravityAuthGrantFingerprint(auth); identity != "" {
			return "credential:" + identity
		}
		return ""
	}
	email := authMetadataString(auth, "email")
	accountID := authMetadataString(auth, "account_id")
	identity := AuthGrantFingerprint(auth)
	if identity == "" && email == "" && accountID == "" && auth.CreatedAt.IsZero() && auth.UpdatedAt.IsZero() {
		return ""
	}
	createdAt := auth.CreatedAt.UTC().Format(time.RFC3339Nano)
	return "credential:" + homekv.HashKeyPart(identity+"\x00"+email+"\x00"+accountID+"\x00"+createdAt)
}

func lockAntigravityCreditsHintScope(auth *Auth) (func(), bool) {
	if auth == nil {
		return func() {}, false
	}
	return lockAntigravityCreditsHintIDScope(auth.ID, AntigravityCreditsScope(auth), auth.RegistrationEpoch, auth.CreatedAt, auth.UpdatedAt)
}

func lockAntigravityCreditsHintIDScope(authID, scope string, registrationEpoch uint64, createdAt, updatedAt time.Time) (func(), bool) {
	noop := func() {}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return noop, false
	}
	state := antigravityCreditsHintCurrentScope.GetOrAdd(authID, func() *antigravityCreditsHintScopeState { return &antigravityCreditsHintScopeState{} })
	state.mu.Lock()
	if current, exists := antigravityCreditsHintCurrentScope.Peek(authID); !exists || current != state {
		state.mu.Unlock()
		return noop, false
	}
	if state.scope != "" && state.scope != scope {
		if state.registrationEpoch > registrationEpoch || (state.registrationEpoch == registrationEpoch && state.createdAt.After(createdAt)) || (state.registrationEpoch == registrationEpoch && state.createdAt.Equal(createdAt) && state.updatedAt.After(updatedAt)) {
			state.mu.Unlock()
			return noop, false
		}
	}
	if state.scope != scope {
		antigravityCreditsHintByAuth.Delete(authID)
		state.registrationEpoch = registrationEpoch
		state.createdAt = createdAt
		state.updatedAt = updatedAt
		state.scope = scope
	}
	return state.mu.Unlock, true
}

// EvictAntigravityCreditsHint destroys the local hints for a removed credential.
// Home owns its remote hint lifetime independently.
func EvictAntigravityCreditsHint(authID string) {
	if _, homeMode, _ := homekv.CurrentKVClient(); homeMode {
		return
	}

	authID = strings.TrimSpace(authID)
	if state, ok := antigravityCreditsHintCurrentScope.Peek(authID); ok {
		state.mu.Lock()
		if current, exists := antigravityCreditsHintCurrentScope.Peek(authID); exists && current == state {
			antigravityCreditsHintByAuth.Delete(authID)
			antigravityCreditsHintCurrentScope.Delete(authID)
		}
		state.mu.Unlock()
	}
	antigravityCreditsHintByAuth.Delete(authID)
}

// AntigravityCreditsHintKVKey returns the Home KV key for an auth instance's credits hint.
func AntigravityCreditsHintKVKey(auth *Auth) string {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return ""
	}
	return antigravityCreditsHintKey(auth.ID, AntigravityCreditsScope(auth))
}

func antigravityCreditsHintKey(authID string, scope ...string) string {
	base := "cpa:antigravity:credits-hint:" + strings.TrimSpace(authID)
	if len(scope) == 0 || scope[0] == "" {
		return base
	}
	return base + ":" + strings.ReplaceAll(scope[0], ":", "-")
}

// IsAntigravityAnthropicModel reports whether model identifies an Anthropic
// model in Antigravity Hub 2.36.0 (claude, fable-*, opus-*, sonnet-*, haiku-*).
func IsAntigravityAnthropicModel(model string) bool {
	base := strings.ToLower(strings.TrimSpace(model))
	if base == "" {
		return false
	}
	if strings.Contains(base, "claude") ||
		strings.HasPrefix(base, "anthropic/") ||
		strings.Contains(base, "/anthropic/") {
		return true
	}
	name := base
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		name = base[idx+1:]
	}
	return strings.HasPrefix(name, "fable-") ||
		strings.HasPrefix(name, "opus-") ||
		strings.HasPrefix(name, "sonnet-") ||
		strings.HasPrefix(name, "haiku-")
}

func antigravityCreditsAvailableForModel(auth *Auth, model string) bool {
	if auth == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return false
	}
	if !IsAntigravityAnthropicModel(model) {
		return false
	}
	hint, ok := GetAntigravityCreditsHintForAuth(auth)
	if !ok || !hint.Known {
		return false
	}
	return hint.Available
}
