package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// PostAuthHook defines a function that is called after an Auth record is created
// but before it is persisted to storage. This allows for modification of the
// Auth record (e.g., injecting metadata) based on external context.
type PostAuthHook func(context.Context, *Auth) error

// RequestInfo holds information extracted from the HTTP request.
// It is injected into the context passed to PostAuthHook.
type RequestInfo struct {
	Query   url.Values
	Headers http.Header
}

type requestInfoKey struct{}

// WithRequestInfo returns a new context with the given RequestInfo attached.
func WithRequestInfo(ctx context.Context, info *RequestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey{}, info)
}

// GetRequestInfo retrieves the RequestInfo from the context, if present.
func GetRequestInfo(ctx context.Context) *RequestInfo {
	if val, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		return val
	}
	return nil
}

// Auth encapsulates the runtime state and metadata associated with a single credential.
type Auth struct {
	// ID uniquely identifies the auth record across restarts.
	ID string `json:"id"`
	// RegistrationEpoch tracks monotonic registration cycles across unregister/re-register.
	RegistrationEpoch uint64 `json:"registration_epoch,omitempty"`
	// CredentialVersion tracks monotonic credential replacements for secret material.
	CredentialVersion uint64 `json:"credential_version,omitempty"`
	// Generation tracks monotonic mutations to resolve scheduler/reconcile snapshot races.
	Generation uint64 `json:"generation,omitempty"`
	// Index is a stable runtime identifier derived from auth metadata (not persisted).
	Index string `json:"-"`
	// Provider is the upstream provider key (e.g. "gemini", "claude").
	Provider string `json:"provider"`
	// Prefix optionally namespaces models for routing (e.g., "teamA/gemini-3-pro-preview").
	Prefix string `json:"prefix,omitempty"`
	// FileName stores the relative or absolute path of the backing auth file.
	FileName string `json:"-"`
	// Storage holds the token persistence implementation used during login flows.
	Storage baseauth.TokenStorage `json:"-"`
	// CopilotCatalog holds this account's discovered routes in memory only.
	CopilotCatalog *copilot.Catalog `json:"-"`
	// CodexRefreshPatch shares a credential update and its commit status across clones, never configuration.
	CodexRefreshPatch *codex.CredentialRefreshPatch `json:"-"`
	// Label is an optional human readable label for logging.
	Label string `json:"label,omitempty"`
	// Status is the lifecycle status managed by the AuthManager.
	Status Status `json:"status"`
	// StatusMessage holds a short description for the current status.
	StatusMessage string `json:"status_message,omitempty"`
	// Disabled indicates the auth is intentionally disabled by operator.
	Disabled bool `json:"disabled"`
	// Unavailable flags transient provider unavailability (e.g. quota exceeded).
	Unavailable bool `json:"unavailable"`
	// ProxyURL overrides the global proxy setting for this auth if provided.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ProxyConnectionPool carries the connection-pool block of this api-key
	// credential. Nil means no pooling, which is the default. Pools are per
	// credential, so an override here never shares connections with another auth.
	ProxyConnectionPool *ProxyConnectionPoolOverride `json:"proxy_connection_pool,omitempty"`
	// Attributes stores provider specific metadata needed by executors (immutable configuration).
	Attributes map[string]string `json:"attributes,omitempty"`
	// Metadata stores runtime mutable provider state (e.g. tokens, cookies).
	Metadata map[string]any `json:"metadata,omitempty"`
	// Quota captures recent quota information for load balancers.
	Quota QuotaState `json:"quota"`
	// LastError stores the last failure encountered while executing or refreshing.
	LastError *Error `json:"last_error,omitempty"`
	// CreatedAt is the creation timestamp in UTC.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the last modification timestamp in UTC.
	UpdatedAt time.Time `json:"updated_at"`
	// CredentialObservedAt orders account feedback independently of model executions.
	CredentialObservedAt time.Time `json:"credential_observed_at,omitzero"`
	// QuotaObservedAt records the observation timestamp of the latest credential-scoped quota cooldown recorded on this credential; non-quota failures do not advance it.
	QuotaObservedAt time.Time `json:"quota_observed_at,omitzero"`
	// QuotaResetAt fences quota reports predating an explicit account reset.
	QuotaResetAt time.Time `json:"quota_reset_at,omitzero"`
	// FullQuotaResetAt records the timestamp of the latest explicit full (all-model) quota reset on this credential. Kept separate from QuotaResetAt so explicit full resets also fence previously unseen per-model quotas without conflating them with narrower credential-quota verifications.
	FullQuotaResetAt time.Time `json:"full_quota_reset_at,omitzero"`
	// LastRefreshedAt records the last successful refresh time in UTC.
	LastRefreshedAt time.Time `json:"last_refreshed_at"`
	// NextRefreshAfter is the earliest time a refresh should retrigger.
	NextRefreshAfter time.Time `json:"next_refresh_after"`
	// RefreshFailures tracks consecutive refresh failures for exponential backoff (in-memory only).
	RefreshFailures int `json:"-"`
	// NextRetryAfter is the earliest time a retry should retrigger.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// ModelStates tracks per-model runtime availability data.
	ModelStates map[string]*ModelState `json:"model_states,omitempty"`
	// Local registrations may publish a bare route independently of the qualified model.
	// Host projections have their own catalogs and must not consult this process's registry.
	localModelManager *Manager

	// Runtime carries non-serialisable data used during execution (in-memory only).
	Runtime any `json:"-"`

	// RejectedAccessToken tracks the access token rejected by upstream 401 until a refresh succeeds.
	RejectedAccessToken string `json:"-"`
	// RejectedSIWCAccessToken tracks the nested SIWC access token rejected by upstream 401 until replaced.
	RejectedSIWCAccessToken string `json:"-"`
	// RejectedRefreshToken tracks the outer refresh token rejected as terminal until replaced.
	RejectedRefreshToken string `json:"-"`
	// RejectedSIWCRefreshToken tracks the nested SIWC refresh token rejected as terminal until replaced.
	RejectedSIWCRefreshToken string `json:"-"`
	// RenewalWarnedRefreshToken tracks the rejected refresh token that already emitted a terminal warning/event.
	RenewalWarnedRefreshToken string `json:"-"`
	// RequiresSignIn flags that automatic credential renewal failed with a terminal grant rejection.
	RequiresSignIn bool `json:"-"`
	// RefreshError stores the sanitized last refresh failure without being overwritten by request execution results.
	RefreshError *Error `json:"-"`
	// RenewalEventAt records when the deduplicated terminal renewal failure event was first observed for the current grant.
	RenewalEventAt time.Time `json:"-"`
	// AdoptedAt records when the current credential version was adopted into runtime state.
	AdoptedAt time.Time `json:"-"`
	// AdoptedGrantHash records the fingerprint of the credential grant when it was adopted into runtime state,
	// preserved across upstream automatic refresh rotations and reset when the credential grant is externally replaced.
	AdoptedGrantHash              string `json:"-"`
	antigravityOAuthLineage       antigravityOAuthLineage
	antigravityEnumRegistration   string
	antigravityEnumRegistrationID uint64
	antigravitySuppressionOwner   uint64
	// InferenceVerified reports whether the current credential version completed a real inference response.
	InferenceVerified bool `json:"-"`
	// LastInferenceVerifiedAt records when the current credential version last completed an inference response.
	LastInferenceVerifiedAt time.Time `json:"-"`
	// RenewalVerified reports whether the current credential version completed an automatic/proactive refresh cycle.
	RenewalVerified bool `json:"-"`
	// LastRenewalVerifiedAt records when the current credential version last completed a token refresh.
	LastRenewalVerifiedAt time.Time `json:"-"`

	Success int64 `json:"-"`
	Failed  int64 `json:"-"`

	// cooldownRecordedSeq is the execution sequence watermark captured when
	// the current auth-level cooldown was recorded. Successes from executions
	// stamped at or below it were dispatched before the cooldown existed and
	// must not clear it. Runtime only: zero after restart so restored
	// cooldowns can still be cleared by any success.
	cooldownRecordedSeq uint64 `json:"-"`
	// quotaRecordedSeq is the monotonic execution sequence watermark captured when a credential-scoped quota cooldown was recorded on this credential; non-quota failures do not advance it.
	quotaRecordedSeq uint64 `json:"-"`
	// nonQuotaCooldownRecordedSeq is the execution sequence watermark captured when the latest independent non-quota auth-level cooldown was recorded; copying or releasing a shared quota must not advance it.
	nonQuotaCooldownRecordedSeq uint64 `json:"-"`
	// availabilityRecoveredSeq is the monotonic execution sequence watermark captured when auth-level availability recovered (re-enable, cooldown
	// clear, grant/auth recovery, or recovery success). Late failures stamped
	// at or below it predated recovery and must not re-disable the credential.
	availabilityRecoveredSeq uint64 `json:"-"`
	// quotaResetSeq is the monotonic execution sequence watermark captured when auth-level quota was reset or restored (ResetQuota, operator verify release, Devin early restoration, or expired credential_quota). Late quota/rate-limit failures stamped at or below it must not re-cool.
	quotaResetSeq uint64 `json:"-"`
	// fullQuotaResetSeq is the monotonic execution sequence watermark captured when an explicit full (all-model) quota reset occurred on this credential. Kept separate from quotaResetSeq so explicit full resets fence previously unseen per-model quotas without letting narrower credential-quota verifications fence independent model-scoped quotas.
	fullQuotaResetSeq uint64 `json:"-"`
	// cooldownExpiredSeq is the monotonic execution sequence watermark captured when an auth-level non-quota cooldown expired and was cleared. Late
	// non-token-rejection failures stamped at or below it must not re-cool.
	cooldownExpiredSeq           uint64    `json:"-"`
	forceCooldownUntil           time.Time `json:"-"`
	quotaForceCooldownUntil      time.Time `json:"-"`
	credQuotaForceUntil          time.Time `json:"-"`
	credentialRetryAfter         time.Time `json:"-"`
	authCredentialRebindUntil    time.Time `json:"-"`
	nonAuthCredentialRetryAfter  time.Time `json:"-"`
	nonAuthCredentialLastError   *Error    `json:"-"`
	nonAuthCredentialRebindUntil time.Time `json:"-"`
	nonQuotaCooldownUntil        time.Time `json:"-"`
	transientNotFoundUntil       time.Time `json:"-"`
	nonTransientNotFoundUntil    time.Time `json:"-"`
	nonTransientNotFoundError    *Error    `json:"-"`
	forceCooldownSeeded          bool      `json:"-"`

	recentRequests recentRequestRing `json:"-"`
	indexAssigned  bool              `json:"-"`
	// fileSnapshotPath and fileSnapshotDigest bind an unversioned file-synthesized
	// Auth snapshot to the source file path and SHA-256 byte digest it observed.
	// Cleared when committed to a Manager so runtime clones are not treated as
	// unversioned file snapshots.
	fileSnapshotPath   string `json:"-"`
	fileSnapshotDigest string `json:"-"`
	// codexOuterBaseline records the outer Codex token identity digest observed
	// when this Auth was loaded from or persisted to a token store.
	codexOuterBaseline string `json:"-"`
}

