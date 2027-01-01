package auth

import (
	"reflect"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// IsAuthTokenPayloadKey returns true if key is a credential or token lifecycle field
// that should not overwrite newly acquired OAuth credentials during metadata merge.
func IsAuthTokenPayloadKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "access_token", "refresh_token", "id_token", "session_id",
		"expired", "last_refresh", "lastrefresh", "last_refreshed_at", "lastrefreshedat",
		"expires_in", "timestamp", "refresh_expires_at",
		"token_type", "user_code", "verification_uri", "verification_uri_complete", "dpop":
		return true
	default:
		return false
	}
}

// MergeExistingAuthMetadata merges user-configured metadata fields from existingMap
// into target.Metadata and target.Storage if target does not already define them.
func MergeExistingAuthMetadata(target *Auth, existingMap map[string]any) {
	if target == nil || len(existingMap) == 0 {
		return
	}
	if target.Metadata == nil {
		target.Metadata = make(map[string]any)
	}
	if _, explicitlySet := target.Metadata["disabled"]; !explicitlySet {
		if disabled, ok := existingMap["disabled"].(bool); ok {
			target.Disabled = disabled
		}
	}
	_, targetHadOAuthProvider := target.Metadata["oauth_provider"]
	_, targetHadPortal := target.Metadata["portal"]
	// Resolve the incoming owner before copying any existing fields. CLI
	// logins carry the new account on storage, browser logins also in metadata.
	codexLogin := IsCodexAuthRecord(target)
	sameCodexOwner := false
	if codexLogin {
		if storage, ok := target.Storage.(*codex.CodexTokenStorage); ok && storage != nil && strings.TrimSpace(storage.AccountID) != "" {
			target.Metadata["account_id"] = storage.AccountID
		}
		sameCodexOwner = codex.SameDaybreakOwner(target.Metadata, existingMap)
	}
	for k, v := range existingMap {
		if codexLogin && (k == "account_id" || k == "email" || (k == "daybreak_blue" && !sameCodexOwner)) {
			continue
		}
		if IsAuthTokenPayloadKey(k) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), AttributeAuthKind) && target.AuthKind() != AuthKindAPIKey {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(target.Provider), "antigravity") {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "scope", "aicode_scope_granted", "oauth_client", "unified", "client_id", "account_track":
				// These describe the current OAuth grant, not operator policy.
				continue
			case "antigravity_capability_hints":
				if AntigravityAICodeScope(target.Metadata) == AICodeScopeDenied {
					continue
				}
			}
		}
		if strings.EqualFold(strings.TrimSpace(target.Provider), "google-ultra") {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "scope":
				continue
			}
		}
		if strings.EqualFold(strings.TrimSpace(target.Provider), "meta") {
			switch CanonicalCredentialMetadataKey(k) {
			case "api_key", "dca_token", "dca_expired", "dca_expires_at":
				continue
			}
		}
		if strings.EqualFold(strings.TrimSpace(target.Provider), "claude") {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "organization_type", "rate_limit_tier":
				// These describe the current upstream OAuth plan, not operator policy.
				continue
			}
		}
		if strings.EqualFold(strings.TrimSpace(k), "portal") && targetHadOAuthProvider {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "oauth_provider") && targetHadPortal {
			continue
		}
		if _, exists := target.Metadata[k]; !exists {
			target.Metadata[k] = v
		}
	}
	if setter, ok := target.Storage.(interface{ SetMetadata(map[string]any) }); ok {
		setter.SetMetadata(target.Metadata)
	}
}

// stripInheritedRefreshTimestampFields removes per-key refresh timestamp metadata
// and attributes on incoming whose values remain identical to existing, so a cloned
// credential replacement does not retain stale timestamps from the prior grant while
// preserving any key explicitly updated by the caller.
func stripInheritedRefreshTimestampFields(existing, incoming *Auth, explicitKeys map[string]struct{}) {
	if existing == nil || incoming == nil {
		return
	}
	for _, key := range lastRefreshMetadataKeys {
		if _, explicit := explicitKeys[key]; !explicit {
			if inVal, inOK := incoming.Metadata[key]; inOK {
				if exVal, exOK := existing.Metadata[key]; exOK && reflect.DeepEqual(exVal, inVal) {
					delete(incoming.Metadata, key)
				}
			}
		}
		if inAttr, inAttrOK := incoming.Attributes[key]; inAttrOK {
			if exAttr, exAttrOK := existing.Attributes[key]; exAttrOK && exAttr == inAttr {
				delete(incoming.Attributes, key)
			}
		}
	}
}

