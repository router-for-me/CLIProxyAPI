package auth

import (
	"context"
	"strings"
	"time"
)

// MetadataKeyLoginAt is the credential metadata key holding the RFC 3339 UTC time at which the login that produced the credential completed. Credentials created before the key existed do not carry it.
const MetadataKeyLoginAt = "logged_in_at"

// AuthLoginTime returns the login time recorded in the credential metadata and whether a valid one is present.
func AuthLoginTime(auth *Auth) (time.Time, bool) {
	if auth == nil {
		return time.Time{}, false
	}
	raw, ok := auth.Metadata[MetadataKeyLoginAt].(string)
	if !ok {
		return time.Time{}, false
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if errParse != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// accountGroupKey returns the quota identity shared by every login of one Claude account, or
// "" when auth forms its own group. Logins group on account_uuid within one organization,
// because one account can log into several organizations and each organization has its own
// quota. Other providers are never grouped.
func accountGroupKey(auth *Auth) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return ""
	}
	account, _ := auth.Metadata["account_uuid"].(string)
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return ""
	}
	organization, _ := auth.Metadata["organization_uuid"].(string)
	return "claude\x00" + account + "\x00" + strings.ToLower(strings.TrimSpace(organization))
}

// accountLoginBefore reports whether login a ranks before login b within an account group.
// Logins with a recorded login time rank first, earliest first; logins without one rank
// after them by auth ID, which is also the tie-break. The ID is used rather than CreatedAt
// because file-backed stores derive CreatedAt from the file modification time, which every
// token refresh rewrites, so it would reorder the group on each refresh.
func accountLoginBefore(a, b *Auth) bool {
	aTime, aOK := AuthLoginTime(a)
	bTime, bOK := AuthLoginTime(b)
	if aOK != bOK {
		return aOK
	}
	if aOK && !aTime.Equal(bTime) {
		return aTime.Before(bTime)
	}
	return a.ID < b.ID
}

// collapseAccountGroups keeps only the first login, in login order, of each account group in
// auths and preserves the order of the survivors, so a selection strategy sees an account as
// one candidate. auths must hold only eligible candidates: the first eligible login serves and
// the others stand by until it becomes unavailable. auths is returned unchanged when no two
// candidates share a group.
func collapseAccountGroups(auths []*Auth) []*Auth {
	if len(auths) < 2 {
		return auths
	}
	var leaders map[string]*Auth
	grouped := false
	for _, auth := range auths {
		key := accountGroupKey(auth)
		if key == "" {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*Auth)
		}
		current, seen := leaders[key]
		if !seen {
			leaders[key] = auth
			continue
		}
		grouped = true
		if accountLoginBefore(auth, current) {
			leaders[key] = auth
		}
	}
	if !grouped {
		return auths
	}
	collapsed := make([]*Auth, 0, len(leaders))
	for _, auth := range auths {
		if key := accountGroupKey(auth); key == "" || leaders[key] == auth {
			collapsed = append(collapsed, auth)
		}
	}
	return collapsed
}

// scheduledAccountLeaderPredicate narrows predicate so that, of the entries sharing an account
// group, only the first in login order that predicate accepts passes. Entries outside a group
// are judged by predicate alone. predicate is returned unchanged when no two accepted entries
// share a group.
func scheduledAccountLeaderPredicate(entries []*scheduledAuth, predicate func(*scheduledAuth) bool) func(*scheduledAuth) bool {
	var leaders map[string]*scheduledAuth
	grouped := false
	for _, entry := range entries {
		if entry == nil || entry.auth == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			continue
		}
		if predicate != nil && !predicate(entry) {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*scheduledAuth)
		}
		current, seen := leaders[entry.meta.accountGroup]
		if !seen {
			leaders[entry.meta.accountGroup] = entry
			continue
		}
		grouped = true
		if accountLoginBefore(entry.auth, current.auth) {
			leaders[entry.meta.accountGroup] = entry
		}
	}
	if !grouped {
		return predicate
	}
	return func(entry *scheduledAuth) bool {
		if predicate != nil && !predicate(entry) {
			return false
		}
		if entry == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			return true
		}
		return leaders[entry.meta.accountGroup] == entry
	}
}