// RecordCodexOuterBaseline captures the current outer Codex credential version
// digest so subsequent direct SDK store saves can distinguish metadata-only
// edits from explicit outer token edits and protect bare access-token rotations.
func (a *Auth) RecordCodexOuterBaseline() {
	if a == nil || !IsCodexAuthRecord(a) {
		return
	}
	a.codexOuterBaseline = codex.OuterCredentialVersionDigest(a.Metadata)
}

var readAuthSnapshotFileFunc = os.ReadFile

func canonicalAuthFileDigest(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var parsed any
	if errDecode := decoder.Decode(&parsed); errDecode == nil {
		var trailing any
		if errTrailing := decoder.Decode(&trailing); errTrailing == io.EOF {
			if canonical, errMarshal := json.Marshal(parsed); errMarshal == nil {
				sum := sha256.Sum256(canonical)
				return hex.EncodeToString(sum[:])
			}
		}
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

// BindFileSnapshot binds an unversioned file-synthesized Auth snapshot to the
// source file path and canonical SHA-256 digest of the bytes from which it was parsed.
func (a *Auth) BindFileSnapshot(path string, data []byte) {
	if a == nil || len(data) == 0 {
		return
	}
	digest := canonicalAuthFileDigest(data)
	if digest == "" {
		return
	}
	a.fileSnapshotPath = strings.TrimSpace(path)
	a.fileSnapshotDigest = digest
}

const invalidatedFileSnapshotDigest = "invalidated"

// ClearFileSnapshot removes any unversioned file-observation binding once the
// Auth is committed to runtime state or normalized for comparison.
func (a *Auth) ClearFileSnapshot() {
	if a == nil {
		return
	}
	a.fileSnapshotPath = ""
	a.fileSnapshotDigest = ""
}

// InvalidateFileSnapshot marks an unversioned file snapshot as discarded so a
// subsequent re-read of identical or reformatted file content is not suppressed.
func (a *Auth) InvalidateFileSnapshot() {
	if !a.HasFileSnapshot() {
		return
	}
	a.fileSnapshotDigest = invalidatedFileSnapshotDigest
}

// HasFileSnapshot reports whether this Auth is an unversioned file-synthesized
// snapshot bound to a specific file observation digest.
func (a *Auth) HasFileSnapshot() bool {
	return a != nil && a.Generation == 0 && a.RegistrationEpoch == 0 && a.fileSnapshotDigest != ""
}

// FileSnapshotPath returns the backing file path bound to this file snapshot.
func (a *Auth) FileSnapshotPath() string {
	if a == nil {
		return ""
	}
	path := strings.TrimSpace(a.fileSnapshotPath)
	if path == "" && a.Attributes != nil {
		path = strings.TrimSpace(a.Attributes[AttributePath])
		if path == "" {
			path = strings.TrimSpace(a.Attributes[AttributeSource])
		}
	}
	return path
}

// SameFileSnapshot reports whether two unversioned file snapshots observed the
// same canonical file content.
func (a *Auth) SameFileSnapshot(other *Auth) bool {
	if !a.HasFileSnapshot() || !other.HasFileSnapshot() {
		return false
	}
	if a.fileSnapshotDigest == invalidatedFileSnapshotDigest || other.fileSnapshotDigest == invalidatedFileSnapshotDigest {
		return false
	}
	return a.fileSnapshotDigest == other.fileSnapshotDigest && a.fileSnapshotPath == other.fileSnapshotPath
}

// FileSnapshotMatchesDisk reports whether the backing file on disk still
// exists, is readable, and matches the canonical digest observed when this
// snapshot was synthesized.
func (a *Auth) FileSnapshotMatchesDisk() bool {
	if !a.HasFileSnapshot() {
		return true
	}
	path := a.FileSnapshotPath()
	if path == "" {
		return false
	}
	data, errRead := readAuthSnapshotFileFunc(path)
	if errRead != nil || len(data) == 0 {
		return false
	}
	return canonicalAuthFileDigest(data) == a.fileSnapshotDigest
}

const (
	AttributeAuthIndexSeed   = "auth_index_seed"
	AttributePluginOwned     = "plugin_owned" // Includes plugins that return a single credential.
	AttributePluginVirtual   = "plugin_virtual"
	AttributeVirtualSource   = "virtual_source"
	pluginVirtualAttrEnabled = "true"
)

// MarkPluginVirtualAuth marks an auth that was expanded from a plugin-owned source file.
func MarkPluginVirtualAuth(auth *Auth, sourcePath string, ordinal int) {
	if auth == nil {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[AttributePluginOwned] = "true"
	auth.Attributes[AttributePluginVirtual] = pluginVirtualAttrEnabled
	sourcePath = strings.TrimSpace(sourcePath)
	if sourcePath != "" {
		auth.Attributes[AttributeVirtualSource] = sourcePath
	}
	seedID := strings.TrimSpace(auth.ID)
	if seedID == "" {
		seedID = strings.TrimSpace(auth.FileName)
	}
	if seedID == "" {
		seedID = strconv.Itoa(ordinal)
	}
	auth.Attributes[AttributeAuthIndexSeed] = strings.Join([]string{
		strings.ToLower(strings.TrimSpace(auth.Provider)),
		sourcePath,
		seedID,
		strconv.Itoa(ordinal),
	}, "|")
}

// IsPluginVirtualAuth reports whether an auth was expanded from a plugin-owned source file.
func IsPluginVirtualAuth(auth *Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes[AttributePluginVirtual]), pluginVirtualAttrEnabled)
}

const (
	recentRequestBucketSeconds int64 = 10 * 60
	recentRequestBucketCount         = 20
)

type recentRequestBucket struct {
	bucketID int64
	success  int64
	failed   int64
}

type recentRequestRing struct {
	buckets [recentRequestBucketCount]recentRequestBucket
}

type RecentRequestBucket struct {
	Time    string `json:"time"`
	Success int64  `json:"success"`
	Failed  int64  `json:"failed"`
}

// QuotaState contains limiter tracking data for a credential.
type QuotaState struct {
	// Exceeded indicates the credential recently hit a quota error.
	Exceeded bool `json:"exceeded"`
	// Reason provides an optional provider specific human readable description.
	Reason string `json:"reason,omitempty"`
	// NextRecoverAt is when the credential may become available again.
	NextRecoverAt time.Time `json:"next_recover_at"`
	// BackoffLevel stores the progressive cooldown exponent used for rate limits.
	BackoffLevel int `json:"backoff_level,omitempty"`
	// ObservedAt is the time the current Signals snapshot was observed.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	// Signals stores bounded, provider-specific quota watermark values observed
	// from upstream response headers or websocket quota events. It is a snapshot
	// of one upstream response, not an accumulation across responses, so an
	// expired watermark cannot linger after the response that produced it.
	// Cooldown transitions must use applyCooldownFields so they cannot replace
	// this snapshot.
	Signals map[string]string `json:"signals,omitempty"`
	// cooldownSignals retains rejected quota headers captured when the active
	// cooldown was recorded so out-of-order completions cannot overwrite them.
	cooldownSignals   map[string]string
	cooldownEvaluated bool
}

// Clone returns an independent copy of the quota state.
func (q QuotaState) Clone() QuotaState {
	copyQuota := q
	copyQuota.Signals = maps.Clone(q.Signals)
	copyQuota.cooldownSignals = maps.Clone(q.cooldownSignals)
	return copyQuota
}

// ModelState captures the execution state for a specific model under an auth entry.
type ModelState struct {
	// Status reflects the lifecycle status for this model.
	Status Status `json:"status"`
	// StatusMessage provides an optional short description of the status.
	StatusMessage string `json:"status_message,omitempty"`
	// Unavailable mirrors whether the model is temporarily blocked for retries.
	Unavailable bool `json:"unavailable"`
	// NextRetryAfter defines the per-model retry time.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// LastError records the latest error observed for this model.
	LastError *Error `json:"last_error,omitempty"`
	// Quota retains quota information if this model hit rate limits.
	Quota QuotaState `json:"quota"`
	// AccountEventAt dates the enclosing account snapshot for refresh/restore.
	AccountEventAt time.Time `json:"account_event_at,omitzero"`
	// LastObservedAt includes diagnostic-only feedback. QuotaResetAt orders explicit resets.
	LastObservedAt time.Time `json:"last_observed_at,omitzero"`
	// QuotaObservedAt records the observation timestamp of the latest model-scoped quota cooldown recorded on this model; non-quota failures do not advance it.
	QuotaObservedAt time.Time `json:"quota_observed_at,omitzero"`
	QuotaResetAt    time.Time `json:"quota_reset_at,omitzero"`
	// NonQuota preserves the provenance of independent failures when a model 429 masks them.
	NonQuota *ModelFailureObservation `json:"non_quota_failure,omitempty"`
	// UpdatedAt is the execution time. An account wrap or release does not advance it.
	UpdatedAt time.Time `json:"updated_at"`
	// cooldownRecordedSeq is the execution sequence watermark captured when
	// the current model cooldown was recorded. Successes from executions
	// stamped at or below it were dispatched before the cooldown existed and
	// must not clear it. Runtime only: zero after restart so restored
	// cooldowns can still be cleared by any success.
	cooldownRecordedSeq uint64 `json:"-"`
	// quotaRecordedSeq is the monotonic execution sequence watermark captured when a model-scoped quota cooldown was recorded on this model; non-quota failures do not advance it.
	quotaRecordedSeq uint64 `json:"-"`
	// credentialQuotaWrapSeq is the execution sequence watermark captured from the enclosing credential-wide quota wrap so wrapped non-quota model failures do not advance quotaResetSeq when the wrap expires.
	credentialQuotaWrapSeq uint64 `json:"-"`
	// nonQuotaCooldownRecordedSeq is the execution sequence watermark captured when the latest independent non-quota model cooldown was recorded; copying or releasing a shared quota must not advance it.
	nonQuotaCooldownRecordedSeq uint64 `json:"-"`
	// availabilityRecoveredSeq is the monotonic execution sequence watermark captured when this model's availability recovered. Late failures stamped
	// at or below it predated recovery and must not re-cool this model.
	availabilityRecoveredSeq uint64 `json:"-"`
	// quotaResetSeq is the monotonic execution sequence watermark captured
	// when this model's quota was reset or restored. Late quota/rate-limit
	// failures stamped at or below it must not re-cool this model.
	quotaResetSeq uint64 `json:"-"`
	// credentialQuotaWrapResetSeq is the monotonic execution sequence watermark captured when an enclosing credential-wide quota wrapper on this model was released or expired. Kept separate from quotaResetSeq so releasing a credential wrapper does not forge an independent model-quota recovery fence.
	credentialQuotaWrapResetSeq uint64 `json:"-"`
	// cooldownExpiredSeq is the monotonic execution sequence watermark captured
	// when this model's non-quota cooldown expired and was cleared. Late
	// non-token-rejection failures stamped at or below it must not re-cool.
	cooldownExpiredSeq uint64 `json:"-"`
	// QuotaResetFenceAt retains the latest model-level quota reset timestamp
	// even after a subsequent post-reset result clears QuotaResetAt, so late
	// feedback started before that reset remains fenced across serialization.
	QuotaResetFenceAt               time.Time `json:"quota_reset_fence_at,omitzero"`
	forceCooldownUntil              time.Time `json:"-"`
	quotaForceCooldownUntil         time.Time `json:"-"`
	nonQuotaCooldownUntil           time.Time `json:"-"`
	nonCapacityCooldownUntil        time.Time `json:"-"`
	nonAuthNonQuotaCooldownUntil    time.Time `json:"-"`
	nonAuthNonCapacityCooldownUntil time.Time `json:"-"`
	transientNotFoundUntil          time.Time `json:"-"`
	nonTransientNotFoundUntil       time.Time `json:"-"`
	nonTransientNotFoundError       *Error    `json:"-"`
	forceCooldownSeeded             bool      `json:"-"`
	// credentialQuotaShadow holds this model's independent (own-failure)
	// cooldown layer while the outer fields present the auth-level
	// credential quota propagated over it, so quota restoration can drop
	// only the propagated layer and reinstate precisely what the model's
	// own failures justify (issue #6690). It is nil when no independent
	// live block exists beneath an outer credential_quota label. Persisted
	// via CooldownStateRecord.IndependentState (unexported fields are
	// invisible to JSON, so the record owns the serialized form).
	credentialQuotaShadow *ModelState `toml:"credential_quota_shadow,omitempty"`
	// credentialQuotaPropagated marks that credential-quota propagation has
	// already wrapped this state, distinguishing "no independent block"
	// from "not yet propagated" so repeated propagation never mistakes its
	// own earlier layer for an independent block. Persisted via
	// CooldownStateRecord.CredentialQuotaPropagated across restarts,
	// including for shadow-less reporting models.
	credentialQuotaPropagated bool `toml:"credential_quota_propagated,omitempty"`
}

func recentRequestBucketID(now time.Time) int64 {
	if now.IsZero() {
		return 0
	}
	return now.Unix() / recentRequestBucketSeconds
}

func recentRequestBucketIndex(bucketID int64) int {
	mod := bucketID % int64(recentRequestBucketCount)
	if mod < 0 {
		mod += int64(recentRequestBucketCount)
	}
	return int(mod)
}

func formatRecentRequestBucketLabel(bucketID int64) string {
	start := time.Unix(bucketID*recentRequestBucketSeconds, 0).In(time.Local)
	end := start.Add(time.Duration(recentRequestBucketSeconds) * time.Second)
	return start.Format("15:04") + "-" + end.Format("15:04")
}

func (a *Auth) recordRecentRequest(now time.Time, success bool) {
	if a == nil {
		return
	}
	bucketID := recentRequestBucketID(now)
	idx := recentRequestBucketIndex(bucketID)
	bucket := &a.recentRequests.buckets[idx]
	if bucket.bucketID != bucketID {
		bucket.bucketID = bucketID
		bucket.success = 0
		bucket.failed = 0
	}
	if success {
		bucket.success++
		return
	}
	bucket.failed++
}

func (a *Auth) RecentRequestsSnapshot(now time.Time) []RecentRequestBucket {
	out := make([]RecentRequestBucket, 0, recentRequestBucketCount)
	if a == nil {
		return out
	}

	currentBucketID := recentRequestBucketID(now)
	for i := recentRequestBucketCount - 1; i >= 0; i-- {
		bucketID := currentBucketID - int64(i)
		idx := recentRequestBucketIndex(bucketID)
		bucket := a.recentRequests.buckets[idx]
		entry := RecentRequestBucket{
			Time: formatRecentRequestBucketLabel(bucketID),
		}
		if bucket.bucketID == bucketID {
			entry.Success = bucket.success
			entry.Failed = bucket.failed
		}
		out = append(out, entry)
	}

	return out
}

// ActiveCopilotCatalog selects the account snapshot or the pre-discovery catalog.
// A known empty, expired or revoked account directory never reopens preset routes.
func (a *Auth) ActiveCopilotCatalog(now time.Time) *copilot.Catalog {
	if a == nil || a.Disabled || a.Status == StatusDisabled {
		return nil
	}
	if a.CopilotCatalog != nil {
		return a.CopilotCatalog.Active(now)
	}
	base, _ := a.Metadata["base_url"].(string)
	if !copilot.TrustedAPI(base) || !a.HasValidAccessToken(now) || a.RejectedAccessToken != "" && a.RejectedAccessToken == authAccessToken(a) {
		return nil
	}
	return copilot.PresetCatalog
}

// Clone shallow copies the Auth structure, duplicating maps to avoid accidental mutation.
func (a *Auth) Clone() *Auth {
	if a == nil {
		return nil
	}
	copyAuth := *a
	copyAuth.Quota = a.Quota.Clone()
	if a.LastError != nil {
		copyAuth.LastError = a.LastError.Clone()
	}
	if a.RefreshError != nil {
		copyAuth.RefreshError = a.RefreshError.Clone()
	}
	if a.nonAuthCredentialLastError != nil {
		copyAuth.nonAuthCredentialLastError = a.nonAuthCredentialLastError.Clone()
	}
	if a.nonTransientNotFoundError != nil {
		copyAuth.nonTransientNotFoundError = a.nonTransientNotFoundError.Clone()
	}
	if a.Attributes != nil {
		copyAuth.Attributes = make(map[string]string, len(a.Attributes))
		for key, value := range a.Attributes {
			copyAuth.Attributes[key] = value
		}
	}
	if a.ProxyConnectionPool != nil {
		copyAuth.ProxyConnectionPool = a.ProxyConnectionPool.Clone()
	}
	if a.Metadata != nil {
		copyAuth.Metadata = CloneMetadata(a.Metadata)
	}
	if a.ModelStates != nil {
		copyAuth.ModelStates = make(map[string]*ModelState, len(a.ModelStates))
		for key, state := range a.ModelStates {
			copyAuth.ModelStates[key] = state.Clone()
		}
	}
	copyAuth.Runtime = a.Runtime
	cloned := &copyAuth
	if a.RegistrationEpoch == 0 {
		recordUnregisteredAuthClone(a, cloned)
	}
	return cloned
}

type unregisteredCloneNode struct {
	id        uint64
	ancestors []uint64
}

var (
	unregisteredAuthCloneSeq atomic.Uint64
	unregisteredAuthClones   sync.Map
)

func ensureUnregisteredCloneNode(a *Auth) unregisteredCloneNode {
	key := weak.Make(a)
	if existing, ok := unregisteredAuthClones.Load(key); ok {
		if node, okNode := existing.(unregisteredCloneNode); okNode {
			return node
		}
	}
	candidate := unregisteredCloneNode{id: unregisteredAuthCloneSeq.Add(1)}
	actual, loaded := unregisteredAuthClones.LoadOrStore(key, candidate)
	if !loaded {
		runtime.AddCleanup(a, func(k weak.Pointer[Auth]) {
			unregisteredAuthClones.Delete(k)
		}, key)
	}
	node, _ := actual.(unregisteredCloneNode)
	return node
}

func recordUnregisteredAuthClone(src, dst *Auth) {
	if src == nil || dst == nil {
		return
	}
	parentNode := ensureUnregisteredCloneNode(src)
	ancestors := make([]uint64, len(parentNode.ancestors)+1)
	copy(ancestors, parentNode.ancestors)
	ancestors[len(parentNode.ancestors)] = parentNode.id

	dstKey := weak.Make(dst)
	unregisteredAuthClones.Store(dstKey, unregisteredCloneNode{
		id:        unregisteredAuthCloneSeq.Add(1),
		ancestors: ancestors,
	})
	runtime.AddCleanup(dst, func(k weak.Pointer[Auth]) {
		unregisteredAuthClones.Delete(k)
	}, dstKey)
}

func isUnregisteredCloneOf(candidate, ancestor *Auth) bool {
	if candidate == nil || ancestor == nil {
		return false
	}
	if candidate == ancestor {
		return true
	}
	ancVal, okAnc := unregisteredAuthClones.Load(weak.Make(ancestor))
	if !okAnc {
		return false
	}
	ancNode, okAncNode := ancVal.(unregisteredCloneNode)
	if !okAncNode || ancNode.id == 0 {
		return false
	}
	candVal, okCand := unregisteredAuthClones.Load(weak.Make(candidate))
	if !okCand {
		return false
	}
	candNode, okCandNode := candVal.(unregisteredCloneNode)
	if !okCandNode {
		return false
	}
	return slices.Contains(candNode.ancestors, ancNode.id)
}

// ProxyConnectionPoolOverride holds the per-api-key connection-pool settings.
// Omitted fields fall back to the pool defaults (300s idle, 2 idle per host).
type ProxyConnectionPoolOverride struct {
	Enabled             *bool  `json:"enabled,omitempty"`
	IdleConnTimeout     string `json:"idle-conn-timeout,omitempty"`
	MaxIdleConnsPerHost *int   `json:"max-idle-conns-per-host,omitempty"`
}

// Clone deep copies the override so auth snapshots never share mutable state.
func (o *ProxyConnectionPoolOverride) seedKey() string {
	if o == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("pool:")
	if o.Enabled != nil {
		b.WriteString(strconv.FormatBool(*o.Enabled))
	}
	b.WriteByte(0)
	b.WriteString(strings.TrimSpace(o.IdleConnTimeout))
	b.WriteByte(0)
	if o.MaxIdleConnsPerHost != nil {
		b.WriteString(strconv.Itoa(*o.MaxIdleConnsPerHost))
	}
	return b.String()
}

func (o *ProxyConnectionPoolOverride) Clone() *ProxyConnectionPoolOverride {
	if o == nil {
		return nil
	}
	out := &ProxyConnectionPoolOverride{IdleConnTimeout: o.IdleConnTimeout}
	if o.Enabled != nil {
		enabled := *o.Enabled
		out.Enabled = &enabled
	}
	if o.MaxIdleConnsPerHost != nil {
		maxIdle := *o.MaxIdleConnsPerHost
		out.MaxIdleConnsPerHost = &maxIdle
	}
	return out
}

func cloneMetadataValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return CloneMetadata(typed)
	case []string:
		s := make([]string, len(typed))
		copy(s, typed)
		return s
	case []any:
		s := make([]any, len(typed))
		for i, item := range typed {
			s[i] = cloneMetadataValue(item)
		}
		return s
	default:
		return value
	}
}

