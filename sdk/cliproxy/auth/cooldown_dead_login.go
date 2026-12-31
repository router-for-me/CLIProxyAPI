package auth

import "time"

// A credential whose login is dead cannot serve requests until someone signs in again. It must not
// hide the reset time of the credentials that are only cooling down: clients resume on the cooldown
// error's reset, not on a bare auth_unavailable.

// hasDeadLogin covers both the terminal unauthorized state and the earlier phase in which a refresh
// token rejected with invalid_grant is still being retried. A credential that keeps a valid access
// token is not dead: it serves again once its current block ends.
func hasDeadLogin(auth *Auth, now time.Time) bool {
	if hasUnauthorizedAuthFailure(auth) {
		return true
	}
	return auth != nil && auth.Unavailable && auth.Status == StatusError && isInvalidGrantResultError(auth.LastError) &&
		!auth.HasValidAccessToken(now)
}

// withoutDeadLogins drops dead logins that are not cooling down themselves, but only when all
// remaining candidates are. Otherwise the pool is not just cooling down, and the caller must
// describe it with every candidate included.
func withoutDeadLogins(auths []*Auth, cooldownCount int, now time.Time, cooling func(*Auth) bool) []*Auth {
	if cooldownCount == 0 || cooldownCount == len(auths) {
		return auths
	}
	kept := make([]*Auth, 0, cooldownCount)
	for _, candidate := range auths {
		if hasDeadLogin(candidate, now) && !cooling(candidate) {
			continue
		}
		kept = append(kept, candidate)
	}
	if len(kept) != cooldownCount {
		return auths
	}
	return kept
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