func matchesExplicitRefreshSecond(raw any, explicitRefreshTime time.Time) bool {
	if !isValidRefreshTimestamp(explicitRefreshTime) {
		return false
	}
	ts, okParse := parseTimeValue(raw)
	if !okParse || !isValidRefreshTimestamp(ts) {
		return false
	}
	return ts.UTC().Truncate(time.Second).Equal(explicitRefreshTime.UTC().Truncate(time.Second))
}

// stripUnchangedRefreshKeysOnOuterRefresh removes refresh timestamp keys from merged
// that were not modified between base and updated when an outer credential replacement
// occurred without a CodexRefreshPatch. When explicitRefreshTime is valid, metadata
// keys whose parsed timestamp matches explicitRefreshTime to the second are preserved
// so same-second RFC3339 refreshes survive persistence and restart.
func stripUnchangedRefreshKeysOnOuterRefresh(base, updated, merged *Auth, explicitRefreshTime time.Time) {
	if base == nil || updated == nil || merged == nil {
		return
	}
	for _, key := range lastRefreshMetadataKeys {
		bVal, bOK := base.Metadata[key]
		uVal, uOK := updated.Metadata[key]
		if bOK == uOK && reflect.DeepEqual(bVal, uVal) {
			if !uOK || !matchesExplicitRefreshSecond(uVal, explicitRefreshTime) {
				delete(merged.Metadata, key)
			}
		}
		bAttr, bAttrOK := base.Attributes[key]
		uAttr, uAttrOK := updated.Attributes[key]
		if bAttrOK == uAttrOK && bAttr == uAttr {
			delete(merged.Attributes, key)
		}
	}
}

// stripInheritedRefreshKeysWithoutBase removes refresh timestamp keys from merged
// that were inherited from current rather than explicitly provided by updated when
// MergeRefreshedAuth is called with base == nil on an outer credential change.
func stripInheritedRefreshKeysWithoutBase(current, updated, merged *Auth, clonedFromCurrent bool, explicitRefreshTime time.Time) {
	if current == nil || updated == nil || merged == nil {
		return
	}
	for _, key := range lastRefreshMetadataKeys {
		uVal, uOK := updated.Metadata[key]
		if !uOK {
			delete(merged.Metadata, key)
		} else if clonedFromCurrent {
			if cVal, cOK := current.Metadata[key]; cOK && reflect.DeepEqual(cVal, uVal) {
				if !matchesExplicitRefreshSecond(uVal, explicitRefreshTime) {
					delete(merged.Metadata, key)
				}
			}
		}
		uAttr, uAttrOK := updated.Attributes[key]
		if !uAttrOK {
			delete(merged.Attributes, key)
		} else if clonedFromCurrent {
			if cAttr, cAttrOK := current.Attributes[key]; cAttrOK && cAttr == uAttr {
				delete(merged.Attributes, key)
			}
		}
	}
}

func clearRefreshTimestampAttributes(a *Auth) {
	if a == nil || len(a.Attributes) == 0 {
		return
	}
	for _, key := range lastRefreshMetadataKeys {
		delete(a.Attributes, key)
	}
}

// MergePreparedAuth merges prepared request auth updates into current without modifying
// refresh lifecycle fields (such as LastRefreshedAt, LastError, or cooldown status).
func MergePreparedAuth(base, current, updated *Auth) *Auth {
	return mergeAuthContent(base, current, updated)
}