// coolAccountGroupSiblings copies the quota cooldown that a quota 429 just recorded on reporter
// to every other login of its account group, because the logins share one quota and a standby
// would fail the same way. A credential-scoped report cools each sibling as a whole credential;
// a model-scoped report (model-level cooling) cools only modelKey on each sibling. Siblings keep
// the reporter's reset time and backoff level, and a longer cooldown a sibling already holds is
// kept. Disabled, terminally unauthorised and cooling-exempt siblings are left untouched.
//
// It must be called without the manager or any auth mutation lock held: it takes one sibling's
// mutation lock at a time, so concurrent reports from two siblings cannot deadlock.
func (m *Manager) coolAccountGroupSiblings(ctx context.Context, reporter *Auth, modelKey string, credentialScope bool) {
	group := accountGroupKey(reporter)
	if m == nil || group == "" {
		return
	}
	now := time.Now()
	var cooldown QuotaState
	var lastErr *Error
	var statusMessage string
	if credentialScope {
		if reporter.Quota.Reason != "credential_quota" || !reporter.Quota.NextRecoverAt.After(now) {
			return
		}
		cooldown = reporter.Quota
		lastErr = reporter.LastError
		statusMessage = reporter.StatusMessage
	} else {
		state := existingModelState(reporter, modelKey)
		if modelKey == "" || state == nil || !state.Quota.Exceeded || !state.Quota.NextRecoverAt.After(now) {
			return
		}
		cooldown = state.Quota
		lastErr = state.LastError
		statusMessage = state.StatusMessage
	}

	m.mu.RLock()
	siblingIDs := make([]string, 0)
	for id, auth := range m.auths {
		if id != reporter.ID && accountGroupKey(auth) == group {
			siblingIDs = append(siblingIDs, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range siblingIDs {
		release := m.lockAuthMutation(id)
		m.mu.Lock()
		sibling := m.auths[id]
		if sibling == nil || accountGroupKey(sibling) != group || isAuthDisabled(sibling) ||
			hasUnauthorizedAuthFailure(sibling) || m.cooldownDisabledForAuth(sibling) {
			m.mu.Unlock()
			release()
			continue
		}
		var recordsBefore []CooldownStateRecord
		if m.cooldownStore != nil {
			recordsBefore = m.cooldownStateRecordsForAuthLocked(sibling, now)
		}
		seq := m.currentExecutionSeq()
		var applied bool
		if credentialScope {
			applied = applySiblingCredentialQuota(sibling, cooldown, lastErr, statusMessage, seq, now)
		} else {
			applied = applySiblingModelQuota(sibling, modelKey, cooldown, lastErr, statusMessage, seq, now)
		}
		if !applied {
			m.mu.Unlock()
			release()
			continue
		}
		sibling.Generation++
		sibling.UpdatedAt = now
		_ = m.persistLocked(ctx, sibling)
		snapshot := sibling.Clone()
		cooldownChanged := m.cooldownStore != nil && !cooldownStateRecordsEqual(recordsBefore, m.cooldownStateRecordsForAuthLocked(sibling, now))
		m.mu.Unlock()
		release()

		if m.scheduler != nil {
			var targetModels []string
			if !credentialScope {
				targetModels = []string{modelKey}
			}
			m.scheduler.upsertAuthResult(snapshot, targetModels, credentialScope)
		}
		if cooldownChanged {
			m.persistCooldownStates(context.Background())
		}
	}
}

// applySiblingCredentialQuota cools sibling as a whole credential until cooldown.NextRecoverAt
// and reports whether anything changed. The caller holds the manager lock.
func applySiblingCredentialQuota(sibling *Auth, cooldown QuotaState, lastErr *Error, statusMessage string, seq uint64, now time.Time) bool {
	prevActive := sibling.Quota.Exceeded && sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
	prevRecoverAt := sibling.Quota.NextRecoverAt
	if prevActive && !cooldown.NextRecoverAt.After(prevRecoverAt) {
		return false
	}
	propagateCredentialQuotaToModelStatesLocked(sibling, nil, cooldown.NextRecoverAt, cooldown.BackoffLevel, cooldown.cooldownSignals, prevActive, prevRecoverAt, now)
	for _, state := range sibling.ModelStates {
		if state != nil {
			state.cooldownRecordedSeq = seq
		}
	}
	applyCooldownFields(&sibling.Quota, QuotaState{
		Exceeded:        true,
		Reason:          "credential_quota",
		NextRecoverAt:   cooldown.NextRecoverAt,
		BackoffLevel:    cooldown.BackoffLevel,
		cooldownSignals: cooldown.cooldownSignals,
	})
	sibling.LastError = cloneError(lastErr)
	sibling.StatusMessage = statusMessage
	sibling.Status = StatusError
	sibling.cooldownRecordedSeq = seq
	updateAggregatedAvailability(sibling, now)
	return true
}

// applySiblingModelQuota cools modelKey on sibling until cooldown.NextRecoverAt and reports
// whether anything changed. The caller holds the manager lock.
func applySiblingModelQuota(sibling *Auth, modelKey string, cooldown QuotaState, lastErr *Error, statusMessage string, seq uint64, now time.Time) bool {
	state := ensureModelState(sibling, modelKey)
	if state.Status == StatusDisabled {
		return false
	}
	if state.Quota.Exceeded && !cooldown.NextRecoverAt.After(state.Quota.NextRecoverAt) {
		return false
	}
	state.Unavailable = true
	state.Status = StatusError
	state.UpdatedAt = now
	state.LastError = cloneError(lastErr)
	state.StatusMessage = statusMessage
	if state.NextRetryAfter.Before(cooldown.NextRecoverAt) {
		state.NextRetryAfter = cooldown.NextRecoverAt
	}
	applyCooldownFields(&state.Quota, QuotaState{
		Exceeded:        true,
		Reason:          "quota",
		NextRecoverAt:   cooldown.NextRecoverAt,
		BackoffLevel:    cooldown.BackoffLevel,
		cooldownSignals: cooldown.cooldownSignals,
	})
	state.cooldownRecordedSeq = seq
	updateAggregatedAvailability(sibling, now)
	return true
}