// CloneMetadata copies nested credential objects and arrays for independent mutation.
func CloneMetadata(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = cloneMetadataValue(value)
	}
	return dst
}

func stableAuthIndex(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:8])
}

// OAuthGrantFingerprint computes a SHA-256 fingerprint of an OAuth grant's tokens and account identity.
func OAuthGrantFingerprint(accessToken, refreshToken, email, accountID string) string {
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	email = strings.ToLower(strings.TrimSpace(email))
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	if accessToken == "" && refreshToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(accessToken + "\x00" + refreshToken + "\x00" + email + "\x00" + accountID))
	return hex.EncodeToString(sum[:])
}

// AuthGrantFingerprint computes a SHA-256 fingerprint of the credential's token grant and account identity.
func AuthGrantFingerprint(a *Auth) string {
	if a == nil {
		return ""
	}
	accessToken := authOuterAccessToken(a)
	if accessToken == "" {
		accessToken = authAccessToken(a)
	}
	if accessToken == "" {
		accessToken = authMetadataString(a, "api_key")
	}
	if accessToken == "" && a.Attributes != nil {
		accessToken = strings.TrimSpace(a.Attributes["api_key"])
	}
	if accessToken == "" {
		accessToken = authMetadataString(a, "session_token")
	}
	if accessToken == "" && a.Attributes != nil {
		accessToken = strings.TrimSpace(a.Attributes["session_token"])
	}
	refreshToken := authRefreshToken(a)
	email := authMetadataString(a, "email")
	if email == "" && a.Attributes != nil {
		email = strings.TrimSpace(a.Attributes["email"])
	}
	accountID := authMetadataString(a, "account_id")
	if accountID == "" && a.Attributes != nil {
		accountID = strings.TrimSpace(a.Attributes["account_id"])
	}
	return OAuthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func (a *Auth) indexSeed() string {
	if a == nil {
		return ""
	}

	if a.Attributes != nil {
		if seed := strings.TrimSpace(a.Attributes[AttributeAuthIndexSeed]); seed != "" {
			return AttributeAuthIndexSeed + ":" + seed
		}
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatName := ""
	baseURL := ""
	apiKey := ""
	filePath := ""
	if a.Attributes != nil {
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		baseURL = strings.TrimSpace(a.Attributes["base_url"])
		apiKey = strings.TrimSpace(a.Attributes["api_key"])
		filePath = strings.TrimSpace(a.Attributes["path"])
		if filePath == "" {
			filePath = strings.TrimSpace(a.Attributes["source"])
		}
	}

	if filePath == "" {
		filePath = strings.TrimSpace(a.FileName)
	}
	if filePath == "" {
		filePath = strings.TrimSpace(a.ID)
	}

	if filePath != "" && strings.HasSuffix(strings.ToLower(filePath), ".json") {
		abs, errAbs := filepath.Abs(filePath)
		if errAbs == nil && strings.TrimSpace(abs) != "" {
			filePath = abs
		}
		filePath = filepath.Clean(filePath)

		authType := ""
		if a.Metadata != nil {
			if rawType, ok := a.Metadata["type"].(string); ok {
				authType = strings.TrimSpace(rawType)
			}
		}
		if authType == "" {
			authType = strings.TrimSpace(provider)
		}
		authType = strings.ToLower(strings.TrimSpace(authType))
		if authType != "" {
			return authType + ":" + filePath
		}
	}

	apiPrefix := ""
	if apiKey != "" {
		switch {
		case compatName != "" || strings.EqualFold(provider, "openai-compatibility"):
			apiPrefix = "openai-compatibility"
		case strings.EqualFold(provider, "gemini"):
			apiPrefix = "gemini-api-key"
		case strings.EqualFold(provider, "gemini-interactions"):
			apiPrefix = "interactions-api-key"
		case strings.EqualFold(provider, "codex"):
			apiPrefix = "codex-api-key"
		case strings.EqualFold(provider, "xai"):
			apiPrefix = "xai-api-key"
		case strings.EqualFold(provider, "claude"):
			apiPrefix = "claude-api-key"
		case strings.EqualFold(provider, "meta"):
			apiPrefix = "meta-api-key"
		}
	}
	if apiPrefix != "" {
		seed := apiPrefix + ":" + strings.TrimSpace(baseURL) + "+" + strings.TrimSpace(apiKey)
		if poolSeed := a.ProxyConnectionPool.seedKey(); poolSeed != "" {
			seed += "\x00" + poolSeed
		}
		return seed
	}

	if id := strings.TrimSpace(a.ID); id != "" {
		return "id:" + id
	}

	return ""
}

// EnsureIndex returns a stable index derived from the auth file name or credential identity.
func (a *Auth) EnsureIndex() string {
	if a == nil {
		return ""
	}
	if existingIndex := strings.TrimSpace(a.Index); existingIndex != "" {
		a.Index = existingIndex
		a.indexAssigned = true
		return existingIndex
	}

	seed := a.indexSeed()
	if seed == "" {
		return ""
	}

	idx := stableAuthIndex(seed)
	a.Index = idx
	a.indexAssigned = true
	return idx
}

// Clone duplicates a model state including nested error details.
func (m *ModelState) Clone() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.Quota = m.Quota.Clone()
	copyState.NonQuota = m.NonQuota.clone()
	if m.LastError != nil {
		copyState.LastError = m.LastError.Clone()
	}
	if m.nonTransientNotFoundError != nil {
		copyState.nonTransientNotFoundError = m.nonTransientNotFoundError.Clone()
	}
	if m.credentialQuotaShadow != nil {
		copyState.credentialQuotaShadow = m.credentialQuotaShadow.cloneShallow()
	}
	return &copyState
}

// cloneShallow copies a shadow state one level deep; shadows never nest.
func (m *ModelState) cloneShallow() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.Quota = m.Quota.Clone()
	copyState.NonQuota = m.NonQuota.clone()
	copyState.credentialQuotaShadow = nil
	if m.LastError != nil {
		copyState.LastError = m.LastError.Clone()
	}
	if m.nonTransientNotFoundError != nil {
		copyState.nonTransientNotFoundError = m.nonTransientNotFoundError.Clone()
	}
	return &copyState
}