// MergeRefreshedAuth merges the refresh results from updated (derived from base)
// into the latest runtime auth current, preserving concurrent user modifications
// and active cooldowns.
func MergeRefreshedAuth(base, current, updated *Auth) *Auth {
	merged := mergeAuthContent(base, current, updated)
	if merged == nil || current == nil || updated == nil {
		return merged
	}
	if base != nil && current.RegistrationEpoch != base.RegistrationEpoch {
		return merged
	}

	merged.CodexRefreshPatch = updated.CodexRefreshPatch
	if updated.antigravityOAuthLineage.grant == antigravityOAuthTokenBinding(merged) {
		merged.antigravityOAuthLineage = updated.antigravityOAuthLineage
	}

	// 1. Refresh Lifecycle Timestamps
	applyPreservedRejectedTokens(current, merged, true)
	updatedLastRefreshed, hasValidUpdatedLast := normalizeValidRefreshTimestamp(updated.LastRefreshedAt)
	clonedFromCurrent := false
	if base == nil {
		if current.RegistrationEpoch > 0 {
			clonedFromCurrent = updated.RegistrationEpoch == current.RegistrationEpoch
		} else if updated.RegistrationEpoch == 0 {
			clonedFromCurrent = isUnregisteredCloneOf(updated, current)
		}
	}
	inheritedRuntimeLast := hasValidUpdatedLast &&
		((base != nil && updatedLastRefreshed.Equal(base.LastRefreshedAt)) ||
			(clonedFromCurrent && updatedLastRefreshed.Equal(current.LastRefreshedAt)))
	outerReplaced := false
	if patch := updated.CodexRefreshPatch; patch != nil {
		outerApplied, siwcApplied := patch.AppliedPartitions(merged.Metadata)
		outerReplaced = outerApplied
		if patch.UpstreamRefreshed() {
			if outerApplied {
				if hasValidUpdatedLast && !inheritedRuntimeLast {
					merged.LastRefreshedAt = updatedLastRefreshed
				} else {
					clearRefreshTimestampAttributes(merged)
					merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, true)
				}
			} else if !patch.RefreshedOuter() && siwcApplied {
				if hasValidUpdatedLast && !inheritedRuntimeLast {
					merged.LastRefreshedAt = updatedLastRefreshed
				} else {
					merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, false)
				}
			} else {
				merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, false)
			}
		} else {
			if outerApplied {
				clearRefreshTimestampAttributes(merged)
			}
			merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, outerApplied)
		}
	} else {
		outerChanged := outerCredentialsChanged(current, merged)
		outerReplaced = outerChanged
		if outerChanged {
			explicitRefreshTime := time.Time{}
			if hasValidUpdatedLast && !inheritedRuntimeLast {
				explicitRefreshTime = updatedLastRefreshed
			}
			if base != nil {
				stripUnchangedRefreshKeysOnOuterRefresh(base, updated, merged, explicitRefreshTime)
			} else {
				stripInheritedRefreshKeysWithoutBase(current, updated, merged, clonedFromCurrent, explicitRefreshTime)
			}
			if hasValidUpdatedLast && !inheritedRuntimeLast {
				merged.LastRefreshedAt = updatedLastRefreshed
			} else {
				merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, true)
			}
		} else if hasValidUpdatedLast && !inheritedRuntimeLast {
			merged.LastRefreshedAt = updatedLastRefreshed
		} else {
			merged.LastRefreshedAt = ReconcileLastRefreshedAt(current, merged, false)
		}
	}
	now := time.Now()
	if outerReplaced {
		if (base != nil && updated.RefreshFailures == base.RefreshFailures) ||
			(base == nil && updated.RefreshFailures == current.RefreshFailures) ||
			updated.RefreshFailures == 0 {
			merged.RefreshFailures = 0
		} else {
			merged.RefreshFailures = updated.RefreshFailures
		}
		inheritedNextRefresh := !updated.NextRefreshAfter.IsZero() &&
			((base != nil && updated.NextRefreshAfter.Equal(base.NextRefreshAfter)) ||
				(clonedFromCurrent && updated.NextRefreshAfter.Equal(current.NextRefreshAfter)))
		if !updated.NextRefreshAfter.IsZero() && !inheritedNextRefresh {
			merged.NextRefreshAfter = updated.NextRefreshAfter
		} else if authHasUnchangedRejectedRefreshToken(merged) {
			if exp, okExp := merged.AccessTokenExpirationTime(); okExp && !exp.IsZero() && exp.After(now) {
				merged.NextRefreshAfter = exp
			} else {
				merged.NextRefreshAfter = time.Time{}
			}
		} else {
			merged.NextRefreshAfter = time.Time{}
		}
	} else if !updated.NextRefreshAfter.IsZero() || (base != nil && !base.NextRefreshAfter.IsZero()) {
		merged.NextRefreshAfter = updated.NextRefreshAfter
	}

	// 2. Error and Status recovery
	baseErrMsg := ""
	if base != nil && base.LastError != nil {
		baseErrMsg = base.LastError.Message
	}
	currentErrMsg := ""
	if current.LastError != nil {
		currentErrMsg = current.LastError.Message
	}
	hasNewConcurrentError := currentErrMsg != "" && currentErrMsg != baseErrMsg

	// 2. Disabled status three-way merge
	baseDisabled := base != nil && (base.Disabled || base.Status == StatusDisabled)
	currentDisabled := current.Disabled || current.Status == StatusDisabled
	updatedDisabled := updated.Disabled || updated.Status == StatusDisabled

	disabledChangedByExecutor := updatedDisabled != baseDisabled
	disabledChangedByUser := currentDisabled != baseDisabled

	finalDisabled := currentDisabled
	if disabledChangedByExecutor && !disabledChangedByUser {
		finalDisabled = updatedDisabled
	}

	activeForceUntil := effectiveAuthForceUntil(current)
	hasActiveCredentialQuota := current.Quota.Exceeded && current.Quota.Reason == "credential_quota" && current.Quota.NextRecoverAt.After(now) && !devinQuotaObservationRestored(merged, current, now)
	if finalDisabled {
		merged.Disabled = true
		merged.Status = StatusDisabled
		merged.Metadata["disabled"] = true
		preserveTOSViolationMetadata(current, merged)
		preserveClaudeAccountOnHoldMetadata(current, merged)
	} else {
		merged.Disabled = false
		if merged.Status == StatusDisabled {
			merged.Status = StatusActive
		}
		merged.Metadata["disabled"] = false
		hasActiveCooldown := (current.Unavailable && current.NextRetryAfter.After(now)) || current.credentialRetryAfter.After(now) || activeForceUntil.After(now)

		if baseDisabled && !hasNewConcurrentError && !hasActiveCredentialQuota && !hasActiveCooldown {
			clearTOSViolationMetadata(merged)
			clearClaudeAccountOnHoldMetadata(merged)
		}

		if hasNewConcurrentError {
			// A new error occurred concurrently (e.g. 503, 429, timeout). Preserve it.
			merged.LastError = cloneError(current.LastError)
			merged.Status = current.Status
			merged.Unavailable = current.Unavailable
			merged.StatusMessage = current.StatusMessage
			preserveTOSViolationMetadata(current, merged)
			preserveClaudeAccountOnHoldMetadata(current, merged)
		} else if hasActiveCredentialQuota {
			// Preserve active credential quota
			merged.Unavailable = current.Unavailable
			merged.Status = current.Status
			merged.StatusMessage = current.StatusMessage
			preserveTOSViolationMetadata(current, merged)
			preserveClaudeAccountOnHoldMetadata(current, merged)
		} else if hasActiveCooldown {
			// Preserve active cooldown
			merged.Unavailable = current.Unavailable
			merged.Status = current.Status
			merged.StatusMessage = current.StatusMessage
			preserveTOSViolationMetadata(current, merged)
			preserveClaudeAccountOnHoldMetadata(current, merged)
		} else if (updated.Status == StatusActive || updated.Status == "" || (baseDisabled && !currentDisabled && updated.Status == StatusDisabled)) && (!merged.RequiresSignIn || merged.HasValidAccessToken(now)) && (merged.RejectedAccessToken == "" || authAccessToken(merged) != merged.RejectedAccessToken) {
			// Successful refresh clears previous auth error and restores active
			clearTOSViolationMetadata(merged)
			clearClaudeAccountOnHoldMetadata(merged)
			merged.Status = StatusActive
			merged.Unavailable = false
			merged.StatusMessage = ""
			merged.LastError = nil
		}
	}

	// 2b. Quota observations: adopt the refreshed snapshot when it is newer.
	// Without this, executor Refresh results (e.g. Devin quota reset signals)
	// never reach the stored auth and cannot drive scheduling. Cooldown
	// fields stay with current so concurrent failures are never lost.
	// The merge happens after the status branches above (they only copy
	// scalar fields), so ordering relative to them is safe.
	merged.Quota = mergeQuotaObservation(merged.Quota, updated.Quota)

	// Preserve an active unseeded auth-level force cooldown before ModelStates
	// mutations make len(merged.ModelStates) > 0, which would otherwise cause
	// effectiveAuthForceUntil(merged) to drop the derived NextRetryAfter deadline.
	if !finalDisabled && activeForceUntil.After(now) && !merged.forceCooldownSeeded && !hasActiveCredentialQuota {
		merged.forceCooldownSeeded = true
		merged.forceCooldownUntil = activeForceUntil
	}

	// 3. ModelStates: three-way merge to preserve concurrent cooldown/quota
	// Independent layers follow the same current-wins rule: executor refresh
	// results are derived from the base snapshot and never move them.
	for model, mergedState := range merged.ModelStates {
		if mergedState == nil {
			continue
		}
		if currentState := current.ModelStates[model]; currentState != nil {
			if currentState.credentialQuotaShadow != nil && mergedState.credentialQuotaShadow == nil {
				mergedState.credentialQuotaShadow = currentState.credentialQuotaShadow.cloneShallow()
			}
			mergedState.credentialQuotaPropagated = mergedState.credentialQuotaPropagated || currentState.credentialQuotaPropagated
		}
	}
	var baseModels map[string]*ModelState
	if base != nil {
		baseModels = base.ModelStates
	}
	if updated.ModelStates != nil {
		if merged.ModelStates == nil {
			merged.ModelStates = make(map[string]*ModelState)
		}
		for model, updState := range updated.ModelStates {
			baseState := baseModels[model]
			currentState := current.ModelStates[model]

			changedByExecutor := !reflect.DeepEqual(baseState, updState)
			changedByUser := !reflect.DeepEqual(baseState, currentState)

			if changedByExecutor && !changedByUser {
				cloned := updState.Clone()
				preserveModelStateRecoveryWatermarks(cloned, currentState)
				merged.ModelStates[model] = cloned
			}
		}
		if baseModels != nil {
			for model, baseState := range baseModels {
				if _, inUpdated := updated.ModelStates[model]; !inUpdated {
					if currentState, ok := current.ModelStates[model]; ok {
						if reflect.DeepEqual(baseState, currentState) {
							delete(merged.ModelStates, model)
						}
					}
				}
			}
		}
	}

	return merged
}

