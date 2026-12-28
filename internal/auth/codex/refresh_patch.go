package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/MoeForge/moego/json"
)

var codexSIWCRemovableCredentialKeys = []string{
	"access_token",
	"accessToken",
	"refresh_token",
	"refreshToken",
	"id_token",
	"idToken",
	"expired",
	"expire",
	"expires_at",
	"expiresAt",
	"expiry",
	"expires",
	"expires_in",
	"expiresIn",
	"earliest_refresh_at",
	"timestamp",
	"issued_at",
	"issuedAt",
	"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt",
}

var codexSIWCCredentialKeys = append(
	append([]string(nil), codexSIWCRemovableCredentialKeys...),
	"client_id", "device_id", "scope", "scopes",
)

// CredentialRefreshPatch shares an immutable partition result and a separate
// persistence acknowledgement across Auth clones.
// Its original token identities (both in-memory and on-disk baselines) act as versions,
// independent of timestamp precision.
type CredentialRefreshPatch struct {
	allowDiskAPIKeyMetadata bool
	outerBefore             map[string]any
	outerDiskBefore         map[string]any
	outerAfter              map[string]any
	siwcBefore              map[string]any
	siwcDiskBefore          map[string]any
	siwcAfter               map[string]any
	baselineOuterRefresh    string
	baselineSIWCRefresh     string
	upstreamRefreshed       bool
	outerErr                error
	siwcErr                 error
	// Auth clones share the result, but may persist it independently.
	persisted atomic.Bool
}

// NewCredentialRefreshPatch records only credential partitions actually refreshed.
func NewCredentialRefreshPatch(before, after map[string]any, outer, siwc bool) *CredentialRefreshPatch {
	patch := NewCredentialRefreshPatchWithDiskBaseline(before, nil, after, outer, siwc)
	patch.upstreamRefreshed = outer || siwc
	return patch
}

// NewCredentialRefreshPatchWithDiskBaseline records both the in-memory baseline (before)
// and the on-disk baseline (diskBefore) observed under the file lock before refreshing to after.
func NewCredentialRefreshPatchWithDiskBaseline(before, diskBefore, after map[string]any, outer, siwc bool) *CredentialRefreshPatch {
	patch := &CredentialRefreshPatch{
		upstreamRefreshed:    outer || siwc,
		baselineOuterRefresh: lookupRefreshTokenField(diskBefore, before, false),
		baselineSIWCRefresh:  lookupRefreshTokenField(diskBefore, before, true),
	}
	if outer {
		patch.outerBefore = credentialFields(before, codexOuterCredentialKeys)
		if len(diskBefore) > 0 {
			patch.outerDiskBefore = credentialFields(diskBefore, codexOuterCredentialKeys)
		}
		patch.outerAfter = credentialFields(after, codexOuterCredentialKeys)
	}
	if siwc {
		beforeSIWC, _ := before["siwc"].(map[string]any)
		diskBeforeSIWC, _ := diskBefore["siwc"].(map[string]any)
		afterSIWC, _ := after["siwc"].(map[string]any)
		patch.siwcBefore = credentialFields(beforeSIWC, codexSIWCCredentialKeys)
		if len(diskBeforeSIWC) > 0 {
			patch.siwcDiskBefore = credentialFields(diskBeforeSIWC, codexSIWCCredentialKeys)
		}
		patch.siwcAfter = credentialFields(afterSIWC, codexSIWCCredentialKeys)
	}
	return patch
}

func lookupRefreshTokenField(diskBefore, memBefore map[string]any, siwc bool) string {
	for _, src := range []map[string]any{diskBefore, memBefore} {
		if len(src) == 0 {
			continue
		}
		target := src
		if siwc {
			nested, ok := src["siwc"].(map[string]any)
			if !ok || len(nested) == 0 {
				continue
			}
			target = nested
		}
		if rt, ok := target["refresh_token"].(string); ok && rt != "" {
			return rt
		}
	}
	return ""
}

func credentialFields(metadata map[string]any, keys []string) map[string]any {
	fields := make(map[string]any)
	for _, key := range keys {
		if value, ok := metadata[key]; ok {
			fields[key] = value
		}
	}
	return cloneStringAnyMap(fields)
}