func (a *Auth) ProxyInfo() string {
	if a == nil {
		return ""
	}
	proxyStr := strings.TrimSpace(a.ProxyURL)
	if proxyStr == "" {
		return ""
	}
	if idx := strings.Index(proxyStr, "://"); idx > 0 {
		return "via " + proxyStr[:idx] + " proxy"
	}
	return "via proxy"
}

// DisableCoolingOverride returns the auth-scoped disable_cooling override when present.
// The value is read from metadata key "disable_cooling" (or legacy "disable-cooling").
// The second return value distinguishes explicit false from an absent override.
func (a *Auth) DisableCoolingOverride() (bool, bool) {
	if a == nil || a.Metadata == nil {
		return false, false
	}
	if val, ok := a.Metadata["disable_cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	if val, ok := a.Metadata["disable-cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	return false, false
}

// ToolPrefixDisabled returns whether the proxy_ tool name prefix should be
// skipped for this auth. When true, tool names are sent to Anthropic unchanged.
// The value is read from metadata key "tool_prefix_disabled" (or "tool-prefix-disabled").
func (a *Auth) ToolPrefixDisabled() bool {
	if a == nil || a.Metadata == nil {
		return false
	}
	for _, key := range []string{"tool_prefix_disabled", "tool-prefix-disabled"} {
		if val, ok := a.Metadata[key]; ok {
			if parsed, okParse := parseBoolAny(val); okParse {
				return parsed
			}
		}
	}
	return false
}

// RequestRetryOverride returns the auth-scoped request_retry override when present.
// The value is read from metadata key "request_retry" (or legacy "request-retry").
// A negative value is treated as unset and falls back to the global request-retry.
func (a *Auth) RequestRetryOverride() (int, bool) {
	if a == nil || a.Metadata == nil {
		return 0, false
	}
	if val, ok := a.Metadata["request_retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	if val, ok := a.Metadata["request-retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	return 0, false
}

// ParseCredentialBool reads a boolean flag or its legacy string representation.
// The second result distinguishes explicit false from absent or invalid input.
func ParseCredentialBool(val any) (bool, bool) {
	switch typed := val.(type) {
	case bool:
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false, false
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return false, false
		}
		return parsed, true
	default:
		return false, false
	}
}

func parseBoolAny(val any) (bool, bool) {
	switch typed := val.(type) {
	case float64:
		return typed != 0, true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return false, false
		}
		return parsed != 0, true
	default:
		return ParseCredentialBool(val)
	}
}