// preserveTOSViolationMetadata restores persisted TOS violation metadata from current
// into target when an active cooldown or disabled state prevents clearing it.
func preserveTOSViolationMetadata(current, target *Auth) {
	if current == nil || len(current.Metadata) == 0 || target == nil {
		return
	}
	if target.Metadata == nil {
		target.Metadata = make(map[string]any)
	}
	if antigravity.IsTOSViolationReason(authMetadataString(current, antigravityTOSDisabledReasonKey)) {
		if val, exists := current.Metadata[antigravityTOSDisabledReasonKey]; exists {
			target.Metadata[antigravityTOSDisabledReasonKey] = cloneMetadataValue(val)
		}
	}
	for _, key := range []string{antigravityTOSViolationMetaKey, antigravityTOSAppealURLMetaKey, antigravityTOSAppealTextMetaKey} {
		if val, exists := current.Metadata[key]; exists {
			target.Metadata[key] = cloneMetadataValue(val)
		}
	}
}

// preserveClaudeAccountOnHoldMetadata restores the persisted account_on_hold
// disabled_reason marker from current into target while disabled or cooling.
func preserveClaudeAccountOnHoldMetadata(current, target *Auth) {
	if current == nil || len(current.Metadata) == 0 || target == nil {
		return
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(current, antigravityTOSDisabledReasonKey)), claudeAccountOnHoldDisabledReason) {
		if target.Metadata == nil {
			target.Metadata = make(map[string]any)
		}
		if val, exists := current.Metadata[antigravityTOSDisabledReasonKey]; exists {
			target.Metadata[antigravityTOSDisabledReasonKey] = cloneMetadataValue(val)
		}
	}
}