var codexCredentialAliasGroups = [][]string{
	{"access_token", "accessToken"},
	{"refresh_token", "refreshToken"},
	{"id_token", "idToken"},
	{"account_id", "accountId"},
	{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"},
	{"expired", "expire", "expires_at", "expiresAt", "expiry", "expires"},
	{"expires_in", "expiresIn"},
	{"issued_at", "issuedAt"},
}

func firstCredentialFieldValue(m map[string]any, keys ...string) any {
	for _, key := range keys {
		if val, ok := m[key]; ok && val != nil {
			if s, okStr := val.(string); !okStr || strings.TrimSpace(s) != "" {
				return val
			}
		}
	}
	return nil
}

func isAliasOfPresentKey(key string, target map[string]any) bool {
	for _, group := range codexCredentialAliasGroups {
		inGroup := false
		for _, k := range group {
			if k == key {
				inGroup = true
				break
			}
		}
		if !inGroup {
			continue
		}
		for _, k := range group {
			if k != key {
				if _, exists := target[k]; exists {
					return true
				}
			}
		}
	}
	return false
}

// SameOuterCredentialVersion reports whether two Codex metadata maps represent
// the same outer token identity across snake_case and camelCase field aliases.
func SameOuterCredentialVersion(a, b map[string]any) bool {
	for _, keys := range [][]string{
		{"access_token", "accessToken"},
		{"refresh_token", "refreshToken"},
		{"id_token", "idToken"},
		{"account_id", "accountId"},
	} {
		if !reflect.DeepEqual(firstCredentialFieldValue(a, keys...), firstCredentialFieldValue(b, keys...)) {
			return false
		}
	}
	return true
}

// SameSIWCCredentialVersion reports whether two Codex metadata maps represent
// the same SIWC partition token identity.
func SameSIWCCredentialVersion(a, b map[string]any) bool {
	aSIWC, _ := a["siwc"].(map[string]any)
	bSIWC, _ := b["siwc"].(map[string]any)
	return sameCredentialVersion(aSIWC, bSIWC)
}

// SameAPIKeyCredentialVersion reports whether two API-key-only Codex metadata
// maps represent the same static API key credential identity.
func SameAPIKeyCredentialVersion(a, b map[string]any) bool {
	for _, keys := range [][]string{
		{"api_key", "apiKey", "api-key"},
		{"access_token", "accessToken"},
	} {
		if !reflect.DeepEqual(firstCredentialFieldValue(a, keys...), firstCredentialFieldValue(b, keys...)) {
			return false
		}
	}
	return true
}

// OuterCredentialVersionDigest returns a stable digest of the outer Codex
// credential token identity across snake_case and camelCase field aliases.
func OuterCredentialVersionDigest(m map[string]any) string {
	parts := [4]any{
		firstCredentialFieldValue(m, "access_token", "accessToken"),
		firstCredentialFieldValue(m, "refresh_token", "refreshToken"),
		firstCredentialFieldValue(m, "id_token", "idToken"),
		firstCredentialFieldValue(m, "account_id", "accountId"),
	}
	raw, errMarshal := json.Marshal(parts)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func sameCredentialVersion(a, b map[string]any) bool {
	if !SameOuterCredentialVersion(a, b) {
		return false
	}
	for _, key := range []string{"client_id", "device_id"} {
		if !reflect.DeepEqual(firstCredentialFieldValue(a, key), firstCredentialFieldValue(b, key)) {
			return false
		}
	}
	return true
}

func matchesBaselineOrAfter(target, memBefore, diskBefore, after map[string]any) (matched bool, effectiveBefore map[string]any) {
	if len(diskBefore) > 0 && sameCredentialVersion(target, diskBefore) {
		return true, diskBefore
	}
	if sameCredentialVersion(target, memBefore) {
		return true, memBefore
	}
	if len(after) > 0 && sameCredentialVersion(target, after) {
		return true, after
	}
	return false, nil
}

func isEmptyCredentialFieldValue(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

func applyCredentialFields(disk, before, after map[string]any, removableKeys []string) {
	for key, value := range after {
		// Preserve fields changed on disk that the refresh did not modify,
		// unless disk currently lacks a non-empty value for this key while
		// holding an alias key that will be cleaned up below.
		oldValue, existed := before[key]
		diskValue, existsOnDisk := disk[key]
		if !existed || !reflect.DeepEqual(oldValue, value) || ((!existsOnDisk || isEmptyCredentialFieldValue(diskValue)) && isAliasOfPresentKey(key, disk)) {
			disk[key] = value
		}
	}
	for _, key := range removableKeys {
		if _, has := after[key]; has {
			continue
		}
		if _, had := before[key]; had {
			delete(disk, key)
			continue
		}
		if _, hadDisk := disk[key]; hadDisk && isAliasOfPresentKey(key, after) {
			delete(disk, key)
		}
	}
}

// IsCodexCredentialKey reports whether key belongs to a Codex credential partition or switch
// managed by CredentialRefreshPatch.
func IsCodexCredentialKey(key string) bool {
	if strings.EqualFold(key, "siwc") || strings.EqualFold(key, "use_siwc") {
		return true
	}
	for _, k := range codexOuterCredentialKeys {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// Pending reports whether a rotation still needs to reach the credential store.
func (p *CredentialRefreshPatch) Pending() bool {
	return (p.RefreshedOuter() || p.RefreshedSIWC()) && !p.persisted.Load()
}

// RecordPersistence acknowledges a successful write to all clones. If a
// concurrent rotation won, only the saved snapshot has the authoritative data;
// other clones must save or reload before attempting another rotation.
func (p *CredentialRefreshPatch) RecordPersistence(saved map[string]any) {
	if !p.Pending() {
		return
	}
	outer, siwc := p.AppliedPartitions(saved)
	if p.RefreshedOuter() && !outer || p.RefreshedSIWC() && !siwc {
		return
	}
	p.persisted.Store(true)
}

// AppliedPartitions reports which acquired versions survived a merge, without
// acknowledging persistence. A concurrent writer may have replaced just one.
func (p *CredentialRefreshPatch) AppliedPartitions(saved map[string]any) (outer, siwc bool) {
	if p == nil {
		return false, false
	}
	nested, _ := saved["siwc"].(map[string]any)
	return p.RefreshedOuter() && sameCredentialVersion(saved, p.outerAfter),
		p.RefreshedSIWC() && sameCredentialVersion(nested, p.siwcAfter)
}

// RefreshedOuter reports whether p carries a refreshed outer Codex credential partition.
func (p *CredentialRefreshPatch) RefreshedOuter() bool {
	return p != nil && p.outerAfter != nil
}

// RenewedOuterGrant distinguishes renewal of the original grant from a
// replacement login found before refresh or during the final store merge.
func (p *CredentialRefreshPatch) RenewedOuterGrant(before, saved map[string]any) bool {
	outer, _ := p.AppliedPartitions(saved)
	return outer && p.UpstreamRefreshed() &&
		sameCredentialVersion(p.outerBefore, before) &&
		(len(p.outerDiskBefore) == 0 || sameCredentialVersion(p.outerBefore, p.outerDiskBefore))
}

// RefreshedSIWC reports whether p carries a refreshed SIWC credential partition.
func (p *CredentialRefreshPatch) RefreshedSIWC() bool {
	return p != nil && p.siwcAfter != nil
}

// SetUpstreamRefreshed records whether an upstream OAuth token refresh actually succeeded
// (as opposed to only adopting rotated credentials already present on disk).
func (p *CredentialRefreshPatch) SetUpstreamRefreshed(refreshed bool) {
	if p == nil {
		return
	}
	p.upstreamRefreshed = refreshed
}

// UpstreamRefreshed reports whether p includes an upstream OAuth token refresh.
func (p *CredentialRefreshPatch) UpstreamRefreshed() bool {
	if p == nil {
		return false
	}
	return p.upstreamRefreshed
}

// SetPartitionErrors records any per-partition refresh failures that occurred alongside a partial refresh.
func (p *CredentialRefreshPatch) SetPartitionErrors(outerErr, siwcErr error) {
	if p == nil {
		return
	}
	p.outerErr = outerErr
	p.siwcErr = siwcErr
}

// OuterError returns any error encountered while refreshing the outer OAuth partition.
func (p *CredentialRefreshPatch) OuterError() error {
	if p == nil {
		return nil
	}
	return p.outerErr
}

// SIWCError returns any error encountered while refreshing the SIWC partition.
func (p *CredentialRefreshPatch) SIWCError() error {
	if p == nil {
		return nil
	}
	return p.siwcErr
}

// FailedOuterRefreshToken returns the baseline outer refresh token that was submitted when OuterError occurred.
func (p *CredentialRefreshPatch) FailedOuterRefreshToken() string {
	if p == nil || p.outerErr == nil {
		return ""
	}
	return p.baselineOuterRefresh
}

// FailedSIWCRefreshToken returns the baseline SIWC refresh token that was submitted when SIWCError occurred.
func (p *CredentialRefreshPatch) FailedSIWCRefreshToken() string {
	if p == nil || p.siwcErr == nil {
		return ""
	}
	return p.baselineSIWCRefresh
}

// PartitionRefreshError carries per-partition refresh errors when a credential refresh fails.
type PartitionRefreshError struct {
	outerErr error
	siwcErr  error
}

// NewPartitionRefreshError returns a combined error carrying both outer and SIWC refresh errors when present.
func NewPartitionRefreshError(outerErr, siwcErr error) error {
	if outerErr == nil && siwcErr == nil {
		return nil
	}
	if outerErr != nil && siwcErr == nil {
		return outerErr
	}
	if siwcErr != nil && outerErr == nil {
		return siwcErr
	}
	return &PartitionRefreshError{outerErr: outerErr, siwcErr: siwcErr}
}

func (e *PartitionRefreshError) Error() string {
	if e == nil {
		return ""
	}
	if e.outerErr != nil && e.siwcErr != nil {
		return e.outerErr.Error() + "; " + e.siwcErr.Error()
	}
	if e.outerErr != nil {
		return e.outerErr.Error()
	}
	if e.siwcErr != nil {
		return e.siwcErr.Error()
	}
	return ""
}

func (e *PartitionRefreshError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var errs []error
	if e.outerErr != nil {
		errs = append(errs, e.outerErr)
	}
	if e.siwcErr != nil {
		errs = append(errs, e.siwcErr)
	}
	return errs
}

func (e *PartitionRefreshError) OuterRefreshError() error {
	if e == nil {
		return nil
	}
	return e.outerErr
}

func (e *PartitionRefreshError) SIWCRefreshError() error {
	if e == nil {
		return nil
	}
	return e.siwcErr
}

// IsAPIKeyOnlyMetadata reports whether a Codex credential metadata snapshot is
// explicitly configured as API-key auth without Codex SIWC enabled.
func IsAPIKeyOnlyMetadata(metadata map[string]any) bool {
	if len(metadata) == 0 {
		return false
	}
	if enabled, ok := parseCodexBoolAny(metadata["use_siwc"]); ok && enabled {
		return false
	}
	rawKind, _ := metadata["auth_kind"].(string)
	switch strings.ToLower(strings.TrimSpace(rawKind)) {
	case "apikey", "api_key", "api-key":
		return true
	default:
		return false
	}
}

func parseCodexBoolAny(val any) (bool, bool) {
	switch typed := val.(type) {
	case bool:
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false, false
		}
		parsed, errParse := strconv.ParseBool(trimmed)
		if errParse != nil {
			return false, false
		}
		return parsed, true
	case int:
		return typed != 0, true
	case int64:
		return typed != 0, true
	case float64:
		return typed != 0, true
	case json.Number:
		parsed, errParse := typed.Int64()
		if errParse != nil {
			return false, false
		}
		return parsed != 0, true
	default:
		return false, false
	}
}

// SetAllowDiskAPIKeyMetadata allows applying this patch onto disk files whose raw
// metadata still contains auth_kind=apikey when a plugin explicitly overrode it to oauth.
func (p *CredentialRefreshPatch) SetAllowDiskAPIKeyMetadata(allow bool) {
	if p != nil {
		p.allowDiskAPIKeyMetadata = allow
	}
}

// CanApplyTo reports whether at least one refreshed partition in p still matches disk's version.
func (p *CredentialRefreshPatch) CanApplyTo(disk map[string]any) bool {
	if p == nil || (!p.allowDiskAPIKeyMetadata && IsAPIKeyOnlyMetadata(disk)) {
		return false
	}
	if p.outerAfter != nil {
		if ok, _ := matchesBaselineOrAfter(disk, p.outerBefore, p.outerDiskBefore, p.outerAfter); ok {
			return true
		}
	}
	diskSIWC, _ := disk["siwc"].(map[string]any)
	if p.siwcAfter != nil {
		if ok, _ := matchesBaselineOrAfter(diskSIWC, p.siwcBefore, p.siwcDiskBefore, p.siwcAfter); ok {
			return true
		}
	}
	return false
}

// Apply overlays successful refreshes on the locked disk snapshot. A partition
// rotated since refresh began is retained, without blocking the other partition.
func (p *CredentialRefreshPatch) Apply(disk map[string]any) map[string]any {
	merged := cloneStringAnyMap(disk)
	if merged == nil {
		merged = make(map[string]any)
	}
	if p == nil || (!p.allowDiskAPIKeyMetadata && IsAPIKeyOnlyMetadata(disk)) {
		return merged
	}
	if p.outerAfter != nil {
		if ok, base := matchesBaselineOrAfter(disk, p.outerBefore, p.outerDiskBefore, p.outerAfter); ok {
			applyCredentialFields(merged, base, p.outerAfter, codexOuterCredentialKeys)
			if OwnerChanged(disk, merged, true) {
				delete(merged, "daybreak_blue")
			}
		}
	}
	diskSIWC, _ := disk["siwc"].(map[string]any)
	if p.siwcAfter != nil {
		if ok, base := matchesBaselineOrAfter(diskSIWC, p.siwcBefore, p.siwcDiskBefore, p.siwcAfter); ok {
			mergedSIWC := cloneStringAnyMap(diskSIWC)
			if mergedSIWC == nil {
				mergedSIWC = make(map[string]any)
			}
			applyCredentialFields(mergedSIWC, base, p.siwcAfter, codexSIWCRemovableCredentialKeys)
			merged["siwc"] = mergedSIWC
		}
	}
	return merged
}