func parseIntAny(val any) (int, bool) {
	switch typed := val.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func (a *Auth) AccountInfo() (string, string) {
	if a == nil {
		return "", ""
	}
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	switch a.authKindLocked() {
	case AuthKindOAuth:
		if a.Metadata != nil {
			if v, ok := a.Metadata["email"].(string); ok {
				email := strings.TrimSpace(v)
				if email != "" {
					return "oauth", email
				}
			}
			if sa, ok := a.Metadata["service_account"].(map[string]any); ok {
				if v, okEmail := sa["client_email"].(string); okEmail {
					email := strings.TrimSpace(v)
					if email != "" {
						return "oauth", email
					}
				}
			}
		}
		return "oauth", ""
	case AuthKindAPIKey:
		if apiKey := authAttributeLocked(a, AttributeAPIKey); apiKey != "" {
			return "api_key", apiKey
		}
		return "api_key", ""
	default:
		return "", ""
	}
}

// IsCodexUseSIWC reports whether a Codex auth record is configured to use its nested "siwc" section.
func IsCodexUseSIWC(a *Auth) bool {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return isCodexUseSIWCLocked(a)
}

func isCodexUseSIWCLocked(a *Auth) bool {
	if a == nil {
		return false
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" && a.Metadata != nil {
		if rawType, ok := a.Metadata["type"].(string); ok {
			provider = strings.TrimSpace(rawType)
		}
	}
	if provider != "" && !strings.EqualFold(provider, "codex") {
		return false
	}
	if len(a.Attributes) > 0 {
		if raw := strings.TrimSpace(a.Attributes["use_siwc"]); raw != "" {
			if parsed, ok := parseBoolAny(raw); ok {
				return parsed
			}
		}
	}
	if a.Metadata != nil {
		if parsed, ok := parseBoolAny(a.Metadata["use_siwc"]); ok {
			return parsed
		}
	}
	return false
}

// IsCodexClientUserAgent reports whether userAgent identifies a Codex client,
// matching both the built-in Codex client User-Agents and any configured extra User-Agents.
func IsCodexClientUserAgent(userAgent string, extraUserAgents ...string) bool {
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	if ua == "" {
		return false
	}
	if strings.Contains(ua, "codex-desktop") ||
		strings.Contains(ua, "codex desktop") ||
		strings.Contains(ua, "codex-rs") ||
		strings.Contains(ua, "codex_cli_rs") ||
		strings.Contains(ua, "codex-tui") ||
		strings.Contains(ua, "codex_exec") ||
		strings.Contains(ua, "codex-acp") ||
		strings.Contains(ua, "codex_acp") ||
		hasCodexUserAgentProductPrefix(ua, "codex_vscode") {
		return true
	}
	return internalconfig.MatchCodexExtraUserAgent(userAgent, extraUserAgents)
}

// hasCodexUserAgentProductPrefix reports whether lowerTrimmedUA matches product
// at a product-token boundary (exact match or followed by '/', ' ', or '\t').
func hasCodexUserAgentProductPrefix(lowerTrimmedUA, product string) bool {
	if lowerTrimmedUA == product {
		return true
	}
	if !strings.HasPrefix(lowerTrimmedUA, product) {
		return false
	}
	next := lowerTrimmedUA[len(product)]
	return next == '/' || next == ' ' || next == '\t'
}

func headerValueFromHTTPHeader(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

type codexClientRequestContextKey struct{}
type codexExtraUserAgentsContextKey struct{}

type codexExtraUserAgentsSnapshot struct {
	values []string
}

// WithCodexExtraUserAgents stores configured extra Codex client User-Agent identifiers in ctx.
// Even an empty list is stored as an explicit snapshot so later asynchronous stages do not
// re-read a hot-reloaded configuration for an in-flight request.
func WithCodexExtraUserAgents(ctx context.Context, extraUserAgents []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized := internalconfig.NormalizeCodexExtraUserAgents(extraUserAgents)
	return context.WithValue(ctx, codexExtraUserAgentsContextKey{}, codexExtraUserAgentsSnapshot{
		values: slices.Clone(normalized),
	})
}

// WithCodexExtraUserAgentsIfUnset stores configured extra Codex client User-Agent identifiers
// in ctx only when ctx does not already carry an explicit snapshot (including an empty snapshot).
func WithCodexExtraUserAgentsIfUnset(ctx context.Context, extraUserAgents []string) context.Context {
	if _, hasSnapshot := codexExtraUserAgentsSnapshotFromContext(ctx); hasSnapshot {
		return ctx
	}
	return WithCodexExtraUserAgents(ctx, extraUserAgents)
}

func codexExtraUserAgentsSnapshotFromContext(ctx context.Context) ([]string, bool) {
	if ctx == nil {
		return nil, false
	}
	snapshot, ok := ctx.Value(codexExtraUserAgentsContextKey{}).(codexExtraUserAgentsSnapshot)
	if !ok {
		return nil, false
	}
	return snapshot.values, true
}

// CodexExtraUserAgentsFromContext returns a copy of any configured extra Codex client
// User-Agent identifiers attached to ctx.
func CodexExtraUserAgentsFromContext(ctx context.Context) []string {
	extra, ok := codexExtraUserAgentsSnapshotFromContext(ctx)
	if !ok || len(extra) == 0 {
		return nil
	}
	return slices.Clone(extra)
}

// WithCodexClientRequest stores the resolved Codex client detection flag in ctx
// so asynchronous post-request paths do not read a reused gin.Context.
func WithCodexClientRequest(ctx context.Context, isCodexClient bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexClientRequestContextKey{}, isCodexClient)
}

// IsCodexClientRequest reports whether the request originates from a Codex client.
func IsCodexClientRequest(ctx context.Context, clientHeaders ...http.Header) bool {
	extra, _ := codexExtraUserAgentsSnapshotFromContext(ctx)
	return isCodexClientRequestWithExtra(ctx, extra, false, clientHeaders...)
}

func isCodexClientRequestWithExtra(ctx context.Context, extra []string, checkGinBeforeSnapshot bool, clientHeaders ...http.Header) bool {
	for _, headers := range clientHeaders {
		if IsCodexClientUserAgent(headerValueFromHTTPHeader(headers, "User-Agent"), extra...) {
			return true
		}
	}
	if ctx != nil {
		if checkGinBeforeSnapshot {
			if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
				if IsCodexClientUserAgent(headerValueFromHTTPHeader(ginCtx.Request.Header, "User-Agent"), extra...) {
					return true
				}
			}
		}
		if isCodex, ok := ctx.Value(codexClientRequestContextKey{}).(bool); ok {
			return isCodex
		}
		if !checkGinBeforeSnapshot {
			if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
				if IsCodexClientUserAgent(headerValueFromHTTPHeader(ginCtx.Request.Header, "User-Agent"), extra...) {
					return true
				}
			}
		}
	}
	return false
}