func mergeAuthContent(base, current, updated *Auth) *Auth {
	if current == nil {
		if updated != nil {
			return updated.Clone()
		}
		if base != nil {
			return base.Clone()
		}
		return nil
	}
	if updated == nil {
		return current.Clone()
	}
	if base != nil && current.RegistrationEpoch != base.RegistrationEpoch {
		// Stale update from a previous registration cycle; keep current state.
		return current.Clone()
	}

	merged := current.Clone()
	if merged.Metadata == nil {
		merged.Metadata = make(map[string]any)
	}

	var baseMeta map[string]any
	if base != nil {
		baseMeta = base.Metadata
	}

	// 1. Three-way merge for Metadata (excluding proxy_url which has dedicated canonical merge)
	if updated.Metadata != nil {
		for k, v := range updated.Metadata {
			if strings.EqualFold(strings.TrimSpace(k), "proxy_url") {
				continue
			}
			if updated.CodexRefreshPatch != nil && codex.IsCodexCredentialKey(strings.ToLower(strings.TrimSpace(k))) {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(k), "siwc") {
				siwcUpd, okUpd := v.(map[string]any)
				if !okUpd || len(siwcUpd) == 0 {
					continue
				}
				baseVal, hadInBase := baseMeta[k]
				changedByExecutor := !hadInBase || !reflect.DeepEqual(baseVal, v)
				if changedByExecutor {
					mergedSIWC := make(map[string]any)
					if curSIWC, okCur := current.Metadata[k].(map[string]any); okCur {
						for sk, sv := range curSIWC {
							mergedSIWC[sk] = sv
						}
					} else if bSIWC, okBase := baseVal.(map[string]any); okBase {
						for sk, sv := range bSIWC {
							mergedSIWC[sk] = sv
						}
					}
					for sk, sv := range siwcUpd {
						mergedSIWC[sk] = sv
					}
					merged.Metadata[k] = mergedSIWC
				}
				continue
			}
			baseVal, hadInBase := baseMeta[k]
			currentVal, hadInCurrent := current.Metadata[k]

			changedByExecutor := !hadInBase || !reflect.DeepEqual(baseVal, v)
			changedByUser := hadInBase != hadInCurrent || (hadInBase && !reflect.DeepEqual(baseVal, currentVal))

			if changedByExecutor {
				// Apply executor change if user didn't modify it, or if it is a token payload field
				if !changedByUser || IsAuthTokenPayloadKey(k) {
					merged.Metadata[k] = v
				}
			}
		}
		// Deletions by executor: only delete if user didn't modify the field concurrently
		if baseMeta != nil {
			for k, baseVal := range baseMeta {
				trimmedKey := strings.ToLower(strings.TrimSpace(k))
				if trimmedKey == "proxy_url" || trimmedKey == "siwc" || trimmedKey == "use_siwc" {
					continue
				}
				if updated.CodexRefreshPatch != nil && codex.IsCodexCredentialKey(trimmedKey) {
					continue
				}
				if _, inUpdated := updated.Metadata[k]; !inUpdated {
					if currentVal, ok := current.Metadata[k]; ok {
						if reflect.DeepEqual(baseVal, currentVal) {
							delete(merged.Metadata, k)
						}
					}
				}
			}
		}
	}

	if updated.CodexRefreshPatch != nil {
		merged.Metadata = updated.CodexRefreshPatch.Apply(merged.Metadata)
	}

	// 2. Storage and Runtime
	if updated.Storage != nil {
		merged.Storage = updated.Storage
	}
	if updated.Runtime != nil {
		merged.Runtime = updated.Runtime
	}

	// 3. ProxyURL three-way merge (supporting both struct field and metadata modifications)
	baseStruct := ""
	if base != nil {
		baseStruct = strings.TrimSpace(base.ProxyURL)
	}
	currentStruct := strings.TrimSpace(current.ProxyURL)
	updatedStruct := strings.TrimSpace(updated.ProxyURL)

	baseMetaProxy := ""
	if base != nil && base.Metadata != nil {
		if s, ok := base.Metadata["proxy_url"].(string); ok {
			baseMetaProxy = strings.TrimSpace(s)
		}
	}
	currentMetaProxy := ""
	if current.Metadata != nil {
		if s, ok := current.Metadata["proxy_url"].(string); ok {
			currentMetaProxy = strings.TrimSpace(s)
		}
	}
	updatedMetaProxy := ""
	if updated.Metadata != nil {
		if s, ok := updated.Metadata["proxy_url"].(string); ok {
			updatedMetaProxy = strings.TrimSpace(s)
		}
	}

	userChangedStruct := currentStruct != baseStruct
	userChangedMeta := currentMetaProxy != baseMetaProxy
	execChangedStruct := updatedStruct != baseStruct
	execChangedMeta := updatedMetaProxy != baseMetaProxy

	finalProxy := currentStruct
	if currentMetaProxy != "" && currentStruct == "" && !userChangedStruct {
		finalProxy = currentMetaProxy
	}

	if userChangedStruct || userChangedMeta {
		// User modified proxy concurrently; user takes precedence over executor.
		if userChangedStruct && !userChangedMeta {
			finalProxy = currentStruct
		} else if userChangedMeta && !userChangedStruct {
			finalProxy = currentMetaProxy
		} else if currentStruct != "" {
			finalProxy = currentStruct
		} else {
			finalProxy = currentMetaProxy
		}
	} else if execChangedStruct || execChangedMeta {
		// Executor modified proxy and user did not touch it.
		if execChangedStruct && !execChangedMeta {
			finalProxy = updatedStruct
		} else if execChangedMeta && !execChangedStruct {
			finalProxy = updatedMetaProxy
		} else if updatedStruct != "" {
			finalProxy = updatedStruct
		} else {
			finalProxy = updatedMetaProxy
		}
	}

	if finalProxy != "" {
		merged.ProxyURL = finalProxy
		merged.Metadata["proxy_url"] = finalProxy
	} else {
		merged.ProxyURL = ""
		delete(merged.Metadata, "proxy_url")
	}

	// 4. Prefix (three-way merge, user modification takes precedence)
	basePrefix := ""
	if base != nil {
		basePrefix = strings.TrimSpace(base.Prefix)
	}
	currentPrefix := strings.TrimSpace(current.Prefix)
	updatedPrefix := strings.TrimSpace(updated.Prefix)

	if updatedPrefix != basePrefix && currentPrefix == basePrefix {
		merged.Prefix = updatedPrefix
	} else {
		merged.Prefix = currentPrefix
	}

	// 5. Attributes (three-way merge)
	if updated.Attributes != nil {
		if merged.Attributes == nil {
			merged.Attributes = make(map[string]string)
		}
		var baseAttrs map[string]string
		if base != nil {
			baseAttrs = base.Attributes
		}
		for k, v := range updated.Attributes {
			baseVal, hadInBase := baseAttrs[k]
			currentVal, hadInCurrent := current.Attributes[k]

			changedByExecutor := !hadInBase || baseVal != v
			changedByUser := hadInBase != hadInCurrent || (hadInBase && baseVal != currentVal)

			if changedByExecutor && !changedByUser {
				merged.Attributes[k] = v
			}
		}
		if baseAttrs != nil {
			for k, baseVal := range baseAttrs {
				if _, inUpdated := updated.Attributes[k]; !inUpdated {
					if currentVal, ok := current.Attributes[k]; ok {
						if baseVal == currentVal {
							delete(merged.Attributes, k)
						}
					}
				}
			}
		}
	}

	return merged
}
