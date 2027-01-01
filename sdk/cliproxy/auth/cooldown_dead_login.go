package auth

import "time"

// A credential whose login is dead cannot serve requests until someone signs in again. It must not
// hide the reset time of the credentials that are only cooling down: clients resume on the cooldown
// error's reset, not on a bare auth_unavailable.

// hasDeadLogin covers both the terminal unauthorized state and the earlier phase in which a refresh
// token rejected with invalid_grant is still being retried. A credential that keeps a valid access
// token is not dead: it serves again once its current block ends. Nor is an API key, for which
// invalid_grant comes from an inference request and only causes a backoff.
func hasDeadLogin(auth *Auth, now time.Time) bool {
	if hasUnauthorizedAuthFailure(auth) {
		return true
	}
	return auth != nil && auth.Unavailable && auth.Status == StatusError && isInvalidGrantResultError(auth.LastError) &&
		!isAPIKeyAuth(auth) && !auth.HasValidAccessToken(now)
}

// withoutDeadLogins drops dead logins that are not cooling down themselves, but only when all
// remaining candidates are. Otherwise the pool is not just cooling down, and the caller must
// describe it with every candidate included. It returns the earliest reset of the candidates it
// keeps, because a dropped one may carry an earlier backoff.
func withoutDeadLogins(auths []*Auth, cooldownCount int, earliest, now time.Time, block func(*Auth) (blockReason, time.Time)) ([]*Auth, time.Time) {
	if cooldownCount == 0 || cooldownCount == len(auths) {
		return auths, earliest
	}
	kept := make([]*Auth, 0, cooldownCount)
	var keptEarliest time.Time
	for _, candidate := range auths {
		reason, next := block(candidate)
		if reason != blockReasonCooldown && hasDeadLogin(candidate, now) {
			continue
		}
		kept = append(kept, candidate)
		if next.After(now) && (keptEarliest.IsZero() || next.Before(keptEarliest)) {
			keptEarliest = next
		}
	}
	if len(kept) != cooldownCount {
		return auths, earliest
	}
	return kept, keptEarliest
}

// withoutDeadLoginEntries narrows predicate the same way for the scheduler entries of shards.
func withoutDeadLoginEntries(predicate func(*scheduledAuth) bool, now time.Time, shards ...*modelScheduler) func(*scheduledAuth) bool {
	narrowed := func(entry *scheduledAuth) bool {
		if predicate != nil && !predicate(entry) {
			return false
		}
		return entry == nil || entry.state == scheduledStateCooldown || !hasDeadLogin(entry.auth, now)
	}
	total, cooldownCount := 0, 0
	for _, shard := range shards {
		shardTotal, shardCooldownCount, _, _ := shard.availabilitySummaryLocked(narrowed)
		total += shardTotal
		cooldownCount += shardCooldownCount
	}
	if cooldownCount == 0 || cooldownCount != total {
		return predicate
	}
	return narrowed
}