// IsCodexUseSIWCForRequest reports whether a request should use the nested SIWC credential section.
// Requests from Codex clients ignore use_siwc and always use non-SIWC credentials.
func IsCodexUseSIWCForRequest(ctx context.Context, a *Auth, clientHeaders ...http.Header) bool {
	if !IsCodexUseSIWC(a) {
		return false
	}
	if IsCodexClientRequest(ctx, clientHeaders...) {
		return false
	}
	return true
}

// SupportsCodexVideo checks static routing eligibility. Actual app entitlement
// is determined by the upstream service, not the subscription name.
func SupportsCodexVideo(ctx context.Context, a *Auth, headers http.Header) bool {
	if a == nil || a.Provider != "codex" || a.AuthKind() != AuthKindOAuth || a.Attributes["base_url"] != "" || a.Attributes["api_key"] != "" || IsCodexUseSIWCForRequest(ctx, a, headers) {
		return false
	}
	account, _ := a.Metadata["account_id"].(string)
	return strings.TrimSpace(account) != ""
}

// OuterExpirationTime extracts the outer credential expiration timestamp, ignoring the nested "siwc" section.
func (a *Auth) OuterExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authOuterAccessToken(a)
	if tokenStr != "" && a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr {
		return time.Unix(0, 0), true
	}
	if tokenStr != "" {
		if jwtExp, ok := parseJWTExp(tokenStr); ok {
			return jwtExp, true
		}
	}
	if ts, ok := expirationFromMap(a.Metadata); ok {
		return ts, true
	}
	return time.Time{}, false
}

// ExpirationTime attempts to extract the active credential expiration timestamp from metadata.
// When use_siwc is enabled on a Codex credential, the active SIWC section expiration is returned.
func (a *Auth) ExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if IsCodexUseSIWC(a) {
		siwcToken := authSIWCTokenField(a, "access_token")
		if a.isSIWCAccessTokenRejected(siwcToken) {
			return time.Unix(0, 0), true
		}
		return a.SIWCExpirationTime()
	}
	return a.OuterExpirationTime()
}

// CodexOuterRefreshLead is the conservative proactive refresh lead time before
// the nominal 10-day Codex OAuth JWT expiration, refreshing tokens well ahead
// of early upstream access-token invalidation.
const CodexOuterRefreshLead = 96 * time.Hour

// CodexSIWCRefreshLead is the minimum remaining validity required before refreshing
// a Sign in with ChatGPT (SIWC) token, matching pi's DEFAULT_OAUTH_MINIMUM_VALIDITY_MS (5 minutes).
const CodexSIWCRefreshLead = 5 * time.Minute

// SIWCEarliestRefreshTime returns the server's lower bound for SIWC token renewal.
func (a *Auth) SIWCEarliestRefreshTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwc, _ := a.Metadata["siwc"].(map[string]any)
	return lookupMetadataTime(siwc, "earliest_refresh_at")
}

// SIWCStatus represents the read-only validity state of a Codex SIWC credential.
type SIWCStatus string

const (
	SIWCStatusOff     SIWCStatus = "off"
	SIWCStatusValid   SIWCStatus = "valid"
	SIWCStatusInvalid SIWCStatus = "invalid"
)

// SIWCRealExpirationTime extracts the real (unbuffered) expiration timestamp for the nested
// "siwc" access token. It reads "expires_at" (saved from OAuth expires_in) or the JWT "exp"
// claim of "access_token", without using the margin-deducted "expired" field.
func (a *Auth) SIWCRealExpirationTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false
	}
	if ts, okExp := lookupMetadataTime(siwcMap, "expires_at", "expiresAt"); okExp && !ts.IsZero() {
		return ts, true
	}
	if expiresIn, okExpiresIn := parseRelativeExpirySeconds(siwcMap); okExpiresIn {
		if ts, okTs := lookupMetadataTime(siwcMap, "last_refresh", "lastRefresh", "timestamp", "issued_at", "issuedAt"); okTs && !ts.IsZero() {
			return ts.Add(time.Duration(expiresIn) * time.Second), true
		}
	}
	if rawToken, okTok := siwcMap["access_token"].(string); okTok && strings.TrimSpace(rawToken) != "" {
		if jwtExp, okJWT := parseJWTExp(rawToken); okJWT && !jwtExp.IsZero() {
			return jwtExp, true
		}
	}
	return time.Time{}, false
}

func (a *Auth) isSIWCAccessTokenRejected(siwcToken string) bool {
	if a == nil {
		return false
	}
	siwcToken = strings.TrimSpace(siwcToken)
	if siwcToken == "" {
		return false
	}
	return (a.RejectedSIWCAccessToken != "" && a.RejectedSIWCAccessToken == siwcToken) ||
		(a.RejectedAccessToken != "" && a.RejectedAccessToken == siwcToken)
}

// CodexSIWCStatus evaluates the local SIWC credential status ("off", "valid", or "invalid")
// at the given time without triggering any refresh or upstream request.
func (a *Auth) CodexSIWCStatus(now time.Time) SIWCStatus {
	if a == nil || !IsCodexUseSIWC(a) {
		return SIWCStatusOff
	}
	siwcToken := authSIWCTokenField(a, "access_token")
	if siwcToken == "" {
		return SIWCStatusInvalid
	}
	if now.IsZero() {
		now = time.Now()
	}
	realExp, okExp := a.SIWCRealExpirationTime()
	if !okExp || realExp.IsZero() || !realExp.After(now) {
		return SIWCStatusInvalid
	}
	if a.isSIWCAccessTokenRejected(siwcToken) {
		return SIWCStatusInvalid
	}
	return SIWCStatusValid
}

// SIWCExpirationTime extracts the expiration timestamp from the nested "siwc" metadata section.
func (a *Auth) SIWCExpirationTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false
	}
	if ts, okExp := expirationFromMap(siwcMap); okExp && !ts.IsZero() {
		return ts, true
	}
	if rawToken, okTok := siwcMap["access_token"].(string); okTok && strings.TrimSpace(rawToken) != "" {
		if jwtExp, okJWT := parseJWTExp(rawToken); okJWT && !jwtExp.IsZero() {
			return jwtExp, true
		}
	}
	return time.Time{}, false
}

