package auth

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"

	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	sessionBindingRestoreKeyVersion     = "sbr1"
	sessionBindingRestoreSessionVersion = "sbs1"
)

// ExplicitSessionBindingKey returns a deterministic, opaque key scoped to caller,
// routing provider, canonical routing model, and explicit session identity.
// Raw session IDs and caller scopes are never exposed in the returned key.
func ExplicitSessionBindingKey(callerScope, provider, model, sessionID string) string {
	boundedSession := cliproxysession.BoundSessionIdentity(strings.TrimSpace(sessionID))
	if boundedSession == "" {
		return ""
	}
	caller := strings.TrimSpace(callerScope)
	prov := canonicalSchedulingProvider(provider)
	modelKey := canonicalModelKey(model)

	hasher := sha256.New()
	writeFramedHashField(hasher, sessionBindingRestoreKeyVersion)
	writeFramedHashField(hasher, caller)
	writeFramedHashField(hasher, prov)
	writeFramedHashField(hasher, modelKey)
	writeFramedHashField(hasher, boundedSession)
	sum := hasher.Sum(nil)
	return sessionBindingRestoreKeyVersion + ":" + hex.EncodeToString(sum)
}

// ExplicitSessionKey returns a deterministic, opaque session-level key derived solely
// from the normalized explicit session identity so explicit session releases can
// invalidate persisted plugin hints even when the host's in-memory cache is empty.
func ExplicitSessionKey(sessionID string) string {
	boundedSession := cliproxysession.BoundSessionIdentity(strings.TrimSpace(sessionID))
	if boundedSession == "" {
		return ""
	}
	hasher := sha256.New()
	writeFramedHashField(hasher, sessionBindingRestoreSessionVersion)
	writeFramedHashField(hasher, boundedSession)
	sum := hasher.Sum(nil)
	return sessionBindingRestoreSessionVersion + ":" + hex.EncodeToString(sum)
}

// ExplicitSessionReleaseKeys expands sessionID across recognized protocol prefixes
// (plus any extra explicitly targeted session IDs) and returns unique opaque session keys.
func ExplicitSessionReleaseKeys(sessionID string, extraSessionIDs ...string) []string {
	candidates := sessionAffinityCandidateIDs(sessionID)
	total := len(candidates) + len(extraSessionIDs)
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	keys := make([]string, 0, total)
	add := func(raw string) {
		key := ExplicitSessionKey(raw)
		if key == "" {
			return
		}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	for _, cand := range candidates {
		add(cand)
	}
	for _, extra := range extraSessionIDs {
		add(extra)
	}
	if len(keys) == 0 {
		return nil
	}
	return keys
}

func verifiedAliasSessionKeys(canonicalID string, aliasIDs []string) []string {
	if canonicalID == "" || len(aliasIDs) == 0 {
		return nil
	}
	canonicalKey := ExplicitSessionKey(canonicalID)
	seen := make(map[string]struct{}, len(aliasIDs))
	if canonicalKey != "" {
		seen[canonicalKey] = struct{}{}
	}
	keys := make([]string, 0, len(aliasIDs))
	for _, aliasID := range aliasIDs {
		if aliasID == "" || aliasID == canonicalID {
			continue
		}
		if !cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID) &&
			!cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, canonicalID) {
			continue
		}
		key := ExplicitSessionKey(aliasID)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	return keys
}

func writeFramedHashField(hasher interface{ Write([]byte) (int, error) }, value string) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(value)))
	_, _ = hasher.Write(lenBuf[:])
	_, _ = hasher.Write([]byte(value))
}

func snapshotSessionBindingRestorer(scheduler PluginScheduler) PluginSessionBindingRestorer {
	if scheduler == nil || isPluginSchedulerActive(scheduler) {
		return nil
	}
	restorer, ok := scheduler.(PluginSessionBindingRestorer)
	if !ok || restorer == nil || !restorer.HasSessionBindingRestorer() {
		return nil
	}
	return restorer
}

type sessionBindingRestorerContextKey struct{}

func withSessionBindingRestorer(ctx context.Context, restorer PluginSessionBindingRestorer) context.Context {
	if restorer == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionBindingRestorerContextKey{}, restorer)
}

func sessionBindingRestorerFromContext(ctx context.Context) PluginSessionBindingRestorer {
	if ctx == nil {
		return nil
	}
	restorer, _ := ctx.Value(sessionBindingRestorerContextKey{}).(PluginSessionBindingRestorer)
	return restorer
}

type sessionBindingRestoreLiveEvaluator struct {
	isSelectorCurrent func() bool
	refreshCandidates func(now time.Time) (freshAvailable []*Auth, freshAvailability []*Auth, freshTransient map[string]struct{}, err error)
}

type sessionBindingRestoreLiveEvaluatorKey struct{}

func withSessionBindingRestoreLiveEvaluator(ctx context.Context, eval *sessionBindingRestoreLiveEvaluator) context.Context {
	if eval == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionBindingRestoreLiveEvaluatorKey{}, eval)
}

func sessionBindingRestoreLiveEvaluatorFromContext(ctx context.Context) *sessionBindingRestoreLiveEvaluator {
	if ctx == nil {
		return nil
	}
	eval, _ := ctx.Value(sessionBindingRestoreLiveEvaluatorKey{}).(*sessionBindingRestoreLiveEvaluator)
	return eval
}

type explicitBindingCommitObservation struct {
	BindingKey        string
	SessionKey        string
	AliasSessionKeys  []string
	Provider          string
	Model             string
	AuthID            string
	AffinityTTL       time.Duration
	ObservedAt        time.Time
	ExpiresAt         time.Time
	HostStartedAt     time.Time
	CrossAccount      bool
	TouchEpoch        uint64
	GuardedSessionIDs []string
	CallerScope       string
}

func emitSessionBindingRestoreConfirm(
	confirm func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool),
	observedAt, expiresAt time.Time,
	crossAccount bool,
	stillValid func() bool,
) {
	if confirm == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("session binding restore confirm callback panic recovered: %v", recovered)
		}
	}()
	confirm(observedAt, expiresAt, crossAccount, stillValid)
}

func (m *Manager) releasePluginSessionBindingsForSession(sessionID string, scopedBindingKeys ...string) {
	if m == nil {
		return
	}
	restorer := snapshotSessionBindingRestorer(m.snapshotPluginSchedulerRef())
	if restorer == nil {
		return
	}
	sessionKeys := ExplicitSessionReleaseKeys(sessionID)
	if len(sessionKeys) == 0 && len(scopedBindingKeys) == 0 {
		return
	}
	restorer.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys: sessionKeys,
		BindingKeys: scopedBindingKeys,
		ReleasedAt:  time.Now(),
	})
}

func (m *Manager) releasePluginSessionBindingsForAuth(authID string, excludeModels ...string) {
	if m == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	restorer := snapshotSessionBindingRestorer(m.snapshotPluginSchedulerRef())
	if restorer == nil {
		return
	}
	restorer.ReleaseSessionBindingRestore(context.Background(), pluginapi.SessionBindingRestoreReleaseEvent{
		AuthID:        authID,
		ExcludeModels: excludeModels,
		ReleasedAt:    time.Now(),
	})
}