func codexOuterLastRefresh(a *Auth) time.Time {
	if a == nil {
		return time.Time{}
	}
	metaLast, hasMetaLast := authLastRefreshTimestamp(a)
	if a.Metadata != nil {
		if siwcMap, ok := a.Metadata["siwc"].(map[string]any); ok && len(siwcMap) > 0 {
			if hasMetaLast {
				return metaLast
			}
			return time.Time{}
		}
	}
	return a.EffectiveLastRefreshedAt()
}

// CodexOuterNeedsRefresh evaluates the outer credential refresh due time and whether it needs refresh at now.
func CodexOuterNeedsRefresh(a *Auth, now time.Time) (dueAt time.Time, hasRefresh bool, needsRefresh bool) {
	if a == nil {
		return time.Time{}, false, false
	}
	if authRefreshToken(a) == "" {
		return time.Time{}, false, false
	}
	hasRefresh = true

	if a.RejectedRefreshToken != "" && authRefreshToken(a) == a.RejectedRefreshToken {
		if expiry, hasExpiry := a.OuterExpirationTime(); hasExpiry && !expiry.IsZero() {
			if expiry.After(now) {
				return expiry, true, false
			}
			if IsCodexUseSIWC(a) {
				return time.Time{}, false, false
			}
			return now, true, true
		}
		return time.Time{}, false, false
	}

	outerToken := authOuterAccessToken(a)
	if outerToken == "" || (a.RejectedAccessToken != "" && a.RejectedAccessToken == outerToken) {
		return now, true, true
	}

	lastRefresh := codexOuterLastRefresh(a)
	expiry, hasExpiry := a.OuterExpirationTime()

	if pref := authPreferredInterval(a); pref > 0 {
		candidates := make([]time.Time, 0, 2)
		if hasExpiry && !expiry.IsZero() {
			candidates = append(candidates, expiryRefreshDue(lastRefresh, expiry, pref))
		}
		if lastRefresh.IsZero() {
			return now, true, true
		}
		candidates = append(candidates, lastRefresh.Add(pref))
		next := candidates[0]
		for _, candidate := range candidates[1:] {
			if candidate.Before(next) {
				next = candidate
			}
		}
		if !next.After(now) {
			return now, true, true
		}
		return next, true, false
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	if provider == "" {
		provider = strings.ToLower(authMetadataString(a, "type"))
	}
	lead := ProviderRefreshLead(provider, a.Runtime)
	if lead == nil && provider == "codex" {
		d := CodexOuterRefreshLead
		lead = &d
	}
	if lead == nil {
		return time.Time{}, false, false
	}
	if *lead <= 0 {
		if hasExpiry && !expiry.IsZero() {
			if !expiry.After(now) {
				return now, true, true
			}
			return expiry, true, false
		}
		return time.Time{}, false, false
	}
	if hasExpiry && !expiry.IsZero() {
		due := expiryRefreshDue(lastRefresh, expiry, *lead)
		if !due.After(now) {
			return now, true, true
		}
		return due, true, false
	}
	if !lastRefresh.IsZero() {
		due := lastRefresh.Add(*lead)
		if !due.After(now) {
			return now, true, true
		}
		return due, true, false
	}
	return now, true, true
}

// CodexSIWCNeedsRefresh evaluates the nested "siwc" credential section refresh due time and whether it needs refresh at now.
func CodexSIWCNeedsRefresh(a *Auth, now time.Time) (dueAt time.Time, hasRefresh bool, needsRefresh bool) {
	return codexSIWCNeedsRefresh(a, now, false)
}

func codexSIWCNeedsRefresh(a *Auth, now time.Time, managedByHome bool) (dueAt time.Time, hasRefresh bool, needsRefresh bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false, false
	}
	refreshToken, _ := siwcMap["refresh_token"].(string)
	clientID, _ := siwcMap["client_id"].(string)
	if (!managedByHome && strings.TrimSpace(refreshToken) == "") || strings.TrimSpace(clientID) == "" {
		return time.Time{}, false, false
	}
	hasRefresh = true

	if a.RejectedSIWCRefreshToken != "" && strings.TrimSpace(refreshToken) == a.RejectedSIWCRefreshToken {
		if expiry, hasExpiry := a.SIWCExpirationTime(); hasExpiry && !expiry.IsZero() {
			if expiry.After(now) {
				return expiry, true, false
			}
			if !IsCodexUseSIWC(a) {
				return time.Time{}, false, false
			}
			return now, true, true
		}
		return time.Time{}, false, false
	}

	siwcToken, _ := siwcMap["access_token"].(string)
	siwcToken = strings.TrimSpace(siwcToken)
	due := now
	if siwcToken != "" && !a.isSIWCAccessTokenRejected(siwcToken) {
		// The legacy expired field already includes a margin; prefer the real expiry.
		expiry, hasExpiry := a.SIWCRealExpirationTime()
		if !hasExpiry {
			expiry, hasExpiry = a.SIWCExpirationTime()
		}
		lastRefresh, okLast := lookupMetadataTime(siwcMap, "last_refresh", "lastRefresh")
		if hasExpiry && !expiry.IsZero() {
			due = expiryRefreshDue(lastRefresh, expiry, CodexSIWCRefreshLead)
		} else if okLast && !lastRefresh.IsZero() {
			due = lastRefresh.Add(CodexSIWCRefreshLead)
		}
	}
	if earliest, okEarliest := a.SIWCEarliestRefreshTime(); okEarliest && earliest.After(due) {
		due = earliest
	}
	if !due.After(now) {
		return now, true, true
	}
	return due, true, false
}

// OuterAccessTokenExpirationTime returns the expiration time of the outer access_token,
// ignoring the nested "siwc" section.
func (a *Auth) OuterAccessTokenExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authOuterAccessToken(a)
	if tokenStr == "" {
		return time.Time{}, false
	}
	if a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr {
		return time.Unix(0, 0), true
	}
	if jwtExp, ok := parseJWTExp(tokenStr); ok {
		return jwtExp, true
	}
	return a.OuterExpirationTime()
}

// AccessTokenExpirationTimeForRequest returns the expiration time of the access_token
// selected for the request context and client headers.
func (a *Auth) AccessTokenExpirationTimeForRequest(ctx context.Context, clientHeaders ...http.Header) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if IsCodexUseSIWC(a) && !IsCodexUseSIWCForRequest(ctx, a, clientHeaders...) {
		return a.OuterAccessTokenExpirationTime()
	}
	return a.AccessTokenExpirationTime()
}

// AccessTokenExpirationTime returns the expiration time of the specific access_token.
// If the access_token is a JWT, its exp claim takes strict precedence.
func (a *Auth) AccessTokenExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authAccessToken(a)
	if tokenStr == "" {
		return time.Time{}, false
	}
	if (a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr) || (IsCodexUseSIWC(a) && a.isSIWCAccessTokenRejected(tokenStr)) {
		return time.Unix(0, 0), true
	}
	if jwtExp, ok := parseJWTExp(tokenStr); ok {
		return jwtExp, true
	}
	if IsCodexUseSIWC(a) {
		if realExp, ok := a.SIWCRealExpirationTime(); ok && !realExp.IsZero() {
			return realExp, true
		}
	}
	return a.ExpirationTime()
}

// HasValidAccessToken returns whether the auth has a non-empty access token that is unexpired at the given time.
func (a *Auth) HasValidAccessToken(now time.Time) bool {
	if a == nil {
		return false
	}
	tokenStr := authAccessToken(a)
	if tokenStr == "" {
		return false
	}
	if exp, ok := a.AccessTokenExpirationTime(); ok {
		return exp.After(now)
	}
	return true
}

const (
	RenewalStateSignInRequired        = "sign_in_required"
	RenewalStateExpiredSignInRequired = "expired_sign_in_required"
	RenewalStateRetryScheduled        = "retry_scheduled"
	RenewalStateRenewalVerified       = "renewal_verified"
	RenewalStateAwaitingFirstRenewal  = "awaiting_first_renewal"
	RenewalStateDisabled              = "disabled"

	RecoveryStageSignInRequired    = "sign_in_required"
	RecoveryStageCredentialSaved   = "credential_saved"
	RecoveryStageQuotaBlocked      = "quota_blocked"
	RecoveryStageRenewalVerified   = "renewal_verified"
	RecoveryStageInferenceVerified = "inference_verified"
	RecoveryStageLoaded            = "loaded"
)

// RenewalStateAt returns the structured renewal lifecycle state at the given time.
func (a *Auth) RenewalStateAt(now time.Time) string {
	if a == nil {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	if hasClaudeAccountOnHoldDisabled(a) {
		return RenewalStateDisabled
	}
	if a.RequiresSignIn {
		if !a.HasValidAccessToken(now) || hasUnauthorizedAuthFailure(a) {
			return RenewalStateExpiredSignInRequired
		}
		return RenewalStateSignInRequired
	}
	if a.RefreshError != nil {
		if (a.Disabled || a.Status == StatusDisabled) && !a.RefreshError.Retryable && a.NextRefreshAfter.IsZero() {
			return RenewalStateDisabled
		}
		return RenewalStateRetryScheduled
	}
	if a.RenewalVerified {
		return RenewalStateRenewalVerified
	}
	return RenewalStateAwaitingFirstRenewal
}

// RecoveryStageAt returns the structured post-login / runtime adoption and verification stage at the given time.
func (a *Auth) RecoveryStageAt(now time.Time) string {
	if a == nil {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	if a.RequiresSignIn {
		return RecoveryStageSignInRequired
	}
	if a.hasActiveQuotaBlock(now) {
		return RecoveryStageQuotaBlocked
	}
	if a.RenewalVerified {
		return RecoveryStageRenewalVerified
	}
	if a.InferenceVerified {
		return RecoveryStageInferenceVerified
	}
	return RecoveryStageLoaded
}

func (a *Auth) hasActiveQuotaBlock(now time.Time) bool {
	if a == nil {
		return false
	}
	if a.Quota.Exceeded && !a.Quota.NextRecoverAt.IsZero() && a.Quota.NextRecoverAt.After(now) {
		return true
	}
	if a.Unavailable && !a.NextRetryAfter.IsZero() && a.NextRetryAfter.After(now) &&
		a.LastError != nil && a.LastError.HTTPStatus == http.StatusTooManyRequests {
		return true
	}
	for _, ms := range a.ModelStates {
		if ms == nil {
			continue
		}
		if ms.Quota.Exceeded && !ms.Quota.NextRecoverAt.IsZero() && ms.Quota.NextRecoverAt.After(now) {
			return true
		}
		if ms.Unavailable && !ms.NextRetryAfter.IsZero() && ms.NextRetryAfter.After(now) &&
			ms.LastError != nil && ms.LastError.HTTPStatus == http.StatusTooManyRequests {
			return true
		}
	}
	return false
}

var (
	refreshLeadMu        sync.RWMutex
	refreshLeadFactories = make(map[string]func() *time.Duration)
)

func RegisterRefreshLeadProvider(provider string, factory func() *time.Duration) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || factory == nil {
		return
	}
	refreshLeadMu.Lock()
	refreshLeadFactories[provider] = factory
	refreshLeadMu.Unlock()
}

var expireKeys = [...]string{"expired", "expire", "expires_at", "expiresAt", "expiry", "expires"}

func expirationFromMap(meta map[string]any) (time.Time, bool) {
	if meta == nil {
		return time.Time{}, false
	}
	for _, key := range expireKeys {
		if v, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(v); ok1 {
				return ts, true
			}
		}
	}
	if expiresIn, okExpiresIn := parseRelativeExpirySeconds(meta); okExpiresIn {
		if timestamp, okTimestamp := parseRelativeExpiryTimestamp(meta); okTimestamp {
			return timestamp.Add(time.Duration(expiresIn) * time.Second), true
		}
	}
	for _, nestedKey := range []string{"token", "Token"} {
		if nested, ok := meta[nestedKey]; ok {
			switch val := nested.(type) {
			case map[string]any:
				if ts, ok1 := expirationFromMap(val); ok1 {
					return ts, true
				}
			case map[string]string:
				temp := make(map[string]any, len(val))
				for k, v := range val {
					temp[k] = v
				}
				if ts, ok1 := expirationFromMap(temp); ok1 {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

// parseJWTExp extracts the "exp" claim timestamp from a JWT token string without signature verification.
func parseJWTExp(token string) (time.Time, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return time.Time{}, false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payloadSegment := parts[1]
	var (
		payloadBytes []byte
		errDecode    error
	)
	switch len(payloadSegment) % 4 {
	case 2:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment + "==")
	case 3:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment + "=")
	default:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment)
	}
	if errDecode != nil {
		payloadBytes, errDecode = base64.RawURLEncoding.DecodeString(payloadSegment)
		if errDecode != nil {
			return time.Time{}, false
		}
	}
	var claims struct {
		Exp any `json:"exp"`
	}
	if errJSON := json.Unmarshal(payloadBytes, &claims); errJSON != nil {
		return time.Time{}, false
	}
	if claims.Exp == nil {
		return time.Time{}, false
	}
	switch expVal := claims.Exp.(type) {
	case float64:
		if expVal > 0 {
			return normaliseUnix(int64(expVal)), true
		}
	case int64:
		if expVal > 0 {
			return normaliseUnix(expVal), true
		}
	case int:
		if expVal > 0 {
			return normaliseUnix(int64(expVal)), true
		}
	case string:
		if sec, errParse := strconv.ParseInt(strings.TrimSpace(expVal), 10, 64); errParse == nil && sec > 0 {
			return normaliseUnix(sec), true
		}
	}
	return time.Time{}, false
}

func parseRelativeExpirySeconds(meta map[string]any) (int, bool) {
	for _, key := range []string{"expires_in", "expiresIn"} {
		if value, ok := meta[key]; ok {
			if seconds, okSeconds := parseIntAny(value); okSeconds && seconds > 0 {
				return seconds, true
			}
		}
	}
	return 0, false
}

func parseRelativeExpiryTimestamp(meta map[string]any) (time.Time, bool) {
	for _, key := range []string{"timestamp", "issued_at", "issuedAt"} {
		if value, ok := meta[key]; ok {
			if timestamp, okTimestamp := parseTimeValue(value); okTimestamp && !timestamp.IsZero() {
				return timestamp, true
			}
		}
	}
	return time.Time{}, false
}

func ProviderRefreshLead(provider string, runtime any) *time.Duration {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if runtime != nil {
		if eval, ok := runtime.(interface{ RefreshLead() *time.Duration }); ok {
			if lead := eval.RefreshLead(); lead != nil && *lead > 0 {
				return lead
			}
		}
	}
	refreshLeadMu.RLock()
	factory := refreshLeadFactories[provider]
	refreshLeadMu.RUnlock()
	if factory != nil {
		if lead := factory(); lead != nil && *lead > 0 {
			return lead
		}
		return nil
	}
	if provider == "codex" {
		d := CodexOuterRefreshLead
		return &d
	}
	return nil
}

var lastRefreshMetadataKeys = baseauth.LastRefreshMetadataKeys

func isValidRefreshTimestamp(ts time.Time) bool {
	return baseauth.IsValidRefreshTimestamp(ts)
}

func normalizeValidRefreshTimestamp(ts time.Time) (time.Time, bool) {
	if !isValidRefreshTimestamp(ts) {
		return time.Time{}, false
	}
	return ts.UTC(), true
}

// LastRefreshTimestampFromMetadata extracts a valid, JSON-serializable, non-zero
// last-refresh timestamp in UTC from credential metadata using the canonical
// refresh timestamp keys, skipping invalid or out-of-range values before trying
// fallback aliases.
func LastRefreshTimestampFromMetadata(meta map[string]any) (time.Time, bool) {
	return baseauth.LastRefreshTimestampFromMetadata(meta)
}

// EffectiveLastRefreshedAt returns the latest valid non-zero refresh timestamp
// known for this credential across its runtime LastRefreshedAt field and
// persisted metadata/attributes.
func (a *Auth) EffectiveLastRefreshedAt() time.Time {
	if a == nil {
		return time.Time{}
	}
	var last time.Time
	if isValidRefreshTimestamp(a.LastRefreshedAt) {
		last = a.LastRefreshedAt.UTC()
	}
	if metaLast, ok := authLastRefreshTimestamp(a); ok && (last.IsZero() || metaLast.After(last)) {
		last = metaLast
	}
	return last
}

// ReconcileLastRefreshedAt computes the resulting LastRefreshedAt when updating
// an existing credential with a replacement snapshot or mutation. When
// credentials did not change, the latest valid refresh timestamp across both
// existing and incoming credentials is preserved. When credentials changed,
// the prior grant's runtime LastRefreshedAt is never inherited.
func ReconcileLastRefreshedAt(existing, incoming *Auth, credChanged bool) time.Time {
	if incoming == nil {
		return time.Time{}
	}
	if existing == nil || !credChanged {
		effectiveIncoming := incoming.EffectiveLastRefreshedAt()
		if existing != nil {
			if effectiveExisting := existing.EffectiveLastRefreshedAt(); effectiveExisting.After(effectiveIncoming) {
				return effectiveExisting
			}
		}
		return effectiveIncoming
	}
	// Credentials changed: do not inherit the prior grant's runtime LastRefreshedAt
	// (including when Manager.Modify cloned existing before mutating fields).
	if !incoming.LastRefreshedAt.IsZero() && incoming.LastRefreshedAt.Equal(existing.LastRefreshedAt) {
		if metaLast, ok := authLastRefreshTimestamp(incoming); ok {
			return metaLast
		}
		return time.Time{}
	}
	return incoming.EffectiveLastRefreshedAt()
}

func parseTimeValue(v any) (time.Time, bool) {
	return baseauth.ParseTimeValue(v)
}

func normaliseUnix(raw int64) time.Time {
	return baseauth.NormaliseUnixTimestamp(raw)
}
